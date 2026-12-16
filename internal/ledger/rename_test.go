package ledger

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/open-cli-collective/codereview-cli/internal/statepaths"
)

func TestRenameProfilesMovesEveryRecord(t *testing.T) {
	store := openStore(t)
	ctx := context.Background()
	allocate := func(runID, profile string) Run {
		params := validAllocateRunParams()
		params.RunID, params.Profile = runID, profile
		return allocateRun(t, store, params)
	}
	cohort := func(run Run, agent string) ReviewerCohort {
		return ReviewerCohort{
			Scope:   ReviewerCohortScope{PRKey: run.PRKey, Profile: run.Profile, PostingIdentity: run.PostingIdentity},
			Adapter: "codex_cli", CreatedAt: run.StartedAt, UpdatedAt: run.StartedAt,
			Members: []ReviewerCohortMember{{AgentID: agent, AssignmentMode: ReviewerAssignmentBroad, Model: "gpt-5.5", Effort: "high"}},
		}
	}
	defaultName := func(run Run, profile string) string {
		t.Helper()
		name, err := statepaths.DefaultSessionName(run.PRKey, profile, run.PostingIdentity)
		if err != nil {
			t.Fatal(err)
		}
		return name
	}
	session := func(name, profile, providerSessionID string) {
		t.Helper()
		s := validNamedSession()
		s.Name, s.Profile, s.ProviderSessionID = name, profile, providerSessionID
		if err := store.UpsertNamedSession(ctx, s); err != nil {
			t.Fatal(err)
		}
	}

	// Left under the new name by an earlier profile.
	stale := allocate("stale", "my_work")
	if err := store.ReplaceReviewerCohort(ctx, cohort(stale, "stale-agent")); err != nil {
		t.Fatal(err)
	}
	session(defaultName(stale, "my_work"), "my_work", "stale-session")

	first := allocate("first", "default")
	allocate("second", "default")
	allocate("other", "home")
	insertSession(t, store, validSession("first"))
	wantCohort := cohort(first, "agent")
	if err := store.ReplaceReviewerCohort(ctx, wantCohort); err != nil {
		t.Fatal(err)
	}
	session(defaultName(first, "default"), "default", "moved-session")
	session("daily", "default", "daily-session")
	session("weekly", "home", "weekly-session")

	// The second move finds nothing left to do.
	for range 2 {
		if _, err := store.RenameProfiles(ctx, map[string]string{"default": "my_work"}); err != nil {
			t.Fatalf("RenameProfiles: %v", err)
		}
	}

	for runID, want := range map[string]struct {
		profile string
		attempt int
	}{"stale": {"my_work", 1}, "first": {"my_work", 2}, "second": {"my_work", 3}, "other": {"home", 1}} {
		run, err := store.GetRun(ctx, runID)
		if err != nil || run.Profile != want.profile || run.Attempt != want.attempt {
			t.Errorf("run %s = %s attempt %d, %v; want %s attempt %d", runID, run.Profile, run.Attempt, err, want.profile, want.attempt)
		}
	}
	if sessions, err := store.ListSessionsForRun(ctx, "first"); err != nil || len(sessions) != 1 {
		t.Errorf("sessions of the moved run = %v, %v", sessions, err)
	}
	wantCohort.Scope.Profile = "my_work"
	if got, err := store.GetReviewerCohort(ctx, wantCohort.Scope); err != nil || !reflect.DeepEqual(got, wantCohort) {
		t.Errorf("cohort = %#v, %v; want %#v", got, err, wantCohort)
	}
	sessions, err := store.ListNamedSessions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range sessions {
		got = append(got, s.Name+" "+s.Profile+" "+s.ProviderSessionID)
	}
	slices.Sort(got)
	want := []string{"daily my_work daily-session", defaultName(first, "my_work") + " my_work moved-session", "weekly home weekly-session"}
	if !slices.Equal(got, want) {
		t.Errorf("named sessions = %q, want %q", got, want)
	}
}

func TestRenameProfilesSwapsNames(t *testing.T) {
	store := openStore(t)
	ctx := context.Background()
	sessionFor := func(profile string) string {
		name, err := statepaths.DefaultSessionName("pr", profile, "bot")
		if err != nil {
			t.Fatal(err)
		}
		return name
	}
	for _, profile := range []string{"a", "b"} {
		params := validAllocateRunParams()
		params.RunID, params.Profile = "run-"+profile, profile
		allocateRun(t, store, params)
		s := validNamedSession()
		s.Name, s.Profile, s.ProviderSessionID = sessionFor(profile), profile, "session-"+profile
		if err := store.UpsertNamedSession(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.RenameProfiles(ctx, map[string]string{"a": "b", "b": "a"}); err != nil {
		t.Fatal(err)
	}
	for was, now := range map[string]string{"a": "b", "b": "a"} {
		if run, err := store.GetRun(ctx, "run-"+was); err != nil || run.Profile != now || run.Attempt != 1 {
			t.Errorf("run-%s = %s attempt %d, %v; want %s attempt 1", was, run.Profile, run.Attempt, err, now)
		}
		if s, err := store.GetNamedSession(ctx, sessionFor(now)); err != nil || s.Profile != now || s.ProviderSessionID != "session-"+was {
			t.Errorf("default session of %s = %#v, %v", now, s, err)
		}
	}
}

func TestRenameProfilesRejectsAnEmptyName(t *testing.T) {
	store := openStore(t)
	for _, renames := range []map[string]string{{"": "work"}, {"work": " "}} {
		if _, err := store.RenameProfiles(context.Background(), renames); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("RenameProfiles(%q) = %v, want ErrInvalidInput", renames, err)
		}
	}
}

// seedCollidingProfiles records a run, a cohort, a default session and a named
// session for the same pull request under each profile.
func seedCollidingProfiles(t *testing.T, store *Store, profiles ...string) {
	t.Helper()
	ctx := context.Background()
	for _, profile := range profiles {
		params := validAllocateRunParams()
		params.RunID, params.Profile = "run-"+profile, profile
		run := allocateRun(t, store, params)
		if err := store.ReplaceReviewerCohort(ctx, ReviewerCohort{
			Scope:   ReviewerCohortScope{PRKey: run.PRKey, Profile: profile, PostingIdentity: run.PostingIdentity},
			Adapter: "codex_cli", CreatedAt: run.StartedAt, UpdatedAt: run.StartedAt,
			Members: []ReviewerCohortMember{
				{AgentID: "shared", AssignmentMode: ReviewerAssignmentBroad, Model: "gpt-5.5", Effort: "high"},
				{AgentID: "only-" + profile, AssignmentMode: ReviewerAssignmentBroad, Model: "gpt-5.5", Effort: "high"},
			},
		}); err != nil {
			t.Fatal(err)
		}
		name, err := statepaths.DefaultSessionName(run.PRKey, profile, run.PostingIdentity)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{name, "named-" + profile} {
			s := validNamedSession()
			s.Name, s.Profile, s.ProviderSessionID = name, profile, "session-"+profile
			if err := store.UpsertNamedSession(ctx, s); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// profileRecords reads every row of every table with a profile column.
func profileRecords(t *testing.T, store *Store) []string {
	t.Helper()
	var records []string
	for _, table := range profileTables {
		// #nosec G202 -- table is one of the constants in profileTables.
		rows, err := store.db.Query(`SELECT * FROM ` + table)
		if err != nil {
			t.Fatal(err)
		}
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			values, into := make([]any, len(columns)), make([]any, len(columns))
			for i := range values {
				into[i] = &values[i]
			}
			if err := rows.Scan(into...); err != nil {
				t.Fatal(err)
			}
			records = append(records, fmt.Sprintf("%s %q", table, values))
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			t.Fatal(err)
		}
	}
	slices.Sort(records)
	return records
}

func TestUndoRenameProfilesRestoresEveryRecord(t *testing.T) {
	for name, renames := range map[string]map[string]string{
		"target has records": {"work": "home"},
		"unused target":      {"work": "office"},
		"swap":               {"work": "home", "home": "work"},
		"chain":              {"work": "home", "home": "office"},
		"nothing to move":    {"gone": "home"},
	} {
		t.Run(name, func(t *testing.T) {
			store := openStore(t)
			ctx := context.Background()
			seedCollidingProfiles(t, store, "work", "home", "other")
			before := profileRecords(t, store)
			renamed, err := store.RenameProfiles(ctx, renames)
			if err != nil {
				t.Fatal(err)
			}
			if moved := !slices.Equal(profileRecords(t, store), before); moved != (name != "nothing to move") {
				t.Fatalf("records moved = %v", moved)
			}
			if err := renamed.Undo(ctx); err != nil {
				t.Fatalf("Undo: %v", err)
			}
			if after := profileRecords(t, store); !slices.Equal(after, before) {
				t.Errorf("records after the undo = %q, want %q", after, before)
			}
		})
	}
}

func TestUndoRenameProfilesLeavesPrunedRecordsDeleted(t *testing.T) {
	store := openStore(t)
	ctx := context.Background()
	seedCollidingProfiles(t, store, "work", "home")
	renamed, err := store.RenameProfiles(ctx, map[string]string{"work": "home"})
	if err != nil {
		t.Fatal(err)
	}
	for _, runID := range []string{"run-work", "run-home"} {
		if err := store.DeleteRun(ctx, runID); err != nil {
			t.Fatal(err)
		}
	}
	if deleted, err := store.DeletePR(ctx, validAllocateRunParams().PRKey); err != nil || !deleted {
		t.Fatalf("DeletePR = %v, %v", deleted, err)
	}
	if err := renamed.Undo(ctx); err != nil {
		t.Fatalf("Undo: %v", err)
	}
	for _, record := range profileRecords(t, store) {
		if !strings.HasPrefix(record, "named_sessions") {
			t.Errorf("pruned record came back: %s", record)
		}
	}
}

// A migration that adds a table with a profile column fails here until
// moveProfile moves it and profileTables lists it.
func TestRenameProfilesCoversEveryTableWithAProfile(t *testing.T) {
	store := openStore(t)
	rows, err := store.db.Query(`SELECT DISTINCT tables.name FROM sqlite_master AS tables
JOIN pragma_table_info(tables.name) AS columns
WHERE tables.type = 'table' AND columns.name LIKE '%profile%'`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		t.Fatal(err)
	}
	want := slices.Sorted(slices.Values(profileTables))
	if slices.Sort(tables); !slices.Equal(tables, want) {
		t.Errorf("tables with a profile column = %q, RenameProfiles moves %q", tables, want)
	}

	// Each of them really is moved.
	seedCollidingProfiles(t, store, "work")
	if _, err := store.RenameProfiles(context.Background(), map[string]string{"work": "home"}); err != nil {
		t.Fatal(err)
	}
	for _, table := range tables {
		var left, moved int
		// #nosec G202 -- table comes from the schema.
		if err := store.db.QueryRow(`SELECT COUNT(*) FILTER (WHERE profile = 'work'), COUNT(*) FILTER (WHERE profile = 'home') FROM `+table).Scan(&left, &moved); err != nil {
			t.Fatal(err)
		}
		if left != 0 || moved == 0 {
			t.Errorf("%s has %d rows under the old name and %d under the new one", table, left, moved)
		}
	}
}
