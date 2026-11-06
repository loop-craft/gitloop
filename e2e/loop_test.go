// Package e2e runs the core loop across every package: gh.Fake stands in for the
// GitHub API, while commits, pushes, worktrees and merges are real git against a
// bare origin, and agents are shell scripts.
//
// The CLI's own wiring isn't covered, because it builds a real GitHub client. Each
// step here calls what its command calls, against a clone of its own, as separate
// developers and CI would.
package e2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/IlanEiland1/gitloop/internal/audit"
	"github.com/IlanEiland1/gitloop/internal/config"
	"github.com/IlanEiland1/gitloop/internal/decision"
	"github.com/IlanEiland1/gitloop/internal/gh"
	"github.com/IlanEiland1/gitloop/internal/gitx"
	"github.com/IlanEiland1/gitloop/internal/initcmd"
	"github.com/IlanEiland1/gitloop/internal/plan"
	"github.com/IlanEiland1/gitloop/internal/runner"
	"github.com/IlanEiland1/gitloop/internal/spawn"
	"github.com/IlanEiland1/gitloop/internal/state"
)

const (
	decisionID = 42
	base       = "main"
	ciActor    = "github-actions[bot]"

	patternKey = "onboarding-visual-pattern"
	storageKey = "onboarding-state-storage"
	shellKey   = "onboarding-route-shell"
	flagKey    = "onboarding-feature-flag"

	shellFile   = "apps/web/src/routes/onboarding/index.ts"
	stepperFile = "packages/ui/src/components/stepper/stepper.ts"
	flagFile    = "infra/flags/enable_new_onboarding.tf"
	schemaFile  = "db/onboarding.sql"
	roguePath   = "apps/api/secrets.go"
)

var ctx = context.Background()

const repoConfig = `version: "1.0"
base_branch: main
domains:
  product:
    users: [alice]
  frontend:
    users: [bob]
  devops:
    users: [carol]
  design:
    users: [dana]
  backend:
    team: acme/backend-leads
`

// onboardingPlan is the spec's section 4.2 example in the new schema. The feature
// flag waits for both the route shell and the state storage decision.
const onboardingPlan = `version: "1.0"
decision_id: 42
domain: "product"
title: "Multi-Tenant User Onboarding Flow"
status: "resolved"

summary: |
  Implement a 3-step progressive onboarding sequence. The initial route will collect
  workspace configurations, followed by an asynchronous team invite step.

architectural_contract: "specs/onboarding-contract.json"

delegated_decisions:
  - key: "onboarding-visual-pattern"
    domain: "design"
    title: "Onboarding Visual Pattern: Modal vs Dedicated View"
    context: "Product approved 3-step flow. Need layout tokens and responsive mobile specs."
    assigned_team: "design-leads"

  - key: "onboarding-state-storage"
    domain: "backend"
    title: "Onboarding State Storage Engine"
    context: "Determine whether state is held in user session flags or a dedicated onboarding entity."
    assigned_team: "backend-leads"

spawned_tasks:
  - key: "onboarding-route-shell"
    domain: "frontend"
    title: "Scaffold onboarding route shell and state machine"
    allowed_paths:
      - "apps/web/src/routes/onboarding/**"
      - "packages/ui/src/components/stepper/**"
    checks:
      - "test -f apps/web/src/routes/onboarding/index.ts"
    criteria:
      - "Route /onboarding renders without console errors"

  - key: "onboarding-feature-flag"
    domain: "devops"
    title: "Configure feature flag 'enable_new_onboarding' across staging environments"
    allowed_paths:
      - "infra/flags/**"
    checks:
      - "test -f infra/flags/enable_new_onboarding.tf"
    depends_on:
      - "onboarding-route-shell"
      - "onboarding-state-storage"
    merge: auto
`

// run runs git in dir and returns its exact stdout. The errors of a command that
// fails name it, since this also runs on worker goroutines, which can't t.Fatal.
func run(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %v in %s: %w: %s", args, dir, err, stderr.String())
	}
	return stdout.String(), nil
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := run(dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(out)
}

func writeFile(t *testing.T, name, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

// hub is GitHub as gitloop sees it: the Fake's API over the bare origin's real
// contents. Nothing is seeded by hand. What the API reports about a branch, a PR's
// files or the base branch's history is read out of origin.
type hub struct {
	*gh.Fake
	origin    string
	basePaths map[string]bool
}

var _ gh.Client = (*hub)(nil)

func (h *hub) rev(ref string) (string, error) {
	out, err := run(h.origin, "rev-parse", "--verify", ref+"^{commit}")
	return strings.TrimSpace(out), err
}

// treeEntry is one file of a tree. mode 120000 is a symlink.
type treeEntry struct{ mode, path string }

func (h *hub) tree(sha string) ([]treeEntry, error) {
	out, err := run(h.origin, "ls-tree", "-r", "-z", sha)
	if err != nil {
		return nil, err
	}
	var entries []treeEntry
	for record := range strings.SplitSeq(strings.TrimSuffix(out, "\x00"), "\x00") {
		meta, p, ok := strings.Cut(record, "\t")
		mode, _, _ := strings.Cut(meta, " ")
		if !ok {
			return nil, fmt.Errorf("unexpected ls-tree record %q", record)
		}
		entries = append(entries, treeEntry{mode, p})
	}
	return entries, nil
}

// publishTree makes the commit's files readable through the API under ref.
func (h *hub) publishTree(ref, sha string) ([]treeEntry, error) {
	entries, err := h.tree(sha)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.mode == "120000" {
			h.SetSymlink(ref, e.path)
			continue
		}
		content, err := run(h.origin, "cat-file", "blob", sha+":"+e.path)
		if err != nil {
			return nil, err
		}
		h.SetFile(ref, e.path, []byte(content))
	}
	return entries, nil
}

// syncPR makes the API's view of PR n match its head branch on origin: the head
// SHA, the files at it, and the files GitHub would list as changed.
func (h *hub) syncPR(pr gh.PR) error {
	sha, err := h.rev("refs/heads/" + pr.Head)
	if err != nil {
		return err
	}
	h.SetBranch(pr.Head, sha)
	if _, err := h.publishTree(sha, sha); err != nil {
		return err
	}
	out, err := run(h.origin, "diff", "--name-status", "-z", "--find-renames", "refs/heads/"+pr.Base+"..."+sha, "--")
	if err != nil {
		return err
	}
	files, err := parseNameStatus(out)
	if err != nil {
		return err
	}
	h.SetPRFiles(pr.Number, files)
	return nil
}

func parseNameStatus(out string) ([]plan.ChangedFile, error) {
	var files []plan.ChangedFile
	fields := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	for i := 0; i < len(fields) && out != ""; i += 2 {
		if i+1 >= len(fields) {
			return nil, fmt.Errorf("unexpected diff output %q", out)
		}
		if strings.HasPrefix(fields[i], "R") {
			if i+2 >= len(fields) {
				return nil, fmt.Errorf("unexpected diff output %q", out)
			}
			files = append(files, plan.ChangedFile{Path: fields[i+2], PreviousPath: fields[i+1]})
			i++
			continue
		}
		files = append(files, plan.ChangedFile{Path: fields[i+1]})
	}
	return files, nil
}

// CreatePR is what the code under test calls after pushing. Like GitHub, it finds
// the head on the remote, and refuses a branch that isn't there.
func (h *hub) CreatePR(ctx context.Context, in gh.NewPR) (gh.PR, error) {
	sha, err := h.rev("refs/heads/" + in.Head)
	if err != nil {
		return gh.PR{}, fmt.Errorf("hub: create PR: %w", err)
	}
	h.SetBranch(in.Head, sha)
	pr, err := h.Fake.CreatePR(ctx, in)
	if err != nil {
		return gh.PR{}, err
	}
	return pr, h.syncPR(pr)
}

// syncBase makes the API's view of the base branch match origin: its head, its
// files, and each file's last commit, by git's own reckoning.
func (h *hub) syncBase() error {
	sha, err := h.rev("refs/heads/" + base)
	if err != nil {
		return err
	}
	h.SetBranch(base, sha)
	entries, err := h.publishTree(base, sha)
	if err != nil {
		return err
	}
	current := map[string]bool{}
	for _, e := range entries {
		current[e.path] = true
		last, err := run(h.origin, "log", "-1", "--format=%H", sha, "--", e.path)
		if err != nil {
			return err
		}
		h.SetLastCommit(base, e.path, strings.TrimSpace(last))
	}
	for p := range h.basePaths {
		if !current[p] {
			return fmt.Errorf("hub: %s was deleted from %s, and the Fake can't unset a file", p, base)
		}
	}
	h.basePaths = current
	return nil
}

// applyMerge lands a merged PR on origin as a real merge commit, as GitHub's merge
// button does, and records every commit it brought in as belonging to that PR.
func (h *hub) applyMerge(pr gh.PR) error {
	before, err := h.rev("refs/heads/" + pr.Base)
	if err != nil {
		return err
	}
	head, err := h.rev("refs/heads/" + pr.Head)
	if err != nil {
		return err
	}
	tree, err := run(h.origin, "merge-tree", "--write-tree", before, head)
	if err != nil {
		return fmt.Errorf("hub: PR #%d conflicts with %s: %w", pr.Number, pr.Base, err)
	}
	merge, err := run(h.origin, "commit-tree", strings.TrimSpace(tree), "-p", before, "-p", head, "-m", fmt.Sprintf("Merge pull request #%d", pr.Number))
	if err != nil {
		return err
	}
	merge = strings.TrimSpace(merge)
	if _, err := run(h.origin, "update-ref", "refs/heads/"+pr.Base, merge, before); err != nil {
		return err
	}
	commits, err := run(h.origin, "rev-list", before+".."+merge)
	if err != nil {
		return err
	}
	for sha := range strings.Lines(commits) {
		h.SetCommitPR(strings.TrimSpace(sha), pr.Number)
	}
	return h.syncBase()
}

// dev is one developer's machine: a clone of origin, a user config file, and the
// scripts their config runs as the session command and the agent.
type dev struct {
	login, domain string
	git           gitx.Repo
	configPath    string
	cfg           *config.User
	sessionScript string
	agentScript   string
}

// loop is one repository with its developers.
type loop struct {
	t        *testing.T
	root     string
	hub      *hub
	agentLog string

	alice, bob, carol, erin *dev

	// Set by planMerged.
	shell, flag, pattern, storage gh.Issue
}

func newLoop(t *testing.T) *loop {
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
	git(t, root, "init", "-q", "--bare", "-b", base, origin)

	h := &hub{Fake: gh.NewFake(), origin: origin}
	h.OnMerge = func(pr gh.PR) {
		if err := h.applyMerge(pr); err != nil {
			t.Fatal(err)
		}
	}
	h.AddTeamMember("acme", "backend-leads", "erin")
	h.SetRequiredCheck(base, "gitloop/audit")

	// What a lead does once: gitloop init with the domains filled in, then commit.
	seed := filepath.Join(root, "seed")
	git(t, root, "init", "-q", "-b", base, seed)
	writeFile(t, filepath.Join(seed, "README.md"), "app\n", 0o644)
	writeFile(t, filepath.Join(seed, ".gitloop", "config.yml"), repoConfig, 0o644)
	if err := initcmd.Init(ctx, seed, h, "v1.2.3"); err != nil {
		t.Fatal(err)
	}
	git(t, seed, "add", "-A")
	git(t, seed, "commit", "-q", "-m", "init")
	git(t, seed, "remote", "add", "origin", origin)
	git(t, seed, "push", "-q", "origin", base)
	if err := h.syncBase(); err != nil {
		t.Fatal(err)
	}

	l := &loop{t: t, root: root, hub: h, agentLog: filepath.Join(root, "agent.log")}
	l.alice = l.newDev("alice", "product")
	l.bob = l.newDev("bob", "frontend")
	l.carol = l.newDev("carol", "devops")
	l.erin = l.newDev("erin", "backend")

	for _, f := range initcmd.Doctor(ctx, initcmd.DoctorOptions{Dir: l.alice.git.Dir, UserConfigPath: l.alice.configPath, Client: h}) {
		if f.Severity == initcmd.Error {
			t.Fatalf("gitloop doctor after init: %s: %s", f.Name, f.Detail)
		}
	}
	h.SetNextNumber(decisionID)
	return l
}

func (l *loop) newDev(login, domain string) *dev {
	l.t.Helper()
	home := filepath.Join(l.root, "home-"+login)
	checkout := filepath.Join(l.root, "clone-"+login)
	git(l.t, l.root, "clone", "-q", l.hub.origin, checkout)
	d := &dev{
		login:         login,
		domain:        domain,
		git:           gitx.Repo{Dir: checkout},
		configPath:    filepath.Join(home, ".gitloop", "config.yml"),
		sessionScript: filepath.Join(home, "session.sh"),
		agentScript:   filepath.Join(home, "agent.sh"),
	}
	writeFile(l.t, d.configPath, fmt.Sprintf(`identity:
  domain: %s
  github_handle: %s
runner:
  concurrency: 2
  exec_command: %s
  session_command: %s
  task_timeout: 1m
`, domain, login, d.agentScript, d.sessionScript), 0o644)
	cfg, err := config.LoadUser(d.configPath)
	if err != nil {
		l.t.Fatal(err)
	}
	d.cfg = cfg
	return d
}

// repo reads the repo config from this developer's checkout, as the CLI does.
func (l *loop) repo(d *dev) *config.Repo {
	l.t.Helper()
	data, err := d.git.ReadRegularFile(".gitloop/config.yml")
	if err != nil {
		l.t.Fatal(err)
	}
	repo, err := config.ParseRepo(data)
	if err != nil {
		l.t.Fatal(err)
	}
	return repo
}

func (l *loop) script(name, body string) {
	l.t.Helper()
	writeFile(l.t, name, "#!/bin/sh\nset -eu\n"+body+"\n", 0o755)
}

// setAgent gives d an agent that records the branch it ran on, then runs body.
func (l *loop) setAgent(d *dev, body string) {
	l.t.Helper()
	l.script(d.agentScript, fmt.Sprintf("git symbolic-ref --short HEAD >> %q\n%s", l.agentLog, body))
}

// branchesRun returns the branches agents have run on, in order.
func (l *loop) branchesRun() []string {
	l.t.Helper()
	data, err := os.ReadFile(l.agentLog)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		l.t.Fatal(err)
	}
	return strings.Fields(string(data))
}

// deliberate runs d's claim and session for decision n, with a stub that writes
// planYAML and also leaves a stray file, which the session must discard.
func (l *loop) deliberate(d *dev, n int, planYAML string) {
	l.t.Helper()
	if err := decision.Claim(ctx, l.hub, l.repo(d), n, d.login); err != nil {
		l.t.Fatal(err)
	}
	l.script(d.sessionScript, fmt.Sprintf("test -f .gitloop/session.md\necho stray > stray.txt\ncat > %s <<'PLAN'\n%sPLAN", plan.Path(n), planYAML))
	var out, errOut bytes.Buffer
	err := decision.Session(ctx, l.hub, d.git, d.cfg, l.repo(d), n, d.login, decision.Stdio{In: strings.NewReader(""), Out: &out, Err: &errOut})
	if err != nil {
		l.t.Fatalf("session: %v\n%s", err, errOut.String())
	}
	if _, err := os.Stat(filepath.Join(d.git.Dir, "stray.txt")); !errors.Is(err, os.ErrNotExist) {
		l.t.Errorf("the session's stray file reached the primary checkout: %v", err)
	}
	if !strings.Contains(errOut.String(), "stray.txt") {
		l.t.Errorf("no warning that stray.txt was discarded:\n%s", errOut.String())
	}
}

// resolve opens the plan PR as d and checks the shape of what it opened.
func (l *loop) resolve(d *dev, n int) gh.PR {
	l.t.Helper()
	l.hub.SetActor(d.login)
	var out bytes.Buffer
	number, err := decision.Resolve(ctx, l.hub, d.git, l.repo(d), n, d.login, &out)
	if err != nil {
		l.t.Fatal(err)
	}
	pr := l.pr(number)
	if !strings.Contains(out.String(), plan.Branch(n)) || !strings.Contains(out.String(), fmt.Sprintf("#%d", number)) {
		l.t.Errorf("resolve did not name its branch and PR:\n%s", out.String())
	}
	if pr.Author != d.login || pr.Head != plan.Branch(n) || pr.Base != base {
		l.t.Fatalf("plan PR %+v, want author %s, head %s, base %s", pr, d.login, plan.Branch(n), base)
	}
	return pr
}

func (l *loop) pr(n int) gh.PR {
	l.t.Helper()
	pr, err := l.hub.GetPR(ctx, n)
	if err != nil {
		l.t.Fatal(err)
	}
	return pr
}

func (l *loop) issue(n int) gh.Issue {
	l.t.Helper()
	iss, err := l.hub.GetIssue(ctx, n)
	if err != nil {
		l.t.Fatal(err)
	}
	return iss
}

// audit runs the real audit over what is on origin at this moment.
func (l *loop) audit(n int) audit.Report {
	l.t.Helper()
	if err := l.hub.syncPR(l.pr(n)); err != nil {
		l.t.Fatal(err)
	}
	report, err := audit.Run(ctx, l.hub, n)
	if err != nil {
		l.t.Fatalf("audit of PR #%d has no verdict: %v", n, err)
	}
	return report
}

// mergeAfterAudit is the gate: PR n merges only on a passing audit of the expected
// kind, since a skipped PR also counts as passed. It returns the base branch's
// commit from before the merge, which CI hands to spawn as event.before.
func (l *loop) mergeAfterAudit(n int, kind string) string {
	l.t.Helper()
	report := l.audit(n)
	if !report.Passed() || report.Kind != kind {
		l.t.Fatalf("PR #%d: want a passing %s audit:\n%s", n, kind, report)
	}
	before := git(l.t, l.hub.origin, "rev-parse", "refs/heads/"+base)
	if err := l.hub.MergePR(n); err != nil {
		l.t.Fatal(err)
	}
	return before
}

// assertCheck asserts one named check's verdict and that its detail contains each
// of the given strings.
func assertCheck(t *testing.T, r audit.Report, name string, passed bool, details ...string) {
	t.Helper()
	i := slices.IndexFunc(r.Checks, func(c audit.Check) bool { return c.Name == name })
	if i < 0 {
		t.Errorf("no %s check in:\n%s", name, r)
		return
	}
	if r.Checks[i].Passed != passed {
		t.Errorf("%s passed = %v, want %v:\n%s", name, r.Checks[i].Passed, passed, r)
	}
	for _, d := range details {
		if !strings.Contains(r.Checks[i].Detail, d) {
			t.Errorf("%s detail %q does not mention %q", name, r.Checks[i].Detail, d)
		}
	}
}

// ciSpawn is the workflow's spawn job: a fresh checkout of the merged base branch,
// then every plan changed since before, read from that checkout.
func (l *loop) ciSpawn(before string) (spawn.Result, error) {
	l.t.Helper()
	l.hub.SetActor(ciActor)
	dir := l.t.TempDir()
	git(l.t, l.root, "clone", "-q", "--branch", base, l.hub.origin, dir)
	checkout := gitx.Repo{Dir: dir}
	data, err := checkout.ReadRegularFile(".gitloop/config.yml")
	if err != nil {
		l.t.Fatal(err)
	}
	repo, err := config.ParseRepo(data)
	if err != nil {
		l.t.Fatal(err)
	}
	changed, err := checkout.DiffNames(ctx, before)
	if err != nil {
		l.t.Fatal(err)
	}
	var total spawn.Result
	var errs []error
	for _, f := range changed {
		if path.Dir(f.Path) != ".gitloop/plans" || !strings.HasSuffix(f.Path, ".yml") {
			continue
		}
		content, err := checkout.ReadRegularFile(f.Path)
		if err != nil {
			l.t.Fatal(err)
		}
		res, err := spawn.RunFile(ctx, l.hub, repo, f.Path, content, repo.BaseBranch)
		total.Created = append(total.Created, res.Created...)
		total.Existing = append(total.Existing, res.Existing...)
		errs = append(errs, err)
	}
	return total, errors.Join(errs...)
}

// tick is `gitloop start --once` for d: recover, poll once, wait for the workers.
// It returns the runner's log.
func (l *loop) tick(d *dev) string {
	l.t.Helper()
	l.hub.SetActor(d.login)
	var out bytes.Buffer
	p := &runner.Pool{
		Client: l.hub,
		Git:    d.git,
		Cfg:    d.cfg.Runner,
		Repo:   l.repo(d),
		Login:  d.login,
		Domain: d.domain,
		Out:    &out,
	}
	if err := p.Recover(ctx); err != nil {
		l.t.Fatalf("%s: recover: %v", d.login, err)
	}
	err := p.Tick(ctx)
	p.Wait()
	if err != nil {
		l.t.Fatalf("%s: tick: %v\n%s", d.login, err, out.String())
	}
	return out.String()
}

// spawned finds the issue a plan created for key, by its metadata.
func (l *loop) spawned(label string, n int, key string) gh.Issue {
	l.t.Helper()
	issues, err := l.hub.ListIssues(ctx, []string{label}, "all")
	if err != nil {
		l.t.Fatal(err)
	}
	for _, iss := range issues {
		m, ok := state.ParseMeta(iss.Body)
		if ok && m.Key == key && (m.Decision == n || m.Parent == n) {
			return iss
		}
	}
	l.t.Fatalf("no %s issue with key %q from decision #%d", label, key, n)
	return gh.Issue{}
}

// assertStatus asserts n's only status label, showing its comments if it is wrong.
func (l *loop) assertStatus(n int, want string) {
	l.t.Helper()
	iss := l.issue(n)
	var got []string
	for _, label := range iss.Labels {
		if strings.HasPrefix(label, "status:") {
			got = append(got, label)
		}
	}
	if !slices.Equal(got, []string{want}) {
		l.t.Errorf("#%d status labels %v, want only %s; comments:\n%s", n, got, want, strings.Join(l.hub.Comments(n), "\n---\n"))
	}
}

func (l *loop) assertClosed(n int, reason string) {
	l.t.Helper()
	if iss := l.issue(n); iss.State != "closed" || iss.StateReason != reason {
		l.t.Errorf("#%d is %s (%q), want closed (%q)", n, iss.State, iss.StateReason, reason)
	}
}

func (l *loop) assertOpen(n int) {
	l.t.Helper()
	if iss := l.issue(n); iss.State != "open" {
		l.t.Errorf("#%d is %s (%q), want open", n, iss.State, iss.StateReason)
	}
}

// assertOnBase asserts what origin's base branch really holds at file.
func (l *loop) assertOnBase(file, want string) {
	l.t.Helper()
	got, err := run(l.hub.origin, "show", "refs/heads/"+base+":"+file)
	if err != nil {
		l.t.Errorf("%s is not on %s: %v", file, base, err)
		return
	}
	if got != want {
		l.t.Errorf("%s on %s = %q, want %q", file, base, got, want)
	}
}

func (l *loop) assertNotOnBase(file string) {
	l.t.Helper()
	if _, err := run(l.hub.origin, "cat-file", "-e", "refs/heads/"+base+":"+file); err == nil {
		l.t.Errorf("%s is on %s", file, base)
	}
}

// taskPR returns the open PR for task iss, by the branch the pipeline names.
func (l *loop) taskPR(decisionNumber int, iss gh.Issue) gh.PR {
	l.t.Helper()
	branch := runner.BranchName(decisionNumber, iss.Number, iss.Title)
	pr, err := l.hub.FindPRByHead(ctx, branch)
	if err != nil {
		l.t.Fatal(err)
	}
	if pr == nil {
		l.t.Fatalf("task #%d has no open PR from %s; comments:\n%s", iss.Number, branch, strings.Join(l.hub.Comments(iss.Number), "\n---\n"))
	}
	return *pr
}

// assertNoPublishedWork asserts task iss got no PR and no branch on origin.
func (l *loop) assertNoPublishedWork(decisionNumber int, iss gh.Issue) {
	l.t.Helper()
	branch := runner.BranchName(decisionNumber, iss.Number, iss.Title)
	pr, err := l.hub.FindPRByHead(ctx, branch)
	if err != nil {
		l.t.Fatal(err)
	}
	if pr != nil {
		l.t.Errorf("task #%d has PR #%d", iss.Number, pr.Number)
	}
	if sha := git(l.t, l.hub.origin, "for-each-ref", "--format=%(objectname)", "refs/heads/"+branch); sha != "" {
		l.t.Errorf("task #%d's branch %s was pushed at %s", iss.Number, branch, sha)
	}
}

// planMerged takes decision #42 from new to spawned: claim, session, plan PR, audit,
// merge, spawn.
func planMerged(t *testing.T) *loop {
	t.Helper()
	l := newLoop(t)
	n, err := decision.New(ctx, l.hub, "product", "Multi-Tenant User Onboarding Flow", "How should new tenants onboard?")
	if err != nil {
		t.Fatal(err)
	}
	if n != decisionID {
		t.Fatalf("decision is #%d, want #%d", n, decisionID)
	}
	l.deliberate(l.alice, n, onboardingPlan)
	l.assertStatus(n, state.StatusInProgress)

	pr := l.resolve(l.alice, n)
	report := l.audit(pr.Number)
	assertCheck(t, report, audit.Lineage, true)
	assertCheck(t, report, audit.Authority, true, "alice")
	assertCheck(t, report, audit.Boundary, true)
	l.assertNotOnBase(plan.Path(n))

	before := l.mergeAfterAudit(pr.Number, audit.KindPlan)
	l.assertOnBase(plan.Path(n), onboardingPlan)
	l.assertOpen(n) // spawn closes it, after creating the children

	// The lead's checkout must take the merged plan like any other commit.
	git(t, l.alice.git.Dir, "pull", "-q")
	if got, err := l.alice.git.ReadRegularFile(plan.Path(n)); err != nil || string(got) != onboardingPlan {
		t.Errorf("after pulling, the lead's plan is %q, %v", got, err)
	}

	res, err := l.ciSpawn(before)
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	if len(res.Created) != 4 || len(res.Existing) != 0 {
		t.Fatalf("spawn result %+v, want 4 created", res)
	}
	tasks, err := l.hub.ListIssues(ctx, []string{state.LabelTask}, "all")
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 2 {
		t.Errorf("%d task issues, want 2", len(tasks))
	}
	l.shell = l.spawned(state.LabelTask, n, shellKey)
	l.flag = l.spawned(state.LabelTask, n, flagKey)
	l.pattern = l.spawned(state.LabelDecision, n, patternKey)
	l.storage = l.spawned(state.LabelDecision, n, storageKey)
	l.assertStatus(l.shell.Number, state.StatusReady)
	l.assertStatus(l.flag.Number, state.StatusReady)
	l.assertStatus(l.pattern.Number, state.StatusOpen)
	l.assertStatus(l.storage.Number, state.StatusOpen)
	l.assertStatus(n, state.StatusResolved)
	l.assertClosed(n, "completed")

	// CI can run again on the same plan without creating anything twice.
	res, err = l.ciSpawn(before)
	if err != nil {
		t.Fatalf("second spawn: %v", err)
	}
	if len(res.Created) != 0 || len(res.Existing) != 4 {
		t.Errorf("second spawn result %+v, want 4 existing", res)
	}
	return l
}

// firstTaskMerged goes on from planMerged until the route shell has merged. The
// feature flag depends on both it and the state storage decision, so at that point
// it is still waiting on that decision alone.
func firstTaskMerged(t *testing.T) *loop {
	t.Helper()
	l := planMerged(t)
	l.setAgent(l.bob, fmt.Sprintf(`grep -qF 'apps/web/src/routes/onboarding/**' .gitloop/context.md
mkdir -p %s %s
echo shell > %s
echo stepper > %s`, path.Dir(shellFile), path.Dir(stepperFile), shellFile, stepperFile))
	// Reading the shell proves this agent's worktree is based on the merged task.
	l.setAgent(l.carol, fmt.Sprintf(`test -f %s
mkdir -p %s
echo flag > %s`, shellFile, path.Dir(flagFile), flagFile))

	// Each delegated decision is announced to its own domain's runner.
	if log := l.tick(l.erin); !strings.Contains(log, fmt.Sprintf("#%d OPEN DECISION domain:backend", l.storage.Number)) || !strings.Contains(log, "Delegated from #42") {
		t.Errorf("erin's runner did not announce the state storage decision:\n%s", log)
	}

	// The dependent task's domain goes first: it must wait.
	l.tick(l.carol)
	if got := l.branchesRun(); len(got) != 0 {
		t.Fatalf("agents ran on %v before any dependency was met", got)
	}
	l.assertStatus(l.flag.Number, state.StatusReady)

	log := l.tick(l.bob)
	shellBranch := runner.BranchName(decisionID, l.shell.Number, l.shell.Title)
	if got := l.branchesRun(); !slices.Equal(got, []string{shellBranch}) {
		t.Fatalf("agents ran on %v, want only the unblocked task's %s; runner log:\n%s", got, shellBranch, log)
	}
	l.assertStatus(l.shell.Number, state.StatusPROpen)
	l.assertStatus(l.flag.Number, state.StatusReady)

	pr := l.taskPR(decisionID, l.shell)
	if pr.Author != "bob" {
		t.Errorf("task PR author %q, want bob", pr.Author)
	}
	if l.hub.AutoMergeEnabled(pr.Number) {
		t.Error("auto-merge enabled on a merge: review task")
	}
	report := l.audit(pr.Number)
	assertCheck(t, report, audit.Lineage, true, shellKey)
	assertCheck(t, report, audit.Authority, true, "alice")
	assertCheck(t, report, audit.Boundary, true, "2 changed files")
	l.mergeAfterAudit(pr.Number, audit.KindTask)

	l.assertClosed(l.shell.Number, "completed")
	l.assertOnBase(shellFile, "shell\n")
	l.assertOnBase(stepperFile, "stepper\n")
	l.assertNotOnBase(".gitloop/context.md")

	// One dependency met, one open: still waiting.
	l.tick(l.carol)
	if got := l.branchesRun(); !slices.Equal(got, []string{shellBranch}) {
		t.Fatalf("agents ran on %v while the state storage decision was open", got)
	}
	l.assertStatus(l.flag.Number, state.StatusReady)
	return l
}

func TestFullLoop(t *testing.T) {
	t.Run("the dependent task runs once its delegated decision is resolved", func(t *testing.T) {
		l := firstTaskMerged(t)
		shellBranch := runner.BranchName(decisionID, l.shell.Number, l.shell.Title)

		// The delegated decision goes round the loop itself, in its own domain,
		// with a plan of its own.
		storage := l.storage.Number
		const schemaKey = "onboarding-schema"
		const schemaTitle = "Create the onboarding table"
		l.deliberate(l.erin, storage, fmt.Sprintf(`version: "1.0"
decision_id: %d
domain: backend
title: Dedicated onboarding entity
status: resolved
summary: Store onboarding state in a dedicated entity.
spawned_tasks:
  - key: %s
    domain: backend
    title: %s
    allowed_paths: ["db/**"]
    checks: ["test -f %s"]
`, storage, schemaKey, schemaTitle, schemaFile))
		pr := l.resolve(l.erin, storage)
		before := l.mergeAfterAudit(pr.Number, audit.KindPlan)
		res, err := l.ciSpawn(before)
		if err != nil {
			t.Fatalf("spawn of the delegated decision's plan: %v", err)
		}
		if len(res.Created) != 1 {
			t.Fatalf("spawn result %+v, want 1 created", res)
		}
		l.assertClosed(storage, "completed")
		l.assertStatus(storage, state.StatusResolved)

		// Now the dependent task runs, on a base holding the first task's work.
		log := l.tick(l.carol)
		flagBranch := runner.BranchName(decisionID, l.flag.Number, l.flag.Title)
		if got := l.branchesRun(); !slices.Equal(got, []string{shellBranch, flagBranch}) {
			t.Fatalf("agents ran on %v, want %s then %s; runner log:\n%s", got, shellBranch, flagBranch, log)
		}
		l.assertStatus(l.flag.Number, state.StatusPROpen)
		flagPR := l.taskPR(decisionID, l.flag)
		if !l.hub.AutoMergeEnabled(flagPR.Number) {
			t.Errorf("auto-merge not enabled on a merge: auto task; PR comments:\n%s", strings.Join(l.hub.Comments(flagPR.Number), "\n"))
		}
		l.mergeAfterAudit(flagPR.Number, audit.KindTask)
		l.assertClosed(l.flag.Number, "completed")
		l.assertOnBase(flagFile, "flag\n")

		// The delegated decision's own task also runs and passes the audit, whose
		// authority comes from that decision's plan and that plan's domain.
		schema := l.spawned(state.LabelTask, storage, schemaKey)
		l.setAgent(l.erin, fmt.Sprintf("mkdir -p %s\necho schema > %s", path.Dir(schemaFile), schemaFile))
		l.tick(l.erin)
		schemaPR := l.taskPR(storage, schema)
		assertCheck(t, l.audit(schemaPR.Number), audit.Authority, true, "erin")
		l.mergeAfterAudit(schemaPR.Number, audit.KindTask)
		l.assertClosed(schema.Number, "completed")
		l.assertOnBase(schemaFile, "schema\n")

		// Nothing depended on the other delegated decision, and it is untouched.
		l.assertOpen(l.pattern.Number)
		l.assertStatus(l.pattern.Number, state.StatusOpen)
	})

	t.Run("dismissing a delegated decision blocks the task depending on it", func(t *testing.T) {
		l := firstTaskMerged(t)
		ranBefore := l.branchesRun()

		storage := l.storage.Number
		if err := decision.Claim(ctx, l.hub, l.repo(l.erin), storage, "erin"); err != nil {
			t.Fatal(err)
		}
		if err := decision.Dismiss(ctx, l.hub, storage, "erin", "No state to store after all."); err != nil {
			t.Fatal(err)
		}
		l.assertClosed(storage, "not_planned")

		l.tick(l.carol)
		l.assertStatus(l.flag.Number, state.StatusBlocked)
		comments := l.hub.Comments(l.flag.Number)
		if len(comments) != 1 {
			t.Fatalf("task has %d comments, want 1:\n%s", len(comments), strings.Join(comments, "\n---\n"))
		}
		for _, want := range []string{storageKey, fmt.Sprintf("#%d", storage), "dismissed"} {
			if !strings.Contains(comments[0], want) {
				t.Errorf("block comment does not mention %q:\n%s", want, comments[0])
			}
		}
		if got := l.branchesRun(); !slices.Equal(got, ranBefore) {
			t.Errorf("agents ran on %v, want no new run after %v", got, ranBefore)
		}
		l.assertNoPublishedWork(decisionID, l.flag)
		if l.hub.HasRef(state.ClaimRef("task", l.flag.Number)) {
			t.Error("the blocked task was claimed")
		}

		// A re-poll doesn't pick it up or explain it again.
		l.tick(l.carol)
		l.assertStatus(l.flag.Number, state.StatusBlocked)
		if got := l.hub.Comments(l.flag.Number); len(got) != 1 {
			t.Errorf("task has %d comments after a re-poll, want 1", len(got))
		}
	})
}

// TestFullLoop_RogueAgent has an agent commit outside its allowed paths. The runner
// must stop before anything leaves the machine.
func TestFullLoop_RogueAgent(t *testing.T) {
	l := planMerged(t)
	baseBefore := git(t, l.hub.origin, "rev-parse", "refs/heads/"+base)
	l.setAgent(l.bob, fmt.Sprintf(`mkdir -p %s %s
echo shell > %s
echo stolen > %s
git add %s
git commit -q -m "Also this"`, path.Dir(shellFile), path.Dir(roguePath), shellFile, roguePath, roguePath))

	l.tick(l.bob)

	if len(l.branchesRun()) != 1 {
		t.Fatalf("agents ran on %v, want one run", l.branchesRun())
	}
	l.assertNoPublishedWork(decisionID, l.shell)
	l.assertStatus(l.shell.Number, state.StatusBlocked)
	comments := strings.Join(l.hub.Comments(l.shell.Number), "\n")
	if !strings.Contains(comments, "outside allowed paths") || !strings.Contains(comments, roguePath) {
		t.Errorf("comments do not name the violation:\n%s", comments)
	}
	if got := git(t, l.hub.origin, "rev-parse", "refs/heads/"+base); got != baseBefore {
		t.Errorf("base moved from %s to %s", baseBefore, got)
	}
	if out := git(t, l.bob.git.Dir, "worktree", "list", "--porcelain"); strings.Contains(out, "worker-") {
		t.Errorf("worktree left behind:\n%s", out)
	}

	// Nothing retries by itself. `gitloop task release` re-queues it, and the rogue
	// commit, left on the local branch for inspection, is not in the next attempt.
	l.tick(l.bob)
	if len(l.branchesRun()) != 1 {
		t.Fatalf("a blocked task ran again by itself: %v", l.branchesRun())
	}
	if _, err := runner.ReleaseTask(ctx, l.hub, l.repo(l.bob), l.shell.Number); err != nil {
		t.Fatal(err)
	}
	l.setAgent(l.bob, fmt.Sprintf("mkdir -p %s\necho shell > %s", path.Dir(shellFile), shellFile))
	l.tick(l.bob)
	l.mergeAfterAudit(l.taskPR(decisionID, l.shell).Number, audit.KindTask)
	l.assertOnBase(shellFile, "shell\n")
	l.assertNotOnBase(roguePath)
}

// TestFullLoop_RunnerBehindOnRepoConfig adds a domain on the base branch, then has
// a plan use it while a runner's checkout still holds the older config. The plan is
// valid by the base branch's config, which is what spawn and the audit go by.
func TestFullLoop_RunnerBehindOnRepoConfig(t *testing.T) {
	l := newLoop(t)
	added := l.openPR("alice", "add-data-domain", map[string]string{".gitloop/config.yml": repoConfig + "  data:\n    users: [dana]\n"})
	l.mergeAfterAudit(added, audit.KindSkipped)
	git(t, l.alice.git.Dir, "pull", "-q") // bob doesn't

	n, err := decision.New(ctx, l.hub, "product", "Reporting", "Do we need it?")
	if err != nil {
		t.Fatal(err)
	}
	l.deliberate(l.alice, n, fmt.Sprintf(`version: "1.0"
decision_id: %d
domain: product
status: resolved
delegated_decisions:
  - key: warehouse
    domain: data
    title: Pick a warehouse
spawned_tasks:
  - key: %s
    domain: frontend
    title: Add the reports page
    allowed_paths: ["apps/web/**"]
`, n, shellKey))
	before := l.mergeAfterAudit(l.resolve(l.alice, n).Number, audit.KindPlan)
	if _, err := l.ciSpawn(before); err != nil {
		t.Fatalf("spawn: %v", err)
	}

	task := l.spawned(state.LabelTask, n, shellKey)
	l.setAgent(l.bob, fmt.Sprintf("mkdir -p %s\necho shell > %s", path.Dir(shellFile), shellFile))
	l.tick(l.bob)
	l.assertStatus(task.Number, state.StatusPROpen)
	l.mergeAfterAudit(l.taskPR(n, task).Number, audit.KindTask)
}

// TestFullLoop_DelegatedDecisionDependsOn runs depends_on on a delegated decision
// through spawn's real issue bodies: claiming it waits for the sibling it names.
func TestFullLoop_DelegatedDecisionDependsOn(t *testing.T) {
	l := newLoop(t)
	n, err := decision.New(ctx, l.hub, "product", "Storage", "Which engine, then which schema?")
	if err != nil {
		t.Fatal(err)
	}
	l.deliberate(l.alice, n, fmt.Sprintf(`version: "1.0"
decision_id: %d
domain: product
status: resolved
delegated_decisions:
  - key: engine
    domain: backend
    title: Pick the engine
  - key: schema
    domain: backend
    title: Pick the schema
    depends_on: [engine]
`, n))
	before := l.mergeAfterAudit(l.resolve(l.alice, n).Number, audit.KindPlan)
	if _, err := l.ciSpawn(before); err != nil {
		t.Fatalf("spawn: %v", err)
	}
	engine := l.spawned(state.LabelDecision, n, "engine").Number
	schema := l.spawned(state.LabelDecision, n, "schema").Number
	repo := l.repo(l.erin)

	err = decision.Claim(ctx, l.hub, repo, schema, "erin")
	if err == nil || !strings.Contains(err.Error(), `"engine"`) {
		t.Fatalf("claim while the dependency is open: %v", err)
	}
	if l.hub.HasRef(state.ClaimRef("decision", schema)) {
		t.Error("the refused claim left a ref")
	}

	if err := decision.Claim(ctx, l.hub, repo, engine, "erin"); err != nil {
		t.Fatal(err)
	}
	if err := decision.Dismiss(ctx, l.hub, engine, "erin", "Keep what we have."); err != nil {
		t.Fatal(err)
	}
	err = decision.Claim(ctx, l.hub, repo, schema, "erin")
	if err == nil || !strings.Contains(err.Error(), "dismissed") {
		t.Fatalf("claim after the dependency was dismissed: %v", err)
	}
	if l.hub.HasRef(state.ClaimRef("decision", schema)) {
		t.Error("the refused claim left a ref")
	}
}

// push commits files to branch in a clone of its own, and pushes it, as a person
// with write access can. Each file maps to its content.
func (l *loop) push(branch string, files map[string]string) {
	l.t.Helper()
	dir := l.t.TempDir()
	git(l.t, l.root, "clone", "-q", "--branch", base, l.hub.origin, dir)
	if branch != base {
		git(l.t, dir, "checkout", "-q", "-b", branch)
	}
	for name, content := range files {
		writeFile(l.t, filepath.Join(dir, filepath.FromSlash(name)), content, 0o644)
	}
	git(l.t, dir, "add", "-A")
	git(l.t, dir, "commit", "-q", "-m", "By hand")
	git(l.t, dir, "push", "-q", "origin", branch)
}

func (l *loop) openPR(login, branch string, files map[string]string) int {
	l.t.Helper()
	l.push(branch, files)
	l.hub.SetActor(login)
	pr, err := l.hub.CreatePR(ctx, gh.NewPR{Title: "By hand", Body: "By hand", Head: branch, Base: base})
	if err != nil {
		l.t.Fatal(err)
	}
	return pr.Number
}

// TestFullLoop_RogueHumanPush goes around the runner, since agents and people hold
// the same credentials: the audit is what must catch it.
func TestFullLoop_RogueHumanPush(t *testing.T) {
	t.Run("task branch out of bounds", func(t *testing.T) {
		l := planMerged(t)
		branch := runner.BranchName(decisionID, l.shell.Number, l.shell.Title)
		pr := l.openPR("mallory", branch, map[string]string{shellFile: "shell\n", roguePath: "stolen\n"})

		report := l.audit(pr)
		if report.Passed() || report.Kind != audit.KindTask {
			t.Fatalf("want a failing task audit:\n%s", report)
		}
		// Only the path is wrong, so that is the only thing that may fail.
		assertCheck(t, report, audit.Lineage, true)
		assertCheck(t, report, audit.Authority, true)
		assertCheck(t, report, audit.Boundary, false, roguePath)
	})

	t.Run("task branch widening its own plan", func(t *testing.T) {
		l := planMerged(t)
		branch := runner.BranchName(decisionID, l.shell.Number, l.shell.Title)
		widened := strings.ReplaceAll(onboardingPlan, `- "packages/ui/src/components/stepper/**"`, `- "**"`)
		if widened == onboardingPlan {
			t.Fatal("the plan text did not change")
		}
		pr := l.openPR("mallory", branch, map[string]string{plan.Path(decisionID): widened, roguePath: "stolen\n"})

		report := l.audit(pr)
		if report.Passed() {
			t.Fatalf("want a failing audit:\n%s", report)
		}
		assertCheck(t, report, audit.Boundary, false, roguePath, plan.Path(decisionID))
	})

	t.Run("plan PR from someone outside the domain", func(t *testing.T) {
		l := newLoop(t)
		n, err := decision.New(ctx, l.hub, "product", "Pricing", "Which tiers?")
		if err != nil {
			t.Fatal(err)
		}
		if err := decision.Claim(ctx, l.hub, l.repo(l.alice), n, "alice"); err != nil {
			t.Fatal(err)
		}
		mine := fmt.Sprintf("version: \"1.0\"\ndecision_id: %d\ndomain: product\nstatus: resolved\nspawned_tasks:\n  - key: open-it-all\n    domain: frontend\n    title: Anything goes\n    allowed_paths: [\"**\"]\n", n)
		pr := l.openPR("mallory", plan.Branch(n), map[string]string{plan.Path(n): mine})

		report := l.audit(pr)
		if report.Passed() || report.Kind != audit.KindPlan {
			t.Fatalf("want a failing plan audit:\n%s", report)
		}
		assertCheck(t, report, audit.Lineage, true)
		assertCheck(t, report, audit.Boundary, true)
		assertCheck(t, report, audit.Authority, false, "mallory", "not an assignee", "not a member")
	})

	// The audit skips anything not under gitloop/. The README warns about this, and
	// these pin both what that lets through and what still holds.
	t.Run("ordinary branch is skipped whatever it changes", func(t *testing.T) {
		l := planMerged(t)
		pr := l.openPR("mallory", "feature-x", map[string]string{
			roguePath:                       "stolen\n",
			".gitloop/config.yml":           repoConfig + "  rogue:\n    users: [mallory]\n",
			".github/workflows/gitloop.yml": "name: neutralised\n",
		})
		report := l.audit(pr)
		if !report.Passed() || report.Kind != audit.KindSkipped {
			t.Fatalf("want a skipped audit that passes:\n%s", report)
		}
	})

	t.Run("new plan merged from an ordinary branch spawns nothing", func(t *testing.T) {
		l := newLoop(t)
		n, err := decision.New(ctx, l.hub, "product", "Pricing", "Which tiers?")
		if err != nil {
			t.Fatal(err)
		}
		mine := fmt.Sprintf("version: \"1.0\"\ndecision_id: %d\ndomain: product\nstatus: resolved\nspawned_tasks:\n  - key: open-it-all\n    domain: frontend\n    title: Anything goes\n    allowed_paths: [\"**\"]\n", n)
		before := l.mergeAfterAudit(l.openPR("alice", "feature-x", map[string]string{plan.Path(n): mine}), audit.KindSkipped)

		res, err := l.ciSpawn(before)
		if err == nil || !strings.Contains(err.Error(), "not the plan branch") {
			t.Fatalf("spawn: %+v, %v", res, err)
		}
		tasks, err := l.hub.ListIssues(ctx, []string{state.LabelTask}, "all")
		if err != nil {
			t.Fatal(err)
		}
		if len(tasks) != 0 {
			t.Errorf("%d task issues exist", len(tasks))
		}
		l.assertOpen(n)
	})

	t.Run("plan edited from an ordinary branch fails its tasks' audit", func(t *testing.T) {
		l := planMerged(t)
		widened := strings.ReplaceAll(onboardingPlan, `- "packages/ui/src/components/stepper/**"`, `- "**"`)
		l.mergeAfterAudit(l.openPR("alice", "feature-x", map[string]string{plan.Path(decisionID): widened}), audit.KindSkipped)

		branch := runner.BranchName(decisionID, l.shell.Number, l.shell.Title)
		report := l.audit(l.openPR("mallory", branch, map[string]string{roguePath: "stolen\n"}))
		if report.Passed() {
			t.Fatalf("want a failing audit:\n%s", report)
		}
		assertCheck(t, report, audit.Authority, false, "not the plan branch")
	})

	t.Run("plan pushed straight to the base branch", func(t *testing.T) {
		l := newLoop(t)
		n, err := decision.New(ctx, l.hub, "product", "Pricing", "Which tiers?")
		if err != nil {
			t.Fatal(err)
		}
		before := git(t, l.hub.origin, "rev-parse", "refs/heads/"+base)
		mine := fmt.Sprintf("version: \"1.0\"\ndecision_id: %d\ndomain: product\nstatus: resolved\nspawned_tasks:\n  - key: open-it-all\n    domain: frontend\n    title: Anything goes\n    allowed_paths: [\"**\"]\n", n)
		l.push(base, map[string]string{plan.Path(n): mine})
		if err := l.hub.syncBase(); err != nil {
			t.Fatal(err)
		}

		res, err := l.ciSpawn(before)
		if err == nil {
			t.Fatalf("spawn accepted a plan with no PR behind it: %+v", res)
		}
		if len(res.Created) != 0 {
			t.Errorf("spawn created %v", res.Created)
		}
		tasks, err := l.hub.ListIssues(ctx, []string{state.LabelTask}, "all")
		if err != nil {
			t.Fatal(err)
		}
		if len(tasks) != 0 {
			t.Errorf("%d task issues exist", len(tasks))
		}
		l.assertOpen(n)
		comments := strings.Join(l.hub.Comments(n), "\n")
		if !strings.Contains(comments, "no merged PR") {
			t.Errorf("decision comments do not say why:\n%s", comments)
		}
	})
}
