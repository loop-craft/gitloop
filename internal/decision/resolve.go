package decision

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"strings"

	"github.com/IlanEiland1/gitloop/internal/config"
	"github.com/IlanEiland1/gitloop/internal/gh"
	"github.com/IlanEiland1/gitloop/internal/gitx"
	"github.com/IlanEiland1/gitloop/internal/plan"
)

// Resolve validates the decision's plan in the primary checkout, pushes it alone
// on gitloop/d<n>/plan and returns the number of its open PR. The primary
// checkout's HEAD, index and files are not touched, and the decision stays
// in-progress: spawn closes it after creating children, once the plan merges.
func Resolve(ctx context.Context, c gh.Client, git gitx.Repo, repo *config.Repo, n int, login string) (int, error) {
	_, domain, err := claimedDecision(ctx, c, n, login)
	if err != nil {
		return 0, err
	}
	data, err := loadValidPlan(git.Dir, repo, n, domain)
	if err != nil {
		return 0, err
	}
	if err := git.Fetch(ctx, "origin"); err != nil {
		return 0, err
	}

	branch := fmt.Sprintf("gitloop/d%d/plan", n)
	current, err := branchHoldsPlan(ctx, git, "origin/"+branch, "origin/"+repo.BaseBranch, plan.Path(n), data)
	if err != nil {
		return 0, err
	}
	if !current {
		if err := pushPlanBranch(ctx, git, repo.BaseBranch, branch, n, data); err != nil {
			return 0, err
		}
	}

	pr, err := c.FindPRByHead(ctx, branch)
	if err != nil {
		return 0, fmt.Errorf("find plan PR: %w", err)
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

func loadValidPlan(dir string, repo *config.Repo, n int, domain string) ([]byte, error) {
	target := plan.Path(n)
	data, err := readPlanFile(dir, target)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("no plan at %s; run `gitloop decision session %d` first", target, n)
	}
	if err != nil {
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
