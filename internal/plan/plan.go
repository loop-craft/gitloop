// Package plan defines the GitLoop plan schema, its validation, and the
// path-boundary check applied to task changes.
package plan

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
	"gopkg.in/yaml.v3"
)

const (
	// Version is the only supported plan schema version.
	Version = "1.0"

	MergeAuto   = "auto"
	MergeReview = "review"
)

var keyRE = regexp.MustCompile(`^[a-z0-9-]+$`)

// Plan is a resolved decision: delegated sub-decisions plus executable tasks.
type Plan struct {
	Version               string      `yaml:"version"`
	DecisionID            int         `yaml:"decision_id"`
	Domain                string      `yaml:"domain"`
	Title                 string      `yaml:"title"`
	Status                string      `yaml:"status"`
	Summary               string      `yaml:"summary"`
	ArchitecturalContract string      `yaml:"architectural_contract"`
	DelegatedDecisions    []Delegated `yaml:"delegated_decisions"`
	SpawnedTasks          []Task      `yaml:"spawned_tasks"`
}

// Delegated is a decision handed to another domain.
type Delegated struct {
	Key          string   `yaml:"key"`
	Domain       string   `yaml:"domain"`
	Title        string   `yaml:"title"`
	Context      string   `yaml:"context"`
	AssignedTeam string   `yaml:"assigned_team"`
	DependsOn    []string `yaml:"depends_on"`
}

// Task is a unit of autonomous work bounded by AllowedPaths.
type Task struct {
	Key          string   `yaml:"key"`
	Domain       string   `yaml:"domain"`
	Title        string   `yaml:"title"`
	AllowedPaths []string `yaml:"allowed_paths"`
	Checks       []string `yaml:"checks"`   // commands that must pass
	Criteria     []string `yaml:"criteria"` // prose acceptance criteria
	DependsOn    []string `yaml:"depends_on"`
	Merge        string   `yaml:"merge"` // "auto" or "review"; defaults to "review"
}

// Path returns the repo-relative plan path for a decision.
func Path(decisionID int) string {
	return fmt.Sprintf(".gitloop/plans/decision-%d.yml", decisionID)
}

// Branch returns the only branch a decision's plan may merge from.
func Branch(decisionID int) string {
	return fmt.Sprintf("gitloop/d%d/plan", decisionID)
}

// Parse decodes a plan strictly: unknown fields are errors. Tasks without a
// merge mode default to "review".
func Parse(data []byte) (*Plan, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var p Plan
	if err := dec.Decode(&p); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("plan is empty")
		}
		if strings.Contains(err.Error(), "acceptance_criteria") {
			return nil, fmt.Errorf("acceptance_criteria is no longer supported: use checks (commands) and criteria (prose): %w", err)
		}
		return nil, fmt.Errorf("parse plan: %w", err)
	}
	for i := range p.SpawnedTasks {
		if p.SpawnedTasks[i].Merge == "" {
			p.SpawnedTasks[i].Merge = MergeReview
		}
	}
	return &p, nil
}

// Validate checks the plan and returns every problem found, joined.
func (p *Plan) Validate(knownDomains []string) error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	if p.Version != Version {
		add("version must be %q, got %q", Version, p.Version)
	}
	if p.Status != "resolved" {
		add("status must be %q, got %q", "resolved", p.Status)
	}
	if p.DecisionID <= 0 {
		add("decision_id must be positive, got %d", p.DecisionID)
	}
	if len(p.SpawnedTasks) == 0 && len(p.DelegatedDecisions) == 0 {
		add("plan has no spawned_tasks and no delegated_decisions: dismiss the decision instead of resolving it")
	}
	checkDomain := func(where, d string) {
		if !slices.Contains(knownDomains, d) {
			add("%s: unknown domain %q", where, d)
		}
	}
	if p.Domain != "" {
		checkDomain("plan", p.Domain)
	}

	deps := map[string][]string{}
	seen := map[string]bool{}
	checkKey := func(where, key string) {
		switch {
		case !keyRE.MatchString(key):
			add("%s: key %q must match %s", where, key, keyRE)
		case seen[key]:
			add("%s: duplicate key %q", where, key)
		}
		seen[key] = true
	}

	for i, d := range p.DelegatedDecisions {
		where := fmt.Sprintf("delegated_decisions[%d]", i)
		checkKey(where, d.Key)
		checkDomain(where, d.Domain)
		deps[d.Key] = d.DependsOn
	}
	for i, t := range p.SpawnedTasks {
		where := fmt.Sprintf("spawned_tasks[%d]", i)
		checkKey(where, t.Key)
		checkDomain(where, t.Domain)
		deps[t.Key] = t.DependsOn
		if t.Merge != "" && t.Merge != MergeAuto && t.Merge != MergeReview {
			add("%s: merge must be %q or %q, got %q", where, MergeAuto, MergeReview, t.Merge)
		}
		if len(t.AllowedPaths) == 0 {
			add("%s: allowed_paths must not be empty", where)
		}
		for _, ap := range t.AllowedPaths {
			if strings.HasPrefix(ap, "/") {
				add("%s: allowed path %q must not be absolute", where, ap)
			}
			if slices.Contains(strings.Split(ap, "/"), "..") {
				add("%s: allowed path %q must not contain ..", where, ap)
			}
			if !doublestar.ValidatePattern(ap) {
				add("%s: allowed path %q is not a valid glob", where, ap)
			}
		}
	}

	for key, ds := range deps {
		for _, d := range ds {
			if _, ok := deps[d]; !ok {
				add("%s: depends_on names missing key %q", key, d)
			}
		}
	}
	if cyc := findCycle(deps); cyc != "" {
		add("depends_on cycle: %s", cyc)
	}

	return errors.Join(errs...)
}

// findCycle returns a description of one dependency cycle, or "" if none.
func findCycle(deps map[string][]string) string {
	const (
		visiting = 1
		done     = 2
	)
	state := map[string]int{}
	var stack []string
	var visit func(k string) string
	visit = func(k string) string {
		state[k] = visiting
		stack = append(stack, k)
		for _, d := range deps[k] {
			if _, ok := deps[d]; !ok {
				continue
			}
			switch state[d] {
			case visiting:
				i := slices.Index(stack, d)
				return strings.Join(append(slices.Clone(stack[i:]), d), " -> ")
			case 0:
				if c := visit(d); c != "" {
					return c
				}
			}
		}
		stack = stack[:len(stack)-1]
		state[k] = done
		return ""
	}
	keys := make([]string, 0, len(deps))
	for k := range deps {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if state[k] == 0 {
			if c := visit(k); c != "" {
				return c
			}
		}
	}
	return ""
}
