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
	"github.com/open-cli-collective/codereview-cli/internal/runartifact"
	"github.com/open-cli-collective/codereview-cli/internal/statepaths"
)

var (
	// ErrLockUnavailable means prune could not take a run's lock for a reason
	// other than another process holding it, so it cannot tell whether the run
	// is in progress.
	ErrLockUnavailable = errors.New("datalifecycle: run lock unavailable")
	// ErrPruneRunning means another prune still held the prune lock when an
	// interactive prune stopped waiting for it.
	ErrPruneRunning = errors.New("datalifecycle: another prune is running")
)

// pruner carries one Prune pass's inputs and accumulating result.
type pruner struct {
	ctx    context.Context
	opts   Options
	prune  PruneOptions
	now    time.Time
	result PruneResult
	// removing holds the run directories a dry run would remove, so the
	// workspace sweep reports the workspaces that would go with them.
	removing map[string]bool
}

// window returns the age past which a mode's run data is removed, and false
// when it is kept forever.
func (p *pruner) window(mode ledger.PostMode) (time.Duration, bool) {
	if p.prune.OlderThan > 0 {
		return p.prune.OlderThan, true
	}
	age, forever := p.prune.Retention.normalized().retentionFor(mode)
	return age, !forever
}

func (p *pruner) orphanGrace() time.Duration {
	return orphanGraceFor(p.window(ledger.PostModeLive))
}

// orphanGraceFor shortens OrphanGrace to a shorter live retention window, but
// never below ActivityGrace, which is how long a run may take to record what
// it owns. keep is false when live runs are kept forever.
func orphanGraceFor(window time.Duration, keep bool) time.Duration {
	switch {
	case !keep || window >= OrphanGrace:
		return OrphanGrace
	case window < ActivityGrace:
		return ActivityGrace
	default:
		return window
	}
}

// missingArtifactRuns lists rows the selector left whose artifact directory
// is gone. Rows younger than ActivityGrace may belong to a run that has not
// created its directory yet, and rows whose path fails validation are never
// touched. When the runs tree itself is missing nothing is listed, since every
// row would look stale.
func (p *pruner) missingArtifactRuns(runs, selected []ledger.Run) []ledger.Run {
	if _, err := os.Lstat(runsRoot(p.opts.Layout)); err != nil {
		return nil
	}
	chosen := make(map[string]bool, len(selected))
	for _, run := range selected {
		chosen[run.RunID] = true
	}
	cutoff := p.now.Add(-ActivityGrace)
	var missing []ledger.Run
	for _, run := range runs {
		if chosen[run.RunID] || !run.StartedAt.Before(cutoff) {
			continue
		}
		if validateArtifactPath(p.opts.Layout, run.ArtifactPath) != nil {
			continue
		}
		if _, err := os.Lstat(run.ArtifactPath); errors.Is(err, fs.ErrNotExist) {
			missing = append(missing, run)
		}
	}
	return missing
}

// pruneRun removes one run unless it is in progress. missing marks a row
// chosen because its artifact directory is gone.
func (p *pruner) pruneRun(run ledger.Run, missing bool) error {
	claim, busy, err := claimRun(p.opts.Layout, run, p.now, p.prune.DryRun)
	if err != nil {
		return err
	}
	if busy {
		p.result.SkippedRuns = append(p.result.SkippedRuns, runItem(run))
		return nil
	}
	deleted := false
	defer func() { claim.release(deleted) }()
	item := runItem(run)
	if p.prune.DryRun {
		if missing {
			p.result.MissingArtifactRuns = append(p.result.MissingArtifactRuns, item)
		} else if strings.TrimSpace(run.ArtifactPath) != "" {
			p.removing[filepath.Clean(run.ArtifactPath)] = true
		}
		return nil
	}
	if err := p.opts.Store.DeleteRun(p.ctx, run.RunID); err != nil {
		if errors.Is(err, ledger.ErrNotFound) {
			// A concurrent pass removed it first.
			return nil
		}
		return err
	}
	deleted = true
	p.removeTaskLocks("run-" + statepaths.Encode(run.RunID))
	if missing {
		p.result.MissingArtifactRuns = append(p.result.MissingArtifactRuns, item)
		return nil
	}
	p.result.DeletedRuns = append(p.result.DeletedRuns, item)
	if err := validateArtifactPath(p.opts.Layout, run.ArtifactPath); err != nil {
		p.warn("skipped unsafe artifact path for run %s: %v", run.RunID, err)
		return nil
	}
	if err := p.opts.removeAll()(run.ArtifactPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		p.warn("failed to remove artifacts for run %s at %s: %v", run.RunID, run.ArtifactPath, err)
	}
	return nil
}

// removeTaskLocks runs only while holding the exclusive run claim. A
// crashed worker may have left empty lock files behind outside the run tree.
func (p *pruner) removeTaskLocks(dir string) {
	if !strings.HasPrefix(filepath.Base(dir), "run-") {
		return
	}
	path := p.opts.Layout.RunTaskLocks(dir)
	if err := os.RemoveAll(path); err != nil {
		p.warn("failed to remove run task locks at %s: %v", path, err)
	}
}

// sweepOrphanArtifacts removes run artifact directories no remaining row
// references, once they are older than the orphan grace and no process holds
// the run they name.
func (p *pruner) sweepOrphanArtifacts(remaining []ledger.Run) error {
	orphans, err := orphanItems(p.opts.Layout, remaining, p.now.Add(-p.orphanGrace()))
	if err != nil {
		return err
	}
	for _, orphan := range orphans {
		claim, busy, err := claimRunID(p.opts.Layout, runIDFromDir(orphan.Path), p.prune.DryRun)
		if err != nil {
			return err
		}
		if busy {
			continue
		}
		if p.prune.DryRun {
			claim.release(false)
			p.removing[filepath.Clean(orphan.Path)] = true
			p.result.OrphansRemoved = append(p.result.OrphansRemoved, orphan)
			continue
		}
		removeErr := p.opts.removeAll()(orphan.Path)
		removed := removeErr == nil || errors.Is(removeErr, fs.ErrNotExist)
		if removed {
			p.removeTaskLocks(orphan.Path)
		}
		claim.release(removed)
		if !removed {
			p.warn("failed to remove orphan artifacts at %s: %v", orphan.Path, removeErr)
			continue
		}
		p.result.OrphansRemoved = append(p.result.OrphansRemoved, orphan)
	}
	return nil
}

// sweepWorkspaces removes git workspaces that no run in progress holds once
// their run directory is gone, or once they have sat idle past their run's
// retention window. A workspace with no owner record (a run that stopped
// between creating the directory and recording its owner) is removed once it
// is older than the orphan grace. An owner record that exists but cannot be
// read proves nothing about ownership, so that workspace is kept and reported
// in the warnings. Symlinked entries are never followed or removed.
func (p *pruner) sweepWorkspaces(remaining []ledger.Run) error {
	root := p.opts.Layout.WorkspacesRoot()
	if err := rejectSymlink(root); err != nil {
		return err
	}
	entries, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	byDir := make(map[string]ledger.Run, len(remaining))
	for _, run := range remaining {
		if strings.TrimSpace(run.ArtifactPath) != "" {
			byDir[filepath.Clean(run.ArtifactPath)] = run
		}
	}
	graceCutoff := p.now.Add(-p.orphanGrace())
	var removed []OrphanItem
	for _, entry := range entries {
		if !entry.IsDir() || entry.Type()&fs.ModeSymlink != 0 {
			continue
		}
		path := filepath.Join(root, entry.Name())
		claim, remove, err := p.claimWorkspace(path, entry, graceCutoff, byDir)
		if err != nil {
			if errors.Is(err, ErrLockUnavailable) {
				return err
			}
			p.warn("kept workspace %s: cannot determine its owner: %v", path, err)
			continue
		}
		if !remove {
			continue
		}
		item, ok, err := p.removeWorkspace(path)
		claim.release(false)
		if err != nil {
			return err
		}
		if ok {
			removed = append(removed, item)
		}
	}
	sort.Slice(removed, func(i, j int) bool { return removed[i].Path < removed[j].Path })
	p.result.OrphansRemoved = append(p.result.OrphansRemoved, removed...)
	return nil
}

// claimWorkspace decides whether one workspace goes and, when it does,
// returns the claim on its owning run that must be held while it is removed.
func (p *pruner) claimWorkspace(path string, entry fs.DirEntry, graceCutoff time.Time, byDir map[string]ledger.Run) (*runClaim, bool, error) {
	state, err := readWorkspace(path, entry)
	if err != nil {
		return nil, false, err
	}
	if !state.owned {
		return &runClaim{}, state.orphaned(graceCutoff), nil
	}
	runDir := state.runDir
	if p.removing[runDir] {
		return &runClaim{}, true, nil
	}
	run, known := byDir[runDir]
	mode := ledger.PostModeLive
	if known {
		mode = run.PostMode
	}
	var idleCutoff time.Time
	if window, ok := p.window(mode); ok {
		idleCutoff = p.now.Add(-window)
	}
	if !state.reclaimable(graceCutoff, idleCutoff) {
		return nil, false, nil
	}
	var claim *runClaim
	var busy bool
	if known {
		claim, busy, err = claimRun(p.opts.Layout, run, p.now, p.prune.DryRun)
	} else {
		claim, busy, err = claimRunID(p.opts.Layout, runIDFromDir(runDir), p.prune.DryRun)
	}
	if err != nil || busy {
		return nil, false, err
	}
	return claim, true, nil
}

func (p *pruner) removeWorkspace(path string) (OrphanItem, bool, error) {
	bytes, err := dirBytes(path)
	if err != nil {
		return OrphanItem{}, false, err
	}
	item := OrphanItem{Path: path, Bytes: bytes}
	if p.prune.DryRun {
		return item, true, nil
	}
	if err := p.opts.removeAll()(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		p.warn("failed to remove orphan workspace at %s: %v", path, err)
		return OrphanItem{}, false, nil
	}
	return item, true, nil
}

// sweepActivityLocks removes activity lock files left by runs whose rows are
// gone: runs that ended before their row was pruned, and probes of rows that
// were kept. A file younger than ActivityGrace may belong to a run that has
// locked it but not yet allocated its row.
func (p *pruner) sweepActivityLocks(remaining []ledger.Run) {
	root := p.opts.Layout.RunActivityLocksRoot()
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	known := make(map[string]bool, len(remaining))
	for _, run := range remaining {
		known[run.RunID] = true
	}
	cutoff := p.now.Add(-ActivityGrace)
	for _, entry := range entries {
		runID, ok := strings.CutSuffix(entry.Name(), ".lock")
		if !ok || !entry.Type().IsRegular() || known[runID] {
			continue
		}
		info, err := entry.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		claim, busy, err := claimRunID(p.opts.Layout, runID, false)
		if err != nil || busy {
			continue
		}
		claim.release(true)
	}
}

// removePRState removes the selected PR's own state once no run of it is
// left in remaining, which a run skipped as in progress prevents. A failure
// is a warning: the sweeps that follow still free the PR's clones.
func (p *pruner) removePRState(remaining []ledger.Run) {
	if p.prune.PRKey == "" {
		return
	}
	store, ok := p.opts.Store.(PRStore)
	if !ok {
		return
	}
	for _, run := range remaining {
		if run.PRKey == p.prune.PRKey {
			return
		}
	}
	removed, err := store.DeletePR(p.ctx, p.prune.PRKey)
	if err != nil {
		p.warn("kept the ledger state of %s: %v", p.prune.PRKey, err)
		return
	}
	p.result.PRStateRemoved = removed
}

func (p *pruner) warn(format string, args ...any) {
	p.result.Warnings = append(p.result.Warnings, fmt.Sprintf(format, args...))
}

// modifiedSince reports whether anything under dir changed after cutoff. A
// walk error other than a missing directory counts as recent, since it
// leaves the question open.
func modifiedSince(dir string, cutoff time.Time) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	errRecent := errors.New("recent")
	err := filepath.WalkDir(dir, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.ModTime().After(cutoff) {
			return errRecent
		}
		return nil
	})
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return false
	}
	return true
}

// workspaceLastActivity is the newest change time among the files git and
// cr touch when a workspace is created, fetched or checked out.
func workspaceLastActivity(workspace string) time.Time {
	repo := filepath.Join(workspace, "r")
	var latest time.Time
	for _, path := range []string{
		workspace,
		filepath.Join(workspace, runartifact.WorkspaceOwnerFile),
		repo,
		filepath.Join(repo, ".git"),
		filepath.Join(repo, ".git", "index"),
		filepath.Join(repo, ".git", "HEAD"),
		filepath.Join(repo, ".git", "FETCH_HEAD"),
		filepath.Join(repo, ".git", "logs", "HEAD"),
	} {
		info, err := os.Lstat(path)
		if err == nil && info.ModTime().After(latest) {
			latest = info.ModTime()
		}
	}
	return latest
}

// runIDFromDir recovers the run ID from a run-<id> artifact directory name.
func runIDFromDir(dir string) string {
	return strings.TrimPrefix(filepath.Base(dir), "run-")
}

// workspaceState is what the workspace sweep and Show read about one
// workspace directory before deciding anything.
type workspaceState struct {
	// owned is false when the workspace has no owner record.
	owned bool
	// runDir is the owning run's artifact directory, when owned.
	runDir string
	// runDirGone reports that the owning run's directory no longer exists.
	runDirGone bool
	// modTime is the workspace directory's own modification time.
	modTime time.Time
	// lastActivity is the newest change time among the files git and cr
	// touch when the workspace is created, fetched or checked out.
	lastActivity time.Time
}

// readWorkspace reads a workspace's owner record and whether its run
// directory still exists. An owner record that exists but cannot be read is
// an error: it proves nothing about ownership.
func readWorkspace(path string, entry fs.DirEntry) (workspaceState, error) {
	info, err := entry.Info()
	if err != nil {
		return workspaceState{}, err
	}
	state := workspaceState{modTime: info.ModTime(), lastActivity: workspaceLastActivity(path)}
	owner, err := runartifact.ReadWorkspaceOwner(path)
	if errors.Is(err, fs.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return workspaceState{}, err
	}
	state.owned = true
	state.runDir = filepath.Clean(owner.RunDir)
	if _, err := os.Stat(state.runDir); errors.Is(err, fs.ErrNotExist) {
		state.runDirGone = true
	} else if err != nil {
		return workspaceState{}, err
	}
	return state, nil
}

// orphaned reports whether no run can use the workspace any more: its run
// directory is gone, or it has no owner record and is older than graceCutoff
// (a run that stopped between creating it and recording its owner).
func (w workspaceState) orphaned(graceCutoff time.Time) bool {
	if w.owned {
		return w.runDirGone
	}
	return !w.modTime.After(graceCutoff)
}

// reclaimable reports whether prune removes the workspace, provided no run in
// progress holds it: it is orphaned, or it has an owner and has sat idle since
// idleCutoff, the start of its run's retention window. A zero idleCutoff
// (the run's data is kept forever) never makes a workspace idle.
func (w workspaceState) reclaimable(graceCutoff, idleCutoff time.Time) bool {
	if w.orphaned(graceCutoff) {
		return true
	}
	return w.owned && !idleCutoff.IsZero() && !w.lastActivity.After(idleCutoff)
}

// workspaceUsage totals every workspace directory and lists, without claiming
// anything, the orphaned ones. It leaves out workspaces that are only idle
// past their run's window: those belong to a run that still has data, and a
// dry-run prune is the preview of everything a prune removes. Unreadable
// owner records are left out of the orphans, as the sweep keeps them.
func workspaceUsage(layout statepaths.Layout, graceCutoff time.Time) (count int, bytes int64, orphans []OrphanItem, err error) {
	root := layout.WorkspacesRoot()
	if err := rejectSymlink(root); err != nil {
		return 0, 0, nil, err
	}
	entries, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, 0, nil, nil
	}
	if err != nil {
		return 0, 0, nil, err
	}
	for _, entry := range entries {
		if !entry.IsDir() || entry.Type()&fs.ModeSymlink != 0 {
			continue
		}
		path := filepath.Join(root, entry.Name())
		size, err := dirBytes(path)
		if err != nil {
			return 0, 0, nil, err
		}
		count++
		bytes += size
		if state, err := readWorkspace(path, entry); err == nil && state.orphaned(graceCutoff) {
			orphans = append(orphans, OrphanItem{Path: path, Bytes: size})
		}
	}
	sort.Slice(orphans, func(i, j int) bool { return orphans[i].Path < orphans[j].Path })
	return count, bytes, orphans, nil
}
