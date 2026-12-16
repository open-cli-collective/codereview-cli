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
	logger := progress.New(nil, true, nil)
	logger.Observe(feed.Observe)
	_ = task(logger, "run_llm_task", "reviewer", "a").End(nil)
	feed.Outcome("approved", "")
	feed.Finish(0, nil)

	reports := strings.Split(strings.TrimSuffix(terminal.String(), "\x1b\\"), "\x1b\\")
	for _, r := range reports {
		// A reviewer's own record has an id; only the app's feed gets those.
		if !strings.HasPrefix(r, "\x1b]7501;") || !strings.Contains(r, "app=cr") || strings.Contains(r, "id=") {
			t.Errorf("report %q", r)
		}
	}
	if first, last := reports[0], reports[len(reports)-1]; !strings.Contains(first, "state=working") || !strings.Contains(last, "state=done") {
		t.Errorf("reports %q", reports)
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
