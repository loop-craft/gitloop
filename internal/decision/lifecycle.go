// Package decision implements the decision issue lifecycle: new, list, claim,
// release, dismiss, deliberation sessions and resolving to a plan PR.
package decision

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/IlanEiland1/gitloop/internal/authority"
	"github.com/IlanEiland1/gitloop/internal/config"
	"github.com/IlanEiland1/gitloop/internal/gh"
	"github.com/IlanEiland1/gitloop/internal/state"
)

const claimKind = "decision"

// New opens a decision issue in domain and returns its number.
func New(ctx context.Context, c gh.Client, domain, title, context string) (int, error) {
	if strings.TrimSpace(title) == "" {
		return 0, errors.New("decision title is required")
	}
	labels := []string{state.LabelDecision, state.DomainLabel(domain), state.StatusOpen}
	if err := c.EnsureLabels(ctx, labels); err != nil {
		return 0, fmt.Errorf("ensure labels: %w", err)
	}
	iss, err := c.CreateIssue(ctx, gh.NewIssue{
		Title:  title,
		Body:   state.RenderBody(context, state.Meta{Kind: claimKind}),
		Labels: labels,
	})
	if err != nil {
		return 0, fmt.Errorf("create decision: %w", err)
	}
	return iss.Number, nil
}

// List returns open decisions, restricted to domain unless it is empty.
func List(ctx context.Context, c gh.Client, domain string) ([]gh.Issue, error) {
	labels := []string{state.LabelDecision}
	if domain != "" {
		labels = append(labels, state.DomainLabel(domain))
	}
	return c.ListIssues(ctx, labels, "open")
}

func getDecision(ctx context.Context, c gh.Client, n int) (gh.Issue, error) {
	iss, err := c.GetIssue(ctx, n)
	if err != nil {
		return gh.Issue{}, err
	}
	if !slices.Contains(iss.Labels, state.LabelDecision) {
		return gh.Issue{}, fmt.Errorf("#%d is not a decision", n)
	}
	return iss, nil
}

func domainOf(iss gh.Issue) (string, bool) {
	for _, l := range iss.Labels {
		if d, ok := strings.CutPrefix(l, "domain:"); ok {
			return d, true
		}
	}
	return "", false
}

func isAssignee(iss gh.Issue, login string) bool {
	return slices.ContainsFunc(iss.Assignees, func(a string) bool { return strings.EqualFold(a, login) })
}

// Claim lets a member of the decision's domain take it. Only one claimant wins;
// the loser gets an error naming the holder.
func Claim(ctx context.Context, c gh.Client, repo *config.Repo, n int, login string) error {
	iss, err := getDecision(ctx, c, n)
	if err != nil {
		return err
	}
	if iss.State != "open" {
		return fmt.Errorf("decision #%d is %s", n, iss.State)
	}
	domain, ok := domainOf(iss)
	if !ok {
		return fmt.Errorf("decision #%d has no domain label", n)
	}
	auth, ok := repo.Domains[domain]
	if !ok {
		return fmt.Errorf("decision #%d domain %q is not configured in the repo config", n, domain)
	}
	member, err := authority.IsMember(ctx, c, auth, login)
	if err != nil {
		return err
	}
	if !member {
		return fmt.Errorf("%s is not a member of domain %q", login, domain)
	}
	won, err := state.Claim(ctx, c, claimKind, n, repo.BaseBranch, login)
	if err != nil {
		return err
	}
	if !won {
		// Re-read: the winner may have assigned itself since our first read.
		cur, gerr := c.GetIssue(ctx, n)
		if gerr == nil && len(cur.Assignees) > 0 {
			return fmt.Errorf("decision #%d is already claimed by %s", n, strings.Join(cur.Assignees, ", "))
		}
		return fmt.Errorf("decision #%d is already claimed", n)
	}
	if err := c.EditLabels(ctx, n, []string{state.StatusInProgress}, []string{state.StatusOpen}); err != nil {
		return fmt.Errorf("label decision #%d: %w", n, err)
	}
	return nil
}

// ReleaseDecision gives a claimed decision back. Only the assignee may do it.
func ReleaseDecision(ctx context.Context, c gh.Client, n int, login string) error {
	iss, err := getDecision(ctx, c, n)
	if err != nil {
		return err
	}
	if !isAssignee(iss, login) {
		return fmt.Errorf("decision #%d is not claimed by %s", n, login)
	}
	if err := state.Release(ctx, c, claimKind, n); err != nil {
		return err
	}
	if err := c.EditLabels(ctx, n, []string{state.StatusOpen}, []string{state.StatusInProgress}); err != nil {
		return fmt.Errorf("label decision #%d: %w", n, err)
	}
	return nil
}

// Dismiss closes a claimed decision as not planned, recording reason. It
// creates no tasks.
func Dismiss(ctx context.Context, c gh.Client, n int, login, reason string) error {
	if strings.TrimSpace(reason) == "" {
		return errors.New("a reason is required to dismiss a decision")
	}
	iss, err := getDecision(ctx, c, n)
	if err != nil {
		return err
	}
	if !isAssignee(iss, login) {
		return fmt.Errorf("decision #%d is not claimed by %s; claim it first", n, login)
	}
	if err := c.EditLabels(ctx, n, []string{state.StatusDismissed}, []string{state.StatusOpen, state.StatusInProgress}); err != nil {
		return fmt.Errorf("label decision #%d: %w", n, err)
	}
	if err := c.Comment(ctx, n, fmt.Sprintf("Dismissed by @%s: %s", login, reason)); err != nil {
		return fmt.Errorf("comment on decision #%d: %w", n, err)
	}
	if err := c.CloseIssue(ctx, n, "not_planned"); err != nil {
		return fmt.Errorf("close decision #%d: %w", n, err)
	}
	return nil
}

// ParseIssueArg parses "42" or "#42". An empty argument usually means an
// unquoted "#42" was eaten as a shell comment.
func ParseIssueArg(s string) (int, error) {
	if s == "" {
		return 0, errors.New("missing issue number (if you typed #42 unquoted, your shell treated it as a comment; quote it or omit the #)")
	}
	n, err := strconv.Atoi(strings.TrimPrefix(s, "#"))
	if err != nil || n < 1 {
		return 0, fmt.Errorf("invalid issue number %q", s)
	}
	return n, nil
}
