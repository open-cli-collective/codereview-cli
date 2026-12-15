// Package reviewfeed reports a review to the app that runs cr, as a status feed
// (https://github.com/piekstra/status-feed) built from its progress records.
package reviewfeed

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"sync"

	statusfeed "github.com/piekstra/status-feed"

	"github.com/open-cli-collective/codereview-cli/internal/progress"
	"github.com/open-cli-collective/codereview-cli/internal/version"
)

const maxSegment = 32

// Feed is one review's status feed. Without STATUS_FEED_DIR every method does
// nothing. Errors writing it are dropped: a review never fails over its feed.
type Feed struct {
	run *statusfeed.Run

	mu       sync.Mutex
	selected int
	// open counts the tasks running for each record: one reviewer can have
	// several at once.
	open     map[string]int
	failed   map[string]string
	finished map[string]bool
	msg      string
	outcome  map[string]any
}

// Start begins the feed of command on the pull request named pr ("owner/repo#1")
// at url. A nil getenv reads the process environment.
func Start(getenv func(string) string, command, pr, url string) *Feed {
	run, err := statusfeed.Start(statusfeed.Options{App: "cr", Version: version.Version, Title: command + " " + pr, Getenv: getenv})
	if err != nil || !run.Enabled() {
		return &Feed{}
	}
	f := &Feed{run: run, open: map[string]int{}, failed: map[string]string{}, finished: map[string]bool{}}
	_ = run.Link(statusfeed.Link{Rel: "pr", Label: pr, URL: url})
	f.root("Preparing")
	return f
}

// Observe takes one progress record.
func (f *Feed) Observe(e progress.Event) {
	if f == nil || f.run == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch e.Op {
	case "select_reviewers":
		f.selected, _ = strconv.Atoi(e.Field("selected_count"))
		f.root("Reviewing")
	case "run_llm_task", "load_llm_task":
		f.task(e)
	}
}

func (f *Feed) task(e progress.Event) {
	id, title := record(e.Field("phase"), e.Field("agent_id"))
	if id == "" {
		return
	}
	if e.Kind == "start" {
		if f.open[id] == 0 {
			delete(f.failed, id)
		}
		f.open[id]++
		_ = f.run.Status(statusfeed.Record{ID: id, Title: title, State: statusfeed.Working})
		return
	}
	f.open[id]--
	if e.Kind == "error" {
		f.failed[id] = e.Err
	}
	if f.open[id] > 0 {
		return
	}
	rec := statusfeed.Record{ID: id, Title: title, State: statusfeed.Done}
	if msg, bad := f.failed[id]; bad {
		rec.State, rec.Msg = statusfeed.Error, msg
	} else if e.Op == "load_llm_task" {
		rec.Msg = "Reused from an earlier run"
	}
	_ = f.run.Status(rec)
	if strings.HasPrefix(id, "review/") && !f.finished[id] {
		f.finished[id] = true
		f.root(f.msg)
	}
}

// root reports the review as a whole. Progress is the share of selected
// reviewers that finished, left out until they are selected.
func (f *Feed) root(msg string) {
	f.msg = msg
	rec := statusfeed.Record{State: statusfeed.Working, Msg: msg}
	if f.selected > 0 {
		done := min(len(f.finished), f.selected)
		percent := done * 100 / f.selected
		rec.Progress = &percent
		rec.Msg = strconv.Itoa(done) + " of " + strconv.Itoa(f.selected) + " reviewers finished"
	}
	_ = f.run.Status(rec)
}

// Outcome keeps how a posted review came out, for the end.
func (f *Feed) Outcome(outcome, message string) {
	if f == nil || f.run == nil || outcome == "" && message == "" {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.msg = message
	if outcome != "" {
		f.outcome = map[string]any{"outcome": outcome}
		f.msg = "Outcome: " + outcome
	}
}

// Finish ends the feed with the exit code cr exits with for err.
func (f *Feed) Finish(ctx context.Context, exit int, err error) {
	if f == nil || f.run == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	end := statusfeed.End{Exit: exit, State: statusfeed.Done, Msg: "Finished", Outcome: f.outcome}
	if f.outcome != nil {
		end.Msg = f.msg
	}
	switch {
	case err != nil && ctx.Err() != nil:
		end.State, end.Msg = statusfeed.Idle, "Interrupted"
	case err != nil:
		end.State, end.Msg = statusfeed.Error, "Failed: "+err.Error()
	}
	_ = f.run.End(end)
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
