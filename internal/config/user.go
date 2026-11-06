// Package config loads the per-user runner config and the per-repo config.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	defaultConcurrency    = 2
	defaultWorktreeDir    = ".gitloop/workers"
	defaultSessionCommand = `claude "$(cat .gitloop/session.md)"`
	defaultTaskTimeout    = 60 * time.Minute
	defaultPollInterval   = 30 * time.Second
)

// User is the contents of ~/.gitloop/config.yml.
type User struct {
	Identity struct {
		Domain       string `yaml:"domain"`
		GithubHandle string `yaml:"github_handle"`
	} `yaml:"identity"`
	Runner RunnerConfig `yaml:"runner"`
}

// RunnerConfig controls the local task worker pool.
type RunnerConfig struct {
	// Concurrency is decoded through a pointer so an explicit 0 can be
	// rejected while an omitted value takes the default.
	concurrencySet  *int
	Concurrency     int
	WorktreeDir     string        `yaml:"worktree_dir"`
	Engine          string        `yaml:"engine"`
	ExecCommand     string        `yaml:"exec_command"`
	SessionCommand  string        `yaml:"session_command"`
	PreSubmitChecks []string      `yaml:"pre_submit_checks"`
	TaskTimeout     time.Duration `yaml:"task_timeout"`
	PollInterval    time.Duration `yaml:"poll_interval"`
}

// UnmarshalYAML decodes the runner block, tracking whether concurrency was set.
func (r *RunnerConfig) UnmarshalYAML(n *yaml.Node) error {
	var raw struct {
		Concurrency     *int          `yaml:"concurrency"`
		WorktreeDir     string        `yaml:"worktree_dir"`
		Engine          string        `yaml:"engine"`
		ExecCommand     string        `yaml:"exec_command"`
		SessionCommand  string        `yaml:"session_command"`
		PreSubmitChecks []string      `yaml:"pre_submit_checks"`
		TaskTimeout     time.Duration `yaml:"task_timeout"`
		PollInterval    time.Duration `yaml:"poll_interval"`
	}
	// yaml.Node.Decode does not carry KnownFields, so check keys explicitly.
	if err := n.Decode(&raw); err != nil {
		return err
	}
	if err := rejectUnknownKeys(n, "concurrency", "worktree_dir", "engine", "exec_command",
		"session_command", "pre_submit_checks", "task_timeout", "poll_interval"); err != nil {
		return err
	}
	*r = RunnerConfig{
		concurrencySet:  raw.Concurrency,
		WorktreeDir:     raw.WorktreeDir,
		Engine:          raw.Engine,
		ExecCommand:     raw.ExecCommand,
		SessionCommand:  raw.SessionCommand,
		PreSubmitChecks: raw.PreSubmitChecks,
		TaskTimeout:     raw.TaskTimeout,
		PollInterval:    raw.PollInterval,
	}
	if raw.Concurrency != nil {
		r.Concurrency = *raw.Concurrency
	}
	return nil
}

func rejectUnknownKeys(n *yaml.Node, allowed ...string) error {
	if n.Kind != yaml.MappingNode {
		return nil
	}
	ok := map[string]bool{}
	for _, a := range allowed {
		ok[a] = true
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k := n.Content[i]
		if !ok[k.Value] {
			return fmt.Errorf("line %d: field %s not found in runner", k.Line, k.Value)
		}
	}
	return nil
}

// LoadUser reads and validates the user config at path, applying defaults.
func LoadUser(path string) (*User, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read user config %s: %w", path, err)
	}
	var u User
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&u); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse user config %s: %w", path, err)
	}
	r := &u.Runner
	if r.concurrencySet != nil {
		if r.Concurrency < 1 {
			return nil, fmt.Errorf("user config %s: runner.concurrency must be at least 1, got %d", path, r.Concurrency)
		}
	} else {
		r.Concurrency = defaultConcurrency
	}
	if r.WorktreeDir == "" {
		r.WorktreeDir = defaultWorktreeDir
	}
	if r.SessionCommand == "" {
		r.SessionCommand = defaultSessionCommand
	}
	if r.TaskTimeout == 0 {
		r.TaskTimeout = defaultTaskTimeout
	}
	if r.PollInterval == 0 {
		r.PollInterval = defaultPollInterval
	}
	return &u, nil
}
