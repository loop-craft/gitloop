package decision

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/IlanEiland1/gitloop/internal/plan"
	"github.com/IlanEiland1/gitloop/internal/state"
)

func (e *gitEnv) writePlan(t *testing.T, content string) {
	t.Helper()
	writeFile(t, e.primary.Dir, plan.Path(e.n), content)
}

func (e *gitEnv) resolve() (int, error) {
	n, _, err := e.resolveOutput()
	return n, err
}

func (e *gitEnv) resolveOutput() (int, string, error) {
	var out bytes.Buffer
	n, err := Resolve(ctx, e.f, e.primary, e.repo, e.n, "alice", &out)
	return n, out.String(), err
}

func (e *gitEnv) localPlan() string {
	return filepath.Join(e.primary.Dir, filepath.FromSlash(plan.Path(e.n)))
}

func (e *gitEnv) assertLocalPlanGone(t *testing.T) {
	t.Helper()
	if _, err := os.Lstat(e.localPlan()); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("local plan copy is still there: %v", err)
	}
}

func (e *gitEnv) assertLocalPlanHolds(t *testing.T, want string) {
	t.Helper()
	got, err := os.ReadFile(e.localPlan())
	if err != nil {
		t.Fatalf("local plan copy: %v", err)
	}
	if string(got) != want {
		t.Errorf("local plan copy %q, want %q", got, want)
	}
}

func (e *gitEnv) planBranch() string { return fmt.Sprintf("gitloop/d%d/plan", e.n) }

func (e *gitEnv) originHasPlanBranch(t *testing.T) bool {
	t.Helper()
	return runGit(t, e.origin, "for-each-ref", "refs/heads/"+e.planBranch()) != ""
}

func (e *gitEnv) assertNoPR(t *testing.T) {
	t.Helper()
	pr, err := e.f.FindPRByHead(ctx, e.planBranch())
	if err != nil {
		t.Fatal(err)
	}
	if pr != nil {
		t.Errorf("unexpected PR #%d", pr.Number)
	}
	if e.originHasPlanBranch(t) {
		t.Error("plan branch reached origin")
	}
}

func TestResolve_PRContainsOnlyPlanFile(t *testing.T) {
	e := newGitEnv(t)
	// A dirty primary: unstaged edit, staged file, and an untracked file.
	writeFile(t, e.primary.Dir, "README.md", "local edit\n")
	writeFile(t, e.primary.Dir, "staged.txt", "staged\n")
	runGit(t, e.primary.Dir, "add", "staged.txt")
	writeFile(t, e.primary.Dir, "untracked.txt", "untracked\n")
	head := runGit(t, e.primary.Dir, "rev-parse", "HEAD")
	branch := runGit(t, e.primary.Dir, "symbolic-ref", "HEAD")
	statusBefore := runGit(t, e.primary.Dir, "status", "--porcelain", "-uall")
	e.writePlan(t, validPlanYAML(e.n, "backend"))

	prN, err := e.resolve()
	if err != nil {
		t.Fatal(err)
	}

	pr, err := e.f.GetPR(ctx, prN)
	if err != nil {
		t.Fatal(err)
	}
	if pr.Head != e.planBranch() || pr.Base != "main" {
		t.Errorf("PR %s -> %s", pr.Head, pr.Base)
	}
	if !strings.Contains(pr.Body, fmt.Sprintf("Decision: #%d", e.n)) {
		t.Errorf("body lacks decision reference: %q", pr.Body)
	}

	// The fake doesn't check that the head exists, so ask the bare origin.
	ref := "refs/heads/" + e.planBranch()
	files := runGit(t, e.origin, "diff", "--name-only", "refs/heads/main..."+ref)
	if files != plan.Path(e.n) {
		t.Errorf("origin branch changes %q, want only the plan", files)
	}
	if got := runGit(t, e.origin, "rev-parse", ref+"~1"); got != runGit(t, e.origin, "rev-parse", "refs/heads/main") {
		t.Errorf("branch should be one commit on origin/main, parent %s", got)
	}
	if got := runGit(t, e.origin, "show", ref+":"+plan.Path(e.n)); got != strings.TrimSpace(validPlanYAML(e.n, "backend")) {
		t.Errorf("committed plan: %q", got)
	}

	// The primary checkout is exactly as it was before the session wrote the plan.
	if got := runGit(t, e.primary.Dir, "rev-parse", "HEAD"); got != head {
		t.Errorf("HEAD moved to %s", got)
	}
	if got := runGit(t, e.primary.Dir, "symbolic-ref", "HEAD"); got != branch {
		t.Errorf("switched to %s", got)
	}
	if got := runGit(t, e.primary.Dir, "status", "--porcelain", "-uall"); got != statusBefore {
		t.Errorf("status changed:\n%s\nwant:\n%s", got, statusBefore)
	}
	if got, _ := os.ReadFile(filepath.Join(e.primary.Dir, "README.md")); string(got) != "local edit\n" {
		t.Errorf("README: %q", got)
	}
	if out := runGit(t, e.primary.Dir, "worktree", "list", "--porcelain"); strings.Count(out, "worktree ") != 1 {
		t.Errorf("temporary worktree remains:\n%s", out)
	}
}

func TestResolve_BuildsOnOriginBaseNotLocalHead(t *testing.T) {
	e := newGitEnv(t)
	writeFile(t, e.primary.Dir, "local-only.txt", "unpushed\n")
	runGit(t, e.primary.Dir, "add", "-A")
	runGit(t, e.primary.Dir, "commit", "-q", "-m", "unpushed work")
	e.writePlan(t, validPlanYAML(e.n, "backend"))
	if _, err := e.resolve(); err != nil {
		t.Fatal(err)
	}
	files := runGit(t, e.origin, "diff", "--name-only", "refs/heads/main...refs/heads/"+e.planBranch())
	if files != plan.Path(e.n) {
		t.Errorf("origin branch changes %q", files)
	}
}

func TestResolve_DecisionStaysInProgress(t *testing.T) {
	e := newGitEnv(t)
	e.writePlan(t, validPlanYAML(e.n, "backend"))
	if _, err := e.resolve(); err != nil {
		t.Fatal(err)
	}
	iss := issue(t, e.f, e.n)
	if iss.State != "open" || !slices.Contains(iss.Labels, state.StatusInProgress) || slices.Contains(iss.Labels, state.StatusResolved) {
		t.Errorf("decision is %s with %v", iss.State, iss.Labels)
	}
}

func TestResolve_NoClosingKeywords(t *testing.T) {
	e := newGitEnv(t)
	// Plan text is agent-written. If it reached the PR body or a commit message,
	// GitHub would close the decision on merge, before spawn gets to run.
	yml := strings.Replace(validPlanYAML(e.n, "backend"), "title: Pick a DB",
		fmt.Sprintf("title: Closes #%d", e.n), 1)
	yml = strings.Replace(yml, "summary: Use Postgres.", fmt.Sprintf("summary: Fixes #%d", e.n), 1)
	e.writePlan(t, yml)
	prN, err := e.resolve()
	if err != nil {
		t.Fatal(err)
	}
	pr, err := e.f.GetPR(ctx, prN)
	if err != nil {
		t.Fatal(err)
	}
	msg := runGit(t, e.origin, "log", "-1", "--format=%B", "refs/heads/"+e.planBranch())
	closing := regexp.MustCompile(`(?i)\b(close[sd]?|fix(e[sd])?|resolve[sd]?)\b:?\s+#\d+`)
	for what, text := range map[string]string{"title": pr.Title, "body": pr.Body, "commit": msg} {
		if m := closing.FindString(text); m != "" {
			t.Errorf("%s contains closing keyword %q: %q", what, m, text)
		}
	}
}

func TestResolve_InvalidPlanOpensNoPR(t *testing.T) {
	cases := map[string]func(n int) string{
		"unparseable":   func(int) string { return "version: [unterminated" },
		"unknown field": func(int) string { return "bogus: 1\n" },
		"not resolved": func(n int) string {
			return strings.Replace(validPlanYAML(n, "backend"), "status: resolved", "status: draft", 1)
		},
		"unknown task domain": func(n int) string {
			return strings.Replace(validPlanYAML(n, "backend"), "    domain: backend", "    domain: nope", 1)
		},
	}
	for name, yml := range cases {
		t.Run(name, func(t *testing.T) {
			e := newGitEnv(t)
			e.writePlan(t, yml(e.n))
			if _, err := e.resolve(); err == nil {
				t.Fatal("want error")
			}
			e.assertNoPR(t)
		})
	}
}

func TestResolve_MissingPlanIsClearError(t *testing.T) {
	e := newGitEnv(t)
	_, err := e.resolve()
	if err == nil || !strings.Contains(err.Error(), plan.Path(e.n)) {
		t.Fatalf("want error naming the plan path, got %v", err)
	}
	e.assertNoPR(t)
}

func TestResolve_MismatchedDecisionID(t *testing.T) {
	e := newGitEnv(t)
	e.writePlan(t, validPlanYAML(e.n+1, "backend"))
	_, err := e.resolve()
	if err == nil || !strings.Contains(err.Error(), "decision_id") {
		t.Fatalf("got %v", err)
	}
	e.assertNoPR(t)
}

func TestResolve_MismatchedDomain(t *testing.T) {
	e := newGitEnv(t)
	e.writePlan(t, validPlanYAML(e.n, "frontend"))
	_, err := e.resolve()
	if err == nil || !strings.Contains(err.Error(), "domain") {
		t.Fatalf("got %v", err)
	}
	e.assertNoPR(t)
}

func TestResolve_RequiresClaimByCaller(t *testing.T) {
	e := newGitEnv(t)
	e.writePlan(t, validPlanYAML(e.n, "backend"))
	if _, err := Resolve(ctx, e.f, e.primary, e.repo, e.n, "bob", io.Discard); err == nil {
		t.Fatal("want error for non-assignee")
	}
	e.assertNoPR(t)

	if err := e.f.EditLabels(ctx, e.n, []string{state.StatusOpen}, []string{state.StatusInProgress}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.resolve(); err == nil {
		t.Fatal("want error when not in progress")
	}
	e.assertNoPR(t)
}

func TestResolve_RejectsSymlinkedPlan(t *testing.T) {
	e := newGitEnv(t)
	outside := filepath.Join(t.TempDir(), "plan.yml")
	if err := os.WriteFile(outside, []byte(validPlanYAML(e.n, "backend")), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(filepath.Join(e.primary.Dir, plan.Path(e.n))), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(e.primary.Dir, plan.Path(e.n))); err != nil {
		t.Fatal(err)
	}
	if _, err := e.resolve(); err == nil {
		t.Fatal("want error")
	}
	e.assertNoPR(t)
}

func TestResolve_RerunReusesExistingPR(t *testing.T) {
	e := newGitEnv(t)
	e.writePlan(t, validPlanYAML(e.n, "backend"))
	first, err := e.resolve()
	if err != nil {
		t.Fatal(err)
	}
	ref := "refs/heads/" + e.planBranch()
	tip := runGit(t, e.origin, "rev-parse", ref)

	// The same plan again, as a repeated session would leave it.
	e.writePlan(t, validPlanYAML(e.n, "backend"))
	second, err := e.resolve()
	if err != nil {
		t.Fatalf("a rerun with no changes must not fail: %v", err)
	}
	if second != first {
		t.Errorf("PR #%d, want reuse of #%d", second, first)
	}
	if got := runGit(t, e.origin, "rev-parse", ref); got != tip {
		t.Errorf("unchanged plan moved the branch from %s to %s", tip, got)
	}
	e.assertLocalPlanGone(t)
}

func TestResolve_RefusesAnotherAuthorsOpenPR(t *testing.T) {
	// alice opened the PR, released, and bob claimed: bob's push would land in a PR
	// whose recorded author is no longer an assignee.
	setup := func(t *testing.T) (*gitEnv, int, string) {
		e := newGitEnv(t)
		e.writePlan(t, validPlanYAML(e.n, "backend"))
		first, err := e.resolve()
		if err != nil {
			t.Fatal(err)
		}
		if err := ReleaseDecision(ctx, e.f, e.n, "alice"); err != nil {
			t.Fatal(err)
		}
		if err := Claim(ctx, e.f, e.repo, e.n, "bob"); err != nil {
			t.Fatal(err)
		}
		return e, first, runGit(t, e.origin, "rev-parse", "refs/heads/"+e.planBranch())
	}
	resolveAsBob := func(e *gitEnv) error {
		_, err := Resolve(ctx, e.f, e.primary, e.repo, e.n, "bob", io.Discard)
		return err
	}
	check := func(t *testing.T, e *gitEnv, err error, pr int, tip, content string) {
		t.Helper()
		if err == nil {
			t.Fatal("want an error")
		}
		for _, want := range []string{fmt.Sprintf("#%d", pr), `"alice"`, "close it"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%q does not say %q", err, want)
			}
		}
		if got := runGit(t, e.origin, "rev-parse", "refs/heads/"+e.planBranch()); got != tip {
			t.Errorf("branch moved from %s to %s", tip, got)
		}
		e.assertLocalPlanHolds(t, content)
	}

	t.Run("changed plan is not pushed", func(t *testing.T) {
		e, pr, tip := setup(t)
		changed := strings.Replace(validPlanYAML(e.n, "backend"), "Use Postgres.", "Use SQLite.", 1)
		if changed == validPlanYAML(e.n, "backend") {
			t.Fatal("the plan did not change")
		}
		e.writePlan(t, changed)
		check(t, e, resolveAsBob(e), pr, tip, changed)
	})
	t.Run("same plan is refused too", func(t *testing.T) {
		e, pr, tip := setup(t)
		e.writePlan(t, validPlanYAML(e.n, "backend"))
		check(t, e, resolveAsBob(e), pr, tip, validPlanYAML(e.n, "backend"))
	})
	t.Run("author differing only in case is yours", func(t *testing.T) {
		e := newGitEnv(t)
		e.f.SetActor("ALICE")
		e.writePlan(t, validPlanYAML(e.n, "backend"))
		first, err := e.resolve()
		if err != nil {
			t.Fatal(err)
		}
		e.writePlan(t, validPlanYAML(e.n, "backend"))
		if second, err := e.resolve(); err != nil || second != first {
			t.Fatalf("got #%d, %v, want #%d", second, err, first)
		}
	})
}

func TestResolve_RemovesLocalCopyAndSaysSo(t *testing.T) {
	e := newGitEnv(t)
	e.writePlan(t, validPlanYAML(e.n, "backend"))
	writeFile(t, e.primary.Dir, ".gitloop/plans/decision-999.yml", "another decision's\n")
	writeFile(t, e.primary.Dir, plan.Path(e.n)+".failed", "a draft\n")

	pr, out, err := e.resolveOutput()
	if err != nil {
		t.Fatal(err)
	}
	e.assertLocalPlanGone(t)
	for _, want := range []string{plan.Path(e.n), e.planBranch(), fmt.Sprintf("#%d", pr)} {
		if !strings.Contains(out, want) {
			t.Errorf("output does not name %q:\n%s", want, out)
		}
	}
	for _, kept := range []string{".gitloop/plans/decision-999.yml", plan.Path(e.n) + ".failed"} {
		if _, err := os.Stat(filepath.Join(e.primary.Dir, filepath.FromSlash(kept))); err != nil {
			t.Errorf("%s must stay: %v", kept, err)
		}
	}
}

func TestResolve_RerunWithoutLocalCopyReportsOpenPR(t *testing.T) {
	e := newGitEnv(t)
	e.writePlan(t, validPlanYAML(e.n, "backend"))
	first, err := e.resolve()
	if err != nil {
		t.Fatal(err)
	}
	ref := "refs/heads/" + e.planBranch()
	tip := runGit(t, e.origin, "rev-parse", ref)

	second, out, err := e.resolveOutput()
	if err != nil {
		t.Fatalf("a rerun with no local copy and an open PR must not fail: %v", err)
	}
	if second != first {
		t.Errorf("PR #%d, want #%d", second, first)
	}
	for _, want := range []string{e.planBranch(), fmt.Sprintf("#%d", first)} {
		if !strings.Contains(out, want) {
			t.Errorf("output does not name %q:\n%s", want, out)
		}
	}
	if got := runGit(t, e.origin, "rev-parse", ref); got != tip {
		t.Errorf("branch moved from %s to %s", tip, got)
	}
}

func TestResolve_RerunWithoutLocalCopyStillRequiresClaim(t *testing.T) {
	e := newGitEnv(t)
	e.writePlan(t, validPlanYAML(e.n, "backend"))
	if _, err := e.resolve(); err != nil {
		t.Fatal(err)
	}
	if _, err := Resolve(ctx, e.f, e.primary, e.repo, e.n, "bob", io.Discard); err == nil {
		t.Fatal("want error for non-assignee")
	}
}

func TestResolve_NoLocalCopyAPIFailureIsReturned(t *testing.T) {
	e := newGitEnv(t)
	e.f.FailOn("FindPRByHead", 0, errors.New("502 bad gateway"))
	_, err := e.resolve()
	if err == nil || !strings.Contains(err.Error(), "502") {
		t.Fatalf("got %v, want the API failure, not a claim that there is no plan", err)
	}
}

func TestResolve_KeepsLocalCopyWhenPushFails(t *testing.T) {
	e := newGitEnv(t)
	e.writePlan(t, validPlanYAML(e.n, "backend"))
	writeFile(t, e.origin, "hooks/pre-receive", "#!/bin/sh\nexit 1\n")
	if err := os.Chmod(filepath.Join(e.origin, "hooks", "pre-receive"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := e.resolve(); err == nil {
		t.Fatal("want the push failure")
	}
	e.assertLocalPlanHolds(t, validPlanYAML(e.n, "backend"))
}

func TestResolve_KeepsLocalCopyUnlessTheBranchIsConfirmed(t *testing.T) {
	e := newGitEnv(t)
	e.writePlan(t, validPlanYAML(e.n, "backend"))
	// The push succeeds, but what the remote then holds isn't the plan.
	writeFile(t, e.origin, "hooks/post-receive", fmt.Sprintf("#!/bin/sh\ngit update-ref refs/heads/%s refs/heads/main\n", e.planBranch()))
	if err := os.Chmod(filepath.Join(e.origin, "hooks", "post-receive"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, out, err := e.resolveOutput()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "warning") {
		t.Errorf("no warning:\n%s", out)
	}
	e.assertLocalPlanHolds(t, validPlanYAML(e.n, "backend"))
}

func TestResolve_RemovalFailureIsAWarning(t *testing.T) {
	e := newGitEnv(t)
	e.writePlan(t, validPlanYAML(e.n, "backend"))
	dir := filepath.Dir(e.localPlan())
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	pr, out, err := e.resolveOutput()
	if err != nil {
		t.Fatalf("the PR is open, so this must not fail: %v", err)
	}
	if pr == 0 || !strings.Contains(out, "warning") || !strings.Contains(out, plan.Path(e.n)) {
		t.Errorf("PR #%d, output:\n%s", pr, out)
	}
	e.assertLocalPlanHolds(t, validPlanYAML(e.n, "backend"))
}

func TestRemoveLocalPlan_LeavesAnythingButTheResolvedRegularFile(t *testing.T) {
	const rel = ".gitloop/plans/decision-1.yml"
	data := []byte("plan\n")
	t.Run("symlink", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(t.TempDir(), "target")
		if err := os.WriteFile(target, data, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(dir, ".gitloop", "plans"), 0o755); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if err := removeLocalPlan(dir, rel, data); err == nil {
			t.Error("want an error for a symlink")
		}
		if _, err := os.Lstat(link); err != nil {
			t.Errorf("symlink removed: %v", err)
		}
		if _, err := os.Stat(target); err != nil {
			t.Errorf("target removed: %v", err)
		}
	})
	t.Run("edited since it was read", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(t, dir, rel, "edited during the push\n")
		if err := removeLocalPlan(dir, rel, data); err == nil {
			t.Error("want an error for a changed file")
		}
		if got, _ := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel))); string(got) != "edited during the push\n" {
			t.Errorf("file holds %q", got)
		}
	})
	t.Run("regular file with the resolved content", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(t, dir, rel, string(data))
		if err := removeLocalPlan(dir, rel, data); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(rel))); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("file still there: %v", err)
		}
	})
}

func TestResolve_RerunWithChangedPlanUpdatesSamePR(t *testing.T) {
	e := newGitEnv(t)
	e.writePlan(t, validPlanYAML(e.n, "backend"))
	first, err := e.resolve()
	if err != nil {
		t.Fatal(err)
	}
	changed := strings.Replace(validPlanYAML(e.n, "backend"), "Use Postgres.", "Use SQLite.", 1)
	e.writePlan(t, changed)
	second, err := e.resolve()
	if err != nil {
		t.Fatalf("the branch was recreated from base, so this needs a forced update: %v", err)
	}
	if second != first {
		t.Errorf("PR #%d, want reuse of #%d", second, first)
	}
	ref := "refs/heads/" + e.planBranch()
	if got := runGit(t, e.origin, "show", ref+":"+plan.Path(e.n)); !strings.Contains(got, "Use SQLite.") {
		t.Errorf("origin plan not updated: %s", got)
	}
	if got := runGit(t, e.origin, "diff", "--name-only", "refs/heads/main..."+ref); got != plan.Path(e.n) {
		t.Errorf("origin branch changes %q", got)
	}
	e.assertLocalPlanGone(t)
}

func TestResolve_RerunPushesWhenOriginLostTheBranch(t *testing.T) {
	e := newGitEnv(t)
	e.writePlan(t, validPlanYAML(e.n, "backend"))
	if _, err := e.resolve(); err != nil {
		t.Fatal(err)
	}
	runGit(t, e.origin, "branch", "-D", e.planBranch())
	e.writePlan(t, validPlanYAML(e.n, "backend"))
	if _, err := e.resolve(); err != nil {
		t.Fatal(err)
	}
	if !e.originHasPlanBranch(t) {
		t.Error("the deleted branch must be pushed again, not assumed from a stale tracking ref")
	}
}

func TestResolve_RerunReplacesBranchWithExtraFiles(t *testing.T) {
	e := newGitEnv(t)
	e.writePlan(t, validPlanYAML(e.n, "backend"))
	if _, err := e.resolve(); err != nil {
		t.Fatal(err)
	}
	// Someone added a file to the plan branch: same plan, no longer plan-only.
	other := filepath.Join(t.TempDir(), "other")
	runGit(t, filepath.Dir(other), "clone", "-q", "-b", e.planBranch(), e.origin, other)
	writeFile(t, other, "extra.txt", "x\n")
	runGit(t, other, "add", "-A")
	runGit(t, other, "commit", "-q", "-m", "extra")
	runGit(t, other, "push", "-q", "origin", "HEAD:"+e.planBranch())

	e.writePlan(t, validPlanYAML(e.n, "backend"))
	if _, err := e.resolve(); err != nil {
		t.Fatal(err)
	}
	got := runGit(t, e.origin, "diff", "--name-only", "refs/heads/main...refs/heads/"+e.planBranch())
	if got != plan.Path(e.n) {
		t.Errorf("origin branch changes %q, want only the plan", got)
	}
}

func TestResolve_PlanAlreadyOnBaseIsClearError(t *testing.T) {
	e := newGitEnv(t)
	e.writePlan(t, validPlanYAML(e.n, "backend"))
	runGit(t, e.primary.Dir, "add", "-A")
	runGit(t, e.primary.Dir, "commit", "-q", "-m", "plan landed")
	runGit(t, e.primary.Dir, "push", "-q", "origin", "main")
	_, err := e.resolve()
	if err == nil || !strings.Contains(err.Error(), "already") {
		t.Fatalf("got %v", err)
	}
	e.assertNoPR(t)
}

func TestResolve_RerunAfterFailedPRCreation(t *testing.T) {
	e := newGitEnv(t)
	e.writePlan(t, validPlanYAML(e.n, "backend"))
	e.f.FailOn("CreatePR", 0, nil)
	if _, err := e.resolve(); err == nil {
		t.Fatal("want the CreatePR failure surfaced")
	}
	// With no PR yet, the local copy is the only way to run this again.
	e.assertLocalPlanHolds(t, validPlanYAML(e.n, "backend"))
	e.f.ClearFailure("CreatePR")
	prN, err := e.resolve()
	if err != nil {
		t.Fatalf("rerun after a failed PR creation: %v", err)
	}
	if pr, err := e.f.FindPRByHead(ctx, e.planBranch()); err != nil || pr == nil || pr.Number != prN {
		t.Errorf("PR %+v, %v", pr, err)
	}
	e.assertLocalPlanGone(t)
}
