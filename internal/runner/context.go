package runner

import (
	"fmt"
	"strings"
)

// RenderContext returns the .gitloop/context.md an agent reads: why the task
// exists and the limits its work is held to.
func RenderContext(job Job, decisionBody string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Task #%d: %s\n\n", job.Issue.Number, job.Task.Title)
	fmt.Fprintf(&b, "Part of decision #%d. This file is not committed.\n", job.Plan.DecisionID)

	b.WriteString("\n## Rationale\n\n")
	rationale := []string{}
	for _, part := range []string{job.Plan.Summary, decisionBody} {
		if part = strings.TrimSpace(part); part != "" {
			rationale = append(rationale, part)
		}
	}
	section(&b, strings.Join(rationale, "\n\n"))

	b.WriteString("\n## Allowed paths\n\nChanging any other path fails the task.\n\n")
	section(&b, bullets(job.Task.AllowedPaths, "- `%s`\n"))
	b.WriteString("\n## Checks\n\n")
	section(&b, bullets(job.Task.Checks, "- `%s`\n"))
	b.WriteString("\n## Acceptance criteria\n\n")
	section(&b, bullets(job.Task.Criteria, "- %s\n"))
	b.WriteString("\n## Architectural contract\n\n")
	section(&b, job.Plan.ArchitecturalContract)
	return b.String()
}

func section(b *strings.Builder, content string) {
	if content == "" {
		content = "None."
	}
	b.WriteString(strings.TrimRight(content, "\n") + "\n")
}

func bullets(items []string, format string) string {
	var b strings.Builder
	for _, item := range items {
		fmt.Fprintf(&b, format, item)
	}
	return b.String()
}
