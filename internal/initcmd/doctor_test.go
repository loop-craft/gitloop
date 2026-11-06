package initcmd

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/IlanEiland1/gitloop/internal/gh"
)

// healthy is a repo set up with init and a real user config and team-free
// domains, so that each test can break one thing.
func healthy(t *testing.T) (DoctorOptions, *gh.Fake) {
	t.Helper()
	dir := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", "-b", "main", dir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	f := gh.NewFake()
	writeRel(t, dir, ".gitloop/config.yml", "version: \"1.0\"\ndomains:\n  backend:\n    users: [alice]\n")
	if err := Init(ctx, dir, f, testVersion); err != nil {
		t.Fatal(err)
	}
	f.SetRequiredCheck("main", "gitloop/audit")
	home := t.TempDir()
	writeRel(t, home, "config.yml", "runner:\n  exec_command: claude -p < .gitloop/context.md\n")
	return DoctorOptions{Dir: dir, Client: f, UserConfigPath: filepath.Join(home, "config.yml")}, f
}

func find(t *testing.T, findings []Finding, name string) Finding {
	t.Helper()
	for _, f := range findings {
		if f.Name == name {
			return f
		}
	}
	t.Fatalf("no %q finding in %+v", name, findings)
	return Finding{}
}

func wantSeverity(t *testing.T, findings []Finding, name string, want Severity, detail ...string) {
	t.Helper()
	f := find(t, findings, name)
	if f.Severity != want {
		t.Errorf("%s: severity %s, want %s: %s", name, f.Severity, want, f.Detail)
	}
	for _, d := range detail {
		if !strings.Contains(f.Detail, d) {
			t.Errorf("%s: detail %q lacks %q", name, f.Detail, d)
		}
	}
}

func hasName(findings []Finding, name string) bool {
	for _, f := range findings {
		if f.Name == name {
			return true
		}
	}
	return false
}

func TestDoctor_HealthyRepoIsAllOK(t *testing.T) {
	o, _ := healthy(t)
	for _, f := range Doctor(ctx, o) {
		if f.Severity != OK {
			t.Errorf("%+v", f)
		}
	}
}

func TestDoctor_AfterInitHasNoErrors(t *testing.T) {
	dir := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	f := gh.NewFake()
	if err := Init(ctx, dir, f, testVersion); err != nil {
		t.Fatal(err)
	}
	findings := Doctor(ctx, DoctorOptions{Dir: dir, Client: f, UserConfigPath: filepath.Join(dir, "absent.yml")})
	for _, fd := range findings {
		if fd.Severity == Error {
			t.Errorf("%+v", fd)
		}
	}
}

func TestDoctor_NotAGitRepo(t *testing.T) {
	o, _ := healthy(t)
	o.Dir = t.TempDir()
	wantSeverity(t, Doctor(ctx, o), "git", Error)
}

func TestDoctor_NoClientStillRunsLocalChecks(t *testing.T) {
	o, _ := healthy(t)
	o.Client, o.ClientErr = nil, errors.New("no token anywhere")
	writeRel(t, filepath.Dir(o.UserConfigPath), "config.yml", "runner:\n  exec_command: claude --prompt-file x\n")
	findings := Doctor(ctx, o)
	wantSeverity(t, findings, "auth", Error, "no token anywhere")
	wantSeverity(t, findings, "git", OK)
	wantSeverity(t, findings, "repo config", OK)
	wantSeverity(t, findings, "workflow", OK)
	wantSeverity(t, findings, "user config", Warning, "--prompt-file")
	wantSeverity(t, findings, "labels", Warning, "not checked")
	wantSeverity(t, findings, "required check", Warning, "not checked")
}

func TestDoctor_AuthFailureIsAnError(t *testing.T) {
	o, f := healthy(t)
	f.FailOn("ListLabels", 0, errors.New("bad credentials"))
	findings := Doctor(ctx, o)
	wantSeverity(t, findings, "auth", Error, "bad credentials")
	wantSeverity(t, findings, "labels", Warning, "not checked")
}

func TestDoctor_RepoConfigMissing(t *testing.T) {
	o, _ := healthy(t)
	if err := os.Remove(filepath.Join(o.Dir, ".gitloop/config.yml")); err != nil {
		t.Fatal(err)
	}
	findings := Doctor(ctx, o)
	wantSeverity(t, findings, "repo config", Error)
	wantSeverity(t, findings, "workflow", OK)
	wantSeverity(t, findings, "required check", Warning, "not checked")
}

func TestDoctor_RepoConfigInvalid(t *testing.T) {
	o, _ := healthy(t)
	writeRel(t, o.Dir, ".gitloop/config.yml", "nonsense: true\n")
	wantSeverity(t, Doctor(ctx, o), "repo config", Error, "nonsense")
}

func TestDoctor_PlaceholderHandleWarns(t *testing.T) {
	dir := t.TempDir()
	if err := Init(ctx, dir, nil, testVersion); err != nil {
		t.Fatal(err)
	}
	findings := Doctor(ctx, DoctorOptions{Dir: dir})
	wantSeverity(t, findings, "domain users", Warning, "backend", "frontend", placeholderHandle)
}

func TestDoctor_WorkflowMissing(t *testing.T) {
	o, _ := healthy(t)
	if err := os.Remove(filepath.Join(o.Dir, ".github/workflows/gitloop.yml")); err != nil {
		t.Fatal(err)
	}
	wantSeverity(t, Doctor(ctx, o), "workflow", Error, "gitloop init")
}

func TestDoctor_WorkflowInvalid(t *testing.T) {
	o, _ := healthy(t)
	writeRel(t, o.Dir, ".github/workflows/gitloop.yml", "jobs: [unclosed\n")
	wantSeverity(t, Doctor(ctx, o), "workflow", Error)
}

func TestDoctor_WorkflowWithoutAuditJob(t *testing.T) {
	o, _ := healthy(t)
	writeRel(t, o.Dir, ".github/workflows/gitloop.yml", "jobs:\n  audit:\n    name: something-else\n")
	wantSeverity(t, Doctor(ctx, o), "workflow", Error, "gitloop/audit")
}

func TestDoctor_WorkflowWatchesAnotherBranch(t *testing.T) {
	o, f := healthy(t)
	writeRel(t, o.Dir, ".gitloop/config.yml", "version: \"1.0\"\nbase_branch: trunk\n")
	f.SetRequiredCheck("trunk", "gitloop/audit")
	findings := Doctor(ctx, o)
	wantSeverity(t, findings, "workflow", OK)
	wantSeverity(t, findings, "workflow branch", Warning, "trunk", "main")
}

func TestDoctor_WorkflowWithShorthandTriggerIsNotAnError(t *testing.T) {
	o, _ := healthy(t)
	writeRel(t, o.Dir, ".github/workflows/gitloop.yml", "on: [push]\njobs:\n  audit:\n    name: gitloop/audit\n")
	wantSeverity(t, Doctor(ctx, o), "workflow", OK)
}

func TestDoctor_LabelsMissing(t *testing.T) {
	o, _ := healthy(t)
	f := gh.NewFake()
	f.EnsureLabels(ctx, []string{"gitloop:task"})
	o.Client = f
	findings := Doctor(ctx, o)
	wantSeverity(t, findings, "labels", Error, "gitloop:decision", "status:ready", "domain:backend", "gitloop init")
	if strings.Contains(find(t, findings, "labels").Detail, "gitloop:task") {
		t.Error("named a label that exists")
	}
}

func TestDoctor_LabelsCompareIgnoringCase(t *testing.T) {
	o, f := healthy(t)
	f.EnsureLabels(ctx, []string{"Domain:Frontend"})
	writeRel(t, o.Dir, ".gitloop/config.yml", "version: \"1.0\"\ndomains:\n  frontend:\n    users: [alice]\n")
	wantSeverity(t, Doctor(ctx, o), "labels", OK)
}

func TestDoctor_RequiredCheckMissing(t *testing.T) {
	o, _ := healthy(t)
	f := gh.NewFake()
	if err := Init(ctx, o.Dir, f, testVersion); err != nil {
		t.Fatal(err)
	}
	o.Client = f
	wantSeverity(t, Doctor(ctx, o), "required check", Warning, "gitloop/audit", "main", "rulesets", "merge: auto")
}

func TestDoctor_RequiredCheckUnreadable(t *testing.T) {
	o, f := healthy(t)
	f.FailOn("IsRequiredCheck", 0, errors.New("403 admin needed"))
	findings := Doctor(ctx, o)
	wantSeverity(t, findings, "required check", Warning, "couldn't", "403 admin needed")
	if d := find(t, findings, "required check").Detail; strings.Contains(d, "isn't a required") {
		t.Errorf("claims it isn't required: %s", d)
	}
}

func TestDoctor_RequiredCheckPresent(t *testing.T) {
	o, _ := healthy(t)
	wantSeverity(t, Doctor(ctx, o), "required check", OK)
}

const orgTokenWording = "team-based domains need a GITLOOP_ORG_TOKEN secret; the default token can't read team membership; set it if you haven't"

func TestDoctor_TeamDomainWarnsAboutOrgToken(t *testing.T) {
	o, _ := healthy(t)
	writeRel(t, o.Dir, ".gitloop/config.yml", "version: \"1.0\"\ndomains:\n  data:\n    team: acme/data\n")
	findings := Doctor(ctx, o)
	wantSeverity(t, findings, "org token", Warning, orgTokenWording)
	if d := find(t, findings, "org token").Detail; strings.Contains(d, "doesn't reference") {
		t.Errorf("the generated workflow references the secret: %s", d)
	}
}

func TestDoctor_TeamDomainWorkflowNotReferencingSecret(t *testing.T) {
	o, _ := healthy(t)
	writeRel(t, o.Dir, ".gitloop/config.yml", "version: \"1.0\"\ndomains:\n  data:\n    team: acme/data\n")
	writeRel(t, o.Dir, ".github/workflows/gitloop.yml", "# GITLOOP_ORG_TOKEN\njobs:\n  audit:\n    name: gitloop/audit\n")
	wantSeverity(t, Doctor(ctx, o), "org token", Warning, orgTokenWording, "doesn't reference")
}

func TestDoctor_NoTeamDomainNoOrgTokenFinding(t *testing.T) {
	o, _ := healthy(t)
	if hasName(Doctor(ctx, o), "org token") {
		t.Error("org token finding for a repo with no team domains")
	}
}

func TestDoctor_ExecCommandPromptFileWarns(t *testing.T) {
	o, _ := healthy(t)
	writeRel(t, filepath.Dir(o.UserConfigPath), "config.yml", "runner:\n  exec_command: claude --prompt-file .gitloop/context.md\n")
	wantSeverity(t, Doctor(ctx, o), "user config", Warning, "--prompt-file", "< .gitloop/context.md")
}

func TestDoctor_UserConfigMissingWarns(t *testing.T) {
	o, _ := healthy(t)
	o.UserConfigPath = filepath.Join(t.TempDir(), "absent.yml")
	wantSeverity(t, Doctor(ctx, o), "user config", Warning, "absent.yml")
}

func TestDoctor_UserConfigInvalidIsAnError(t *testing.T) {
	o, _ := healthy(t)
	writeRel(t, filepath.Dir(o.UserConfigPath), "config.yml", "nonsense: true\n")
	wantSeverity(t, Doctor(ctx, o), "user config", Error)
}
