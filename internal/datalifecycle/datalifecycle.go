// Package datalifecycle manages cr's durable local data retention.
package datalifecycle

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/open-cli-collective/codereview-cli/internal/ledger"
	"github.com/open-cli-collective/codereview-cli/internal/runlock"
	"github.com/open-cli-collective/codereview-cli/internal/statepaths"
)

const (
	// LiveRetention is the default retention window for live review runs.
	LiveRetention = 90 * 24 * time.Hour
	// DryRunRetention is the default retention window for dry-run review runs.
	DryRunRetention = 7 * 24 * time.Hour
	// OrphanGrace is how recently an unreferenced artifact directory must
	// have been modified to be exempt from the orphan sweep. A directory can
	// look orphaned while its run is still being set up (the ledger row and
	// artifacts are not written atomically), so only directories old enough
	// that no live run can plausibly own them are swept.
	OrphanGrace = 24 * time.Hour
	// ActivityGrace bounds how recently a run must have shown activity to be
	// treated as in progress without holding a lock: a run with no outcome
	// whose artifacts changed this recently, or a ledger row this young whose
	// artifact directory may not exist yet. It is also the shortest orphan
	// grace a short retention window can impose.
	ActivityGrace = time.Hour
	// LegacyActivityGrace replaces ActivityGrace for an unfinished run that
	// never took its activity lock, which a cr version from before activity
	// locks may still be running.
	LegacyActivityGrace = 24 * time.Hour
)

// Store is the ledger behavior required by data lifecycle operations.
type Store interface {
	ListRuns(context.Context) ([]ledger.Run, error)
	DeleteRun(context.Context, string) error
}

// RemoveAllFunc removes a path recursively.
type RemoveAllFunc func(string) error

// ProgressReporter records lifecycle sub-steps without depending on a specific
// CLI surface.
type ProgressReporter interface {
	Start(op, target string) ProgressSpan
}

// ProgressSpan completes one lifecycle progress event.
type ProgressSpan interface {
	End(error)
}

// Options contains lifecycle operation dependencies.
type Options struct {
	Layout    statepaths.Layout
	Store     Store
	Now       func() time.Time
	RemoveAll RemoveAllFunc
	Progress  ProgressReporter
}

// PruneOptions selects runs to prune.
type PruneOptions struct {
	OlderThan time.Duration
	KeepLast  *int
	// PRKey selects every run of one pull request, whatever its age, such as
	// after the PR merged. Once no run of it remains, a store that keeps
	// per-PR state (PRStore) has that removed too. Exclusive with OlderThan
	// and KeepLast.
	PRKey     string
	DryRun    bool
	Retention RetentionPolicy
}

// PRStore is implemented by stores that keep per-PR state beside runs, such
// as the ledger's PR row and reviewer cohorts.
type PRStore interface {
	// DeletePR removes the PR's own state once no run of it remains and
	// reports whether there was any.
	DeletePR(ctx context.Context, prKey string) (bool, error)
}

// RetentionPolicy controls the built-in no-selector retention windows.
type RetentionPolicy struct {
	LiveMaxAge  time.Duration
	LiveForever bool
	// DryRunMaxAge is an internal policy override for callers that own dry-run
	// lifecycle separately from profile config. The zero value uses DryRunRetention.
	DryRunMaxAge time.Duration
}

// Stats summarizes local durable data.
type Stats struct {
	DataRoot      string
	LedgerPath    string
	RunsRoot      string
	RunCount      int
	LiveRuns      int
	DryRunRuns    int
	OutcomeCounts map[ledger.Outcome]int
	OldestStarted *time.Time
	NewestStarted *time.Time
	ArtifactBytes int64
	// ArtifactBytes includes WorkspaceBytes. WorkspaceCount and WorkspaceBytes
	// cover every git workspace under ws/, orphaned or not.
	WorkspaceCount int
	WorkspaceBytes int64
	OrphanCount    int
	OrphanBytes    int64
}

// PruneResult summarizes one prune operation. A dry run fills the same
// fields with what a real pass would remove.
type PruneResult struct {
	DryRun       bool
	SelectedRuns []RunItem
	DeletedRuns  []RunItem
	// SkippedRuns are runs the selector or the missing-artifact check chose
	// that were left in place because they are in progress.
	SkippedRuns []RunItem
	// MissingArtifactRuns are ledger rows removed because their artifact
	// directory no longer exists.
	MissingArtifactRuns []RunItem
	OrphansRemoved      []OrphanItem
	// PRStateRemoved reports that a prune by PRKey removed the PR's own
	// state. A dry run never sets it.
	PRStateRemoved bool
	Warnings       []string
}

// PurgeResult summarizes a whole data-root purge.
type PurgeResult struct {
	DataRoot string
	DryRun   bool
	Removed  bool
}

// RunItem describes one selected or deleted ledger run.
type RunItem struct {
	RunID        string
	PostMode     ledger.PostMode
	StartedAt    time.Time
	ArtifactPath string
}

// OrphanItem describes one unreferenced artifact directory.
type OrphanItem struct {
	Path  string
	Bytes int64
}

// Show returns current data lifecycle stats.
func Show(ctx context.Context, opts Options, retention RetentionPolicy) (Stats, error) {
	if err := validateOptions(opts); err != nil {
		return Stats{}, err
	}
	runs, err := opts.Store.ListRuns(ctx)
	if err != nil {
		return Stats{}, err
	}
	// Count orphans with the grace a prune under the same retention uses.
	graceCutoff := opts.now().Add(-orphanGraceFor(retention.normalized().liveWindow()))
	orphanItems, err := orphanItems(opts.Layout, runs, graceCutoff)
	if err != nil {
		return Stats{}, err
	}
	workspaceCount, workspaceBytes, workspaceOrphans, err := workspaceUsage(opts.Layout, graceCutoff)
	if err != nil {
		return Stats{}, err
	}
	orphanItems = append(orphanItems, workspaceOrphans...)
	stats := Stats{
		DataRoot:       opts.Layout.DataRoot,
		LedgerPath:     opts.Layout.LedgerDB(),
		RunsRoot:       runsRoot(opts.Layout),
		RunCount:       len(runs),
		WorkspaceCount: workspaceCount,
		WorkspaceBytes: workspaceBytes,
		OutcomeCounts:  make(map[ledger.Outcome]int),
	}
	for _, run := range runs {
		switch run.PostMode {
		case ledger.PostModeLive:
			stats.LiveRuns++
		case ledger.PostModeDryRun:
			stats.DryRunRuns++
		}
		if run.Outcome != nil {
			stats.OutcomeCounts[*run.Outcome]++
		}
		if stats.OldestStarted == nil || run.StartedAt.Before(*stats.OldestStarted) {
			started := run.StartedAt
			stats.OldestStarted = &started
		}
		if stats.NewestStarted == nil || run.StartedAt.After(*stats.NewestStarted) {
			started := run.StartedAt
			stats.NewestStarted = &started
		}
	}
	stats.ArtifactBytes, err = dirBytes(runsRoot(opts.Layout))
	if err != nil {
		return Stats{}, err
	}
	stats.ArtifactBytes += workspaceBytes
	for _, orphan := range orphanItems {
		stats.OrphanCount++
		stats.OrphanBytes += orphan.Bytes
	}
	return stats, nil
}

// PruneGuarded is the entry point for automatic (non-interactive) retention.
// It runs Prune under the prune lock and owns the best-effort policy: a prune
// already running elsewhere skips this pass silently, locks that cannot be
// taken skip it with a message to warn, and prune warnings are forwarded to
// warn, so a non-nil error always means the pass itself failed. warn may be
// nil. Runs in progress are protected by Prune itself, so other reviews
// running concurrently do not stop the pass.
func PruneGuarded(ctx context.Context, opts Options, prune PruneOptions, warn func(string)) (PruneResult, error) {
	if warn == nil {
		warn = func(string) {}
	}
	if err := validateOptions(opts); err != nil {
		return PruneResult{}, err
	}
	lock, err := runlock.Acquire(opts.Layout.PruneLock())
	if err != nil {
		if !errors.Is(err, runlock.ErrHeld) {
			warn(fmt.Sprintf("skipping retention prune (prune lock unavailable): %v", err))
		}
		return PruneResult{}, nil
	}
	result, pruneErr := Prune(ctx, opts, prune)
	if releaseErr := lock.Release(); releaseErr != nil && pruneErr == nil {
		pruneErr = releaseErr
	}
	for _, warning := range result.Warnings {
		warn(fmt.Sprintf("warning: %s", warning))
	}
	if errors.Is(pruneErr, ErrLockUnavailable) {
		warn(fmt.Sprintf("skipping the rest of the retention prune: %v", pruneErr))
		pruneErr = nil
	}
	return result, pruneErr
}

// AcquirePruneLock takes the prune lock for an interactive prune, waiting up
// to wait for a pass already running to finish. It returns ErrPruneRunning
// when that pass still holds the lock at the deadline.
func AcquirePruneLock(ctx context.Context, layout statepaths.Layout, wait time.Duration) (*runlock.Lock, error) {
	lock, err := acquireWithin(ctx, func() (*runlock.Lock, error) { return runlock.Acquire(layout.PruneLock()) }, wait)
	if errors.Is(err, runlock.ErrHeld) {
		return nil, ErrPruneRunning
	}
	return lock, err
}

// Prune removes local run data past the selected window. Each selected run is
// claimed first: a run whose activity or resume-key lock another process holds,
// or that has no outcome and wrote artifacts within ActivityGrace
// (LegacyActivityGrace for a run that never took its activity lock), is in
// progress and is reported in SkippedRuns instead. Claimed rows are deleted
// before their artifacts, so a failed removal leaves an orphan the next pass
// sweeps. Prune also removes ledger rows whose artifact directory is gone,
// artifact directories no row references, and git workspaces that no run in
// progress holds once their run is gone or they have sat idle past the window.
func Prune(ctx context.Context, opts Options, prune PruneOptions) (PruneResult, error) {
	if err := validateOptions(opts); err != nil {
		return PruneResult{}, err
	}
	if err := validatePruneOptions(prune); err != nil {
		return PruneResult{}, err
	}
	listSpan := startProgress(opts.Progress, "list_runs", "data-root")
	runs, err := opts.Store.ListRuns(ctx)
	if err != nil {
		listSpan.End(err)
		return PruneResult{}, err
	}
	listSpan.End(nil)
	p := &pruner{ctx: ctx, opts: opts, prune: prune, now: opts.now(), removing: map[string]bool{}}
	p.result.DryRun = prune.DryRun
	selectSpan := startProgress(opts.Progress, "select_runs", "data-root")
	selected := selectRuns(runs, prune, p.now)
	missing := p.missingArtifactRuns(runs, selected)
	selectSpan.End(nil)
	p.result.SelectedRuns = runItems(selected)

	deleteSpan := startProgress(opts.Progress, "delete_runs", "data-root")
	for _, run := range selected {
		if err := p.pruneRun(run, false); err != nil {
			deleteSpan.End(err)
			return p.result, err
		}
	}
	for _, run := range missing {
		if err := p.pruneRun(run, true); err != nil {
			deleteSpan.End(err)
			return p.result, err
		}
	}
	deleteSpan.End(nil)

	remaining := runs
	if !prune.DryRun {
		remainingSpan := startProgress(opts.Progress, "reload_runs", "data-root")
		remaining, err = opts.Store.ListRuns(ctx)
		if err != nil {
			remainingSpan.End(err)
			return p.result, err
		}
		remainingSpan.End(nil)
		if err := p.removePRState(remaining); err != nil {
			return p.result, err
		}
	}
	orphanSpan := startProgress(opts.Progress, orphanOp(prune.DryRun), "data-root")
	if err := p.sweepOrphanArtifacts(remaining); err != nil {
		orphanSpan.End(err)
		return p.result, err
	}
	// Run directories removed above are gone by now (or marked in removing
	// for a dry run), so this also catches the workspaces of every run pruned.
	if err := p.sweepWorkspaces(remaining); err != nil {
		orphanSpan.End(err)
		return p.result, err
	}
	orphanSpan.End(nil)
	if !prune.DryRun {
		p.sweepActivityLocks(remaining)
		_ = removeEmptyParents(runsRoot(opts.Layout))
	}
	return p.result, nil
}

func orphanOp(dryRun bool) string {
	if dryRun {
		return "find_orphans"
	}
	return "remove_orphans"
}

// Purge removes the whole data root without opening the ledger database.
func Purge(layout statepaths.Layout, dryRun bool, yes bool, removeAll RemoveAllFunc) (PurgeResult, error) {
	if strings.TrimSpace(layout.DataRoot) == "" {
		return PurgeResult{}, fmt.Errorf("datalifecycle: data root is required")
	}
	result := PurgeResult{DataRoot: layout.DataRoot, DryRun: dryRun}
	if dryRun {
		return result, nil
	}
	if !yes {
		return PurgeResult{}, fmt.Errorf("datalifecycle: purge requires --yes")
	}
	if removeAll == nil {
		removeAll = os.RemoveAll
	}
	if err := removeAll(layout.DataRoot); err != nil {
		return result, err
	}
	result.Removed = true
	return result, nil
}

func validateOptions(opts Options) error {
	if strings.TrimSpace(opts.Layout.DataRoot) == "" {
		return fmt.Errorf("datalifecycle: data root is required")
	}
	if opts.Store == nil {
		return fmt.Errorf("datalifecycle: store is required")
	}
	return nil
}

func validatePruneOptions(opts PruneOptions) error {
	if opts.PRKey != "" && (opts.OlderThan != 0 || opts.KeepLast != nil) {
		return fmt.Errorf("datalifecycle: a PR selector excludes --older-than and --keep-last")
	}
	if opts.OlderThan < 0 {
		return fmt.Errorf("datalifecycle: --older-than must be positive")
	}
	if opts.OlderThan == 0 && opts.KeepLast != nil && *opts.KeepLast < 0 {
		return fmt.Errorf("datalifecycle: --keep-last must be non-negative")
	}
	if opts.OlderThan > 0 && opts.KeepLast != nil {
		return fmt.Errorf("datalifecycle: --older-than and --keep-last are mutually exclusive")
	}
	if opts.OlderThan == 0 && opts.KeepLast == nil {
		if opts.Retention.LiveMaxAge < 0 {
			return fmt.Errorf("datalifecycle: live retention must be non-negative")
		}
		if opts.Retention.DryRunMaxAge < 0 {
			return fmt.Errorf("datalifecycle: dry-run retention must be non-negative")
		}
	}
	return nil
}

func selectRuns(runs []ledger.Run, opts PruneOptions, now time.Time) []ledger.Run {
	if opts.PRKey != "" {
		var selected []ledger.Run
		for _, run := range runs {
			if run.PRKey == opts.PRKey {
				selected = append(selected, run)
			}
		}
		return selected
	}
	if opts.KeepLast != nil {
		return selectKeepLast(runs, *opts.KeepLast)
	}
	policy := opts.Retention.normalized()
	var selected []ledger.Run
	for _, run := range runs {
		var cutoff time.Time
		if opts.OlderThan > 0 {
			cutoff = now.Add(-opts.OlderThan)
		} else {
			retention, keepForever := policy.retentionFor(run.PostMode)
			if keepForever {
				continue
			}
			cutoff = now.Add(-retention)
		}
		if run.StartedAt.Before(cutoff) {
			selected = append(selected, run)
		}
	}
	return selected
}

func selectKeepLast(runs []ledger.Run, keep int) []ledger.Run {
	ordered := append([]ledger.Run(nil), runs...)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].StartedAt.Equal(ordered[j].StartedAt) {
			return ordered[i].RunID < ordered[j].RunID
		}
		return ordered[i].StartedAt.After(ordered[j].StartedAt)
	})
	seen := map[ledger.PostMode]int{}
	var selected []ledger.Run
	for _, run := range ordered {
		seen[run.PostMode]++
		if seen[run.PostMode] > keep {
			selected = append(selected, run)
		}
	}
	return selected
}

func (p RetentionPolicy) normalized() RetentionPolicy {
	if !p.LiveForever && p.LiveMaxAge == 0 {
		p.LiveMaxAge = LiveRetention
	}
	if p.DryRunMaxAge == 0 {
		p.DryRunMaxAge = DryRunRetention
		// A dry run is never kept longer than a live run.
		if !p.LiveForever && p.LiveMaxAge < p.DryRunMaxAge {
			p.DryRunMaxAge = p.LiveMaxAge
		}
	}
	return p
}

// liveWindow returns the live retention window, and false when live runs are
// kept forever.
func (p RetentionPolicy) liveWindow() (time.Duration, bool) {
	age, forever := p.retentionFor(ledger.PostModeLive)
	return age, !forever
}

func (p RetentionPolicy) retentionFor(mode ledger.PostMode) (time.Duration, bool) {
	if mode == ledger.PostModeDryRun {
		return p.DryRunMaxAge, false
	}
	if p.LiveForever {
		return 0, true
	}
	return p.LiveMaxAge, false
}

type noopProgressSpan struct{}

func (noopProgressSpan) End(error) {}

func startProgress(reporter ProgressReporter, op, target string) ProgressSpan {
	if reporter == nil {
		return noopProgressSpan{}
	}
	span := reporter.Start(op, target)
	if span == nil {
		return noopProgressSpan{}
	}
	return span
}

func orphanItems(layout statepaths.Layout, runs []ledger.Run, graceCutoff time.Time) ([]OrphanItem, error) {
	root := runsRoot(layout)
	if _, err := os.Stat(root); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	referenced, err := referencedArtifacts(layout, runs)
	if err != nil {
		return nil, err
	}
	var items []OrphanItem
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() || path == root {
			return nil
		}
		isAttempt, err := isAttemptDir(root, path)
		if err != nil || !isAttempt {
			return err
		}
		abs, err := filepath.Abs(path)
		if err != nil {
			return err
		}
		if referenced[filepath.Clean(abs)] {
			return filepath.SkipDir
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.ModTime().After(graceCutoff) {
			return filepath.SkipDir
		}
		bytes, err := dirBytes(path)
		if err != nil {
			return err
		}
		items = append(items, OrphanItem{Path: path, Bytes: bytes})
		return filepath.SkipDir
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Path < items[j].Path })
	return items, nil
}

func referencedArtifacts(layout statepaths.Layout, runs []ledger.Run) (map[string]bool, error) {
	referenced := map[string]bool{}
	for _, run := range runs {
		if err := validateArtifactPath(layout, run.ArtifactPath); err != nil {
			continue
		}
		abs, err := filepath.Abs(run.ArtifactPath)
		if err != nil {
			return nil, err
		}
		referenced[filepath.Clean(abs)] = true
	}
	return referenced, nil
}

func validateArtifactPath(layout statepaths.Layout, artifactPath string) error {
	if strings.TrimSpace(artifactPath) == "" {
		return fmt.Errorf("empty artifact path")
	}
	root, err := filepath.Abs(runsRoot(layout))
	if err != nil {
		return err
	}
	dataRoot, err := filepath.Abs(layout.DataRoot)
	if err != nil {
		return err
	}
	artifact, err := filepath.Abs(artifactPath)
	if err != nil {
		return err
	}
	artifact = filepath.Clean(artifact)
	if artifact == filepath.Clean(dataRoot) {
		return fmt.Errorf("%s is the data root", artifactPath)
	}
	if artifact == filepath.Clean(root) {
		return fmt.Errorf("%s is the runs root", artifactPath)
	}
	rel, err := filepath.Rel(root, artifact)
	if err != nil {
		return err
	}
	if rel == "." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || rel == ".." || filepath.IsAbs(rel) {
		return fmt.Errorf("%s is outside %s", artifactPath, root)
	}
	isAttempt, err := isAttemptDir(root, artifact)
	if err != nil {
		return err
	}
	if !isAttempt {
		return fmt.Errorf("%s is not a run artifact directory", artifactPath)
	}
	if err := rejectSymlinkedComponents(root, artifact); err != nil {
		return err
	}
	return nil
}

func rejectSymlinkedComponents(root, artifact string) error {
	rel, err := filepath.Rel(root, artifact)
	if err != nil {
		return err
	}
	path := root
	if err := rejectSymlink(path); err != nil {
		return err
	}
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		path = filepath.Join(path, part)
		if err := rejectSymlink(path); err != nil {
			return err
		}
	}
	return nil
}

func rejectSymlink(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s contains a symlink component", path)
	}
	return nil
}

func isAttemptDir(root, path string) (bool, error) {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false, err
	}
	if rel == "." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || rel == ".." || filepath.IsAbs(rel) {
		return false, nil
	}
	return len(strings.Split(rel, string(filepath.Separator))) == 5, nil
}

func dirBytes(path string) (int64, error) {
	var total int64
	err := filepath.WalkDir(path, func(_ string, entry fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		total += info.Size()
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	return total, err
}

// removeEmptyParents removes empty layout directories above attempt dirs. It
// never enters or removes an attempt dir: a live run creates artifact subdirs
// (such as agent-logs/thread-analysis) before writing to them, so an empty
// subdir there is still in use.
func removeEmptyParents(root string) error {
	var dirs []string
	if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() || path == root {
			return nil
		}
		isAttempt, err := isAttemptDir(root, path)
		if err != nil {
			return err
		}
		if isAttempt {
			return filepath.SkipDir
		}
		dirs = append(dirs, path)
		return nil
	}); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	sort.Slice(dirs, func(i, j int) bool { return len(dirs[i]) > len(dirs[j]) })
	for _, dir := range dirs {
		_ = os.Remove(dir)
	}
	return nil
}

func runsRoot(layout statepaths.Layout) string {
	return filepath.Join(layout.DataRoot, "runs")
}

func runItems(runs []ledger.Run) []RunItem {
	items := make([]RunItem, 0, len(runs))
	for _, run := range runs {
		items = append(items, runItem(run))
	}
	return items
}

func runItem(run ledger.Run) RunItem {
	return RunItem{
		RunID:        run.RunID,
		PostMode:     run.PostMode,
		StartedAt:    run.StartedAt,
		ArtifactPath: run.ArtifactPath,
	}
}

func (opts Options) now() time.Time {
	if opts.Now != nil {
		return opts.Now().UTC()
	}
	return time.Now().UTC()
}

func (opts Options) removeAll() RemoveAllFunc {
	if opts.RemoveAll != nil {
		return opts.RemoveAll
	}
	return removeAllWritable
}

func removeAllWritable(path string) error {
	if err := makeTreeWritable(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.RemoveAll(path)
}

func makeTreeWritable(root string) error {
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if errors.Is(walkErr, fs.ErrNotExist) {
			return nil
		}
		if walkErr != nil {
			return walkErr
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		mode := info.Mode().Perm()
		if entry.IsDir() {
			mode |= 0o700
			mode |= 0o055
		} else {
			mode |= 0o200
			mode |= 0o444
		}
		if err := os.Chmod(path, mode); err != nil { // #nosec G122 -- artifact paths are validated run-owned trees; symlinks are skipped during the walk.
			return err
		}
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("datalifecycle: chmod tree %s writable: %w", root, err)
	}
	return nil
}
