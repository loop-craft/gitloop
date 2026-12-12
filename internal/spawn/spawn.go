// Package spawn turns a merged plan into task and delegated-decision issues.
package spawn

import (
	"context"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/loop-craft/gitloop/internal/authority"
	"github.com/loop-craft/gitloop/internal/config"
	"github.com/loop-craft/gitloop/internal/gh"
	"github.com/loop-craft/gitloop/internal/plan"
	"github.com/loop-craft/gitloop/internal/state"
)

// Meta kinds of the issues spawn creates.
const (
	kindTask     = "task"
	kindDecision = "decision"
)

// Result lists the issues a run created and those it found already there.
type Result struct {
	Created, Existing []int
}

// Run creates the issues for p. It validates the plan and verifies its
// provenance first; a plan that fails either gets a comment on its decision and
// creates nothing. It is idempotent: issues are matched by (decision, key), so a
// re-run, or one resuming after a failure, creates only what is missing. The
// parent decision is resolved and closed last.
func Run(ctx context.Context, c gh.Client, repo *config.Repo, p *plan.Plan, baseBranch string) (Result, error) {
	var res Result
	if err := p.Validate(repo.DomainNames()); err != nil {
		return res, reject(ctx, c, p.DecisionID, fmt.Sprintf("Plan rejected, no issues created:\n\n%v", err), err)
	}
	if _, err := authority.VerifyPlanProvenance(ctx, c, repo, p, baseBranch); err != nil {
		// Only a denial is the plan's fault, so only it is reported on the decision.
		if !errors.Is(err, authority.ErrDenied) {
			return res, fmt.Errorf("verify plan provenance: %w", err)
		}
		return res, reject(ctx, c, p.DecisionID, fmt.Sprintf("Plan rejected, no issues created: its provenance could not be verified: %v", err), err)
	}
	parent, err := c.GetIssue(ctx, p.DecisionID)
	if err != nil {
		return res, fmt.Errorf("read decision #%d: %w", p.DecisionID, err)
	}
	// Only a live (or already resolved) decision may be resolved by a plan.
	switch {
	case !slices.Contains(parent.Labels, state.LabelDecision):
		err := fmt.Errorf("#%d is not a decision (no %s label)", p.DecisionID, state.LabelDecision)
		return res, reject(ctx, c, p.DecisionID, "Plan rejected, no issues created: "+err.Error(), err)
	case slices.Contains(parent.Labels, state.StatusDismissed) || (parent.State == "closed" && parent.StateReason == "not_planned"):
		err := fmt.Errorf("decision #%d was dismissed", p.DecisionID)
		return res, reject(ctx, c, p.DecisionID, "Plan rejected, no issues created: this decision was dismissed.", err)
	}

	if err := c.EnsureLabels(ctx, labelsFor(p)); err != nil {
		return res, fmt.Errorf("ensure labels: %w", err)
	}
	existing, err := findExisting(ctx, c, p.DecisionID)
	if err != nil {
		return res, err
	}
	create := func(kind, key string, in gh.NewIssue) error {
		if n, ok := existing[kind+"/"+key]; ok {
			res.Existing = append(res.Existing, n)
			return nil
		}
		iss, err := c.CreateIssue(ctx, in)
		if err != nil {
			return fmt.Errorf("create %s %q: %w", kind, key, err)
		}
		res.Created = append(res.Created, iss.Number)
		return nil
	}

	for _, d := range p.DelegatedDecisions {
		err := create(kindDecision, d.Key, gh.NewIssue{
			Title:  d.Title,
			Body:   state.RenderBody(delegatedBody(p.DecisionID, d), state.Meta{Kind: kindDecision, Parent: p.DecisionID, Key: d.Key, DependsOn: d.DependsOn}),
			Labels: []string{state.LabelDecision, state.DomainLabel(d.Domain), state.StatusOpen},
		})
		if err != nil {
			return res, err
		}
	}
	for _, t := range p.SpawnedTasks {
		err := create(kindTask, t.Key, gh.NewIssue{
			Title:  t.Title,
			Body:   state.RenderBody(taskBody(p.DecisionID, t), state.Meta{Kind: kindTask, Decision: p.DecisionID, Key: t.Key, DependsOn: t.DependsOn}),
			Labels: []string{state.LabelTask, state.DomainLabel(t.Domain), state.StatusReady},
		})
		if err != nil {
			return res, err
		}
	}

	// Last, so an interrupted run leaves the parent open and can resume.
	if !slices.Contains(parent.Labels, state.StatusResolved) {
		if err := c.EditLabels(ctx, p.DecisionID, []string{state.StatusResolved}, []string{state.StatusInProgress, state.StatusOpen}); err != nil {
			return res, fmt.Errorf("label decision #%d resolved: %w", p.DecisionID, err)
		}
	}
	if parent.State != "closed" {
		if err := c.CloseIssue(ctx, p.DecisionID, "completed"); err != nil {
			return res, fmt.Errorf("close decision #%d: %w", p.DecisionID, err)
		}
	}
	return res, nil
}

var planFileRE = regexp.MustCompile(`^decision-([0-9]+)\.yml$`)

// RunFile parses the plan at filePath and runs it. The decision it acts on is
// the one named by the file, never the one the contents claim: a plan whose
// decision_id differs from its filename is rejected, so a plan merged under one
// ID can't resolve another decision. A plan that doesn't parse or match is
// reported as a comment on the filename's decision.
func RunFile(ctx context.Context, c gh.Client, repo *config.Repo, filePath string, data []byte, baseBranch string) (Result, error) {
	m := planFileRE.FindStringSubmatch(path.Base(filePath))
	if m == nil {
		return Result{}, fmt.Errorf("%s: filename must be decision-<id>.yml", filePath)
	}
	id, err := strconv.Atoi(m[1])
	if err != nil || id <= 0 {
		return Result{}, fmt.Errorf("%s: invalid decision id in filename", filePath)
	}
	p, err := plan.Parse(data)
	if err != nil {
		return Result{}, reject(ctx, c, id, fmt.Sprintf("Plan %s rejected, no issues created:\n\n%v", filePath, err), fmt.Errorf("%s: %w", filePath, err))
	}
	if p.DecisionID != id {
		err := fmt.Errorf("%s: decision_id is %d but the filename names decision %d", filePath, p.DecisionID, id)
		return Result{}, reject(ctx, c, id, fmt.Sprintf("Plan rejected, no issues created: %v", err), err)
	}
	res, err := Run(ctx, c, repo, p, baseBranch)
	if err != nil {
		return res, fmt.Errorf("%s: %w", filePath, err)
	}
	return res, nil
}

// ErrRejected marks a plan that was refused and whose refusal is on its
// decision as a comment. A failed lookup, or a refusal that couldn't be
// posted, is never ErrRejected. Test with errors.Is.
var ErrRejected = errors.New("plan rejected")

// rejection wraps ErrRejected without adding it to the text.
type rejection struct{ cause error }

func (r *rejection) Error() string   { return r.cause.Error() }
func (r *rejection) Unwrap() []error { return []error{r.cause, ErrRejected} }

// reject comments msg on decision n and returns cause as a rejection. The same
// msg is posted once: a plan re-checked on every push stays rejected without
// repeating itself. A failure to read or post comments is returned joined with
// cause, and is then not a rejection.
func reject(ctx context.Context, c gh.Client, n int, msg string, cause error) error {
	if n <= 0 {
		return cause
	}
	existing, err := c.ListComments(ctx, n)
	if err != nil {
		return errors.Join(cause, fmt.Errorf("list comments on #%d: %w", n, err))
	}
	if !slices.ContainsFunc(existing, func(body string) bool { return sameComment(body, msg) }) {
		if err := c.Comment(ctx, n, msg); err != nil {
			return errors.Join(cause, fmt.Errorf("comment on #%d: %w", n, err))
		}
	}
	return &rejection{cause: cause}
}

// sameComment compares comment bodies, ignoring line endings and whitespace at
// either end, which GitHub may not return as sent.
func sameComment(a, b string) bool {
	norm := func(s string) string { return strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n")) }
	return norm(a) == norm(b)
}

func labelsFor(p *plan.Plan) []string {
	labels := []string{state.LabelDecision, state.LabelTask, state.StatusOpen, state.StatusReady, state.StatusResolved}
	for _, d := range p.DelegatedDecisions {
		labels = append(labels, state.DomainLabel(d.Domain))
	}
	for _, t := range p.SpawnedTasks {
		labels = append(labels, state.DomainLabel(t.Domain))
	}
	slices.Sort(labels)
	return slices.Compact(labels)
}

// findExisting maps kind/key to the number of an issue already spawned from
// decision n. Both kinds are matched on the pair of lineage field and key.
func findExisting(ctx context.Context, c gh.Client, n int) (map[string]int, error) {
	found := map[string]int{}
	for _, kind := range []string{kindDecision, kindTask} {
		label := state.LabelDecision
		if kind == kindTask {
			label = state.LabelTask
		}
		issues, err := c.ListIssues(ctx, []string{label}, "all")
		if err != nil {
			return nil, fmt.Errorf("list %s issues: %w", kind, err)
		}
		for _, iss := range issues {
			m, ok := state.ParseMeta(iss.Body)
			if !ok || m.Key == "" {
				continue
			}
			lineage := m.Parent
			if kind == kindTask {
				lineage = m.Decision
			}
			if lineage != n {
				continue
			}
			if _, dup := found[kind+"/"+m.Key]; !dup {
				found[kind+"/"+m.Key] = iss.Number
			}
		}
	}
	return found, nil
}

func delegatedBody(parent int, d plan.Delegated) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Delegated from #%d.\n\n%s", parent, d.Context)
	if d.AssignedTeam != "" {
		fmt.Fprintf(&b, "\n\nAssigned team: %s", d.AssignedTeam)
	}
	return b.String()
}

func taskBody(decision int, t plan.Task) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Task from decision #%d.\n\nMerge: %s\n", decision, t.Merge)
	list := func(heading string, items []string, code bool) {
		if len(items) == 0 {
			return
		}
		fmt.Fprintf(&b, "\n%s:\n", heading)
		for _, it := range items {
			if code {
				fmt.Fprintf(&b, "- `%s`\n", it)
			} else {
				fmt.Fprintf(&b, "- %s\n", it)
			}
		}
	}
	list("Allowed paths", t.AllowedPaths, true)
	list("Checks", t.Checks, true)
	list("Criteria", t.Criteria, false)
	list("Depends on", t.DependsOn, true)
	return strings.TrimRight(b.String(), "\n")
}
