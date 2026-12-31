package ledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-cli-collective/codereview-cli/internal/plannedactions"
	"github.com/open-cli-collective/codereview-cli/internal/review"
	_ "modernc.org/sqlite"
)

func TestOpenMigratesFreshDatabaseAndAppliesStartupContract(t *testing.T) {
	store := openStore(t)

	if version := queryInt(t, store.db, "SELECT schema_version FROM meta"); version != SchemaVersion {
		t.Fatalf("schema_version = %d, want %d", version, SchemaVersion)
	}
	assertSQLitePragmas(t, store.db)
	if got := queryString(t, store.db, "PRAGMA journal_mode"); got != "wal" {
		t.Fatalf("PRAGMA journal_mode = %q, want wal", got)
	}

	for _, table := range []string{"prs", "runs", "sessions", "findings", "planned_actions", "named_sessions", "reviewer_cohorts", "reviewer_cohort_members"} {
		if !tableExists(t, store.db, table) {
			t.Fatalf("table %s does not exist", table)
		}
	}
	for _, index := range []string{"runs_pr_sha", "runs_resume", "runs_started_at", "sessions_run", "sessions_provider", "findings_run", "planned_actions_run", "planned_actions_status"} {
		if !indexExists(t, store.db, index) {
			t.Fatalf("index %s does not exist", index)
		}
	}
	if !columnExists(t, store.db, "planned_actions", "failure_class") {
		t.Fatal("planned_actions.failure_class column does not exist")
	}
	for _, column := range []string{"cache_create", "cache_create_5m", "cache_create_1h"} {
		if !columnExists(t, store.db, "sessions", column) {
			t.Fatalf("sessions.%s column does not exist", column)
		}
	}
	wantResumeIndex := []string{"pr_key", "sha", "base_sha", "profile", "posting_identity", "post_mode", "outcome"}
	if got := indexColumns(t, store.db, "runs_resume"); !reflect.DeepEqual(got, wantResumeIndex) {
		t.Fatalf("runs_resume columns = %#v, want %#v", got, wantResumeIndex)
	}
}

func TestOpenAppliesPerConnectionPragmasFromDSN(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	dsn, err := sqliteDataSourceName(path)
	if err != nil {
		t.Fatalf("sqliteDataSourceName: %v", err)
	}

	// A connection dialed from the DSN alone must already carry the
	// per-connection pragmas. This is what protects connections that
	// database/sql dials after discarding one, which never run
	// configureSQLite.
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("sql.Open(%q): %v", dsn, err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Fatalf("close DSN connection: %v", err)
		}
	})
	assertSQLitePragmas(t, db)

	// Open must expose the same values on the connection it uses.
	store := openStoreAt(t, path)
	assertSQLitePragmas(t, store.db)
}

func TestOpenReappliesPragmasAfterCanceledQuery(t *testing.T) {
	name := "ledger #&%.db"
	if runtime.GOOS != "windows" {
		name = "ledger #?&%.db"
	}
	path := filepath.Join(t.TempDir(), name)
	store := openStoreAt(t, path)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("ledger file at requested path: %v", err)
	}
	run := allocateRun(t, store, validAllocateRunParams())
	session := validSession(run.RunID)
	insertSession(t, store, session)
	insertFinding(t, store, validFinding(run.RunID, session.SessionRowID))
	insertPlannedAction(t, store, validPlannedAction(run.RunID))

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := store.db.ExecContext(ctx, `WITH RECURSIVE cnt(x) AS (
		VALUES(0) UNION ALL SELECT x+1 FROM cnt WHERE x < 1000000000
	) SELECT sum(x) FROM cnt`); err == nil {
		t.Fatal("canceled query error = nil, want cancellation")
	}

	assertSQLitePragmas(t, store.db)
	if err := store.DeleteRun(context.Background(), run.RunID); err != nil {
		t.Fatalf("DeleteRun after cancellation: %v", err)
	}
	for _, table := range []string{"sessions", "findings", "planned_actions"} {
		if count := queryInt(t, store.db, "SELECT COUNT(*) FROM "+table); count != 0 {
			t.Fatalf("%s count after cascade = %d, want 0", table, count)
		}
	}
}

func TestOpenConcurrentOnSamePathSucceeds(t *testing.T) {
	const openers = 8

	path := filepath.Join(t.TempDir(), "ledger.db")
	start := make(chan struct{})
	errs := make([]error, openers)
	stores := make([]*Store, openers)

	var wg sync.WaitGroup
	for i := range openers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			stores[i], errs[i] = Open(context.Background(), path)
		}()
	}

	// Release every opener at once so they genuinely race for the WAL lock.
	close(start)
	wg.Wait()

	t.Cleanup(func() {
		for _, store := range stores {
			if store == nil {
				continue
			}
			if err := store.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		}
	})

	failures := make([]error, 0, openers)
	for i, err := range errs {
		if err != nil {
			failures = append(failures, fmt.Errorf("opener %d: %w", i, err))
		}
	}
	if len(failures) > 0 {
		t.Fatalf("%d/%d concurrent Open calls failed:\n%v", len(failures), openers, errors.Join(failures...))
	}

	// A racing open must not merely avoid erroring; it must land on a fully
	// migrated database in WAL mode.
	wantVersion := SchemaVersion
	for i, store := range stores {
		var version int
		if err := store.db.QueryRowContext(context.Background(), "SELECT schema_version FROM meta").Scan(&version); err != nil {
			t.Fatalf("opener %d: read schema_version: %v", i, err)
		}
		if version != wantVersion {
			t.Fatalf("opener %d: schema_version = %d, want %d", i, version, wantVersion)
		}
		var mode string
		if err := store.db.QueryRowContext(context.Background(), "PRAGMA journal_mode").Scan(&mode); err != nil {
			t.Fatalf("opener %d: read journal_mode: %v", i, err)
		}
		if strings.ToLower(mode) != "wal" {
			t.Fatalf("opener %d: journal_mode = %q, want wal", i, mode)
		}
	}
}

func assertSQLitePragmas(t *testing.T, db *sql.DB) {
	t.Helper()

	if got := queryInt(t, db, "PRAGMA busy_timeout"); int64(got) != DefaultBusyTimeout.Milliseconds() {
		t.Fatalf("PRAGMA busy_timeout = %d, want %d", got, DefaultBusyTimeout.Milliseconds())
	}
	if got := queryInt(t, db, "PRAGMA foreign_keys"); got != 1 {
		t.Fatalf("PRAGMA foreign_keys = %d, want 1", got)
	}
}

func TestReviewerCohortReplaceAndSessionUpdateAreAtomic(t *testing.T) {
	store := openStore(t)
	ctx := context.Background()
	run := allocateRun(t, store, validAllocateRunParams())
	scope := ReviewerCohortScope{PRKey: run.PRKey, Profile: run.Profile, PostingIdentity: run.PostingIdentity}
	first := ReviewerCohort{
		Scope: scope, Adapter: "codex_cli", CreatedAt: time.Date(2026, 7, 31, 10, 0, 0, 0, time.UTC),
		Members: []ReviewerCohortMember{
			{AgentID: "repo:go", AssignmentMode: ReviewerAssignmentScoped, Files: []string{"main.go"}, AllowedFiles: []string{"main.go"}, Model: "gpt-5.5", Effort: "high", ProviderSessionID: "go-1"},
			{AgentID: "shared:security", AssignmentMode: ReviewerAssignmentBroad, Model: "gpt-5.5", Effort: "high", ProviderSessionID: "security-1"},
		},
	}
	if err := store.ReplaceReviewerCohort(ctx, first); err != nil {
		t.Fatalf("ReplaceReviewerCohort first: %v", err)
	}

	second := first
	second.Members = []ReviewerCohortMember{{AgentID: "repo:docs", AssignmentMode: ReviewerAssignmentScoped, Files: []string{"README.md"}, AllowedFiles: []string{"README.md"}, Model: "gpt-5.5", Effort: "medium"}}
	if err := store.ReplaceReviewerCohort(ctx, second); err != nil {
		t.Fatalf("ReplaceReviewerCohort second: %v", err)
	}
	if err := store.UpdateReviewerCohortSession(ctx, scope, "repo:docs", "docs-2", time.Date(2026, 7, 31, 10, 5, 0, 0, time.UTC)); err != nil {
		t.Fatalf("UpdateReviewerCohortSession: %v", err)
	}

	got, err := store.GetReviewerCohort(ctx, scope)
	if err != nil {
		t.Fatalf("GetReviewerCohort: %v", err)
	}
	second.Members[0].ProviderSessionID = "docs-2"
	second.UpdatedAt = time.Date(2026, 7, 31, 10, 5, 0, 0, time.UTC)
	if !reflect.DeepEqual(got, second) {
		t.Fatalf("GetReviewerCohort = %#v, want %#v", got, second)
	}
	if count := queryInt(t, store.db, "SELECT COUNT(*) FROM reviewer_cohort_members"); count != 1 {
		t.Fatalf("reviewer cohort member count = %d, want atomic replacement count 1", count)
	}
}

func TestReviewerCohortConcurrentSessionUpdatesDoNotClobberSiblings(t *testing.T) {
	store := openStore(t)
	ctx := context.Background()
	run := allocateRun(t, store, validAllocateRunParams())
	scope := ReviewerCohortScope{PRKey: run.PRKey, Profile: run.Profile, PostingIdentity: run.PostingIdentity}
	cohort := ReviewerCohort{Scope: scope, Adapter: "codex_cli", CreatedAt: time.Date(2026, 7, 31, 10, 0, 0, 0, time.UTC), Members: []ReviewerCohortMember{
		{AgentID: "repo:go", AssignmentMode: ReviewerAssignmentBroad, Model: "gpt-5.5", Effort: "high"},
		{AgentID: "repo:test", AssignmentMode: ReviewerAssignmentBroad, Model: "gpt-5.5", Effort: "high"},
	}}
	if err := store.ReplaceReviewerCohort(ctx, cohort); err != nil {
		t.Fatalf("ReplaceReviewerCohort: %v", err)
	}

	var wg sync.WaitGroup
	for agent, session := range map[string]string{"repo:go": "go-session", "repo:test": "test-session"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := store.UpdateReviewerCohortSession(ctx, scope, agent, session, time.Date(2026, 7, 31, 10, 5, 0, 0, time.UTC)); err != nil {
				t.Errorf("UpdateReviewerCohortSession(%s): %v", agent, err)
			}
		}()
	}
	wg.Wait()

	got, err := store.GetReviewerCohort(ctx, scope)
	if err != nil {
		t.Fatalf("GetReviewerCohort: %v", err)
	}
	if got.Members[0].ProviderSessionID != "go-session" || got.Members[1].ProviderSessionID != "test-session" {
		t.Fatalf("reviewer sessions = %#v, want both concurrent updates", got.Members)
	}
}

func TestMergePlanningResultPreservesCheckpointActionState(t *testing.T) {
	store := openStore(t)
	run := allocateRun(t, store, validAllocateRunParams())
	session := validSession(run.RunID)
	insertSession(t, store, session)
	finding := validFinding(run.RunID, session.SessionRowID)
	insertFinding(t, store, finding)
	checkpoint := validPlannedAction(run.RunID)
	checkpoint.ActionID = "thread-reply"
	checkpoint.Kind = PlannedActionThreadReply
	checkpoint.FindingID = ""
	checkpoint.ThreadID = "thread-1"
	checkpoint.RollupComment = nil
	checkpoint.ThreadReply = &plannedactions.ThreadReplyPayload{Body: "summary", Summary: true}
	checkpoint.Status = PlannedActionPosted
	checkpoint.Attempts = 1
	postedAt := time.Date(2026, 7, 31, 11, 0, 0, 0, time.UTC)
	checkpoint.PostedAt = &postedAt
	checkpoint.UpstreamID = strPtr("comment-1")
	if err := store.InsertPlannedAction(context.Background(), checkpoint); err != nil {
		t.Fatalf("InsertPlannedAction: %v", err)
	}
	final := validPlannedAction(run.RunID)
	final.ActionID = "submit-review"
	final.Kind = PlannedActionSubmitReview
	final.FindingID = ""
	final.RollupComment = nil
	final.SubmitReview = &plannedactions.SubmitReviewPayload{Body: "review", Event: review.ReviewEventComment}

	if err := store.MergePlanningResult(context.Background(), []Finding{finding}, []PlannedAction{checkpoint, final}); err != nil {
		t.Fatalf("MergePlanningResult: %v", err)
	}
	findings, err := store.ListFindings(context.Background(), run.RunID)
	if err != nil || len(findings) != 1 {
		t.Fatalf("merged findings = %#v, err = %v, want one unchanged finding", findings, err)
	}
	actions, err := store.ListPlannedActions(context.Background(), run.RunID)
	if err != nil {
		t.Fatalf("ListPlannedActions: %v", err)
	}
	if len(actions) != 2 || actions[0].ActionID != "submit-review" || actions[1].Status != PlannedActionPosted || actions[1].Attempts != 1 {
		t.Fatalf("merged actions = %#v, want final action plus unchanged posted checkpoint", actions)
	}
}

func TestOpenMigratesVersion1LedgerAndPreservesPlannedActions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	plannedAt := time.Date(2026, 5, 30, 12, 2, 0, 0, time.UTC)
	seedVersion1Ledger(t, path, plannedAt)

	store := openStoreAt(t, path)
	if version := queryInt(t, store.db, "SELECT schema_version FROM meta"); version != SchemaVersion {
		t.Fatalf("schema_version = %d, want %d", version, SchemaVersion)
	}
	if !columnExists(t, store.db, "planned_actions", "failure_class") {
		t.Fatal("planned_actions.failure_class column does not exist")
	}
	sessions, err := store.ListSessionsForRun(context.Background(), "run-1")
	if err != nil || len(sessions) != 1 {
		t.Fatalf("ListSessionsForRun after migration = %#v, err = %v, want one session", sessions, err)
	}
	if sessions[0].CacheCreate == nil || *sessions[0].CacheCreate != 17 || sessions[0].CacheCreate5m != nil || sessions[0].CacheCreate1h != nil {
		t.Fatalf("migrated cache creation = %#v, want aggregate 17 with nullable TTL buckets", sessions[0])
	}

	actions, err := store.ListPlannedActions(context.Background(), "run-1")
	if err != nil {
		t.Fatalf("ListPlannedActions: %v", err)
	}
	want := PlannedAction{
		Action: plannedactions.Action{
			ActionID:      "action-1",
			Kind:          PlannedActionRollupComment,
			PlannedAt:     plannedAt,
			RollupComment: &plannedactions.RollupCommentPayload{Body: "hello"},
			Status:        PlannedActionPending,
			Required:      true,
		},
		RunID: "run-1",
	}
	if !reflect.DeepEqual(actions, []PlannedAction{want}) {
		t.Fatalf("ListPlannedActions after migration = %#v, want %#v", actions, []PlannedAction{want})
	}

	actions[0].Status = PlannedActionFailedTerminal
	actions[0].Error = strPtr("auth failed")
	actions[0].FailureClass = strPtr(PlannedActionFailureClassAuth)
	if err := store.UpdatePlannedAction(context.Background(), actions[0]); err != nil {
		t.Fatalf("UpdatePlannedAction: %v", err)
	}
	updated, err := store.ListPlannedActions(context.Background(), "run-1")
	if err != nil {
		t.Fatalf("ListPlannedActions after update: %v", err)
	}
	if !reflect.DeepEqual(updated, actions) {
		t.Fatalf("ListPlannedActions after failure_class update = %#v, want %#v", updated, actions)
	}
}

func TestOpenMigratesVersion2LedgerAndPreservesLegacyNamedSessions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	createdAt := time.Date(2026, 5, 30, 12, 3, 0, 0, time.UTC)
	lastUsedAt := time.Date(2026, 5, 30, 12, 4, 0, 0, time.UTC)
	seedVersion2LedgerWithNamedSession(t, path, createdAt, lastUsedAt)

	store := openStoreAt(t, path)
	if version := queryInt(t, store.db, "SELECT schema_version FROM meta"); version != SchemaVersion {
		t.Fatalf("schema_version = %d, want %d", version, SchemaVersion)
	}
	if !columnExists(t, store.db, "named_sessions", "durable_session") {
		t.Fatal("named_sessions.durable_session column does not exist")
	}

	got, err := store.GetNamedSession(context.Background(), "daily")
	if err != nil {
		t.Fatalf("GetNamedSession: %v", err)
	}
	want := NamedSession{
		Name:              "daily",
		Profile:           "home",
		Provider:          "anthropic",
		Adapter:           "claude_cli",
		Model:             "claude-sonnet-4-6",
		Host:              "github.com",
		ProviderSessionID: "provider-session-1",
		DurableSession:    false,
		CreatedAt:         createdAt,
		LastUsedAt:        lastUsedAt,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("GetNamedSession after migration = %#v, want %#v", got, want)
	}
}

func TestForeignKeyCascadeDeletesRunChildren(t *testing.T) {
	store := openStore(t)
	ctx := context.Background()
	run := allocateRun(t, store, validAllocateRunParams())
	session := validSession(run.RunID)
	insertSession(t, store, session)
	insertFinding(t, store, validFinding(run.RunID, session.SessionRowID))
	insertPlannedAction(t, store, validPlannedAction(run.RunID))

	if err := store.DeleteRun(ctx, run.RunID); err != nil {
		t.Fatalf("DeleteRun: %v", err)
	}

	if _, err := store.GetRun(ctx, run.RunID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetRun after delete error = %v, want ErrNotFound", err)
	}
	if count := queryInt(t, store.db, "SELECT COUNT(*) FROM sessions"); count != 0 {
		t.Fatalf("sessions count = %d, want 0", count)
	}
	if count := queryInt(t, store.db, "SELECT COUNT(*) FROM findings"); count != 0 {
		t.Fatalf("findings count = %d, want 0", count)
	}
	if count := queryInt(t, store.db, "SELECT COUNT(*) FROM planned_actions"); count != 0 {
		t.Fatalf("planned_actions count = %d, want 0", count)
	}
}

func TestForeignKeyCascadeDeletesSessionChildren(t *testing.T) {
	store := openStore(t)
	run := allocateRun(t, store, validAllocateRunParams())
	session := validSession(run.RunID)
	insertSession(t, store, session)
	insertFinding(t, store, validFinding(run.RunID, session.SessionRowID))
	insertPlannedAction(t, store, validPlannedAction(run.RunID))

	execSQL(t, store.db, "DELETE FROM sessions WHERE session_row_id = ?", session.SessionRowID)

	if count := queryInt(t, store.db, "SELECT COUNT(*) FROM runs"); count != 1 {
		t.Fatalf("runs count = %d, want 1", count)
	}
	if count := queryInt(t, store.db, "SELECT COUNT(*) FROM sessions"); count != 0 {
		t.Fatalf("sessions count = %d, want 0", count)
	}
	if count := queryInt(t, store.db, "SELECT COUNT(*) FROM findings"); count != 0 {
		t.Fatalf("findings count = %d, want 0", count)
	}
	if count := queryInt(t, store.db, "SELECT COUNT(*) FROM planned_actions"); count != 0 {
		t.Fatalf("planned_actions count = %d, want 0", count)
	}
}

func TestRunUniqueResumeAttemptConstraint(t *testing.T) {
	store := openStore(t)
	run := allocateRun(t, store, validAllocateRunParams())

	_, err := store.db.ExecContext(
		context.Background(),
		`INSERT INTO runs (
			run_id, pr_key, sha, base_sha, attempt, profile, posting_identity, post_mode,
			started_at, artifact_path
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"manual-run", run.PRKey, run.SHA, run.BaseSHA, run.Attempt, run.Profile, run.PostingIdentity,
		run.PostMode.String(), encodeTime(run.StartedAt), "/tmp/manual",
	)
	if err == nil {
		t.Fatal("duplicate resume attempt insert error = nil, want unique constraint failure")
	}
}

func TestAllocateRunAllocatesSequentialAttempts(t *testing.T) {
	store := openStore(t)
	params := validAllocateRunParams()

	first := allocateRun(t, store, params)
	params.RunID = ""
	params.StartedAt = params.StartedAt.Add(time.Minute)
	params.ArtifactPath = "/tmp/run-2"
	second := allocateRun(t, store, params)

	if first.Attempt != 1 {
		t.Fatalf("first attempt = %d, want 1", first.Attempt)
	}
	if second.Attempt != 2 {
		t.Fatalf("second attempt = %d, want 2", second.Attempt)
	}
}

func TestAllocateRunSeparatesAttemptSequencesByResumeKey(t *testing.T) {
	store := openStore(t)
	base := validAllocateRunParams()
	baseRun := allocateRun(t, store, base)
	if baseRun.Attempt != 1 {
		t.Fatalf("base attempt = %d, want 1", baseRun.Attempt)
	}

	tests := []struct {
		name   string
		mutate func(*AllocateRunParams)
	}{
		{name: "pr key", mutate: func(p *AllocateRunParams) { p.PRKey = "github_other_repo_1" }},
		{name: "sha", mutate: func(p *AllocateRunParams) { p.SHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" }},
		{name: "base sha", mutate: func(p *AllocateRunParams) { p.BaseSHA = "cccccccccccccccccccccccccccccccccccccccc" }},
		{name: "profile", mutate: func(p *AllocateRunParams) { p.Profile = "other" }},
		{name: "posting identity", mutate: func(p *AllocateRunParams) { p.PostingIdentity = "other@example.com" }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			params := base
			params.RunID = ""
			params.ArtifactPath = filepath.Join("/tmp", tt.name)
			tt.mutate(&params)

			run := allocateRun(t, store, params)
			if run.Attempt != 1 {
				t.Fatalf("attempt = %d, want independent sequence at 1", run.Attempt)
			}
		})
	}
}

func TestListRunsForHeadScope(t *testing.T) {
	store := openStore(t)
	base := validAllocateRunParams()
	first := allocateRun(t, store, base)

	secondParams := base
	secondParams.RunID = ""
	secondParams.StartedAt = secondParams.StartedAt.Add(time.Minute)
	secondParams.ArtifactPath = "/tmp/run-2"
	second := allocateRun(t, store, secondParams)

	staleParams := base
	staleParams.RunID = "run-stale"
	staleParams.BaseSHA = "cccccccccccccccccccccccccccccccccccccccc"
	staleParams.ArtifactPath = "/tmp/run-stale"
	stale := allocateRun(t, store, staleParams)

	for _, mutate := range []func(*AllocateRunParams){
		func(p *AllocateRunParams) {
			p.RunID = "run-other-head"
			p.SHA = "dddddddddddddddddddddddddddddddddddddddd"
		},
		func(p *AllocateRunParams) { p.RunID = "run-other-profile"; p.Profile = "other" },
		func(p *AllocateRunParams) { p.RunID = "run-other-identity"; p.PostingIdentity = "other@example.com" },
	} {
		params := base
		params.ArtifactPath = "/tmp/" + params.RunID
		mutate(&params)
		allocateRun(t, store, params)
	}

	got, err := store.ListRunsForHeadScope(context.Background(), ListRunsForHeadScopeParams{
		PRKey:           base.PRKey,
		SHA:             base.SHA,
		Profile:         base.Profile,
		PostingIdentity: base.PostingIdentity,
	})
	if err != nil {
		t.Fatalf("ListRunsForHeadScope: %v", err)
	}
	wantIDs := []string{second.RunID, first.RunID, stale.RunID}
	if gotIDs := runIDs(got); !reflect.DeepEqual(gotIDs, wantIDs) {
		t.Fatalf("ListRunsForHeadScope IDs = %#v, want %#v", gotIDs, wantIDs)
	}
}

func TestListRunsForHeadScopeValidation(t *testing.T) {
	store := openStore(t)
	valid := ListRunsForHeadScopeParams{
		PRKey:           "github_open-cli_codereview-cli_36",
		SHA:             "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Profile:         "default",
		PostingIdentity: "reviewer@example.com",
	}
	tests := []struct {
		name   string
		mutate func(*ListRunsForHeadScopeParams)
	}{
		{name: "pr key", mutate: func(p *ListRunsForHeadScopeParams) { p.PRKey = "" }},
		{name: "sha", mutate: func(p *ListRunsForHeadScopeParams) { p.SHA = "" }},
		{name: "profile", mutate: func(p *ListRunsForHeadScopeParams) { p.Profile = "" }},
		{name: "posting identity", mutate: func(p *ListRunsForHeadScopeParams) { p.PostingIdentity = "" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			params := valid
			tt.mutate(&params)
			if _, err := store.ListRunsForHeadScope(context.Background(), params); !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("ListRunsForHeadScope error = %v, want ErrInvalidInput", err)
			}
		})
	}
}

func TestListRunsNewestFirstStable(t *testing.T) {
	store := openStore(t)
	base := validAllocateRunParams()
	oldest := allocateRun(t, store, base)

	dryRunParams := base
	dryRunParams.RunID = "run-dry"
	dryRunParams.StartedAt = base.StartedAt.Add(2 * time.Minute)
	dryRunParams.PostMode = PostModeDryRun
	dryRunParams.ArtifactPath = "/tmp/run-dry"
	dryRun := allocateRun(t, store, dryRunParams)

	tieParams := base
	tieParams.RunID = "run-alpha"
	tieParams.StartedAt = base.StartedAt.Add(time.Minute)
	tieParams.ArtifactPath = "/tmp/run-alpha"
	tieAlpha := allocateRun(t, store, tieParams)

	tieParams.RunID = "run-beta"
	tieParams.ArtifactPath = "/tmp/run-beta"
	tieBeta := allocateRun(t, store, tieParams)

	got, err := store.ListRuns(context.Background())
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	wantIDs := []string{dryRun.RunID, tieAlpha.RunID, tieBeta.RunID, oldest.RunID}
	if gotIDs := runIDs(got); !reflect.DeepEqual(gotIDs, wantIDs) {
		t.Fatalf("ListRuns IDs = %#v, want %#v", gotIDs, wantIDs)
	}
}

func TestAllocateRunConcurrentSameKey(t *testing.T) {
	store := openStore(t)
	ctx := context.Background()
	params := validAllocateRunParams()

	const callers = 2
	var wg sync.WaitGroup
	results := make(chan Run, callers)
	errs := make(chan error, callers)
	for i := range callers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			p := params
			p.RunID = ""
			p.ArtifactPath = filepath.Join("/tmp", "concurrent", strconv.Itoa(i))
			run, err := store.AllocateRun(ctx, p)
			if err != nil {
				errs <- err
				return
			}
			results <- run
		}(i)
	}
	wg.Wait()
	close(results)
	close(errs)

	for err := range errs {
		t.Fatalf("AllocateRun concurrent error: %v", err)
	}
	var attempts []int
	for run := range results {
		attempts = append(attempts, run.Attempt)
	}
	slices.Sort(attempts)
	if !reflect.DeepEqual(attempts, []int{1, 2}) {
		t.Fatalf("attempts = %v, want [1 2]", attempts)
	}
}

func TestAllocateRunRecoveryMode(t *testing.T) {
	store := openStore(t)
	params := validAllocateRunParams()
	params.RunID = "recovered-run"

	run := allocateRun(t, store, params)
	if run.RunID != "recovered-run" {
		t.Fatalf("RunID = %q, want recovered-run", run.RunID)
	}
	if run.Attempt != 1 {
		t.Fatalf("Attempt = %d, want 1", run.Attempt)
	}

	got, err := store.GetRun(context.Background(), "recovered-run")
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if got.RunID != run.RunID || got.Attempt != run.Attempt {
		t.Fatalf("GetRun = %#v, want run %#v", got, run)
	}
}

func TestAllocateRunRecoveryModeUsesNextAttempt(t *testing.T) {
	store := openStore(t)
	params := validAllocateRunParams()
	first := allocateRun(t, store, params)

	params.RunID = "recovered-run"
	params.StartedAt = params.StartedAt.Add(time.Minute)
	params.ArtifactPath = "/tmp/recovered-run"
	recovered := allocateRun(t, store, params)

	if first.Attempt != 1 {
		t.Fatalf("first attempt = %d, want 1", first.Attempt)
	}
	if recovered.Attempt != 2 {
		t.Fatalf("recovered attempt = %d, want 2", recovered.Attempt)
	}
}

func TestAllocateRunRecoveryRejectsExistingRunID(t *testing.T) {
	store := openStore(t)
	params := validAllocateRunParams()
	params.RunID = "same-run"
	original := allocateRun(t, store, params)

	params.PRURL = "https://example.test/changed"
	params.ArtifactPath = "/tmp/changed"
	_, err := store.AllocateRun(context.Background(), params)
	if !errors.Is(err, ErrRunExists) {
		t.Fatalf("AllocateRun duplicate error = %v, want ErrRunExists", err)
	}
	if got, want := err.Error(), "ledger: run already exists: same-run"; got != want {
		t.Fatalf("AllocateRun duplicate error = %q, want %q", got, want)
	}

	got, err := store.GetRun(context.Background(), original.RunID)
	if err != nil {
		t.Fatalf("GetRun original: %v", err)
	}
	if got.ArtifactPath != original.ArtifactPath {
		t.Fatalf("ArtifactPath = %q, want original %q", got.ArtifactPath, original.ArtifactPath)
	}
	if count := queryInt(t, store.db, "SELECT COUNT(*) FROM runs"); count != 1 {
		t.Fatalf("runs count = %d, want 1", count)
	}
}

func TestAllocateRunPreservesPRFirstSeenAndUpdatesURL(t *testing.T) {
	store := openStore(t)
	params := validAllocateRunParams()
	first := allocateRun(t, store, params)

	params.RunID = ""
	params.PRURL = "https://example.test/new-url"
	params.StartedAt = params.StartedAt.Add(time.Minute)
	params.ArtifactPath = "/tmp/second"
	allocateRun(t, store, params)

	if got := queryString(t, store.db, "SELECT pr_url FROM prs WHERE pr_key = ?", first.PRKey); got != params.PRURL {
		t.Fatalf("PRURL = %q, want %q", got, params.PRURL)
	}
	if got := queryString(t, store.db, "SELECT first_seen_at FROM prs WHERE pr_key = ?", first.PRKey); got != encodeTime(first.StartedAt) {
		t.Fatalf("FirstSeenAt = %q, want %q", got, encodeTime(first.StartedAt))
	}
}

func TestClassifyAllocateConstraintForRecoveryMode(t *testing.T) {
	store := openStore(t)
	params := validAllocateRunParams()
	params.RunID = "existing-run"
	run := allocateRun(t, store, params)
	duplicateRunIDErr := duplicateRunIDConstraintError(t, store, run)

	retry, err := classifyAllocateConstraint(context.Background(), store.db, params, duplicateRunIDErr)
	if !errors.Is(err, ErrRunExists) {
		t.Fatalf("classify existing run error = %v, want ErrRunExists", err)
	}
	if retry {
		t.Fatal("classify existing run retry = true, want false")
	}

	params.RunID = "missing-run"
	retry, err = classifyAllocateConstraint(context.Background(), store.db, params, duplicateRunIDErr)
	if err == nil {
		t.Fatal("classify missing run id constraint error = nil, want original constraint")
	}
	if retry {
		t.Fatal("classify missing run id constraint retry = true, want false")
	}

	resumeErr := duplicateResumeAttemptConstraintError(t, store, run)
	retry, err = classifyAllocateConstraint(context.Background(), store.db, params, resumeErr)
	if err != nil {
		t.Fatalf("classify recovery resume collision error = %v, want nil", err)
	}
	if !retry {
		t.Fatal("classify recovery resume collision retry = false, want true")
	}

	params.RunID = ""
	retry, err = classifyAllocateConstraint(context.Background(), store.db, params, resumeErr)
	if err != nil {
		t.Fatalf("classify fresh resume collision error = %v, want nil", err)
	}
	if !retry {
		t.Fatal("classify fresh resume collision retry = false, want true")
	}

	params.RunID = "missing-run"
	foreignKeyErr := missingSessionForeignKeyConstraintError(t, store)
	retry, err = classifyAllocateConstraint(context.Background(), store.db, params, foreignKeyErr)
	if err == nil {
		t.Fatal("classify foreign-key constraint error = nil, want original constraint")
	}
	if retry {
		t.Fatal("classify foreign-key constraint retry = true, want false")
	}
}

func TestSQLiteConstraintClassificationRequiresDriverError(t *testing.T) {
	if isSQLiteConstraintError(errors.New("constraint failed")) {
		t.Fatal("isSQLiteConstraintError(text error) = true, want false")
	}
}

func TestAllocateRunRollsBackPRUpsertWhenRunInsertFails(t *testing.T) {
	store := openStore(t)
	params := validAllocateRunParams()

	execSQL(t, store.db, `CREATE TRIGGER fail_runs_insert
BEFORE INSERT ON runs
BEGIN
  INSERT INTO missing_table VALUES (1);
END`)

	_, err := store.AllocateRun(context.Background(), params)
	if err == nil {
		t.Fatal("AllocateRun error = nil, want trigger failure")
	}
	if count := queryInt(t, store.db, "SELECT COUNT(*) FROM prs WHERE pr_key = ?", params.PRKey); count != 0 {
		t.Fatalf("prs count for failed allocation = %d, want 0", count)
	}
	if count := queryInt(t, store.db, "SELECT COUNT(*) FROM runs WHERE run_id = ?", params.RunID); count != 0 {
		t.Fatalf("runs count for failed allocation = %d, want 0", count)
	}
}

func TestInvalidMutationsLeaveTargetTablesUnchanged(t *testing.T) {
	t.Run("allocate run", func(t *testing.T) {
		store := openStore(t)
		params := validAllocateRunParams()
		params.PRKey = ""

		_, err := store.AllocateRun(context.Background(), params)
		if !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("AllocateRun error = %v, want ErrInvalidInput", err)
		}
		assertTableCount(t, store.db, "prs", 0)
		assertTableCount(t, store.db, "runs", 0)
	})

	t.Run("session", func(t *testing.T) {
		store := openStore(t)
		run := allocateRun(t, store, validAllocateRunParams())
		session := validSession(run.RunID)
		session.SessionRowID = ""

		err := store.InsertSession(context.Background(), session)
		if !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("InsertSession error = %v, want ErrInvalidInput", err)
		}
		assertTableCount(t, store.db, "sessions", 0)
	})

	t.Run("finding", func(t *testing.T) {
		store := openStore(t)
		run := allocateRun(t, store, validAllocateRunParams())
		session := validSession(run.RunID)
		insertSession(t, store, session)
		finding := validFinding(run.RunID, session.SessionRowID)
		finding.FindingID = ""

		err := store.InsertFinding(context.Background(), finding)
		if !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("InsertFinding error = %v, want ErrInvalidInput", err)
		}
		assertTableCount(t, store.db, "findings", 0)
	})

	t.Run("planned action", func(t *testing.T) {
		store := openStore(t)
		run := allocateRun(t, store, validAllocateRunParams())
		action := validPlannedAction(run.RunID)
		action.ActionID = ""

		err := store.InsertPlannedAction(context.Background(), action)
		if !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("InsertPlannedAction error = %v, want ErrInvalidInput", err)
		}
		assertTableCount(t, store.db, "planned_actions", 0)
	})

	t.Run("named session", func(t *testing.T) {
		store := openStore(t)
		session := validNamedSession()
		session.Name = ""

		err := store.UpsertNamedSession(context.Background(), session)
		if !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("UpsertNamedSession error = %v, want ErrInvalidInput", err)
		}
		assertTableCount(t, store.db, "named_sessions", 0)
	})
}

func TestTypedPersistenceRoundTrips(t *testing.T) {
	store := openStore(t)
	run := allocateRun(t, store, validAllocateRunParams())

	session := validSession(run.RunID)
	insertSession(t, store, session)
	gotSession, err := store.GetSession(context.Background(), session.SessionRowID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if !reflect.DeepEqual(gotSession, session) {
		t.Fatalf("GetSession = %#v, want %#v", gotSession, session)
	}

	finding := validFinding(run.RunID, session.SessionRowID)
	insertFinding(t, store, finding)
	findings, err := store.ListFindings(context.Background(), run.RunID)
	if err != nil {
		t.Fatalf("ListFindings: %v", err)
	}
	if !reflect.DeepEqual(findings, []Finding{finding}) {
		t.Fatalf("ListFindings = %#v, want %#v", findings, []Finding{finding})
	}

	action := validPlannedAction(run.RunID)
	insertPlannedAction(t, store, action)
	actions, err := store.ListPlannedActions(context.Background(), run.RunID)
	if err != nil {
		t.Fatalf("ListPlannedActions: %v", err)
	}
	if !reflect.DeepEqual(actions, []PlannedAction{action}) {
		t.Fatalf("ListPlannedActions = %#v, want %#v", actions, []PlannedAction{action})
	}

	named := validNamedSession()
	if err := store.UpsertNamedSession(context.Background(), named); err != nil {
		t.Fatalf("UpsertNamedSession: %v", err)
	}
	gotNamed, err := store.GetNamedSession(context.Background(), named.Name)
	if err != nil {
		t.Fatalf("GetNamedSession: %v", err)
	}
	if !reflect.DeepEqual(gotNamed, named) {
		t.Fatalf("GetNamedSession = %#v, want %#v", gotNamed, named)
	}
}

func TestPlannedActionPayloadsRoundTripWithCompatibleBytes(t *testing.T) {
	tests := []struct {
		name string
		kind PlannedActionKind
		want string
		set  func(*plannedactions.Action)
	}{
		{
			name: "inline comment", kind: PlannedActionInlineComment,
			want: `{"body":"inline body","path":"internal/example.go","side":"RIGHT","line":42,"subject_type":"line","diff_position":7}`,
			set: func(a *plannedactions.Action) {
				a.InlineComment = &plannedactions.InlineCommentPayload{Body: "inline body", Path: "internal/example.go", Side: review.DiffSideRight, Line: 42, SubjectType: review.AnchorKindLine, DiffPosition: 7}
			},
		},
		{
			name: "thread reply", kind: PlannedActionThreadReply,
			want: `{"body":"reply body","summary":true}`,
			set: func(a *plannedactions.Action) {
				a.ThreadReply = &plannedactions.ThreadReplyPayload{Body: "reply body", Summary: true}
			},
		},
		{
			name: "resolve thread", kind: PlannedActionResolveThread, want: `{}`,
			set: func(a *plannedactions.Action) { a.ResolveThread = &plannedactions.ResolveThreadPayload{} },
		},
		{
			name: "rollup comment", kind: PlannedActionRollupComment,
			want: `{"body":"rollup body"}`,
			set: func(a *plannedactions.Action) {
				a.RollupComment = &plannedactions.RollupCommentPayload{Body: "rollup body"}
			},
		},
		{
			name: "submit review", kind: PlannedActionSubmitReview,
			want: `{"body":"review body","event":"request_changes"}`,
			set: func(a *plannedactions.Action) {
				a.SubmitReview = &plannedactions.SubmitReviewPayload{Body: "review body", Event: review.ReviewEventRequestChanges}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := openStore(t)
			run := allocateRun(t, store, validAllocateRunParams())
			action := PlannedAction{Action: plannedactions.Action{
				ActionID: "action-1", Kind: tt.kind, PlannedAt: time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC),
				Status: PlannedActionPending, Required: true,
			}, RunID: run.RunID}
			tt.set(&action.Action)

			insertPlannedAction(t, store, action)
			if got := queryString(t, store.db, "SELECT payload_json FROM planned_actions WHERE action_id = ?", action.ActionID); got != tt.want {
				t.Fatalf("payload_json = %s, want byte-compatible %s", got, tt.want)
			}
			if got := queryString(t, store.db, "SELECT typeof(payload_json) FROM planned_actions WHERE action_id = ?", action.ActionID); got != "text" {
				t.Fatalf("typeof(payload_json) = %s, want text", got)
			}
			got, err := store.ListPlannedActions(context.Background(), run.RunID)
			if err != nil {
				t.Fatalf("ListPlannedActions: %v", err)
			}
			if !reflect.DeepEqual(got, []PlannedAction{action}) {
				t.Fatalf("round trip = %#v, want %#v", got, []PlannedAction{action})
			}
		})
	}
}

func TestListPlannedActionsSurfacesPayloadDecodeErrorPerAction(t *testing.T) {
	store := openStore(t)
	run := allocateRun(t, store, validAllocateRunParams())
	action := validPlannedAction(run.RunID)
	action.FindingID = ""
	insertPlannedAction(t, store, action)
	execSQL(t, store.db, "UPDATE planned_actions SET payload_json = ? WHERE action_id = ?", `{bad-json`, action.ActionID)

	actions, err := store.ListPlannedActions(context.Background(), run.RunID)
	if err != nil {
		t.Fatalf("ListPlannedActions: %v", err)
	}
	if len(actions) != 1 || actions[0].PayloadDecodeError == nil {
		t.Fatalf("actions = %#v, want one per-action payload decode error", actions)
	}
	if actions[0].InlineComment != nil {
		t.Fatalf("decoded payload = %#v, want nil after decode failure", actions[0].InlineComment)
	}
}

func TestNamedSessionListAndDelete(t *testing.T) {
	store := openStore(t)

	daily := validNamedSession()
	alpha := validNamedSession()
	alpha.Name = "alpha"
	alpha.ProviderSessionID = "provider-session-alpha"
	alpha.CreatedAt = daily.CreatedAt.Add(time.Minute)
	alpha.LastUsedAt = daily.LastUsedAt.Add(time.Minute)

	if err := store.UpsertNamedSession(context.Background(), daily); err != nil {
		t.Fatalf("UpsertNamedSession daily: %v", err)
	}
	if err := store.UpsertNamedSession(context.Background(), alpha); err != nil {
		t.Fatalf("UpsertNamedSession alpha: %v", err)
	}

	sessions, err := store.ListNamedSessions(context.Background())
	if err != nil {
		t.Fatalf("ListNamedSessions: %v", err)
	}
	if want := []NamedSession{alpha, daily}; !reflect.DeepEqual(sessions, want) {
		t.Fatalf("ListNamedSessions = %#v, want %#v", sessions, want)
	}

	if err := store.DeleteNamedSession(context.Background(), "alpha"); err != nil {
		t.Fatalf("DeleteNamedSession: %v", err)
	}
	if _, err := store.GetNamedSession(context.Background(), "alpha"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetNamedSession deleted error = %v, want ErrNotFound", err)
	}
	if err := store.DeleteNamedSession(context.Background(), "alpha"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteNamedSession missing error = %v, want ErrNotFound", err)
	}
}

func TestInsertPlannedActionsIsAtomic(t *testing.T) {
	store := openStore(t)
	run := allocateRun(t, store, validAllocateRunParams())

	first := validPlannedAction(run.RunID)
	second := validPlannedAction(run.RunID)
	second.InlineComment.Body = "duplicate action id"

	err := store.InsertPlannedActions(context.Background(), []PlannedAction{first, second})
	if err == nil {
		t.Fatal("InsertPlannedActions duplicate error = nil, want constraint error")
	}
	actions, listErr := store.ListPlannedActions(context.Background(), run.RunID)
	if listErr != nil {
		t.Fatalf("ListPlannedActions: %v", listErr)
	}
	if len(actions) != 0 {
		t.Fatalf("planned actions = %#v, want rollback with no actions", actions)
	}
}

func TestInsertPlanningResultIsAtomic(t *testing.T) {
	store := openStore(t)
	run := allocateRun(t, store, validAllocateRunParams())
	session := validSession(run.RunID)
	insertSession(t, store, session)

	finding := validFinding(run.RunID, session.SessionRowID)
	first := validPlannedAction(run.RunID)
	second := validPlannedAction(run.RunID)
	second.InlineComment.Body = "duplicate action id"

	err := store.InsertPlanningResult(context.Background(), []Finding{finding}, []PlannedAction{first, second})
	if err == nil {
		t.Fatal("InsertPlanningResult duplicate action error = nil, want constraint error")
	}
	findings, listFindingsErr := store.ListFindings(context.Background(), run.RunID)
	if listFindingsErr != nil {
		t.Fatalf("ListFindings: %v", listFindingsErr)
	}
	if len(findings) != 0 {
		t.Fatalf("findings = %#v, want rollback with no findings", findings)
	}
	actions, listActionsErr := store.ListPlannedActions(context.Background(), run.RunID)
	if listActionsErr != nil {
		t.Fatalf("ListPlannedActions: %v", listActionsErr)
	}
	if len(actions) != 0 {
		t.Fatalf("planned actions = %#v, want rollback with no actions", actions)
	}
}

func TestUpdatePlannedActionPersistsMutableFields(t *testing.T) {
	store := openStore(t)
	run := allocateRun(t, store, validAllocateRunParams())

	action := validPlannedAction(run.RunID)
	action.FindingID = ""
	insertPlannedAction(t, store, action)

	attemptedAt := time.Date(2026, 5, 30, 12, 7, 0, 0, time.UTC)
	postedAt := time.Date(2026, 5, 30, 12, 8, 0, 0, time.UTC)
	action.Status = PlannedActionPosted
	action.Attempts = 2
	action.AttemptedAt = &attemptedAt
	action.PostedAt = &postedAt
	action.UpstreamID = strPtr("comment-123")
	action.Error = nil
	action.FailureClass = strPtr("auth")

	if err := store.UpdatePlannedAction(context.Background(), action); err != nil {
		t.Fatalf("UpdatePlannedAction: %v", err)
	}

	actions, err := store.ListPlannedActions(context.Background(), run.RunID)
	if err != nil {
		t.Fatalf("ListPlannedActions: %v", err)
	}
	if !reflect.DeepEqual(actions, []PlannedAction{action}) {
		t.Fatalf("ListPlannedActions after update = %#v, want %#v", actions, []PlannedAction{action})
	}
}

func TestUpdatePlannedActionMissingRow(t *testing.T) {
	store := openStore(t)
	run := allocateRun(t, store, validAllocateRunParams())
	action := validPlannedAction(run.RunID)
	action.FindingID = ""

	err := store.UpdatePlannedAction(context.Background(), action)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdatePlannedAction missing row error = %v, want ErrNotFound", err)
	}
}

func TestListPlannedActionsRejectsUnknownFailureClass(t *testing.T) {
	store := openStore(t)
	run := allocateRun(t, store, validAllocateRunParams())
	action := validPlannedAction(run.RunID)
	action.FindingID = ""
	insertPlannedAction(t, store, action)

	execSQL(t, store.db, "UPDATE planned_actions SET failure_class = ? WHERE action_id = ?", "network", action.ActionID)

	_, err := store.ListPlannedActions(context.Background(), run.RunID)
	if !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("ListPlannedActions unknown failure class error = %v, want ErrInvalidInput", err)
	}
}

func TestCompleteRunPersistsOutcomeAndCompletionTime(t *testing.T) {
	store := openStore(t)
	run := allocateRun(t, store, validAllocateRunParams())
	completedAt := time.Date(2026, 5, 30, 12, 9, 0, 0, time.UTC)

	if err := store.CompleteRun(context.Background(), run.RunID, OutcomeRequestChanges, completedAt); err != nil {
		t.Fatalf("CompleteRun: %v", err)
	}

	got, err := store.GetRun(context.Background(), run.RunID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if got.Outcome == nil || *got.Outcome != OutcomeRequestChanges {
		t.Fatalf("GetRun outcome = %v, want %q", got.Outcome, OutcomeRequestChanges)
	}
	if got.CompletedAt == nil || !got.CompletedAt.Equal(completedAt) {
		t.Fatalf("GetRun completed_at = %v, want %v", got.CompletedAt, completedAt)
	}
}

func TestCompleteRunRejectsInvalidInputs(t *testing.T) {
	store := openStore(t)
	run := allocateRun(t, store, validAllocateRunParams())
	completedAt := time.Date(2026, 5, 30, 12, 9, 0, 0, time.UTC)

	tests := []struct {
		name        string
		runID       string
		outcome     Outcome
		completedAt time.Time
		want        error
	}{
		{name: "empty run id", runID: "", outcome: OutcomeApproved, completedAt: completedAt, want: ErrInvalidInput},
		{name: "invalid outcome", runID: run.RunID, outcome: Outcome("bad"), completedAt: completedAt, want: ErrInvalidInput},
		{name: "zero completed at", runID: run.RunID, outcome: OutcomeApproved, completedAt: time.Time{}, want: ErrInvalidInput},
		{name: "missing run", runID: "missing-run", outcome: OutcomeApproved, completedAt: completedAt, want: ErrNotFound},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := store.CompleteRun(context.Background(), tt.runID, tt.outcome, tt.completedAt)
			if !errors.Is(err, tt.want) {
				t.Fatalf("CompleteRun error = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestInvalidInputsReturnErrInvalidInputBeforeMutation(t *testing.T) {
	tests := []struct {
		name string
		run  func(*testing.T, *Store) error
	}{
		{name: "allocate empty pr key", run: func(_ *testing.T, s *Store) error {
			params := validAllocateRunParams()
			params.PRKey = ""
			_, err := s.AllocateRun(context.Background(), params)
			return err
		}},
		{name: "allocate empty pr url", run: func(_ *testing.T, s *Store) error {
			params := validAllocateRunParams()
			params.PRURL = ""
			_, err := s.AllocateRun(context.Background(), params)
			return err
		}},
		{name: "allocate empty sha", run: func(_ *testing.T, s *Store) error {
			params := validAllocateRunParams()
			params.SHA = ""
			_, err := s.AllocateRun(context.Background(), params)
			return err
		}},
		{name: "allocate empty base sha", run: func(_ *testing.T, s *Store) error {
			params := validAllocateRunParams()
			params.BaseSHA = ""
			_, err := s.AllocateRun(context.Background(), params)
			return err
		}},
		{name: "allocate empty profile", run: func(_ *testing.T, s *Store) error {
			params := validAllocateRunParams()
			params.Profile = ""
			_, err := s.AllocateRun(context.Background(), params)
			return err
		}},
		{name: "allocate empty posting identity", run: func(_ *testing.T, s *Store) error {
			params := validAllocateRunParams()
			params.PostingIdentity = ""
			_, err := s.AllocateRun(context.Background(), params)
			return err
		}},
		{name: "allocate zero started_at", run: func(_ *testing.T, s *Store) error {
			params := validAllocateRunParams()
			params.StartedAt = time.Time{}
			_, err := s.AllocateRun(context.Background(), params)
			return err
		}},
		{name: "allocate empty artifact path", run: func(_ *testing.T, s *Store) error {
			params := validAllocateRunParams()
			params.ArtifactPath = ""
			_, err := s.AllocateRun(context.Background(), params)
			return err
		}},
		{name: "allocate bad post mode", run: func(_ *testing.T, s *Store) error {
			params := validAllocateRunParams()
			params.PostMode = PostMode("preview")
			_, err := s.AllocateRun(context.Background(), params)
			return err
		}},
		{name: "session missing id", run: func(t *testing.T, s *Store) error {
			run := allocateRun(t, s, validAllocateRunParams())
			session := validSession(run.RunID)
			session.SessionRowID = ""
			return s.InsertSession(context.Background(), session)
		}},
		{name: "session missing run id", run: func(t *testing.T, s *Store) error {
			run := allocateRun(t, s, validAllocateRunParams())
			session := validSession(run.RunID)
			session.RunID = ""
			return s.InsertSession(context.Background(), session)
		}},
		{name: "session missing provider session id", run: func(t *testing.T, s *Store) error {
			run := allocateRun(t, s, validAllocateRunParams())
			session := validSession(run.RunID)
			session.ProviderSessionID = ""
			return s.InsertSession(context.Background(), session)
		}},
		{name: "session bad role", run: func(t *testing.T, s *Store) error {
			run := allocateRun(t, s, validAllocateRunParams())
			session := validSession(run.RunID)
			session.Role = SessionRole("manager")
			return s.InsertSession(context.Background(), session)
		}},
		{name: "session missing adapter", run: func(t *testing.T, s *Store) error {
			run := allocateRun(t, s, validAllocateRunParams())
			session := validSession(run.RunID)
			session.Adapter = ""
			return s.InsertSession(context.Background(), session)
		}},
		{name: "session missing model", run: func(t *testing.T, s *Store) error {
			run := allocateRun(t, s, validAllocateRunParams())
			session := validSession(run.RunID)
			session.Model = ""
			return s.InsertSession(context.Background(), session)
		}},
		{name: "session zero started_at", run: func(t *testing.T, s *Store) error {
			run := allocateRun(t, s, validAllocateRunParams())
			session := validSession(run.RunID)
			session.StartedAt = time.Time{}
			return s.InsertSession(context.Background(), session)
		}},
		{name: "finding missing id", run: func(t *testing.T, s *Store) error {
			run := allocateRun(t, s, validAllocateRunParams())
			session := validSession(run.RunID)
			insertSession(t, s, session)
			finding := validFinding(run.RunID, session.SessionRowID)
			finding.FindingID = ""
			return s.InsertFinding(context.Background(), finding)
		}},
		{name: "finding missing run id", run: func(t *testing.T, s *Store) error {
			run := allocateRun(t, s, validAllocateRunParams())
			session := validSession(run.RunID)
			insertSession(t, s, session)
			finding := validFinding(run.RunID, session.SessionRowID)
			finding.RunID = ""
			return s.InsertFinding(context.Background(), finding)
		}},
		{name: "finding missing session row id", run: func(t *testing.T, s *Store) error {
			run := allocateRun(t, s, validAllocateRunParams())
			session := validSession(run.RunID)
			insertSession(t, s, session)
			finding := validFinding(run.RunID, session.SessionRowID)
			finding.SessionRowID = ""
			return s.InsertFinding(context.Background(), finding)
		}},
		{name: "finding bad severity", run: func(t *testing.T, s *Store) error {
			run := allocateRun(t, s, validAllocateRunParams())
			session := validSession(run.RunID)
			insertSession(t, s, session)
			finding := validFinding(run.RunID, session.SessionRowID)
			finding.Severity = review.Severity("medium")
			return s.InsertFinding(context.Background(), finding)
		}},
		{name: "finding missing file path", run: func(t *testing.T, s *Store) error {
			run := allocateRun(t, s, validAllocateRunParams())
			session := validSession(run.RunID)
			insertSession(t, s, session)
			finding := validFinding(run.RunID, session.SessionRowID)
			finding.FilePath = ""
			return s.InsertFinding(context.Background(), finding)
		}},
		{name: "finding bad side", run: func(t *testing.T, s *Store) error {
			run := allocateRun(t, s, validAllocateRunParams())
			session := validSession(run.RunID)
			insertSession(t, s, session)
			finding := validFinding(run.RunID, session.SessionRowID)
			side := review.DiffSide("BOTH")
			finding.Side = &side
			return s.InsertFinding(context.Background(), finding)
		}},
		{name: "finding bad anchoring", run: func(t *testing.T, s *Store) error {
			run := allocateRun(t, s, validAllocateRunParams())
			session := validSession(run.RunID)
			insertSession(t, s, session)
			finding := validFinding(run.RunID, session.SessionRowID)
			finding.Anchoring = review.Anchoring("file")
			return s.InsertFinding(context.Background(), finding)
		}},
		{name: "finding missing body", run: func(t *testing.T, s *Store) error {
			run := allocateRun(t, s, validAllocateRunParams())
			session := validSession(run.RunID)
			insertSession(t, s, session)
			finding := validFinding(run.RunID, session.SessionRowID)
			finding.Body = ""
			return s.InsertFinding(context.Background(), finding)
		}},
		{name: "planned action missing action id", run: func(t *testing.T, s *Store) error {
			run := allocateRun(t, s, validAllocateRunParams())
			action := validPlannedAction(run.RunID)
			action.ActionID = ""
			return s.InsertPlannedAction(context.Background(), action)
		}},
		{name: "planned action missing run id", run: func(t *testing.T, s *Store) error {
			run := allocateRun(t, s, validAllocateRunParams())
			action := validPlannedAction(run.RunID)
			action.RunID = ""
			return s.InsertPlannedAction(context.Background(), action)
		}},
		{name: "planned action bad kind", run: func(t *testing.T, s *Store) error {
			run := allocateRun(t, s, validAllocateRunParams())
			action := validPlannedAction(run.RunID)
			action.Kind = PlannedActionKind("comment")
			return s.InsertPlannedAction(context.Background(), action)
		}},
		{name: "planned action zero planned_at", run: func(t *testing.T, s *Store) error {
			run := allocateRun(t, s, validAllocateRunParams())
			action := validPlannedAction(run.RunID)
			action.PlannedAt = time.Time{}
			return s.InsertPlannedAction(context.Background(), action)
		}},
		{name: "planned action missing payload", run: func(t *testing.T, s *Store) error {
			run := allocateRun(t, s, validAllocateRunParams())
			action := validPlannedAction(run.RunID)
			action.InlineComment = nil
			return s.InsertPlannedAction(context.Background(), action)
		}},
		{name: "planned action bad status", run: func(t *testing.T, s *Store) error {
			run := allocateRun(t, s, validAllocateRunParams())
			action := validPlannedAction(run.RunID)
			action.Status = PlannedActionStatus("done")
			return s.InsertPlannedAction(context.Background(), action)
		}},
		{name: "planned action negative attempts", run: func(t *testing.T, s *Store) error {
			run := allocateRun(t, s, validAllocateRunParams())
			action := validPlannedAction(run.RunID)
			action.Attempts = -1
			return s.InsertPlannedAction(context.Background(), action)
		}},
		{name: "planned action empty failure class", run: func(t *testing.T, s *Store) error {
			run := allocateRun(t, s, validAllocateRunParams())
			action := validPlannedAction(run.RunID)
			action.FailureClass = strPtr(" ")
			return s.InsertPlannedAction(context.Background(), action)
		}},
		{name: "planned action bad failure class", run: func(t *testing.T, s *Store) error {
			run := allocateRun(t, s, validAllocateRunParams())
			action := validPlannedAction(run.RunID)
			action.FailureClass = strPtr("network")
			return s.InsertPlannedAction(context.Background(), action)
		}},
		{name: "named session missing name", run: func(_ *testing.T, s *Store) error {
			named := validNamedSession()
			named.Name = ""
			return s.UpsertNamedSession(context.Background(), named)
		}},
		{name: "named session missing profile", run: func(_ *testing.T, s *Store) error {
			named := validNamedSession()
			named.Profile = ""
			return s.UpsertNamedSession(context.Background(), named)
		}},
		{name: "named session missing provider", run: func(_ *testing.T, s *Store) error {
			named := validNamedSession()
			named.Provider = ""
			return s.UpsertNamedSession(context.Background(), named)
		}},
		{name: "named session missing adapter", run: func(_ *testing.T, s *Store) error {
			named := validNamedSession()
			named.Adapter = ""
			return s.UpsertNamedSession(context.Background(), named)
		}},
		{name: "named session missing model", run: func(_ *testing.T, s *Store) error {
			named := validNamedSession()
			named.Model = ""
			return s.UpsertNamedSession(context.Background(), named)
		}},
		{name: "named session missing host", run: func(_ *testing.T, s *Store) error {
			named := validNamedSession()
			named.Host = ""
			return s.UpsertNamedSession(context.Background(), named)
		}},
		{name: "named session missing provider session id", run: func(_ *testing.T, s *Store) error {
			named := validNamedSession()
			named.ProviderSessionID = ""
			return s.UpsertNamedSession(context.Background(), named)
		}},
		{name: "named session zero created_at", run: func(_ *testing.T, s *Store) error {
			named := validNamedSession()
			named.CreatedAt = time.Time{}
			return s.UpsertNamedSession(context.Background(), named)
		}},
		{name: "named session zero last_used_at", run: func(_ *testing.T, s *Store) error {
			named := validNamedSession()
			named.LastUsedAt = time.Time{}
			return s.UpsertNamedSession(context.Background(), named)
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := openStore(t)
			err := tt.run(t, store)
			if !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("error = %v, want ErrInvalidInput", err)
			}
		})
	}
}

func TestStorageValueParsers(t *testing.T) {
	if got, err := ParseOutcome(" request_changes "); err != nil || got != OutcomeRequestChanges {
		t.Fatalf("ParseOutcome = %q, %v; want request_changes, nil", got, err)
	}
	if _, err := ParseOutcome("changes_requested"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("ParseOutcome invalid error = %v, want ErrInvalidInput", err)
	}
	if got, err := ParsePlannedActionKind("ROLLUP_COMMENT"); err != nil || got != PlannedActionRollupComment {
		t.Fatalf("ParsePlannedActionKind = %q, %v; want rollup_comment, nil", got, err)
	}
}

func TestWriteReturnsWriterResultAfterDispatchDespiteContextCancellation(t *testing.T) {
	store := openStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	entered := make(chan struct{})
	release := make(chan struct{})
	errCh := make(chan error, 1)

	go func() {
		errCh <- store.write(ctx, func(context.Context, *sql.DB) error {
			close(entered)
			<-release
			return nil
		})
	}()

	<-entered
	cancel()
	close(release)

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("write error = %v, want nil", err)
		}
	case <-time.After(time.Second):
		t.Fatal("write did not return")
	}
}

func TestCloseStopsWriterAndRejectsMutation(t *testing.T) {
	store := openStore(t)
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	_, err := store.AllocateRun(context.Background(), validAllocateRunParams())
	if !errors.Is(err, ErrClosed) {
		t.Fatalf("AllocateRun after Close error = %v, want ErrClosed", err)
	}
	if err := store.DeleteNamedSession(context.Background(), "daily"); !errors.Is(err, ErrClosed) {
		t.Fatalf("DeleteNamedSession after Close error = %v, want ErrClosed", err)
	}

	readChecks := []struct {
		name string
		run  func() error
	}{
		{name: "GetRun", run: func() error {
			_, err := store.GetRun(context.Background(), "run-1")
			return err
		}},
		{name: "GetSession", run: func() error {
			_, err := store.GetSession(context.Background(), "session-row-1")
			return err
		}},
		{name: "ListFindings", run: func() error {
			_, err := store.ListFindings(context.Background(), "run-1")
			return err
		}},
		{name: "ListPlannedActions", run: func() error {
			_, err := store.ListPlannedActions(context.Background(), "run-1")
			return err
		}},
		{name: "ListNamedSessions", run: func() error {
			_, err := store.ListNamedSessions(context.Background())
			return err
		}},
		{name: "GetNamedSession", run: func() error {
			_, err := store.GetNamedSession(context.Background(), "daily")
			return err
		}},
	}
	for _, check := range readChecks {
		t.Run(check.name, func(t *testing.T) {
			if err := check.run(); !errors.Is(err, ErrClosed) {
				t.Fatalf("%s after Close error = %v, want ErrClosed", check.name, err)
			}
		})
	}
}

func openStore(t *testing.T) *Store {
	t.Helper()

	return openStoreAt(t, filepath.Join(t.TempDir(), "ledger.db"))
}

func openStoreAt(t *testing.T, path string) *Store {
	t.Helper()

	store, err := Open(context.Background(), path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})
	return store
}

func seedVersion1Ledger(t *testing.T, path string, plannedAt time.Time) {
	t.Helper()

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open seed db: %v", err)
	}
	for _, statement := range schemaStatements {
		execSQL(t, db, statement)
	}
	execSQL(t, db, `CREATE TABLE meta (
schema_version INTEGER NOT NULL,
created_at     TEXT NOT NULL
)`)
	execSQL(t, db, "CREATE UNIQUE INDEX meta_single_row ON meta ((1))")
	execSQL(t, db, "INSERT INTO meta (schema_version, created_at) VALUES (?, ?)", 1, encodeTime(time.Date(2026, 5, 30, 11, 59, 0, 0, time.UTC)))
	execSQL(t, db, "INSERT INTO prs (pr_key, pr_url, first_seen_at) VALUES (?, ?, ?)", "pr-1", "https://example.test/pr/1", encodeTime(time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC)))
	execSQL(t, db, `INSERT INTO runs (
run_id, pr_key, sha, base_sha, attempt, profile, posting_identity, post_mode, started_at, artifact_path
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"run-1", "pr-1", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		1, "default", "reviewer@example.com", PostModeLive.String(), encodeTime(time.Date(2026, 5, 30, 12, 1, 0, 0, time.UTC)), "/tmp/run-1",
	)
	execSQL(t, db, `INSERT INTO sessions (
session_row_id, run_id, provider_session_id, role, adapter, model, started_at, cache_create
) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		"session-1", "run-1", "provider-session-1", SessionRoleReviewer.String(), "claude_cli", "claude-sonnet-4-6",
		encodeTime(time.Date(2026, 5, 30, 12, 1, 30, 0, time.UTC)), 17,
	)
	execSQL(t, db, `INSERT INTO planned_actions (
action_id, run_id, kind, finding_id, thread_id, planned_at, payload_json, status,
required, attempts, attempted_at, posted_at, upstream_id, error
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"action-1", "run-1", PlannedActionRollupComment.String(), nil, nil, encodeTime(plannedAt), `{"body":"hello"}`,
		PlannedActionPending.String(), 1, 0, nil, nil, nil, nil,
	)
	if err := db.Close(); err != nil {
		t.Fatalf("close seed db: %v", err)
	}
}

func seedVersion2LedgerWithNamedSession(t *testing.T, path string, createdAt, lastUsedAt time.Time) {
	t.Helper()

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open seed db: %v", err)
	}
	for _, statement := range schemaStatements {
		execSQL(t, db, statement)
	}
	execSQL(t, db, `ALTER TABLE planned_actions ADD COLUMN failure_class TEXT`)
	execSQL(t, db, `CREATE TABLE meta (
schema_version INTEGER NOT NULL,
created_at     TEXT NOT NULL
)`)
	execSQL(t, db, "CREATE UNIQUE INDEX meta_single_row ON meta ((1))")
	execSQL(t, db, "INSERT INTO meta (schema_version, created_at) VALUES (?, ?)", 2, encodeTime(time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC)))
	execSQL(t, db, `INSERT INTO named_sessions (
name, profile, provider, adapter, model, host, provider_session_id, created_at, last_used_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"daily", "home", "anthropic", "claude_cli", "claude-sonnet-4-6", "github.com",
		"provider-session-1", encodeTime(createdAt), encodeTime(lastUsedAt),
	)
	if err := db.Close(); err != nil {
		t.Fatalf("close seed db: %v", err)
	}
}

func validAllocateRunParams() AllocateRunParams {
	return AllocateRunParams{
		PRKey:           "github_open-cli_codereview-cli_36",
		PRURL:           "https://example.test/pr/36",
		RunID:           "run-1",
		SHA:             "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		BaseSHA:         "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		Profile:         "default",
		PostingIdentity: "reviewer@example.com",
		PostMode:        PostModeLive,
		StartedAt:       time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC),
		ArtifactPath:    "/tmp/run-1",
	}
}

func allocateRun(t *testing.T, store *Store, params AllocateRunParams) Run {
	t.Helper()

	run, err := store.AllocateRun(context.Background(), params)
	if err != nil {
		t.Fatalf("AllocateRun: %v", err)
	}
	return run
}

func runIDs(runs []Run) []string {
	ids := make([]string, 0, len(runs))
	for _, run := range runs {
		ids = append(ids, run.RunID)
	}
	return ids
}

func validSession(runID string) Session {
	completed := time.Date(2026, 5, 30, 12, 3, 0, 0, time.UTC)
	duration := int64(1200)
	tokensIn := int64(100)
	tokensOut := int64(20)
	cacheRead := int64(5)
	cacheCreate := int64(7)
	cost := 0.42

	return Session{
		SessionRowID:      "session-row-1",
		RunID:             runID,
		ProviderSessionID: "provider-session-1",
		Role:              SessionRoleReviewer,
		AgentID:           strPtr("harness:architecture"),
		Adapter:           "codex_cli",
		Model:             "gpt-5.5",
		Effort:            strPtr("xhigh"),
		StartedAt:         time.Date(2026, 5, 30, 12, 1, 0, 0, time.UTC),
		CompletedAt:       &completed,
		DurationMS:        &duration,
		TokensIn:          &tokensIn,
		TokensOut:         &tokensOut,
		CacheRead:         &cacheRead,
		CacheCreate:       &cacheCreate,
		CostUSD:           &cost,
	}
}

func insertSession(t *testing.T, store *Store, session Session) {
	t.Helper()
	if err := store.InsertSession(context.Background(), session); err != nil {
		t.Fatalf("InsertSession: %v", err)
	}
}

func validFinding(runID, sessionRowID string) Finding {
	side := review.DiffSideRight
	line := int64(42)
	diffPosition := int64(17)

	return Finding{
		FindingID:    review.FindingID("finding-1"),
		RunID:        runID,
		SessionRowID: sessionRowID,
		Severity:     review.SeverityMajor,
		FilePath:     "internal/ledger/ledger.go",
		Side:         &side,
		Line:         &line,
		DiffPosition: &diffPosition,
		Anchoring:    review.AnchoringInline,
		Body:         "finding body",
	}
}

func insertFinding(t *testing.T, store *Store, finding Finding) {
	t.Helper()
	if err := store.InsertFinding(context.Background(), finding); err != nil {
		t.Fatalf("InsertFinding: %v", err)
	}
}

func validPlannedAction(runID string) PlannedAction {
	attemptedAt := time.Date(2026, 5, 30, 12, 4, 0, 0, time.UTC)
	return PlannedAction{
		Action: plannedactions.Action{
			ActionID:      "action-1",
			Kind:          PlannedActionInlineComment,
			FindingID:     "finding-1",
			PlannedAt:     time.Date(2026, 5, 30, 12, 2, 0, 0, time.UTC),
			InlineComment: &plannedactions.InlineCommentPayload{Body: "hello"},
			Status:        PlannedActionPending,
			Required:      true,
		},
		RunID:       runID,
		Attempts:    1,
		AttemptedAt: &attemptedAt,
		PostedAt:    nil,
		UpstreamID:  nil,
		Error:       strPtr("retry later"),
	}
}

func insertPlannedAction(t *testing.T, store *Store, action PlannedAction) {
	t.Helper()
	if err := store.InsertPlannedAction(context.Background(), action); err != nil {
		t.Fatalf("InsertPlannedAction: %v", err)
	}
}

func duplicateRunIDConstraintError(t *testing.T, store *Store, run Run) error {
	t.Helper()

	_, err := store.db.ExecContext(
		context.Background(),
		`INSERT INTO runs (
			run_id, pr_key, sha, base_sha, attempt, profile, posting_identity, post_mode,
			started_at, artifact_path
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		run.RunID, run.PRKey, run.SHA, run.BaseSHA, run.Attempt+1, run.Profile, run.PostingIdentity,
		run.PostMode.String(), encodeTime(run.StartedAt.Add(time.Minute)), "/tmp/duplicate-run-id",
	)
	if err == nil {
		t.Fatal("duplicate run id insert error = nil, want constraint failure")
	}
	if !isSQLiteConstraintError(err) {
		t.Fatalf("duplicate run id error = %v, want SQLite constraint", err)
	}
	return err
}

func duplicateResumeAttemptConstraintError(t *testing.T, store *Store, run Run) error {
	t.Helper()

	_, err := store.db.ExecContext(
		context.Background(),
		`INSERT INTO runs (
			run_id, pr_key, sha, base_sha, attempt, profile, posting_identity, post_mode,
			started_at, artifact_path
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"manual-run", run.PRKey, run.SHA, run.BaseSHA, run.Attempt, run.Profile, run.PostingIdentity,
		run.PostMode.String(), encodeTime(run.StartedAt.Add(time.Minute)), "/tmp/duplicate-resume",
	)
	if err == nil {
		t.Fatal("duplicate resume attempt insert error = nil, want constraint failure")
	}
	if !isSQLiteConstraintError(err) {
		t.Fatalf("duplicate resume attempt error = %v, want SQLite constraint", err)
	}
	return err
}

func missingSessionForeignKeyConstraintError(t *testing.T, store *Store) error {
	t.Helper()

	session := validSession("missing-run")
	session.SessionRowID = "missing-run-session"
	_, err := store.db.ExecContext(
		context.Background(),
		`INSERT INTO sessions (
			session_row_id, run_id, provider_session_id, role, agent_id, adapter, model, effort,
			started_at, completed_at, duration_ms, tokens_in, tokens_out, cache_read, cache_create, cost_usd
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		session.SessionRowID, session.RunID, session.ProviderSessionID, session.Role.String(), session.AgentID,
		session.Adapter, session.Model, session.Effort, encodeTime(session.StartedAt), encodeOptionalTime(session.CompletedAt),
		session.DurationMS, session.TokensIn, session.TokensOut, session.CacheRead, session.CacheCreate, session.CostUSD,
	)
	if err == nil {
		t.Fatal("missing run session insert error = nil, want constraint failure")
	}
	if !isSQLiteConstraintError(err) {
		t.Fatalf("missing run session error = %v, want SQLite constraint", err)
	}
	return err
}

func validNamedSession() NamedSession {
	return NamedSession{
		Name:              "daily",
		Profile:           "default",
		Provider:          "openai",
		Adapter:           "codex_cli",
		Model:             "gpt-5.5",
		Host:              "github.com",
		ProviderSessionID: "provider-session-1",
		DurableSession:    true,
		CreatedAt:         time.Date(2026, 5, 30, 11, 0, 0, 0, time.UTC),
		LastUsedAt:        time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC),
	}
}

func queryInt(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var got int
	if err := db.QueryRowContext(context.Background(), query, args...).Scan(&got); err != nil {
		t.Fatalf("query int %q: %v", query, err)
	}
	return got
}

func queryString(t *testing.T, db *sql.DB, query string, args ...any) string {
	t.Helper()
	var got string
	if err := db.QueryRowContext(context.Background(), query, args...).Scan(&got); err != nil {
		t.Fatalf("query string %q: %v", query, err)
	}
	return got
}

func execSQL(t *testing.T, db *sql.DB, statement string, args ...any) {
	t.Helper()

	if _, err := db.ExecContext(context.Background(), statement, args...); err != nil {
		t.Fatalf("exec %q: %v", statement, err)
	}
}

func assertTableCount(t *testing.T, db *sql.DB, table string, want int) {
	t.Helper()

	var query string
	switch table {
	case "prs":
		query = "SELECT COUNT(*) FROM prs"
	case "runs":
		query = "SELECT COUNT(*) FROM runs"
	case "sessions":
		query = "SELECT COUNT(*) FROM sessions"
	case "findings":
		query = "SELECT COUNT(*) FROM findings"
	case "planned_actions":
		query = "SELECT COUNT(*) FROM planned_actions"
	case "named_sessions":
		query = "SELECT COUNT(*) FROM named_sessions"
	default:
		t.Fatalf("unsupported table %q", table)
	}
	got := queryInt(t, db, query)
	if got != want {
		t.Fatalf("%s count = %d, want %d", table, got, want)
	}
}

func tableExists(t *testing.T, db *sql.DB, name string) bool {
	t.Helper()
	return queryInt(t, db, "SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?", name) == 1
}

func indexExists(t *testing.T, db *sql.DB, name string) bool {
	t.Helper()
	return queryInt(t, db, "SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?", name) == 1
}

func columnExists(t *testing.T, db *sql.DB, table string, name string) bool {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), "PRAGMA table_info("+table+")")
	if err != nil {
		t.Fatalf("PRAGMA table_info(%s): %v", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			cid          int
			column       string
			columnType   string
			notNull      int
			defaultValue sql.NullString
			primaryKey   int
		)
		if err := rows.Scan(&cid, &column, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			t.Fatalf("scan table_info(%s): %v", table, err)
		}
		if column == name {
			return true
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("table_info(%s) rows: %v", table, err)
	}
	return false
}

func indexColumns(t *testing.T, db *sql.DB, name string) []string {
	t.Helper()

	var query string
	switch name {
	case "runs_resume":
		query = "PRAGMA index_info(runs_resume)"
	default:
		t.Fatalf("unsupported index %q", name)
	}
	rows, err := db.QueryContext(context.Background(), query)
	if err != nil {
		t.Fatalf("PRAGMA index_info(%s): %v", name, err)
	}
	defer rows.Close()

	var columns []string
	for rows.Next() {
		var seqno, cid int
		var column string
		if err := rows.Scan(&seqno, &cid, &column); err != nil {
			t.Fatalf("scan index_info(%s): %v", name, err)
		}
		columns = append(columns, column)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("index_info(%s) rows: %v", name, err)
	}
	return columns
}

func strPtr(value string) *string {
	return &value
}

func TestSQLiteDataSourceName(t *testing.T) {
	// The helper builds a file: URI rather than concatenating the path, because
	// the driver splits the query string at the first '?'. A data root
	// containing any of these characters would otherwise produce a DSN whose
	// parameters are truncated or whose path is wrong.
	names := []string{
		"ledger.db",
		"with space.db",
		"hash#.db",
		"percent%41.db",
		"amp&eq=.db",
	}
	if runtime.GOOS != "windows" {
		names = append(names, "question?.db")
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), name)
			dsn, err := sqliteDataSourceName(path)
			if err != nil {
				t.Fatalf("sqliteDataSourceName(%q): %v", path, err)
			}
			parsedDSN, err := url.Parse(dsn)
			if err != nil {
				t.Fatalf("parse dsn %q: %v", dsn, err)
			}
			// SQLite requires an empty or "localhost" authority; without one a
			// Windows drive path renders as an invalid authority.
			if parsedDSN.Scheme != "file" || parsedDSN.Host != "localhost" {
				t.Fatalf("dsn = %q, want a file://localhost URI", dsn)
			}

			db, err := sql.Open("sqlite", dsn)
			if err != nil {
				t.Fatalf("sql.Open(%q): %v", dsn, err)
			}
			t.Cleanup(func() {
				if err := db.Close(); err != nil {
					t.Fatalf("close: %v", err)
				}
			})
			// The pragmas surviving the encoding is the proof the query string
			// was not truncated by a character in the path.
			assertSQLitePragmas(t, db)

			var opened string
			if err := db.QueryRowContext(context.Background(), "SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&opened); err != nil {
				t.Fatalf("read opened path: %v", err)
			}
			// Resolve both sides: macOS reports the temp dir through
			// /private/var while t.TempDir hands back /var.
			wantPath, err := filepath.EvalSymlinks(path)
			if err != nil {
				t.Fatalf("resolve %q: %v", path, err)
			}
			gotPath, err := filepath.EvalSymlinks(opened)
			if err != nil {
				t.Fatalf("resolve %q: %v", opened, err)
			}
			if gotPath != wantPath {
				t.Fatalf("opened %q, want %q", gotPath, wantPath)
			}
		})
	}

	t.Run("resolves a relative path", func(t *testing.T) {
		dsn, err := sqliteDataSourceName("ledger.db")
		if err != nil {
			t.Fatalf("sqliteDataSourceName: %v", err)
		}
		cwd, err := os.Getwd()
		if err != nil {
			t.Fatalf("Getwd: %v", err)
		}
		parsed, err := url.Parse(dsn)
		if err != nil {
			t.Fatalf("parse dsn %q: %v", dsn, err)
		}
		want := filepath.ToSlash(filepath.Join(cwd, "ledger.db"))
		if runtime.GOOS == "windows" && !strings.HasPrefix(want, "/") {
			want = "/" + want
		}
		if parsed.Path != want {
			t.Fatalf("dsn path = %q, want %q", parsed.Path, want)
		}
	})

	t.Run("requires immediate transactions", func(t *testing.T) {
		dsn, err := sqliteDataSourceName(filepath.Join(t.TempDir(), "ledger.db"))
		if err != nil {
			t.Fatalf("sqliteDataSourceName: %v", err)
		}
		parsed, err := url.Parse(dsn)
		if err != nil {
			t.Fatalf("parse dsn %q: %v", dsn, err)
		}
		// dbmig.Apply's in-transaction re-read is only race-free under the
		// write lock, so this is a cross-package contract, not a tuning knob.
		if got := parsed.Query().Get("_txlock"); got != "immediate" {
			t.Fatalf("_txlock = %q, want immediate", got)
		}
	})
}

// busyError returns a genuine SQLITE_BUSY from the driver. The driver exposes
// no constructor for sqlite.Error, and isSQLiteBusyError matches only that
// concrete type, so the error is provoked by holding a write lock and writing
// from a second connection with no busy timeout.
func busyError(t *testing.T) error {
	t.Helper()

	path := filepath.Join(t.TempDir(), "busy.db")
	dsn, err := sqliteDataSourceName(path)
	if err != nil {
		t.Fatalf("sqliteDataSourceName: %v", err)
	}
	parsedDSN, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse dsn %q: %v", dsn, err)
	}
	query := parsedDSN.Query()
	query.Set("_pragma", "busy_timeout(0)")
	parsedDSN.RawQuery = query.Encode()
	dsn = parsedDSN.String()
	holder := openRawSQLite(t, dsn)
	contender := openRawSQLite(t, dsn)

	ctx := context.Background()
	if _, err := holder.ExecContext(ctx, "CREATE TABLE lock_probe (id INTEGER PRIMARY KEY)"); err != nil {
		t.Fatalf("create lock probe: %v", err)
	}
	tx, err := holder.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin holder transaction: %v", err)
	}
	t.Cleanup(func() {
		_ = tx.Rollback()
	})
	if _, err := tx.ExecContext(ctx, "INSERT INTO lock_probe DEFAULT VALUES"); err != nil {
		t.Fatalf("take write lock: %v", err)
	}

	_, err = contender.ExecContext(ctx, "INSERT INTO lock_probe DEFAULT VALUES")
	if !isSQLiteBusyError(err) {
		t.Fatalf("contended write error = %v, want a SQLITE_BUSY the retry loop recognizes", err)
	}
	return err
}

func openRawSQLite(t *testing.T, dsn string) *sql.DB {
	t.Helper()

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("sql.Open(%q): %v", dsn, err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close %q: %v", dsn, err)
		}
	})
	return db
}

func TestRetryWhileBusy(t *testing.T) {
	t.Run("retries until success", func(t *testing.T) {
		busy := busyError(t)
		calls := 0
		value, err := retryWhileBusy(context.Background(), time.Millisecond, time.Second, func(context.Context) (string, error) {
			calls++
			if calls < 3 {
				return "", busy
			}
			return "wal", nil
		})
		if err != nil {
			t.Fatalf("retryWhileBusy: %v", err)
		}
		if value != "wal" {
			t.Fatalf("value = %q, want wal", value)
		}
		if calls != 3 {
			t.Fatalf("attempts = %d, want 3", calls)
		}
	})

	t.Run("gives up at the budget", func(t *testing.T) {
		busy := busyError(t)
		calls := 0
		_, err := retryWhileBusy(context.Background(), time.Millisecond, 20*time.Millisecond, func(context.Context) (string, error) {
			calls++
			return "", busy
		})
		if !isSQLiteBusyError(err) {
			t.Fatalf("err = %v, want the busy error surfaced", err)
		}
		if calls < 2 {
			t.Fatalf("attempts = %d, want more than one", calls)
		}
	})

	t.Run("returns a non-busy error immediately", func(t *testing.T) {
		calls := 0
		wantErr := errors.New("boom")
		_, err := retryWhileBusy(context.Background(), time.Millisecond, time.Second, func(context.Context) (string, error) {
			calls++
			return "", wantErr
		})
		if !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
		if calls != 1 {
			t.Fatalf("attempts = %d, want 1", calls)
		}
	})

	t.Run("stops on a canceled context", func(t *testing.T) {
		busy := busyError(t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := retryWhileBusy(ctx, time.Millisecond, time.Second, func(context.Context) (string, error) {
			return "", busy
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})
}

// DeletePR removes the PR's row and, by cascade, its reviewer cohorts, but
// only once no run of the PR remains.
func TestDeletePRWaitsForTheLastRunAndCascadesCohorts(t *testing.T) {
	store := openStore(t)
	ctx := context.Background()
	run := allocateRun(t, store, validAllocateRunParams())
	scope := ReviewerCohortScope{PRKey: run.PRKey, Profile: run.Profile, PostingIdentity: run.PostingIdentity}
	cohort := ReviewerCohort{Scope: scope, Adapter: "codex_cli", CreatedAt: time.Date(2026, 7, 31, 10, 0, 0, 0, time.UTC), Members: []ReviewerCohortMember{
		{AgentID: "repo:go", AssignmentMode: ReviewerAssignmentBroad, Model: "gpt-5.5", Effort: "high"},
	}}
	if err := store.ReplaceReviewerCohort(ctx, cohort); err != nil {
		t.Fatalf("ReplaceReviewerCohort: %v", err)
	}

	if removed, err := store.DeletePR(ctx, run.PRKey); err != nil || removed {
		t.Fatalf("DeletePR with a run left = %v, %v; want false, nil", removed, err)
	}
	if count := queryInt(t, store.db, "SELECT COUNT(*) FROM reviewer_cohorts"); count != 1 {
		t.Fatalf("reviewer cohorts with a run left = %d, want 1", count)
	}
	if err := store.DeleteRun(ctx, run.RunID); err != nil {
		t.Fatalf("DeleteRun: %v", err)
	}
	if removed, err := store.DeletePR(ctx, run.PRKey); err != nil || !removed {
		t.Fatalf("DeletePR after the last run = %v, %v; want true, nil", removed, err)
	}
	for _, table := range []string{"prs", "reviewer_cohorts", "reviewer_cohort_members"} {
		if count := queryInt(t, store.db, "SELECT COUNT(*) FROM "+table); count != 0 {
			t.Fatalf("%s rows after DeletePR = %d, want 0", table, count)
		}
	}
	if removed, err := store.DeletePR(ctx, run.PRKey); err != nil || removed {
		t.Fatalf("DeletePR again = %v, %v; want false, nil", removed, err)
	}
	if _, err := store.DeletePR(ctx, " "); err == nil {
		t.Fatal("DeletePR with an empty key = nil error, want invalid input")
	}
}
