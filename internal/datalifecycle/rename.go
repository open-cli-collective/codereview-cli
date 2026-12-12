package datalifecycle

import (
	"context"
	"errors"
	"fmt"

	"github.com/open-cli-collective/codereview-cli/internal/ledger"
	"github.com/open-cli-collective/codereview-cli/internal/progress"
	"github.com/open-cli-collective/codereview-cli/internal/statepaths"
)

// ErrProfileBusy reports that a review under a profile to rename is running.
var ErrProfileBusy = errors.New("a review under this profile is in progress; wait for it to finish and retry")

// RenameProfiles renames profiles, old name to new, in the ledger and in the
// config, which save writes. A review under the new name then resumes what was
// recorded under the old one, such as a partly posted review.
//
// The ledger goes first, and moving records that moved already does nothing:
// when the process dies between the two steps the config still has the old
// name, so the same rename finishes the job. When save fails the records move
// back.
func RenameProfiles(ctx context.Context, logger *progress.Logger, renames map[string]string, save func() error) error {
	if len(renames) == 0 {
		return save()
	}
	layout, store, cleanup, err := ledger.OpenLedger(ctx, logger, "profiles.rename", "ledger", true)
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
	if err := store.RenameProfiles(ctx, renames); err != nil {
		return err
	}
	saveErr := save()
	if saveErr == nil {
		return nil
	}
	back := make(map[string]string, len(renames))
	for from, to := range renames {
		back[to] = from
	}
	if err := store.RenameProfiles(context.WithoutCancel(ctx), back); err != nil {
		return errors.Join(saveErr, fmt.Errorf("local review state already moved to the new profile name; run the rename again to finish it: %w", err))
	}
	return saveErr
}

// checkProfilesIdle fails while a process works on a run of a renamed profile:
// it would go on recording under the old name.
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
