package decision

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/IlanEiland1/gitloop/internal/config"
	"github.com/IlanEiland1/gitloop/internal/gh"
	"github.com/IlanEiland1/gitloop/internal/gitx"
	"github.com/IlanEiland1/gitloop/internal/plan"
	"github.com/IlanEiland1/gitloop/internal/state"
)

// gitEnv is a claimed decision with a real primary checkout and bare origin.
type gitEnv struct {
	f       *gh.Fake
	repo    *config.Repo
	n       int
	primary gitx.Repo
	origin  string
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeFile(t *testing.T, dir, rel, content string) {
	t.Helper()
	p := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func newGitEnv(t *testing.T) *gitEnv {
	t.Helper()
	for k, v := range map[string]string{
		"GIT_CONFIG_GLOBAL":   "/dev/null",
		"GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME":     "Test",
		"GIT_AUTHOR_EMAIL":    "test@example.com",
		"GIT_COMMITTER_NAME":  "Test",
		"GIT_COMMITTER_EMAIL": "test@example.com",
	} {
		t.Setenv(k, v)
	}
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	dir := filepath.Join(root, "primary")
	runGit(t, root, "init", "-q", "--bare", "-b", "main", origin)
	runGit(t, root, "init", "-q", "-b", "main", dir)
	writeFile(t, dir, "README.md", "original\n")
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-q", "-m", "init")
	runGit(t, dir, "remote", "add", "origin", origin)
	runGit(t, dir, "push", "-q", "-u", "origin", "main")
	runGit(t, dir, "fetch", "-q", "origin")

	f, repo, n := fixture(t)
	f.SetActor("alice") // resolve opens its PRs as alice
	if err := Claim(ctx, f, repo, n, "alice"); err != nil {
		t.Fatal(err)
	}
	return &gitEnv{f: f, repo: repo, n: n, primary: gitx.Repo{Dir: dir}, origin: origin}
}

// stub writes an executable session script and returns config that runs it.
func stub(t *testing.T, script string) *config.User {
	t.Helper()
	p := filepath.Join(t.TempDir(), "stub.sh")
	if err := os.WriteFile(p, []byte("#!/bin/sh\nset -e\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.User{}
	cfg.Runner.SessionCommand = p
	return cfg
}

func validPlanYAML(n int, domain string) string {
	return fmt.Sprintf(`version: "1.0"
decision_id: %d
domain: %s
title: Pick a DB
status: resolved
summary: Use Postgres.
spawned_tasks:
  - key: create-schema
    domain: %s
    title: Create the schema
    allowed_paths: ["db/**"]
`, n, domain, domain)
}

// writePlanScript is a stub fragment that writes a valid plan for the fixture.
func writePlanScript(n int) string {
	return fmt.Sprintf("cat > .gitloop/plans/decision-%d.yml <<'PLAN'\n%sPLAN\n", n, validPlanYAML(n, "backend"))
}

func (e *gitEnv) session(t *testing.T, cfg *config.User) (string, string, error) {
	t.Helper()
	var out, errOut bytes.Buffer
	err := Session(ctx, e.f, e.primary, cfg, e.repo, e.n, "alice", Stdio{In: strings.NewReader(""), Out: &out, Err: &errOut})
	return out.String(), errOut.String(), err
}

func (e *gitEnv) sessionPath() string {
	return filepath.Join(e.primary.Dir, ".gitloop", "sessions", fmt.Sprintf("d%d", e.n))
}

func (e *gitEnv) assertWorktreeGone(t *testing.T) {
	t.Helper()
	if _, err := os.Lstat(e.sessionPath()); !os.IsNotExist(err) {
		t.Errorf("session worktree remains: %v", err)
	}
	if out := runGit(t, e.primary.Dir, "worktree", "list", "--porcelain"); strings.Count(out, "worktree ") != 1 {
		t.Errorf("extra worktrees registered:\n%s", out)
	}
}

func (e *gitEnv) primaryPlan() string { return filepath.Join(e.primary.Dir, plan.Path(e.n)) }

func TestSession_KeepsOnlyPlanFile(t *testing.T) {
	e := newGitEnv(t)
	head := runGit(t, e.primary.Dir, "rev-parse", "HEAD")
	originMain := runGit(t, e.origin, "rev-parse", "refs/heads/main")

	cfg := stub(t, `
echo "agent edit" >> README.md
git add README.md
git commit -q -m "rogue commit subject"
echo "more" >> README.md
echo "new" > untracked-by-agent.txt
`+writePlanScript(e.n))
	_, stderr, err := e.session(t, cfg)
	if err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(e.primaryPlan())
	if err != nil {
		t.Fatalf("plan not copied: %v", err)
	}
	if string(got) != validPlanYAML(e.n, "backend") {
		t.Errorf("plan content: %q", got)
	}
	want := "?? " + plan.Path(e.n)
	if status := runGit(t, e.primary.Dir, "status", "--porcelain", "-uall"); status != want {
		t.Errorf("primary status %q, want %q", status, want)
	}
	if got := runGit(t, e.primary.Dir, "rev-parse", "HEAD"); got != head {
		t.Errorf("primary HEAD moved to %s", got)
	}
	if got := runGit(t, e.primary.Dir, "rev-parse", "refs/heads/main"); got != head {
		t.Errorf("local main moved to %s", got)
	}
	if got := runGit(t, e.origin, "rev-parse", "refs/heads/main"); got != originMain {
		t.Errorf("origin main moved to %s", got)
	}
	for _, name := range []string{"README.md", "untracked-by-agent.txt", "rogue commit subject"} {
		if !strings.Contains(stderr, name) {
			t.Errorf("warning does not name %q:\n%s", name, stderr)
		}
	}
	for _, name := range []string{plan.Path(e.n), sessionFile} {
		if strings.Contains(stderr, "  "+name+"\n") {
			t.Errorf("%q was not discarded and should not be listed:\n%s", name, stderr)
		}
	}
	e.assertWorktreeGone(t)
}

func TestSession_NoWarningWhenOnlyPlanChanged(t *testing.T) {
	e := newGitEnv(t)
	_, stderr, err := e.session(t, stub(t, writePlanScript(e.n)))
	if err != nil {
		t.Fatal(err)
	}
	if stderr != "" {
		t.Errorf("unexpected warning: %s", stderr)
	}
}

func TestSession_WarningNamesBothSidesOfRename(t *testing.T) {
	e := newGitEnv(t)
	cfg := stub(t, `git mv README.md "re named.md"`+"\n"+writePlanScript(e.n))
	_, stderr, err := e.session(t, cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"  README.md\n", "  re named.md\n"} {
		if !strings.Contains(stderr, name) {
			t.Errorf("warning lacks %q:\n%s", name, stderr)
		}
	}
}

func TestSession_WorktreeSetup(t *testing.T) {
	e := newGitEnv(t)
	// origin moved after the primary's last fetch: the session must see it.
	other := filepath.Join(t.TempDir(), "other")
	runGit(t, filepath.Dir(other), "clone", "-q", e.origin, other)
	writeFile(t, other, "upstream.txt", "new\n")
	runGit(t, other, "add", "-A")
	runGit(t, other, "commit", "-q", "-m", "upstream")
	runGit(t, other, "push", "-q", "origin", "HEAD:main")
	upstream := runGit(t, other, "rev-parse", "HEAD")

	seen := t.TempDir()
	cfg := stub(t, fmt.Sprintf(`
pwd > %[1]s/pwd
git rev-parse HEAD > %[1]s/head
git symbolic-ref -q HEAD > %[1]s/symref || echo detached > %[1]s/symref
cp .gitloop/session.md %[1]s/session.md
test -d .gitloop/plans
read -r line
echo "got: $line"
echo "on stderr" >&2
`, seen)+writePlanScript(e.n))

	var out, errOut bytes.Buffer
	err := Session(ctx, e.f, e.primary, cfg, e.repo, e.n, "alice",
		Stdio{In: strings.NewReader("hello agent\n"), Out: &out, Err: &errOut})
	if err != nil {
		t.Fatalf("%v\n%s", err, errOut.String())
	}
	read := func(name string) string {
		data, err := os.ReadFile(filepath.Join(seen, name))
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(data))
	}
	if got, want := read("pwd"), e.sessionPath(); got != want {
		t.Errorf("cwd %s, want %s", got, want)
	}
	if got := read("head"); got != upstream {
		t.Errorf("HEAD %s, want origin/main %s", got, upstream)
	}
	if got := read("symref"); got != "detached" {
		t.Errorf("HEAD on %s, want detached", got)
	}
	brief := read("session.md")
	for _, want := range []string{"Pick a DB", "context text", plan.Path(e.n), "spawned_tasks", "allowed_paths", "decision_id: " + fmt.Sprint(e.n), "domain: backend"} {
		if !strings.Contains(brief, want) {
			t.Errorf("session.md lacks %q:\n%s", want, brief)
		}
	}
	if !strings.Contains(out.String(), "got: hello agent") {
		t.Errorf("stdin/stdout not wired: %q", out.String())
	}
	if !strings.Contains(errOut.String(), "on stderr") {
		t.Errorf("stderr not wired: %q", errOut.String())
	}
	if _, err := os.Stat(filepath.Join(e.primary.Dir, ".gitloop", "session.md")); !os.IsNotExist(err) {
		t.Errorf("session.md leaked into the primary checkout: %v", err)
	}
	if _, err := os.Stat(filepath.Join(e.primary.Dir, "upstream.txt")); !os.IsNotExist(err) {
		t.Errorf("primary checkout was updated: %v", err)
	}
}

func TestSessionBrief_ExampleIsAValidPlan(t *testing.T) {
	p, err := plan.Parse([]byte(planExample(7, "backend")))
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Validate([]string{"backend"}); err != nil {
		t.Fatal(err)
	}
	if p.DecisionID != 7 || p.Domain != "backend" {
		t.Errorf("%+v", p)
	}
}

func TestSession_RemovesWorktreeOnCommandFailure(t *testing.T) {
	e := newGitEnv(t)
	_, _, err := e.session(t, stub(t, "exit 3"))
	if err == nil || !strings.Contains(err.Error(), "exit status 3") {
		t.Fatalf("want the command's failure, got %v", err)
	}
	e.assertWorktreeGone(t)
	if _, err := os.Stat(e.primaryPlan()); !os.IsNotExist(err) {
		t.Errorf("no plan was written, but: %v", err)
	}
}

func TestSession_CommandFailureStillCopiesValidLookingPlan(t *testing.T) {
	e := newGitEnv(t)
	_, _, err := e.session(t, stub(t, writePlanScript(e.n)+"exit 3"))
	if err == nil || !strings.Contains(err.Error(), "exit status 3") {
		t.Fatalf("want the command's failure reported, got %v", err)
	}
	if _, serr := os.Stat(e.primaryPlan()); serr != nil {
		t.Errorf("plan not copied: %v", serr)
	}
	e.assertWorktreeGone(t)
}

func TestSession_CommandFailureSavesUnparseablePlanAside(t *testing.T) {
	e := newGitEnv(t)
	e.writeEarlierPlan(t)
	script := fmt.Sprintf("echo 'version: [unterminated' > .gitloop/plans/decision-%d.yml\nexit 3", e.n)
	_, _, err := e.session(t, stub(t, script))
	if err == nil || !strings.Contains(err.Error(), "exit status 3") {
		t.Fatalf("want the command's failure, got %v", err)
	}
	failed := plan.Path(e.n) + ".failed"
	if !strings.Contains(err.Error(), failed) {
		t.Errorf("error does not name %s: %v", failed, err)
	}
	got, rerr := os.ReadFile(filepath.Join(e.primary.Dir, failed))
	if rerr != nil {
		t.Fatalf("draft was lost: %v", rerr)
	}
	if string(got) != "version: [unterminated\n" {
		t.Errorf("saved draft: %q", got)
	}
	if got, _ := os.ReadFile(e.primaryPlan()); string(got) != earlierPlan {
		t.Errorf("earlier plan was overwritten: %q", got)
	}
	e.assertWorktreeGone(t)
}

const earlierPlan = "earlier good plan\n"

func (e *gitEnv) writeEarlierPlan(t *testing.T) {
	t.Helper()
	writeFile(t, e.primary.Dir, plan.Path(e.n), earlierPlan)
}

func TestSession_FailedDraftDoesNotFollowSymlinkInPrimary(t *testing.T) {
	e := newGitEnv(t)
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("untouched\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	failed := e.primaryPlan() + ".failed"
	if err := os.MkdirAll(filepath.Dir(failed), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, failed); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("echo 'version: [unterminated' > .gitloop/plans/decision-%d.yml\nexit 3", e.n)
	if _, _, err := e.session(t, stub(t, script)); err == nil {
		t.Fatal("want the command's failure")
	}
	if got, _ := os.ReadFile(victim); string(got) != "untouched\n" {
		t.Errorf("write followed the symlink: %q", got)
	}
	if fi, err := os.Lstat(failed); err != nil || !fi.Mode().IsRegular() {
		t.Errorf("draft should be a regular file: %v, %v", fi, err)
	}
}

func TestSession_CommandFailureNeverSavesSymlinkedPlan(t *testing.T) {
	e := newGitEnv(t)
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("hunter2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("ln -s %s .gitloop/plans/decision-%d.yml\nexit 3", secret, e.n)
	_, _, err := e.session(t, stub(t, script))
	if err == nil || !strings.Contains(err.Error(), "exit status 3") || !strings.Contains(err.Error(), plan.Path(e.n)) {
		t.Fatalf("want the failure and the rejection, got %v", err)
	}
	for _, p := range []string{e.primaryPlan(), e.primaryPlan() + ".failed"} {
		if _, serr := os.Lstat(p); !os.IsNotExist(serr) {
			t.Errorf("%s should not exist: %v", p, serr)
		}
	}
}

// discardedSection returns the indented lines under the "Discarded:" warning.
func discardedSection(stderr string) string {
	_, rest, ok := strings.Cut(stderr, "Discarded:\n")
	if !ok {
		return ""
	}
	var lines []string
	for line := range strings.Lines(rest) {
		if !strings.HasPrefix(line, "  ") {
			break
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "")
}

func TestSession_RestoresBaseBranchAgentCommittedTo(t *testing.T) {
	e := newGitEnv(t)
	// A local-only commit on main must neither be lost nor reported as discarded.
	writeFile(t, e.primary.Dir, "local.txt", "unpushed\n")
	runGit(t, e.primary.Dir, "add", "-A")
	runGit(t, e.primary.Dir, "commit", "-q", "-m", "developer unpushed work")
	mainBefore := runGit(t, e.primary.Dir, "rev-parse", "refs/heads/main")
	runGit(t, e.primary.Dir, "checkout", "-q", "-b", "feature")

	cfg := stub(t, `
git checkout -q main
echo "agent edit" >> README.md
git add README.md
git commit -q -m "agent commit on main"
`+writePlanScript(e.n))
	_, stderr, err := e.session(t, cfg)
	if err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	if got := runGit(t, e.primary.Dir, "rev-parse", "refs/heads/main"); got != mainBefore {
		t.Errorf("local main at %s, want restored to %s", got, mainBefore)
	}
	if !strings.Contains(stderr, "restored refs/heads/main") {
		t.Errorf("should say main was restored:\n%s", stderr)
	}
	discarded := discardedSection(stderr)
	if !strings.Contains(discarded, "agent commit on main") || !strings.Contains(discarded, "  README.md\n") {
		t.Errorf("the restored-away commit is really discarded and should be listed:\n%s", stderr)
	}
	if strings.Contains(stderr, "developer unpushed work") {
		t.Errorf("a pre-existing commit was reported as discarded:\n%s", stderr)
	}
	if strings.Contains(stderr, "NOT discarded") {
		t.Errorf("nothing was left behind:\n%s", stderr)
	}
	if status := runGit(t, e.primary.Dir, "status", "--porcelain", "-uall"); status != "?? "+plan.Path(e.n) {
		t.Errorf("primary status %q", status)
	}
	if got := runGit(t, e.primary.Dir, "symbolic-ref", "HEAD"); got != "refs/heads/feature" {
		t.Errorf("primary on %s", got)
	}
	e.assertWorktreeGone(t)
}

func TestSession_RestoresBaseMovedWithoutCheckout(t *testing.T) {
	e := newGitEnv(t)
	mainBefore := runGit(t, e.primary.Dir, "rev-parse", "refs/heads/main")
	runGit(t, e.primary.Dir, "checkout", "-q", "-b", "feature")
	cfg := stub(t, `
echo x >> README.md
git add README.md
git commit -q -m "pointed main at this"
git update-ref refs/heads/main HEAD
git checkout -q --detach HEAD~1
`+writePlanScript(e.n))
	_, stderr, err := e.session(t, cfg)
	if err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	if got := runGit(t, e.primary.Dir, "rev-parse", "refs/heads/main"); got != mainBefore {
		t.Errorf("local main at %s, want %s", got, mainBefore)
	}
	if !strings.Contains(discardedSection(stderr), "pointed main at this") {
		t.Errorf("commit only reachable from the restored ref should be listed:\n%s", stderr)
	}
}

func TestSession_BaseCheckedOutInPrimaryIsLeftAlone(t *testing.T) {
	e := newGitEnv(t)
	// The primary is on main, so a moved main may be the developer's own commit
	// from another terminal, and resetting it would make their files look staged.
	cfg := stub(t, `
echo x >> README.md
git add README.md
git commit -q -m "landed on main"
git update-ref refs/heads/main HEAD
`+writePlanScript(e.n))
	_, stderr, err := e.session(t, cfg)
	if err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	if got := runGit(t, e.primary.Dir, "log", "-1", "--format=%s", "refs/heads/main"); got != "landed on main" {
		t.Errorf("main was changed: tip %q", got)
	}
	if !strings.Contains(stderr, "refs/heads/main") || !strings.Contains(stderr, "NOT discarded") {
		t.Errorf("should name main as left alone:\n%s", stderr)
	}
	if strings.Contains(discardedSection(stderr), "landed on main") {
		t.Errorf("commit on a surviving ref listed as discarded:\n%s", stderr)
	}
}

func TestSession_OtherRefsAreNamedAndLeftAlone(t *testing.T) {
	e := newGitEnv(t)
	runGit(t, e.primary.Dir, "branch", "existing")
	runGit(t, e.primary.Dir, "tag", "doomed")
	cfg := stub(t, `
git checkout -q -b agent-branch
echo kept >> kept-file.txt
git add kept-file.txt
git commit -q -m "kept on agent branch"
git tag agent-tag
git branch -f existing HEAD
git tag -d doomed
echo y >> uncommitted.txt
`+writePlanScript(e.n))
	_, stderr, err := e.session(t, cfg)
	if err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	sha := runGit(t, e.primary.Dir, "rev-parse", "refs/heads/agent-branch")
	if got := runGit(t, e.primary.Dir, "log", "-1", "--format=%s", sha); got != "kept on agent branch" {
		t.Errorf("agent branch tip %q", got)
	}
	if got := runGit(t, e.primary.Dir, "rev-parse", "refs/heads/existing"); got != sha {
		t.Errorf("existing was changed to %s", got)
	}
	if got := runGit(t, e.primary.Dir, "rev-parse", "refs/tags/agent-tag"); got != sha {
		t.Errorf("agent-tag at %s", got)
	}
	if !strings.Contains(stderr, "NOT discarded") {
		t.Errorf("no not-discarded warning:\n%s", stderr)
	}
	for _, ref := range []string{"refs/heads/agent-branch", "refs/heads/existing", "refs/tags/agent-tag", "refs/tags/doomed"} {
		if !strings.Contains(stderr, ref) {
			t.Errorf("warning does not name %s:\n%s", ref, stderr)
		}
	}
	discarded := discardedSection(stderr)
	for _, kept := range []string{"kept on agent branch", "kept-file.txt"} {
		if strings.Contains(discarded, kept) {
			t.Errorf("%q survives on a ref but is listed as discarded:\n%s", kept, stderr)
		}
	}
	if !strings.Contains(discarded, "  uncommitted.txt\n") {
		t.Errorf("uncommitted work is discarded and should be listed:\n%s", stderr)
	}
	e.assertWorktreeGone(t)
}

func TestSession_RefsCheckedEvenWhenWorktreeIsBroken(t *testing.T) {
	e := newGitEnv(t)
	mainBefore := runGit(t, e.primary.Dir, "rev-parse", "refs/heads/main")
	runGit(t, e.primary.Dir, "checkout", "-q", "-b", "feature")
	cfg := stub(t, `
git checkout -q main
echo x >> README.md
git add README.md
git commit -q -m "on main"
`+writePlanScript(e.n)+"rm .git")
	_, stderr, err := e.session(t, cfg)
	if err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	if got := runGit(t, e.primary.Dir, "rev-parse", "refs/heads/main"); got != mainBefore {
		t.Errorf("local main at %s, want %s", got, mainBefore)
	}
	e.assertWorktreeGone(t)
}

func TestSession_SuccessWithoutPlanIsError(t *testing.T) {
	e := newGitEnv(t)
	_, _, err := e.session(t, stub(t, "true"))
	if err == nil || !strings.Contains(err.Error(), plan.Path(e.n)) {
		t.Fatalf("want an error naming the plan path, got %v", err)
	}
	e.assertWorktreeGone(t)
}

func TestSession_RejectsSymlinkedPlan(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("hunter2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outsideDir := t.TempDir()

	cases := map[string]func(n int) string{
		"plan file": func(n int) string {
			return fmt.Sprintf("ln -s %s .gitloop/plans/decision-%d.yml", secret, n)
		},
		"parent directory": func(n int) string {
			return fmt.Sprintf("echo hunter2 > %s/decision-%d.yml\nrm -r .gitloop/plans\nln -s %s .gitloop/plans", outsideDir, n, outsideDir)
		},
		"fifo": func(n int) string {
			return fmt.Sprintf("mkfifo .gitloop/plans/decision-%d.yml", n)
		},
	}
	for name, script := range cases {
		t.Run(name, func(t *testing.T) {
			e := newGitEnv(t)
			_, _, err := e.session(t, stub(t, script(e.n)))
			if err == nil || !strings.Contains(err.Error(), plan.Path(e.n)) {
				t.Fatalf("want a rejection naming the plan path, got %v", err)
			}
			if _, serr := os.Lstat(e.primaryPlan()); !os.IsNotExist(serr) {
				t.Errorf("rejected plan reached the primary checkout: %v", serr)
			}
			e.assertWorktreeGone(t)
		})
	}
}

func TestSession_PlanWriteDoesNotFollowSymlinkInPrimary(t *testing.T) {
	e := newGitEnv(t)
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("untouched\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(e.primaryPlan()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, e.primaryPlan()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.session(t, stub(t, writePlanScript(e.n))); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(victim); string(got) != "untouched\n" {
		t.Errorf("write followed the symlink: %q", got)
	}
	if fi, err := os.Lstat(e.primaryPlan()); err != nil || !fi.Mode().IsRegular() {
		t.Errorf("plan should be a regular file: %v, %v", fi, err)
	}
}

func TestSession_RequiresClaimByCaller(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	cases := map[string]func(t *testing.T, e *gitEnv){
		"other assignee": func(t *testing.T, e *gitEnv) {
			if err := e.f.SetAssignees(ctx, e.n, []string{"bob"}); err != nil {
				t.Fatal(err)
			}
		},
		"unassigned": func(t *testing.T, e *gitEnv) {
			if err := e.f.SetAssignees(ctx, e.n, nil); err != nil {
				t.Fatal(err)
			}
		},
		"not in progress": func(t *testing.T, e *gitEnv) {
			if err := e.f.EditLabels(ctx, e.n, []string{state.StatusOpen}, []string{state.StatusInProgress}); err != nil {
				t.Fatal(err)
			}
		},
		"closed": func(t *testing.T, e *gitEnv) {
			if err := e.f.CloseIssue(ctx, e.n, "not_planned"); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, spoil := range cases {
		t.Run(name, func(t *testing.T) {
			e := newGitEnv(t)
			spoil(t, e)
			_, _, err := e.session(t, stub(t, "touch "+marker))
			if err == nil {
				t.Fatal("want error")
			}
			if _, serr := os.Stat(marker); !os.IsNotExist(serr) {
				t.Error("session command ran without a valid claim")
			}
			e.assertWorktreeGone(t)
		})
	}
}

func TestSession_NotADecision(t *testing.T) {
	e := newGitEnv(t)
	iss, err := e.f.CreateIssue(ctx, gh.NewIssue{Title: "a task", Labels: []string{state.LabelTask}})
	if err != nil {
		t.Fatal(err)
	}
	e.n = iss.Number
	if _, _, err := e.session(t, stub(t, "true")); err == nil || !strings.Contains(err.Error(), "not a decision") {
		t.Fatalf("got %v", err)
	}
}

type panicWriter struct{}

func (panicWriter) Write([]byte) (int, error) { panic("boom") }

func TestSession_RemovesWorktreeOnPanic(t *testing.T) {
	e := newGitEnv(t)
	// The discard warning goes to Err from Session's own goroutine, so this
	// panics after the command ran, with the worktree still in place.
	cfg := stub(t, "echo x >> README.md\n"+writePlanScript(e.n))
	func() {
		defer func() {
			if recover() == nil {
				t.Error("expected the panic to propagate")
			}
		}()
		_ = Session(ctx, e.f, e.primary, cfg, e.repo, e.n, "alice",
			Stdio{In: strings.NewReader(""), Out: &bytes.Buffer{}, Err: panicWriter{}})
	}()
	e.assertWorktreeGone(t)
}

func TestSession_SurvivesInterruptAndCleansUp(t *testing.T) {
	e := newGitEnv(t)
	// A terminal sends ^C to gitloop as well as the agent. The agent decides
	// what ^C means; gitloop has to stay alive to clean up. This test process
	// stands in for gitloop, so an unhandled SIGINT would kill the whole run.
	cfg := stub(t, fmt.Sprintf("%skill -INT %d\nsleep 0.2", writePlanScript(e.n), os.Getpid()))
	if _, _, err := e.session(t, cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(e.primaryPlan()); err != nil {
		t.Errorf("plan not copied: %v", err)
	}
	e.assertWorktreeGone(t)
}

func TestSession_CancelledContextStillCleansUp(t *testing.T) {
	e := newGitEnv(t)
	cctx, cancel := context.WithCancel(ctx)
	cfg := stub(t, "echo started\nexec sleep 30")
	var out bytes.Buffer
	w := cancelOnWrite{w: &out, cancel: cancel}
	err := Session(cctx, e.f, e.primary, cfg, e.repo, e.n, "alice",
		Stdio{In: strings.NewReader(""), Out: w, Err: &bytes.Buffer{}})
	if err == nil {
		t.Fatal("want error")
	}
	e.assertWorktreeGone(t)
}

type cancelOnWrite struct {
	w      *bytes.Buffer
	cancel context.CancelFunc
}

func (c cancelOnWrite) Write(p []byte) (int, error) {
	c.cancel()
	return c.w.Write(p)
}

func TestSession_ReplacesStaleWorktree(t *testing.T) {
	e := newGitEnv(t)
	rel := filepath.Join(".gitloop", "sessions", fmt.Sprintf("d%d", e.n))
	if err := e.primary.WorktreeAddDetached(ctx, rel, "origin/main"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, e.sessionPath(), "from-crash.txt", "x\n")
	if _, _, err := e.session(t, stub(t, "test ! -e from-crash.txt\n"+writePlanScript(e.n))); err != nil {
		t.Fatal(err)
	}
	e.assertWorktreeGone(t)
}

func TestSession_CleansUpWhenAgentBreaksWorktree(t *testing.T) {
	e := newGitEnv(t)
	_, stderr, err := e.session(t, stub(t, writePlanScript(e.n)+"rm .git"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr, "could not list") {
		t.Errorf("should warn that discards can't be listed: %q", stderr)
	}
	if _, serr := os.Stat(e.primaryPlan()); serr != nil {
		t.Errorf("plan not copied: %v", serr)
	}
	e.assertWorktreeGone(t)
}
