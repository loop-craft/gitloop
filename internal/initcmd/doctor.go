package initcmd

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
	"gopkg.in/yaml.v3"

	"github.com/loop-craft/gitloop/internal/config"
	"github.com/loop-craft/gitloop/internal/gh"
	"github.com/loop-craft/gitloop/internal/gitx"
)

// Severity is how much a Finding matters. Only Error should fail the command.
type Severity string

const (
	Error   Severity = "error"
	Warning Severity = "warning"
	OK      Severity = "ok"
)

// Finding is one result of Doctor.
type Finding struct {
	Severity Severity
	Name     string
	Detail   string
}

// DoctorOptions is what Doctor inspects.
type DoctorOptions struct {
	Dir            string
	UserConfigPath string
	// Client is nil if none could be built, with ClientErr saying why.
	Client    gh.Client
	ClientErr error
}

const auditCheck = "gitloop/audit"

// Doctor diagnoses a repo's gitloop setup. It always runs the local checks, and
// reports what it couldn't check rather than guessing.
func Doctor(ctx context.Context, o DoctorOptions) []Finding {
	findings := []Finding{checkGit(ctx, o.Dir)}
	repo, f := checkRepoConfig(o.Dir)
	findings = append(findings, f...)
	workflow, f := checkWorkflow(o.Dir, repo)
	findings = append(findings, f...)
	findings = append(findings, checkOrgToken(repo, workflow)...)
	findings = append(findings, checkGitHub(ctx, o, repo)...)
	return append(findings, checkUserConfig(o.UserConfigPath))
}

func checkGit(ctx context.Context, dir string) Finding {
	if _, err := (gitx.Repo{Dir: dir}).Run(ctx, "rev-parse", "--is-inside-work-tree"); err != nil {
		return Finding{Error, "git", err.Error()}
	}
	return Finding{OK, "git", "inside a git work tree"}
}

// checkRepoConfig also returns the parsed config, nil if it isn't usable.
func checkRepoConfig(dir string) (*config.Repo, []Finding) {
	data, err := gitx.Repo{Dir: dir}.ReadRegularFile(repoConfigFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, []Finding{{Error, "repo config", repoConfigFile + " is missing; run gitloop init"}}
	}
	if err != nil {
		return nil, []Finding{{Error, "repo config", err.Error()}}
	}
	repo, err := config.ParseRepo(data)
	if err != nil {
		return nil, []Finding{{Error, "repo config", err.Error()}}
	}
	findings := []Finding{{OK, "repo config", repoConfigFile + " is valid"}}
	var placeholders []string
	for _, name := range repo.DomainNames() {
		if slices.Contains(repo.Domains[name].Users, placeholderHandle) {
			placeholders = append(placeholders, name)
		}
	}
	if len(placeholders) > 0 {
		findings = append(findings, Finding{Warning, "domain users", fmt.Sprintf(
			"%s still lists %s under: %s; nobody can approve work there until it names real users",
			repoConfigFile, placeholderHandle, strings.Join(placeholders, ", "))})
	}
	return repo, findings
}

// checkWorkflow also returns the workflow's text, empty if it can't be read.
func checkWorkflow(dir string, repo *config.Repo) (string, []Finding) {
	data, err := gitx.Repo{Dir: dir}.ReadRegularFile(workflowFile)
	if errors.Is(err, fs.ErrNotExist) {
		return "", []Finding{{Error, "workflow", workflowFile + " is missing; run gitloop init"}}
	}
	if err != nil {
		return "", []Finding{{Error, "workflow", err.Error()}}
	}
	var parsed struct {
		On   any `yaml:"on"`
		Jobs map[string]struct {
			Name string `yaml:"name"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(data, &parsed); err != nil {
		return string(data), []Finding{{Error, "workflow", fmt.Sprintf("%s doesn't parse: %v", workflowFile, err)}}
	}
	hasAudit := false
	for _, j := range parsed.Jobs {
		hasAudit = hasAudit || j.Name == auditCheck
	}
	if !hasAudit {
		return string(data), []Finding{{Error, "workflow", fmt.Sprintf("%s has no job named %s", workflowFile, auditCheck)}}
	}
	findings := []Finding{{OK, "workflow", workflowFile + " is present"}}
	if repo != nil {
		if branches := pushBranches(parsed.On); len(branches) > 0 && !slices.Contains(branches, repo.BaseBranch) {
			findings = append(findings, Finding{Warning, "workflow branch", fmt.Sprintf(
				"the workflow spawns on pushes to %s, but the base branch is %s, so merged plans won't spawn; "+
					"delete %s and run gitloop init again", strings.Join(branches, ", "), repo.BaseBranch, workflowFile)})
		}
	}
	return string(data), findings
}

// pushBranches reads on.push.branches, or nil from a shape it doesn't expect.
func pushBranches(on any) []string {
	triggers, _ := on.(map[string]any)
	push, _ := triggers["push"].(map[string]any)
	list, _ := push["branches"].([]any)
	var out []string
	for _, b := range list {
		if s, ok := b.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// checkOrgToken can't see repository secrets, so it can only remind, and check
// that the workflow would use the secret if it were set.
func checkOrgToken(repo *config.Repo, workflow string) []Finding {
	if repo == nil {
		return nil
	}
	hasTeam := false
	for _, d := range repo.Domains {
		hasTeam = hasTeam || d.Team != ""
	}
	if !hasTeam {
		return nil
	}
	detail := "team-based domains need a GITLOOP_ORG_TOKEN secret; the default token can't read team membership; set it if you haven't"
	if !strings.Contains(workflow, "secrets.GITLOOP_ORG_TOKEN") {
		detail += ". The workflow doesn't reference the secret, so it wouldn't be used"
	}
	return []Finding{{Warning, "org token", detail}}
}

// checkGitHub covers auth and everything that needs the API.
func checkGitHub(ctx context.Context, o DoctorOptions, repo *config.Repo) []Finding {
	if o.Client == nil {
		detail := "no GitHub client"
		if o.ClientErr != nil {
			detail = o.ClientErr.Error()
		}
		return []Finding{
			{Error, "auth", detail},
			{Warning, "labels", "not checked: no GitHub access"},
			{Warning, "required check", "not checked: no GitHub access"},
			{Warning, "event policy", "not checked: no GitHub access"},
		}
	}
	findings := make([]Finding, 0, 3)
	want := &config.Repo{}
	if repo != nil {
		want = repo
	}
	// Listing labels is what proves the credentials work.
	have, err := o.Client.ListLabels(ctx)
	if err != nil {
		findings = append(findings,
			Finding{Error, "auth", fmt.Sprintf("a GitHub API call failed: %v", err)},
			Finding{Warning, "labels", "not checked: the GitHub API call failed"})
	} else {
		findings = append(findings, Finding{OK, "auth", "GitHub API reachable"}, checkLabels(want, have))
	}
	return append(findings, checkRequired(ctx, o.Client, repo), checkEventPolicy(ctx, o.Client))
}

// workflowEvents are the events gitloop's workflow needs GitHub to start it for.
var workflowEvents = []string{"pull_request_target", "push"}

// checkEventPolicy reports whether GitHub will start the workflow at all. Since
// December 2026 GitHub blocks pull_request_target on public repos unless an
// Actions policy allows it, and the audit never starting blocks every PR.
func checkEventPolicy(ctx context.Context, c gh.Client) Finding {
	const name = "event policy"
	fix := fmt.Sprintf("add a repository policy under Settings > Actions > Policies that allows %s for %s",
		strings.Join(workflowEvents, " and "), workflowFile)
	p, err := c.ActionsEventPolicies(ctx)
	if err != nil {
		return Finding{Warning, name, fmt.Sprintf(
			"couldn't read the repo's Actions policies: %v. On a public repo, GitHub won't run %s unless a policy allows it: %s",
			err, auditCheck, fix)}
	}
	if p.Private {
		return Finding{OK, name, "GitHub's default pull_request_target block applies only to public repos"}
	}
	var applicable []gh.ActionsPolicy
	for _, pol := range p.Policies {
		if pol.Active && pol.HasEventRule && policyCovers(pol, workflowFile) {
			applicable = append(applicable, pol)
		}
	}
	if len(applicable) == 0 {
		return Finding{Warning, name, fmt.Sprintf(
			"no repository Actions policy allows pull_request_target for %s, and GitHub blocks it by default on public repos, "+
				"so %s never starts and no PR can merge: %s. Org and enterprise policies aren't read: if one allows it, "+
				"this warning doesn't apply", workflowFile, auditCheck, fix)}
	}
	for _, pol := range applicable {
		var missing []string
		for _, e := range workflowEvents {
			if !slices.Contains(pol.AllowedEvents, e) {
				missing = append(missing, e)
			}
		}
		if len(missing) > 0 {
			return Finding{Error, name, fmt.Sprintf("Actions policy %q applies to %s but doesn't allow %s, so GitHub won't start it for those events: %s",
				pol.Name, workflowFile, strings.Join(missing, " or "), fix)}
		}
	}
	return Finding{OK, name, fmt.Sprintf("Actions policies allow %s for %s", strings.Join(workflowEvents, " and "), workflowFile)}
}

// policyCovers reports whether pol's workflow_path condition matches path. An
// empty include list matches every workflow.
func policyCovers(pol gh.ActionsPolicy, path string) bool {
	match := func(globs []string) bool {
		for _, g := range globs {
			if ok, _ := doublestar.PathMatch(g, path); ok {
				return true
			}
		}
		return false
	}
	return (len(pol.Include) == 0 || match(pol.Include)) && !match(pol.Exclude)
}

func checkLabels(repo *config.Repo, have []string) Finding {
	exists := map[string]bool{}
	for _, l := range have {
		exists[strings.ToLower(l)] = true // GitHub label names ignore case
	}
	var missing []string
	for _, l := range requiredLabels(repo) {
		if !exists[strings.ToLower(l)] {
			missing = append(missing, l)
		}
	}
	if len(missing) > 0 {
		return Finding{Error, "labels", "missing " + strings.Join(missing, ", ") + "; run gitloop init"}
	}
	return Finding{OK, "labels", "all present"}
}

func checkRequired(ctx context.Context, c gh.Client, repo *config.Repo) Finding {
	if repo == nil {
		return Finding{Warning, "required check", "not checked: the base branch comes from the repo config, which isn't usable"}
	}
	branch := repo.BaseBranch
	required, err := c.IsRequiredCheck(ctx, branch, auditCheck)
	if err != nil {
		return Finding{Warning, "required check", fmt.Sprintf(
			"couldn't check whether %s is required on %s (reading branch protection needs admin access): %v", auditCheck, branch, err)}
	}
	if !required {
		return Finding{Warning, "required check", fmt.Sprintf(
			"%s isn't a required check on %s in classic branch protection, so a failing audit won't block a merge, "+
				"including merge: auto tasks. GitHub rulesets aren't read: if a ruleset requires it, this warning doesn't apply",
			auditCheck, branch)}
	}
	return Finding{OK, "required check", fmt.Sprintf("%s is required on %s", auditCheck, branch)}
}

func checkUserConfig(path string) Finding {
	user, err := config.LoadUser(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Finding{Warning, "user config", fmt.Sprintf("%s doesn't exist; local commands need it, CI doesn't", path)}
	}
	if err != nil {
		return Finding{Error, "user config", err.Error()}
	}
	if strings.Contains(user.Runner.ExecCommand, "--prompt-file") {
		return Finding{Warning, "user config", "exec_command uses --prompt-file, which claude doesn't have; " +
			"use claude -p --dangerously-skip-permissions < .gitloop/context.md"}
	}
	return Finding{OK, "user config", path + " is valid"}
}
