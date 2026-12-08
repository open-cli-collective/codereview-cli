package threadrespond

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/open-cli-collective/codereview-cli/internal/gitprovider"
	"github.com/open-cli-collective/codereview-cli/internal/ledger"
	"github.com/open-cli-collective/codereview-cli/internal/llm"
	"github.com/open-cli-collective/codereview-cli/internal/reviewplan"
	"github.com/open-cli-collective/codereview-cli/internal/runlock"
	"github.com/open-cli-collective/codereview-cli/internal/statepaths"
	"github.com/open-cli-collective/codereview-cli/internal/threadanalysis"
)

// probeOnComplete records, when the run completes, whether another process
// could take the run's activity lock exclusively, as a prune would.
type probeOnComplete struct {
	*ledger.Store
	layout   statepaths.Layout
	probeErr error
	probed   bool
}

func (s *probeOnComplete) CompleteRun(ctx context.Context, runID string, outcome ledger.Outcome, at time.Time) error {
	s.probed = true
	path, err := s.layout.RunActivityLock(runID)
	if err != nil {
		s.probeErr = err
	} else if lock, acquireErr := runlock.Acquire(path); acquireErr != nil {
		s.probeErr = acquireErr
	} else {
		_ = lock.Release()
	}
	return s.Store.CompleteRun(ctx, runID, outcome, at)
}

// A response run holds its activity lock while it works and releases it when
// it returns, so a prune skips the run only while it is in progress.
func TestRunHoldsRunActivityLockWhileResponding(t *testing.T) {
	ctx := context.Background()
	fixture := newFixture(t)
	setInlineThreads(t, fixture, []gitprovider.InlineThread{
		humanOnlyThread("thread-human", "main.go", 10, fixture.human),
	})
	store := &probeOnComplete{Store: fixture.store, layout: fixture.layout}
	opts := fixture.options()
	opts.Store = store

	result, err := Run(ctx, opts, Request{
		PRRef:           fixture.ref,
		PRURL:           fixture.pr.URL,
		ProfileName:     "default",
		Profile:         testProfile(),
		PostingIdentity: fixture.bot,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !store.probed || !errors.Is(store.probeErr, runlock.ErrHeld) {
		t.Fatalf("activity lock probe during the run = (probed %v, %v), want ErrHeld", store.probed, store.probeErr)
	}
	path, err := fixture.layout.RunActivityLock(result.Run.RunID)
	if err != nil {
		t.Fatalf("RunActivityLock: %v", err)
	}
	lock, err := runlock.Acquire(path)
	if err != nil {
		t.Fatalf("activity lock after the run = %v, want released", err)
	}
	_ = lock.Release()
}

// pruneOnLookup deletes runID during the first head-scope lookup, as a prune
// in another process would if it claimed the run before the response run
// took its activity lock.
type pruneOnLookup struct {
	*ledger.Store
	runID  string
	pruned bool
}

func (s *pruneOnLookup) ListRunsForHeadScope(ctx context.Context, params ledger.ListRunsForHeadScopeParams) ([]ledger.Run, error) {
	runs, err := s.Store.ListRunsForHeadScope(ctx, params)
	if err == nil && !s.pruned {
		s.pruned = true
		if deleteErr := s.DeleteRun(ctx, s.runID); deleteErr != nil {
			return nil, deleteErr
		}
	}
	return runs, err
}

// A response run chosen for resume but pruned before its activity lock was
// held is not resumed: the run is read again under the lock and a fresh one
// is allocated.
func TestRunStartsFreshWhenResumedRunIsPrunedBeforeItsLock(t *testing.T) {
	ctx := context.Background()
	fixture := newFixture(t)
	fixture.adapter.Queue(threadAnalysisResult("thread-1", threadanalysis.DecisionClarify, "Please clarify the intended behavior.", "", false))
	setInlineThreads(t, fixture, []gitprovider.InlineThread{
		markedThread(t, "thread-1", "main.go", 10, false, fixture.bot, fixture.human),
	})
	req := Request{
		PRRef:           fixture.ref,
		PRURL:           fixture.pr.URL,
		ProfileName:     "default",
		Profile:         testProfile(),
		PostingIdentity: fixture.bot,
		DryRun:          true,
	}
	firstOpts := fixture.options()
	firstOpts.NewActionID = func(reviewplan.ActionKind) (string, error) {
		return "", context.Canceled
	}
	first, err := Run(ctx, firstOpts, req)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run interrupted error = %v, want context.Canceled", err)
	}

	fixture.adapter = &llm.FakeAdapter{NameValue: "fake-llm"}
	fixture.adapter.Queue(threadAnalysisResult("thread-1", threadanalysis.DecisionClarify, "Please clarify the intended behavior.", "", false))
	secondOpts := fixture.options()
	secondOpts.Store = &pruneOnLookup{Store: fixture.store, runID: first.Run.RunID}
	secondOpts.NewRunID = sequence("fresh")
	second, err := Run(ctx, secondOpts, req)
	if err != nil {
		t.Fatalf("Run after prune: %v", err)
	}
	if second.Run.RunID == first.Run.RunID {
		t.Fatalf("Run resumed pruned run %q, want a fresh run", first.Run.RunID)
	}
	if _, err := fixture.store.GetRun(ctx, second.Run.RunID); err != nil {
		t.Fatalf("GetRun fresh: %v", err)
	}
}
