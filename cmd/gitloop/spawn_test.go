package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/loop-craft/gitloop/internal/config"
	"github.com/loop-craft/gitloop/internal/gh"
	"github.com/loop-craft/gitloop/internal/gitx"
	"github.com/loop-craft/gitloop/internal/plan"
	"github.com/loop-craft/gitloop/internal/state"
)

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=test@example.com"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, dir, rel string) {
	t.Helper()
	full := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(rel), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestChangedPlanFiles(t *testing.T) {
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q", "-b", "main")
	write(t, dir, ".gitloop/plans/decision-1.yml")
	write(t, dir, ".gitloop/plans/decision-2.yml")
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "commit", "-q", "-m", "one")
	base := gitIn(t, dir, "rev-parse", "HEAD")

	write(t, dir, ".gitloop/plans/decision-3.yml")
	write(t, dir, ".gitloop/plans/decision-4.yml.failed")
	write(t, dir, ".gitloop/plans/sub/decision-5.yml")
	write(t, dir, "README.md")
	if err := os.Remove(filepath.Join(dir, ".gitloop/plans/decision-2.yml")); err != nil {
		t.Fatal(err)
	}
	gitIn(t, dir, "add", "-A")
	gitIn(t, dir, "commit", "-q", "-m", "two")

	repo := gitx.Repo{Dir: dir}
	ctx := context.Background()

	got, err := changedPlanFiles(ctx, repo, base)
	if err != nil {
		t.Fatal(err)
	}
	// decision-2 was deleted: it is listed here and skipped when read.
	want := []string{".gitloop/plans/decision-2.yml", ".gitloop/plans/decision-3.yml"}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("since sha: got %v, want %v", got, want)
	}

	for _, since := range []string{"", strings.Repeat("0", 40)} {
		got, err := changedPlanFiles(ctx, repo, since)
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(got)
		want := []string{".gitloop/plans/decision-1.yml", ".gitloop/plans/decision-3.yml"}
		if !slices.Equal(got, want) {
			t.Fatalf("since %q: got %v, want %v", since, got, want)
		}
	}
}

// spawnRepo is a checkout with a regular repo config and no plans, with the
// environment spawn needs to reach its file reads. GitHub calls go to a closed
// local port, so they fail without leaving the machine.
func spawnRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q", "-b", "main")
	writeContent(t, dir, ".gitloop/config.yml", "domains: {}\n")
	t.Chdir(dir)
	t.Setenv("GITHUB_REPOSITORY", "o/r")
	t.Setenv("GH_TOKEN", "x")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")
	return dir
}

func writeContent(t *testing.T, dir, rel, content string) {
	t.Helper()
	write(t, dir, rel)
	if err := os.WriteFile(filepath.Join(dir, rel), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func link(t *testing.T, dir, rel, target string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, rel)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, rel)); err != nil {
		t.Fatal(err)
	}
}

func spawnErr(t *testing.T) error {
	t.Helper()
	root := newRootCmd()
	root.SetOut(new(bytes.Buffer))
	root.SetArgs([]string{"spawn"})
	return root.Execute()
}

func TestSpawn_RejectsSymlinkedPlan(t *testing.T) {
	t.Run("at the file", func(t *testing.T) {
		dir := spawnRepo(t)
		writeContent(t, dir, "elsewhere.yml", "not read")
		link(t, dir, ".gitloop/plans/decision-1.yml", "../../elsewhere.yml")
		if err := spawnErr(t); err == nil || !strings.Contains(err.Error(), "symlink") || !strings.Contains(err.Error(), "127.0.0.1:1") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("at the plans directory", func(t *testing.T) {
		dir := spawnRepo(t)
		writeContent(t, dir, "real/decision-1.yml", "not read")
		link(t, dir, ".gitloop/plans", "../real")
		if err := spawnErr(t); err == nil || !strings.Contains(err.Error(), "symlink") || !strings.Contains(err.Error(), "127.0.0.1:1") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestSpawn_RejectsSymlinkedRepoConfig(t *testing.T) {
	t.Run("at the file", func(t *testing.T) {
		dir := spawnRepo(t)
		if err := os.Rename(filepath.Join(dir, ".gitloop/config.yml"), filepath.Join(dir, "cfg.yml")); err != nil {
			t.Fatal(err)
		}
		link(t, dir, ".gitloop/config.yml", "../cfg.yml")
		if err := spawnErr(t); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("at the directory", func(t *testing.T) {
		dir := spawnRepo(t)
		if err := os.Rename(filepath.Join(dir, ".gitloop"), filepath.Join(dir, "real")); err != nil {
			t.Fatal(err)
		}
		link(t, dir, ".gitloop", "real")
		if err := spawnErr(t); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("err = %v", err)
		}
	})
}

func recoveryPlan(n int) string {
	return fmt.Sprintf(`version: "1.0"
decision_id: %d
domain: backend
title: "Decision %d"
status: resolved
summary: |
  Test plan.
spawned_tasks:
  - key: t%d
    domain: backend
    title: "Task from %d"
    allowed_paths:
      - "backend/**"
    criteria:
      - "Test."
    merge: review
`, n, n, n, n)
}

// recoveryFixture is a checkout whose last commit adds decision-4.yml, with
// decisions #1 to #4 already on GitHub. #1's plan spawned earlier and #1 is
// closed. #2's plan merged but its spawn run never happened, so #2 is open. #3's
// plan merged from no PR, so it is rejected. #4's plan is the one this push adds.
func recoveryFixture(t *testing.T) (gitx.Repo, *gh.Fake, *config.Repo, string) {
	t.Helper()
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q", "-b", "main")
	for _, n := range []int{1, 2, 3} {
		writeContent(t, dir, fmt.Sprintf(".gitloop/plans/decision-%d.yml", n), recoveryPlan(n))
	}
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "commit", "-q", "-m", "earlier plans")
	before := gitIn(t, dir, "rev-parse", "HEAD")
	writeContent(t, dir, ".gitloop/plans/decision-4.yml", recoveryPlan(4))
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "commit", "-q", "-m", "plan 4")

	repo := &config.Repo{BaseBranch: "main", Domains: map[string]config.DomainAuthority{
		"backend": {Users: []string{"alice"}},
	}}
	f := gh.NewFake()
	f.SetBranch("main", "base")
	f.SetActor("alice")
	for n := 1; n <= 4; n++ {
		if _, err := f.CreateIssue(context.Background(), gh.NewIssue{
			Title:  fmt.Sprintf("decision %d", n),
			Body:   state.RenderBody("ctx", state.Meta{Kind: "decision"}),
			Labels: []string{state.LabelDecision, state.DomainLabel("backend"), state.StatusInProgress},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.CloseIssue(context.Background(), 1, "completed"); err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{2, 4} {
		f.SetBranch(plan.Branch(n), fmt.Sprintf("head%d", n))
		pr, err := f.CreatePR(context.Background(), gh.NewPR{Title: "plan", Head: plan.Branch(n), Base: "main"})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.MergePR(pr.Number); err != nil {
			t.Fatal(err)
		}
		sha := fmt.Sprintf("c%d", n)
		f.SetLastCommit("main", plan.Path(n), sha)
		f.SetCommitPR(sha, pr.Number)
	}
	f.SetLastCommit("main", plan.Path(3), "direct-push")
	return gitx.Repo{Dir: dir}, f, repo, before
}

func spawnedFrom(t *testing.T, f *gh.Fake, decision int) int {
	t.Helper()
	is, err := f.ListIssues(context.Background(), []string{state.LabelTask}, "all")
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, i := range is {
		if m, ok := state.ParseMeta(i.Body); ok && m.Decision == decision {
			count++
		}
	}
	return count
}

func TestSpawnPlans_RecoversPlansOfOpenDecisions(t *testing.T) {
	checkout, f, repo, before := recoveryFixture(t)
	var out bytes.Buffer
	if err := spawnPlans(context.Background(), &out, checkout, repo, f, before); err != nil {
		t.Fatalf("err = %v\n%s", err, out.String())
	}
	for n, want := range map[int]int{1: 0, 2: 1, 3: 0, 4: 1} {
		if got := spawnedFrom(t, f, n); got != want {
			t.Errorf("decision %d: %d tasks, want %d\n%s", n, got, want, out.String())
		}
	}
	if c := f.Comments(3); len(c) != 1 || !strings.Contains(c[0], "no merged PR") {
		t.Fatalf("decision 3 comments %q", c)
	}
	if !strings.Contains(out.String(), "decision-3.yml") {
		t.Fatalf("output doesn't mention the rejected plan:\n%s", out.String())
	}

	// A later push re-checks #3, which stays rejected, without failing the job
	// or commenting again.
	out.Reset()
	head := gitIn(t, checkout.Dir, "rev-parse", "HEAD")
	if err := spawnPlans(context.Background(), &out, checkout, repo, f, head); err != nil {
		t.Fatalf("second run: err = %v\n%s", err, out.String())
	}
	if c := f.Comments(3); len(c) != 1 {
		t.Fatalf("decision 3 comments after a second run %q", c)
	}
	if got := spawnedFrom(t, f, 2); got != 1 {
		t.Fatalf("decision 2: %d tasks after a second run, want 1", got)
	}
}

func TestSpawnPlans_ChangedPlanRejectionFailsTheJob(t *testing.T) {
	checkout, f, repo, _ := recoveryFixture(t)
	f.SetLastCommit("main", plan.Path(4), "direct-push")
	var out bytes.Buffer
	err := spawnPlans(context.Background(), &out, checkout, repo, f, gitIn(t, checkout.Dir, "rev-parse", "HEAD~1"))
	if err == nil || !strings.Contains(err.Error(), "decision-4.yml") || strings.Contains(err.Error(), "decision-3.yml") {
		t.Fatalf("err = %v", err)
	}
}

func TestSpawnPlans_OpenDecisionListErrorFailsTheJob(t *testing.T) {
	checkout, f, repo, before := recoveryFixture(t)
	f.FailOn("ListIssues", 0, errors.New("boom"))
	if err := spawnPlans(context.Background(), new(bytes.Buffer), checkout, repo, f, before); err == nil {
		t.Fatal("want error")
	}
}

func TestSpawnPlans_RecheckedUnreadablePlanIsLogged(t *testing.T) {
	checkout, f, repo, _ := recoveryFixture(t)
	writeContent(t, checkout.Dir, "elsewhere.yml", recoveryPlan(3))
	if err := os.Remove(filepath.Join(checkout.Dir, ".gitloop/plans/decision-3.yml")); err != nil {
		t.Fatal(err)
	}
	link(t, checkout.Dir, ".gitloop/plans/decision-3.yml", "../../elsewhere.yml")
	gitIn(t, checkout.Dir, "add", "-A")
	gitIn(t, checkout.Dir, "commit", "-q", "-m", "symlink plan 3")
	head := gitIn(t, checkout.Dir, "rev-parse", "HEAD")

	var out bytes.Buffer
	err := spawnPlans(context.Background(), &out, checkout, repo, f, head+"~1")
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("push that adds it: err = %v", err)
	}
	out.Reset()
	if err := spawnPlans(context.Background(), &out, checkout, repo, f, head); err != nil {
		t.Fatalf("later push: err = %v", err)
	}
	if !strings.Contains(out.String(), "decision-3.yml: still unreadable") {
		t.Fatalf("output:\n%s", out.String())
	}
}
