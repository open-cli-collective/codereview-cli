package datalifecycle

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/open-cli-collective/codereview-cli/internal/runlock"
	"github.com/open-cli-collective/codereview-cli/internal/statepaths"
)

// holdRunWait bounds how long HoldRun waits for a prune that holds the run's
// activity lock. A prune holds it only while it checks the run or deletes its
// row and artifact directory.
const holdRunWait = 10 * time.Second

// HoldRun takes runID's activity lock shared, which makes every prune treat
// the run as in progress until the caller releases it. Callers hold it for as
// long as they work on the run. A layout with no data root (a caller-owned
// artifact directory) has nothing to protect and yields a nil lock.
func HoldRun(ctx context.Context, layout statepaths.Layout, runID string) (*runlock.Lock, error) {
	if strings.TrimSpace(layout.DataRoot) == "" {
		return nil, nil
	}
	path, err := layout.RunActivityLock(runID)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(holdRunWait)
	for {
		lock, err := runlock.AcquireShared(path)
		if err == nil || !errors.Is(err, runlock.ErrHeld) || !time.Now().Before(deadline) {
			return lock, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}
