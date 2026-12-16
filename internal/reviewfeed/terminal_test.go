package reviewfeed

import (
	"bytes"
	"strings"
	"testing"

	"github.com/piekstra/status-feed/osc7501"

	"github.com/open-cli-collective/codereview-cli/internal/progress"
)

func TestATerminalGetsTheReviewAsAWholeAndItsOutcome(t *testing.T) {
	var terminal bytes.Buffer
	feed := Start(func(string) string { return "" }, &terminal, "review", "example/repo#7", "https://github.com/example/repo/pull/7")
	logger := progress.New(nil, true, nil)
	logger.Observe(feed.Observe)
	logger.InfoFields("review", "select_reviewers", "reviewers", progress.Field{Key: "selected_count", Value: "2"})
	_ = task(logger, "run_llm_task", "reviewer", "a").End(nil)
	feed.Outcome("approved", "")
	feed.Finish(0, nil)

	report := func(r osc7501.Report) string {
		t.Helper()
		r.App = "cr"
		seq, err := osc7501.Encode(r)
		if err != nil {
			t.Fatal(err)
		}
		return string(seq)
	}
	half := 50
	got := terminal.String()
	if want := report(osc7501.Report{State: osc7501.Working, Progress: &half, Msg: "1 of 2 reviewers finished"}); !strings.Contains(got, want) {
		t.Errorf("terminal got %q, want the share finished %q", got, want)
	}
	if want := report(osc7501.Report{State: osc7501.Done, Msg: "Outcome: approved"}); !strings.HasSuffix(got, want) {
		t.Errorf("terminal got %q, want it to end with %q", got, want)
	}
	// A reviewer's own record has an id; only the app's feed gets those.
	if strings.Contains(got, ":id=") || strings.Contains(got, ";id=") {
		t.Errorf("terminal got a reviewer's record: %q", got)
	}
}

func TestOnlyATerminalAPersonWatchesGetsReports(t *testing.T) {
	tests := []struct {
		name               string
		isTerminal, asJSON bool
		termName           string
		want               bool
	}{
		{"a terminal", true, false, "xterm-256color", true},
		{"a pipe or file", false, false, "xterm-256color", false},
		{"--json", true, true, "xterm-256color", false},
		{"TERM=dumb", true, false, "dumb", false},
	}
	for _, tt := range tests {
		if got := watched(tt.isTerminal, tt.asJSON, tt.termName); got != tt.want {
			t.Errorf("%s: %v, want %v", tt.name, got, tt.want)
		}
	}
	if got := Terminal(&bytes.Buffer{}, false); got != nil {
		t.Errorf("a buffer is taken for a terminal")
	}
}
