package decision

import (
	"context"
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
