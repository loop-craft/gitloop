package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/IlanEiland1/gitloop/internal/config"
	"github.com/IlanEiland1/gitloop/internal/gh"
	"github.com/IlanEiland1/gitloop/internal/gitx"
	"github.com/IlanEiland1/gitloop/internal/plan"
	"github.com/IlanEiland1/gitloop/internal/state"
)

const decisionNumber = 42

// syncBuffer lets a test read what workers are still writing.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// poolFixture is a fixture whose plan and task issues are built by the test. Its
// stub agent records each run in execLog, then waits for gate if it is set.
type poolFixture struct {
	*fixture
	plan    *plan.Plan
	execLog string
	gate    string
	pidFile string
	out     *syncBuffer
}

func newPoolFixture(t *testing.T) *poolFixture {
	t.Helper()
	f := newFixture(t)
	f.repo.Domains = map[string]config.DomainAuthority{
		"backend":  {Users: []string{"alice"}},
		"frontend": {Users: []string{"bob"}},
	}
	f.fake.SetBranch("main", "base-sha")
	dir := t.TempDir()
	return &poolFixture{
		fixture: f,
		plan: &plan.Plan{
			Version: plan.Version, DecisionID: decisionNumber, Status: "resolved",
			Title: "Profiles", Summary: "Add profiles.", ArchitecturalContract: "docs/profiles.md",
		},
		execLog: filepath.Join(dir, "exec.log"),
		gate:    filepath.Join(dir, "gate"),
		pidFile: filepath.Join(dir, "agent.pid"),
		out:     &syncBuffer{},
	}
}

// agent returns a stub that logs "<branch> <worker dir>", writes one file unique
// to its branch, and, if gated, first waits for the gate file.
func (pf *poolFixture) agent(gated bool) string {
	wait := ""
	if gated {
		wait = fmt.Sprintf("echo $$ > %q; while [ ! -e %q ]; do sleep 0.02; done; ", pf.pidFile, pf.gate)
	}
	return fmt.Sprintf(`b=$(git symbolic-ref --short HEAD); echo "$b $(basename "$PWD")" >> %q; %smkdir -p db && echo x > "db/$(basename "$b").sql"`, pf.execLog, wait)
}

func (pf *poolFixture) openGate() {
	pf.t.Helper()
	writeFile(pf.t, filepath.Dir(pf.gate), filepath.Base(pf.gate), "")
}

func (pf *poolFixture) newPool(concurrency int, gated bool) *Pool {
	pf.t.Helper()
	cfg := pf.cfg
	cfg.Concurrency = concurrency
	cfg.WorktreeDir = filepath.Join(".gitloop", "workers")
	cfg.PollInterval = 5 * time.Millisecond
	cfg.ExecCommand = pf.agent(gated)
	p := &Pool{Client: pf.fake, Git: pf.primary, Cfg: cfg, Repo: pf.repo, Login: "alice", Domain: "backend", Out: pf.out}
	pf.t.Cleanup(func() {
		p.ForceStop()
		p.Wait()
	})
	return p
}

// publish makes the fixture's plan the one on the base branch.
func (pf *poolFixture) publish() {
	pf.t.Helper()
	data, err := yaml.Marshal(pf.plan)
	if err != nil {
		pf.t.Fatal(err)
	}
	pf.fake.SetFile("main", plan.Path(decisionNumber), data)
}

// addTask creates a ready task issue and adds it to the published plan.
func (pf *poolFixture) addTask(key, domain string, deps ...string) gh.Issue {
	pf.t.Helper()
	iss := pf.addIssue(key, domain, deps...)
	pf.plan.SpawnedTasks = append(pf.plan.SpawnedTasks, plan.Task{
		Key: key, Domain: domain, Title: "Task " + key, AllowedPaths: []string{"db/**"}, DependsOn: deps, Merge: plan.MergeReview,
	})
	pf.publish()
	return iss
}

// addIssue creates a ready task issue without touching the plan.
func (pf *poolFixture) addIssue(key, domain string, deps ...string) gh.Issue {
	pf.t.Helper()
	iss, err := pf.fake.CreateIssue(context.Background(), gh.NewIssue{
		Title:  "Task " + key,
		Body:   state.RenderBody("task", state.Meta{Kind: "task", Decision: decisionNumber, Key: key, DependsOn: deps}),
		Labels: []string{state.LabelTask, state.DomainLabel(domain), state.StatusReady},
	})
	if err != nil {
		pf.t.Fatal(err)
	}
	return iss
}

// addDelegated creates an open delegated decision and adds it to the plan.
func (pf *poolFixture) addDelegated(key, domain string) gh.Issue {
	pf.t.Helper()
	iss, err := pf.fake.CreateIssue(context.Background(), gh.NewIssue{
		Title:  "Decide " + key,
		Body:   state.RenderBody("delegated", state.Meta{Kind: "decision", Parent: decisionNumber, Key: key}),
		Labels: []string{state.LabelDecision, state.DomainLabel(domain), state.StatusOpen},
	})
	if err != nil {
		pf.t.Fatal(err)
	}
	pf.plan.DelegatedDecisions = append(pf.plan.DelegatedDecisions, plan.Delegated{Key: key, Domain: domain, Title: iss.Title})
	pf.publish()
	return iss
}

func (pf *poolFixture) issue(n int) gh.Issue {
	pf.t.Helper()
	iss, err := pf.fake.GetIssue(context.Background(), n)
	if err != nil {
		pf.t.Fatal(err)
	}
	return iss
}

func (pf *poolFixture) assertStatus(n int, want string) {
	pf.t.Helper()
	if got := statusOnly(pf.issue(n).Labels); !slices.Equal(got, []string{want}) {
		pf.t.Errorf("#%d status labels %v, want only %s", n, got, want)
	}
}

func (pf *poolFixture) assertUnclaimed(n int) {
	pf.t.Helper()
	if pf.fake.HasRef(state.ClaimRef("task", n)) {
		pf.t.Errorf("#%d still has a claim ref", n)
	}
	if a := pf.issue(n).Assignees; len(a) != 0 {
		pf.t.Errorf("#%d still assigned to %v", n, a)
	}
}

// executions returns the branch and worker dir of each agent run so far.
func (pf *poolFixture) executions() [][]string {
	pf.t.Helper()
	data, err := os.ReadFile(pf.execLog)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		pf.t.Fatal(err)
	}
	var out [][]string
	for line := range strings.Lines(string(data)) {
		out = append(out, strings.Fields(line))
	}
	return out
}

func (pf *poolFixture) assertExecuted(iss gh.Issue, times int) {
	pf.t.Helper()
	branch := BranchName(decisionNumber, iss.Number, iss.Title)
	got := 0
	for _, e := range pf.executions() {
		if e[0] == branch {
			got++
		}
	}
	if got != times {
		pf.t.Errorf("#%d ran %d times, want %d: %v", iss.Number, got, times, pf.executions())
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// hookClient lets a test act at a chosen point in the pool's API traffic.
type hookClient struct {
	gh.Client
	afterReadyList func()
	afterAllTasks  func()
	afterCreatePR  func()
	getIssue       func(n int)
}

func (c *hookClient) ListIssues(ctx context.Context, labels []string, st string) ([]gh.Issue, error) {
	out, err := c.Client.ListIssues(ctx, labels, st)
	if c.afterReadyList != nil && slices.Contains(labels, state.StatusReady) {
		c.afterReadyList()
	}
	if c.afterAllTasks != nil && st == "all" && slices.Equal(labels, []string{state.LabelTask}) {
		c.afterAllTasks()
	}
	return out, err
}

func (c *hookClient) CreatePR(ctx context.Context, in gh.NewPR) (gh.PR, error) {
	pr, err := c.Client.CreatePR(ctx, in)
	if c.afterCreatePR != nil {
		c.afterCreatePR()
	}
	return pr, err
}

func (c *hookClient) GetIssue(ctx context.Context, n int) (gh.Issue, error) {
	if c.getIssue != nil {
		c.getIssue(n)
	}
	return c.Client.GetIssue(ctx, n)
}

func tick(t *testing.T, p *Pool) {
	t.Helper()
	if err := p.Tick(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}
}

func tickAndWait(t *testing.T, p *Pool) {
	t.Helper()
	tick(t, p)
	p.Wait()
}

func TestTick_RespectsConcurrency(t *testing.T) {
	pf := newPoolFixture(t)
	var tasks []gh.Issue
	for i := range 5 {
		tasks = append(tasks, pf.addTask(fmt.Sprintf("t%d", i), "backend"))
	}
	p := pf.newPool(2, true)

	tick(t, p)
	waitFor(t, "two agents to start", func() bool { return len(pf.executions()) == 2 })
	tick(t, p) // no slot is free, so this must start nothing

	ready := 0
	for _, task := range tasks {
		if slices.Contains(pf.issue(task.Number).Labels, state.StatusReady) {
			ready++
		}
	}
	if ready != 3 {
		t.Errorf("%d tasks still ready, want 3", ready)
	}
	dirs := []string{pf.executions()[0][1], pf.executions()[1][1]}
	slices.Sort(dirs)
	if !slices.Equal(dirs, []string{"worker-1", "worker-2"}) {
		t.Errorf("worker dirs %v", dirs)
	}

	pf.openGate()
	p.Wait()
	for len(pf.executions()) < 5 {
		tickAndWait(t, p)
	}
	for _, task := range tasks {
		pf.assertStatus(task.Number, state.StatusPROpen)
		pf.assertExecuted(task, 1)
	}
	for _, e := range pf.executions() {
		if e[1] != "worker-1" && e[1] != "worker-2" {
			t.Errorf("ran in %s, outside the two slots", e[1])
		}
	}
}

func TestTick_OnlyOwnDomain(t *testing.T) {
	pf := newPoolFixture(t)
	own := pf.addTask("own", "backend")
	other := pf.addTask("other", "frontend")
	tickAndWait(t, pf.newPool(2, false))
	pf.assertStatus(own.Number, state.StatusPROpen)
	pf.assertStatus(other.Number, state.StatusReady)
	pf.assertExecuted(other, 0)
	pf.assertUnclaimed(other.Number)
}

func TestTick_SkipsUnmetDeps(t *testing.T) {
	pf := newPoolFixture(t)
	dep := pf.addTask("dep", "frontend")
	gate := pf.addDelegated("gate", "frontend")
	task := pf.addTask("task", "backend", "dep", "gate")
	p := pf.newPool(2, false)

	tickAndWait(t, p)
	pf.assertStatus(task.Number, state.StatusReady)
	pf.assertUnclaimed(task.Number)
	pf.assertExecuted(task, 0)
	if c := pf.fake.Comments(task.Number); len(c) != 0 {
		t.Errorf("waiting on a dependency must not comment: %q", c)
	}

	ctx := context.Background()
	if err := pf.fake.CloseIssue(ctx, dep.Number, "completed"); err != nil {
		t.Fatal(err)
	}
	tickAndWait(t, p) // the delegated decision is still open
	pf.assertExecuted(task, 0)

	if err := pf.fake.CloseIssue(ctx, gate.Number, "completed"); err != nil {
		t.Fatal(err)
	}
	tickAndWait(t, p)
	pf.assertExecuted(task, 1)
	pf.assertStatus(task.Number, state.StatusPROpen)
}

// Dependency data must come from the plan: editing the issue body can't skip one.
func (pf *poolFixture) closeParent() {
	pf.t.Helper()
	if err := pf.fake.CloseIssue(context.Background(), decisionNumber, "completed"); err != nil {
		pf.t.Fatal(err)
	}
}

// A dependency with no issue yet may just not be spawned yet: spawn closes the
// parent strictly last, so only a closed parent makes the key truly missing.
func TestTick_MissingDepWaitsWhileParentOpen(t *testing.T) {
	for _, labelled := range []bool{true, false} { // listed with the decisions, or read by number
		t.Run(fmt.Sprintf("parent labelled %v", labelled), func(t *testing.T) {
			pf := newPoolFixture(t)
			if labelled {
				if err := pf.fake.EditLabels(context.Background(), decisionNumber, []string{state.LabelDecision}, nil); err != nil {
					t.Fatal(err)
				}
			}
			task := pf.addTask("task", "backend", "later")
			p := pf.newPool(2, false)

			tickAndWait(t, p)
			pf.assertStatus(task.Number, state.StatusReady)
			pf.assertUnclaimed(task.Number)
			pf.assertExecuted(task, 0)
			if c := pf.fake.Comments(task.Number); len(c) != 0 {
				t.Errorf("waiting must not comment: %q", c)
			}

			pf.closeParent()
			tickAndWait(t, p)
			tickAndWait(t, p)
			pf.assertStatus(task.Number, state.StatusBlocked)
			pf.assertUnclaimed(task.Number)
			pf.assertExecuted(task, 0)
			if c := pf.fake.Comments(task.Number); len(c) != 1 || !strings.Contains(c[0], `"later"`) {
				t.Errorf("comments %q", c)
			}
		})
	}
}

// The same rule applies to a dependency only the plan names.
func TestTick_MissingPlanDepWaitsWhileParentOpen(t *testing.T) {
	pf := newPoolFixture(t)
	task := pf.addIssue("task", "backend")
	pf.plan.SpawnedTasks = []plan.Task{
		{Key: "task", Domain: "backend", Title: task.Title, AllowedPaths: []string{"db/**"}, DependsOn: []string{"later"}, Merge: plan.MergeReview},
		{Key: "later", Domain: "backend", Title: "Later", AllowedPaths: []string{"db/**"}, Merge: plan.MergeReview},
	}
	pf.publish()
	p := pf.newPool(2, false)
	tickAndWait(t, p)
	pf.assertStatus(task.Number, state.StatusReady)
	pf.assertUnclaimed(task.Number)
	pf.closeParent()
	tickAndWait(t, p)
	pf.assertStatus(task.Number, state.StatusBlocked)
	if c := pf.fake.Comments(task.Number); len(c) != 1 || !strings.Contains(c[0], `"later"`) {
		t.Errorf("comments %q", c)
	}
}

func TestTick_ParentReadErrorIsTransient(t *testing.T) {
	pf := newPoolFixture(t)
	task := pf.addTask("task", "backend", "later")
	pf.closeParent() // closed, but this tick has no way to find that out
	pf.fake.FailOn("GetIssue", 0, errors.New("502 bad gateway"))
	p := pf.newPool(2, false)
	err := p.Tick(context.Background())
	if err == nil || !strings.Contains(err.Error(), "502") {
		t.Errorf("tick error %v", err)
	}
	pf.fake.ClearFailure("GetIssue")
	pf.assertStatus(task.Number, state.StatusReady)
	if c := pf.fake.Comments(task.Number); len(c) != 0 {
		t.Errorf("comments %q", c)
	}
	tickAndWait(t, p)
	pf.assertStatus(task.Number, state.StatusBlocked)
}

// A closed parent only proves every issue exists if the issues were listed after
// it was read. Spawn finishing between those reads must not look like a missing key.
func TestTick_SpawnFinishingMidTickDoesNotBlock(t *testing.T) {
	pf := newPoolFixture(t)
	ctx := context.Background()
	if err := pf.fake.EditLabels(ctx, decisionNumber, []string{state.LabelDecision}, nil); err != nil {
		t.Fatal(err)
	}
	task := pf.addTask("task", "backend", "later")
	p := pf.newPool(2, false)
	var once sync.Once
	p.Client = &hookClient{Client: pf.fake, afterAllTasks: func() {
		once.Do(func() {
			pf.addTask("later", "frontend")
			pf.closeParent()
		})
	}}
	tickAndWait(t, p)
	pf.assertStatus(task.Number, state.StatusReady)
	if c := pf.fake.Comments(task.Number); len(c) != 0 {
		t.Errorf("comments %q", c)
	}
}

func TestTick_PlanDependsOnOverridesIssueBody(t *testing.T) {
	pf := newPoolFixture(t)
	pf.addTask("dep", "frontend")
	task := pf.addIssue("task", "backend") // the issue admits to no dependencies
	pf.plan.SpawnedTasks = append(pf.plan.SpawnedTasks, plan.Task{
		Key: "task", Domain: "backend", Title: task.Title, AllowedPaths: []string{"db/**"}, DependsOn: []string{"dep"}, Merge: plan.MergeReview,
	})
	pf.publish()
	tickAndWait(t, pf.newPool(2, false))
	pf.assertExecuted(task, 0)
	pf.assertStatus(task.Number, state.StatusReady)
	pf.assertUnclaimed(task.Number)
}

func TestTick_DependencyBlockCommentsOnce(t *testing.T) {
	pf := newPoolFixture(t)
	gate := pf.addDelegated("gate", "frontend")
	task := pf.addTask("task", "backend", "gate")
	if err := pf.fake.CloseIssue(context.Background(), gate.Number, "not_planned"); err != nil {
		t.Fatal(err)
	}
	p := pf.newPool(2, false)
	tickAndWait(t, p)
	tickAndWait(t, p)
	pf.assertStatus(task.Number, state.StatusBlocked)
	pf.assertUnclaimed(task.Number)
	pf.assertExecuted(task, 0)
	comments := pf.fake.Comments(task.Number)
	if len(comments) != 1 || !strings.Contains(comments[0], `"gate"`) || !strings.Contains(comments[0], "task release") {
		t.Errorf("comments %q", comments)
	}
}

func TestTick_FailedBlockCommentRetriesWithoutDuplicate(t *testing.T) {
	pf := newPoolFixture(t)
	task := pf.addTask("task", "backend", "missing")
	pf.closeParent()
	pf.fake.FailOn("Comment", 0, nil)
	p := pf.newPool(2, false)
	if err := p.Tick(context.Background()); err == nil {
		t.Error("a failed comment should surface as a tick error")
	}
	pf.assertStatus(task.Number, state.StatusReady)
	pf.fake.ClearFailure("Comment")
	tickAndWait(t, p)
	pf.assertStatus(task.Number, state.StatusBlocked)
	if c := pf.fake.Comments(task.Number); len(c) != 1 {
		t.Errorf("comments %q", c)
	}
}

func TestTick_BadPlanBlocks(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(pf *poolFixture)
		want   string
	}{
		{"missing", func(pf *poolFixture) { pf.fake.SetFile("other-branch", plan.Path(decisionNumber), nil) }, ""},
		{"malformed", func(pf *poolFixture) {
			pf.fake.SetFile("main", plan.Path(decisionNumber), []byte("version: \"1.0\"\nbogus: true\n"))
		}, "bogus"},
		{"invalid", func(pf *poolFixture) {
			pf.fake.SetFile("main", plan.Path(decisionNumber), []byte("version: \"9\"\ndecision_id: 42\nstatus: resolved\n"))
		}, "version"},
		{"key gone", func(pf *poolFixture) {
			pf.plan.SpawnedTasks = []plan.Task{{Key: "else", Domain: "backend", Title: "Else", AllowedPaths: []string{"db/**"}, Merge: plan.MergeReview}}
			pf.publish()
		}, `"task"`},
		{"other decision", func(pf *poolFixture) {
			pf.plan.DecisionID = 7
			pf.publish()
			pf.plan.DecisionID = decisionNumber
		}, "#7"},
		{"plan assigns another domain", func(pf *poolFixture) {
			pf.plan.SpawnedTasks[0].Domain = "frontend"
			pf.publish()
		}, "frontend"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pf := newPoolFixture(t)
			task := pf.addIssue("task", "backend")
			if tc.name != "missing" {
				pf.plan.SpawnedTasks = []plan.Task{{Key: "task", Domain: "backend", Title: task.Title, AllowedPaths: []string{"db/**"}, Merge: plan.MergeReview}}
			}
			tc.mutate(pf)
			tickAndWait(t, pf.newPool(2, false))
			pf.assertStatus(task.Number, state.StatusBlocked)
			pf.assertUnclaimed(task.Number)
			pf.assertExecuted(task, 0)
			comments := pf.fake.Comments(task.Number)
			if len(comments) != 1 || !strings.Contains(comments[0], tc.want) || !strings.Contains(comments[0], "plan") {
				t.Errorf("comments %q, want one naming %q", comments, tc.want)
			}
		})
	}
}

func TestTick_SymlinkedPlanIsAProblemNotARetry(t *testing.T) {
	pf := newPoolFixture(t)
	task := pf.addTask("task", "backend")
	pf.fake.SetSymlink("main", plan.Path(decisionNumber))
	p := pf.newPool(2, false)
	tickAndWait(t, p)
	pf.assertExecuted(task, 0)
	comments := pf.fake.Comments(task.Number)
	if len(comments) != 1 || !strings.Contains(comments[0], "symlink") {
		t.Errorf("comments %q, want one naming the symlink", comments)
	}
}

func TestTick_PlanReadErrorLeavesTaskReady(t *testing.T) {
	pf := newPoolFixture(t)
	task := pf.addTask("task", "backend")
	pf.fake.FailOn("GetFile", 0, errors.New("502 bad gateway"))
	p := pf.newPool(2, false)
	err := p.Tick(context.Background())
	if err == nil || !strings.Contains(err.Error(), "502") {
		t.Errorf("tick error %v", err)
	}
	pf.assertStatus(task.Number, state.StatusReady)
	pf.assertUnclaimed(task.Number)
	if c := pf.fake.Comments(task.Number); len(c) != 0 {
		t.Errorf("comments %q", c)
	}
	pf.fake.ClearFailure("GetFile")
	tickAndWait(t, p)
	pf.assertExecuted(task, 1)
}

// closedParent is the decision the Readiness tests' tasks came from, spawn finished.
func closedParent() gh.Issue {
	return issueWith(decisionNumber, "", "closed", "completed", state.LabelDecision)
}

func issueWith(n int, body, st, reason string, labels ...string) gh.Issue {
	return gh.Issue{Number: n, Body: body, State: st, StateReason: reason, Labels: labels}
}

func taskIssue(key string, deps ...string) gh.Issue {
	return issueWith(1, state.RenderBody("", state.Meta{Decision: decisionNumber, Key: key, DependsOn: deps}), "open", "", state.LabelTask)
}

func depTask(n int, key, st, reason string) gh.Issue {
	return issueWith(n, state.RenderBody("", state.Meta{Decision: decisionNumber, Key: key}), st, reason, state.LabelTask)
}

func depDecision(n int, key, st, reason string, labels ...string) gh.Issue {
	return issueWith(n, state.RenderBody("", state.Meta{Parent: decisionNumber, Key: key}), st, reason, append(labels, state.LabelDecision)...)
}

func TestReadiness(t *testing.T) {
	cases := []struct {
		name       string
		task       gh.Issue
		all        []gh.Issue
		wantReady  bool
		wantReason string
	}{
		{"no deps", taskIssue("a"), nil, true, ""},
		{"task dep completed", taskIssue("a", "b"), []gh.Issue{depTask(2, "b", "closed", "completed")}, true, ""},
		{"decision dep completed", taskIssue("a", "b"), []gh.Issue{depDecision(2, "b", "closed", "completed")}, true, ""},
		{"task dep open", taskIssue("a", "b"), []gh.Issue{depTask(2, "b", "open", "")}, false, ""},
		{"decision dep open", taskIssue("a", "b"), []gh.Issue{depDecision(2, "b", "open", "")}, false, ""},
		{"one of two open", taskIssue("a", "b", "c"), []gh.Issue{depTask(2, "b", "closed", "completed"), depTask(3, "c", "open", "")}, false, ""},
		{"blocked beats waiting", taskIssue("a", "b", "c"), []gh.Issue{depTask(2, "b", "open", ""), depTask(3, "c", "closed", "not_planned")}, false, `"c" (#3)`},
		{"closed with another reason", taskIssue("a", "b"), []gh.Issue{depTask(2, "b", "closed", "duplicate")}, false, "duplicate"},
		{"closed with no reason", taskIssue("a", "b"), []gh.Issue{depTask(2, "b", "closed", "")}, false, `"b" (#2)`},
		{"dismissed but not yet closed", taskIssue("a", "b"), []gh.Issue{depDecision(2, "b", "open", "", state.StatusDismissed)}, false, `"b" (#2)`},
		{"same key in another decision", taskIssue("a", "b"), []gh.Issue{
			closedParent(),
			issueWith(2, state.RenderBody("", state.Meta{Decision: 7, Key: "b"}), "closed", "completed", state.LabelTask),
		}, false, `"b"`},
		{"unlabelled lookalike is no dependency", taskIssue("a", "b"), []gh.Issue{
			closedParent(),
			issueWith(2, state.RenderBody("", state.Meta{Decision: decisionNumber, Key: "b"}), "closed", "completed"),
		}, false, `"b"`},
		{"missing key waits while the parent is open", taskIssue("a", "b"), []gh.Issue{issueWith(decisionNumber, "", "open", "", state.LabelDecision)}, false, ""},
		{"missing key waits if the parent can't be seen", taskIssue("a", "b"), nil, false, ""},
		{"a known problem outranks a key not spawned yet", taskIssue("a", "b", "c"), []gh.Issue{
			issueWith(decisionNumber, "", "open", "", state.LabelDecision),
			depTask(3, "c", "closed", "not_planned"),
		}, false, `"c" (#3)`},
		{"no metadata", issueWith(1, "plain", "open", "", state.LabelTask), nil, false, "metadata"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ready, reason := Readiness(tc.task, tc.all)
			if ready != tc.wantReady {
				t.Errorf("ready = %v, reason %q", ready, reason)
			}
			if (tc.wantReason == "") != (reason == "") || !strings.Contains(reason, tc.wantReason) {
				t.Errorf("reason %q, want it to contain %q", reason, tc.wantReason)
			}
		})
	}
}

func TestReadiness_DismissedDepBlocks(t *testing.T) {
	ready, reason := Readiness(taskIssue("a", "b"), []gh.Issue{depDecision(9, "b", "closed", "not_planned")})
	if ready || !strings.Contains(reason, `"b"`) || !strings.Contains(reason, "#9") {
		t.Errorf("ready %v, reason %q", ready, reason)
	}
}

func TestReadiness_MissingDepKeyBlocks(t *testing.T) {
	ready, reason := Readiness(taskIssue("a", "ghost"), []gh.Issue{closedParent(), depTask(2, "b", "closed", "completed")})
	if ready || !strings.Contains(reason, `"ghost"`) {
		t.Errorf("ready %v, reason %q", ready, reason)
	}
}

func TestTick_LostClaimRaceMovesOn(t *testing.T) {
	pf := newPoolFixture(t)
	lost := pf.addTask("lost", "backend")
	free := pf.addTask("free", "backend")
	ctx := context.Background()
	if err := pf.fake.CreateRef(ctx, state.ClaimRef("task", lost.Number), "base-sha"); err != nil {
		t.Fatal(err)
	}
	tickAndWait(t, pf.newPool(2, false))
	pf.assertExecuted(lost, 0)
	pf.assertStatus(lost.Number, state.StatusReady)
	if !pf.fake.HasRef(state.ClaimRef("task", lost.Number)) {
		t.Error("the winner's claim was deleted")
	}
	if c := pf.fake.Comments(lost.Number); len(c) != 0 {
		t.Errorf("comments %q", c)
	}
	if strings.Contains(pf.out.String(), fmt.Sprintf("#%d", lost.Number)) {
		t.Errorf("a lost race must be silent:\n%s", pf.out)
	}
	pf.assertExecuted(free, 1)
}

func TestTick_StaleListReleasesClaim(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(pf *poolFixture, n int) error
		status string
	}{
		{"closed", func(pf *poolFixture, n int) error {
			return pf.fake.CloseIssue(context.Background(), n, "not_planned")
		}, state.StatusReady},
		{"status changed", func(pf *poolFixture, n int) error {
			return pf.fake.EditLabels(context.Background(), n, []string{state.StatusBlocked}, []string{state.StatusReady})
		}, state.StatusBlocked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pf := newPoolFixture(t)
			task := pf.addTask("task", "backend")
			p := pf.newPool(2, false)
			var once sync.Once
			p.Client = &hookClient{Client: pf.fake, afterReadyList: func() {
				once.Do(func() {
					if err := tc.change(pf, task.Number); err != nil {
						t.Error(err)
					}
				})
			}}
			tickAndWait(t, p)
			pf.assertExecuted(task, 0)
			pf.assertUnclaimed(task.Number)
			pf.assertStatus(task.Number, tc.status)
		})
	}
}

func TestRecover_ReleasesOwnOrphans(t *testing.T) {
	pf := newPoolFixture(t)
	ctx := context.Background()
	claimed := func(key, status, assignee string) gh.Issue {
		t.Helper()
		iss := pf.addTask(key, "backend")
		if err := pf.fake.EditLabels(ctx, iss.Number, []string{status}, []string{state.StatusReady}); err != nil {
			t.Fatal(err)
		}
		won, err := state.Claim(ctx, pf.fake, "task", iss.Number, "main", assignee)
		if err != nil || !won {
			t.Fatalf("claim: %v %v", won, err)
		}
		return iss
	}
	// A crash between winning the claim and labelling it leaves the task ready.
	halfClaimed := func(key, assignee string) gh.Issue {
		t.Helper()
		iss := pf.addTask(key, "backend")
		won, err := state.Claim(ctx, pf.fake, "task", iss.Number, "main", assignee)
		if err != nil || !won {
			t.Fatalf("claim: %v %v", won, err)
		}
		return iss
	}
	orphans := []gh.Issue{
		claimed("claimed", state.StatusClaimed, "alice"),
		claimed("running", state.StatusRunning, "Alice"), // GitHub logins ignore case
		claimed("testing", state.StatusTesting, "alice"),
		halfClaimed("half", "alice"),
	}
	kept := []struct {
		issue  gh.Issue
		status string
	}{
		{claimed("blocked", state.StatusBlocked, "alice"), state.StatusBlocked},
		{claimed("pr-open", state.StatusPROpen, "alice"), state.StatusPROpen},
		{claimed("theirs", state.StatusRunning, "bob"), state.StatusRunning},
		{halfClaimed("their-half", "bob"), state.StatusReady},
	}

	stale := filepath.Join(pf.primary.Dir, ".gitloop", "workers", "worker-1")
	beyond := filepath.Join(pf.primary.Dir, ".gitloop", "workers", "worker-9") // concurrency was since lowered
	runGit(t, pf.primary.Dir, "worktree", "add", "-q", "--detach", stale, "HEAD")
	runGit(t, pf.primary.Dir, "worktree", "add", "-q", "--detach", beyond, "HEAD")
	unrelated := filepath.Join(pf.primary.Dir, ".gitloop", "workers", "notes")
	writeFile(t, unrelated, "keep.txt", "mine")

	p := pf.newPool(2, false)
	if err := p.Recover(ctx); err != nil {
		t.Fatal(err)
	}

	for _, iss := range orphans {
		pf.assertStatus(iss.Number, state.StatusReady)
		pf.assertUnclaimed(iss.Number)
	}
	for _, k := range kept {
		pf.assertStatus(k.issue.Number, k.status)
		if !pf.fake.HasRef(state.ClaimRef("task", k.issue.Number)) {
			t.Errorf("#%d lost its claim", k.issue.Number)
		}
		if len(pf.issue(k.issue.Number).Assignees) != 1 {
			t.Errorf("#%d lost its assignee", k.issue.Number)
		}
	}
	for _, dir := range []string{stale, beyond} {
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("stale worktree %s still there: %v", dir, err)
		}
	}
	if out := runGit(t, pf.primary.Dir, "worktree", "list", "--porcelain"); strings.Contains(out, "worker-") {
		t.Errorf("stale worktree still registered:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(unrelated, "keep.txt")); err != nil {
		t.Errorf("recover touched a directory that isn't a worker slot: %v", err)
	}

	// The released orphans really are claimable again, on p's two slots.
	tickAndWait(t, p)
	tickAndWait(t, p)
	for _, iss := range orphans {
		pf.assertExecuted(iss, 1)
	}
}

// partialLabels edits labels the way the real client does: adding, then removing
// one label at a time. Its next failures edits stop right after removing failAfter.
type partialLabels struct {
	gh.Client
	mu         sync.Mutex
	failures   int
	failAfter  string
	alwaysFail bool
}

func (c *partialLabels) EditLabels(ctx context.Context, n int, add, remove []string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.alwaysFail && c.failures == 0 {
		return errors.New("502 restoring labels")
	}
	if err := c.Client.EditLabels(ctx, n, add, nil); err != nil {
		return err
	}
	for _, label := range remove {
		if err := c.Client.EditLabels(ctx, n, nil, []string{label}); err != nil {
			return err
		}
		if c.failures > 0 && label == c.failAfter {
			c.failures--
			return errors.New("502 part way through a label edit")
		}
	}
	return nil
}

func TestTick_PartialLabelFailureRestoresReady(t *testing.T) {
	pf := newPoolFixture(t)
	task := pf.addTask("task", "backend")
	p := pf.newPool(1, false)
	p.Client = &partialLabels{Client: pf.fake, failures: 1, failAfter: state.StatusReady}
	if err := p.Tick(context.Background()); err == nil {
		t.Error("the failed label edit should surface")
	}
	p.Wait()
	pf.assertStatus(task.Number, state.StatusReady)
	pf.assertUnclaimed(task.Number)
	pf.assertExecuted(task, 0)
	if out := pf.out.String(); !strings.Contains(out, fmt.Sprintf("#%d", task.Number)) || !strings.Contains(out, "gitloop task release") {
		t.Errorf("log lacks the task and the hint:\n%s", out)
	}
	tickAndWait(t, p)
	pf.assertExecuted(task, 1)
	pf.assertStatus(task.Number, state.StatusPROpen)
}

// If the labels can't be put back, the task must stay findable: dropping the claim
// and assignee would leave a status:claimed task no Recover would ever touch.
func TestTick_FailedLabelRestoreKeepsClaimForRecover(t *testing.T) {
	pf := newPoolFixture(t)
	task := pf.addTask("task", "backend")
	p := pf.newPool(1, false)
	p.Client = &partialLabels{Client: pf.fake, failures: 1, failAfter: state.StatusReady, alwaysFail: true}
	if err := p.Tick(context.Background()); err == nil {
		t.Error("the failed label edit should surface")
	}
	p.Wait()
	pf.assertExecuted(task, 0)
	pf.assertStatus(task.Number, state.StatusClaimed)
	if !pf.fake.HasRef(state.ClaimRef("task", task.Number)) || len(pf.issue(task.Number).Assignees) != 1 {
		t.Errorf("claim dropped: %+v", pf.issue(task.Number))
	}
	if !strings.Contains(pf.out.String(), "gitloop task release") {
		t.Errorf("log lacks the hint:\n%s", pf.out)
	}

	p.Client = pf.fake
	if err := p.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	pf.assertStatus(task.Number, state.StatusReady)
	pf.assertUnclaimed(task.Number)
}

// cancelOnLabel cancels the tick's context as its first label edit begins.
type cancelOnLabel struct {
	gh.Client
	cancel context.CancelFunc
}

func (c *cancelOnLabel) EditLabels(ctx context.Context, n int, add, remove []string) error {
	c.cancel()
	return c.Client.EditLabels(ctx, n, add, remove)
}

// An interrupt arriving as a won claim is labelled must not tear the label edit.
func TestTick_InterruptDuringLabelStillFinishes(t *testing.T) {
	pf := newPoolFixture(t)
	task := pf.addTask("task", "backend")
	p := pf.newPool(1, false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.Client = &cancelOnLabel{Client: pf.fake, cancel: cancel}
	if err := p.Tick(ctx); err != nil {
		t.Errorf("tick: %v", err)
	}
	p.Wait()
	pf.assertExecuted(task, 1)
	pf.assertStatus(task.Number, state.StatusPROpen)
}

func TestRecover_RetriesAfterFailedLabel(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T) (*poolFixture, *Pool, gh.Issue) {
		t.Helper()
		pf := newPoolFixture(t)
		task := pf.addTask("task", "backend")
		if won, err := state.Claim(ctx, pf.fake, "task", task.Number, "main", "alice"); err != nil || !won {
			t.Fatalf("claim: %v %v", won, err)
		}
		if err := pf.fake.EditLabels(ctx, task.Number, []string{state.StatusRunning}, []string{state.StatusReady}); err != nil {
			t.Fatal(err)
		}
		return pf, pf.newPool(1, false), task
	}
	t.Run("label edit fails outright", func(t *testing.T) {
		pf, p, task := setup(t)
		pf.fake.FailOn("EditLabels", 0, errors.New("502"))
		if err := p.Recover(ctx); err == nil {
			t.Error("the failure must be reported")
		}
		pf.assertStatus(task.Number, state.StatusRunning)
		if len(pf.issue(task.Number).Assignees) != 1 {
			t.Error("the assignee Recover needs was cleared")
		}
		pf.fake.ClearFailure("EditLabels")
		if err := p.Recover(ctx); err != nil {
			t.Fatal(err)
		}
		pf.assertStatus(task.Number, state.StatusReady)
		pf.assertUnclaimed(task.Number)
	})
	t.Run("label edit fails part way", func(t *testing.T) {
		pf, p, task := setup(t)
		p.Client = &partialLabels{Client: pf.fake, failures: 1, failAfter: state.StatusClaimed}
		if err := p.Recover(ctx); err == nil {
			t.Error("the failure must be reported")
		}
		if err := p.Recover(ctx); err != nil {
			t.Fatal(err)
		}
		pf.assertStatus(task.Number, state.StatusReady)
		pf.assertUnclaimed(task.Number)
	})
	t.Run("clearing the assignee fails", func(t *testing.T) {
		pf, p, task := setup(t)
		pf.fake.FailOn("SetAssignees", 0, errors.New("502"))
		if err := p.Recover(ctx); err == nil {
			t.Error("the failure must be reported")
		}
		pf.assertStatus(task.Number, state.StatusReady)
		pf.fake.ClearFailure("SetAssignees")
		if err := p.Recover(ctx); err != nil {
			t.Fatal(err)
		}
		pf.assertUnclaimed(task.Number)
	})
	t.Run("deleting the ref fails", func(t *testing.T) {
		pf, p, task := setup(t)
		pf.fake.FailOn("DeleteRef", 0, errors.New("502"))
		err := p.Recover(ctx)
		if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("gitloop task release %d", task.Number)) {
			t.Errorf("err %v, want the release hint", err)
		}
		pf.fake.ClearFailure("DeleteRef")
		if _, err := ReleaseTask(ctx, pf.fake, pf.repo, task.Number); err != nil {
			t.Fatal(err)
		}
		pf.assertUnclaimed(task.Number)
	})
}

func TestRecover_SkipsSlotsInUse(t *testing.T) {
	pf := newPoolFixture(t)
	pf.addTask("task", "backend")
	p := pf.newPool(1, true)
	tick(t, p)
	waitFor(t, "the agent to start", func() bool { return len(pf.executions()) == 1 })
	if err := p.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(pf.primary.Dir, ".gitloop", "workers", "worker-1")); err != nil {
		t.Errorf("recover removed a live worktree: %v", err)
	}
	pf.openGate()
	p.Wait()
}

func runPool(ctx context.Context, p *Pool) <-chan error {
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx) }()
	return done
}

func TestRun_FirstCancelWaits(t *testing.T) {
	pf := newPoolFixture(t)
	running := pf.addTask("running", "backend")
	p := pf.newPool(2, true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runPool(ctx, p)
	waitFor(t, "the agent to start", func() bool { return len(pf.executions()) == 1 })

	cancel()
	late := pf.addTask("late", "backend") // a slot is free, but claiming has stopped
	select {
	case err := <-done:
		t.Fatalf("Run returned with a worker busy: %v", err)
	case <-time.After(150 * time.Millisecond):
	}

	pf.openGate()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
	pf.assertStatus(running.Number, state.StatusPROpen)
	pf.assertExecuted(running, 1)
	pf.assertExecuted(late, 0)
	pf.assertStatus(late.Number, state.StatusReady)
	pf.assertUnclaimed(late.Number)
}

func TestRun_SecondCancelReleases(t *testing.T) {
	pf := newPoolFixture(t)
	task := pf.addTask("task", "backend")
	p := pf.newPool(1, true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runPool(ctx, p)
	waitFor(t, "the agent to start", func() bool {
		_, err := os.Stat(pf.pidFile)
		return err == nil && len(pf.executions()) == 1
	})
	waitFor(t, "the pid to be written", func() bool {
		data, _ := os.ReadFile(pf.pidFile)
		return strings.HasSuffix(string(data), "\n")
	})
	pid := readPID(t, pf.pidFile)

	cancel()
	p.ForceStop() // the gate never opens, so only this can end the worker

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("Run did not return after the hard stop")
	}
	assertEventuallyDead(t, pid)
	pf.assertStatus(task.Number, state.StatusReady)
	pf.assertUnclaimed(task.Number)
	comments := pf.fake.Comments(task.Number)
	if len(comments) != 2 || !strings.Contains(comments[1], "returned to the pool") {
		t.Errorf("comments %q", comments)
	}
	if _, err := os.Lstat(filepath.Join(pf.primary.Dir, ".gitloop", "workers", "worker-1")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("worktree left behind: %v", err)
	}
}

// A hard stop that arrives after the PR was opened must not undo a finished task.
func TestForceStop_LeavesFinishedTaskAlone(t *testing.T) {
	pf := newPoolFixture(t)
	task := pf.addTask("task", "backend")
	p := pf.newPool(1, false)
	p.Client = &hookClient{Client: pf.fake, afterCreatePR: p.ForceStop}
	tickAndWait(t, p)
	pf.assertStatus(task.Number, state.StatusPROpen)
	if !pf.fake.HasRef(state.ClaimRef("task", task.Number)) {
		t.Error("a task with an open PR lost its claim")
	}
	if c := pf.fake.Comments(task.Number); len(c) != 0 {
		t.Errorf("comments %q", c)
	}
}

func TestForceStop_StopsClaiming(t *testing.T) {
	pf := newPoolFixture(t)
	task := pf.addTask("task", "backend")
	p := pf.newPool(1, false)
	p.ForceStop()
	_ = p.Tick(context.Background())
	p.Wait()
	pf.assertExecuted(task, 0)
	pf.assertStatus(task.Number, state.StatusReady)
	pf.assertUnclaimed(task.Number)
}

func TestListener_AnnouncesOnce(t *testing.T) {
	pf := newPoolFixture(t)
	ctx := context.Background()
	newDecision := func(title, domain, body string, labels ...string) gh.Issue {
		t.Helper()
		iss, err := pf.fake.CreateIssue(ctx, gh.NewIssue{
			Title: title, Body: body,
			Labels: append(labels, state.LabelDecision, state.DomainLabel(domain)),
		})
		if err != nil {
			t.Fatal(err)
		}
		return iss
	}
	plain := newDecision("Pick a queue", "backend", "ctx", state.StatusOpen)
	delegated := newDecision("Pick a schema", "backend", state.RenderBody("ctx", state.Meta{Parent: decisionNumber, Key: "schema"}), state.StatusOpen)
	newDecision("Pick a colour", "frontend", "ctx", state.StatusOpen)
	newDecision("Already taken", "backend", "ctx", state.StatusInProgress)

	p := pf.newPool(2, false)
	tickAndWait(t, p)
	tickAndWait(t, p)

	out := pf.out.String()
	if got := strings.Count(out, "Pick a queue"); got != 1 {
		t.Errorf("announced %d times:\n%s", got, out)
	}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if _, err := time.Parse(logTimeFormat, line[:len(logTimeFormat)]); err != nil {
			t.Errorf("line isn't timestamped: %q", line)
		}
		switch {
		case strings.Contains(line, "Pick a queue"):
			if !strings.Contains(line, fmt.Sprintf("#%d", plain.Number)) || !strings.Contains(line, "backend") || strings.Contains(line, "Delegated") {
				t.Errorf("line %q", line)
			}
		case strings.Contains(line, "Pick a schema"):
			if !strings.Contains(line, fmt.Sprintf("#%d", delegated.Number)) || !strings.Contains(line, "Delegated from #42") {
				t.Errorf("line %q", line)
			}
		}
	}
	for _, absent := range []string{"Pick a colour", "Already taken"} {
		if strings.Contains(out, absent) {
			t.Errorf("announced %q:\n%s", absent, out)
		}
	}

	later := newDecision("Pick a cache", "backend", "ctx", state.StatusOpen)
	tickAndWait(t, p)
	if !strings.Contains(pf.out.String(), fmt.Sprintf("#%d", later.Number)) {
		t.Errorf("new decision not announced:\n%s", pf.out)
	}
	if got := strings.Count(pf.out.String(), "Pick a queue"); got != 1 {
		t.Errorf("announced %d times after a later tick", got)
	}
}

func TestPool_PollErrorDoesNotExit(t *testing.T) {
	pf := newPoolFixture(t)
	task := pf.addTask("task", "backend")
	pf.fake.FailOn("ListIssues", 0, errors.New("502 bad gateway"))
	p := pf.newPool(1, false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runPool(ctx, p)
	waitFor(t, "the failure to be logged", func() bool { return strings.Contains(pf.out.String(), "502 bad gateway") })
	select {
	case err := <-done:
		t.Fatalf("Run exited on a transient error: %v", err)
	default:
	}
	pf.fake.ClearFailure("ListIssues")
	waitFor(t, "the task to run after recovery", func() bool {
		return slices.Contains(pf.issue(task.Number).Labels, state.StatusPROpen)
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
}

// hungClient never answers the first ListIssues call until its context ends.
type hungClient struct {
	gh.Client
	once sync.Once
}

func (c *hungClient) ListIssues(ctx context.Context, labels []string, st string) ([]gh.Issue, error) {
	hung := false
	c.once.Do(func() { hung = true })
	if hung {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return c.Client.ListIssues(ctx, labels, st)
}

func TestPool_HungRequestDoesNotFreezePolling(t *testing.T) {
	pf := newPoolFixture(t)
	task := pf.addTask("task", "backend")
	p := pf.newPool(1, false)
	p.Client = &hungClient{Client: pf.fake}
	p.tickTimeout = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runPool(ctx, p)
	waitFor(t, "polling to resume", func() bool { return !slices.Contains(pf.issue(task.Number).Labels, state.StatusReady) })
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
	pf.assertStatus(task.Number, state.StatusPROpen)
}

// A worker outlives the tick that started it, and a first cancel must let it finish.
func TestTick_ContextDoesNotReachWorkers(t *testing.T) {
	pf := newPoolFixture(t)
	task := pf.addTask("task", "backend")
	p := pf.newPool(1, true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := p.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	cancel()
	waitFor(t, "the agent to start", func() bool { return len(pf.executions()) == 1 })
	pf.openGate()
	p.Wait()
	pf.assertStatus(task.Number, state.StatusPROpen)
}

// Failing to comment must not leave a panicked task labelled as if it were running.
func TestPool_WorkerPanicBlocksEvenIfCommentFails(t *testing.T) {
	pf := newPoolFixture(t)
	task := pf.addTask("task", "backend")
	p := pf.newPool(1, false)
	p.Client = &hookClient{Client: pf.fake, getIssue: func(n int) {
		if n == decisionNumber {
			pf.fake.FailOn("Comment", 0, nil)
			panic("boom")
		}
	}}
	tickAndWait(t, p)
	pf.assertStatus(task.Number, state.StatusBlocked)
}

func TestPool_WorkerPanicBlocksTaskAndFreesSlot(t *testing.T) {
	pf := newPoolFixture(t)
	first := pf.addTask("first", "backend")
	second := pf.addTask("second", "backend")
	p := pf.newPool(1, false)
	// Reading the decision happens only inside Execute.
	p.Client = &hookClient{Client: pf.fake, getIssue: func(n int) {
		if n == decisionNumber {
			panic("boom in a worker")
		}
	}}
	tickAndWait(t, p)
	pf.assertStatus(first.Number, state.StatusBlocked)
	pf.assertStatus(second.Number, state.StatusReady)
	comments := pf.fake.Comments(first.Number)
	if len(comments) != 1 || !strings.Contains(comments[0], "boom in a worker") || !strings.Contains(comments[0], "task release") {
		t.Errorf("comments %q", comments)
	}
	if !strings.Contains(pf.out.String(), "boom in a worker") {
		t.Errorf("panic not logged:\n%s", pf.out)
	}

	p.Client = pf.fake
	tickAndWait(t, p)
	pf.assertStatus(second.Number, state.StatusPROpen)
}

// runToCompletion ticks the pools together until every task has left the queue.
func runToCompletion(t *testing.T, pf *poolFixture, tasks []gh.Issue, pools ...*Pool) {
	t.Helper()
	waitFor(t, "every task to finish", func() bool {
		start := make(chan struct{})
		var wg sync.WaitGroup
		for _, p := range pools {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if err := p.Tick(context.Background()); err != nil {
					t.Errorf("tick: %v", err)
				}
				p.Wait()
			}()
		}
		close(start)
		wg.Wait()
		return !slices.ContainsFunc(tasks, func(iss gh.Issue) bool {
			return slices.Contains(pf.issue(iss.Number).Labels, state.StatusReady)
		})
	})
}

func TestTwoPools_NeverDoubleExecute(t *testing.T) {
	pf := newPoolFixture(t)
	var tasks []gh.Issue
	for i := range 6 {
		tasks = append(tasks, pf.addTask(fmt.Sprintf("t%d", i), "backend"))
	}
	second := filepath.Join(t.TempDir(), "second")
	runGit(t, pf.primary.Dir, "clone", "-q", pf.origin, second)

	a := pf.newPool(6, false)
	b := pf.newPool(6, false)
	b.Git = gitx.Repo{Dir: second}
	b.Login = "bob"
	runToCompletion(t, pf, tasks, a, b)

	for _, task := range tasks {
		pf.assertExecuted(task, 1)
		pf.assertStatus(task.Number, state.StatusPROpen)
	}
}

// Parallel fetches and pushes into one repo contend on git's ref locks, so each
// task must reach a PR with no lock failure. A worker's push updates a tracking
// ref that another worker's fetch also writes.
func TestPool_ParallelWorkersHitNoGitLocks(t *testing.T) {
	pf := newPoolFixture(t)
	var tasks []gh.Issue
	for i := range 12 {
		tasks = append(tasks, pf.addTask(fmt.Sprintf("t%d", i), "backend"))
	}
	p := pf.newPool(6, false)
	runToCompletion(t, pf, tasks, p)
	for _, task := range tasks {
		pf.assertExecuted(task, 1)
		pf.assertStatus(task.Number, state.StatusPROpen)
		if c := pf.fake.Comments(task.Number); len(c) != 0 {
			t.Errorf("#%d: %q", task.Number, c)
		}
	}
}

// The window where a push and a fetch both write one tracking ref is too narrow to
// hit reliably, so this checks the lock itself, with a hook holding the push open.
func TestPool_PushHoldsFetchLock(t *testing.T) {
	pf := newPoolFixture(t)
	task := pf.addTask("task", "backend")
	started := filepath.Join(filepath.Dir(pf.gate), "pushing")
	hook := fmt.Sprintf("#!/bin/sh\ntouch %q\nwhile [ ! -e %q ]; do sleep 0.02; done\n", started, pf.gate)
	hookPath := filepath.Join(pf.primary.Dir, ".git", "hooks", "pre-push")
	if err := os.WriteFile(hookPath, []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	p := pf.newPool(1, false)
	tick(t, p)
	waitFor(t, "the push to start", func() bool {
		_, err := os.Stat(started)
		return err == nil
	})
	if fetchMu.TryLock() {
		fetchMu.Unlock()
		t.Error("fetchMu is free during a push")
	}
	pf.openGate()
	p.Wait()
	pf.assertStatus(task.Number, state.StatusPROpen)
}

func TestReleaseTask(t *testing.T) {
	ctx := context.Background()
	t.Run("force-releases another user's running task", func(t *testing.T) {
		pf := newPoolFixture(t)
		task := pf.addTask("task", "backend")
		if _, err := state.Claim(ctx, pf.fake, "task", task.Number, "main", "bob"); err != nil {
			t.Fatal(err)
		}
		if err := pf.fake.EditLabels(ctx, task.Number, []string{state.StatusRunning}, []string{state.StatusReady}); err != nil {
			t.Fatal(err)
		}
		res, err := ReleaseTask(ctx, pf.fake, pf.repo, task.Number)
		if err != nil {
			t.Fatal(err)
		}
		pf.assertStatus(task.Number, state.StatusReady)
		pf.assertUnclaimed(task.Number)
		if !slices.Equal(res.Assignees, []string{"bob"}) || !slices.Equal(res.Statuses, []string{state.StatusRunning}) {
			t.Errorf("result %+v", res)
		}
		if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "may still be working") {
			t.Errorf("warnings %q", res.Warnings)
		}
	})
	t.Run("re-queues a blocked task, which then runs", func(t *testing.T) {
		pf := newPoolFixture(t)
		task := pf.addTask("task", "backend")
		if _, err := state.Claim(ctx, pf.fake, "task", task.Number, "main", "alice"); err != nil {
			t.Fatal(err)
		}
		if err := pf.fake.EditLabels(ctx, task.Number, []string{state.StatusBlocked}, []string{state.StatusReady}); err != nil {
			t.Fatal(err)
		}
		res, err := ReleaseTask(ctx, pf.fake, pf.repo, task.Number)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Warnings) != 0 {
			t.Errorf("warnings %q", res.Warnings)
		}
		tickAndWait(t, pf.newPool(1, false))
		pf.assertExecuted(task, 1)
	})
	t.Run("warns about an open PR but still releases", func(t *testing.T) {
		pf := newPoolFixture(t)
		task := pf.addTask("task", "backend")
		tickAndWait(t, pf.newPool(1, false))
		pr, err := pf.fake.FindPRByHead(ctx, BranchName(decisionNumber, task.Number, task.Title))
		if err != nil || pr == nil {
			t.Fatalf("no PR: %v", err)
		}
		res, err := ReleaseTask(ctx, pf.fake, pf.repo, task.Number)
		if err != nil {
			t.Fatal(err)
		}
		pf.assertStatus(task.Number, state.StatusReady)
		pf.assertUnclaimed(task.Number)
		if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], fmt.Sprintf("#%d", pr.Number)) {
			t.Errorf("warnings %q", res.Warnings)
		}
	})
	t.Run("finds the PR by the plan's title after the issue is renamed", func(t *testing.T) {
		pf := newPoolFixture(t)
		task := pf.addIssue("task", "backend")
		pf.plan.SpawnedTasks = []plan.Task{{Key: "task", Domain: "backend", Title: "The plan's title", AllowedPaths: []string{"db/**"}, Merge: plan.MergeReview}}
		pf.publish()
		if _, err := pf.fake.CreatePR(ctx, gh.NewPR{Title: "x", Head: BranchName(decisionNumber, task.Number, "The plan's title"), Base: "main"}); err != nil {
			t.Fatal(err)
		}
		res, err := ReleaseTask(ctx, pf.fake, pf.repo, task.Number)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Warnings) != 1 {
			t.Errorf("warnings %q", res.Warnings)
		}
	})
	t.Run("still releases when the PR check fails", func(t *testing.T) {
		pf := newPoolFixture(t)
		task := pf.addTask("task", "backend")
		pf.fake.FailOn("FindPRByHead", 0, errors.New("502"))
		res, err := ReleaseTask(ctx, pf.fake, pf.repo, task.Number)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "502") {
			t.Errorf("warnings %q", res.Warnings)
		}
	})
	t.Run("refuses a closed issue", func(t *testing.T) {
		pf := newPoolFixture(t)
		task := pf.addTask("task", "backend")
		if err := pf.fake.CloseIssue(ctx, task.Number, "completed"); err != nil {
			t.Fatal(err)
		}
		if _, err := ReleaseTask(ctx, pf.fake, pf.repo, task.Number); err == nil || !strings.Contains(err.Error(), "closed") {
			t.Errorf("err %v", err)
		}
		pf.assertStatus(task.Number, state.StatusReady)
	})
	t.Run("refuses a decision", func(t *testing.T) {
		pf := newPoolFixture(t)
		d := pf.addDelegated("gate", "backend")
		if _, err := ReleaseTask(ctx, pf.fake, pf.repo, d.Number); err == nil || !strings.Contains(err.Error(), "not a task") {
			t.Errorf("err %v", err)
		}
	})
}

// A plan is valid by the base branch's config, as spawn and the audit judge it. A
// checkout that hasn't pulled a newly added domain must not block its task.
func TestTick_ValidatesPlanAgainstBaseBranchDomains(t *testing.T) {
	pf := newPoolFixture(t)
	task := pf.addTask("task", "backend")
	pf.addDelegated("warehouse", "data")
	pf.fake.SetFile("main", ".gitloop/config.yml", []byte("domains:\n  backend:\n    users: [alice]\n  data:\n    users: [dana]\n"))
	p := pf.newPool(2, false)
	tickAndWait(t, p)
	pf.assertExecuted(task, 1)
	pf.assertStatus(task.Number, state.StatusPROpen)
}

// Without a usable config on base there is nothing newer to go by, so the checkout's
// is used. That still blocks a domain neither knows, and the audit fails such a PR.
func TestTick_FallsBackToCheckoutDomains(t *testing.T) {
	for name, seed := range map[string]func(*gh.Fake){
		"missing": func(*gh.Fake) {},
		"invalid": func(f *gh.Fake) { f.SetFile("main", ".gitloop/config.yml", []byte("nonsense: [")) },
		"symlink": func(f *gh.Fake) { f.SetSymlink("main", ".gitloop/config.yml") },
	} {
		t.Run(name, func(t *testing.T) {
			pf := newPoolFixture(t)
			task := pf.addTask("task", "backend")
			pf.addDelegated("warehouse", "data")
			seed(pf.fake)
			p := pf.newPool(2, false)
			tickAndWait(t, p)
			pf.assertExecuted(task, 0)
			pf.assertStatus(task.Number, state.StatusBlocked)
			if c := pf.fake.Comments(task.Number); len(c) != 1 || !strings.Contains(c[0], `unknown domain "data"`) {
				t.Errorf("comments %q", c)
			}
		})
	}
}
