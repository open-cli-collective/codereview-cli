package llmlifecycle

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/open-cli-collective/codereview-cli/internal/llm"
)

func TestRequestCostSearchOnlyAncestor(t *testing.T) {
	parent := t.TempDir()
	a := newLifecycleCostAdapter()
	req := lifecycleRequest(t, newLifecycleStore(), a)
	req.Paths.LLMTasksDir = filepath.Join(parent, "caf\u00e9", "llm-tasks")
	if err := os.MkdirAll(req.Paths.LLMTasksDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0o100); err != nil { // #nosec G302 -- search-only temporary parent.
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(parent, 0o700); err != nil { // #nosec G302 -- restore owner access.
			t.Error(err)
		}
	})
	if _, err := os.ReadDir(parent); !os.IsPermission(err) {
		t.Skip("runner can enumerate restricted directories")
	}
	a.Queue(llm.FakeResult{Response: lifecycleCostResponse("A", `{"ok":true}`)})
	if _, err := RunStructured(context.Background(), req, decodeLifecyclePayload); err != nil {
		t.Fatal(err)
	}
	got, ok, err := LoadStructured(context.Background(), req, decodeLifecyclePayload)
	if err != nil || !ok || !got.Value.OK {
		t.Fatalf("cache: %v", err)
	}
}
