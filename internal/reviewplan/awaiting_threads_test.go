package reviewplan

import (
	"strings"
	"testing"

	"github.com/open-cli-collective/codereview-cli/internal/review"
)

func approvingRequest(findings ...review.Finding) Request {
	req := baseRequest()
	req.ProviderCaps.ThreadResolution = true
	req.Findings = findings
	req.Rollup = review.Rollup{ReviewEvent: review.ReviewEventApprove}
	for _, f := range findings {
		req.Rollup.OrderedFindings = append(req.Rollup.OrderedFindings, f.ID)
	}
	return req
}

func minorFinding(id string) review.Finding {
	f := finding(id, "main.go", review.Anchor{Kind: review.AnchorKindLine, Side: review.DiffSideRight, Line: 12})
	f.Severity = review.SeverityMinor
	return f
}

// A thread cr answered without resolving waits on a pass that never comes.
// The approving review is that pass.
func TestApprovalResolvesThreadsLeftWaitingOnTheReviewer(t *testing.T) {
	req := approvingRequest()
	req.AwaitingThreads = []AwaitingThread{{ThreadID: "thread-9", Path: "docs/README.md", Body: "the README describes the old default"}}

	plan, err := Build(req)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Outcome != OutcomeApproved {
		t.Fatalf("outcome = %q, want approved", plan.Outcome)
	}
	replies := actionsOfKind(plan.Actions, ActionKindThreadReply)
	resolves := actionsOfKind(plan.Actions, ActionKindResolveThread)
	if len(replies) != 1 || len(resolves) != 1 || replies[0].ThreadID != "thread-9" || resolves[0].ThreadID != "thread-9" {
		t.Fatalf("replies = %#v resolves = %#v, want one reply and one resolve on thread-9", replies, resolves)
	}
	if !replies[0].ThreadReply.Summary || !strings.Contains(replies[0].ThreadReply.Body, "approved `1234567890ab`") {
		t.Fatalf("reply = %#v, want a summary naming the approved commit", replies[0].ThreadReply)
	}
	if !strings.Contains(plan.RollupMarkdown, "1 PR discussion threads considered. 1 summarized; 1 resolved.") {
		t.Fatalf("rollup does not count the closed thread:\n%s", plan.RollupMarkdown)
	}
}

func TestAwaitingThreadsStayOpenWithoutAnApproval(t *testing.T) {
	req := baseRequest() // request_changes on a major finding
	req.ProviderCaps.ThreadResolution = true
	req.AwaitingThreads = []AwaitingThread{{ThreadID: "thread-9", Path: "docs/README.md", Body: "the README describes the old default"}}
	plan, err := Build(req)
	if err != nil {
		t.Fatal(err)
	}
	if got := actionsOfKind(plan.Actions, ActionKindResolveThread); len(got) != 0 {
		t.Fatalf("resolves = %#v, want none when the review does not approve", got)
	}
}

func TestAwaitingThreadsStayOpenWhenResolutionIsOff(t *testing.T) {
	req := approvingRequest()
	req.ProviderCaps.ThreadResolution = false
	req.AwaitingThreads = []AwaitingThread{{ThreadID: "thread-9", Path: "docs/README.md", Body: "the README describes the old default"}}
	plan, err := Build(req)
	if err != nil {
		t.Fatal(err)
	}
	if got := actionsOfKind(plan.Actions, ActionKindThreadReply); len(got) != 0 {
		t.Fatalf("replies = %#v, want none when thread resolution is off", got)
	}
}

// A reviewer that raised the same finding again still believes it.
func TestAwaitingThreadStaysOpenWhenTheFindingIsRaisedAgain(t *testing.T) {
	again := minorFinding("f-1")
	body := postedBody(t, approvingRequest(again))
	req := approvingRequest(again)
	req.AwaitingThreads = []AwaitingThread{{ThreadID: "thread-9", Path: "main.go", Body: body}}
	plan, err := Build(req)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Outcome != OutcomeApproved {
		t.Fatalf("outcome = %q, want approved with a minor finding", plan.Outcome)
	}
	if got := actionsOfKind(plan.Actions, ActionKindResolveThread); len(got) != 0 {
		t.Fatalf("resolves = %#v, want the re-raised thread left open", got)
	}
}

// A thread this run already answered keeps that answer alone.
func TestAwaitingThreadAnsweredThisRunIsNotClosedTwice(t *testing.T) {
	req := approvingRequest()
	req.ThreadResponses = []review.ThreadResponseAction{{Kind: review.ThreadResponseReply, ThreadID: "thread-9", Body: "Thanks."}}
	req.AwaitingThreads = []AwaitingThread{{ThreadID: "thread-9", Path: "docs/README.md", Body: "the README describes the old default"}}
	plan, err := Build(req)
	if err != nil {
		t.Fatal(err)
	}
	if got := actionsOfKind(plan.Actions, ActionKindThreadReply); len(got) != 1 {
		t.Fatalf("replies = %#v, want only this run's answer", got)
	}
	if got := actionsOfKind(plan.Actions, ActionKindResolveThread); len(got) != 0 {
		t.Fatalf("resolves = %#v, want none", got)
	}
}
