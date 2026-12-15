package reviewfeed

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	statusfeed "github.com/piekstra/status-feed"

	"github.com/open-cli-collective/codereview-cli/internal/progress"
)

func start(t *testing.T) (*Feed, *progress.Logger, func() *statusfeed.Feed) {
	t.Helper()
	dir := t.TempDir()
	feed := Start(func(key string) string {
		if key == statusfeed.EnvDir {
			return dir
		}
		return ""
	}, "review", "example/repo#7", "https://github.com/example/repo/pull/7")
	// Quiet: the feed does not depend on the lines.
	logger := progress.New(nil, true, nil)
	logger.Observe(feed.Observe)
	return feed, logger, func() *statusfeed.Feed {
		t.Helper()
		files, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
		if len(files) != 1 {
			t.Fatalf("feeds = %v, want one", files)
		}
		read, err := statusfeed.ReadFile(files[0])
		if err != nil {
			t.Fatal(err)
		}
		if len(read.Ignored) != 0 {
			t.Fatalf("a reader ignores lines cr wrote: %+v", read.Ignored)
		}
		return read
	}
}

func task(logger *progress.Logger, op, phase, agent string) *progress.Span {
	return logger.StartFields("review", op, "llm_task", progress.Field{Key: "phase", Value: phase}, progress.Field{Key: "agent_id", Value: agent})
}

func states(feed *statusfeed.Feed) map[string]string {
	out := map[string]string{}
	for _, r := range feed.Records {
		out[r.ID] = string(r.State) + " " + r.Msg
	}
	return out
}

func TestAReviewReportsEachReviewerAndHowItEnded(t *testing.T) {
	feed, logger, read := start(t)
	_ = task(logger, "run_llm_task", "selection", "").End(nil)
	logger.InfoFields("review", "select_reviewers", "reviewers", progress.Field{Key: "selected_count", Value: "4"})
	docs := task(logger, "run_llm_task", "reviewer", "documentation:docs")
	security := task(logger, "run_llm_task", "reviewer", "security:code")
	_ = task(logger, "load_llm_task", "reviewer", "go:tests").End(nil)
	_ = docs.End(nil)
	_ = security.End(errors.New("model stopped"))
	feed.Outcome("approved", "")
	feed.Finish(context.Background(), 0, nil)

	got := read()
	if got.Run.App != "cr" || got.Run.Title != "review example/repo#7" || len(got.Links) != 1 || got.Links[0].Rel != "pr" {
		t.Errorf("run %+v links %+v", got.Run, got.Links)
	}
	want := map[string]string{
		"selection":                 "done ",
		"review/documentation-docs": "done ",
		"review/go-tests":           "done Reused from an earlier run",
		"review/security-code":      "error model stopped",
	}
	records := states(got)
	for id, state := range want {
		if records[id] != state {
			t.Errorf("%s = %q, want %q", id, records[id], state)
		}
	}
	if got.End == nil || got.End.State != statusfeed.Done || got.End.Msg != "Outcome: approved" || got.End.Outcome["outcome"] != "approved" {
		t.Errorf("end %+v", got.End)
	}
}

func TestProgressIsTheShareOfSelectedReviewersFinished(t *testing.T) {
	_, logger, read := start(t)
	root := func() statusfeed.Record {
		for _, r := range read().Records {
			if r.ID == "" {
				return r
			}
		}
		t.Fatal("no root record")
		return statusfeed.Record{}
	}
	if r := root(); r.Progress != nil || r.Msg != "Preparing" {
		t.Errorf("before selection: %+v", r)
	}
	logger.InfoFields("review", "select_reviewers", "reviewers", progress.Field{Key: "selected_count", Value: "2"})
	_ = task(logger, "run_llm_task", "reviewer", "a").End(nil)
	// A second pass by the same reviewer is not another reviewer.
	_ = task(logger, "run_llm_task", "reviewer-coverage-repair", "a").End(nil)
	// The library writes a record's newest report at most a second later.
	for deadline := time.Now().Add(5 * time.Second); root().Progress == nil && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	if r := root(); r.Progress == nil || *r.Progress != 50 || r.Msg != "1 of 2 reviewers finished" {
		t.Errorf("after one of two: %+v", r)
	}
}

func TestAReviewerIsWorkingUntilItsLastTaskEnds(t *testing.T) {
	feed, logger, read := start(t)
	first := task(logger, "run_llm_task", "reviewer", "a")
	second := task(logger, "run_llm_task", "reviewer", "a")
	_ = first.End(errors.New("one part failed"))
	if got := states(read())["review/a"]; got != "working " {
		t.Errorf("with a task left: %q", got)
	}
	_ = second.End(nil)
	feed.Finish(context.Background(), 0, nil)
	if got := states(read())["review/a"]; got != "error one part failed" {
		t.Errorf("after the last: %q", got)
	}
}

func TestTheEndCarriesTheExitCodeAndAnInterrupt(t *testing.T) {
	feed, _, read := start(t)
	feed.Finish(context.Background(), 5, errors.New("status 502"))
	if end := read().End; end.Exit != 5 || end.State != statusfeed.Error || end.Msg != "Failed: status 502" {
		t.Errorf("end %+v", end)
	}
	feed, _, read = start(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	feed.Finish(ctx, 1, ctx.Err())
	if end := read().End; end.Exit != 1 || end.State != statusfeed.Idle || end.Msg != "Interrupted" {
		t.Errorf("end %+v", end)
	}
}

func TestNothingIsWrittenWithoutADirectory(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	feed := Start(func(string) string { return "" }, "review", "example/repo#7", "https://github.com/example/repo/pull/7")
	logger := progress.New(nil, true, nil)
	logger.Observe(feed.Observe)
	_ = task(logger, "run_llm_task", "reviewer", "a").End(nil)
	feed.Outcome("approved", "")
	feed.Finish(context.Background(), 0, nil)
	if files, _ := os.ReadDir(dir); len(files) != 0 {
		t.Errorf("wrote %v", files)
	}
}

func TestLongReviewerNamesStayApart(t *testing.T) {
	a, _ := record("reviewer", "harness-engineering:self-documenting-code-reviewer")
	b, _ := record("reviewer", "harness-engineering:self-documenting-docs-reviewer")
	if a == b || len(a) > len("review/")+maxSegment {
		t.Errorf("%q %q", a, b)
	}
}
