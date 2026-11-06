package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const validPlan = `version: "1.0"
decision_id: 1
domain: backend
title: T
status: resolved
spawned_tasks:
  - key: a
    domain: backend
    title: A
    allowed_paths: ["src/**"]
`

func runPlanValidate(t *testing.T, config, planYAML string) (string, error) {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	if config != "" {
		if err := os.MkdirAll(".gitloop", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(".gitloop", "config.yml"), []byte(config), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile("p.yml", []byte(planYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	root := newRootCmd()
	root.SetOut(&out)
	root.SetArgs([]string{"plan", "validate", "p.yml"})
	err := root.Execute()
	return out.String(), err
}

const backendConfig = "domains:\n  backend:\n    users: [alice]\n"

func TestPlanValidate_Valid(t *testing.T) {
	out, err := runPlanValidate(t, backendConfig, validPlan)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "p.yml") {
		t.Errorf("output %q", out)
	}
}

func TestPlanValidate_UsesRepoDomains(t *testing.T) {
	_, err := runPlanValidate(t, "domains:\n  frontend:\n    users: [alice]\n", validPlan)
	if err == nil || !strings.Contains(err.Error(), `unknown domain "backend"`) {
		t.Fatalf("got %v", err)
	}
}

func TestPlanValidate_ReportsParseErrors(t *testing.T) {
	_, err := runPlanValidate(t, backendConfig, "bogus: 1\n")
	if err == nil || !strings.Contains(err.Error(), "bogus") {
		t.Fatalf("got %v", err)
	}
}

func TestPlanValidate_MissingConfigSaysSo(t *testing.T) {
	_, err := runPlanValidate(t, "", validPlan)
	if err == nil || !strings.Contains(err.Error(), ".gitloop/config.yml") {
		t.Fatalf("got %v", err)
	}
	if !strings.Contains(err.Error(), "known domains") {
		t.Errorf("should explain why the config is needed: %v", err)
	}
}

func TestPlanValidate_RequiresFileArg(t *testing.T) {
	root := newRootCmd()
	root.SetArgs([]string{"plan", "validate"})
	root.SetErr(&bytes.Buffer{})
	if err := root.Execute(); err == nil {
		t.Fatal("want error")
	}
}

func TestPlanValidate_RejectsSymlinkedRepoConfig(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	writeContent(t, dir, "cfg.yml", backendConfig)
	link(t, dir, ".gitloop/config.yml", "../cfg.yml")
	writeContent(t, dir, "p.yml", validPlan)
	root := newRootCmd()
	root.SetOut(new(bytes.Buffer))
	root.SetArgs([]string{"plan", "validate", "p.yml"})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("err = %v", err)
	}
}
