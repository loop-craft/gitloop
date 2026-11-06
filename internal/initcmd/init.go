// Package initcmd sets a repository up for gitloop and diagnoses that setup.
package initcmd

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"regexp"
	"strings"
	"text/template"

	"github.com/IlanEiland1/gitloop/internal/config"
	"github.com/IlanEiland1/gitloop/internal/gh"
	"github.com/IlanEiland1/gitloop/internal/gitx"
	"github.com/IlanEiland1/gitloop/internal/state"
)

const (
	repoConfigFile = ".gitloop/config.yml"
	workflowFile   = ".github/workflows/gitloop.yml"
	gitignoreFile  = ".gitignore"

	// placeholderHandle is what the shipped config lists as each domain's user.
	// It can't be a real login, so it grants nobody anything.
	placeholderHandle = "<your-github-handle>"
)

var gitignoreEntries = []string{".gitloop/workers/", ".gitloop/sessions/", ".gitloop/context.md", ".gitloop/session.md"}

//go:embed templates
var templates embed.FS

var (
	// pinnedVersion accepts a semantic version tag, including pre-releases and Go
	// pseudo-versions, or a commit hash. Anything else `go install` accepts, such
	// as latest or a branch name, can change what CI runs without a review.
	pinnedVersion = regexp.MustCompile(`^(v\d+\.\d+\.\d+([-+][0-9A-Za-z.+-]+)?|[0-9a-f]{7,40})$`)
	// workflowSafeBranch keeps a branch name from changing the rendered YAML's
	// structure or acting as a glob in its branch filter.
	workflowSafeBranch = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)
)

// Init writes the repo config, .gitignore entries and CI workflow into dir, then
// creates the labels. Existing config and workflow files are left alone, so it
// can be re-run, for example to create labels for a new domain. It commits
// nothing. A nil c skips only the labels. Nothing is written if version isn't
// pinned or an existing config is invalid.
func Init(ctx context.Context, dir string, c gh.Client, version string) error {
	if !pinnedVersion.MatchString(version) {
		return fmt.Errorf("a pinned version is required, such as --version v1.2.3 or a commit hash, got %q: "+
			"CI installs gitloop at this version, and latest, devel or a branch name could change what it runs without a review", version)
	}
	repo, configText, err := loadOrDefaultConfig(dir)
	if err != nil {
		return err
	}
	workflow, err := renderWorkflow(version, repo.BaseBranch)
	if err != nil {
		return err
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := writeIfAbsent(root, repoConfigFile, configText); err != nil {
		return err
	}
	if err := appendGitignore(root); err != nil {
		return err
	}
	if err := writeIfAbsent(root, workflowFile, []byte(workflow)); err != nil {
		return err
	}

	if c == nil {
		return nil
	}
	if err := c.EnsureLabels(ctx, requiredLabels(repo)); err != nil {
		return fmt.Errorf("files written, but labels not created: %w", err)
	}
	return nil
}

// loadOrDefaultConfig returns the repo config in dir, or the shipped one if dir
// has none yet.
func loadOrDefaultConfig(dir string) (*config.Repo, []byte, error) {
	data, err := gitx.Repo{Dir: dir}.ReadRegularFile(repoConfigFile)
	if errors.Is(err, fs.ErrNotExist) {
		data, err = templates.ReadFile("templates/config.yml.tmpl")
	}
	if err != nil {
		return nil, nil, fmt.Errorf("read repo config: %w", err)
	}
	repo, err := config.ParseRepo(data)
	if err != nil {
		return nil, nil, err
	}
	return repo, data, nil
}

func renderWorkflow(version, baseBranch string) (string, error) {
	if !workflowSafeBranch.MatchString(baseBranch) {
		return "", fmt.Errorf("base branch %q has characters gitloop can't write into the workflow", baseBranch)
	}
	// GitHub's own ${{ }} collides with the default delimiters.
	tmpl, err := template.New("gitloop.yml.tmpl").Delims("[[", "]]").ParseFS(templates, "templates/gitloop.yml.tmpl")
	if err != nil {
		return "", err
	}
	var out bytes.Buffer
	data := struct{ Version, BaseBranch string }{version, baseBranch}
	if err := tmpl.Execute(&out, data); err != nil {
		return "", err
	}
	return out.String(), nil
}

// requiredLabels returns every label gitloop uses in a repo with this config.
func requiredLabels(repo *config.Repo) []string {
	labels := append(state.StatusLabels(), state.LabelDecision, state.LabelTask)
	for _, d := range repo.DomainNames() {
		labels = append(labels, state.DomainLabel(d))
	}
	return labels
}

func writeIfAbsent(root *os.Root, rel string, content []byte) error {
	if err := root.MkdirAll(path.Dir(rel), 0o755); err != nil {
		return err
	}
	f, err := root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = f.Write(content)
	return errors.Join(err, f.Close())
}

// appendGitignore adds the entries .gitignore lacks, on lines of their own.
func appendGitignore(root *os.Root) error {
	existing, err := root.ReadFile(gitignoreFile)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	have := map[string]bool{}
	for _, line := range strings.Split(string(existing), "\n") {
		have[strings.TrimSpace(line)] = true
	}
	var add strings.Builder
	if len(existing) > 0 && existing[len(existing)-1] != '\n' {
		add.WriteByte('\n')
	}
	missing := false
	for _, entry := range gitignoreEntries {
		if !have[entry] {
			missing = true
			add.WriteString(entry + "\n")
		}
	}
	if !missing {
		return nil
	}
	f, err := root.OpenFile(gitignoreFile, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	_, err = f.WriteString(add.String())
	return errors.Join(err, f.Close())
}
