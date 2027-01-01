// Package pipeline orchestrates review pipeline phases without owning command IO.
package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/open-cli-collective/codereview-cli/internal/agents"
	"github.com/open-cli-collective/codereview-cli/internal/config"
	"github.com/open-cli-collective/codereview-cli/internal/datalifecycle"
	"github.com/open-cli-collective/codereview-cli/internal/dossier"
	"github.com/open-cli-collective/codereview-cli/internal/gitprovider"
	"github.com/open-cli-collective/codereview-cli/internal/ledger"
	"github.com/open-cli-collective/codereview-cli/internal/llm"
	"github.com/open-cli-collective/codereview-cli/internal/llmlifecycle"
	"github.com/open-cli-collective/codereview-cli/internal/modelcatalog"
	"github.com/open-cli-collective/codereview-cli/internal/modelprefs"
	"github.com/open-cli-collective/codereview-cli/internal/pricing"
	"github.com/open-cli-collective/codereview-cli/internal/reporoot"
	"github.com/open-cli-collective/codereview-cli/internal/reportidentitysnapshot"
	"github.com/open-cli-collective/codereview-cli/internal/review"
	"github.com/open-cli-collective/codereview-cli/internal/reviewplan"
	"github.com/open-cli-collective/codereview-cli/internal/runartifact"
	"github.com/open-cli-collective/codereview-cli/internal/runlifecycle"
	"github.com/open-cli-collective/codereview-cli/internal/runlock"
	"github.com/open-cli-collective/codereview-cli/internal/sessionreuse"
	"github.com/open-cli-collective/codereview-cli/internal/stagemodel"
	"github.com/open-cli-collective/codereview-cli/internal/statepaths"
	"github.com/open-cli-collective/codereview-cli/internal/threadanalysis"
	"github.com/open-cli-collective/codereview-cli/internal/threadcontext"
	"github.com/open-cli-collective/codereview-cli/internal/workbench"
)

const (
	defaultMaxAgents      = 5
	defaultMaxConcurrency = 5
	defaultMaxPromptBytes = 512 * 1024
)

// ErrStructuredOutputInvalidAfterRetry marks a selector or rollup response that
// stayed invalid after the LLM retry path.
var ErrStructuredOutputInvalidAfterRetry = llm.ErrStructuredOutputInvalidAfterRetry

// ReadProvider is the PR read boundary needed by dry-run review.
type ReadProvider interface {
	GetPR(context.Context, gitprovider.PRRef) (gitprovider.PR, error)
	GetDiff(context.Context, gitprovider.PRRef) (gitprovider.UnifiedDiff, error)
	GetFileAtRef(context.Context, gitprovider.PRRef, string, string) ([]byte, error)
	ListTreeAtRef(context.Context, gitprovider.PRRef, string, string) ([]gitprovider.TreeEntry, error)
	ListInlineThreads(context.Context, gitprovider.PRRef) ([]gitprovider.InlineThread, error)
	ListReviews(context.Context, gitprovider.PRRef) ([]gitprovider.Review, error)
	ListIssueComments(context.Context, gitprovider.PRRef) ([]gitprovider.IssueComment, error)
	Capabilities() gitprovider.ProviderCaps
}

type rangeDiffProvider interface {
	GetDiffBetweenRefs(context.Context, gitprovider.PRRef, string, string) (gitprovider.UnifiedDiff, error)
}

// Store is the ledger behavior required by the dry-run pipeline.
type Store interface {
	ListRuns(context.Context) ([]ledger.Run, error)
	ListRunsForHeadScope(context.Context, ledger.ListRunsForHeadScopeParams) ([]ledger.Run, error)
	DeleteRun(context.Context, string) error
	AllocateRun(context.Context, ledger.AllocateRunParams) (ledger.Run, error)
	InsertSession(context.Context, ledger.Session) error
	GetSession(context.Context, string) (ledger.Session, error)
	InsertPlanningResult(context.Context, []ledger.Finding, []ledger.PlannedAction) error
	InsertPlannedActions(context.Context, []ledger.PlannedAction) error
	MergePlanningResult(context.Context, []ledger.Finding, []ledger.PlannedAction) error
	ListFindings(context.Context, string) ([]ledger.Finding, error)
	ListPlannedActions(context.Context, string) ([]ledger.PlannedAction, error)
	GetReviewerCohort(context.Context, ledger.ReviewerCohortScope) (ledger.ReviewerCohort, error)
	ReplaceReviewerCohort(context.Context, ledger.ReviewerCohort) error
	UpdateReviewerCohortSession(context.Context, ledger.ReviewerCohortScope, string, string, time.Time) error
	DeleteReviewerCohort(context.Context, ledger.ReviewerCohortScope) error
	CompleteRun(context.Context, string, ledger.Outcome, time.Time) error
}

var _ Store = (*ledger.Store)(nil)

// NamedSessionStore persists cross-run LLM sessions.
type NamedSessionStore interface {
	GetNamedSession(context.Context, string) (ledger.NamedSession, error)
	UpsertNamedSession(context.Context, ledger.NamedSession) error
	DeleteNamedSession(context.Context, string) error
}

// LLMTaskProgress records task-aware LLM pipeline breadcrumbs without owning
// command IO details.
type LLMTaskProgress = llmlifecycle.Progress

// LLMTaskProgressSpan is one active LLM task breadcrumb.
type LLMTaskProgressSpan = llmlifecycle.ProgressSpan

// LLMTaskProgressEvent describes one LLM task execution or reload.
type LLMTaskProgressEvent = llmlifecycle.ProgressEvent

// LLMTaskProgressResult describes the outcome of one task execution or reload.
type LLMTaskProgressResult = llmlifecycle.ProgressResult

// ReviewerProgress observes resolved reviewer catalogs and final assignments.
type ReviewerProgress interface {
	ReviewersResolved(ReviewerCatalogProgress)
	ReviewersSelected(ReviewerSelectionProgress)
}

// ReviewerCatalogProgress describes the final merged reviewer catalog.
type ReviewerCatalogProgress struct {
	RepoStatus   string
	TotalCount   int
	OfferedCount int
	Reviewers    []ReviewerProgressAgent
}

// ReviewerProgressAgent describes one reviewer and its winning source.
type ReviewerProgressAgent struct {
	AgentID              string
	Provenance           string
	SourceKind           string
	RequiredIfApplicable bool
}

// ReviewerSelectionProgress describes the authoritative selected assignments.
type ReviewerSelectionProgress struct {
	Reasoning string
	Reviewers []ReviewerAssignmentProgress
}

// ReviewerAssignmentProgress describes one selected reviewer assignment.
type ReviewerAssignmentProgress struct {
	ReviewerProgressAgent
	Rationale    string
	Files        []string
	AllowedFiles []string
}

// ContextBudget limits prompt size. A negative MaxPromptBytes disables checks.
type ContextBudget struct {
	MaxPromptBytes int
}

// Options contains dry-run pipeline dependencies.
type Options struct {
	Provider         ReadProvider
	Adapter          llm.Adapter
	Catalog          *modelcatalog.Catalog
	Store            Store
	NamedSessions    NamedSessionStore
	Layout           statepaths.Layout
	Warnings         io.Writer
	TaskProgress     LLMTaskProgress
	ReviewProgress   ReviewerProgress
	ThreadCheckpoint func(context.Context, ledger.Run, Request) error

	Now             func() time.Time
	NewRunID        func() string
	NewSessionRowID func() string
	NewFindingID    func() (review.FindingID, error)
	NewActionID     func(reviewplan.ActionKind) (string, error)

	Budget         ContextBudget
	MaxAgents      int
	MaxConcurrency int

	Retention           datalifecycle.RetentionPolicy
	RetentionManualOnly bool
	KeepWorkbench       bool
	// CaptureReportIdentity keeps a value-only, diagnostic snapshot of the
	// completed report plan. The zero value leaves this path inert.
	CaptureReportIdentity bool
	// CaptureFreshReportIdentityOnly excludes recovered dry-run plans from capture.
	CaptureFreshReportIdentityOnly bool

	GitCommand      func(context.Context, string, ...string) ([]byte, error)
	ResolveRepoRoot func(context.Context) (string, error)
}

// Request identifies one dry-run review.
type Request struct {
	PRRef           gitprovider.PRRef
	PRURL           string
	ProfileName     string
	SessionName     string
	Profile         config.Profile
	PostingIdentity gitprovider.Identity
	AgentDirs       []string

	SelectionModelOverride      string
	SelectionEffortOverride     string
	SelectionPromptInstructions string
	ReviewerModelOverride       string
	ReviewerModelTierOverride   string
	ReviewerEffortOverride      string
	ReviewerFast                bool
	ReviewBaseSHA               string
	ReviewHeadSHA               string
	// WithoutDiscussion replays a pinned dry-run review as a first pass: no
	// PR discussion is fetched, and no PR-scoped orchestrator or reviewer
	// session (which saw earlier discussion) is resumed or updated.
	WithoutDiscussion bool
	// Preflight keeps current PR discussion but starts fresh local review state.
	Preflight    bool
	Rerun        bool
	FreshSession bool

	FailOn              *review.Severity
	AllowSelfReview     bool
	AllowSelfApprove    bool
	NoResolveThreads    bool
	MajorRequestChanges bool

	// ToolVersion is the raw cr version string rendered in the rollup
	// footer (e.g. "0.3.63").
	ToolVersion string
}

// SelectionRequest runs only the selection phase without review persistence or posting.
type SelectionRequest struct {
	PRRef           gitprovider.PRRef
	ProfileName     string
	Profile         config.Profile
	PostingIdentity gitprovider.Identity
	AgentDirs       []string
	ArtifactDir     string
	ReviewBaseSHA   string
	ReviewHeadSHA   string
	MaxAgents       int

	SelectionModelOverride      string
	SelectionEffortOverride     string
	SelectionPromptInstructions string
}

// ArtifactPaths contains per-run artifact paths.
type ArtifactPaths = runartifact.Paths

type llmTaskStatus = llmlifecycle.Status

const (
	llmTaskStatusSucceeded      llmTaskStatus = llmlifecycle.StatusSucceeded
	llmTaskStatusFailedIsolated llmTaskStatus = llmlifecycle.StatusFailedIsolated
	llmTaskStatusFailedBlocking llmTaskStatus = llmlifecycle.StatusFailedBlocking
)

var errLLMTaskFailedBlocking = errors.New("pipeline: blocking LLM task failed")

type llmTaskError struct {
	status llmTaskStatus
	err    error
}

func (e *llmTaskError) Error() string {
	if e == nil || e.err == nil {
		return errLLMTaskFailedBlocking.Error()
	}
	return e.err.Error()
}

func (e *llmTaskError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

func (e *llmTaskError) Is(target error) bool {
	return target == errLLMTaskFailedBlocking && e != nil && e.status == llmTaskStatusFailedBlocking
}

// Result is the completed dry-run pipeline output.
type Result struct {
	Run                    ledger.Run
	PR                     gitprovider.PR
	PRKey                  string
	Artifacts              ArtifactPaths
	Quota                  llm.Quota
	QuotaSupported         bool
	QuotaLow               bool
	Catalog                agents.Catalog
	Selection              llm.Selection
	Findings               []review.Finding
	Rollup                 review.Rollup
	Plan                   reviewplan.Plan
	Sessions               []ledger.Session
	PlannedActions         []ledger.PlannedAction
	NamedSessionCandidate  *ledger.NamedSession
	FailOnTriggered        bool
	EffectiveCaps          reviewplan.ProviderCaps
	AgentDefsChanged       bool
	CurrentBaseSHA         string
	CurrentHeadSHA         string
	ReviewBaseSHA          string
	ReviewHeadSHA          string
	ThreadAnalysisFailures []threadanalysis.Failure
	WithoutDiscussion      bool
	ReportIdentity         *reportidentitysnapshot.Snapshot `json:"-"`
	ReviewerFailures       []ReviewerFailure
	ReviewerCoverage       []reviewplan.ReviewerCoverageSummary
	RelocationAssessments  []ReviewerRelocationAssessments
	coverageArtifactDigest string
	reviewerFastDelivered  string
}

// ReviewerFailure records an isolated reviewer LLM task failure that should not
// abort the whole run.
type ReviewerFailure struct {
	TaskID  string `json:"task_id"`
	AgentID string `json:"agent_id"`
	Error   string `json:"error"`
}

const (
	reviewerCoverageCompleteBroad        = "complete_broad"
	reviewerCoverageCompleteConstrained  = "complete_constrained"
	reviewerCoverageIncompleteSkipped    = "incomplete_skipped"
	reviewerCoverageIncompleteFailed     = "incomplete_failed"
	reviewerCoverageIncompleteUnassigned = "incomplete_unassigned"
	reviewerCoverageIncompleteTool       = "incomplete_tool"
	reviewerToolDiagnosticMaxRunes       = 300
)

var reviewerDiagnosticPathRE = regexp.MustCompile(`([A-Za-z]:[\\/]|/)[^[:space:]]+`)

// SelectionSession describes the single LLM turn used for selection-only execution.
type SelectionSession struct {
	ProviderReportedSessionID string
	ProviderSessionID         string
	Adapter                   string
	Model                     string
	Effort                    string
	StartedAt                 time.Time
	CompletedAt               time.Time
	Response                  llm.Response
}

// SelectionResult is the selection-only pipeline output.
type SelectionResult struct {
	PR               gitprovider.PR
	PRKey            string
	Artifacts        ArtifactPaths
	Quota            llm.Quota
	QuotaSupported   bool
	QuotaLow         bool
	Catalog          agents.Catalog
	ParsedDiff       ParsedDiff
	ChangedFiles     []string
	Threads          []gitprovider.InlineThread
	Selection        llm.Selection
	SelectionSession SelectionSession
	EffectiveCaps    reviewplan.ProviderCaps
	AgentDefsChanged bool
	CurrentBaseSHA   string
	CurrentHeadSHA   string
	ReviewBaseSHA    string
	ReviewHeadSHA    string
}

type sessionDraft = llmlifecycle.SessionDraft

type executionMode struct {
	live         bool
	run          ledger.Run
	planPostMode reviewplan.PostMode
	completeAs   ledger.Outcome
}

type namedSessionState struct {
	enabled                  bool
	active                   sessionreuse.Scope
	stored                   *ledger.NamedSession
	supportsResume           bool
	currentProviderSessionID string
	createdAt                time.Time
	store                    NamedSessionStore
}

type selectionSetupRequest struct {
	PRRef            gitprovider.PRRef
	Profile          config.Profile
	PostingIdentity  gitprovider.Identity
	AgentDirs        []string
	ReviewBaseSHA    string
	ReviewHeadSHA    string
	NoResolveThreads bool
	// WithoutDiscussion skips every PR discussion read, independent of pinning.
	WithoutDiscussion bool
	ResolvedPR        *reviewPRContext
	InvocationRoot    *string
	ResolveArtifacts  func(gitprovider.PR) (ArtifactPaths, error)
}

type preparedSelectionContext struct {
	pr               gitprovider.PR
	reviewPR         gitprovider.PR
	prKey            string
	artifacts        ArtifactPaths
	rawDiff          string
	reconstructed    bool
	quota            llm.Quota
	quotaSupported   bool
	quotaLow         bool
	parsed           ParsedDiff
	changedFiles     []string
	threads          []gitprovider.InlineThread
	threadContext    []threadcontext.Thread
	reviews          []gitprovider.Review
	issueComments    []gitprovider.IssueComment
	catalog          agents.Catalog
	effectiveCaps    reviewplan.ProviderCaps
	agentDefsChanged bool
	currentBaseSHA   string
	currentHeadSHA   string
	reviewBaseSHA    string
	reviewHeadSHA    string
	relocations      relocationReviewState
	fastRequested    bool
	fastIgnored      bool
}

type selectionPhaseRequest struct {
	RunID                       string
	DurableSession              bool
	Profile                     config.Profile
	SelectionModelOverride      string
	SelectionEffortOverride     string
	SelectionPromptInstructions string
	ReviewPR                    gitprovider.PR
	Catalog                     agents.Catalog
	ParsedDiff                  ParsedDiff
	RelocationMoves             []relocationMove
	RelocationManifestDigest    string
	Threads                     []gitprovider.InlineThread
	ThreadContext               []threadcontext.Thread
	Artifacts                   ArtifactPaths
	ResumeSessionID             string
	MaxAgents                   int
}

type reviewPRContext struct {
	pr             gitprovider.PR
	reviewPR       gitprovider.PR
	pinnedReview   bool
	currentBaseSHA string
	currentHeadSHA string
}

// DryRun executes the dry-run review pipeline.
func DryRun(ctx context.Context, opts Options, req Request) (Result, error) {
	req.Profile = profileWithCatalog(opts, req.Profile)
	if err := validate(opts, req); err != nil {
		return Result{}, err
	}
	if err := tryPruneRetention(ctx, opts); err != nil {
		return Result{}, err
	}
	return execute(ctx, opts, req, executionMode{
		planPostMode: reviewplan.PostModeDryRun,
		completeAs:   ledger.OutcomeDryRun,
	})
}

// Live executes the review planning phases into a gate-allocated live run.
func Live(ctx context.Context, opts Options, req Request, run ledger.Run) (Result, error) {
	req.Profile = profileWithCatalog(opts, req.Profile)
	if req.Preflight {
		return Result{}, Failure(FailureTerminal, fmt.Errorf("pipeline: preflight requires dry-run review"))
	}
	if hasDryRunStageOverrides(req) {
		return Result{}, Failure(FailureTerminal, fmt.Errorf("pipeline: selection and reviewer overrides require dry-run review"))
	}
	if strings.TrimSpace(req.ReviewBaseSHA) != "" || strings.TrimSpace(req.ReviewHeadSHA) != "" {
		return Result{}, Failure(FailureTerminal, fmt.Errorf("pipeline: pinned review SHAs require dry-run review"))
	}
	if req.WithoutDiscussion {
		return Result{}, Failure(FailureTerminal, fmt.Errorf("pipeline: review without discussion requires dry-run review"))
	}
	if strings.TrimSpace(run.RunID) == "" {
		return Result{}, Failure(FailureTerminal, fmt.Errorf("pipeline: live run ID is required"))
	}
	if strings.TrimSpace(run.ArtifactPath) == "" {
		return Result{}, Failure(FailureTerminal, fmt.Errorf("pipeline: live artifact path is required"))
	}
	if run.PostMode != ledger.PostModeLive {
		return Result{}, Failure(FailureTerminal, fmt.Errorf("pipeline: live run post mode is required"))
	}
	return execute(ctx, opts, req, executionMode{
		live:         true,
		run:          run,
		planPostMode: reviewplan.PostModeLive,
	})
}

// SelectionOnly executes only the selection phase using caller-owned artifacts.
func SelectionOnly(ctx context.Context, opts Options, req SelectionRequest) (SelectionResult, error) {
	req.Profile = profileWithCatalog(opts, req.Profile)
	if err := validateSelectionOnly(opts, req); err != nil {
		return SelectionResult{}, err
	}
	invocationRoot, err := resolveInvocationRootForSafety(ctx, opts)
	if err != nil {
		return SelectionResult{}, err
	}
	if err := agents.RequireSafeProfileSources(req.Profile.AgentSources, invocationRoot); err != nil {
		return SelectionResult{}, err
	}
	reviewCtx, err := resolveReviewPRContext(ctx, opts.Provider, req.PRRef, req.ReviewBaseSHA, req.ReviewHeadSHA)
	if err != nil {
		return SelectionResult{}, err
	}
	if err := validateRepositoryBinding(req.PRRef, req.Profile.Git.Host, reviewCtx.reviewPR); err != nil {
		return SelectionResult{}, err
	}

	prepared, err := prepareSelectionContext(ctx, opts, selectionSetupRequest{
		PRRef:            req.PRRef,
		Profile:          req.Profile,
		PostingIdentity:  req.PostingIdentity,
		AgentDirs:        req.AgentDirs,
		ReviewBaseSHA:    req.ReviewBaseSHA,
		ReviewHeadSHA:    req.ReviewHeadSHA,
		NoResolveThreads: false,
		ResolvedPR:       &reviewCtx,
		InvocationRoot:   &invocationRoot,
		ResolveArtifacts: func(gitprovider.PR) (ArtifactPaths, error) {
			return ArtifactPathsFromDir(req.ArtifactDir), nil
		},
	})
	if err != nil {
		return SelectionResult{}, err
	}
	if err := workbench.Prepare(ctx, workbenchDeps(opts), workbench.Request{
		PRRef:            req.PRRef,
		ReviewPR:         prepared.reviewPR,
		ChangedFiles:     prepared.changedFiles,
		Artifacts:        prepared.artifacts,
		HeadRefNamespace: opts.Provider.Capabilities().HeadRefNamespace,
	}); err != nil {
		return SelectionResult{}, err
	}
	if err := recoverOmittedPatches(ctx, opts, &prepared); err != nil {
		return SelectionResult{}, err
	}
	result := prepared.selectionResult()
	manifest, baseTree, headTree, err := prepareRelocationManifest(ctx, workbenchDeps(opts).GitCommand, prepared.artifacts, prepared.reviewPR.Base.SHA, prepared.reviewPR.Head.SHA, prepared.parsed.Patches)
	if err != nil {
		return SelectionResult{}, Failure(FailureTerminal, err)
	}
	symlinks, err := prepareSymlinkMetadata(ctx, workbenchDeps(opts).GitCommand, prepared.artifacts, prepared.reviewPR.Base.SHA, prepared.reviewPR.Head.SHA, baseTree, headTree, prepared.parsed.Patches)
	if err != nil {
		return SelectionResult{}, Failure(FailureTerminal, err)
	}
	prepared.relocations = relocationReviewState{Manifest: manifest, BaseTree: baseTree, HeadTree: headTree, Symlinks: symlinks}
	prepared.changedFiles = reviewerAssignmentPaths(prepared.parsed.Patches, manifest.Moves)
	if err := dossier.Prepare(ctx, dossierEnv(opts, prepared.artifacts), dossier.PreparationRequest{
		Profile:                 req.Profile,
		SelectionModelOverride:  req.SelectionModelOverride,
		SelectionEffortOverride: req.SelectionEffortOverride,
		Artifacts:               prepared.artifacts,
	}); err != nil {
		return SelectionResult{}, pipelineTaskError(err)
	}
	if len(prepared.parsed.Patches) == 0 {
		return result, nil
	}
	if len(prepared.catalog.Agents) == 0 {
		return result, fmt.Errorf("pipeline: no reviewer agents available from profile, repo, or --agents-dir sources")
	}

	selection, session, _, err := runSelectionPhase(ctx, opts, selectionPhaseRequest{
		Profile:                     req.Profile,
		SelectionModelOverride:      req.SelectionModelOverride,
		SelectionEffortOverride:     req.SelectionEffortOverride,
		SelectionPromptInstructions: req.SelectionPromptInstructions,
		ReviewPR:                    prepared.reviewPR,
		Catalog:                     prepared.catalog,
		ParsedDiff:                  prepared.parsed,
		RelocationMoves:             prepared.relocations.Manifest.Moves,
		RelocationManifestDigest:    prepared.relocations.Manifest.Digest,
		Threads:                     prepared.threads,
		ThreadContext:               prepared.threadContext,
		Artifacts:                   prepared.artifacts,
		MaxAgents:                   selectionMaxAgents(req.MaxAgents, opts.MaxAgents),
	})
	result.SelectionSession = selectionSessionFromDraft(session)
	if err != nil {
		return result, err
	}
	result.Selection = selection
	return result, nil
}

func selectionMaxAgents(requested, fallback int) int {
	if requested > 0 {
		return requested
	}
	return fallback
}

func profileWithCatalog(opts Options, profile config.Profile) config.Profile {
	if opts.Catalog != nil {
		profile.LLM = profile.LLM.WithCatalog(opts.Catalog)
	}
	return profile
}

func execute(ctx context.Context, opts Options, req Request, mode executionMode) (out Result, err error) {
	req.Profile = profileWithCatalog(opts, req.Profile)
	if err := validate(opts, req); err != nil {
		if mode.live {
			return Result{}, Failure(FailureTerminal, err)
		}
		return Result{}, err
	}
	invocationRoot, err := resolveInvocationRootForSafety(ctx, opts)
	if err != nil {
		return Result{}, err
	}
	if err := agents.RequireSafeProfileSources(req.Profile.AgentSources, invocationRoot); err != nil {
		if mode.live {
			return Result{}, Failure(FailureTerminal, err)
		}
		return Result{}, err
	}
	// Hold the data-root active-runs lock shared for the whole run so no
	// concurrently starting instance can prune this run's artifacts out from
	// under it. The lock is advisory and best-effort: failing to take it
	// degrades to today's unguarded behavior rather than blocking the review.
	if shared, lockErr := runlock.AcquireShared(opts.Layout.ActiveRunsLock()); lockErr == nil {
		defer func() { _ = shared.Release() }()
	} else {
		opts.emitWarning(fmt.Sprintf("proceeding without the active-runs lock (concurrent prunes may disrupt this run): %v", lockErr))
	}
	completed := false
	failureOutcome := ledger.OutcomeFailed
	now := opts.now()
	maxAgents := opts.MaxAgents
	maxConcurrency := opts.maxConcurrency(opts.maxAgents())
	runID := ""
	if mode.live {
		runID = mode.run.RunID
	}
	reviewCtx, err := resolveReviewPRContext(ctx, opts.Provider, req.PRRef, req.ReviewBaseSHA, req.ReviewHeadSHA)
	if err != nil {
		return Result{}, err
	}
	if err := validateRepositoryBinding(req.PRRef, req.Profile.Git.Host, reviewCtx.reviewPR); err != nil {
		if mode.live {
			return Result{}, Failure(FailureTerminal, err)
		}
		return Result{}, err
	}
	var resumedDryRun *ledger.Run
	if !mode.live && !req.Rerun && !req.Preflight {
		run, ok, err := findIncompleteDryRun(ctx, opts.Store, req, reviewCtx.reviewPR)
		if err != nil {
			return Result{}, err
		}
		if ok {
			resumedDryRun = &run
			runID = run.RunID
		}
	}
	if !mode.live && strings.TrimSpace(runID) == "" {
		runID = opts.newRunID()
	}
	// Hold the run's activity lock until the run returns, so retention in any
	// process treats this run as in progress. Fail-open like the active-runs
	// lock above.
	releaseRun := datalifecycle.HoldRun(ctx, opts.Layout, runID, opts.emitWarning)
	if resumedDryRun != nil {
		// A prune may have deleted the dry run chosen above before the lock
		// was held. Now that no prune can, look again, and start a fresh run
		// if it is gone.
		run, ok, err := findIncompleteDryRun(ctx, opts.Store, req, reviewCtx.reviewPR)
		if err != nil {
			releaseRun()
			return Result{}, err
		}
		if !ok || run.RunID != runID {
			releaseRun()
			resumedDryRun = nil
			runID = opts.newRunID()
			releaseRun = datalifecycle.HoldRun(ctx, opts.Layout, runID, opts.emitWarning)
		}
	}
	defer releaseRun()
	if sameIdentity(reviewCtx.pr.Author, req.PostingIdentity) && req.Profile.ReviewerCredentials != nil && !req.AllowSelfReview {
		return Result{}, fmt.Errorf("pipeline: reviewer credentials resolve to PR author %q; pass --allow-self-review to continue", req.PostingIdentity.Login)
	}
	prepared, err := prepareSelectionContext(ctx, opts, selectionSetupRequest{
		PRRef:             req.PRRef,
		Profile:           req.Profile,
		PostingIdentity:   req.PostingIdentity,
		AgentDirs:         req.AgentDirs,
		ReviewBaseSHA:     req.ReviewBaseSHA,
		ReviewHeadSHA:     req.ReviewHeadSHA,
		NoResolveThreads:  req.NoResolveThreads,
		WithoutDiscussion: req.WithoutDiscussion,
		ResolvedPR:        &reviewCtx,
		InvocationRoot:    &invocationRoot,
		ResolveArtifacts: func(reviewPR gitprovider.PR) (ArtifactPaths, error) {
			if mode.live {
				return ArtifactPathsFromDir(mode.run.ArtifactPath), nil
			}
			if resumedDryRun != nil {
				return ArtifactPathsFromDir(resumedDryRun.ArtifactPath), nil
			}
			return ArtifactPathsForRun(opts.Layout, req.PRRef, reviewPR, req.ProfileName, runlifecycle.PostingKey(req.PostingIdentity), runID)
		},
	})
	if err != nil {
		return Result{}, err
	}
	prepared.fastRequested = req.ReviewerFast

	result := prepared.reviewResult()
	result.WithoutDiscussion = req.WithoutDiscussion
	run := mode.run
	if !mode.live {
		if resumedDryRun != nil {
			run = *resumedDryRun
		} else {
			run, err = opts.Store.AllocateRun(ctx, ledger.AllocateRunParams{
				PRKey:           prepared.prKey,
				PRURL:           req.PRURL,
				RunID:           runID,
				SHA:             prepared.reviewPR.Head.SHA,
				BaseSHA:         prepared.reviewPR.Base.SHA,
				Profile:         req.ProfileName,
				PostingIdentity: runlifecycle.PostingKey(req.PostingIdentity),
				PostMode:        ledger.PostModeDryRun,
				StartedAt:       now,
				ArtifactPath:    prepared.artifacts.Dir,
			})
			if err != nil {
				return Result{}, err
			}
			kind := runartifact.KindReview
			if req.Preflight {
				kind = runartifact.KindPreflight
			}
			if err := runartifact.WriteMarkerWithOptions(prepared.artifacts.Dir, kind, run.RunID, runartifact.MarkerOptions{WithoutDiscussion: req.WithoutDiscussion}); err != nil {
				return Result{}, err
			}
		}
		defer func() {
			if !completed {
				_ = opts.Store.CompleteRun(context.Background(), run.RunID, failureOutcome, opts.now())
			}
		}()
	}
	result.Run = run

	if err := workbench.Prepare(ctx, workbenchDeps(opts), workbench.Request{
		PRRef:            req.PRRef,
		ReviewPR:         prepared.reviewPR,
		ChangedFiles:     prepared.changedFiles,
		Artifacts:        prepared.artifacts,
		HeadRefNamespace: opts.Provider.Capabilities().HeadRefNamespace,
		Offline:          req.WithoutDiscussion,
	}); err != nil {
		if errors.Is(err, workbench.ErrUnsafeFetchRef) || errors.Is(err, workbench.ErrInvalidRepositoryIdentity) {
			return Result{}, Failure(FailureTerminal, err)
		}
		return Result{}, err
	}
	if err := recoverOmittedPatches(ctx, opts, &prepared); err != nil {
		return Result{}, err
	}
	manifest, baseTree, headTree, err := prepareRelocationManifest(ctx, workbenchDeps(opts).GitCommand, prepared.artifacts, prepared.reviewPR.Base.SHA, prepared.reviewPR.Head.SHA, prepared.parsed.Patches)
	if err != nil {
		return Result{}, Failure(FailureTerminal, err)
	}
	symlinks, err := prepareSymlinkMetadata(ctx, workbenchDeps(opts).GitCommand, prepared.artifacts, prepared.reviewPR.Base.SHA, prepared.reviewPR.Head.SHA, baseTree, headTree, prepared.parsed.Patches)
	if err != nil {
		return Result{}, Failure(FailureTerminal, err)
	}
	prepared.relocations = relocationReviewState{Manifest: manifest, BaseTree: baseTree, HeadTree: headTree, Symlinks: symlinks}
	prepared.changedFiles = reviewerAssignmentPaths(prepared.parsed.Patches, manifest.Moves)
	if err := dossier.Prepare(ctx, dossierEnv(opts, prepared.artifacts), dossier.PreparationRequest{
		RunID:                   run.RunID,
		Profile:                 req.Profile,
		SelectionModelOverride:  req.SelectionModelOverride,
		SelectionEffortOverride: req.SelectionEffortOverride,
		Artifacts:               prepared.artifacts,
	}); err != nil {
		return Result{}, pipelineTaskError(err)
	}
	if err := writeReviewerInputArtifacts(prepared.artifacts, prepared.rawDiff); err != nil {
		return Result{}, err
	}

	findingSessions, blockingFailure, err := executePlanPhases(ctx, opts, req, mode, run, &prepared, now, maxAgents, maxConcurrency, &result)
	if err != nil {
		if blockingFailure {
			failureOutcome = ledger.OutcomeIncomplete
		}
		return Result{}, err
	}
	incompletePreflight := req.Preflight && result.Plan.Incomplete
	if opts.CaptureReportIdentity && !incompletePreflight && (!opts.CaptureFreshReportIdentityOnly || resumedDryRun == nil) {
		result.ReportIdentity = captureReportIdentitySnapshot(req, result, prepared.threadContext)
	}
	if err := persistExecutionResult(ctx, opts, req, run, prepared, findingSessions, &result); err != nil {
		return Result{}, err
	}
	if !mode.live {
		if result.NamedSessionCandidate != nil {
			if err := opts.NamedSessions.UpsertNamedSession(ctx, *result.NamedSessionCandidate); err != nil {
				return Result{}, err
			}
		}
		outcome := mode.completeAs
		if incompletePreflight {
			outcome = ledger.OutcomeIncomplete
		}
		result.Run.Outcome = &outcome
		if err := opts.Store.CompleteRun(ctx, run.RunID, outcome, opts.now()); err != nil {
			return Result{}, err
		}
	}
	completed = true
	if !mode.live {
		// Live runs post through the outbox after this returns; their teardown
		// is keyed to the terminal post outcome instead.
		opts.removeWorkbench(prepared.artifacts)
	}
	result.FailOnTriggered = failOnTriggered(result.Findings, req.FailOn)
	return result, nil
}

func executePlanPhases(ctx context.Context, opts Options, req Request, mode executionMode, run ledger.Run, prepared *preparedSelectionContext, now time.Time, maxAgents, maxConcurrency int, result *Result) (map[review.FindingID]string, bool, error) {
	repoSources := append([]agents.SourceInfo(nil), prepared.catalog.Sources...)
	if len(prepared.parsed.Patches) == 0 {
		if sessionName := strings.TrimSpace(req.SessionName); sessionName != "" {
			if !mode.live {
				return nil, false, fmt.Errorf("pipeline: named session %q requires live review", sessionName)
			}
			opts.emitWarning(fmt.Sprintf("session %q was not updated because no orchestrator session was produced", sessionName))
		}
		plan, err := opts.buildPlan(req, prepared.pr, mode.planPostMode, result.EffectiveCaps, reviewplan.Diff{}, nil, review.Rollup{}, nil, true, result.AgentDefsChanged, planRunInputs{repoSources: repoSources})
		if err != nil {
			return nil, false, err
		}
		result.Plan = plan
		return nil, false, nil
	}
	if dossier.RepoGuidanceUnavailableReason(repoSources) != "" {
		plan, err := opts.buildPlan(req, prepared.reviewPR, mode.planPostMode, result.EffectiveCaps, prepared.parsed.PlanDiff, nil, review.Rollup{}, nil, false, result.AgentDefsChanged, planRunInputs{
			repoSources: repoSources,
			startedAt:   now,
		})
		if err != nil {
			return nil, false, err
		}
		result.Plan = plan
		return nil, false, nil
	}
	if len(prepared.catalog.Agents) == 0 {
		return nil, false, Failure(FailureTerminal, fmt.Errorf("pipeline: no reviewer agents available from profile, repo, or --agents-dir sources"))
	}
	return executeLLMPhases(ctx, opts, req, mode, run, prepared, repoSources, now, maxAgents, maxConcurrency, result)
}

func executeLLMPhases(ctx context.Context, opts Options, req Request, mode executionMode, run ledger.Run, prepared *preparedSelectionContext, repoSources []agents.SourceInfo, now time.Time, maxAgents, maxConcurrency int, result *Result) (map[review.FindingID]string, bool, error) {
	runtimeConfig, err := resolveSelectionRuntimeConfig(req.Profile, req.SelectionModelOverride, req.SelectionEffortOverride)
	if err != nil {
		return nil, false, Failure(FailureTerminal, err)
	}
	// Private author checks and discussion-free replays leave the PR's
	// persistent conversations alone. Empty session and cohort state also
	// makes the cross-run checkpoints no-ops.
	reuseConversations := !req.WithoutDiscussion && !req.Preflight
	var namedSession namedSessionState
	var cohortScope ledger.ReviewerCohortScope
	var selection llm.Selection
	var reviewerResumeIDs map[string]string
	reusedCohort := false
	if reuseConversations {
		namedSession, err = prepareNamedSession(ctx, opts, req, mode.live, runtimeConfig.model, now)
		if err != nil {
			return nil, false, err
		}
		cohortScope = ledger.ReviewerCohortScope{PRKey: prepared.prKey, Profile: req.ProfileName, PostingIdentity: runlifecycle.PostingKey(req.PostingIdentity)}
		selection, reviewerResumeIDs, reusedCohort, err = loadReviewerCohort(ctx, opts, req, cohortScope, prepared.catalog, reviewerAssignmentPaths(prepared.parsed.Patches, prepared.relocations.Manifest.Moves), maxAgents)
		if err != nil {
			return executionPhaseFailure(err)
		}
	}
	if reusedCohort {
		if err := restoreOrchestratorSessionFromRun(ctx, opts.Store, run.RunID, prepared.artifacts, &namedSession); err != nil {
			return nil, false, err
		}
	}
	selectionInRun := false
	reviewerInRun := false
	if reusedCohort {
		if _, selectionInRun, err = llmlifecycle.ReadMetadata(lifecyclePaths(prepared.artifacts), orchestratorSelectionStage); err != nil {
			return nil, false, err
		}
		if selectionInRun {
			reviewerInRun, err = hasReviewerTaskMetadata(prepared.artifacts, selection.SelectedAgents)
			if err != nil {
				return nil, false, err
			}
		}
	}
	var selectionSession sessionDraft
	var selectionLedgerSession ledger.Session
	selectionRan := !reusedCohort || selectionInRun && reviewerInRun
	if selectionRan {
		selection, selectionSession, selectionLedgerSession, err = runSelectionPhase(ctx, opts, selectionPhaseRequest{
			RunID:                       run.RunID,
			DurableSession:              namedSession.enabled && namedSession.supportsResume,
			Profile:                     req.Profile,
			SelectionModelOverride:      req.SelectionModelOverride,
			SelectionEffortOverride:     req.SelectionEffortOverride,
			SelectionPromptInstructions: req.SelectionPromptInstructions,
			ReviewPR:                    prepared.reviewPR,
			Catalog:                     prepared.catalog,
			ParsedDiff:                  prepared.parsed,
			RelocationMoves:             prepared.relocations.Manifest.Moves,
			RelocationManifestDigest:    prepared.relocations.Manifest.Digest,
			Threads:                     prepared.threads,
			ThreadContext:               prepared.threadContext,
			Artifacts:                   prepared.artifacts,
			ResumeSessionID:             namedSession.resumeID(),
			MaxAgents:                   maxAgents,
		})
		if checkpointErr := namedSession.checkpointSessionID(ctx, selectionSession, opts.now()); checkpointErr != nil {
			return nil, false, checkpointErr
		}
		if err != nil {
			return executionPhaseFailure(err)
		}
	} else {
		opts.emitReviewerSelection(prepared.catalog, selection)
	}
	result.Selection = selection
	result.Sessions = appendSessionIfPresent(result.Sessions, selectionLedgerSession)

	// Fast capability is a property of the resolved reviewers that were
	// selected for this run. Check after selection so an unsupported offer that
	// was not selected cannot disable fast mode for the whole review.
	effectiveFast, warning, err := resolveReviewerFastMode(req, selection, prepared.catalog)
	if err != nil {
		return nil, false, err
	}
	prepared.fastIgnored = req.ReviewerFast && !effectiveFast
	req.ReviewerFast = effectiveFast
	opts.emitWarning(warning)
	if !reusedCohort && reuseConversations {
		if err := persistReviewerCohort(ctx, opts, req, cohortScope, prepared.catalog, selection, now); err != nil {
			return nil, false, err
		}
	}

	selectionTaskIDs := []string{orchestratorSelectionStage}
	if reusedCohort && !selectionInRun {
		selectionTaskIDs = nil
	}
	threadResponses, threadFailures, err := analyzeReviewThreads(ctx, opts, req, run, prepared.artifacts, prepared.threadContext, namedSession.resumeID(), func(sessionID string) error {
		return namedSession.checkpointProviderSessionID(ctx, sessionID, opts.now())
	})
	if err != nil {
		return executionPhaseFailure(err)
	}
	result.ThreadAnalysisFailures = threadFailures
	checkpointActions, err := checkpointThreadResponses(ctx, opts, req, mode, run, result.EffectiveCaps, threadResponses)
	if err != nil {
		return nil, false, err
	}
	reviewerThreadResponses, reviewerCheckpointActions := recoverCheckpointThreadResponses(threadResponses, prepared.threadContext, checkpointActions)
	reviewerRun, err := runReviewers(ctx, opts, req, run.RunID, prepared.reviewPR, prepared.catalog, prepared.parsed, prepared.artifacts, selection, selectionTaskIDs, maxConcurrency, cohortScope, reviewerResumeIDs, prepared.relocations, reviewerDiscussionCheckpoint{responses: reviewerThreadResponses, actions: reviewerCheckpointActions})
	if err != nil {
		return executionPhaseFailure(err)
	}
	result.Findings = reviewerRun.findings
	result.ReviewerFailures = reviewerRun.failures
	result.reviewerFastDelivered = reviewerFastDelivery(prepared.fastRequested, reviewerRun.sessions)
	primaryToolEvidence := reviewerToolEvidenceByAgent(reviewerRun.primarySessions)
	reviewerCoverage := buildReviewerCoverageWithRelocations(selection.SelectedAgents, reviewerRun.results, reviewerRun.failures, prepared.changedFiles, relocationContentlessPaths(prepared.parsed.Patches, prepared.relocations.Manifest.Moves), primaryToolEvidence)
	result.ReviewerCoverage = reviewerCoverage
	result.RelocationAssessments = relocationAssessmentArtifacts(reviewerRun.results, primaryToolEvidence)
	coverageDigest, err := writeCoverageArtifact(prepared.artifacts, prepared.relocations, reviewerCoverage, result.RelocationAssessments, reviewerRun.failures)
	if err != nil {
		return nil, false, err
	}
	result.coverageArtifactDigest = coverageDigest
	result.Sessions = appendSessionsIfPresent(result.Sessions, reviewerRun.ledgerSessions...)

	rollupRuntimeConfig, err := resolveSynthesisRuntimeConfig(req)
	if err != nil {
		return nil, false, Failure(FailureTerminal, err)
	}
	rollupModel, rollupEffort := rollupRuntimeConfig.model, rollupRuntimeConfig.effort
	rollupPrompt, err := buildRollupPrompt(prepared.reviewPR, reviewerRun.findings, reviewerRun.failures, reviewerCoverage, req.MajorRequestChanges, threadFailureSummaries(threadFailures))
	if err != nil {
		return nil, false, Failure(FailureTerminal, err)
	}
	if err := opts.checkAndPersistPromptBudget(prepared.artifacts, orchestratorRollupStage, "rollup", rollupPrompt); err != nil {
		return nil, false, Failure(FailureTerminal, err)
	}
	rollupLog, err := prepared.artifacts.AgentLog(orchestratorRollupStage)
	if err != nil {
		return nil, false, err
	}
	reviewerDeps := reviewerRun.taskIDs
	rollupDeps := append([]string(nil), selectionTaskIDs...)
	rollupDeps = append(rollupDeps, reviewerDeps...)
	rollupFingerprintDeps := append([]string(nil), rollupDeps...)
	rollupFingerprintDeps = append(rollupFingerprintDeps, "coverage-artifact="+coverageDigest, "relocation-manifest="+prepared.relocations.Manifest.Digest, "symlink-metadata="+prepared.relocations.Symlinks.Digest, "symlink-contract="+symlinkInspectionContractVersion, "context-contract="+reviewerContextContractVersion)
	rollup, rollupSession, rollupLedgerSession, err := runStructuredTask(ctx, opts, llmTaskSpec{
		runID:             run.RunID,
		taskID:            orchestratorRollupStage,
		phase:             "rollup",
		dependencyTaskIDs: rollupDeps,
		inputFingerprint:  llmlifecycle.Fingerprint(opts.Adapter.Name(), orchestratorRollupStage, "rollup", rollupModel, rollupEffort, rollupPrompt, rollupFingerprintDeps),
		artifacts:         prepared.artifacts,
		role:              ledger.SessionRoleOrchestrator,
		model:             rollupModel,
		effort:            rollupEffort,
		logPath:           rollupLog,
		prompt:            rollupPrompt,
		resumeSessionID:   namedSession.resumeID(),
	}, func(data []byte) (review.Rollup, error) {
		return llm.DecodeRollup(data, llm.RollupOptions{
			FindingSeverities: findingSeverities(reviewerRun.findings),
		})
	})
	if checkpointErr := namedSession.checkpointSessionID(ctx, rollupSession, opts.now()); checkpointErr != nil {
		return nil, false, checkpointErr
	}
	if err != nil {
		if !errors.Is(err, ErrStructuredOutputInvalidAfterRetry) {
			return executionPhaseFailure(err)
		}
		opts.emitWarning("rollup output stayed invalid after retry; posting every finding without deduplication")
		rollup = fallbackRollup(reviewerRun.findings)
	}
	result.Rollup = rollup
	result.Sessions = appendSessionIfPresent(result.Sessions, rollupLedgerSession)
	result.NamedSessionCandidate = namedSession.buildCandidate(rollupSession, opts.now())
	if namedSession.enabled && result.NamedSessionCandidate == nil {
		opts.emitWarning(fmt.Sprintf("session %q was not updated because no orchestrator session was produced", namedSession.active.Name))
	}

	plan, err := opts.buildPlan(req, prepared.reviewPR, mode.planPostMode, result.EffectiveCaps, prepared.parsed.PlanDiff, reviewerRun.findings, rollup, selection.ThreadActions, false, result.AgentDefsChanged, planRunInputs{
		threadResponses:  threadResponses,
		threadFailures:   threadFailures,
		repoSources:      repoSources,
		hasRun:           true,
		selection:        selectionSession,
		selectionRan:     selectionRan,
		reviewers:        reviewerRun.sessions,
		rollup:           rollupSession,
		selectedAgents:   selection.SelectedAgents,
		findingSessions:  reviewerRun.findingSessions,
		reviewerFailures: reviewerRun.failures,
		reviewerCoverage: reviewerCoverage,
		threadContext:    prepared.threadContext,
		startedAt:        now,
	})
	if err != nil {
		return nil, false, err
	}
	plan.Actions = preserveCheckpointActions(plan.Actions, checkpointActions)
	result.Plan = plan
	return reviewerRun.findingSessions, false, nil
}

// fallbackRollup keeps reviewer findings postable when the rollup model cannot
// return valid output. Only deduplication is lost: the event never depended on
// the model's choice beyond softening a major-only request_changes.
func fallbackRollup(findings []review.Finding) review.Rollup {
	ordered := make([]review.FindingID, 0, len(findings))
	for _, severity := range review.SeverityOrder() {
		for _, finding := range findings {
			if finding.Severity == severity {
				ordered = append(ordered, finding.ID)
			}
		}
	}
	return review.Rollup{Fallback: true, OrderedFindings: ordered}
}

func executionPhaseFailure(err error) (map[review.FindingID]string, bool, error) {
	return nil, errors.Is(err, errLLMTaskFailedBlocking), err
}

func persistExecutionResult(ctx context.Context, opts Options, req Request, run ledger.Run, prepared preparedSelectionContext, findingSessions map[review.FindingID]string, result *Result) error {
	ledgerFindings := make([]ledger.Finding, 0, len(result.Plan.AnchoredFindings))
	for _, finding := range result.Plan.AnchoredFindings {
		rowID, err := sessionRowIDForFinding(finding, findingSessions)
		if err != nil {
			return err
		}
		ledgerFindings = append(ledgerFindings, ledgerFinding(run.RunID, rowID, finding))
	}
	plannedActions := make([]ledger.PlannedAction, 0, len(result.Plan.Actions))
	for _, action := range result.Plan.Actions {
		plannedActions = append(plannedActions, ledger.PlannedAction{Action: action.Action, RunID: run.RunID})
	}
	_, _, hasPersistedPlanning, err := persistedPlanning(ctx, opts.Store, run.RunID)
	if err != nil {
		return err
	}
	if hasPersistedPlanning {
		if err := opts.Store.MergePlanningResult(ctx, ledgerFindings, plannedActions); err != nil {
			return err
		}
		plannedActions, err = opts.Store.ListPlannedActions(ctx, run.RunID)
		if err != nil {
			return err
		}
	} else if err := opts.Store.InsertPlanningResult(ctx, ledgerFindings, plannedActions); err != nil {
		return err
	}
	result.PlannedActions = plannedActions
	digest, err := writeCoverageArtifact(prepared.artifacts, prepared.relocations, result.ReviewerCoverage, result.RelocationAssessments, result.ReviewerFailures)
	if err != nil {
		return err
	}
	result.coverageArtifactDigest = digest
	return writeArtifacts(prepared.artifacts, prepared.parsed.Patches, result.Catalog, result.Selection, result.Findings, result.Plan.RollupMarkdown, reviewerRuntimeArtifact(req, prepared.catalog, result.Selection, result.reviewerFastDelivered, prepared.fastRequested, prepared.fastIgnored), opts.Catalog)
}

func findIncompleteDryRun(ctx context.Context, store Store, req Request, pr gitprovider.PR) (ledger.Run, bool, error) {
	prKey, err := statepaths.PRKey(req.PRRef.Host, req.PRRef.Owner, req.PRRef.Repo, req.PRRef.Number)
	if err != nil {
		return ledger.Run{}, false, err
	}
	postingIdentity := runlifecycle.PostingKey(req.PostingIdentity)
	runs, err := store.ListRunsForHeadScope(ctx, ledger.ListRunsForHeadScopeParams{
		PRKey:           prKey,
		SHA:             pr.Head.SHA,
		Profile:         req.ProfileName,
		PostingIdentity: postingIdentity,
	})
	if err != nil {
		return ledger.Run{}, false, err
	}
	// Legacy read only: older review runs could store DisplayName as their key.
	if legacy := strings.TrimSpace(req.PostingIdentity.DisplayName); legacy != "" && legacy != postingIdentity {
		legacyRuns, err := store.ListRunsForHeadScope(ctx, ledger.ListRunsForHeadScopeParams{
			PRKey:           prKey,
			SHA:             pr.Head.SHA,
			Profile:         req.ProfileName,
			PostingIdentity: legacy,
		})
		if err != nil {
			return ledger.Run{}, false, err
		}
		runs = append(runs, legacyRuns...)
	}
	// A run resumes only into a run with the same discussion setting, so a
	// discussion-free replay never reuses tasks or sessions that saw discussion.
	markerMatches := func(artifactPath, kind, runID string) bool {
		marker, err := runartifact.ReadMarker(artifactPath, kind)
		return err == nil && marker.RunID == runID && marker.WithoutDiscussion == req.WithoutDiscussion
	}
	best, found := runlifecycle.NewestCompatibleIncompleteRun(runs, pr.Base.SHA, ledger.PostModeDryRun, runartifact.KindReview, markerMatches)
	return best, found, nil
}

func persistedPlanning(ctx context.Context, store Store, runID string) ([]ledger.Finding, []ledger.PlannedAction, bool, error) {
	findings, err := store.ListFindings(ctx, runID)
	if err != nil {
		return nil, nil, false, err
	}
	actions, err := store.ListPlannedActions(ctx, runID)
	if err != nil {
		return nil, nil, false, err
	}
	if len(findings) == 0 && len(actions) == 0 {
		return nil, nil, false, nil
	}
	if len(actions) == 0 {
		return nil, nil, false, Failure(FailureTerminal, fmt.Errorf("pipeline: persisted planning for run %s has findings but no planned actions", runID))
	}
	return findings, actions, true, nil
}

func (c preparedSelectionContext) reviewResult() Result {
	return Result{
		PR:               c.pr,
		PRKey:            c.prKey,
		Artifacts:        c.artifacts,
		Quota:            c.quota,
		QuotaSupported:   c.quotaSupported,
		QuotaLow:         c.quotaLow,
		Catalog:          c.catalog,
		EffectiveCaps:    c.effectiveCaps,
		AgentDefsChanged: c.agentDefsChanged,
		CurrentBaseSHA:   c.currentBaseSHA,
		CurrentHeadSHA:   c.currentHeadSHA,
		ReviewBaseSHA:    c.reviewBaseSHA,
		ReviewHeadSHA:    c.reviewHeadSHA,
	}
}

func (c preparedSelectionContext) selectionResult() SelectionResult {
	return SelectionResult{
		PR:               c.pr,
		PRKey:            c.prKey,
		Artifacts:        c.artifacts,
		Quota:            c.quota,
		QuotaSupported:   c.quotaSupported,
		QuotaLow:         c.quotaLow,
		Catalog:          c.catalog,
		ParsedDiff:       c.parsed,
		ChangedFiles:     append([]string(nil), c.changedFiles...),
		Threads:          append([]gitprovider.InlineThread(nil), c.threads...),
		EffectiveCaps:    c.effectiveCaps,
		AgentDefsChanged: c.agentDefsChanged,
		CurrentBaseSHA:   c.currentBaseSHA,
		CurrentHeadSHA:   c.currentHeadSHA,
		ReviewBaseSHA:    c.reviewBaseSHA,
		ReviewHeadSHA:    c.reviewHeadSHA,
	}
}

func selectionSessionFromDraft(draft sessionDraft) SelectionSession {
	return SelectionSession{
		ProviderReportedSessionID: draft.ProviderReportedSessionID,
		ProviderSessionID:         draft.ProviderSessionID,
		Adapter:                   draft.Adapter,
		Model:                     draft.Model,
		Effort:                    draft.Effort,
		StartedAt:                 draft.StartedAt,
		CompletedAt:               draft.CompletedAt,
		Response:                  draft.Response,
	}
}

func prepareSelectionContext(ctx context.Context, opts Options, req selectionSetupRequest) (preparedSelectionContext, error) {
	reviewCtx := req.ResolvedPR
	if reviewCtx == nil {
		resolved, err := resolveReviewPRContext(ctx, opts.Provider, req.PRRef, req.ReviewBaseSHA, req.ReviewHeadSHA)
		if err != nil {
			return preparedSelectionContext{}, err
		}
		reviewCtx = &resolved
	}
	pr := reviewCtx.pr
	reviewPR := reviewCtx.reviewPR
	prKey, err := statepaths.PRKey(req.PRRef.Host, req.PRRef.Owner, req.PRRef.Repo, req.PRRef.Number)
	if err != nil {
		return preparedSelectionContext{}, err
	}
	if req.ResolveArtifacts == nil {
		return preparedSelectionContext{}, fmt.Errorf("pipeline: artifact resolver is required")
	}
	artifacts, err := req.ResolveArtifacts(reviewPR)
	if err != nil {
		return preparedSelectionContext{}, err
	}
	if err := os.MkdirAll(artifacts.AgentLogsDir, 0o700); err != nil {
		return preparedSelectionContext{}, fmt.Errorf("pipeline: create agent log dir: %w", err)
	}
	if err := os.MkdirAll(artifacts.ThreadAnalysisLogsDir(), 0o700); err != nil {
		return preparedSelectionContext{}, fmt.Errorf("pipeline: create thread analysis log dir: %w", err)
	}
	if err := os.MkdirAll(artifacts.LLMTasksDir, 0o700); err != nil {
		return preparedSelectionContext{}, fmt.Errorf("pipeline: create LLM task dir: %w", err)
	}
	if err := os.MkdirAll(artifacts.DossierDir, 0o700); err != nil {
		return preparedSelectionContext{}, fmt.Errorf("pipeline: create dossier dir: %w", err)
	}

	quota, quotaSupported, err := opts.Adapter.Quota(ctx)
	if err != nil {
		return preparedSelectionContext{}, err
	}
	diff, err := getReviewDiff(ctx, opts.Provider, req.PRRef, reviewPR.Base.SHA, reviewPR.Head.SHA, reviewCtx.pinnedReview)
	if err != nil {
		return preparedSelectionContext{}, err
	}
	parsed, err := parseUnifiedDiff(diff.Raw)
	if err != nil {
		return preparedSelectionContext{}, err
	}
	var threads []gitprovider.InlineThread
	var threadContext []threadcontext.Thread
	var reviews []gitprovider.Review
	var issueComments []gitprovider.IssueComment
	// Discussion is cut off here, at its only source, so no later consumer
	// (dossier, selection, thread analysis, reviewers, planner) can see it.
	if !reviewCtx.pinnedReview && !req.WithoutDiscussion {
		threads, err = opts.Provider.ListInlineThreads(ctx, req.PRRef)
		if err != nil {
			return preparedSelectionContext{}, err
		}
		if strings.TrimSpace(req.PostingIdentity.ID) != "" || strings.TrimSpace(req.PostingIdentity.Login) != "" {
			threadContext, err = threadcontext.Normalize(threads, threadcontext.Options{PostingIdentity: req.PostingIdentity})
			if err != nil {
				return preparedSelectionContext{}, err
			}
		}
		reviews, err = opts.Provider.ListReviews(ctx, req.PRRef)
		if err != nil {
			return preparedSelectionContext{}, err
		}
		issueComments, err = opts.Provider.ListIssueComments(ctx, req.PRRef)
		if err != nil {
			return preparedSelectionContext{}, err
		}
	}
	invocationRoot := ""
	if req.InvocationRoot != nil {
		invocationRoot = *req.InvocationRoot
	} else {
		invocationRoot, err = resolveInvocationRootForSafety(ctx, opts)
		if err != nil {
			return preparedSelectionContext{}, err
		}
	}
	catalog, err := agents.Load(ctx, agents.LoadOptions{
		ProfileDirs:               append([]string(nil), req.Profile.AgentSources...),
		Repo:                      &agents.RepoSource{Reader: opts.Provider, Ref: req.PRRef, PR: pr},
		FlagDirs:                  append([]string(nil), req.AgentDirs...),
		RequireSafeProfileSources: true,
		SafeProfileSourceRoot:     invocationRoot,
		AllowSoftRepoFailures:     true,
	})
	if err != nil {
		return preparedSelectionContext{}, err
	}
	opts.emitReviewerCatalog(catalog, patchPaths(parsed.Patches))
	out := preparedSelectionContext{
		pr:               pr,
		reviewPR:         reviewPR,
		prKey:            prKey,
		artifacts:        artifacts,
		rawDiff:          diff.Raw,
		reconstructed:    diff.Reconstructed,
		quota:            quota,
		quotaSupported:   quotaSupported,
		quotaLow:         quotaSupported && (quota.BlockRemainingPct >= 0 && quota.BlockRemainingPct < 5 || quota.WeeklyRemainingPct >= 0 && quota.WeeklyRemainingPct < 5),
		parsed:           parsed,
		changedFiles:     patchPaths(parsed.Patches),
		threads:          threads,
		threadContext:    threadContext,
		reviews:          reviews,
		issueComments:    issueComments,
		catalog:          catalog,
		effectiveCaps:    effectiveCaps(opts.Provider.Capabilities(), req.NoResolveThreads),
		agentDefsChanged: agentDefinitionsChanged(parsed.Patches),
		currentBaseSHA:   reviewCtx.currentBaseSHA,
		currentHeadSHA:   reviewCtx.currentHeadSHA,
		reviewBaseSHA:    reviewPR.Base.SHA,
		reviewHeadSHA:    reviewPR.Head.SHA,
	}
	if err := dossier.WriteRaw(artifacts, dossier.Inputs{
		CurrentPR:             pr,
		ReviewPR:              reviewPR,
		PinnedReview:          reviewCtx.pinnedReview,
		WithoutDiscussion:     req.WithoutDiscussion,
		ChangedFiles:          dossierChangedFiles(parsed.Patches),
		Threads:               threads,
		ThreadContext:         threadContext,
		Reviews:               reviews,
		IssueComments:         issueComments,
		Catalog:               catalog,
		CurrentBaseSHA:        reviewCtx.currentBaseSHA,
		CurrentHeadSHA:        reviewCtx.currentHeadSHA,
		DiscussionOmittedNote: discussionOmittedNote(req.WithoutDiscussion),
	}); err != nil {
		return preparedSelectionContext{}, err
	}
	return out, nil
}

func discussionOmittedNote(withoutDiscussion bool) string {
	if withoutDiscussion {
		return "No PR discussion is provided for this review."
	}
	return "Current PR discussion omitted because this review is pinned to explicit base/head SHAs."
}

func resolveReviewPRContext(ctx context.Context, provider ReadProvider, ref gitprovider.PRRef, reviewBaseSHA, reviewHeadSHA string) (reviewPRContext, error) {
	pr, err := provider.GetPR(ctx, ref)
	if err != nil {
		return reviewPRContext{}, err
	}
	currentBaseSHA := pr.Base.SHA
	currentHeadSHA := pr.Head.SHA
	reviewBaseSHA = strings.TrimSpace(reviewBaseSHA)
	reviewHeadSHA = strings.TrimSpace(reviewHeadSHA)
	pinnedReview := reviewBaseSHA != "" || reviewHeadSHA != ""
	reviewPR := pr
	if pinnedReview {
		if err := validatePinnedReviewPR(ref, pr); err != nil {
			return reviewPRContext{}, err
		}
		reviewPR.Base.SHA = reviewBaseSHA
		reviewPR.Head.SHA = reviewHeadSHA
	}
	return reviewPRContext{
		pr:             pr,
		reviewPR:       reviewPR,
		pinnedReview:   pinnedReview,
		currentBaseSHA: currentBaseSHA,
		currentHeadSHA: currentHeadSHA,
	}, nil
}

func runSelectionPhase(ctx context.Context, opts Options, req selectionPhaseRequest) (llm.Selection, sessionDraft, ledger.Session, error) {
	runtimeConfig, err := resolveSelectionRuntimeConfig(req.Profile, req.SelectionModelOverride, req.SelectionEffortOverride)
	if err != nil {
		return llm.Selection{}, sessionDraft{}, ledger.Session{}, Failure(FailureTerminal, err)
	}
	model, effort := runtimeConfig.model, runtimeConfig.effort

	// Deleted files stay visible in the manifest. reviewerAssignmentPaths
	// assigns them only when nothing else in the change is reviewable.
	reviewerFiles := reviewerAssignmentPaths(req.ParsedDiff.Patches, req.RelocationMoves)
	promptInput, promptDeps, err := selectionPromptInputFromArtifacts(req.Artifacts, req.Threads, reviewerFiles)
	knownThreadIDs := knownThreads(req.Threads)
	if len(req.ThreadContext) > 0 {
		promptInput, promptDeps, err = selectionPromptInputFromThreadContext(req.Artifacts, req.ThreadContext, reviewerFiles)
		knownThreadIDs = knownThreadContext(req.ThreadContext)
	}
	if err != nil {
		return llm.Selection{}, sessionDraft{}, ledger.Session{}, err
	}
	verifiedMoves := relocationMovePaths(req.RelocationMoves)
	for i := range promptInput.ManifestRows {
		promptInput.ManifestRows[i].VerifiedRelocation = verifiedMoves[promptInput.ManifestRows[i].Path]
	}
	promptInput.FileManifest = makePromptFileManifest(promptInput.ManifestRows, reviewerFiles)
	// Citing a removed or pre-rename path must not fail the whole selection.
	selectableFiles := append(append([]string(nil), reviewerFiles...), mentionableExtraPaths(req.ParsedDiff.Patches)...)
	promptInput.ChangedFiles = append([]string(nil), reviewerFiles...)
	dependencyTaskIDs := []string{dossier.SummaryTaskID}
	fingerprintDeps := append(append([]string(nil), dependencyTaskIDs...), promptDeps...)
	selectionPrompt, err := buildSelectionPrompt(req.Catalog, promptInput, req.MaxAgents, req.SelectionPromptInstructions)
	if err != nil {
		return llm.Selection{}, sessionDraft{}, ledger.Session{}, Failure(FailureTerminal, err)
	}
	if err := opts.checkAndPersistPromptBudget(req.Artifacts, orchestratorSelectionStage, "selection", selectionPrompt); err != nil {
		return llm.Selection{}, sessionDraft{}, ledger.Session{}, Failure(FailureTerminal, err)
	}
	selectionLog, err := req.Artifacts.AgentLog(orchestratorSelectionStage)
	if err != nil {
		return llm.Selection{}, sessionDraft{}, ledger.Session{}, err
	}
	decode := func(data []byte) (llm.Selection, error) {
		return llm.DecodeSelection(data, llm.SelectionOptions{
			KnownAgents:  knownAgents(req.Catalog),
			ChangedFiles: stringSet(selectableFiles),
			KnownThreads: knownThreadIDs,
		})
	}
	selectionFingerprintDeps := append([]string(nil), fingerprintDeps...)
	selectionFingerprintDeps = append(selectionFingerprintDeps, "relocation-manifest="+req.RelocationManifestDigest, "context-contract="+reviewerContextContractVersion)
	selectionFingerprint := llmlifecycle.Fingerprint(opts.Adapter.Name(), orchestratorSelectionStage, "selection", model, effort, selectionPrompt, selectionFingerprintDeps)
	hasRun := strings.TrimSpace(req.RunID) != ""
	if !hasRun {
		if err := llmlifecycle.ResetIfInputFingerprintChanged(lifecyclePaths(req.Artifacts), orchestratorSelectionStage, selectionFingerprint); err != nil {
			return llm.Selection{}, sessionDraft{}, ledger.Session{}, err
		}
	}
	selection, selectionSession, ledgerSession, err := runStructuredTask(ctx, opts, llmTaskSpec{
		runID:             req.RunID,
		taskID:            orchestratorSelectionStage,
		phase:             "selection",
		allowNoRunCache:   !hasRun,
		dependencyTaskIDs: dependencyTaskIDs,
		inputFingerprint:  selectionFingerprint,
		artifacts:         req.Artifacts,
		role:              ledger.SessionRoleOrchestrator,
		model:             model,
		effort:            effort,
		logPath:           selectionLog,
		prompt:            selectionPrompt,
		baseRequest:       llm.Request{DurableSession: req.DurableSession},
		resumeSessionID:   req.ResumeSessionID,
	}, decode)
	if !hasRun {
		ledgerSession = ledger.Session{}
	}
	if err != nil {
		return llm.Selection{}, selectionSession, ledgerSession, err
	}
	changed := reviewerFiles
	selection = filterSelectedReviewerAssignments(selection, changed)
	selection = ensureRequiredOnMatchAgents(selection, req.Catalog, changed)
	selection, err = opts.capSelectionAgents(selection, req.Catalog, changed, req.MaxAgents)
	if err != nil {
		return llm.Selection{}, selectionSession, ledgerSession, Failure(FailureTerminal, err)
	}
	selection = ensureSelectedGlobCoverage(selection, req.Catalog, changed)
	opts.emitReviewerSelection(req.Catalog, selection)
	return selection, selectionSession, ledgerSession, nil
}

func analyzeReviewThreads(ctx context.Context, opts Options, req Request, run ledger.Run, artifacts ArtifactPaths, threads []threadcontext.Thread, resumeSessionID string, onSessionID func(string) error) ([]review.ThreadResponseAction, []threadanalysis.Failure, error) {
	eligible := threadcontext.PendingCRAuthoredFindingThreads(threads)
	if len(eligible) == 0 {
		return nil, nil, nil
	}
	runtimeConfig, err := resolveThreadAnalysisRuntimeConfig(req.Profile)
	if err != nil {
		return nil, nil, err
	}
	results, failures, err := threadanalysis.AnalyzeThreads(ctx, threadanalysis.Options{
		Store:           opts.Store,
		RunID:           run.RunID,
		Adapter:         opts.Adapter,
		Model:           runtimeConfig.model,
		Effort:          runtimeConfig.effort,
		LifecyclePaths:  lifecyclePaths(artifacts),
		Progress:        opts.TaskProgress,
		Now:             opts.now,
		NewStepID:       opts.newSessionRowID,
		ResumeSessionID: resumeSessionID,
		OnSessionID:     onSessionID,
		IsolateFailures: true,
	}, eligible, func(thread threadcontext.Thread) (string, error) {
		return artifacts.ThreadAnalysisLog(string(thread.ID))
	})
	if err != nil {
		return nil, nil, pipelineTaskError(err)
	}
	for _, failure := range failures {
		opts.emitWarning(fmt.Sprintf("thread %s was not analyzed: %s; isolated failures are cached on resume, use --rerun to retry", failure.ThreadID, failure.Error))
	}
	return threadanalysis.ResponseActions(results), failures, nil
}

func checkpointThreadResponses(ctx context.Context, opts Options, req Request, mode executionMode, run ledger.Run, caps reviewplan.ProviderCaps, responses []review.ThreadResponseAction) ([]ledger.PlannedAction, error) {
	existing, err := opts.Store.ListPlannedActions(ctx, run.RunID)
	if err != nil {
		return nil, err
	}
	actions := checkpointActionsOnly(existing)
	if len(actions) == 0 {
		if len(responses) == 0 {
			return nil, nil
		}
		plan, err := reviewplan.BuildThreadResponses(reviewplan.ThreadResponseRequest{
			PostMode:     mode.planPostMode,
			ProviderCaps: caps,
			Responses:    responses,
			Now:          opts.now,
			NewActionID:  opts.newActionID,
		})
		if err != nil {
			return nil, err
		}
		actions = make([]ledger.PlannedAction, 0, len(plan.Actions))
		for _, action := range plan.Actions {
			actions = append(actions, ledger.PlannedAction{Action: action.Action, RunID: run.RunID})
		}
		if err := opts.Store.InsertPlannedActions(ctx, actions); err != nil {
			return nil, err
		}
	}
	if mode.live && opts.ThreadCheckpoint != nil {
		if err := opts.ThreadCheckpoint(ctx, run, req); err != nil {
			if errors.Is(err, gitprovider.ErrStaleSHA) {
				return nil, err
			}
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			opts.emitWarning(fmt.Sprintf("thread response checkpoint posting failed; final posting will retry: %v", err))
		}
	}
	stored, err := opts.Store.ListPlannedActions(ctx, run.RunID)
	if err != nil {
		return nil, err
	}
	return checkpointActionsOnly(stored), nil
}

func recoverCheckpointThreadResponses(current []review.ThreadResponseAction, threads []threadcontext.Thread, actions []ledger.PlannedAction) ([]review.ThreadResponseAction, []ledger.PlannedAction) {
	seen := make(map[string]bool, len(current))
	for _, response := range current {
		seen[response.ThreadID] = true
	}
	replies := make(map[string]ledger.PlannedAction)
	resolves := make(map[string]bool)
	for _, action := range actions {
		switch action.Kind {
		case ledger.PlannedActionThreadReply:
			if action.ThreadReply != nil && action.ThreadReply.Summary {
				replies[action.ThreadID] = action
			}
		case ledger.PlannedActionResolveThread:
			resolves[action.ThreadID] = true
		case ledger.PlannedActionInlineComment, ledger.PlannedActionRollupComment, ledger.PlannedActionSubmitReview:
		}
	}
	out := append([]review.ThreadResponseAction(nil), current...)
	recoveredActions := append([]ledger.PlannedAction(nil), actions...)
	for _, thread := range threads {
		threadID := string(thread.ID)
		if seen[threadID] {
			continue
		}
		summary, ok := thread.EffectiveSettledSummary()
		if !ok || !summary.LastCommentAuthoredByPostingIdentity || !summary.LastCommentHasThreadSummaryMarker {
			continue
		}
		body := summary.Body
		resolve := resolves[threadID]
		if reply, exists := replies[threadID]; exists {
			body = reply.ThreadReply.Body
		} else {
			synthetic := ledger.PlannedAction{}
			synthetic.Kind = ledger.PlannedActionThreadReply
			synthetic.ThreadID = threadID
			synthetic.Status = ledger.PlannedActionPosted
			recoveredActions = append(recoveredActions, synthetic)
		}
		out = append(out, review.ThreadResponseAction{
			Kind: review.ThreadResponseSummaryReply, ThreadID: threadID,
			Body: body, Resolve: resolve,
		})
	}
	return out, recoveredActions
}

func hasReviewerTaskMetadata(artifacts ArtifactPaths, selected []llm.SelectedAgent) (bool, error) {
	for _, reviewer := range selected {
		if _, ok, err := llmlifecycle.ReadMetadata(lifecyclePaths(artifacts), reviewerTaskID(reviewer.AgentID)); err != nil {
			return false, err
		} else if ok {
			return true, nil
		}
	}
	return false, nil
}

func checkpointActionsOnly(actions []ledger.PlannedAction) []ledger.PlannedAction {
	out := make([]ledger.PlannedAction, 0, len(actions))
	for _, action := range actions {
		if action.Kind == ledger.PlannedActionThreadReply || action.Kind == ledger.PlannedActionResolveThread {
			out = append(out, action)
		}
	}
	return out
}

func preserveCheckpointActions(actions []reviewplan.Action, checkpoint []ledger.PlannedAction) []reviewplan.Action {
	if len(checkpoint) == 0 {
		return actions
	}
	byKindThread := map[string][]ledger.PlannedAction{}
	for _, action := range checkpoint {
		key := action.Kind.String() + "\x00" + action.ThreadID
		byKindThread[key] = append(byKindThread[key], action)
	}
	for i := range actions {
		if actions[i].Kind != reviewplan.ActionKindThreadReply && actions[i].Kind != reviewplan.ActionKindResolveThread {
			continue
		}
		key := actions[i].Kind.String() + "\x00" + actions[i].ThreadID
		matches := byKindThread[key]
		if len(matches) == 0 {
			continue
		}
		actions[i].Action = matches[0].Action
		byKindThread[key] = matches[1:]
	}
	return actions
}

func (opts Options) capSelectionAgents(selection llm.Selection, catalog agents.Catalog, changedFiles []string, maxAgents int) (llm.Selection, error) {
	var required, shared []llm.SelectedAgent
	for _, selected := range selection.SelectedAgents {
		if catalogAgentIsRequired(catalog, selected.AgentID, changedFiles) {
			required = append(required, selected)
		} else {
			shared = append(shared, selected)
		}
	}
	if maxAgents > 0 {
		if len(required) > maxAgents {
			return llm.Selection{}, fmt.Errorf("pipeline: --max-agents %d is smaller than the %d required reviewers for this change", maxAgents, len(required))
		}
		if len(selection.SelectedAgents) <= maxAgents {
			return selection, nil
		}
		opts.emitWarning(fmt.Sprintf("orchestrator selected %d agents; using first %d due to max-agents", len(selection.SelectedAgents), maxAgents))
		selected := append(required, shared...)
		selection.SelectedAgents = append([]llm.SelectedAgent(nil), selected[:maxAgents]...)
		return selection, nil
	}
	if len(shared) <= defaultMaxAgents {
		return selection, nil
	}
	opts.emitWarning(fmt.Sprintf("orchestrator selected %d shared agents; using first %d due to default shared-agent limit", len(shared), defaultMaxAgents))
	selection.SelectedAgents = append(append([]llm.SelectedAgent(nil), required...), shared[:defaultMaxAgents]...)
	return selection, nil
}

func catalogAgentIsRequired(catalog agents.Catalog, agentID string, changedFiles []string) bool {
	for _, candidate := range catalog.Agents {
		if candidate.ID == agentID {
			return candidate.Provenance.Kind == agents.SourceRepo || len(requiredOnMatchFiles(candidate, changedFiles)) > 0
		}
	}
	return false
}

func ensureRequiredOnMatchAgents(selection llm.Selection, catalog agents.Catalog, changedFiles []string) llm.Selection {
	for _, candidate := range catalog.Agents {
		matched := requiredOnMatchFiles(candidate, changedFiles)
		if len(matched) == 0 {
			continue
		}
		found := false
		for i := range selection.SelectedAgents {
			if selection.SelectedAgents[i].AgentID != candidate.ID {
				continue
			}
			selection.SelectedAgents[i].Files = append([]string(nil), matched...)
			selection.SelectedAgents[i].AllowedFiles = append([]string(nil), matched...)
			found = true
			break
		}
		if !found {
			selection.SelectedAgents = append(selection.SelectedAgents, llm.SelectedAgent{
				AgentID:      candidate.ID,
				Rationale:    "required_on_match matched changed files",
				Files:        append([]string(nil), matched...),
				AllowedFiles: append([]string(nil), matched...),
			})
		}
	}
	return selection
}

// ensureSelectedGlobCoverage assigns every changed file that no selected
// agent's scope covers to the first selected agent whose file globs match
// it. The orchestrator proposes assignments, but a resumed selection session
// can anchor on assignments from an earlier pass and ignore updated agent
// definitions (#526); without this backstop such files land in the
// unassigned coverage bucket, and hasIncompleteReviewerCoverage then blocks
// approval on every subsequent pass. Exactly one owner is chosen because a
// file in an agent's scope obligates that agent to inspect-or-skip it —
// fanning out to every glob match would multiply that obligation and let
// any one economizing reviewer downgrade coverage to incomplete_skipped.
// Agents whose scope is already all changed files (no explicit
// Files/AllowedFiles) need no widening, and AllowedFiles is only extended
// when it is what defines the agent's scope.
func ensureSelectedGlobCoverage(selection llm.Selection, catalog agents.Catalog, changedFiles []string) llm.Selection {
	selection = reconcileSelectedGlobScopes(selection, catalog, changedFiles)
	if len(selection.SelectedAgents) == 0 {
		return selection
	}
	agentByID := make(map[string]agents.Agent, len(catalog.Agents))
	for _, candidate := range catalog.Agents {
		agentByID[candidate.ID] = candidate
	}
	covered := map[string]bool{}
	for _, selected := range selection.SelectedAgents {
		for _, file := range reviewerAssignmentScope(selected, changedFiles) {
			covered[file] = true
		}
	}
	for _, file := range changedFiles {
		if covered[file] {
			continue
		}
		// Generated lockfiles are not a coverage obligation (see
		// buildReviewerCoverage): don't force-assign one to an agent, or its
		// prompt scope would list a file the accounting layer then exempts.
		if isGeneratedLockfile(file) {
			continue
		}
		for i := range selection.SelectedAgents {
			selected := &selection.SelectedAgents[i]
			candidate, ok := agentByID[selected.AgentID]
			if !ok || !globsMatchFile(candidate.FileGlobs, file) {
				continue
			}
			if len(selected.AllowedFiles) > 0 {
				selected.AllowedFiles = append(selected.AllowedFiles, file)
			}
			if len(selected.Files) > 0 {
				selected.Files = append(selected.Files, file)
			}
			break
		}
	}
	return selection
}

// reconcileSelectedGlobScopes enforces exclusions on assignments proposed by
// the selector or restored from a saved cohort. Agents without exclusions keep
// the existing broad-assignment behavior. A broad assignment with exclusions
// is materialized so excluded files cannot re-enter through implicit scope.
func reconcileSelectedGlobScopes(selection llm.Selection, catalog agents.Catalog, changedFiles []string) llm.Selection {
	changed := stringSet(changedFiles)
	reconciled := selection
	reconciled.SelectedAgents = nil
	for _, selected := range selection.SelectedAgents {
		agent, ok := catalog.Find(selected.AgentID)
		if !ok || !hasExclusionGlob(agent.FileGlobs) {
			reconciled.SelectedAgents = append(reconciled.SelectedAgents, selected)
			continue
		}

		if len(selected.Files) == 0 && len(selected.AllowedFiles) == 0 {
			matched := matchingChangedFiles(agent.FileGlobs, changedFiles)
			if len(matched) == 0 {
				continue
			}
			selected.Files = append([]string(nil), matched...)
			selected.AllowedFiles = append([]string(nil), matched...)
		} else {
			selected.Files = matchingAssignedFiles(agent.FileGlobs, selected.Files, changed)
			selected.AllowedFiles = matchingAssignedFiles(agent.FileGlobs, selected.AllowedFiles, changed)
			if len(selected.Files) > 0 && len(selected.AllowedFiles) == 0 {
				selected.AllowedFiles = append([]string(nil), selected.Files...)
			}
			if len(selected.Files) == 0 && len(selected.AllowedFiles) == 0 {
				continue
			}
		}
		reconciled.SelectedAgents = append(reconciled.SelectedAgents, selected)
	}
	return reconciled
}

func hasExclusionGlob(patterns []string) bool {
	set, err := agents.CompileFileGlobs(patterns)
	return err == nil && set.HasExclusions()
}

func matchingChangedFiles(patterns, changedFiles []string) []string {
	var matched []string
	for _, file := range changedFiles {
		if globsMatchFile(patterns, file) && !slices.Contains(matched, file) {
			matched = append(matched, file)
		}
	}
	return matched
}

func matchingAssignedFiles(patterns, files []string, changed map[string]bool) []string {
	var matched []string
	for _, file := range files {
		if changed[file] && globsMatchFile(patterns, file) && !slices.Contains(matched, file) {
			matched = append(matched, file)
		}
	}
	return matched
}

func rebaseReviewerCohort(req Request, catalog agents.Catalog, cohort ledger.ReviewerCohort, changedFiles []string, maxAgents int, adapter string) (llm.Selection, map[string]string, error) {
	freshError := func(format string, args ...any) (llm.Selection, map[string]string, error) {
		return llm.Selection{}, nil, fmt.Errorf("pipeline: "+format+"; pass --fresh-session to select a new reviewer cohort", args...)
	}
	if cohort.Adapter != adapter {
		return freshError("saved reviewer cohort adapter %q is incompatible with %q", cohort.Adapter, adapter)
	}
	if maxAgents > 0 && len(cohort.Members) > maxAgents {
		return freshError("--max-agents %d is smaller than the saved reviewer cohort of %d", maxAgents, len(cohort.Members))
	}

	type candidate struct {
		member ledger.ReviewerCohortMember
		agent  agents.Agent
		globs  agents.FileGlobSet
		files  []string
	}
	candidates := make([]candidate, 0, len(cohort.Members))
	changed := stringSet(changedFiles)
	covered := map[string]bool{}
	for _, member := range cohort.Members {
		agent, ok := catalog.Find(member.AgentID)
		if !ok {
			return freshError("saved reviewer %q is missing from the current catalog", member.AgentID)
		}
		runtimeConfig, err := resolveReviewerRuntimeConfig(req, agent)
		if err != nil {
			return llm.Selection{}, nil, err
		}
		if runtimeConfig.model != member.Model || runtimeConfig.effort != member.Effort {
			return freshError("saved reviewer %q runtime is incompatible with the current runtime", member.AgentID)
		}
		fileGlobs, err := agents.CompileFileGlobs(agent.FileGlobs)
		if err != nil {
			return llm.Selection{}, nil, err
		}
		current := candidate{member: member, agent: agent, globs: fileGlobs}
		persistedFiles := member.Files
		if member.AssignmentMode == ledger.ReviewerAssignmentScoped {
			if len(member.AllowedFiles) > 0 {
				persistedFiles = member.AllowedFiles
			}
		}
		for _, file := range persistedFiles {
			if fileGlobs.HasExclusions() && !fileGlobs.Matches(file) {
				continue
			}
			if changed[file] && !slices.Contains(current.files, file) {
				current.files = append(current.files, file)
				covered[file] = true
			}
		}
		candidates = append(candidates, current)
	}
	for _, file := range changedFiles {
		if covered[file] {
			continue
		}
		// A file no saved member can take stays unassigned here;
		// reuseReviewerCohort decides whether a joining required reviewer
		// covers it or the cohort must be reselected.
		for i := range candidates {
			broadWithoutExclusions := candidates[i].member.AssignmentMode == ledger.ReviewerAssignmentBroad && !candidates[i].globs.HasExclusions()
			if !broadWithoutExclusions && !candidates[i].globs.Matches(file) {
				continue
			}
			candidates[i].files = append(candidates[i].files, file)
			covered[file] = true
			break
		}
	}

	selection := llm.Selection{Reasoning: "reused reviewer cohort"}
	resumes := map[string]string{}
	for _, candidate := range candidates {
		if len(candidate.files) == 0 {
			continue
		}
		selected := llm.SelectedAgent{AgentID: candidate.member.AgentID, Rationale: "reused reviewer cohort"}
		selected.Files = append([]string(nil), candidate.files...)
		if candidate.member.AssignmentMode == ledger.ReviewerAssignmentScoped || hasExclusionGlob(candidate.agent.FileGlobs) {
			selected.AllowedFiles = append([]string(nil), candidate.files...)
		}
		selection.SelectedAgents = append(selection.SelectedAgents, selected)
		if sessionID := strings.TrimSpace(candidate.member.ProviderSessionID); sessionID != "" {
			resumes[candidate.member.AgentID] = sessionID
		}
	}
	selection = ensureSelectedGlobCoverage(selection, catalog, changedFiles)
	selectedIDs := map[string]bool{}
	for _, selected := range selection.SelectedAgents {
		selectedIDs[selected.AgentID] = true
	}
	effectiveFast, _, err := resolveReviewerFastMode(req, selection, catalog)
	if err != nil {
		return llm.Selection{}, nil, err
	}
	for _, candidate := range candidates {
		if selectedIDs[candidate.member.AgentID] && candidate.member.Fast != effectiveFast {
			return freshError("saved reviewer %q fast-mode setting is incompatible with the current reviewer selection", candidate.member.AgentID)
		}
	}
	for agentID := range resumes {
		if !selectedIDs[agentID] {
			delete(resumes, agentID)
		}
	}
	return selection, resumes, nil
}

func loadReviewerCohort(ctx context.Context, opts Options, req Request, scope ledger.ReviewerCohortScope, catalog agents.Catalog, changedFiles []string, maxAgents int) (llm.Selection, map[string]string, bool, error) {
	if req.FreshSession {
		if err := opts.Store.DeleteReviewerCohort(ctx, scope); err != nil && !errors.Is(err, ledger.ErrNotFound) {
			return llm.Selection{}, nil, false, err
		}
		return llm.Selection{}, nil, false, nil
	}
	cohort, err := opts.Store.GetReviewerCohort(ctx, scope)
	if errors.Is(err, ledger.ErrNotFound) {
		return llm.Selection{}, nil, false, nil
	}
	if err != nil {
		return llm.Selection{}, nil, false, err
	}
	selection, resumes, grown, err := reuseReviewerCohort(req, catalog, cohort, changedFiles, maxAgents, opts.Adapter.Name(), opts.now())
	if err != nil {
		return llm.Selection{}, nil, false, Failure(FailureTerminal, err)
	}
	if grown != nil {
		if err := opts.Store.ReplaceReviewerCohort(ctx, *grown); err != nil {
			return llm.Selection{}, nil, false, err
		}
	}
	if !opts.Adapter.SupportsResume() {
		resumes = nil
	}
	return selection, resumes, true, nil
}

// reuseReviewerCohort rebases a saved cohort onto the current change and joins
// the required_on_match reviewers it lacks. It returns the selection to run,
// the provider session to resume per reviewer, and — when a reviewer joined —
// the grown cohort the caller must persist before any reviewer runs.
func reuseReviewerCohort(req Request, catalog agents.Catalog, cohort ledger.ReviewerCohort, changedFiles []string, maxAgents int, adapter string, now time.Time) (llm.Selection, map[string]string, *ledger.ReviewerCohort, error) {
	selection, resumes, err := rebaseReviewerCohort(req, catalog, cohort, changedFiles, maxAgents, adapter)
	if err != nil {
		return llm.Selection{}, nil, nil, err
	}
	selection, grown, err := joinRequiredReviewers(req, catalog, cohort, selection, changedFiles, maxAgents, now)
	if err != nil {
		return llm.Selection{}, nil, nil, err
	}
	if file, uncovered := reusedCohortCoverageGap(catalog, selection, changedFiles); uncovered {
		return llm.Selection{}, nil, nil, fmt.Errorf("pipeline: saved reviewer cohort leaves changed file %q uncovered; pass --fresh-session to select a new reviewer cohort", file)
	}
	return selection, cohortResumes(cohort, selection, resumes), grown, nil
}

// reusedCohortCoverageGap returns the first changed file that the final reused
// selection leaves without a reviewer although a current catalog agent could
// review it — one with no file globs, or whose globs match. Such a file needs a
// reselected cohort. A file no catalog agent can cover stays unassigned for the
// coverage gate to report, and generated lockfiles are no coverage obligation.
// The check runs on the final selection, after required reviewers join, so it
// judges the reviewers that will actually run.
func reusedCohortCoverageGap(catalog agents.Catalog, selection llm.Selection, changedFiles []string) (string, bool) {
	covered := map[string]bool{}
	for _, selected := range selection.SelectedAgents {
		for _, file := range reviewerAssignmentScope(selected, changedFiles) {
			covered[file] = true
		}
	}
	for _, file := range changedFiles {
		if covered[file] || isGeneratedLockfile(file) {
			continue
		}
		for _, candidate := range catalog.Agents {
			if len(candidate.FileGlobs) == 0 || globsMatchFile(candidate.FileGlobs, file) {
				return file, true
			}
		}
	}
	return "", false
}

// widenRequiredOnMatchAgents adds every changed file a required_on_match
// reviewer matches to its assignment, appending the reviewer when it is not
// selected. Unlike ensureRequiredOnMatchAgents, which replaces a selected
// required reviewer's scope with its matches, it keeps what the reviewer
// already holds: on reuse that scope came from the saved cohort, and a file a
// broad saved member was reviewing must not lose its owner.
func widenRequiredOnMatchAgents(selection llm.Selection, catalog agents.Catalog, changedFiles []string) llm.Selection {
	for _, candidate := range catalog.Agents {
		matched := requiredOnMatchFiles(candidate, changedFiles)
		if len(matched) == 0 {
			continue
		}
		index := slices.IndexFunc(selection.SelectedAgents, func(selected llm.SelectedAgent) bool {
			return selected.AgentID == candidate.ID
		})
		if index < 0 {
			selection.SelectedAgents = append(selection.SelectedAgents, llm.SelectedAgent{
				AgentID:      candidate.ID,
				Rationale:    "required_on_match matched changed files",
				Files:        append([]string(nil), matched...),
				AllowedFiles: append([]string(nil), matched...),
			})
			continue
		}
		selected := &selection.SelectedAgents[index]
		if len(selected.Files) == 0 && len(selected.AllowedFiles) == 0 {
			// Already scoped to every changed file.
			continue
		}
		for _, file := range matched {
			if !slices.Contains(selected.Files, file) {
				selected.Files = append(selected.Files, file)
			}
			if len(selected.AllowedFiles) > 0 && !slices.Contains(selected.AllowedFiles, file) {
				selected.AllowedFiles = append(selected.AllowedFiles, file)
			}
		}
	}
	return selection
}

// joinRequiredReviewers brings a reused cohort up to the required_on_match
// contract that a fresh selection enforces: every catalog reviewer marked
// required_on_match whose globs match a changed file runs, with all of its
// matches in its assignment. A cohort is saved at a PR's first review, so without this a
// reviewer that became required later — a later push touched files it must
// see, or the agent joined the catalog after that first review — would not
// run on the PR again until someone passed --fresh-session, and a required
// member already in the cohort could see a new matching file handed to
// another member instead.
//
// When the cohort gains a member, the grown cohort is returned for the caller
// to persist, so the newcomer's provider session is recorded and resumed on
// later passes like any original member's.
func joinRequiredReviewers(req Request, catalog agents.Catalog, cohort ledger.ReviewerCohort, selection llm.Selection, changedFiles []string, maxAgents int, now time.Time) (llm.Selection, *ledger.ReviewerCohort, error) {
	freshError := func(format string, args ...any) (llm.Selection, *ledger.ReviewerCohort, error) {
		return llm.Selection{}, nil, fmt.Errorf("pipeline: "+format+"; pass --fresh-session to select a new reviewer cohort", args...)
	}
	members := make(map[string]ledger.ReviewerCohortMember, len(cohort.Members))
	for _, member := range cohort.Members {
		members[member.AgentID] = member
	}
	selection = widenRequiredOnMatchAgents(selection, catalog, changedFiles)
	selection = ensureSelectedGlobCoverage(selection, catalog, changedFiles)
	var joined []llm.SelectedAgent
	for _, selected := range selection.SelectedAgents {
		if _, ok := members[selected.AgentID]; !ok {
			joined = append(joined, selected)
		}
	}
	if len(joined) == 0 {
		return selection, nil, nil
	}
	// The cap applies to the cohort that will be saved, which keeps members
	// this pass does not run because nothing in their scope changed.
	if maxAgents > 0 && len(cohort.Members)+len(joined) > maxAgents {
		return freshError("--max-agents %d is smaller than the saved reviewer cohort of %d plus the %d required reviewers it lacks", maxAgents, len(cohort.Members), len(joined))
	}
	effectiveFast, _, err := resolveReviewerFastMode(req, selection, catalog)
	if err != nil {
		return llm.Selection{}, nil, err
	}
	// Every saved member is compared, not only those running this pass: the
	// grown cohort is saved whole, and one fast-mode setting must hold for it.
	for _, member := range cohort.Members {
		if member.Fast != effectiveFast {
			return freshError("saved reviewer %q fast-mode setting is incompatible with the required reviewers joining the cohort", member.AgentID)
		}
	}
	grown := cohort
	grown.Members = append([]ledger.ReviewerCohortMember(nil), cohort.Members...)
	grown.UpdatedAt = now
	for _, selected := range joined {
		agent, ok := catalog.Find(selected.AgentID)
		if !ok {
			return llm.Selection{}, nil, fmt.Errorf("pipeline: required reviewer %q not found while growing reviewer cohort", selected.AgentID)
		}
		runtimeConfig, err := resolveReviewerRuntimeConfig(req, agent)
		if err != nil {
			return llm.Selection{}, nil, err
		}
		grown.Members = append(grown.Members, ledger.ReviewerCohortMember{
			AgentID:        selected.AgentID,
			AssignmentMode: ledger.ReviewerAssignmentScoped,
			Files:          append([]string(nil), selected.Files...),
			AllowedFiles:   append([]string(nil), selected.AllowedFiles...),
			Model:          runtimeConfig.model,
			Effort:         runtimeConfig.effort,
			Fast:           effectiveFast,
		})
	}
	return selection, &grown, nil
}

// cohortResumes returns the provider session to resume for each selected
// reviewer that has one saved in the cohort. A member that rebasing dropped
// for lack of scope and a required reviewer then brought back resumes its own
// conversation rather than starting over.
func cohortResumes(cohort ledger.ReviewerCohort, selection llm.Selection, resumes map[string]string) map[string]string {
	out := make(map[string]string, len(resumes))
	maps.Copy(out, resumes)
	for _, selected := range selection.SelectedAgents {
		if _, ok := out[selected.AgentID]; ok {
			continue
		}
		for _, member := range cohort.Members {
			if member.AgentID == selected.AgentID {
				if sessionID := strings.TrimSpace(member.ProviderSessionID); sessionID != "" {
					out[selected.AgentID] = sessionID
				}
				break
			}
		}
	}
	return out
}

func persistReviewerCohort(ctx context.Context, opts Options, req Request, scope ledger.ReviewerCohortScope, catalog agents.Catalog, selection llm.Selection, now time.Time) error {
	if len(selection.SelectedAgents) == 0 {
		return nil
	}
	cohort := ledger.ReviewerCohort{Scope: scope, Adapter: opts.Adapter.Name(), CreatedAt: now, UpdatedAt: now}
	for _, selected := range selection.SelectedAgents {
		agent, ok := catalog.Find(selected.AgentID)
		if !ok {
			return fmt.Errorf("pipeline: selected agent %q not found while saving reviewer cohort", selected.AgentID)
		}
		runtimeConfig, err := resolveReviewerRuntimeConfig(req, agent)
		if err != nil {
			return err
		}
		mode := ledger.ReviewerAssignmentScoped
		if len(selected.Files) == 0 && len(selected.AllowedFiles) == 0 {
			mode = ledger.ReviewerAssignmentBroad
		}
		cohort.Members = append(cohort.Members, ledger.ReviewerCohortMember{
			AgentID:        selected.AgentID,
			AssignmentMode: mode,
			Files:          append([]string(nil), selected.Files...),
			AllowedFiles:   append([]string(nil), selected.AllowedFiles...),
			Model:          runtimeConfig.model,
			Effort:         runtimeConfig.effort,
			Fast:           req.ReviewerFast,
		})
	}
	return opts.Store.ReplaceReviewerCohort(ctx, cohort)
}

func restoreOrchestratorSessionFromRun(ctx context.Context, store Store, runID string, artifacts ArtifactPaths, state *namedSessionState) error {
	if state == nil || !state.supportsResume {
		return nil
	}
	metadata, err := llmlifecycle.ListMetadata(lifecyclePaths(artifacts))
	if err != nil {
		return err
	}
	var latest ledger.Session
	found := false
	for _, meta := range metadata {
		if meta.TaskID != orchestratorSelectionStage && meta.TaskID != orchestratorRollupStage && meta.Phase != string(stagemodel.StageThreadAnalysis) {
			continue
		}
		if strings.TrimSpace(meta.SessionRowID) == "" {
			continue
		}
		row, err := store.GetSession(ctx, meta.SessionRowID)
		if err != nil {
			return fmt.Errorf("pipeline: restore orchestrator task %q session %q: %w", meta.TaskID, meta.SessionRowID, err)
		}
		if row.RunID != runID || row.Role != ledger.SessionRoleOrchestrator || strings.TrimSpace(row.ProviderSessionID) == "" {
			continue
		}
		if !found || row.StartedAt.After(latest.StartedAt) {
			latest = row
			found = true
		}
	}
	if found {
		state.currentProviderSessionID = latest.ProviderSessionID
	}
	return nil
}

func (opts Options) emitReviewerCatalog(catalog agents.Catalog, changedFiles []string) {
	if opts.ReviewProgress == nil {
		return
	}
	event := ReviewerCatalogProgress{
		TotalCount:   len(catalog.Agents),
		OfferedCount: len(catalog.Agents),
		Reviewers:    make([]ReviewerProgressAgent, 0, len(catalog.Agents)),
	}
	for _, source := range catalog.Sources {
		if source.Kind == agents.SourceRepo {
			event.RepoStatus = string(source.Status)
			break
		}
	}
	for _, candidate := range catalog.Agents {
		event.Reviewers = append(event.Reviewers, reviewerProgressAgent(candidate, changedFiles))
	}
	opts.ReviewProgress.ReviewersResolved(event)
}

func (opts Options) emitReviewerSelection(catalog agents.Catalog, selection llm.Selection) {
	if opts.ReviewProgress == nil {
		return
	}
	event := ReviewerSelectionProgress{
		Reasoning: selection.Reasoning,
		Reviewers: make([]ReviewerAssignmentProgress, 0, len(selection.SelectedAgents)),
	}
	for _, selected := range selection.SelectedAgents {
		assignment := ReviewerAssignmentProgress{
			Rationale:    selected.Rationale,
			Files:        append([]string(nil), selected.Files...),
			AllowedFiles: append([]string(nil), selected.AllowedFiles...),
		}
		for _, candidate := range catalog.Agents {
			if candidate.ID == selected.AgentID {
				assignment.ReviewerProgressAgent = reviewerProgressAgent(candidate, selected.Files)
				break
			}
		}
		event.Reviewers = append(event.Reviewers, assignment)
	}
	opts.ReviewProgress.ReviewersSelected(event)
}

func reviewerProgressAgent(candidate agents.Agent, changedFiles []string) ReviewerProgressAgent {
	return ReviewerProgressAgent{
		AgentID:              candidate.ID,
		Provenance:           candidate.Provenance.String(),
		SourceKind:           string(candidate.Provenance.Kind),
		RequiredIfApplicable: candidate.Provenance.Kind == agents.SourceRepo || len(requiredOnMatchFiles(candidate, changedFiles)) > 0,
	}
}

func getReviewDiff(ctx context.Context, provider ReadProvider, ref gitprovider.PRRef, baseSHA, headSHA string, pinned bool) (gitprovider.UnifiedDiff, error) {
	if !pinned {
		return provider.GetDiff(ctx, ref)
	}
	rangeProvider, ok := provider.(rangeDiffProvider)
	if !ok {
		return gitprovider.UnifiedDiff{}, fmt.Errorf("pipeline: provider does not support pinned base/head diff review")
	}
	return rangeProvider.GetDiffBetweenRefs(ctx, ref, baseSHA, headSHA)
}

func validatePinnedReviewPR(ref gitprovider.PRRef, pr gitprovider.PR) error {
	if pr.Head.Host != "" && pr.Head.Host != ref.Host || pr.Head.Owner != "" && pr.Head.Owner != ref.Owner || pr.Head.Repo != "" && pr.Head.Repo != ref.Repo {
		return fmt.Errorf("pipeline: pinned base/head review does not support fork PR heads; head repository %s/%s differs from base repository %s/%s", pr.Head.Owner, pr.Head.Repo, ref.Owner, ref.Repo)
	}
	return nil
}

func sessionRowIDForFinding(finding reviewplan.AnchoredFinding, findingSession map[review.FindingID]string) (string, error) {
	rowID := strings.TrimSpace(findingSession[finding.FindingID])
	if rowID == "" {
		return "", fmt.Errorf("pipeline: missing reviewer session row for finding %q", finding.FindingID)
	}
	return rowID, nil
}

func appendSessionIfPresent(sessions []ledger.Session, session ledger.Session) []ledger.Session {
	if strings.TrimSpace(session.SessionRowID) == "" {
		return sessions
	}
	return append(sessions, session)
}

func appendSessionsIfPresent(sessions []ledger.Session, more ...ledger.Session) []ledger.Session {
	for _, session := range more {
		sessions = appendSessionIfPresent(sessions, session)
	}
	return sessions
}

type reviewerBatchResult struct {
	findings        []review.Finding
	results         []llm.Findings
	sessions        []sessionDraft
	primarySessions []sessionDraft
	ledgerSessions  []ledger.Session
	findingSessions map[review.FindingID]string
	failures        []ReviewerFailure
	taskIDs         []string
}

type reviewerExecution struct {
	result   llm.Findings
	sessions []sessionDraft
	// Primary passes only: the repair shares the agent ID, and merged tool evidence keeps the worse status.
	primarySessions []sessionDraft
	ledgerSessions  []ledger.Session
	findingSessions map[review.FindingID]string
	failure         *ReviewerFailure
	taskIDs         []string
}

func runReviewers(ctx context.Context, opts Options, req Request, runID string, pr gitprovider.PR, catalog agents.Catalog, parsed ParsedDiff, artifacts ArtifactPaths, selection llm.Selection, dependencyTaskIDs []string, maxConcurrency int, cohortScope ledger.ReviewerCohortScope, reviewerResumeIDs map[string]string, relocations relocationReviewState, discussion reviewerDiscussionCheckpoint) (reviewerBatchResult, error) {
	type job struct {
		selected llm.SelectedAgent
		agent    agents.Agent
	}
	var jobs []job
	for _, selected := range selection.SelectedAgents {
		agent, ok := catalog.Find(selected.AgentID)
		if !ok {
			return reviewerBatchResult{}, fmt.Errorf("pipeline: selected agent %q not found", selected.AgentID)
		}
		jobs = append(jobs, job{selected: selected, agent: agent})
	}
	if len(jobs) == 0 {
		return reviewerBatchResult{findingSessions: map[review.FindingID]string{}}, nil
	}
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].agent.ID < jobs[j].agent.ID })

	reviewCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	sem := make(chan struct{}, maxConcurrency)
	var mu sync.Mutex
	batch := reviewerBatchResult{findingSessions: map[review.FindingID]string{}}
	var firstErr error
	var wg sync.WaitGroup
	for _, current := range jobs {
		current := current
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-reviewCtx.Done():
				return
			}
			defer func() { <-sem }()
			execution, err := runReviewer(reviewCtx, opts, req, runID, pr, parsed, artifacts, current.selected, current.agent, dependencyTaskIDs, reviewerResume{scope: cohortScope, sessionID: reviewerResumeIDs[current.agent.ID], discussion: discussion, relocations: relocations})
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if firstErr == nil {
					firstErr = err
					cancel()
				}
				return
			}
			batch.sessions = append(batch.sessions, execution.sessions...)
			batch.primarySessions = append(batch.primarySessions, execution.primarySessions...)
			batch.ledgerSessions = append(batch.ledgerSessions, execution.ledgerSessions...)
			batch.taskIDs = append(batch.taskIDs, execution.taskIDs...)
			if execution.failure != nil {
				batch.failures = append(batch.failures, *execution.failure)
			}
			if strings.TrimSpace(execution.result.AgentID) != "" {
				batch.results = append(batch.results, execution.result)
				batch.findings = append(batch.findings, execution.result.Findings...)
			}
			for findingID, sessionRowID := range execution.findingSessions {
				batch.findingSessions[findingID] = sessionRowID
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return reviewerBatchResult{}, firstErr
	}
	sort.Slice(batch.findings, func(i, j int) bool { return batch.findings[i].ID < batch.findings[j].ID })
	sort.Slice(batch.results, func(i, j int) bool { return batch.results[i].AgentID < batch.results[j].AgentID })
	sort.Slice(batch.failures, func(i, j int) bool { return batch.failures[i].AgentID < batch.failures[j].AgentID })
	sort.Strings(batch.taskIDs)
	return batch, nil
}

type reviewerResume struct {
	scope       ledger.ReviewerCohortScope
	sessionID   string
	discussion  reviewerDiscussionCheckpoint
	relocations relocationReviewState
}

type reviewerDiscussionCheckpoint struct {
	responses []review.ThreadResponseAction
	actions   []ledger.PlannedAction
}

func runReviewer(ctx context.Context, opts Options, req Request, runID string, pr gitprovider.PR, parsed ParsedDiff, artifacts ArtifactPaths, selected llm.SelectedAgent, agent agents.Agent, dependencyTaskIDs []string, resume ...reviewerResume) (reviewerExecution, error) {
	var resumeState reviewerResume
	if len(resume) > 0 {
		resumeState = resume[0]
	}
	runtimeConfig, err := resolveReviewerRuntimeConfig(req, agent)
	if err != nil {
		return reviewerExecution{}, Failure(FailureTerminal, err)
	}
	model, effort := runtimeConfig.model, runtimeConfig.effort
	changedFilePaths := reviewerAssignmentPaths(parsed.Patches, resumeState.relocations.Manifest.Moves)
	selected = filterSelectedReviewerAssignment(selected, changedFilePaths)
	// A reviewer may cite its own assignment plus unassignable paths, nothing else.
	assignmentScope := reviewerAssignmentScope(selected, changedFilePaths)
	assignment := resumeState.relocations.assignment(agent.ID, assignmentScope)
	citableFiles := append(append([]string(nil), assignmentScope...), mentionableExtraPaths(parsed.Patches)...)
	mentionablePaths := mentionableExtraPaths(parsed.Patches)
	prompt, promptDeps, err := buildReviewerPromptWithRelocationAssignment(artifacts, pr, selected, agent, changedFilePaths, mentionablePaths, assignment, resumeState.discussion)
	if err != nil {
		return reviewerExecution{}, Failure(FailureTerminal, err)
	}
	taskID := reviewerTaskID(agent.ID)
	if err := opts.checkAndPersistPromptBudget(artifacts, taskID, "reviewer", prompt); err != nil {
		return reviewerExecution{}, Failure(FailureTerminal, err)
	}
	logPath, err := artifacts.AgentLog(agent.ID)
	if err != nil {
		return reviewerExecution{}, err
	}
	agentID := agent.ID
	request, cleanupWorkspace, err := workbench.PrepareReviewerRequest(ctx, workbenchDeps(opts), opts.Adapter, artifacts, pr.Head.SHA, agent.ID, selected.AllowedFiles, model, effort, prompt, logPath, workbench.ReviewerOptions{
		Offline: req.WithoutDiscussion, SymlinkMetadata: resumeState.relocations.Symlinks,
		AddedPatchBlobs: resumeState.relocations.addedPatchBlobs(parsed.Patches, assignmentScope),
	})
	if err != nil {
		return reviewerExecution{}, err
	}
	if req.ReviewerFast {
		request.Fast = true
	}
	defer func() {
		if cleanupWorkspace != nil {
			if cleanupErr := cleanupWorkspace(); cleanupErr != nil {
				opts.emitWarning(fmt.Sprintf("cleanup reviewer workspace for %s: %v", agent.ID, cleanupErr))
			}
		}
	}()
	fingerprintDeps := append(append([]string(nil), dependencyTaskIDs...), promptDeps...)
	if req.ReviewerFast {
		fingerprintDeps = append(fingerprintDeps, "fast=true")
	}
	fingerprintDeps = append(fingerprintDeps, "relocation-manifest="+assignment.ManifestDigest, "relocation-assignment="+assignment.AssignmentDigest, "symlink-metadata="+assignment.SymlinkMetadataDigest, "symlink-contract="+symlinkInspectionContractVersion, "context-contract="+reviewerContextContractVersion)
	if req.WithoutDiscussion {
		fingerprintDeps = append(fingerprintDeps, "without_discussion=true")
	}
	findings, session, ledgerSession, err := runStructuredTask(ctx, opts, llmTaskSpec{
		runID:             runID,
		taskID:            taskID,
		phase:             "reviewer",
		dependencyTaskIDs: dependencyTaskIDs,
		inputFingerprint:  llmlifecycle.Fingerprint(opts.Adapter.Name(), taskID, "reviewer", model, effort, prompt, fingerprintDeps),
		artifacts:         artifacts,
		role:              ledger.SessionRoleReviewer,
		agentID:           &agentID,
		model:             model,
		effort:            effort,
		logPath:           logPath,
		prompt:            prompt,
		baseRequest:       request,
		resumeSessionID:   resumeState.sessionID,
		llmFailureStatus:  llmTaskStatusFailedIsolated,
	}, func(data []byte) (llm.Findings, error) {
		decoded, err := llm.DecodeFindings(data, llm.FindingsOptions{
			KnownAgents:     map[string]bool{agent.ID: true},
			ChangedFiles:    stringSet(citableFiles),
			AssignmentFiles: stringSet(assignmentScope),
			HeadFiles:       safeHeadContextPaths(resumeState.relocations.HeadTree),
			NewFindingID:    opts.newFindingID,
		})
		if err != nil {
			return llm.Findings{}, err
		}
		decoded.RelocationReviewedFiles, decoded.RelocationDiagnostic = validateRelocationAssessment(decoded, assignment, resumeState.relocations.HeadTree)
		if assignment.MoveCount > 0 {
			decoded.RelocationAssessments = []llm.RelocationAssessmentRecord{{
				Assessment: decoded.RelocationAssessment, ManifestDigest: assignment.ManifestDigest,
				AssignmentDigest: assignment.AssignmentDigest, ReviewedFiles: append([]string(nil), decoded.RelocationReviewedFiles...),
				Valid: decoded.RelocationDiagnostic == "", Diagnostic: decoded.RelocationDiagnostic,
			}}
		}
		return decoded, nil
	})
	execution := reviewerExecution{
		sessions:        []sessionDraft{session},
		primarySessions: []sessionDraft{session},
		ledgerSessions:  appendSessionIfPresent(nil, ledgerSession),
		findingSessions: map[review.FindingID]string{},
		taskIDs:         []string{taskID},
	}
	if updateErr := updateReviewerCohortProviderSession(ctx, opts, resumeState.scope, agent.ID, session); updateErr != nil {
		return reviewerExecution{}, updateErr
	}
	if err != nil {
		var taskErr *llmTaskError
		if errors.As(err, &taskErr) && taskErr.status == llmTaskStatusFailedIsolated {
			execution.failure = &ReviewerFailure{
				TaskID:  taskID,
				AgentID: agent.ID,
				Error:   sanitizeTaskErrorForMarkdown(err),
			}
			return execution, nil
		}
		return reviewerExecution{}, err
	}
	execution.result = findings
	for _, finding := range findings.Findings {
		execution.findingSessions[finding.ID] = session.RowID
	}

	missingForRepair := coverageMissingFiles(assignmentScope, findings.InspectedFiles, findings.SkippedFiles, findings.RelocationReviewedFiles)
	repairFiles := reviewerCoverageRepairFiles(missingForRepair, parsed.Patches, resumeState.relocations.Manifest.Moves)
	if len(repairFiles) == 0 {
		return execution, nil
	}
	// The primary's own evidence already forces incomplete_tool, so no repair can clear it.
	if reviewerToolEvidenceForcesIncomplete(session.Response.ReviewerToolEvidence) {
		return execution, nil
	}
	// Each batch is one bounded pass; failures and fatal errors stop the remaining batches.
	runRepairBatch := func(batchIndex int, batchFiles []string) (bool, error) {
		repairSelected := llm.SelectedAgent{
			AgentID:      selected.AgentID,
			Rationale:    "complete coverage for readable files skipped by the primary review",
			Files:        append([]string(nil), batchFiles...),
			AllowedFiles: append([]string(nil), batchFiles...),
		}
		repairAssignment := resumeState.relocations.assignment(agent.ID, batchFiles)
		repairIdentity := reviewerCoverageRepairBatchIdentity(agent.ID, batchIndex)
		repairTaskID := reviewerTaskID(repairIdentity)
		// The repair only adds coverage, so its setup failures are isolated like its execution failures.
		repairSetupFailed := func(err error) (bool, error) {
			execution.failure = &ReviewerFailure{
				TaskID:  repairTaskID,
				AgentID: agent.ID,
				Error:   sanitizeTaskErrorForMarkdown(err),
			}
			return true, nil
		}
		repairPrompt, repairPromptDeps, err := buildReviewerCoverageRepairPromptWithRelocationAssignment(artifacts, pr, repairSelected, agent, changedFilePaths, repairAssignment)
		if err != nil {
			return repairSetupFailed(err)
		}
		if err := opts.checkAndPersistPromptBudget(artifacts, repairTaskID, "reviewer coverage repair", repairPrompt); err != nil {
			return repairSetupFailed(err)
		}
		repairLogPath, err := artifacts.AgentLog(repairIdentity)
		if err != nil {
			return repairSetupFailed(err)
		}
		// Its own identity: reusing agent.ID would reset the primary pass's workspace and scratch.
		repairRequest, cleanupRepairWorkspace, err := workbench.PrepareReviewerRequest(ctx, workbenchDeps(opts), opts.Adapter, artifacts, pr.Head.SHA, repairIdentity, repairSelected.AllowedFiles, model, effort, repairPrompt, repairLogPath, workbench.ReviewerOptions{
			Offline: req.WithoutDiscussion, SymlinkMetadata: resumeState.relocations.Symlinks,
			AddedPatchBlobs: resumeState.relocations.addedPatchBlobs(parsed.Patches, batchFiles),
		})
		if err != nil {
			return repairSetupFailed(err)
		}
		if req.ReviewerFast {
			repairRequest.Fast = true
		}
		defer func() {
			if cleanupRepairWorkspace != nil {
				if cleanupErr := cleanupRepairWorkspace(); cleanupErr != nil {
					opts.emitWarning(fmt.Sprintf("cleanup coverage repair workspace for %s: %v", repairIdentity, cleanupErr))
				}
			}
		}()
		repairDependencyTaskIDs := []string{taskID}
		repairFingerprintDeps := append(append([]string(nil), repairDependencyTaskIDs...), repairPromptDeps...)
		if req.ReviewerFast {
			repairFingerprintDeps = append(repairFingerprintDeps, "fast=true")
		}
		repairFingerprintDeps = append(repairFingerprintDeps, "relocation-manifest="+repairAssignment.ManifestDigest, "relocation-assignment="+repairAssignment.AssignmentDigest, "symlink-metadata="+repairAssignment.SymlinkMetadataDigest, "symlink-contract="+symlinkInspectionContractVersion, "context-contract="+reviewerContextContractVersion)
		if req.WithoutDiscussion {
			repairFingerprintDeps = append(repairFingerprintDeps, "without_discussion=true")
		}
		repair, repairSession, repairLedgerSession, repairErr := runStructuredTask(ctx, opts, llmTaskSpec{
			runID:             runID,
			taskID:            repairTaskID,
			phase:             "reviewer-coverage-repair",
			dependencyTaskIDs: repairDependencyTaskIDs,
			inputFingerprint:  llmlifecycle.Fingerprint(opts.Adapter.Name(), repairTaskID, "reviewer-coverage-repair", model, effort, repairPrompt, repairFingerprintDeps),
			artifacts:         artifacts,
			role:              ledger.SessionRoleReviewer,
			agentID:           &agentID,
			model:             model,
			effort:            effort,
			logPath:           repairLogPath,
			prompt:            repairPrompt,
			baseRequest:       repairRequest,
			resumeSessionID:   session.ProviderReportedSessionID,
			llmFailureStatus:  llmTaskStatusFailedIsolated,
		}, func(data []byte) (llm.Findings, error) {
			decoded, err := llm.DecodeFindings(data, llm.FindingsOptions{
				KnownAgents:     map[string]bool{agent.ID: true},
				ChangedFiles:    stringSet(batchFiles),
				AssignmentFiles: stringSet(batchFiles),
				HeadFiles:       safeHeadContextPaths(resumeState.relocations.HeadTree),
				NewFindingID:    opts.newFindingID,
			})
			if err != nil {
				return llm.Findings{}, err
			}
			decoded.RelocationReviewedFiles, decoded.RelocationDiagnostic = validateRelocationAssessment(decoded, repairAssignment, resumeState.relocations.HeadTree)
			if repairAssignment.MoveCount > 0 {
				decoded.RelocationAssessments = []llm.RelocationAssessmentRecord{{
					Assessment: decoded.RelocationAssessment, ManifestDigest: repairAssignment.ManifestDigest,
					AssignmentDigest: repairAssignment.AssignmentDigest, ReviewedFiles: append([]string(nil), decoded.RelocationReviewedFiles...),
					Valid: decoded.RelocationDiagnostic == "", Diagnostic: decoded.RelocationDiagnostic,
				}}
			}
			return decoded, nil
		})
		// No cohort session update here: that slot seeds the next run's primary review.
		execution.sessions = append(execution.sessions, repairSession)
		execution.ledgerSessions = appendSessionIfPresent(execution.ledgerSessions, repairLedgerSession)
		execution.taskIDs = append(execution.taskIDs, repairTaskID)
		if repairErr != nil {
			var taskErr *llmTaskError
			if errors.As(repairErr, &taskErr) && taskErr.status == llmTaskStatusFailedIsolated {
				execution.failure = &ReviewerFailure{
					TaskID:  repairTaskID,
					AgentID: agent.ID,
					Error:   sanitizeTaskErrorForMarkdown(repairErr),
				}
				return true, nil
			}
			return true, repairErr
		}
		if reviewerToolEvidenceForcesIncomplete(repairSession.Response.ReviewerToolEvidence) {
			// A repair that never proved its own tool use inspected nothing, so its claim cannot clear a skip.
			repair.InspectedFiles = nil
			repair.ContextFiles = nil
			repair.RelocationReviewedFiles = nil
			repair.RelocationDiagnostic = "coverage repair tool evidence was incomplete"
			for i := range repair.RelocationAssessments {
				repair.RelocationAssessments[i].Valid = false
				repair.RelocationAssessments[i].ReviewedFiles = nil
				repair.RelocationAssessments[i].Diagnostic = repair.RelocationDiagnostic
			}
		}
		findings = mergeReviewerFindings(findings, repair)
		execution.result = findings
		for _, finding := range repair.Findings {
			execution.findingSessions[finding.ID] = repairSession.RowID
		}
		return false, nil
	}
	for batchIndex, batchFiles := range reviewerCoverageRepairBatches(repairFiles) {
		stop, err := runRepairBatch(batchIndex, batchFiles)
		if err != nil {
			return reviewerExecution{}, err
		}
		if stop {
			return execution, nil
		}
	}
	return execution, nil
}

func updateReviewerCohortProviderSession(ctx context.Context, opts Options, scope ledger.ReviewerCohortScope, agentID string, session sessionDraft) error {
	providerSessionID := strings.TrimSpace(session.ProviderReportedSessionID)
	if providerSessionID == "" || strings.TrimSpace(scope.PRKey) == "" {
		return nil
	}
	return opts.Store.UpdateReviewerCohortSession(ctx, scope, agentID, providerSessionID, opts.now())
}

func reviewerTaskID(agentID string) string {
	return "reviewer-" + statepaths.Encode(agentID)
}

// reviewerCoverageRepairSuffix marks the repair pass's task ID, log, and
// workspace as a distinct identity derived from the primary reviewer's. The
// agent catalog rejects names ending in it so the two cannot collide.
const reviewerCoverageRepairSuffix = agents.ReviewerCoverageRepairSuffix

func reviewerCoverageRepairIdentity(agentID string) string {
	return agentID + reviewerCoverageRepairSuffix
}

func reviewerCoverageRepairTaskID(agentID string) string {
	return reviewerTaskID(reviewerCoverageRepairIdentity(agentID))
}

// reviewerCoverageRepairBatchSize caps the files one repair pass is asked to
// read. A broad reviewer handed a large residual in one pass reads a few files
// and skips the rest again, so the residual is split into passes this size.
const reviewerCoverageRepairBatchSize = 8

// reviewerCoverageRepairBatches splits sorted repair files into consecutive
// batches of at most reviewerCoverageRepairBatchSize.
func reviewerCoverageRepairBatches(files []string) [][]string {
	var batches [][]string
	for len(files) > 0 {
		size := min(len(files), reviewerCoverageRepairBatchSize)
		batches = append(batches, files[:size:size])
		files = files[size:]
	}
	return batches
}

// reviewerCoverageRepairBatchIdentity names one repair batch. The first batch
// keeps the single-pass identity, so a pre-batching run with a repair set of at
// most one batch resumes unchanged; later batches add ":<n>", which no agent
// ID can end in because agent names cannot contain a colon.
func reviewerCoverageRepairBatchIdentity(agentID string, batchIndex int) string {
	identity := reviewerCoverageRepairIdentity(agentID)
	if batchIndex == 0 {
		return identity
	}
	return identity + ":" + strconv.Itoa(batchIndex+1)
}

// reviewerCoverageRepairFiles returns skipped assignment paths whose head
// content can be inspected. Deleted and binary patches retain their existing
// fail-closed coverage state without spending a semantic repair pass.
func reviewerCoverageRepairFiles(missing []string, patches []FilePatch, moveSets ...[]relocationMove) []string {
	repairable := make(map[string]bool, len(patches))
	var moves []relocationMove
	if len(moveSets) > 0 {
		moves = moveSets[0]
	}
	contentless := relocationContentlessPaths(patches, moves)
	for _, patch := range patches {
		if !patch.Deleted && !patch.Binary && !contentless[patch.Path] {
			repairable[patch.Path] = true
		}
	}
	var files []string
	for _, file := range missing {
		if repairable[file] && !slices.Contains(files, file) {
			files = append(files, file)
		}
	}
	return copySortedStrings(filterReviewableFiles(files))
}

func mergeReviewerFindings(primary, repair llm.Findings) llm.Findings {
	merged := llm.Findings{
		AgentID:                 primary.AgentID,
		Findings:                append(append([]review.Finding(nil), primary.Findings...), repair.Findings...),
		InspectedFiles:          appendUniqueStrings(nil, primary.InspectedFiles...),
		ContextFiles:            appendUniqueStrings(nil, primary.ContextFiles...),
		SkippedFiles:            appendUniqueStrings(nil, primary.SkippedFiles...),
		Constraints:             appendUniqueStrings(nil, primary.Constraints...),
		RelocationAssessment:    primary.RelocationAssessment,
		RelocationReviewedFiles: appendUniqueStrings(nil, primary.RelocationReviewedFiles...),
		RelocationDiagnostic:    primary.RelocationDiagnostic,
		RelocationAssessments:   append([]llm.RelocationAssessmentRecord(nil), primary.RelocationAssessments...),
	}
	merged.InspectedFiles = appendUniqueStrings(merged.InspectedFiles, repair.InspectedFiles...)
	merged.ContextFiles = appendUniqueStrings(merged.ContextFiles, repair.ContextFiles...)
	merged.RelocationReviewedFiles = appendUniqueStrings(merged.RelocationReviewedFiles, repair.RelocationReviewedFiles...)
	merged.RelocationAssessments = append(merged.RelocationAssessments, repair.RelocationAssessments...)
	if repair.RelocationAssessment != nil {
		merged.RelocationAssessment = repair.RelocationAssessment
	}
	if repair.RelocationDiagnostic != "" && merged.RelocationDiagnostic == "" {
		merged.RelocationDiagnostic = repair.RelocationDiagnostic
	}
	inspected := stringSet(append(append([]string(nil), repair.InspectedFiles...), repair.RelocationReviewedFiles...))
	remainingSkipped := merged.SkippedFiles[:0]
	for _, file := range merged.SkippedFiles {
		if !inspected[file] {
			remainingSkipped = append(remainingSkipped, file)
		}
	}
	merged.SkippedFiles = appendUniqueStrings(remainingSkipped, repair.SkippedFiles...)
	merged.Constraints = appendUniqueStrings(merged.Constraints, repair.Constraints...)
	if repair.RelocationDiagnostic != "" {
		merged.Constraints = appendUniqueStrings(merged.Constraints, repair.RelocationDiagnostic)
	}
	return merged
}

func appendUniqueStrings(dst []string, values ...string) []string {
	seen := stringSet(dst)
	for _, value := range values {
		if !seen[value] {
			dst = append(dst, value)
			seen[value] = true
		}
	}
	return dst
}

type llmTaskSpec struct {
	runID             string
	taskID            string
	phase             string
	dependencyTaskIDs []string
	allowNoRunCache   bool
	inputFingerprint  string
	artifacts         ArtifactPaths
	role              ledger.SessionRole
	agentID           *string
	model             string
	effort            string
	logPath           string
	prompt            string
	baseRequest       llm.Request
	resumeSessionID   string
	llmFailureStatus  llmTaskStatus
}

func lifecyclePaths(paths ArtifactPaths) llmlifecycle.Paths {
	return llmlifecycle.Paths{LLMTasksDir: paths.LLMTasksDir}
}

func pipelineTaskError(err error) error {
	var taskErr *llmlifecycle.TaskError
	if !errors.As(err, &taskErr) {
		return err
	}
	return &llmTaskError{status: llmTaskStatus(taskErr.Status()), err: errors.Unwrap(taskErr)}
}

func runStructuredTask[T any](ctx context.Context, opts Options, spec llmTaskSpec, decode llm.Decoder[T]) (T, sessionDraft, ledger.Session, error) {
	var zero T
	result, err := llmlifecycle.RunStructured(ctx, llmlifecycle.Request{
		Store:             opts.Store,
		Adapter:           opts.Adapter,
		RunID:             spec.runID,
		TaskID:            spec.taskID,
		Phase:             spec.phase,
		DependencyTaskIDs: spec.dependencyTaskIDs,
		AllowNoRunCache:   spec.allowNoRunCache,
		InputFingerprint:  spec.inputFingerprint,
		Paths:             lifecyclePaths(spec.artifacts),
		Role:              spec.role,
		AgentID:           spec.agentID,
		Model:             spec.model,
		Effort:            spec.effort,
		LogPath:           spec.logPath,
		Prompt:            spec.prompt,
		BaseRequest:       spec.baseRequest,
		ResumeSessionID:   spec.resumeSessionID,
		FailureStatus:     llmlifecycle.Status(spec.llmFailureStatus),
		Progress:          opts.TaskProgress,
		Now:               opts.now,
		NewSessionRowID:   opts.newSessionRowID,
	}, decode)
	draft := result.Draft
	if err != nil {
		return zero, draft, result.Session, pipelineTaskError(err)
	}
	return result.Value, draft, result.Session, nil
}

func sanitizeTaskErrorForMarkdown(err error) string {
	if err == nil {
		return ""
	}
	value := strings.Join(strings.Fields(strings.TrimSpace(err.Error())), " ")
	value = strings.ReplaceAll(value, "<!-- codereview:", "&lt;!-- codereview:")
	if utf8.RuneCountInString(value) > 1000 {
		runes := []rune(value)
		value = string(runes[:1000]) + "..."
	}
	return value
}

func reviewerToolDiagnostic(evidence *llm.ReviewerToolEvidence, artifactDir string) string {
	if evidence == nil || evidence.DiffStatus == llm.DiffToolStatusSucceeded {
		return ""
	}
	detail := strings.TrimSpace(evidence.DiffDiagnostic)
	if detail == "" && evidence.DiffStatus == llm.DiffToolStatusNotInvoked {
		detail = "not invoked"
	}
	if detail == "" {
		detail = "tool " + string(evidence.DiffStatus)
	}
	return normalizeReviewerToolDiagnostic("cr_diff: "+detail, artifactDir)
}

func normalizeReviewerToolDiagnostic(value, artifactDir string) string {
	value = strings.Join(strings.Fields(strings.TrimSpace(value)), " ")
	if clean := filepath.Clean(strings.TrimSpace(artifactDir)); clean != "." && clean != "" {
		value = strings.ReplaceAll(value, clean, "<path>")
	}
	value = reviewerDiagnosticPathRE.ReplaceAllString(value, "<path>")
	value = strings.ReplaceAll(value, "<!-- codereview:", "&lt;!-- codereview:")
	runes := []rune(value)
	if len(runes) > reviewerToolDiagnosticMaxRunes {
		value = string(runes[:reviewerToolDiagnosticMaxRunes-3]) + "..."
	}
	return value
}

func prepareNamedSession(ctx context.Context, opts Options, req Request, live bool, model string, now time.Time) (namedSessionState, error) {
	explicitName := strings.TrimSpace(req.SessionName)
	if explicitName != "" && !live {
		return namedSessionState{}, fmt.Errorf("pipeline: named session %q requires live review", explicitName)
	}
	if opts.NamedSessions == nil {
		if explicitName != "" {
			return namedSessionState{}, fmt.Errorf("pipeline: named session store is required")
		}
		return namedSessionState{}, nil
	}
	name := explicitName
	if name == "" {
		var err error
		name, err = defaultSessionName(req)
		if err != nil {
			return namedSessionState{}, err
		}
	}

	active := sessionreuse.Normalize(sessionreuse.Scope{
		Name:     name,
		Profile:  req.ProfileName,
		Provider: string(req.Profile.LLM.Provider),
		Adapter:  opts.Adapter.Name(),
		Model:    model,
		Host:     req.PRRef.Host,
	})
	if err := sessionreuse.Validate(active); err != nil {
		return namedSessionState{}, err
	}

	state := namedSessionState{
		enabled:        true,
		active:         active,
		supportsResume: opts.Adapter.SupportsResume(),
		createdAt:      now,
		store:          opts.NamedSessions,
	}
	if req.FreshSession {
		if err := opts.NamedSessions.DeleteNamedSession(ctx, active.Name); err != nil && !errors.Is(err, ledger.ErrNotFound) {
			return namedSessionState{}, fmt.Errorf("pipeline: delete named session %q: %w", active.Name, err)
		}
		return state, nil
	}
	stored, err := opts.NamedSessions.GetNamedSession(ctx, active.Name)
	if errors.Is(err, ledger.ErrNotFound) {
		stored = ledger.NamedSession{}
	} else if err != nil {
		return namedSessionState{}, fmt.Errorf("pipeline: get named session %q: %w", active.Name, err)
	} else {
		storedScope := sessionreuse.Normalize(sessionreuse.Scope{
			Name:     stored.Name,
			Profile:  stored.Profile,
			Provider: stored.Provider,
			Adapter:  stored.Adapter,
			Model:    stored.Model,
			Host:     stored.Host,
		})
		check, err := sessionreuse.Check(storedScope, active)
		if err != nil {
			if explicitName != "" {
				return namedSessionState{}, err
			}
			opts.emitWarning(fmt.Sprintf("%v; starting fresh", err))
			return state, nil
		}
		if check.Warning != "" {
			opts.emitWarning(check.Warning)
		}
		state.stored = &stored
		state.createdAt = stored.CreatedAt
		if state.supportsResume {
			if stored.DurableSession || !requiresDurableSessionMarker(active.Adapter) {
				state.currentProviderSessionID = stored.ProviderSessionID
			} else {
				opts.emitWarning(fmt.Sprintf("session %q stored adapter session predates durable resume support; starting fresh", active.Name))
			}
		}
	}

	if !state.supportsResume {
		opts.emitWarning(fmt.Sprintf("session %q adapter %q does not support resume; starting fresh", active.Name, opts.Adapter.Name()))
	}
	return state, nil
}

func defaultSessionName(req Request) (string, error) {
	prKey, err := statepaths.PRKey(req.PRRef.Host, req.PRRef.Owner, req.PRRef.Repo, req.PRRef.Number)
	if err != nil {
		return "", err
	}
	return statepaths.DefaultSessionName(prKey, req.ProfileName, runlifecycle.PostingKey(req.PostingIdentity))
}

func requiresDurableSessionMarker(adapter string) bool {
	return strings.TrimSpace(adapter) == "codex_cli"
}

func (s *namedSessionState) resumeID() string {
	if s == nil || !s.enabled || !s.supportsResume {
		return ""
	}
	return s.currentProviderSessionID
}

func (s *namedSessionState) checkpointSessionID(ctx context.Context, draft sessionDraft, lastUsedAt time.Time) error {
	return s.checkpointProviderSessionID(ctx, draft.ProviderReportedSessionID, lastUsedAt)
}

func (s *namedSessionState) checkpointProviderSessionID(ctx context.Context, providerSessionID string, lastUsedAt time.Time) error {
	if s == nil || !s.enabled {
		return nil
	}
	providerSessionID = strings.TrimSpace(providerSessionID)
	if providerSessionID == "" {
		return nil
	}
	if s.store == nil {
		return fmt.Errorf("pipeline: named session store is required")
	}
	candidate := ledger.NamedSession{
		Name: s.active.Name, Profile: s.active.Profile, Provider: s.active.Provider,
		Adapter: s.active.Adapter, Model: s.active.Model, Host: s.active.Host,
		ProviderSessionID: providerSessionID, DurableSession: s.supportsResume,
		CreatedAt: s.createdAt, LastUsedAt: lastUsedAt,
	}
	if err := s.store.UpsertNamedSession(ctx, candidate); err != nil {
		return fmt.Errorf("pipeline: checkpoint named session %q: %w", s.active.Name, err)
	}
	if s.supportsResume {
		s.currentProviderSessionID = providerSessionID
	}
	return nil
}

func (s *namedSessionState) buildCandidate(draft sessionDraft, lastUsedAt time.Time) *ledger.NamedSession {
	if s == nil || !s.enabled {
		return nil
	}
	providerSessionID := strings.TrimSpace(draft.ProviderReportedSessionID)
	if providerSessionID == "" {
		return nil
	}
	return &ledger.NamedSession{
		Name:              s.active.Name,
		Profile:           s.active.Profile,
		Provider:          s.active.Provider,
		Adapter:           s.active.Adapter,
		Model:             s.active.Model,
		Host:              s.active.Host,
		ProviderSessionID: providerSessionID,
		DurableSession:    s.supportsResume,
		CreatedAt:         s.createdAt,
		LastUsedAt:        lastUsedAt,
	}
}

// planRunInputs carries the session telemetry buildPlan turns into the
// rollup's RunSummary and finding attribution.
type planRunInputs struct {
	hasRun    bool
	selection sessionDraft
	// selectionRan is stated by the execution phase: a reused reviewer cohort
	// skips the selection stage, leaving selection a zero draft that must not
	// be reported as a workstream.
	selectionRan     bool
	reviewers        []sessionDraft
	rollup           sessionDraft
	selectedAgents   []llm.SelectedAgent
	threadResponses  []review.ThreadResponseAction
	threadFailures   []threadanalysis.Failure
	repoSources      []agents.SourceInfo
	findingSessions  map[review.FindingID]string
	reviewerFailures []ReviewerFailure
	reviewerCoverage []reviewplan.ReviewerCoverageSummary
	// threadContext is every normalized thread already on the PR. The planner
	// reads it to avoid opening a second thread for a finding it has already
	// raised.
	threadContext []threadcontext.Thread
	startedAt     time.Time
}

// currentPriorRoot returns the opening finding comment eligible under the
// planner's existing prior-thread predicate. In particular, replies do not
// make a human-opened thread eligible, and resolution does not remove an
// eligible root.
func currentPriorRoot(thread threadcontext.Thread) (reportidentitysnapshot.PriorRoot, bool) {
	if !thread.OpenedByCRFinding() {
		return reportidentitysnapshot.PriorRoot{}, false
	}
	opening := thread.Comments[0]
	return reportidentitysnapshot.PriorRoot{
		ID:       string(thread.ID),
		FilePath: thread.Anchor.Path,
		Body:     opening.Body,
		Resolved: thread.Resolved,
	}, true
}

func currentPriorRoots(threads []threadcontext.Thread) []reportidentitysnapshot.PriorRoot {
	var out []reportidentitysnapshot.PriorRoot
	for _, thread := range threads {
		if root, ok := currentPriorRoot(thread); ok {
			out = append(out, root)
		}
	}
	return out
}

// existingFindingThreads reduces the PR's threads to the ones this identity
// opened to report a finding, which are the only ones a repeat could duplicate.
// It deliberately shares the root predicate with diagnostic snapshot capture.
func existingFindingThreads(threads []threadcontext.Thread) []reviewplan.ExistingThread {
	var out []reviewplan.ExistingThread
	for _, thread := range threads {
		root, ok := currentPriorRoot(thread)
		if !ok {
			continue
		}
		out = append(out, reviewplan.ExistingThread{Path: root.FilePath, Body: root.Body})
	}
	return out
}

// awaitingFindingThreads maps the threads left waiting on the posting
// identity to the opening finding, which the plan compares with this run's
// findings.
func awaitingFindingThreads(threads []threadcontext.Thread) []reviewplan.AwaitingThread {
	var out []reviewplan.AwaitingThread
	for _, thread := range threadcontext.AwaitingCRReplyFindingThreads(threads) {
		root, ok := currentPriorRoot(thread)
		if !ok {
			continue
		}
		out = append(out, reviewplan.AwaitingThread{ThreadID: string(thread.ID), Path: root.FilePath, Body: root.Body})
	}
	return out
}

func captureReportIdentitySnapshot(req Request, result Result, threads []threadcontext.Thread) *reportidentitysnapshot.Snapshot {
	roots := currentPriorRoots(threads)
	snapshot := reportidentitysnapshot.Snapshot{
		Source: reportidentitysnapshot.Source{
			RunID:             result.Run.RunID,
			PRKey:             result.PRKey,
			Profile:           req.ProfileName,
			PostingIdentity:   runlifecycle.PostingKey(req.PostingIdentity),
			CurrentBaseSHA:    result.CurrentBaseSHA,
			CurrentHeadSHA:    result.CurrentHeadSHA,
			ReviewBaseSHA:     result.ReviewBaseSHA,
			ReviewHeadSHA:     result.ReviewHeadSHA,
			CRVersion:         req.ToolVersion,
			WithoutDiscussion: req.WithoutDiscussion,
		},
		Findings:   cloneReviewFindings(result.Findings),
		PriorRoots: roots,
		Baseline:   reportIdentityBaseline(result, roots),
	}
	return &snapshot
}

func reportIdentityBaseline(result Result, roots []reportidentitysnapshot.PriorRoot) reportidentitysnapshot.Baseline {
	baseline := reportidentitysnapshot.Baseline{
		SchemaVersion: 1,
		CohortStatus:  "accepted_rollup",
		PriorRule:     "planner_exact_path_normalized_body_v1",
		Dedupe:        cloneDedupeLog(result.Rollup.DedupeLog),
	}
	if result.Rollup.Fallback {
		baseline.CohortStatus = "fallback_no_dedupe"
	}
	if len(result.Rollup.OrderedFindings) > 0 {
		baseline.EffectiveOrderedIDs = cloneFindingIDs(result.Rollup.OrderedFindings)
	} else if len(result.Rollup.DedupeLog) == 0 {
		baseline.EffectiveOrderedIDs = make([]review.FindingID, 0, len(result.Findings))
		for _, finding := range result.Findings {
			baseline.EffectiveOrderedIDs = append(baseline.EffectiveOrderedIDs, finding.ID)
		}
	}
	baseline.Metrics = nativeReportIdentityMetrics(result.Plan)
	if !result.Rollup.Fallback && !baseline.Metrics.RollupPresent && len(result.Findings) == 0 &&
		len(result.Rollup.OrderedFindings) == 0 && len(result.Rollup.DedupeLog) == 0 {
		baseline.CohortStatus = "unavailable"
	}
	baseline.PriorKeys = reportIdentityPriorKeys(result, roots)
	return baseline
}

func cloneDedupeLog(entries []review.DedupeEntry) []reportidentitysnapshot.Dedupe {
	if entries == nil {
		return nil
	}
	out := make([]reportidentitysnapshot.Dedupe, len(entries))
	for i, entry := range entries {
		out[i] = reportidentitysnapshot.Dedupe{
			Kept:    entry.Kept,
			Dropped: cloneFindingIDs(entry.Dropped),
		}
	}
	return out
}

func cloneReviewFindings(findings []review.Finding) []review.Finding {
	if findings == nil {
		return nil
	}
	out := make([]review.Finding, len(findings))
	copy(out, findings)
	return out
}

func cloneFindingIDs(ids []review.FindingID) []review.FindingID {
	if ids == nil {
		return nil
	}
	out := make([]review.FindingID, len(ids))
	copy(out, ids)
	return out
}

func reportIdentityPriorKeys(result Result, roots []reportidentitysnapshot.PriorRoot) []reportidentitysnapshot.PriorKey {
	anchoredByID := make(map[review.FindingID]reviewplan.AnchoredFinding, len(result.Plan.AnchoredFindings))
	for _, anchored := range result.Plan.AnchoredFindings {
		anchoredByID[anchored.FindingID] = anchored
	}
	keys := make([]reportidentitysnapshot.PriorKey, 0, len(result.Findings)+len(roots))
	for _, finding := range result.Findings {
		path, body := finding.FilePath, finding.Body
		if anchored, ok := anchoredByID[finding.ID]; ok {
			path, body = anchored.FilePath, anchored.Body
		}
		keys = append(keys, reportIdentityPriorKey("finding", string(finding.ID), path, body))
	}
	for _, root := range roots {
		keys = append(keys, reportIdentityPriorKey("thread", root.ID, root.FilePath, root.Body))
	}
	return keys
}

func reportIdentityPriorKey(recordKind, recordID, path, body string) reportidentitysnapshot.PriorKey {
	key, ok := reviewplan.PriorFindingIdentityKey(path, body)
	priorKey := reportidentitysnapshot.PriorKey{RecordKind: recordKind, RecordID: recordID}
	if ok {
		digest := sha256.Sum256([]byte(key))
		digestText := hex.EncodeToString(digest[:])
		priorKey.KeySHA256 = &digestText
	}
	return priorKey
}

func nativeReportIdentityMetrics(plan reviewplan.Plan) reportidentitysnapshot.NativeMetrics {
	metrics := reportidentitysnapshot.NativeMetrics{
		RunPlanningWallMS: cloneInt64(plan.Summary.Run.WallDurationMS),
	}
	for _, workstream := range plan.Summary.Run.Workstreams {
		if workstream.Name != orchestratorRollupStage {
			continue
		}
		metrics.RollupPresent = true
		metrics.RollupModel = workstream.Model
		metrics.RollupDurationMS = cloneInt64(workstream.DurationMS)
		metrics.RollupTokensIn = int64FromInt(workstream.TokensIn)
		metrics.RollupTokensOut = int64FromInt(workstream.TokensOut)
		metrics.RollupCostUSD = cloneFloat64(workstream.CostUSD)
		metrics.RollupCostEstimated = workstream.CostEstimated
		metrics.RollupCostEstimateBasis = workstream.CostEstimateBasis
		break
	}
	return metrics
}

func cloneInt64(value *int64) *int64 {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func int64FromInt(value *int) *int64 {
	if value == nil {
		return nil
	}
	cloned := int64(*value)
	return &cloned
}

func cloneFloat64(value *float64) *float64 {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func (opts Options) buildRunSummary(req Request, inputs planRunInputs) (reviewplan.RunSummary, map[review.FindingID]string) {
	if !inputs.hasRun {
		return reviewplan.RunSummary{}, nil
	}
	reviewerByAgent := map[string][]sessionDraft{}
	agentByRow := map[string]string{}
	for _, draft := range inputs.reviewers {
		if draft.AgentID == nil {
			continue
		}
		reviewerByAgent[*draft.AgentID] = append(reviewerByAgent[*draft.AgentID], draft)
		agentByRow[draft.RowID] = *draft.AgentID
	}

	workstreams := make([]reviewplan.WorkstreamUsage, 0, len(inputs.reviewers)+2)
	if sessionDraftExecuted(inputs.selection) {
		workstreams = append(workstreams, opts.workstreamUsage(orchestratorSelectionStage, inputs.selection))
	}
	selectedIDs := make([]string, 0, len(inputs.selectedAgents))
	for _, selected := range inputs.selectedAgents {
		selectedIDs = append(selectedIDs, selected.AgentID)
		if drafts := reviewerByAgent[selected.AgentID]; slices.ContainsFunc(drafts, sessionDraftExecuted) {
			workstreams = append(workstreams, opts.workstreamUsageFromTotals(selected.AgentID, combineReviewerWorkstreamTotals(drafts)))
		}
	}
	if sessionDraftExecuted(inputs.rollup) {
		workstreams = append(workstreams, opts.workstreamUsage(orchestratorRollupStage, inputs.rollup))
	}

	wallMS := opts.now().Sub(inputs.startedAt).Milliseconds()
	summary := reviewplan.RunSummary{
		ToolVersion:            req.ToolVersion,
		Adapter:                runAdapter(inputs),
		Model:                  sharedWorkstreamModel(workstreams),
		PostingIdentity:        runlifecycle.PostingKey(req.PostingIdentity),
		SelectedReviewers:      selectedIDs,
		ReviewerFailures:       reviewerFailureSummaries(inputs.reviewerFailures),
		ThreadAnalysisFailures: threadFailureSummaries(inputs.threadFailures),
		ReviewerCoverage:       inputs.reviewerCoverage,
		WallDurationMS:         &wallMS,
		Workstreams:            workstreams,
	}

	findingReviewers := make(map[review.FindingID]string, len(inputs.findingSessions))
	for id, rowID := range inputs.findingSessions {
		if agentID, ok := agentByRow[rowID]; ok {
			findingReviewers[id] = agentID
		}
	}
	return summary, findingReviewers
}

// workstreamTotals is the usage a workstream reports. A reviewer's totals span
// several provider sessions, so they are deliberately not a sessionDraft: there
// is no single session they could be written back to.
type workstreamTotals struct {
	requestHistories    []*llm.RequestCostEvidence
	blockLegacyEstimate bool
	unknownRequestCost  bool
	model               string
	usage               llm.Usage
	durationMS          int64
	startedAt           time.Time
	completedAt         time.Time
}

func draftWorkstreamTotals(draft sessionDraft) workstreamTotals {
	return workstreamTotals{
		requestHistories:    []*llm.RequestCostEvidence{llm.CloneRequestCostEvidence(draft.Response.RequestCostEvidence)},
		blockLegacyEstimate: draft.Adapter == "openai_api" || draft.Adapter == "codex_cli" || draft.Response.RequestCostEvidence != nil,
		unknownRequestCost:  draft.Adapter == "openai_api" || draft.Response.RequestCostEvidence != nil,
		model:               draft.Model,
		usage:               draft.Response.Usage,
		durationMS:          draft.Response.DurationMS,
		startedAt:           draft.StartedAt,
		completedAt:         draft.CompletedAt,
	}
}

func combineReviewerWorkstreamTotals(drafts []sessionDraft) workstreamTotals {
	if len(drafts) == 0 {
		return workstreamTotals{}
	}
	combined := workstreamTotals{model: drafts[0].Model}
	combined.usage = llm.Usage{
		TokensIn:      sumReviewerSessionInts(drafts, func(draft sessionDraft) *int { return draft.Response.Usage.TokensIn }),
		TokensOut:     sumReviewerSessionInts(drafts, func(draft sessionDraft) *int { return draft.Response.Usage.TokensOut }),
		CacheRead:     sumReviewerSessionInts(drafts, func(draft sessionDraft) *int { return draft.Response.Usage.CacheRead }),
		CacheCreate:   sumReviewerSessionInts(drafts, func(draft sessionDraft) *int { return draft.Response.Usage.CacheCreate }),
		CacheCreate5m: sumReviewerSessionInts(drafts, func(draft sessionDraft) *int { return draft.Response.Usage.CacheCreate5m }),
		CacheCreate1h: sumReviewerSessionInts(drafts, func(draft sessionDraft) *int { return draft.Response.Usage.CacheCreate1h }),
		CostUSD:       sumReviewerSessionFloats(drafts, func(draft sessionDraft) *float64 { return draft.Response.Usage.CostUSD }),
	}
	allFast := true
	allStandard := true
	anySpeed := false
	for _, draft := range drafts {
		provenance := draftWorkstreamTotals(draft)
		combined.requestHistories = append(combined.requestHistories, provenance.requestHistories...)
		combined.blockLegacyEstimate = combined.blockLegacyEstimate || provenance.blockLegacyEstimate
		combined.unknownRequestCost = combined.unknownRequestCost || provenance.unknownRequestCost
		combined.durationMS += draft.Response.DurationMS
		if combined.startedAt.IsZero() || !draft.StartedAt.IsZero() && draft.StartedAt.Before(combined.startedAt) {
			combined.startedAt = draft.StartedAt
		}
		if draft.CompletedAt.After(combined.completedAt) {
			combined.completedAt = draft.CompletedAt
		}
		// A draft that reports no speed does not contradict one that does.
		if speed := draft.Response.Usage.Speed; speed != "" {
			anySpeed = true
			allFast = allFast && speed == "fast"
			allStandard = allStandard && speed == "standard"
		}
	}
	switch {
	case anySpeed && allFast:
		combined.usage.Speed = "fast"
	case anySpeed && allStandard:
		combined.usage.Speed = "standard"
	default:
		combined.usage.Speed = "unknown"
	}
	return combined
}

// A draft missing a metric contributes nothing to it; only a metric no draft
// reports at all is absent.
func sumReviewerSessionInts(drafts []sessionDraft, value func(sessionDraft) *int) *int {
	total := 0
	reported := false
	for _, draft := range drafts {
		current := value(draft)
		if current == nil {
			continue
		}
		total += *current
		reported = true
	}
	if !reported {
		return nil
	}
	return &total
}

func sumReviewerSessionFloats(drafts []sessionDraft, value func(sessionDraft) *float64) *float64 {
	total := 0.0
	reported := false
	for _, draft := range drafts {
		current := value(draft)
		if current == nil {
			continue
		}
		total += *current
		reported = true
	}
	if !reported {
		return nil
	}
	return &total
}

// sessionDraftExecuted distinguishes a phase that ran (or loaded durable
// telemetry) from the zero draft left by a reused cohort that skipped it.
func sessionDraftExecuted(draft sessionDraft) bool {
	return strings.TrimSpace(draft.Adapter) != "" ||
		strings.TrimSpace(draft.ProviderSessionID) != "" ||
		strings.TrimSpace(draft.ProviderReportedSessionID) != "" ||
		!draft.StartedAt.IsZero() || !draft.CompletedAt.IsZero() ||
		draft.Response.DurationMS != 0 || draft.Response.Usage.TokensIn != nil ||
		draft.Response.Usage.TokensOut != nil || draft.Response.Usage.CacheRead != nil ||
		draft.Response.Usage.CacheCreate != nil || draft.Response.Usage.CostUSD != nil
}

// runAdapter recovers the adapter from an executed phase when selection was
// skipped during cohort reuse.
func runAdapter(inputs planRunInputs) string {
	if adapter := strings.TrimSpace(inputs.selection.Adapter); adapter != "" {
		return adapter
	}
	for _, draft := range inputs.reviewers {
		if adapter := strings.TrimSpace(draft.Adapter); adapter != "" {
			return adapter
		}
	}
	return strings.TrimSpace(inputs.rollup.Adapter)
}

func threadFailureSummaries(failures []threadanalysis.Failure) []reviewplan.ThreadAnalysisFailureSummary {
	out := make([]reviewplan.ThreadAnalysisFailureSummary, 0, len(failures))
	for _, failure := range failures {
		out = append(out, reviewplan.ThreadAnalysisFailureSummary{ThreadID: failure.ThreadID, Error: failure.Error})
	}
	return out
}

func reviewerFailureSummaries(failures []ReviewerFailure) []reviewplan.ReviewerFailureSummary {
	out := make([]reviewplan.ReviewerFailureSummary, 0, len(failures))
	for _, failure := range failures {
		out = append(out, reviewplan.ReviewerFailureSummary{
			AgentID: failure.AgentID,
			Error:   failure.Error,
		})
	}
	return out
}

// reviewerToolEvidenceForcesIncomplete reports whether reported tool evidence denies a reviewer complete coverage.
func reviewerToolEvidenceForcesIncomplete(evidence *llm.ReviewerToolEvidence) bool {
	return evidence != nil && evidence.DiffStatus != llm.DiffToolStatusSucceeded
}

func reviewerToolEvidenceByAgent(sessions []sessionDraft) map[string]*llm.ReviewerToolEvidence {
	out := make(map[string]*llm.ReviewerToolEvidence, len(sessions))
	for _, session := range sessions {
		if session.AgentID == nil || session.Response.ReviewerToolEvidence == nil {
			continue
		}
		out[*session.AgentID] = mergeReviewerToolEvidence(out[*session.AgentID], session.Response.ReviewerToolEvidence)
	}
	return out
}

func mergeReviewerToolEvidence(current, next *llm.ReviewerToolEvidence) *llm.ReviewerToolEvidence {
	// An agent can have multiple invocations. Only the worst diff status
	// aggregates across them. Each trace stays with its original response.
	worst := current
	if worst == nil || (next != nil && reviewerToolEvidenceRank(next.DiffStatus) > reviewerToolEvidenceRank(worst.DiffStatus)) {
		worst = next
	}
	if worst == nil {
		return nil
	}
	return &llm.ReviewerToolEvidence{DiffStatus: worst.DiffStatus, DiffDiagnostic: worst.DiffDiagnostic}
}

func reviewerToolEvidenceRank(status llm.DiffToolStatus) int {
	switch status {
	case llm.DiffToolStatusSucceeded:
		return 1
	case llm.DiffToolStatusNotInvoked:
		return 2
	case llm.DiffToolStatusIncomplete:
		return 3
	case llm.DiffToolStatusFailed:
		return 4
	default:
		return 5
	}
}

// generatedLockfiles are dependency lockfiles: machine-written by a package
// manager and reviewed (if at all) through the manifest change that produced
// them, never line by line. A reviewer that skips one is behaving correctly, so
// they are excluded from the coverage universe — otherwise a skipped lockfile
// marks the reviewer incomplete_skipped and blocks approval on an otherwise
// clean review. (A real PR stalled exactly this way: a Cargo.lock churned by a
// dependency bump was the only file left "unreviewed".)
var generatedLockfiles = map[string]bool{
	"Cargo.lock":          true,
	"package-lock.json":   true,
	"npm-shrinkwrap.json": true,
	"yarn.lock":           true,
	"pnpm-lock.yaml":      true,
	"bun.lock":            true,
	"bun.lockb":           true,
	"go.sum":              true,
	"Gemfile.lock":        true,
	"poetry.lock":         true,
	"Pipfile.lock":        true,
	"composer.lock":       true,
	"Podfile.lock":        true,
	"flake.lock":          true,
	"mix.lock":            true,
	"packages.lock.json":  true,
}

// isGeneratedLockfile reports whether path is a dependency lockfile a reviewer
// is not expected to read line by line.
func isGeneratedLockfile(path string) bool {
	return generatedLockfiles[filepath.Base(path)]
}

// filterReviewableFiles drops generated lockfiles from a file list so they do
// not become a coverage obligation.
func filterReviewableFiles(files []string) []string {
	out := make([]string, 0, len(files))
	for _, file := range files {
		if isGeneratedLockfile(file) {
			continue
		}
		out = append(out, file)
	}
	return out
}

// contentlessPatchPaths returns the set of changed paths with no content at
// head for a reviewer to inspect: files removed by the diff, and files the diff
// adds empty. They are exempt from coverage accounting just like a generated
// lockfile; otherwise a skipped deletion marks the reviewer incomplete_skipped,
// and an empty file no reviewer is selected for is incomplete_unassigned, each
// blocking approval on an otherwise clean review.
func contentlessPatchPaths(patches []FilePatch) map[string]bool {
	var contentless map[string]bool
	for _, patch := range patches {
		if patch.Deleted || (patch.Added && !patch.Binary && len(patch.Hunks) == 0) {
			if contentless == nil {
				contentless = map[string]bool{}
			}
			contentless[patch.Path] = true
		}
	}
	return contentless
}

// renamedPatchOldPaths returns the pre-rename paths still present in the diff.
// They are not reviewer obligations, but an orchestrator may cite one because
// the "rename from" header is visible in the dossier diff.
func renamedPatchOldPaths(patches []FilePatch) []string {
	paths := make([]string, 0, len(patches))
	for _, patch := range patches {
		if patch.Deleted || patch.OldPath == "" || patch.OldPath == patch.Path {
			continue
		}
		paths = append(paths, patch.OldPath)
	}
	sort.Strings(paths)
	return paths
}

// mentionableExtraPaths returns paths a model may cite but is never assigned:
// contentless files and the pre-rename sources still visible in the diff.
func mentionableExtraPaths(patches []FilePatch) []string {
	contentless := contentlessPatchPaths(patches)
	seen := make(map[string]bool, len(contentless))
	paths := make([]string, 0, len(patches))
	for path := range contentless {
		seen[path] = true
		paths = append(paths, path)
	}
	for _, path := range renamedPatchOldPaths(patches) {
		if seen[path] {
			continue
		}
		seen[path] = true
		paths = append(paths, path)
	}
	sort.Strings(paths)
	return paths
}

// reviewablePatchPaths returns changed paths that a reviewer can inspect at
// the head. Deleted and empty added paths remain in ParsedDiff and the dossier,
// but are not a coverage obligation. reviewerAssignmentPaths assigns them when
// a change has nothing else to review.
func reviewablePatchPaths(patches []FilePatch) []string {
	return excludeFiles(patchPaths(patches), contentlessPatchPaths(patches))
}

// excludeFiles returns values with any member of exclude removed, preserving order.
func excludeFiles(values []string, exclude map[string]bool) []string {
	if len(exclude) == 0 {
		return values
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		if !exclude[value] {
			out = append(out, value)
		}
	}
	return out
}

func filterAssignmentFiles(files, changedFiles []string) []string {
	changed := stringSet(changedFiles)
	var filtered []string
	for _, file := range files {
		if changed[file] && !slices.Contains(filtered, file) {
			filtered = append(filtered, file)
		}
	}
	return copySortedStrings(filtered)
}

func filterSelectedReviewerAssignment(selected llm.SelectedAgent, changedFiles []string) llm.SelectedAgent {
	selected.Files = filterAssignmentFiles(selected.Files, changedFiles)
	selected.AllowedFiles = filterAssignmentFiles(selected.AllowedFiles, changedFiles)
	return selected
}

// filterSelectedReviewerAssignments removes contentless paths from explicit
// assignments and drops a selected reviewer whose only assignment was
// contentless. Broad selections remain broad when reviewable paths exist.
func filterSelectedReviewerAssignments(selection llm.Selection, changedFiles []string) llm.Selection {
	filtered := selection
	filtered.SelectedAgents = nil
	if len(changedFiles) == 0 {
		return filtered
	}
	for _, selected := range selection.SelectedAgents {
		hadExplicitAssignment := len(selected.Files) > 0 || len(selected.AllowedFiles) > 0
		selected = filterSelectedReviewerAssignment(selected, changedFiles)
		if hadExplicitAssignment && len(selected.Files) == 0 && len(selected.AllowedFiles) == 0 {
			continue
		}
		filtered.SelectedAgents = append(filtered.SelectedAgents, selected)
	}
	return filtered
}

func buildReviewerCoverage(selected []llm.SelectedAgent, results []llm.Findings, failures []ReviewerFailure, changedFiles []string, contentless map[string]bool, toolEvidence ...map[string]*llm.ReviewerToolEvidence) []reviewplan.ReviewerCoverageSummary {
	return buildReviewerCoverageWithRelocations(selected, results, failures, changedFiles, contentless, toolEvidence...)
}

func buildReviewerCoverageWithRelocations(selected []llm.SelectedAgent, results []llm.Findings, failures []ReviewerFailure, changedFiles []string, contentless map[string]bool, toolEvidence ...map[string]*llm.ReviewerToolEvidence) []reviewplan.ReviewerCoverageSummary {
	if len(selected) == 0 && len(changedFiles) == 0 {
		return nil
	}
	allChanged := copySortedStrings(changedFiles)
	// Generated lockfiles and contentless files (deleted, or added empty) are not
	// a review obligation: exclude them so neither a reviewer that skips one nor
	// an unassigned one blocks approval.
	changedFiles = excludeFiles(filterReviewableFiles(changedFiles), contentless)
	resultByAgent := make(map[string]llm.Findings, len(results))
	for _, result := range results {
		resultByAgent[result.AgentID] = result
	}
	failureByAgent := make(map[string]ReviewerFailure, len(failures))
	for _, failure := range failures {
		failureByAgent[failure.AgentID] = failure
	}
	assigned := map[string]bool{}
	out := make([]reviewplan.ReviewerCoverageSummary, 0, len(selected)+1)
	for _, agent := range selected {
		// A lockfile or contentless file explicitly assigned to an agent is
		// exempt too — the scope is what the reviewer is held to, and neither is
		// reviewable content at head.
		scope := excludeFiles(filterReviewableFiles(reviewerAssignmentScope(agent, changedFiles)), contentless)
		for _, file := range scope {
			assigned[file] = true
		}
		entry := reviewplan.ReviewerCoverageSummary{
			AgentID: agent.AgentID,
			Scope:   scope,
		}
		result, hasResult := resultByAgent[agent.AgentID]
		if hasResult {
			// Draw both scope and coverage rows from the same lockfile-exempt set,
			// so a reviewer that did read a lockfile doesn't emit an inspected file
			// outside its scope.
			entry.InspectedFiles = filterReviewableFiles(copySortedStrings(result.InspectedFiles))
			entry.ContextFiles = copySortedStrings(result.ContextFiles)
			entry.RelocationReviewedFiles = sortedIntersection(result.RelocationReviewedFiles, scope)
			entry.SkippedFiles = sortedIntersection(result.SkippedFiles, scope)
			entry.Constraints = copySortedStrings(result.Constraints)
			if result.RelocationDiagnostic != "" {
				entry.Constraints = appendUniqueStrings(entry.Constraints, result.RelocationDiagnostic)
			}
		}
		if failure, ok := failureByAgent[agent.AgentID]; ok {
			// A reviewer that failed only its coverage repair keeps what the primary pass proved.
			entry.Status = reviewerCoverageIncompleteFailed
			entry.Diagnostic = failure.Error
			out = append(out, entry)
			continue
		}
		if !hasResult {
			entry.Status = reviewerCoverageIncompleteFailed
			entry.Diagnostic = "reviewer result was not recorded"
			out = append(out, entry)
			continue
		}
		if evidence := reviewerToolEvidenceForAgent(toolEvidence, agent.AgentID); reviewerToolEvidenceForcesIncomplete(evidence) {
			entry.RelocationReviewedFiles = nil
			entry.MissingFiles = coverageMissingFiles(scope, entry.InspectedFiles, entry.SkippedFiles)
			entry.Status = reviewerCoverageIncompleteTool
			entry.Diagnostic = reviewerToolDiagnostic(evidence, "")
			out = append(out, entry)
			continue
		}
		missing := coverageMissingFiles(scope, entry.InspectedFiles, entry.SkippedFiles, entry.RelocationReviewedFiles)
		entry.MissingFiles = missing
		switch {
		case len(entry.SkippedFiles) > 0 || len(missing) > 0:
			entry.Status = reviewerCoverageIncompleteSkipped
			entry.Diagnostic = "assigned review coverage remains unresolved"
		case len(agent.AllowedFiles) > 0:
			entry.Status = reviewerCoverageCompleteConstrained
		default:
			entry.Status = reviewerCoverageCompleteBroad
		}
		out = append(out, entry)
	}
	var unassigned []string
	for _, file := range changedFiles {
		if !assigned[file] {
			unassigned = append(unassigned, file)
		}
	}
	if len(unassigned) > 0 {
		out = append(out, reviewplan.ReviewerCoverageSummary{
			AgentID:      "unassigned",
			Status:       reviewerCoverageIncompleteUnassigned,
			SkippedFiles: copySortedStrings(unassigned),
			Diagnostic:   "changed files were not assigned to a selected reviewer",
		})
	}
	if len(out) == 0 && len(allChanged) > 0 {
		// Every changed file was exempt and no reviewer ran. Exempt files carry
		// no coverage obligation, but an approval still claims the change was
		// reviewed, so the review is incomplete.
		out = append(out, reviewplan.ReviewerCoverageSummary{
			AgentID:      "unassigned",
			Status:       reviewerCoverageIncompleteUnassigned,
			SkippedFiles: allChanged,
			Diagnostic:   "no reviewer ran for this change",
		})
	}
	return out
}

func reviewerToolEvidenceForAgent(evidenceMaps []map[string]*llm.ReviewerToolEvidence, agentID string) *llm.ReviewerToolEvidence {
	if len(evidenceMaps) == 0 {
		return nil
	}
	return evidenceMaps[0][agentID]
}

// reviewerAssignmentScope is the coverage expectation: selected or allowed files
// define the work the reviewer was asked to cover.
func reviewerAssignmentScope(agent llm.SelectedAgent, changedFiles []string) []string {
	if len(agent.AllowedFiles) > 0 {
		return copySortedStrings(agent.AllowedFiles)
	}
	if len(agent.Files) > 0 {
		return copySortedStrings(agent.Files)
	}
	return copySortedStrings(changedFiles)
}

func coverageMissingFiles(scope, inspected, skipped []string, relocationReviewed ...[]string) []string {
	covered := stringSet(inspected)
	explicitlySkipped := stringSet(skipped)
	for _, files := range relocationReviewed {
		for _, file := range files {
			if !explicitlySkipped[file] {
				covered[file] = true
			}
		}
	}
	var missing []string
	for _, file := range scope {
		if !covered[file] {
			missing = append(missing, file)
		}
	}
	return copySortedStrings(missing)
}

func sortedIntersection(values, scope []string) []string {
	inScope := stringSet(scope)
	var out []string
	for _, value := range values {
		if inScope[value] {
			out = append(out, value)
		}
	}
	return copySortedStrings(out)
}

func stringSet(values []string) map[string]bool {
	return setBy(values, func(value string) string { return value })
}

func setBy[T any](values []T, key func(T) string) map[string]bool {
	out := make(map[string]bool, len(values))
	for _, value := range values {
		out[key(value)] = true
	}
	return out
}

func copySortedStrings(values []string) []string {
	out := append([]string(nil), values...)
	sort.Strings(out)
	return out
}

// Orchestrator stage names share a stable prefix so the headline model filter
// can exclude them; deriving the stage names from the prefix keeps the filter
// and the names from diverging.
const (
	orchestratorWorkstreamPrefix = "orchestrator-"
	orchestratorSelectionStage   = orchestratorWorkstreamPrefix + "selection"
	orchestratorRollupStage      = orchestratorWorkstreamPrefix + "rollup"
)

// sharedWorkstreamModel reports the run's headline model. It reflects the model
// the reviewer agents ran on, excluding the orchestrator selection/rollup stages
// — those run on a cheaper baseline tier, so including them would blank the
// headline on every mixed-tier run (e.g. Sonnet orchestrators + Opus reviewers).
// Distinct reviewer models are comma-joined in first-seen order; if no reviewer
// reported a model, it falls back to any reported model, else "".
func sharedWorkstreamModel(workstreams []reviewplan.WorkstreamUsage) string {
	reviewer := distinctWorkstreamModels(workstreams, true)
	if len(reviewer) > 0 {
		return strings.Join(reviewer, ", ")
	}
	return strings.Join(distinctWorkstreamModels(workstreams, false), ", ")
}

// distinctWorkstreamModels returns the distinct non-empty models in first-seen
// order. When reviewersOnly is set, orchestrator stages are excluded.
func distinctWorkstreamModels(workstreams []reviewplan.WorkstreamUsage, reviewersOnly bool) []string {
	seen := map[string]bool{}
	var out []string
	for _, workstream := range workstreams {
		if workstream.Model == "" {
			continue
		}
		if reviewersOnly && strings.HasPrefix(workstream.Name, orchestratorWorkstreamPrefix) {
			continue
		}
		if seen[workstream.Model] {
			continue
		}
		seen[workstream.Model] = true
		out = append(out, workstream.Model)
	}
	return out
}

func workstreamUsage(name string, draft sessionDraft) reviewplan.WorkstreamUsage {
	return workstreamUsageFromTotals(name, draftWorkstreamTotals(draft))
}

func workstreamUsageFromTotals(name string, totals workstreamTotals) reviewplan.WorkstreamUsage {
	return workstreamUsageFromTotalsForCatalog(name, totals, nil)
}

func (opts Options) workstreamUsage(name string, draft sessionDraft) reviewplan.WorkstreamUsage {
	return workstreamUsageFromTotalsForCatalog(name, draftWorkstreamTotals(draft), opts.Catalog)
}

func (opts Options) workstreamUsageFromTotals(name string, totals workstreamTotals) reviewplan.WorkstreamUsage {
	return workstreamUsageFromTotalsForCatalog(name, totals, opts.Catalog)
}

func workstreamUsageFromTotalsForCatalog(name string, totals workstreamTotals, catalog *modelcatalog.Catalog) reviewplan.WorkstreamUsage {
	usage := totals.usage
	workstream := reviewplan.WorkstreamUsage{
		Name:          name,
		Model:         totals.model,
		TokensIn:      usage.TokensIn,
		TokensOut:     usage.TokensOut,
		CacheRead:     usage.CacheRead,
		CacheCreate:   usage.CacheCreate,
		CacheCreate5m: usage.CacheCreate5m,
		CacheCreate1h: usage.CacheCreate1h,
		CostUSD:       usage.CostUSD,
	}
	// Collection-only: direct OpenAI history and legacy totals remain unpriced.
	// A custom all-band price row cannot bypass request evidence gates. Codex
	// retains reported costs but cannot borrow a direct-API estimate.
	if totals.unknownRequestCost {
		workstream.CostUSD = nil
	}
	// When the adapter reports no cost (e.g. subscription auth), estimate it from
	// tokens at public list prices — only for models the price table knows, so an
	// agent's unpriced model leaves cost unavailable rather than wrong.
	if workstream.CostUSD == nil && !totals.blockLegacyEstimate {
		priceUsage := pricing.Usage{
			TokensIn: usage.TokensIn, TokensOut: usage.TokensOut, CacheRead: usage.CacheRead,
			CacheCreate5m: usage.CacheCreate5m, CacheCreate1h: usage.CacheCreate1h,
			CacheCreateTotal: usage.CacheCreate, Speed: usage.Speed,
		}
		var est float64
		var ok bool
		if catalog == nil {
			est, ok = pricing.EstimateUsageUSD(totals.model, priceUsage)
		} else {
			est, ok = pricing.EstimateUsageUSDFor(catalog, totals.model, priceUsage)
		}
		if ok {
			workstream.CostUSD = &est
			workstream.CostEstimated = true
			workstream.CostEstimateBasis = pricing.EstimateBasis(catalog)
			if catalog == nil {
				workstream.CostEstimateBasis = pricing.TableVersion
			}
		}
	}
	// Zero means the adapter never reported a duration; fall back to the
	// pipeline's own start/complete clock for the workstream, and render
	// unavailable (not 0s) when neither source has data.
	switch {
	case totals.durationMS > 0:
		duration := totals.durationMS
		workstream.DurationMS = &duration
	case !totals.startedAt.IsZero() && totals.completedAt.After(totals.startedAt):
		duration := totals.completedAt.Sub(totals.startedAt).Milliseconds()
		workstream.DurationMS = &duration
	}
	return workstream
}

func (opts Options) buildPlan(req Request, pr gitprovider.PR, postMode reviewplan.PostMode, caps reviewplan.ProviderCaps, diff reviewplan.Diff, findings []review.Finding, rollup review.Rollup, threadActions []review.ThreadAction, noDiff bool, agentDefsChanged bool, runInputs planRunInputs) (reviewplan.Plan, error) {
	runSummary, findingReviewers := opts.buildRunSummary(req, runInputs)
	plan, err := reviewplan.Build(reviewplan.Request{
		PostMode:                      postMode,
		Preflight:                     req.Preflight,
		ProviderCaps:                  caps,
		Diff:                          diff,
		Findings:                      findings,
		Rollup:                        rollup,
		ThreadActions:                 threadActions,
		ThreadResponses:               append([]review.ThreadResponseAction(nil), runInputs.threadResponses...),
		ExistingThreads:               existingFindingThreads(runInputs.threadContext),
		AwaitingThreads:               awaitingFindingThreads(runInputs.threadContext),
		RepoGuidanceUnavailable:       dossier.RepoGuidanceUnavailableReason(runInputs.repoSources) != "",
		RepoGuidanceUnavailableReason: dossier.RepoGuidanceUnavailableReason(runInputs.repoSources),
		EventOptions: reviewplan.EventOptions{
			MajorEventRequestsChanges: req.MajorRequestChanges,
			PostingIdentityIsPRAuthor: sameIdentity(pr.Author, req.PostingIdentity),
			AllowSelfApprove:          req.AllowSelfApprove || req.Profile.ReviewPolicy.AllowSelfApprove,
		},
		NoDiff:                  noDiff,
		Profile:                 req.ProfileName,
		PostingIdentity:         runlifecycle.PostingKey(req.PostingIdentity),
		HeadSHA:                 pr.Head.SHA,
		AgentDefinitionsChanged: agentDefsChanged,
		RunSummary:              runSummary,
		FindingReviewers:        findingReviewers,
		Now:                     opts.now,
		NewActionID:             opts.newActionID,
	})
	if err != nil {
		return reviewplan.Plan{}, Failure(FailureTerminal, err)
	}
	return plan, nil
}

func (opts Options) emitWarning(warning string) {
	if opts.Warnings == nil || strings.TrimSpace(warning) == "" {
		return
	}
	_, _ = fmt.Fprintln(opts.Warnings, warning)
}

// removeWorkbench deletes the run workbench only after a successful run, and
// never fails the run: a removal error is surfaced as a warning.
func (opts Options) removeWorkbench(artifacts ArtifactPaths) {
	if err := RemoveWorkbench(artifacts.Dir, opts.KeepWorkbench); err != nil {
		opts.emitWarning(fmt.Sprintf("failed to remove workbench at %s: %v", artifacts.WorkbenchDir, err))
	}
}

// RemoveWorkbench deletes the workbench tree owned by a run artifact directory.
// Callers invoke it only after a successful terminal outcome, and it is a no-op
// for an empty artifact directory; keepWorkbench opts the run out of removal.
func RemoveWorkbench(artifactDir string, keepWorkbench bool) error {
	if keepWorkbench || strings.TrimSpace(artifactDir) == "" {
		return nil
	}
	paths := ArtifactPathsFromDir(artifactDir)
	// The workbench checkout lives in the flat workspaces root, outside
	// WorkbenchDir, so it is removed on its own.
	if workspace := paths.WorkbenchWorkspace(); workspace != "" {
		if err := os.RemoveAll(workspace); err != nil {
			return err
		}
	}
	return os.RemoveAll(paths.WorkbenchDir)
}

// tryPruneRetention runs automatic retention through the guarded entry
// point, which owns the skip-on-contention and degrade-with-warning policy;
// a non-nil error means the retention pass itself failed.
func tryPruneRetention(ctx context.Context, opts Options) error {
	if opts.RetentionManualOnly {
		return nil
	}
	_, err := datalifecycle.PruneGuarded(ctx, datalifecycle.Options{
		Layout: opts.Layout,
		Store:  opts.Store,
		Now:    opts.Now,
	}, datalifecycle.PruneOptions{Retention: opts.Retention}, opts.emitWarning)
	return err
}

func ledgerFinding(runID, sessionRowID string, finding reviewplan.AnchoredFinding) ledger.Finding {
	out := ledger.Finding{
		FindingID:    finding.FindingID,
		RunID:        runID,
		SessionRowID: sessionRowID,
		Severity:     finding.Severity,
		FilePath:     finding.FilePath,
		Anchoring:    finding.Anchoring,
		Body:         finding.Body,
	}
	if finding.Side != nil {
		side := *finding.Side
		out.Side = &side
	}
	if finding.Line != nil {
		line := int64(*finding.Line)
		out.Line = &line
	}
	if finding.DiffPosition != nil {
		diffPosition := int64(*finding.DiffPosition)
		out.DiffPosition = &diffPosition
	}
	return out
}

func validate(opts Options, req Request) error {
	if err := validateCommonOptions(opts); err != nil {
		return err
	}
	if opts.Store == nil {
		return fmt.Errorf("pipeline: store is required")
	}
	if strings.TrimSpace(opts.Layout.DataRoot) == "" {
		return fmt.Errorf("pipeline: data root is required")
	}
	if err := validateRequestCore(req.PRRef, req.ProfileName, req.ReviewBaseSHA, req.ReviewHeadSHA); err != nil {
		return err
	}
	if strings.TrimSpace(req.PRURL) == "" {
		return fmt.Errorf("pipeline: PR URL is required")
	}
	if req.WithoutDiscussion && (strings.TrimSpace(req.ReviewBaseSHA) == "" || strings.TrimSpace(req.ReviewHeadSHA) == "") {
		return fmt.Errorf("pipeline: review without discussion requires pinned review base and head SHAs")
	}
	if strings.TrimSpace(runlifecycle.PostingKey(req.PostingIdentity)) == "" {
		return fmt.Errorf("pipeline: posting identity is required")
	}
	return nil
}

func validateSelectionOnly(opts Options, req SelectionRequest) error {
	if err := validateCommonOptions(opts); err != nil {
		return err
	}
	if err := validateRequestCore(req.PRRef, req.ProfileName, req.ReviewBaseSHA, req.ReviewHeadSHA); err != nil {
		return err
	}
	if strings.TrimSpace(req.ArtifactDir) == "" {
		return fmt.Errorf("pipeline: selection artifact dir is required")
	}
	if strings.TrimSpace(runlifecycle.PostingKey(req.PostingIdentity)) == "" {
		return fmt.Errorf("pipeline: selection posting identity is required")
	}
	return nil
}

func validateCommonOptions(opts Options) error {
	if opts.Provider == nil {
		return fmt.Errorf("pipeline: provider is required")
	}
	if opts.Adapter == nil {
		return fmt.Errorf("pipeline: adapter is required")
	}
	return nil
}

func validateRequestCore(ref gitprovider.PRRef, profileName, reviewBaseSHA, reviewHeadSHA string) error {
	if err := ref.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(profileName) == "" {
		return fmt.Errorf("pipeline: profile is required")
	}
	if err := validateReviewSHAs(reviewBaseSHA, reviewHeadSHA); err != nil {
		return err
	}
	return nil
}

var reviewSHAPattern = regexp.MustCompile(`^[0-9a-fA-F]{7,64}$`)

func validateReviewSHAs(baseSHA, headSHA string) error {
	baseSHA = strings.TrimSpace(baseSHA)
	headSHA = strings.TrimSpace(headSHA)
	if baseSHA == "" && headSHA == "" {
		return nil
	}
	if baseSHA == "" || headSHA == "" {
		return fmt.Errorf("pipeline: review base and head SHAs must be set together")
	}
	if !reviewSHAPattern.MatchString(baseSHA) {
		return fmt.Errorf("pipeline: review base SHA must be a 7-64 character hex SHA")
	}
	if !reviewSHAPattern.MatchString(headSHA) {
		return fmt.Errorf("pipeline: review head SHA must be a 7-64 character hex SHA")
	}
	return nil
}

func validateRepositoryBinding(ref gitprovider.PRRef, configuredHost string, pr gitprovider.PR) error {
	if !strings.EqualFold(strings.TrimSpace(configuredHost), strings.TrimSpace(ref.Host)) {
		return fmt.Errorf("pipeline: configured git host %q does not match PR host %q", configuredHost, ref.Host)
	}
	if !strings.EqualFold(pr.Ref.Host, ref.Host) || !strings.EqualFold(pr.Ref.Owner, ref.Owner) || !strings.EqualFold(pr.Ref.Repo, ref.Repo) || pr.Ref.Number != ref.Number {
		return fmt.Errorf("pipeline: fetched PR identity does not match requested PR %s/%s#%d on %s", ref.Owner, ref.Repo, ref.Number, ref.Host)
	}
	if !strings.EqualFold(pr.Base.Host, ref.Host) || !strings.EqualFold(pr.Base.Owner, ref.Owner) || !strings.EqualFold(pr.Base.Repo, ref.Repo) {
		return fmt.Errorf("pipeline: PR base repository does not match requested repository %s/%s on %s", ref.Owner, ref.Repo, ref.Host)
	}
	if !strings.EqualFold(pr.Head.Host, ref.Host) {
		return fmt.Errorf("pipeline: cross-host PR head %s/%s on %s is unsupported", pr.Head.Owner, pr.Head.Repo, pr.Head.Host)
	}
	return nil
}

// ArtifactPathsForRun returns the artifact paths for a generated run ID.
func ArtifactPathsForRun(layout statepaths.Layout, ref gitprovider.PRRef, pr gitprovider.PR, profile, postingIdentity, runID string) (ArtifactPaths, error) {
	return runartifact.ForRun(layout, ref, pr, profile, postingIdentity, runID)
}

// ArtifactPathsFromDir returns the artifact path set rooted at dir.
func ArtifactPathsFromDir(dir string) ArtifactPaths {
	return runartifact.FromDir(dir)
}

// HasLLMTaskMetadata reports whether an artifact directory contains at least
// one completed task metadata file. Metadata is written last, so its presence is
// the durable boundary for safe task resume.
func HasLLMTaskMetadata(artifactDir string) (bool, error) {
	paths := ArtifactPathsFromDir(artifactDir)
	entries, err := os.ReadDir(paths.LLMTasksDir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("pipeline: read LLM task dir: %w", err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		path := filepath.Join(paths.LLMTasksDir, entry.Name(), "metadata.json")
		if _, err := os.Stat(path); err == nil {
			return true, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("pipeline: stat LLM task metadata: %w", err)
		}
	}
	return false, nil
}

func effectiveCaps(caps gitprovider.ProviderCaps, noResolve bool) reviewplan.ProviderCaps {
	return reviewplan.ProviderCaps{
		NativeFileLevelComments: caps.NativeFileLevelComments,
		ThreadResolution:        caps.ThreadResolution && !noResolve,
	}
}

func (opts Options) now() time.Time {
	if opts.Now != nil {
		return opts.Now().UTC()
	}
	return time.Now().UTC()
}

func (opts Options) newRunID() string {
	if opts.NewRunID != nil {
		return opts.NewRunID()
	}
	return uuid.NewString()
}

func (opts Options) newSessionRowID() string {
	if opts.NewSessionRowID != nil {
		return opts.NewSessionRowID()
	}
	return uuid.NewString()
}

func (opts Options) newFindingID() (review.FindingID, error) {
	if opts.NewFindingID != nil {
		return opts.NewFindingID()
	}
	return review.FindingID(uuid.NewString()), nil
}

func (opts Options) newActionID(kind reviewplan.ActionKind) (string, error) {
	if opts.NewActionID != nil {
		return opts.NewActionID(kind)
	}
	return string(kind) + "-" + uuid.NewString(), nil
}

func (opts Options) maxAgents() int {
	if opts.MaxAgents <= 0 {
		return defaultMaxAgents
	}
	return opts.MaxAgents
}

func (opts Options) maxConcurrency(maxAgents int) int {
	if opts.MaxConcurrency <= 0 {
		if maxAgents > 0 {
			return maxAgents
		}
		return defaultMaxConcurrency
	}
	return opts.MaxConcurrency
}

func (opts Options) resolveRepoRoot(ctx context.Context) (string, error) {
	if opts.ResolveRepoRoot != nil {
		return opts.ResolveRepoRoot(ctx)
	}
	return reporoot.Resolve(ctx, "", opts.GitCommand)
}

func workbenchDeps(opts Options) workbench.Deps {
	return workbench.Deps{GitCommand: opts.GitCommand}
}

func dossierEnv(opts Options, paths ArtifactPaths) dossier.Env {
	return dossier.Env{
		Adapter:         opts.Adapter,
		Store:           opts.Store,
		TaskProgress:    opts.TaskProgress,
		Now:             opts.now,
		NewSessionRowID: opts.newSessionRowID,
		CheckPromptBudget: func(_ string, prompt string) error {
			return opts.checkAndPersistPromptBudget(paths, dossier.SummaryTaskID, "dossier-summary", prompt)
		},
	}
}

func dossierChangedFiles(patches []FilePatch) []dossier.ChangedFile {
	files := make([]dossier.ChangedFile, len(patches))
	for i, patch := range patches {
		files[i] = dossier.ChangedFile{
			OldPath:   patch.OldPath,
			Path:      patch.Path,
			Patch:     patch.Patch,
			Binary:    patch.Binary,
			Deleted:   patch.Deleted,
			HunkCount: len(patch.Hunks),
		}
	}
	return files
}

func resolveInvocationRootForSafety(ctx context.Context, opts Options) (string, error) {
	root, err := opts.resolveRepoRoot(ctx)
	if errors.Is(err, reporoot.ErrUnavailable) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return root, nil
}

func knownAgents(catalog agents.Catalog) map[string]bool {
	return setBy(catalog.Agents, func(agent agents.Agent) string { return agent.ID })
}

func knownThreads(threads []gitprovider.InlineThread) map[string]bool {
	return threadIDSet(threads, func(thread gitprovider.InlineThread) gitprovider.ThreadID { return thread.ID })
}

func knownThreadContext(threads []threadcontext.Thread) map[string]bool {
	return threadIDSet(threads, func(thread threadcontext.Thread) gitprovider.ThreadID { return thread.ID })
}

func threadIDSet[T any](threads []T, id func(T) gitprovider.ThreadID) map[string]bool {
	return setBy(threads, func(thread T) string { return string(id(thread)) })
}

func patchPaths(patches []FilePatch) []string {
	paths := make([]string, 0, len(patches))
	for _, patch := range patches {
		paths = append(paths, patch.Path)
	}
	sort.Strings(paths)
	return paths
}

func findPatch(patches []FilePatch, path string) (FilePatch, bool) {
	for _, patch := range patches {
		if patch.Path == path || patch.OldPath == path {
			return patch, true
		}
	}
	return FilePatch{}, false
}

func findingSeverities(findings []review.Finding) map[review.FindingID]review.Severity {
	out := make(map[review.FindingID]review.Severity, len(findings))
	for _, finding := range findings {
		out[finding.ID] = finding.Severity
	}
	return out
}

func failOnTriggered(findings []review.Finding, threshold *review.Severity) bool {
	if threshold == nil {
		return false
	}
	for _, finding := range findings {
		if finding.Severity.AtLeast(*threshold) {
			return true
		}
	}
	return false
}

func agentDefinitionsChanged(patches []FilePatch) bool {
	for _, patch := range patches {
		if strings.HasPrefix(patch.Path, ".codereview/agents/") || strings.HasPrefix(patch.OldPath, ".codereview/agents/") {
			return true
		}
	}
	return false
}

type llmRuntimeConfig struct {
	model  string
	effort string
}

func hasDryRunStageOverrides(req Request) bool {
	return strings.TrimSpace(req.SelectionModelOverride) != "" ||
		strings.TrimSpace(req.SelectionEffortOverride) != "" ||
		strings.TrimSpace(req.SelectionPromptInstructions) != "" ||
		strings.TrimSpace(req.ReviewerModelTierOverride) != ""
}

func resolveSelectionRuntimeConfig(profile config.Profile, modelOverride, effortOverride string) (llmRuntimeConfig, error) {
	resolved, err := stagemodel.ResolveStageModel(stagemodel.Request{
		Profile:        profile,
		Stage:          stagemodel.StageSelection,
		Tier:           config.ModelTierMedium,
		ModelOverride:  modelOverride,
		EffortOverride: effortOverride,
		DefaultEffort:  string(modelprefs.EffortMedium),
	})
	if err != nil {
		return llmRuntimeConfig{}, err
	}
	return llmRuntimeConfig{model: resolved.Model, effort: resolved.Effort}, nil
}

func resolveThreadAnalysisRuntimeConfig(profile config.Profile) (llmRuntimeConfig, error) {
	resolved, err := stagemodel.ResolveStageModel(stagemodel.Request{
		Profile:       profile,
		Stage:         stagemodel.StageThreadAnalysis,
		Tier:          config.ModelTierMedium,
		DefaultEffort: string(modelprefs.EffortMedium),
	})
	if err != nil {
		return llmRuntimeConfig{}, err
	}
	return llmRuntimeConfig{model: resolved.Model, effort: resolved.Effort}, nil
}

func resolveSynthesisRuntimeConfig(req Request) (llmRuntimeConfig, error) {
	resolved, err := stagemodel.ResolveStageModel(stagemodel.Request{
		Profile:       req.Profile,
		Stage:         stagemodel.StageSynthesis,
		Tier:          config.ModelTierMedium,
		DefaultEffort: string(modelprefs.EffortMedium),
	})
	if err != nil {
		return llmRuntimeConfig{}, err
	}
	return llmRuntimeConfig{model: resolved.Model, effort: resolved.Effort}, nil
}

func resolveReviewerRuntimeConfig(req Request, agent agents.Agent) (llmRuntimeConfig, error) {
	resolved, err := resolveReviewerRuntime(req, agent)
	if err != nil {
		return llmRuntimeConfig{}, err
	}
	return llmRuntimeConfig{model: resolved.ResolvedModel, effort: resolved.ResolvedEffort}, nil
}

func resolveReviewerRuntime(req Request, agent agents.Agent) (reviewerRuntimeResolution, error) {
	if strings.TrimSpace(req.ReviewerModelOverride) != "" {
		baselineTier, err := resolveReviewerBaselineTier(req.Profile, req.ReviewerModelTierOverride)
		if err != nil {
			return reviewerRuntimeResolution{}, fmt.Errorf("pipeline: agent %s: %w", agent.ID, err)
		}
		resolved, err := stagemodel.ResolveStageModel(stagemodel.Request{
			Profile:        req.Profile,
			Stage:          stagemodel.StageReviewer,
			Tier:           baselineTier,
			FloorTier:      config.ModelTier(strings.TrimSpace(agent.ModelTier)),
			ModelOverride:  req.ReviewerModelOverride,
			EffortOverride: req.ReviewerEffortOverride,
			DefaultEffort:  agent.Effort,
		})
		if err != nil {
			return reviewerRuntimeResolution{}, err
		}
		return reviewerRuntimeResolution{
			Mode:           "override",
			ResolvedModel:  resolved.Model,
			ResolvedEffort: resolved.Effort,
		}, nil
	}
	resolved, err := resolveAgentModel(req.Profile, req.ReviewerModelTierOverride, req.ReviewerEffortOverride, agent)
	if err != nil {
		return reviewerRuntimeResolution{}, err
	}
	return resolved, nil
}

func resolveReviewerFastMode(req Request, selection llm.Selection, catalog agents.Catalog) (bool, string, error) {
	if !req.ReviewerFast {
		return false, "", nil
	}
	spec, runtimeKnown := config.FindLLMRuntimeSpecFor(req.Profile.LLM.Catalog(), req.Profile.LLM.Provider, req.Profile.LLM.Auth, req.Profile.LLM.Adapter)
	runtimeName := fmt.Sprintf("%s/%s/%s", req.Profile.LLM.Provider, req.Profile.LLM.Auth, req.Profile.LLM.Adapter)
	warning := ""
	if !runtimeKnown || len(spec.FastModeModels) == 0 {
		warning = fmt.Sprintf("warning: fast mode is unsupported for %s; continuing at normal speed", runtimeName)
	}
	for _, selected := range selection.SelectedAgents {
		agent, found := catalog.Find(selected.AgentID)
		if !found {
			return false, "", fmt.Errorf("pipeline: selected reviewer %q is missing from the current catalog", selected.AgentID)
		}
		runtimeConfig, err := resolveReviewerRuntimeConfig(req, agent)
		if err != nil {
			return false, "", err
		}
		if warning == "" && (!runtimeKnown || !spec.SupportsFastMode(runtimeConfig.model)) {
			warning = fmt.Sprintf("warning: fast mode is unsupported for %s model %s; continuing at normal speed", runtimeName, runtimeConfig.model)
		}
	}
	return warning == "", warning, nil
}

func resolveAgentModel(profile config.Profile, baselineOverride, effortOverride string, agent agents.Agent) (reviewerRuntimeResolution, error) {
	if modelID := strings.TrimSpace(agent.ModelID); modelID != "" {
		resolved, err := stagemodel.ResolveStageModel(stagemodel.Request{
			Profile:        profile,
			Stage:          stagemodel.StageReviewer,
			ModelOverride:  modelID,
			EffortOverride: effortOverride,
			DefaultEffort:  agent.Effort,
		})
		if err != nil {
			return reviewerRuntimeResolution{}, fmt.Errorf("pipeline: agent %s: %w", agent.ID, err)
		}
		return reviewerRuntimeResolution{
			Mode:           "exact_model",
			ResolvedModel:  resolved.Model,
			ResolvedEffort: resolved.Effort,
		}, nil
	}
	floorTier := config.ModelTier(strings.TrimSpace(agent.ModelTier))
	if !floorTier.Valid() {
		return reviewerRuntimeResolution{}, fmt.Errorf("pipeline: agent %s model_tier %q is invalid", agent.ID, agent.ModelTier)
	}
	baselineTier, err := resolveReviewerBaselineTier(profile, baselineOverride)
	if err != nil {
		return reviewerRuntimeResolution{}, fmt.Errorf("pipeline: agent %s: %w", agent.ID, err)
	}
	resolved, err := stagemodel.ResolveStageModel(stagemodel.Request{
		Profile:        profile,
		Stage:          stagemodel.StageReviewer,
		Tier:           baselineTier,
		FloorTier:      floorTier,
		EffortOverride: effortOverride,
		DefaultEffort:  agent.Effort,
	})
	if err != nil {
		return reviewerRuntimeResolution{}, fmt.Errorf("pipeline: agent %s: %w", agent.ID, err)
	}
	return reviewerRuntimeResolution{
		Mode:           "tier_floor",
		FloorTier:      string(floorTier),
		BaselineTier:   string(baselineTier),
		EffectiveTier:  string(resolved.Tier),
		ResolvedModel:  resolved.Model,
		ResolvedEffort: resolved.Effort,
		ModelMapSource: resolved.Source,
	}, nil
}

func resolveReviewerBaselineTier(profile config.Profile, override string) (config.ModelTier, error) {
	if trimmed := strings.TrimSpace(override); trimmed != "" {
		tier := config.ModelTier(trimmed)
		if !tier.Valid() {
			return "", fmt.Errorf("reviewer baseline model_tier %q is invalid; must be one of small, medium, large", override)
		}
		return tier, nil
	}
	tier := profile.LLM.ReviewerModelTier
	if tier == "" {
		return config.ModelTierSmall, nil
	}
	if !tier.Valid() {
		return "", fmt.Errorf("reviewer baseline model_tier %q is invalid; must be one of small, medium, large", tier)
	}
	return tier, nil
}

func sameIdentity(left, right gitprovider.Identity) bool {
	if strings.TrimSpace(left.ID) != "" && strings.TrimSpace(right.ID) != "" {
		return left.ID == right.ID
	}
	if strings.TrimSpace(left.Login) != "" && strings.TrimSpace(right.Login) != "" {
		return strings.EqualFold(left.Login, right.Login)
	}
	return false
}
