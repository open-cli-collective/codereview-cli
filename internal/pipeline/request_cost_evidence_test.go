package pipeline

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/open-cli-collective/codereview-cli/internal/gitprovider"
	"github.com/open-cli-collective/codereview-cli/internal/ledger"
	"github.com/open-cli-collective/codereview-cli/internal/llm"
	"github.com/open-cli-collective/codereview-cli/internal/llmlifecycle"
	"github.com/open-cli-collective/codereview-cli/internal/reviewplan"
	"github.com/open-cli-collective/codereview-cli/internal/statepaths"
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
	draft.Adapter = "codex_cli"
	reported := 0.25
	draft.Response.Usage.CostUSD = &reported
	single := workstreamUsageFromTotalsForCatalog("reviewer", draftWorkstreamTotals(draft), catalog)
	if single.CostUSD == nil || *single.CostUSD != reported || single.CostEstimated {
		t.Fatal("reported single cost lost")
	}
	if both := combined(); both.CostUSD == nil || *both.CostUSD != 2*reported || both.CostEstimated {
		t.Fatal("reported combined cost lost")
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
	if drafts[0].Response.RequestCostEvidence.TaskID != "primary" || drafts[1].Response.RequestCostEvidence.TaskID != "repair" {
		t.Fatal("summary changed task histories")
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

type checkpointAdapter struct{ *llm.FakeAdapter }

func (*checkpointAdapter) RequestCostEvidenceSource() string { return "openai_responses" }

func TestRequestCostResumeAfterCheckpointFailure(t *testing.T) {
	for _, failure := range []string{"dossier", "rollup", "lock", "reset", "foreign"} {
		t.Run(failure, func(t *testing.T) {
			ctx := context.Background()
			store := openPipelineStore(t)
			defer closeStore(t, store)
			provider, req := dryRunHarness(t)
			provider.issueComments = []gitprovider.IssueComment{{ID: "issue-1", Body: "Top-level concern", Author: gitprovider.Identity{Login: "maintainer"}}}
			layout := statepaths.NewLayout(t.TempDir(), t.TempDir())
			run := allocateDryRunForProvider(t, store, layout, provider, req, "run-checkpoint", fixedNow().Add(-time.Minute))
			a := &checkpointAdapter{&llm.FakeAdapter{NameValue: "fake-llm"}}
			a.Queue(fakeLLMResult("summary", discussionSummaryJSON([]string{"Top-level concern"}, nil), 8, 2))
			a.Queue(fakeLLMResult("selection", selectionJSON("harness:reviewer", "main.go"), 10, 2))
			a.Queue(fakeLLMResult("reviewer", findingsJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 20, 4))
			a.Queue(fakeLLMResult("rollup", rollupJSON("comment", []string{"finding-1"}), 30, 6))
			opts := Options{Provider: provider, Adapter: a, Store: store, Layout: layout, Now: fixedNow, NewRunID: func() string { t.Fatal("new run"); return "" }, NewSessionRowID: sequence("session"), NewFindingID: findingSequence("finding"), NewActionID: actionSequence(), MaxConcurrency: 1}
			task := orchestratorRollupStage
			completed := 3
			if failure == "dossier" || failure == "reset" {
				task = dossierSummaryTaskID
				completed = 0
			}
			paths := lifecyclePaths(ArtifactPathsFromDir(run.ArtifactPath))
			path, err := paths.RequestCostCheckpoint(task)
			if err != nil {
				t.Fatal(err)
			}
			if failure == "lock" {
				if err := os.MkdirAll(paths.LLMTasksDir, 0o700); err != nil {
					t.Fatal(err)
				}
				root, err := filepath.EvalSymlinks(paths.LLMTasksDir)
				if err != nil {
					t.Fatal(err)
				}
				id := sha256.Sum256([]byte(root + "\x00" + task))
				path = filepath.Join(layout.RunTaskLocks(run.ArtifactPath), fmt.Sprintf("%x.lock", id))
			}
			var repair func()
			switch failure {
			case "foreign":
				seed := &checkpointAdapter{&llm.FakeAdapter{NameValue: "fake-llm"}}
				seed.Queue(fakeLLMResult("prior", `{"ok":true}`, 8, 2))
				_, err := llmlifecycle.RunStructured(ctx, llmlifecycle.Request{AllowNoRunCache: true, TaskID: task, Phase: "rollup", Paths: paths, Model: "sample", Prompt: "prior", Adapter: seed, Now: fixedNow, NewSessionRowID: sequence("prior")}, func([]byte) (bool, error) { return true, nil })
				if err != nil {
					t.Fatal(err)
				}
				dir, err := paths.TaskDir(task)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(dir, dir+".old"); err != nil {
					t.Fatal(err)
				}
				repair = func() {
					if err := os.Rename(path, path+".old"); err != nil {
						t.Fatal(err)
					}
				}
			case "reset":
				seed := &checkpointAdapter{&llm.FakeAdapter{NameValue: "fake-llm"}}
				seed.Queue(fakeLLMResult("old-summary", discussionSummaryJSON(nil, nil), 8, 2))
				_, err := llmlifecycle.RunStructured(ctx, llmlifecycle.Request{RunID: run.RunID, TaskID: task, Phase: "dossier", InputFingerprint: "prior-discussion", Paths: paths, Model: "sample", Prompt: "prior", Adapter: seed, Store: store, Now: fixedNow, NewSessionRowID: sequence("old")}, func([]byte) (bool, error) { return true, nil })
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				dir := filepath.Dir(path)
				if err := os.Chmod(dir, 0o500); err != nil { // #nosec G302 -- read-only fixture directory.
					t.Fatal(err)
				}
				repair = func() {
					if err := os.Chmod(dir, 0o700); err != nil { // #nosec G302 -- restore owner access.
						t.Error(err)
					}
				}
				t.Cleanup(func() {
					if repair != nil {
						repair()
					}
				})
				if probe, err := os.CreateTemp(dir, "probe-"); err == nil {
					_ = probe.Close()
					t.Skip("runner can write read-only directories")
				}
			default:
				if err := os.MkdirAll(path, 0o700); err != nil {
					t.Fatal(err)
				}
				repair = func() {
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
				}
			}
			_, firstErr := dryRunForTest(ctx, opts, req)
			if !errors.Is(firstErr, errLLMTaskFailedBlocking) || (failure == "reset" && !errors.Is(firstErr, os.ErrPermission)) {
				t.Fatalf("first failure: %v", firstErr)
			}
			stored, err := store.GetRun(ctx, run.RunID)
			if err != nil || stored.Outcome == nil || *stored.Outcome != ledger.OutcomeIncomplete || len(a.Requests()) != completed {
				t.Fatalf("incomplete run: %v calls=%d", err, len(a.Requests()))
			}
			repair()
			repair = nil
			opts.NewFindingID = findingSequence("finding")
			opts.NewActionID = actionSequence()
			result, err := dryRunForTest(ctx, opts, req)
			if err != nil || result.Run.RunID != run.RunID || len(a.Requests()) != 4 {
				t.Fatalf("resume: %v calls=%d", err, len(a.Requests()))
			}
		})
	}

}
