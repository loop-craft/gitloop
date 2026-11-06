package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/spf13/cobra"

	"github.com/IlanEiland1/gitloop/internal/config"
	"github.com/IlanEiland1/gitloop/internal/gitx"
	"github.com/IlanEiland1/gitloop/internal/plan"
)

func newPlanCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "plan", Short: "Work with plan files"}
	cmd.AddCommand(&cobra.Command{
		Use:   "validate <file>",
		Short: "Check a plan file against the schema and the repo's domains",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validatePlanFile(args[0]); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s is valid\n", args[0])
			return nil
		},
	})
	return cmd
}

func validatePlanFile(file string) error {
	cfg, err := gitx.Repo{Dir: "."}.ReadRegularFile(repoConfigFile)
	if errors.Is(err, fs.ErrNotExist) {
		return errors.New("no .gitloop/config.yml here: it lists the known domains a plan is checked against; run this from the repository root")
	}
	if err != nil {
		return fmt.Errorf("read repo config: %w", err)
	}
	repo, err := config.ParseRepo(cfg)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	p, err := plan.Parse(data)
	if err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	if err := p.Validate(repo.DomainNames()); err != nil {
		return fmt.Errorf("%s is invalid:\n%w", file, err)
	}
	return nil
}
