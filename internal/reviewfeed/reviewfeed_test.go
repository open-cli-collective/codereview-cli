package reviewfeed

import (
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
	}, nil, "review", "example/repo#7", "https://github.com/example/repo/pull/7")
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
	feed.Finish(0, nil)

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
	feed.Finish(0, nil)
	if got := states(read())["review/a"]; got != "error one part failed" {
		t.Errorf("after the last: %q", got)
	}
}

func TestTheEndCarriesTheExitCodeOrWhyThereWasNoReview(t *testing.T) {
	feed, _, read := start(t)
	feed.Finish(5, errors.New("status 502"))
	if end := read().End; end.Exit != 5 || end.State != statusfeed.Error || end.Msg != "Failed: status 502" {
		t.Errorf("end %+v", end)
	}
	feed, _, read = start(t)
	feed.Outcome("", "review already approved")
	feed.Finish(0, nil)
	if end := read().End; end.State != statusfeed.Done || end.Msg != "review already approved" || end.Outcome != nil {
		t.Errorf("end %+v", end)
	}
}

func TestAFailureReusedFromAnEarlierRunIsAFailure(t *testing.T) {
	feed, logger, read := start(t)
	task(logger, progress.OpLoadLLMTask, "reviewer", "a").EndFields(nil, progress.Field{Key: progress.FieldTaskStatus, Value: "failed_isolated"})
	task(logger, progress.OpLoadLLMTask, "reviewer", "b").EndFields(nil, progress.Field{Key: progress.FieldTaskStatus, Value: "succeeded"})
	feed.Finish(0, nil)
	got := states(read())
	if got["review/a"] != "error Failed in an earlier run" || got["review/b"] != "done Reused from an earlier run" {
		t.Errorf("%v", got)
	}
}

func TestAReviewerSentBackIsNotFinished(t *testing.T) {
	feed, logger, _ := start(t)
	logger.InfoFields("review", progress.OpSelectReviewers, "reviewers", progress.Field{Key: progress.FieldSelectedCount, Value: "1"})
	_ = task(logger, progress.OpRunLLMTask, "reviewer", "a").End(nil)
	if len(feed.finished) != 1 {
		t.Fatalf("finished %v", feed.finished)
	}
	repair := task(logger, progress.OpRunLLMTask, "reviewer-coverage-repair", "a")
	if len(feed.finished) != 0 || feed.open["review/a"] != 1 {
		t.Errorf("while it goes on: finished %v open %v", feed.finished, feed.open)
	}
	_ = repair.End(nil)
	if len(feed.finished) != 1 {
		t.Errorf("after: finished %v", feed.finished)
	}
}

func TestNothingIsWrittenWithoutADirectory(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	feed := Start(func(string) string { return "" }, nil, "review", "example/repo#7", "https://github.com/example/repo/pull/7")
	logger := progress.New(nil, true, nil)
	logger.Observe(feed.Observe)
	_ = task(logger, "run_llm_task", "reviewer", "a").End(nil)
	feed.Outcome("approved", "")
	feed.Finish(0, nil)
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

func TestWhatCrStartsDoesNotInheritTheFeed(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(statusfeed.EnvDir, dir)
	t.Setenv(statusfeed.EnvParent, "outer")
	Start(nil, nil, "review", "example/repo#7", "https://github.com/example/repo/pull/7").Finish(0, nil)
	for _, key := range []string{statusfeed.EnvDir, statusfeed.EnvParent} {
		if value, ok := os.LookupEnv(key); ok {
			t.Errorf("%s = %q is left for reviewers", key, value)
		}
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if len(files) != 1 {
		t.Fatalf("feeds = %v, want one", files)
	}
	if read, err := statusfeed.ReadFile(files[0]); err != nil || read.Run.Parent != "outer" {
		t.Errorf("run %+v, %v: want its own parent kept", read, err)
	}
}
