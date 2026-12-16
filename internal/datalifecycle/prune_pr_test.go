package datalifecycle

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/open-cli-collective/codereview-cli/internal/ledger"
	"github.com/open-cli-collective/codereview-cli/internal/statepaths"
)

// prFakeStore adds per-PR state to fakeStore, recording DeletePR calls.
type prFakeStore struct {
	fakeStore
	deletedPRs  []string
	deletePRErr error
}

func (s *prFakeStore) DeletePR(_ context.Context, prKey string) (bool, error) {
	s.deletedPRs = append(s.deletedPRs, prKey)
	return s.deletePRErr == nil, s.deletePRErr
}

// testRunForPR is testRun for another pull request.
func testRunForPR(layout statepaths.Layout, prKey, id string, mode ledger.PostMode, started time.Time) ledger.Run {
	run := testRun(layout, id, mode, started)
	run.PRKey = prKey
	run.ArtifactPath = strings.Replace(run.ArtifactPath, "github_owner_repo_1", prKey, 1)
	return run
}

// A PR selector removes every run of that PR whatever its age, with the
// clones its runs own, and leaves other PRs alone. With no run of the PR
// left, the PR's own state goes too.
func TestPruneByPRRemovesAllItsRunsAndState(t *testing.T) {
	layout := testLayout(t)
	now := testNow()
	fresh := testRun(layout, "fresh", ledger.PostModeLive, now.Add(-time.Minute))
	old := testRun(layout, "old", ledger.PostModeDryRun, now.Add(-30*24*time.Hour))
	other := testRunForPR(layout, "github_owner_repo_2", "other", ledger.PostModeLive, now.Add(-30*24*time.Hour))
	for _, run := range []ledger.Run{fresh, old, other} {
		writeFile(t, filepath.Join(run.ArtifactPath, "rollup.md"), run.RunID)
	}
	freshClone := writeWorkspace(t, layout.WorkspacesRoot(), "aaaaaaaaaaaa", fresh.ArtifactPath)
	otherClone := writeWorkspace(t, layout.WorkspacesRoot(), "bbbbbbbbbbbb", other.ArtifactPath)
	store := &prFakeStore{fakeStore: fakeStore{runs: []ledger.Run{fresh, old, other}}}
	opts := Options{Layout: layout, Store: store, Now: testNow}

	dry, err := Prune(context.Background(), opts, PruneOptions{PRKey: "github_owner_repo_1", DryRun: true})
	if err != nil {
		t.Fatalf("Prune dry run: %v", err)
	}
	if got := runItemIDs(dry.SelectedRuns); !reflect.DeepEqual(got, []string{"fresh", "old"}) {
		t.Fatalf("dry-run selected = %#v, want fresh and old", got)
	}
	if dry.PRStateRemoved || len(store.deletedPRs) != 0 {
		t.Fatalf("dry run removed PR state: %v, calls %#v", dry.PRStateRemoved, store.deletedPRs)
	}

	result, err := Prune(context.Background(), opts, PruneOptions{PRKey: "github_owner_repo_1"})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if got := runItemIDs(result.DeletedRuns); !reflect.DeepEqual(got, []string{"fresh", "old"}) {
		t.Fatalf("deleted = %#v, want fresh and old", got)
	}
	if !result.PRStateRemoved || !reflect.DeepEqual(store.deletedPRs, []string{"github_owner_repo_1"}) {
		t.Fatalf("PR state removed = %v, calls %#v; want github_owner_repo_1", result.PRStateRemoved, store.deletedPRs)
	}
	if _, err := os.Stat(freshClone); !os.IsNotExist(err) {
		t.Fatalf("clone of a pruned run still exists: %v", err)
	}
	for _, kept := range []string{other.ArtifactPath, otherClone} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("another PR's data was removed: %s: %v", kept, err)
		}
	}
}

// A run of the PR still in progress is skipped, and the PR's own state is
// kept while it remains.
func TestPruneByPRKeepsStateWhileARunIsInProgress(t *testing.T) {
	layout := testLayout(t)
	now := testNow()
	done := testRun(layout, "done", ledger.PostModeLive, now.Add(-2*time.Hour))
	running := testRun(layout, "running", ledger.PostModeLive, now.Add(-time.Minute))
	store := &prFakeStore{fakeStore: fakeStore{runs: []ledger.Run{done, running}}}
	release := HoldRun(context.Background(), layout, running.RunID, func(warning string) { t.Fatalf("HoldRun: %s", warning) })
	defer release()

	result, err := Prune(context.Background(), Options{Layout: layout, Store: store, Now: testNow}, PruneOptions{PRKey: "github_owner_repo_1"})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if got := runItemIDs(result.DeletedRuns); !reflect.DeepEqual(got, []string{"done"}) {
		t.Fatalf("deleted = %#v, want done", got)
	}
	if got := runItemIDs(result.SkippedRuns); !reflect.DeepEqual(got, []string{"running"}) {
		t.Fatalf("skipped = %#v, want running", got)
	}
	if result.PRStateRemoved || len(store.deletedPRs) != 0 {
		t.Fatalf("PR state removed while a run remains: %v, calls %#v", result.PRStateRemoved, store.deletedPRs)
	}
}

// A failure to remove the PR's own state is a warning: the clones of its
// deleted runs are still removed.
func TestPruneByPRStillSweepsClonesWhenPRStateRemovalFails(t *testing.T) {
	layout := testLayout(t)
	run := testRun(layout, "merged", ledger.PostModeLive, testNow().Add(-time.Minute))
	writeFile(t, filepath.Join(run.ArtifactPath, "rollup.md"), "x")
	clone := writeWorkspace(t, layout.WorkspacesRoot(), "aaaaaaaaaaaa", run.ArtifactPath)
	store := &prFakeStore{fakeStore: fakeStore{runs: []ledger.Run{run}}, deletePRErr: errors.New("database is locked")}

	result, err := Prune(context.Background(), Options{Layout: layout, Store: store, Now: testNow}, PruneOptions{PRKey: "github_owner_repo_1"})
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if result.PRStateRemoved || len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], "database is locked") {
		t.Fatalf("PR state removed %v, warnings %#v; want one warning naming the error", result.PRStateRemoved, result.Warnings)
	}
	if _, err := os.Stat(clone); !os.IsNotExist(err) {
		t.Fatalf("clone of the deleted run still exists: %v", err)
	}
}

func TestPruneByPRExcludesOtherSelectors(t *testing.T) {
	keep := 1
	for _, prune := range []PruneOptions{
		{PRKey: "github_owner_repo_1", OlderThan: time.Hour},
		{PRKey: "github_owner_repo_1", KeepLast: &keep},
	} {
		if _, err := Prune(context.Background(), Options{Layout: testLayout(t), Store: &fakeStore{}, Now: testNow}, prune); err == nil {
			t.Errorf("Prune(%+v) = nil error, want the selectors refused together", prune)
		}
	}
}
