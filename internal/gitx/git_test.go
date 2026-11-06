package gitx

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/IlanEiland1/gitloop/internal/plan"
)

var ctx = context.Background()

// isolate shields a test from the developer's git config and sets the identity
// that both fixture and implementation commits use.
func isolate(t *testing.T) {
	t.Helper()
	for k, v := range map[string]string{
		"GIT_CONFIG_GLOBAL":   "/dev/null",
		"GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME":     "Test",
		"GIT_AUTHOR_EMAIL":    "test@example.com",
		"GIT_COMMITTER_NAME":  "Test",
		"GIT_COMMITTER_EMAIL": "test@example.com",
	} {
		t.Setenv(k, v)
	}
}

// git runs a fixture command independently of the code under test.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, dir, rel, content string) {
	t.Helper()
	p := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func commit(t *testing.T, dir, rel, content, msg string) string {
	t.Helper()
	write(t, dir, rel, content)
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", msg)
	return git(t, dir, "rev-parse", "HEAD")
}

// fixture returns a clone with one commit on main, and its bare origin.
func fixture(t *testing.T) (Repo, string) {
	t.Helper()
	isolate(t)
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	dir := filepath.Join(root, "work")
	git(t, root, "init", "-q", "--bare", "-b", "main", origin)
	git(t, root, "init", "-q", "-b", "main", dir)
	commit(t, dir, "README.md", "one\n", "init")
	git(t, dir, "remote", "add", "origin", origin)
	git(t, dir, "push", "-q", "-u", "origin", "main")
	git(t, dir, "fetch", "-q", "origin")
	return Repo{Dir: dir}, origin
}

func TestRun_ReturnsStdoutAndSetsNoPrompt(t *testing.T) {
	r, _ := fixture(t)
	out, err := r.Run(ctx, "-c", "alias.showprompt=!printf %s \"$GIT_TERMINAL_PROMPT\"", "showprompt")
	if err != nil {
		t.Fatal(err)
	}
	if out != "0" {
		t.Errorf("GIT_TERMINAL_PROMPT = %q, want 0", out)
	}
}

func TestRun_ErrorNamesCommandAndStderr(t *testing.T) {
	r, _ := fixture(t)
	_, err := r.Run(ctx, "rev-parse", "--verify", "no-such-ref")
	if err == nil {
		t.Fatal("want error")
	}
	for _, want := range []string{"rev-parse --verify no-such-ref", "fatal"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
}

func TestRun_BrokenNestedWorktreeDoesNotReachParentRepo(t *testing.T) {
	r, _ := fixture(t)
	rel := filepath.Join(".gitloop", "workers", "worker-1")
	if err := r.WorktreeAddDetached(ctx, rel, "main"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(r.Dir, rel)
	if err := os.Remove(filepath.Join(path, ".git")); err != nil {
		t.Fatal(err)
	}
	head := git(t, r.Dir, "rev-parse", "HEAD")
	if _, err := (Repo{Dir: path}).CommitAll(ctx, "must not land in the primary"); err == nil {
		t.Fatal("want error: the worktree is no longer a repository")
	}
	if got := git(t, r.Dir, "rev-parse", "HEAD"); got != head {
		t.Errorf("primary HEAD moved to %s", got)
	}
	if got := git(t, r.Dir, "diff", "--cached", "--name-only"); got != "" {
		t.Errorf("primary index changed: %s", got)
	}
}

func TestFetch_UpdatesAndPrunesTrackingRefs(t *testing.T) {
	r, origin := fixture(t)
	git(t, origin, "branch", "gone", "main")
	if err := r.Fetch(ctx, "origin"); err != nil {
		t.Fatal(err)
	}
	if out := git(t, r.Dir, "branch", "-r"); !strings.Contains(out, "origin/gone") {
		t.Fatalf("fetch did not bring origin/gone: %s", out)
	}
	git(t, origin, "branch", "-D", "gone")
	if err := r.Fetch(ctx, "origin"); err != nil {
		t.Fatal(err)
	}
	if out := git(t, r.Dir, "branch", "-r"); strings.Contains(out, "origin/gone") {
		t.Errorf("stale origin/gone was not pruned: %s", out)
	}
}

func TestFetch_ErrorOnUnknownRemote(t *testing.T) {
	r, _ := fixture(t)
	if err := r.Fetch(ctx, "nope"); err == nil {
		t.Fatal("want error")
	}
}

func TestWorktreeAdd_ResetsExistingBranch(t *testing.T) {
	r, _ := fixture(t)
	base := git(t, r.Dir, "rev-parse", "HEAD")
	git(t, r.Dir, "checkout", "-q", "-b", "work")
	commit(t, r.Dir, "x.txt", "x\n", "on work")
	git(t, r.Dir, "checkout", "-q", "main")

	path := filepath.Join(t.TempDir(), "wt")
	if err := r.WorktreeAdd(ctx, path, "work", "main"); err != nil {
		t.Fatal(err)
	}
	if got := git(t, path, "rev-parse", "HEAD"); got != base {
		t.Errorf("HEAD %s, want reset to %s", got, base)
	}
	if got := git(t, path, "symbolic-ref", "HEAD"); got != "refs/heads/work" {
		t.Errorf("on %s, want refs/heads/work", got)
	}
}

func TestWorktreeAdd_RelativePathIsUnderRepoDir(t *testing.T) {
	r, _ := fixture(t)
	if err := r.WorktreeAdd(ctx, ".gitloop/workers/worker-1", "work", "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(r.Dir, ".gitloop/workers/worker-1/README.md")); err != nil {
		t.Error(err)
	}
}

func TestWorktreeAdd_CleansStaleWorktreeAtSamePath(t *testing.T) {
	r, _ := fixture(t)
	path := filepath.Join(t.TempDir(), "wt")
	if err := r.WorktreeAdd(ctx, path, "work", "main"); err != nil {
		t.Fatal(err)
	}
	write(t, path, "junk.txt", "left by a crashed worker\n")

	if err := r.WorktreeAdd(ctx, path, "work", "main"); err != nil {
		t.Fatalf("stale worktree at the same path should be replaced: %v", err)
	}
	if _, err := os.Stat(filepath.Join(path, "junk.txt")); !os.IsNotExist(err) {
		t.Errorf("stale contents survived: %v", err)
	}
}

func TestWorktreeAdd_CleansRegistrationWhoseDirectoryIsGone(t *testing.T) {
	r, _ := fixture(t)
	parent := t.TempDir()
	first := filepath.Join(parent, "first")
	if err := r.WorktreeAdd(ctx, first, "work", "main"); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(first); err != nil {
		t.Fatal(err)
	}
	if err := r.WorktreeAdd(ctx, filepath.Join(parent, "second"), "work", "main"); err != nil {
		t.Fatalf("a dead worktree must not hold the branch: %v", err)
	}
}

func TestWorktreeAdd_BranchHeldElsewhereIsClearError(t *testing.T) {
	r, _ := fixture(t)
	parent := t.TempDir()
	live := filepath.Join(parent, "live")
	if err := r.WorktreeAdd(ctx, live, "work", "main"); err != nil {
		t.Fatal(err)
	}
	err := r.WorktreeAdd(ctx, filepath.Join(parent, "other"), "work", "main")
	if err == nil {
		t.Fatal("want error")
	}
	for _, want := range []string{"work", live} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
	if _, serr := os.Stat(filepath.Join(live, "README.md")); serr != nil {
		t.Errorf("the live worktree was disturbed: %v", serr)
	}
}

func TestWorktreeAdd_BranchInPrimaryCheckoutIsClearError(t *testing.T) {
	r, _ := fixture(t)
	err := r.WorktreeAdd(ctx, filepath.Join(t.TempDir(), "wt"), "main", "main")
	if err == nil {
		t.Fatal("want error")
	}
	if !strings.Contains(err.Error(), "already checked out") {
		t.Errorf("unclear error: %v", err)
	}
}

func TestWorktreeAdd_UnregisteredNonEmptyPathIsClearError(t *testing.T) {
	r, _ := fixture(t)
	path := t.TempDir()
	write(t, path, "precious.txt", "keep\n")
	err := r.WorktreeAdd(ctx, path, "work", "main")
	if err == nil {
		t.Fatal("want error")
	}
	if !strings.Contains(err.Error(), "not a registered worktree") {
		t.Errorf("unclear error: %v", err)
	}
	if _, serr := os.Stat(filepath.Join(path, "precious.txt")); serr != nil {
		t.Errorf("unrelated files were removed: %v", serr)
	}
}

func TestWorktreeAdd_PrimaryCheckoutPathIsNeverRemoved(t *testing.T) {
	r, _ := fixture(t)
	if err := r.WorktreeAdd(ctx, r.Dir, "work", "main"); err == nil {
		t.Fatal("want error")
	}
	if _, err := os.Stat(filepath.Join(r.Dir, "README.md")); err != nil {
		t.Errorf("primary checkout damaged: %v", err)
	}
}

func TestWorktreeAddDetached(t *testing.T) {
	r, _ := fixture(t)
	path := filepath.Join(t.TempDir(), "wt")
	if err := r.WorktreeAddDetached(ctx, path, "origin/main"); err != nil {
		t.Fatal(err)
	}
	if got, want := git(t, path, "rev-parse", "HEAD"), git(t, r.Dir, "rev-parse", "origin/main"); got != want {
		t.Errorf("HEAD %s, want %s", got, want)
	}
	cmd := exec.Command("git", "symbolic-ref", "-q", "HEAD")
	cmd.Dir = path
	if out, err := cmd.Output(); err == nil {
		t.Errorf("HEAD is on %s, want detached", out)
	}
	// A second add at the same path replaces the stale worktree.
	if err := r.WorktreeAddDetached(ctx, path, "origin/main"); err != nil {
		t.Errorf("stale detached worktree: %v", err)
	}
}

func TestWorktreeRemove_ForcesDirtyAndPrunes(t *testing.T) {
	r, _ := fixture(t)
	path := filepath.Join(t.TempDir(), "wt")
	if err := r.WorktreeAdd(ctx, path, "work", "main"); err != nil {
		t.Fatal(err)
	}
	write(t, path, "dirty.txt", "x\n")
	if err := r.WorktreeRemove(ctx, path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("path remains: %v", err)
	}
	if out := git(t, r.Dir, "worktree", "list"); strings.Contains(out, path) {
		t.Errorf("still registered: %s", out)
	}
}

func TestWorktreeRemove_AlreadyGoneIsNotAnError(t *testing.T) {
	r, _ := fixture(t)
	path := filepath.Join(t.TempDir(), "wt")
	if err := r.WorktreeAdd(ctx, path, "work", "main"); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if err := r.WorktreeRemove(ctx, path); err != nil {
		t.Fatal(err)
	}
	if out := git(t, r.Dir, "worktree", "list"); strings.Contains(out, path) {
		t.Errorf("still registered: %s", out)
	}
}

func TestWorktreeRemove_BrokenGitLinkStillRemoved(t *testing.T) {
	r, _ := fixture(t)
	path := filepath.Join(t.TempDir(), "wt")
	if err := r.WorktreeAdd(ctx, path, "work", "main"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(path, ".git")); err != nil {
		t.Fatal(err)
	}
	if err := r.WorktreeRemove(ctx, path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("path remains: %v", err)
	}
	if out := git(t, r.Dir, "worktree", "list"); strings.Contains(out, path) {
		t.Errorf("still registered: %s", out)
	}
}

func TestWorktreeRemove_RefusesUnregisteredDirectory(t *testing.T) {
	r, _ := fixture(t)
	path := t.TempDir()
	write(t, path, "precious.txt", "keep\n")
	if err := r.WorktreeRemove(ctx, path); err == nil {
		t.Fatal("want error")
	}
	if _, err := os.Stat(filepath.Join(path, "precious.txt")); err != nil {
		t.Errorf("unrelated directory was removed: %v", err)
	}
}

func TestWorktrees_ConcurrentAddAndRemove(t *testing.T) {
	r, _ := fixture(t)
	parent := t.TempDir()
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Go(func() {
			path := filepath.Join(parent, "wt", string(rune('a'+i)))
			if errs[i] = r.WorktreeAddDetached(ctx, path, "main"); errs[i] != nil {
				return
			}
			errs[i] = r.WorktreeRemove(ctx, path)
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
}

func TestStatusClean(t *testing.T) {
	r, _ := fixture(t)
	if clean, err := r.StatusClean(ctx); err != nil || !clean {
		t.Fatalf("fresh: %v, %v", clean, err)
	}
	write(t, r.Dir, "untracked.txt", "x\n")
	if clean, err := r.StatusClean(ctx); err != nil || clean {
		t.Fatalf("untracked: %v, %v", clean, err)
	}
	os.Remove(filepath.Join(r.Dir, "untracked.txt"))
	write(t, r.Dir, "README.md", "changed\n")
	if clean, err := r.StatusClean(ctx); err != nil || clean {
		t.Fatalf("modified: %v, %v", clean, err)
	}
}

func TestStatusClean_SeesUntrackedWhateverTheConfig(t *testing.T) {
	r, _ := fixture(t)
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "status.showUntrackedFiles")
	t.Setenv("GIT_CONFIG_VALUE_0", "no")
	write(t, r.Dir, "untracked.txt", "x\n")
	if clean, err := r.StatusClean(ctx); err != nil || clean {
		t.Fatalf("untracked file hidden by config: clean=%v, %v", clean, err)
	}
}

func TestCommitAll(t *testing.T) {
	r, _ := fixture(t)
	head := git(t, r.Dir, "rev-parse", "HEAD")
	committed, err := r.CommitAll(ctx, "nothing")
	if err != nil || committed {
		t.Fatalf("clean tree: %v, %v", committed, err)
	}
	if got := git(t, r.Dir, "rev-parse", "HEAD"); got != head {
		t.Fatal("clean tree must not make a commit")
	}
	write(t, r.Dir, "new file.txt", "x\n")
	write(t, r.Dir, "README.md", "two\n")
	committed, err = r.CommitAll(ctx, "both")
	if err != nil || !committed {
		t.Fatalf("dirty tree: %v, %v", committed, err)
	}
	if got := git(t, r.Dir, "log", "-1", "--format=%s"); got != "both" {
		t.Errorf("subject %q", got)
	}
	if clean, _ := r.StatusClean(ctx); !clean {
		t.Error("tree should be clean after CommitAll")
	}
}

func TestRebase_Clean(t *testing.T) {
	r, origin := fixture(t)
	git(t, r.Dir, "checkout", "-q", "-b", "work")
	commit(t, r.Dir, "work.txt", "w\n", "on work")
	upstream := pushUpstreamCommit(t, origin, "up.txt", "u\n")
	git(t, r.Dir, "fetch", "-q", "origin")

	conflict, err := r.Rebase(ctx, "origin/main")
	if err != nil || conflict {
		t.Fatalf("%v, %v", conflict, err)
	}
	if got := git(t, r.Dir, "rev-parse", "HEAD~1"); got != upstream {
		t.Errorf("HEAD~1 %s, want %s", got, upstream)
	}
}

func pushUpstreamCommit(t *testing.T, origin, rel, content string) string {
	t.Helper()
	other := filepath.Join(t.TempDir(), "other")
	git(t, filepath.Dir(other), "clone", "-q", origin, other)
	sha := commit(t, other, rel, content, "upstream change")
	git(t, other, "push", "-q", "origin", "HEAD:main")
	return sha
}

func TestRebase_ConflictAbortsCleanly(t *testing.T) {
	r, origin := fixture(t)
	git(t, r.Dir, "checkout", "-q", "-b", "work")
	head := commit(t, r.Dir, "README.md", "ours\n", "on work")
	pushUpstreamCommit(t, origin, "README.md", "theirs\n")
	git(t, r.Dir, "fetch", "-q", "origin")

	conflict, err := r.Rebase(ctx, "origin/main")
	if err != nil {
		t.Fatalf("a conflict is not an error: %v", err)
	}
	if !conflict {
		t.Fatal("want conflict")
	}
	if got := git(t, r.Dir, "rev-parse", "HEAD"); got != head {
		t.Errorf("HEAD %s, want unchanged %s", got, head)
	}
	if got := git(t, r.Dir, "symbolic-ref", "HEAD"); got != "refs/heads/work" {
		t.Errorf("left on %s", got)
	}
	if clean, err := r.StatusClean(ctx); err != nil || !clean {
		t.Errorf("worktree not clean: %v, %v", clean, err)
	}
	if got, err := os.ReadFile(filepath.Join(r.Dir, "README.md")); err != nil || string(got) != "ours\n" {
		t.Errorf("README %q, %v", got, err)
	}
	if p := git(t, r.Dir, "rev-parse", "--git-path", "rebase-merge"); exists(filepath.Join(r.Dir, p)) {
		t.Error("rebase still in progress")
	}
}

func TestRebase_ConflictUnderApplyBackendConfig(t *testing.T) {
	r, origin := fixture(t)
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "rebase.backend")
	t.Setenv("GIT_CONFIG_VALUE_0", "apply")
	git(t, r.Dir, "checkout", "-q", "-b", "work")
	head := commit(t, r.Dir, "README.md", "ours\n", "on work")
	pushUpstreamCommit(t, origin, "README.md", "theirs\n")
	git(t, r.Dir, "fetch", "-q", "origin")

	conflict, err := r.Rebase(ctx, "origin/main")
	if err != nil || !conflict {
		t.Fatalf("want conflict=true, nil; got %v, %v", conflict, err)
	}
	if got := git(t, r.Dir, "rev-parse", "HEAD"); got != head {
		t.Errorf("HEAD %s, want %s", got, head)
	}
	if clean, err := r.StatusClean(ctx); err != nil || !clean {
		t.Errorf("worktree not clean: %v, %v", clean, err)
	}
	for _, dir := range []string{"rebase-apply", "rebase-merge"} {
		if p := git(t, r.Dir, "rev-parse", "--git-path", dir); exists(filepath.Join(r.Dir, p)) {
			t.Errorf("rebase still in progress: %s exists", dir)
		}
	}
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func TestRebase_ConflictInLinkedWorktree(t *testing.T) {
	r, origin := fixture(t)
	path := filepath.Join(t.TempDir(), "wt")
	if err := r.WorktreeAdd(ctx, path, "work", "main"); err != nil {
		t.Fatal(err)
	}
	head := commit(t, path, "README.md", "ours\n", "on work")
	pushUpstreamCommit(t, origin, "README.md", "theirs\n")
	git(t, r.Dir, "fetch", "-q", "origin")

	conflict, err := Repo{Dir: path}.Rebase(ctx, "origin/main")
	if err != nil || !conflict {
		t.Fatalf("%v, %v", conflict, err)
	}
	if got := git(t, path, "rev-parse", "HEAD"); got != head {
		t.Errorf("HEAD %s, want %s", got, head)
	}
	if clean, _ := (Repo{Dir: path}).StatusClean(ctx); !clean {
		t.Error("linked worktree not clean")
	}
}

func TestRebase_DirtyTreeIsError(t *testing.T) {
	r, _ := fixture(t)
	write(t, r.Dir, "README.md", "dirty\n")
	conflict, err := r.Rebase(ctx, "main")
	if err == nil || conflict {
		t.Fatalf("want error and no conflict, got %v, %v", conflict, err)
	}
	if got, _ := os.ReadFile(filepath.Join(r.Dir, "README.md")); string(got) != "dirty\n" {
		t.Errorf("dirty changes lost: %q", got)
	}
}

func TestRebase_BadRefIsErrorNotConflict(t *testing.T) {
	r, _ := fixture(t)
	conflict, err := r.Rebase(ctx, "origin/no-such-branch")
	if err == nil || conflict {
		t.Fatalf("want error and no conflict, got %v, %v", conflict, err)
	}
}

func TestRebase_NonConflictStopIsErrorAndAborts(t *testing.T) {
	r, origin := fixture(t)
	git(t, r.Dir, "checkout", "-q", "-b", "work")
	head := commit(t, r.Dir, "work.txt", "w\n", "on work")
	pushUpstreamCommit(t, origin, "up.txt", "u\n")
	git(t, r.Dir, "fetch", "-q", "origin")

	// A signing failure halts the rebase mid-way with no unmerged paths.
	t.Setenv("GIT_CONFIG_COUNT", "2")
	t.Setenv("GIT_CONFIG_KEY_0", "commit.gpgsign")
	t.Setenv("GIT_CONFIG_VALUE_0", "true")
	t.Setenv("GIT_CONFIG_KEY_1", "gpg.program")
	t.Setenv("GIT_CONFIG_VALUE_1", "false")

	conflict, err := r.Rebase(ctx, "origin/main")
	if err == nil || conflict {
		t.Fatalf("a halted rebase without conflicts is an error, got %v, %v", conflict, err)
	}
	if got := git(t, r.Dir, "rev-parse", "HEAD"); got != head {
		t.Errorf("HEAD %s, want %s", got, head)
	}
	if clean, _ := r.StatusClean(ctx); !clean {
		t.Error("worktree not clean")
	}
	if p := git(t, r.Dir, "rev-parse", "--git-path", "rebase-merge"); exists(filepath.Join(r.Dir, p)) {
		t.Error("rebase still in progress")
	}
}

// stallRebaseVia sets two git config values, in the second of which SCRIPT stands
// for a command that stalls. It returns the file that appears once the stall is
// reached, which the config must arrange to be mid-rebase.
func stallRebaseVia(t *testing.T, key1, value1, key2, value2 string) string {
	t.Helper()
	dir := t.TempDir()
	marker := filepath.Join(dir, "reached")
	script := filepath.Join(dir, "stall.sh")
	body := "#!/bin/sh\n: > " + marker + "\nexec sleep 3\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_COUNT", "2")
	t.Setenv("GIT_CONFIG_KEY_0", key1)
	t.Setenv("GIT_CONFIG_VALUE_0", value1)
	t.Setenv("GIT_CONFIG_KEY_1", key2)
	t.Setenv("GIT_CONFIG_VALUE_1", strings.ReplaceAll(value2, "SCRIPT", script))
	return marker
}

func cancelOnceExists(cancel context.CancelFunc, path string) {
	go func() {
		for range 1000 {
			if exists(path) {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
	}()
}

func assertNoRebaseLeft(t *testing.T, r Repo, head string) {
	t.Helper()
	if p := git(t, r.Dir, "rev-parse", "--git-path", "rebase-merge"); exists(filepath.Join(r.Dir, p)) {
		t.Error("rebase still in progress")
	}
	if got := git(t, r.Dir, "rev-parse", "HEAD"); got != head {
		t.Errorf("HEAD %s, want %s", got, head)
	}
	if got := git(t, r.Dir, "symbolic-ref", "HEAD"); got != "refs/heads/work" {
		t.Errorf("left on %s", got)
	}
	// Untracked files are not compared: a killed merge driver strands its temp files.
	if got := git(t, r.Dir, "status", "--porcelain", "--untracked-files=no"); got != "" {
		t.Errorf("tree not clean:\n%s", got)
	}
}

func TestRebase_CancelledMidwayStillAborts(t *testing.T) {
	r, origin := fixture(t)
	git(t, r.Dir, "checkout", "-q", "-b", "work")
	head := commit(t, r.Dir, "work.txt", "w\n", "on work")
	pushUpstreamCommit(t, origin, "up.txt", "u\n")
	git(t, r.Dir, "fetch", "-q", "origin")
	// Signing runs mid-rebase, once the rebase state exists.
	marker := stallRebaseVia(t, "commit.gpgsign", "true", "gpg.program", "SCRIPT")

	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cancelOnceExists(cancel, marker)
	conflict, err := r.Rebase(cctx, "origin/main")
	if err == nil || conflict {
		t.Fatalf("a cancelled rebase is an error and no conflict, got %v, %v", conflict, err)
	}
	if !exists(marker) {
		t.Fatal("the rebase never reached the stall")
	}
	assertNoRebaseLeft(t, r, head)
}

func TestRebase_CancelledDuringMergeReleasesIndexLock(t *testing.T) {
	r, origin := fixture(t)
	git(t, r.Dir, "checkout", "-q", "-b", "work")
	// info/attributes, since a tracked file would be absent from the rebase's base.
	write(t, r.Dir, git(t, r.Dir, "rev-parse", "--git-path", "info/attributes"), "README.md merge=stall\n")
	head := commit(t, r.Dir, "README.md", "ours\n", "on work")
	pushUpstreamCommit(t, origin, "README.md", "theirs\n")
	git(t, r.Dir, "fetch", "-q", "origin")
	// A merge driver runs while git holds the index lock.
	marker := stallRebaseVia(t, "merge.stall.name", "stall", "merge.stall.driver", "SCRIPT")

	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cancelOnceExists(cancel, marker)
	conflict, err := r.Rebase(cctx, "origin/main")
	if err == nil || conflict {
		t.Fatalf("a cancelled rebase is an error and no conflict, got %v, %v", conflict, err)
	}
	if !exists(marker) {
		t.Fatal("the rebase never reached the stall")
	}
	assertNoRebaseLeft(t, r, head)
}

func TestRun_CancelCannotHangOnChildHoldingOutput(t *testing.T) {
	r, _ := fixture(t)
	cctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	// The alias's shell outlives a killed git and keeps git's stdout open.
	_, err := r.Run(cctx, "-c", "alias.slow=!sleep 8", "slow")
	if err == nil {
		t.Fatal("want error")
	}
	if took := time.Since(start); took > 6*time.Second {
		t.Errorf("took %s", took)
	}
}

func TestRun_ChildOutlivingSuccessfulGitIsNotAFailure(t *testing.T) {
	r, _ := fixture(t)
	out, err := r.Run(ctx, "-c", "alias.bg=!sleep 4 & echo started", "bg")
	if err != nil {
		t.Fatalf("git itself succeeded: %v", err)
	}
	if !strings.Contains(out, "started") {
		t.Errorf("stdout %q", out)
	}
}

func onBranchFromMain(t *testing.T, r Repo) {
	t.Helper()
	git(t, r.Dir, "checkout", "-q", "-b", "work")
}

func TestDiffNames_Rename(t *testing.T) {
	r, _ := fixture(t)
	commit(t, r.Dir, "old.txt", strings.Repeat("line\n", 20), "add old")
	git(t, r.Dir, "push", "-q", "origin", "main")
	git(t, r.Dir, "fetch", "-q", "origin")
	onBranchFromMain(t, r)
	git(t, r.Dir, "mv", "old.txt", "new.txt")
	git(t, r.Dir, "commit", "-q", "-m", "rename")

	got, err := r.DiffNames(ctx, "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	want := []plan.ChangedFile{{Path: "new.txt", PreviousPath: "old.txt"}}
	if !slices.Equal(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestDiffNames_OddPathsAndStatuses(t *testing.T) {
	r, _ := fixture(t)
	commit(t, r.Dir, "doomed.txt", "bye\n", "add doomed")
	git(t, r.Dir, "push", "-q", "origin", "main")
	git(t, r.Dir, "fetch", "-q", "origin")
	onBranchFromMain(t, r)
	write(t, r.Dir, "dir with space/a file.txt", "x\n")
	write(t, r.Dir, "café\t\"quoted\".txt", "x\n")
	write(t, r.Dir, "README.md", "edited\n")
	if err := os.Remove(filepath.Join(r.Dir, "doomed.txt")); err != nil {
		t.Fatal(err)
	}
	git(t, r.Dir, "add", "-A")
	git(t, r.Dir, "commit", "-q", "-m", "mixed")

	got, err := r.DiffNames(ctx, "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, f := range got {
		if f.PreviousPath != "" {
			t.Errorf("unexpected rename: %+v", f)
		}
		paths = append(paths, f.Path)
	}
	slices.Sort(paths)
	want := []string{"README.md", "café\t\"quoted\".txt", "dir with space/a file.txt", "doomed.txt"}
	if !slices.Equal(paths, want) {
		t.Errorf("got %q, want %q", paths, want)
	}
}

func TestDiffNames_RenameWithSpaces(t *testing.T) {
	r, _ := fixture(t)
	commit(t, r.Dir, "old name.txt", strings.Repeat("line\n", 20), "add old")
	git(t, r.Dir, "fetch", "-q", "origin")
	base := git(t, r.Dir, "rev-parse", "HEAD")
	onBranchFromMain(t, r)
	git(t, r.Dir, "mv", "old name.txt", "new name.txt")
	git(t, r.Dir, "commit", "-q", "-m", "rename")

	got, err := r.DiffNames(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	want := []plan.ChangedFile{{Path: "new name.txt", PreviousPath: "old name.txt"}}
	if !slices.Equal(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestDiffNames_IgnoresUpstreamChanges(t *testing.T) {
	r, origin := fixture(t)
	onBranchFromMain(t, r)
	commit(t, r.Dir, "mine.txt", "m\n", "mine")
	pushUpstreamCommit(t, origin, "theirs.txt", "t\n")
	git(t, r.Dir, "fetch", "-q", "origin")

	got, err := r.DiffNames(ctx, "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	want := []plan.ChangedFile{{Path: "mine.txt"}}
	if !slices.Equal(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestDiffNames_NoChanges(t *testing.T) {
	r, _ := fixture(t)
	got, err := r.DiffNames(ctx, "origin/main")
	if err != nil || len(got) != 0 {
		t.Errorf("%+v, %v", got, err)
	}
}

func TestDiffNames_BadBaseIsError(t *testing.T) {
	r, _ := fixture(t)
	if _, err := r.DiffNames(ctx, "origin/nope"); err == nil {
		t.Fatal("want error")
	}
}

func TestPushBranch_NewBranch(t *testing.T) {
	r, origin := fixture(t)
	onBranchFromMain(t, r)
	head := commit(t, r.Dir, "a.txt", "a\n", "a")
	if err := r.PushBranch(ctx, "work"); err != nil {
		t.Fatal(err)
	}
	if got := git(t, origin, "rev-parse", "refs/heads/work"); got != head {
		t.Errorf("origin work %s, want %s", got, head)
	}
}

func TestPushBranch_RetryFromRecreatedBranchUpdatesRemote(t *testing.T) {
	r, origin := fixture(t)
	first := filepath.Join(t.TempDir(), "first")
	if err := r.WorktreeAdd(ctx, first, "work", "origin/main"); err != nil {
		t.Fatal(err)
	}
	commit(t, first, "attempt.txt", "1\n", "attempt 1")
	if err := r.PushBranch(ctx, "work"); err != nil {
		t.Fatal(err)
	}
	if err := r.WorktreeRemove(ctx, first); err != nil {
		t.Fatal(err)
	}

	// The retry resets the local branch to base, so it has diverged from what
	// it pushed before. The tracking ref is also absent, as on another machine.
	git(t, r.Dir, "update-ref", "-d", "refs/remotes/origin/work")
	second := filepath.Join(t.TempDir(), "second")
	if err := r.WorktreeAdd(ctx, second, "work", "origin/main"); err != nil {
		t.Fatal(err)
	}
	head := commit(t, second, "attempt.txt", "2\n", "attempt 2")
	if err := (Repo{Dir: second}).PushBranch(ctx, "work"); err != nil {
		t.Fatalf("retry must update its own remote branch: %v", err)
	}
	if got := git(t, origin, "rev-parse", "refs/heads/work"); got != head {
		t.Errorf("origin work %s, want %s", got, head)
	}
	if got := git(t, origin, "rev-parse", "refs/heads/work~1"); got != git(t, origin, "rev-parse", "refs/heads/main") {
		t.Errorf("attempt 1 survives in origin history: parent %s", got)
	}
}

// moveRefAtPush puts a git wrapper on PATH that moves ref on origin just before
// running any `git push`, which lands between PushBranch reading the lease and
// the push reading the remote's refs. A pre-push hook can't test the lease: it
// runs after that read, so git rejects the stale update even under plain --force.
func moveRefAtPush(t *testing.T, origin, ref, sha string) {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = push ]; then %s -C %s update-ref %s %s || exit 99; fi\nexec %s \"$@\"\n",
		real, origin, ref, sha, real)
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestPushBranch_LeaseRejectsRemoteMovedSinceRead(t *testing.T) {
	for name, pushedBefore := range map[string]bool{"existing branch": true, "new branch": false} {
		t.Run(name, func(t *testing.T) {
			r, origin := fixture(t)
			intruder := pushUpstreamCommit(t, origin, "intruder.txt", "i\n")
			onBranchFromMain(t, r)
			commit(t, r.Dir, "a.txt", "1\n", "attempt 1")
			if pushedBefore {
				if err := r.PushBranch(ctx, "work"); err != nil {
					t.Fatal(err)
				}
				commit(t, r.Dir, "a.txt", "2\n", "attempt 2")
			}

			moveRefAtPush(t, origin, "refs/heads/work", intruder)
			err := r.PushBranch(ctx, "work")
			if err == nil {
				t.Fatal("push must be rejected: the remote moved after the lease was read")
			}
			if !strings.Contains(err.Error(), "stale info") {
				t.Errorf("want a lease rejection, got %v", err)
			}
			if got := git(t, origin, "rev-parse", "refs/heads/work"); got != intruder {
				t.Errorf("origin work %s, want the other writer's %s", got, intruder)
			}
		})
	}
}

func TestBranchHolder(t *testing.T) {
	r, _ := fixture(t)
	parent := t.TempDir()
	linked := filepath.Join(parent, "linked")
	if err := r.WorktreeAdd(ctx, linked, "work", "main"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ branch, except, want string }{
		{"main", linked, r.Dir},
		{"work", r.Dir, linked},
		{"work", linked, ""},
		{"absent", linked, ""},
	} {
		got, err := r.BranchHolder(ctx, tc.branch, tc.except)
		if err != nil {
			t.Fatal(err)
		}
		if got != tc.want {
			t.Errorf("BranchHolder(%s, except %s) = %q, want %q", tc.branch, tc.except, got, tc.want)
		}
	}
}

func TestPushBranch_MissingLocalBranchIsError(t *testing.T) {
	r, _ := fixture(t)
	if err := r.PushBranch(ctx, "no-such-branch"); err == nil {
		t.Fatal("want error")
	}
}

const interruptHelperEnv = "GITX_INTERRUPT_HELPER_DIR"

// TestInterruptHelper is the process TestRun_SurvivesTerminalInterrupt signals. Like
// gitloop it handles SIGINT itself, and it fails if its git command doesn't complete.
func TestInterruptHelper(t *testing.T) {
	dir := os.Getenv(interruptHelperEnv)
	if dir == "" {
		t.Skip("only runs as a subprocess")
	}
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt)
	go func() {
		<-sigs
		_ = os.WriteFile(filepath.Join(dir, "signalled"), nil, 0o644)
	}()
	if _, err := (Repo{Dir: dir}).Run(context.Background(), "status"); err != nil {
		t.Fatal(err)
	}
}

// A terminal's ^C goes to the whole foreground process group. A git command must
// not be in it, or a first interrupt would kill the worker's git mid-task.
func TestRun_SurvivesTerminalInterrupt(t *testing.T) {
	dir, bin := t.TempDir(), t.TempDir()
	mark := func(name string) string { return filepath.Join(dir, name) }
	wrapper := fmt.Sprintf("#!/bin/sh\ntouch %q\nwhile [ ! -e %q ]; do sleep 0.02; done\ntouch %q\n", mark("started"), mark("release"), mark("done"))
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	var output strings.Builder
	cmd := exec.Command(os.Args[0], "-test.run=^TestInterruptHelper$")
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), interruptHelperEnv+"="+dir)
	cmd.Stdout, cmd.Stderr = &output, &output
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // so the signal spares this test
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pgid := cmd.Process.Pid
	finished := make(chan error, 1)
	go func() { finished <- cmd.Wait() }()
	t.Cleanup(func() { // the wrapper may have outlived a failure
		_ = os.WriteFile(mark("release"), nil, 0o644)
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	})
	awaitFile := func(name string) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for {
			if _, err := os.Stat(mark(name)); err == nil {
				return
			}
			select {
			case err := <-finished:
				t.Fatalf("helper ended waiting for %s: %v\n%s", name, err, output.String())
			default:
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", name)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}

	awaitFile("started")
	if err := syscall.Kill(-pgid, syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	awaitFile("signalled") // the interrupt really was delivered to the group
	if err := os.WriteFile(mark("release"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-finished:
		if err != nil {
			t.Fatalf("git didn't survive the interrupt: %v\n%s", err, output.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatal("helper never finished")
	}
	if _, err := os.Stat(mark("done")); err != nil {
		t.Errorf("git didn't run to completion: %v", err)
	}
}

// Detaching must not cost the worker's way of stopping git on a hard stop.
func TestRun_CancelStillStopsDetachedChild(t *testing.T) {
	dir, bin := t.TempDir(), t.TempDir()
	started := filepath.Join(dir, "started")
	wrapper := fmt.Sprintf("#!/bin/sh\ntouch %q\nexec sleep 60\n", started)
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	cancelled, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := Repo{Dir: dir}.Run(cancelled, "status")
		result <- err
	}()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("wrapper never started")
		}
		time.Sleep(2 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-result:
		if err == nil {
			t.Error("a cancelled command reported success")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cancel didn't stop the command")
	}
}

func TestReadRegularFile(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret")
	for p, content := range map[string]string{"a/b/file.yml": "hello", "a/real/c.yml": "other"} {
		full := filepath.Join(dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{
		"a/b/in-root.yml": "file.yml",
		"a/b/out.yml":     outside,
		"a/linked":        "real",
		"top":             "a",
	} {
		if err := os.Symlink(target, filepath.Join(dir, filepath.FromSlash(link))); err != nil {
			t.Fatal(err)
		}
	}
	r := Repo{Dir: dir}

	got, err := r.ReadRegularFile("a/b/file.yml")
	if err != nil || string(got) != "hello" {
		t.Fatalf("got %q, %v", got, err)
	}
	for _, p := range []string{"a/b/in-root.yml", "a/b/out.yml", "a/linked/c.yml", "top/b/file.yml"} {
		if _, err := r.ReadRegularFile(p); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Errorf("%s: err = %v, want a symlink rejection", p, err)
		}
	}
	for _, p := range []string{"missing", "a/missing/x"} {
		if _, err := r.ReadRegularFile(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: err = %v", p, err)
		}
	}
	if _, err := r.ReadRegularFile("a/b"); err == nil {
		t.Error("read a directory")
	}
	if _, err := r.ReadRegularFile("a/b/file.yml/x"); err == nil {
		t.Error("walked through a file")
	}
}
