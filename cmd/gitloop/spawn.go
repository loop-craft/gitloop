package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/loop-craft/gitloop/internal/config"
	"github.com/loop-craft/gitloop/internal/gh"
	"github.com/loop-craft/gitloop/internal/gitx"
	"github.com/loop-craft/gitloop/internal/spawn"
	"github.com/loop-craft/gitloop/internal/state"
)

const (
	plansDir       = ".gitloop/plans"
	repoConfigFile = ".gitloop/config.yml"
)

func newSpawnCmd() *cobra.Command {
	var since string
	cmd := &cobra.Command{
		Use:   "spawn",
		Short: "Create issues from merged plans (run by CI)",
		Long: "Create task and delegated-decision issues from the plans changed since a commit, " +
			"then from any other plan whose decision is still open, which catches a run GitHub cancelled. " +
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
	data, err := checkout.ReadRegularFile(repoConfigFile)
	if err != nil {
		return fmt.Errorf("read repo config: %w", err)
	}
	repo, err := config.ParseRepo(data)
	if err != nil {
		return err
	}
	slug, err := ciRepoSlug(ctx)
	if err != nil {
		return err
	}
	client, err := gh.New(ctx, slug)
	if err != nil {
		return err
	}
	return spawnPlans(ctx, cmd.OutOrStdout(), checkout, repo, client, since)
}

// spawnPlans spawns from the plans changed since since, then from every other
// plan whose decision is still open. A plan's decision stays open until its
// spawn finishes, so the second set catches a run GitHub cancelled: the spawn
// job's concurrency group keeps one pending run and cancels any it replaces,
// and the replacement only sees its own push. A rejected
// or unreadable plan in the second set was reported when it changed; it is
// re-checked and logged, but doesn't fail the job or comment again.
func spawnPlans(ctx context.Context, out io.Writer, checkout gitx.Repo, repo *config.Repo, client gh.Client, since string) error {
	changed, err := changedPlanFiles(ctx, checkout, since)
	if err != nil {
		return err
	}

	var errs []error
	run := func(file string, recheck bool) {
		content, err := checkout.ReadRegularFile(file)
		if errors.Is(err, fs.ErrNotExist) {
			return // deleted in the range
		}
		if err != nil && recheck {
			// It failed the job on the push that changed it.
			fmt.Fprintf(out, "%s: still unreadable: %v\n", file, err)
			return
		}
		if err != nil {
			errs = append(errs, err)
			return
		}
		res, err := spawn.RunFile(ctx, client, repo, file, content, repo.BaseBranch)
		switch {
		case err != nil && recheck && errors.Is(err, spawn.ErrRejected):
			fmt.Fprintf(out, "%s: still rejected: %v\n", file, err)
		case err != nil:
			errs = append(errs, err)
		default:
			fmt.Fprintf(out, "%s: created %v, existing %v\n", file, res.Created, res.Existing)
		}
	}
	for _, file := range changed {
		run(file, false)
	}
	pending, err := openDecisionPlanFiles(ctx, checkout, client)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for _, file := range pending {
		if !slices.Contains(changed, file) {
			run(file, true)
		}
	}
	return errors.Join(errs...)
}

// openDecisionPlanFiles lists the plan files in the checkout whose decision is
// an open gitloop decision, in decision order.
func openDecisionPlanFiles(ctx context.Context, checkout gitx.Repo, client gh.Client) ([]string, error) {
	open, err := client.ListIssues(ctx, []string{state.LabelDecision}, "open")
	if err != nil {
		return nil, fmt.Errorf("list open decisions: %w", err)
	}
	var out []string
	for _, iss := range open {
		file := path.Join(plansDir, fmt.Sprintf("decision-%d.yml", iss.Number))
		if _, err := os.Lstat(filepath.Join(checkout.Dir, filepath.FromSlash(file))); err == nil {
			out = append(out, file)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	return out, nil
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
