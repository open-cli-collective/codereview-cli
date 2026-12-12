package ledger

import (
	"context"
	"errors"
	"reflect"
	"slices"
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
		if err := store.RenameProfiles(ctx, map[string]string{"default": "my_work"}); err != nil {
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
	if err := store.RenameProfiles(ctx, map[string]string{"a": "b", "b": "a"}); err != nil {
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
		if err := store.RenameProfiles(context.Background(), renames); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("RenameProfiles(%q) = %v, want ErrInvalidInput", renames, err)
		}
	}
}
