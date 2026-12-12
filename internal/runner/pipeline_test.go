package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/loop-craft/gitloop/internal/audit"
	"github.com/loop-craft/gitloop/internal/config"
	"github.com/loop-craft/gitloop/internal/gh"
	"github.com/loop-craft/gitloop/internal/gitx"
	"github.com/loop-craft/gitloop/internal/plan"
	"github.com/loop-craft/gitloop/internal/state"
)

const (
	wantBranch = "gitloop/d42/t108-create-userprofile-table"
	writesFile = "mkdir -p db && echo schema > db/user.sql"
)

// runGit runs a fixture command independently of the code under test.
func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeFile(t *testing.T, dir, rel, content string) {
	t.Helper()
	p := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fixture is a primary checkout with a bare origin, a decision #42 and a task #108.
type fixture struct {
	t        *testing.T
	primary  gitx.Repo
	origin   string
	upstream string // a separate clone, for changes landing on origin mid-task
	worker   string
	fake     *gh.Fake
	cfg      config.RunnerConfig
	repo     *config.Repo
	job      Job
	reports  []string
	// auditResult stands in for the real audit; audited records its calls.
	auditResult func(ctx context.Context, c gh.Client, n int) (audit.Report, error)
	audited     []int
}

// passingAudit is a passing task audit of the PR as GitHub reports it.
func passingAudit(ctx context.Context, c gh.Client, n int) (audit.Report, error) {
	pr, err := c.GetPR(ctx, n)
	if err != nil {
		return audit.Report{}, err
	}
	return audit.Report{Kind: audit.KindTask, Base: pr.Base, HeadSHA: pr.HeadSHA, Checks: []audit.Check{
		{Name: audit.Lineage, Passed: true}, {Name: audit.Authority, Passed: true}, {Name: audit.Boundary, Passed: true},
	}}, nil
}

// pushedHub tells the Fake what the runner pushed to origin before the PR
// calls that GitHub would answer from the pushed branch.
type pushedHub struct {
	*gh.Fake
	t      *testing.T
	origin string
}

func (h pushedHub) sync(branch string) {
	if sha := runGit(h.t, h.origin, "for-each-ref", "--format=%(objectname)", "refs/heads/"+branch); sha != "" {
		h.SetBranch(branch, sha)
	}
}

func (h pushedHub) FindPRByHead(ctx context.Context, head string) (*gh.PR, error) {
	h.sync(head)
	return h.Fake.FindPRByHead(ctx, head)
}

func (h pushedHub) CreatePR(ctx context.Context, in gh.NewPR) (gh.PR, error) {
	h.sync(in.Head)
	return h.Fake.CreatePR(ctx, in)
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	for k, v := range map[string]string{
		"GIT_CONFIG_GLOBAL":   "/dev/null",
		"GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME":     "Test",
		"GIT_AUTHOR_EMAIL":    "test@example.com",
		"GIT_COMMITTER_NAME":  "Test",
		"GIT_COMMITTER_EMAIL": "test@example.com",
	} {
		t.Setenv(k, v)
	}
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	primary := filepath.Join(root, "work")
	runGit(t, root, "init", "-q", "--bare", "-b", "main", origin)
	runGit(t, root, "init", "-q", "-b", "main", primary)
	writeFile(t, primary, "README.md", "one\n")
	writeFile(t, primary, "src/old.txt", strings.Repeat("line\n", 20))
	runGit(t, primary, "add", "-A")
	runGit(t, primary, "commit", "-q", "-m", "init")
	runGit(t, primary, "remote", "add", "origin", origin)
	runGit(t, primary, "push", "-q", "origin", "main")
	runGit(t, primary, "fetch", "-q", "origin")
	upstream := filepath.Join(root, "upstream")
	runGit(t, root, "clone", "-q", origin, upstream)

	fake := gh.NewFake()
	fake.SetNextNumber(42)
	decision, err := fake.CreateIssue(context.Background(), gh.NewIssue{Title: "Profiles", Body: "We need user profiles."})
	if err != nil {
		t.Fatal(err)
	}
	fake.SetNextNumber(108)
	issue, err := fake.CreateIssue(context.Background(), gh.NewIssue{Title: "Create UserProfile table", Labels: []string{state.LabelTask, state.StatusClaimed}})
	if err != nil {
		t.Fatal(err)
	}
	task := plan.Task{
		Key:          "profile-table",
		Title:        "Create UserProfile table",
		AllowedPaths: []string{"db/**"},
		Criteria:     []string{"table exists", "has an email column"},
		Merge:        plan.MergeReview,
	}
	f := &fixture{
		t:        t,
		primary:  gitx.Repo{Dir: primary},
		origin:   origin,
		upstream: upstream,
		worker:   filepath.Join(primary, ".gitloop", "workers", "worker-1"),
		fake:     fake,
		cfg:      config.RunnerConfig{ExecCommand: writesFile, TaskTimeout: 30 * time.Second},
		repo:     &config.Repo{BaseBranch: "main"},
		job: Job{
			Issue: issue,
			Plan:  &plan.Plan{DecisionID: decision.Number, Summary: "Add profiles.", ArchitecturalContract: "docs/profiles.md"},
			Task:  task,
		},
		auditResult: passingAudit,
	}
	prev := auditPR
	t.Cleanup(func() { auditPR = prev })
	auditPR = func(ctx context.Context, c gh.Client, n int) (audit.Report, error) {
		f.audited = append(f.audited, n)
		return f.auditResult(ctx, c, n)
	}
	return f
}

func (f *fixture) execute(ctx context.Context) Result {
	f.t.Helper()
	return f.executeWith(ctx, pushedHub{Fake: f.fake, t: f.t, origin: f.origin})
}

func (f *fixture) executeWith(ctx context.Context, c gh.Client) Result {
	f.t.Helper()
	job := f.job
	job.WorkerDir = f.worker
	return Execute(ctx, c, f.primary, f.cfg, f.repo, job, func(phase string) { f.reports = append(f.reports, phase) })
}

func (f *fixture) run() Result {
	f.t.Helper()
	return f.execute(context.Background())
}

// originSHA returns the branch's commit on the bare origin, or "" if it has none.
func (f *fixture) originSHA(branch string) string {
	f.t.Helper()
	return runGit(f.t, f.origin, "for-each-ref", "--format=%(objectname)", "refs/heads/"+branch)
}

func (f *fixture) assertNotPushed() {
	f.t.Helper()
	if sha := f.originSHA(wantBranch); sha != "" {
		f.t.Errorf("branch was pushed at %s", sha)
	}
}

func (f *fixture) assertWorktreeGone() {
	f.t.Helper()
	if _, err := os.Lstat(f.worker); !errors.Is(err, os.ErrNotExist) {
		f.t.Errorf("worktree still on disk: %v", err)
	}
	if out := runGit(f.t, f.primary.Dir, "worktree", "list", "--porcelain"); strings.Contains(out, "worker-1") {
		f.t.Errorf("worktree still registered:\n%s", out)
	}
}

func (f *fixture) statusLabels() []string {
	f.t.Helper()
	iss, err := f.fake.GetIssue(context.Background(), f.job.Issue.Number)
	if err != nil {
		f.t.Fatal(err)
	}
	return statusOnly(iss.Labels)
}

func statusOnly(labels []string) []string {
	var out []string
	for _, l := range labels {
		if strings.HasPrefix(l, "status:") {
			out = append(out, l)
		}
	}
	return out
}

// assertStopped checks everything a failed or blocked task must leave behind.
func (f *fixture) assertStopped(res Result, outcome Outcome, reasonHas ...string) {
	f.t.Helper()
	if res.Outcome != outcome {
		f.t.Errorf("outcome %q, want %q (reason: %s)", res.Outcome, outcome, res.Reason)
	}
	for _, want := range reasonHas {
		if !strings.Contains(res.Reason, want) {
			f.t.Errorf("reason %q lacks %q", res.Reason, want)
		}
	}
	f.assertWorktreeGone()
	if got := f.statusLabels(); !slices.Equal(got, []string{state.StatusBlocked}) {
		f.t.Errorf("status labels %v, want only %s", got, state.StatusBlocked)
	}
	comments := f.fake.Comments(f.job.Issue.Number)
	if len(comments) != 1 {
		f.t.Fatalf("issue comments %q, want exactly one", comments)
	}
	for _, want := range reasonHas {
		if !strings.Contains(comments[0], want) {
			f.t.Errorf("comment %q lacks %q", comments[0], want)
		}
	}
}

// upstreamChange is shell that lands a change on origin's main while the agent runs.
func (f *fixture) upstreamChange(rel, content string) string {
	return fmt.Sprintf("(cd %q && mkdir -p \"$(dirname %q)\" && echo %q > %q && git add -A && git commit -qm upstream && git push -q origin HEAD:main)",
		f.upstream, rel, content, rel)
}

func processDead(pid int) bool {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true
	}
	// A zombie waiting on its reaper is already dead. The state follows ") ".
	_, after, ok := strings.Cut(string(data), ") ")
	return ok && strings.HasPrefix(after, "Z")
}

func readPID(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("stub never recorded its child: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

func assertEventuallyDead(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !processDead(pid) {
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("process %d survived", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestExecute_HappyPathOpensPR(t *testing.T) {
	f := newFixture(t)
	res := f.run()
	if res.Outcome != OutcomePROpen {
		t.Fatalf("outcome %q: %s", res.Outcome, res.Reason)
	}
	if res.Branch != wantBranch {
		t.Errorf("branch %q", res.Branch)
	}
	if f.originSHA(wantBranch) == "" {
		t.Error("branch not on origin")
	}
	pr, err := f.fake.GetPR(context.Background(), res.PR)
	if err != nil {
		t.Fatal(err)
	}
	if pr.Head != wantBranch || pr.Base != "main" {
		t.Errorf("PR %s -> %s", pr.Head, pr.Base)
	}
	for _, want := range []string{"Closes #108", "Decision: #42", "- [ ] table exists", "- [ ] has an email column"} {
		if !strings.Contains(pr.Body, want) {
			t.Errorf("PR body %q lacks %q", pr.Body, want)
		}
	}
	f.assertWorktreeGone()
	if got := f.statusLabels(); !slices.Equal(got, []string{state.StatusPROpen}) {
		t.Errorf("status labels %v", got)
	}
	if got := runGit(t, f.origin, "show", wantBranch+":db/user.sql"); got != "schema" {
		t.Errorf("pushed file %q", got)
	}
	if comments := f.fake.Comments(108); len(comments) != 0 {
		t.Errorf("unexpected comments %q", comments)
	}
}

func TestExecute_RelativeWorkerDir(t *testing.T) {
	f := newFixture(t)
	job := f.job
	job.WorkerDir = filepath.Join(".gitloop", "workers", "worker-1")
	res := Execute(context.Background(), f.fake, f.primary, f.cfg, f.repo, job, nil)
	if res.Outcome != OutcomePROpen {
		t.Fatalf("outcome %q: %s", res.Outcome, res.Reason)
	}
	f.assertWorktreeGone()
}

func TestExecute_NoChangesFails(t *testing.T) {
	f := newFixture(t)
	f.cfg.ExecCommand = "echo did nothing"
	res := f.run()
	f.assertStopped(res, OutcomeFailed, "no changes")
	f.assertNotPushed()
	if c := f.fake.Comments(108)[0]; !strings.Contains(c, "did nothing") {
		t.Errorf("comment lacks agent output: %q", c)
	}
}

func TestExecute_CommitThenRevertCountsAsNoChanges(t *testing.T) {
	f := newFixture(t)
	f.cfg.ExecCommand = `mkdir -p db && echo x > db/a && git add -A && git commit -qm a && git revert --no-edit HEAD >/dev/null`
	f.assertStopped(f.run(), OutcomeFailed, "no changes")
	f.assertNotPushed()
}

func TestExecute_ChangeAlreadyUpstreamFails(t *testing.T) {
	f := newFixture(t)
	f.cfg.ExecCommand = f.upstreamChange("db/user.sql", "schema") + " && " + writesFile
	res := f.run()
	f.assertStopped(res, OutcomeFailed, "no changes", "rebase")
	f.assertNotPushed()
}

func TestExecute_AgentNonZeroFails(t *testing.T) {
	f := newFixture(t)
	f.cfg.ExecCommand = writesFile + "; echo agent went wrong; exit 3"
	res := f.run()
	f.assertStopped(res, OutcomeFailed, "exit status 3")
	f.assertNotPushed()
	if c := f.fake.Comments(108)[0]; !strings.Contains(c, "agent went wrong") {
		t.Errorf("comment lacks agent output: %q", c)
	}
	// The local branch is kept for inspection.
	runGit(t, f.primary.Dir, "rev-parse", "--verify", "refs/heads/"+wantBranch)
}

func TestExecute_AgentOwnCommitsKept(t *testing.T) {
	f := newFixture(t)
	f.cfg.ExecCommand = `mkdir -p db && echo a > db/a && git add db && git commit -qm "agent commit" --author="Robot <robot@example.com>" && echo b > db/b`
	res := f.run()
	if res.Outcome != OutcomePROpen {
		t.Fatalf("outcome %q: %s", res.Outcome, res.Reason)
	}
	log := runGit(t, f.origin, "log", "--format=%s|%ae", "main.."+wantBranch)
	if !strings.Contains(log, "agent commit|robot@example.com") {
		t.Errorf("agent commit lost:\n%s", log)
	}
	if lines := strings.Split(log, "\n"); len(lines) != 2 {
		t.Errorf("want the agent's commit and the pipeline's, got:\n%s", log)
	}
	runGit(t, f.origin, "cat-file", "-e", wantBranch+":db/b")
}

func TestExecute_OutOfBoundsFailsWithoutPush(t *testing.T) {
	f := newFixture(t)
	f.cfg.ExecCommand = writesFile + " && echo x > outside.txt"
	f.assertStopped(f.run(), OutcomeFailed, "outside.txt")
	f.assertNotPushed()
}

func TestExecute_RenameOutOfBoundsFails(t *testing.T) {
	f := newFixture(t)
	f.cfg.ExecCommand = "mkdir -p db && git mv src/old.txt db/new.txt"
	f.assertStopped(f.run(), OutcomeFailed, "src/old.txt")
	f.assertNotPushed()
}

func TestExecute_PlanEditFails(t *testing.T) {
	f := newFixture(t)
	f.job.Task.AllowedPaths = []string{"**"}
	f.cfg.ExecCommand = "mkdir -p .gitloop/plans && echo widened > .gitloop/plans/decision-42.yml"
	f.assertStopped(f.run(), OutcomeFailed, ".gitloop/plans/decision-42.yml")
	f.assertNotPushed()
}

func TestExecute_ControlPathEditFails(t *testing.T) {
	for _, target := range []string{".gitloop/config.yml", ".github/workflows/gitloop.yml"} {
		t.Run(target, func(t *testing.T) {
			f := newFixture(t)
			f.job.Task.AllowedPaths = []string{"**"}
			f.cfg.ExecCommand = fmt.Sprintf("mkdir -p $(dirname %[1]s) && echo widened > %[1]s", target)
			f.assertStopped(f.run(), OutcomeFailed, target)
			f.assertNotPushed()
		})
	}
}

func TestExecute_RebaseConflictBlocks(t *testing.T) {
	f := newFixture(t)
	f.job.Task.AllowedPaths = []string{"README.md"}
	f.cfg.ExecCommand = f.upstreamChange("README.md", "theirs") + " && echo ours > README.md"
	res := f.run()
	f.assertStopped(res, OutcomeBlocked, "conflict")
	f.assertNotPushed()
	if res.PR != 0 {
		t.Errorf("PR %d", res.PR)
	}
	runGit(t, f.primary.Dir, "rev-parse", "--verify", "refs/heads/"+wantBranch)
}

func TestExecute_RebaseRunsBeforeChecks(t *testing.T) {
	f := newFixture(t)
	f.cfg.ExecCommand = f.upstreamChange("upstream.txt", "new") + " && " + writesFile
	f.job.Task.Checks = []string{"test -f upstream.txt"}
	res := f.run()
	if res.Outcome != OutcomePROpen {
		t.Fatalf("outcome %q: %s", res.Outcome, res.Reason)
	}
	// The pushed branch sits on the new upstream commit.
	if base, parent := runGit(t, f.origin, "rev-parse", "main"), runGit(t, f.origin, "rev-parse", wantBranch+"~1"); base != parent {
		t.Errorf("pushed branch's parent %s, want origin main %s", parent, base)
	}
}

func TestExecute_BoundaryIgnoresUpstreamChanges(t *testing.T) {
	f := newFixture(t)
	f.cfg.ExecCommand = f.upstreamChange("elsewhere.txt", "new") + " && " + writesFile
	res := f.run()
	if res.Outcome != OutcomePROpen {
		t.Fatalf("an upstream change is not a violation: %q: %s", res.Outcome, res.Reason)
	}
}

func TestExecute_CheckFailureNoPush(t *testing.T) {
	f := newFixture(t)
	marker := filepath.Join(t.TempDir(), "ran")
	f.cfg.PreSubmitChecks = []string{"touch " + marker + "-pre"}
	f.job.Task.Checks = []string{"echo check output; false", "touch " + marker + "-after"}
	res := f.run()
	f.assertStopped(res, OutcomeFailed, "echo check output; false")
	f.assertNotPushed()
	if _, err := os.Stat(marker + "-pre"); err != nil {
		t.Error("pre-submit check should run before task checks")
	}
	if _, err := os.Stat(marker + "-after"); err == nil {
		t.Error("checks after a failure must not run")
	}
	if c := f.fake.Comments(108)[0]; !strings.Contains(c, "check output") {
		t.Errorf("comment lacks check output: %q", c)
	}
}

func TestExecute_PreSubmitFailureSkipsTaskChecks(t *testing.T) {
	f := newFixture(t)
	marker := filepath.Join(t.TempDir(), "ran")
	f.cfg.PreSubmitChecks = []string{"exit 9"}
	f.job.Task.Checks = []string{"touch " + marker}
	f.assertStopped(f.run(), OutcomeFailed, "exit 9")
	if _, err := os.Stat(marker); err == nil {
		t.Error("task check ran after pre-submit failure")
	}
}

func TestExecute_ChecksCannotMoveTheBranch(t *testing.T) {
	f := newFixture(t)
	f.job.Task.Checks = []string{"echo x > smuggled.txt && git add -A && git commit -qm smuggle"}
	f.assertStopped(f.run(), OutcomeFailed, "HEAD moved")
	f.assertNotPushed()
}

func TestExecute_TimeoutKillsProcessGroup(t *testing.T) {
	f := newFixture(t)
	pidFile := filepath.Join(t.TempDir(), "child")
	f.cfg.TaskTimeout = 500 * time.Millisecond
	f.cfg.ExecCommand = fmt.Sprintf("sleep 30 & echo $! > %s; wait", pidFile)
	start := time.Now()
	res := f.run()
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("took %s", took)
	}
	f.assertStopped(res, OutcomeFailed, "timed out")
	f.assertNotPushed()
	assertEventuallyDead(t, readPID(t, pidFile))
}

func TestExecute_CheckTimeoutKillsProcessGroup(t *testing.T) {
	f := newFixture(t)
	pidFile := filepath.Join(t.TempDir(), "child")
	f.cfg.TaskTimeout = 500 * time.Millisecond
	cmd := fmt.Sprintf("sleep 30 & echo $! > %s; wait", pidFile)
	f.job.Task.Checks = []string{cmd}
	res := f.run()
	f.assertStopped(res, OutcomeFailed, "timed out", cmd)
	f.assertNotPushed()
	assertEventuallyDead(t, readPID(t, pidFile))
}

func TestExecute_TaskTimeoutIsOverallBudgetForChecks(t *testing.T) {
	f := newFixture(t)
	marker := filepath.Join(t.TempDir(), "third")
	f.cfg.TaskTimeout = 1500 * time.Millisecond
	// Each fits the timeout on its own; together they don't.
	f.cfg.PreSubmitChecks = []string{"sleep 1"}
	f.job.Task.Checks = []string{"sleep 1", "touch " + marker}
	f.assertStopped(f.run(), OutcomeFailed, "timed out")
	if _, err := os.Stat(marker); err == nil {
		t.Error("a check ran after the budget was spent")
	}
}

func TestExecute_CancelStillExplains(t *testing.T) {
	f := newFixture(t)
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child")
	f.cfg.ExecCommand = fmt.Sprintf("sleep 30 & echo $! > %s; wait", pidFile)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for {
			if data, err := os.ReadFile(pidFile); err == nil && len(data) > 0 {
				cancel()
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	res := f.execute(ctx)
	f.assertStopped(res, OutcomeFailed, "cancelled")
	f.assertNotPushed()
	assertEventuallyDead(t, readPID(t, pidFile))
}

func TestExecute_BackgroundChildHoldingStdoutCannotHang(t *testing.T) {
	f := newFixture(t)
	pidFile := filepath.Join(t.TempDir(), "child")
	f.cfg.ExecCommand = fmt.Sprintf("sleep 30 & echo $! > %s; %s", pidFile, writesFile)
	start := time.Now()
	res := f.run()
	if took := time.Since(start); took > 15*time.Second {
		t.Errorf("took %s", took)
	}
	if res.Outcome != OutcomePROpen {
		t.Fatalf("the agent exited 0: %q: %s", res.Outcome, res.Reason)
	}
	assertEventuallyDead(t, readPID(t, pidFile))
}

func TestExecute_StdinIsEmpty(t *testing.T) {
	f := newFixture(t)
	f.cfg.TaskTimeout = 10 * time.Second
	f.cfg.ExecCommand = "mkdir -p db && cat > db/stdin.txt && echo done > db/done"
	res := f.run()
	if res.Outcome != OutcomePROpen {
		t.Fatalf("outcome %q: %s", res.Outcome, res.Reason)
	}
	if got := runGit(t, f.origin, "show", wantBranch+":db/stdin.txt"); got != "" {
		t.Errorf("stdin %q", got)
	}
}

func TestExecute_RetryReusesBranchAndPR(t *testing.T) {
	f := newFixture(t)
	first := f.run()
	if first.Outcome != OutcomePROpen {
		t.Fatalf("first: %q: %s", first.Outcome, first.Reason)
	}
	firstSHA := f.originSHA(wantBranch)

	f.cfg.ExecCommand = "mkdir -p db && echo second > db/second.sql"
	second := f.run()
	if second.Outcome != OutcomePROpen {
		t.Fatalf("second: %q: %s", second.Outcome, second.Reason)
	}
	if second.PR != first.PR {
		t.Errorf("PR %d, want reused %d", second.PR, first.PR)
	}
	if _, err := f.fake.GetPR(context.Background(), first.PR+1); !errors.Is(err, gh.ErrNotFound) {
		t.Errorf("a second PR exists: %v", err)
	}
	sha := f.originSHA(wantBranch)
	if sha == firstSHA {
		t.Error("retry did not update origin")
	}
	runGit(t, f.origin, "cat-file", "-e", wantBranch+":db/second.sql")
}

func TestExecute_RetryAfterFailureStartsFromBase(t *testing.T) {
	f := newFixture(t)
	f.cfg.ExecCommand = writesFile + " && echo x > outside.txt"
	if res := f.run(); res.Outcome != OutcomeFailed {
		t.Fatalf("first: %q: %s", res.Outcome, res.Reason)
	}
	f.cfg.ExecCommand = writesFile
	if res := f.run(); res.Outcome != OutcomePROpen {
		t.Fatalf("second: %q: %s", res.Outcome, res.Reason)
	}
	if got := runGit(t, f.origin, "diff", "--name-only", "main..."+wantBranch); got != "db/user.sql" {
		t.Errorf("pushed changes %q", got)
	}
}

func TestExecute_AgentEnvHasNoTokens(t *testing.T) {
	f := newFixture(t)
	t.Setenv("GH_TOKEN", "secret-gh")
	t.Setenv("GITHUB_TOKEN", "secret-github")
	out := filepath.Join(t.TempDir(), "env")
	f.cfg.ExecCommand = fmt.Sprintf("env > %s-agent; %s", out, writesFile)
	f.cfg.PreSubmitChecks = []string{"env > " + out + "-pre"}
	f.job.Task.Checks = []string{"env > " + out + "-task"}
	if res := f.run(); res.Outcome != OutcomePROpen {
		t.Fatalf("outcome %q: %s", res.Outcome, res.Reason)
	}
	for _, suffix := range []string{"-agent", "-pre", "-task"} {
		data, err := os.ReadFile(out + suffix)
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{"secret-gh", "secret-github", "GH_TOKEN", "GITHUB_TOKEN"} {
			if strings.Contains(string(data), secret) {
				t.Errorf("%s env contains %s", suffix, secret)
			}
		}
		parent := filepath.Dir(f.worker)
		if !strings.Contains(string(data), "GIT_CEILING_DIRECTORIES="+parent+"\n") {
			t.Errorf("%s env lacks the ceiling at %s", suffix, parent)
		}
	}
}

func TestCommandEnv(t *testing.T) {
	got := commandEnv([]string{
		"PATH=/bin", "GH_TOKEN=a", "GITHUB_TOKEN=b", "GIT_DIR=c", "GIT_WORK_TREE=d", "GIT_INDEX_FILE=e",
		"GIT_CEILING_DIRECTORIES=/old", "MY_GITHUB_TOKEN_NOTE=kept",
	}, "/workers")
	for _, want := range []string{"PATH=/bin", "MY_GITHUB_TOKEN_NOTE=kept", "GIT_CEILING_DIRECTORIES=/workers"} {
		if !slices.Contains(got, want) {
			t.Errorf("env %v lacks %s", got, want)
		}
	}
	for _, kv := range got {
		name, _, _ := strings.Cut(kv, "=")
		if slices.Contains([]string{"GH_TOKEN", "GITHUB_TOKEN", "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE"}, name) {
			t.Errorf("env keeps %s", kv)
		}
	}
	if slices.Contains(got, "GIT_CEILING_DIRECTORIES=/old") {
		t.Errorf("inherited ceiling kept: %v", got)
	}
}

func TestExecute_MergeAutoRequiresRequiredCheck(t *testing.T) {
	t.Run("required", func(t *testing.T) {
		f := newFixture(t)
		f.job.Task.Merge = plan.MergeAuto
		f.fake.SetRequiredCheck("main", "gitloop/audit")
		res := f.run()
		if res.Outcome != OutcomePROpen {
			t.Fatalf("outcome %q: %s", res.Outcome, res.Reason)
		}
		if !f.fake.AutoMergeEnabled(res.PR) {
			t.Error("auto-merge not enabled")
		}
		if c := f.fake.Comments(res.PR); len(c) != 0 {
			t.Errorf("unexpected comments %q", c)
		}
		if !slices.Equal(f.audited, []int{res.PR}) {
			t.Errorf("audited %v, want the PR once", f.audited)
		}
	})
	t.Run("not required", func(t *testing.T) {
		f := newFixture(t)
		f.job.Task.Merge = plan.MergeAuto
		res := f.run()
		if res.Outcome != OutcomePROpen {
			t.Fatalf("outcome %q: %s", res.Outcome, res.Reason)
		}
		if f.fake.AutoMergeEnabled(res.PR) {
			t.Error("auto-merge enabled without a required audit")
		}
		if len(f.audited) != 0 {
			t.Errorf("audited %v although nothing would gate the merge", f.audited)
		}
		c := f.fake.Comments(res.PR)
		if len(c) != 1 || !strings.Contains(c[0], "gitloop/audit") {
			t.Errorf("comments %q should explain the missing check", c)
		}
	})
}

// A later run on the same commit can flip GitHub's gitloop/audit status, so the
// runner audits the PR itself and enables auto-merge only on a passing task
// audit of the base and commit it pushed.
func TestExecute_AutoMergeNeedsOwnPassingAudit(t *testing.T) {
	passWith := func(edit func(*audit.Report)) func(context.Context, gh.Client, int) (audit.Report, error) {
		return func(ctx context.Context, c gh.Client, n int) (audit.Report, error) {
			r, err := passingAudit(ctx, c, n)
			edit(&r)
			return r, err
		}
	}
	for _, tc := range []struct {
		name   string
		result func(context.Context, gh.Client, int) (audit.Report, error)
		want   []string // in the PR comment
	}{
		{"failing audit", passWith(func(r *audit.Report) {
			r.Checks[2] = audit.Check{Name: audit.Boundary, Detail: "paths outside allowed_paths: @org/team ``` x"}
		}), []string{"did not pass\n\n    gitloop/audit: task PR\n", "\n    FAIL Boundary: paths outside allowed_paths: @org/team ``` x\n"}},
		{"audit error", func(context.Context, gh.Client, int) (audit.Report, error) {
			return audit.Report{}, errors.New("rate limited")
		}, []string{"could not run", "rate limited"}},
		{"skipped audit", passWith(func(r *audit.Report) { *r = audit.Report{Kind: audit.KindSkipped, Base: r.Base, HeadSHA: r.HeadSHA} }),
			[]string{"a skipped PR, not a task PR"}},
		{"other base", passWith(func(r *audit.Report) { r.Base = "release" }),
			[]string{`audited against "release", not "main"`}},
		{"other commit", passWith(func(r *audit.Report) { r.HeadSHA = "0123abc" }),
			[]string{"audited commit 0123abc"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.job.Task.Merge = plan.MergeAuto
			f.fake.SetRequiredCheck("main", "gitloop/audit")
			f.auditResult = tc.result
			res := f.run()
			if res.Outcome != OutcomePROpen {
				t.Fatalf("outcome %q: %s", res.Outcome, res.Reason)
			}
			if f.fake.AutoMergeEnabled(res.PR) {
				t.Fatal("auto-merge enabled")
			}
			c := f.fake.Comments(res.PR)
			if len(c) != 1 {
				t.Fatalf("comments %q", c)
			}
			for _, w := range tc.want {
				if !strings.Contains(c[0], w) {
					t.Errorf("comment %q lacks %q", c[0], w)
				}
			}
			if !strings.Contains(res.Reason, "auto-merge not enabled") || strings.Contains(res.Reason, "\n") {
				t.Errorf("reason %q should be one line", res.Reason)
			}
		})
	}
}

func TestExecute_RequiredCheckErrorLeavesPRForHuman(t *testing.T) {
	f := newFixture(t)
	f.job.Task.Merge = plan.MergeAuto
	f.fake.SetRequiredCheck("main", "gitloop/audit")
	f.fake.FailOn("IsRequiredCheck", 0, errors.New("needs admin rights"))
	res := f.run()
	if res.Outcome != OutcomePROpen {
		t.Fatalf("outcome %q: %s", res.Outcome, res.Reason)
	}
	if f.fake.AutoMergeEnabled(res.PR) {
		t.Error("auto-merge enabled although the check could not be read")
	}
	c := f.fake.Comments(res.PR)
	if len(c) != 1 || !strings.Contains(c[0], "needs admin rights") {
		t.Errorf("comments %q", c)
	}
}

func TestExecute_MergeReviewNeverEnables(t *testing.T) {
	f := newFixture(t)
	f.job.Task.Merge = plan.MergeReview
	f.fake.SetRequiredCheck("main", "gitloop/audit")
	res := f.run()
	if res.Outcome != OutcomePROpen {
		t.Fatalf("outcome %q: %s", res.Outcome, res.Reason)
	}
	if f.fake.AutoMergeEnabled(res.PR) {
		t.Error("auto-merge enabled for a review task")
	}
	if len(f.audited) != 0 {
		t.Errorf("audited %v for a review task", f.audited)
	}
	if c := f.fake.Comments(res.PR); len(c) != 0 {
		t.Errorf("unexpected comments %q", c)
	}
}

func TestExecute_AutoMergeErrorStillPROpen(t *testing.T) {
	f := newFixture(t)
	f.job.Task.Merge = plan.MergeAuto
	f.fake.SetRequiredCheck("main", "gitloop/audit")
	f.fake.FailOn("EnableAutoMerge", 0, errors.New("auto-merge is off for this repo"))
	res := f.run()
	if res.Outcome != OutcomePROpen {
		t.Fatalf("outcome %q: %s", res.Outcome, res.Reason)
	}
	if res.PR == 0 {
		t.Error("PR number lost")
	}
	c := f.fake.Comments(res.PR)
	if len(c) != 1 || !strings.Contains(c[0], "auto-merge is off for this repo") {
		t.Errorf("comments %q", c)
	}
	if got := f.statusLabels(); !slices.Equal(got, []string{state.StatusPROpen}) {
		t.Errorf("status labels %v", got)
	}
}

func TestExecute_ContextFileReachesAgentButNotBranch(t *testing.T) {
	f := newFixture(t)
	copied := filepath.Join(t.TempDir(), "context")
	f.cfg.ExecCommand = fmt.Sprintf("cp .gitloop/context.md %s && %s", copied, writesFile)
	res := f.run()
	if res.Outcome != OutcomePROpen {
		t.Fatalf("outcome %q: %s", res.Outcome, res.Reason)
	}
	got, err := os.ReadFile(copied)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"We need user profiles.", "db/**", "docs/profiles.md"} {
		if !strings.Contains(string(got), want) {
			t.Errorf("context lacks %q:\n%s", want, got)
		}
	}
	if files := runGit(t, f.origin, "ls-tree", "-r", "--name-only", wantBranch); strings.Contains(files, ".gitloop") {
		t.Errorf("context file pushed:\n%s", files)
	}
	if _, err := os.Stat(filepath.Join(f.primary.Dir, ".gitignore")); err == nil {
		t.Error("the pipeline must not create a .gitignore")
	}
}

func TestExecute_AgentStagingContextFileIsDropped(t *testing.T) {
	f := newFixture(t)
	f.cfg.ExecCommand = "git add -f .gitloop/context.md && " + writesFile
	res := f.run()
	if res.Outcome != OutcomePROpen {
		t.Fatalf("outcome %q: %s", res.Outcome, res.Reason)
	}
	if files := runGit(t, f.origin, "ls-tree", "-r", "--name-only", wantBranch); strings.Contains(files, ".gitloop") {
		t.Errorf("context file pushed:\n%s", files)
	}
}

func TestExecute_AgentCommittingContextFileFails(t *testing.T) {
	for _, allowed := range []string{"db/**", "**"} {
		t.Run(allowed, func(t *testing.T) {
			f := newFixture(t)
			f.job.Task.AllowedPaths = []string{allowed}
			f.cfg.ExecCommand = `git add -f .gitloop/context.md && git commit -qm "commit context" && ` + writesFile
			f.assertStopped(f.run(), OutcomeFailed, ".gitloop/context.md")
			f.assertNotPushed()
		})
	}
}

func TestExecute_BaseTrackingContextFileFailsBeforeAgent(t *testing.T) {
	f := newFixture(t)
	writeFile(t, f.primary.Dir, ".gitloop/context.md", "tracked\n")
	runGit(t, f.primary.Dir, "add", "-A")
	runGit(t, f.primary.Dir, "commit", "-q", "-m", "track context")
	runGit(t, f.primary.Dir, "push", "-q", "origin", "main")
	marker := filepath.Join(t.TempDir(), "ran")
	f.cfg.ExecCommand = "touch " + marker
	f.assertStopped(f.run(), OutcomeFailed, ".gitloop/context.md")
	if _, err := os.Stat(marker); err == nil {
		t.Error("the agent ran")
	}
}

func TestExecute_AgentLeavesBadGitState(t *testing.T) {
	conflicting := `git checkout -qb other && echo a > README.md && git commit -qam other && git checkout -q - && echo b > README.md && git commit -qam mine && `
	for _, tc := range []struct {
		name, agent, reason string
	}{
		{"merge in progress", conflicting + "git merge other >/dev/null 2>&1; exit 0", "in progress"},
		{"rebase in progress", conflicting + "git rebase other >/dev/null 2>&1; exit 0", "in progress"},
		{"another branch", "git checkout -qb elsewhere && " + writesFile, "elsewhere"},
		{"detached HEAD", "git checkout -q --detach && " + writesFile, "detached"},
		{"removed .git", writesFile + " && rm .git", "worktree"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.job.Task.AllowedPaths = []string{"**"}
			f.cfg.ExecCommand = tc.agent
			primaryHead := runGit(t, f.primary.Dir, "rev-parse", "HEAD")
			f.assertStopped(f.run(), OutcomeFailed, tc.reason)
			f.assertNotPushed()
			if got := runGit(t, f.primary.Dir, "rev-parse", "HEAD"); got != primaryHead {
				t.Errorf("primary moved to %s", got)
			}
			if got := runGit(t, f.primary.Dir, "status", "--porcelain", "--untracked-files=no"); got != "" {
				t.Errorf("primary touched:\n%s", got)
			}
		})
	}
}

func TestExecute_AgentWithoutGitCannotReachPrimary(t *testing.T) {
	f := newFixture(t)
	out := filepath.Join(t.TempDir(), "toplevel")
	f.cfg.ExecCommand = fmt.Sprintf("rm .git; git rev-parse --show-toplevel > %s 2>&1; exit 0", out)
	f.assertStopped(f.run(), OutcomeFailed)
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "not a git repository") {
		t.Errorf("agent's git reached the primary: %s", got)
	}
}

func TestExecute_MissingConfigFails(t *testing.T) {
	t.Run("no exec command", func(t *testing.T) {
		f := newFixture(t)
		f.cfg.ExecCommand = ""
		f.assertStopped(f.run(), OutcomeFailed, "exec_command")
	})
	t.Run("no timeout", func(t *testing.T) {
		f := newFixture(t)
		f.cfg.TaskTimeout = 0
		f.assertStopped(f.run(), OutcomeFailed, "task_timeout")
	})
}

func TestExecute_FailedPushReported(t *testing.T) {
	f := newFixture(t)
	runGit(t, f.primary.Dir, "remote", "set-url", "--push", "origin", filepath.Join(t.TempDir(), "missing.git"))
	f.assertStopped(f.run(), OutcomeFailed, "push")
}

func TestExecute_CreatePRFailureReported(t *testing.T) {
	f := newFixture(t)
	f.fake.FailOn("CreatePR", 0, errors.New("pr api down"))
	res := f.run()
	f.assertStopped(res, OutcomeFailed, "pr api down")
	if f.originSHA(wantBranch) == "" {
		t.Error("the push came first")
	}
}

// labelSpy records the status labels after every label change.
type labelSpy struct {
	*gh.Fake
	mu   sync.Mutex
	seen [][]string
}

func (s *labelSpy) EditLabels(ctx context.Context, n int, add, remove []string) error {
	if err := s.Fake.EditLabels(ctx, n, add, remove); err != nil {
		return err
	}
	iss, err := s.Fake.GetIssue(ctx, n)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen = append(s.seen, statusOnly(iss.Labels))
	return nil
}

func TestExecute_StatusLabelsThroughPhases(t *testing.T) {
	want := func(t *testing.T, got [][]string, statuses ...string) {
		t.Helper()
		if len(got) != len(statuses) {
			t.Fatalf("transitions %v, want %v", got, statuses)
		}
		for i, s := range statuses {
			if !slices.Equal(got[i], []string{s}) {
				t.Errorf("transition %d: %v, want only %s", i, got[i], s)
			}
		}
	}
	t.Run("pr open", func(t *testing.T) {
		f := newFixture(t)
		spy := &labelSpy{Fake: f.fake}
		f.executeWith(context.Background(), spy)
		want(t, spy.seen, state.StatusRunning, state.StatusTesting, state.StatusPROpen)
	})
	t.Run("failed agent", func(t *testing.T) {
		f := newFixture(t)
		f.cfg.ExecCommand = "exit 1"
		spy := &labelSpy{Fake: f.fake}
		f.executeWith(context.Background(), spy)
		want(t, spy.seen, state.StatusRunning, state.StatusBlocked)
	})
	t.Run("failed check", func(t *testing.T) {
		f := newFixture(t)
		f.job.Task.Checks = []string{"false"}
		spy := &labelSpy{Fake: f.fake}
		f.executeWith(context.Background(), spy)
		want(t, spy.seen, state.StatusRunning, state.StatusTesting, state.StatusBlocked)
	})
}

func TestExecute_PhaseLabelFailureDoesNotAbort(t *testing.T) {
	f := newFixture(t)
	// The first two transitions fail, the last goes through.
	f.fake.FailOn("EditLabels", 0, errors.New("labels down"))
	spy := &failingThenFine{Fake: f.fake, failures: 2}
	res := f.executeWith(context.Background(), spy)
	if res.Outcome != OutcomePROpen {
		t.Fatalf("outcome %q: %s", res.Outcome, res.Reason)
	}
	if res.Reason != "" {
		t.Errorf("reason %q: only the final label belongs there", res.Reason)
	}
	if !slices.ContainsFunc(f.reports, func(s string) bool { return strings.Contains(s, "labels down") }) {
		t.Errorf("reports %q lack the label failure", f.reports)
	}
}

// failingThenFine fails its first label edits, then clears the Fake's failure.
type failingThenFine struct {
	*gh.Fake
	failures int
}

func (s *failingThenFine) EditLabels(ctx context.Context, n int, add, remove []string) error {
	err := s.Fake.EditLabels(ctx, n, add, remove)
	if s.failures--; s.failures <= 0 {
		s.Fake.ClearFailure("EditLabels")
	}
	return err
}

func TestExecute_FinalLabelFailureKeepsPR(t *testing.T) {
	f := newFixture(t)
	f.fake.FailOn("EditLabels", 2, errors.New("labels down"))
	res := f.run()
	if res.Outcome != OutcomePROpen {
		t.Fatalf("outcome %q: %s", res.Outcome, res.Reason)
	}
	if res.PR == 0 {
		t.Error("PR number lost")
	}
	if !strings.Contains(res.Reason, "labels down") {
		t.Errorf("reason %q", res.Reason)
	}
}

func TestExecute_FailureCommentErrorInReason(t *testing.T) {
	f := newFixture(t)
	f.cfg.ExecCommand = "exit 1"
	f.fake.FailOn("Comment", 0, errors.New("comments down"))
	f.fake.FailOn("EditLabels", 1, errors.New("labels down"))
	res := f.run()
	if res.Outcome != OutcomeFailed {
		t.Fatalf("outcome %q", res.Outcome)
	}
	for _, want := range []string{"exit status 1", "comments down", "labels down"} {
		if !strings.Contains(res.Reason, want) {
			t.Errorf("reason %q lacks %q", res.Reason, want)
		}
	}
	f.assertWorktreeGone()
}

func TestExecute_FailureCommentKeepsLast50Lines(t *testing.T) {
	f := newFixture(t)
	f.cfg.ExecCommand = `i=0; while [ $i -lt 2000 ]; do echo "out-$i-end"; i=$((i+1)); done; exit 1`
	res := f.run()
	f.assertStopped(res, OutcomeFailed)
	c := f.fake.Comments(108)[0]
	if !strings.Contains(c, "out-1999-end") || !strings.Contains(c, "out-1950-end") {
		t.Errorf("comment lacks the tail:\n%s", c)
	}
	if strings.Contains(c, "out-1949-end") {
		t.Errorf("comment keeps more than 50 lines:\n%s", c)
	}
}

func TestExecute_ConcurrentWorkersShareARepo(t *testing.T) {
	f := newFixture(t)
	var wg sync.WaitGroup
	results := make([]Result, 4)
	for i := range results {
		iss, err := f.fake.CreateIssue(context.Background(), gh.NewIssue{Title: "task"})
		if err != nil {
			t.Fatal(err)
		}
		job := f.job
		job.Issue = iss
		job.WorkerDir = filepath.Join(f.primary.Dir, ".gitloop", "workers", fmt.Sprintf("worker-%d", i))
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = Execute(context.Background(), f.fake, f.primary, f.cfg, f.repo, job, nil)
		}()
	}
	wg.Wait()
	for i, res := range results {
		if res.Outcome != OutcomePROpen {
			t.Errorf("worker %d: %q: %s", i, res.Outcome, res.Reason)
		}
	}
}

func TestBranchName(t *testing.T) {
	for _, tc := range []struct {
		title, want string
	}{
		{"Create UserProfile table", wantBranch},
		{"  --Fix: the (weird) title!! ", "gitloop/d42/t108-fix-the-weird-title"},
		{"über cool", "gitloop/d42/t108-ber-cool"},
		{"日本語のタイトル", "gitloop/d42/t108"},
		{"!!!", "gitloop/d42/t108"},
		{"", "gitloop/d42/t108"},
		{"branch.lock", "gitloop/d42/t108-branch-lock"},
		{strings.Repeat("a", 39) + " b", "gitloop/d42/t108-" + strings.Repeat("a", 39)},
		{strings.Repeat("a", 100), "gitloop/d42/t108-" + strings.Repeat("a", 40)},
	} {
		got := BranchName(42, 108, tc.title)
		if got != tc.want {
			t.Errorf("BranchName(%q) = %q, want %q", tc.title, got, tc.want)
		}
		if !auditBranchRE.MatchString(got) {
			t.Errorf("BranchName(%q) = %q fails the audit pattern", tc.title, got)
		}
	}
}

func TestTailBuffer(t *testing.T) {
	t.Run("keeps the last lines", func(t *testing.T) {
		b := newTailBuffer(3)
		fmt.Fprint(b, "one\ntwo\nthree\nfour\nfi")
		fmt.Fprint(b, "ve")
		if got := b.String(); got != "three\nfour\nfive" {
			t.Errorf("%q", got)
		}
	})
	t.Run("bounds memory for one endless line", func(t *testing.T) {
		b := newTailBuffer(3)
		chunk := strings.Repeat("x", 1<<16)
		for range 100 {
			fmt.Fprint(b, chunk)
		}
		if n := len(b.String()); n > maxOutputLineBytes {
			t.Errorf("kept %d bytes", n)
		}
	})
	t.Run("never exceeds what a comment can hold", func(t *testing.T) {
		b := newTailBuffer(outputLines)
		line := strings.Repeat("é", 1<<15) + "\n"
		for range outputLines * 2 {
			fmt.Fprint(b, line)
		}
		got := b.String()
		if len(got) > 60000 {
			t.Errorf("kept %d bytes", len(got))
		}
		if !strings.Contains(got, "é") || strings.ContainsRune(got, '\uFFFD') {
			t.Error("cut lines should stay valid UTF-8 without replacement marks")
		}
	})
}

func TestFailureComment_OutputCannotEscapeCodeBlock(t *testing.T) {
	c := failureComment(108, "boom", "```\n@someone look", "the-branch", true)
	for _, want := range []string{"boom", "the-branch", "gitloop task release 108", "    ```\n    @someone look"} {
		if !strings.Contains(c, want) {
			t.Errorf("comment %q lacks %q", c, want)
		}
	}
}

func TestFailureComment_LongReasonIsCut(t *testing.T) {
	c := failureComment(108, strings.Repeat("r", 1<<20), "", "b", false)
	if len(c) > 10000 {
		t.Errorf("comment is %d bytes", len(c))
	}
	if strings.Contains(c, "kept for inspection") {
		t.Error("no branch was created to keep")
	}
}
