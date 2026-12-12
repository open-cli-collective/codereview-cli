package datalifecycle

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/open-cli-collective/cli-common/statedirtest"

	"github.com/open-cli-collective/codereview-cli/internal/ledger"
	"github.com/open-cli-collective/codereview-cli/internal/runlock"
	"github.com/open-cli-collective/codereview-cli/internal/statepaths"
)

const (
	renameHead = "1111111111111111111111111111111111111111"
	renameBase = "2222222222222222222222222222222222222222"
)

// seedRenameLedger records one unfinished live run under profile work and
// returns a reader of the run's profile.
func seedRenameLedger(t *testing.T) (statepaths.Layout, func() string) {
	t.Helper()
	statedirtest.Hermetic(t)
	layout, err := statepaths.DefaultLayoutEnsured()
	if err != nil {
		t.Fatal(err)
	}
	withStore := func(use func(*ledger.Store) error) {
		t.Helper()
		store, err := ledger.Open(context.Background(), layout.LedgerDB())
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(use(store), store.Close()); err != nil {
			t.Fatal(err)
		}
	}
	withStore(func(store *ledger.Store) error {
		_, err := store.AllocateRun(context.Background(), ledger.AllocateRunParams{
			PRKey: "github.com_example_widget_1", PRURL: "https://github.com/example/widget/pull/1", RunID: "run-1",
			SHA: renameHead, BaseSHA: renameBase, Profile: "work", PostingIdentity: "bot",
			PostMode: ledger.PostModeLive, StartedAt: time.Now(), ArtifactPath: t.TempDir(),
		})
		return err
	})
	return layout, func() (profile string) {
		t.Helper()
		withStore(func(store *ledger.Store) error {
			run, err := store.GetRun(context.Background(), "run-1")
			profile = run.Profile
			return err
		})
		return profile
	}
}

func TestRenameProfilesMovesStateWithTheConfig(t *testing.T) {
	_, profile := seedRenameLedger(t)
	renames := map[string]string{"work": "home"}

	saveFailed := errors.New("save failed")
	during := ""
	if err := RenameProfiles(context.Background(), nil, renames, func() error {
		during = profile()
		return saveFailed
	}); !errors.Is(err, saveFailed) {
		t.Fatalf("RenameProfiles = %v, want the save error", err)
	}
	if during != "home" || profile() != "work" {
		t.Fatalf("run under %q during the save and %q after it failed; want home, then work", during, profile())
	}

	// The first rename is cut off before the config is saved: the records have
	// moved and the config has not. Running it again saves the config.
	func() {
		defer func() { _ = recover() }()
		_ = RenameProfiles(context.Background(), nil, renames, func() error { panic("killed") })
	}()
	if profile() != "home" {
		t.Fatalf("run under %q after the cut-off rename, want home", profile())
	}
	saved := false
	if err := RenameProfiles(context.Background(), nil, renames, func() error { saved = true; return nil }); err != nil || !saved {
		t.Fatalf("second rename = %v, saved %v", err, saved)
	}
	if profile() != "home" {
		t.Fatalf("run under %q, want home", profile())
	}
}

func TestRenameProfilesRefusesWhileAReviewRuns(t *testing.T) {
	layout, profile := seedRenameLedger(t)
	activity, err := layout.RunActivityLock("run-1")
	if err != nil {
		t.Fatal(err)
	}
	key, err := layout.RunKeyLockFile("github.com_example_widget_1", renameHead, renameBase, "work", "bot")
	if err != nil {
		t.Fatal(err)
	}
	for name, acquire := range map[string]func() (*runlock.Lock, error){
		"activity lock":   func() (*runlock.Lock, error) { return runlock.AcquireShared(activity) },
		"resume-key lock": func() (*runlock.Lock, error) { return runlock.Acquire(key) },
	} {
		t.Run(name, func(t *testing.T) {
			lock, err := acquire()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = lock.Release() }()
			save := func() error { t.Error("config saved while a review runs"); return nil }
			if err := RenameProfiles(context.Background(), nil, map[string]string{"work": "home"}, save); !errors.Is(err, ErrProfileBusy) {
				t.Errorf("RenameProfiles = %v, want ErrProfileBusy", err)
			}
			if profile() != "work" {
				t.Errorf("run moved to %q", profile())
			}
			if err := RenameProfiles(context.Background(), nil, map[string]string{"other": "home"}, func() error { return nil }); err != nil {
				t.Errorf("renaming an idle profile = %v", err)
			}
		})
	}
}

func TestRenameProfilesWithoutALedgerOnlySaves(t *testing.T) {
	statedirtest.Hermetic(t)
	saved := false
	if err := RenameProfiles(context.Background(), nil, map[string]string{"work": "home"}, func() error { saved = true; return nil }); err != nil || !saved {
		t.Fatalf("RenameProfiles = %v, saved %v", err, saved)
	}
}
