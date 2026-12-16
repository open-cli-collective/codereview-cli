// Package reviewfeed reports a review to the app that runs cr, as a status feed
// (https://github.com/piekstra/status-feed) built from its progress records,
// and to a person's terminal, as OSC 7501
// (https://www.superlogical.com/rex/docs/build/program-status).
package reviewfeed

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"

	statusfeed "github.com/piekstra/status-feed"

	"github.com/open-cli-collective/codereview-cli/internal/progress"
	"github.com/open-cli-collective/codereview-cli/internal/version"
)

const maxSegment = 32

// Feed is one review's reports. Without STATUS_FEED_DIR and a terminal every
// method does nothing. Errors writing them are dropped: a review never fails
// over its feed.
type Feed struct {
	run *statusfeed.Run

	mu       sync.Mutex
	selected int
	// open counts the tasks running for each record: one reviewer can have
	// several at once.
	open     map[string]int
	failed   map[string]string
	finished map[string]bool
	outcome  map[string]any
	// endMsg is what the review came to, for the end.
	endMsg string
}

// Start begins the feed of command on the pull request named pr ("owner/repo#1")
// at url. A nil getenv takes the variables out of the process environment: the
// reviewers cr starts inherit it, and what they run, a test suite of cr among
// it, must not report to the app as runs of its own. A terminal, when not nil,
// gets the review as a whole; see Terminal.
func Start(getenv func(string) string, terminal io.Writer, command, pr, url string) *Feed {
	run, err := statusfeed.Start(statusfeed.Options{App: "cr", Version: version.Version, Title: command + " " + pr, Getenv: getenv, Terminal: terminal})
	if getenv == nil {
		_ = os.Unsetenv(statusfeed.EnvDir)
		_ = os.Unsetenv(statusfeed.EnvParent)
	}
	if err != nil || (!run.Enabled() && terminal == nil) {
		return &Feed{}
	}
	f := &Feed{run: run, open: map[string]int{}, failed: map[string]string{}, finished: map[string]bool{}}
	_ = run.Link(statusfeed.Link{Rel: "pr", Label: pr, URL: url})
	f.root("Preparing")
	return f
}

// Terminal is stderr when a person watches it: it is a terminal, stdout is not
// for a program to read (asJSON), and TERM is not "dumb". Otherwise it is nil.
func Terminal(stderr io.Writer, asJSON bool) io.Writer {
	if f, ok := stderr.(*os.File); ok && watched(readsEscapes(f), asJSON, os.Getenv("TERM")) {
		return f
	}
	return nil
}

func watched(isTerminal, asJSON bool, termName string) bool {
	return isTerminal && !asJSON && termName != "dumb"
}

// Observe takes one progress record.
func (f *Feed) Observe(e progress.Event) {
	if f == nil || f.run == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch e.Op {
	case progress.OpSelectReviewers:
		f.selected, _ = strconv.Atoi(e.Field(progress.FieldSelectedCount))
		f.root("Reviewing")
	case progress.OpRunLLMTask, progress.OpLoadLLMTask:
		f.task(e)
	}
}

func (f *Feed) task(e progress.Event) {
	id, title := record(e.Field(progress.FieldPhase), e.Field(progress.FieldAgentID))
	if id == "" {
		return
	}
	if e.Kind == "start" {
		if f.open[id] == 0 {
			delete(f.failed, id)
		}
		f.open[id]++
		_ = f.run.Status(statusfeed.Record{ID: id, Title: title, State: statusfeed.Working})
		// A reviewer asked to go on, to cover what it missed, is not finished.
		if f.finished[id] {
			delete(f.finished, id)
			f.root("")
		}
		return
	}
	f.open[id]--
	if e.Kind == "error" {
		f.failed[id] = e.Err
	} else if strings.HasPrefix(e.Field(progress.FieldTaskStatus), "failed") {
		// A failure loaded from an earlier run is not an error of this one.
		f.failed[id] = "Failed in an earlier run"
	}
	if f.open[id] > 0 {
		return
	}
	rec := statusfeed.Record{ID: id, Title: title, State: statusfeed.Done}
	if msg, bad := f.failed[id]; bad {
		rec.State, rec.Msg = statusfeed.Error, msg
	} else if e.Op == progress.OpLoadLLMTask {
		rec.Msg = "Reused from an earlier run"
	}
	_ = f.run.Status(rec)
	if strings.HasPrefix(id, "review/") && !f.finished[id] {
		f.finished[id] = true
		f.root("")
	}
}

// root reports the review as a whole. Progress is the share of selected
// reviewers that finished, left out until they are selected; from then on the
// count is the message.
func (f *Feed) root(msg string) {
	rec := statusfeed.Record{State: statusfeed.Working, Msg: msg}
	if f.selected > 0 {
		done := min(len(f.finished), f.selected)
		percent := done * 100 / f.selected
		rec.Progress = &percent
		rec.Msg = strconv.Itoa(done) + " of " + strconv.Itoa(f.selected) + " reviewers finished"
	}
	_ = f.run.Status(rec)
}

// Outcome keeps how a live review came out, for the end: its outcome, or the
// message that says why there was none to give.
func (f *Feed) Outcome(outcome, message string) {
	if f == nil || f.run == nil || outcome == "" && message == "" {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.endMsg = message
	if outcome != "" {
		f.outcome = map[string]any{"outcome": outcome}
		f.endMsg = "Outcome: " + outcome
	}
}

// Finish ends the feed with the exit code cr exits with for err.
func (f *Feed) Finish(exit int, err error) {
	if f == nil || f.run == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	end := statusfeed.End{Exit: exit, State: statusfeed.Done, Msg: "Finished", Outcome: f.outcome}
	if f.endMsg != "" {
		end.Msg = f.endMsg
	}
	if err != nil {
		end.State, end.Msg = statusfeed.Error, "Failed: "+err.Error()
	}
	_ = f.run.End(end)
}

// Interrupt ends the reports as interrupted, with the exit code cr ends with.
// It takes no lock of the Feed's, but waits for a write under way, so the caller
// must let a second signal through.
func (f *Feed) Interrupt(exit int) {
	if f == nil || f.run == nil {
		return
	}
	_ = f.run.End(statusfeed.End{Exit: exit, State: statusfeed.Idle, Msg: "Interrupted"})
}

// record is the feed id and title of a task: a reviewer's under review/, any
// other task by its phase.
func record(phase, agent string) (id, title string) {
	if agent != "" {
		return "review/" + segment(agent), agent
	}
	if phase == "" {
		return "", ""
	}
	return segment(phase), strings.ToUpper(phase[:1]) + strings.ReplaceAll(phase[1:], "_", " ")
}

// segment is name in the characters and length a feed id allows. One cut short
// ends in a digest of the whole, so two long names stay apart.
func segment(name string) string {
	out := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_.+-", r) {
			return r
		}
		return '-'
	}, name)
	if len(out) > maxSegment {
		sum := sha256.Sum256([]byte(name))
		out = out[:maxSegment-7] + "-" + hex.EncodeToString(sum[:3])
	}
	return out
}
