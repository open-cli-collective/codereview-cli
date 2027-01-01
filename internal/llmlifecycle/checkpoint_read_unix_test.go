//go:build unix

package llmlifecycle

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/open-cli-collective/codereview-cli/internal/llm"
	"golang.org/x/sys/unix"
)

func TestRequestCostFIFOAllowsCacheReuse(t *testing.T) {
	a := newLifecycleCostAdapter()
	req := lifecycleRequest(t, newLifecycleStore(), a)
	a.Queue(llm.FakeResult{SessionID: "provider-A", Response: lifecycleCostResponse("A", `{"ok":true}`)})
	if _, err := RunStructured(context.Background(), req, decodeLifecyclePayload); err != nil {
		t.Fatal(err)
	}
	p, err := req.Paths.RequestCostCheckpoint(req.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if err = unix.Mkfifo(p, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan bool, 1)
	go func() {
		loaded, ok, err := LoadStructured(context.Background(), req, decodeLifecyclePayload)
		done <- err == nil && ok && loaded.Cached && loaded.Value.OK && loaded.Draft.Response.RequestCostEvidence != nil && slices.Contains(loaded.Draft.Response.RequestCostEvidence.Gaps, llm.CostGapCheckpoint)
	}()
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("expected cached result with checkpoint gap")
		}
	case <-time.After(5 * time.Second):
		if fd, err := unix.Open(p, unix.O_WRONLY|unix.O_NONBLOCK, 0); err == nil {
			_ = unix.Close(fd)
		}
		t.Fatal("cache load blocked on FIFO")
	}
}
