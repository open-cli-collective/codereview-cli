package pipeline

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/open-cli-collective/codereview-cli/internal/llm"
	"github.com/open-cli-collective/codereview-cli/internal/llmlifecycle"
	"github.com/open-cli-collective/codereview-cli/internal/reviewplan"
)

func TestDirectOpenAIAndCodexCannotUseLegacyAggregateEstimator(t *testing.T) {
	catalog := pipelineCatalogWithRevision(t, "synthetic-request-cost-catalog")
	in, out := 1_000_000, 1_000_000
	// The synthetic choice is deliberately priced by the legacy all-band
	// catalog: runtime provenance, rather than a model-prefix guess, must block it.
	draft := sessionDraft{Adapter: "claude_cli", Model: "claude-sonnet-5-6", Response: llm.Response{Usage: llm.Usage{TokensIn: &in, TokensOut: &out, Speed: "standard"}}}
	control := workstreamUsageFromTotalsForCatalog("reviewer", draftWorkstreamTotals(draft), catalog)
	if control.CostUSD == nil || !control.CostEstimated || *control.CostUSD != 12 {
		t.Fatalf("missing positive control: %#v", control)
	}
	combined := func() reviewplan.WorkstreamUsage {
		return workstreamUsageFromTotalsForCatalog("reviewer", combineReviewerWorkstreamTotals([]sessionDraft{draft, draft}), catalog)
	}
	if got := combined(); got.CostUSD == nil || *got.CostUSD != 24 || !got.CostEstimated {
		t.Fatalf("missing combined control: %#v", got)
	}
	for _, adapter := range []string{"openai_api", "codex_cli"} {
		draft.Adapter = adapter
		if got := combined(); got.CostUSD != nil || got.CostEstimated {
			t.Fatalf("%s gained combined legacy pricing: %#v", adapter, got)
		}
		got := workstreamUsageFromTotalsForCatalog("reviewer", draftWorkstreamTotals(draft), catalog)
		if got.CostUSD != nil || got.CostEstimated {
			t.Fatalf("%s gained legacy pricing: %#v", adapter, got)
		}
	}
}

func TestRequestCostPrimaryRepairHistoriesStayDetachedAndUnpriced(t *testing.T) {
	known := 0.01
	one := &llm.RequestCostEvidence{Version: 1, Source: "openai_responses", Scope: "task_artifact_history", TaskID: "primary", AttemptsObserved: 1, Attempts: []llm.RequestCostAttempt{{GenerationID: "one", Ordinal: 1}}}
	two := llm.CloneRequestCostEvidence(one)
	two.TaskID = "repair"
	two.Gaps = []llm.CostEvidenceGap{llm.CostGapInterrupted}
	drafts := []sessionDraft{
		{Adapter: "openai_api", Model: "first-model", Response: llm.Response{Usage: llm.Usage{CostUSD: &known}, RequestCostEvidence: one}},
		{Adapter: "openai_api", Model: "second-model", Response: llm.Response{RequestCostEvidence: two}},
	}
	totals := combineReviewerWorkstreamTotals(drafts)
	if len(totals.requestHistories) != 2 || totals.requestHistories[0].TaskID != "primary" || totals.requestHistories[1].TaskID != "repair" {
		t.Fatal("task identities merged")
	}
	one.Attempts[0].GenerationID = "mutated"
	if totals.requestHistories[0].Attempts[0].GenerationID != "one" {
		t.Fatal("workstream history aliases source")
	}
	got := workstreamUsageFromTotalsForCatalog("reviewer", totals, nil)
	if got.CostUSD != nil || got.CostEstimated {
		t.Fatal("known subset masked unknown task")
	}
	// A duplicate reference is never sent through a price selector in this slice.
	duplicate := combineReviewerWorkstreamTotals([]sessionDraft{drafts[0], drafts[0]})
	if workstreamUsageFromTotalsForCatalog("reviewer", duplicate, nil).CostUSD != nil {
		t.Fatal("duplicate snapshot charged")
	}
}

func TestRequestCostMalformedCacheDoesNotOverrideReportedCost(t *testing.T) {
	paths := llmlifecycle.Paths{LLMTasksDir: t.TempDir()}
	path, err := paths.Metadata("task")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	data := []byte(`{"schema_version":4,"task_id":"task","adapter":"claude_cli","model":"claude-sonnet-5-6","cost_usd":0.25,"request_cost_evidence":"malformed"}`)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	meta, ok, err := llmlifecycle.ReadMetadata(paths, "task")
	if err != nil || !ok || meta.RequestCostEvidence == nil || len(meta.RequestCostEvidence.Gaps) == 0 {
		t.Fatalf("expected unknown cost envelope, err=%v", err)
	}
	draft := llmlifecycle.SessionDraftFromMetadata(meta)
	for _, totals := range []workstreamTotals{draftWorkstreamTotals(draft), combineReviewerWorkstreamTotals([]sessionDraft{draft})} {
		got := workstreamUsageFromTotalsForCatalog("reviewer", totals, nil)
		if got.CostUSD == nil || *got.CostUSD != 0.25 || got.CostEstimated {
			t.Fatalf("lost reported cost: %#v", got)
		}
	}
}

func TestTaskResumeSkipsReservedMetadata(t *testing.T) {
	dir := t.TempDir()
	root := ArtifactPathsFromDir(dir).LLMTasksDir
	for _, sub := range []string{".request-cost", ".task-locks", "ordinary"} {
		d := filepath.Join(root, sub)
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "metadata.json"), []byte("stat only"), 0o600); err != nil {
			t.Fatal(err)
		}
		found, err := HasLLMTaskMetadata(dir)
		if err != nil || found != (sub == "ordinary") {
			t.Fatalf("%s: found=%v err=%v", sub, found, err)
		}
	}
}
