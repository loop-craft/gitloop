package main

import (
	"context"
	"path/filepath"
	"testing"
)

func TestParseRemoteSlug(t *testing.T) {
	for in, want := range map[string]string{
		"git@github.com:acme/widgets.git":       "acme/widgets",
		"https://github.com/acme/widgets":       "acme/widgets",
		"https://github.com/acme/widgets.git":   "acme/widgets",
		"https://github.com/acme/widgets.git\n": "acme/widgets",
	} {
		if got, err := parseRemoteSlug(in); err != nil || got != want {
			t.Errorf("%q: %q, %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "https://gitlab.com/a/b", "https://github.com/a"} {
		if _, err := parseRemoteSlug(bad); err == nil {
			t.Errorf("%q should fail", bad)
		}
	}
}

func TestDecisionCmdTree(t *testing.T) {
	root := newRootCmd()
	for _, name := range []string{"new", "list", "claim", "release", "dismiss", "session", "resolve"} {
		if c, _, err := root.Find([]string{"decision", name}); err != nil || c.Name() != name {
			t.Errorf("missing decision %s", name)
		}
	}
}

func TestLoadEnv_ReadsRepoConfigFromTheRootInASubdirectory(t *testing.T) {
	root := t.TempDir()
	gitIn(t, root, "init", "-q", "-b", "main")
	gitIn(t, root, "remote", "add", "origin", "https://github.com/acme/widgets.git")
	writeContent(t, root, repoConfigFile, "version: \"1.0\"\nbase_branch: from-root\ndomains: {}\n")
	sub := filepath.Join(root, "a", "b")
	// A decoy that a cwd-relative read would pick up.
	writeContent(t, sub, repoConfigFile, "version: \"1.0\"\nbase_branch: from-subdir\ndomains: {}\n")

	home := t.TempDir()
	writeContent(t, home, ".gitloop/config.yml", "identity:\n  domain: backend\n  github_handle: alice\n")
	t.Setenv("HOME", home)
	t.Setenv("GH_TOKEN", "test-token") // building the client makes no request
	t.Chdir(sub)

	env, err := loadEnv(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if env.repo.BaseBranch != "from-root" {
		t.Errorf("read the config with base_branch %q", env.repo.BaseBranch)
	}
}
