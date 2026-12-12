package spawn

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/loop-craft/gitloop/internal/authority"
	"github.com/loop-craft/gitloop/internal/config"
	"github.com/loop-craft/gitloop/internal/gh"
	"github.com/loop-craft/gitloop/internal/plan"
	"github.com/loop-craft/gitloop/internal/state"
)

var ctx = context.Background()

const specID = 42

// fixture returns a Fake whose decision #42 is open and whose plan for it was
// merged by a domain member, the repo config, and the spec's example plan.
func fixture(t *testing.T) (*gh.Fake, *config.Repo, *plan.Plan) {
	t.Helper()
	data, err := os.ReadFile("../plan/testdata/valid.yml")
	if err != nil {
		t.Fatal(err)
	}
	p, err := plan.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	repo := &config.Repo{BaseBranch: "main", Domains: map[string]config.DomainAuthority{
		"product":  {Users: []string{"alice"}},
		"design":   {Users: []string{"alice"}},
		"backend":  {Users: []string{"alice"}},
		"frontend": {Users: []string{"alice"}},
		"devops":   {Users: []string{"alice"}},
	}}
	f := gh.NewFake()
	f.SetNextNumber(specID)
	if _, err := f.CreateIssue(ctx, gh.NewIssue{
		Title:  "decision",
		Body:   state.RenderBody("ctx", state.Meta{Kind: "decision"}),
		Labels: []string{state.LabelDecision, state.DomainLabel("product"), state.StatusInProgress},
	}); err != nil {
		t.Fatal(err)
	}
	f.SetNextNumber(100)
	f.SetBranch("main", "base")
	f.SetBranch(plan.Branch(specID), "head")
	f.SetActor("alice")
	pr, err := f.CreatePR(ctx, gh.NewPR{Title: "plan", Head: plan.Branch(specID), Base: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.MergePR(pr.Number); err != nil {
		t.Fatal(err)
	}
	f.SetLastCommit("main", plan.Path(specID), "c1")
	f.SetCommitPR("c1", pr.Number)
	f.SetNextNumber(1000)
	return f, repo, p
}

func issues(t *testing.T, f *gh.Fake, label string) []gh.Issue {
	t.Helper()
	is, err := f.ListIssues(ctx, []string{label}, "all")
	if err != nil {
		t.Fatal(err)
	}
	return is
}

func has(i gh.Issue, label string) bool {
	for _, l := range i.Labels {
		if l == label {
			return true
		}
	}
	return false
}

func TestRun_SpecExampleCreatesTwoDecisionsTwoTasks(t *testing.T) {
	f, repo, p := fixture(t)
	res, err := Run(ctx, f, repo, p, "main")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Created) != 4 || len(res.Existing) != 0 {
		t.Fatalf("result = %+v", res)
	}
	ds, ts := issues(t, f, state.LabelDecision), issues(t, f, state.LabelTask)
	if len(ds) != 3 || len(ts) != 2 { // 3 = the parent plus 2 delegated
		t.Fatalf("decisions %d, tasks %d", len(ds), len(ts))
	}
	for _, i := range ts {
		if !has(i, state.StatusReady) {
			t.Errorf("task #%d labels %v", i.Number, i.Labels)
		}
	}
	var flag gh.Issue
	for _, i := range ts {
		if m, _ := state.ParseMeta(i.Body); m.Key == "onboarding-feature-flag" {
			flag = i
		}
	}
	if !has(flag, state.DomainLabel("devops")) {
		t.Errorf("flag task labels %v", flag.Labels)
	}
	m, _ := state.ParseMeta(flag.Body)
	if len(m.DependsOn) != 1 || m.DependsOn[0] != "onboarding-state-storage" {
		t.Errorf("meta %+v", m)
	}
	for _, i := range ds {
		if i.Number == specID {
			continue
		}
		if !has(i, state.StatusOpen) || !has(i, state.LabelDecision) {
			t.Errorf("delegated #%d labels %v", i.Number, i.Labels)
		}
	}
	for _, l := range []string{"domain:design", "domain:backend", "domain:frontend", "domain:devops", state.StatusResolved} {
		if !strings.Contains(strings.Join(f.RepoLabels(), ","), l) {
			t.Errorf("label %s not ensured", l)
		}
	}
}

func TestRun_SetsParentLineage(t *testing.T) {
	f, repo, p := fixture(t)
	if _, err := Run(ctx, f, repo, p, "main"); err != nil {
		t.Fatal(err)
	}
	for _, i := range issues(t, f, state.LabelDecision) {
		if i.Number == specID {
			continue
		}
		m, ok := state.ParseMeta(i.Body)
		if !ok || m.Parent != specID || m.Key == "" || m.Kind != "decision" {
			t.Errorf("delegated #%d meta %+v", i.Number, m)
		}
		if !strings.Contains(i.Body, "Delegated from #42") {
			t.Errorf("body does not name the parent: %q", i.Body)
		}
		if !strings.Contains(i.Body, "Assigned team: design-leads") && !strings.Contains(i.Body, "Assigned team: backend-leads") {
			t.Errorf("body lacks assigned team: %q", i.Body)
		}
	}
	for _, i := range issues(t, f, state.LabelTask) {
		m, ok := state.ParseMeta(i.Body)
		if !ok || m.Decision != specID || m.Key == "" || m.Kind != "task" {
			t.Errorf("task #%d meta %+v", i.Number, m)
		}
	}
	parent, _ := f.GetIssue(ctx, specID)
	if parent.State != "closed" || parent.StateReason != "completed" || !has(parent, state.StatusResolved) ||
		has(parent, state.StatusInProgress) || has(parent, state.StatusOpen) {
		t.Errorf("parent %+v", parent)
	}
}

func TestRun_IsIdempotent(t *testing.T) {
	f, repo, p := fixture(t)
	if _, err := Run(ctx, f, repo, p, "main"); err != nil {
		t.Fatal(err)
	}
	before := len(f.Comments(specID))
	res, err := Run(ctx, f, repo, p, "main")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Created) != 0 || len(res.Existing) != 4 {
		t.Fatalf("result = %+v", res)
	}
	if len(issues(t, f, state.LabelTask)) != 2 || len(issues(t, f, state.LabelDecision)) != 3 {
		t.Fatal("re-run created issues")
	}
	if len(f.Comments(specID)) != before {
		t.Fatal("re-run commented")
	}
}

func TestRun_ResumesPartial(t *testing.T) {
	f, repo, p := fixture(t)
	f.FailOn("CreateIssue", 2, nil)
	if _, err := Run(ctx, f, repo, p, "main"); err == nil {
		t.Fatal("want error")
	}
	parent, _ := f.GetIssue(ctx, specID)
	if parent.State != "open" || has(parent, state.StatusResolved) {
		t.Fatalf("parent finished early: %+v", parent)
	}
	f.ClearFailure("CreateIssue")
	res, err := Run(ctx, f, repo, p, "main")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Existing) != 2 || len(res.Created) != 2 {
		t.Fatalf("result = %+v", res)
	}
	if len(issues(t, f, state.LabelTask)) != 2 || len(issues(t, f, state.LabelDecision)) != 3 {
		t.Fatal("duplicates or missing issues after resume")
	}
	parent, _ = f.GetIssue(ctx, specID)
	if parent.State != "closed" {
		t.Fatalf("parent not closed: %+v", parent)
	}
}

func TestRun_ResumesWhenParentLabelledButOpen(t *testing.T) {
	// Simulate a crash between the label edit and the close.
	f2, repo2, p2 := fixture(t)
	if err := f2.EditLabels(ctx, specID, []string{state.StatusResolved}, []string{state.StatusInProgress}); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(ctx, f2, repo2, p2, "main"); err != nil {
		t.Fatal(err)
	}
	parent, _ := f2.GetIssue(ctx, specID)
	if parent.State != "closed" {
		t.Fatalf("parent %+v", parent)
	}
}

func TestRun_RefusesWithoutProvenance(t *testing.T) {
	f, repo, p := fixture(t)
	f.SetLastCommit("main", plan.Path(specID), "direct")
	if _, err := Run(ctx, f, repo, p, "main"); err == nil {
		t.Fatal("want error")
	}
	if len(issues(t, f, state.LabelTask)) != 0 || len(issues(t, f, state.LabelDecision)) != 1 {
		t.Fatal("created issues without provenance")
	}
	if c := f.Comments(specID); len(c) != 1 || !strings.Contains(c[0], "direct push") {
		t.Fatalf("comments %q", c)
	}
	parent, _ := f.GetIssue(ctx, specID)
	if parent.State != "open" {
		t.Fatal("parent closed")
	}
}

func TestRun_ProvenanceAPIErrorIsReturnedWithoutCreating(t *testing.T) {
	f, repo, p := fixture(t)
	f.FailOn("MergedPRForCommit", 0, errors.New("boom"))
	_, err := Run(ctx, f, repo, p, "main")
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v", err)
	}
	if len(issues(t, f, state.LabelTask)) != 0 || len(f.Comments(specID)) != 0 {
		t.Fatal("acted on an API error")
	}
}

func TestRun_ProvenanceClassifiedByErrDenied(t *testing.T) {
	t.Run("denial is reported on the decision", func(t *testing.T) {
		f, repo, p := fixture(t)
		f.SetLastCommit("main", plan.Path(specID), "direct")
		_, err := Run(ctx, f, repo, p, "main")
		if !errors.Is(err, authority.ErrDenied) {
			t.Fatalf("err = %v", err)
		}
		if len(f.Comments(specID)) != 1 {
			t.Fatalf("comments %q", f.Comments(specID))
		}
	})
	t.Run("lookup error is not", func(t *testing.T) {
		f, repo, p := fixture(t)
		f.FailOn("LastCommitForPath", 0, errors.New("boom"))
		_, err := Run(ctx, f, repo, p, "main")
		if err == nil || errors.Is(err, authority.ErrDenied) {
			t.Fatalf("err = %v", err)
		}
		if len(f.Comments(specID)) != 0 {
			t.Fatalf("comments %q", f.Comments(specID))
		}
	})
}

func TestRun_InvalidPlanCommentsAndCreatesNothing(t *testing.T) {
	f, repo, p := fixture(t)
	p.SpawnedTasks[0].Domain = "nonesuch"
	if _, err := Run(ctx, f, repo, p, "main"); err == nil {
		t.Fatal("want error")
	}
	if len(issues(t, f, state.LabelTask)) != 0 || len(issues(t, f, state.LabelDecision)) != 1 {
		t.Fatal("created issues from an invalid plan")
	}
	if c := f.Comments(specID); len(c) != 1 || !strings.Contains(c[0], "nonesuch") {
		t.Fatalf("comments %q", c)
	}
}

func TestRunFile_ParseErrorCommentsOnFilenameDecision(t *testing.T) {
	f, repo, _ := fixture(t)
	_, err := RunFile(ctx, f, repo, ".gitloop/plans/decision-42.yml", []byte("version: \"1.0\"\nbogus: 1\n"), "main")
	if err == nil {
		t.Fatal("want error")
	}
	if c := f.Comments(specID); len(c) != 1 || !strings.Contains(c[0], "bogus") {
		t.Fatalf("comments %q", c)
	}
}

func TestRunFile_IDMismatchIsRejectedOnFilenameDecision(t *testing.T) {
	f, repo, _ := fixture(t)
	// A plan merged at decision-1.yml claims to be decision 42.
	data, err := os.ReadFile("../plan/testdata/valid.yml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.CreateIssue(ctx, gh.NewIssue{Title: "other", Labels: []string{state.LabelDecision}}); err != nil {
		t.Fatal(err)
	}
	other := 1000
	_, err = RunFile(ctx, f, repo, ".gitloop/plans/decision-1000.yml", data, "main")
	if err == nil {
		t.Fatal("want error")
	}
	if len(issues(t, f, state.LabelTask)) != 0 {
		t.Fatal("spawned tasks from a mismatched plan")
	}
	parent, _ := f.GetIssue(ctx, specID)
	if parent.State != "open" {
		t.Fatal("decision 42 was resolved by a plan filed under another ID")
	}
	if c := f.Comments(other); len(c) != 1 || !strings.Contains(c[0], "decision_id") {
		t.Fatalf("comments %q", c)
	}
	if len(f.Comments(specID)) != 0 {
		t.Fatal("commented on the claimed decision")
	}
}

func TestRunFile_BadFilenameIsAnError(t *testing.T) {
	f, repo, _ := fixture(t)
	_, err := RunFile(ctx, f, repo, ".gitloop/plans/notes.yml", []byte("x"), "main")
	if err == nil || !strings.Contains(err.Error(), "notes.yml") {
		t.Fatalf("err = %v", err)
	}
}

func TestRunFile_Spawns(t *testing.T) {
	f, repo, _ := fixture(t)
	data, _ := os.ReadFile("../plan/testdata/valid.yml")
	res, err := RunFile(ctx, f, repo, ".gitloop/plans/decision-42.yml", data, "main")
	if err != nil || len(res.Created) != 4 {
		t.Fatalf("%+v, %v", res, err)
	}
}

func TestRun_RefusesDismissedOrNonDecisionParent(t *testing.T) {
	cases := map[string]func(*testing.T, *gh.Fake){
		"dismissed label": func(t *testing.T, f *gh.Fake) {
			if err := f.EditLabels(ctx, specID, []string{state.StatusDismissed}, []string{state.StatusInProgress}); err != nil {
				t.Fatal(err)
			}
		},
		"closed not_planned": func(t *testing.T, f *gh.Fake) {
			if err := f.CloseIssue(ctx, specID, "not_planned"); err != nil {
				t.Fatal(err)
			}
		},
		"not a decision": func(t *testing.T, f *gh.Fake) {
			if err := f.EditLabels(ctx, specID, nil, []string{state.LabelDecision}); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			f, repo, p := fixture(t)
			setup(t, f)
			before, _ := f.GetIssue(ctx, specID)
			if _, err := Run(ctx, f, repo, p, "main"); err == nil {
				t.Fatal("want error")
			}
			if len(issues(t, f, state.LabelTask)) != 0 || len(f.RepoLabels()) != 0 {
				t.Fatal("created work")
			}
			after, _ := f.GetIssue(ctx, specID)
			if strings.Join(after.Labels, ",") != strings.Join(before.Labels, ",") || after.State != before.State {
				t.Fatalf("parent changed: %+v -> %+v", before, after)
			}
			if len(f.Comments(specID)) != 1 {
				t.Fatalf("comments %q", f.Comments(specID))
			}
		})
	}
}

func TestLabelsFor_StatusLabelsAreKnownToState(t *testing.T) {
	for _, l := range labelsFor(&plan.Plan{}) {
		if strings.HasPrefix(l, "status:") && !slices.Contains(state.StatusLabels(), l) {
			t.Errorf("spawn creates %q, which state.StatusLabels omits", l)
		}
	}
}

func TestRun_RepeatedRejectionCommentsOnce(t *testing.T) {
	f, repo, p := fixture(t)
	p.SpawnedTasks[0].Domain = "nonesuch"
	for i := range 2 {
		_, err := Run(ctx, f, repo, p, "main")
		if !errors.Is(err, ErrRejected) {
			t.Fatalf("run %d: err = %v, want ErrRejected", i, err)
		}
	}
	if c := f.Comments(specID); len(c) != 1 {
		t.Fatalf("comments %q, want one", c)
	}
}

func TestRun_ProvenanceDenialIsRejected(t *testing.T) {
	f, repo, p := fixture(t)
	f.SetCommitPR("c1", 999) // no such PR: the commit has no merged PR
	_, err := Run(ctx, f, repo, p, "main")
	if !errors.Is(err, ErrRejected) || !errors.Is(err, authority.ErrDenied) {
		t.Fatalf("err = %v", err)
	}
}

func TestRun_APIErrorIsNotRejected(t *testing.T) {
	f, repo, p := fixture(t)
	f.FailOn("LastCommitForPath", 0, errors.New("boom"))
	if _, err := Run(ctx, f, repo, p, "main"); err == nil || errors.Is(err, ErrRejected) {
		t.Fatalf("err = %v", err)
	}
}

func TestRun_CommentListErrorIsNotRejected(t *testing.T) {
	f, repo, p := fixture(t)
	p.SpawnedTasks[0].Domain = "nonesuch"
	f.FailOn("ListComments", 0, errors.New("boom"))
	if _, err := Run(ctx, f, repo, p, "main"); err == nil || errors.Is(err, ErrRejected) {
		t.Fatalf("err = %v", err)
	}
	if c := f.Comments(specID); len(c) != 0 {
		t.Fatalf("comments %q", c)
	}
}

func TestRun_RejectionMatchesCommentDespiteLineEndings(t *testing.T) {
	f, repo, p := fixture(t)
	p.SpawnedTasks[0].Domain = "nonesuch"
	if _, err := Run(ctx, f, repo, p, "main"); !errors.Is(err, ErrRejected) {
		t.Fatalf("err = %v", err)
	}
	// Replace the comment with what GitHub might return for it.
	posted := f.Comments(specID)[0]
	f2, repo2, p2 := fixture(t)
	p2.SpawnedTasks[0].Domain = "nonesuch"
	if err := f2.Comment(ctx, specID, strings.ReplaceAll(posted, "\n", "\r\n")+"\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(ctx, f2, repo2, p2, "main"); !errors.Is(err, ErrRejected) {
		t.Fatalf("err = %v", err)
	}
	if c := f2.Comments(specID); len(c) != 1 {
		t.Fatalf("comments %q, want the one already there", c)
	}
}
