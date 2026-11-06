package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/IlanEiland1/gitloop/internal/gh"
	"github.com/IlanEiland1/gitloop/internal/initcmd"
)

func TestInitCmd_RequiresVersion(t *testing.T) {
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q", "-b", "main")
	t.Chdir(dir)
	root := newRootCmd()
	root.SetArgs([]string{"init"})
	root.SetOut(&bytes.Buffer{})
	err := root.Execute()
	if err == nil || !strings.Contains(err.Error(), "--version") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".gitloop")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("wrote files: %v", err)
	}
}

func TestInitCmd_NoOriginWritesFilesAndReportsLabels(t *testing.T) {
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q", "-b", "main")
	t.Chdir(dir)
	root := newRootCmd()
	var out bytes.Buffer
	root.SetArgs([]string{"init", "--version", "v1.2.3"})
	root.SetOut(&out)
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "labels were not created") {
		t.Errorf("output: %q", out.String())
	}
	data, err := os.ReadFile(filepath.Join(dir, ".github/workflows/gitloop.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "cmd/gitloop@v1.2.3") {
		t.Errorf("workflow: %s", data)
	}
}

func TestRunInit_WithClientCreatesLabels(t *testing.T) {
	f := gh.NewFake()
	var out bytes.Buffer
	if err := runInit(context.Background(), &out, t.TempDir(), f, nil, "v1.2.3"); err != nil {
		t.Fatal(err)
	}
	if len(f.RepoLabels()) == 0 {
		t.Error("no labels")
	}
	if strings.Contains(out.String(), "labels were not created") {
		t.Errorf("output: %q", out.String())
	}
}

func TestPrintFindings_FailsOnlyOnErrors(t *testing.T) {
	var out bytes.Buffer
	ok := []initcmd.Finding{
		{Severity: initcmd.OK, Name: "git", Detail: "fine"},
		{Severity: initcmd.Warning, Name: "required check", Detail: "not required"},
	}
	if err := printFindings(&out, ok); err != nil {
		t.Fatalf("warnings must not fail: %v", err)
	}
	for _, want := range []string{"ok", "git", "fine", "warning", "required check", "not required"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q: %q", want, out.String())
		}
	}
	bad := append(ok, initcmd.Finding{Severity: initcmd.Error, Name: "auth", Detail: "no token"})
	if err := printFindings(&out, bad); err == nil {
		t.Fatal("want error")
	}
}

func TestDoctorCmd_DegradesWithoutOriginAndExitsNonZero(t *testing.T) {
	dir := t.TempDir()
	gitIn(t, dir, "init", "-q", "-b", "main")
	t.Chdir(dir)
	t.Setenv("HOME", t.TempDir())
	root := newRootCmd()
	var out bytes.Buffer
	root.SetArgs([]string{"doctor"})
	root.SetOut(&out)
	if err := root.Execute(); err == nil {
		t.Fatal("want error: no repo config, no workflow, no client")
	}
	for _, want := range []string{"auth", "repo config", "workflow"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q: %q", want, out.String())
		}
	}
}
