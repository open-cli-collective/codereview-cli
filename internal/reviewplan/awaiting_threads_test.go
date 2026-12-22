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

// A withheld approval had no complete reviewer read of the head behind it, so
// it must not close threads.
func TestAwaitingThreadsStayOpenWhenApprovalIsWithheld(t *testing.T) {
	for name, mutate := range map[string]func(*Request){
		"reviewer failure": func(req *Request) {
			req.RunSummary.ReviewerFailures = []ReviewerFailureSummary{{AgentID: "harness:reviewer", Error: "timed out"}}
		},
		"incomplete coverage": func(req *Request) {
			req.RunSummary.ReviewerCoverage = []ReviewerCoverageSummary{{AgentID: "unassigned", Status: "incomplete_unassigned", SkippedFiles: []string{"main.go"}}}
		},
		"self approval": func(req *Request) {
			req.EventOptions.PostingIdentityIsPRAuthor = true
		},
	} {
		t.Run(name, func(t *testing.T) {
			req := approvingRequest()
			req.AwaitingThreads = []AwaitingThread{{ThreadID: "thread-9", Path: "docs/README.md", Body: "the README describes the old default"}}
			mutate(&req)
			plan, err := Build(req)
			if err != nil {
				t.Fatal(err)
			}
			if plan.Outcome == OutcomeApproved {
				t.Fatalf("outcome = approved, want the approval withheld")
			}
			if got := len(actionsOfKind(plan.Actions, ActionKindThreadReply)) + len(actionsOfKind(plan.Actions, ActionKindResolveThread)); got != 0 {
				t.Fatalf("thread actions = %d, want none on a withheld approval", got)
			}
		})
	}
}

// Closing a thread nobody is waiting on is housekeeping: a failed resolve
// must not fail a run whose approval was already submitted.
func TestApprovalClosesAreNotRequired(t *testing.T) {
	req := approvingRequest()
	req.AwaitingThreads = []AwaitingThread{{ThreadID: "thread-9", Path: "docs/README.md", Body: "the README describes the old default"}}
	plan, err := Build(req)
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range append(actionsOfKind(plan.Actions, ActionKindThreadReply), actionsOfKind(plan.Actions, ActionKindResolveThread)...) {
		if action.Required {
			t.Fatalf("action %s is required, want optional", action.ActionID)
		}
	}
	if len(req.ThreadResponses) != 0 || len(req.ThreadActions) != 0 {
		t.Fatalf("Build changed its input request")
	}
}

// The planner decides to resolve, so it fails closed when it cannot compare a
// thread's opening finding with this run's findings.
func TestAwaitingThreadWithoutAComparableFindingStaysOpen(t *testing.T) {
	for name, body := range map[string]string{
		"empty":        "",
		"whitespace":   " \t\n",
		"markers only": "<!-- codereview:skip -->",
	} {
		t.Run(name, func(t *testing.T) {
			req := approvingRequest()
			req.AwaitingThreads = []AwaitingThread{{ThreadID: "thread-9", Path: "docs/README.md", Body: body}}
			plan, err := Build(req)
			if err != nil {
				t.Fatal(err)
			}
			if plan.Outcome != OutcomeApproved {
				t.Fatalf("outcome = %q, want approved", plan.Outcome)
			}
			if got := len(actionsOfKind(plan.Actions, ActionKindResolveThread)) + len(actionsOfKind(plan.Actions, ActionKindThreadReply)); got != 0 {
				t.Fatalf("thread actions = %d, want none", got)
			}
		})
	}
}

func TestApprovalClosesOnlyComparableWaitingThreads(t *testing.T) {
	req := approvingRequest()
	req.AwaitingThreads = []AwaitingThread{
		{ThreadID: "a", Path: "a.go", Body: " "},
		{ThreadID: "b", Path: "b.go", Body: "old problem"},
		{ThreadID: "c", Path: "c.go", Body: "<!-- codereview:skip -->"},
	}
	plan, err := Build(req)
	if err != nil || plan.Outcome != OutcomeApproved {
		t.Fatalf("outcome = %q, error = %v, want approval", plan.Outcome, err)
	}
	replies := actionsOfKind(plan.Actions, ActionKindThreadReply)
	resolves := actionsOfKind(plan.Actions, ActionKindResolveThread)
	if len(replies) != 1 || len(resolves) != 1 || replies[0].ThreadID != "b" || resolves[0].ThreadID != "b" {
		t.Fatalf("unexpected actions: %#v", plan.Actions)
	}
}
