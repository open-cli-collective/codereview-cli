package datalifecycle

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/open-cli-collective/codereview-cli/internal/ledger"
	"github.com/open-cli-collective/codereview-cli/internal/runartifact"
	"github.com/open-cli-collective/codereview-cli/internal/runlock"
	"github.com/open-cli-collective/codereview-cli/internal/statepaths"
)

func TestPruneHourWindowAppliesToLiveAndDryRuns(t *testing.T) {
	layout := testLayout(t)
	now := testNow()
	store := &fakeStore{runs: []ledger.Run{
		testRun(layout, "live-9h", ledger.PostModeLive, now.Add(-9*time.Hour)),
		testRun(layout, "live-7h", ledger.PostModeLive, now.Add(-7*time.Hour)),
		testRun(layout, "dry-9h", ledger.PostModeDryRun, now.Add(-9*time.Hour)),
		testRun(layout, "dry-7h", ledger.PostModeDryRun, now.Add(-7*time.Hour)),
	}}

	result, err := Prune(context.Background(), Options{Layout: layout, Store: store, Now: testNow}, PruneOptions{
		DryRun:    true,
		Retention: RetentionPolicy{LiveMaxAge: 8 * time.Hour},
	})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if got, want := runItemIDs(result.SelectedRuns), []string{"live-9h", "dry-9h"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("selected runs = %#v, want %#v (a dry run is never kept longer than a live one)", got, want)
	}
}

// Other reviews running (the active-runs lock held shared) do not stop the
// prune; only the run whose activity lock is held survives.
func TestPruneSkipsRunWhoseActivityLockIsHeld(t *testing.T) {
	layout := testLayout(t)
	idle := testRun(layout, "idle", ledger.PostModeLive, testNow().Add(-91*24*time.Hour))
	running := testRun(layout, "running", ledger.PostModeLive, testNow().Add(-91*24*time.Hour))
	idle.ArtifactPath = filepath.Join(filepath.Dir(idle.ArtifactPath), "run-"+idle.RunID)
	running.ArtifactPath = filepath.Join(filepath.Dir(running.ArtifactPath), "run-"+running.RunID)
	for _, run := range []ledger.Run{idle, running} {
		writeFile(t, filepath.Join(run.ArtifactPath, "rollup.md"), run.RunID)
		writeFile(t, filepath.Join(layout.RunTaskLocks(run.ArtifactPath), "abandoned.lock"), "")
	}
	store := &fakeStore{runs: []ledger.Run{idle, running}}
	others, err := runlock.AcquireShared(layout.ActiveRunsLock())
	if err != nil {
		t.Fatalf("AcquireShared: %v", err)
	}
	defer func() { _ = others.Release() }()
	held := HoldRun(context.Background(), layout, running.RunID, func(warning string) { t.Fatalf("HoldRun: %s", warning) })
	defer held()

	result, err := Prune(context.Background(), Options{Layout: layout, Store: store, Now: testNow}, PruneOptions{})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if got := runItemIDs(result.DeletedRuns); !reflect.DeepEqual(got, []string{"idle"}) {
		t.Fatalf("deleted runs = %#v, want idle", got)
	}
	if got := runItemIDs(result.SkippedRuns); !reflect.DeepEqual(got, []string{"running"}) {
		t.Fatalf("skipped runs = %#v, want running", got)
	}
	if _, err := os.Stat(running.ArtifactPath); err != nil {
		t.Fatalf("running run's artifacts removed: %v", err)
	}
	if _, err := os.Stat(idle.ArtifactPath); !os.IsNotExist(err) {
		t.Fatalf("idle artifacts stat err = %v, want removed", err)
	}
	if _, err := os.Stat(layout.RunTaskLocks(idle.ArtifactPath)); !os.IsNotExist(err) {
		t.Fatalf("abandoned locks retained: %v", err)
	}
	if _, err := os.Stat(filepath.Join(layout.RunTaskLocks(running.ArtifactPath), "abandoned.lock")); err != nil {
		t.Fatal("active task locks removed")
	}
	idleLock, err := layout.RunActivityLock(idle.RunID)
	if err != nil {
		t.Fatalf("RunActivityLock: %v", err)
	}
	if _, err := os.Stat(idleLock); !os.IsNotExist(err) {
		t.Fatalf("pruned run's activity lock stat err = %v, want removed", err)
	}
}

// A live run's resume-key lock marks it in progress (cr versions before the
// activity lock hold only that one); a dry run with the same key is not
// guarded by it.
func TestPruneSkipsLiveRunWhoseResumeKeyLockIsHeld(t *testing.T) {
	layout := testLayout(t)
	live := testRun(layout, "live", ledger.PostModeLive, testNow().Add(-91*24*time.Hour))
	dry := testRun(layout, "dry", ledger.PostModeDryRun, testNow().Add(-91*24*time.Hour))
	store := &fakeStore{runs: []ledger.Run{live, dry}}
	keyLock, err := layout.RunKeyLockFile(live.PRKey, live.SHA, live.BaseSHA, live.Profile, live.PostingIdentity)
	if err != nil {
		t.Fatalf("RunKeyLockFile: %v", err)
	}
	gate, err := runlock.Acquire(keyLock)
	if err != nil {
		t.Fatalf("Acquire key lock: %v", err)
	}
	defer func() { _ = gate.Release() }()

	result, err := Prune(context.Background(), Options{Layout: layout, Store: store, Now: testNow}, PruneOptions{})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if got := runItemIDs(result.SkippedRuns); !reflect.DeepEqual(got, []string{"live"}) {
		t.Fatalf("skipped runs = %#v, want live", got)
	}
	if got := runItemIDs(result.DeletedRuns); !reflect.DeepEqual(got, []string{"dry"}) {
		t.Fatalf("deleted runs = %#v, want dry", got)
	}
}

// A run with no outcome and no lock is in progress only while it keeps
// writing artifacts; one quiet for longer than ActivityGrace (a crashed run)
// is pruned.
func TestPruneSkipsUnfinishedRunWithRecentArtifacts(t *testing.T) {
	layout := testLayout(t)
	now := time.Now().UTC()
	active := testRun(layout, "active", ledger.PostModeDryRun, now.Add(-10*time.Hour))
	crashed := testRun(layout, "crashed", ledger.PostModeDryRun, now.Add(-10*time.Hour))
	active.Outcome, crashed.Outcome = nil, nil
	writeFile(t, filepath.Join(active.ArtifactPath, "agent-logs", "reviewer.log"), "still writing")
	crashedLog := filepath.Join(crashed.ArtifactPath, "agent-logs", "reviewer.log")
	writeFile(t, crashedLog, "stopped")
	for _, path := range []string{crashedLog, filepath.Dir(crashedLog), crashed.ArtifactPath} {
		backdate(t, path, now.Add(-2*ActivityGrace))
	}
	// The crashed run took its activity lock and exited without releasing
	// the file.
	HoldRun(context.Background(), layout, crashed.RunID, func(warning string) { t.Fatalf("HoldRun: %s", warning) })()
	store := &fakeStore{runs: []ledger.Run{active, crashed}}

	result, err := Prune(context.Background(), Options{Layout: layout, Store: store, Now: func() time.Time { return now }}, PruneOptions{
		Retention: RetentionPolicy{LiveMaxAge: 8 * time.Hour},
	})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if got := runItemIDs(result.SkippedRuns); !reflect.DeepEqual(got, []string{"active"}) {
		t.Fatalf("skipped runs = %#v, want active", got)
	}
	if got := runItemIDs(result.DeletedRuns); !reflect.DeepEqual(got, []string{"crashed"}) {
		t.Fatalf("deleted runs = %#v, want crashed", got)
	}
}

// An unfinished run that never took its activity lock may belong to an older
// cr still working on it, so it counts as in progress until its artifacts
// have been quiet for LegacyActivityGrace. Probing it leaves no lock file
// behind, so the next pass still sees it as never locked.
func TestPruneGivesNeverLockedUnfinishedRunsLegacyGrace(t *testing.T) {
	layout := testLayout(t)
	now := time.Now().UTC()
	quietHours := func(id string, quiet time.Duration) ledger.Run {
		run := testRun(layout, id, ledger.PostModeDryRun, now.Add(-30*time.Hour))
		run.Outcome = nil
		log := filepath.Join(run.ArtifactPath, "agent-logs", "reviewer.log")
		writeFile(t, log, "working")
		for _, path := range []string{log, filepath.Dir(log), run.ArtifactPath} {
			backdate(t, path, now.Add(-quiet))
		}
		return run
	}
	older := quietHours("older-cr", 2*time.Hour)
	abandoned := quietHours("abandoned", LegacyActivityGrace+time.Hour)
	store := &fakeStore{runs: []ledger.Run{older, abandoned}}
	opts := Options{Layout: layout, Store: store, Now: func() time.Time { return now }}
	prune := PruneOptions{Retention: RetentionPolicy{LiveMaxAge: 8 * time.Hour}}

	for pass := 1; pass <= 2; pass++ {
		result, err := Prune(context.Background(), opts, prune)
		if err != nil {
			t.Fatalf("Prune pass %d: %v", pass, err)
		}
		if got := runItemIDs(result.SkippedRuns); !reflect.DeepEqual(got, []string{"older-cr"}) {
			t.Fatalf("pass %d skipped runs = %#v, want older-cr", pass, got)
		}
		if pass == 1 && !reflect.DeepEqual(runItemIDs(result.DeletedRuns), []string{"abandoned"}) {
			t.Fatalf("pass 1 deleted runs = %#v, want abandoned", runItemIDs(result.DeletedRuns))
		}
		path, err := layout.RunActivityLock(older.RunID)
		if err != nil {
			t.Fatalf("RunActivityLock: %v", err)
		}
		if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("pass %d left an activity lock file for the never-locked run: %v", pass, err)
		}
	}
}

func TestPruneRemovesRowsWhoseArtifactsAreGone(t *testing.T) {
	layout := testLayout(t)
	now := testNow()
	gone := testRun(layout, "gone", ledger.PostModeLive, now.Add(-2*time.Hour))
	young := testRun(layout, "young", ledger.PostModeLive, now.Add(-ActivityGrace/2))
	present := testRun(layout, "present", ledger.PostModeLive, now.Add(-2*time.Hour))
	running := testRun(layout, "running", ledger.PostModeLive, now.Add(-2*time.Hour))
	unsafe := testRun(layout, "unsafe", ledger.PostModeLive, now.Add(-2*time.Hour))
	unsafe.ArtifactPath = filepath.Join(t.TempDir(), "outside", "run-unsafe")
	writeFile(t, filepath.Join(present.ArtifactPath, "rollup.md"), "present")
	store := &fakeStore{runs: []ledger.Run{gone, young, present, running, unsafe}}
	held := HoldRun(context.Background(), layout, running.RunID, func(warning string) { t.Fatalf("HoldRun: %s", warning) })
	defer held()
	opts := Options{Layout: layout, Store: store, Now: testNow}

	dry, err := Prune(context.Background(), opts, PruneOptions{DryRun: true})
	if err != nil {
		t.Fatalf("Prune dry run: %v", err)
	}
	if got := runItemIDs(dry.MissingArtifactRuns); !reflect.DeepEqual(got, []string{"gone"}) {
		t.Fatalf("dry-run missing-artifact rows = %#v, want gone", got)
	}
	if len(store.deleted) != 0 {
		t.Fatalf("dry run deleted %#v", store.deleted)
	}

	result, err := Prune(context.Background(), opts, PruneOptions{})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if got := runItemIDs(result.MissingArtifactRuns); !reflect.DeepEqual(got, []string{"gone"}) {
		t.Fatalf("missing-artifact rows = %#v, want gone", got)
	}
	if got := runItemIDs(result.SkippedRuns); !reflect.DeepEqual(got, []string{"running"}) {
		t.Fatalf("skipped runs = %#v, want running", got)
	}
	if len(result.DeletedRuns) != 0 {
		t.Fatalf("deleted runs = %#v, want none inside the window", result.DeletedRuns)
	}
	for _, id := range []string{"young", "present", "running", "unsafe"} {
		if _, err := store.Get(id); err != nil {
			t.Fatalf("row %s removed: %v", id, err)
		}
	}
	if _, err := store.Get("gone"); !errors.Is(err, ledger.ErrNotFound) {
		t.Fatalf("row gone survived: %v", err)
	}
}

// With no runs tree at all every row would look stale, so none is removed.
func TestPruneKeepsRowsWhenRunsTreeIsMissing(t *testing.T) {
	layout := testLayout(t)
	if err := os.RemoveAll(filepath.Join(layout.DataRoot, "runs")); err != nil {
		t.Fatalf("RemoveAll runs: %v", err)
	}
	store := &fakeStore{runs: []ledger.Run{testRun(layout, "row", ledger.PostModeLive, testNow().Add(-2*time.Hour))}}

	result, err := Prune(context.Background(), Options{Layout: layout, Store: store, Now: testNow}, PruneOptions{})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if len(result.MissingArtifactRuns) != 0 || len(store.deleted) != 0 {
		t.Fatalf("missing-artifact rows = %#v deleted = %#v, want none", result.MissingArtifactRuns, store.deleted)
	}
}

// --keep-last keeps a run by count, but its workspace still goes once it has
// sat idle past the configured window, unless a running review holds it.
func TestPruneRemovesWorkspacesIdlePastWindow(t *testing.T) {
	layout := testLayout(t)
	now := testNow()
	root := layout.WorkspacesRoot()
	kept := testRun(layout, "kept", ledger.PostModeLive, now.Add(-30*time.Hour))
	held := testRun(layout, "held", ledger.PostModeDryRun, now.Add(-30*time.Hour))
	writeFile(t, filepath.Join(kept.ArtifactPath, "rollup.md"), "kept")
	writeFile(t, filepath.Join(held.ArtifactPath, "rollup.md"), "held")
	idle := writeWorkspace(t, root, "aaaaaaaaaaaa", kept.ArtifactPath)
	recent := writeWorkspace(t, root, "bbbbbbbbbbbb", kept.ArtifactPath)
	heldIdle := writeWorkspace(t, root, "cccccccccccc", held.ArtifactPath)
	backdateWorkspace(t, idle, now.Add(-9*time.Hour))
	backdateWorkspace(t, recent, now.Add(-time.Hour))
	backdateWorkspace(t, heldIdle, now.Add(-9*time.Hour))
	store := &fakeStore{runs: []ledger.Run{kept, held}}
	lock := HoldRun(context.Background(), layout, held.RunID, func(warning string) { t.Fatalf("HoldRun: %s", warning) })
	defer lock()
	keep := 1

	result, err := Prune(context.Background(), Options{Layout: layout, Store: store, Now: testNow}, PruneOptions{
		KeepLast:  &keep,
		Retention: RetentionPolicy{LiveMaxAge: 8 * time.Hour},
	})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if len(result.DeletedRuns) != 0 {
		t.Fatalf("deleted runs = %#v, want none (keep-last 1 per mode)", result.DeletedRuns)
	}
	if got := orphanPaths(result.OrphansRemoved); !reflect.DeepEqual(got, []string{idle}) {
		t.Fatalf("removed = %#v, want only the idle workspace of the idle run", got)
	}
	for _, path := range []string{recent, heldIdle} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("%s removed: %v", path, err)
		}
	}
}

// A workspace whose run directory is gone is still kept while a review holds
// that run, and removed once it lets go.
func TestPruneKeepsOrphanedWorkspaceOfHeldRun(t *testing.T) {
	layout := testLayout(t)
	runDir := filepath.Join(layout.DataRoot, "runs", "github_owner_repo_1", "a", "b", "s", "run-starting")
	workspace := writeWorkspace(t, layout.WorkspacesRoot(), "dddddddddddd", runDir)
	store := &fakeStore{}
	lock := HoldRun(context.Background(), layout, "starting", func(warning string) { t.Fatalf("HoldRun: %s", warning) })
	opts := Options{Layout: layout, Store: store, Now: testNow}

	if _, err := Prune(context.Background(), opts, PruneOptions{}); err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if _, err := os.Stat(workspace); err != nil {
		t.Fatalf("workspace of a held run removed: %v", err)
	}
	lock()
	result, err := Prune(context.Background(), opts, PruneOptions{})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if got := orphanPaths(result.OrphansRemoved); !reflect.DeepEqual(got, []string{workspace}) {
		t.Fatalf("removed = %#v, want the released workspace", got)
	}
}

func TestPruneKeepsOrphanArtifactsOfHeldRun(t *testing.T) {
	layout := testLayout(t)
	orphan := testRun(layout, "run-abc", ledger.PostModeLive, testNow())
	writeFile(t, filepath.Join(orphan.ArtifactPath, "rollup.md"), "orphan")
	backdate(t, orphan.ArtifactPath, testNow().Add(-2*OrphanGrace))
	store := &fakeStore{}
	lock := HoldRun(context.Background(), layout, "abc", func(warning string) { t.Fatalf("HoldRun: %s", warning) })
	opts := Options{Layout: layout, Store: store, Now: testNow}

	result, err := Prune(context.Background(), opts, PruneOptions{})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if len(result.OrphansRemoved) != 0 {
		t.Fatalf("orphans removed = %#v, want the held run's directory kept", result.OrphansRemoved)
	}
	lock()
	result, err = Prune(context.Background(), opts, PruneOptions{})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if got := orphanPaths(result.OrphansRemoved); !reflect.DeepEqual(got, []string{orphan.ArtifactPath}) {
		t.Fatalf("orphans removed = %#v, want %s", got, orphan.ArtifactPath)
	}
}

// A short window shortens the orphan grace, down to ActivityGrace.
func TestPruneShortWindowShortensOrphanGrace(t *testing.T) {
	layout := testLayout(t)
	stale := testRun(layout, "run-stale", ledger.PostModeLive, testNow())
	fresh := testRun(layout, "run-fresh", ledger.PostModeLive, testNow())
	writeFile(t, filepath.Join(stale.ArtifactPath, "rollup.md"), "stale")
	writeFile(t, filepath.Join(fresh.ArtifactPath, "rollup.md"), "fresh")
	backdate(t, stale.ArtifactPath, testNow().Add(-9*time.Hour))
	backdate(t, fresh.ArtifactPath, testNow().Add(-7*time.Hour))

	result, err := Prune(context.Background(), Options{Layout: layout, Store: &fakeStore{}, Now: testNow}, PruneOptions{
		Retention: RetentionPolicy{LiveMaxAge: 8 * time.Hour},
	})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if got := orphanPaths(result.OrphansRemoved); !reflect.DeepEqual(got, []string{stale.ArtifactPath}) {
		t.Fatalf("orphans removed = %#v, want only the one older than the 8h window", got)
	}
}

func TestPruneSweepsStaleActivityLocks(t *testing.T) {
	layout := testLayout(t)
	row := testRun(layout, "row", ledger.PostModeLive, testNow())
	writeFile(t, filepath.Join(row.ArtifactPath, "rollup.md"), "row")
	store := &fakeStore{runs: []ledger.Run{row}}
	lockPath := func(runID string) string {
		t.Helper()
		path, err := layout.RunActivityLock(runID)
		if err != nil {
			t.Fatalf("RunActivityLock: %v", err)
		}
		return path
	}
	for _, id := range []string{"stale", "young", "held", "row"} {
		writeFile(t, lockPath(id), "")
	}
	for _, id := range []string{"stale", "held", "row"} {
		backdate(t, lockPath(id), testNow().Add(-2*ActivityGrace))
	}
	held, err := runlock.AcquireShared(lockPath("held"))
	if err != nil {
		t.Fatalf("AcquireShared: %v", err)
	}
	defer func() { _ = held.Release() }()

	if _, err := Prune(context.Background(), Options{Layout: layout, Store: store, Now: testNow}, PruneOptions{}); err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if _, err := os.Stat(lockPath("stale")); !os.IsNotExist(err) {
		t.Fatalf("stale lock stat err = %v, want removed", err)
	}
	for _, id := range []string{"young", "held", "row"} {
		if _, err := os.Stat(lockPath(id)); err != nil {
			t.Fatalf("%s lock removed: %v", id, err)
		}
	}
}

func TestPruneGuardedRunsBesideActiveReviewsButNotBesideAnotherPrune(t *testing.T) {
	layout := testLayout(t)
	stale := testRun(layout, "stale", ledger.PostModeLive, testNow().Add(-91*24*time.Hour))
	store := &fakeStore{runs: []ledger.Run{stale}}
	opts := Options{Layout: layout, Store: store, Now: testNow}
	var warnings []string
	warn := func(message string) { warnings = append(warnings, message) }

	prune, err := runlock.Acquire(layout.PruneLock())
	if err != nil {
		t.Fatalf("Acquire prune lock: %v", err)
	}
	if _, err := PruneGuarded(context.Background(), opts, PruneOptions{}, warn); err != nil {
		t.Fatalf("PruneGuarded beside another prune: %v", err)
	}
	if _, err := store.Get(stale.RunID); err != nil {
		t.Fatalf("run deleted while another prune held the lock: %v", err)
	}
	if len(warnings) != 0 {
		t.Fatalf("warnings = %#v, want a silent skip", warnings)
	}
	if err := prune.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}

	others, err := runlock.AcquireShared(layout.ActiveRunsLock())
	if err != nil {
		t.Fatalf("AcquireShared: %v", err)
	}
	defer func() { _ = others.Release() }()
	if _, err := PruneGuarded(context.Background(), opts, PruneOptions{}, warn); err != nil {
		t.Fatalf("PruneGuarded beside active reviews: %v", err)
	}
	if _, err := store.Get(stale.RunID); !errors.Is(err, ledger.ErrNotFound) {
		t.Fatalf("stale run survived while only other reviews ran: %v", err)
	}
}

func TestAcquirePruneLockReportsAnotherPrune(t *testing.T) {
	layout := testLayout(t)
	held, err := runlock.Acquire(layout.PruneLock())
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if _, err := AcquirePruneLock(context.Background(), layout, 50*time.Millisecond); !errors.Is(err, ErrPruneRunning) {
		t.Fatalf("AcquirePruneLock while held = %v, want ErrPruneRunning", err)
	}
	if err := held.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	lock, err := AcquirePruneLock(context.Background(), layout, time.Second)
	if err != nil {
		t.Fatalf("AcquirePruneLock once free: %v", err)
	}
	_ = lock.Release()
}

// A dry run inspects locks without creating lock files for the runs it reads.
func TestPruneDryRunCreatesNoLockFiles(t *testing.T) {
	layout := testLayout(t)
	run := testRun(layout, "old", ledger.PostModeLive, testNow().Add(-91*24*time.Hour))
	writeFile(t, filepath.Join(run.ArtifactPath, "rollup.md"), "old")
	store := &fakeStore{runs: []ledger.Run{run}}

	result, err := Prune(context.Background(), Options{Layout: layout, Store: store, Now: testNow}, PruneOptions{DryRun: true})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if got := runItemIDs(result.SelectedRuns); !reflect.DeepEqual(got, []string{"old"}) {
		t.Fatalf("selected = %#v, want old", got)
	}
	if _, err := os.Stat(layout.LocksRoot()); !os.IsNotExist(err) {
		t.Fatalf("locks dir stat err = %v, want none created by a dry run", err)
	}
}

func TestHoldRunWithoutDataRootIsNoop(t *testing.T) {
	release := HoldRun(context.Background(), statepaths.Layout{}, "run", func(warning string) {
		t.Fatalf("HoldRun without data root warned: %s", warning)
	})
	release()
}

// HoldRun fails open: a lock a prune keeps holding past the wait is reported
// through warn, and the run proceeds with a release that does nothing.
func TestHoldRunWarnsWhenPruneKeepsTheLock(t *testing.T) {
	layout := testLayout(t)
	path, err := layout.RunActivityLock("claimed")
	if err != nil {
		t.Fatalf("RunActivityLock: %v", err)
	}
	prune, err := runlock.Acquire(path)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer func() { _ = prune.Release() }()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	var warnings []string
	release := HoldRun(ctx, layout, "claimed", func(warning string) { warnings = append(warnings, warning) })
	release()
	if len(warnings) != 1 || !strings.Contains(warnings[0], "proceeding without the run activity lock") {
		t.Fatalf("warnings = %#v, want one fail-open warning", warnings)
	}
}

// backdateWorkspace moves every path workspaceLastActivity reads to `to`.
func backdateWorkspace(t *testing.T, workspace string, to time.Time) {
	t.Helper()
	for _, path := range []string{
		filepath.Join(workspace, "r", "main.go"),
		filepath.Join(workspace, "r"),
		filepath.Join(workspace, runartifact.WorkspaceOwnerFile),
		workspace,
	} {
		backdate(t, path, to)
	}
}
