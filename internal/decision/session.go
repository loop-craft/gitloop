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
// The worktree shares the primary's refs, so a moved local base branch is put
// back, and any other changed ref is named in a warning and left alone.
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
	refsBefore, err := snapshotRefs(ctx, git)
	if err != nil {
		return err
	}

	cmdErr := runSessionCommand(ctx, worktree.Dir, command, stdio)
	if cmdErr != nil {
		cmdErr = fmt.Errorf("session command failed: %w", cmdErr)
	}
	planErr := keepPlan(git.Dir, worktree.Dir, n, cmdErr != nil, stdio.Out)
	refErr := settleSession(ctx, git, worktree, repo.BaseBranch, strings.TrimSpace(start), refsBefore, n, stdio.Err)
	return errors.Join(cmdErr, planErr, refErr)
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
// After a failed command, a plan that doesn't parse may be an unfinished draft:
// it is saved beside the plan path, so it survives without replacing a good plan.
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
		if _, parseErr := plan.Parse(data); parseErr != nil {
			failed := target + ".failed"
			if err := writeFileInRoot(primary, failed, data); err != nil {
				return fmt.Errorf("save unparseable plan from the failed session to %s: %w", failed, errors.Join(err, parseErr))
			}
			return fmt.Errorf("plan from the failed session does not parse, saved it to %s: %w", failed, parseErr)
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

// refChange is a ref that differs from its pre-session value. An empty old means
// it was created, and an empty new means it was deleted.
type refChange struct {
	ref, old, new string
	note          string
}

func (c refChange) String() string {
	var what string
	switch {
	case c.old == "":
		what = "created at " + c.new
	case c.new == "":
		what = "deleted, was " + c.old
	default:
		what = "moved from " + c.old + " to " + c.new
	}
	return c.ref + ": " + what + c.note
}

func snapshotRefs(ctx context.Context, git gitx.Repo) (map[string]string, error) {
	out, err := git.Run(ctx, "for-each-ref", "--format=%(refname) %(objectname)", "refs/heads", "refs/tags")
	if err != nil {
		return nil, err
	}
	refs := map[string]string{}
	for line := range strings.Lines(out) {
		if name, sha, ok := strings.Cut(strings.TrimSpace(line), " "); ok {
			refs[name] = sha
		}
	}
	return refs, nil
}

func diffRefs(before, after map[string]string) []refChange {
	var changes []refChange
	for ref, sha := range before {
		if after[ref] != sha {
			changes = append(changes, refChange{ref: ref, old: sha, new: after[ref]})
		}
	}
	for ref, sha := range after {
		if _, ok := before[ref]; !ok {
			changes = append(changes, refChange{ref: ref, new: sha})
		}
	}
	slices.SortFunc(changes, func(a, b refChange) int { return strings.Compare(a.ref, b.ref) })
	return changes
}

// settleSession deals with what the session did to the shared refs and reports
// what is lost. A moved local base branch is restored with a compare-and-swap,
// unless another worktree has it checked out: there the move may be the
// developer's own, and resetting it would make their files look staged. Every
// other changed ref is left alone, since `gitloop start` may be creating worker
// branches right now. The discarded list is computed first, because restoring
// the base branch moves a session HEAD that is on it.
func settleSession(ctx context.Context, git, worktree gitx.Repo, base, start string, before map[string]string, n int, w io.Writer) error {
	ctx, cancel := cleanupContext(ctx)
	defer cancel()
	after, err := snapshotRefs(ctx, git)
	if err != nil {
		return err
	}
	var restore *refChange
	var kept []refChange
	for _, c := range diffRefs(before, after) {
		if c.ref == "refs/heads/"+base && c.old != "" {
			holder, err := git.BranchHolder(ctx, base, worktree.Dir)
			if err != nil {
				return err
			}
			if holder == "" {
				restore = &c
				continue
			}
			c.note = " (checked out in " + holder + ", so not restored)"
		}
		kept = append(kept, c)
	}

	commits, paths, listErr := listDiscarded(ctx, worktree, discardedRevs(start, before, restore, kept), n)

	var restoreErr error
	if restore != nil {
		// An empty expected value makes this require that the ref doesn't exist.
		if _, err := git.Run(ctx, "update-ref", restore.ref, restore.old, restore.new); err != nil {
			restoreErr = fmt.Errorf("restore %s: %w", restore.ref, err)
		}
	}

	if listErr != nil {
		fmt.Fprintf(w, "warning: decision #%d: could not list what the session changed; its uncommitted changes and unreferenced commits are discarded: %v\n", n, listErr)
	} else if len(commits) > 0 || len(paths) > 0 {
		fmt.Fprintf(w, "warning: decision #%d: only %s is kept from a session. Discarded:\n", n, plan.Path(n))
		for _, c := range commits {
			fmt.Fprintf(w, "  commit %s\n", c)
		}
		for _, p := range paths {
			fmt.Fprintf(w, "  %s\n", p)
		}
	}
	if restore != nil && restoreErr == nil {
		fmt.Fprintf(w, "warning: decision #%d: the session changed the local base branch; restored %s to %s (%s)\n", n, restore.ref, restore.old, *restore)
	}
	if len(kept) > 0 {
		fmt.Fprintf(w, "warning: decision #%d: these refs changed during the session and were left as they are. They were NOT discarded, and may be the agent's or another gitloop process's:\n", n)
		for _, c := range kept {
			fmt.Fprintf(w, "  %s\n", c)
		}
	}
	return restoreErr
}

// discardedRevs selects the commits that are lost with the session: those at its
// HEAD or on a restored base branch, excluding anything already there before it
// or still reachable from a ref left in place.
func discardedRevs(start string, before map[string]string, restore *refChange, kept []refChange) []string {
	revs := []string{"HEAD"}
	if restore != nil && restore.new != "" {
		revs = append(revs, restore.new)
	}
	revs = append(revs, "--not", start)
	for _, sha := range before {
		revs = append(revs, sha)
	}
	for _, c := range kept {
		if c.new != "" {
			revs = append(revs, c.new)
		}
	}
	return revs
}

func listDiscarded(ctx context.Context, worktree gitx.Repo, revs []string, n int) (commits, paths []string, err error) {
	log, err := worktree.Run(ctx, slices.Concat([]string{"log", "--format=%h %s"}, revs, []string{"--"})...)
	if err != nil {
		return nil, nil, err
	}
	for line := range strings.Lines(log) {
		commits = append(commits, strings.TrimSpace(line))
	}
	committed, err := worktree.Run(ctx, slices.Concat([]string{"log", "--format=", "--name-only", "--no-renames", "-z"}, revs, []string{"--"})...)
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
	for p := range strings.SplitSeq(committed, "\x00") {
		add(p)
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
