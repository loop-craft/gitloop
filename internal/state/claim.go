package state

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/IlanEiland1/gitloop/internal/gh"
)

// rollbackTimeout bounds cleanup that has to run after ctx is cancelled.
const rollbackTimeout = 30 * time.Second

// ClaimRef returns the ref that holds the claim on issue n.
func ClaimRef(kind string, n int) string {
	return fmt.Sprintf("refs/gitloop/claims/%s-%d", kind, n)
}

// Claim takes issue n for login by creating its claim ref, which GitHub does
// atomically, and assigning login. It returns false, nil if someone else holds
// the claim. If assigning fails, the ref is released so no half-claim remains.
func Claim(ctx context.Context, c gh.Client, kind string, n int, baseBranch, login string) (bool, error) {
	sha, err := c.BranchSHA(ctx, baseBranch)
	if err != nil {
		return false, fmt.Errorf("claim #%d: %w", n, err)
	}
	ref := ClaimRef(kind, n)
	if err := c.CreateRef(ctx, ref, sha); err != nil {
		if errors.Is(err, gh.ErrRefExists) {
			return false, nil
		}
		return false, fmt.Errorf("claim #%d: %w", n, err)
	}
	if err := c.SetAssignees(ctx, n, []string{login}); err != nil {
		// ctx may be why assigning failed; the ref must still go.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
		defer cancel()
		if delErr := c.DeleteRef(cleanup, ref); delErr != nil {
			return false, fmt.Errorf("claim #%d: %w", n, errors.Join(err, fmt.Errorf("releasing %s: %w", ref, delErr)))
		}
		return false, fmt.Errorf("claim #%d: %w", n, err)
	}
	return true, nil
}

// Release gives up the claim on issue n. Releasing an unclaimed issue is not an
// error. Assignees are cleared first: the ref is the lock, and deleting it first
// could erase the assignee of whoever claims next.
func Release(ctx context.Context, c gh.Client, kind string, n int) error {
	if err := c.SetAssignees(ctx, n, nil); err != nil {
		return fmt.Errorf("release #%d: %w", n, err)
	}
	if err := c.DeleteRef(ctx, ClaimRef(kind, n)); err != nil && !errors.Is(err, gh.ErrNotFound) {
		return fmt.Errorf("release #%d: %w", n, err)
	}
	return nil
}
