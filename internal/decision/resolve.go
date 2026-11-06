package decision

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/IlanEiland1/gitloop/internal/config"
	"github.com/IlanEiland1/gitloop/internal/gh"
	"github.com/IlanEiland1/gitloop/internal/gitx"
	"github.com/IlanEiland1/gitloop/internal/plan"
)

// Resolve validates the decision's plan in the primary checkout, pushes it alone
// on gitloop/d<n>/plan and returns the number of its open PR. Once the branch is
// confirmed to hold that content and the PR exists, the local copy is removed and
// out told so: left untracked, it would make `git pull` refuse once the plan merges.
// Nothing else in the primary checkout is touched. A re-run with no local copy
// reports the open PR, if there is one. The decision stays in-progress: spawn closes
// it after creating children, once the plan merges.
func Resolve(ctx context.Context, c gh.Client, git gitx.Repo, repo *config.Repo, n int, login string, out io.Writer) (int, error) {
	_, domain, err := claimedDecision(ctx, c, n, login)
	if err != nil {
		return 0, err
	}
	branch := plan.Branch(n)
	data, err := loadValidPlan(git.Dir, repo, n, domain)
	if errors.Is(err, fs.ErrNotExist) {
		pr, err := c.FindPRByHead(ctx, branch)
		if err != nil {
			return 0, fmt.Errorf("find plan PR: %w", err)
		}
		if pr == nil {
			return 0, fmt.Errorf("no plan at %s; run `gitloop decision session %d` first", plan.Path(n), n)
		}
		fmt.Fprintf(out, "No local copy of %s: the plan is on branch %s in PR #%d.\n", plan.Path(n), branch, pr.Number)
		return pr.Number, nil
	}
	if err != nil {
		return 0, err
	}
	// Before anything is pushed: a push would land in the other lead's PR.
	if _, err := ownOpenPlanPR(ctx, c, branch, login); err != nil {
		return 0, err
	}
	if err := git.Fetch(ctx, "origin"); err != nil {
		return 0, err
	}

	current, err := branchHoldsPlan(ctx, git, "origin/"+branch, "origin/"+repo.BaseBranch, plan.Path(n), data)
	if err != nil {
		return 0, err
	}
	if !current {
		if err := pushPlanBranch(ctx, git, repo.BaseBranch, branch, n, data); err != nil {
			return 0, err
		}
		if err := git.Fetch(ctx, "origin"); err != nil {
			return 0, err
		}
		current, err = branchHoldsPlan(ctx, git, "origin/"+branch, "origin/"+repo.BaseBranch, plan.Path(n), data)
		if err != nil {
			return 0, err
		}
	}

	number, err := planPR(ctx, c, repo, branch, n, login)
	if err != nil {
		return 0, err
	}
	// The PR exists but the copy stays unless the remote is confirmed to hold it.
	if !current {
		fmt.Fprintf(out, "warning: kept %s: could not confirm that branch %s holds the same plan. PR #%d is open.\n", plan.Path(n), branch, number)
		return number, nil
	}
	if err := removeLocalPlan(git.Dir, plan.Path(n), data); err != nil {
		// The PR is open, so this only stops a later pull: say what to do.
		fmt.Fprintf(out, "warning: could not remove the local copy of %s, so delete it before pulling: %v. The plan is on branch %s in PR #%d.\n", plan.Path(n), err, branch, number)
		return number, nil
	}
	fmt.Fprintf(out, "Removed the local copy of %s: the plan is on branch %s in PR #%d.\n", plan.Path(n), branch, number)
	return number, nil
}

// ownOpenPlanPR returns the open PR from the plan branch, or nil if there is none.
// A PR by someone else is an error: Authority holds a plan PR's recorded author to
// the decision's assignees, so after a release and a new claim it can never pass.
func ownOpenPlanPR(ctx context.Context, c gh.Client, branch, login string) (*gh.PR, error) {
	pr, err := c.FindPRByHead(ctx, branch)
	if err != nil {
		return nil, fmt.Errorf("find plan PR: %w", err)
	}
	if pr != nil && !strings.EqualFold(pr.Author, login) {
		return nil, fmt.Errorf("PR #%d from %s was opened by %q, not %q, so it can't pass the audit for you: close it, then resolve again", pr.Number, branch, pr.Author, login)
	}
	return pr, nil
}

// planPR returns the open PR from the plan branch, creating it if there is none.
func planPR(ctx context.Context, c gh.Client, repo *config.Repo, branch string, n int, login string) (int, error) {
	pr, err := ownOpenPlanPR(ctx, c, branch, login)
	if err != nil {
		return 0, err
	}
	if pr != nil {
		return pr.Number, nil
	}
	// Plan text is agent-written, so none of it goes in the PR: a closing keyword
	// there would close the decision on merge, before spawn gets to run.
	created, err := c.CreatePR(ctx, gh.NewPR{
		Title: fmt.Sprintf("Plan for decision #%d", n),
		Body:  fmt.Sprintf("Decision: #%d\n\nAdds `%s`.\n", n, plan.Path(n)),
		Head:  branch,
		Base:  repo.BaseBranch,
	})
	if err != nil {
		return 0, fmt.Errorf("create plan PR: %w", err)
	}
	return created.Number, nil
}

// removeLocalPlan deletes the file at the slash-separated rel under dir, and nothing
// else. It refuses anything but a regular file reached without symlinks, and a file
// that no longer holds data, since that would be an edit made during the push.
func removeLocalPlan(dir, rel string, data []byte) error {
	current, err := gitx.Repo{Dir: dir}.ReadRegularFile(rel)
	if err != nil {
		return err
	}
	if !bytes.Equal(current, data) {
		return fmt.Errorf("%s changed after it was read", rel)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return root.Remove(rel)
}

func loadValidPlan(dir string, repo *config.Repo, n int, domain string) ([]byte, error) {
	target := plan.Path(n)
	data, err := gitx.Repo{Dir: dir}.ReadRegularFile(target)
	if err != nil { // matches fs.ErrNotExist if there is no local copy
		return nil, err
	}
	p, err := plan.Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", target, err)
	}
	if err := p.Validate(repo.DomainNames()); err != nil {
		return nil, fmt.Errorf("%s is invalid:\n%w", target, err)
	}
	if p.DecisionID != n {
		return nil, fmt.Errorf("%s: decision_id is %d, want %d", target, p.DecisionID, n)
	}
	if p.Domain != domain {
		return nil, fmt.Errorf("%s: domain is %q, but decision #%d is in %q", target, p.Domain, n, domain)
	}
	return data, nil
}

// branchHoldsPlan reports whether ref exists, changes nothing but file since it
// left base, and holds exactly data there. Fetch prunes, so a tracking ref means
// the branch is on the remote.
func branchHoldsPlan(ctx context.Context, git gitx.Repo, ref, base, file string, data []byte) (bool, error) {
	found, err := git.Run(ctx, "for-each-ref", "--format=%(objectname)", "refs/remotes/"+ref)
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(found) == "" {
		return false, nil
	}
	changed, err := git.Run(ctx, "diff", "--name-only", "-z", "--no-renames", base+"..."+ref, "--")
	if err != nil {
		return false, err
	}
	if changed != file+"\x00" {
		return false, nil
	}
	content, err := git.Run(ctx, "show", ref+":"+file)
	if err != nil {
		return false, err
	}
	return content == string(data), nil
}

// pushPlanBranch builds the single-file commit in a temporary worktree on the
// plan branch, reset to origin/<base>, and pushes it.
func pushPlanBranch(ctx context.Context, git gitx.Repo, base, branch string, n int, data []byte) (err error) {
	rel := path.Join(sessionsDir, fmt.Sprintf("d%d-plan", n))
	if err := git.WorktreeAdd(ctx, rel, branch, "origin/"+base); err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := cleanupContext(ctx)
		defer cancel()
		if rmErr := git.WorktreeRemove(cleanup, rel); rmErr != nil {
			err = errors.Join(err, fmt.Errorf("remove temporary worktree: %w", rmErr))
		}
	}()

	worktree := gitx.Repo{Dir: filepath.Join(git.Dir, filepath.FromSlash(rel))}
	if err := writeFileInRoot(worktree.Dir, plan.Path(n), data); err != nil {
		return err
	}
	committed, err := worktree.CommitAll(ctx, fmt.Sprintf("plan: decision #%d", n))
	if err != nil {
		return err
	}
	if !committed {
		return fmt.Errorf("nothing to commit: origin/%s already has this %s, or the path is ignored", base, plan.Path(n))
	}
	return worktree.PushBranch(ctx, branch)
}
