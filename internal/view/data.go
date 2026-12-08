package view

import (
	"fmt"
	"io"
	"time"

	"github.com/open-cli-collective/codereview-cli/internal/datalifecycle"
)

// DataShow is the presentation model for `cr data show`.
type DataShow struct {
	DataRoot      string         `json:"data_root"`
	LedgerPath    string         `json:"ledger_path"`
	RunsRoot      string         `json:"runs_root"`
	RunCount      int            `json:"run_count"`
	LiveRuns      int            `json:"live_runs"`
	DryRunRuns    int            `json:"dry_run_runs"`
	OutcomeCounts map[string]int `json:"outcome_counts"`
	OldestStarted *time.Time     `json:"oldest_started,omitempty"`
	NewestStarted *time.Time     `json:"newest_started,omitempty"`
	ArtifactBytes int64          `json:"artifact_bytes"`
	// WorkspaceCount and WorkspaceBytes cover the git workspaces under ws/;
	// ArtifactBytes includes WorkspaceBytes.
	WorkspaceCount int   `json:"workspace_count"`
	WorkspaceBytes int64 `json:"workspace_bytes"`
	OrphanCount    int   `json:"orphan_count"`
	OrphanBytes    int64 `json:"orphan_bytes"`
}

// DataPrune is the presentation model for `cr data prune`.
type DataPrune struct {
	DryRun       bool          `json:"dry_run"`
	SelectedRuns []DataRunItem `json:"selected_runs"`
	DeletedRuns  []DataRunItem `json:"deleted_runs"`
	// SkippedRuns are chosen runs left in place because they are in progress.
	SkippedRuns []DataRunItem `json:"skipped_runs"`
	// MissingArtifactRuns are ledger rows removed (or, in a dry run, to be
	// removed) because their artifact directory is gone.
	MissingArtifactRuns []DataRunItem    `json:"missing_artifact_runs"`
	OrphansRemoved      []DataOrphanItem `json:"orphans_removed"`
	// PRStateRemoved reports that `--pr` removed the PR's ledger row and
	// reviewer cohorts after its last run.
	PRStateRemoved bool     `json:"pr_state_removed"`
	Warnings       []string `json:"warnings,omitempty"`
}

// DataPurge is the presentation model for `cr data purge`.
type DataPurge struct {
	DataRoot string `json:"data_root"`
	DryRun   bool   `json:"dry_run"`
	Removed  bool   `json:"removed"`
}

// DataRunItem describes one lifecycle-selected run.
type DataRunItem struct {
	RunID        string    `json:"run_id"`
	PostMode     string    `json:"post_mode"`
	StartedAt    time.Time `json:"started_at"`
	ArtifactPath string    `json:"artifact_path"`
}

// DataOrphanItem describes one lifecycle orphan artifact directory.
type DataOrphanItem struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
}

// NewDataShow builds a data stats presentation model.
func NewDataShow(stats datalifecycle.Stats) DataShow {
	outcomes := make(map[string]int, len(stats.OutcomeCounts))
	for outcome, count := range stats.OutcomeCounts {
		outcomes[outcome.String()] = count
	}
	return DataShow{
		DataRoot:       stats.DataRoot,
		LedgerPath:     stats.LedgerPath,
		RunsRoot:       stats.RunsRoot,
		RunCount:       stats.RunCount,
		LiveRuns:       stats.LiveRuns,
		DryRunRuns:     stats.DryRunRuns,
		OutcomeCounts:  outcomes,
		OldestStarted:  stats.OldestStarted,
		NewestStarted:  stats.NewestStarted,
		ArtifactBytes:  stats.ArtifactBytes,
		WorkspaceCount: stats.WorkspaceCount,
		WorkspaceBytes: stats.WorkspaceBytes,
		OrphanCount:    stats.OrphanCount,
		OrphanBytes:    stats.OrphanBytes,
	}
}

// NewDataPrune builds a prune presentation model.
func NewDataPrune(result datalifecycle.PruneResult) DataPrune {
	return DataPrune{
		DryRun:              result.DryRun,
		SelectedRuns:        newDataRunItems(result.SelectedRuns),
		DeletedRuns:         newDataRunItems(result.DeletedRuns),
		SkippedRuns:         newDataRunItems(result.SkippedRuns),
		MissingArtifactRuns: newDataRunItems(result.MissingArtifactRuns),
		OrphansRemoved:      newDataOrphanItems(result.OrphansRemoved),
		PRStateRemoved:      result.PRStateRemoved,
		Warnings:            append([]string(nil), result.Warnings...),
	}
}

// NewDataPurge builds a purge presentation model.
func NewDataPurge(result datalifecycle.PurgeResult) DataPurge {
	return DataPurge{DataRoot: result.DataRoot, DryRun: result.DryRun, Removed: result.Removed}
}

// RenderDataShowText writes stable human-readable data stats.
func RenderDataShowText(w io.Writer, result DataShow) error {
	if err := writeKV(w, "Data root", result.DataRoot); err != nil {
		return err
	}
	if err := writeKV(w, "Ledger", result.LedgerPath); err != nil {
		return err
	}
	if err := writeKV(w, "Runs", result.RunsRoot); err != nil {
		return err
	}
	if err := writeKV(w, "Run count", fmt.Sprint(result.RunCount)); err != nil {
		return err
	}
	if err := writeKV(w, "Live runs", fmt.Sprint(result.LiveRuns)); err != nil {
		return err
	}
	if err := writeKV(w, "Dry-run runs", fmt.Sprint(result.DryRunRuns)); err != nil {
		return err
	}
	if result.OldestStarted != nil {
		if err := writeKV(w, "Oldest started", result.OldestStarted.Format(time.RFC3339)); err != nil {
			return err
		}
	}
	if result.NewestStarted != nil {
		if err := writeKV(w, "Newest started", result.NewestStarted.Format(time.RFC3339)); err != nil {
			return err
		}
	}
	if err := writeKV(w, "Artifact bytes", fmt.Sprint(result.ArtifactBytes)); err != nil {
		return err
	}
	if err := writeKV(w, "Workspaces", fmt.Sprint(result.WorkspaceCount)); err != nil {
		return err
	}
	if err := writeKV(w, "Workspace bytes", fmt.Sprint(result.WorkspaceBytes)); err != nil {
		return err
	}
	if err := writeKV(w, "Orphans", fmt.Sprint(result.OrphanCount)); err != nil {
		return err
	}
	return writeKV(w, "Orphan bytes", fmt.Sprint(result.OrphanBytes))
}

// RenderDataShowJSON writes data stats as indented JSON.
func RenderDataShowJSON(w io.Writer, result DataShow) error {
	return RenderJSON(w, result)
}

// RenderDataPruneText writes a prune summary.
func RenderDataPruneText(w io.Writer, result DataPrune) error {
	action := "Deleted runs"
	count := len(result.DeletedRuns)
	if result.DryRun {
		action = "Would delete runs"
		count = len(result.SelectedRuns) - countSkipped(result.SelectedRuns, result.SkippedRuns)
	}
	if err := writeKV(w, action, fmt.Sprint(count)); err != nil {
		return err
	}
	orphanAction := "Orphans removed"
	if result.DryRun {
		orphanAction = "Would remove orphans"
	}
	if err := writeKV(w, orphanAction, fmt.Sprint(len(result.OrphansRemoved))); err != nil {
		return err
	}
	if len(result.MissingArtifactRuns) > 0 {
		missingAction := "Rows without artifacts removed"
		if result.DryRun {
			missingAction = "Would remove rows without artifacts"
		}
		if err := writeKV(w, missingAction, fmt.Sprint(len(result.MissingArtifactRuns))); err != nil {
			return err
		}
	}
	if len(result.SkippedRuns) > 0 {
		if err := writeKV(w, "Skipped runs in progress", fmt.Sprint(len(result.SkippedRuns))); err != nil {
			return err
		}
	}
	if result.PRStateRemoved {
		if err := writeKV(w, "PR state removed", "yes"); err != nil {
			return err
		}
	}
	if len(result.Warnings) == 0 {
		return nil
	}
	if _, err := fmt.Fprintln(w, "Warnings:"); err != nil {
		return err
	}
	for _, warning := range result.Warnings {
		if _, err := fmt.Fprintf(w, "  - %s\n", warning); err != nil {
			return err
		}
	}
	return nil
}

// RenderDataPruneJSON writes a prune summary as indented JSON.
func RenderDataPruneJSON(w io.Writer, result DataPrune) error {
	return RenderJSON(w, result)
}

// RenderDataPurgeText writes a purge summary.
func RenderDataPurgeText(w io.Writer, result DataPurge) error {
	if result.DryRun {
		_, err := fmt.Fprintf(w, "Would purge data root: %s\n", result.DataRoot)
		return err
	}
	_, err := fmt.Fprintf(w, "Purged data root: %s\n", result.DataRoot)
	return err
}

// RenderDataPurgeJSON writes a purge summary as indented JSON.
func RenderDataPurgeJSON(w io.Writer, result DataPurge) error {
	return RenderJSON(w, result)
}

// countSkipped counts the selected runs a prune left in place.
func countSkipped(selected, skipped []DataRunItem) int {
	ids := make(map[string]bool, len(skipped))
	for _, item := range skipped {
		ids[item.RunID] = true
	}
	count := 0
	for _, item := range selected {
		if ids[item.RunID] {
			count++
		}
	}
	return count
}

func newDataRunItems(items []datalifecycle.RunItem) []DataRunItem {
	out := make([]DataRunItem, 0, len(items))
	for _, item := range items {
		out = append(out, DataRunItem{
			RunID:        item.RunID,
			PostMode:     item.PostMode.String(),
			StartedAt:    item.StartedAt,
			ArtifactPath: item.ArtifactPath,
		})
	}
	return out
}

func newDataOrphanItems(items []datalifecycle.OrphanItem) []DataOrphanItem {
	out := make([]DataOrphanItem, 0, len(items))
	for _, item := range items {
		out = append(out, DataOrphanItem{Path: item.Path, Bytes: item.Bytes})
	}
	return out
}
