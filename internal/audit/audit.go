// Package audit implements the gitloop/audit status check, the system's real
// enforcement: agents hold the developer's credentials, so this is what stops
// bad work. It fails closed. Authority comes from the plan and repo config on
// the PR's base branch and from GitHub-recorded data, never from files on the
// PR's head. The one exception is a plan PR's own plan file, read at the head
// SHA because it isn't on base yet.
package audit

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/loop-craft/gitloop/internal/authority"
	"github.com/loop-craft/gitloop/internal/config"
	"github.com/loop-craft/gitloop/internal/gh"
	"github.com/loop-craft/gitloop/internal/plan"
	"github.com/loop-craft/gitloop/internal/state"
)

// Check names. Plan and task PRs always report all three.
const (
	Lineage   = "Lineage"
	Authority = "Authority"
	Boundary  = "Boundary"
)

// Report kinds. KindMalformed is a gitloop/ branch matching neither pattern.
const (
	KindSkipped   = "skipped"
	KindPlan      = "plan"
	KindTask      = "task"
	KindMalformed = "malformed"
)

const (
	branchPrefix   = "gitloop/"
	repoConfigPath = ".gitloop/config.yml"
	metaKindTask   = "task"
	maxListedPaths = 20
)

var (
	planBranchRE = regexp.MustCompile(`^gitloop/d(\d+)/plan$`)
	taskBranchRE = regexp.MustCompile(`^gitloop/d(\d+)/t(\d+)(-[a-z0-9-]+)?$`)
)

// Check is the outcome of one audit check. Detail can include PR-controlled text
// and is not trusted input; use Report.String to print it.
type Check struct {
	Name   string
	Passed bool
	Detail string
}

// Report is the outcome of auditing one PR. Base and HeadSHA are the PR's base
// branch and head commit as GitHub reported them when the audit began.
type Report struct {
	Kind    string
	Checks  []Check
	Base    string
	HeadSHA string
}

// Passed reports whether the PR may merge. A skipped PR passes; anything else
// needs at least one check, all passed.
func (r Report) Passed() bool {
	if r.Kind == KindSkipped {
		return true
	}
	if len(r.Checks) == 0 {
		return false
	}
	return !slices.ContainsFunc(r.Checks, func(c Check) bool { return !c.Passed })
}

// String renders the report for an Actions log, one line per check. Details are
// flattened so that text they quote can't start a line of its own, which the
// runner could read as a workflow command.
func (r Report) String() string {
	if r.Kind == KindSkipped {
		return "gitloop/audit: skipped, not a gitloop/ branch\n"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "gitloop/audit: %s PR\n", r.Kind)
	for _, c := range r.Checks {
		status := "FAIL"
		if c.Passed {
			status = "PASS"
		}
		fmt.Fprintf(&b, "%s %s: %s\n", status, c.Name, oneLine(c.Detail))
	}
	return b.String()
}

func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

// Run audits PR prNumber. It returns an error if GitHub can't be read or the
// file list may be truncated; the audit then has no verdict and must fail.
func Run(ctx context.Context, c gh.Client, prNumber int) (Report, error) {
	pr, err := c.GetPR(ctx, prNumber)
	if err != nil {
		return Report{}, fmt.Errorf("read PR #%d: %w", prNumber, err)
	}
	r, err := audit(ctx, c, prNumber, pr)
	if err != nil {
		return Report{}, err
	}
	r.Base, r.HeadSHA = pr.Base, pr.HeadSHA
	return r, nil
}

func audit(ctx context.Context, c gh.Client, prNumber int, pr gh.PR) (Report, error) {
	if pr.Head == "" {
		return Report{}, fmt.Errorf("PR #%d: GitHub returned no head branch", prNumber)
	}
	if !strings.HasPrefix(pr.Head, branchPrefix) {
		return Report{Kind: KindSkipped}, nil
	}
	if pr.Base == "" {
		// GetFile with an empty ref would read the default branch instead.
		return Report{}, fmt.Errorf("PR #%d: GitHub returned no base branch", prNumber)
	}
	if m := planBranchRE.FindStringSubmatch(pr.Head); m != nil {
		if d, ok := parseID(m[1]); ok {
			return auditPlanPR(ctx, c, pr, d)
		}
	} else if m := taskBranchRE.FindStringSubmatch(pr.Head); m != nil {
		d, ok1 := parseID(m[1])
		t, ok2 := parseID(m[2])
		if ok1 && ok2 {
			return auditTaskPR(ctx, c, pr, d, t)
		}
	}
	return Report{Kind: KindMalformed, Checks: []Check{{
		Name:   Lineage,
		Detail: fmt.Sprintf("branch %q is under gitloop/ but is neither a plan nor a task branch", pr.Head),
	}}}, nil
}

// parseID accepts a positive integer in canonical form, so that two spellings
// of a branch can't name one decision.
func parseID(s string) (int, bool) {
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 || strconv.Itoa(n) != s {
		return 0, false
	}
	return n, true
}

// baseInputs is what both PR kinds read first. repo is nil if the repo config
// on base is missing or invalid, and repoProblem says why.
type baseInputs struct {
	repo        *config.Repo
	repoProblem string
	files       []plan.ChangedFile
}

func loadBaseInputs(ctx context.Context, c gh.Client, pr gh.PR) (baseInputs, error) {
	var in baseInputs
	var err error
	if in.files, err = c.ListPRFiles(ctx, pr.Number); err != nil {
		return in, fmt.Errorf("list files of PR #%d: %w", pr.Number, err)
	}
	data, err := c.GetFile(ctx, repoConfigPath, pr.Base)
	switch {
	case errors.Is(err, gh.ErrNotFound):
		in.repoProblem = fmt.Sprintf("no repo config at %s on %q", repoConfigPath, pr.Base)
		return in, nil
	case errors.Is(err, gh.ErrSymlink):
		in.repoProblem = fmt.Sprintf("repo config %s on %q is or passes through a symlink", repoConfigPath, pr.Base)
		return in, nil
	case err != nil:
		return in, fmt.Errorf("read repo config: %w", err)
	}
	repo, err := config.ParseRepo(data)
	if err != nil {
		in.repoProblem = fmt.Sprintf("invalid repo config on %q: %v", pr.Base, err)
		return in, nil
	}
	in.repo = repo
	return in, nil
}

// repoProblems returns the Lineage problems with the repo config.
func (in baseInputs) repoProblems(pr gh.PR) []string {
	if in.repo == nil {
		return []string{in.repoProblem}
	}
	if in.repo.BaseBranch != pr.Base {
		return []string{fmt.Sprintf("PR targets %q but the repo config on that branch names base_branch %q", pr.Base, in.repo.BaseBranch)}
	}
	return nil
}

// readPlan returns the plan at ref. A missing, symlinked or unparsable plan is a
// problem for the report, not an error.
func readPlan(ctx context.Context, c gh.Client, decision int, ref string) (*plan.Plan, string, error) {
	path := plan.Path(decision)
	data, err := c.GetFile(ctx, path, ref)
	if errors.Is(err, gh.ErrNotFound) {
		return nil, fmt.Sprintf("no plan at %s on %q", path, ref), nil
	}
	if errors.Is(err, gh.ErrSymlink) {
		return nil, fmt.Sprintf("plan %s on %q is or passes through a symlink", path, ref), nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("read plan: %w", err)
	}
	p, err := plan.Parse(data)
	if err != nil {
		return nil, fmt.Sprintf("plan %s at %q does not parse: %v", path, ref, err), nil
	}
	return p, "", nil
}

// planProblems checks the plan's decision and validity. Validity needs the
// domains from the repo config, whose absence is reported on its own.
func planProblems(p *plan.Plan, decision int, repo *config.Repo) []string {
	var problems []string
	if p.DecisionID != decision {
		problems = append(problems, fmt.Sprintf("plan decision_id is %d but the branch names decision %d", p.DecisionID, decision))
	}
	if repo != nil {
		if err := p.Validate(repo.DomainNames()); err != nil {
			problems = append(problems, fmt.Sprintf("plan is invalid: %v", err))
		}
	}
	return problems
}

// getIssue returns nil if the issue doesn't exist, which includes n being a PR.
func getIssue(ctx context.Context, c gh.Client, n int) (*gh.Issue, error) {
	iss, err := c.GetIssue(ctx, n)
	if errors.Is(err, gh.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read issue #%d: %w", n, err)
	}
	return &iss, nil
}

func newCheck(name, passDetail string, problems []string) Check {
	if len(problems) > 0 {
		return Check{Name: name, Detail: strings.Join(problems, "; ")}
	}
	return Check{Name: name, Passed: true, Detail: passDetail}
}

// listPaths formats violating paths, quoted because they are PR-controlled, and
// capped so a large PR can't flood the log.
func listPaths(heading string, paths []string) string {
	shown := paths[:min(len(paths), maxListedPaths)]
	quoted := make([]string, len(shown))
	for i, p := range shown {
		quoted[i] = strconv.Quote(p)
	}
	out := fmt.Sprintf("%d %s: %s", len(paths), heading, strings.Join(quoted, ", "))
	if more := len(paths) - len(shown); more > 0 {
		out += fmt.Sprintf(", and %d more", more)
	}
	return out
}

func auditTaskPR(ctx context.Context, c gh.Client, pr gh.PR, decision, taskIssue int) (Report, error) {
	in, err := loadBaseInputs(ctx, c, pr)
	if err != nil {
		return Report{}, err
	}
	lineage := in.repoProblems(pr)

	iss, err := getIssue(ctx, c, taskIssue)
	if err != nil {
		return Report{}, err
	}
	key, problems := taskIssueKey(iss, taskIssue, decision)
	lineage = append(lineage, problems...)

	p, problem, err := readPlan(ctx, c, decision, pr.Base)
	if err != nil {
		return Report{}, err
	}
	var task *plan.Task
	if p == nil {
		lineage = append(lineage, problem)
	} else {
		lineage = append(lineage, planProblems(p, decision, in.repo)...)
		if key != "" {
			if i := slices.IndexFunc(p.SpawnedTasks, func(t plan.Task) bool { return t.Key == key }); i >= 0 {
				task = &p.SpawnedTasks[i]
			} else {
				lineage = append(lineage, fmt.Sprintf("task key %q is not in the plan for decision %d", key, decision))
			}
		}
	}

	auth, err := taskAuthority(ctx, c, in, p, decision, pr.Base)
	if err != nil {
		return Report{}, err
	}
	return Report{Kind: KindTask, Checks: []Check{
		newCheck(Lineage, fmt.Sprintf("task %q is in the plan for decision %d on %q", key, decision, pr.Base), lineage),
		auth,
		taskBoundary(task, in.files),
	}}, nil
}

// taskIssueKey checks the task issue against the branch's decision and returns
// its plan key, or "" if the issue can't vouch for one.
func taskIssueKey(iss *gh.Issue, n, decision int) (string, []string) {
	if iss == nil {
		return "", []string{fmt.Sprintf("task issue #%d not found", n)}
	}
	var problems []string
	if !slices.Contains(iss.Labels, state.LabelTask) {
		problems = append(problems, fmt.Sprintf("issue #%d has no %s label", n, state.LabelTask))
	}
	meta, ok := state.ParseMeta(iss.Body)
	if !ok {
		return "", append(problems, fmt.Sprintf("issue #%d has no valid gitloop metadata", n))
	}
	if meta.Kind != metaKindTask {
		problems = append(problems, fmt.Sprintf("issue #%d metadata kind is %q, not %q", n, meta.Kind, metaKindTask))
	}
	if meta.Decision != decision {
		return "", append(problems, fmt.Sprintf("issue #%d belongs to decision %d but the branch names decision %d", n, meta.Decision, decision))
	}
	if meta.Key == "" {
		return "", append(problems, fmt.Sprintf("issue #%d metadata has no key", n))
	}
	return meta.Key, problems
}

// taskAuthority verifies the base-branch plan's provenance. A denial, or an
// object GitHub doesn't have, fails the check. What remains is an API failure,
// which leaves no verdict and is returned.
func taskAuthority(ctx context.Context, c gh.Client, in baseInputs, p *plan.Plan, decision int, base string) (Check, error) {
	fail := func(format string, args ...any) (Check, error) {
		return Check{Name: Authority, Detail: fmt.Sprintf(format, args...)}, nil
	}
	switch {
	case in.repo == nil:
		return fail("cannot verify: %s", in.repoProblem)
	case p == nil:
		return fail("cannot verify: the plan is unavailable on %q", base)
	case p.DecisionID != decision:
		// Provenance is looked up by the plan's own decision_id, which would
		// check some other file's history.
		return fail("cannot verify: plan decision_id is %d, not %d", p.DecisionID, decision)
	}
	author, err := authority.VerifyPlanProvenance(ctx, c, in.repo, p, base)
	if err == nil {
		return Check{Name: Authority, Passed: true, Detail: fmt.Sprintf("plan merged through a PR by domain member %q", author)}, nil
	}
	if !errors.Is(err, authority.ErrDenied) && !errors.Is(err, gh.ErrNotFound) {
		return Check{}, fmt.Errorf("verify plan provenance: %w", err)
	}
	return fail("%v", err)
}

// taskBoundary applies the plan task's allowed paths, never anything from the
// issue or the head. task is nil if Lineage couldn't identify one.
func taskBoundary(task *plan.Task, files []plan.ChangedFile) Check {
	if task == nil {
		return Check{Name: Boundary, Detail: "cannot verify: no allowed_paths, as the plan's entry for this task could not be identified"}
	}
	if len(files) == 0 {
		return Check{Name: Boundary, Detail: "PR has no changed files"}
	}
	if out := plan.CheckBoundary(task.AllowedPaths, files); len(out) > 0 {
		return Check{Name: Boundary, Detail: listPaths("paths outside allowed_paths", out)}
	}
	return Check{Name: Boundary, Passed: true, Detail: fmt.Sprintf("%d changed files within allowed_paths", len(files))}
}

func auditPlanPR(ctx context.Context, c gh.Client, pr gh.PR, decision int) (Report, error) {
	in, err := loadBaseInputs(ctx, c, pr)
	if err != nil {
		return Report{}, err
	}
	lineage := in.repoProblems(pr)

	iss, err := getIssue(ctx, c, decision)
	if err != nil {
		return Report{}, err
	}
	var domain, domainProblem string
	if iss == nil {
		lineage = append(lineage, fmt.Sprintf("decision issue #%d not found", decision))
	} else {
		lineage = append(lineage, decisionProblems(iss)...)
		if domain, domainProblem = decisionDomain(iss); domainProblem != "" {
			lineage = append(lineage, domainProblem)
		}
	}

	if pr.HeadSHA == "" {
		// GetFile with an empty ref would read the default branch instead.
		lineage = append(lineage, "PR has no head SHA to read its plan from")
	} else {
		p, problem, err := readPlan(ctx, c, decision, pr.HeadSHA)
		if err != nil {
			return Report{}, err
		}
		if p == nil {
			lineage = append(lineage, problem)
		} else {
			lineage = append(lineage, planProblems(p, decision, in.repo)...)
			if domain != "" && p.Domain != domain {
				lineage = append(lineage, fmt.Sprintf("plan domain %q does not match the decision's domain %q", p.Domain, domain))
			}
		}
	}

	authProblems, err := planAuthorityProblems(ctx, c, pr, in, iss, decision, domain, domainProblem)
	if err != nil {
		return Report{}, err
	}
	return Report{Kind: KindPlan, Checks: []Check{
		newCheck(Lineage, fmt.Sprintf("valid plan for open decision %d in domain %q", decision, domain), lineage),
		newCheck(Authority, fmt.Sprintf("PR author %q is a member of %q and an assignee of the decision", pr.Author, domain), authProblems),
		planBoundary(decision, in.files),
	}}, nil
}

func decisionProblems(iss *gh.Issue) []string {
	var problems []string
	if !slices.Contains(iss.Labels, state.LabelDecision) {
		problems = append(problems, fmt.Sprintf("issue #%d has no %s label", iss.Number, state.LabelDecision))
	}
	if slices.Contains(iss.Labels, state.StatusDismissed) {
		problems = append(problems, fmt.Sprintf("decision #%d was dismissed", iss.Number))
	}
	if iss.State != "open" {
		problems = append(problems, fmt.Sprintf("decision #%d is %s, not open", iss.Number, iss.State))
	}
	return problems
}

// decisionDomain returns the decision's one domain. No label, or several, leaves
// no domain to hold the plan or its author against.
func decisionDomain(iss *gh.Issue) (string, string) {
	var domains []string
	for _, l := range iss.Labels {
		if d, ok := strings.CutPrefix(l, state.DomainLabel("")); ok && d != "" {
			domains = append(domains, d)
		}
	}
	if len(domains) != 1 {
		return "", fmt.Sprintf("decision #%d must have exactly one domain label, has %d", iss.Number, len(domains))
	}
	return domains[0], ""
}

// planAuthorityProblems checks the PR author against the base branch's domain
// config and the decision's assignees. The domain is the decision's label, never
// the one the plan on the head claims.
func planAuthorityProblems(ctx context.Context, c gh.Client, pr gh.PR, in baseInputs, iss *gh.Issue, decision int, domain, domainProblem string) ([]string, error) {
	if pr.Author == "" {
		return []string{"PR has no recorded author"}, nil
	}
	if iss == nil {
		return []string{fmt.Sprintf("cannot verify: decision issue #%d not found", decision)}, nil
	}
	var problems []string
	if !slices.ContainsFunc(iss.Assignees, func(a string) bool { return strings.EqualFold(a, pr.Author) }) {
		problems = append(problems, fmt.Sprintf("PR author %q is not an assignee of decision #%d", pr.Author, decision))
	}
	if domainProblem != "" {
		return append(problems, "cannot verify membership: "+domainProblem), nil
	}
	if in.repo == nil {
		return append(problems, "cannot verify membership: "+in.repoProblem), nil
	}
	auth, ok := in.repo.Domains[domain]
	if !ok {
		return append(problems, fmt.Sprintf("decision domain %q is not configured in the repo config", domain)), nil
	}
	member, err := authority.IsMember(ctx, c, auth, pr.Author)
	switch {
	case errors.Is(err, gh.ErrNotFound):
		problems = append(problems, fmt.Sprintf("cannot verify membership of domain %q: %v", domain, err))
	case err != nil:
		return nil, fmt.Errorf("check membership of domain %q: %w", domain, err)
	case !member:
		problems = append(problems, fmt.Sprintf("PR author %q is not a member of domain %q", pr.Author, domain))
	}
	return problems, nil
}

// planBoundary requires the PR to change the decision's plan file and nothing
// else. A rename from another file changes that file too.
func planBoundary(decision int, files []plan.ChangedFile) Check {
	want := plan.Path(decision)
	if len(files) == 0 {
		return Check{Name: Boundary, Detail: "PR has no changed files"}
	}
	var out []string
	flag := func(p string) {
		if p != want && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	for _, f := range files {
		flag(f.Path)
		if f.PreviousPath != "" {
			flag(f.PreviousPath)
		}
	}
	if len(out) > 0 {
		return Check{Name: Boundary, Detail: listPaths(fmt.Sprintf("paths other than the plan file %s", want), out)}
	}
	return Check{Name: Boundary, Passed: true, Detail: "only the plan file changed"}
}
