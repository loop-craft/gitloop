package authority

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/IlanEiland1/gitloop/internal/config"
	"github.com/IlanEiland1/gitloop/internal/gh"
	"github.com/IlanEiland1/gitloop/internal/plan"
)

var ctx = context.Background()

func provFixture(t *testing.T, author, base string) (*gh.Fake, *config.Repo, *plan.Plan) {
	t.Helper()
	return provFixtureFrom(t, author, base, plan.Branch(7))
}

func provFixtureFrom(t *testing.T, author, base, head string) (*gh.Fake, *config.Repo, *plan.Plan) {
	t.Helper()
	f := gh.NewFake()
	f.SetBranch("main", "base")
	f.SetBranch(head, "head")
	f.SetActor(author)
	pr, err := f.CreatePR(ctx, gh.NewPR{Title: "plan", Head: head, Base: base})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.MergePR(pr.Number); err != nil {
		t.Fatal(err)
	}
	f.SetLastCommit("main", plan.Path(7), "c1")
	f.SetCommitPR("c1", pr.Number)
	repo := &config.Repo{Domains: map[string]config.DomainAuthority{
		"backend": {Users: []string{"Alice"}},
	}}
	return f, repo, &plan.Plan{DecisionID: 7, Domain: "backend"}
}

func TestProvenance_OK(t *testing.T) {
	f, repo, p := provFixture(t, "alice", "main")
	got, err := VerifyPlanProvenance(ctx, f, repo, p, "main")
	if err != nil || got != "alice" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestProvenance_DirectPushFails(t *testing.T) {
	f, repo, p := provFixture(t, "alice", "main")
	f.SetLastCommit("main", plan.Path(7), "direct")
	if _, err := VerifyPlanProvenance(ctx, f, repo, p, "main"); err == nil {
		t.Fatal("want error for commit without PR")
	}
}

func TestProvenance_NonMemberFails(t *testing.T) {
	f, repo, p := provFixture(t, "mallory", "main")
	if _, err := VerifyPlanProvenance(ctx, f, repo, p, "main"); err == nil {
		t.Fatal("want error for non-member author")
	}
}

func TestProvenance_PlanFromOtherBranchFails(t *testing.T) {
	for _, head := range []string{
		"feature/x",
		"Gitloop/d7/plan",
		"gitloop/D7/plan",
		"gitloop/d8/plan",
		"gitloop/d7/t9-x",
		"gitloop/d7/plan-2",
	} {
		t.Run(head, func(t *testing.T) {
			f, repo, p := provFixtureFrom(t, "alice", "main", head) // alice is a domain member
			_, err := VerifyPlanProvenance(ctx, f, repo, p, "main")
			if err == nil || !strings.Contains(err.Error(), plan.Branch(7)) {
				t.Fatalf("want an error naming %s, got %v", plan.Branch(7), err)
			}
			// A denial, not a failed API call: callers report it as the plan's fault.
			if errors.Unwrap(err) != nil {
				t.Fatalf("denial wraps %v", errors.Unwrap(err))
			}
		})
	}
}

func TestProvenance_TeamAndUserListBothWork(t *testing.T) {
	f, repo, p := provFixture(t, "bob", "main")
	repo.Domains["backend"] = config.DomainAuthority{Team: "org/be"}
	f.AddTeamMember("org", "be", "bob")
	if got, err := VerifyPlanProvenance(ctx, f, repo, p, "main"); err != nil || got != "bob" {
		t.Fatalf("team: got %q, %v", got, err)
	}
	repo.Domains["backend"] = config.DomainAuthority{Users: []string{"BOB"}}
	if got, err := VerifyPlanProvenance(ctx, f, repo, p, "main"); err != nil || got != "bob" {
		t.Fatalf("users: got %q, %v", got, err)
	}
}

func TestProvenance_TeamLookupErrorIsError(t *testing.T) {
	f, repo, p := provFixture(t, "bob", "main")
	repo.Domains["backend"] = config.DomainAuthority{Team: "org/missing"}
	_, err := VerifyPlanProvenance(ctx, f, repo, p, "main")
	if err == nil || !errors.Is(err, gh.ErrNotFound) {
		t.Fatalf("want wrapped ErrNotFound, got %v", err)
	}
}

func TestProvenance_WrongBaseFails(t *testing.T) {
	f, repo, p := provFixture(t, "alice", "release")
	_, err := VerifyPlanProvenance(ctx, f, repo, p, "main")
	if err == nil || !strings.Contains(err.Error(), "release") {
		t.Fatalf("want base mismatch error, got %v", err)
	}
}

func TestProvenance_EmptyOrUnknownDomainFails(t *testing.T) {
	f, repo, p := provFixture(t, "alice", "main")
	p.Domain = ""
	if _, err := VerifyPlanProvenance(ctx, f, repo, p, "main"); err == nil {
		t.Fatal("want error for empty domain")
	}
	p.Domain = "nope"
	if _, err := VerifyPlanProvenance(ctx, f, repo, p, "main"); err == nil {
		t.Fatal("want error for unconfigured domain")
	}
}

func TestIsMember_CaseInsensitiveUsers(t *testing.T) {
	f := gh.NewFake()
	a := config.DomainAuthority{Users: []string{"Alice"}}
	for login, want := range map[string]bool{"alice": true, "ALICE": true, "bob": false, "": false} {
		got, err := IsMember(ctx, f, a, login)
		if err != nil || got != want {
			t.Errorf("%q: got %v, %v", login, got, err)
		}
	}
}

func TestIsMember_TeamLookupErrorNeverFalse(t *testing.T) {
	f := gh.NewFake()
	got, err := IsMember(ctx, f, config.DomainAuthority{Team: "org/none"}, "x")
	if err == nil || got {
		t.Fatalf("got %v, %v", got, err)
	}
}
