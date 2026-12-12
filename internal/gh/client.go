// Package gh is the only route to GitHub. Everything else depends on Client, so
// tests can substitute Fake.
package gh

import (
	"context"
	"errors"

	"github.com/loop-craft/gitloop/internal/plan"
)

var (
	// ErrRefExists means CreateRef lost to an existing ref of that name.
	ErrRefExists = errors.New("gh: ref already exists")
	// ErrNotFound means GitHub has no such object, or the token can't see it.
	ErrNotFound = errors.New("gh: not found")
	// ErrTooManyFiles means a PR reached GitHub's file-list cap, so the list
	// may be truncated and can't be trusted.
	ErrTooManyFiles = errors.New("gh: PR file list reached GitHub's cap and may be truncated")
	// ErrSymlink means a component of a path is a symlink. GitHub's Contents API
	// follows those and reports a file, so what such a path holds can change
	// without the path's own history changing.
	ErrSymlink = errors.New("gh: path is or passes through a symlink")
)

// maxPRFiles is the most files GitHub lists for one PR. Reaching it is treated
// as truncation.
const maxPRFiles = 3000

// Issue is a GitHub issue. Pull requests never appear as an Issue.
type Issue struct {
	Number int
	Title  string
	Body   string
	State  string // open or closed
	// StateReason is GitHub's close reason: completed, not_planned, or empty.
	// Other values GitHub adds are passed through.
	StateReason string
	Labels      []string
	Assignees   []string
	Author      string // the login GitHub recorded as the creator
}

// NewIssue is the input to CreateIssue.
type NewIssue struct {
	Title     string
	Body      string
	Labels    []string
	Assignees []string
}

// PR is a GitHub pull request.
type PR struct {
	Number  int
	Title   string
	Body    string
	Author  string // the login GitHub recorded as the creator
	State   string // open or closed
	Merged  bool
	Head    string
	Base    string
	HeadSHA string
}

// NewPR is the input to CreatePR.
type NewPR struct {
	Title string
	Body  string
	Head  string
	Base  string
}

// Client is every GitHub operation gitloop performs. Missing objects return an
// error matching ErrNotFound unless the method documents otherwise. Refs are
// always full names, such as refs/gitloop/claims/task-1.
type Client interface {
	CreateIssue(ctx context.Context, in NewIssue) (Issue, error)
	// GetIssue returns ErrNotFound if n is a pull request.
	GetIssue(ctx context.Context, n int) (Issue, error)
	// ListIssues returns issues carrying all labels, oldest first. state is
	// open, closed or all. Pull requests are excluded.
	ListIssues(ctx context.Context, labels []string, state string) ([]Issue, error)
	// EditLabels adds, then removes. Removing an absent label is not an error.
	EditLabels(ctx context.Context, n int, add, remove []string) error
	// SetAssignees replaces the assignees. Empty clears them. It errors if
	// GitHub didn't assign a requested login.
	SetAssignees(ctx context.Context, n int, logins []string) error
	// Comment works on issues and pull requests.
	Comment(ctx context.Context, n int, body string) error
	// ListComments returns the bodies of the comments on issue or PR n,
	// oldest first.
	ListComments(ctx context.Context, n int) ([]string, error)
	// CloseIssue closes with reason completed or not_planned.
	CloseIssue(ctx context.Context, n int, reason string) error
	// EnsureLabels creates the labels that don't exist yet.
	EnsureLabels(ctx context.Context, names []string) error
	// ListLabels returns the name of every label in the repo.
	ListLabels(ctx context.Context) ([]string, error)

	BranchSHA(ctx context.Context, branch string) (string, error)
	// CreateRef returns ErrRefExists only when the ref already exists; any
	// other rejection is a different error.
	CreateRef(ctx context.Context, ref, sha string) error
	DeleteRef(ctx context.Context, ref string) error

	CreatePR(ctx context.Context, in NewPR) (PR, error)
	// FindPRByHead returns the open PR from branch in this repo, or nil, nil.
	FindPRByHead(ctx context.Context, branch string) (*PR, error)
	GetPR(ctx context.Context, n int) (PR, error)
	// ListPRFiles returns ErrTooManyFiles at GitHub's 3000-file cap.
	ListPRFiles(ctx context.Context, n int) ([]plan.ChangedFile, error)

	// GetFile errors for anything but a regular file, with ErrSymlink if any
	// component of path is a symlink at ref.
	GetFile(ctx context.Context, path, ref string) ([]byte, error)
	LastCommitForPath(ctx context.Context, path, ref string) (string, error)
	// MergedPRForCommit returns a merged PR containing sha, or nil, nil. It
	// doesn't consider which branch the PR merged into; callers must check Base.
	MergedPRForCommit(ctx context.Context, sha string) (*PR, error)

	// IsTeamMember errors if the team can't be read, and returns false only
	// for a readable team that login isn't an active member of.
	IsTeamMember(ctx context.Context, org, slug, login string) (bool, error)
	// IsRequiredCheck returns false, nil for an unprotected branch and errors
	// if protection can't be read.
	IsRequiredCheck(ctx context.Context, branch, check string) (bool, error)
	// EnableAutoMerge turns on auto-merge for PR prNumber, and refuses if its
	// head is no longer expectedHeadSHA. It doesn't pin the later merge.
	EnableAutoMerge(ctx context.Context, prNumber int, expectedHeadSHA string) error
	// ActionsEventPolicies reports the repo's visibility and the Actions
	// policies listed for it. Org and enterprise policies may be missing.
	ActionsEventPolicies(ctx context.Context) (ActionsPolicies, error)
}

// ActionsPolicies is what doctor needs to tell whether GitHub will start
// gitloop's pull_request_target workflow. GitHub blocks that event on public
// repos unless an Actions policy allows it.
type ActionsPolicies struct {
	Private  bool
	Policies []ActionsPolicy
}

// ActionsPolicy is one Actions policy. Include and Exclude are its
// workflow_path globs; an empty Include matches every workflow.
type ActionsPolicy struct {
	Name    string
	Active  bool
	Include []string
	Exclude []string
	// HasEventRule is true when the policy restricts events, and
	// AllowedEvents then lists what it allows.
	HasEventRule  bool
	AllowedEvents []string
}
