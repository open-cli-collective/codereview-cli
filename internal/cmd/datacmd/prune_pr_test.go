package datacmd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-cli-collective/cli-common/statedirtest"
	"github.com/open-cli-collective/codereview-cli/internal/cmd/exitcode"
	"github.com/open-cli-collective/codereview-cli/internal/ledger"
	"github.com/open-cli-collective/codereview-cli/internal/statepaths"
	"github.com/open-cli-collective/codereview-cli/internal/view"
)

// allocatePRRun seeds a finished run of pull request number in owner/repo on
// github.com, under the key cr review records for it.
func allocatePRRun(t *testing.T, store *ledger.Store, layout statepaths.Layout, number int, runID string, started time.Time) {
	t.Helper()
	prKey, err := statepaths.PRKey("github.com", "owner", "repo", number)
	if err != nil {
		t.Fatalf("PRKey: %v", err)
	}
	head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
	path := filepath.Join(layout.DataRoot, "runs", prKey, head, base, "default__reviewer", runID)
	writeDataCommandFile(t, filepath.Join(path, "rollup.md"), runID)
	if _, err := store.AllocateRun(context.Background(), ledger.AllocateRunParams{
		PRKey: prKey, PRURL: "https://github.com/owner/repo/pull/" + strings.TrimPrefix(prKey, "github.com_owner_repo_"),
		RunID: runID, SHA: head, BaseSHA: base, Profile: "default", PostingIdentity: "reviewer",
		PostMode: ledger.PostModeLive, StartedAt: started, ArtifactPath: path,
	}); err != nil {
		t.Fatalf("AllocateRun: %v", err)
	}
	if err := store.CompleteRun(context.Background(), runID, ledger.OutcomeApproved, started); err != nil {
		t.Fatalf("CompleteRun: %v", err)
	}
}

// cr data prune --pr removes every run of the merged PR, however recent, and
// the PR's ledger row, and leaves other PRs' runs.
func TestDataPruneByPRRemovesThatPROnly(t *testing.T) {
	statedirtest.Hermetic(t)
	layout := mustLayout(t)
	store := openLedgerForTest(t, layout)
	now := time.Now().UTC()
	allocatePRRun(t, store, layout, 7, "merged-new", now.Add(-time.Minute))
	allocatePRRun(t, store, layout, 7, "merged-old", now.Add(-40*time.Hour))
	allocatePRRun(t, store, layout, 8, "open", now.Add(-40*time.Hour))
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	var stdout, stderr bytes.Buffer

	if err := runDataCommand(&stdout, &stderr, "data", "prune", "--pr", "https://github.com/owner/repo/pull/7", "--json"); err != nil {
		t.Fatalf("data prune --pr: %v; stderr = %q", err, stderr.String())
	}
	var decoded view.DataPrune
	if err := json.Unmarshal(stdout.Bytes(), &decoded); err != nil {
		t.Fatalf("Unmarshal: %v; stdout = %q", err, stdout.String())
	}
	if got := dataPruneRunIDs(decoded.DeletedRuns); !equalStrings(got, []string{"merged-new", "merged-old"}) {
		t.Fatalf("deleted run IDs = %#v, want both runs of PR 7", got)
	}
	if !decoded.PRStateRemoved {
		t.Fatal("pr_state_removed = false, want true once PR 7 has no runs")
	}
	store = openLedgerForTest(t, layout)
	defer store.Close()
	runs, err := store.ListRuns(context.Background())
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	if len(runs) != 1 || runs[0].RunID != "open" {
		t.Fatalf("runs left = %#v, want only PR 8's", runs)
	}
	if _, err := os.Stat(runs[0].ArtifactPath); err != nil {
		t.Fatalf("PR 8's artifacts: %v", err)
	}
}

func TestDataPruneByPRRejectsBadInput(t *testing.T) {
	statedirtest.Hermetic(t)
	for _, args := range [][]string{
		{"data", "prune", "--pr", "not a pull request URL"},
		{"data", "prune", "--pr", "https://github.com/owner/repo/pull/7", "--older-than", "1h"},
		{"data", "prune", "--pr", "https://github.com/owner/repo/pull/7", "--keep-last", "1"},
	} {
		var stdout, stderr bytes.Buffer
		err := runDataCommand(&stdout, &stderr, args...)
		if err == nil || exitcode.FromError(err) != exitcode.UsageError {
			t.Errorf("%v = %v, want a usage error", args, err)
		}
	}
}
