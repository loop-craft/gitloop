// Package authority decides who may act in a domain and whether a plan on the
// base branch was approved by one of them.
package authority

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/IlanEiland1/gitloop/internal/config"
	"github.com/IlanEiland1/gitloop/internal/gh"
	"github.com/IlanEiland1/gitloop/internal/plan"
)

// ErrDenied marks a refusal: authority was checked and isn't there, so the fault
// lies with the plan or config. A failed lookup, which leaves no verdict, is never
// ErrDenied. Test with errors.Is.
var ErrDenied = errors.New("authority denied")

// denial wraps ErrDenied without adding it to the text, which is shown to users.
type denial struct{ msg string }

func (d *denial) Error() string { return d.msg }
func (d *denial) Unwrap() error { return ErrDenied }

func denied(format string, args ...any) error {
	return &denial{msg: fmt.Sprintf(format, args...)}
}

// IsMember reports whether login belongs to the domain authority a. Users are
// compared case-insensitively. A failed team lookup is an error, never false.
func IsMember(ctx context.Context, c gh.Client, a config.DomainAuthority, login string) (bool, error) {
	if login == "" {
		return false, nil
	}
	if a.Team != "" {
		org, slug, ok := strings.Cut(a.Team, "/")
		if !ok || org == "" || slug == "" {
			return false, denied("team %q must be of the form org/slug", a.Team)
		}
		in, err := c.IsTeamMember(ctx, org, slug, login)
		if err != nil {
			return false, fmt.Errorf("check team %s: %w", a.Team, err)
		}
		return in, nil
	}
	for _, u := range a.Users {
		if strings.EqualFold(u, login) {
			return true, nil
		}
	}
	return false, nil
}

// VerifyPlanProvenance checks that the plan on baseBranch was merged through a
// PR from the decision's plan branch into baseBranch, whose author belongs to
// plan.Domain, and returns that author. A direct push has no PR and fails, as
// does an empty or unconfigured domain. Any other branch fails because the audit
// skips ordinary branches, so such a PR never had the plan-PR checks. Those
// failures wrap ErrDenied; a failed lookup wraps its cause instead.
func VerifyPlanProvenance(ctx context.Context, c gh.Client, repo *config.Repo, p *plan.Plan, baseBranch string) (string, error) {
	if p.Domain == "" {
		return "", denied("plan for decision #%d has no domain", p.DecisionID)
	}
	auth, ok := repo.Domains[p.Domain]
	if !ok {
		return "", denied("plan domain %q is not configured in the repo config", p.Domain)
	}
	path := plan.Path(p.DecisionID)
	sha, err := c.LastCommitForPath(ctx, path, baseBranch)
	if err != nil {
		return "", fmt.Errorf("find last commit of %s on %s: %w", path, baseBranch, err)
	}
	pr, err := c.MergedPRForCommit(ctx, sha)
	if err != nil {
		return "", fmt.Errorf("find merged PR for commit %s: %w", sha, err)
	}
	if pr == nil {
		return "", denied("commit %s changing %s has no merged PR (direct push?)", sha, path)
	}
	if pr.Base != baseBranch {
		return "", denied("PR #%d merged into %q, not %q", pr.Number, pr.Base, baseBranch)
	}
	if want := plan.Branch(p.DecisionID); pr.Head != want {
		return "", denied("PR #%d merged from branch %q, not the plan branch %q", pr.Number, pr.Head, want)
	}
	member, err := IsMember(ctx, c, auth, pr.Author)
	if err != nil {
		return "", err
	}
	if !member {
		return "", denied("PR #%d author %q is not a member of domain %q", pr.Number, pr.Author, p.Domain)
	}
	return pr.Author, nil
}
