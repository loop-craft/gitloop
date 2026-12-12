package gh

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"

	"github.com/google/go-github/v93/github"

	"github.com/loop-craft/gitloop/internal/plan"
)

const perPage = 100

// New returns a Client for repoSlug ("owner/repo"), authenticating with
// GH_TOKEN, then GITHUB_TOKEN, then `gh auth token`.
func New(ctx context.Context, repoSlug string) (Client, error) {
	owner, repo, ok := strings.Cut(repoSlug, "/")
	if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") {
		return nil, fmt.Errorf("gh: repo %q is not in owner/repo form", repoSlug)
	}
	token, err := resolveToken(ctx, os.Getenv, ghAuthToken)
	if err != nil {
		return nil, err
	}
	return newGithubClient("", token, owner, repo)
}

func resolveToken(ctx context.Context, getenv func(string) string, ghAuth func(context.Context) (string, error)) (string, error) {
	for _, name := range []string{"GH_TOKEN", "GITHUB_TOKEN"} {
		if v := getenv(name); v != "" {
			return v, nil
		}
	}
	out, err := ghAuth(ctx)
	if err != nil {
		return "", fmt.Errorf("gh: no GH_TOKEN or GITHUB_TOKEN, and `gh auth token` failed: %w", err)
	}
	token := strings.TrimSpace(out)
	if token == "" {
		return "", errors.New("gh: no GH_TOKEN or GITHUB_TOKEN, and `gh auth token` returned nothing")
	}
	return token, nil
}

func ghAuthToken(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, "gh", "auth", "token").Output()
	return string(out), err
}

type githubClient struct {
	gh          *github.Client
	owner, repo string
}

var _ Client = (*githubClient)(nil)

// newGithubClient talks to baseURL, or to github.com if it's empty.
func newGithubClient(baseURL, token, owner, repo string) (*githubClient, error) {
	opts := []github.ClientOptionsFunc{github.WithAuthToken(token)}
	if baseURL != "" {
		opts = append(opts, github.WithURLs(&baseURL, &baseURL))
	}
	c, err := github.NewClient(opts...)
	if err != nil {
		return nil, fmt.Errorf("gh: %w", err)
	}
	return &githubClient{gh: c, owner: owner, repo: repo}, nil
}

// responseOf returns the status and message of a GitHub API error.
func responseOf(err error) (status int, message string) {
	var e *github.ErrorResponse
	if errors.As(err, &e) && e.Response != nil {
		return e.Response.StatusCode, e.Message
	}
	return 0, ""
}

// wrap names the operation and maps a 404 to ErrNotFound.
func wrap(op string, err error) error {
	if status, _ := responseOf(err); status == http.StatusNotFound {
		return fmt.Errorf("gh: %s: %w: %v", op, ErrNotFound, err)
	}
	return fmt.Errorf("gh: %s: %w", op, err)
}

func toIssue(i *github.Issue) Issue {
	out := Issue{
		Number:      i.GetNumber(),
		Title:       i.GetTitle(),
		Body:        i.GetBody(),
		State:       i.GetState(),
		StateReason: i.GetStateReason(),
		Author:      i.GetUser().GetLogin(),
	}
	for _, l := range i.Labels {
		out.Labels = append(out.Labels, l.GetName())
	}
	for _, a := range i.Assignees {
		out.Assignees = append(out.Assignees, a.GetLogin())
	}
	return out
}

func toPR(p *github.PullRequest) PR {
	return PR{
		Number: p.GetNumber(),
		Title:  p.GetTitle(),
		Body:   p.GetBody(),
		Author: p.GetUser().GetLogin(),
		State:  p.GetState(),
		// List endpoints return merged_at but omit merged.
		Merged:  p.GetMerged() || p.MergedAt != nil,
		Head:    p.GetHead().GetRef(),
		Base:    p.GetBase().GetRef(),
		HeadSHA: p.GetHead().GetSHA(),
	}
}

func (c *githubClient) CreateIssue(ctx context.Context, in NewIssue) (Issue, error) {
	i, _, err := c.gh.Issues.Create(ctx, c.owner, c.repo, github.CreateIssueRequest{
		Title:     in.Title,
		Body:      &in.Body,
		Labels:    in.Labels,
		Assignees: in.Assignees,
	})
	if err != nil {
		return Issue{}, wrap("create issue", err)
	}
	return toIssue(i), nil
}

func (c *githubClient) GetIssue(ctx context.Context, n int) (Issue, error) {
	i, _, err := c.gh.Issues.Get(ctx, c.owner, c.repo, n)
	if err != nil {
		return Issue{}, wrap(fmt.Sprintf("get issue #%d", n), err)
	}
	if i.IsPullRequest() {
		return Issue{}, fmt.Errorf("gh: get issue #%d: %w: it is a pull request", n, ErrNotFound)
	}
	return toIssue(i), nil
}

func (c *githubClient) ListIssues(ctx context.Context, labels []string, state string) ([]Issue, error) {
	opts := &github.IssueListByRepoOptions{
		State:       state,
		Labels:      labels,
		Sort:        "created",
		Direction:   "asc",
		ListOptions: github.ListOptions{PerPage: perPage},
	}
	var out []Issue
	for i, err := range c.gh.Issues.ListByRepoIter(ctx, c.owner, c.repo, opts) {
		if err != nil {
			return nil, wrap("list issues", err)
		}
		if !i.IsPullRequest() {
			out = append(out, toIssue(i))
		}
	}
	return out, nil
}

func (c *githubClient) EditLabels(ctx context.Context, n int, add, remove []string) error {
	if len(add) > 0 {
		if _, _, err := c.gh.Issues.AddLabelsToIssue(ctx, c.owner, c.repo, n, add); err != nil {
			return wrap(fmt.Sprintf("add labels to #%d", n), err)
		}
	}
	for _, label := range remove {
		_, err := c.gh.Issues.RemoveLabelForIssue(ctx, c.owner, c.repo, n, label)
		if err == nil {
			continue
		}
		if status, msg := responseOf(err); status == http.StatusNotFound && msg == "Label does not exist" {
			continue
		}
		return wrap(fmt.Sprintf("remove label %q from #%d", label, n), err)
	}
	return nil
}

func (c *githubClient) SetAssignees(ctx context.Context, n int, logins []string) error {
	if logins == nil {
		logins = []string{} // nil would leave the assignees unchanged
	}
	i, _, err := c.gh.Issues.Update(ctx, c.owner, c.repo, n, github.UpdateIssueRequest{Assignees: logins})
	if err != nil {
		return wrap(fmt.Sprintf("assign #%d", n), err)
	}
	// GitHub answers 200 and silently drops logins it can't assign.
	assigned := toIssue(i).Assignees
	for _, login := range logins {
		if !slices.ContainsFunc(assigned, func(a string) bool { return strings.EqualFold(a, login) }) {
			return fmt.Errorf("gh: assign #%d: GitHub did not assign %s; do they have access to the repository?", n, login)
		}
	}
	return nil
}

func (c *githubClient) Comment(ctx context.Context, n int, body string) error {
	if _, _, err := c.gh.Issues.CreateComment(ctx, c.owner, c.repo, n, github.IssueCommentRequest{Body: body}); err != nil {
		return wrap(fmt.Sprintf("comment on #%d", n), err)
	}
	return nil
}

func (c *githubClient) ListComments(ctx context.Context, n int) ([]string, error) {
	opts := &github.IssueListCommentsOptions{
		Sort:        github.Ptr("created"),
		Direction:   github.Ptr("asc"),
		ListOptions: github.ListOptions{PerPage: perPage},
	}
	var out []string
	for cm, err := range c.gh.Issues.ListCommentsIter(ctx, c.owner, c.repo, n, opts) {
		if err != nil {
			return nil, wrap(fmt.Sprintf("list comments on #%d", n), err)
		}
		out = append(out, cm.GetBody())
	}
	return out, nil
}

func (c *githubClient) CloseIssue(ctx context.Context, n int, reason string) error {
	state := "closed"
	_, _, err := c.gh.Issues.Update(ctx, c.owner, c.repo, n, github.UpdateIssueRequest{State: &state, StateReason: &reason})
	if err != nil {
		return wrap(fmt.Sprintf("close #%d", n), err)
	}
	return nil
}

func (c *githubClient) EnsureLabels(ctx context.Context, names []string) error {
	for _, name := range names {
		_, _, err := c.gh.Issues.CreateLabel(ctx, c.owner, c.repo, github.CreateIssueLabelRequest{Name: name})
		if err != nil && !isAlreadyExists(err) {
			return wrap(fmt.Sprintf("create label %q", name), err)
		}
	}
	return nil
}

func (c *githubClient) ListLabels(ctx context.Context) ([]string, error) {
	var out []string
	for l, err := range c.gh.Issues.ListLabelsIter(ctx, c.owner, c.repo, &github.ListOptions{PerPage: perPage}) {
		if err != nil {
			return nil, wrap("list labels", err)
		}
		out = append(out, l.GetName())
	}
	return out, nil
}

func isAlreadyExists(err error) bool {
	var e *github.ErrorResponse
	if !errors.As(err, &e) {
		return false
	}
	return slices.ContainsFunc(e.Errors, func(d github.Error) bool { return d.Code == "already_exists" })
}

func (c *githubClient) BranchSHA(ctx context.Context, branch string) (string, error) {
	r, _, err := c.gh.Git.GetRef(ctx, c.owner, c.repo, "heads/"+branch)
	if err != nil {
		return "", wrap(fmt.Sprintf("read branch %s", branch), err)
	}
	return r.GetObject().GetSHA(), nil
}

func requireFullRef(ref string) error {
	if !strings.HasPrefix(ref, "refs/") {
		return fmt.Errorf("gh: ref %q must be a full refs/... name", ref)
	}
	return nil
}

func (c *githubClient) CreateRef(ctx context.Context, ref, sha string) error {
	if err := requireFullRef(ref); err != nil {
		return err
	}
	_, _, err := c.gh.Git.CreateRef(ctx, c.owner, c.repo, github.CreateRef{Ref: ref, SHA: sha})
	if err == nil {
		return nil
	}
	if status, msg := responseOf(err); status == http.StatusUnprocessableEntity && strings.Contains(msg, "Reference already exists") {
		return fmt.Errorf("gh: create ref %s: %w", ref, ErrRefExists)
	}
	return wrap(fmt.Sprintf("create ref %s", ref), err)
}

func (c *githubClient) DeleteRef(ctx context.Context, ref string) error {
	if err := requireFullRef(ref); err != nil {
		return err
	}
	// go-github strips the refs/ prefix that the delete endpoint's path omits.
	_, err := c.gh.Git.DeleteRef(ctx, c.owner, c.repo, ref)
	if err == nil {
		return nil
	}
	// GitHub answers a missing ref with 422 here, not 404.
	if status, msg := responseOf(err); status == http.StatusUnprocessableEntity && strings.Contains(msg, "Reference does not exist") {
		return fmt.Errorf("gh: delete ref %s: %w", ref, ErrNotFound)
	}
	return wrap(fmt.Sprintf("delete ref %s", ref), err)
}

func (c *githubClient) CreatePR(ctx context.Context, in NewPR) (PR, error) {
	p, _, err := c.gh.PullRequests.Create(ctx, c.owner, c.repo, github.CreatePullRequest{
		Title: &in.Title,
		Body:  &in.Body,
		Head:  in.Head,
		Base:  in.Base,
	})
	if err != nil {
		return PR{}, wrap("create PR", err)
	}
	return toPR(p), nil
}

func (c *githubClient) FindPRByHead(ctx context.Context, branch string) (*PR, error) {
	prs, _, err := c.gh.PullRequests.List(ctx, c.owner, c.repo, &github.PullRequestListOptions{
		State: "open",
		Head:  c.owner + ":" + branch,
	})
	if err != nil {
		return nil, wrap(fmt.Sprintf("find PR for %s", branch), err)
	}
	if len(prs) == 0 {
		return nil, nil
	}
	pr := toPR(prs[0])
	return &pr, nil
}

func (c *githubClient) GetPR(ctx context.Context, n int) (PR, error) {
	p, _, err := c.gh.PullRequests.Get(ctx, c.owner, c.repo, n)
	if err != nil {
		return PR{}, wrap(fmt.Sprintf("get PR #%d", n), err)
	}
	return toPR(p), nil
}

func (c *githubClient) ListPRFiles(ctx context.Context, n int) ([]plan.ChangedFile, error) {
	var out []plan.ChangedFile
	for f, err := range c.gh.PullRequests.ListFilesIter(ctx, c.owner, c.repo, n, &github.ListOptions{PerPage: perPage}) {
		if err != nil {
			return nil, wrap(fmt.Sprintf("list files of PR #%d", n), err)
		}
		out = append(out, plan.ChangedFile{Path: f.GetFilename(), PreviousPath: f.GetPreviousFilename()})
	}
	if len(out) >= maxPRFiles {
		return nil, fmt.Errorf("gh: list files of PR #%d: %w", n, ErrTooManyFiles)
	}
	return out, nil
}

// GetFile resolves ref to one commit, so that the symlink walk and the read see
// the same tree even if a branch moves between them.
func (c *githubClient) GetFile(ctx context.Context, path, ref string) ([]byte, error) {
	op := fmt.Sprintf("read %s at %s", path, ref)
	commit, _, err := c.gh.Repositories.GetCommitSHA1(ctx, c.owner, c.repo, ref, "")
	if err != nil {
		return nil, wrap(op, err)
	}
	if commit = strings.TrimSpace(commit); commit == "" {
		return nil, fmt.Errorf("gh: %s: GitHub returned no commit for the ref", op)
	}
	if err := c.rejectSymlinks(ctx, op, path, commit); err != nil {
		return nil, err
	}
	f, _, _, err := c.gh.Repositories.GetContents(ctx, c.owner, c.repo, path, &github.RepositoryContentGetOptions{Ref: commit})
	if err != nil {
		return nil, wrap(op, err)
	}
	if f == nil || f.GetType() != "file" {
		return nil, fmt.Errorf("gh: %s: not a regular file", op)
	}
	content, err := f.GetContent()
	if err != nil {
		return nil, fmt.Errorf("gh: %s: %w", op, err)
	}
	return []byte(content), nil
}

// rejectSymlinks walks path one tree at a time from commit's root. It returns
// ErrSymlink at the first symlink and ErrNotFound if a component doesn't exist.
func (c *githubClient) rejectSymlinks(ctx context.Context, op, path, commit string) error {
	const symlinkMode = "120000"
	sha := commit
	parts := strings.Split(path, "/")
	for i, name := range parts {
		tree, _, err := c.gh.Git.GetTree(ctx, c.owner, c.repo, sha, false)
		if err != nil {
			return wrap(op, err)
		}
		at := slices.IndexFunc(tree.Entries, func(e *github.TreeEntry) bool { return e.GetPath() == name })
		if at < 0 {
			if tree.GetTruncated() {
				return fmt.Errorf("gh: %s: the listing of %q is truncated, so its symlinks can't be ruled out", op, strings.Join(parts[:i], "/"))
			}
			return fmt.Errorf("gh: %s: %w", op, ErrNotFound)
		}
		entry := tree.Entries[at]
		if entry.GetMode() == symlinkMode {
			return fmt.Errorf("gh: %s: %w: %s", op, ErrSymlink, strings.Join(parts[:i+1], "/"))
		}
		if i == len(parts)-1 {
			return nil
		}
		if entry.GetType() != "tree" {
			return fmt.Errorf("gh: %s: %w", op, ErrNotFound)
		}
		sha = entry.GetSHA()
	}
	return nil
}

func (c *githubClient) LastCommitForPath(ctx context.Context, path, ref string) (string, error) {
	op := fmt.Sprintf("last commit for %s at %s", path, ref)
	commits, _, err := c.gh.Repositories.ListCommits(ctx, c.owner, c.repo, &github.CommitsListOptions{
		SHA:         ref,
		Path:        path,
		ListOptions: github.ListOptions{PerPage: 1},
	})
	if err != nil {
		return "", wrap(op, err)
	}
	if len(commits) == 0 {
		return "", fmt.Errorf("gh: %s: %w", op, ErrNotFound)
	}
	return commits[0].GetSHA(), nil
}

func (c *githubClient) MergedPRForCommit(ctx context.Context, sha string) (*PR, error) {
	for p, err := range c.gh.PullRequests.ListPullRequestsWithCommitIter(ctx, c.owner, c.repo, sha, &github.ListOptions{PerPage: perPage}) {
		if err != nil {
			return nil, wrap(fmt.Sprintf("PRs for commit %s", sha), err)
		}
		if pr := toPR(p); pr.Merged {
			return &pr, nil
		}
	}
	return nil, nil
}

func (c *githubClient) IsTeamMember(ctx context.Context, org, slug, login string) (bool, error) {
	// GitHub answers 404 both for a non-member and for a team the token can't
	// see, so a membership 404 only means "not a member" once the team is known
	// to be readable.
	if _, _, err := c.gh.Teams.GetTeamBySlug(ctx, org, slug); err != nil {
		return false, wrap(fmt.Sprintf("read team %s/%s", org, slug), err)
	}
	m, _, err := c.gh.Teams.GetTeamMembershipBySlug(ctx, org, slug, login)
	if err != nil {
		if status, _ := responseOf(err); status == http.StatusNotFound {
			return false, nil
		}
		return false, wrap(fmt.Sprintf("read membership of %s in %s/%s", login, org, slug), err)
	}
	return m.GetState() == "active", nil // a pending invite isn't membership yet
}

func (c *githubClient) IsRequiredCheck(ctx context.Context, branch, check string) (bool, error) {
	checks, _, err := c.gh.Repositories.GetRequiredStatusChecks(ctx, c.owner, c.repo, branch)
	if err != nil {
		if errors.Is(err, github.ErrBranchNotProtected) {
			return false, nil
		}
		// A protected branch that requires no status checks.
		if status, msg := responseOf(err); status == http.StatusNotFound && msg == "Required status checks not enabled" {
			return false, nil
		}
		return false, wrap(fmt.Sprintf("read required checks of %s", branch), err)
	}
	if checks.Contexts != nil && slices.Contains(*checks.Contexts, check) {
		return true, nil
	}
	if checks.Checks != nil {
		return slices.ContainsFunc(*checks.Checks, func(r *github.RequiredStatusCheck) bool { return r.Context == check }), nil
	}
	return false, nil
}

func (c *githubClient) ActionsEventPolicies(ctx context.Context) (ActionsPolicies, error) {
	r, _, err := c.gh.Repositories.Get(ctx, c.owner, c.repo)
	if err != nil {
		return ActionsPolicies{}, wrap("read repository", err)
	}
	out := ActionsPolicies{Private: r.GetPrivate() || r.GetVisibility() == "internal"}
	op := "list Actions policies"
	req, err := c.gh.NewRequest(ctx, http.MethodGet,
		fmt.Sprintf("repos/%s/%s/actions/policies?per_page=%d", c.owner, c.repo, perPage), nil)
	if err != nil {
		return out, fmt.Errorf("gh: %s: %w", op, err)
	}
	// The list omits conditions and rules, so each policy is read on its own.
	var list struct {
		Policies []struct {
			Links struct {
				Self struct {
					Href string `json:"href"`
				} `json:"self"`
			} `json:"_links"`
		} `json:"policies"`
	}
	if _, err := c.gh.Do(req, &list); err != nil {
		return out, wrap(op, err)
	}
	for _, item := range list.Policies {
		href := item.Links.Self.Href
		if href == "" {
			return out, fmt.Errorf("gh: %s: a policy has no self link", op)
		}
		req, err := c.gh.NewRequest(ctx, http.MethodGet, href, nil)
		if err != nil {
			return out, fmt.Errorf("gh: read Actions policy: %w", err)
		}
		var p struct {
			Name        string `json:"name"`
			Enforcement string `json:"enforcement"`
			Conditions  struct {
				WorkflowPath struct {
					Include []string `json:"include"`
					Exclude []string `json:"exclude"`
				} `json:"workflow_path"`
			} `json:"conditions"`
			Rules []struct {
				Type       string `json:"type"`
				Parameters struct {
					AllowedEvents []string `json:"allowed_events"`
				} `json:"parameters"`
			} `json:"rules"`
		}
		if _, err := c.gh.Do(req, &p); err != nil {
			return out, wrap("read Actions policy "+href, err)
		}
		pol := ActionsPolicy{
			Name:    p.Name,
			Active:  p.Enforcement == "active",
			Include: p.Conditions.WorkflowPath.Include,
			Exclude: p.Conditions.WorkflowPath.Exclude,
		}
		for _, rule := range p.Rules {
			if rule.Type == "restrict_action_events" {
				pol.HasEventRule = true
				pol.AllowedEvents = append(pol.AllowedEvents, rule.Parameters.AllowedEvents...)
			}
		}
		out.Policies = append(out.Policies, pol)
	}
	return out, nil
}

const enableAutoMergeMutation = `mutation($id: ID!, $head: GitObjectID!) {
  enablePullRequestAutoMerge(input: {pullRequestId: $id, expectedHeadOid: $head}) { clientMutationId }
}`

func (c *githubClient) EnableAutoMerge(ctx context.Context, prNumber int, expectedHeadSHA string) error {
	op := fmt.Sprintf("enable auto-merge on PR #%d", prNumber)
	p, _, err := c.gh.PullRequests.Get(ctx, c.owner, c.repo, prNumber)
	if err != nil {
		return wrap(op, err)
	}
	req, err := c.gh.NewRequest(ctx, http.MethodPost, "graphql", map[string]any{
		"query":     enableAutoMergeMutation,
		"variables": map[string]any{"id": p.GetNodeID(), "head": expectedHeadSHA},
	})
	if err != nil {
		return fmt.Errorf("gh: %s: %w", op, err)
	}
	var result struct {
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if _, err := c.gh.Do(req, &result); err != nil {
		return wrap(op, err)
	}
	// GraphQL reports failure with HTTP 200.
	if len(result.Errors) > 0 {
		return fmt.Errorf("gh: %s: %s", op, result.Errors[0].Message)
	}
	return nil
}
