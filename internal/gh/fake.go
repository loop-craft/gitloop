package gh

import (
	"context"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/loop-craft/gitloop/internal/plan"
)

// Fake is an in-memory Client for tests, safe for concurrent use. It mirrors the
// GitHub behaviour callers depend on: issues and PRs share one number sequence,
// refs are atomic, the 3000-file cap applies, and an unknown team is an error.
//
// Use NewFake, then seed it with the Set and Add methods.
type Fake struct {
	// OnMerge, if set, runs at the end of MergePR, outside the Fake's lock, so
	// it may call back into the Fake. Set it before any concurrent use.
	OnMerge func(PR)

	mu        sync.Mutex
	next      int
	actor     string
	issues    map[int]*Issue
	prs       map[int]*PR
	comments  map[int][]string
	refs      map[string]string
	labels    map[string]bool
	files     map[refPath][]byte
	symlinks  map[refPath]bool
	commits   map[refPath]string
	commitPRs map[string]int
	teams     map[string]map[string]bool
	required  map[string]map[string]bool
	policies  ActionsPolicies
	prFiles   map[int][]plan.ChangedFile
	autoMerge map[int]bool
	failures  map[string]*failure
}

type refPath struct{ ref, path string }

type failure struct {
	after int
	err   error
}

var _ Client = (*Fake)(nil)

// NewFake returns an empty Fake. New issues and PRs start at #1 and are authored
// by "fake-user" until SetActor or SetNextNumber change that.
func NewFake() *Fake {
	return &Fake{
		next:      1,
		actor:     "fake-user",
		issues:    map[int]*Issue{},
		prs:       map[int]*PR{},
		comments:  map[int][]string{},
		refs:      map[string]string{},
		labels:    map[string]bool{},
		files:     map[refPath][]byte{},
		symlinks:  map[refPath]bool{},
		commits:   map[refPath]string{},
		commitPRs: map[string]int{},
		teams:     map[string]map[string]bool{},
		required:  map[string]map[string]bool{},
		prFiles:   map[int][]plan.ChangedFile{},
		autoMerge: map[int]bool{},
		failures:  map[string]*failure{},
	}
}

// FailOn makes the named Client method fail with err (a generic error if nil)
// once it has succeeded after times, and keep failing until ClearFailure. A
// failing call changes nothing. It panics if no Client method has that name.
func (f *Fake) FailOn(method string, after int, err error) {
	if _, ok := reflect.TypeFor[Client]().MethodByName(method); !ok {
		panic("gh.Fake.FailOn: Client has no method " + method)
	}
	if err == nil {
		err = fmt.Errorf("gh.Fake: injected failure in %s", method)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failures[method] = &failure{after: after, err: err}
}

// ClearFailure undoes FailOn for the named method.
func (f *Fake) ClearFailure(method string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.failures, method)
}

// enter takes the lock and reports any cancellation or injected failure. The
// caller must defer f.mu.Unlock() whatever it returns.
func (f *Fake) enter(ctx context.Context, method string) error {
	f.mu.Lock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if fl := f.failures[method]; fl != nil {
		if fl.after <= 0 {
			return fl.err
		}
		fl.after--
	}
	return nil
}

// SetActor sets the login recorded as author of issues and PRs created from now on.
func (f *Fake) SetActor(login string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.actor = login
}

// SetNextNumber sets the number of the next issue or PR. It panics if that
// number could already be in use.
func (f *Fake) SetNextNumber(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if n < f.next {
		panic(fmt.Sprintf("gh.Fake.SetNextNumber: %d is below the next free number %d", n, f.next))
	}
	f.next = n
}

// SetBranch creates or moves a branch, updating the HeadSHA of its open PRs.
func (f *Fake) SetBranch(name, sha string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refs["refs/heads/"+name] = sha
	for _, pr := range f.prs {
		if pr.Head == name && pr.State == "open" {
			pr.HeadSHA = sha
		}
	}
}

// SetFile seeds what GetFile returns for path at exactly this ref string.
func (f *Fake) SetFile(ref, path string, content []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[refPath{ref, path}] = slices.Clone(content)
}

// SetSymlink makes path a symlink at exactly this ref string, so GetFile returns
// ErrSymlink for it and for anything under it.
func (f *Fake) SetSymlink(ref, path string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.symlinks[refPath{ref, path}] = true
}

// SetLastCommit seeds what LastCommitForPath returns for path at exactly this ref string.
func (f *Fake) SetLastCommit(ref, path, sha string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commits[refPath{ref, path}] = sha
}

// SetCommitPR records that sha belongs to PR n. MergedPRForCommit returns the PR
// only once it is merged.
func (f *Fake) SetCommitPR(sha string, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commitPRs[sha] = n
}

// AddTeamMember adds login to a team, creating the team if needed.
func (f *Fake) AddTeamMember(org, slug, login string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := org + "/" + slug
	if f.teams[key] == nil {
		f.teams[key] = map[string]bool{}
	}
	f.teams[key][strings.ToLower(login)] = true
}

// SetRequiredCheck marks check as required on branch.
func (f *Fake) SetRequiredCheck(branch, check string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.required[branch] == nil {
		f.required[branch] = map[string]bool{}
	}
	f.required[branch][check] = true
}

// SetActionsPolicies seeds what ActionsEventPolicies returns.
func (f *Fake) SetActionsPolicies(p ActionsPolicies) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.policies = ActionsPolicies{Private: p.Private, Policies: slices.Clone(p.Policies)}
}

// SetPRFiles seeds what ListPRFiles returns for PR n.
func (f *Fake) SetPRFiles(n int, files []plan.ChangedFile) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prFiles[n] = slices.Clone(files)
}

// SetStateReason overrides the close reason of issue n, which must exist, for a
// reason CloseIssue doesn't accept but GitHub can report.
func (f *Fake) SetStateReason(n int, reason string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	iss, ok := f.issues[n]
	if !ok {
		panic(fmt.Sprintf("gh.Fake.SetStateReason: no issue #%d", n))
	}
	iss.StateReason = reason
}

// SetPRAuthor overrides the recorded author of PR n, which must exist.
func (f *Fake) SetPRAuthor(n int, login string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	pr, ok := f.prs[n]
	if !ok {
		panic(fmt.Sprintf("gh.Fake.SetPRAuthor: no PR #%d", n))
	}
	pr.Author = login
}

var closesRE = regexp.MustCompile(`(?i)\bcloses\s+#(\d+)\b`)

// MergePR marks PR n merged, closes open issues its body references with
// "Closes #N" as completed, then calls OnMerge.
func (f *Fake) MergePR(n int) error {
	merged, err := f.merge(n)
	if err != nil {
		return err
	}
	if f.OnMerge != nil {
		f.OnMerge(merged)
	}
	return nil
}

func (f *Fake) merge(n int) (PR, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	pr, ok := f.prs[n]
	if !ok {
		return PR{}, fmt.Errorf("gh.Fake: merge PR #%d: %w", n, ErrNotFound)
	}
	if pr.State != "open" {
		return PR{}, fmt.Errorf("gh.Fake: merge PR #%d: PR is %s", n, pr.State)
	}
	pr.State, pr.Merged = "closed", true
	for _, m := range closesRE.FindAllStringSubmatch(pr.Body, -1) {
		num, err := strconv.Atoi(m[1])
		if err != nil {
			continue
		}
		if iss, ok := f.issues[num]; ok && iss.State == "open" {
			iss.State, iss.StateReason = "closed", "completed"
		}
	}
	return *pr, nil
}

// Comments returns the comments posted on issue or PR n, oldest first.
func (f *Fake) Comments(n int) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.comments[n])
}

// AutoMergeEnabled reports whether EnableAutoMerge succeeded for PR n.
func (f *Fake) AutoMergeEnabled(n int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.autoMerge[n]
}

// HasRef reports whether the full ref name exists.
func (f *Fake) HasRef(ref string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.refs[ref]
	return ok
}

// RepoLabels returns the labels EnsureLabels created, sorted.
func (f *Fake) RepoLabels() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.labels))
	for l := range f.labels {
		out = append(out, l)
	}
	slices.Sort(out)
	return out
}

func cloneIssue(i *Issue) Issue {
	out := *i
	out.Labels = slices.Clone(i.Labels)
	out.Assignees = slices.Clone(i.Assignees)
	return out
}

func (f *Fake) issue(op string, n int) (*Issue, error) {
	if iss, ok := f.issues[n]; ok {
		return iss, nil
	}
	return nil, fmt.Errorf("gh.Fake: %s #%d: %w", op, n, ErrNotFound)
}

func (f *Fake) CreateIssue(ctx context.Context, in NewIssue) (Issue, error) {
	defer f.mu.Unlock()
	if err := f.enter(ctx, "CreateIssue"); err != nil {
		return Issue{}, err
	}
	iss := &Issue{
		Number:    f.next,
		Title:     in.Title,
		Body:      in.Body,
		State:     "open",
		Labels:    slices.Clone(in.Labels),
		Assignees: slices.Clone(in.Assignees),
		Author:    f.actor,
	}
	f.issues[iss.Number] = iss
	f.next++
	return cloneIssue(iss), nil
}

func (f *Fake) GetIssue(ctx context.Context, n int) (Issue, error) {
	defer f.mu.Unlock()
	if err := f.enter(ctx, "GetIssue"); err != nil {
		return Issue{}, err
	}
	iss, err := f.issue("get issue", n)
	if err != nil {
		return Issue{}, err
	}
	return cloneIssue(iss), nil
}

func (f *Fake) ListIssues(ctx context.Context, labels []string, state string) ([]Issue, error) {
	defer f.mu.Unlock()
	if err := f.enter(ctx, "ListIssues"); err != nil {
		return nil, err
	}
	if state != "open" && state != "closed" && state != "all" {
		return nil, fmt.Errorf("gh.Fake: list issues: invalid state %q", state)
	}
	var out []Issue
	for _, n := range f.sortedIssueNumbers() {
		iss := f.issues[n]
		if state != "all" && iss.State != state {
			continue
		}
		if !hasAll(iss.Labels, labels) {
			continue
		}
		out = append(out, cloneIssue(iss))
	}
	return out, nil
}

func (f *Fake) sortedIssueNumbers() []int {
	ns := make([]int, 0, len(f.issues))
	for n := range f.issues {
		ns = append(ns, n)
	}
	slices.Sort(ns)
	return ns
}

func hasAll(have, want []string) bool {
	for _, w := range want {
		if !slices.Contains(have, w) {
			return false
		}
	}
	return true
}

func (f *Fake) EditLabels(ctx context.Context, n int, add, remove []string) error {
	defer f.mu.Unlock()
	if err := f.enter(ctx, "EditLabels"); err != nil {
		return err
	}
	iss, err := f.issue("edit labels of", n)
	if err != nil {
		return err
	}
	for _, l := range add {
		if !slices.Contains(iss.Labels, l) {
			iss.Labels = append(iss.Labels, l)
		}
	}
	iss.Labels = slices.DeleteFunc(iss.Labels, func(l string) bool { return slices.Contains(remove, l) })
	return nil
}

func (f *Fake) SetAssignees(ctx context.Context, n int, logins []string) error {
	defer f.mu.Unlock()
	if err := f.enter(ctx, "SetAssignees"); err != nil {
		return err
	}
	iss, err := f.issue("assign", n)
	if err != nil {
		return err
	}
	iss.Assignees = slices.Clone(logins)
	return nil
}

func (f *Fake) Comment(ctx context.Context, n int, body string) error {
	defer f.mu.Unlock()
	if err := f.enter(ctx, "Comment"); err != nil {
		return err
	}
	_, isIssue := f.issues[n]
	_, isPR := f.prs[n]
	if !isIssue && !isPR {
		return fmt.Errorf("gh.Fake: comment on #%d: %w", n, ErrNotFound)
	}
	f.comments[n] = append(f.comments[n], body)
	return nil
}

func (f *Fake) ListComments(ctx context.Context, n int) ([]string, error) {
	defer f.mu.Unlock()
	if err := f.enter(ctx, "ListComments"); err != nil {
		return nil, err
	}
	_, isIssue := f.issues[n]
	_, isPR := f.prs[n]
	if !isIssue && !isPR {
		return nil, fmt.Errorf("gh.Fake: list comments on #%d: %w", n, ErrNotFound)
	}
	return slices.Clone(f.comments[n]), nil
}

func (f *Fake) CloseIssue(ctx context.Context, n int, reason string) error {
	defer f.mu.Unlock()
	if err := f.enter(ctx, "CloseIssue"); err != nil {
		return err
	}
	if reason != "completed" && reason != "not_planned" {
		return fmt.Errorf("gh.Fake: close #%d: invalid reason %q", n, reason)
	}
	iss, err := f.issue("close", n)
	if err != nil {
		return err
	}
	iss.State, iss.StateReason = "closed", reason
	return nil
}

func (f *Fake) EnsureLabels(ctx context.Context, names []string) error {
	defer f.mu.Unlock()
	if err := f.enter(ctx, "EnsureLabels"); err != nil {
		return err
	}
	for _, name := range names {
		f.labels[name] = true
	}
	return nil
}

func (f *Fake) ListLabels(ctx context.Context) ([]string, error) {
	defer f.mu.Unlock()
	if err := f.enter(ctx, "ListLabels"); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(f.labels))
	for l := range f.labels {
		out = append(out, l)
	}
	slices.Sort(out)
	return out, nil
}

func (f *Fake) BranchSHA(ctx context.Context, branch string) (string, error) {
	defer f.mu.Unlock()
	if err := f.enter(ctx, "BranchSHA"); err != nil {
		return "", err
	}
	sha, ok := f.refs["refs/heads/"+branch]
	if !ok {
		return "", fmt.Errorf("gh.Fake: read branch %s: %w", branch, ErrNotFound)
	}
	return sha, nil
}

func (f *Fake) CreateRef(ctx context.Context, ref, sha string) error {
	defer f.mu.Unlock()
	if err := f.enter(ctx, "CreateRef"); err != nil {
		return err
	}
	if err := requireFullRef(ref); err != nil {
		return err
	}
	if _, ok := f.refs[ref]; ok {
		return fmt.Errorf("gh.Fake: create ref %s: %w", ref, ErrRefExists)
	}
	f.refs[ref] = sha
	return nil
}

func (f *Fake) DeleteRef(ctx context.Context, ref string) error {
	defer f.mu.Unlock()
	if err := f.enter(ctx, "DeleteRef"); err != nil {
		return err
	}
	if err := requireFullRef(ref); err != nil {
		return err
	}
	if _, ok := f.refs[ref]; !ok {
		return fmt.Errorf("gh.Fake: delete ref %s: %w", ref, ErrNotFound)
	}
	delete(f.refs, ref)
	return nil
}

func (f *Fake) CreatePR(ctx context.Context, in NewPR) (PR, error) {
	defer f.mu.Unlock()
	if err := f.enter(ctx, "CreatePR"); err != nil {
		return PR{}, err
	}
	for _, pr := range f.prs {
		if pr.Head == in.Head && pr.Base == in.Base && pr.State == "open" {
			return PR{}, fmt.Errorf("gh.Fake: create PR: PR #%d already exists for %s", pr.Number, in.Head)
		}
	}
	pr := &PR{
		Number:  f.next,
		Title:   in.Title,
		Body:    in.Body,
		Author:  f.actor,
		State:   "open",
		Head:    in.Head,
		Base:    in.Base,
		HeadSHA: f.refs["refs/heads/"+in.Head],
	}
	f.prs[pr.Number] = pr
	f.next++
	return *pr, nil
}

func (f *Fake) FindPRByHead(ctx context.Context, branch string) (*PR, error) {
	defer f.mu.Unlock()
	if err := f.enter(ctx, "FindPRByHead"); err != nil {
		return nil, err
	}
	var found *PR
	for _, pr := range f.prs {
		if pr.Head == branch && pr.State == "open" && (found == nil || pr.Number < found.Number) {
			found = pr
		}
	}
	if found == nil {
		return nil, nil
	}
	out := *found
	return &out, nil
}

func (f *Fake) GetPR(ctx context.Context, n int) (PR, error) {
	defer f.mu.Unlock()
	if err := f.enter(ctx, "GetPR"); err != nil {
		return PR{}, err
	}
	pr, ok := f.prs[n]
	if !ok {
		return PR{}, fmt.Errorf("gh.Fake: get PR #%d: %w", n, ErrNotFound)
	}
	return *pr, nil
}

func (f *Fake) ListPRFiles(ctx context.Context, n int) ([]plan.ChangedFile, error) {
	defer f.mu.Unlock()
	if err := f.enter(ctx, "ListPRFiles"); err != nil {
		return nil, err
	}
	if _, ok := f.prs[n]; !ok {
		return nil, fmt.Errorf("gh.Fake: list files of PR #%d: %w", n, ErrNotFound)
	}
	if len(f.prFiles[n]) >= maxPRFiles {
		return nil, fmt.Errorf("gh.Fake: list files of PR #%d: %w", n, ErrTooManyFiles)
	}
	return slices.Clone(f.prFiles[n]), nil
}

func (f *Fake) GetFile(ctx context.Context, path, ref string) ([]byte, error) {
	defer f.mu.Unlock()
	if err := f.enter(ctx, "GetFile"); err != nil {
		return nil, err
	}
	parts := strings.Split(path, "/")
	for i := range parts {
		if prefix := strings.Join(parts[:i+1], "/"); f.symlinks[refPath{ref, prefix}] {
			return nil, fmt.Errorf("gh.Fake: read %s at %s: %w: %s", path, ref, ErrSymlink, prefix)
		}
	}
	content, ok := f.files[refPath{ref, path}]
	if !ok {
		return nil, fmt.Errorf("gh.Fake: read %s at %s: %w", path, ref, ErrNotFound)
	}
	return slices.Clone(content), nil
}

func (f *Fake) LastCommitForPath(ctx context.Context, path, ref string) (string, error) {
	defer f.mu.Unlock()
	if err := f.enter(ctx, "LastCommitForPath"); err != nil {
		return "", err
	}
	sha, ok := f.commits[refPath{ref, path}]
	if !ok {
		return "", fmt.Errorf("gh.Fake: last commit for %s at %s: %w", path, ref, ErrNotFound)
	}
	return sha, nil
}

func (f *Fake) MergedPRForCommit(ctx context.Context, sha string) (*PR, error) {
	defer f.mu.Unlock()
	if err := f.enter(ctx, "MergedPRForCommit"); err != nil {
		return nil, err
	}
	n, ok := f.commitPRs[sha]
	if !ok {
		return nil, nil
	}
	pr, ok := f.prs[n]
	if !ok || !pr.Merged {
		return nil, nil
	}
	out := *pr
	return &out, nil
}

func (f *Fake) IsTeamMember(ctx context.Context, org, slug, login string) (bool, error) {
	defer f.mu.Unlock()
	if err := f.enter(ctx, "IsTeamMember"); err != nil {
		return false, err
	}
	team, ok := f.teams[org+"/"+slug]
	if !ok {
		return false, fmt.Errorf("gh.Fake: read team %s/%s: %w", org, slug, ErrNotFound)
	}
	return team[strings.ToLower(login)], nil
}

func (f *Fake) IsRequiredCheck(ctx context.Context, branch, check string) (bool, error) {
	defer f.mu.Unlock()
	if err := f.enter(ctx, "IsRequiredCheck"); err != nil {
		return false, err
	}
	return f.required[branch][check], nil
}

func (f *Fake) ActionsEventPolicies(ctx context.Context) (ActionsPolicies, error) {
	defer f.mu.Unlock()
	if err := f.enter(ctx, "ActionsEventPolicies"); err != nil {
		return ActionsPolicies{}, err
	}
	return ActionsPolicies{Private: f.policies.Private, Policies: slices.Clone(f.policies.Policies)}, nil
}

func (f *Fake) EnableAutoMerge(ctx context.Context, prNumber int, expectedHeadSHA string) error {
	defer f.mu.Unlock()
	if err := f.enter(ctx, "EnableAutoMerge"); err != nil {
		return err
	}
	pr, ok := f.prs[prNumber]
	if !ok {
		return fmt.Errorf("gh.Fake: enable auto-merge on PR #%d: %w", prNumber, ErrNotFound)
	}
	if pr.HeadSHA != expectedHeadSHA {
		return fmt.Errorf("gh.Fake: enable auto-merge on PR #%d: head is %s, not the expected %s", prNumber, pr.HeadSHA, expectedHeadSHA)
	}
	f.autoMerge[prNumber] = true
	return nil
}
