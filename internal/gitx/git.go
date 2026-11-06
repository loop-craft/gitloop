// Package gitx wraps the git command line. Repo holds no state beyond its
// directory, so methods can be called concurrently as far as git itself allows.
// Serializing fetches across worktrees is the worker pool's job.
package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/IlanEiland1/gitloop/internal/plan"
)

const (
	// originRemote is the remote PushBranch targets.
	originRemote = "origin"
	// waitDelay bounds how long Run waits once git has exited or ctx is done: a
	// hook or alias can leave a child holding git's output open.
	waitDelay = 2 * time.Second
	// abortTimeout bounds cleaning up a rebase after ctx is cancelled.
	abortTimeout = 30 * time.Second
)

// Repo is the root of a git working tree: the primary checkout or a linked
// worktree.
type Repo struct {
	Dir string
}

// Run runs git in r.Dir and returns its stdout unmodified. On failure the error
// names the command and carries its stderr. Credential prompts are disabled so
// a prompt can never hang a worker. Repository discovery stops at r.Dir: worktrees
// nest inside the primary checkout, so one whose .git an agent removed would
// otherwise silently run these commands against the primary.
//
// git runs in its own session, so a terminal's ^C, which reaches the whole
// foreground process group, can't kill it mid-task: whoever called Run decides what
// an interrupt means, through ctx. Having no controlling terminal also makes an ssh
// or credential prompt fail cleanly rather than stop on SIGTTIN.
func (r Repo) Run(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = r.Dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_CEILING_DIRECTORIES="+filepath.Dir(r.abs(".")))
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	// SIGTERM lets git release its locks. SIGKILL would strand index.lock, which
	// blocks every later git command in the tree. WaitDelay is the backstop.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = waitDelay
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// exec.ErrWaitDelay means git itself succeeded and only a child lingered.
	if err := cmd.Run(); err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = strings.TrimSpace(stdout.String())
		}
		return stdout.String(), fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, detail)
	}
	return stdout.String(), nil
}

// Fetch updates the tracking refs from remote and drops those whose branch is
// gone from it, so a tracking ref can be trusted to mean the branch exists.
func (r Repo) Fetch(ctx context.Context, remote string) error {
	_, err := r.Run(ctx, "fetch", "--prune", remote)
	return err
}

// WorktreeAdd creates a worktree at path on branch, resetting the branch to
// startPoint if it exists. A stale worktree at path is replaced. A branch held
// by a different worktree is an error, since that worktree may be live.
func (r Repo) WorktreeAdd(ctx context.Context, path, branch, startPoint string) error {
	if err := r.prepareWorktreePath(ctx, path, branch); err != nil {
		return err
	}
	_, err := r.Run(ctx, "worktree", "add", "-q", "-B", branch, "--", path, startPoint)
	return err
}

// WorktreeAddDetached creates a worktree at path with HEAD detached at
// startPoint. A stale worktree at path is replaced.
func (r Repo) WorktreeAddDetached(ctx context.Context, path, startPoint string) error {
	if err := r.prepareWorktreePath(ctx, path, ""); err != nil {
		return err
	}
	_, err := r.Run(ctx, "worktree", "add", "-q", "--detach", "--", path, startPoint)
	return err
}

// ReadRegularFile reads the regular file at the slash-separated rel under the
// repo. It rejects a symlink at any level, because a link's target can change
// without the linked path's history changing, and could lie outside the repo. A
// missing file returns an error matching fs.ErrNotExist.
func (r Repo) ReadRegularFile(rel string) ([]byte, error) {
	root, err := os.OpenRoot(r.Dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	parts := strings.Split(rel, "/")
	for i := range parts {
		p := strings.Join(parts[:i+1], "/")
		fi, err := root.Lstat(p)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", rel, err)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%s: %s is a symlink", rel, p)
		}
		if i < len(parts)-1 && !fi.IsDir() {
			return nil, fmt.Errorf("%s: %s is not a directory", rel, p)
		}
		if i == len(parts)-1 && !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("%s is not a regular file", rel)
		}
	}
	return root.ReadFile(rel)
}

// WorktreeRemove force-removes the worktree at path and prunes its record. A
// path that is already gone is not an error. A registered worktree whose .git
// link was damaged is deleted anyway; anything unregistered is refused.
func (r Repo) WorktreeRemove(ctx context.Context, path string) error {
	if _, err := os.Lstat(r.abs(path)); errors.Is(err, os.ErrNotExist) {
		_, err := r.Run(ctx, "worktree", "prune")
		return err
	}
	if _, err := r.Run(ctx, "worktree", "remove", "--force", "--", path); err != nil {
		linked, listErr := r.isLinkedWorktree(ctx, path)
		if listErr != nil {
			return errors.Join(err, listErr)
		}
		if !linked {
			return err
		}
		if rmErr := os.RemoveAll(r.abs(path)); rmErr != nil {
			return errors.Join(err, rmErr)
		}
	}
	_, err := r.Run(ctx, "worktree", "prune")
	return err
}

// StatusClean reports whether the tree has no staged, unstaged or untracked
// changes.
func (r Repo) StatusClean(ctx context.Context) (bool, error) {
	// Explicit, because status.showUntrackedFiles=no would hide untracked files.
	out, err := r.Run(ctx, "status", "--porcelain", "--untracked-files=normal")
	if err != nil {
		return false, err
	}
	return out == "", nil
}

// CommitAll stages everything and commits it. It returns false with no commit
// if there is nothing to commit.
func (r Repo) CommitAll(ctx context.Context, msg string) (committed bool, err error) {
	if _, err := r.Run(ctx, "add", "-A"); err != nil {
		return false, err
	}
	clean, err := r.StatusClean(ctx)
	if err != nil || clean {
		return false, err
	}
	if _, err := r.Run(ctx, "commit", "-q", "-m", msg); err != nil {
		return false, err
	}
	return true, nil
}

// Rebase rebases the current branch onto onto. On a conflict it aborts and
// returns true, nil, leaving the tree clean and the branch where it was. Any
// other failure is an error, and a dirty tree is refused before starting. A
// rebase stopped by ctx is an error too, and is still aborted.
func (r Repo) Rebase(ctx context.Context, onto string) (conflict bool, err error) {
	clean, err := r.StatusClean(ctx)
	if err != nil {
		return false, err
	}
	if !clean {
		return false, fmt.Errorf("rebase onto %s: worktree %s has uncommitted changes", onto, r.Dir)
	}
	// Fix the backend: under the user's rebase.backend=apply a conflict would
	// leave rebase-apply instead of the rebase-merge state checked below.
	_, rebaseErr := r.Run(ctx, "-c", "rebase.backend=merge", "rebase", onto)
	if rebaseErr == nil {
		return false, nil
	}
	// ctx may be why the rebase stopped, and it must not stay in progress.
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), abortTimeout)
	defer cancel()
	gitPath, err := r.Run(cleanup, "rev-parse", "--path-format=absolute", "--git-path", "rebase-merge")
	if err != nil {
		return false, errors.Join(rebaseErr, err)
	}
	if _, err := os.Stat(strings.TrimSpace(gitPath)); errors.Is(err, os.ErrNotExist) {
		return false, rebaseErr // refused before it began, such as an unknown ref
	}
	unmerged, err := r.Run(cleanup, "ls-files", "--unmerged")
	if err != nil {
		return false, errors.Join(rebaseErr, err)
	}
	if _, err := r.Run(cleanup, "rebase", "--abort"); err != nil {
		return false, errors.Join(rebaseErr, err)
	}
	if unmerged == "" || ctx.Err() != nil {
		return false, rebaseErr
	}
	return true, nil
}

// DiffNames lists the files HEAD changed since it diverged from base, so changes
// made upstream of the merge base are not attributed to the branch.
func (r Repo) DiffNames(ctx context.Context, base string) ([]plan.ChangedFile, error) {
	out, err := r.Run(ctx, "diff", "--name-status", "-z", "--find-renames", base+"...HEAD", "--")
	if err != nil {
		return nil, err
	}
	return parseNameStatus(out)
}

// parseNameStatus decodes `git diff --name-status -z`: a status field followed
// by one path, or by two for a rename or copy.
func parseNameStatus(out string) ([]plan.ChangedFile, error) {
	if out == "" {
		return nil, nil
	}
	var files []plan.ChangedFile
	fields := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	for i := 0; i < len(fields); {
		status := fields[i]
		i++
		paired := strings.HasPrefix(status, "R") || strings.HasPrefix(status, "C")
		need := 1
		if paired {
			need = 2
		}
		if status == "" || i+need > len(fields) {
			return nil, fmt.Errorf("unexpected git diff output %q", out)
		}
		switch {
		case strings.HasPrefix(status, "R"):
			files = append(files, plan.ChangedFile{Path: fields[i+1], PreviousPath: fields[i]})
		case strings.HasPrefix(status, "C"):
			// A copy leaves its source untouched, so only the new path changed.
			files = append(files, plan.ChangedFile{Path: fields[i+1]})
		default:
			files = append(files, plan.ChangedFile{Path: fields[i]})
		}
		i += need
	}
	return files, nil
}

// PushBranch pushes branch to origin with --force-with-lease, so a retry that
// recreated the local branch from base can replace its own earlier attempt. The
// lease is read from the remote just before pushing: a missing or stale tracking
// ref would otherwise reject the push, and reading it with ls-remote writes no
// refs, so it can't contend with a fetch running in another worktree.
func (r Repo) PushBranch(ctx context.Context, branch string) error {
	ref := "refs/heads/" + branch
	out, err := r.Run(ctx, "ls-remote", originRemote, ref)
	if err != nil {
		return err
	}
	expect := "" // an empty lease requires that the ref does not exist yet
	for line := range strings.Lines(out) {
		if sha, name, ok := strings.Cut(strings.TrimSpace(line), "\t"); ok && name == ref {
			expect = sha
		}
	}
	_, err = r.Run(ctx, "push", "--force-with-lease="+ref+":"+expect, originRemote, ref+":"+ref)
	return err
}

// BranchHolder returns the path of a worktree other than except that has branch
// checked out, or "" if there is none.
func (r Repo) BranchHolder(ctx context.Context, branch, except string) (string, error) {
	entries, err := r.worktrees(ctx)
	if err != nil {
		return "", err
	}
	skip := canonical(r.abs(except))
	for _, w := range entries {
		if w.branch == "refs/heads/"+branch && canonical(w.path) != skip {
			return w.path, nil
		}
	}
	return "", nil
}

type worktreeEntry struct {
	path   string
	branch string // full ref name, empty when detached
}

// worktrees lists the registered worktrees. The first is always the main one.
func (r Repo) worktrees(ctx context.Context) ([]worktreeEntry, error) {
	out, err := r.Run(ctx, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	var entries []worktreeEntry
	for field := range strings.SplitSeq(out, "\x00") {
		if p, ok := strings.CutPrefix(field, "worktree "); ok {
			entries = append(entries, worktreeEntry{path: p})
		} else if b, ok := strings.CutPrefix(field, "branch "); ok && len(entries) > 0 {
			entries[len(entries)-1].branch = b
		}
	}
	return entries, nil
}

// prepareWorktreePath clears what would stop a worktree being added at path:
// dead records, and a stale worktree registered at path itself. It never deletes
// anything git doesn't know as a linked worktree.
func (r Repo) prepareWorktreePath(ctx context.Context, path, branch string) error {
	if _, err := r.Run(ctx, "worktree", "prune"); err != nil {
		return err
	}
	entries, err := r.worktrees(ctx)
	if err != nil {
		return err
	}
	target := canonical(r.abs(path))
	registered := false
	for i, w := range entries {
		same := canonical(w.path) == target
		if same && i == 0 {
			return fmt.Errorf("cannot create a worktree at %s: it is the primary checkout", path)
		}
		registered = registered || same
		if !same && branch != "" && w.branch == "refs/heads/"+branch {
			return fmt.Errorf("branch %s is already checked out in worktree %s; remove that worktree or switch its branch", branch, w.path)
		}
	}
	if registered {
		return r.WorktreeRemove(ctx, path)
	}
	contents, err := os.ReadDir(r.abs(path))
	if err == nil && len(contents) > 0 {
		return fmt.Errorf("cannot create a worktree at %s: the directory has files and is not a registered worktree", path)
	}
	return nil
}

func (r Repo) isLinkedWorktree(ctx context.Context, path string) (bool, error) {
	entries, err := r.worktrees(ctx)
	if err != nil {
		return false, err
	}
	target := canonical(r.abs(path))
	for i, w := range entries {
		if i > 0 && canonical(w.path) == target {
			return true, nil
		}
	}
	return false, nil
}

// abs resolves path as git would when run in r.Dir.
func (r Repo) abs(path string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	dir, err := filepath.Abs(r.Dir)
	if err != nil {
		return filepath.Join(r.Dir, path)
	}
	return filepath.Join(dir, path)
}

// canonical resolves symlinks where it can, since git records real paths.
func canonical(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return filepath.Clean(path)
}
