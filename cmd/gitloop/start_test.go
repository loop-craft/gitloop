package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/IlanEiland1/gitloop/internal/config"
	"github.com/IlanEiland1/gitloop/internal/gh"
	"github.com/IlanEiland1/gitloop/internal/gitx"
	"github.com/IlanEiland1/gitloop/internal/plan"
	"github.com/IlanEiland1/gitloop/internal/runner"
	"github.com/IlanEiland1/gitloop/internal/state"
)

func TestWatchSignals_FirstStopsSecondForces(t *testing.T) {
	sigs := make(chan os.Signal, 2)
	done := make(chan struct{})
	defer close(done)
	stopped, forced := make(chan struct{}), make(chan struct{})
	lines := make(chan string, 2)
	logf := func(format string, args ...any) { lines <- fmt.Sprintf(format, args...) }
	go watchSignals(sigs, done, logf, func() { close(stopped) }, func() { close(forced) })

	sigs <- os.Interrupt
	waitClosed(t, stopped)
	if line := <-lines; !strings.Contains(line, "again") {
		t.Errorf("first signal must say the next one forces: %q", line)
	}
	select {
	case <-forced:
		t.Fatal("the first signal forced a stop")
	default:
	}
	sigs <- os.Interrupt
	waitClosed(t, forced)
}

func waitClosed(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out")
	}
}

func TestCheckStartable(t *testing.T) {
	repo := &config.Repo{Domains: map[string]config.DomainAuthority{"backend": {Users: []string{"alice"}}}}
	good := func() *config.User {
		u := &config.User{}
		u.Identity.Domain = "backend"
		u.Runner.ExecCommand = "agent"
		return u
	}
	if err := checkStartable(good(), repo); err != nil {
		t.Errorf("good config: %v", err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*config.User)
		want   string
	}{
		{"no domain", func(u *config.User) { u.Identity.Domain = "" }, "identity.domain"},
		{"unknown domain", func(u *config.User) { u.Identity.Domain = "ghost" }, "ghost"},
		{"no agent", func(u *config.User) { u.Runner.ExecCommand = " " }, "exec_command"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := good()
			tc.mutate(u)
			if err := checkStartable(u, repo); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

// Once recovers the runner's own orphan, runs it, and waits for the worker.
func TestStartPool_Once(t *testing.T) {
	for k, v := range map[string]string{
		"GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "test@example.com",
		"GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "test@example.com",
	} {
		t.Setenv(k, v)
	}
	root := t.TempDir()
	origin, work := filepath.Join(root, "origin.git"), filepath.Join(root, "work")
	gitIn(t, root, "init", "-q", "--bare", "-b", "main", origin)
	gitIn(t, root, "init", "-q", "-b", "main", work)
	write(t, work, "README.md")
	gitIn(t, work, "add", "-A")
	gitIn(t, work, "commit", "-q", "-m", "init")
	gitIn(t, work, "remote", "add", "origin", origin)
	gitIn(t, work, "push", "-q", "origin", "main")

	ctx := context.Background()
	fake := gh.NewFake()
	fake.SetBranch("main", "base-sha")
	decision, err := fake.CreateIssue(ctx, gh.NewIssue{Title: "Decision"})
	if err != nil {
		t.Fatal(err)
	}
	fake.SetFile("main", plan.Path(decision.Number), fmt.Appendf(nil, `version: "1.0"
decision_id: %d
status: resolved
spawned_tasks:
  - key: orphan
    domain: backend
    title: Orphan task
    allowed_paths: ["db/**"]
`, decision.Number))
	task, err := fake.CreateIssue(ctx, gh.NewIssue{
		Title:     "Orphan task",
		Body:      state.RenderBody("t", state.Meta{Decision: decision.Number, Key: "orphan"}),
		Labels:    []string{state.LabelTask, state.DomainLabel("backend"), state.StatusRunning},
		Assignees: []string{"alice"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := fake.CreateRef(ctx, state.ClaimRef("task", task.Number), "base-sha"); err != nil {
		t.Fatal(err)
	}

	pool := &runner.Pool{
		Client: fake,
		Git:    gitx.Repo{Dir: work},
		Cfg: config.RunnerConfig{
			Concurrency: 1, WorktreeDir: ".gitloop/workers", TaskTimeout: 30 * time.Second, PollInterval: time.Hour,
			ExecCommand: "mkdir -p db && echo x > db/a.sql",
		},
		Repo:   &config.Repo{BaseBranch: "main", Domains: map[string]config.DomainAuthority{"backend": {Users: []string{"alice"}}}},
		Login:  "alice",
		Domain: "backend",
	}
	if err := startPool(ctx, pool, true); err != nil {
		t.Fatal(err)
	}
	got, err := fake.GetIssue(ctx, task.Number)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(got.Labels, state.StatusPROpen) {
		t.Errorf("labels %v, want %s: --once must wait for the worker", got.Labels, state.StatusPROpen)
	}
}
