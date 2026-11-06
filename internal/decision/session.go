package decision

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/IlanEiland1/gitloop/internal/config"
	"github.com/IlanEiland1/gitloop/internal/gh"
	"github.com/IlanEiland1/gitloop/internal/gitx"
	"github.com/IlanEiland1/gitloop/internal/plan"
	"github.com/IlanEiland1/gitloop/internal/state"
)

const (
	sessionsDir = ".gitloop/sessions"
	sessionFile = ".gitloop/session.md"
	// cleanupTimeout bounds work that has to run after ctx is cancelled.
	cleanupTimeout = 30 * time.Second
	// commandWaitDelay bounds the wait for a killed command's stdio to close.
	commandWaitDelay = 5 * time.Second
)

// Stdio is what a session command is connected to.
type Stdio struct {
	In  io.Reader
	Out io.Writer
	Err io.Writer
}

// claimedDecision returns decision n and its domain if login holds its claim.
func claimedDecision(ctx context.Context, c gh.Client, n int, login string) (gh.Issue, string, error) {
	iss, err := getDecision(ctx, c, n)
	if err != nil {
		return gh.Issue{}, "", err
	}
	if iss.State != "open" {
		return gh.Issue{}, "", fmt.Errorf("decision #%d is %s", n, iss.State)
	}
	if !isAssignee(iss, login) || !slices.Contains(iss.Labels, state.StatusInProgress) {
		return gh.Issue{}, "", fmt.Errorf("decision #%d is not claimed by %s; claim it first", n, login)
	}
	domain, ok := domainOf(iss)
	if !ok {
		return gh.Issue{}, "", fmt.Errorf("decision #%d has no domain label", n)
	}
	return iss, domain, nil
}

// Session runs the configured session command interactively in a throwaway
// worktree detached at origin/<base>. Afterwards only the decision's plan file
// is copied to the primary checkout. Every other change and commit is discarded
// with a printed warning, and the worktree is removed however the session ends.
func Session(ctx context.Context, c gh.Client, git gitx.Repo, cfg *config.User, repo *config.Repo, n int, login string, stdio Stdio) (err error) {
	iss, domain, err := claimedDecision(ctx, c, n, login)
	if err != nil {
		return err
	}
	command := cfg.Runner.SessionCommand
	if strings.TrimSpace(command) == "" {
		return errors.New("runner.session_command is empty")
	}
	if err := git.Fetch(ctx, "origin"); err != nil {
		return err
	}

	rel := path.Join(sessionsDir, fmt.Sprintf("d%d", n))
	if err := git.WorktreeAddDetached(ctx, rel, "origin/"+repo.BaseBranch); err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := cleanupContext(ctx)
		defer cancel()
		if rmErr := git.WorktreeRemove(cleanup, rel); rmErr != nil {
			err = errors.Join(err, fmt.Errorf("remove session worktree: %w", rmErr))
		}
	}()

	worktree := gitx.Repo{Dir: filepath.Join(git.Dir, filepath.FromSlash(rel))}
	start, err := worktree.Run(ctx, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	if err := writeSessionFile(worktree.Dir, iss, domain, n); err != nil {
		return err
	}

	cmdErr := runSessionCommand(ctx, worktree.Dir, command, stdio)
	if cmdErr != nil {
		cmdErr = fmt.Errorf("session command failed: %w", cmdErr)
	}
	planErr := keepPlan(git.Dir, worktree.Dir, n, cmdErr != nil, stdio.Out)
	warnDiscarded(ctx, worktree, strings.TrimSpace(start), n, stdio.Err)
	return errors.Join(cmdErr, planErr)
}

// cleanupContext is for work that must still run after ctx is cancelled. Create
// it when that work starts: a session can outlast any timeout set before it.
func cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
}

// runSessionCommand runs command in dir with the caller's stdio.
func runSessionCommand(ctx context.Context, dir, command string, stdio Stdio) error {
	// A terminal's ^C reaches the agent too, and it decides what that means, so
	// it must not kill gitloop before the worktree is cleaned up. Signals aimed
	// at the session as a whole end the command, then cleanup runs.
	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt)
	defer signal.Stop(interrupts)
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()

	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = dir
	cmd.Stdin = stdio.In
	cmd.Stdout = stdio.Out
	cmd.Stderr = stdio.Err
	cmd.WaitDelay = commandWaitDelay
	return cmd.Run()
}

// keepPlan copies the plan from the session worktree to the primary checkout.
// After a failed command, a plan that doesn't even parse isn't worth keeping.
func keepPlan(primary, worktree string, n int, cmdFailed bool, out io.Writer) error {
	target := plan.Path(n)
	data, err := readPlanFile(worktree, target)
	if errors.Is(err, fs.ErrNotExist) {
		if cmdFailed {
			return nil // the command's failure already explains it
		}
		return fmt.Errorf("session ended without writing %s", target)
	}
	if err != nil {
		return fmt.Errorf("plan not copied: %w", err)
	}
	if cmdFailed {
		if _, err := plan.Parse(data); err != nil {
			return fmt.Errorf("plan from the failed session not copied: %s: %w", target, err)
		}
	}
	if err := writeFileInRoot(primary, target, data); err != nil {
		return fmt.Errorf("copy plan to primary checkout: %w", err)
	}
	fmt.Fprintf(out, "Plan saved to %s. Check it with `gitloop plan validate %s`, then run `gitloop decision resolve %d`.\n", target, target, n)
	return nil
}

// readPlanFile reads the regular file at the slash-separated rel under dir. It
// rejects a symlink at any level, since an agent could otherwise point the plan
// at something outside dir and have gitloop read it. A missing file returns an
// error matching fs.ErrNotExist.
func readPlanFile(dir, rel string) ([]byte, error) {
	root, err := os.OpenRoot(dir)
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
		if i < len(parts)-1 && !fi.IsDir() {
			return nil, fmt.Errorf("%s: %s is not a directory", rel, p)
		}
		if i == len(parts)-1 && !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("%s is not a regular file", rel)
		}
	}
	return root.ReadFile(rel)
}

// writeFileInRoot atomically writes the slash-separated rel under dir, creating
// parents. It can't leave dir, and it replaces a symlink rather than following
// it, whatever the checkout it is writing into contains.
func writeFileInRoot(dir, rel string, data []byte) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.MkdirAll(path.Dir(rel), 0o755); err != nil {
		return err
	}
	tmp := rel + ".tmp"
	if err := root.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := root.Rename(tmp, rel); err != nil {
		return errors.Join(err, root.Remove(tmp))
	}
	return nil
}

func writeSessionFile(worktree string, iss gh.Issue, domain string, n int) error {
	root, err := os.OpenRoot(worktree)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.MkdirAll(path.Dir(plan.Path(n)), 0o755); err != nil {
		return fmt.Errorf("prepare session worktree: %w", err)
	}
	if err := writeFileInRoot(worktree, sessionFile, []byte(sessionBrief(iss, domain, n))); err != nil {
		return fmt.Errorf("write %s: %w", sessionFile, err)
	}
	return nil
}

func sessionBrief(iss gh.Issue, domain string, n int) string {
	return fmt.Sprintf(`# GitLoop deliberation session: decision #%[1]d

## Decision

%[2]s

%[3]s

## Your job

Work through this decision with the user, then write the outcome as a plan to:

    %[4]s

This directory is a throwaway copy of the repository. When the session ends, that
one file is kept and every other change and commit here is discarded.

## Plan schema

- version, decision_id, domain and status must have the values shown below.
- spawned_tasks are units of autonomous work. Each needs a unique key matching
  ^[a-z0-9-]+$, a domain, a title, and allowed_paths (doublestar globs relative to
  the repository root). checks are commands that must pass. criteria are prose.
  merge is "auto" or "review", and defaults to "review".
- delegated_decisions hand a sub-decision to another domain. Each needs a unique
  key, a domain, a title and context.
- depends_on lists keys from either section.
- A plan needs at least one task or delegated decision. If neither is warranted,
  the decision should be dismissed instead.

Example:

%[5]s`, n, iss.Title, iss.Body, plan.Path(n), planExample(n, domain))
}

// planExample is the example plan given to session agents.
func planExample(n int, domain string) string {
	return fmt.Sprintf(`version: "1.0"
decision_id: %[1]d
domain: %[2]s
title: "Short name for the outcome"
status: resolved
summary: |
  What was decided and why.
delegated_decisions:
  - key: example-sub-decision
    domain: %[2]s
    title: "A question this decision leaves to its domain"
    context: "What the assignee needs to know."
spawned_tasks:
  - key: example-task
    domain: %[2]s
    title: "A unit of work"
    allowed_paths:
      - "src/example/**"
    checks:
      - "make test"
    criteria:
      - "Observable behaviour that must hold"
    depends_on:
      - example-sub-decision
    merge: review
`, n, domain)
}

// warnDiscarded names the commits and changes a session made that are about to
// be thrown away, other than the plan and the session brief.
func warnDiscarded(ctx context.Context, worktree gitx.Repo, start string, n int, w io.Writer) {
	ctx, cancel := cleanupContext(ctx)
	defer cancel()
	commits, paths, err := listDiscarded(ctx, worktree, start, n)
	if err != nil {
		fmt.Fprintf(w, "warning: decision #%d: could not list what the session changed, all of it is discarded: %v\n", n, err)
		return
	}
	if len(commits) == 0 && len(paths) == 0 {
		return
	}
	fmt.Fprintf(w, "warning: decision #%d: only %s is kept from a session. Discarded:\n", n, plan.Path(n))
	for _, c := range commits {
		fmt.Fprintf(w, "  commit %s\n", c)
	}
	for _, p := range paths {
		fmt.Fprintf(w, "  %s\n", p)
	}
}

func listDiscarded(ctx context.Context, worktree gitx.Repo, start string, n int) (commits, paths []string, err error) {
	log, err := worktree.Run(ctx, "log", "--format=%h %s", start+"..HEAD")
	if err != nil {
		return nil, nil, err
	}
	commits = strings.Split(strings.TrimSpace(log), "\n")
	if commits[0] == "" {
		commits = nil
	}
	committed, err := worktree.DiffNames(ctx, start)
	if err != nil {
		return nil, nil, err
	}
	status, err := worktree.Run(ctx, "status", "--porcelain", "-z", "--untracked-files=all")
	if err != nil {
		return nil, nil, err
	}
	seen := map[string]bool{plan.Path(n): true, sessionFile: true}
	add := func(p string) {
		if p != "" && !seen[p] {
			seen[p] = true
			paths = append(paths, p)
		}
	}
	for _, f := range committed {
		add(f.PreviousPath)
		add(f.Path)
	}
	// Each record is "XY path". A rename or copy is followed by a bare field
	// holding its source path.
	fields := strings.Split(status, "\x00")
	for i := 0; i < len(fields); i++ {
		record := fields[i]
		if len(record) < 4 {
			continue
		}
		add(record[3:])
		if strings.ContainsAny(record[:2], "RC") && i+1 < len(fields) {
			i++
			add(fields[i])
		}
	}
	slices.Sort(paths)
	return commits, paths, nil
}
