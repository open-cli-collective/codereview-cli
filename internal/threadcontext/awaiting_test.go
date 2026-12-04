package threadcontext

import (
	"testing"

	"github.com/open-cli-collective/codereview-cli/internal/gitprovider"
	"github.com/open-cli-collective/codereview-cli/internal/marker"
)

// Every unresolved thread CR opened with a finding, that a human replied to
// and CR has not settled with a summary, must be picked up by exactly one of thread analysis
// and the approval path. A thread in neither stays open for good.
func TestPendingAndAwaitingPartitionRepliedFindingThreads(t *testing.T) {
	finding := "finding\n\n" + actionMarker(t, marker.ActionKindInlineComment)
	reply := "reply\n\n" + actionMarker(t, marker.ActionKindThreadReply)
	summary := "summary\n\n" + threadSummaryMarker(t)
	type thread struct {
		id       string
		resolved bool
		comments []gitprovider.ThreadComment
	}
	cases := []thread{
		{"human-last", false, []gitprovider.ThreadComment{comment("a1", bot(), finding, at(1)), comment("a2", human(), "fixed", at(2))}},
		{"cr-last", false, []gitprovider.ThreadComment{comment("b1", bot(), finding, at(1)), comment("b2", human(), "fixed", at(2)), comment("b3", bot(), reply, at(3))}},
		{"human-again", false, []gitprovider.ThreadComment{comment("c1", bot(), finding, at(1)), comment("c2", human(), "fixed", at(2)), comment("c3", bot(), reply, at(3)), comment("c4", human(), "lines quoted", at(4))}},
		{"two-cr-replies", false, []gitprovider.ThreadComment{comment("d1", bot(), finding, at(1)), comment("d2", human(), "fixed", at(2)), comment("d3", bot(), reply, at(3)), comment("d4", bot(), reply, at(4))}},
		{"summarized", false, []gitprovider.ThreadComment{comment("e1", bot(), finding, at(1)), comment("e2", human(), "fixed", at(2)), comment("e3", bot(), summary, at(3))}},
		{"no-human", false, []gitprovider.ThreadComment{comment("f1", bot(), finding, at(1))}},
		{"resolved", true, []gitprovider.ThreadComment{comment("g1", bot(), finding, at(1)), comment("g2", human(), "fixed", at(2)), comment("g3", bot(), reply, at(3))}},
		{"human-thread", false, []gitprovider.ThreadComment{comment("h1", human(), "question", at(1)), comment("h2", bot(), "answer", at(2))}},
		{"human-opened-marked-reply", false, []gitprovider.ThreadComment{comment("i1", human(), "question", at(1)), comment("i2", bot(), reply, at(2))}},
	}
	raw := make([]gitprovider.InlineThread, 0, len(cases))
	for _, c := range cases {
		raw = append(raw, gitprovider.InlineThread{ID: gitprovider.ThreadID(c.id), Path: "main.go", Resolved: c.resolved, Comments: c.comments})
	}
	threads, err := Normalize(raw, Options{PostingIdentity: bot()})
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	inSet := func(set []Thread) map[gitprovider.ThreadID]bool {
		out := map[gitprovider.ThreadID]bool{}
		for _, thread := range set {
			out[thread.ID] = true
		}
		return out
	}
	pending := inSet(PendingCRAuthoredFindingThreads(threads))
	awaiting := inSet(AwaitingCRReplyFindingThreads(threads))
	want := map[string]string{
		"human-last":     "pending",
		"cr-last":        "awaiting",
		"human-again":    "pending",
		"two-cr-replies": "awaiting",
		"summarized":     "",
		"no-human":       "",
		"resolved":       "",
		"human-thread":   "",
		// CR answered a thread a human opened: not a CR finding, never closed.
		"human-opened-marked-reply": "",
	}
	for _, thread := range threads {
		id := thread.ID
		got := ""
		switch {
		case pending[id] && awaiting[id]:
			t.Fatalf("thread %s is in both sets", id)
		case pending[id]:
			got = "pending"
		case awaiting[id]:
			got = "awaiting"
		}
		if got != want[string(id)] {
			t.Fatalf("thread %s = %q, want %q", id, got, want[string(id)])
		}
		repliedUnsettled := !thread.Resolved && thread.OpenedByCRFinding() && thread.Status.HasHumanReply && !thread.Status.HasCRSummary
		if repliedUnsettled && got == "" {
			t.Fatalf("thread %s was replied to and is unsettled but in neither set", id)
		}
	}
}
