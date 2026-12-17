package reviewfeed

import (
	"bytes"
	"strings"
	"testing"

	"github.com/open-cli-collective/codereview-cli/internal/progress"
)

func TestATerminalGetsTheReviewAsAWholeAndItsOutcome(t *testing.T) {
	var terminal bytes.Buffer
	feed := Start(func(string) string { return "" }, &terminal, "review", "example/repo#7", "https://github.com/example/repo/pull/7")
	if got := terminal.String(); !strings.Contains(got, "\x1b]9;4;3;0\x07") {
		t.Errorf("terminal got %q before reviewer selection, want indeterminate progress", got)
	}
	logger := progress.New(nil, true, nil)
	logger.Observe(feed.Observe)
	logger.InfoFields("review", "select_reviewers", "reviewers", progress.Field{Key: "selected_count", Value: "2"})
	_ = task(logger, "run_llm_task", "reviewer", "a").End(nil)
	feed.Outcome("approved", "")
	feed.Finish(0, nil)

	got := terminal.String()
	if want := "\x1b]9;4;1;50\x07\x1b]7501;state=working:progress=50:app=cr:msg=MSBvZiAyIHJldmlld2VycyBmaW5pc2hlZA==\x1b\\"; !strings.Contains(got, want) {
		t.Errorf("terminal got %q, want the share finished %q", got, want)
	}
	if want := "\x1b]9;4;0;0\x07\x1b]7501;state=done:app=cr:msg=T3V0Y29tZTogYXBwcm92ZWQ=\x1b\\"; !strings.HasSuffix(got, want) {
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
