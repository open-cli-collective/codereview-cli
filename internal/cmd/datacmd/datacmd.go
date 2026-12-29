// Package datacmd wires the `cr data` command surface.
package datacmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/open-cli-collective/cli-common/profile/profilecmd"
	"github.com/spf13/cobra"

	"github.com/open-cli-collective/codereview-cli/internal/appruntime"
	"github.com/open-cli-collective/codereview-cli/internal/cmd/cmdruntime"
	"github.com/open-cli-collective/codereview-cli/internal/cmd/exitcode"
	"github.com/open-cli-collective/codereview-cli/internal/cmd/root"
	"github.com/open-cli-collective/codereview-cli/internal/config"
	"github.com/open-cli-collective/codereview-cli/internal/datalifecycle"
	"github.com/open-cli-collective/codereview-cli/internal/ledger"
	"github.com/open-cli-collective/codereview-cli/internal/progress"
	"github.com/open-cli-collective/codereview-cli/internal/prref"
	"github.com/open-cli-collective/codereview-cli/internal/runlock"
	"github.com/open-cli-collective/codereview-cli/internal/statepaths"
	"github.com/open-cli-collective/codereview-cli/internal/view"
)

type commandFlags struct {
	jsonOutput bool
	dryRun     bool
	olderThan  time.Duration
	keepLast   int
	pr         string
	yes        bool
}

// Register attaches the data command tree to rootCmd.
func Register(rootCmd *cobra.Command, opts *root.Options) {
	cmd := &cobra.Command{
		Use:   "data",
		Short: "Manage local review data",
		Long: `Manage local review data: the ledger, run artifacts under runs/ and
repository clones under ws/.

Each cr review first prunes run data older than the data.retention
window, 3 days unless set (cr config retention set --max-age), skipping
runs still in progress. Set data.retention.enforcement
to manual_only to prune only with cr data prune.`,
	}
	cmd.AddCommand(newShowCommand(opts), newPruneCommand(opts), newPurgeCommand(opts))
	// Run data is local and shared by every profile.
	rootCmd.AddCommand(profilecmd.NoProfile(cmd))
}

func newShowCommand(opts *root.Options) *cobra.Command {
	var flags commandFlags
	cmd := &cobra.Command{
		Use:   "show",
		Short: "Show local review data usage",
		Args:  exitcode.NoArgs("data show accepts no arguments"),
		RunE: func(cmd *cobra.Command, _ []string) error {
			layout, store, cleanup, err := openStore(cmd.Context(), progress.New(nil, true, nil), "data.show", false)
			if err != nil {
				return err
			}
			defer cleanup()
			// Orphans are counted with the grace the configured retention
			// gives prune. Show still works when the config cannot be loaded.
			retention, _ := configuredRetention(opts, true)
			stats, err := datalifecycle.Show(cmd.Context(), datalifecycle.Options{Layout: layout, Store: store}, retention)
			if err != nil {
				return err
			}
			result := view.NewDataShow(stats)
			return view.Render(opts.Stdout, flags.jsonOutput, result, func(w io.Writer) error {
				return view.RenderDataShowText(w, result)
			})
		},
	}
	addJSONFlag(cmd, &flags)
	return cmd
}

func newPruneCommand(opts *root.Options) *cobra.Command {
	var flags commandFlags
	flags.keepLast = -1
	cmd := &cobra.Command{
		Use:   "prune",
		Short: "Prune old local review data",
		Long: `Prune old local review data.

Without --older-than, --keep-last or --pr, prune applies the configured
data.retention window, 3 days unless set. --pr removes every run of one pull request whatever
its age, for use once the PR has merged or closed, and with its last run the
PR's own ledger row and reviewer cohorts. Runs in progress are skipped, not waited for, so prune
runs while other reviews are running. Prune also removes ledger rows whose
artifact directory is gone, unreferenced artifact directories, and git
workspaces that no running review holds once their run is gone or they have
sat idle past the window.`,
		Args: exitcode.NoArgs("data prune accepts no arguments"),
		RunE: func(cmd *cobra.Command, _ []string) error {
			logger := root.NewProgressLogger(opts)
			olderThanChanged := cmd.Flags().Changed("older-than")
			keepLastChanged := cmd.Flags().Changed("keep-last")
			prChanged := cmd.Flags().Changed("pr")
			if flags.olderThan > 0 && keepLastChanged {
				return exitcode.Usage(fmt.Errorf("--older-than and --keep-last are mutually exclusive"))
			}
			if prChanged && (olderThanChanged || keepLastChanged) {
				return exitcode.Usage(fmt.Errorf("--pr excludes --older-than and --keep-last"))
			}
			var prKey string
			if prChanged {
				key, err := prKeyFromURL(flags.pr)
				if err != nil {
					return exitcode.Usage(err)
				}
				prKey = key
			}
			if olderThanChanged && flags.olderThan <= 0 {
				return exitcode.Usage(fmt.Errorf("--older-than must be positive"))
			}
			if keepLastChanged && flags.keepLast < 0 {
				return exitcode.Usage(fmt.Errorf("--keep-last must be non-negative"))
			}
			var keepLast *int
			if keepLastChanged {
				keepLast = &flags.keepLast
			}
			retention, err := configuredRetention(opts, olderThanChanged || keepLastChanged || prChanged)
			if err != nil {
				return err
			}

			layout, store, cleanup, err := openStore(cmd.Context(), logger, "data.prune", !flags.dryRun)
			if err != nil {
				return err
			}
			defer cleanup()
			if !flags.dryRun {
				lock, lockErr := acquirePruneLock(cmd.Context(), layout)
				if lockErr != nil {
					return lockErr
				}
				defer func() { _ = lock.Release() }()
			}
			result, err := datalifecycle.Prune(cmd.Context(), datalifecycle.Options{
				Layout:   layout,
				Store:    store,
				Progress: lifecycleProgressReporter{logger: logger, command: "data.prune"},
			}, datalifecycle.PruneOptions{
				OlderThan: flags.olderThan,
				KeepLast:  keepLast,
				PRKey:     prKey,
				DryRun:    flags.dryRun,
				Retention: retention,
			})
			if err != nil {
				return err
			}
			if flags.dryRun {
				legacySpan := logger.Start("data.prune", "check_legacy", "data-root")
				legacyExists, err := statepaths.LegacyDataRootExists(layout)
				if err != nil {
					return legacySpan.End(err)
				}
				if legacyExists {
					legacyRoot := statepaths.LegacyDataRoot(layout)
					result.Warnings = append(result.Warnings, fmt.Sprintf("legacy data exists at %s or %s.migrating; dry-run does not migrate it, so this preview excludes legacy runs until a write command migrates them", legacyRoot, legacyRoot))
				}
				_ = legacySpan.End(nil)
			}
			rendered := view.NewDataPrune(result)
			return view.Render(opts.Stdout, flags.jsonOutput, rendered, func(w io.Writer) error {
				return view.RenderDataPruneText(w, rendered)
			})
		},
	}
	addJSONFlag(cmd, &flags)
	cmd.Flags().BoolVar(&flags.dryRun, "dry-run", false, "Report data that would be pruned without deleting")
	cmd.Flags().DurationVar(&flags.olderThan, "older-than", 0, "Prune runs older than this duration")
	cmd.Flags().IntVar(&flags.keepLast, "keep-last", -1, "Keep the newest N runs per post mode")
	cmd.Flags().StringVar(&flags.pr, "pr", "", "Prune every run of this pull request (its URL), whatever its age")
	return cmd
}

// prKeyFromURL returns the ledger key of the pull or merge request at raw.
func prKeyFromURL(raw string) (string, error) {
	ref, _, err := prref.ParsePullURL(strings.TrimSpace(raw))
	if err != nil {
		return "", fmt.Errorf("--pr: %w", err)
	}
	key, err := statepaths.PRKey(ref.Host, ref.Owner, ref.Repo, ref.Number)
	if err != nil {
		return "", fmt.Errorf("--pr: %w", err)
	}
	return key, nil
}

func newPurgeCommand(opts *root.Options) *cobra.Command {
	var flags commandFlags
	cmd := &cobra.Command{
		Use:   "purge",
		Short: "Purge all local review data",
		Args:  exitcode.NoArgs("data purge accepts no arguments"),
		RunE: func(_ *cobra.Command, _ []string) error {
			logger := root.NewProgressLogger(opts)
			if flags.yes && flags.dryRun {
				return exitcode.Usage(fmt.Errorf("--yes and --dry-run are mutually exclusive"))
			}
			layoutSpan := logger.Start("data.purge", "resolve_layout", "data-root")
			layout, err := statepaths.DefaultLayout()
			if err != nil {
				return layoutSpan.End(err)
			}
			_ = layoutSpan.End(nil)
			if !flags.dryRun {
				lock, lockErr := acquireDataLock(layout, "data purge")
				if lockErr != nil {
					return lockErr
				}
				defer func() { _ = lock.Release() }()
			}
			purgeSpan := logger.Start("data.purge", "purge_root", "data-root")
			result, err := datalifecycle.Purge(layout, flags.dryRun, flags.yes, nil)
			if err != nil {
				return exitcode.Usage(purgeSpan.End(err))
			}
			_ = purgeSpan.End(nil)
			rendered := view.NewDataPurge(result)
			return view.Render(opts.Stdout, flags.jsonOutput, rendered, func(w io.Writer) error {
				return view.RenderDataPurgeText(w, rendered)
			})
		},
	}
	addJSONFlag(cmd, &flags)
	cmd.Flags().BoolVar(&flags.dryRun, "dry-run", false, "Report the data root without deleting")
	cmd.Flags().BoolVar(&flags.yes, "yes", false, "Confirm permanent deletion")
	return cmd
}

func addJSONFlag(cmd *cobra.Command, flags *commandFlags) {
	root.AddJSONFlag(cmd, &flags.jsonOutput)
}

func openStore(ctx context.Context, logger *progress.Logger, command string, migrateLegacyData bool) (statepaths.Layout, datalifecycle.Store, func(), error) {
	layout, store, cleanup, err := ledger.OpenLedger(ctx, logger, command, "data-root", migrateLegacyData)
	if err != nil {
		return statepaths.Layout{}, nil, nil, err
	}
	if store == nil {
		return layout, emptyLifecycleStore{}, cleanup, nil
	}
	return layout, store, cleanup, nil
}

type lifecycleProgressReporter struct {
	logger  *progress.Logger
	command string
}

func (r lifecycleProgressReporter) Start(op, target string) datalifecycle.ProgressSpan {
	return lifecycleProgressSpan{r.logger.Start(r.command, op, target)}
}

type lifecycleProgressSpan struct{ *progress.Span }

func (s lifecycleProgressSpan) End(err error) { _ = s.Span.End(err) }

type emptyLifecycleStore struct{}

func (emptyLifecycleStore) ListRuns(context.Context) ([]ledger.Run, error) {
	return nil, nil
}

func (emptyLifecycleStore) DeleteRun(context.Context, string) error {
	return ledger.ErrNotFound
}

// pruneLockWait bounds how long an interactive prune waits for another prune,
// usually the automatic pass at the start of a review, to finish. Tests
// shorten it.
var pruneLockWait = 2 * time.Minute

// configuredRetention returns the data.retention policy. With an explicit
// selector the window only bounds idle workspaces, so a config that cannot be
// loaded falls back to the defaults instead of blocking the prune.
func configuredRetention(opts *root.Options, explicitSelector bool) (datalifecycle.RetentionPolicy, error) {
	cfg, err := cmdruntime.LoadConfig(opts)
	if errors.Is(err, config.ErrNotConfigured) || (err != nil && explicitSelector) {
		return appruntime.RetentionPolicyFromConfig(config.RetentionConfig{})
	}
	if err != nil {
		return datalifecycle.RetentionPolicy{}, err
	}
	return appruntime.RetentionPolicyFromConfig(cfg.Data.Retention)
}

// acquirePruneLock serializes this prune with any other. A missing data root
// returns no lock, for the same reason as acquireDataLock.
func acquirePruneLock(ctx context.Context, layout statepaths.Layout) (*runlock.Lock, error) {
	if _, err := os.Stat(layout.DataRoot); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	lock, err := datalifecycle.AcquirePruneLock(ctx, layout, pruneLockWait)
	if errors.Is(err, datalifecycle.ErrPruneRunning) {
		return nil, fmt.Errorf("data prune: another prune was still running after %s; retry later", pruneLockWait)
	}
	return lock, err
}

// acquireDataLock takes the data-root active-runs lock before a destructive
// lifecycle command so it cannot delete a live run's artifacts. A missing
// data root returns no lock: there is nothing to protect, and creating the
// lock file would materialize state the command promises not to create.
func acquireDataLock(layout statepaths.Layout, op string) (*runlock.Lock, error) {
	if _, err := os.Stat(layout.DataRoot); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	lock, err := runlock.Acquire(layout.ActiveRunsLock())
	if err != nil {
		if errors.Is(err, runlock.ErrHeld) {
			return nil, fmt.Errorf("%s: another cr instance appears to be running; wait for it to finish and retry", op)
		}
		return nil, err
	}
	return lock, nil
}
