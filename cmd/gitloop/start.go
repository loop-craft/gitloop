package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/IlanEiland1/gitloop/internal/config"
	"github.com/IlanEiland1/gitloop/internal/runner"
)

func newStartCmd() *cobra.Command {
	var once bool
	cmd := &cobra.Command{
		Use:   "start",
		Short: "Run the worker pool and decision listener",
		Long: "Recover anything a previous run left behind, then run ready tasks in your domain and " +
			"announce its open decisions. The first interrupt stops claiming and waits for running " +
			"tasks. The second cancels them and returns them to the pool.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			env, err := loadEnv(cmd.Context())
			if err != nil {
				return err
			}
			if err := checkStartable(env.user, env.repo); err != nil {
				return err
			}
			checkout, err := primaryCheckout(cmd.Context())
			if err != nil {
				return err
			}
			pool := &runner.Pool{
				Client: env.client,
				Git:    checkout,
				Cfg:    env.user.Runner,
				Repo:   env.repo,
				Login:  env.login,
				Domain: env.user.Identity.Domain,
				Out:    cmd.OutOrStdout(),
			}

			ctx, stop := context.WithCancel(cmd.Context())
			defer stop()
			sigs := make(chan os.Signal, 2)
			signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
			defer signal.Stop(sigs)
			done := make(chan struct{})
			defer close(done)
			go watchSignals(sigs, done, pool.Logf, stop, func() {
				signal.Stop(sigs) // a third interrupt kills the process the usual way
				pool.ForceStop()
			})
			return startPool(ctx, pool, once)
		},
	}
	cmd.Flags().BoolVar(&once, "once", false, "poll once, wait for the tasks it started, then exit")
	return cmd
}

// checkStartable refuses a config that would look like an idle runner, or one that
// would block every task it claimed.
func checkStartable(user *config.User, repo *config.Repo) error {
	domain := user.Identity.Domain
	if domain == "" {
		return errors.New("identity.domain is not set in ~/.gitloop/config.yml")
	}
	if _, ok := repo.Domains[domain]; !ok {
		return fmt.Errorf("unknown domain %q (configured: %v)", domain, repo.DomainNames())
	}
	if strings.TrimSpace(user.Runner.ExecCommand) == "" {
		return errors.New("runner.exec_command is not set in ~/.gitloop/config.yml")
	}
	return nil
}

// watchSignals turns the first signal into stop and the second into force, and
// returns once both have happened or done is closed. Agents run in their own
// process groups, so a terminal's ^C reaches them only through force.
func watchSignals(sigs <-chan os.Signal, done <-chan struct{}, logf func(string, ...any), stop, force func()) {
	select {
	case <-sigs:
	case <-done:
		return
	}
	logf("[start] stopped claiming, waiting for running tasks; interrupt again to cancel them and return them to the pool")
	stop()
	select {
	case <-sigs:
	case <-done:
		return
	}
	logf("[start] cancelling running tasks and returning them to the pool")
	force()
}

// startPool recovers, then polls until ctx is cancelled or, with once, polls once.
// Either way it returns only after the workers have finished.
func startPool(ctx context.Context, pool *runner.Pool, once bool) error {
	if err := pool.Recover(ctx); err != nil {
		return fmt.Errorf("recover: %w", err)
	}
	if !once {
		return pool.Run(ctx)
	}
	err := pool.Tick(ctx)
	pool.Wait()
	if ctx.Err() != nil {
		return nil // interrupted: the tick's failure is only the cancellation
	}
	return err
}
