//go:build unix

package llmlifecycle

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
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

func TestRequestCostWriteIgnoresFixedTemporaryFIFO(t *testing.T) {
	req := lifecycleRequest(t, nil, newLifecycleCostAdapter())
	p, err := req.Paths.RequestCostCheckpoint(req.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err = unix.Mkfifo(p+".tmp", 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := beginCostGeneration(req, "new", nil); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		if fd, err := unix.Open(p+".tmp", unix.O_RDONLY|unix.O_NONBLOCK, 0); err == nil {
			_ = unix.Close(fd)
		}
		t.Fatal("write blocked on stale FIFO")
	}
	c, gap := readCostCheckpoint(req.Paths, req.TaskID, req.RunID, false)
	if gap != "" || c == nil || c.Pending == nil || c.Pending.GenerationID != "new" {
		t.Fatal("new checkpoint unavailable")
	}
}

func TestRequestCostUnreadableCheckpointIsNotReplaced(t *testing.T) {
	a := newLifecycleCostAdapter()
	req := lifecycleRequest(t, newLifecycleStore(), a)
	a.Queue(llm.FakeResult{Response: lifecycleCostResponse("A", `{"ok":true}`)})
	if _, err := RunStructured(context.Background(), req, decodeLifecyclePayload); err != nil {
		t.Fatal(err)
	}
	path, _ := req.Paths.RequestCostCheckpoint(req.TaskID)
	before, err := os.ReadFile(path) // #nosec G304 -- temporary fixture.
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(path); !errors.Is(err, os.ErrPermission) {
		t.Skip("privileged runner")
	} // #nosec G304 -- temporary fixture.
	got, ok, err := LoadStructured(context.Background(), req, decodeLifecyclePayload)
	if err != nil || !ok || !got.Value.OK {
		t.Fatal("cache not reusable")
	}
	if err := ResetIfInputFingerprintChanged(req.Paths, req.TaskID, "changed"); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("reset: %v", err)
	}
	if _, err := beginCostGeneration(req, "another", nil); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("begin: %v", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path) // #nosec G304 -- temporary fixture.
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("checkpoint replaced")
	}
}
