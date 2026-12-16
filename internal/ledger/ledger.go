// Package ledger stores cr review runs in SQLite.
package ledger

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/open-cli-collective/codereview-cli/internal/dbmig"
	"github.com/open-cli-collective/codereview-cli/internal/plannedactions"
	"github.com/open-cli-collective/codereview-cli/internal/progress"
	"github.com/open-cli-collective/codereview-cli/internal/review"
	"github.com/open-cli-collective/codereview-cli/internal/statepaths"
	sqlite "modernc.org/sqlite" // register the SQLite database/sql driver.
	sqlite3 "modernc.org/sqlite/lib"
)

const (
	// SchemaVersion is the current ledger schema version.
	SchemaVersion = 5
	// DefaultBusyTimeout is the SQLite busy timeout configured at open.
	DefaultBusyTimeout = 5 * time.Second
	writeQueueSize     = 64
	walRetryInterval   = 10 * time.Millisecond
)

var (
	// ErrClosed means a mutating operation was attempted after Store.Close.
	ErrClosed = errors.New("ledger: store closed")
	// ErrNotFound means a requested ledger row does not exist.
	ErrNotFound = errors.New("ledger: not found")
	// ErrInvalidInput means a caller supplied an invalid storage value.
	ErrInvalidInput = errors.New("ledger: invalid input")
	// ErrRunExists means AllocateRun recovery mode received an existing run id.
	ErrRunExists = errors.New("ledger: run already exists")
)

// PostMode records whether a run is live or dry-run.
type PostMode string

// PostMode values.
const (
	PostModeLive   PostMode = "live"
	PostModeDryRun PostMode = "dry_run"
)

func (m PostMode) String() string { return string(m) }

// Valid reports whether m is a known post mode.
func (m PostMode) Valid() bool {
	switch m {
	case PostModeLive, PostModeDryRun:
		return true
	default:
		return false
	}
}

// ParsePostMode parses a storage post mode.
func ParsePostMode(value string) (PostMode, error) {
	mode := PostMode(normalizeStorageValue(value))
	if !mode.Valid() {
		return "", invalidInput("post_mode", value)
	}
	return mode, nil
}

// Outcome records a finalized run outcome.
type Outcome string

// Outcome values.
const (
	OutcomeIncomplete      Outcome = "incomplete"
	OutcomeApproved        Outcome = "approved"
	OutcomeRequestChanges  Outcome = "request_changes"
	OutcomeComment         Outcome = "comment"
	OutcomeNothingToReview Outcome = "nothing_to_review"
	OutcomeDryRun          Outcome = "dry_run"
	OutcomeAborted         Outcome = "aborted"
	OutcomeFailed          Outcome = "failed"
)

func (o Outcome) String() string { return string(o) }

// Valid reports whether o is a known run outcome.
func (o Outcome) Valid() bool {
	switch o {
	case OutcomeIncomplete, OutcomeApproved, OutcomeRequestChanges, OutcomeComment, OutcomeNothingToReview, OutcomeDryRun, OutcomeAborted, OutcomeFailed:
		return true
	default:
		return false
	}
}

// ParseOutcome parses a storage outcome.
func ParseOutcome(value string) (Outcome, error) {
	outcome := Outcome(normalizeStorageValue(value))
	if !outcome.Valid() {
		return "", invalidInput("outcome", value)
	}
	return outcome, nil
}

// SessionRole records the role attached to an LLM session row.
type SessionRole string

// SessionRole values.
const (
	SessionRoleOrchestrator SessionRole = "orchestrator"
	SessionRoleReviewer     SessionRole = "reviewer"
)

func (r SessionRole) String() string { return string(r) }

// Valid reports whether r is a known session role.
func (r SessionRole) Valid() bool {
	switch r {
	case SessionRoleOrchestrator, SessionRoleReviewer:
		return true
	default:
		return false
	}
}

// ParseSessionRole parses a storage session role.
func ParseSessionRole(value string) (SessionRole, error) {
	role := SessionRole(normalizeStorageValue(value))
	if !role.Valid() {
		return "", invalidInput("session role", value)
	}
	return role, nil
}

// PlannedActionKind is an alias for the canonical planned action kind.
type PlannedActionKind = plannedactions.ActionKind

// PlannedActionKind values.
const (
	PlannedActionInlineComment = plannedactions.ActionKindInlineComment
	PlannedActionThreadReply   = plannedactions.ActionKindThreadReply
	PlannedActionResolveThread = plannedactions.ActionKindResolveThread
	PlannedActionRollupComment = plannedactions.ActionKindRollupComment
	PlannedActionSubmitReview  = plannedactions.ActionKindSubmitReview
)

// ParsePlannedActionKind parses a storage planned action kind.
func ParsePlannedActionKind(value string) (PlannedActionKind, error) {
	kind := PlannedActionKind(normalizeStorageValue(value))
	if !kind.Valid() {
		return "", invalidInput("planned action kind", value)
	}
	return kind, nil
}

// PlannedActionStatus is an alias for the canonical planned action status.
type PlannedActionStatus = plannedactions.ActionStatus

// PlannedActionStatus values.
const (
	PlannedActionPending        = plannedactions.ActionStatusPending
	PlannedActionPosted         = plannedactions.ActionStatusPosted
	PlannedActionFailedTerminal = plannedactions.ActionStatusFailedTerminal
	PlannedActionSuperseded     = plannedactions.ActionStatusSuperseded
	PlannedActionPlannedOnly    = plannedactions.ActionStatusPlannedOnly
)

// ParsePlannedActionStatus parses a storage planned action status.
func ParsePlannedActionStatus(value string) (PlannedActionStatus, error) {
	status := PlannedActionStatus(normalizeStorageValue(value))
	if !status.Valid() {
		return "", invalidInput("planned action status", value)
	}
	return status, nil
}

// PlannedActionFailureClass values stored for terminal post-phase failures.
const (
	PlannedActionFailureClassTerminal = "terminal"
	PlannedActionFailureClassAuth     = "auth"
	PlannedActionFailureClassAdvisory = "advisory"
)

// Store owns the SQLite connection and serializes mutating ledger writes.
type Store struct {
	db       *sql.DB
	writes   chan writeRequest
	done     chan struct{}
	closeErr error
	mu       sync.Mutex
	closed   bool
}

// OpenLedger resolves the data layout, optionally migrates legacy data, and
// opens the ledger when it exists.
func OpenLedger(ctx context.Context, logger *progress.Logger, command, target string, migrateLegacyData bool) (statepaths.Layout, *Store, func(), error) {
	if logger == nil {
		logger = progress.New(nil, true, nil)
	}
	layoutSpan := logger.Start(command, "resolve_layout", target)
	layout, err := statepaths.DefaultLayout()
	if err != nil {
		return statepaths.Layout{}, nil, nil, layoutSpan.End(err)
	}
	_ = layoutSpan.End(nil)
	if migrateLegacyData {
		migrateSpan := logger.Start(command, "migrate_legacy", target)
		if err := statepaths.MigrateLegacyDataRoot(layout); err != nil {
			return statepaths.Layout{}, nil, nil, migrateSpan.End(err)
		}
		_ = migrateSpan.End(nil)
	}
	ledgerSpan := logger.Start(command, "open_ledger", target)
	if _, err := os.Stat(layout.LedgerDB()); errors.Is(err, os.ErrNotExist) {
		_ = ledgerSpan.End(nil)
		return layout, nil, func() {}, nil
	} else if err != nil {
		return statepaths.Layout{}, nil, nil, ledgerSpan.End(err)
	}
	store, err := Open(ctx, layout.LedgerDB())
	if err != nil {
		return statepaths.Layout{}, nil, nil, ledgerSpan.End(err)
	}
	_ = ledgerSpan.End(nil)
	return layout, store, func() { _ = store.Close() }, nil
}

type writeRequest struct {
	ctx context.Context
	fn  func(context.Context, *sql.DB) error
	res chan error
}

// Run is one cr review invocation recorded in the ledger.
type Run struct {
	RunID           string
	PRKey           string
	SHA             string
	BaseSHA         string
	Attempt         int
	Profile         string
	PostingIdentity string
	PostMode        PostMode
	StartedAt       time.Time
	CompletedAt     *time.Time
	Outcome         *Outcome
	ArtifactPath    string
	BlockingCount   int
	MajorCount      int
	MinorCount      int
	NitsCount       int
}

// AllocateRunParams contains the inputs needed to create a run row.
type AllocateRunParams struct {
	PRKey           string
	PRURL           string
	RunID           string
	SHA             string
	BaseSHA         string
	Profile         string
	PostingIdentity string
	PostMode        PostMode
	StartedAt       time.Time
	ArtifactPath    string
}

// ListRunsForHeadScopeParams identifies local rows for one PR/head/profile/identity scope.
type ListRunsForHeadScopeParams struct {
	PRKey           string
	SHA             string
	Profile         string
	PostingIdentity string
}

// Session records LLM session usage for a run.
type Session struct {
	SessionRowID      string
	RunID             string
	ProviderSessionID string
	Role              SessionRole
	AgentID           *string
	Adapter           string
	Model             string
	Effort            *string
	StartedAt         time.Time
	CompletedAt       *time.Time
	DurationMS        *int64
	TokensIn          *int64
	TokensOut         *int64
	CacheRead         *int64
	CacheCreate       *int64
	CacheCreate5m     *int64
	CacheCreate1h     *int64
	CostUSD           *float64
}

// Finding records one harness-assigned review finding.
type Finding struct {
	FindingID    review.FindingID
	RunID        string
	SessionRowID string
	Severity     review.Severity
	FilePath     string
	Side         *review.DiffSide
	Line         *int64
	DiffPosition *int64
	Anchoring    review.Anchoring
	Body         string
}

// PlannedAction records one outbox action planned for a run.
type PlannedAction struct {
	plannedactions.Action
	RunID              string
	Attempts           int
	AttemptedAt        *time.Time
	PostedAt           *time.Time
	UpstreamID         *string
	Error              *string
	FailureClass       *string
	PayloadDecodeError error
}

// PlannedActionUpdater persists mutable planned-action state.
type PlannedActionUpdater interface {
	UpdatePlannedAction(context.Context, PlannedAction) error
}

// ResetFailedTerminalActions resets selected terminal failures for retry.
func ResetFailedTerminalActions(ctx context.Context, store PlannedActionUpdater, actions []PlannedAction, keep func(PlannedAction) bool) error {
	for _, action := range actions {
		if action.Status != PlannedActionFailedTerminal || !keep(action) {
			continue
		}
		action.Status = PlannedActionPending
		action.PostedAt = nil
		action.UpstreamID = nil
		action.Error = nil
		action.FailureClass = nil
		if err := store.UpdatePlannedAction(ctx, action); err != nil {
			return err
		}
	}
	return nil
}

// NamedSession records cross-run provider session reuse metadata.
type NamedSession struct {
	Name              string
	Profile           string
	Provider          string
	Adapter           string
	Model             string
	Host              string
	ProviderSessionID string
	DurableSession    bool
	CreatedAt         time.Time
	LastUsedAt        time.Time
}

// ReviewerAssignmentMode records whether a cohort member reviews every changed
// file or only its persisted/rebased assignment.
type ReviewerAssignmentMode string

const (
	// ReviewerAssignmentBroad assigns every changed file to a reviewer.
	ReviewerAssignmentBroad ReviewerAssignmentMode = "broad"
	// ReviewerAssignmentScoped assigns only the persisted/rebased file set.
	ReviewerAssignmentScoped ReviewerAssignmentMode = "scoped"
)

// ReviewerCohortScope identifies one durable reviewer cohort.
type ReviewerCohortScope struct {
	PRKey           string
	Profile         string
	PostingIdentity string
}

// ReviewerCohortMember is one ordered reviewer and its resumable runtime state.
type ReviewerCohortMember struct {
	AgentID           string
	AssignmentMode    ReviewerAssignmentMode
	Files             []string
	AllowedFiles      []string
	Model             string
	Effort            string
	Fast              bool
	ProviderSessionID string
}

// ReviewerCohort is the fixed reviewer set for one PR/profile/posting identity.
type ReviewerCohort struct {
	Scope     ReviewerCohortScope
	Adapter   string
	CreatedAt time.Time
	UpdatedAt time.Time
	Members   []ReviewerCohortMember
}

// Open opens or creates a ledger database at path and applies migrations.
func Open(ctx context.Context, path string) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, invalidInput("path", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("ledger: create db parent: %w", err)
	}

	dsn, err := sqliteDataSourceName(path)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("ledger: open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	if err := configureSQLite(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, err := dbmig.Apply(ctx, db, migrations()); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ledger: migrate: %w", err)
	}

	store := &Store{
		db:     db,
		writes: make(chan writeRequest, writeQueueSize),
		done:   make(chan struct{}),
	}
	go store.writer()
	return store, nil
}

// Close stops the writer goroutine and closes the database.
func (s *Store) Close() error {
	s.mu.Lock()
	if s.closed {
		err := s.closeErr
		s.mu.Unlock()
		return err
	}
	s.closed = true
	close(s.writes)
	s.mu.Unlock()

	<-s.done
	err := s.db.Close()

	s.mu.Lock()
	s.closeErr = err
	s.mu.Unlock()
	return err
}

func (s *Store) writer() {
	defer close(s.done)
	for req := range s.writes {
		req.res <- req.fn(req.ctx, s.db)
		close(req.res)
	}
}

func (s *Store) write(ctx context.Context, fn func(context.Context, *sql.DB) error) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrClosed
	}
	req := writeRequest{ctx: ctx, fn: fn, res: make(chan error, 1)}
	select {
	case s.writes <- req:
		s.mu.Unlock()
	case <-ctx.Done():
		s.mu.Unlock()
		return ctx.Err()
	}

	// Once dispatched, report the writer result rather than racing context
	// cancellation against a write that may already have committed.
	return <-req.res
}

func (s *Store) checkOpen() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	return nil
}

// sqliteDataSourceName builds the DSN used to open path.
//
// busy_timeout and foreign_keys are per-connection settings, so they are carried
// in the DSN and applied by the driver to every connection it dials. Applying
// them once through configureSQLite is not enough: database/sql discards a
// connection that returns driver.ErrBadConn and replaces it with one that never
// sees configureSQLite.
//
// The DSN is a SQLite "file:" URI rather than a bare path because the driver
// splits the query string at the first '?', and a filesystem path may itself
// contain '?', '#', or '%'. The absolute path is percent-encoded as a URI path.
// The localhost authority keeps the URI well formed: SQLite accepts only an
// empty or "localhost" authority, and without one url.URL would render a
// Windows drive path such as "C:/data" as an authority that SQLite rejects.
func sqliteDataSourceName(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("ledger: resolve db path: %w", err)
	}

	query := url.Values{}
	query.Add("_pragma", "busy_timeout="+strconv.FormatInt(DefaultBusyTimeout.Milliseconds(), 10))
	query.Add("_pragma", "foreign_keys=ON")
	// Immediate transactions take the write lock before reading, so concurrent
	// writers wait on busy_timeout instead of failing instantly with
	// SQLITE_BUSY_SNAPSHOT. Startup migrations rely on that to serialize
	// against another process opening the same fresh ledger.
	// Every BeginTx on this handle is therefore a write transaction: do not add
	// a read-only BeginTx here, it would serialize behind the writer. Reads run
	// as autocommit queries instead. dbmig.Apply also depends on this — its
	// in-transaction schema_version re-read is only race-free under the write
	// lock — so this setting is a cross-package contract, pinned by
	// TestSQLiteDataSourceName.
	query.Set("_txlock", "immediate")

	uri := url.URL{
		Scheme:   "file",
		Host:     "localhost",
		Path:     filepath.ToSlash(absolute),
		RawQuery: query.Encode(),
	}
	return uri.String(), nil
}

// configureSQLite applies the database-wide pragmas that only need setting once.
// Per-connection pragmas live in the DSN instead (see sqliteDataSourceName).
func configureSQLite(ctx context.Context, db *sql.DB) error {
	// journal_mode is persisted in the database header, not per connection, so it
	// is set once here. Converting a fresh database to WAL upgrades a read
	// transaction to a write transaction, and SQLite skips the busy handler for
	// that upgrade, so a concurrent holder returns SQLITE_BUSY immediately; retry
	// instead of relying on busy_timeout.
	mode, err := retryWhileBusy(ctx, walRetryInterval, DefaultBusyTimeout, func(ctx context.Context) (string, error) {
		return setWALJournalMode(ctx, db)
	})
	if err != nil {
		return fmt.Errorf("ledger: enable WAL: %w", err)
	}
	if mode != "wal" {
		return fmt.Errorf("ledger: enable WAL: journal_mode = %q, want wal", mode)
	}
	return nil
}

// retryWhileBusy repeats attempt until it succeeds, returns a non-busy error,
// or budget elapses.
func retryWhileBusy(ctx context.Context, interval, budget time.Duration, attempt func(context.Context) (string, error)) (string, error) {
	deadline := time.Now().Add(budget)
	for {
		value, err := attempt(ctx)
		if err == nil {
			return value, nil
		}
		if !isSQLiteBusyError(err) || !time.Now().Before(deadline) {
			return "", err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(interval):
		}
	}
}

// setWALJournalMode asks SQLite for WAL mode and returns the resulting mode.
func setWALJournalMode(ctx context.Context, db *sql.DB) (string, error) {
	var mode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode = WAL").Scan(&mode); err != nil {
		return "", err
	}
	return strings.ToLower(mode), nil
}

// isSQLiteBusyError reports whether err is lock contention reported by SQLite.
func isSQLiteBusyError(err error) bool {
	var sqliteErr *sqlite.Error
	if !errors.As(err, &sqliteErr) {
		return false
	}
	// The driver enables extended result codes, so mask to the primary code.
	return sqliteErr.Code()&0xff == sqlite3.SQLITE_BUSY
}

func migrations() []dbmig.Migration {
	return []dbmig.Migration{
		{
			Version: 1,
			Name:    "ledger schema",
			Up: func(ctx context.Context, tx *sql.Tx) error {
				for _, statement := range schemaStatements {
					if _, err := tx.ExecContext(ctx, statement); err != nil {
						return err
					}
				}
				return nil
			},
		},
		{
			Version: 2,
			Name:    "planned action failure class",
			Up: func(ctx context.Context, tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `ALTER TABLE planned_actions ADD COLUMN failure_class TEXT`)
				return err
			},
		},
		{
			Version: 3,
			Name:    "named session durability marker",
			Up: func(ctx context.Context, tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `ALTER TABLE named_sessions ADD COLUMN durable_session INTEGER NOT NULL DEFAULT 0`)
				return err
			},
		},
		{
			Version: 4,
			Name:    "reviewer cohorts",
			Up: func(ctx context.Context, tx *sql.Tx) error {
				for _, statement := range reviewerCohortSchemaStatements {
					if _, err := tx.ExecContext(ctx, statement); err != nil {
						return err
					}
				}
				return nil
			},
		},
		{
			Version: 5,
			Name:    "cache creation TTL buckets",
			Up: func(ctx context.Context, tx *sql.Tx) error {
				for _, statement := range []string{
					`ALTER TABLE sessions ADD COLUMN cache_create_5m INTEGER`,
					`ALTER TABLE sessions ADD COLUMN cache_create_1h INTEGER`,
				} {
					if _, err := tx.ExecContext(ctx, statement); err != nil {
						return err
					}
				}
				return nil
			},
		},
	}
}

// AllocateRun creates a run and allocates its attempt transactionally.
func (s *Store) AllocateRun(ctx context.Context, params AllocateRunParams) (Run, error) {
	if err := validateAllocateRunParams(params); err != nil {
		return Run{}, err
	}

	var run Run
	err := s.write(ctx, func(ctx context.Context, db *sql.DB) error {
		inserted, err := allocateRunTx(ctx, db, params)
		if err != nil {
			return err
		}
		run = inserted
		return nil
	})
	if err != nil {
		return Run{}, err
	}
	return run, nil
}

func allocateRunTx(ctx context.Context, db *sql.DB, params AllocateRunParams) (Run, error) {
	for {
		run, err := allocateRunOnce(ctx, db, params)
		if err == nil {
			return run, nil
		}
		retry, classifyErr := classifyAllocateConstraint(ctx, db, params, err)
		if classifyErr != nil {
			return Run{}, classifyErr
		}
		if !retry {
			return Run{}, err
		}
	}
}

func classifyAllocateConstraint(ctx context.Context, db *sql.DB, params AllocateRunParams, err error) (bool, error) {
	if !isSQLiteConstraintError(err) {
		return false, err
	}
	if params.RunID != "" {
		exists, existsErr := runIDExists(ctx, db, params.RunID)
		if existsErr != nil {
			return false, existsErr
		}
		if exists {
			return false, fmt.Errorf("%w: %s", ErrRunExists, params.RunID)
		}
	}
	if isResumeAttemptConstraintError(err) {
		return true, nil
	}
	return false, err
}

func runIDExists(ctx context.Context, db *sql.DB, runID string) (bool, error) {
	var exists int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM runs WHERE run_id = ?", runID).Scan(&exists); err != nil {
		return false, fmt.Errorf("ledger: check run id after constraint: %w", err)
	}
	return exists > 0, nil
}

func allocateRunOnce(ctx context.Context, db *sql.DB, params AllocateRunParams) (Run, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return Run{}, fmt.Errorf("ledger: begin allocate run: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	if _, err := tx.ExecContext(ctx, `
INSERT INTO prs (pr_key, pr_url, first_seen_at)
VALUES (?, ?, ?)
ON CONFLICT(pr_key) DO UPDATE SET pr_url = excluded.pr_url`,
		params.PRKey, params.PRURL, encodeTime(params.StartedAt),
	); err != nil {
		return Run{}, fmt.Errorf("ledger: upsert pr: %w", err)
	}

	var attempt int
	if err := tx.QueryRowContext(ctx, `
SELECT COALESCE(MAX(attempt), 0) + 1
FROM runs
WHERE pr_key = ? AND sha = ? AND base_sha = ? AND profile = ? AND posting_identity = ?`,
		params.PRKey, params.SHA, params.BaseSHA, params.Profile, params.PostingIdentity,
	).Scan(&attempt); err != nil {
		return Run{}, fmt.Errorf("ledger: allocate attempt: %w", err)
	}

	runID := params.RunID
	if runID == "" {
		runID = uuid.NewString()
	}
	run := Run{
		RunID:           runID,
		PRKey:           params.PRKey,
		SHA:             params.SHA,
		BaseSHA:         params.BaseSHA,
		Attempt:         attempt,
		Profile:         params.Profile,
		PostingIdentity: params.PostingIdentity,
		PostMode:        params.PostMode,
		StartedAt:       params.StartedAt.UTC(),
		ArtifactPath:    params.ArtifactPath,
	}

	if _, err := tx.ExecContext(ctx, `
INSERT INTO runs (
	run_id, pr_key, sha, base_sha, attempt, profile, posting_identity, post_mode,
	started_at, completed_at, outcome, artifact_path,
	blocking_count, major_count, minor_count, nits_count
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		run.RunID, run.PRKey, run.SHA, run.BaseSHA, run.Attempt, run.Profile, run.PostingIdentity,
		run.PostMode.String(), encodeTime(run.StartedAt), nil, nil, run.ArtifactPath,
		run.BlockingCount, run.MajorCount, run.MinorCount, run.NitsCount,
	); err != nil {
		return Run{}, fmt.Errorf("ledger: insert run: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return Run{}, fmt.Errorf("ledger: commit allocate run: %w", err)
	}
	return run, nil
}

// GetRun returns a run by id.
func (s *Store) GetRun(ctx context.Context, runID string) (Run, error) {
	if strings.TrimSpace(runID) == "" {
		return Run{}, invalidInput("run_id", runID)
	}
	if err := s.checkOpen(); err != nil {
		return Run{}, err
	}
	row := s.db.QueryRowContext(ctx, `
SELECT run_id, pr_key, sha, base_sha, attempt, profile, posting_identity, post_mode,
	started_at, completed_at, outcome, artifact_path,
	blocking_count, major_count, minor_count, nits_count
FROM runs WHERE run_id = ?`, runID)
	run, err := scanRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Run{}, ErrNotFound
	}
	if err != nil {
		return Run{}, fmt.Errorf("ledger: get run: %w", err)
	}
	return run, nil
}

// ListRunsForHeadScope lists runs for one PR/head/profile/identity across bases.
func (s *Store) ListRunsForHeadScope(ctx context.Context, params ListRunsForHeadScopeParams) ([]Run, error) {
	if err := validateListRunsForHeadScopeParams(params); err != nil {
		return nil, err
	}
	if err := s.checkOpen(); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT run_id, pr_key, sha, base_sha, attempt, profile, posting_identity, post_mode,
	started_at, completed_at, outcome, artifact_path,
	blocking_count, major_count, minor_count, nits_count
FROM runs
WHERE pr_key = ? AND sha = ? AND profile = ? AND posting_identity = ?
ORDER BY base_sha, attempt DESC, started_at DESC, run_id`,
		params.PRKey, params.SHA, params.Profile, params.PostingIdentity,
	)
	if err != nil {
		return nil, fmt.Errorf("ledger: list runs for head scope: %w", err)
	}
	defer rows.Close()

	var runs []Run
	for rows.Next() {
		run, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		runs = append(runs, run)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("ledger: list runs for head scope rows: %w", err)
	}
	return runs, nil
}

// ListRuns lists all runs in newest-first stable order.
func (s *Store) ListRuns(ctx context.Context) ([]Run, error) {
	if err := s.checkOpen(); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT run_id, pr_key, sha, base_sha, attempt, profile, posting_identity, post_mode,
	started_at, completed_at, outcome, artifact_path,
	blocking_count, major_count, minor_count, nits_count
FROM runs
ORDER BY started_at DESC, run_id`)
	if err != nil {
		return nil, fmt.Errorf("ledger: list runs: %w", err)
	}
	defer rows.Close()

	var runs []Run
	for rows.Next() {
		run, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		runs = append(runs, run)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("ledger: list runs rows: %w", err)
	}
	return runs, nil
}

// DeleteRun deletes a run and lets SQLite cascade child rows.
func (s *Store) DeleteRun(ctx context.Context, runID string) error {
	if strings.TrimSpace(runID) == "" {
		return invalidInput("run_id", runID)
	}
	return s.write(ctx, func(ctx context.Context, db *sql.DB) error {
		result, err := db.ExecContext(ctx, "DELETE FROM runs WHERE run_id = ?", runID)
		if err != nil {
			return fmt.Errorf("ledger: delete run: %w", err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("ledger: delete run rows affected: %w", err)
		}
		if affected == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// InsertSession inserts an LLM session row.
func (s *Store) InsertSession(ctx context.Context, session Session) error {
	if err := validateSession(session); err != nil {
		return err
	}
	return s.write(ctx, func(ctx context.Context, db *sql.DB) error {
		_, err := db.ExecContext(ctx, `
INSERT INTO sessions (
	session_row_id, run_id, provider_session_id, role, agent_id, adapter, model, effort,
	started_at, completed_at, duration_ms, tokens_in, tokens_out, cache_read, cache_create,
	cache_create_5m, cache_create_1h, cost_usd
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			session.SessionRowID, session.RunID, session.ProviderSessionID, session.Role.String(), session.AgentID,
			session.Adapter, session.Model, session.Effort, encodeTime(session.StartedAt), encodeOptionalTime(session.CompletedAt),
			session.DurationMS, session.TokensIn, session.TokensOut, session.CacheRead, session.CacheCreate,
			session.CacheCreate5m, session.CacheCreate1h, session.CostUSD,
		)
		if err != nil {
			return fmt.Errorf("ledger: insert session: %w", err)
		}
		return nil
	})
}

// GetSession returns a session by internal row id.
func (s *Store) GetSession(ctx context.Context, sessionRowID string) (Session, error) {
	if strings.TrimSpace(sessionRowID) == "" {
		return Session{}, invalidInput("session_row_id", sessionRowID)
	}
	if err := s.checkOpen(); err != nil {
		return Session{}, err
	}
	row := s.db.QueryRowContext(ctx, `
SELECT session_row_id, run_id, provider_session_id, role, agent_id, adapter, model, effort,
	started_at, completed_at, duration_ms, tokens_in, tokens_out, cache_read, cache_create,
	cache_create_5m, cache_create_1h, cost_usd
FROM sessions WHERE session_row_id = ?`, sessionRowID)
	session, err := scanSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrNotFound
	}
	if err != nil {
		return Session{}, fmt.Errorf("ledger: get session: %w", err)
	}
	return session, nil
}

// ListSessionsForRun lists sessions for a run in stable order.
func (s *Store) ListSessionsForRun(ctx context.Context, runID string) ([]Session, error) {
	if strings.TrimSpace(runID) == "" {
		return nil, invalidInput("run_id", runID)
	}
	if err := s.checkOpen(); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT session_row_id, run_id, provider_session_id, role, agent_id, adapter, model, effort,
	started_at, completed_at, duration_ms, tokens_in, tokens_out, cache_read, cache_create,
	cache_create_5m, cache_create_1h, cost_usd
FROM sessions WHERE run_id = ? ORDER BY session_row_id`, runID)
	if err != nil {
		return nil, fmt.Errorf("ledger: list sessions for run: %w", err)
	}
	defer rows.Close()

	var sessions []Session
	for rows.Next() {
		session, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		sessions = append(sessions, session)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("ledger: list sessions for run rows: %w", err)
	}
	return sessions, nil
}

// InsertFinding inserts a validated harness finding row.
func (s *Store) InsertFinding(ctx context.Context, finding Finding) error {
	if err := validateFinding(finding); err != nil {
		return err
	}
	return s.write(ctx, func(ctx context.Context, db *sql.DB) error {
		if err := insertFindingRow(ctx, db, finding); err != nil {
			return fmt.Errorf("ledger: insert finding: %w", err)
		}
		return nil
	})
}

type execer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func insertFindingRow(ctx context.Context, db execer, finding Finding) error {
	_, err := db.ExecContext(ctx, `
INSERT INTO findings (
	finding_id, run_id, session_row_id, severity, file_path, side, line, diff_position, anchoring, body
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		finding.FindingID.String(), finding.RunID, finding.SessionRowID, finding.Severity.String(), finding.FilePath,
		finding.Side, finding.Line, finding.DiffPosition, finding.Anchoring.String(), finding.Body,
	)
	return err
}

// ListFindings lists findings for a run in stable order.
func (s *Store) ListFindings(ctx context.Context, runID string) ([]Finding, error) {
	if strings.TrimSpace(runID) == "" {
		return nil, invalidInput("run_id", runID)
	}
	if err := s.checkOpen(); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT finding_id, run_id, session_row_id, severity, file_path, side, line, diff_position, anchoring, body
FROM findings WHERE run_id = ? ORDER BY finding_id`, runID)
	if err != nil {
		return nil, fmt.Errorf("ledger: list findings: %w", err)
	}
	defer rows.Close()

	var findings []Finding
	for rows.Next() {
		finding, err := scanFinding(rows)
		if err != nil {
			return nil, err
		}
		findings = append(findings, finding)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("ledger: list findings rows: %w", err)
	}
	return findings, nil
}

// InsertPlannedAction inserts an outbox planned-action row.
func (s *Store) InsertPlannedAction(ctx context.Context, action PlannedAction) error {
	if err := validatePlannedAction(action, true); err != nil {
		return err
	}
	return s.write(ctx, func(ctx context.Context, db *sql.DB) error {
		if err := insertPlannedActionRow(ctx, db, action); err != nil {
			return fmt.Errorf("ledger: insert planned action: %w", err)
		}
		return nil
	})
}

// InsertPlannedActions inserts multiple outbox planned-action rows atomically.
func (s *Store) InsertPlannedActions(ctx context.Context, actions []PlannedAction) error {
	for _, action := range actions {
		if err := validatePlannedAction(action, true); err != nil {
			return err
		}
	}
	if len(actions) == 0 {
		return nil
	}
	return s.write(ctx, func(ctx context.Context, db *sql.DB) error {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("ledger: begin insert planned actions: %w", err)
		}
		defer func() { _ = tx.Rollback() }()
		for _, action := range actions {
			if err := insertPlannedActionRow(ctx, tx, action); err != nil {
				return fmt.Errorf("ledger: insert planned actions: %w", err)
			}
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("ledger: commit insert planned actions: %w", err)
		}
		return nil
	})
}

// InsertPlanningResult inserts findings and planned actions atomically.
func (s *Store) InsertPlanningResult(ctx context.Context, findings []Finding, actions []PlannedAction) error {
	for _, finding := range findings {
		if err := validateFinding(finding); err != nil {
			return err
		}
	}
	for _, action := range actions {
		if err := validatePlannedAction(action, true); err != nil {
			return err
		}
	}
	if len(findings) == 0 && len(actions) == 0 {
		return nil
	}
	return s.write(ctx, func(ctx context.Context, db *sql.DB) error {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("ledger: begin insert planning result: %w", err)
		}
		defer func() { _ = tx.Rollback() }()
		for _, finding := range findings {
			if err := insertFindingRow(ctx, tx, finding); err != nil {
				return fmt.Errorf("ledger: insert planning result finding: %w", err)
			}
		}
		for _, action := range actions {
			if err := insertPlannedActionRow(ctx, tx, action); err != nil {
				return fmt.Errorf("ledger: insert planning result action: %w", err)
			}
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("ledger: commit insert planning result: %w", err)
		}
		return nil
	})
}

// MergePlanningResult atomically adds final findings/actions while preserving
// mutable state for action IDs already persisted by an early checkpoint.
func (s *Store) MergePlanningResult(ctx context.Context, findings []Finding, actions []PlannedAction) error {
	for _, finding := range findings {
		if err := validateFinding(finding); err != nil {
			return err
		}
	}
	for _, action := range actions {
		if err := validatePlannedAction(action, true); err != nil {
			return err
		}
	}
	return s.write(ctx, func(ctx context.Context, db *sql.DB) error {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("ledger: begin merge planning result: %w", err)
		}
		defer func() { _ = tx.Rollback() }()
		for _, finding := range findings {
			var existingRunID string
			err := tx.QueryRowContext(ctx, `SELECT run_id FROM findings WHERE finding_id = ?`, finding.FindingID).Scan(&existingRunID)
			switch {
			case err == nil && existingRunID == finding.RunID:
				continue
			case err == nil:
				return fmt.Errorf("ledger: finding %q belongs to run %q", finding.FindingID, existingRunID)
			case !errors.Is(err, sql.ErrNoRows):
				return fmt.Errorf("ledger: check merged finding %q: %w", finding.FindingID, err)
			}
			if err := insertFindingRow(ctx, tx, finding); err != nil {
				return fmt.Errorf("ledger: merge planning result finding: %w", err)
			}
		}
		for _, action := range actions {
			var existingRunID string
			err := tx.QueryRowContext(ctx, `SELECT run_id FROM planned_actions WHERE action_id = ?`, action.ActionID).Scan(&existingRunID)
			switch {
			case err == nil && existingRunID == action.RunID:
				continue
			case err == nil:
				return fmt.Errorf("ledger: action %q belongs to run %q", action.ActionID, existingRunID)
			case !errors.Is(err, sql.ErrNoRows):
				return fmt.Errorf("ledger: check merged action %q: %w", action.ActionID, err)
			}
			if err := insertPlannedActionRow(ctx, tx, action); err != nil {
				return fmt.Errorf("ledger: merge planning result action: %w", err)
			}
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("ledger: commit merge planning result: %w", err)
		}
		return nil
	})
}

func insertPlannedActionRow(ctx context.Context, db execer, action PlannedAction) error {
	payload, err := encodePlannedActionPayload(action.Action)
	if err != nil {
		return err
	}
	required := 0
	if action.Required {
		required = 1
	}
	_, err = db.ExecContext(ctx, `
INSERT INTO planned_actions (
	action_id, run_id, kind, finding_id, thread_id, planned_at, payload_json, status,
	required, attempts, attempted_at, posted_at, upstream_id, error, failure_class
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		action.ActionID, action.RunID, action.Kind.String(), optionalText(action.FindingID.String()), optionalText(action.ThreadID), encodeTime(action.PlannedAt),
		string(payload), action.Status.String(), required, action.Attempts, encodeOptionalTime(action.AttemptedAt),
		encodeOptionalTime(action.PostedAt), action.UpstreamID, action.Error, action.FailureClass,
	)
	return err
}

func encodePlannedActionPayload(action plannedactions.Action) ([]byte, error) {
	payload, err := action.Payload()
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("ledger: encode %s payload: %w", action.Kind, err)
	}
	return encoded, nil
}

func decodePlannedActionPayload(action *PlannedAction, payload []byte) error {
	var target any
	switch action.Kind {
	case PlannedActionInlineComment:
		action.InlineComment = &plannedactions.InlineCommentPayload{}
		target = action.InlineComment
	case PlannedActionThreadReply:
		action.ThreadReply = &plannedactions.ThreadReplyPayload{}
		target = action.ThreadReply
	case PlannedActionResolveThread:
		action.ResolveThread = &plannedactions.ResolveThreadPayload{}
		target = action.ResolveThread
	case PlannedActionRollupComment:
		action.RollupComment = &plannedactions.RollupCommentPayload{}
		target = action.RollupComment
	case PlannedActionSubmitReview:
		action.SubmitReview = &plannedactions.SubmitReviewPayload{}
		target = action.SubmitReview
	default:
		return fmt.Errorf("ledger: decode unknown planned action kind %q", action.Kind)
	}
	if err := json.Unmarshal(payload, target); err != nil {
		action.InlineComment = nil
		action.ThreadReply = nil
		action.ResolveThread = nil
		action.RollupComment = nil
		action.SubmitReview = nil
		return fmt.Errorf("ledger: decode %s payload: %w", action.Kind, err)
	}
	return nil
}

// ListPlannedActions lists planned actions for a run in stable order.
func (s *Store) ListPlannedActions(ctx context.Context, runID string) ([]PlannedAction, error) {
	if strings.TrimSpace(runID) == "" {
		return nil, invalidInput("run_id", runID)
	}
	if err := s.checkOpen(); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT action_id, run_id, kind, finding_id, thread_id, planned_at, payload_json, status,
	required, attempts, attempted_at, posted_at, upstream_id, error, failure_class
FROM planned_actions WHERE run_id = ? ORDER BY action_id`, runID)
	if err != nil {
		return nil, fmt.Errorf("ledger: list planned actions: %w", err)
	}
	defer rows.Close()

	var actions []PlannedAction
	for rows.Next() {
		action, err := scanPlannedAction(rows)
		if err != nil {
			return nil, err
		}
		actions = append(actions, action)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("ledger: list planned action rows: %w", err)
	}
	return actions, nil
}

// UpdatePlannedAction updates the mutable outbox state for an existing action.
func (s *Store) UpdatePlannedAction(ctx context.Context, action PlannedAction) error {
	if err := validatePlannedAction(action, false); err != nil {
		return err
	}
	return s.write(ctx, func(ctx context.Context, db *sql.DB) error {
		result, err := db.ExecContext(ctx, `
UPDATE planned_actions
SET status = ?, attempts = ?, attempted_at = ?, posted_at = ?, upstream_id = ?, error = ?, failure_class = ?
WHERE action_id = ? AND run_id = ?`,
			action.Status.String(), action.Attempts, encodeOptionalTime(action.AttemptedAt),
			encodeOptionalTime(action.PostedAt), action.UpstreamID, action.Error, action.FailureClass, action.ActionID, action.RunID,
		)
		if err != nil {
			return fmt.Errorf("ledger: update planned action: %w", err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("ledger: update planned action rows affected: %w", err)
		}
		if affected == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// CompleteRun records the terminal post-phase outcome for a run.
func (s *Store) CompleteRun(ctx context.Context, runID string, outcome Outcome, completedAt time.Time) error {
	if strings.TrimSpace(runID) == "" {
		return invalidInput("run_id", runID)
	}
	if !outcome.Valid() {
		return invalidInput("outcome", outcome.String())
	}
	if completedAt.IsZero() {
		return invalidInput("completed_at", "")
	}
	return s.write(ctx, func(ctx context.Context, db *sql.DB) error {
		result, err := db.ExecContext(ctx, `
UPDATE runs
SET outcome = ?, completed_at = ?
WHERE run_id = ?`,
			outcome.String(), encodeTime(completedAt), runID,
		)
		if err != nil {
			return fmt.Errorf("ledger: complete run: %w", err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("ledger: complete run rows affected: %w", err)
		}
		if affected == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// UpsertNamedSession inserts or updates a named provider session row.
func (s *Store) UpsertNamedSession(ctx context.Context, session NamedSession) error {
	if err := validateNamedSession(session); err != nil {
		return err
	}
	return s.write(ctx, func(ctx context.Context, db *sql.DB) error {
		_, err := db.ExecContext(ctx, `
INSERT INTO named_sessions (
	name, profile, provider, adapter, model, host, provider_session_id, durable_session, created_at, last_used_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(name) DO UPDATE SET
	profile = excluded.profile,
	provider = excluded.provider,
	adapter = excluded.adapter,
	model = excluded.model,
	host = excluded.host,
	provider_session_id = excluded.provider_session_id,
	durable_session = excluded.durable_session,
	last_used_at = excluded.last_used_at`,
			session.Name, session.Profile, session.Provider, session.Adapter, session.Model, session.Host,
			session.ProviderSessionID, boolToInt(session.DurableSession), encodeTime(session.CreatedAt), encodeTime(session.LastUsedAt),
		)
		if err != nil {
			return fmt.Errorf("ledger: upsert named session: %w", err)
		}
		return nil
	})
}

// ReplaceReviewerCohort atomically replaces the complete ordered cohort.
func (s *Store) ReplaceReviewerCohort(ctx context.Context, cohort ReviewerCohort) error {
	if err := validateReviewerCohort(cohort); err != nil {
		return err
	}
	return s.write(ctx, func(ctx context.Context, db *sql.DB) error {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("ledger: begin replace reviewer cohort: %w", err)
		}
		defer func() { _ = tx.Rollback() }()
		updatedAt := cohort.UpdatedAt
		if updatedAt.IsZero() {
			updatedAt = cohort.CreatedAt
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO reviewer_cohorts (pr_key, profile, posting_identity, adapter, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(pr_key, profile, posting_identity) DO UPDATE SET
	adapter = excluded.adapter,
	created_at = excluded.created_at,
	updated_at = excluded.updated_at`,
			cohort.Scope.PRKey, cohort.Scope.Profile, cohort.Scope.PostingIdentity, cohort.Adapter,
			encodeTime(cohort.CreatedAt), encodeTime(updatedAt)); err != nil {
			return fmt.Errorf("ledger: replace reviewer cohort: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM reviewer_cohort_members WHERE pr_key = ? AND profile = ? AND posting_identity = ?`,
			cohort.Scope.PRKey, cohort.Scope.Profile, cohort.Scope.PostingIdentity); err != nil {
			return fmt.Errorf("ledger: clear reviewer cohort members: %w", err)
		}
		for position, member := range cohort.Members {
			files, _ := json.Marshal(member.Files)
			allowedFiles, _ := json.Marshal(member.AllowedFiles)
			if _, err := tx.ExecContext(ctx, `
INSERT INTO reviewer_cohort_members (
	pr_key, profile, posting_identity, position, agent_id, assignment_mode,
	files_json, allowed_files_json, model, effort, fast, provider_session_id
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				cohort.Scope.PRKey, cohort.Scope.Profile, cohort.Scope.PostingIdentity, position, member.AgentID,
				string(member.AssignmentMode), string(files), string(allowedFiles), member.Model, member.Effort,
				boolToInt(member.Fast), member.ProviderSessionID); err != nil {
				return fmt.Errorf("ledger: insert reviewer cohort member %q: %w", member.AgentID, err)
			}
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("ledger: commit replace reviewer cohort: %w", err)
		}
		return nil
	})
}

// GetReviewerCohort returns one cohort in its persisted order.
func (s *Store) GetReviewerCohort(ctx context.Context, scope ReviewerCohortScope) (ReviewerCohort, error) {
	if err := validateReviewerCohortScope(scope); err != nil {
		return ReviewerCohort{}, err
	}
	if err := s.checkOpen(); err != nil {
		return ReviewerCohort{}, err
	}
	cohort := ReviewerCohort{Scope: scope}
	var createdAt, updatedAt string
	err := s.db.QueryRowContext(ctx, `
SELECT adapter, created_at, updated_at FROM reviewer_cohorts
WHERE pr_key = ? AND profile = ? AND posting_identity = ?`, scope.PRKey, scope.Profile, scope.PostingIdentity).
		Scan(&cohort.Adapter, &createdAt, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ReviewerCohort{}, ErrNotFound
	}
	if err != nil {
		return ReviewerCohort{}, fmt.Errorf("ledger: get reviewer cohort: %w", err)
	}
	if cohort.CreatedAt, err = parseTime(createdAt); err != nil {
		return ReviewerCohort{}, err
	}
	if cohort.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return ReviewerCohort{}, err
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT agent_id, assignment_mode, files_json, allowed_files_json, model, effort, fast, provider_session_id
FROM reviewer_cohort_members
WHERE pr_key = ? AND profile = ? AND posting_identity = ?
ORDER BY position`, scope.PRKey, scope.Profile, scope.PostingIdentity)
	if err != nil {
		return ReviewerCohort{}, fmt.Errorf("ledger: list reviewer cohort members: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var member ReviewerCohortMember
		var mode, files, allowedFiles string
		var fast int
		if err := rows.Scan(&member.AgentID, &mode, &files, &allowedFiles, &member.Model, &member.Effort, &fast, &member.ProviderSessionID); err != nil {
			return ReviewerCohort{}, fmt.Errorf("ledger: scan reviewer cohort member: %w", err)
		}
		member.AssignmentMode = ReviewerAssignmentMode(mode)
		member.Fast = fast != 0
		if err := json.Unmarshal([]byte(files), &member.Files); err != nil {
			return ReviewerCohort{}, fmt.Errorf("ledger: decode reviewer cohort files: %w", err)
		}
		if err := json.Unmarshal([]byte(allowedFiles), &member.AllowedFiles); err != nil {
			return ReviewerCohort{}, fmt.Errorf("ledger: decode reviewer cohort allowed files: %w", err)
		}
		cohort.Members = append(cohort.Members, member)
	}
	if err := rows.Err(); err != nil {
		return ReviewerCohort{}, fmt.Errorf("ledger: list reviewer cohort members rows: %w", err)
	}
	return cohort, nil
}

// UpdateReviewerCohortSession records the latest provider session for one member.
func (s *Store) UpdateReviewerCohortSession(ctx context.Context, scope ReviewerCohortScope, agentID, providerSessionID string, updatedAt time.Time) error {
	if err := validateReviewerCohortScope(scope); err != nil {
		return err
	}
	if strings.TrimSpace(agentID) == "" || strings.TrimSpace(providerSessionID) == "" || updatedAt.IsZero() {
		return ErrInvalidInput
	}
	return s.write(ctx, func(ctx context.Context, db *sql.DB) error {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("ledger: begin update reviewer cohort session: %w", err)
		}
		defer func() { _ = tx.Rollback() }()
		result, err := tx.ExecContext(ctx, `
UPDATE reviewer_cohort_members SET provider_session_id = ?
WHERE pr_key = ? AND profile = ? AND posting_identity = ? AND agent_id = ?`,
			providerSessionID, scope.PRKey, scope.Profile, scope.PostingIdentity, agentID)
		if err != nil {
			return fmt.Errorf("ledger: update reviewer cohort session: %w", err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("ledger: update reviewer cohort session rows: %w", err)
		}
		if affected == 0 {
			return ErrNotFound
		}
		if _, err := tx.ExecContext(ctx, `
UPDATE reviewer_cohorts SET updated_at = ?
WHERE pr_key = ? AND profile = ? AND posting_identity = ?`, encodeTime(updatedAt), scope.PRKey, scope.Profile, scope.PostingIdentity); err != nil {
			return fmt.Errorf("ledger: update reviewer cohort timestamp: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("ledger: commit reviewer cohort session: %w", err)
		}
		return nil
	})
}

// DeletePR removes a pull request's own row and, by cascade, its reviewer
// cohorts, once no run of the PR remains. It reports whether the row was
// removed; a PR with runs left, or with no row, is left alone.
func (s *Store) DeletePR(ctx context.Context, prKey string) (bool, error) {
	if strings.TrimSpace(prKey) == "" {
		return false, invalidInput("pr_key", prKey)
	}
	var deleted bool
	err := s.write(ctx, func(ctx context.Context, db *sql.DB) error {
		result, err := db.ExecContext(ctx, `DELETE FROM prs WHERE pr_key = ? AND NOT EXISTS (SELECT 1 FROM runs WHERE runs.pr_key = prs.pr_key)`, prKey)
		if err != nil {
			return fmt.Errorf("ledger: delete pr: %w", err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("ledger: delete pr rows affected: %w", err)
		}
		deleted = affected > 0
		return nil
	})
	return deleted, err
}

// DeleteReviewerCohort removes one cohort and its members.
func (s *Store) DeleteReviewerCohort(ctx context.Context, scope ReviewerCohortScope) error {
	if err := validateReviewerCohortScope(scope); err != nil {
		return err
	}
	return s.write(ctx, func(ctx context.Context, db *sql.DB) error {
		_, err := db.ExecContext(ctx, `DELETE FROM reviewer_cohorts WHERE pr_key = ? AND profile = ? AND posting_identity = ?`, scope.PRKey, scope.Profile, scope.PostingIdentity)
		if err != nil {
			return fmt.Errorf("ledger: delete reviewer cohort: %w", err)
		}
		return nil
	})
}

// GetNamedSession returns a named provider session row.
func (s *Store) GetNamedSession(ctx context.Context, name string) (NamedSession, error) {
	if strings.TrimSpace(name) == "" {
		return NamedSession{}, invalidInput("name", name)
	}
	if err := s.checkOpen(); err != nil {
		return NamedSession{}, err
	}
	row := s.db.QueryRowContext(ctx, `
SELECT name, profile, provider, adapter, model, host, provider_session_id, durable_session, created_at, last_used_at
FROM named_sessions WHERE name = ?`, name)
	session, err := scanNamedSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return NamedSession{}, ErrNotFound
	}
	if err != nil {
		return NamedSession{}, fmt.Errorf("ledger: get named session: %w", err)
	}
	return session, nil
}

// ListNamedSessions returns named provider sessions in stable name order.
func (s *Store) ListNamedSessions(ctx context.Context) ([]NamedSession, error) {
	if err := s.checkOpen(); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT name, profile, provider, adapter, model, host, provider_session_id, durable_session, created_at, last_used_at
FROM named_sessions ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("ledger: list named sessions: %w", err)
	}
	defer rows.Close()

	var sessions []NamedSession
	for rows.Next() {
		session, err := scanNamedSession(rows)
		if err != nil {
			return nil, err
		}
		sessions = append(sessions, session)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("ledger: list named sessions rows: %w", err)
	}
	return sessions, nil
}

// DeleteNamedSession deletes a named provider session row.
func (s *Store) DeleteNamedSession(ctx context.Context, name string) error {
	if strings.TrimSpace(name) == "" {
		return invalidInput("name", name)
	}
	return s.write(ctx, func(ctx context.Context, db *sql.DB) error {
		result, err := db.ExecContext(ctx, "DELETE FROM named_sessions WHERE name = ?", name)
		if err != nil {
			return fmt.Errorf("ledger: delete named session: %w", err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("ledger: delete named session rows affected: %w", err)
		}
		if affected == 0 {
			return ErrNotFound
		}
		return nil
	})
}

func validateListRunsForHeadScopeParams(params ListRunsForHeadScopeParams) error {
	required := map[string]string{
		"pr_key":           params.PRKey,
		"sha":              params.SHA,
		"profile":          params.Profile,
		"posting_identity": params.PostingIdentity,
	}
	for name, value := range required {
		if strings.TrimSpace(value) == "" {
			return invalidInput(name, value)
		}
	}
	return nil
}

func validateAllocateRunParams(params AllocateRunParams) error {
	for field, value := range map[string]string{
		"pr_key":           params.PRKey,
		"pr_url":           params.PRURL,
		"sha":              params.SHA,
		"base_sha":         params.BaseSHA,
		"profile":          params.Profile,
		"posting_identity": params.PostingIdentity,
		"artifact_path":    params.ArtifactPath,
	} {
		if strings.TrimSpace(value) == "" {
			return invalidInput(field, value)
		}
	}
	if params.StartedAt.IsZero() {
		return invalidInput("started_at", "")
	}
	if !params.PostMode.Valid() {
		return invalidInput("post_mode", params.PostMode.String())
	}
	return nil
}

func validateSession(session Session) error {
	for field, value := range map[string]string{
		"session_row_id":      session.SessionRowID,
		"run_id":              session.RunID,
		"provider_session_id": session.ProviderSessionID,
		"adapter":             session.Adapter,
		"model":               session.Model,
	} {
		if strings.TrimSpace(value) == "" {
			return invalidInput(field, value)
		}
	}
	if !session.Role.Valid() {
		return invalidInput("role", session.Role.String())
	}
	if session.StartedAt.IsZero() {
		return invalidInput("started_at", "")
	}
	return nil
}

func validateFinding(finding Finding) error {
	for field, value := range map[string]string{
		"finding_id":     finding.FindingID.String(),
		"run_id":         finding.RunID,
		"session_row_id": finding.SessionRowID,
		"file_path":      finding.FilePath,
		"body":           finding.Body,
	} {
		if strings.TrimSpace(value) == "" {
			return invalidInput(field, value)
		}
	}
	if !finding.Severity.Valid() {
		return invalidInput("severity", finding.Severity.String())
	}
	if finding.Side != nil && !finding.Side.Valid() {
		return invalidInput("side", finding.Side.String())
	}
	if !finding.Anchoring.Valid() {
		return invalidInput("anchoring", finding.Anchoring.String())
	}
	return nil
}

func validatePlannedAction(action PlannedAction, requirePayload bool) error {
	for field, value := range map[string]string{
		"action_id": action.ActionID,
		"run_id":    action.RunID,
	} {
		if strings.TrimSpace(value) == "" {
			return invalidInput(field, value)
		}
	}
	if !action.Kind.Valid() {
		return invalidInput("kind", action.Kind.String())
	}
	if !action.Status.Valid() {
		return invalidInput("status", action.Status.String())
	}
	if action.PlannedAt.IsZero() {
		return invalidInput("planned_at", "")
	}
	if action.Attempts < 0 {
		return invalidInput("attempts", fmt.Sprint(action.Attempts))
	}
	if action.FailureClass != nil && !validPlannedActionFailureClass(*action.FailureClass) {
		return invalidInput("failure_class", *action.FailureClass)
	}
	if requirePayload {
		if _, err := action.Payload(); err != nil {
			return errors.Join(ErrInvalidInput, err)
		}
	}
	return nil
}

func validPlannedActionFailureClass(value string) bool {
	switch value {
	case PlannedActionFailureClassTerminal, PlannedActionFailureClassAuth, PlannedActionFailureClassAdvisory:
		return true
	default:
		return false
	}
}

func validateNamedSession(session NamedSession) error {
	for field, value := range map[string]string{
		"name":                session.Name,
		"profile":             session.Profile,
		"provider":            session.Provider,
		"adapter":             session.Adapter,
		"model":               session.Model,
		"host":                session.Host,
		"provider_session_id": session.ProviderSessionID,
	} {
		if strings.TrimSpace(value) == "" {
			return invalidInput(field, value)
		}
	}
	if session.CreatedAt.IsZero() {
		return invalidInput("created_at", "")
	}
	if session.LastUsedAt.IsZero() {
		return invalidInput("last_used_at", "")
	}
	return nil
}

func validateReviewerCohortScope(scope ReviewerCohortScope) error {
	for field, value := range map[string]string{
		"pr_key": scope.PRKey, "profile": scope.Profile, "posting_identity": scope.PostingIdentity,
	} {
		if strings.TrimSpace(value) == "" {
			return invalidInput(field, value)
		}
	}
	return nil
}

func validateReviewerCohort(cohort ReviewerCohort) error {
	if err := validateReviewerCohortScope(cohort.Scope); err != nil {
		return err
	}
	if strings.TrimSpace(cohort.Adapter) == "" {
		return invalidInput("adapter", cohort.Adapter)
	}
	if cohort.CreatedAt.IsZero() || len(cohort.Members) == 0 {
		return ErrInvalidInput
	}
	seen := map[string]bool{}
	for _, member := range cohort.Members {
		if strings.TrimSpace(member.AgentID) == "" || strings.TrimSpace(member.Model) == "" || seen[member.AgentID] {
			return ErrInvalidInput
		}
		seen[member.AgentID] = true
		if member.AssignmentMode != ReviewerAssignmentBroad && member.AssignmentMode != ReviewerAssignmentScoped {
			return invalidInput("assignment_mode", string(member.AssignmentMode))
		}
	}
	return nil
}

func boolToInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func optionalText(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return value
}

func scanRun(row interface{ Scan(...any) error }) (Run, error) {
	var (
		run             Run
		postMode        string
		startedAt       string
		completedAt     sql.Null[string]
		outcome         sql.Null[string]
		blocking, major int
		minor, nits     int
	)
	if err := row.Scan(
		&run.RunID, &run.PRKey, &run.SHA, &run.BaseSHA, &run.Attempt, &run.Profile, &run.PostingIdentity,
		&postMode, &startedAt, &completedAt, &outcome, &run.ArtifactPath,
		&blocking, &major, &minor, &nits,
	); err != nil {
		return Run{}, err
	}
	parsedPostMode, err := ParsePostMode(postMode)
	if err != nil {
		return Run{}, err
	}
	run.PostMode = parsedPostMode
	run.StartedAt, err = parseTime(startedAt)
	if err != nil {
		return Run{}, err
	}
	if completedAt.Valid {
		parsed, err := parseTime(completedAt.V)
		if err != nil {
			return Run{}, err
		}
		run.CompletedAt = &parsed
	}
	if outcome.Valid {
		parsed, err := ParseOutcome(outcome.V)
		if err != nil {
			return Run{}, err
		}
		run.Outcome = &parsed
	}
	run.BlockingCount = blocking
	run.MajorCount = major
	run.MinorCount = minor
	run.NitsCount = nits
	return run, nil
}

func scanSession(row interface{ Scan(...any) error }) (Session, error) {
	var (
		session       Session
		role          string
		agentID       sql.Null[string]
		effort        sql.Null[string]
		startedAt     string
		completedAt   sql.Null[string]
		durationMS    sql.Null[int64]
		tokensIn      sql.Null[int64]
		tokensOut     sql.Null[int64]
		cacheRead     sql.Null[int64]
		cacheCreate   sql.Null[int64]
		cacheCreate5m sql.Null[int64]
		cacheCreate1h sql.Null[int64]
		costUSD       sql.Null[float64]
	)
	if err := row.Scan(
		&session.SessionRowID, &session.RunID, &session.ProviderSessionID, &role, &agentID, &session.Adapter,
		&session.Model, &effort, &startedAt, &completedAt, &durationMS, &tokensIn, &tokensOut,
		&cacheRead, &cacheCreate, &cacheCreate5m, &cacheCreate1h, &costUSD,
	); err != nil {
		return Session{}, err
	}
	parsedRole, err := ParseSessionRole(role)
	if err != nil {
		return Session{}, err
	}
	session.Role = parsedRole
	session.AgentID = ptrFromNull(agentID)
	session.Effort = ptrFromNull(effort)
	session.StartedAt, err = parseTime(startedAt)
	if err != nil {
		return Session{}, err
	}
	session.CompletedAt, err = parseOptionalTime(ptrFromNull(completedAt))
	if err != nil {
		return Session{}, err
	}
	session.DurationMS = ptrFromNull(durationMS)
	session.TokensIn = ptrFromNull(tokensIn)
	session.TokensOut = ptrFromNull(tokensOut)
	session.CacheRead = ptrFromNull(cacheRead)
	session.CacheCreate = ptrFromNull(cacheCreate)
	session.CacheCreate5m = ptrFromNull(cacheCreate5m)
	session.CacheCreate1h = ptrFromNull(cacheCreate1h)
	session.CostUSD = ptrFromNull(costUSD)
	return session, nil
}

func scanFinding(row interface{ Scan(...any) error }) (Finding, error) {
	var (
		finding      Finding
		findingID    string
		severity     string
		side         sql.Null[string]
		line         sql.Null[int64]
		diffPosition sql.Null[int64]
		anchoring    string
	)
	if err := row.Scan(
		&findingID, &finding.RunID, &finding.SessionRowID, &severity, &finding.FilePath,
		&side, &line, &diffPosition, &anchoring, &finding.Body,
	); err != nil {
		return Finding{}, err
	}
	finding.FindingID = review.FindingID(findingID)
	parsedSeverity, err := review.ParseSeverity(severity)
	if err != nil {
		return Finding{}, err
	}
	finding.Severity = parsedSeverity
	if side.Valid {
		parsed, err := review.ParseDiffSide(side.V)
		if err != nil {
			return Finding{}, err
		}
		finding.Side = &parsed
	}
	finding.Line = ptrFromNull(line)
	finding.DiffPosition = ptrFromNull(diffPosition)
	parsedAnchoring, err := review.ParseAnchoring(anchoring)
	if err != nil {
		return Finding{}, err
	}
	finding.Anchoring = parsedAnchoring
	return finding, nil
}

func scanPlannedAction(row interface{ Scan(...any) error }) (PlannedAction, error) {
	var (
		action       PlannedAction
		kind         string
		payloadJSON  string
		findingID    sql.Null[string]
		threadID     sql.Null[string]
		plannedAt    string
		status       string
		required     int
		attemptedAt  sql.Null[string]
		postedAt     sql.Null[string]
		upstreamID   sql.Null[string]
		errorText    sql.Null[string]
		failureClass sql.Null[string]
	)
	if err := row.Scan(
		&action.ActionID, &action.RunID, &kind, &findingID, &threadID, &plannedAt, &payloadJSON,
		&status, &required, &action.Attempts, &attemptedAt, &postedAt, &upstreamID, &errorText, &failureClass,
	); err != nil {
		return PlannedAction{}, err
	}
	parsedKind, err := ParsePlannedActionKind(kind)
	if err != nil {
		return PlannedAction{}, err
	}
	action.Kind = parsedKind
	parsedStatus, err := ParsePlannedActionStatus(status)
	if err != nil {
		return PlannedAction{}, err
	}
	action.Status = parsedStatus
	if findingID.Valid {
		action.FindingID = review.FindingID(findingID.V)
	}
	if threadID.Valid {
		action.ThreadID = threadID.V
	}
	action.PlannedAt, err = parseTime(plannedAt)
	if err != nil {
		return PlannedAction{}, err
	}
	action.Required = required != 0
	action.AttemptedAt, err = parseOptionalTime(ptrFromNull(attemptedAt))
	if err != nil {
		return PlannedAction{}, err
	}
	action.PostedAt, err = parseOptionalTime(ptrFromNull(postedAt))
	if err != nil {
		return PlannedAction{}, err
	}
	action.UpstreamID = ptrFromNull(upstreamID)
	action.Error = ptrFromNull(errorText)
	if failureClass.Valid {
		if !validPlannedActionFailureClass(failureClass.V) {
			return PlannedAction{}, invalidInput("failure_class", failureClass.V)
		}
		value := failureClass.V
		action.FailureClass = &value
	}
	action.PayloadDecodeError = decodePlannedActionPayload(&action, []byte(payloadJSON))
	return action, nil
}

func scanNamedSession(row interface{ Scan(...any) error }) (NamedSession, error) {
	var session NamedSession
	var createdAt, lastUsedAt string
	var durableSession int
	if err := row.Scan(
		&session.Name, &session.Profile, &session.Provider, &session.Adapter, &session.Model, &session.Host,
		&session.ProviderSessionID, &durableSession, &createdAt, &lastUsedAt,
	); err != nil {
		return NamedSession{}, err
	}
	parsedCreated, err := parseTime(createdAt)
	if err != nil {
		return NamedSession{}, err
	}
	parsedLastUsed, err := parseTime(lastUsedAt)
	if err != nil {
		return NamedSession{}, err
	}
	session.DurableSession = durableSession != 0
	session.CreatedAt = parsedCreated
	session.LastUsedAt = parsedLastUsed
	return session, nil
}

func encodeTime(value time.Time) string {
	return value.UTC().Format(time.RFC3339Nano)
}

func encodeOptionalTime(value *time.Time) any {
	if value == nil {
		return nil
	}
	return encodeTime(*value)
}

func parseTime(value string) (time.Time, error) {
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("ledger: parse time %q: %w", value, err)
	}
	return parsed, nil
}

func parseOptionalTime(value *string) (*time.Time, error) {
	if value == nil {
		return nil, nil
	}
	parsed, err := parseTime(*value)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

func ptrFromNull[T any](value sql.Null[T]) *T {
	if !value.Valid {
		return nil
	}
	return &value.V
}

func normalizeStorageValue(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

func invalidInput(field, value string) error {
	return fmt.Errorf("%w: %s %q", ErrInvalidInput, field, value)
}

func isSQLiteConstraintError(err error) bool {
	var sqliteErr *sqlite.Error
	if !errors.As(err, &sqliteErr) {
		return false
	}
	return sqliteErr.Code()&0xff == sqlite3.SQLITE_CONSTRAINT
}

func isResumeAttemptConstraintError(err error) bool {
	message := err.Error()
	for _, column := range []string{
		"runs.pr_key",
		"runs.sha",
		"runs.base_sha",
		"runs.profile",
		"runs.posting_identity",
		"runs.attempt",
	} {
		if !strings.Contains(message, column) {
			return false
		}
	}
	return true
}

var schemaStatements = []string{
	`CREATE TABLE prs (
  pr_key         TEXT PRIMARY KEY,
  pr_url         TEXT NOT NULL,
  first_seen_at  TEXT NOT NULL
)`,
	`CREATE TABLE runs (
  run_id         TEXT PRIMARY KEY,
  pr_key         TEXT NOT NULL REFERENCES prs(pr_key),
  sha            TEXT NOT NULL,
  base_sha       TEXT NOT NULL,
  attempt        INTEGER NOT NULL,
  profile        TEXT NOT NULL,
  posting_identity TEXT NOT NULL,
  post_mode      TEXT NOT NULL DEFAULT 'live',
  started_at     TEXT NOT NULL,
  completed_at   TEXT,
  outcome        TEXT,
  artifact_path  TEXT NOT NULL,
  blocking_count INTEGER NOT NULL DEFAULT 0,
  major_count    INTEGER NOT NULL DEFAULT 0,
  minor_count    INTEGER NOT NULL DEFAULT 0,
  nits_count     INTEGER NOT NULL DEFAULT 0,
  UNIQUE(pr_key, sha, base_sha, profile, posting_identity, attempt)
)`,
	`CREATE INDEX runs_pr_sha ON runs(pr_key, sha)`,
	`CREATE INDEX runs_resume ON runs(pr_key, sha, base_sha, profile, posting_identity, post_mode, outcome)`,
	`CREATE INDEX runs_started_at ON runs(started_at)`,
	`CREATE TABLE sessions (
  session_row_id      TEXT PRIMARY KEY,
  run_id              TEXT NOT NULL REFERENCES runs(run_id) ON DELETE CASCADE,
  provider_session_id TEXT NOT NULL,
  role                TEXT NOT NULL,
  agent_id            TEXT,
  adapter             TEXT NOT NULL,
  model               TEXT NOT NULL,
  effort              TEXT,
  started_at          TEXT NOT NULL,
  completed_at        TEXT,
  duration_ms         INTEGER,
  tokens_in           INTEGER,
  tokens_out          INTEGER,
  cache_read          INTEGER,
  cache_create        INTEGER,
  cost_usd            REAL
)`,
	`CREATE INDEX sessions_run ON sessions(run_id)`,
	`CREATE INDEX sessions_provider ON sessions(provider_session_id)`,
	`CREATE TABLE findings (
  finding_id     TEXT PRIMARY KEY,
  run_id         TEXT NOT NULL REFERENCES runs(run_id) ON DELETE CASCADE,
  session_row_id TEXT NOT NULL REFERENCES sessions(session_row_id) ON DELETE CASCADE,
  severity       TEXT NOT NULL,
  file_path      TEXT NOT NULL,
  side           TEXT,
  line           INTEGER,
  diff_position  INTEGER,
  anchoring      TEXT NOT NULL,
  body           TEXT NOT NULL
)`,
	`CREATE INDEX findings_run ON findings(run_id)`,
	`CREATE TABLE planned_actions (
  action_id      TEXT PRIMARY KEY,
  run_id         TEXT NOT NULL REFERENCES runs(run_id) ON DELETE CASCADE,
  kind           TEXT NOT NULL,
  finding_id     TEXT REFERENCES findings(finding_id) ON DELETE CASCADE,
  thread_id      TEXT,
  planned_at     TEXT NOT NULL,
  payload_json   TEXT NOT NULL,
  status         TEXT NOT NULL,
  required       INTEGER NOT NULL DEFAULT 0,
  attempts       INTEGER NOT NULL DEFAULT 0,
  attempted_at   TEXT,
  posted_at      TEXT,
  upstream_id    TEXT,
  error          TEXT
)`,
	`CREATE INDEX planned_actions_run ON planned_actions(run_id)`,
	`CREATE INDEX planned_actions_status ON planned_actions(status)`,
	`CREATE TABLE named_sessions (
  name           TEXT PRIMARY KEY,
  profile        TEXT NOT NULL,
  provider       TEXT NOT NULL,
  adapter        TEXT NOT NULL,
  model          TEXT NOT NULL,
  host           TEXT NOT NULL,
  provider_session_id TEXT NOT NULL,
  created_at     TEXT NOT NULL,
  last_used_at   TEXT NOT NULL
)`,
}

var reviewerCohortSchemaStatements = []string{
	`CREATE TABLE reviewer_cohorts (
  pr_key           TEXT NOT NULL REFERENCES prs(pr_key) ON DELETE CASCADE,
  profile          TEXT NOT NULL,
  posting_identity TEXT NOT NULL,
  adapter          TEXT NOT NULL,
  created_at       TEXT NOT NULL,
  updated_at       TEXT NOT NULL,
  PRIMARY KEY(pr_key, profile, posting_identity)
)`,
	`CREATE TABLE reviewer_cohort_members (
  pr_key              TEXT NOT NULL,
  profile             TEXT NOT NULL,
  posting_identity    TEXT NOT NULL,
  position            INTEGER NOT NULL,
  agent_id            TEXT NOT NULL,
  assignment_mode     TEXT NOT NULL,
  files_json          TEXT NOT NULL,
  allowed_files_json  TEXT NOT NULL,
  model               TEXT NOT NULL,
  effort              TEXT NOT NULL,
  fast                INTEGER NOT NULL DEFAULT 0,
  provider_session_id TEXT NOT NULL DEFAULT '',
  PRIMARY KEY(pr_key, profile, posting_identity, agent_id),
  UNIQUE(pr_key, profile, posting_identity, position),
  FOREIGN KEY(pr_key, profile, posting_identity)
    REFERENCES reviewer_cohorts(pr_key, profile, posting_identity) ON DELETE CASCADE
)`,
}
