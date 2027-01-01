package pipeline

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/open-cli-collective/codereview-cli/internal/datalifecycle"
	"github.com/open-cli-collective/codereview-cli/internal/gitprovider"
	"github.com/open-cli-collective/codereview-cli/internal/gittest"
	"github.com/open-cli-collective/codereview-cli/internal/ledger"
	"github.com/open-cli-collective/codereview-cli/internal/llm"

	"github.com/open-cli-collective/codereview-cli/internal/runlock"
	"github.com/open-cli-collective/codereview-cli/internal/statepaths"
)

// Other reviews running (the active-runs lock held shared) no longer stop
// automatic retention. A run older than the live window survives while its
// activity lock is held, and the same call deletes it once the lock is free.
func TestTryPruneRetentionSkipsOnlyRunsInProgress(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	layout := statepaths.NewLayout(t.TempDir(), t.TempDir())
	allocate := func(runID string) ledger.Run {
		t.Helper()
		run, err := store.AllocateRun(ctx, ledger.AllocateRunParams{
			PRKey:           "github.com_owner_repo_1",
			PRURL:           "https://github.com/owner/repo/pull/1",
			RunID:           runID,
			SHA:             "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			BaseSHA:         "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			Profile:         "home",
			PostingIdentity: "review-bot",
			PostMode:        ledger.PostModeDryRun,
			StartedAt:       fixedNow().Add(-100 * 24 * time.Hour),
			ArtifactPath:    filepath.Join(layout.DataRoot, "runs", "github.com_owner_repo_1", "a", "b", "home", "run-"+runID),
		})
		if err != nil {
			t.Fatalf("AllocateRun: %v", err)
		}
		return run
	}
	idle := allocate("stale-idle")
	running := allocate("stale-running")
	opts := Options{Layout: layout, Store: store, Now: fixedNow}

	others, err := runlock.AcquireShared(layout.ActiveRunsLock())
	if err != nil {
		t.Fatalf("AcquireShared: %v", err)
	}
	defer func() { _ = others.Release() }()
	held := datalifecycle.HoldRun(ctx, layout, running.RunID, func(warning string) { t.Fatalf("HoldRun: %s", warning) })
	if err := tryPruneRetention(ctx, opts); err != nil {
		t.Fatalf("tryPruneRetention: %v", err)
	}
	if _, err := store.GetRun(ctx, idle.RunID); err == nil {
		t.Fatalf("idle stale run survived while other reviews ran, want deletion")
	}
	if _, err := store.GetRun(ctx, running.RunID); err != nil {
		t.Fatalf("run in progress pruned: %v", err)
	}
	held()

	if err := tryPruneRetention(ctx, opts); err != nil {
		t.Fatalf("tryPruneRetention after release: %v", err)
	}
	if _, err := store.GetRun(ctx, running.RunID); err == nil {
		t.Fatalf("stale run survived once its activity lock was free, want deletion")
	}
}

func TestTryPruneRetentionHonorsManualOnly(t *testing.T) {
	layout := statepaths.NewLayout(t.TempDir(), t.TempDir())
	opts := Options{Layout: layout, RetentionManualOnly: true}
	if err := tryPruneRetention(context.Background(), opts); err != nil {
		t.Fatalf("tryPruneRetention manual-only: %v, want nil without touching the store", err)
	}
}

// The run-duration half of the guard: while execute is in flight, an
// exclusive Acquire on the active-runs lock must be refused, and it must
// succeed again once the run returns. The probe rides the first GitCommand
// call, which fires inside execute after the guard acquisition.
func TestExecuteHoldsActiveRunsLockForRunDuration(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	layout := statepaths.NewLayout(t.TempDir(), t.TempDir())
	probed := errors.New("probe never fired")
	probeFired := false
	_, runErr := DryRun(ctx, Options{
		Provider: provider,
		Adapter:  &llm.FakeAdapter{NameValue: "fake-llm"},
		Store:    store,
		Layout:   layout,
		GitCommand: func(gitCtx context.Context, dir string, args ...string) ([]byte, error) {
			// The workbench "init" is the first git call inside execute
			// after the guard; earlier calls (repo-root resolution, agent
			// catalogs) run against the real git binary.
			if !probeFired && len(args) > 0 && args[0] == "init" {
				probeFired = true
				_, probed = runlock.Acquire(layout.ActiveRunsLock())
				return nil, errors.New("probe abort")
			}
			// #nosec G204 -- test passthrough of the pipeline's own git args.
			cmd := exec.CommandContext(gitCtx, "git", args...)
			cmd.Env = gittest.Env()
			cmd.Dir = dir
			return cmd.CombinedOutput()
		},
	}, req)
	if !probeFired {
		t.Fatalf("git probe never fired; DryRun err = %v", runErr)
	}
	if !errors.Is(probed, runlock.ErrHeld) {
		t.Fatalf("Acquire during execute = %v, want ErrHeld", probed)
	}
	released, err := runlock.Acquire(layout.ActiveRunsLock())
	if err != nil {
		t.Fatalf("Acquire after execute returned: %v", err)
	}
	if err := released.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
}

// execute holds the run's activity lock for the whole run: an exclusive
// Acquire, which is what prune takes, is refused mid-run and succeeds once
// the run returns.
func TestExecuteHoldsRunActivityLockForRunDuration(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	layout := statepaths.NewLayout(t.TempDir(), t.TempDir())
	const runID = "activity-probe-run"
	lockPath, err := layout.RunActivityLock(runID)
	if err != nil {
		t.Fatalf("RunActivityLock: %v", err)
	}
	probed := errors.New("probe never fired")
	probeFired := false
	_, runErr := DryRun(ctx, Options{
		Provider: provider,
		Adapter:  &llm.FakeAdapter{NameValue: "fake-llm"},
		Store:    store,
		Layout:   layout,
		NewRunID: func() string { return runID },
		GitCommand: func(gitCtx context.Context, dir string, args ...string) ([]byte, error) {
			if !probeFired && len(args) > 0 && args[0] == "init" {
				probeFired = true
				_, probed = runlock.Acquire(lockPath)
				return nil, errors.New("probe abort")
			}
			// #nosec G204 -- test passthrough of the pipeline's own git args.
			cmd := exec.CommandContext(gitCtx, "git", args...)
			cmd.Env = gittest.Env()
			cmd.Dir = dir
			return cmd.CombinedOutput()
		},
	}, req)
	if !probeFired {
		t.Fatalf("git probe never fired; DryRun err = %v", runErr)
	}
	if !errors.Is(probed, runlock.ErrHeld) {
		t.Fatalf("Acquire during execute = %v, want ErrHeld", probed)
	}
	released, err := runlock.Acquire(lockPath)
	if err != nil {
		t.Fatalf("Acquire after execute returned: %v", err)
	}
	if err := released.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
}

// pruneAfterFirstLookup deletes runID right after the first head-scope lookup,
// as a prune in another process would if it claimed the run before the
// pipeline took its activity lock.
type pruneAfterFirstLookup struct {
	*ledger.Store
	runID  string
	pruned bool
}

func (s *pruneAfterFirstLookup) ListRunsForHeadScope(ctx context.Context, params ledger.ListRunsForHeadScopeParams) ([]ledger.Run, error) {
	runs, err := s.Store.ListRunsForHeadScope(ctx, params)
	if err == nil && !s.pruned {
		s.pruned = true
		if deleteErr := s.DeleteRun(ctx, s.runID); deleteErr != nil {
			return nil, deleteErr
		}
	}
	return runs, err
}

// A dry run chosen for resume but pruned before the pipeline held its lock is
// not resumed: the pipeline looks again under the lock and starts fresh.
func TestDryRunStartsFreshWhenResumedRunIsPrunedBeforeItsLock(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	provider.diff = gitprovider.UnifiedDiff{}
	layout := statepaths.NewLayout(t.TempDir(), t.TempDir())
	resume := allocateDryRunForProvider(t, store, layout, provider, req, "run-pruned", fixedNow().Add(-time.Minute))

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         &llm.FakeAdapter{NameValue: "fake-llm"},
		Store:           &pruneAfterFirstLookup{Store: store, runID: resume.RunID},
		Layout:          layout,
		Now:             fixedNow,
		NewRunID:        func() string { return "run-fresh" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if result.Run.RunID != "run-fresh" {
		t.Fatalf("result run = %q, want a fresh run after the resumed one was pruned", result.Run.RunID)
	}
}
