package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/IlanEiland1/gitloop/internal/config"
	"github.com/IlanEiland1/gitloop/internal/gh"
	"github.com/IlanEiland1/gitloop/internal/gitx"
)

// cliEnv is what every command needs: a client, the configs and the acting
// user's login.
type cliEnv struct {
	client gh.Client
	repo   *config.Repo
	user   *config.User
	login  string
}

// parseRemoteSlug extracts owner/repo from a GitHub remote URL.
func parseRemoteSlug(url string) (string, error) {
	url = strings.TrimSpace(url)
	var path string
	switch {
	case strings.HasPrefix(url, "git@github.com:"):
		path = strings.TrimPrefix(url, "git@github.com:")
	case strings.HasPrefix(url, "ssh://git@github.com/"):
		path = strings.TrimPrefix(url, "ssh://git@github.com/")
	case strings.HasPrefix(url, "https://github.com/"):
		path = strings.TrimPrefix(url, "https://github.com/")
	default:
		return "", fmt.Errorf("origin remote %q is not a github.com URL", url)
	}
	path = strings.TrimSuffix(strings.TrimSuffix(path, "/"), ".git")
	owner, repo, ok := strings.Cut(path, "/")
	if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") {
		return "", fmt.Errorf("cannot read owner/repo from origin remote %q", url)
	}
	return owner + "/" + repo, nil
}

func originSlug(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, "git", "remote", "get-url", "origin").Output()
	if err != nil {
		return "", fmt.Errorf("read origin remote: %w", err)
	}
	return parseRemoteSlug(string(out))
}

// ciRepoSlug returns the repository a CI command acts on: GITHUB_REPOSITORY in
// Actions, otherwise the origin remote.
func ciRepoSlug(ctx context.Context) (string, error) {
	if slug := os.Getenv("GITHUB_REPOSITORY"); slug != "" {
		return slug, nil
	}
	return originSlug(ctx)
}

func loadEnv(ctx context.Context) (*cliEnv, error) {
	slug, err := originSlug(ctx)
	if err != nil {
		return nil, err
	}
	checkout, err := primaryCheckout(ctx)
	if err != nil {
		return nil, err
	}
	data, err := checkout.ReadRegularFile(repoConfigFile)
	if err != nil {
		return nil, fmt.Errorf("read repo config: %w", err)
	}
	repo, err := config.ParseRepo(data)
	if err != nil {
		return nil, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	user, err := config.LoadUser(filepath.Join(home, ".gitloop", "config.yml"))
	if err != nil {
		return nil, err
	}
	if user.Identity.GithubHandle == "" {
		return nil, errors.New("identity.github_handle is not set in ~/.gitloop/config.yml")
	}
	client, err := gh.New(ctx, slug)
	if err != nil {
		return nil, err
	}
	return &cliEnv{client: client, repo: repo, user: user, login: user.Identity.GithubHandle}, nil
}

// primaryCheckout returns the working tree the command was run in.
func primaryCheckout(ctx context.Context) (gitx.Repo, error) {
	out, err := exec.CommandContext(ctx, "git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return gitx.Repo{}, fmt.Errorf("find the repository root: %w", err)
	}
	return gitx.Repo{Dir: strings.TrimSpace(string(out))}, nil
}
