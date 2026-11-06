package main

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/IlanEiland1/gitloop/internal/decision"
)

func newDecisionCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "decision", Short: "Manage decisions"}

	var domain, title, body string
	newCmd := &cobra.Command{
		Use:   "new",
		Short: "Open a decision",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			env, err := loadEnv(cmd.Context())
			if err != nil {
				return err
			}
			if _, ok := env.repo.Domains[domain]; !ok {
				return fmt.Errorf("unknown domain %q (configured: %v)", domain, env.repo.DomainNames())
			}
			n, err := decision.New(cmd.Context(), env.client, domain, title, body)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Created decision #%d\n", n)
			return nil
		},
	}
	newCmd.Flags().StringVar(&domain, "domain", "", "domain the decision belongs to")
	newCmd.Flags().StringVar(&title, "title", "", "decision title")
	newCmd.Flags().StringVar(&body, "context", "", "context for the decision")
	_ = newCmd.MarkFlagRequired("domain")
	_ = newCmd.MarkFlagRequired("title")

	var listDomain string
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List open decisions",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			env, err := loadEnv(cmd.Context())
			if err != nil {
				return err
			}
			issues, err := decision.List(cmd.Context(), env.client, listDomain)
			if err != nil {
				return err
			}
			for _, i := range issues {
				fmt.Fprintf(cmd.OutOrStdout(), "#%d\t%v\t%s\n", i.Number, i.Assignees, i.Title)
			}
			return nil
		},
	}
	listCmd.Flags().StringVar(&listDomain, "domain", "", "only this domain")

	withIssue := func(use, short string, run func(cmd *cobra.Command, env *cliEnv, n int) error) *cobra.Command {
		return &cobra.Command{
			Use:   use,
			Short: short,
			Args:  cobra.MaximumNArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				arg := ""
				if len(args) > 0 {
					arg = args[0]
				}
				n, err := decision.ParseIssueArg(arg)
				if err != nil {
					return err
				}
				env, err := loadEnv(cmd.Context())
				if err != nil {
					return err
				}
				return run(cmd, env, n)
			},
		}
	}

	claimCmd := withIssue("claim <issue>", "Claim a decision", func(cmd *cobra.Command, env *cliEnv, n int) error {
		if err := decision.Claim(cmd.Context(), env.client, env.repo, n, env.login); err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Claimed decision #%d\n", n)
		return nil
	})
	releaseCmd := withIssue("release <issue>", "Release a claimed decision", func(cmd *cobra.Command, env *cliEnv, n int) error {
		if err := decision.ReleaseDecision(cmd.Context(), env.client, n, env.login); err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Released decision #%d\n", n)
		return nil
	})
	var reason string
	dismissCmd := withIssue("dismiss <issue>", "Dismiss a claimed decision", func(cmd *cobra.Command, env *cliEnv, n int) error {
		if err := decision.Dismiss(cmd.Context(), env.client, n, env.login, reason); err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Dismissed decision #%d\n", n)
		return nil
	})
	dismissCmd.Flags().StringVar(&reason, "reason", "", "why the decision is dismissed")

	sessionCmd := withIssue("session <issue>", "Deliberate on a claimed decision in a throwaway worktree", func(cmd *cobra.Command, env *cliEnv, n int) error {
		git, err := primaryCheckout(cmd.Context())
		if err != nil {
			return err
		}
		return decision.Session(cmd.Context(), env.client, git, env.user, env.repo, n, env.login, decision.Stdio{
			In:  cmd.InOrStdin(),
			Out: cmd.OutOrStdout(),
			Err: cmd.ErrOrStderr(),
		})
	})
	resolveCmd := withIssue("resolve <issue>", "Open a PR with the decision's plan", func(cmd *cobra.Command, env *cliEnv, n int) error {
		git, err := primaryCheckout(cmd.Context())
		if err != nil {
			return err
		}
		pr, err := decision.Resolve(cmd.Context(), env.client, git, env.repo, n, env.login, cmd.OutOrStdout())
		if err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Plan PR for decision #%d: #%d\n", n, pr)
		return nil
	})

	cmd.AddCommand(newCmd, listCmd, claimCmd, releaseCmd, dismissCmd, sessionCmd, resolveCmd)
	return cmd
}
