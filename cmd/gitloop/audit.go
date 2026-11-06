package main

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/IlanEiland1/gitloop/internal/audit"
	"github.com/IlanEiland1/gitloop/internal/gh"
)

func newAuditCmd() *cobra.Command {
	var pr int
	cmd := &cobra.Command{
		Use:   "audit",
		Short: "Run the gitloop/audit governance checks on a PR (run by CI)",
		Long:  "Print the audit report for a PR and exit non-zero if it fails or can't be completed.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if pr <= 0 {
				return fmt.Errorf("--pr must be a positive PR number, got %d", pr)
			}
			ctx := cmd.Context()
			slug, err := ciRepoSlug(ctx)
			if err != nil {
				return err
			}
			client, err := gh.New(ctx, slug)
			if err != nil {
				return err
			}
			return runAudit(ctx, cmd.OutOrStdout(), client, pr)
		},
	}
	cmd.Flags().IntVar(&pr, "pr", 0, "number of the pull request to audit")
	if err := cmd.MarkFlagRequired("pr"); err != nil {
		panic(err) // the flag was defined just above
	}
	return cmd
}

func runAudit(ctx context.Context, w io.Writer, c gh.Client, pr int) error {
	report, err := audit.Run(ctx, c, pr)
	if err != nil {
		return fmt.Errorf("gitloop/audit could not complete, failing closed: %w", err)
	}
	if _, err := fmt.Fprint(w, report); err != nil {
		return err
	}
	if !report.Passed() {
		return errors.New("gitloop/audit failed")
	}
	return nil
}
