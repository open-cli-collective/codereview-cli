package datalifecycle

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/open-cli-collective/codereview-cli/internal/ledger"
	"github.com/open-cli-collective/codereview-cli/internal/progress"
	"github.com/open-cli-collective/codereview-cli/internal/runlock"
	"github.com/open-cli-collective/codereview-cli/internal/statepaths"
)

// The profile lock is the contract between a rename and the commands that record
// review state under a profile. They hold it shared from before they load the
// profile until they exit (HoldProfile), so a rename, which holds it
// exclusively, never moves state from under one that has no run row yet. The
// operating system drops the lock of a process that dies, and nothing deletes
// the lock files.

var (
	// ErrProfileBusy reports that a profile to rename is in use.
	ErrProfileBusy = errors.New("a review under this profile, or another rename of it, is in progress; wait for it to finish and retry")
	// ErrProfileRenaming reports that a profile to work under is being renamed.
	ErrProfileRenaming = errors.New("this profile is being renamed; retry with its new name")
)

// How long to wait for a profile lock. A rename holds it only while it moves
// records and saves the config, and a review holds it for minutes, so waiting
// longer before a rename would not help. Tests shorten them.
var (
	holdProfileWait   = 10 * time.Second
	renameProfileWait = 2 * time.Second
)

// HoldProfile keeps profile from being renamed until the returned release is
// called. Callers take it before they load the profile and keep it until they
// exit. It returns ErrProfileRenaming when a rename does not finish in time.
// When the lock cannot be taken for another reason it says so on warnings
// and the caller proceeds: a rename fails without the lock, so none can run. An
// empty profile holds nothing. The wait may have been for a rename of profile,
// so callers check that it is still configured.
func HoldProfile(ctx context.Context, profile string, warnings io.Writer) (release func(), err error) {
	profile = strings.TrimSpace(profile)
	if profile == "" {
		return func() {}, nil
	}
	layout, err := profileLockLayout()
	if err != nil {
		return nil, err
	}
	path, err := layout.ProfileLock(profile)
	if err != nil {
		return nil, err
	}
	lock, err := acquireWithin(ctx, func() (*runlock.Lock, error) { return acquireCurrent(path, runlock.AcquireShared) }, holdProfileWait)
	switch {
	case err == nil:
		return func() { _ = lock.Release() }, nil
	case errors.Is(err, runlock.ErrHeld):
		return nil, fmt.Errorf("profile %q: %w", profile, ErrProfileRenaming)
	case ctx.Err() != nil:
		return nil, err
	}
	if warnings != nil {
		fmt.Fprintf(warnings, "warning: proceeding without the profile lock: %v\n", err)
	}
	return func() {}, nil
}

// lockRenamedProfiles takes the locks of every old and new name, in name order
// so two renames cannot wait for each other.
func lockRenamedProfiles(ctx context.Context, layout statepaths.Layout, renames map[string]string) (release func(), err error) {
	names := map[string]bool{}
	for from, to := range renames {
		names[from], names[to] = true, true
	}
	var locks []*runlock.Lock
	release = func() {
		for _, lock := range locks {
			_ = lock.Release()
		}
	}
	for _, name := range slices.Sorted(maps.Keys(names)) {
		path, err := layout.ProfileLock(name)
		if err != nil {
			release()
			return nil, err
		}
		lock, err := acquireWithin(ctx, func() (*runlock.Lock, error) { return acquireCurrent(path, runlock.Acquire) }, renameProfileWait)
		if err != nil {
			release()
			if errors.Is(err, runlock.ErrHeld) {
				return nil, fmt.Errorf("profile %q: %w", name, ErrProfileBusy)
			}
			return nil, fmt.Errorf("profile %q: %w: %w", name, ErrLockUnavailable, err)
		}
		locks = append(locks, lock)
	}
	return release, nil
}

// profileLockLayout returns the layout that holds the profile locks. Legacy
// data moves first: it has a locks directory of its own, which the migration
// refuses to merge into one made here.
func profileLockLayout() (statepaths.Layout, error) {
	layout, err := statepaths.DefaultLayout()
	if err != nil {
		return statepaths.Layout{}, err
	}
	return layout, statepaths.MigrateLegacyDataRoot(layout)
}

// RenameProfiles renames profiles, old name to new, in the ledger and in the
// config, which save writes. A review under the new name then resumes what was
// recorded under the old one, such as a partly posted review. It holds the
// profile locks of all names throughout, and calls current once it has them:
// current re-reads the config and fails if the rename no longer applies, as
// after the same rename in another process. Then nothing moves.
//
// The ledger goes first, and moving records that moved already does nothing:
// when the process dies between the two steps the config still has the old
// name, so the same rename finishes the job. When save fails the ledger goes
// back to what it was.
func RenameProfiles(ctx context.Context, logger *progress.Logger, renames map[string]string, current, save func() error) error {
	layout, err := profileLockLayout()
	if err != nil {
		return err
	}
	release, err := lockRenamedProfiles(ctx, layout, renames)
	if err != nil {
		return err
	}
	defer release()
	if err := current(); err != nil {
		return err
	}
	_, store, cleanup, err := ledger.OpenLedger(ctx, logger, "profiles.rename", "ledger", false)
	if err != nil {
		return err
	}
	defer cleanup()
	if store == nil {
		return save()
	}
	if err := checkProfilesIdle(ctx, layout, store, renames); err != nil {
		return err
	}
	renamed, err := store.RenameProfiles(ctx, renames)
	if err != nil {
		return err
	}
	saveErr := save()
	if saveErr == nil {
		return nil
	}
	if err := renamed.Undo(context.WithoutCancel(ctx)); err != nil {
		return errors.Join(saveErr, fmt.Errorf("local review state already moved to the new profile name; run the rename again to finish it: %w", err))
	}
	return saveErr
}

// checkProfilesIdle fails while a process works on a run of a renamed profile.
// It finds reviews of cr versions that take no profile lock.
func checkProfilesIdle(ctx context.Context, layout statepaths.Layout, store Store, renames map[string]string) error {
	runs, err := store.ListRuns(ctx)
	if err != nil {
		return err
	}
	for _, run := range runs {
		if _, renamed := renames[run.Profile]; !renamed {
			continue
		}
		held, err := runLocksHeld(layout, run)
		if err != nil {
			return err
		}
		if held {
			return fmt.Errorf("profile %q: %w (run %s)", run.Profile, ErrProfileBusy, run.RunID)
		}
	}
	return nil
}
