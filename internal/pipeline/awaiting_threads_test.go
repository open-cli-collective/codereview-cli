package pipeline

import (
	"reflect"
	"testing"

	"github.com/open-cli-collective/codereview-cli/internal/gitprovider"
	"github.com/open-cli-collective/codereview-cli/internal/threadcontext"
)

func TestAwaitingFindingThreadsSelectsThreadsWaitingOnTheReviewer(t *testing.T) {
	root := threadcontext.Comment{Body: "finding", AuthoredByPostingIdentity: true, HasFindingMarker: true}
	human := threadcontext.Comment{Body: "Fixed in abc1234."}
	crReply := threadcontext.Comment{Body: "Leaving open until checked.", AuthoredByPostingIdentity: true, HasThreadReplyMarker: true}
	thread := func(id string, resolved bool, status threadcontext.Status, comments ...threadcontext.Comment) threadcontext.Thread {
		return threadcontext.Thread{ID: gitprovider.ThreadID(id), Resolved: resolved, Anchor: threadcontext.Anchor{Path: "README.md"}, Status: status, Comments: comments}
	}
	threads := []threadcontext.Thread{
		thread("waiting", false, threadcontext.Status{}, root, human, crReply),
		thread("resolved", true, threadcontext.Status{}, root, human, crReply),
		thread("human-last", false, threadcontext.Status{PendingHumanReply: true}, root, human, crReply, human),
		thread("no-human", false, threadcontext.Status{}, root, crReply),
		thread("summarized", false, threadcontext.Status{HasCRSummary: true}, root, human, crReply),
		thread("untouched", false, threadcontext.Status{}, root),
		thread("not-ours", false, threadcontext.Status{}, human, crReply),
	}
	got := awaitingFindingThreads(threads)
	want := []string{"waiting"}
	var ids []string
	for _, thread := range got {
		ids = append(ids, thread.ThreadID)
	}
	if !reflect.DeepEqual(ids, want) {
		t.Fatalf("awaiting threads = %v, want %v", ids, want)
	}
	if got[0].Path != "README.md" || got[0].Body != "finding" {
		t.Fatalf("awaiting thread = %#v, want the opening finding", got[0])
	}
}
