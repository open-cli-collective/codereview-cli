package datalifecycle

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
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

func stillCurrent() error { return nil }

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
	if err := RenameProfiles(context.Background(), nil, renames, stillCurrent, func() error {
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
		_ = RenameProfiles(context.Background(), nil, renames, stillCurrent, func() error { panic("killed") })
	}()
	if profile() != "home" {
		t.Fatalf("run under %q after the cut-off rename, want home", profile())
	}
	saved := false
	if err := RenameProfiles(context.Background(), nil, renames, stillCurrent, func() error { saved = true; return nil }); err != nil || !saved {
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
			if err := RenameProfiles(context.Background(), nil, map[string]string{"work": "home"}, stillCurrent, save); !errors.Is(err, ErrProfileBusy) {
				t.Errorf("RenameProfiles = %v, want ErrProfileBusy", err)
			}
			if profile() != "work" {
				t.Errorf("run moved to %q", profile())
			}
			if err := RenameProfiles(context.Background(), nil, map[string]string{"other": "home"}, stillCurrent, func() error { return nil }); err != nil {
				t.Errorf("renaming an idle profile = %v", err)
			}
		})
	}
}

func TestRenameProfilesWithoutALedgerOnlySaves(t *testing.T) {
	statedirtest.Hermetic(t)
	saved := false
	if err := RenameProfiles(context.Background(), nil, map[string]string{"work": "home"}, stillCurrent, func() error { saved = true; return nil }); err != nil || !saved {
		t.Fatalf("RenameProfiles = %v, saved %v", err, saved)
	}
}

func shortenProfileWaits(t *testing.T) {
	t.Helper()
	hold, rename := holdProfileWait, renameProfileWait
	holdProfileWait, renameProfileWait = 100*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { holdProfileWait, renameProfileWait = hold, rename })
}

func TestRenameProfilesRefusesANameInUse(t *testing.T) {
	_, profile := seedRenameLedger(t)
	shortenProfileWaits(t)
	save := func() error { t.Error("config saved while a review starts"); return nil }
	// "home" is the new name: a review can still run under a removed profile.
	for _, name := range []string{"work", " home "} {
		release, err := HoldProfile(context.Background(), name, nil)
		if err != nil {
			t.Fatal(err)
		}
		second, err := HoldProfile(context.Background(), name, nil)
		if err != nil {
			t.Fatalf("second review under the profile = %v", err)
		}
		second()
		if err := RenameProfiles(context.Background(), nil, map[string]string{"work": "home"}, stillCurrent, save); !errors.Is(err, ErrProfileBusy) {
			t.Errorf("rename while %q is in use = %v, want ErrProfileBusy", name, err)
		}
		release()
	}
	// A name that differs only by case has a lock of its own.
	release, err := HoldProfile(context.Background(), "WORK", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := RenameProfiles(context.Background(), nil, map[string]string{"work": "Work"}, stillCurrent, stillCurrent); err != nil {
		t.Errorf("rename by letter case = %v", err)
	}
	if profile() != "Work" {
		t.Errorf("run under %q, want Work", profile())
	}
}

func TestHoldProfileWaitsForARename(t *testing.T) {
	seedRenameLedger(t)
	started := make(chan error, 1)
	if err := RenameProfiles(context.Background(), nil, map[string]string{"work": "home"}, stillCurrent, func() error {
		wait := holdProfileWait
		holdProfileWait = 0
		_, err := HoldProfile(context.Background(), "work", nil)
		holdProfileWait = wait
		if !errors.Is(err, ErrProfileRenaming) {
			t.Errorf("HoldProfile during a rename = %v, want ErrProfileRenaming", err)
		}
		go func() {
			release, err := HoldProfile(context.Background(), "work", nil)
			if err == nil {
				release()
			}
			started <- err
		}()
		select {
		case err := <-started:
			t.Errorf("HoldProfile returned %v before the rename finished", err)
			started <- err
		case <-time.After(150 * time.Millisecond):
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-started; err != nil {
		t.Errorf("HoldProfile after the rename = %v", err)
	}
}

func TestRenameProfilesRunTwiceAtOnceMovesOnce(t *testing.T) {
	_, profile := seedRenameLedger(t)
	gone := errors.New("no profile work")
	var renamed atomic.Bool
	current := func() error {
		if renamed.Load() {
			return gone
		}
		return nil
	}
	results := make(chan error, 2)
	for range 2 {
		go func() {
			results <- RenameProfiles(context.Background(), nil, map[string]string{"work": "home"}, current, func() error {
				time.Sleep(100 * time.Millisecond)
				renamed.Store(true)
				return nil
			})
		}()
	}
	first, second := <-results, <-results
	if first != nil || !errors.Is(second, gone) {
		t.Fatalf("renames = %v and %v, want one to succeed and one to find the profile gone", first, second)
	}
	if profile() != "home" {
		t.Errorf("run under %q, want home as in the config", profile())
	}
}

func TestRenameProfilesFailedSaveKeepsTheTargetsRecords(t *testing.T) {
	layout, profile := seedRenameLedger(t)
	run := func(use func(*ledger.Store) error) {
		t.Helper()
		store, err := ledger.Open(context.Background(), layout.LedgerDB())
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(use(store), store.Close()); err != nil {
			t.Fatal(err)
		}
	}
	run(func(store *ledger.Store) error {
		_, err := store.AllocateRun(context.Background(), ledger.AllocateRunParams{
			PRKey: "github.com_example_widget_1", PRURL: "https://github.com/example/widget/pull/1", RunID: "run-target",
			SHA: renameHead, BaseSHA: renameBase, Profile: "home", PostingIdentity: "bot",
			PostMode: ledger.PostModeLive, StartedAt: time.Now(), ArtifactPath: t.TempDir(),
		})
		return err
	})
	saveFailed := errors.New("save failed")
	if err := RenameProfiles(context.Background(), nil, map[string]string{"work": "home"}, stillCurrent, func() error { return saveFailed }); !errors.Is(err, saveFailed) {
		t.Fatalf("RenameProfiles = %v, want the save error", err)
	}
	run(func(store *ledger.Store) error {
		target, err := store.GetRun(context.Background(), "run-target")
		if target.Profile != "home" || target.Attempt != 1 || profile() != "work" {
			t.Errorf("target run under %q attempt %d, moved run under %q; want home attempt 1 and work", target.Profile, target.Attempt, profile())
		}
		return err
	})
}

const holdProfileHelperEnv = "GO_WANT_HOLD_PROFILE_HELPER_PROCESS"

func TestRenameProfilesAfterAReviewProcessDied(t *testing.T) {
	_, profile := seedRenameLedger(t)
	shortenProfileWaits(t)
	// #nosec G204 G702 -- subprocess is the current test binary with controlled test arguments.
	cmd := exec.Command(os.Args[0], "-test.run=TestHoldProfileHelperProcess")
	cmd.Env = append(os.Environ(), holdProfileHelperEnv+"=1")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || line != "ready\n" {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("helper output = %q, %v", line, err)
	}
	renames := map[string]string{"work": "home"}
	busy := RenameProfiles(context.Background(), nil, renames, stillCurrent, stillCurrent)
	killErr := cmd.Process.Kill()
	_ = cmd.Wait()
	if !errors.Is(busy, ErrProfileBusy) || killErr != nil {
		t.Fatalf("rename while another process holds the profile = %v, want ErrProfileBusy; kill = %v", busy, killErr)
	}
	if err := RenameProfiles(context.Background(), nil, renames, stillCurrent, stillCurrent); err != nil || profile() != "home" {
		t.Errorf("rename after the process died = %v, run under %q", err, profile())
	}
}

func TestHoldProfileHelperProcess(_ *testing.T) {
	if os.Getenv(holdProfileHelperEnv) != "1" {
		return
	}
	release, err := HoldProfile(context.Background(), "work", os.Stderr)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(3)
	}
	defer release()
	fmt.Println("ready")
	time.Sleep(time.Minute)
}

// Data of releases that kept it in a nested directory moves before the first
// lock file is made: both have a locks directory.
func TestHoldProfileMigratesLegacyDataFirst(t *testing.T) {
	statedirtest.Hermetic(t)
	layout, err := statepaths.DefaultLayout()
	if err != nil {
		t.Fatal(err)
	}
	legacyLock := filepath.Join(statepaths.LegacyDataRoot(layout), "locks", "old.lock")
	if err := os.MkdirAll(filepath.Dir(legacyLock), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyLock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	release, err := HoldProfile(context.Background(), "work", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := os.Stat(filepath.Join(layout.LocksRoot(), "old.lock")); err != nil {
		t.Errorf("legacy lock file = %v", err)
	}
	if legacy, err := statepaths.LegacyDataRootExists(layout); err != nil || legacy {
		t.Errorf("legacy data left = %v, %v", legacy, err)
	}
}

func TestHoldProfileWarnsWithoutALock(t *testing.T) {
	statedirtest.Hermetic(t)
	layout, err := statepaths.DefaultLayoutEnsured()
	if err != nil {
		t.Fatal(err)
	}
	// A file where the lock directory goes.
	if err := os.WriteFile(layout.LocksRoot(), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var warnings bytes.Buffer
	release, err := HoldProfile(context.Background(), "work", &warnings)
	if err != nil || !strings.Contains(warnings.String(), "proceeding without the profile lock") {
		t.Fatalf("HoldProfile = %v, warnings %q", err, warnings.String())
	}
	release()
	fail := func() error { t.Error("rename went ahead without its lock"); return nil }
	if err := RenameProfiles(context.Background(), nil, map[string]string{"work": "home"}, fail, fail); !errors.Is(err, ErrLockUnavailable) {
		t.Errorf("RenameProfiles = %v, want ErrLockUnavailable", err)
	}
}
