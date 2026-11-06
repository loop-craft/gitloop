package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yml")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

const specUser = `
identity:
  domain: "backend"
  github_handle: "octocat"

runner:
  concurrency: 3
  worktree_dir: ".gitloop/workers"
  engine: "claude-code"
  exec_command: >
    claude -p --dangerously-skip-permissions < .gitloop/context.md
  pre_submit_checks:
    - "pnpm lint"
    - "pnpm test"
  task_timeout: 45m
  poll_interval: 10s
`

func TestLoadUser_SpecExample(t *testing.T) {
	u, err := LoadUser(writeFile(t, specUser))
	if err != nil {
		t.Fatal(err)
	}
	if u.Identity.Domain != "backend" || u.Identity.GithubHandle != "octocat" {
		t.Errorf("identity = %+v", u.Identity)
	}
	r := u.Runner
	if r.Concurrency != 3 || r.WorktreeDir != ".gitloop/workers" || r.Engine != "claude-code" {
		t.Errorf("runner = %+v", r)
	}
	if got := strings.TrimSpace(r.ExecCommand); got != "claude -p --dangerously-skip-permissions < .gitloop/context.md" {
		t.Errorf("exec_command = %q", got)
	}
	if len(r.PreSubmitChecks) != 2 || r.PreSubmitChecks[1] != "pnpm test" {
		t.Errorf("checks = %v", r.PreSubmitChecks)
	}
	if r.TaskTimeout != 45*time.Minute || r.PollInterval != 10*time.Second {
		t.Errorf("durations = %v %v", r.TaskTimeout, r.PollInterval)
	}
}

func TestLoadUser_Defaults(t *testing.T) {
	u, err := LoadUser(writeFile(t, "identity:\n  domain: backend\n  github_handle: octocat\n"))
	if err != nil {
		t.Fatal(err)
	}
	r := u.Runner
	if r.Concurrency != 2 || r.WorktreeDir != ".gitloop/workers" ||
		r.TaskTimeout != 60*time.Minute || r.PollInterval != 30*time.Second ||
		r.SessionCommand != `claude "$(cat .gitloop/session.md)"` {
		t.Errorf("defaults = %+v", r)
	}
}

func TestLoadUser_RejectsZeroConcurrency(t *testing.T) {
	for _, v := range []string{"0", "-1"} {
		_, err := LoadUser(writeFile(t, "runner:\n  concurrency: "+v+"\n"))
		if err == nil || !strings.Contains(err.Error(), "concurrency") {
			t.Errorf("concurrency %s: err = %v", v, err)
		}
	}
}

func TestLoadUser_MissingFileMessage(t *testing.T) {
	p := filepath.Join(t.TempDir(), "nope", "config.yml")
	_, err := LoadUser(p)
	if err == nil || !strings.Contains(err.Error(), p) {
		t.Errorf("err = %v, want it to name %s", err, p)
	}
}

func TestLoadUser_RejectsUnknownField(t *testing.T) {
	_, err := LoadUser(writeFile(t, "runner:\n  concurency: 2\n"))
	if err == nil {
		t.Error("expected error for unknown field")
	}
}
