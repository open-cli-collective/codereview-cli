package datalifecycle

import (
	"context"
	"errors"
	"os"
	"runtime"
	"testing"

	"github.com/open-cli-collective/codereview-cli/internal/runlock"
)

// On Unix a claim unlinks the activity lock file before it releases the lock,
// so no process can lock the file in between and be left holding an unlinked
// one.
func TestRunClaimRemovesLockFileWhileStillHoldingIt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows refuses to delete a lock file held open")
	}
	layout := testLayout(t)
	claim, busy, err := claimRunID(layout, "gone", false)
	if err != nil || busy {
		t.Fatalf("claimRunID = busy %v, %v", busy, err)
	}
	var removes int
	var lockedDuringRemove error
	removeLockFile = func(path string) error {
		removes++
		if lock, err := runlock.AcquireShared(path); err == nil {
			_ = lock.Release()
		} else {
			lockedDuringRemove = err
		}
		return os.Remove(path)
	}
	defer func() { removeLockFile = os.Remove }()

	claim.release(true)

	if removes != 1 || !errors.Is(lockedDuringRemove, runlock.ErrHeld) {
		t.Fatalf("lock file removed %d time(s); lock during removal = %v, want still held (ErrHeld)", removes, lockedDuringRemove)
	}
}

// A HoldRun that locks a file a prune unlinked after it was opened sees the
// path now names another file, and retries until it holds that one, so a
// prune claiming the run finds it busy.
func TestHoldRunRetriesWhenItsLockFileWasReplaced(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows refuses to delete a lock file held open")
	}
	layout := testLayout(t)
	attempts := 0
	acquireSharedLock = func(path string) (*runlock.Lock, error) {
		attempts++
		lock, err := runlock.AcquireShared(path)
		if err == nil && attempts == 1 {
			// A prune unlinks the file this attempt opened, and the next
			// opener creates a new one at the path.
			if err := os.Remove(path); err != nil {
				t.Fatalf("Remove: %v", err)
			}
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
		}
		return lock, err
	}
	defer func() { acquireSharedLock = runlock.AcquireShared }()

	release := HoldRun(context.Background(), layout, "resumed", func(warning string) { t.Fatalf("HoldRun: %s", warning) })
	defer release()

	if attempts < 2 {
		t.Fatalf("HoldRun attempts = %d, want a retry after the file was replaced", attempts)
	}
	if _, busy, err := claimRunID(layout, "resumed", false); err != nil || !busy {
		t.Fatalf("prune claim on the held run = busy %v, %v; want busy", busy, err)
	}
}
