package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/open-cli-collective/codereview-cli/internal/config"
	"github.com/open-cli-collective/codereview-cli/internal/llm"
	"github.com/open-cli-collective/codereview-cli/internal/llmadapters"
	"github.com/open-cli-collective/codereview-cli/internal/llmlifecycle"
	"github.com/open-cli-collective/codereview-cli/internal/progress"
)

type costFixtureStore struct{}

func (costFixtureStore) Get(string, string) (string, error) { return "synthetic-test-key", nil }

func TestRequestCostRuntimeWrappers(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			paths := llmlifecycle.Paths{LLMTasksDir: filepath.Join(t.TempDir(), "llm-tasks")}
			path, err := paths.RequestCostCheckpoint("task")
			if err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				var c struct {
					Pending *struct {
						ID string `json:"generation_id"`
					} `json:"pending"`
				}
				data, err := os.ReadFile(path) // #nosec G304 -- fixture checkpoint.
				if err != nil || json.Unmarshal(data, &c) != nil || c.Pending == nil || c.Pending.ID != "row" {
					t.Error("no pending generation at dispatch")
				}
				_, _ = io.WriteString(w, `{"id":"resp-sample","model":"observed","service_tier":"default","status":"completed","usage":{"input_tokens":10,"output_tokens":3,"total_tokens":13,"input_tokens_details":{"cached_tokens":2,"cache_write_tokens":0}},"output_text":"{\"ok\":true}"}`)
			}))
			defer srv.Close()
			var logger *progress.Logger
			if enabled {
				logger = progress.New(io.Discard, false, time.Now)
			}
			adapter := newLazyAdapter(func() (llm.Adapter, error) {
				base, err := llmadapters.NewAPIAdapterFromConfig(config.LLMConfig{Provider: config.LLMProviderOpenAI, Auth: config.LLMAuthAPIKey, Adapter: config.LLMAdapterOpenAIAPI, Credential: config.CredentialLocation{Store: config.LocalOSCredentialStoreID, Name: "codereview/fixture"}}, costFixtureStore{}, llmadapters.APIOptions{BaseURL: srv.URL, HTTPClient: srv.Client()})
				if err != nil {
					return nil, err
				}
				return withProgressAdapter(logger, "review", base, "openai", "openai_api"), nil
			})
			req := llmlifecycle.Request{AllowNoRunCache: true, Paths: paths, Adapter: adapter, TaskID: "task", Phase: "unit", Model: "requested", Prompt: "sample", Now: time.Now, NewSessionRowID: func() string { return "row" }}
			result, err := llmlifecycle.RunStructured(context.Background(), req, func(b []byte) (bool, error) {
				var v struct {
					OK bool `json:"ok"`
				}
				err := json.Unmarshal(b, &v)
				return v.OK, err
			})
			if err != nil || !result.Value {
				t.Fatalf("wrapped request: %v", err)
			}
			meta, ok, err := llmlifecycle.ReadMetadata(paths, "task")
			if err != nil || !ok || meta.RequestCostCheckpoint == nil || meta.RequestCostEvidence == nil || len(meta.RequestCostEvidence.Attempts) != 1 {
				t.Fatal("missing persisted evidence")
			}
			a := meta.RequestCostEvidence.Attempts[0]
			if a.ProviderResponseID == nil || *a.ProviderResponseID != "resp-sample" || a.Usage == nil || a.Usage.InputTokens == nil || *a.Usage.InputTokens != 10 {
				t.Fatal("receipt was not forwarded")
			}
		})
	}
	fake := newLazyAdapter(func() (llm.Adapter, error) { return &llm.FakeAdapter{NameValue: "openai_api"}, nil })
	if llm.RequestCostSource(fake) != "" {
		t.Fatal("adapter name enabled collection")
	}
}
