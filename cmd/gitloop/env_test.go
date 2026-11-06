package main

import "testing"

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
