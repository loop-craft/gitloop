package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/IlanEiland1/gitloop/internal/config"
	"github.com/IlanEiland1/gitloop/internal/gh"
	"github.com/IlanEiland1/gitloop/internal/gitx"
	"github.com/IlanEiland1/gitloop/internal/plan"
	"github.com/IlanEiland1/gitloop/internal/state"
)

const (
	taskKind       = "task"
	repoConfigPath = ".gitloop/config.yml"

	// defaultTickTimeout bounds one poll, since the real client has no HTTP timeout
	// and a hung request would otherwise freeze polling. It doesn't reach workers.
	defaultTickTimeout = 5 * time.Minute

	logTimeFormat = "2006-01-02 15:04:05"
)

var workerDirRE = regexp.MustCompile(`^worker-[0-9]+$`)

// Pool runs the tasks of one domain on a fixed number of worker slots, and
// announces new decisions in that domain. Set the exported fields and don't change
// them once it is in use. A Pool must not be copied after first use.
//
// Shutdown has two stages. Cancelling the context given to Run stops claiming and
// lets running workers finish. ForceStop then cancels the workers and returns their
// tasks to the pool.
type Pool struct {
	Client gh.Client
	Git    gitx.Repo // the primary checkout
	Cfg    config.RunnerConfig
	Repo   *config.Repo
	Login  string
	Domain string
	Out    io.Writer // nil discards the log

	tickTimeout time.Duration // defaultTickTimeout if zero

	initOnce  sync.Once
	hard      context.Context // the workers' context
	forceStop context.CancelFunc
	workers   sync.WaitGroup

	outMu sync.Mutex

	mu        sync.Mutex
	busy      map[int]bool // worker slots in use
	announced map[int]bool // decisions already printed
}

func (p *Pool) ensureInit() {
	p.initOnce.Do(func() {
		p.hard, p.forceStop = context.WithCancel(context.Background())
		p.busy = map[int]bool{}
		p.announced = map[int]bool{}
		if p.tickTimeout == 0 {
			p.tickTimeout = defaultTickTimeout
		}
	})
}

// Logf writes one timestamped line to Out. Each line is a single write, so
// concurrent callers don't interleave.
func (p *Pool) Logf(format string, args ...any) {
	if p.Out == nil {
		return
	}
	line := time.Now().Format(logTimeFormat) + " " + fmt.Sprintf(format, args...) + "\n"
	p.outMu.Lock()
	defer p.outMu.Unlock()
	_, _ = io.WriteString(p.Out, line)
}

// Run polls until ctx is cancelled, then waits for the workers. A failed poll is
// logged and retried at the next interval.
func (p *Pool) Run(ctx context.Context) error {
	p.ensureInit()
	if p.Cfg.PollInterval <= 0 {
		return fmt.Errorf("runner.poll_interval must be positive, got %s", p.Cfg.PollInterval)
	}
	if p.Cfg.Concurrency < 1 {
		return fmt.Errorf("runner.concurrency must be at least 1, got %d", p.Cfg.Concurrency)
	}
	defer p.Wait()
	for {
		if err := p.Tick(ctx); err != nil && ctx.Err() == nil && p.hard.Err() == nil {
			p.Logf("[pool] poll failed, retrying: %v", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-p.hard.Done():
			return nil
		case <-time.After(p.Cfg.PollInterval):
		}
	}
}

// Wait blocks until every started worker has finished.
func (p *Pool) Wait() {
	p.workers.Wait()
}

// ForceStop cancels the workers and stops claiming. Each cancelled worker releases
// its task's claim and returns it to status:ready. It doesn't wait: use Wait or Run.
func (p *Pool) ForceStop() {
	p.ensureInit()
	p.forceStop()
}

// Tick polls once: it announces new decisions and starts workers on the ready
// tasks of this domain that fit in the free slots. It doesn't wait for them. A
// problem with one task doesn't stop the others, and all problems are returned.
func (p *Pool) Tick(ctx context.Context) error {
	p.ensureInit()
	if p.hard.Err() != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, p.tickTimeout)
	defer cancel()
	defer context.AfterFunc(p.hard, cancel)()
	return errors.Join(p.announceDecisions(ctx), p.startReadyTasks(ctx))
}

func (p *Pool) startReadyTasks(ctx context.Context) error {
	if !p.hasFreeSlot() {
		return nil
	}
	ready, err := p.Client.ListIssues(ctx, []string{state.LabelTask, state.StatusReady, state.DomainLabel(p.Domain)}, "open")
	if err != nil {
		return fmt.Errorf("list ready tasks: %w", err)
	}
	if len(ready) == 0 {
		return nil
	}
	all, err := p.dependencyCandidates(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, iss := range ready {
		if ctx.Err() != nil {
			errs = append(errs, ctx.Err())
			break
		}
		slot, ok := p.takeSlot()
		if !ok {
			break
		}
		started, err := p.tryStart(ctx, iss, all, slot)
		if err != nil {
			errs = append(errs, fmt.Errorf("task #%d: %w", iss.Number, err))
		}
		if !started {
			p.freeSlot(slot)
		}
	}
	return errors.Join(errs...)
}

// dependencyCandidates lists every issue a dependency key could resolve to, and the
// parent decisions. Decisions are read first: a parent seen closed then proves spawn
// had finished before the tasks were listed, so a key missing from them is missing.
func (p *Pool) dependencyCandidates(ctx context.Context) ([]gh.Issue, error) {
	decisions, err := p.Client.ListIssues(ctx, []string{state.LabelDecision}, "all")
	if err != nil {
		return nil, fmt.Errorf("list decisions: %w", err)
	}
	tasks, err := p.Client.ListIssues(ctx, []string{state.LabelTask}, "all")
	if err != nil {
		return nil, fmt.Errorf("list tasks: %w", err)
	}
	return slices.Concat(tasks, decisions), nil
}

// withParent returns all with the parent decision added, if some key has no issue
// and the parent wasn't listed: only the parent can tell what a missing key means.
// A failed read is an error to retry, and never says anything about the key.
func (p *Pool) withParent(ctx context.Context, decision int, keys []string, all []gh.Issue) ([]gh.Issue, error) {
	missing := slices.ContainsFunc(keys, func(key string) bool {
		_, found := findDependency(decision, key, all)
		return !found
	})
	if !missing || decision <= 0 || slices.ContainsFunc(all, isIssue(decision)) {
		return all, nil
	}
	parent, err := p.Client.GetIssue(ctx, decision)
	if err != nil {
		return nil, fmt.Errorf("read decision #%d: %w", decision, err)
	}
	return append(slices.Clip(all), parent), nil
}

// tryStart takes one ready task as far as it should go this tick, and reports
// whether a worker now runs it in slot. It returns an error only for a problem
// worth logging and retrying: a task that can't proceed is labelled blocked, and
// one that is waiting or was claimed by someone else is left alone.
func (p *Pool) tryStart(ctx context.Context, iss gh.Issue, all []gh.Issue, slot int) (bool, error) {
	meta, _ := state.ParseMeta(iss.Body) // Readiness rejects a missing block below
	all, err := p.withParent(ctx, meta.Decision, meta.DependsOn, all)
	if err != nil {
		return false, err
	}
	ready, reason := Readiness(iss, all)
	if reason != "" {
		return false, p.block(ctx, iss.Number, reason)
	}
	if !ready {
		return false, nil
	}
	source, err := readPlanTask(ctx, p.Client, p.Repo, meta)
	if err != nil {
		return false, err
	}
	if source.problem == "" && source.task.Domain != p.Domain {
		source.problem = fmt.Sprintf("the plan assigns it to domain %s, but its issue is labelled for %s", source.task.Domain, p.Domain)
	}
	if source.problem != "" {
		return false, p.block(ctx, iss.Number, source.problem)
	}
	// Readiness went by the issue's copy of depends_on, which anyone with edit
	// rights on the issue can change. The plan's is the one with authority.
	if all, err = p.withParent(ctx, meta.Decision, source.task.DependsOn, all); err != nil {
		return false, err
	}
	ready, reason = dependenciesMet(meta.Decision, source.task.DependsOn, all)
	if reason != "" {
		return false, p.block(ctx, iss.Number, reason)
	}
	if !ready {
		return false, nil
	}

	won, err := state.Claim(ctx, p.Client, taskKind, iss.Number, p.Repo.BaseBranch, p.Login)
	if err != nil {
		return false, err
	}
	if !won {
		return false, nil
	}
	cur, err := p.confirmClaim(ctx, iss.Number)
	if err != nil {
		return false, err
	}
	if cur == nil {
		return false, nil
	}
	p.startWorker(slot, Job{
		Issue:     *cur,
		Plan:      source.plan,
		Task:      source.task,
		WorkerDir: filepath.Join(p.Cfg.WorktreeDir, workerName(slot)),
	})
	return true, nil
}

// confirmClaim labels a task whose claim was just won, once a fresh read shows it
// is still open and ready, since the list that offered it may be stale. If the
// task can't go ahead the claim is given back, and nil is returned.
func (p *Pool) confirmClaim(ctx context.Context, n int) (*gh.Issue, error) {
	cur, err := p.Client.GetIssue(ctx, n)
	if err != nil {
		return nil, p.giveBack(ctx, n, err)
	}
	if cur.State != "open" || !slices.Contains(cur.Labels, state.StatusReady) {
		return nil, p.giveBack(ctx, n, nil)
	}
	if err := p.labelClaimed(ctx, n); err != nil {
		return nil, err
	}
	return &cur, nil
}

// labelClaimed moves a won task to status:claimed. Editing labels takes several API
// calls, so it runs under its own context: an interrupt or the tick's deadline
// must not stop it with status:ready already gone. If it fails anyway, the labels
// are put back before the claim is given up. If they can't be, the claim stays:
// Recover finds a task by its assignee, and without one nothing would ever find it.
func (p *Pool) labelClaimed(ctx context.Context, n int) error {
	label, cancel := p.cleanupContext(ctx)
	defer cancel()
	err := setOnlyStatus(label, p.Client, n, state.StatusClaimed)
	if err == nil {
		return nil
	}
	p.Logf("[pool] #%d labelling %s failed: %v: if it stays stuck, run `gitloop task release %d`", n, state.StatusClaimed, err, n)
	restore, cancelRestore := p.cleanupContext(ctx)
	defer cancelRestore()
	if restoreErr := setOnlyStatus(restore, p.Client, n, state.StatusReady); restoreErr != nil {
		return errors.Join(err, fmt.Errorf("restoring %s, so the claim is kept: %w: run `gitloop task release %d`", state.StatusReady, restoreErr, n))
	}
	return p.giveBack(ctx, n, err)
}

func (p *Pool) cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
}

// giveBack releases a claim that never reached a worker, even if ctx is why, since
// nothing else can release a claim on a task still labelled ready. A failure is
// logged as well as returned, since Run drops a tick's errors once interrupted.
func (p *Pool) giveBack(ctx context.Context, n int, cause error) error {
	cleanup, cancel := p.cleanupContext(ctx)
	defer cancel()
	if err := state.Release(cleanup, p.Client, taskKind, n); err != nil {
		p.Logf("[pool] #%d giving back its claim failed: %v: run `gitloop task release %d`", n, err, n)
		return errors.Join(cause, fmt.Errorf("%w: run `gitloop task release %d`", err, n))
	}
	return cause
}

// block explains and labels a task that can't proceed. The comment goes first: if
// it fails the task stays ready and the whole step is retried, and the task is
// never left blocked without a reason.
func (p *Pool) block(ctx context.Context, n int, reason string) error {
	if err := p.Client.Comment(ctx, n, failureComment(n, reason, "", "", false)); err != nil {
		return fmt.Errorf("comment: %w", err)
	}
	if err := setOnlyStatus(ctx, p.Client, n, state.StatusBlocked); err != nil {
		return fmt.Errorf("label blocked: %w", err)
	}
	p.Logf("[pool] #%d BLOCKED: %s", n, reason)
	return nil
}

func (p *Pool) startWorker(slot int, job Job) {
	p.workers.Add(1)
	go func() {
		defer p.workers.Done()
		defer p.freeSlot(slot)
		p.runJob(slot, job)
	}()
}

// runJob runs one task under the hard signal, so a first cancel lets it finish.
func (p *Pool) runJob(slot int, job Job) {
	name, n := workerName(slot), job.Issue.Number
	logPhase := func(phase string) { p.Logf("[%s] #%d %s", name, n, phase) }
	defer func() {
		if r := recover(); r != nil {
			p.recoverWorker(job, logPhase, r)
		}
	}()
	logPhase("CLAIMED " + job.Task.Title)
	res := Execute(p.hard, p.Client, p.Git, p.Cfg, p.Repo, job, logPhase)
	if res.PR != 0 {
		logPhase(fmt.Sprintf("PR #%d", res.PR))
	}
	if res.Reason != "" {
		logPhase(res.Reason)
	}
	if res.Outcome == OutcomePROpen || p.hard.Err() == nil {
		return
	}
	// Execute has labelled the task blocked, but a hard stop is no fault of the task.
	if err := p.returnToPool(n, "GitLoop: the runner was force-stopped, so this task was returned to the pool and will be picked up again. Disregard any note above about re-queuing it."); err != nil {
		logPhase(fmt.Sprintf("returning to the pool failed: %v: run `gitloop task release %d`", err, n))
		return
	}
	logPhase("RETURNED TO POOL")
}

// recoverWorker handles a panicked worker: the rest of the pool keeps running, and
// the task is left blocked with its claim kept, like any failed task.
func (p *Pool) recoverWorker(job Job, logPhase func(string), cause any) {
	reason := fmt.Sprintf("the worker panicked: %v", cause)
	logPhase("PANIC: " + reason)
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	if err := p.Git.WorktreeRemove(ctx, job.WorkerDir); err != nil {
		logPhase(fmt.Sprintf("removing worktree: %v", err))
	}
	// Unlike Pool.block, nothing would retry this, so a failed comment can't stop
	// the label: a task left labelled running is one no one is working on.
	n := job.Issue.Number
	if err := p.Client.Comment(ctx, n, failureComment(n, reason, "", "", false)); err != nil {
		logPhase(fmt.Sprintf("commenting failed: %v", err))
	}
	if err := setOnlyStatus(ctx, p.Client, n, state.StatusBlocked); err != nil {
		logPhase(fmt.Sprintf("setting %s failed: %v", state.StatusBlocked, err))
	}
}

// returnToPool requeues a task and leaves a note saying so. A task that made it
// back but whose note failed is only logged.
func (p *Pool) returnToPool(n int, note string) error {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	if err := requeue(ctx, p.Client, n); err != nil {
		return err
	}
	if err := p.Client.Comment(ctx, n, note); err != nil {
		p.Logf("[pool] #%d commenting failed: %v", n, err)
	}
	return nil
}

// requeue makes status:ready the only status label, then gives up the claim. In
// that order so that a failure or crash at any step before the assignee is cleared
// leaves a task Recover still finds. After that, a surviving ref has no owner for
// Recover to go by and stops anyone claiming the task, so only a release can fix it.
func requeue(ctx context.Context, c gh.Client, n int) error {
	if err := setOnlyStatus(ctx, c, n, state.StatusReady); err != nil {
		return fmt.Errorf("label #%d ready: %w", n, err)
	}
	if err := state.Release(ctx, c, taskKind, n); err != nil {
		return fmt.Errorf("%w: run `gitloop task release %d`", err, n)
	}
	return nil
}

// Recover cleans up after a previous run of this user's runner. It removes stale
// worktrees from the worker dir, and returns tasks this login left in flight to the
// pool, including a status:ready one it is assigned to, which means a crash came
// between winning the claim and labelling it. status:blocked and status:pr-open are
// deliberate states and stay, as do other users' claims.
func (p *Pool) Recover(ctx context.Context) error {
	p.ensureInit()
	ctx, cancel := context.WithTimeout(ctx, p.tickTimeout)
	defer cancel()
	errs := []error{p.removeStaleWorktrees(ctx)}
	tasks, err := p.Client.ListIssues(ctx, []string{state.LabelTask}, "open")
	if err != nil {
		return errors.Join(append(errs, fmt.Errorf("list tasks: %w", err))...)
	}
	for _, iss := range tasks {
		if !p.isOrphan(iss) {
			continue
		}
		if err := p.returnToPool(iss.Number, "GitLoop: the runner holding this task restarted, so it was returned to the pool and will be picked up again."); err != nil {
			errs = append(errs, fmt.Errorf("task #%d: %w", iss.Number, err))
			continue
		}
		p.Logf("[pool] #%d recovered: returned to the pool", iss.Number)
	}
	return errors.Join(errs...)
}

func (p *Pool) isOrphan(iss gh.Issue) bool {
	inFlight := slices.ContainsFunc(iss.Labels, func(l string) bool {
		return l == state.StatusReady || l == state.StatusClaimed || l == state.StatusRunning || l == state.StatusTesting
	})
	return inFlight && slices.ContainsFunc(iss.Assignees, func(a string) bool { return strings.EqualFold(a, p.Login) })
}

// removeStaleWorktrees removes the worker-N directories no slot of this pool is
// using. Directories git doesn't know as worktrees are refused, not deleted: they
// would stop that slot working, so they are reported.
func (p *Pool) removeStaleWorktrees(ctx context.Context) error {
	dir := p.Cfg.WorktreeDir
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(p.Git.Dir, dir)
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	p.mu.Lock()
	inUse := map[string]bool{}
	for slot, busy := range p.busy {
		inUse[workerName(slot)] = busy
	}
	p.mu.Unlock()
	var errs []error
	for _, e := range entries {
		if !e.IsDir() || !workerDirRE.MatchString(e.Name()) || inUse[e.Name()] {
			continue
		}
		path := filepath.Join(dir, e.Name())
		if err := p.Git.WorktreeRemove(ctx, path); err != nil {
			errs = append(errs, fmt.Errorf("remove stale worktree %s: %w", path, err))
			continue
		}
		p.Logf("[pool] removed stale worktree %s", path)
	}
	return errors.Join(errs...)
}

func workerName(slot int) string {
	return fmt.Sprintf("worker-%d", slot)
}

// firstFreeSlot needs p.mu held.
func (p *Pool) firstFreeSlot() (int, bool) {
	for slot := 1; slot <= p.Cfg.Concurrency; slot++ {
		if !p.busy[slot] {
			return slot, true
		}
	}
	return 0, false
}

func (p *Pool) hasFreeSlot() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.firstFreeSlot()
	return ok
}

func (p *Pool) takeSlot() (int, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	slot, ok := p.firstFreeSlot()
	if ok {
		p.busy[slot] = true
	}
	return slot, ok
}

func (p *Pool) freeSlot(slot int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.busy, slot)
}

// Readiness reports whether task may start, going by the dependencies its issue
// lists. A task that must wait gets false and no reason. One that can never start
// as it stands gets false and a reason naming the problem. all should hold the
// task's parent decision: a dependency with no issue blocks only once that is seen
// closed, because spawn closes it strictly last. Until then the issue may yet come.
func Readiness(task gh.Issue, all []gh.Issue) (ready bool, blockedReason string) {
	m, ok := state.ParseMeta(task.Body)
	if !ok || m.Decision <= 0 || m.Key == "" {
		return false, "its issue body has no gitloop metadata naming its decision and key"
	}
	return dependenciesMet(m.Decision, m.DependsOn, all)
}

// dependenciesMet resolves keys within decision. A problem with any dependency
// outranks another one still being open, so a doomed task is blocked at once.
func dependenciesMet(decision int, keys []string, all []gh.Issue) (met bool, blockedReason string) {
	met = true
	for _, key := range keys {
		dep, ok := findDependency(decision, key, all)
		if !ok {
			if i := slices.IndexFunc(all, isIssue(decision)); i >= 0 && all[i].State == "closed" {
				return false, fmt.Sprintf("dependency %q has no issue in decision #%d", key, decision)
			}
			met = false
			continue
		}
		switch {
		case dep.State == "closed" && dep.StateReason == "completed":
		case dep.State == "closed" && dep.StateReason == "not_planned", slices.Contains(dep.Labels, state.StatusDismissed):
			return false, fmt.Sprintf("dependency %q (#%d) was dismissed", key, dep.Number)
		case dep.State == "closed":
			return false, fmt.Sprintf("dependency %q (#%d) was closed without being completed (reason: %q)", key, dep.Number, dep.StateReason)
		default:
			met = false
		}
	}
	return met, ""
}

func isIssue(n int) func(gh.Issue) bool {
	return func(iss gh.Issue) bool { return iss.Number == n }
}

// findDependency returns the oldest issue spawned from decision with this key, as
// spawn itself does. The type label is required because anyone can open an issue
// with a metadata block and close it, but only triagers can label it.
func findDependency(decision int, key string, all []gh.Issue) (gh.Issue, bool) {
	for _, iss := range all {
		m, ok := state.ParseMeta(iss.Body)
		if !ok || m.Key != key {
			continue
		}
		isTask := slices.Contains(iss.Labels, state.LabelTask) && m.Decision == decision
		isDelegated := slices.Contains(iss.Labels, state.LabelDecision) && m.Parent == decision
		if isTask || isDelegated {
			return iss, true
		}
	}
	return gh.Issue{}, false
}

// planTask is what the base branch's plan says about a task. problem names what is
// wrong with the plan, for a problem no retry could fix.
type planTask struct {
	plan    *plan.Plan
	task    plan.Task
	problem string
}

// readPlanTask reads a task's data from the plan on the base branch, never from
// the issue. It returns an error only for a read that is worth retrying.
func readPlanTask(ctx context.Context, c gh.Client, repo *config.Repo, meta state.Meta) (planTask, error) {
	path := plan.Path(meta.Decision)
	data, err := c.GetFile(ctx, path, repo.BaseBranch)
	if errors.Is(err, gh.ErrNotFound) {
		return planTask{problem: fmt.Sprintf("its plan %s is not on %s", path, repo.BaseBranch)}, nil
	}
	if errors.Is(err, gh.ErrSymlink) {
		return planTask{problem: fmt.Sprintf("its plan %s on %s is or passes through a symlink", path, repo.BaseBranch)}, nil
	}
	if err != nil {
		return planTask{}, fmt.Errorf("read plan %s: %w", path, err)
	}
	domains, err := baseDomains(ctx, c, repo)
	if err != nil {
		return planTask{}, err
	}
	pl, err := plan.Parse(data)
	if err == nil {
		err = pl.Validate(domains)
	}
	if err != nil {
		return planTask{problem: fmt.Sprintf("its plan %s on %s is invalid: %v", path, repo.BaseBranch, err)}, nil
	}
	if pl.DecisionID != meta.Decision {
		return planTask{problem: fmt.Sprintf("its plan %s names decision #%d", path, pl.DecisionID)}, nil
	}
	i := slices.IndexFunc(pl.SpawnedTasks, func(t plan.Task) bool { return t.Key == meta.Key })
	if i < 0 {
		return planTask{problem: fmt.Sprintf("its plan %s has no task with key %q", path, meta.Key)}, nil
	}
	return planTask{plan: pl, task: pl.SpawnedTasks[i]}, nil
}

// baseDomains returns the domains a plan on the base branch is valid against: those
// in the base branch's config, as spawn and the audit go by, since this checkout's
// copy may predate the plan. Without a usable config on base there is nothing newer
// to go by, so it returns the checkout's: the audit fails any PR in that state. It
// returns an error only for a read that is worth retrying.
func baseDomains(ctx context.Context, c gh.Client, repo *config.Repo) ([]string, error) {
	data, err := c.GetFile(ctx, repoConfigPath, repo.BaseBranch)
	if errors.Is(err, gh.ErrNotFound) || errors.Is(err, gh.ErrSymlink) {
		return repo.DomainNames(), nil
	}
	if err != nil {
		return nil, fmt.Errorf("read repo config: %w", err)
	}
	onBase, err := config.ParseRepo(data)
	if err != nil {
		return repo.DomainNames(), nil
	}
	return onBase.DomainNames(), nil
}

// Released says what ReleaseTask did. Warnings are things the caller should pass
// on to whoever asked for the release.
type Released struct {
	Number    int
	Statuses  []string // the status labels it had
	Assignees []string // who it was assigned to
	Warnings  []string
}

// ReleaseTask puts task n back in the queue whoever holds it: it deletes the claim,
// clears the assignees and makes status:ready the only status label. It is also how
// a blocked task is re-queued. It refuses a closed issue and anything not a task.
func ReleaseTask(ctx context.Context, c gh.Client, repo *config.Repo, n int) (Released, error) {
	iss, err := c.GetIssue(ctx, n)
	if err != nil {
		return Released{}, err
	}
	if !slices.Contains(iss.Labels, state.LabelTask) {
		return Released{}, fmt.Errorf("#%d is not a task", n)
	}
	if iss.State != "open" {
		return Released{}, fmt.Errorf("task #%d is closed", n)
	}
	res := Released{Number: n, Assignees: iss.Assignees}
	for _, l := range iss.Labels {
		if !strings.HasPrefix(l, "status:") {
			continue
		}
		res.Statuses = append(res.Statuses, l)
		if l == state.StatusClaimed || l == state.StatusRunning || l == state.StatusTesting {
			res.Warnings = append(res.Warnings, fmt.Sprintf("it was %s: a runner may still be working on it", l))
		}
	}
	if warning := openPRWarning(ctx, c, repo, iss); warning != "" {
		res.Warnings = append(res.Warnings, warning)
	}
	if err := requeue(ctx, c, n); err != nil {
		return Released{}, err
	}
	return res, nil
}

// openPRWarning names the task's open PR if it has one. The branch comes from the
// plan's title, as Execute's does, falling back to the issue's if the plan can't be
// read. A failed check is itself a warning: it mustn't stop the release.
func openPRWarning(ctx context.Context, c gh.Client, repo *config.Repo, iss gh.Issue) string {
	meta, ok := state.ParseMeta(iss.Body)
	if !ok || meta.Decision <= 0 {
		return ""
	}
	title := iss.Title
	if source, err := readPlanTask(ctx, c, repo, meta); err == nil && source.problem == "" {
		title = source.task.Title
	}
	branch := BranchName(meta.Decision, iss.Number, title)
	pr, err := c.FindPRByHead(ctx, branch)
	if err != nil {
		return fmt.Sprintf("could not check for an open PR on %s: %v", branch, err)
	}
	if pr == nil {
		return ""
	}
	return fmt.Sprintf("PR #%d is still open: the next run of this task reuses it", pr.Number)
}
