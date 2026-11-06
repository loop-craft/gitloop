package main

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"
)

func newRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:           "gitloop",
		Short:         "GitHub-native decision and task loop",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.AddCommand(newDecisionCmd(), newPlanCmd(), newSpawnCmd(), newStartCmd(), newTaskCmd(), newAuditCmd(), newInitCmd(), newDoctorCmd())
	return root
}

func main() {
	if err := newRootCmd().Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
