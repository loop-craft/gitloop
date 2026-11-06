package runner

import (
	"regexp"
	"strings"
	"testing"

	"github.com/IlanEiland1/gitloop/internal/gh"
	"github.com/IlanEiland1/gitloop/internal/plan"
)

// auditBranchRE is the task-branch pattern gitloop/audit accepts.
var auditBranchRE = regexp.MustCompile(`^gitloop/d(\d+)/t(\d+)(-[a-z0-9-]+)?$`)

func TestRenderContext(t *testing.T) {
	job := Job{
		Issue: gh.Issue{Number: 108},
		Plan:  &plan.Plan{DecisionID: 42, Summary: "Add profiles.", ArchitecturalContract: "docs/profiles.md"},
		Task: plan.Task{
			Title:        "Create UserProfile table",
			AllowedPaths: []string{"db/**", "docs/profile.md"},
			Checks:       []string{"go test ./db/"},
			Criteria:     []string{"table exists"},
		},
	}
	got := RenderContext(job, "We need user profiles.")
	for _, want := range []string{
		"Create UserProfile table",
		"#108",
		"#42",
		"We need user profiles.",
		"Add profiles.",
		"- `db/**`",
		"- `docs/profile.md`",
		"- `go test ./db/`",
		"- table exists",
		"docs/profiles.md",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("context lacks %q:\n%s", want, got)
		}
	}
}

func TestRenderContext_EmptySectionsSayNone(t *testing.T) {
	job := Job{
		Issue: gh.Issue{Number: 108},
		Plan:  &plan.Plan{DecisionID: 42},
		Task:  plan.Task{Title: "T", AllowedPaths: []string{"a"}},
	}
	got := RenderContext(job, "")
	for _, section := range []string{"## Checks", "## Acceptance criteria", "## Architectural contract"} {
		_, after, ok := strings.Cut(got, section)
		if !ok {
			t.Fatalf("no %s:\n%s", section, got)
		}
		if !strings.HasPrefix(after, "\n\nNone") {
			t.Errorf("%s is not marked empty:\n%s", section, got)
		}
	}
}
