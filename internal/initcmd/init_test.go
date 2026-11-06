package initcmd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/IlanEiland1/gitloop/internal/config"
	"github.com/IlanEiland1/gitloop/internal/gh"
	"github.com/IlanEiland1/gitloop/internal/state"
)

var ctx = context.Background()

const testVersion = "v1.2.3"

func readRel(t *testing.T, dir, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, rel))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func writeRel(t *testing.T, dir, rel, content string) {
	t.Helper()
	full := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestInit_CreatesFiles(t *testing.T) {
	dir := t.TempDir()
	f := gh.NewFake()
	if err := Init(ctx, dir, f, testVersion); err != nil {
		t.Fatal(err)
	}

	repo, err := config.ParseRepo([]byte(readRel(t, dir, ".gitloop/config.yml")))
	if err != nil {
		t.Fatalf("shipped config must pass strict parsing: %v", err)
	}
	if repo.BaseBranch != "main" || repo.Version != "1.0" {
		t.Errorf("repo = %+v", repo)
	}
	for _, d := range []string{"backend", "frontend"} {
		if got := repo.Domains[d].Users; !slices.Equal(got, []string{placeholderHandle}) {
			t.Errorf("domain %s users = %v", d, got)
		}
	}
	readWorkflow(t, readRel(t, dir, ".github/workflows/gitloop.yml"))

	lines := strings.Split(readRel(t, dir, ".gitignore"), "\n")
	for _, want := range []string{".gitloop/workers/", ".gitloop/sessions/", ".gitloop/context.md", ".gitloop/session.md"} {
		if !slices.Contains(lines, want) {
			t.Errorf(".gitignore lacks %s: %q", want, lines)
		}
	}
	for _, l := range lines {
		if strings.Contains(l, "plans") || strings.Contains(l, "config.yml") || l == ".gitloop/" {
			t.Errorf(".gitignore must keep plans and config tracked, has %q", l)
		}
	}
}

func TestInit_CreatesEveryLabelFromParsedConfig(t *testing.T) {
	dir := t.TempDir()
	writeRel(t, dir, ".gitloop/config.yml", "version: \"1.0\"\ndomains:\n  data:\n    team: acme/data\n")
	f := gh.NewFake()
	if err := Init(ctx, dir, f, testVersion); err != nil {
		t.Fatal(err)
	}
	want := append(state.StatusLabels(), state.LabelDecision, state.LabelTask, "domain:data")
	slices.Sort(want)
	if got := f.RepoLabels(); !slices.Equal(got, want) {
		t.Fatalf("labels = %v, want %v", got, want)
	}
}

func TestInit_IsIdempotent(t *testing.T) {
	dir := t.TempDir()
	f := gh.NewFake()
	if err := Init(ctx, dir, f, testVersion); err != nil {
		t.Fatal(err)
	}
	edited := "version: \"1.0\"\ndomains:\n  docs:\n    users: [alice]\n"
	writeRel(t, dir, ".gitloop/config.yml", edited)
	workflow := readRel(t, dir, ".github/workflows/gitloop.yml") + "# edited by hand\n"
	writeRel(t, dir, ".github/workflows/gitloop.yml", workflow)
	ignore := readRel(t, dir, ".gitignore")

	if err := Init(ctx, dir, f, "v9.9.9"); err != nil {
		t.Fatal(err)
	}

	if got := readRel(t, dir, ".gitloop/config.yml"); got != edited {
		t.Errorf("config overwritten: %q", got)
	}
	if got := readRel(t, dir, ".github/workflows/gitloop.yml"); got != workflow {
		t.Errorf("workflow overwritten: %q", got)
	}
	if got := readRel(t, dir, ".gitignore"); got != ignore {
		t.Errorf(".gitignore changed: %q, was %q", got, ignore)
	}
	if !slices.Contains(f.RepoLabels(), "domain:docs") {
		t.Errorf("a re-run must create labels for domains added since: %v", f.RepoLabels())
	}
}

func TestInit_GitignoreWithoutTrailingNewline(t *testing.T) {
	dir := t.TempDir()
	writeRel(t, dir, ".gitignore", "node_modules/")
	if err := Init(ctx, dir, nil, testVersion); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(readRel(t, dir, ".gitignore"), "\n")
	if lines[0] != "node_modules/" || lines[1] != ".gitloop/workers/" {
		t.Fatalf("lines merged: %q", lines)
	}
}

func TestInit_GitignoreAddsOnlyWhatIsMissing(t *testing.T) {
	dir := t.TempDir()
	writeRel(t, dir, ".gitignore", ".gitloop/workers/\r\n.gitloop/context.md\n")
	if err := Init(ctx, dir, nil, testVersion); err != nil {
		t.Fatal(err)
	}
	got := readRel(t, dir, ".gitignore")
	want := ".gitloop/workers/\r\n.gitloop/context.md\n.gitloop/sessions/\n.gitloop/session.md\n"
	if got != want {
		t.Fatalf(".gitignore = %q, want %q", got, want)
	}
}

func TestInit_NilClientWritesFiles(t *testing.T) {
	dir := t.TempDir()
	if err := Init(ctx, dir, nil, testVersion); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{".gitloop/config.yml", ".github/workflows/gitloop.yml", ".gitignore"} {
		if _, err := os.Stat(filepath.Join(dir, rel)); err != nil {
			t.Error(err)
		}
	}
}

func TestInit_LabelFailureIsReportedAfterWritingFiles(t *testing.T) {
	dir := t.TempDir()
	f := gh.NewFake()
	boom := errors.New("boom")
	f.FailOn("EnsureLabels", 0, boom)
	if err := Init(ctx, dir, f, testVersion); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".github/workflows/gitloop.yml")); err != nil {
		t.Error(err)
	}
}

func assertNothingWritten(t *testing.T, dir string, except ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !slices.Contains(except, e.Name()) {
			t.Errorf("wrote %s", e.Name())
		}
	}
}

func TestInit_RefusesUnpinnedVersion(t *testing.T) {
	for _, v := range []string{"", "latest", "devel", "(devel)", "main", "HEAD", "1.2.3", "v1.2", "v1.2.3; curl evil", "v1.2.3\nrun: x"} {
		t.Run(v, func(t *testing.T) {
			dir := t.TempDir()
			f := gh.NewFake()
			err := Init(ctx, dir, f, v)
			if err == nil {
				t.Fatal("want error")
			}
			if !strings.Contains(err.Error(), "pinned") {
				t.Errorf("error doesn't explain the pin: %v", err)
			}
			assertNothingWritten(t, dir)
			if len(f.RepoLabels()) != 0 {
				t.Error("created labels")
			}
		})
	}
}

func TestInit_AcceptsPinnedVersions(t *testing.T) {
	for _, v := range []string{"v0.1.0", "v1.2.3-rc.1", "v0.0.0-20261105120000-abcdef123456", "410eb5d", strings.Repeat("a", 40)} {
		if err := Init(ctx, t.TempDir(), nil, v); err != nil {
			t.Errorf("%s: %v", v, err)
		}
	}
}

func TestInit_InvalidExistingConfigWritesNothingElse(t *testing.T) {
	dir := t.TempDir()
	writeRel(t, dir, ".gitloop/config.yml", "nonsense: true\n")
	f := gh.NewFake()
	if err := Init(ctx, dir, f, testVersion); err == nil {
		t.Fatal("want error")
	}
	assertNothingWritten(t, dir, ".gitloop")
	if len(f.RepoLabels()) != 0 {
		t.Error("created labels")
	}
}

func TestInit_RefusesBaseBranchUnsafeInWorkflow(t *testing.T) {
	for _, b := range []string{"x'y", "a b", "rel*", "x: y", "${{ github.token }}"} {
		dir := t.TempDir()
		data, err := yaml.Marshal(map[string]string{"version": "1.0", "base_branch": b})
		if err != nil {
			t.Fatal(err)
		}
		writeRel(t, dir, ".gitloop/config.yml", string(data))
		if err := Init(ctx, dir, nil, testVersion); err == nil {
			t.Errorf("base branch %q accepted", b)
		}
		assertNothingWritten(t, dir, ".gitloop")
	}
}

func TestInit_RefusesSymlinkedGitloopDir(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, ".gitloop")); err != nil {
		t.Fatal(err)
	}
	if err := Init(ctx, dir, nil, testVersion); err == nil {
		t.Fatal("want error")
	}
	assertNothingWritten(t, outside)
}

// workflow is the parts of a rendered workflow the tests inspect.
type workflow struct {
	On          map[string]map[string][]string `yaml:"on"`
	Permissions map[string]string              `yaml:"permissions"`
	Jobs        map[string]job                 `yaml:"jobs"`
}

type job struct {
	Name        string            `yaml:"name"`
	If          string            `yaml:"if"`
	Permissions map[string]string `yaml:"permissions"`
	Concurrency struct {
		Group  string `yaml:"group"`
		Cancel *bool  `yaml:"cancel-in-progress"`
	} `yaml:"concurrency"`
	Steps []step `yaml:"steps"`
}

type step struct {
	Uses string            `yaml:"uses"`
	Run  string            `yaml:"run"`
	With map[string]any    `yaml:"with"`
	Env  map[string]string `yaml:"env"`
}

func readWorkflow(t *testing.T, text string) workflow {
	t.Helper()
	var w workflow
	if err := yaml.Unmarshal([]byte(text), &w); err != nil {
		t.Fatalf("rendered workflow doesn't parse: %v\n%s", err, text)
	}
	return w
}

func rendered(t *testing.T) (string, workflow) {
	t.Helper()
	text, err := renderWorkflow(testVersion, "main")
	if err != nil {
		t.Fatal(err)
	}
	return text, readWorkflow(t, text)
}

func TestWorkflow_UsesPullRequestTarget(t *testing.T) {
	text, w := rendered(t)
	trigger, ok := w.On["pull_request_target"]
	if !ok {
		t.Fatalf("no pull_request_target: %+v", w.On)
	}
	if _, ok := w.On["pull_request"]; ok {
		t.Error("pull_request would run the PR's own copy of the workflow")
	}
	if want := []string{"opened", "synchronize", "reopened", "edited"}; !slices.Equal(trigger["types"], want) {
		t.Errorf("types = %v, want %v", trigger["types"], want)
	}
	if !strings.Contains(w.Jobs["audit"].If, "pull_request_target") {
		t.Errorf("audit if = %q\n%s", w.Jobs["audit"].If, text)
	}
}

// auditJobUnsafe reports why the audit job in a workflow could run or read PR code.
func auditJobUnsafe(t *testing.T, text string) string {
	t.Helper()
	var raw struct {
		Jobs map[string]yaml.Node `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(text), &raw); err != nil {
		t.Fatal(err)
	}
	node, ok := raw.Jobs["audit"]
	if !ok {
		return "no audit job"
	}
	var parsed job
	if err := node.Decode(&parsed); err != nil {
		t.Fatal(err)
	}
	for _, s := range parsed.Steps {
		if strings.Contains(strings.ToLower(s.Uses), "actions/checkout") {
			return "checkout step"
		}
	}
	data, err := yaml.Marshal(&node)
	if err != nil {
		t.Fatal(err)
	}
	// GitHub's expressions ignore case.
	lower := strings.ToLower(string(data))
	for _, bad := range []string{"github.event.pull_request.head.", "github.head_ref"} {
		if strings.Contains(lower, bad) {
			return bad
		}
	}
	return ""
}

func TestWorkflow_NeverChecksOutPRHead(t *testing.T) {
	text, _ := rendered(t)
	if why := auditJobUnsafe(t, text); why != "" {
		t.Fatalf("audit job unsafe: %s\n%s", why, text)
	}

	// The check above must be able to fail.
	const steps = "    steps:\n"
	if !strings.Contains(text, steps) {
		t.Fatal("template layout changed; update this test")
	}
	auditOnly := text[:strings.Index(text, "  spawn:")]
	for name, inject := range map[string]string{
		"checkout":       "      - uses: actions/checkout@v5\n",
		"checkout upper": "      - uses: Actions/Checkout@v5\n",
		"head sha":       "      - run: echo ${{ github.event.pull_request.head.sha }}\n",
		"head ref":       "      - run: echo ${{ github.head_ref }}\n",
		"head ref upper": "      - run: echo ${{ GITHUB.HEAD_REF }}\n",
	} {
		bad := strings.Replace(auditOnly, steps, steps+inject, 1)
		if auditJobUnsafe(t, bad) == "" {
			t.Errorf("%s not detected", name)
		}
	}
}

func TestWorkflow_JobNameIsExact(t *testing.T) {
	_, w := rendered(t)
	if got := w.Jobs["audit"].Name; got != "gitloop/audit" {
		t.Fatalf("name = %q", got)
	}
}

func TestWorkflow_PinsVersion(t *testing.T) {
	text, w := rendered(t)
	install := "go install github.com/IlanEiland1/gitloop/cmd/gitloop@" + testVersion
	for _, name := range []string{"audit", "spawn"} {
		found := false
		for _, s := range w.Jobs[name].Steps {
			found = found || strings.TrimSpace(s.Run) == install
		}
		if !found {
			t.Errorf("job %s doesn't run %q\n%s", name, install, text)
		}
	}
}

func TestWorkflow_SetupGoNeedsNoCheckout(t *testing.T) {
	_, w := rendered(t)
	for _, name := range []string{"audit", "spawn"} {
		found := false
		for _, s := range w.Jobs[name].Steps {
			if !strings.HasPrefix(s.Uses, "actions/setup-go@") {
				continue
			}
			found = true
			if s.With["go-version"] != "stable" {
				t.Errorf("%s: go-version = %v", name, s.With["go-version"])
			}
			// setup-go's cache fails the job when there is no go.sum to key it on.
			if s.With["cache"] != false {
				t.Errorf("%s: cache = %v, want false", name, s.With["cache"])
			}
		}
		if !found {
			t.Errorf("%s has no setup-go", name)
		}
	}
}

func TestWorkflow_Permissions(t *testing.T) {
	_, w := rendered(t)
	if w.Permissions == nil || len(w.Permissions) != 0 {
		t.Errorf("top-level permissions = %v, want {}", w.Permissions)
	}
	want := map[string]map[string]string{
		"audit": {"contents": "read", "pull-requests": "read", "issues": "read"},
		"spawn": {"contents": "read", "pull-requests": "read", "issues": "write"},
	}
	for name, perms := range want {
		got := w.Jobs[name].Permissions
		if len(got) != len(perms) {
			t.Errorf("%s permissions = %v, want %v", name, got, perms)
		}
		for k, v := range perms {
			if got[k] != v {
				t.Errorf("%s %s = %q, want %q", name, k, got[k], v)
			}
		}
	}
}

func TestWorkflow_PassesEventValuesThroughEnv(t *testing.T) {
	_, w := rendered(t)
	for name, j := range w.Jobs {
		for _, s := range j.Steps {
			if strings.Contains(s.Run, "${{") {
				t.Errorf("%s interpolates into run: %q", name, s.Run)
			}
		}
	}
	audit := findStep(t, w.Jobs["audit"], "gitloop audit")
	if audit.Run != `gitloop audit --pr "$PR_NUMBER"` {
		t.Errorf("audit run = %q", audit.Run)
	}
	if audit.Env["PR_NUMBER"] != "${{ github.event.pull_request.number }}" {
		t.Errorf("audit env = %v", audit.Env)
	}
	spawn := findStep(t, w.Jobs["spawn"], "gitloop spawn")
	if spawn.Run != `gitloop spawn --changed-since "$BEFORE"` {
		t.Errorf("spawn run = %q", spawn.Run)
	}
	if spawn.Env["BEFORE"] != "${{ github.event.before }}" {
		t.Errorf("spawn env = %v", spawn.Env)
	}
}

func findStep(t *testing.T, j job, run string) step {
	t.Helper()
	for _, s := range j.Steps {
		if strings.Contains(s.Run, run) {
			return s
		}
	}
	t.Fatalf("no step runs %q", run)
	return step{}
}

// Both jobs check team membership: the audit directly, and spawn when it
// verifies a plan's provenance.
func TestWorkflow_TokenPrefersOrgSecret(t *testing.T) {
	_, w := rendered(t)
	const want = "${{ secrets.GITLOOP_ORG_TOKEN || secrets.GITHUB_TOKEN }}"
	for name, run := range map[string]string{"audit": "gitloop audit", "spawn": "gitloop spawn"} {
		env := findStep(t, w.Jobs[name], run).Env
		if env["GITHUB_TOKEN"] != want {
			t.Errorf("%s GITHUB_TOKEN = %q", name, env["GITHUB_TOKEN"])
		}
		// The client reads GH_TOKEN first, which would shadow this one.
		if _, ok := env["GH_TOKEN"]; ok {
			t.Errorf("%s sets GH_TOKEN", name)
		}
	}
}

func TestWorkflow_SpawnJob(t *testing.T) {
	text, err := renderWorkflow(testVersion, "trunk")
	if err != nil {
		t.Fatal(err)
	}
	w := readWorkflow(t, text)
	push := w.On["push"]
	if !slices.Equal(push["branches"], []string{"trunk"}) {
		t.Errorf("branches = %v", push["branches"])
	}
	if !slices.Equal(push["paths"], []string{".gitloop/plans/**"}) {
		t.Errorf("paths = %v", push["paths"])
	}
	j := w.Jobs["spawn"]
	if !strings.Contains(j.If, "'push'") {
		t.Errorf("spawn if = %q", j.If)
	}
	var checkout *step
	for i, s := range j.Steps {
		if strings.HasPrefix(s.Uses, "actions/checkout@") {
			checkout = &j.Steps[i]
		}
	}
	if checkout == nil {
		t.Fatal("spawn needs a checkout")
	}
	if checkout.With["fetch-depth"] != 0 {
		t.Errorf("fetch-depth = %v", checkout.With["fetch-depth"])
	}
}

func TestWorkflow_SpawnConcurrencyDoesNotCancel(t *testing.T) {
	_, w := rendered(t)
	c := w.Jobs["spawn"].Concurrency
	if c.Group == "" || strings.Contains(c.Group, "${{") {
		t.Errorf("group = %q, want one fixed group", c.Group)
	}
	if c.Cancel == nil || *c.Cancel {
		t.Errorf("cancel-in-progress = %v, want explicit false", c.Cancel)
	}
}

func TestWorkflow_ExpressionsSurviveRendering(t *testing.T) {
	text, _ := rendered(t)
	for _, want := range []string{
		"${{ github.event.pull_request.number }}",
		"${{ github.event.before }}",
		"${{ secrets.GITLOOP_ORG_TOKEN || secrets.GITHUB_TOKEN }}",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("lost %q", want)
		}
	}
	if regexp.MustCompile(`\[\[|\]\]|<no value>`).MatchString(text) {
		t.Errorf("template leftovers:\n%s", text)
	}
}
