package main

import (
	"context"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/IlanEiland1/gitloop/internal/config"
	"github.com/IlanEiland1/gitloop/internal/decision"
	"github.com/IlanEiland1/gitloop/internal/gh"
	"github.com/IlanEiland1/gitloop/internal/runner"
	"github.com/IlanEiland1/gitloop/internal/state"
)

func newTaskCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "task", Short: "Inspect and re-queue tasks"}
	cmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "List open tasks",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			env, err := loadEnv(cmd.Context())
			if err != nil {
				return err
			}
			return runTaskList(cmd.Context(), env.client, cmd.OutOrStdout())
		},
	}, &cobra.Command{
		Use:   "release <issue>",
		Short: "Put a task back in the queue, whoever holds it",
		Long: "Delete the task's claim, clear its assignees and make it status:ready. Any developer " +
			"can do this: it is how a blocked task is re-queued, and how a dead runner's task is recovered.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			env, err := loadEnv(cmd.Context())
			if err != nil {
				return err
			}
			return runTaskRelease(cmd.Context(), env.client, env.repo, args[0], cmd.OutOrStdout())
		},
	})
	return cmd
}

func runTaskList(ctx context.Context, c gh.Client, out io.Writer) error {
	tasks, err := c.ListIssues(ctx, []string{state.LabelTask}, "open")
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "TASK\tSTATUS\tDOMAIN\tASSIGNEE\tTITLE")
	for _, t := range tasks {
		fmt.Fprintf(w, "#%d\t%s\t%s\t%s\t%s\n", t.Number, labelValues(t.Labels, "status:"), labelValues(t.Labels, "domain:"), orDash(t.Assignees), t.Title)
	}
	return w.Flush()
}

// labelValues returns what follows prefix on each matching label.
func labelValues(labels []string, prefix string) string {
	var values []string
	for _, l := range labels {
		if v, ok := strings.CutPrefix(l, prefix); ok {
			values = append(values, v)
		}
	}
	return orDash(values)
}

func orDash(values []string) string {
	if len(values) == 0 {
		return "-"
	}
	return strings.Join(values, ",")
}

func runTaskRelease(ctx context.Context, c gh.Client, repo *config.Repo, arg string, out io.Writer) error {
	n, err := decision.ParseIssueArg(arg)
	if err != nil {
		return err
	}
	res, err := runner.ReleaseTask(ctx, c, repo, n)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Released task #%d: now %s (was %s), claim deleted, assignees cleared (were %s)\n",
		res.Number, state.StatusReady, orDash(res.Statuses), orDash(res.Assignees))
	for _, w := range res.Warnings {
		fmt.Fprintln(out, "warning:", w)
	}
	return nil
}
