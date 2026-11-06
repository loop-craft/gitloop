package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/IlanEiland1/gitloop/internal/config"
	"github.com/IlanEiland1/gitloop/internal/gh"
	"github.com/IlanEiland1/gitloop/internal/gitx"
	"github.com/IlanEiland1/gitloop/internal/spawn"
)

const plansDir = ".gitloop/plans"

func newSpawnCmd() *cobra.Command {
	var since string
	cmd := &cobra.Command{
		Use:   "spawn",
		Short: "Create issues from merged plans (run by CI)",
		Long: "Create task and delegated-decision issues from the plans changed since a commit. " +
			"An empty or all-zero --changed-since scans every plan. Spawning is idempotent.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runSpawn(cmd.Context(), cmd, since)
		},
	}
	cmd.Flags().StringVar(&since, "changed-since", "", "commit to compare HEAD against; empty or all zeros scans all plans")
	return cmd
}

func runSpawn(ctx context.Context, cmd *cobra.Command, since string) error {
	// CI has no ~/.gitloop/config.yml, so only the checkout's repo config is read.
	checkout, err := primaryCheckout(ctx)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(filepath.Join(checkout.Dir, ".gitloop", "config.yml"))
	if err != nil {
		return fmt.Errorf("read repo config: %w", err)
	}
	repo, err := config.ParseRepo(data)
	if err != nil {
		return err
	}
	slug := os.Getenv("GITHUB_REPOSITORY")
	if slug == "" {
		if slug, err = originSlug(ctx); err != nil {
			return err
		}
	}
	client, err := gh.New(ctx, slug)
	if err != nil {
		return err
	}
	files, err := changedPlanFiles(ctx, checkout, since)
	if err != nil {
		return err
	}

	var errs []error
	for _, file := range files {
		content, err := os.ReadFile(filepath.Join(checkout.Dir, file))
		if errors.Is(err, fs.ErrNotExist) {
			continue // deleted in the range
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		res, err := spawn.RunFile(ctx, client, repo, file, content, repo.BaseBranch)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		fmt.Fprintf(cmd.OutOrStdout(), "%s: created %v, existing %v\n", file, res.Created, res.Existing)
	}
	return errors.Join(errs...)
}

// changedPlanFiles lists the plan files to spawn from. An empty or all-zero
// since (GitHub's event.before on a new branch) means every plan.
func changedPlanFiles(ctx context.Context, repo gitx.Repo, since string) ([]string, error) {
	if strings.Trim(since, "0") == "" {
		all, err := filepath.Glob(filepath.Join(repo.Dir, plansDir, "*.yml"))
		if err != nil {
			return nil, err
		}
		for i := range all {
			if all[i], err = filepath.Rel(repo.Dir, all[i]); err != nil {
				return nil, err
			}
		}
		return planFilesOnly(all), nil
	}
	changed, err := repo.DiffNames(ctx, since)
	if err != nil {
		return nil, fmt.Errorf("list plans changed since %s: %w", since, err)
	}
	paths := make([]string, len(changed))
	for i, f := range changed {
		paths[i] = f.Path
	}
	return planFilesOnly(paths), nil
}

// planFilesOnly keeps the .yml files directly under .gitloop/plans, so that
// ".failed" drafts and other files are ignored. A .yml whose name is not
// decision-<id>.yml is kept, so that spawn reports it rather than skipping it.
func planFilesOnly(paths []string) []string {
	var out []string
	for _, p := range paths {
		p = filepath.ToSlash(p)
		if path.Dir(p) == plansDir && strings.HasSuffix(p, ".yml") {
			out = append(out, p)
		}
	}
	return out
}
