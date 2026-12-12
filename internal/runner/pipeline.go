// Package runner takes tasks from worktree to pull request.
package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/loop-craft/gitloop/internal/audit"
	"github.com/loop-craft/gitloop/internal/config"
	"github.com/loop-craft/gitloop/internal/gh"
	"github.com/loop-craft/gitloop/internal/gitx"
	"github.com/loop-craft/gitloop/internal/plan"
	"github.com/loop-craft/gitloop/internal/state"
)

// Outcome is how a task's run ended. Failed and blocked both leave the task
// labelled status:blocked with its claim kept, so nothing retries until a human
// releases it. Blocked means the task can't proceed as it stands, failed that the
// attempt went wrong.
type Outcome string

const (
	OutcomePROpen  Outcome = "pr-open"
	OutcomeBlocked Outcome = "blocked"
	OutcomeFailed  Outcome = "failed"
)

const (
	contextFile   = ".gitloop/context.md"
	requiredCheck = "gitloop/audit"
	originRemote  = "origin"
	maxSlugLength = 40

	// outputLines is how much command output a failure comment carries.
	outputLines = 50
	// maxOutputLineBytes caps each line, keeping a full tail inside GitHub's
	// 65536-character comment limit.
	maxOutputLineBytes = 1024
	maxReasonBytes     = 4096

	// gitBudget bounds each stage that runs no agent or checks, such as a hung
	// fetch or commit hook, so a worker can't stick forever.
	gitBudget = 10 * time.Minute
	// cleanupTimeout bounds each step that must still run after ctx is cancelled.
	cleanupTimeout = 30 * time.Second
	// shellWaitDelay bounds how long a command's output is read after it exits or
	// is killed, since a stray child can hold the pipe open.
	shellWaitDelay = 2 * time.Second
)

// Result is what happened to a task. PR is set once a PR exists, and Reason
// explains anything short of a clean PR.
type Result struct {
	Outcome Outcome
	Reason  string
	PR      int
	Branch  string
}

// Job is one task to run. WorkerDir is this worker's worktree path, absolute or
// relative to the primary checkout.
type Job struct {
	Issue     gh.Issue
	Plan      *plan.Plan
	Task      plan.Task
	WorkerDir string
}

// fetchMu serializes fetches and pushes in this process: parallel fetches into one
// repo fail on git's ref locks, and a push updates a tracking ref a fetch may also
// be writing. Worktrees share their refs, so one lock covers them.
var fetchMu sync.Mutex

// errConflict marks a stop that is a rebase conflict, not a failed attempt.
var errConflict = errors.New("rebase conflict")

// Execute runs job's task from a fresh worktree to an open PR, and always comes
// back with the worktree removed and the issue's status label set. git is the
// primary checkout. report receives phase names and non-fatal problems; nil is
// allowed. Execute is safe to call concurrently with different WorkerDirs.
func Execute(ctx context.Context, c gh.Client, git gitx.Repo, cfg config.RunnerConfig, repo *config.Repo, job Job, report func(phase string)) Result {
	if report == nil {
		report = func(string) {}
	}
	workDir := job.WorkerDir
	if !filepath.IsAbs(workDir) {
		workDir = filepath.Join(git.Dir, workDir)
	}
	if abs, err := filepath.Abs(workDir); err == nil {
		workDir = abs
	}
	p := &pipeline{
		c:       c,
		git:     git,
		work:    gitx.Repo{Dir: workDir},
		cfg:     cfg,
		job:     job,
		report:  report,
		base:    repo.BaseBranch,
		baseRef: "refs/remotes/" + originRemote + "/" + repo.BaseBranch,
		branch:  BranchName(job.Plan.DecisionID, job.Issue.Number, job.Task.Title),
	}
	return p.finish(ctx, p.run(ctx))
}

// BranchName returns the task branch. The slug keeps only [a-z0-9-], so it is
// always a valid ref and matches the audit's pattern. A title with nothing to
// keep gets no slug.
func BranchName(decision, taskIssue int, title string) string {
	branch := fmt.Sprintf("gitloop/d%d/t%d", decision, taskIssue)
	if slug := slugify(title); slug != "" {
		return branch + "-" + slug
	}
	return branch
}

func slugify(title string) string {
	var b strings.Builder
	pendingHyphen := false
	for _, r := range title {
		if r >= 'A' && r <= 'Z' {
			r += 'a' - 'A'
		}
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') {
			pendingHyphen = true
			continue
		}
		if pendingHyphen && b.Len() > 0 {
			b.WriteByte('-')
		}
		pendingHyphen = false
		b.WriteRune(r)
	}
	slug := b.String()
	if len(slug) > maxSlugLength {
		slug = strings.TrimRight(slug[:maxSlugLength], "-")
	}
	return slug
}

// pipeline is the state of one Execute call.
type pipeline struct {
	c       gh.Client
	git     gitx.Repo // the primary checkout
	work    gitx.Repo // the task's worktree
	cfg     config.RunnerConfig
	job     Job
	report  func(string)
	base    string
	baseRef string
	branch  string

	worktreeAttempted bool
	output            string // the tail of the latest command's output
	head              string // HEAD once rebased and checked against the boundary
	pr                int
	note              string // why a PR was left for a human
}

// run performs the task's stages in order and returns what stopped them.
func (p *pipeline) run(ctx context.Context) error {
	if strings.TrimSpace(p.cfg.ExecCommand) == "" {
		return errors.New("runner.exec_command is not configured")
	}
	if p.cfg.TaskTimeout <= 0 {
		return fmt.Errorf("runner.task_timeout must be positive, got %s", p.cfg.TaskTimeout)
	}
	for _, s := range []struct {
		name   string
		budget time.Duration
		run    func(context.Context) error
	}{
		{"setup", gitBudget, p.setup},
		{"the agent", p.cfg.TaskTimeout, p.runAgent},
		{"integration", gitBudget, p.integrate},
		{"the checks", p.cfg.TaskTimeout, p.runChecks},
		{"publishing", gitBudget, p.publish},
	} {
		stageCtx, cancel := context.WithTimeout(ctx, s.budget)
		err := s.run(stageCtx)
		timedOut := errors.Is(stageCtx.Err(), context.DeadlineExceeded)
		cancel()
		switch {
		case err == nil:
		case ctx.Err() != nil:
			return fmt.Errorf("cancelled during %s: %w", s.name, err)
		case timedOut:
			return fmt.Errorf("%s timed out after %s: %w", s.name, s.budget, err)
		default:
			return err
		}
	}
	return nil
}

func (p *pipeline) setup(ctx context.Context) error {
	p.setStatus(ctx, state.StatusRunning)
	p.report("RUNNING")
	decision, err := p.c.GetIssue(ctx, p.job.Plan.DecisionID)
	if err != nil {
		return fmt.Errorf("read decision #%d: %w", p.job.Plan.DecisionID, err)
	}
	if err := p.fetch(ctx); err != nil {
		return err
	}
	p.worktreeAttempted = true
	if err := p.git.WorktreeAdd(ctx, p.work.Dir, p.branch, p.baseRef); err != nil {
		return err
	}
	tracked, err := p.work.Run(ctx, "ls-files", "--", contextFile)
	if err != nil {
		return err
	}
	if tracked != "" {
		return fmt.Errorf("%s is tracked on %s: gitloop owns that path, so remove it from the branch", contextFile, p.base)
	}
	path := filepath.Join(p.work.Dir, contextFile)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(RenderContext(p.job, decision.Body)), 0o644)
}

func (p *pipeline) fetch(ctx context.Context) error {
	fetchMu.Lock()
	defer fetchMu.Unlock()
	return p.git.Fetch(ctx, originRemote)
}

func (p *pipeline) push(ctx context.Context) error {
	fetchMu.Lock()
	defer fetchMu.Unlock()
	return p.work.PushBranch(ctx, p.branch)
}

func (p *pipeline) runAgent(ctx context.Context) error {
	var err error
	p.output, err = p.shell(ctx, p.cfg.ExecCommand)
	if err != nil {
		return fmt.Errorf("agent command failed: %w", err)
	}
	return nil
}

// integrate turns what the agent left into a rebased branch within its boundary.
func (p *pipeline) integrate(ctx context.Context) error {
	if err := p.verifyCheckout(ctx); err != nil {
		return fmt.Errorf("the agent exited 0 but %w", err)
	}
	if err := p.dropContextFile(ctx); err != nil {
		return err
	}
	msg := fmt.Sprintf("%s\n\nTask #%d of decision #%d.", p.job.Task.Title, p.job.Issue.Number, p.job.Plan.DecisionID)
	if _, err := p.work.CommitAll(ctx, msg); err != nil {
		return err
	}
	files, err := p.work.DiffNames(ctx, p.baseRef)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return fmt.Errorf("the agent made no changes against %s", p.base)
	}

	// The agent may have run for an hour, so rebase onto what the base is now.
	if err := p.fetch(ctx); err != nil {
		return err
	}
	conflict, err := p.work.Rebase(ctx, p.baseRef)
	if err != nil {
		return err
	}
	if conflict {
		return fmt.Errorf("%w with %s: resolve it by hand, gitloop never forces a resolution", errConflict, p.base)
	}
	if files, err = p.work.DiffNames(ctx, p.baseRef); err != nil {
		return err
	}
	if len(files) == 0 {
		return fmt.Errorf("no changes left after rebase: %s already has them", p.base)
	}
	if v := violations(p.job.Task.AllowedPaths, files); len(v) > 0 {
		return fmt.Errorf("changes outside allowed paths: %s", strings.Join(v, ", "))
	}
	head, err := p.work.Run(ctx, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	p.head = strings.TrimSpace(head)
	return nil
}

// verifyCheckout returns what, if anything, is wrong with the worktree for
// continuing on the task branch. Errors read as a continuation of a sentence.
func (p *pipeline) verifyCheckout(ctx context.Context) error {
	markers := []string{"rebase-merge", "rebase-apply", "MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD"}
	args := []string{"rev-parse", "--path-format=absolute"}
	for _, m := range markers {
		args = append(args, "--git-path", m)
	}
	out, err := p.work.Run(ctx, args...)
	if err != nil {
		return fmt.Errorf("the worktree is no longer a usable git checkout: %w", err)
	}
	for i, path := range strings.Split(strings.TrimSpace(out), "\n") {
		if _, err := os.Lstat(path); err == nil {
			return fmt.Errorf("a git operation is still in progress in the worktree (%s)", markers[i])
		}
	}
	want := "refs/heads/" + p.branch
	ref, err := p.work.Run(ctx, "symbolic-ref", "-q", "HEAD")
	if err != nil {
		return fmt.Errorf("HEAD in the worktree is detached, not on %s", p.branch)
	}
	if ref = strings.TrimSpace(ref); ref != want {
		return fmt.Errorf("HEAD in the worktree is on %s, not %s", strings.TrimPrefix(ref, "refs/heads/"), p.branch)
	}
	return nil
}

// dropContextFile deletes the context file so the pipeline's commit can't pick it
// up, whatever the target repo ignores. If the agent committed it, it stays for
// the boundary check to catch: deleting it here would hide that.
func (p *pipeline) dropContextFile(ctx context.Context) error {
	inHead, err := p.work.Run(ctx, "ls-tree", "HEAD", "--", contextFile)
	if err != nil {
		return err
	}
	if inHead != "" {
		return nil
	}
	return os.RemoveAll(filepath.Join(p.work.Dir, contextFile))
}

// violations adds the context file to CheckBoundary's result: it must never
// reach the branch, even under an allowed path as broad as "**".
func violations(allowed []string, files []plan.ChangedFile) []string {
	v := plan.CheckBoundary(allowed, files)
	touches := func(f plan.ChangedFile) bool { return f.Path == contextFile || f.PreviousPath == contextFile }
	if slices.ContainsFunc(files, touches) && !slices.Contains(v, contextFile) {
		v = append(v, contextFile)
	}
	return v
}

// runChecks runs the checks in order, all sharing one TaskTimeout budget.
func (p *pipeline) runChecks(ctx context.Context) error {
	p.setStatus(ctx, state.StatusTesting)
	p.report("TESTING")
	for _, check := range slices.Concat(p.cfg.PreSubmitChecks, p.job.Task.Checks) {
		out, err := p.shell(ctx, check)
		p.output = out
		if err != nil {
			return fmt.Errorf("check `%s` failed: %w", check, err)
		}
	}
	return nil
}

func (p *pipeline) publish(ctx context.Context) error {
	// A check runs as freely as the agent: what passed the boundary check is the
	// only thing that may be pushed.
	if err := p.verifyCheckout(ctx); err != nil {
		return fmt.Errorf("after the checks, %w", err)
	}
	head, err := p.work.Run(ctx, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	if head = strings.TrimSpace(head); head != p.head {
		return fmt.Errorf("HEAD moved during the checks, from %s to %s", p.head, head)
	}
	p.report("PUSHING")
	if err := p.push(ctx); err != nil {
		return err
	}
	pr, err := p.c.FindPRByHead(ctx, p.branch)
	if err != nil {
		return err
	}
	if pr != nil {
		p.pr = pr.Number
	} else {
		created, err := p.c.CreatePR(ctx, gh.NewPR{Title: p.job.Task.Title, Body: p.prBody(), Head: p.branch, Base: p.base})
		if err != nil {
			return err
		}
		p.pr = created.Number
	}
	p.applyMergePolicy(ctx)
	return nil
}

func (p *pipeline) prBody() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Closes #%d\n\nDecision: #%d\n", p.job.Issue.Number, p.job.Plan.DecisionID)
	if len(p.job.Task.Criteria) > 0 {
		b.WriteString("\n## Criteria\n\n" + bullets(p.job.Task.Criteria, "- [ ] %s\n"))
	}
	return b.String()
}

// auditPR is the audit the runner runs before enabling auto-merge. Tests swap it.
var auditPR = audit.Run

// applyMergePolicy enables auto-merge only for a merge: auto task whose base
// requires the audit, since otherwise nothing would gate the merge, and only
// once the runner's own audit passes for the base and commit it pushed: GitHub
// keeps one gitloop/audit status per commit, which a later run for some other
// PR on the same commit can turn green. Anything short of that leaves the PR
// for a human, with a comment saying why.
func (p *pipeline) applyMergePolicy(ctx context.Context) {
	if p.job.Task.Merge != plan.MergeAuto {
		return
	}
	var why, report string
	required, err := p.c.IsRequiredCheck(ctx, p.base, requiredCheck)
	switch {
	case err != nil:
		why = fmt.Sprintf("could not confirm that %s is a required check on %s: %v", requiredCheck, p.base, err)
	case !required:
		why = fmt.Sprintf("%s is not a required check on %s, so nothing would gate the merge", requiredCheck, p.base)
	default:
		why, report = p.ownAuditProblem(ctx)
		if why != "" {
			break
		}
		err := p.c.EnableAutoMerge(ctx, p.pr, p.head)
		if err == nil {
			return
		}
		why = fmt.Sprintf("enabling it failed: %v", err)
	}
	p.note = "auto-merge not enabled, this PR needs a human to merge it: " + why
	cleanup, cancel := p.cleanupContext(ctx)
	defer cancel()
	comment := "GitLoop: " + p.note
	if report != "" {
		comment += "\n\n" + codeBlock(report)
	}
	if err := p.c.Comment(cleanup, p.pr, comment); err != nil {
		p.note += fmt.Sprintf(" (commenting on PR #%d failed: %v)", p.pr, err)
	}
}

// ownAuditProblem audits the PR and returns why its verdict can't vouch for
// auto-merge, or "" if it can, with the report of a failed audit.
func (p *pipeline) ownAuditProblem(ctx context.Context) (why, report string) {
	r, err := auditPR(ctx, p.c, p.pr)
	switch {
	case err != nil:
		return fmt.Sprintf("the runner's own %s could not run: %v", requiredCheck, err), ""
	case r.Base != p.base:
		return fmt.Sprintf("the PR was audited against %q, not %q", r.Base, p.base), ""
	case r.HeadSHA != p.head:
		return fmt.Sprintf("the PR's audited commit %s is not the pushed %s", r.HeadSHA, p.head), ""
	case r.Kind != audit.KindTask:
		return fmt.Sprintf("the runner's own %s saw a %s PR, not a task PR", requiredCheck, r.Kind), ""
	case !r.Passed():
		return fmt.Sprintf("the runner's own %s did not pass", requiredCheck), r.String()
	}
	return "", ""
}

// codeBlock indents text into a Markdown code block. Indenting, unlike a fence,
// leaves PR-controlled text no closing delimiter to escape through, and it
// keeps @mentions and links in it inert. Each line of a report is one check.
func codeBlock(text string) string {
	var b strings.Builder
	for _, line := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
		b.WriteString("    " + line + "\n")
	}
	return b.String()
}

// finish does what every run ends with, under contexts of its own: ctx may be
// the reason the run stopped, and the task must still get its explanation.
func (p *pipeline) finish(ctx context.Context, runErr error) Result {
	res := Result{Outcome: OutcomePROpen, Reason: p.note, PR: p.pr, Branch: p.branch}
	status := state.StatusPROpen
	if runErr != nil {
		status = state.StatusBlocked
		res.Outcome = OutcomeFailed
		if errors.Is(runErr, errConflict) {
			res.Outcome = OutcomeBlocked
		}
		res.Reason = runErr.Error()
	}
	addProblem := func(what string, err error) {
		problem := fmt.Sprintf("%s: %v", what, err)
		p.report(problem)
		if res.Reason != "" {
			res.Reason += "; "
		}
		res.Reason += problem
	}

	if p.worktreeAttempted {
		cleanup, cancel := p.cleanupContext(ctx)
		if err := p.git.WorktreeRemove(cleanup, p.work.Dir); err != nil {
			addProblem("removing worktree", err)
		}
		cancel()
	}
	if runErr != nil {
		cleanup, cancel := p.cleanupContext(ctx)
		body := failureComment(p.job.Issue.Number, res.Reason, p.output, p.branch, p.worktreeAttempted)
		if err := p.c.Comment(cleanup, p.job.Issue.Number, body); err != nil {
			addProblem("commenting on the task", err)
		}
		cancel()
	}
	cleanup, cancel := p.cleanupContext(ctx)
	defer cancel()
	if err := p.editStatus(cleanup, status); err != nil {
		addProblem("setting "+status, err)
	}
	p.report(strings.ToUpper(string(res.Outcome)))
	return res
}

func (p *pipeline) cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
}

// setStatus moves the task to status mid-run, where a label failure only gets
// logged: it says nothing about the work.
func (p *pipeline) setStatus(ctx context.Context, status string) {
	if err := p.editStatus(ctx, status); err != nil {
		p.report(fmt.Sprintf("setting %s: %v", status, err))
	}
}

func (p *pipeline) editStatus(ctx context.Context, status string) error {
	return setOnlyStatus(ctx, p.c, p.job.Issue.Number, status)
}

// setOnlyStatus makes status task n's only status label.
func setOnlyStatus(ctx context.Context, c gh.Client, n int, status string) error {
	all := []string{state.StatusReady, state.StatusClaimed, state.StatusRunning, state.StatusTesting, state.StatusBlocked, state.StatusPROpen}
	others := slices.DeleteFunc(all, func(s string) bool { return s == status })
	return c.EditLabels(ctx, n, []string{status}, others)
}

// failureComment explains a stopped task. The output is indented rather than
// fenced, since no output can end an indented code block early.
func failureComment(issue int, reason, output, branch string, branchKept bool) string {
	var b strings.Builder
	if len(reason) > maxReasonBytes {
		reason = strings.ToValidUTF8(reason[:maxReasonBytes], "") + " [cut]"
	}
	fmt.Fprintf(&b, "GitLoop stopped this task: %s\n\n", reason)
	if branchKept {
		fmt.Fprintf(&b, "The local branch `%s` is kept for inspection. ", branch)
	}
	fmt.Fprintf(&b, "Nothing retries by itself: to re-queue the task, run `gitloop task release %d`.\n", issue)
	if output != "" {
		fmt.Fprintf(&b, "\nLast %d lines of output at most:\n\n", outputLines)
		for line := range strings.Lines(output) {
			b.WriteString("    " + line)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// shell runs command in the worktree in its own process group, and leaves no
// process of that group behind however it ends. It returns the tail of the output.
func (p *pipeline) shell(ctx context.Context, command string) (string, error) {
	out := newTailBuffer(outputLines)
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = p.work.Dir
	cmd.Env = commandEnv(os.Environ(), filepath.Dir(p.work.Dir))
	cmd.Stdout, cmd.Stderr = out, out // nil Stdin reads as empty
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return killGroup(cmd.Process.Pid) }
	cmd.WaitDelay = shellWaitDelay
	err := cmd.Run()
	if cmd.Process != nil {
		// Whatever is still running could change the tree after it is checked.
		_ = killGroup(cmd.Process.Pid)
	}
	// exec.ErrWaitDelay means the command succeeded and only a child lingered.
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	return out.String(), err
}

func killGroup(pid int) error {
	if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	return nil
}

// commandEnv is the environment for agents and checks. It holds no GitHub token,
// nothing that could redirect git, and no way for git to discover a repository
// above the worktree, which nests inside the primary checkout.
func commandEnv(environ []string, ceiling string) []string {
	drop := []string{"GH_TOKEN", "GITHUB_TOKEN", "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_CEILING_DIRECTORIES"}
	env := slices.DeleteFunc(slices.Clone(environ), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return slices.Contains(drop, name)
	})
	return append(env, "GIT_CEILING_DIRECTORIES="+ceiling, "GIT_TERMINAL_PROMPT=0")
}

// tailBuffer keeps the last lines written to it, in bounded memory.
type tailBuffer struct {
	max     int
	lines   []string
	partial []byte
}

func newTailBuffer(maxLines int) *tailBuffer {
	return &tailBuffer{max: maxLines}
}

func (t *tailBuffer) Write(data []byte) (int, error) {
	n := len(data)
	for len(data) > 0 {
		chunk, rest, complete := bytes.Cut(data, []byte{'\n'})
		room := maxOutputLineBytes - len(t.partial)
		t.partial = append(t.partial, chunk[:min(room, len(chunk))]...)
		data = rest
		if complete {
			t.pushLine()
		}
	}
	return n, nil
}

func (t *tailBuffer) pushLine() {
	if len(t.lines) == t.max {
		copy(t.lines, t.lines[1:])
		t.lines = t.lines[:t.max-1]
	}
	t.lines = append(t.lines, strings.ToValidUTF8(string(t.partial), ""))
	t.partial = t.partial[:0]
}

// String returns the kept lines, including an unfinished last line.
func (t *tailBuffer) String() string {
	lines := t.lines
	if len(t.partial) > 0 {
		lines = append(slices.Clone(lines), strings.ToValidUTF8(string(t.partial), ""))
		if len(lines) > t.max {
			lines = lines[1:]
		}
	}
	return strings.Join(lines, "\n")
}
