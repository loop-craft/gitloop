package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/loop-craft/gitloop/internal/gh"
	"github.com/loop-craft/gitloop/internal/initcmd"
)

func newInitCmd() *cobra.Command {
	var version string
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Set this repository up for gitloop",
		Long: "Write .gitloop/config.yml, .gitignore entries and .github/workflows/gitloop.yml, and create the labels. " +
			"Existing config and workflow files are left alone. Nothing is committed or pushed. " +
			"--version is required: it is the gitloop version CI installs, and must be pinned.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			checkout, err := primaryCheckout(ctx)
			if err != nil {
				return err
			}
			client, clientErr := optionalClient(ctx)
			return runInit(ctx, cmd.OutOrStdout(), checkout.Dir, client, clientErr, version)
		},
	}
	cmd.Flags().StringVar(&version, "version", "", "gitloop version for CI to install, such as v1.2.3 or a commit hash")
	return cmd
}

func runInit(ctx context.Context, w io.Writer, dir string, c gh.Client, clientErr error, version string) error {
	if err := initcmd.Init(ctx, dir, c, version); err != nil {
		return err
	}
	fmt.Fprintln(w, "Wrote the gitloop config, .gitignore entries and CI workflow; existing config and workflow files were left alone. Review and commit them.")
	fmt.Fprintln(w, "On a public repo, GitHub won't start the workflow until an Actions policy allows pull_request_target and push for .github/workflows/gitloop.yml; see the README.")
	if c == nil {
		fmt.Fprintf(w, "GitHub labels were not created: %v\nRun gitloop init again once authenticated.\n", clientErr)
	}
	return nil
}

func newDoctorCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Check this repository's gitloop setup",
		Long:  "Report on git, GitHub auth, the repo and user config, the CI workflow, labels and the required check. Exit non-zero only on errors.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			dir := "." // outside a repository, so that the git check reports it
			if checkout, err := primaryCheckout(ctx); err == nil {
				dir = checkout.Dir
			}
			o := initcmd.DoctorOptions{Dir: dir}
			o.Client, o.ClientErr = optionalClient(ctx)
			if home, err := os.UserHomeDir(); err == nil {
				o.UserConfigPath = filepath.Join(home, ".gitloop", "config.yml")
			}
			return printFindings(cmd.OutOrStdout(), initcmd.Doctor(ctx, o))
		},
	}
}

func printFindings(w io.Writer, findings []initcmd.Finding) error {
	errs := 0
	for _, f := range findings {
		fmt.Fprintf(w, "[%s] %s: %s\n", f.Severity, f.Name, f.Detail)
		if f.Severity == initcmd.Error {
			errs++
		}
	}
	if errs > 0 {
		return fmt.Errorf("gitloop doctor found %d error(s)", errs)
	}
	return nil
}

// optionalClient builds a client for the origin remote. It returns a nil Client
// and the reason if it can't, for the commands that still work without one.
func optionalClient(ctx context.Context) (gh.Client, error) {
	slug, err := originSlug(ctx)
	if err != nil {
		return nil, err
	}
	return gh.New(ctx, slug)
}
