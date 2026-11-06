package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/IlanEiland1/gitloop/internal/gh"
	"github.com/IlanEiland1/gitloop/internal/plan"
)

func auditFake(t *testing.T, head string) (*gh.Fake, int) {
	t.Helper()
	f := gh.NewFake()
	f.SetBranch(head, "sha")
	pr, err := f.CreatePR(context.Background(), gh.NewPR{Title: "x", Head: head, Base: "main"})
	if err != nil {
		t.Fatal(err)
	}
	return f, pr.Number
}

func TestRunAudit_SkippedSucceeds(t *testing.T) {
	f, n := auditFake(t, "feature/x")
	var out bytes.Buffer
	if err := runAudit(context.Background(), &out, f, n); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "skipped") {
		t.Fatalf("output: %q", out.String())
	}
}

func TestRunAudit_FailurePrintsReportAndErrors(t *testing.T) {
	f, n := auditFake(t, "gitloop/nonsense")
	f.SetPRFiles(n, []plan.ChangedFile{{Path: "a.go"}})
	var out bytes.Buffer
	err := runAudit(context.Background(), &out, f, n)
	if err == nil {
		t.Fatal("want error for a failed audit")
	}
	if !strings.Contains(out.String(), "FAIL Lineage") {
		t.Fatalf("output: %q", out.String())
	}
}

func TestRunAudit_APIErrorIsError(t *testing.T) {
	f, n := auditFake(t, "feature/x")
	f.FailOn("GetPR", 0, nil)
	var out bytes.Buffer
	if err := runAudit(context.Background(), &out, f, n); err == nil {
		t.Fatal("want error")
	}
}

func TestAuditCmd_BadFlags(t *testing.T) {
	for _, args := range [][]string{
		{"audit"},
		{"audit", "--pr", "abc"},
		{"audit", "--pr", "1.5"},
		{"audit", "--pr", "0"},
		{"audit", "--pr", "-3"},
	} {
		root := newRootCmd()
		root.SetArgs(args)
		root.SetOut(new(bytes.Buffer))
		root.SetErr(new(bytes.Buffer))
		if err := root.Execute(); err == nil {
			t.Errorf("%v: want error", args)
		}
	}
}

func TestCIRepoSlug(t *testing.T) {
	t.Setenv("GITHUB_REPOSITORY", "acme/widgets")
	got, err := ciRepoSlug(context.Background())
	if err != nil || got != "acme/widgets" {
		t.Fatalf("got %q, %v", got, err)
	}
}

// The slug reaches the client without any user config being read.
func TestAuditCmd_UsesEnvSlugWithoutUserConfig(t *testing.T) {
	t.Setenv("GITHUB_REPOSITORY", "not-a-slug")
	t.Setenv("HOME", t.TempDir())
	root := newRootCmd()
	root.SetArgs([]string{"audit", "--pr", "1"})
	err := root.Execute()
	if err == nil || !strings.Contains(err.Error(), "owner/repo") {
		t.Fatalf("err = %v, want the slug rejected", err)
	}
}
