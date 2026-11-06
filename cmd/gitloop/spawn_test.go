package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/IlanEiland1/gitloop/internal/gitx"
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
// environment spawn needs to reach its file reads without any network call.
func spawnRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q", "-b", "main")
	writeContent(t, dir, ".gitloop/config.yml", "domains: {}\n")
	t.Chdir(dir)
	t.Setenv("GITHUB_REPOSITORY", "o/r")
	t.Setenv("GH_TOKEN", "x")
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
		if err := spawnErr(t); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("at the plans directory", func(t *testing.T) {
		dir := spawnRepo(t)
		writeContent(t, dir, "real/decision-1.yml", "not read")
		link(t, dir, ".gitloop/plans", "../real")
		if err := spawnErr(t); err == nil || !strings.Contains(err.Error(), "symlink") {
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
