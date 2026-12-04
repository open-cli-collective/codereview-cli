package pipeline

import (
	"testing"

	"github.com/open-cli-collective/codereview-cli/internal/gitprovider"
	"github.com/open-cli-collective/codereview-cli/internal/threadcontext"
)

// Which threads wait is decided in threadcontext; the pipeline only maps them
// to the opening finding the plan compares against.
func TestAwaitingFindingThreadsMapsTheOpeningFinding(t *testing.T) {
	root := threadcontext.Comment{Body: "finding", AuthoredByPostingIdentity: true, HasFindingMarker: true}
	human := threadcontext.Comment{Body: "Fixed in abc1234."}
	crReply := threadcontext.Comment{Body: "Leaving open until checked.", AuthoredByPostingIdentity: true, HasThreadReplyMarker: true}
	waiting := threadcontext.Status{CRAuthoredFinding: true, HasHumanReply: true}
	threads := []threadcontext.Thread{
		{ID: gitprovider.ThreadID("waiting"), Anchor: threadcontext.Anchor{Path: "README.md"}, Status: waiting, Comments: []threadcontext.Comment{root, human, crReply}},
		{ID: gitprovider.ThreadID("human-opened"), Anchor: threadcontext.Anchor{Path: "README.md"}, Status: waiting, Comments: []threadcontext.Comment{human, crReply}},
		{ID: gitprovider.ThreadID("pending"), Anchor: threadcontext.Anchor{Path: "README.md"}, Status: threadcontext.Status{CRAuthoredFinding: true, HasHumanReply: true, PendingHumanReply: true}, Comments: []threadcontext.Comment{root, human}},
	}
	got := awaitingFindingThreads(threads)
	if len(got) != 1 || got[0].ThreadID != "waiting" || got[0].Path != "README.md" || got[0].Body != "finding" {
		t.Fatalf("awaiting threads = %#v, want the waiting thread with its opening finding", got)
	}
}
