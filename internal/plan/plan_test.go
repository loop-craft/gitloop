package plan

import (
	"os"
	"strings"
	"testing"
)

var domains = []string{"product", "design", "backend", "frontend", "devops"}

func loadValid(t *testing.T) *Plan {
	t.Helper()
	data, err := os.ReadFile("testdata/valid.yml")
	if err != nil {
		t.Fatal(err)
	}
	p, err := Parse(data)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return p
}

func TestValidate_Valid(t *testing.T) {
	p := loadValid(t)
	if err := p.Validate(domains); err != nil {
		t.Fatalf("expected valid, got %v", err)
	}
	if got := Path(42); got != ".gitloop/plans/decision-42.yml" {
		t.Fatalf("Path = %q", got)
	}
}

func TestValidate(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(p *Plan)
		want   string
	}{
		{"wrong version", func(p *Plan) { p.Version = "2.0" }, "version"},
		{"status not resolved", func(p *Plan) { p.Status = "open" }, "status"},
		{"decision_id zero", func(p *Plan) { p.DecisionID = 0 }, "decision_id"},
		{"decision_id negative", func(p *Plan) { p.DecisionID = -3 }, "decision_id"},
		{"no work", func(p *Plan) { p.SpawnedTasks = nil; p.DelegatedDecisions = nil }, "dismiss"},
		{"duplicate task keys", func(p *Plan) { p.SpawnedTasks[1].Key = p.SpawnedTasks[0].Key }, "duplicate"},
		{"duplicate across task and delegated", func(p *Plan) { p.SpawnedTasks[0].Key = p.DelegatedDecisions[0].Key }, "duplicate"},
		{"bad key chars", func(p *Plan) { p.SpawnedTasks[0].Key = "Bad_Key" }, "key"},
		{"empty key", func(p *Plan) { p.SpawnedTasks[0].Key = "" }, "key"},
		{"unknown task domain", func(p *Plan) { p.SpawnedTasks[0].Domain = "nope" }, "domain"},
		{"unknown delegated domain", func(p *Plan) { p.DelegatedDecisions[0].Domain = "nope" }, "domain"},
		{"unknown plan domain", func(p *Plan) { p.Domain = "nope" }, "domain"},
		{"depends_on missing", func(p *Plan) { p.SpawnedTasks[0].DependsOn = []string{"ghost"} }, "ghost"},
		{"depends_on cycle", func(p *Plan) {
			p.SpawnedTasks[0].DependsOn = []string{p.SpawnedTasks[1].Key}
			p.SpawnedTasks[1].DependsOn = []string{p.SpawnedTasks[0].Key}
		}, "cycle"},
		{"self cycle", func(p *Plan) { p.SpawnedTasks[0].DependsOn = []string{p.SpawnedTasks[0].Key} }, "cycle"},
		{"empty allowed_paths", func(p *Plan) { p.SpawnedTasks[0].AllowedPaths = nil }, "allowed_paths"},
		{"absolute path", func(p *Plan) { p.SpawnedTasks[0].AllowedPaths = []string{"/etc/**"} }, "absolute"},
		{"dotdot path", func(p *Plan) { p.SpawnedTasks[0].AllowedPaths = []string{"apps/../secrets/**"} }, ".."},
		{"invalid glob", func(p *Plan) { p.SpawnedTasks[0].AllowedPaths = []string{"apps/[abc"} }, "glob"},
		{"bad merge", func(p *Plan) { p.SpawnedTasks[0].Merge = "yolo" }, "merge"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := loadValid(t)
			tc.mutate(p)
			err := p.Validate(domains)
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not mention %q", err, tc.want)
			}
		})
	}
}

func TestValidate_ReportsAllProblems(t *testing.T) {
	p := loadValid(t)
	p.Version = "9.9"
	p.SpawnedTasks[0].Merge = "yolo"
	err := p.Validate(domains)
	if err == nil {
		t.Fatal("expected error")
	}
	for _, want := range []string{"version", "merge"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q missing %q", err, want)
		}
	}
}

func TestBranch(t *testing.T) {
	if got := Branch(42); got != "gitloop/d42/plan" {
		t.Fatalf("Branch(42) = %q", got)
	}
}

func TestParse_RejectsUnknownField(t *testing.T) {
	_, err := Parse([]byte("version: \"1.0\"\nbogus: 1\n"))
	if err == nil {
		t.Fatal("expected error for unknown field")
	}
}

func TestParse_RejectsAcceptanceCriteria(t *testing.T) {
	src := `version: "1.0"
decision_id: 1
spawned_tasks:
  - key: a
    acceptance_criteria: ["x"]
`
	_, err := Parse([]byte(src))
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "checks") || !strings.Contains(err.Error(), "criteria") {
		t.Fatalf("error should name checks/criteria: %v", err)
	}
}

func TestMergeDefaultsToReview(t *testing.T) {
	p := loadValid(t)
	for _, task := range p.SpawnedTasks {
		if task.Merge != "review" {
			t.Fatalf("task %s merge = %q", task.Key, task.Merge)
		}
	}
}

func TestMergeAutoPreserved(t *testing.T) {
	src := `version: "1.0"
decision_id: 1
spawned_tasks:
  - key: a
    merge: auto
`
	p, err := Parse([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if p.SpawnedTasks[0].Merge != "auto" {
		t.Fatalf("merge = %q", p.SpawnedTasks[0].Merge)
	}
}

func TestValidate_AssignedTeamOptional(t *testing.T) {
	p := loadValid(t)
	p.DelegatedDecisions[0].AssignedTeam = ""
	if err := p.Validate(domains); err != nil {
		t.Fatal(err)
	}
}
