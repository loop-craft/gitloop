package main

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/IlanEiland1/gitloop/internal/config"
	"github.com/IlanEiland1/gitloop/internal/gh"
	"github.com/IlanEiland1/gitloop/internal/state"
)

func TestTaskList(t *testing.T) {
	ctx := context.Background()
	fake := gh.NewFake()
	for _, in := range []gh.NewIssue{
		{Title: "Build it", Labels: []string{state.LabelTask, state.DomainLabel("backend"), state.StatusRunning}, Assignees: []string{"alice"}},
		{Title: "Queued work", Labels: []string{state.LabelTask, state.DomainLabel("frontend"), state.StatusReady}},
		{Title: "A decision", Labels: []string{state.LabelDecision, state.DomainLabel("backend"), state.StatusOpen}},
	} {
		if _, err := fake.CreateIssue(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	closed, err := fake.CreateIssue(ctx, gh.NewIssue{Title: "Done long ago", Labels: []string{state.LabelTask}})
	if err != nil {
		t.Fatal(err)
	}
	if err := fake.CloseIssue(ctx, closed.Number, "completed"); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := runTaskList(ctx, fake, &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("output:\n%s", out.String())
	}
	for i, want := range [][]string{
		{"#1", "running", "backend", "alice", "Build", "it"},
		{"#2", "ready", "frontend", "-", "Queued", "work"},
	} {
		if got := strings.Fields(lines[i+1]); !slices.Equal(got, want) {
			t.Errorf("row %d: %v, want %v", i, got, want)
		}
	}
}

func TestTaskRelease(t *testing.T) {
	ctx := context.Background()
	repo := &config.Repo{BaseBranch: "main"}
	fake := gh.NewFake()
	fake.SetBranch("main", "base-sha")
	task, err := fake.CreateIssue(ctx, gh.NewIssue{
		Title:  "Blocked work",
		Labels: []string{state.LabelTask, state.StatusBlocked},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := state.Claim(ctx, fake, "task", task.Number, "main", "bob"); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := runTaskRelease(ctx, fake, repo, "#1", &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"#1", "status:ready", "status:blocked", "bob"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	got, err := fake.GetIssue(ctx, task.Number)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(got.Labels, state.StatusReady) || slices.Contains(got.Labels, state.StatusBlocked) || len(got.Assignees) != 0 {
		t.Errorf("issue %+v", got)
	}
	if fake.HasRef(state.ClaimRef("task", task.Number)) {
		t.Error("claim ref survived")
	}
	if err := runTaskRelease(ctx, fake, repo, "nope", &out); err == nil {
		t.Error("a bad number should fail")
	}
}

func TestTaskRelease_PrintsWarnings(t *testing.T) {
	ctx := context.Background()
	fake := gh.NewFake()
	if _, err := fake.CreateIssue(ctx, gh.NewIssue{Title: "Live", Labels: []string{state.LabelTask, state.StatusRunning}}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := runTaskRelease(ctx, fake, &config.Repo{BaseBranch: "main"}, "1", &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "warning:") {
		t.Errorf("output:\n%s", out.String())
	}
}
