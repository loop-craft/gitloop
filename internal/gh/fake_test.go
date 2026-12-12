package gh

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/loop-craft/gitloop/internal/plan"
)

var ctx = context.Background()

func TestFake_IssuesAndPRsShareNumbers(t *testing.T) {
	f := NewFake()
	iss, _ := f.CreateIssue(ctx, NewIssue{Title: "a"})
	pr, _ := f.CreatePR(ctx, NewPR{Title: "b", Head: "h", Base: "main"})
	if iss.Number != 1 || pr.Number != 2 {
		t.Fatalf("numbers = %d, %d", iss.Number, pr.Number)
	}
	if _, err := f.GetIssue(ctx, pr.Number); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetIssue(pr) err = %v", err)
	}
}

func TestFake_SetNextNumber(t *testing.T) {
	f := NewFake()
	f.SetNextNumber(108)
	iss, _ := f.CreateIssue(ctx, NewIssue{})
	if iss.Number != 108 {
		t.Fatalf("number = %d", iss.Number)
	}
}

func TestFake_RecordsActorAsAuthor(t *testing.T) {
	f := NewFake()
	f.SetActor("alice")
	iss, _ := f.CreateIssue(ctx, NewIssue{})
	pr, _ := f.CreatePR(ctx, NewPR{Head: "h", Base: "main"})
	if iss.Author != "alice" || pr.Author != "alice" {
		t.Fatalf("authors = %q, %q", iss.Author, pr.Author)
	}
	f.SetPRAuthor(pr.Number, "bob")
	got, _ := f.GetPR(ctx, pr.Number)
	if got.Author != "bob" {
		t.Fatalf("author = %q", got.Author)
	}
}

func TestFake_ListIssuesFiltersLabelsAndState(t *testing.T) {
	f := NewFake()
	a, _ := f.CreateIssue(ctx, NewIssue{Labels: []string{"x", "y"}})
	b, _ := f.CreateIssue(ctx, NewIssue{Labels: []string{"x"}})
	f.CreatePR(ctx, NewPR{Head: "h", Base: "main"})
	f.CloseIssue(ctx, b.Number, "not_planned")

	numbers := func(labels []string, state string) string {
		t.Helper()
		got, err := f.ListIssues(ctx, labels, state)
		if err != nil {
			t.Fatal(err)
		}
		var ns []int
		for _, i := range got {
			ns = append(ns, i.Number)
		}
		return fmt.Sprint(ns)
	}
	if got := numbers([]string{"x"}, "all"); got != fmt.Sprint([]int{a.Number, b.Number}) {
		t.Errorf("all = %s", got)
	}
	if got := numbers([]string{"x", "y"}, "all"); got != fmt.Sprint([]int{a.Number}) {
		t.Errorf("both labels = %s", got)
	}
	if got := numbers(nil, "open"); got != fmt.Sprint([]int{a.Number}) {
		t.Errorf("open = %s", got)
	}
	if got := numbers(nil, "closed"); got != fmt.Sprint([]int{b.Number}) {
		t.Errorf("closed = %s", got)
	}
	if _, err := f.ListIssues(ctx, nil, "bogus"); err == nil {
		t.Error("bogus state accepted")
	}
}

func TestFake_ReturnedValuesAreCopies(t *testing.T) {
	f := NewFake()
	iss, _ := f.CreateIssue(ctx, NewIssue{Labels: []string{"x"}})
	iss.Labels[0] = "mutated"
	got, _ := f.GetIssue(ctx, iss.Number)
	if got.Labels[0] != "x" {
		t.Fatal("Fake state aliased to returned slice")
	}
}

func TestFake_EditLabelsAndAssignees(t *testing.T) {
	f := NewFake()
	iss, _ := f.CreateIssue(ctx, NewIssue{Labels: []string{"a", "b"}})
	if err := f.EditLabels(ctx, iss.Number, []string{"c", "a"}, []string{"b", "absent"}); err != nil {
		t.Fatal(err)
	}
	if err := f.SetAssignees(ctx, iss.Number, []string{"alice"}); err != nil {
		t.Fatal(err)
	}
	got, _ := f.GetIssue(ctx, iss.Number)
	if fmt.Sprint(got.Labels) != "[a c]" || fmt.Sprint(got.Assignees) != "[alice]" {
		t.Fatalf("got %+v", got)
	}
	if err := f.EditLabels(ctx, 99, nil, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestFake_CloseIssueRecordsReason(t *testing.T) {
	f := NewFake()
	iss, _ := f.CreateIssue(ctx, NewIssue{})
	if err := f.CloseIssue(ctx, iss.Number, "not_planned"); err != nil {
		t.Fatal(err)
	}
	got, _ := f.GetIssue(ctx, iss.Number)
	if got.State != "closed" || got.StateReason != "not_planned" {
		t.Fatalf("got %+v", got)
	}
	if err := f.CloseIssue(ctx, iss.Number, "because"); err == nil {
		t.Fatal("invalid reason accepted")
	}
}

func TestFake_CommentsOnIssuesAndPRs(t *testing.T) {
	f := NewFake()
	iss, _ := f.CreateIssue(ctx, NewIssue{})
	pr, _ := f.CreatePR(ctx, NewPR{Head: "h", Base: "main"})
	f.Comment(ctx, iss.Number, "one")
	f.Comment(ctx, pr.Number, "two")
	if got := f.Comments(iss.Number); len(got) != 1 || got[0] != "one" {
		t.Fatalf("issue comments = %v", got)
	}
	if got := f.Comments(pr.Number); len(got) != 1 || got[0] != "two" {
		t.Fatalf("PR comments = %v", got)
	}
	if err := f.Comment(ctx, 99, "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestFake_EnsureLabels(t *testing.T) {
	f := NewFake()
	f.EnsureLabels(ctx, []string{"b", "a"})
	f.EnsureLabels(ctx, []string{"a"})
	if got := f.RepoLabels(); fmt.Sprint(got) != "[a b]" {
		t.Fatalf("labels = %v", got)
	}
}

func TestFake_Refs(t *testing.T) {
	f := NewFake()
	f.SetBranch("main", "s1")
	if sha, err := f.BranchSHA(ctx, "main"); err != nil || sha != "s1" {
		t.Fatalf("BranchSHA = %q, %v", sha, err)
	}
	if _, err := f.BranchSHA(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
	ref := "refs/gitloop/claims/task-1"
	if err := f.CreateRef(ctx, ref, "s1"); err != nil {
		t.Fatal(err)
	}
	if err := f.CreateRef(ctx, ref, "s1"); !errors.Is(err, ErrRefExists) {
		t.Fatalf("err = %v", err)
	}
	if err := f.DeleteRef(ctx, ref); err != nil {
		t.Fatal(err)
	}
	if err := f.DeleteRef(ctx, ref); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
	if err := f.CreateRef(ctx, "gitloop/claims/task-1", "s1"); err == nil || errors.Is(err, ErrRefExists) {
		t.Fatalf("short ref name err = %v", err)
	}
}

func TestFake_FindPRByHeadOnlyOpen(t *testing.T) {
	f := NewFake()
	if pr, err := f.FindPRByHead(ctx, "h"); pr != nil || err != nil {
		t.Fatalf("got %v, %v", pr, err)
	}
	created, _ := f.CreatePR(ctx, NewPR{Head: "h", Base: "main"})
	pr, err := f.FindPRByHead(ctx, "h")
	if err != nil || pr == nil || pr.Number != created.Number {
		t.Fatalf("got %v, %v", pr, err)
	}
	if err := f.MergePR(created.Number); err != nil {
		t.Fatal(err)
	}
	if pr, err := f.FindPRByHead(ctx, "h"); pr != nil || err != nil {
		t.Fatalf("merged PR returned: %v, %v", pr, err)
	}
}

func TestFake_DuplicateOpenPRRejected(t *testing.T) {
	f := NewFake()
	f.CreatePR(ctx, NewPR{Head: "h", Base: "main"})
	if _, err := f.CreatePR(ctx, NewPR{Head: "h", Base: "main"}); err == nil {
		t.Fatal("duplicate accepted")
	}
}

func TestFake_PRHeadSHATracksBranch(t *testing.T) {
	f := NewFake()
	f.SetBranch("h", "s1")
	pr, _ := f.CreatePR(ctx, NewPR{Head: "h", Base: "main"})
	if pr.HeadSHA != "s1" {
		t.Fatalf("HeadSHA = %q", pr.HeadSHA)
	}
	f.SetBranch("h", "s2")
	got, _ := f.GetPR(ctx, pr.Number)
	if got.HeadSHA != "s2" {
		t.Fatalf("HeadSHA = %q", got.HeadSHA)
	}
}

func TestFake_Symlinks(t *testing.T) {
	f := NewFake()
	f.SetFile("main", "dir/sub/a.yml", []byte("x"))
	f.SetFile("other", "dir/sub/a.yml", []byte("x"))
	f.SetSymlink("main", "dir/sub")
	for _, p := range []string{"dir/sub", "dir/sub/a.yml"} {
		if _, err := f.GetFile(ctx, p, "main"); !errors.Is(err, ErrSymlink) {
			t.Errorf("%s: err = %v", p, err)
		}
	}
	if _, err := f.GetFile(ctx, "dir/subway", "main"); !errors.Is(err, ErrNotFound) {
		t.Errorf("sibling: err = %v", err)
	}
	if _, err := f.GetFile(ctx, "dir/sub/a.yml", "other"); err != nil {
		t.Errorf("other ref: err = %v", err)
	}
}

func TestFake_Files(t *testing.T) {
	f := NewFake()
	f.SetFile("main", "a.txt", []byte("hello"))
	if b, err := f.GetFile(ctx, "a.txt", "main"); err != nil || string(b) != "hello" {
		t.Fatalf("got %q, %v", b, err)
	}
	if _, err := f.GetFile(ctx, "a.txt", "other"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestFake_ProvenanceSeeds(t *testing.T) {
	f := NewFake()
	f.SetLastCommit("main", "p.yml", "c1")
	if sha, err := f.LastCommitForPath(ctx, "p.yml", "main"); err != nil || sha != "c1" {
		t.Fatalf("got %q, %v", sha, err)
	}
	if _, err := f.LastCommitForPath(ctx, "q.yml", "main"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
	pr, _ := f.CreatePR(ctx, NewPR{Head: "h", Base: "main"})
	f.SetCommitPR("c1", pr.Number)
	if got, err := f.MergedPRForCommit(ctx, "c1"); got != nil || err != nil {
		t.Fatalf("unmerged PR returned: %v, %v", got, err)
	}
	f.MergePR(pr.Number)
	if got, err := f.MergedPRForCommit(ctx, "c1"); err != nil || got == nil || got.Number != pr.Number {
		t.Fatalf("got %v, %v", got, err)
	}
	if got, err := f.MergedPRForCommit(ctx, "c2"); got != nil || err != nil {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestFake_IsTeamMember(t *testing.T) {
	f := NewFake()
	f.AddTeamMember("org", "team", "Alice")
	if ok, err := f.IsTeamMember(ctx, "org", "team", "alice"); !ok || err != nil {
		t.Fatalf("member = %v, %v", ok, err)
	}
	if ok, err := f.IsTeamMember(ctx, "org", "team", "bob"); ok || err != nil {
		t.Fatalf("non-member = %v, %v", ok, err)
	}
	if ok, err := f.IsTeamMember(ctx, "org", "unknown", "alice"); ok || err == nil {
		t.Fatalf("unknown team = %v, %v", ok, err)
	}
}

func TestFake_IsRequiredCheck(t *testing.T) {
	f := NewFake()
	f.SetRequiredCheck("main", "gitloop/audit")
	if ok, err := f.IsRequiredCheck(ctx, "main", "gitloop/audit"); !ok || err != nil {
		t.Fatalf("got %v, %v", ok, err)
	}
	for _, c := range [][2]string{{"main", "other"}, {"dev", "gitloop/audit"}} {
		if ok, err := f.IsRequiredCheck(ctx, c[0], c[1]); ok || err != nil {
			t.Fatalf("%v: got %v, %v", c, ok, err)
		}
	}
}

func TestFake_ListPRFilesAndCap(t *testing.T) {
	f := NewFake()
	pr, _ := f.CreatePR(ctx, NewPR{Head: "h", Base: "main"})
	want := []plan.ChangedFile{{Path: "new", PreviousPath: "old"}}
	f.SetPRFiles(pr.Number, want)
	got, err := f.ListPRFiles(ctx, pr.Number)
	if err != nil || len(got) != 1 || got[0] != want[0] {
		t.Fatalf("got %v, %v", got, err)
	}
	f.SetPRFiles(pr.Number, make([]plan.ChangedFile, 2999))
	if _, err := f.ListPRFiles(ctx, pr.Number); err != nil {
		t.Fatalf("2999 files: %v", err)
	}
	f.SetPRFiles(pr.Number, make([]plan.ChangedFile, 3000))
	if _, err := f.ListPRFiles(ctx, pr.Number); !errors.Is(err, ErrTooManyFiles) {
		t.Fatalf("3000 files: %v", err)
	}
}

func TestFake_EnableAutoMerge(t *testing.T) {
	f := NewFake()
	f.SetBranch("h", "sha1")
	pr, _ := f.CreatePR(ctx, NewPR{Head: "h", Base: "main"})
	if f.AutoMergeEnabled(pr.Number) {
		t.Fatal("enabled before call")
	}
	if err := f.EnableAutoMerge(ctx, pr.Number, "sha0"); err == nil || !strings.Contains(err.Error(), "sha1") {
		t.Fatalf("stale head accepted: %v", err)
	}
	if f.AutoMergeEnabled(pr.Number) {
		t.Fatal("enabled on a stale head")
	}
	if err := f.EnableAutoMerge(ctx, pr.Number, "sha1"); err != nil {
		t.Fatal(err)
	}
	if !f.AutoMergeEnabled(pr.Number) {
		t.Fatal("not recorded")
	}
	if err := f.EnableAutoMerge(ctx, 99, "sha1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestFake_MergePR(t *testing.T) {
	f := NewFake()
	a, _ := f.CreateIssue(ctx, NewIssue{})
	b, _ := f.CreateIssue(ctx, NewIssue{})
	c, _ := f.CreateIssue(ctx, NewIssue{})
	body := fmt.Sprintf("Closes #%d\ncloses #%d\nDecision: #%d", a.Number, b.Number, c.Number)
	pr, _ := f.CreatePR(ctx, NewPR{Body: body, Head: "h", Base: "main"})

	var hooked []PR
	f.OnMerge = func(p PR) {
		hooked = append(hooked, p)
		// The e2e harness seeds the Fake from this hook, so it must not deadlock.
		f.SetBranch("main", "merged")
	}
	if err := f.MergePR(pr.Number); err != nil {
		t.Fatal(err)
	}
	got, _ := f.GetPR(ctx, pr.Number)
	if !got.Merged || got.State != "closed" {
		t.Fatalf("PR = %+v", got)
	}
	if len(hooked) != 1 || !hooked[0].Merged || hooked[0].Number != pr.Number {
		t.Fatalf("hook got %+v", hooked)
	}
	for _, n := range []int{a.Number, b.Number} {
		iss, _ := f.GetIssue(ctx, n)
		if iss.State != "closed" || iss.StateReason != "completed" {
			t.Errorf("issue %d = %+v", n, iss)
		}
	}
	if iss, _ := f.GetIssue(ctx, c.Number); iss.State != "open" {
		t.Errorf("unreferenced issue closed: %+v", iss)
	}
	if err := f.MergePR(pr.Number); err == nil {
		t.Error("second merge accepted")
	}
	if err := f.MergePR(99); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing PR err = %v", err)
	}
}

func TestFake_MergePRLeavesDismissedIssueAlone(t *testing.T) {
	f := NewFake()
	iss, _ := f.CreateIssue(ctx, NewIssue{})
	f.CloseIssue(ctx, iss.Number, "not_planned")
	pr, _ := f.CreatePR(ctx, NewPR{Body: fmt.Sprintf("Closes #%d", iss.Number), Head: "h", Base: "main"})
	f.MergePR(pr.Number)
	if got, _ := f.GetIssue(ctx, iss.Number); got.StateReason != "not_planned" {
		t.Fatalf("got %+v", got)
	}
}

func TestFake_FailOn(t *testing.T) {
	boom := errors.New("boom")
	f := NewFake()
	f.FailOn("CreateIssue", 2, boom)
	for i := range 2 {
		if _, err := f.CreateIssue(ctx, NewIssue{}); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	for range 2 {
		if _, err := f.CreateIssue(ctx, NewIssue{}); !errors.Is(err, boom) {
			t.Fatalf("err = %v", err)
		}
	}
	if got, _ := f.ListIssues(ctx, nil, "all"); len(got) != 2 {
		t.Fatalf("failed call mutated state: %d issues", len(got))
	}
	f.ClearFailure("CreateIssue")
	if _, err := f.CreateIssue(ctx, NewIssue{}); err != nil {
		t.Fatal(err)
	}
}

func TestFake_FailOnDefaultError(t *testing.T) {
	f := NewFake()
	f.FailOn("GetIssue", 0, nil)
	if _, err := f.GetIssue(ctx, 1); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestFake_FailOnUnknownMethodPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("typo in method name did not panic")
		}
	}()
	NewFake().FailOn("CreateIsue", 0, nil)
}

func TestFake_EveryMethodHonoursFailOn(t *testing.T) {
	boom := errors.New("boom")
	calls := map[string]func(*Fake) error{
		"CreateIssue":       func(f *Fake) error { _, e := f.CreateIssue(ctx, NewIssue{}); return e },
		"GetIssue":          func(f *Fake) error { _, e := f.GetIssue(ctx, 1); return e },
		"ListIssues":        func(f *Fake) error { _, e := f.ListIssues(ctx, nil, "all"); return e },
		"EditLabels":        func(f *Fake) error { return f.EditLabels(ctx, 1, nil, nil) },
		"SetAssignees":      func(f *Fake) error { return f.SetAssignees(ctx, 1, nil) },
		"Comment":           func(f *Fake) error { return f.Comment(ctx, 1, "") },
		"CloseIssue":        func(f *Fake) error { return f.CloseIssue(ctx, 1, "completed") },
		"EnsureLabels":      func(f *Fake) error { return f.EnsureLabels(ctx, nil) },
		"BranchSHA":         func(f *Fake) error { _, e := f.BranchSHA(ctx, "m"); return e },
		"CreateRef":         func(f *Fake) error { return f.CreateRef(ctx, "refs/x/y", "s") },
		"DeleteRef":         func(f *Fake) error { return f.DeleteRef(ctx, "refs/x/y") },
		"CreatePR":          func(f *Fake) error { _, e := f.CreatePR(ctx, NewPR{}); return e },
		"FindPRByHead":      func(f *Fake) error { _, e := f.FindPRByHead(ctx, "h"); return e },
		"GetPR":             func(f *Fake) error { _, e := f.GetPR(ctx, 1); return e },
		"ListPRFiles":       func(f *Fake) error { _, e := f.ListPRFiles(ctx, 1); return e },
		"GetFile":           func(f *Fake) error { _, e := f.GetFile(ctx, "p", "r"); return e },
		"LastCommitForPath": func(f *Fake) error { _, e := f.LastCommitForPath(ctx, "p", "r"); return e },
		"MergedPRForCommit": func(f *Fake) error { _, e := f.MergedPRForCommit(ctx, "s"); return e },
		"IsTeamMember":      func(f *Fake) error { _, e := f.IsTeamMember(ctx, "o", "s", "l"); return e },
		"IsRequiredCheck":   func(f *Fake) error { _, e := f.IsRequiredCheck(ctx, "b", "c"); return e },
		"EnableAutoMerge":   func(f *Fake) error { return f.EnableAutoMerge(ctx, 1, "") },
	}
	for name, call := range calls {
		f := NewFake()
		f.FailOn(name, 0, boom)
		if err := call(f); !errors.Is(err, boom) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestFake_HonoursCancelledContext(t *testing.T) {
	f := NewFake()
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := f.CreateIssue(cancelled, NewIssue{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}

func TestFake_ListLabels(t *testing.T) {
	f := NewFake()
	if err := f.EnsureLabels(ctx, []string{"b", "a"}); err != nil {
		t.Fatal(err)
	}
	got, err := f.ListLabels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(got) != "[a b]" {
		t.Fatalf("labels = %v", got)
	}
	f.FailOn("ListLabels", 0, nil)
	if _, err := f.ListLabels(ctx); err == nil {
		t.Fatal("want injected failure")
	}
}
