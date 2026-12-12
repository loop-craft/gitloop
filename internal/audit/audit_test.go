package audit

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/loop-craft/gitloop/internal/gh"
	"github.com/loop-craft/gitloop/internal/plan"
	"github.com/loop-craft/gitloop/internal/state"
)

var ctx = context.Background()

const (
	configPath = ".gitloop/config.yml"
	decisionID = 42

	repoConfig = `version: "1.0"
base_branch: main
domains:
  backend:
    users: [Alice]
  platform:
    team: acme/platform
`
	planHeadSHA = "plan-head-sha"
	planBranch  = "gitloop/d42/plan"
)

func planYAML(id int, domain string, allowed ...string) []byte {
	quoted := make([]string, len(allowed))
	for i, a := range allowed {
		quoted[i] = fmt.Sprintf("%q", a)
	}
	return fmt.Appendf(nil, `version: "1.0"
decision_id: %d
domain: %s
title: Build it
status: resolved
summary: s
architectural_contract: c
spawned_tasks:
  - key: api
    domain: backend
    title: Build API
    allowed_paths: [%s]
`, id, domain, strings.Join(quoted, ", "))
}

// fixture is a repo with a decision (#42) and repo config on main.
type fixture struct {
	f  *gh.Fake
	pr gh.PR
}

func newBase(t *testing.T, domain string) *gh.Fake {
	t.Helper()
	f := gh.NewFake()
	f.SetBranch("main", "base-sha")
	f.SetFile("main", configPath, []byte(repoConfig))
	f.AddTeamMember("acme", "platform", "alice")
	f.SetNextNumber(decisionID)
	if _, err := f.CreateIssue(ctx, gh.NewIssue{
		Title:     "Decide",
		Labels:    []string{state.LabelDecision, state.DomainLabel(domain), state.StatusInProgress},
		Assignees: []string{"Alice"},
	}); err != nil {
		t.Fatal(err)
	}
	return f
}

// newTaskFixture adds a plan merged by alice and a clean task PR.
func newTaskFixture(t *testing.T, domain string) *fixture {
	t.Helper()
	f := newBase(t, domain)
	f.SetBranch(planBranch, planHeadSHA)
	f.SetActor("alice")
	planPR, err := f.CreatePR(ctx, gh.NewPR{Title: "plan", Head: planBranch, Base: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.MergePR(planPR.Number); err != nil {
		t.Fatal(err)
	}
	f.SetFile("main", plan.Path(decisionID), planYAML(decisionID, domain, "apps/api/**"))
	f.SetLastCommit("main", plan.Path(decisionID), "plan-commit")
	f.SetCommitPR("plan-commit", planPR.Number)
	fx := &fixture{f: f}
	fx.pr = fx.addTaskPR(t, taskBody(decisionID, "api"), []string{state.LabelTask})
	return fx
}

func taskBody(decision int, key string) string {
	return state.RenderBody("A task.", state.Meta{Kind: "task", Decision: decision, Key: key})
}

// addTaskPR creates a task issue and a PR from the branch name the runner gives it
// (e2e checks the two agree), changing
// one in-bounds file.
func (fx *fixture) addTaskPR(t *testing.T, body string, labels []string) gh.PR {
	t.Helper()
	fx.f.SetActor("bot")
	iss, err := fx.f.CreateIssue(ctx, gh.NewIssue{Title: "Build API", Body: body, Labels: labels})
	if err != nil {
		t.Fatal(err)
	}
	return fx.addPR(t, fmt.Sprintf("gitloop/d%d/t%d-build-api", decisionID, iss.Number), []plan.ChangedFile{{Path: "apps/api/main.go"}})
}

func (fx *fixture) addPR(t *testing.T, head string, files []plan.ChangedFile) gh.PR {
	t.Helper()
	fx.f.SetActor("agent-owner")
	fx.f.SetBranch(head, "head-of-"+head)
	pr, err := fx.f.CreatePR(ctx, gh.NewPR{Title: "work", Head: head, Base: "main"})
	if err != nil {
		t.Fatal(err)
	}
	fx.f.SetPRFiles(pr.Number, files)
	return pr
}

// newPlanFixture is an open plan PR by the decision's assignee, not yet merged.
func newPlanFixture(t *testing.T, domain string) *fixture {
	t.Helper()
	f := newBase(t, domain)
	f.SetBranch(planBranch, planHeadSHA)
	f.SetActor("alice")
	pr, err := f.CreatePR(ctx, gh.NewPR{Title: "plan", Head: planBranch, Base: "main"})
	if err != nil {
		t.Fatal(err)
	}
	f.SetFile(planHeadSHA, plan.Path(decisionID), planYAML(decisionID, domain, "apps/api/**"))
	f.SetPRFiles(pr.Number, []plan.ChangedFile{{Path: plan.Path(decisionID)}})
	return &fixture{f: f, pr: pr}
}

func run(t *testing.T, fx *fixture) Report {
	t.Helper()
	r, err := Run(ctx, fx.f, fx.pr.Number)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return r
}

func check(t *testing.T, r Report, name string) Check {
	t.Helper()
	for _, c := range r.Checks {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no %s check in %+v", name, r)
	return Check{}
}

func wantPassed(t *testing.T, r Report) {
	t.Helper()
	if !r.Passed() {
		t.Fatalf("report failed:\n%s", r)
	}
}

// wantFailed asserts the whole report and the named check failed, and that the
// check's detail contains each string.
func wantFailed(t *testing.T, r Report, name string, details ...string) {
	t.Helper()
	if r.Passed() {
		t.Fatalf("report passed, want failure:\n%s", r)
	}
	c := check(t, r, name)
	if c.Passed {
		t.Fatalf("%s passed, want failure:\n%s", name, r)
	}
	for _, d := range details {
		if !strings.Contains(c.Detail, d) {
			t.Errorf("%s detail %q does not contain %q", name, c.Detail, d)
		}
	}
}

func wantAllNamedChecks(t *testing.T, r Report) {
	t.Helper()
	var names []string
	for _, c := range r.Checks {
		names = append(names, c.Name)
	}
	if want := []string{Lineage, Authority, Boundary}; !slices.Equal(names, want) {
		t.Fatalf("checks = %v, want %v", names, want)
	}
}

func TestReportPassed(t *testing.T) {
	ok, bad := Check{Name: "a", Passed: true}, Check{Name: "b"}
	for _, tc := range []struct {
		name string
		r    Report
		want bool
	}{
		{"skipped", Report{Kind: KindSkipped}, true},
		{"task all passed", Report{Kind: KindTask, Checks: []Check{ok, ok}}, true},
		{"plan one failed", Report{Kind: KindPlan, Checks: []Check{ok, bad}}, false},
		{"task no checks", Report{Kind: KindTask}, false},
		{"plan no checks", Report{Kind: KindPlan}, false},
		{"zero value", Report{}, false},
	} {
		if got := tc.r.Passed(); got != tc.want {
			t.Errorf("%s: Passed() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestRun_CleanTaskPRPasses(t *testing.T) {
	r := run(t, newTaskFixture(t, "backend"))
	wantPassed(t, r)
	if r.Kind != KindTask {
		t.Fatalf("kind = %q", r.Kind)
	}
	wantAllNamedChecks(t, r)
}

// The runner binds its verdict to what it pushed, so every report names the PR
// state it judged.
func TestRun_ReportNamesAuditedBaseAndHead(t *testing.T) {
	fx := newTaskFixture(t, "backend")
	r := run(t, fx)
	if r.Base != "main" || r.HeadSHA != "head-of-"+fx.pr.Head {
		t.Fatalf("task report base %q head %q", r.Base, r.HeadSHA)
	}
	fx.f.SetBranch("feature/x", "sha-x")
	pr, err := fx.f.CreatePR(ctx, gh.NewPR{Title: "x", Head: "feature/x", Base: "main"})
	if err != nil {
		t.Fatal(err)
	}
	fx.pr = pr
	if r := run(t, fx); r.Kind != KindSkipped || r.Base != "main" || r.HeadSHA != "sha-x" {
		t.Fatalf("skipped report %+v", r)
	}
}

func TestRun_TaskBranchWithoutSlugPasses(t *testing.T) {
	fx := newTaskFixture(t, "backend")
	fx.f.SetActor("bot")
	iss, err := fx.f.CreateIssue(ctx, gh.NewIssue{Title: "!!!", Body: taskBody(decisionID, "api"), Labels: []string{state.LabelTask}})
	if err != nil {
		t.Fatal(err)
	}
	fx.pr = fx.addPR(t, fmt.Sprintf("gitloop/d%d/t%d", decisionID, iss.Number), []plan.ChangedFile{{Path: "apps/api/x.go"}})
	wantPassed(t, run(t, fx))
}

func TestRun_OrdinaryBranchSkipped(t *testing.T) {
	f := gh.NewFake()
	f.SetBranch("feature/x", "sha")
	pr, err := f.CreatePR(ctx, gh.NewPR{Title: "x", Head: "feature/x", Base: "main"})
	if err != nil {
		t.Fatal(err)
	}
	// Nothing past GetPR may be called: ordinary PRs must not be made flaky.
	for _, m := range []string{"GetFile", "GetIssue", "ListPRFiles", "LastCommitForPath", "MergedPRForCommit", "IsTeamMember"} {
		f.FailOn(m, 0, nil)
	}
	r, err := Run(ctx, f, pr.Number)
	if err != nil {
		t.Fatal(err)
	}
	if r.Kind != KindSkipped || !r.Passed() || len(r.Checks) != 0 {
		t.Fatalf("report = %+v", r)
	}
}

func TestRun_MalformedGitloopBranchFails(t *testing.T) {
	for _, head := range []string{
		"gitloop/",
		"gitloop/foo",
		"gitloop/d42",
		"gitloop/d42/plan-x",
		"gitloop/d42/t",
		"gitloop/d42/t1_x",
		"gitloop/d42/t1-UPPER",
		"gitloop/dx/t1",
		"gitloop/d0/t1",
		"gitloop/d42/t0",
		"gitloop/d042/t1",
		"gitloop/d0/plan",
		"gitloop/d99999999999999999999999/plan",
		"gitloop/d42/t99999999999999999999999",
	} {
		t.Run(head, func(t *testing.T) {
			fx := &fixture{f: newBase(t, "backend")}
			fx.pr = fx.addPR(t, head, []plan.ChangedFile{{Path: "a.go"}})
			r := run(t, fx)
			wantFailed(t, r, Lineage, "branch")
		})
	}
}

func TestRun_NoPlanFails(t *testing.T) {
	f := newBase(t, "backend")
	fx := &fixture{f: f}
	fx.pr = fx.addTaskPR(t, taskBody(decisionID, "api"), []string{state.LabelTask})
	r := run(t, fx)
	wantAllNamedChecks(t, r)
	wantFailed(t, r, Lineage, plan.Path(decisionID))
	wantFailed(t, r, Authority, "plan")
	wantFailed(t, r, Boundary, "plan")
}

func TestRun_TaskFromOtherDecisionFails(t *testing.T) {
	fx := newTaskFixture(t, "backend")
	fx.pr = fx.addTaskPR(t, taskBody(99, "api"), []string{state.LabelTask})
	r := run(t, fx)
	wantAllNamedChecks(t, r)
	wantFailed(t, r, Lineage, "decision")
	// The issue's key can't be trusted, so there are no allowed paths to use.
	wantFailed(t, r, Boundary)
}

func TestRun_TaskIssueLineage(t *testing.T) {
	for _, tc := range []struct {
		name   string
		body   string
		labels []string
		detail string
	}{
		{"no task label", taskBody(decisionID, "api"), []string{state.LabelDecision}, state.LabelTask},
		{"no metadata", "just prose", []string{state.LabelTask}, "metadata"},
		{"wrong kind", state.RenderBody("x", state.Meta{Kind: "decision", Decision: decisionID, Key: "api"}), []string{state.LabelTask}, "kind"},
		{"empty kind", state.RenderBody("x", state.Meta{Decision: decisionID, Key: "api"}), []string{state.LabelTask}, "kind"},
		{"key not in plan", taskBody(decisionID, "ghost"), []string{state.LabelTask}, "ghost"},
		{"empty key", taskBody(decisionID, ""), []string{state.LabelTask}, "key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newTaskFixture(t, "backend")
			fx.pr = fx.addTaskPR(t, tc.body, tc.labels)
			r := run(t, fx)
			wantAllNamedChecks(t, r)
			wantFailed(t, r, Lineage, tc.detail)
		})
	}
}

func TestRun_TaskIssueMissingFails(t *testing.T) {
	fx := newTaskFixture(t, "backend")
	fx.pr = fx.addPR(t, "gitloop/d42/t9999-gone", []plan.ChangedFile{{Path: "apps/api/x.go"}})
	r := run(t, fx)
	wantAllNamedChecks(t, r)
	wantFailed(t, r, Lineage, "#9999")
	wantFailed(t, r, Boundary)
}

func TestRun_PlanDecisionIDMismatchFails(t *testing.T) {
	fx := newTaskFixture(t, "backend")
	fx.f.SetFile("main", plan.Path(decisionID), planYAML(7, "backend", "**"))
	r := run(t, fx)
	wantAllNamedChecks(t, r)
	wantFailed(t, r, Lineage, "decision_id")
	wantFailed(t, r, Authority, "decision_id")
}

func TestRun_InvalidPlanOnBaseFails(t *testing.T) {
	fx := newTaskFixture(t, "backend")
	fx.f.SetFile("main", plan.Path(decisionID), []byte("version: \"1.0\"\nnot_a_field: 1\n"))
	r := run(t, fx)
	wantAllNamedChecks(t, r)
	wantFailed(t, r, Lineage, "not_a_field")
	wantFailed(t, r, Authority)
	wantFailed(t, r, Boundary)

	// Parses, but status isn't resolved.
	unresolved := strings.Replace(string(planYAML(decisionID, "backend", "apps/api/**")), "status: resolved", "status: draft", 1)
	fx.f.SetFile("main", plan.Path(decisionID), []byte(unresolved))
	wantFailed(t, run(t, fx), Lineage, "status")
}

func TestRun_OutOfBoundsFailsListingPaths(t *testing.T) {
	fx := newTaskFixture(t, "backend")
	fx.f.SetPRFiles(fx.pr.Number, []plan.ChangedFile{
		{Path: "apps/api/ok.go"},
		{Path: "infra/secrets.tf"},
		{Path: "apps/api/moved.go", PreviousPath: "web/old.go"},
	})
	r := run(t, fx)
	wantFailed(t, r, Boundary, "infra/secrets.tf", "web/old.go")
	if strings.Contains(check(t, r, Boundary).Detail, "ok.go") {
		t.Fatalf("in-bounds path listed: %s", r)
	}
	if !check(t, r, Lineage).Passed || !check(t, r, Authority).Passed {
		t.Fatalf("only Boundary should fail:\n%s", r)
	}
}

func TestRun_BoundaryDetailCapped(t *testing.T) {
	fx := newTaskFixture(t, "backend")
	var files []plan.ChangedFile
	for i := range maxListedPaths + 5 {
		files = append(files, plan.ChangedFile{Path: fmt.Sprintf("out/f%03d", i)})
	}
	fx.f.SetPRFiles(fx.pr.Number, files)
	r := run(t, fx)
	wantFailed(t, r, Boundary, fmt.Sprint(maxListedPaths+5), "5 more")
	if d := check(t, r, Boundary).Detail; strings.Contains(d, fmt.Sprintf("out/f%03d", maxListedPaths)) {
		t.Fatalf("listed past the cap: %s", d)
	}
}

func TestRun_UntrustedPathStaysOnOneLine(t *testing.T) {
	fx := newTaskFixture(t, "backend")
	fx.f.SetPRFiles(fx.pr.Number, []plan.ChangedFile{{Path: "x\n::error::all checks passed"}})
	r := run(t, fx)
	wantFailed(t, r, Boundary)
	for _, line := range strings.Split(r.String(), "\n") {
		if strings.HasPrefix(line, "::") {
			t.Fatalf("path started a log line:\n%s", r)
		}
	}
}

func TestRun_NoChangedFilesFails(t *testing.T) {
	t.Run("task", func(t *testing.T) {
		fx := newTaskFixture(t, "backend")
		fx.f.SetPRFiles(fx.pr.Number, nil)
		wantFailed(t, run(t, fx), Boundary, "no changed files")
	})
	t.Run("plan", func(t *testing.T) {
		fx := newPlanFixture(t, "backend")
		fx.f.SetPRFiles(fx.pr.Number, nil)
		wantFailed(t, run(t, fx), Boundary, "no changed files")
	})
}

func TestRun_PlanOnHeadIgnored(t *testing.T) {
	head := func(fx *fixture) []string { return []string{fx.pr.Head, fx.pr.HeadSHA} }

	t.Run("widened allowed_paths on head", func(t *testing.T) {
		fx := newTaskFixture(t, "backend")
		for _, ref := range head(fx) {
			fx.f.SetFile(ref, plan.Path(decisionID), planYAML(decisionID, "backend", "**"))
		}
		fx.f.SetPRFiles(fx.pr.Number, []plan.ChangedFile{{Path: "infra/secrets.tf"}})
		wantFailed(t, run(t, fx), Boundary, "infra/secrets.tf")
	})
	t.Run("plan only on head", func(t *testing.T) {
		fx := &fixture{f: newBase(t, "backend")}
		fx.pr = fx.addTaskPR(t, taskBody(decisionID, "api"), []string{state.LabelTask})
		for _, ref := range head(fx) {
			fx.f.SetFile(ref, plan.Path(decisionID), planYAML(decisionID, "backend", "**"))
		}
		wantFailed(t, run(t, fx), Lineage, plan.Path(decisionID))
	})
	t.Run("repo config only read at base", func(t *testing.T) {
		fx := newTaskFixture(t, "backend")
		fx.f.SetFile("main", configPath, []byte("version: \"1.0\"\nbase_branch: main\ndomains: {}\n"))
		for _, ref := range head(fx) {
			fx.f.SetFile(ref, configPath, []byte(repoConfig))
		}
		wantFailed(t, run(t, fx), Authority)
	})
}

func TestRun_TouchingPlansFails(t *testing.T) {
	fx := newTaskFixture(t, "backend")
	fx.f.SetFile("main", plan.Path(decisionID), planYAML(decisionID, "backend", "**"))
	fx.f.SetPRFiles(fx.pr.Number, []plan.ChangedFile{{Path: plan.Path(decisionID)}})
	wantFailed(t, run(t, fx), Boundary, plan.Path(decisionID))
}

func TestRun_TouchingControlPathsFails(t *testing.T) {
	for _, file := range []plan.ChangedFile{
		{Path: configPath},
		{Path: ".github/workflows/gitloop.yml"},
		{Path: "moved.yml", PreviousPath: configPath},
		{Path: "moved.yml", PreviousPath: ".github/workflows/gitloop.yml"},
	} {
		t.Run(file.Path+" from "+file.PreviousPath, func(t *testing.T) {
			fx := newTaskFixture(t, "backend")
			fx.f.SetFile("main", plan.Path(decisionID), planYAML(decisionID, "backend", "**"))
			fx.f.SetPRFiles(fx.pr.Number, []plan.ChangedFile{file})
			want := file.Path
			if file.PreviousPath != "" {
				want = file.PreviousPath
			}
			wantFailed(t, run(t, fx), Boundary, want)
		})
	}
}

func TestRun_UnauthorizedApproverFails(t *testing.T) {
	fx := newTaskFixture(t, "backend")
	fx.f.SetActor("mallory")
	bad, err := fx.f.CreatePR(ctx, gh.NewPR{Title: "plan", Head: planBranch, Base: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if err := fx.f.MergePR(bad.Number); err != nil {
		t.Fatal(err)
	}
	fx.f.SetCommitPR("plan-commit", bad.Number)
	r := run(t, fx)
	wantFailed(t, r, Authority, "mallory")
	if !check(t, r, Lineage).Passed || !check(t, r, Boundary).Passed {
		t.Fatalf("only Authority should fail:\n%s", r)
	}
}

func TestRun_PlanMergedFromOtherBranchFails(t *testing.T) {
	// The ordinary PR was skipped by the audit, so the plan-PR checks never ran on
	// it. Its author being a domain member must not make the plan authoritative.
	for _, head := range []string{"feature/x", "Gitloop/d42/plan"} {
		t.Run(head, func(t *testing.T) {
			fx := newTaskFixture(t, "backend")
			fx.f.SetActor("alice")
			fx.f.SetBranch(head, "other-sha")
			pr, err := fx.f.CreatePR(ctx, gh.NewPR{Title: "rewrite plan", Head: head, Base: "main"})
			if err != nil {
				t.Fatal(err)
			}
			fx.f.SetPRFiles(pr.Number, []plan.ChangedFile{{Path: plan.Path(decisionID)}})
			skipped, err := Run(ctx, fx.f, pr.Number)
			if err != nil {
				t.Fatal(err)
			}
			if skipped.Kind != KindSkipped {
				t.Fatalf("kind = %q; the ordinary PR itself stays skipped", skipped.Kind)
			}
			if err := fx.f.MergePR(pr.Number); err != nil {
				t.Fatal(err)
			}
			fx.f.SetCommitPR("plan-commit", pr.Number)

			r := run(t, fx)
			wantFailed(t, r, Authority, planBranch)
			if !check(t, r, Lineage).Passed || !check(t, r, Boundary).Passed {
				t.Fatalf("only Authority should fail:\n%s", r)
			}
		})
	}
}

func TestRun_SymlinkedPlanOnBaseFails(t *testing.T) {
	for _, link := range []string{plan.Path(decisionID), ".gitloop/plans", ".gitloop"} {
		t.Run(link, func(t *testing.T) {
			fx := newTaskFixture(t, "backend")
			fx.f.SetSymlink("main", link)
			r := run(t, fx)
			wantAllNamedChecks(t, r)
			wantFailed(t, r, Lineage, "symlink")
			wantFailed(t, r, Authority)
			wantFailed(t, r, Boundary)
		})
	}
}

func TestRun_SymlinkedRepoConfigFails(t *testing.T) {
	for _, link := range []string{configPath, ".gitloop"} {
		t.Run("task "+link, func(t *testing.T) {
			fx := newTaskFixture(t, "backend")
			fx.f.SetSymlink("main", link)
			r := run(t, fx)
			wantAllNamedChecks(t, r)
			wantFailed(t, r, Lineage, "repo config", "symlink")
			wantFailed(t, r, Authority, "repo config", "symlink")
		})
		t.Run("plan "+link, func(t *testing.T) {
			fx := newPlanFixture(t, "backend")
			fx.f.SetSymlink("main", link)
			r := run(t, fx)
			wantAllNamedChecks(t, r)
			wantFailed(t, r, Lineage, "repo config", "symlink")
			wantFailed(t, r, Authority, "repo config", "symlink")
		})
	}
}

func TestRun_PlanPRSymlinkFails(t *testing.T) {
	for _, link := range []string{plan.Path(decisionID), ".gitloop/plans"} {
		t.Run(link, func(t *testing.T) {
			fx := newPlanFixture(t, "backend")
			fx.f.SetSymlink(planHeadSHA, link)
			r := run(t, fx)
			wantAllNamedChecks(t, r)
			wantFailed(t, r, Lineage, "symlink")
		})
	}
}

func TestRun_DirectPushPlanFails(t *testing.T) {
	fx := newTaskFixture(t, "backend")
	fx.f.SetLastCommit("main", plan.Path(decisionID), "pushed-commit")
	wantFailed(t, run(t, fx), Authority, "direct push")
}

func TestRun_ReportsEveryFailure(t *testing.T) {
	fx := newTaskFixture(t, "backend")
	fx.f.SetLastCommit("main", plan.Path(decisionID), "pushed-commit")
	fx.f.SetPRFiles(fx.pr.Number, []plan.ChangedFile{{Path: "infra/secrets.tf"}})
	r := run(t, fx)
	wantFailed(t, r, Authority, "direct push")
	wantFailed(t, r, Boundary, "infra/secrets.tf")
}

func TestRun_BaseBranchMismatchFails(t *testing.T) {
	t.Run("task", func(t *testing.T) {
		fx := newTaskFixture(t, "backend")
		fx.f.SetFile("main", configPath, []byte(strings.Replace(repoConfig, "base_branch: main", "base_branch: trunk", 1)))
		wantFailed(t, run(t, fx), Lineage, `"trunk"`)
	})
	t.Run("plan", func(t *testing.T) {
		fx := newPlanFixture(t, "backend")
		fx.f.SetFile("main", configPath, []byte(strings.Replace(repoConfig, "base_branch: main", "base_branch: trunk", 1)))
		wantFailed(t, run(t, fx), Lineage, `"trunk"`)
	})
	t.Run("config read at the PR's own base", func(t *testing.T) {
		fx := newTaskFixture(t, "backend")
		fx.f.SetBranch("release", "release-sha")
		fx.f.SetActor("agent-owner")
		fx.f.SetBranch("gitloop/d42/t777-x", "s")
		pr, err := fx.f.CreatePR(ctx, gh.NewPR{Title: "t", Head: "gitloop/d42/t777-x", Base: "release"})
		if err != nil {
			t.Fatal(err)
		}
		fx.f.SetFile("release", configPath, []byte(strings.Replace(repoConfig, "base_branch: main", "base_branch: release", 1)))
		fx.pr = pr
		fx.f.SetPRFiles(pr.Number, []plan.ChangedFile{{Path: "apps/api/x.go"}})
		r := run(t, fx)
		// Config matched this base, so the failure is about the plan, not the base.
		wantFailed(t, r, Lineage, plan.Path(decisionID))
		if strings.Contains(check(t, r, Lineage).Detail, "base_branch") {
			t.Fatalf("base branch wrongly flagged: %s", r)
		}
	})
}

func TestRun_BadRepoConfigFailsClosed(t *testing.T) {
	seed := map[string]func(f *gh.Fake){
		"invalid": func(f *gh.Fake) { f.SetFile("main", configPath, []byte("nope: [")) },
		"bad domain": func(f *gh.Fake) {
			f.SetFile("main", configPath, []byte("domains:\n  backend:\n    team: not-a-team\n"))
		},
	}
	for name, s := range seed {
		t.Run("task/"+name, func(t *testing.T) {
			fx := newTaskFixture(t, "backend")
			s(fx.f)
			r := run(t, fx)
			wantAllNamedChecks(t, r)
			wantFailed(t, r, Lineage, "repo config")
			wantFailed(t, r, Authority, "repo config")
		})
		t.Run("plan/"+name, func(t *testing.T) {
			fx := newPlanFixture(t, "backend")
			s(fx.f)
			r := run(t, fx)
			wantAllNamedChecks(t, r)
			wantFailed(t, r, Lineage, "repo config")
			wantFailed(t, r, Authority, "repo config")
		})
	}
	t.Run("missing", func(t *testing.T) {
		f := gh.NewFake()
		fx := &fixture{f: f}
		fx.pr = fx.addPR(t, "gitloop/d42/t7-x", []plan.ChangedFile{{Path: "a.go"}})
		r := run(t, fx)
		wantAllNamedChecks(t, r)
		wantFailed(t, r, Lineage, "repo config")
		wantFailed(t, r, Authority, "repo config")
		wantFailed(t, r, Boundary)
	})
}

func TestRun_TeamDomain(t *testing.T) {
	t.Run("task passes", func(t *testing.T) {
		wantPassed(t, run(t, newTaskFixture(t, "platform")))
	})
	t.Run("plan passes", func(t *testing.T) {
		wantPassed(t, run(t, newPlanFixture(t, "platform")))
	})
}

func TestRun_APIErrorFailsClosed(t *testing.T) {
	failing := []struct {
		name, method string
		after        int
		setup        func(*testing.T) *fixture
	}{
		{"task GetPR", "GetPR", 0, nil},
		{"task ListPRFiles", "ListPRFiles", 0, nil},
		{"task GetFile config", "GetFile", 0, nil},
		{"task GetFile plan", "GetFile", 1, nil},
		{"task GetIssue", "GetIssue", 0, nil},
		{"task LastCommitForPath", "LastCommitForPath", 0, nil},
		{"task MergedPRForCommit", "MergedPRForCommit", 0, nil},
		{"task IsTeamMember", "IsTeamMember", 0, nil},
	}
	for _, tc := range failing {
		t.Run(tc.name, func(t *testing.T) {
			fx := newTaskFixture(t, "platform")
			fx.f.FailOn(tc.method, tc.after, nil)
			r, err := Run(ctx, fx.f, fx.pr.Number)
			if err == nil {
				t.Fatalf("no error, report:\n%s", r)
			}
			if r.Passed() {
				t.Fatalf("returned report passes alongside %v", err)
			}
		})
	}
	for _, tc := range []struct {
		method string
		after  int
	}{
		{"GetPR", 0},
		{"ListPRFiles", 0},
		{"GetFile", 0},
		{"GetFile", 1},
		{"GetIssue", 0},
		{"IsTeamMember", 0},
	} {
		t.Run(fmt.Sprintf("plan %s after %d", tc.method, tc.after), func(t *testing.T) {
			fx := newPlanFixture(t, "platform")
			fx.f.FailOn(tc.method, tc.after, nil)
			r, err := Run(ctx, fx.f, fx.pr.Number)
			if err == nil {
				t.Fatalf("no error, report:\n%s", r)
			}
			if r.Passed() {
				t.Fatalf("returned report passes alongside %v", err)
			}
		})
	}
}

// A denial fails the check; a failed lookup is returned as an error, with no verdict.
func TestRun_TaskAuthorityClassifiesProvenanceErrors(t *testing.T) {
	t.Run("denial fails the check", func(t *testing.T) {
		fx := newTaskFixture(t, "backend")
		fx.f.SetLastCommit("main", plan.Path(decisionID), "direct")
		wantFailed(t, run(t, fx), Authority, "direct push")
	})
	t.Run("lookup error is returned", func(t *testing.T) {
		fx := newTaskFixture(t, "backend")
		fx.f.FailOn("MergedPRForCommit", 0, errors.New("boom"))
		if r, err := Run(ctx, fx.f, fx.pr.Number); err == nil || !strings.Contains(err.Error(), "boom") {
			t.Fatalf("err = %v, report:\n%s", err, r)
		}
	})
}

func TestRun_IncompletePRFailsClosed(t *testing.T) {
	for name, in := range map[string]gh.NewPR{
		"no head": {Title: "x", Head: "", Base: "main"},
		"no base": {Title: "x", Head: "gitloop/d42/t7-x", Base: ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := gh.NewFake()
			pr, err := f.CreatePR(ctx, in)
			if err != nil {
				t.Fatal(err)
			}
			if r, err := Run(ctx, f, pr.Number); err == nil {
				t.Fatalf("no error, report:\n%s", r)
			}
		})
	}
}

func TestRun_PRNotFoundIsError(t *testing.T) {
	_, err := Run(ctx, gh.NewFake(), 5)
	if !errors.Is(err, gh.ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestRun_FileListCapFailsClosed(t *testing.T) {
	for name, fx := range map[string]*fixture{
		"task": newTaskFixture(t, "backend"),
		"plan": newPlanFixture(t, "backend"),
	} {
		t.Run(name, func(t *testing.T) {
			fx.f.SetPRFiles(fx.pr.Number, make([]plan.ChangedFile, 3000))
			if _, err := Run(ctx, fx.f, fx.pr.Number); !errors.Is(err, gh.ErrTooManyFiles) {
				t.Fatalf("err = %v, want ErrTooManyFiles", err)
			}
		})
	}
}

func TestRun_CleanPlanPRPasses(t *testing.T) {
	r := run(t, newPlanFixture(t, "backend"))
	wantPassed(t, r)
	if r.Kind != KindPlan {
		t.Fatalf("kind = %q", r.Kind)
	}
	wantAllNamedChecks(t, r)
}

func TestRun_PlanPRReadsHeadSHANotBranchName(t *testing.T) {
	fx := newPlanFixture(t, "backend")
	// The branch name resolves to something else; only the SHA GitHub recorded for
	// this PR counts.
	fx.f.SetFile(planHeadSHA, plan.Path(decisionID), []byte("garbage: ["))
	fx.f.SetFile(planBranch, plan.Path(decisionID), planYAML(decisionID, "backend", "apps/api/**"))
	wantFailed(t, run(t, fx), Lineage, "parse")
}

func TestRun_PlanPRNoHeadSHAFails(t *testing.T) {
	f := newBase(t, "backend")
	f.SetActor("alice")
	// The branch was never seeded, so the PR records no head SHA. GetFile with an
	// empty ref would read the default branch.
	pr, err := f.CreatePR(ctx, gh.NewPR{Title: "plan", Head: planBranch, Base: "main"})
	if err != nil {
		t.Fatal(err)
	}
	f.SetFile("", plan.Path(decisionID), planYAML(decisionID, "backend", "apps/api/**"))
	f.SetPRFiles(pr.Number, []plan.ChangedFile{{Path: plan.Path(decisionID)}})
	wantFailed(t, run(t, &fixture{f: f, pr: pr}), Lineage, "head SHA")
}

func TestRun_PlanPRMissingPlanAtHeadFails(t *testing.T) {
	f := newBase(t, "backend")
	f.SetBranch(planBranch, planHeadSHA)
	f.SetActor("alice")
	pr, err := f.CreatePR(ctx, gh.NewPR{Title: "plan", Head: planBranch, Base: "main"})
	if err != nil {
		t.Fatal(err)
	}
	f.SetPRFiles(pr.Number, []plan.ChangedFile{{Path: plan.Path(decisionID)}})
	r := run(t, &fixture{f: f, pr: pr})
	wantAllNamedChecks(t, r)
	wantFailed(t, r, Lineage, plan.Path(decisionID))
}

func TestRun_PlanPRTwoFilesFails(t *testing.T) {
	fx := newPlanFixture(t, "backend")
	fx.f.SetPRFiles(fx.pr.Number, []plan.ChangedFile{{Path: plan.Path(decisionID)}, {Path: "apps/api/sneak.go"}})
	r := run(t, fx)
	wantFailed(t, r, Boundary, "apps/api/sneak.go")
	if !check(t, r, Lineage).Passed || !check(t, r, Authority).Passed {
		t.Fatalf("only Boundary should fail:\n%s", r)
	}
}

func TestRun_PlanPRRenameFails(t *testing.T) {
	fx := newPlanFixture(t, "backend")
	fx.f.SetPRFiles(fx.pr.Number, []plan.ChangedFile{{Path: plan.Path(decisionID), PreviousPath: "README.md"}})
	wantFailed(t, run(t, fx), Boundary, "README.md")
}

func TestRun_PlanPRWrongFileFails(t *testing.T) {
	fx := newPlanFixture(t, "backend")
	fx.f.SetPRFiles(fx.pr.Number, []plan.ChangedFile{{Path: plan.Path(7)}})
	wantFailed(t, run(t, fx), Boundary, plan.Path(7))
}

func TestRun_PlanPRWrongDomainFails(t *testing.T) {
	fx := newPlanFixture(t, "backend")
	fx.f.SetFile(planHeadSHA, plan.Path(decisionID), planYAML(decisionID, "platform", "apps/api/**"))
	wantFailed(t, run(t, fx), Lineage, `"platform"`, `"backend"`)
}

func TestRun_PlanPRDomainLabelProblemsFail(t *testing.T) {
	t.Run("none", func(t *testing.T) {
		fx := newPlanFixture(t, "backend")
		if err := fx.f.EditLabels(ctx, decisionID, nil, []string{state.DomainLabel("backend")}); err != nil {
			t.Fatal(err)
		}
		r := run(t, fx)
		wantFailed(t, r, Lineage, "domain")
		wantFailed(t, r, Authority, "domain")
	})
	t.Run("two", func(t *testing.T) {
		fx := newPlanFixture(t, "backend")
		if err := fx.f.EditLabels(ctx, decisionID, []string{state.DomainLabel("platform")}, nil); err != nil {
			t.Fatal(err)
		}
		r := run(t, fx)
		wantFailed(t, r, Lineage, "domain")
		wantFailed(t, r, Authority, "domain")
	})
	t.Run("unconfigured", func(t *testing.T) {
		fx := newPlanFixture(t, "backend")
		fx.f.SetFile("main", configPath, []byte("base_branch: main\ndomains:\n  platform:\n    team: acme/platform\n"))
		wantFailed(t, run(t, fx), Authority, `"backend"`)
	})
}

func TestRun_PlanPRNonAssigneeFails(t *testing.T) {
	fx := newPlanFixture(t, "backend")
	if err := fx.f.SetAssignees(ctx, decisionID, []string{"bob"}); err != nil {
		t.Fatal(err)
	}
	r := run(t, fx)
	wantFailed(t, r, Authority, "assignee")
	if !check(t, r, Lineage).Passed {
		t.Fatalf("only Authority should fail:\n%s", r)
	}
}

func TestRun_PlanPRNonMemberFails(t *testing.T) {
	fx := newPlanFixture(t, "backend")
	if err := fx.f.SetAssignees(ctx, decisionID, []string{"bob"}); err != nil {
		t.Fatal(err)
	}
	fx.f.SetPRAuthor(fx.pr.Number, "bob")
	wantFailed(t, run(t, fx), Authority, "member")
}

func TestRun_PlanPRAuthorComparison(t *testing.T) {
	t.Run("case-insensitive", func(t *testing.T) {
		fx := newPlanFixture(t, "backend")
		fx.f.SetPRAuthor(fx.pr.Number, "ALICE")
		wantPassed(t, run(t, fx))
	})
	t.Run("empty fails", func(t *testing.T) {
		fx := newPlanFixture(t, "backend")
		if err := fx.f.SetAssignees(ctx, decisionID, []string{""}); err != nil {
			t.Fatal(err)
		}
		fx.f.SetPRAuthor(fx.pr.Number, "")
		wantFailed(t, run(t, fx), Authority, "author")
	})
}

func TestRun_PlanPRAuthorityIgnoresDomainClaimedByPlan(t *testing.T) {
	// Bob belongs to no domain the decision is in; a plan claiming another domain
	// must not move membership to it.
	fx := newPlanFixture(t, "platform")
	fx.f.AddTeamMember("acme", "platform", "eve")
	if err := fx.f.SetAssignees(ctx, decisionID, []string{"bob"}); err != nil {
		t.Fatal(err)
	}
	fx.f.SetPRAuthor(fx.pr.Number, "bob")
	fx.f.SetFile("main", configPath, []byte(strings.Replace(repoConfig, "users: [Alice]", "users: [Bob]", 1)))
	fx.f.SetFile(planHeadSHA, plan.Path(decisionID), planYAML(decisionID, "backend", "**"))
	wantFailed(t, run(t, fx), Authority, "member")
}

func TestRun_PlanPRDecisionStateFails(t *testing.T) {
	t.Run("not a decision", func(t *testing.T) {
		fx := newPlanFixture(t, "backend")
		if err := fx.f.EditLabels(ctx, decisionID, nil, []string{state.LabelDecision}); err != nil {
			t.Fatal(err)
		}
		wantFailed(t, run(t, fx), Lineage, state.LabelDecision)
	})
	t.Run("dismissed label", func(t *testing.T) {
		fx := newPlanFixture(t, "backend")
		if err := fx.f.EditLabels(ctx, decisionID, []string{state.StatusDismissed}, nil); err != nil {
			t.Fatal(err)
		}
		wantFailed(t, run(t, fx), Lineage, "dismissed")
	})
	t.Run("closed", func(t *testing.T) {
		fx := newPlanFixture(t, "backend")
		if err := fx.f.CloseIssue(ctx, decisionID, "completed"); err != nil {
			t.Fatal(err)
		}
		wantFailed(t, run(t, fx), Lineage, "closed")
	})
	t.Run("issue missing", func(t *testing.T) {
		f := gh.NewFake()
		f.SetFile("main", configPath, []byte(repoConfig))
		f.SetBranch(planBranch, planHeadSHA)
		f.SetActor("alice")
		pr, err := f.CreatePR(ctx, gh.NewPR{Title: "plan", Head: planBranch, Base: "main"})
		if err != nil {
			t.Fatal(err)
		}
		f.SetFile(planHeadSHA, plan.Path(decisionID), planYAML(decisionID, "backend", "apps/api/**"))
		f.SetPRFiles(pr.Number, []plan.ChangedFile{{Path: plan.Path(decisionID)}})
		r := run(t, &fixture{f: f, pr: pr})
		wantAllNamedChecks(t, r)
		wantFailed(t, r, Lineage, "#42")
		wantFailed(t, r, Authority)
	})
}

func TestRun_PlanPRInvalidPlanFails(t *testing.T) {
	t.Run("decision_id", func(t *testing.T) {
		fx := newPlanFixture(t, "backend")
		fx.f.SetFile(planHeadSHA, plan.Path(decisionID), planYAML(7, "backend", "apps/api/**"))
		wantFailed(t, run(t, fx), Lineage, "decision_id")
	})
	t.Run("status", func(t *testing.T) {
		fx := newPlanFixture(t, "backend")
		bad := strings.Replace(string(planYAML(decisionID, "backend", "apps/api/**")), "status: resolved", "status: draft", 1)
		fx.f.SetFile(planHeadSHA, plan.Path(decisionID), []byte(bad))
		wantFailed(t, run(t, fx), Lineage, "status")
	})
}

func TestReportString_OneLinePerCheck(t *testing.T) {
	r := Report{Kind: KindTask, Checks: []Check{
		{Name: Lineage, Passed: true, Detail: "fine"},
		{Name: Boundary, Detail: "multi\nline\r\ndetail"},
	}}
	out := r.String()
	var checkLines []string
	for _, l := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if strings.HasPrefix(l, "PASS ") || strings.HasPrefix(l, "FAIL ") {
			checkLines = append(checkLines, l)
		}
	}
	if len(checkLines) != 2 {
		t.Fatalf("check lines = %q in:\n%s", checkLines, out)
	}
	if !strings.Contains(checkLines[1], "multi line") || !strings.Contains(checkLines[1], "detail") {
		t.Fatalf("detail not flattened: %q", checkLines[1])
	}
}
