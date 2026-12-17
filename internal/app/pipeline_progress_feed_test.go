package app

import (
	"errors"
	"path/filepath"
	"testing"

	report "github.com/open-cli-collective/cli-common/progress"

	"github.com/open-cli-collective/codereview-cli/internal/feedtest"
	"github.com/open-cli-collective/codereview-cli/internal/llmlifecycle"
	"github.com/open-cli-collective/codereview-cli/internal/pipeline"
	"github.com/open-cli-collective/codereview-cli/internal/progress"
	"github.com/open-cli-collective/codereview-cli/internal/reviewfeed"
)

// The feed is built from the records these adapters write, so it is checked on
// the real ones.
func TestPipelineProgressReachesTheStatusFeed(t *testing.T) {
	dir := t.TempDir()
	feed := reviewfeed.Start(func(key string) string { return map[string]string{report.EnvDir: dir}[key] }, nil, "review", "example/repo#7", "https://github.com/example/repo/pull/7")
	logger := progress.New(nil, true, nil)
	logger.Observe(feed.Observe)
	agents := []string{"docs", "security", "tests", "policies"}
	selected := pipeline.ReviewerSelectionProgress{}
	for _, id := range agents {
		selected.Reviewers = append(selected.Reviewers, pipeline.ReviewerAssignmentProgress{ReviewerProgressAgent: pipeline.ReviewerProgressAgent{AgentID: id}})
	}
	newPipelineReviewerProgress(logger, "review").ReviewersSelected(selected)
	tasks := newPipelineTaskProgress(logger, "review", nil)
	event := func(id string) pipeline.LLMTaskProgressEvent {
		return pipeline.LLMTaskProgressEvent{TaskID: "t-" + id, Phase: "reviewer", AgentID: id}
	}
	tasks.StartLLMTask(event("docs")).End(nil, pipeline.LLMTaskProgressResult{Status: "succeeded"})
	tasks.StartLLMTask(event("security")).End(errors.New("model stopped"), pipeline.LLMTaskProgressResult{})
	tasks.LoadLLMTask(event("tests"), pipeline.LLMTaskProgressResult{Status: string(llmlifecycle.StatusFailedIsolated), Cached: true})
	tasks.StartLLMTask(event("policies"))
	feed.Finish(0, nil)

	files, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if len(files) != 1 {
		t.Fatalf("feeds = %v, want one", files)
	}
	read, err := feedtest.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]feedtest.Line{}
	for _, r := range read.Records {
		got[r.ID] = r
	}
	for id, state := range map[string]string{
		"review/docs": "done", "review/security": "error", "review/tests": "error", "review/policies": "working",
	} {
		if got[id].State != state {
			t.Errorf("%s = %+v, want %s", id, got[id], state)
		}
	}
	if root := got[""]; root.Progress == nil || *root.Progress != 75 {
		t.Errorf("root %+v, want 75%%", root)
	}
}
