package datalifecycle

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/open-cli-collective/codereview-cli/internal/ledger"
	"github.com/open-cli-collective/codereview-cli/internal/runlock"
	"github.com/open-cli-collective/codereview-cli/internal/statepaths"
)

// The run activity lock is the contract between runs and prune. A run holds
// its lock shared for as long as it works on the run (HoldRun). Prune takes
// it exclusively, with a live run's resume-key lock, before it deletes the
// run (claimRun), so a run is either in progress and skipped, or claimed and
// unresumable while its data goes.

// holdRunWait bounds how long HoldRun waits for a prune that holds the run's
// activity lock. A prune holds it only while it checks the run or deletes its
// row and artifact directory.
const holdRunWait = 10 * time.Second

// HoldRun takes runID's activity lock shared, which makes every prune treat
// the run as in progress until the returned release is called. Callers hold
// it for as long as they work on the run, and take it before they rely on a
// run row they chose to resume: a prune may delete that row up to the moment
// the lock is held, so callers re-read the row afterwards. HoldRun fails
// open: when the lock cannot be taken it reports why through warn (which may
// be nil) and the run proceeds unguarded. A layout with no data root (a
// caller-owned artifact directory) has nothing to protect.
func HoldRun(ctx context.Context, layout statepaths.Layout, runID string, warn func(string)) (release func()) {
	release = func() {}
	if strings.TrimSpace(layout.DataRoot) == "" {
		return release
	}
	path, err := layout.RunActivityLock(runID)
	if err == nil {
		var lock *runlock.Lock
		lock, err = acquireWithin(ctx, func() (*runlock.Lock, error) { return acquireCurrent(path, acquireSharedLock) }, holdRunWait)
		if err == nil {
			return func() { _ = lock.Release() }
		}
	}
	if warn != nil {
		warn(fmt.Sprintf("proceeding without the run activity lock (a concurrent prune may remove this run): %v", err))
	}
	return release
}

// Seams for tests of the lock-file races; production code never replaces
// them.
var (
	acquireSharedLock = runlock.AcquireShared
	removeLockFile    = os.Remove
)

// acquireCurrent takes path's lock with acquire, and reports it as held when
// the file it locked is no longer the one at path: a prune or purge unlinked it between
// the open and the lock, and the next attempt opens the file now there.
func acquireCurrent(path string, acquire func(string) (*runlock.Lock, error)) (*runlock.Lock, error) {
	lock, err := acquire(path)
	if err != nil {
		return nil, err
	}
	if !lock.Current(path) {
		_ = lock.Release()
		return nil, runlock.ErrHeld
	}
	return lock, nil
}

// acquireWithin retries acquire while another process holds the lock, for up
// to wait. It returns runlock.ErrHeld when the lock is still held then.
func acquireWithin(ctx context.Context, acquire func() (*runlock.Lock, error), wait time.Duration) (*runlock.Lock, error) {
	deadline := time.Now().Add(wait)
	for {
		lock, err := acquire()
		if err == nil || !errors.Is(err, runlock.ErrHeld) || !time.Now().Before(deadline) {
			return lock, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// runClaim holds a run's locks exclusively, so no process can start or
// resume work on the run while prune removes its data.
type runClaim struct {
	activity     *runlock.Lock
	activityPath string
	key          *runlock.Lock
	// neverLocked reports that no run had created the activity lock file
	// before this claim: the run was started by a cr version without activity
	// locks, or never got as far as HoldRun. A lock file this claim created
	// is removed on release, so the run still reads as never locked later.
	neverLocked bool
}

// claimRun claims run unless it is in progress, which busy reports: another
// process holds its activity lock or (for a live run) its resume-key lock, or
// it has no outcome and its artifacts changed recently. Recently means within
// ActivityGrace for a run that took its activity lock, whose crash the lock
// already rules out as in progress, and within LegacyActivityGrace for one
// that never did, since an older cr may still be working on it without
// writing. The check walks only a validated run artifact directory. probe
// only inspects: a lock file that does not exist is not held, and is not
// created.
func claimRun(layout statepaths.Layout, run ledger.Run, now time.Time, probe bool) (*runClaim, bool, error) {
	claim, busy, err := claimRunLocks(layout, run, probe)
	if err != nil || busy {
		return nil, busy, err
	}
	grace := ActivityGrace
	if claim.neverLocked {
		grace = LegacyActivityGrace
	}
	if run.Outcome == nil && validateArtifactPath(layout, run.ArtifactPath) == nil && modifiedSince(run.ArtifactPath, now.Add(-grace)) {
		claim.release(false)
		return nil, true, nil
	}
	return claim, false, nil
}

// runLocksHeld reports whether another process holds one of run's locks.
func runLocksHeld(layout statepaths.Layout, run ledger.Run) (bool, error) {
	claim, busy, err := claimRunLocks(layout, run, true)
	claim.release(false)
	return busy, err
}

// claimRunLocks takes run's activity lock and, for a live run, its resume-key
// lock.
func claimRunLocks(layout statepaths.Layout, run ledger.Run, probe bool) (*runClaim, bool, error) {
	claim, busy, err := claimRunID(layout, run.RunID, probe)
	if err != nil || busy {
		return nil, busy, err
	}
	if run.PostMode == ledger.PostModeLive {
		if path, pathErr := layout.RunKeyLockFile(run.PRKey, run.SHA, run.BaseSHA, run.Profile, run.PostingIdentity); pathErr == nil && (!probe || !lockFileMissing(path)) {
			lock, err := runlock.Acquire(path)
			if errors.Is(err, runlock.ErrHeld) {
				claim.release(false)
				return nil, true, nil
			}
			if err != nil {
				claim.release(false)
				return nil, false, fmt.Errorf("%w: %w", ErrLockUnavailable, err)
			}
			claim.key = lock
		}
	}
	return claim, false, nil
}

// claimRunID takes runID's activity lock exclusively. An ID that cannot name
// a lock file was never locked by any run, so it yields an empty claim, as
// does a probe of a lock file that does not exist.
func claimRunID(layout statepaths.Layout, runID string, probe bool) (*runClaim, bool, error) {
	path, err := layout.RunActivityLock(runID)
	if err != nil {
		return &runClaim{neverLocked: true}, false, nil
	}
	neverLocked := lockFileMissing(path)
	if probe && neverLocked {
		return &runClaim{neverLocked: true}, false, nil
	}
	lock, err := runlock.Acquire(path)
	if errors.Is(err, runlock.ErrHeld) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("%w: %w", ErrLockUnavailable, err)
	}
	return &runClaim{activity: lock, activityPath: path, neverLocked: neverLocked}, false, nil
}

func lockFileMissing(path string) bool {
	_, err := os.Lstat(path)
	return errors.Is(err, fs.ErrNotExist)
}

// release drops the claim. forget also removes the activity lock file, for a
// run whose data is gone and that no process will lock again; a file this
// claim created goes in any case.
//
// On Unix the file is unlinked while the lock is still held: a process that
// opened it before the unlink cannot lock it until the release, and then
// HoldRun sees that the path no longer names that file and retries on the
// path. Windows refuses to delete a file held open, so there it goes after the
// release, and the delete fails if another process has opened it meanwhile.
func (c *runClaim) release(forget bool) {
	if c == nil {
		return
	}
	if c.key != nil {
		_ = c.key.Release()
	}
	if c.activity == nil {
		return
	}
	remove := forget || c.neverLocked
	if remove && runtime.GOOS != "windows" {
		_ = removeLockFile(c.activityPath)
	}
	_ = c.activity.Release()
	if remove && runtime.GOOS == "windows" {
		_ = removeLockFile(c.activityPath)
	}
}
