package state

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/IlanEiland1/gitloop/internal/gh"
)

func claimFixture(t *testing.T) (*gh.Fake, int) {
	t.Helper()
	f := gh.NewFake()
	f.SetBranch("main", "basesha")
	iss, err := f.CreateIssue(context.Background(), gh.NewIssue{Title: "t"})
	if err != nil {
		t.Fatal(err)
	}
	return f, iss.Number
}

func assignees(t *testing.T, f *gh.Fake, n int) []string {
	t.Helper()
	iss, err := f.GetIssue(context.Background(), n)
	if err != nil {
		t.Fatal(err)
	}
	return iss.Assignees
}

func TestClaim_OneWinnerUnderRace(t *testing.T) {
	f, n := claimFixture(t)
	var wins, errs atomic.Int32
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := Claim(context.Background(), f, "task", n, "main", "alice")
			if err != nil {
				errs.Add(1)
			}
			if ok {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 || errs.Load() != 0 {
		t.Fatalf("wins=%d errs=%d", wins.Load(), errs.Load())
	}
}

func TestClaim_CreatesRefAndAssigns(t *testing.T) {
	f, n := claimFixture(t)
	ok, err := Claim(context.Background(), f, "decision", n, "main", "alice")
	if err != nil || !ok {
		t.Fatalf("Claim = %v, %v", ok, err)
	}
	if !f.HasRef("refs/gitloop/claims/decision-1") {
		t.Fatal("claim ref not created")
	}
	if got := assignees(t, f, n); len(got) != 1 || got[0] != "alice" {
		t.Fatalf("assignees = %v", got)
	}
}

func TestClaim_ReleaseAllowsReclaim(t *testing.T) {
	f, n := claimFixture(t)
	ctx := context.Background()
	if ok, err := Claim(ctx, f, "task", n, "main", "alice"); !ok || err != nil {
		t.Fatalf("first claim = %v, %v", ok, err)
	}
	if ok, err := Claim(ctx, f, "task", n, "main", "bob"); ok || err != nil {
		t.Fatalf("second claim = %v, %v", ok, err)
	}
	if err := Release(ctx, f, "task", n); err != nil {
		t.Fatal(err)
	}
	if got := assignees(t, f, n); len(got) != 0 {
		t.Fatalf("assignees after release = %v", got)
	}
	if ok, err := Claim(ctx, f, "task", n, "main", "bob"); !ok || err != nil {
		t.Fatalf("reclaim = %v, %v", ok, err)
	}
}

func TestClaim_KindsDoNotCollide(t *testing.T) {
	f, n := claimFixture(t)
	ctx := context.Background()
	if ok, err := Claim(ctx, f, "task", n, "main", "alice"); !ok || err != nil {
		t.Fatalf("task claim = %v, %v", ok, err)
	}
	if ok, err := Claim(ctx, f, "decision", n, "main", "alice"); !ok || err != nil {
		t.Fatalf("decision claim = %v, %v", ok, err)
	}
}

func TestClaim_PropagatesOtherErrors(t *testing.T) {
	boom := errors.New("boom")
	for _, method := range []string{"BranchSHA", "CreateRef"} {
		t.Run(method, func(t *testing.T) {
			f, n := claimFixture(t)
			f.FailOn(method, 0, boom)
			ok, err := Claim(context.Background(), f, "task", n, "main", "alice")
			if ok || !errors.Is(err, boom) {
				t.Fatalf("Claim = %v, %v", ok, err)
			}
		})
	}
}

func TestClaim_AssignFailureReleasesRef(t *testing.T) {
	boom := errors.New("boom")
	f, n := claimFixture(t)
	f.FailOn("SetAssignees", 0, boom)
	ok, err := Claim(context.Background(), f, "task", n, "main", "alice")
	if ok || !errors.Is(err, boom) {
		t.Fatalf("Claim = %v, %v", ok, err)
	}
	if f.HasRef(ClaimRef("task", n)) {
		t.Fatal("half-claim left behind")
	}
}

// cancelOnAssign models the context being cancelled mid-claim, which is what a
// second SIGINT does to a worker.
type cancelOnAssign struct {
	*gh.Fake
	cancel context.CancelFunc
}

func (c cancelOnAssign) SetAssignees(ctx context.Context, n int, logins []string) error {
	c.cancel()
	return ctx.Err()
}

func TestClaim_RollbackSurvivesCancelledContext(t *testing.T) {
	f, n := claimFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ok, err := Claim(ctx, cancelOnAssign{f, cancel}, "task", n, "main", "alice")
	if ok || !errors.Is(err, context.Canceled) {
		t.Fatalf("Claim = %v, %v", ok, err)
	}
	if f.HasRef(ClaimRef("task", n)) {
		t.Fatal("half-claim left behind")
	}
}

func TestClaim_ReportsFailedRollback(t *testing.T) {
	assignErr, deleteErr := errors.New("assign"), errors.New("delete")
	f, n := claimFixture(t)
	f.FailOn("SetAssignees", 0, assignErr)
	f.FailOn("DeleteRef", 0, deleteErr)
	_, err := Claim(context.Background(), f, "task", n, "main", "alice")
	if !errors.Is(err, assignErr) || !errors.Is(err, deleteErr) {
		t.Fatalf("err = %v", err)
	}
}

func TestRelease_MissingRefIsIdempotent(t *testing.T) {
	f, n := claimFixture(t)
	ctx := context.Background()
	if err := Release(ctx, f, "task", n); err != nil {
		t.Fatal(err)
	}
	if err := Release(ctx, f, "task", n); err != nil {
		t.Fatal(err)
	}
}

func TestRelease_PropagatesOtherDeleteErrors(t *testing.T) {
	boom := errors.New("boom")
	f, n := claimFixture(t)
	f.FailOn("DeleteRef", 0, boom)
	if err := Release(context.Background(), f, "task", n); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
}

// The ref is the lock, so it must outlive the assignee: deleting it first would
// let another worker claim and then lose its assignee to our clear.
func TestRelease_KeepsRefUntilAssigneesCleared(t *testing.T) {
	boom := errors.New("boom")
	f, n := claimFixture(t)
	ctx := context.Background()
	if ok, err := Claim(ctx, f, "task", n, "main", "alice"); !ok || err != nil {
		t.Fatalf("claim = %v, %v", ok, err)
	}
	f.FailOn("SetAssignees", 0, boom)
	if err := Release(ctx, f, "task", n); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	if !f.HasRef(ClaimRef("task", n)) {
		t.Fatal("ref deleted before assignees were cleared")
	}
}
