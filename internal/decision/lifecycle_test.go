package decision

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/IlanEiland1/gitloop/internal/config"
	"github.com/IlanEiland1/gitloop/internal/gh"
	"github.com/IlanEiland1/gitloop/internal/state"
)

var ctx = context.Background()

func fixture(t *testing.T) (*gh.Fake, *config.Repo, int) {
	t.Helper()
	f := gh.NewFake()
	f.SetBranch("main", "base")
	repo := &config.Repo{BaseBranch: "main", Domains: map[string]config.DomainAuthority{
		"backend":  {Users: []string{"alice", "bob"}},
		"frontend": {Team: "org/fe"},
	}}
	n, err := New(ctx, f, "backend", "Pick a DB", "context text")
	if err != nil {
		t.Fatal(err)
	}
	return f, repo, n
}

func issue(t *testing.T, f *gh.Fake, n int) gh.Issue {
	t.Helper()
	iss, err := f.GetIssue(ctx, n)
	if err != nil {
		t.Fatal(err)
	}
	return iss
}

func TestNew_Labels(t *testing.T) {
	f, _, n := fixture(t)
	iss := issue(t, f, n)
	for _, l := range []string{state.LabelDecision, "domain:backend", state.StatusOpen} {
		if !slices.Contains(iss.Labels, l) {
			t.Errorf("missing label %s in %v", l, iss.Labels)
		}
	}
	if !strings.Contains(iss.Body, "context text") {
		t.Errorf("body %q lacks context", iss.Body)
	}
}

func TestList_FiltersByDomain(t *testing.T) {
	f, _, _ := fixture(t)
	if _, err := New(ctx, f, "frontend", "UI", "c"); err != nil {
		t.Fatal(err)
	}
	all, _ := List(ctx, f, "")
	be, _ := List(ctx, f, "backend")
	if len(all) != 2 || len(be) != 1 {
		t.Fatalf("all=%d backend=%d", len(all), len(be))
	}
}

func TestClaim_RequiresDomainMembership(t *testing.T) {
	f, repo, n := fixture(t)
	if err := Claim(ctx, f, repo, n, "mallory"); err == nil {
		t.Fatal("want error for non-member")
	}
	iss := issue(t, f, n)
	if len(iss.Assignees) != 0 || f.HasRef(state.ClaimRef("decision", n)) {
		t.Fatal("non-member claim must change nothing")
	}
}

func TestClaim_SetsInProgressAndAssignee(t *testing.T) {
	f, repo, n := fixture(t)
	if err := Claim(ctx, f, repo, n, "alice"); err != nil {
		t.Fatal(err)
	}
	iss := issue(t, f, n)
	if !slices.Equal(iss.Assignees, []string{"alice"}) {
		t.Errorf("assignees %v", iss.Assignees)
	}
	if !slices.Contains(iss.Labels, state.StatusInProgress) || slices.Contains(iss.Labels, state.StatusOpen) {
		t.Errorf("labels %v", iss.Labels)
	}
}

func TestClaim_AlreadyClaimedNamesHolder(t *testing.T) {
	f, repo, n := fixture(t)
	if err := Claim(ctx, f, repo, n, "alice"); err != nil {
		t.Fatal(err)
	}
	err := Claim(ctx, f, repo, n, "bob")
	if err == nil || !strings.Contains(err.Error(), "alice") {
		t.Fatalf("want error naming alice, got %v", err)
	}
}

func TestClaim_TeamLookupFailureIsError(t *testing.T) {
	f, repo, _ := fixture(t)
	n, _ := New(ctx, f, "frontend", "UI", "c")
	if err := Claim(ctx, f, repo, n, "alice"); err == nil {
		t.Fatal("want error when team unreadable")
	}
}

// delegatedSet is a parent decision's plan as spawn leaves it: the delegated
// decision under test, which depends on the given keys, in domain backend.
func delegatedSet(t *testing.T, f *gh.Fake, parent int, deps ...string) int {
	t.Helper()
	iss, err := f.CreateIssue(ctx, gh.NewIssue{
		Title:  "Delegated",
		Body:   state.RenderBody("delegated", state.Meta{Kind: "decision", Parent: parent, Key: "under-test", DependsOn: deps}),
		Labels: []string{state.LabelDecision, "domain:backend", state.StatusOpen},
	})
	if err != nil {
		t.Fatal(err)
	}
	return iss.Number
}

func addDelegatedDep(t *testing.T, f *gh.Fake, parent int, key string) int {
	t.Helper()
	iss, err := f.CreateIssue(ctx, gh.NewIssue{
		Title:  "Decide " + key,
		Body:   state.RenderBody("delegated", state.Meta{Kind: "decision", Parent: parent, Key: key}),
		Labels: []string{state.LabelDecision, "domain:backend", state.StatusOpen},
	})
	if err != nil {
		t.Fatal(err)
	}
	return iss.Number
}

func addTaskDep(t *testing.T, f *gh.Fake, parent int, key string) int {
	t.Helper()
	iss, err := f.CreateIssue(ctx, gh.NewIssue{
		Title:  "Do " + key,
		Body:   state.RenderBody("task", state.Meta{Kind: "task", Decision: parent, Key: key}),
		Labels: []string{state.LabelTask, "domain:backend", state.StatusReady},
	})
	if err != nil {
		t.Fatal(err)
	}
	return iss.Number
}

func assertNotClaimed(t *testing.T, f *gh.Fake, n int) {
	t.Helper()
	if f.HasRef(state.ClaimRef("decision", n)) {
		t.Error("a refused claim left its ref")
	}
	iss := issue(t, f, n)
	if len(iss.Assignees) != 0 {
		t.Errorf("a refused claim left assignees %v", iss.Assignees)
	}
	if !slices.Contains(iss.Labels, state.StatusOpen) {
		t.Errorf("a refused claim changed the labels to %v", iss.Labels)
	}
}

func TestClaim_MetDependencies(t *testing.T) {
	f, repo, parent := fixture(t)
	first := addDelegatedDep(t, f, parent, "first")
	second := addTaskDep(t, f, parent, "second")
	n := delegatedSet(t, f, parent, "first", "second")
	for _, dep := range []int{first, second} {
		if err := f.CloseIssue(ctx, dep, "completed"); err != nil {
			t.Fatal(err)
		}
	}
	if err := Claim(ctx, f, repo, n, "alice"); err != nil {
		t.Fatalf("every dependency is complete: %v", err)
	}
}

func TestClaim_UnmetDependencies(t *testing.T) {
	cases := map[string]struct {
		seed func(t *testing.T, f *gh.Fake, parent int)
		want []string
	}{
		"open delegated decision": {
			func(t *testing.T, f *gh.Fake, parent int) { addDelegatedDep(t, f, parent, "dep") },
			[]string{`"dep"`, "open"},
		},
		"open task": {
			func(t *testing.T, f *gh.Fake, parent int) { addTaskDep(t, f, parent, "dep") },
			[]string{`"dep"`, "open"},
		},
		"key with no issue": {
			func(*testing.T, *gh.Fake, int) {},
			[]string{`"dep"`, "no issue"},
		},
		"same key under another parent": {
			func(t *testing.T, f *gh.Fake, parent int) {
				other := addDelegatedDep(t, f, parent+1000, "dep")
				if err := f.CloseIssue(ctx, other, "completed"); err != nil {
					t.Fatal(err)
				}
			},
			[]string{`"dep"`, "no issue"},
		},
		"closed without completing": {
			func(t *testing.T, f *gh.Fake, parent int) {
				dep := addDelegatedDep(t, f, parent, "dep")
				if err := f.CloseIssue(ctx, dep, "completed"); err != nil {
					t.Fatal(err)
				}
				// A close reason gitloop doesn't know, which GitHub may add.
				f.SetStateReason(dep, "duplicate")
			},
			[]string{`"dep"`, "duplicate"},
		},
		"issue without the type label": {
			func(t *testing.T, f *gh.Fake, parent int) {
				iss, err := f.CreateIssue(ctx, gh.NewIssue{Title: "Anyone can open this", Body: state.RenderBody("x", state.Meta{Parent: parent, Key: "dep"})})
				if err != nil {
					t.Fatal(err)
				}
				if err := f.CloseIssue(ctx, iss.Number, "completed"); err != nil {
					t.Fatal(err)
				}
			},
			[]string{`"dep"`, "no issue"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f, repo, parent := fixture(t)
			tc.seed(t, f, parent)
			n := delegatedSet(t, f, parent, "dep")
			err := Claim(ctx, f, repo, n, "alice")
			if err == nil {
				t.Fatal("want a refusal")
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not mention %s", err, want)
				}
			}
			if strings.Contains(err.Error(), "dismissed") {
				t.Errorf("error %q calls an unmet dependency dismissed", err)
			}
			assertNotClaimed(t, f, n)
		})
	}
}

func TestClaim_DismissedDependencyNeedsAHuman(t *testing.T) {
	f, repo, parent := fixture(t)
	dismissed := addDelegatedDep(t, f, parent, "dismissed-dep")
	addDelegatedDep(t, f, parent, "open-dep")
	if err := Claim(ctx, f, repo, dismissed, "bob"); err != nil {
		t.Fatal(err)
	}
	if err := Dismiss(ctx, f, dismissed, "bob", "not needed"); err != nil {
		t.Fatal(err)
	}
	// Listed after the open one: being dismissed outranks being open, as a wait
	// would never end.
	n := delegatedSet(t, f, parent, "open-dep", "dismissed-dep")
	err := Claim(ctx, f, repo, n, "alice")
	if err == nil {
		t.Fatal("want a refusal")
	}
	for _, want := range []string{`"dismissed-dep"`, "dismissed", "human"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %s", err, want)
		}
	}
	assertNotClaimed(t, f, n)
}

func TestClaim_DependencyLookupFailureIsReturned(t *testing.T) {
	f, repo, parent := fixture(t)
	dep := addDelegatedDep(t, f, parent, "dep")
	if err := f.CloseIssue(ctx, dep, "completed"); err != nil {
		t.Fatal(err)
	}
	n := delegatedSet(t, f, parent, "dep")
	f.FailOn("ListIssues", 0, errors.New("502 bad gateway"))
	err := Claim(ctx, f, repo, n, "alice")
	if err == nil || !strings.Contains(err.Error(), "502") {
		t.Fatalf("got %v, want the API failure", err)
	}
	assertNotClaimed(t, f, n)
}

func TestClaim_NoListingWithoutDependencies(t *testing.T) {
	f, repo, n := fixture(t)
	f.FailOn("ListIssues", 0, errors.New("must not be called"))
	if err := Claim(ctx, f, repo, n, "alice"); err != nil {
		t.Fatalf("a decision with no dependencies has nothing to look up: %v", err)
	}
}

func TestRelease_OnlyClaimant(t *testing.T) {
	f, repo, n := fixture(t)
	if err := Claim(ctx, f, repo, n, "alice"); err != nil {
		t.Fatal(err)
	}
	if err := ReleaseDecision(ctx, f, n, "bob"); err == nil {
		t.Fatal("want error releasing someone else's claim")
	}
	if got := issue(t, f, n).Assignees; !slices.Equal(got, []string{"alice"}) {
		t.Errorf("assignees changed: %v", got)
	}
	if !f.HasRef(state.ClaimRef("decision", n)) {
		t.Error("claim ref was deleted")
	}
}

func TestRelease_ReturnsToOpenAndUnassigns(t *testing.T) {
	f, repo, n := fixture(t)
	if err := Claim(ctx, f, repo, n, "alice"); err != nil {
		t.Fatal(err)
	}
	if err := ReleaseDecision(ctx, f, n, "Alice"); err != nil {
		t.Fatal(err)
	}
	iss := issue(t, f, n)
	if len(iss.Assignees) != 0 || !slices.Contains(iss.Labels, state.StatusOpen) || slices.Contains(iss.Labels, state.StatusInProgress) {
		t.Errorf("issue %+v", iss)
	}
	if err := Claim(ctx, f, repo, n, "bob"); err != nil {
		t.Fatalf("reclaim after release: %v", err)
	}
}

func TestDismiss_RequiresReason(t *testing.T) {
	f, repo, n := fixture(t)
	_ = Claim(ctx, f, repo, n, "alice")
	if err := Dismiss(ctx, f, n, "alice", "  "); err == nil {
		t.Fatal("want error for empty reason")
	}
	if issue(t, f, n).State != "open" {
		t.Fatal("issue closed despite error")
	}
}

func TestDismiss_RequiresClaim(t *testing.T) {
	f, repo, n := fixture(t)
	if err := Dismiss(ctx, f, n, "alice", "dup"); err == nil {
		t.Fatal("want error dismissing unclaimed decision")
	}
	_ = Claim(ctx, f, repo, n, "alice")
	if err := Dismiss(ctx, f, n, "bob", "dup"); err == nil {
		t.Fatal("want error dismissing as non-claimant")
	}
	if issue(t, f, n).State != "open" {
		t.Fatal("issue closed despite error")
	}
}

func TestDismiss_ClosesNotPlannedWithComment(t *testing.T) {
	f, repo, n := fixture(t)
	_ = Claim(ctx, f, repo, n, "alice")
	if err := Dismiss(ctx, f, n, "alice", "out of scope"); err != nil {
		t.Fatal(err)
	}
	iss := issue(t, f, n)
	if iss.State != "closed" || iss.StateReason != "not_planned" {
		t.Errorf("state %s/%s", iss.State, iss.StateReason)
	}
	if !slices.Contains(iss.Labels, state.StatusDismissed) || slices.Contains(iss.Labels, state.StatusInProgress) {
		t.Errorf("labels %v", iss.Labels)
	}
	cs := f.Comments(n)
	if len(cs) != 1 || !strings.Contains(cs[0], "out of scope") {
		t.Errorf("comments %v", cs)
	}
	all, _ := f.ListIssues(ctx, nil, "all")
	if len(all) != 1 {
		t.Errorf("dismiss created issues: %d total", len(all))
	}
}

func TestParseIssueArg(t *testing.T) {
	for in, want := range map[string]int{"42": 42, "#42": 42} {
		if got, err := ParseIssueArg(in); err != nil || got != want {
			t.Errorf("%q: %d, %v", in, got, err)
		}
	}
	if _, err := ParseIssueArg("abc"); err == nil {
		t.Error("abc should fail")
	}
	if _, err := ParseIssueArg("0"); err == nil {
		t.Error("0 should fail")
	}
	_, err := ParseIssueArg("")
	if err == nil || !strings.Contains(err.Error(), "comment") {
		t.Errorf("empty arg error should mention shell comments, got %v", err)
	}
}
