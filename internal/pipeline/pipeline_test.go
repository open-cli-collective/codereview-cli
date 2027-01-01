package pipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-cli-collective/cli-common/statedirtest"
	"github.com/open-cli-collective/codereview-cli/internal/agents"
	"github.com/open-cli-collective/codereview-cli/internal/config"
	"github.com/open-cli-collective/codereview-cli/internal/datalifecycle"
	"github.com/open-cli-collective/codereview-cli/internal/gitprovider"
	"github.com/open-cli-collective/codereview-cli/internal/gittest"
	"github.com/open-cli-collective/codereview-cli/internal/ledger"
	"github.com/open-cli-collective/codereview-cli/internal/llm"
	"github.com/open-cli-collective/codereview-cli/internal/llmadapters"
	"github.com/open-cli-collective/codereview-cli/internal/llmlifecycle"
	"github.com/open-cli-collective/codereview-cli/internal/marker"
	"github.com/open-cli-collective/codereview-cli/internal/modelcatalog"
	"github.com/open-cli-collective/codereview-cli/internal/plannedactions"
	"github.com/open-cli-collective/codereview-cli/internal/prref"
	"github.com/open-cli-collective/codereview-cli/internal/reporoot"
	"github.com/open-cli-collective/codereview-cli/internal/review"
	"github.com/open-cli-collective/codereview-cli/internal/reviewplan"
	"github.com/open-cli-collective/codereview-cli/internal/runartifact"
	"github.com/open-cli-collective/codereview-cli/internal/runlifecycle"
	"github.com/open-cli-collective/codereview-cli/internal/stagemodel"
	"github.com/open-cli-collective/codereview-cli/internal/statepaths"
	"github.com/open-cli-collective/codereview-cli/internal/symlinkmetadata"
	"github.com/open-cli-collective/codereview-cli/internal/threadcontext"
	"github.com/open-cli-collective/codereview-cli/internal/workbench"
)

func dryRunForTest(ctx context.Context, opts Options, req Request) (Result, error) {
	configureWorkbenchFixtureForTest(ctx, &opts, req.PRRef)
	return DryRun(ctx, opts, req)
}

func selectionOnlyForTest(ctx context.Context, opts Options, req SelectionRequest) (SelectionResult, error) {
	configureWorkbenchFixtureForTest(ctx, &opts, req.PRRef)
	return SelectionOnly(ctx, opts, req)
}

func liveForTest(ctx context.Context, opts Options, req Request, run ledger.Run) (Result, error) {
	configureWorkbenchFixtureForTest(ctx, &opts, req.PRRef)
	return Live(ctx, opts, req, run)
}

func TestWorkstreamUsageUsesInjectedCatalogPricingBasis(t *testing.T) {
	catalog := pipelineCatalogWithRevision(t, "pipeline-pricing-revision")
	in := 1_000_000
	out := 1_000_000
	workstream := workstreamUsageFromTotalsForCatalog("reviewer", workstreamTotals{
		model: "claude-sonnet-5-6",
		usage: llm.Usage{TokensIn: &in, TokensOut: &out, Speed: "standard"},
	}, catalog)
	if workstream.CostUSD == nil {
		t.Fatal("workstream cost is nil, want estimate from injected catalog")
	}
	if want := 12.0; *workstream.CostUSD != want {
		t.Fatalf("workstream cost = %v, want %v", *workstream.CostUSD, want)
	}
	if !workstream.CostEstimated {
		t.Fatal("workstream cost is not marked estimated")
	}
	if want := "pipeline-pricing-revision/pricing"; workstream.CostEstimateBasis != want {
		t.Fatalf("cost basis = %q, want %q", workstream.CostEstimateBasis, want)
	}
}

func pipelineCatalogWithRevision(t *testing.T, revision string) *modelcatalog.Catalog {
	t.Helper()
	_, testFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	source := t.TempDir()
	dataDir := filepath.Join(filepath.Dir(testFile), "..", "modelcatalog", "data")
	for _, name := range []string{"manifest.json", "runtimes.csv", "models.csv", "defaults.csv", "pricing.csv"} {
		body, err := os.ReadFile(filepath.Join(dataDir, name)) // #nosec G304 -- dataDir is the repository's bundled fixture.
		if err != nil {
			t.Fatalf("read catalog %s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(source, name), body, 0o600); err != nil { // #nosec G703 -- source is under t.TempDir.
			t.Fatalf("write catalog %s: %v", name, err)
		}
	}
	manifestPath := filepath.Join(source, "manifest.json")
	manifestBody, err := os.ReadFile(manifestPath) // #nosec G304 -- manifestPath is under t.TempDir.
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var manifest modelcatalog.Manifest
	if err := json.Unmarshal(manifestBody, &manifest); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	manifest.Revision = revision
	manifestBody, err = json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatalf("encode manifest: %v", err)
	}
	if err := os.WriteFile(manifestPath, append(manifestBody, '\n'), 0o600); err != nil { // #nosec G703 -- manifestPath is under t.TempDir.
		t.Fatalf("write manifest: %v", err)
	}
	catalog, err := modelcatalog.LoadPath(source)
	if err != nil {
		t.Fatalf("LoadPath: %v", err)
	}
	return catalog
}

func TestResolveInvocationRootForSafetyTreatsUnavailableAsUnknownAndOtherErrorsAsFatal(t *testing.T) {
	root, err := resolveInvocationRootForSafety(context.Background(), Options{
		ResolveRepoRoot: func(context.Context) (string, error) {
			return "", reporoot.ErrUnavailable
		},
	})
	if err != nil || root != "" {
		t.Fatalf("unavailable root = (%q, %v), want empty root and nil error", root, err)
	}

	wantErr := errors.New("resolver failed")
	root, err = resolveInvocationRootForSafety(context.Background(), Options{
		ResolveRepoRoot: func(context.Context) (string, error) {
			return "", wantErr
		},
	})
	if !errors.Is(err, wantErr) || root != "" {
		t.Fatalf("resolver error = (%q, %v), want empty root and %v", root, err, wantErr)
	}
}

func TestValidateRepositoryBinding(t *testing.T) {
	ref := gitprovider.PRRef{Host: "github.com", Owner: "acme", Repo: "widgets", Number: 42}
	valid := gitprovider.PR{
		Ref:  ref,
		Base: gitprovider.PRBranchRef{Host: ref.Host, Owner: ref.Owner, Repo: ref.Repo},
		Head: gitprovider.PRBranchRef{Host: ref.Host, Owner: "contributor", Repo: ref.Repo},
	}
	tests := []struct {
		name string
		host string
		pr   gitprovider.PR
	}{
		{name: "valid same-host fork", host: ref.Host, pr: valid},
		{name: "configured host mismatch", host: "git.example.com", pr: valid},
		{name: "fetched identity mismatch", host: ref.Host, pr: func() gitprovider.PR { pr := valid; pr.Ref.Number++; return pr }()},
		{name: "base identity mismatch", host: ref.Host, pr: func() gitprovider.PR { pr := valid; pr.Base.Repo = "other"; return pr }()},
		{name: "cross-host head", host: ref.Host, pr: func() gitprovider.PR { pr := valid; pr.Head.Host = "git.example.com"; return pr }()},
		{name: "mixed-case identity", host: "GitHub.com", pr: func() gitprovider.PR {
			pr := valid
			pr.Ref.Owner, pr.Ref.Repo = "ACME", "Widgets"
			pr.Base.Owner, pr.Base.Repo = "ACME", "Widgets"
			return pr
		}()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateRepositoryBinding(ref, tt.host, tt.pr)
			valid := tt.name == "valid same-host fork" || tt.name == "mixed-case identity"
			if valid && err != nil {
				t.Fatalf("validateRepositoryBinding: %v", err)
			}
			if !valid && err == nil {
				t.Fatal("validateRepositoryBinding succeeded, want rejection")
			}
		})
	}
}

func TestSelectionOnlyRejectsRepositoryMismatchBeforeGit(t *testing.T) {
	provider, req := dryRunHarness(t)
	req.Profile.Git.Host = "git.example.com"
	gitCalls := 0
	artifactDir := t.TempDir()
	_, err := selectionOnlyForTest(context.Background(), Options{
		Provider: provider,
		Adapter:  &llm.FakeAdapter{NameValue: "fake-llm"},
		GitCommand: func(context.Context, string, ...string) ([]byte, error) {
			gitCalls++
			return nil, errors.New("unexpected git call")
		},
	}, selectionRequestFromReview(req, artifactDir))
	if err == nil || !strings.Contains(err.Error(), "configured git host") {
		t.Fatalf("SelectionOnly error = %v, want configured host mismatch", err)
	}
	if gitCalls != 0 {
		t.Fatalf("Git calls = %d, want zero before trust binding", gitCalls)
	}
	entries, readErr := os.ReadDir(artifactDir)
	if readErr != nil {
		t.Fatalf("ReadDir artifacts: %v", readErr)
	}
	if len(entries) != 0 {
		t.Fatalf("artifacts = %#v, want no writes before trust binding", entries)
	}
}

func TestLiveClassifiesRepositoryBindingFailureAsTerminalBeforeGit(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	run := allocateLiveRun(t, store, provider, req, "terminal-binding")
	req.Profile.Git.Host = "git.example.com"
	gitCalls := 0
	_, err := Live(ctx, Options{
		Provider:        provider,
		Adapter:         &llm.FakeAdapter{NameValue: "fake-llm"},
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		ResolveRepoRoot: func(context.Context) (string, error) { return "", reporoot.ErrUnavailable },
		GitCommand: func(context.Context, string, ...string) ([]byte, error) {
			gitCalls++
			return nil, errors.New("unexpected git call")
		},
	}, req, run)
	if err == nil || ClassifyFailure(err) != FailureTerminal {
		t.Fatalf("Live error = %v kind %v, want terminal repository binding failure", err, ClassifyFailure(err))
	}
	if gitCalls != 0 {
		t.Fatalf("Git calls = %d, want zero before trust binding", gitCalls)
	}
}

func TestLiveClassifiesUnsafeFetchRefAsTerminal(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	provider.pr.Base.Ref = "main"
	run := allocateLiveRun(t, store, provider, req, "terminal-ref")
	_, err := liveForTest(ctx, Options{
		Provider: provider,
		Adapter:  &llm.FakeAdapter{NameValue: "fake-llm"},
		Store:    store,
		Layout:   statepaths.NewLayout(t.TempDir(), t.TempDir()),
	}, req, run)
	if err == nil || ClassifyFailure(err) != FailureTerminal {
		t.Fatalf("Live error = %v kind %v, want terminal unsafe-ref failure", err, ClassifyFailure(err))
	}
}

func TestBuildPlanClassifiesActionIDFailureTerminalAcrossPaths(t *testing.T) {
	wantErr := errors.New("action ID unavailable")
	opts := Options{
		Now: fixedNow,
		NewActionID: func(reviewplan.ActionKind) (string, error) {
			return "", wantErr
		},
	}
	req := Request{
		ProfileName:     "home",
		PostingIdentity: gitprovider.Identity{Login: "review-bot", ID: "bot-id"},
	}
	pr := gitprovider.PR{Head: gitprovider.PRBranchRef{SHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}
	tests := []struct {
		name    string
		noDiff  bool
		rollup  review.Rollup
		sources []agents.SourceInfo
	}{
		{name: "no diff", noDiff: true},
		{name: "repo guidance unavailable", sources: []agents.SourceInfo{{Kind: agents.SourceRepo, Status: agents.SourceStatusMissing}}},
		{name: "normal review", rollup: review.Rollup{ReviewEvent: review.ReviewEventComment}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := opts.buildPlan(req, pr, reviewplan.PostModeLive, reviewplan.ProviderCaps{}, reviewplan.Diff{}, nil, tt.rollup, nil, tt.noDiff, false, planRunInputs{repoSources: tt.sources})
			if !errors.Is(err, wantErr) || ClassifyFailure(err) != FailureTerminal {
				t.Fatalf("buildPlan error = %v kind %v, want terminal action-ID failure", err, ClassifyFailure(err))
			}
		})
	}
}

func TestReviewPipelineAcceptanceHarnessPiRPCPermissionBoundedDryRunAllowsDossierDomainVocabulary(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	provider.pr.Body = "Document the checkout-native review contract."
	dossierDomainVocabulary := "Existing matching approval records remain retrievable after a run reaches a terminal state."
	provider.threads = []gitprovider.InlineThread{{
		ID:          "thread-1",
		Resolved:    false,
		Path:        "main.go",
		Side:        review.DiffSideRight,
		Line:        2,
		SubjectType: review.AnchorKindLine,
		Comments: []gitprovider.ThreadComment{{
			ID:     "comment-1",
			Body:   "Inline concern",
			Author: gitprovider.Identity{Login: "reviewer"},
		}},
	}}
	provider.issueComments = []gitprovider.IssueComment{{
		ID:     "issue-1",
		Body:   "Top-level concern",
		Author: gitprovider.Identity{Login: "maintainer"},
	}, {
		ID:     "issue-2",
		Body:   dossierDomainVocabulary,
		Author: gitprovider.Identity{Login: "maintainer"},
	}}
	provider.reviews = []gitprovider.Review{{
		ID:     "review-1",
		Body:   "Review body",
		Author: gitprovider.Identity{Login: "architect"},
		Event:  review.ReviewEventComment,
	}, {
		ID:     "review-2",
		Body:   "Approved body should stay out of reviewer-facing discussion",
		Author: gitprovider.Identity{Login: "approver"},
		Event:  review.ReviewEventApprove,
	}}
	baseAdapter := &llm.FakeAdapter{
		NameValue:                  "pi_rpc",
		ReviewerWorkspaceModeSet:   true,
		ReviewerWorkspaceModeValue: llm.ReviewerWorkspacePermissionBounded,
		QuotaValue:                 llm.Quota{BlockRemainingPct: 87, WeeklyRemainingPct: 64},
		QuotaSupported:             true,
	}
	baseAdapter.Queue(fakeLLMResult("dossier-summary-session", discussionSummaryJSON([]string{"Top-level concern", "Review body", dossierDomainVocabulary}, []threadSummary{{path: "main.go", line: 2, status: "unresolved", summary: "Inline concern"}}), 8, 2))
	baseAdapter.Queue(fakeLLMResult("selection-session", selectionJSON("harness:reviewer", "main.go"), 10, 2))
	baseAdapter.Queue(fakeLLMResult("reviewer-session", findingsJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 20, 4))
	baseAdapter.Queue(fakeLLMResult("rollup-session", rollupJSON("comment", []string{"finding-1"}), 30, 6))
	adapter := newPromptValidatingAdapter(baseAdapter,
		promptValidation{
			stage: "dossier summary",
			wants: []string{
				"Top-level concern",
				"Inline concern",
				"Review body",
				dossierDomainVocabulary,
			},
		},
		promptValidation{
			stage: "selection",
			wants: []string{
				"Document the checkout-native review contract.",
				"Top-level concern",
				"Inline concern",
				"Review body",
				`"workbench"`,
				provider.pr.Head.SHA,
				`"id":"harness:reviewer"`,
			},
		},
		promptValidation{
			stage:            "reviewer",
			requireWorkspace: true,
			wants: []string{
				"Document the checkout-native review contract.",
				"Review carefully.",
				`"id":"harness:reviewer"`,
				"go file changed",
				"Guidance provenance: repo@refs/heads/main:",
				"main.go",
			},
		},
		promptValidation{
			stage: "rollup",
			wants: []string{
				"finding-1",
				"harness:reviewer",
				"main.go",
				"Fix this",
			},
		},
	)
	layout := statepaths.NewLayout(t.TempDir(), t.TempDir())
	oldDryRun := allocatePipelineRun(t, store, layout, "old-dry-run", ledger.PostModeDryRun, fixedNow().Add(-8*24*time.Hour))
	provider.onGetPR = func() {
		if _, err := store.GetRun(ctx, oldDryRun.RunID); !errors.Is(err, ledger.ErrNotFound) {
			t.Fatalf("expired dry-run before provider GetPR error = %v, want ErrNotFound", err)
		}
	}

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          layout,
		Now:             fixedNow,
		KeepWorkbench:   true,
		NewRunID:        func() string { return "run-1" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	adapter.AssertConsumed(t)
	dossierMeta, ok, err := llmlifecycle.ReadMetadata(lifecyclePaths(result.Artifacts), dossierSummaryTaskID)
	if err != nil || !ok || dossierMeta.Status != llmlifecycle.StatusSucceeded {
		t.Fatalf("dossier metadata = %#v ok=%t err=%v, want succeeded task before selection", dossierMeta, ok, err)
	}

	if result.Run.RunID != "run-1" || result.Run.PostMode != ledger.PostModeDryRun {
		t.Fatalf("run = %#v, want dry-run run-1", result.Run)
	}
	if !result.QuotaSupported || result.Quota.BlockRemainingPct != 87 || result.QuotaLow {
		t.Fatalf("quota result = supported %v quota %#v low %v", result.QuotaSupported, result.Quota, result.QuotaLow)
	}
	if len(result.Findings) != 1 || result.Findings[0].ID != "finding-1" {
		t.Fatalf("findings = %#v", result.Findings)
	}
	if len(result.Sessions) != 3 {
		t.Fatalf("sessions len = %d, want selection/reviewer/rollup", len(result.Sessions))
	}
	requests := adapter.Requests()
	if len(requests) != 4 {
		t.Fatalf("requests len = %d, want dossier-summary/selection/reviewer/rollup", len(requests))
	}
	assertPromptContains(t, requests[0].Prompt, "Top-level concern", "Inline concern", "Review body")
	assertPromptContains(t, requests[1].Prompt, "Document the checkout-native review contract.", `"workbench"`, provider.pr.Head.SHA)
	assertPromptContains(t, requests[2].Prompt, "Document the checkout-native review contract.", `"id":"harness:reviewer"`, "main.go")
	if requests[2].ReviewerWorkspace == nil {
		t.Fatalf("reviewer request = %#v, want prepared reviewer workspace", requests[2])
	}
	assertPromptContains(t, requests[3].Prompt, "finding-1", "harness:reviewer", "main.go")
	for _, request := range requests {
		if request.Model != "claude-sonnet-5-6" || request.Effort != "medium" {
			t.Fatalf("request = model:%q effort:%q, want claude-sonnet-5-6/medium from agent config", request.Model, request.Effort)
		}
		if request.Fast {
			t.Fatalf("request = %#v, want fast omitted by default", request)
		}
	}
	for _, session := range result.Sessions {
		if session.Model != "claude-sonnet-5-6" || session.Effort == nil || *session.Effort != "medium" {
			t.Fatalf("session = model:%q effort:%v, want claude-sonnet-5-6/medium from agent config", session.Model, session.Effort)
		}
	}
	reviewerSession, ok := sessionWithProviderID(result.Sessions, "reviewer-session")
	if !ok {
		t.Fatalf("sessions = %#v, want reviewer provider session", result.Sessions)
	}
	if len(result.PlannedActions) != 2 {
		t.Fatalf("planned actions len = %d, want inline/submit", len(result.PlannedActions))
	}
	for _, action := range result.PlannedActions {
		if action.Status != ledger.PlannedActionPlannedOnly {
			t.Fatalf("action status = %q, want planned_only for %#v", action.Status, action)
		}
		payload, err := action.Payload()
		if err != nil {
			t.Fatalf("dry-run payload: %v", err)
		}
		if strings.Contains(fmt.Sprint(payload), "<!-- codereview:") {
			t.Fatalf("dry-run payload contains real marker: %#v", payload)
		}
	}

	run, err := store.GetRun(ctx, "run-1")
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if run.Outcome == nil || *run.Outcome != ledger.OutcomeDryRun {
		t.Fatalf("stored outcome = %#v, want dry_run", run.Outcome)
	}
	if _, err := store.GetRun(ctx, oldDryRun.RunID); !errors.Is(err, ledger.ErrNotFound) {
		t.Fatalf("expired dry-run GetRun error = %v, want ErrNotFound", err)
	}
	storedFindings, err := store.ListFindings(ctx, "run-1")
	if err != nil {
		t.Fatalf("ListFindings: %v", err)
	}
	if len(storedFindings) != 1 || storedFindings[0].SessionRowID != reviewerSession.SessionRowID {
		t.Fatalf("stored findings = %#v, want reviewer session FK %q", storedFindings, reviewerSession.SessionRowID)
	}
	storedActions, err := store.ListPlannedActions(ctx, "run-1")
	if err != nil {
		t.Fatalf("ListPlannedActions: %v", err)
	}
	if len(storedActions) != len(result.PlannedActions) {
		t.Fatalf("stored actions len = %d, want %d", len(storedActions), len(result.PlannedActions))
	}

	assertFileContains(t, result.Artifacts.DiffPatch, "diff --git a/main.go b/main.go")
	assertFileContains(t, result.Artifacts.FindingsJSON, `"severity": "major"`)
	assertFileContains(t, result.Artifacts.RollupMarkdown, "Automated PR Review")
	assertFileContains(t, result.Artifacts.WorkbenchMetadataPath(), `"schema_version": 2`)
	assertFileContains(t, result.Artifacts.WorkbenchMetadataPath(), `"repo_path":`)
	assertAgentSourcesArtifact(t, result.Artifacts.AgentSourcesJSON, "harness:reviewer")
	assertFileContains(t, filepath.Join(result.Artifacts.DossierDir, "final", "pr-intent.md"), "Document the checkout-native review contract.")
	assertFileContains(t, filepath.Join(result.Artifacts.DossierDir, "final", "discussion.md"), "main.go:2")
	assertFileContains(t, filepath.Join(result.Artifacts.DossierDir, "final", "discussion.md"), "Top-level concern")
	assertFileContains(t, filepath.Join(result.Artifacts.DossierDir, "final", "discussion.md"), "Review body")
	assertFileContains(t, filepath.Join(result.Artifacts.DossierDir, "final", "discussion.md"), dossierDomainVocabulary)
	assertFileContains(t, filepath.Join(result.Artifacts.DossierDir, "final", "repo-guidance.md"), "Guidance provenance: repo@refs/heads/main:")
	assertFileContains(t, filepath.Join(result.Artifacts.DossierDir, "final", "repo-guidance.md"), "Guidance source status: available")
	assertFileContains(t, filepath.Join(result.Artifacts.DossierDir, "final", "repo-guidance.md"), "PR-head .codereview/agents changes do not affect this listing.")
	assertDossierIndexArtifact(t, result.Artifacts.DossierDir, "final/discussion.md")
	assertFileOmits(t, filepath.Join(result.Artifacts.DossierDir, "final", "discussion.md"), "provider_session_id", "session_row_id", "mergeability", "approval state", "CI status", "Approved body should stay out of reviewer-facing discussion")
	assertFileContains(t, filepath.Join(result.Artifacts.DossierDir, "raw", "top-level-comments.json"), "Approved body should stay out of reviewer-facing discussion")
	slicePath, err := result.Artifacts.SlicePatch("harness:reviewer", "main.go")
	if err != nil {
		t.Fatalf("SlicePatch: %v", err)
	}
	assertFileContains(t, slicePath, "+var changed = true")
	for _, path := range []string{result.Artifacts.FindingsJSON, result.Artifacts.RollupMarkdown} {
		data, err := os.ReadFile(path) // #nosec G304 -- test reads artifact paths returned by the pipeline under t.TempDir.
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", path, err)
		}
		if strings.Contains(string(data), "<!-- codereview:") {
			t.Fatalf("artifact %s contains real marker: %s", path, data)
		}
	}
}

func TestDryRunResumesIncompleteRunAttempt(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	provider.diff = gitprovider.UnifiedDiff{}
	layout := statepaths.NewLayout(t.TempDir(), t.TempDir())
	resume := allocateDryRunForProvider(t, store, layout, provider, req, "run-resume", fixedNow().Add(-time.Minute))

	result, err := dryRunForTest(ctx, Options{
		Provider: provider,
		Adapter:  &llm.FakeAdapter{NameValue: "fake-llm"},
		Store:    store,
		Layout:   layout,
		Now:      fixedNow,
		NewRunID: func() string {
			t.Fatal("NewRunID called despite resumable dry-run")
			return "unexpected"
		},
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if result.Run.Outcome == nil || *result.Run.Outcome != ledger.OutcomeDryRun {
		t.Fatalf("returned resumed outcome = %v, want dry_run", result.Run.Outcome)
	}
	if result.Run.RunID != resume.RunID || result.Artifacts.Dir != resume.ArtifactPath {
		t.Fatalf("result run = %q artifacts %q, want resumed %q artifacts %q", result.Run.RunID, result.Artifacts.Dir, resume.RunID, resume.ArtifactPath)
	}
	stored, err := store.GetRun(ctx, resume.RunID)
	if err != nil {
		t.Fatalf("GetRun resume: %v", err)
	}
	if stored.Outcome == nil || *stored.Outcome != ledger.OutcomeDryRun {
		t.Fatalf("resumed run outcome = %v, want dry_run", stored.Outcome)
	}
}

func TestFindIncompleteDryRunMatchesLegacyDisplayNameKey(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	req.PostingIdentity.DisplayName = "Legacy Reviewer"
	prKey, err := statepaths.PRKey(req.PRRef.Host, req.PRRef.Owner, req.PRRef.Repo, req.PRRef.Number)
	if err != nil {
		t.Fatalf("PRKey: %v", err)
	}
	run, err := store.AllocateRun(ctx, ledger.AllocateRunParams{
		PRKey:           prKey,
		PRURL:           req.PRURL,
		RunID:           "legacy-display-name",
		SHA:             provider.pr.Head.SHA,
		BaseSHA:         provider.pr.Base.SHA,
		Profile:         req.ProfileName,
		PostingIdentity: req.PostingIdentity.DisplayName,
		PostMode:        ledger.PostModeDryRun,
		StartedAt:       fixedNow(),
		ArtifactPath:    t.TempDir(),
	})
	if err != nil {
		t.Fatalf("AllocateRun: %v", err)
	}
	if err := runartifact.WriteMarker(run.ArtifactPath, runartifact.KindReview, run.RunID); err != nil {
		t.Fatalf("WriteMarker: %v", err)
	}

	got, ok, err := findIncompleteDryRun(ctx, store, req, provider.pr)
	if err != nil || !ok || got.RunID != run.RunID {
		t.Fatalf("findIncompleteDryRun = (%q, %v, %v), want legacy run", got.RunID, ok, err)
	}
}

func TestDryRunDoesNotResumeThreadResponseRun(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	provider.diff = gitprovider.UnifiedDiff{}
	layout := statepaths.NewLayout(t.TempDir(), t.TempDir())
	responseRun := allocateDryRunForProvider(t, store, layout, provider, req, "run-response", fixedNow().Add(-time.Minute))
	removeReviewRunMarkerForTest(t, responseRun.ArtifactPath)
	writeResponseRunMarkerForTest(t, responseRun.ArtifactPath, responseRun.RunID)

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         &llm.FakeAdapter{NameValue: "fake-llm"},
		Store:           store,
		Layout:          layout,
		Now:             fixedNow,
		NewRunID:        func() string { return "run-review" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if result.Run.RunID != "run-review" {
		t.Fatalf("result run = %q, want fresh review run", result.Run.RunID)
	}
	if result.Artifacts.Dir == responseRun.ArtifactPath {
		t.Fatalf("result artifacts dir = %q, want not response artifact root", result.Artifacts.Dir)
	}
	storedResponse, err := store.GetRun(ctx, responseRun.RunID)
	if err != nil {
		t.Fatalf("GetRun response: %v", err)
	}
	if storedResponse.Outcome != nil {
		t.Fatalf("response run outcome = %#v, want still incomplete", storedResponse.Outcome)
	}
}

func TestDryRunResumesPinnedReviewRunByPinnedSHAs(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	fixture, reviewBaseSHA, reviewHeadSHA := newPinnedReviewFixtureForRef(t, req.PRRef)
	provider.pr = fixture.pr
	addRepoAgentFixture(provider)
	provider.fixtureRepoDir = fixture.repoDir
	provider.diffBetween = gitprovider.UnifiedDiff{}
	req.ReviewBaseSHA = reviewBaseSHA
	req.ReviewHeadSHA = reviewHeadSHA
	layout := statepaths.NewLayout(t.TempDir(), t.TempDir())
	resume := allocateDryRunForSHAs(t, store, layout, req, "run-pinned-resume", reviewHeadSHA, reviewBaseSHA, fixedNow().Add(-time.Minute))

	result, err := dryRunForTest(ctx, Options{
		Provider: provider,
		Adapter:  &llm.FakeAdapter{NameValue: "fake-llm"},
		Store:    store,
		Layout:   layout,
		Now:      fixedNow,
		NewRunID: func() string {
			t.Fatal("NewRunID called despite resumable pinned dry-run")
			return "unexpected"
		},
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if result.Run.RunID != resume.RunID || result.Artifacts.Dir != resume.ArtifactPath {
		t.Fatalf("result run/artifacts = %q %q, want %q %q", result.Run.RunID, result.Artifacts.Dir, resume.RunID, resume.ArtifactPath)
	}
	if len(provider.diffBetweenCalls) != 1 || provider.diffBetweenCalls[0].baseSHA != reviewBaseSHA || provider.diffBetweenCalls[0].headSHA != reviewHeadSHA {
		t.Fatalf("diff between calls = %#v, want pinned base/head", provider.diffBetweenCalls)
	}
}

func TestReviewPipelineAcceptanceHarnessResumesFailedDurableTask(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	req.ReviewerFast = true
	layout := statepaths.NewLayout(t.TempDir(), t.TempDir())
	run := allocateDryRunForProvider(t, store, layout, provider, req, "run-task-resume", fixedNow().Add(-time.Minute))

	firstAdapter := &llm.FakeAdapter{NameValue: "fake-llm", SupportsResumeValue: true}
	firstAdapter.Queue(fakeLLMResult("dossier-summary-session", discussionSummaryJSON(nil, nil), 8, 2))
	firstAdapter.Queue(fakeLLMResult("selection-session", selectionJSON("harness:reviewer", "main.go"), 10, 2))
	reviewer := fakeLLMResult("reviewer-session", findingsJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 20, 4)
	reviewer.Response.ReviewerToolEvidence = &llm.ReviewerToolEvidence{DiffStatus: llm.DiffToolStatusIncomplete}
	firstAdapter.Queue(reviewer)
	firstAdapter.Queue(llm.FakeResult{SessionID: "rollup-retry-session", WaitErr: errors.New("rollup provider failed")})
	_, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         firstAdapter,
		Store:           store,
		Layout:          layout,
		Now:             fixedNow,
		NewRunID:        func() string { return "unexpected-fresh-run" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err == nil || !errors.Is(err, errLLMTaskFailedBlocking) {
		t.Fatalf("first DryRun error = %v, want blocking rollup failure", err)
	}
	stored, err := store.GetRun(ctx, run.RunID)
	if err != nil {
		t.Fatalf("GetRun first: %v", err)
	}
	if stored.Outcome == nil || *stored.Outcome != ledger.OutcomeIncomplete {
		t.Fatalf("first run outcome = %#v, want incomplete", stored.Outcome)
	}
	artifacts := ArtifactPathsFromDir(run.ArtifactPath)
	successMetadata := map[string]llmlifecycle.Metadata{}
	for _, taskID := range []string{orchestratorSelectionStage, reviewerTaskID("harness:reviewer")} {
		meta, ok, err := llmlifecycle.ReadMetadata(lifecyclePaths(artifacts), taskID)
		if err != nil || !ok || meta.Status != llmTaskStatusSucceeded {
			t.Fatalf("task %s metadata = %#v ok %v err %v, want succeeded", taskID, meta, ok, err)
		}
		successMetadata[taskID] = meta
	}
	rollupMeta, ok, err := llmlifecycle.ReadMetadata(lifecyclePaths(artifacts), orchestratorRollupStage)
	if err != nil || !ok || rollupMeta.Status != llmTaskStatusFailedBlocking {
		t.Fatalf("rollup metadata = %#v ok %v err %v, want failed_blocking", rollupMeta, ok, err)
	}

	secondAdapter := &llm.FakeAdapter{NameValue: "fake-llm", SupportsResumeValue: true}
	secondAdapter.Queue(fakeLLMResult("rollup-fixed-session", rollupJSON("comment", []string{"finding-1"}), 30, 6))
	result, err := dryRunForTest(ctx, Options{
		Provider: provider,
		Adapter:  secondAdapter,
		Store:    store,
		Layout:   layout,
		Now:      fixedNow,
		NewRunID: func() string {
			t.Fatal("NewRunID called despite resumable dry-run")
			return "unexpected"
		},
		NewSessionRowID: sequence("resume-session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("second DryRun: %v", err)
	}
	if result.Run.Outcome == nil || *result.Run.Outcome != ledger.OutcomeDryRun {
		t.Fatalf("completed non-empty retry returned stale outcome %v", result.Run.Outcome)
	}
	if result.Run.RunID != run.RunID || result.Artifacts.Dir != run.ArtifactPath {
		t.Fatalf("result run/artifacts = %q %q, want %q %q", result.Run.RunID, result.Artifacts.Dir, run.RunID, run.ArtifactPath)
	}
	if len(secondAdapter.Requests()) != 0 {
		t.Fatalf("second adapter starts = %#v, want cached completed tasks and resumed rollup only", secondAdapter.Requests())
	}
	resumes := secondAdapter.Resumes()
	if len(resumes) != 1 || resumes[0].SessionID != "rollup-retry-session" {
		t.Fatalf("second adapter resumes = %#v, want only failed rollup retry session", resumes)
	}
	resumeReq := resumes[0].Request
	if resumeReq.Model != "claude-sonnet-5-6" || resumeReq.Effort != "medium" {
		t.Fatalf("resume request = model:%q effort:%q, want claude-sonnet-5-6/medium", resumeReq.Model, resumeReq.Effort)
	}
	if resumeReq.Fast {
		t.Fatalf("resume request = %#v, want normal-speed fallback after saved unsupported fast mode", resumeReq)
	}
	cohort, err := store.GetReviewerCohort(ctx, ledger.ReviewerCohortScope{
		PRKey:           run.PRKey,
		Profile:         req.ProfileName,
		PostingIdentity: runlifecycle.PostingKey(req.PostingIdentity),
	})
	if err != nil {
		t.Fatalf("GetReviewerCohort after resume: %v", err)
	}
	if len(cohort.Members) != 1 || cohort.Members[0].Fast {
		t.Fatalf("resumed reviewer cohort = %#v, want saved effective normal-speed member", cohort)
	}
	assertPromptContains(t, resumeReq.Prompt, "finding-1", "harness:reviewer", "main.go")
	if len(result.Findings) != 1 || result.Findings[0].ID != "finding-1" {
		t.Fatalf("result findings = %#v, want cached reviewer finding", result.Findings)
	}
	if len(result.ReviewerCoverage) != 1 || result.ReviewerCoverage[0].Status != reviewerCoverageIncompleteTool || result.ReviewerCoverage[0].Diagnostic != "cr_diff: tool incomplete" {
		t.Fatalf("cached reviewer coverage = %#v, want incomplete typed tool evidence", result.ReviewerCoverage)
	}
	for taskID, want := range successMetadata {
		got, ok, err := llmlifecycle.ReadMetadata(lifecyclePaths(artifacts), taskID)
		if err != nil || !ok {
			t.Fatalf("task %s metadata after resume = %#v ok %v err %v, want reused metadata", taskID, got, ok, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("task %s metadata after resume = %#v, want unchanged %#v", taskID, got, want)
		}
	}
	stored, err = store.GetRun(ctx, run.RunID)
	if err != nil {
		t.Fatalf("GetRun second: %v", err)
	}
	if stored.Outcome == nil || *stored.Outcome != ledger.OutcomeDryRun {
		t.Fatalf("second run outcome = %#v, want dry_run", stored.Outcome)
	}
}

func TestLiveResumeRecoversPostedThreadSummaryForReviewerPrompt(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	human := gitprovider.Identity{Login: "human", ID: "human-id"}
	provider.threads = []gitprovider.InlineThread{markedReviewThread(t, "thread-1", "main.go", 2, req.PostingIdentity, human)}
	provider.caps.ThreadResolution = true
	run := allocateLiveRun(t, store, provider, req, "run-thread-checkpoint-resume")
	var checkpointCalls, posts, reconciles int
	threadCheckpoint := func(ctx context.Context, run ledger.Run, _ Request) error {
		checkpointCalls++
		actions, err := store.ListPlannedActions(ctx, run.RunID)
		if err != nil {
			return err
		}
		for _, action := range actions {
			if action.Kind != ledger.PlannedActionThreadReply || action.Status != ledger.PlannedActionPending {
				continue
			}
			if provider.threads[0].Comments[len(provider.threads[0].Comments)-1].ID == "thread-1-summary" {
				now := fixedNow()
				action.Status = ledger.PlannedActionPosted
				action.PostedAt = &now
				upstreamID := "thread-1-summary"
				action.UpstreamID = &upstreamID
				if err := store.UpdatePlannedAction(ctx, action); err != nil {
					return err
				}
				reconciles++
				continue
			}
			markerText, err := marker.RenderThreadSummary(marker.ThreadSummaryMarker{RunID: run.RunID, ActionID: action.ActionID})
			if err != nil {
				return err
			}
			postedAt := fixedNow().Add(2 * time.Minute)
			provider.threads[0].Comments = append(provider.threads[0].Comments, gitprovider.ThreadComment{
				ID: "thread-1-summary", ThreadID: "thread-1", Body: markerText + "\n\nHuman clarified null handling.",
				Author: req.PostingIdentity, CommitSHA: provider.pr.Head.SHA, Path: "main.go", Side: review.DiffSideRight,
				Line: 2, SubjectType: review.AnchorKindLine, CreatedAt: postedAt, UpdatedAt: postedAt,
			})
			posts++
			return context.Canceled
		}
		return nil
	}

	firstAdapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	firstAdapter.Queue(fakeLLMResult("dossier-summary-session", discussionSummaryJSON(nil, nil), 1, 1))
	firstAdapter.Queue(fakeLLMResult("selection-session", selectionJSON("harness:reviewer", "main.go"), 1, 1))
	firstAdapter.Queue(fakeLLMResult("thread-session", `{
		"schema_version": 1,
		"thread_id": "thread-1",
		"decision": "summarize",
		"summary": "Human clarified null handling.",
		"resolve": true,
		"rationale": "settled"
	}`, 1, 1))
	_, err := liveForTest(ctx, Options{
		Provider: provider, Adapter: firstAdapter, Store: store,
		Layout: statepaths.NewLayout(t.TempDir(), t.TempDir()), Now: fixedNow,
		NewSessionRowID: sequence("session"), NewFindingID: findingSequence("finding"), NewActionID: actionSequence(),
		MaxConcurrency: 1, ThreadCheckpoint: threadCheckpoint,
	}, req, run)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("first Live error = %v, want checkpoint interruption", err)
	}
	if posts != 1 || checkpointCalls != 1 {
		t.Fatalf("first checkpoint calls/posts = %d/%d, want 1/1", checkpointCalls, posts)
	}
	metadataPath, err := lifecyclePaths(ArtifactPathsFromDir(run.ArtifactPath)).Metadata("thread-analysis-thread-1")
	if err != nil {
		t.Fatalf("thread metadata path: %v", err)
	}
	if err := os.Remove(metadataPath); err != nil {
		t.Fatalf("remove thread metadata: %v", err)
	}

	secondAdapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	secondAdapter.Queue(fakeLLMResult("reviewer-session", findingsJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 1, 1))
	secondAdapter.Queue(fakeLLMResult("rollup-session", rollupJSON("comment", []string{"finding-1"}), 1, 1))
	_, err = liveForTest(ctx, Options{
		Provider: provider, Adapter: secondAdapter, Store: store,
		Layout: statepaths.NewLayout(t.TempDir(), t.TempDir()), Now: fixedNow,
		NewSessionRowID: sequence("resume-session"), NewFindingID: findingSequence("finding"), NewActionID: actionSequence(),
		MaxConcurrency: 1, ThreadCheckpoint: threadCheckpoint,
	}, req, run)
	if err != nil {
		t.Fatalf("second Live: %v", err)
	}
	if posts != 1 || reconciles != 1 || checkpointCalls != 2 {
		t.Fatalf("checkpoint calls/posts/reconciles = %d/%d/%d, want 2/1/1", checkpointCalls, posts, reconciles)
	}
	requests := secondAdapter.Requests()
	if len(requests) != 2 {
		t.Fatalf("second adapter requests = %d, want reviewer and rollup only", len(requests))
	}
	threadAnalysisLogsDir := ArtifactPathsFromDir(run.ArtifactPath).ThreadAnalysisLogsDir()
	agentLogsDir := ArtifactPathsFromDir(run.ArtifactPath).AgentLogsDir
	var reviewerPrompt string
	for _, request := range requests {
		if !strings.HasPrefix(request.LogPath, agentLogsDir+string(filepath.Separator)) {
			t.Fatalf("request log path %q outside agent log dir", request.LogPath)
		}
		if strings.HasPrefix(request.LogPath, threadAnalysisLogsDir+string(filepath.Separator)) {
			t.Fatalf("resumed pipeline repeated thread analysis:\n%s", request.LogPath)
		}
		if strings.Contains(request.Prompt, `"schema":"findings"`) {
			reviewerPrompt = request.Prompt
		}
	}
	if reviewerPrompt == "" {
		t.Fatal("resumed reviewer prompt not found")
	}
	for _, want := range []string{`"discussion_outcomes"`, `"thread_id":"thread-1"`, `"post_status":"posted"`, "Human clarified null handling."} {
		if !strings.Contains(reviewerPrompt, want) {
			t.Fatalf("resumed reviewer prompt missing %q:\n%s", want, reviewerPrompt)
		}
	}
}

func TestRecoverCheckpointThreadResponsesUsesAuthoritativeMarkerWithoutLocalState(t *testing.T) {
	bot := gitprovider.Identity{Login: "review-bot", ID: "review-bot-id"}
	human := gitprovider.Identity{Login: "human", ID: "human-id"}
	threads, err := threadcontext.Normalize([]gitprovider.InlineThread{
		crSettledReviewThread(t, "thread-1", "main.go", 2, bot, human, "Marker-only durable summary."),
	}, threadcontext.Options{PostingIdentity: bot})
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}

	responses, actions := recoverCheckpointThreadResponses(nil, threads, nil)
	if len(responses) != 1 || responses[0].Body != "Marker-only durable summary." || responses[0].Kind != review.ThreadResponseSummaryReply {
		t.Fatalf("recovered responses = %#v, want authoritative marker summary", responses)
	}
	outcomes := reviewerDiscussionOutcomes(reviewerDiscussionCheckpoint{responses: responses, actions: actions})
	if len(outcomes) != 1 || outcomes[0].Body != "Marker-only durable summary." || outcomes[0].PostStatus != ledger.PlannedActionPosted.String() {
		t.Fatalf("discussion outcomes = %#v, want marker summary with posted status", outcomes)
	}
}

func TestDryRunResumeReusesPersistedPlanningRows(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	layout := statepaths.NewLayout(t.TempDir(), t.TempDir())

	firstAdapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	firstAdapter.Queue(fakeLLMResult("dossier-summary-session", discussionSummaryJSON(nil, nil), 8, 2))
	firstAdapter.Queue(fakeLLMResult("selection-session", selectionJSON("harness:reviewer", "main.go"), 10, 2))
	firstAdapter.Queue(fakeLLMResult("reviewer-session", findingsJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 20, 4))
	firstAdapter.Queue(fakeLLMResult("rollup-session", rollupJSON("comment", []string{"finding-1"}), 30, 6))
	failingComplete := &completeFailingStore{Store: store, err: errors.New("complete failed after planning")}
	_, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         firstAdapter,
		Store:           failingComplete,
		Layout:          layout,
		Now:             fixedNow,
		NewRunID:        func() string { return "run-planning-resume" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err == nil || !strings.Contains(err.Error(), "complete failed after planning") {
		t.Fatalf("first DryRun error = %v, want complete failure", err)
	}
	actions, err := store.ListPlannedActions(ctx, "run-planning-resume")
	if err != nil {
		t.Fatalf("ListPlannedActions: %v", err)
	}
	if len(actions) == 0 {
		t.Fatal("planned actions len = 0, want persisted planning rows")
	}

	secondAdapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	result, err := dryRunForTest(ctx, Options{
		Provider: provider,
		Adapter:  secondAdapter,
		Store:    store,
		Layout:   layout,
		Now:      fixedNow,
		NewRunID: func() string {
			t.Fatal("NewRunID called despite resumable post-planning dry-run")
			return "unexpected"
		},
		NewSessionRowID: sequence("resume-session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("second DryRun: %v", err)
	}
	if result.Run.RunID != "run-planning-resume" {
		t.Fatalf("second result run = %#v, want resumed dry-run", result.Run)
	}
	stored, err := store.GetRun(ctx, "run-planning-resume")
	if err != nil {
		t.Fatalf("GetRun second: %v", err)
	}
	if stored.Outcome == nil || *stored.Outcome != ledger.OutcomeDryRun {
		t.Fatalf("stored second run outcome = %#v, want dry_run", stored.Outcome)
	}
	if len(secondAdapter.Requests()) != 0 {
		t.Fatalf("second adapter starts = %#v, want cached LLM tasks", secondAdapter.Requests())
	}
	if len(result.PlannedActions) != len(actions) {
		t.Fatalf("result planned actions len = %d, want persisted %d", len(result.PlannedActions), len(actions))
	}
}

func TestDryRunRerunBypassesIncompleteRunAttempt(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	provider.diff = gitprovider.UnifiedDiff{}
	req.Rerun = true
	layout := statepaths.NewLayout(t.TempDir(), t.TempDir())
	resume := allocateDryRunForProvider(t, store, layout, provider, req, "run-resume", fixedNow().Add(-time.Minute))

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         &llm.FakeAdapter{NameValue: "fake-llm"},
		Store:           store,
		Layout:          layout,
		Now:             fixedNow,
		NewRunID:        func() string { return "run-fresh" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if result.Run.RunID != "run-fresh" {
		t.Fatalf("result run = %q, want fresh run", result.Run.RunID)
	}
	if result.Artifacts.Dir == resume.ArtifactPath {
		t.Fatalf("result artifacts dir = %q, want fresh artifact root", result.Artifacts.Dir)
	}
	storedResume, err := store.GetRun(ctx, resume.RunID)
	if err != nil {
		t.Fatalf("GetRun resume: %v", err)
	}
	if storedResume.Outcome != nil {
		t.Fatalf("bypassed run outcome = %v, want still incomplete", storedResume.Outcome)
	}
}

func TestDryRunIncompleteReviewerCoverageForcesCommentOutcome(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSON("harness:reviewer", "main.go"), 1, 1))
	adapter.Queue(fakeLLMResult("reviewer-session", coverageOnlyJSON("harness:reviewer", nil, []string{"main.go"}, "could not inspect assigned file"), 1, 1))
	adapter.Queue(fakeLLMResult("coverage-repair-session", coverageOnlyJSON("harness:reviewer", nil, []string{"main.go"}, "still could not inspect assigned file"), 1, 1))
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("approve", nil), 1, 1))

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-incomplete-coverage" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if result.Plan.Outcome != reviewplan.OutcomeComment {
		t.Fatalf("outcome = %q, want comment despite approve rollup", result.Plan.Outcome)
	}
	coverage := result.Plan.Summary.Run.ReviewerCoverage
	if len(coverage) != 1 ||
		coverage[0].AgentID != "harness:reviewer" ||
		coverage[0].Status != reviewerCoverageIncompleteSkipped ||
		!reflect.DeepEqual(coverage[0].SkippedFiles, []string{"main.go"}) {
		t.Fatalf("coverage = %#v, want incomplete skipped reviewer coverage", coverage)
	}
	if !strings.Contains(result.Plan.RollupMarkdown, "### Reviewer Coverage") {
		t.Fatalf("rollup markdown missing reviewer coverage:\n%s", result.Plan.RollupMarkdown)
	}
	requests := adapter.Requests()
	if len(requests) != 4 || !strings.Contains(requests[2].Prompt, `"coverage_repair"`) {
		t.Fatalf("adapter requests = %#v, want one focused coverage repair before rollup", requests)
	}
}

func TestDryRunRepairsReadableSkippedFileAndPreservesPrimaryFinding(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	if err := os.WriteFile(filepath.Join(provider.fixtureRepoDir, "settings.toml"), []byte("lockfileVersion = 1\n"), 0o600); err != nil {
		t.Fatalf("write settings.toml: %v", err)
	}
	if err := os.WriteFile(filepath.Join(provider.fixtureRepoDir, "Cargo.lock"), []byte("version = 3\n"), 0o600); err != nil {
		t.Fatalf("write Cargo.lock: %v", err)
	}
	gitCommandMustSucceed(t, provider.fixtureRepoDir, "add", "settings.toml", "Cargo.lock")
	gitCommandMustSucceed(t, provider.fixtureRepoDir, "commit", "-m", "add settings")
	provider.pr.Head.SHA = gitCommandMustSucceed(t, provider.fixtureRepoDir, "rev-parse", "HEAD")
	provider.diff.Raw = smallDiff("main.go") + addedDiff("settings.toml", "lockfileVersion = 1") + addedDiff("Cargo.lock", "version = 3")

	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSONForFiles("harness:reviewer", "main.go", "settings.toml", "Cargo.lock"), 1, 1))
	primary := fakeLLMResult("reviewer-session", findingsWithCoverageJSON(
		"harness:reviewer",
		[]string{"main.go"},
		[]string{"settings.toml", "Cargo.lock"},
		[]string{"primary constraint"},
		[]findingJSONInput{{File: "main.go", Severity: "major", Line: 2, Body: "Keep this primary finding"}},
	), 2, 2)
	primary.Response.ReviewerToolEvidence = &llm.ReviewerToolEvidence{DiffStatus: llm.DiffToolStatusSucceeded}
	adapter.Queue(primary)
	repair := fakeLLMResult("coverage-repair-session", findingsWithCoverageJSON(
		"harness:reviewer",
		[]string{"settings.toml"},
		nil,
		[]string{"inspected relevant workspace declarations"},
		[]findingJSONInput{{File: "settings.toml", Severity: "minor", Line: 1, Body: "Keep this repair finding"}},
	), 3, 3)
	repair.Response.ReviewerToolEvidence = &llm.ReviewerToolEvidence{DiffStatus: llm.DiffToolStatusSucceeded}
	adapter.Queue(repair)
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("comment", []string{"finding-1", "finding-2"}), 4, 4))

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-readable-skip-repair" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if len(result.Findings) != 2 || result.Findings[0].Body != "Keep this primary finding" || result.Findings[1].Body != "Keep this repair finding" {
		t.Fatalf("findings = %#v, want preserved primary and repair findings", result.Findings)
	}
	if len(result.Sessions) != 4 {
		t.Fatalf("sessions = %#v, want selection/primary/repair/rollup provenance", result.Sessions)
	}
	coverage := result.Plan.Summary.Run.ReviewerCoverage
	if len(coverage) != 1 || coverage[0].Status != reviewerCoverageCompleteBroad ||
		!reflect.DeepEqual(coverage[0].InspectedFiles, []string{"main.go", "settings.toml"}) || len(coverage[0].SkippedFiles) != 0 {
		t.Fatalf("coverage = %#v, want complete explicit inspection of settings.toml and main.go", coverage)
	}
	requests := adapter.Requests()
	if len(requests) != 4 {
		t.Fatalf("adapter requests = %d, want selection/primary/repair/rollup", len(requests))
	}
	var repairPrompt struct {
		FileManifest   promptFileManifest       `json:"file_manifest"`
		Assignment     reviewerPromptAssignment `json:"assignment"`
		CoverageRepair struct {
			FileIndices []int `json:"file_indices"`
		} `json:"coverage_repair"`
	}
	if err := json.Unmarshal([]byte(requests[2].Prompt), &repairPrompt); err != nil {
		t.Fatalf("decode coverage repair prompt: %v", err)
	}
	if got := promptManifestPathsAtIndices(t, repairPrompt.FileManifest, repairPrompt.CoverageRepair.FileIndices); !reflect.DeepEqual(got, []string{"settings.toml"}) {
		t.Fatalf("coverage repair files = %#v, want settings.toml only", got)
	}
	if len(repairPrompt.Assignment.ExtraCitationRefs) != 0 {
		t.Fatalf("coverage repair citation refs = %#v, want no out-of-scope extras", repairPrompt.Assignment.ExtraCitationRefs)
	}
	repairTaskID := reviewerCoverageRepairTaskID("harness:reviewer")
	repairMeta, ok, err := llmlifecycle.ReadMetadata(lifecyclePaths(result.Artifacts), repairTaskID)
	if err != nil || !ok || repairMeta.Status != llmTaskStatusSucceeded ||
		!reflect.DeepEqual(repairMeta.DependencyTaskIDs, []string{reviewerTaskID("harness:reviewer")}) {
		t.Fatalf("coverage repair metadata = %#v ok=%t err=%v", repairMeta, ok, err)
	}
	storedFindings, err := store.ListFindings(ctx, result.Run.RunID)
	if err != nil {
		t.Fatalf("ListFindings: %v", err)
	}
	if len(storedFindings) != 2 {
		t.Fatalf("stored findings = %#v, want primary and repair findings", storedFindings)
	}
	sessions, err := store.ListSessionsForRun(ctx, result.Run.RunID)
	if err != nil {
		t.Fatalf("ListSessionsForRun: %v", err)
	}
	sessionByProviderID := map[string]ledger.Session{}
	for _, session := range sessions {
		sessionByProviderID[session.ProviderSessionID] = session
	}
	wantSessionByFile := map[string]string{
		"main.go":       sessionByProviderID["reviewer-session"].SessionRowID,
		"settings.toml": sessionByProviderID["coverage-repair-session"].SessionRowID,
	}
	for _, finding := range storedFindings {
		if got, want := finding.SessionRowID, wantSessionByFile[finding.FilePath]; got != want {
			t.Fatalf("finding %s session = %q, want %q", finding.FilePath, got, want)
		}
	}
	var reviewerUsage reviewplan.WorkstreamUsage
	for _, workstream := range result.Plan.Summary.Run.Workstreams {
		if workstream.Name == "harness:reviewer" {
			reviewerUsage = workstream
		}
	}
	if reviewerUsage.TokensIn == nil || *reviewerUsage.TokensIn != 5 || reviewerUsage.TokensOut == nil || *reviewerUsage.TokensOut != 5 ||
		reviewerUsage.DurationMS == nil || *reviewerUsage.DurationMS != 246 {
		t.Fatalf("reviewer workstream usage = %#v, want primary plus repair telemetry", reviewerUsage)
	}
}

func TestDryRunCoverageRepairResumesPrimaryReviewerSessionAndKeepsCohortSeed(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)

	adapter := &llm.FakeAdapter{NameValue: "fake-llm", SupportsResumeValue: true}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSON("harness:reviewer", "main.go"), 1, 1))
	adapter.Queue(fakeLLMResult("reviewer-session", coverageOnlyJSON("harness:reviewer", nil, []string{"main.go"}, "primary skipped file"), 2, 2))
	adapter.Queue(fakeLLMResult("coverage-repair-session", coverageOnlyJSON("harness:reviewer", []string{"main.go"}, nil), 3, 3))
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("approve", nil), 4, 4))

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-coverage-repair-resume" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	resumes := adapter.Resumes()
	var repairResume *llm.ResumeRequest
	for i := range resumes {
		resume := &resumes[i]
		if strings.Contains(resume.Request.Prompt, `"coverage_repair"`) {
			repairResume = resume
			break
		}
	}
	if repairResume == nil || repairResume.SessionID != "reviewer-session" {
		t.Fatalf("coverage repair resume = %#v, want primary reviewer session", repairResume)
	}
	cohort, err := store.GetReviewerCohort(ctx, ledger.ReviewerCohortScope{
		PRKey:           result.Run.PRKey,
		Profile:         req.ProfileName,
		PostingIdentity: runlifecycle.PostingKey(req.PostingIdentity),
	})
	if err != nil {
		t.Fatalf("GetReviewerCohort: %v", err)
	}
	if len(cohort.Members) != 1 || cohort.Members[0].ProviderSessionID != "reviewer-session" {
		t.Fatalf("cohort = %#v, want primary reviewer session as the next run's resume seed", cohort)
	}
}

func TestDryRunCoverageRepairFailurePreservesPrimaryFindingAndBlocksApproval(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	provider.diff.Raw = smallDiff("main.go") + smallDiff("other.go")

	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSONForFiles("harness:reviewer", "main.go", "other.go"), 1, 1))
	primary := fakeLLMResult("reviewer-session", findingsWithCoverageJSON(
		"harness:reviewer",
		[]string{"main.go"},
		[]string{"other.go"},
		nil,
		[]findingJSONInput{{File: "main.go", Severity: "major", Line: 2, Body: "Preserve this finding after repair failure"}},
	), 2, 2)
	primary.Response.ReviewerToolEvidence = &llm.ReviewerToolEvidence{DiffStatus: llm.DiffToolStatusSucceeded}
	adapter.Queue(primary)
	adapter.Queue(llm.FakeResult{
		SessionID: "coverage-repair-session",
		Response:  llm.Response{ReviewerToolEvidence: &llm.ReviewerToolEvidence{DiffStatus: llm.DiffToolStatusFailed, DiffDiagnostic: "repair diff failed"}},
		WaitErr:   errors.New("coverage repair provider failed"),
	})
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("comment", []string{"finding-1"}), 4, 4))

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-coverage-repair-failure" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if len(result.Findings) != 1 || result.Findings[0].Body != "Preserve this finding after repair failure" {
		t.Fatalf("findings = %#v, want primary finding retained", result.Findings)
	}
	if len(result.ReviewerFailures) != 1 || result.ReviewerFailures[0].TaskID != reviewerCoverageRepairTaskID("harness:reviewer") {
		t.Fatalf("reviewer failures = %#v, want isolated coverage repair failure", result.ReviewerFailures)
	}
	coverage := result.Plan.Summary.Run.ReviewerCoverage
	if len(coverage) != 1 || coverage[0].Status != reviewerCoverageIncompleteFailed ||
		!reflect.DeepEqual(coverage[0].InspectedFiles, []string{"main.go"}) ||
		!reflect.DeepEqual(coverage[0].SkippedFiles, []string{"other.go"}) ||
		coverage[0].Diagnostic == "" {
		t.Fatalf("coverage = %#v, want fail-closed reviewer keeping proven primary coverage", coverage)
	}
	if result.Plan.Outcome != reviewplan.OutcomeComment {
		t.Fatalf("outcome = %q, want comment after repair failure", result.Plan.Outcome)
	}
	storedFindings, err := store.ListFindings(ctx, result.Run.RunID)
	if err != nil {
		t.Fatalf("ListFindings: %v", err)
	}
	if len(storedFindings) != 1 {
		t.Fatalf("stored findings = %#v, want preserved primary finding", storedFindings)
	}
	sessions, err := store.ListSessionsForRun(ctx, result.Run.RunID)
	if err != nil {
		t.Fatalf("ListSessionsForRun: %v", err)
	}
	var primarySessionRow string
	for _, session := range sessions {
		if session.ProviderSessionID == "reviewer-session" {
			primarySessionRow = session.SessionRowID
		}
	}
	if storedFindings[0].SessionRowID != primarySessionRow || primarySessionRow == "" {
		t.Fatalf("primary finding session = %q, want primary reviewer session %q", storedFindings[0].SessionRowID, primarySessionRow)
	}
	var reviewerUsage reviewplan.WorkstreamUsage
	for _, workstream := range result.Plan.Summary.Run.Workstreams {
		if workstream.Name == "harness:reviewer" {
			reviewerUsage = workstream
		}
	}
	if reviewerUsage.TokensIn == nil || *reviewerUsage.TokensIn != 2 || reviewerUsage.TokensOut == nil || *reviewerUsage.TokensOut != 2 {
		t.Fatalf("reviewer workstream usage = %#v, want the primary pass telemetry the failed repair cannot report", reviewerUsage)
	}
}

func TestDryRunCoverageRepairFailureKeepsPrimaryFastDelivery(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	provider.diff.Raw = smallDiff("main.go") + smallDiff("other.go")
	req.ReviewerModelOverride = "claude-fable-5-2"
	req.ReviewerFast = true

	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSONForFiles("harness:reviewer", "main.go", "other.go"), 1, 1))
	primary := fakeLLMResult("reviewer-session", findingsWithCoverageJSON(
		"harness:reviewer",
		[]string{"main.go"},
		[]string{"other.go"},
		nil,
		[]findingJSONInput{{File: "main.go", Severity: "major", Line: 2, Body: "Keep the primary delivery mode"}},
	), 2, 2)
	primary.Response.Usage.Speed = "fast"
	primary.Response.ReviewerToolEvidence = &llm.ReviewerToolEvidence{DiffStatus: llm.DiffToolStatusSucceeded}
	adapter.Queue(primary)
	// The isolated repair failure leaves a draft with no usage, so it reports no speed.
	adapter.Queue(llm.FakeResult{SessionID: "coverage-repair-session", WaitErr: errors.New("coverage repair provider failed")})
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("comment", []string{"finding-1"}), 4, 4))

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-coverage-repair-fast" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if len(result.ReviewerFailures) != 1 || result.ReviewerFailures[0].TaskID != reviewerCoverageRepairTaskID("harness:reviewer") {
		t.Fatalf("reviewer failures = %#v, want isolated coverage repair failure", result.ReviewerFailures)
	}
	assertReviewerRuntimeArtifact(t, result.Artifacts.AgentSourcesJSON, "harness:reviewer", reviewerRuntimeResolution{
		Mode:           "override",
		ResolvedModel:  "claude-fable-5-2",
		ResolvedEffort: "medium",
		Fast:           true,
		FastIgnored:    false,
		FastDelivered:  "fast",
	})
}

func TestReviewerCoverageRepairBatchesSplitsIntoBoundedPasses(t *testing.T) {
	files := make([]string, 17)
	for i := range files {
		files[i] = fmt.Sprintf("f%02d.go", i+1)
	}
	batches := reviewerCoverageRepairBatches(files)
	if len(batches) != 3 || len(batches[0]) != 8 || len(batches[1]) != 8 || len(batches[2]) != 1 {
		t.Fatalf("batches = %#v, want 8, 8 and 1 files", batches)
	}
	if batches[2][0] != "f17.go" {
		t.Fatalf("last batch = %#v, want the remaining file in order", batches[2])
	}
	if got := reviewerCoverageRepairBatches(nil); len(got) != 0 {
		t.Fatalf("batches of no files = %#v, want none", got)
	}
}

func TestReviewerCoverageRepairBatchIdentityKeepsFirstPassIdentity(t *testing.T) {
	if got, want := reviewerCoverageRepairBatchIdentity("ns:agent", 0), reviewerCoverageRepairIdentity("ns:agent"); got != want {
		t.Fatalf("first batch identity = %q, want single-pass identity %q", got, want)
	}
	if got, want := reviewerCoverageRepairBatchIdentity("ns:agent", 1), "ns:agent-coverage-repair:2"; got != want {
		t.Fatalf("second batch identity = %q, want %q", got, want)
	}
}

func coverageRepairBatchHarness(t *testing.T, files []string) (*readOnlyProvider, Request) {
	t.Helper()
	provider, req := dryRunHarness(t)
	provider.diff.Raw = smallDiff("main.go")
	for _, file := range files {
		provider.diff.Raw += smallDiff(file)
	}
	return provider, req
}

func TestDryRunCoverageRepairRunsOnePassPerBatch(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	skipped := make([]string, 10)
	for i := range skipped {
		skipped[i] = fmt.Sprintf("f%02d.go", i+1)
	}
	provider, req := coverageRepairBatchHarness(t, skipped)

	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSONForFiles("harness:reviewer", append([]string{"main.go"}, skipped...)...), 1, 1))
	primary := fakeLLMResult("reviewer-session", findingsWithCoverageJSON("harness:reviewer", []string{"main.go"}, skipped, nil, nil), 2, 2)
	primary.Response.ReviewerToolEvidence = &llm.ReviewerToolEvidence{DiffStatus: llm.DiffToolStatusSucceeded}
	adapter.Queue(primary)
	for i, batch := range [][]string{skipped[:8], skipped[8:]} {
		repair := fakeLLMResult(fmt.Sprintf("coverage-repair-session-%d", i+1), findingsWithCoverageJSON("harness:reviewer", batch, nil, nil, nil), 3, 3)
		repair.Response.ReviewerToolEvidence = &llm.ReviewerToolEvidence{DiffStatus: llm.DiffToolStatusSucceeded}
		adapter.Queue(repair)
	}
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("approve", nil), 4, 4))

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-coverage-repair-batches" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	coverage := result.Plan.Summary.Run.ReviewerCoverage
	if len(coverage) != 1 || coverage[0].Status != reviewerCoverageCompleteBroad || len(coverage[0].SkippedFiles) != 0 {
		t.Fatalf("coverage = %#v, want complete coverage after two repair batches", coverage)
	}
	requests := adapter.Requests()
	if len(requests) != 5 {
		t.Fatalf("adapter requests = %d, want selection/primary/two repairs/rollup", len(requests))
	}
	for i, want := range [][]string{skipped[:8], skipped[8:]} {
		var repairPrompt struct {
			FileManifest   promptFileManifest `json:"file_manifest"`
			CoverageRepair struct {
				FileIndices []int `json:"file_indices"`
			} `json:"coverage_repair"`
		}
		if err := json.Unmarshal([]byte(requests[2+i].Prompt), &repairPrompt); err != nil {
			t.Fatalf("decode coverage repair prompt %d: %v", i+1, err)
		}
		if got := promptManifestPathsAtIndices(t, repairPrompt.FileManifest, repairPrompt.CoverageRepair.FileIndices); !reflect.DeepEqual(got, want) {
			t.Fatalf("coverage repair batch %d files = %#v, want %#v", i+1, got, want)
		}
	}
	for i := range 2 {
		taskID := reviewerTaskID(reviewerCoverageRepairBatchIdentity("harness:reviewer", i))
		meta, ok, err := llmlifecycle.ReadMetadata(lifecyclePaths(result.Artifacts), taskID)
		if err != nil || !ok || meta.Status != llmTaskStatusSucceeded {
			t.Fatalf("coverage repair batch %d metadata = %#v ok=%t err=%v", i+1, meta, ok, err)
		}
	}
}

func TestDryRunCoverageRepairBatchFailureStopsLaterBatches(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	skipped := make([]string, 10)
	for i := range skipped {
		skipped[i] = fmt.Sprintf("f%02d.go", i+1)
	}
	provider, req := coverageRepairBatchHarness(t, skipped)

	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSONForFiles("harness:reviewer", append([]string{"main.go"}, skipped...)...), 1, 1))
	primary := fakeLLMResult("reviewer-session", findingsWithCoverageJSON("harness:reviewer", []string{"main.go"}, skipped, nil, nil), 2, 2)
	primary.Response.ReviewerToolEvidence = &llm.ReviewerToolEvidence{DiffStatus: llm.DiffToolStatusSucceeded}
	adapter.Queue(primary)
	adapter.Queue(llm.FakeResult{SessionID: "coverage-repair-session-1", WaitErr: errors.New("coverage repair provider failed")})
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("comment", nil), 4, 4))

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-coverage-repair-batch-failure" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if len(result.ReviewerFailures) != 1 || result.ReviewerFailures[0].TaskID != reviewerCoverageRepairTaskID("harness:reviewer") {
		t.Fatalf("reviewer failures = %#v, want the first repair batch's isolated failure", result.ReviewerFailures)
	}
	coverage := result.Plan.Summary.Run.ReviewerCoverage
	if len(coverage) != 1 || coverage[0].Status != reviewerCoverageIncompleteFailed {
		t.Fatalf("coverage = %#v, want incomplete_failed", coverage)
	}
	if requests := adapter.Requests(); len(requests) != 4 {
		t.Fatalf("adapter requests = %d, want no second repair batch after the first failed", len(requests))
	}
}

func TestDryRunCoverageRepairLaterBatchFailureKeepsEarlierBatches(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	skipped := make([]string, 17)
	for i := range skipped {
		skipped[i] = fmt.Sprintf("f%02d.go", i+1)
	}
	provider, req := coverageRepairBatchHarness(t, skipped)

	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSONForFiles("harness:reviewer", append([]string{"main.go"}, skipped...)...), 1, 1))
	primary := fakeLLMResult("reviewer-session", findingsWithCoverageJSON("harness:reviewer", []string{"main.go"}, skipped, nil, nil), 2, 2)
	primary.Response.ReviewerToolEvidence = &llm.ReviewerToolEvidence{DiffStatus: llm.DiffToolStatusSucceeded}
	adapter.Queue(primary)
	firstBatch := fakeLLMResult("coverage-repair-session-1", findingsWithCoverageJSON("harness:reviewer", skipped[:8], nil, nil, nil), 3, 3)
	firstBatch.Response.ReviewerToolEvidence = &llm.ReviewerToolEvidence{DiffStatus: llm.DiffToolStatusSucceeded}
	adapter.Queue(firstBatch)
	adapter.Queue(llm.FakeResult{SessionID: "coverage-repair-session-2", WaitErr: errors.New("coverage repair provider failed")})
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("comment", nil), 4, 4))

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-coverage-repair-later-batch-failure" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	wantTaskID := reviewerTaskID(reviewerCoverageRepairBatchIdentity("harness:reviewer", 1))
	if len(result.ReviewerFailures) != 1 || result.ReviewerFailures[0].TaskID != wantTaskID {
		t.Fatalf("reviewer failures = %#v, want the second batch's isolated failure %q", result.ReviewerFailures, wantTaskID)
	}
	coverage := result.Plan.Summary.Run.ReviewerCoverage
	if len(coverage) != 1 || coverage[0].Status != reviewerCoverageIncompleteFailed {
		t.Fatalf("coverage = %#v, want incomplete_failed", coverage)
	}
	wantInspected := append([]string(nil), skipped[:8]...)
	wantInspected = append(wantInspected, "main.go")
	if !reflect.DeepEqual(coverage[0].InspectedFiles, wantInspected) {
		t.Fatalf("inspected = %#v, want main.go and the first batch kept after the second failed", coverage[0].InspectedFiles)
	}
	if requests := adapter.Requests(); len(requests) != 5 {
		t.Fatalf("adapter requests = %d, want no third batch after the second failed", len(requests))
	}
}

func TestDryRunCoverageRepairInspectsOneOfTwoReadableSkippedFiles(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	provider.diff.Raw = smallDiff("main.go") + smallDiff("other.go") + smallDiff("third.go")

	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSONForFiles("harness:reviewer", "main.go", "other.go", "third.go"), 1, 1))
	primary := fakeLLMResult("reviewer-session", findingsWithCoverageJSON(
		"harness:reviewer",
		[]string{"main.go"},
		[]string{"other.go", "third.go"},
		nil,
		[]findingJSONInput{{File: "main.go", Severity: "major", Line: 2, Body: "Keep this primary finding"}},
	), 2, 2)
	primary.Response.ReviewerToolEvidence = &llm.ReviewerToolEvidence{DiffStatus: llm.DiffToolStatusSucceeded}
	adapter.Queue(primary)
	repair := fakeLLMResult("coverage-repair-session", coverageOnlyJSON(
		"harness:reviewer",
		[]string{"other.go"},
		[]string{"third.go"},
	), 3, 3)
	repair.Response.ReviewerToolEvidence = &llm.ReviewerToolEvidence{DiffStatus: llm.DiffToolStatusSucceeded}
	adapter.Queue(repair)
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("comment", []string{"finding-1"}), 4, 4))

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-partial-coverage-repair" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	requests := adapter.Requests()
	if len(requests) != 4 {
		t.Fatalf("adapter requests = %d, want selection/primary/repair/rollup", len(requests))
	}
	var repairPrompt struct {
		FileManifest   promptFileManifest `json:"file_manifest"`
		CoverageRepair struct {
			FileIndices []int `json:"file_indices"`
		} `json:"coverage_repair"`
	}
	if err := json.Unmarshal([]byte(requests[2].Prompt), &repairPrompt); err != nil {
		t.Fatalf("decode coverage repair prompt: %v", err)
	}
	if got := promptManifestPathsAtIndices(t, repairPrompt.FileManifest, repairPrompt.CoverageRepair.FileIndices); !reflect.DeepEqual(got, []string{"other.go", "third.go"}) {
		t.Fatalf("coverage repair files = %#v, want both readable skipped files", got)
	}
	primaryWorkspace, repairWorkspace := requests[1].ReviewerWorkspace, requests[2].ReviewerWorkspace
	if primaryWorkspace == nil || repairWorkspace == nil ||
		primaryWorkspace.RepoDir == repairWorkspace.RepoDir || primaryWorkspace.ScratchDir == repairWorkspace.ScratchDir {
		t.Fatalf("repair workspace = %#v, want its own directories separate from the primary pass %#v", repairWorkspace, primaryWorkspace)
	}
	coverage := result.Plan.Summary.Run.ReviewerCoverage
	if len(coverage) != 1 || coverage[0].Status != reviewerCoverageIncompleteSkipped ||
		!reflect.DeepEqual(coverage[0].InspectedFiles, []string{"main.go", "other.go"}) ||
		!reflect.DeepEqual(coverage[0].SkippedFiles, []string{"third.go"}) {
		t.Fatalf("coverage = %#v, want the repaired file cleared and the still-skipped file retained once", coverage)
	}
	if result.Plan.Outcome != reviewplan.OutcomeComment {
		t.Fatalf("outcome = %q, want comment while a skipped file remains", result.Plan.Outcome)
	}
}

func TestDryRunCoverageRepairWorkspaceFailurePreservesPrimaryReview(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	provider.diff.Raw = smallDiff("main.go") + smallDiff("other.go")

	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSONForFiles("harness:reviewer", "main.go", "other.go"), 1, 1))
	primary := fakeLLMResult("reviewer-session", findingsWithCoverageJSON(
		"harness:reviewer",
		[]string{"main.go"},
		[]string{"other.go"},
		nil,
		[]findingJSONInput{{File: "main.go", Severity: "major", Line: 2, Body: "Preserve this finding after repair setup fails"}},
	), 2, 2)
	primary.Response.ReviewerToolEvidence = &llm.ReviewerToolEvidence{DiffStatus: llm.DiffToolStatusSucceeded}
	adapter.Queue(primary)
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("comment", []string{"finding-1"}), 3, 3))

	repoDir := provider.fixtureRepoDir
	gitCommand := workbenchGitCommandForTest(req.PRRef, repoDir)
	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-repair-setup-failure" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
		ResolveRepoRoot: func(context.Context) (string, error) { return repoDir, nil },
		GitCommand: func(gitCtx context.Context, dir string, args ...string) ([]byte, error) {
			// Fail only the repair pass's clone, as a transient git or disk error would.
			if isReviewerCloneForTest(args, reviewerCoverageRepairIdentity("harness:reviewer")) {
				return nil, errors.New("disk full")
			}
			return gitCommand(gitCtx, dir, args...)
		},
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if len(result.Findings) != 1 || result.Findings[0].Body != "Preserve this finding after repair setup fails" {
		t.Fatalf("findings = %#v, want primary finding retained", result.Findings)
	}
	if len(result.ReviewerFailures) != 1 || result.ReviewerFailures[0].TaskID != reviewerCoverageRepairTaskID("harness:reviewer") ||
		result.ReviewerFailures[0].Error == "" {
		t.Fatalf("reviewer failures = %#v, want isolated coverage repair setup failure", result.ReviewerFailures)
	}
	coverage := result.Plan.Summary.Run.ReviewerCoverage
	if len(coverage) != 1 || coverage[0].Status != reviewerCoverageIncompleteFailed ||
		!reflect.DeepEqual(coverage[0].InspectedFiles, []string{"main.go"}) ||
		!reflect.DeepEqual(coverage[0].SkippedFiles, []string{"other.go"}) {
		t.Fatalf("coverage = %#v, want fail-closed reviewer keeping proven primary coverage", coverage)
	}
	if requests := adapter.Requests(); len(requests) != 3 {
		t.Fatalf("adapter requests = %d, want selection/primary/rollup without a repair call", len(requests))
	}
}

func TestDryRunSkipsCoverageRepairWhenPrimaryToolEvidenceFailed(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	provider.diff.Raw = smallDiff("main.go") + smallDiff("other.go")

	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSONForFiles("harness:reviewer", "main.go", "other.go"), 1, 1))
	primary := fakeLLMResult("reviewer-session", coverageOnlyJSON("harness:reviewer", []string{"main.go"}, []string{"other.go"}, "primary skipped file"), 2, 2)
	primary.Response.ReviewerToolEvidence = &llm.ReviewerToolEvidence{DiffStatus: llm.DiffToolStatusFailed, DiffDiagnostic: "primary diff failed"}
	adapter.Queue(primary)
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("approve", nil), 3, 3))

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-repair-tool-skip" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if requests := adapter.Requests(); len(requests) != 3 {
		t.Fatalf("adapter requests = %d, want selection/primary/rollup without a repair the tool status already decided", len(requests))
	}
	coverage := result.Plan.Summary.Run.ReviewerCoverage
	if len(coverage) != 1 || coverage[0].Status != reviewerCoverageIncompleteTool {
		t.Fatalf("coverage = %#v, want incomplete tool coverage", coverage)
	}
}

func TestDryRunCoverageRepairToolEvidenceDoesNotDowngradePrimary(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	provider.diff.Raw = smallDiff("main.go") + smallDiff("other.go")

	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSONForFiles("harness:reviewer", "main.go", "other.go"), 1, 1))
	primary := fakeLLMResult("reviewer-session", coverageOnlyJSON("harness:reviewer", []string{"main.go"}, []string{"other.go"}, "primary skipped file"), 2, 2)
	primary.Response.ReviewerToolEvidence = &llm.ReviewerToolEvidence{DiffStatus: llm.DiffToolStatusSucceeded}
	adapter.Queue(primary)
	repair := fakeLLMResult("coverage-repair-session", coverageOnlyJSON("harness:reviewer", []string{"other.go"}, nil), 3, 3)
	repair.Response.ReviewerToolEvidence = &llm.ReviewerToolEvidence{DiffStatus: llm.DiffToolStatusNotInvoked}
	adapter.Queue(repair)
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("approve", nil), 4, 4))

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-repair-tool-downgrade" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if requests := adapter.Requests(); len(requests) != 4 {
		t.Fatalf("adapter requests = %d, want selection/primary/repair/rollup", len(requests))
	}
	coverage := result.Plan.Summary.Run.ReviewerCoverage
	if len(coverage) != 1 || coverage[0].Status != reviewerCoverageIncompleteSkipped ||
		!reflect.DeepEqual(coverage[0].InspectedFiles, []string{"main.go"}) ||
		!reflect.DeepEqual(coverage[0].SkippedFiles, []string{"other.go"}) {
		t.Fatalf("coverage = %#v, want the unverified repair inspection rejected and the skip retained", coverage)
	}
	if coverage[0].Status == reviewerCoverageIncompleteTool || coverage[0].Diagnostic != "assigned review coverage remains unresolved" ||
		!slices.Contains(coverage[0].Constraints, "coverage repair tool evidence was incomplete") {
		t.Fatalf("coverage = %#v, want the primary status preserved and the unverified repair explained", coverage)
	}
	if result.Plan.Outcome != reviewplan.OutcomeComment {
		t.Fatalf("outcome = %q, want approval withheld for coverage the repair never verified", result.Plan.Outcome)
	}
}

func TestDryRunCoverageRepairClearsSkipWhenItsToolEvidenceSucceeded(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	provider.diff.Raw = smallDiff("main.go") + smallDiff("other.go")

	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSONForFiles("harness:reviewer", "main.go", "other.go"), 1, 1))
	primary := fakeLLMResult("reviewer-session", coverageOnlyJSON("harness:reviewer", []string{"main.go"}, []string{"other.go"}, "primary skipped file"), 2, 2)
	primary.Response.ReviewerToolEvidence = &llm.ReviewerToolEvidence{DiffStatus: llm.DiffToolStatusSucceeded}
	adapter.Queue(primary)
	repair := fakeLLMResult("coverage-repair-session", coverageOnlyJSON("harness:reviewer", []string{"other.go"}, nil), 3, 3)
	repair.Response.ReviewerToolEvidence = &llm.ReviewerToolEvidence{DiffStatus: llm.DiffToolStatusSucceeded}
	adapter.Queue(repair)
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("approve", nil), 4, 4))

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-repair-tool-verified" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if requests := adapter.Requests(); len(requests) != 4 {
		t.Fatalf("adapter requests = %d, want selection/primary/repair/rollup", len(requests))
	}
	coverage := result.Plan.Summary.Run.ReviewerCoverage
	if len(coverage) != 1 || coverage[0].Status != reviewerCoverageCompleteBroad ||
		!reflect.DeepEqual(coverage[0].InspectedFiles, []string{"main.go", "other.go"}) ||
		len(coverage[0].SkippedFiles) != 0 || coverage[0].Diagnostic != "" {
		t.Fatalf("coverage = %#v, want the verified repair clearing the primary skip", coverage)
	}
	if result.Plan.Outcome != reviewplan.OutcomeApproved {
		t.Fatalf("outcome = %q, want approval once the repair proved the remaining coverage", result.Plan.Outcome)
	}
}

func TestRunReviewerRecordsPrimarySessionOnEveryCoverageRepairPath(t *testing.T) {
	tests := []struct {
		name            string
		runID           string
		queueRepair     func(*llm.FakeAdapter)
		failRepairClone bool
		wantSessions    int
		wantFailure     bool
	}{
		{
			name:  "repair succeeds",
			runID: "run-primary-session-repair-ok",
			queueRepair: func(adapter *llm.FakeAdapter) {
				repair := fakeLLMResult("coverage-repair-session", coverageOnlyJSON("harness:reviewer", []string{"other.go"}, nil), 30, 6)
				repair.Response.ReviewerToolEvidence = &llm.ReviewerToolEvidence{DiffStatus: llm.DiffToolStatusSucceeded}
				adapter.Queue(repair)
			},
			wantSessions: 2,
		},
		{
			name:  "repair fails in isolation",
			runID: "run-primary-session-repair-failed",
			queueRepair: func(adapter *llm.FakeAdapter) {
				adapter.Queue(llm.FakeResult{SessionID: "coverage-repair-session", WaitErr: errors.New("coverage repair provider failed")})
			},
			wantSessions: 2,
			wantFailure:  true,
		},
		{
			name:            "repair setup fails",
			runID:           "run-primary-session-repair-setup-failed",
			queueRepair:     func(*llm.FakeAdapter) {},
			failRepairClone: true,
			wantSessions:    1,
			wantFailure:     true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := openPipelineStore(t)
			defer closeStore(t, store)
			layout := statepaths.NewLayout(t.TempDir(), t.TempDir())
			run := allocatePipelineRun(t, store, layout, tc.runID, ledger.PostModeDryRun, fixedNow())
			provider, req := dryRunHarness(t)
			provider.diff.Raw = smallDiff("main.go") + smallDiff("other.go")

			adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
			adapter.Queue(fakeLLMResult("dossier-summary-session", discussionSummaryJSON(nil, nil), 8, 2))
			adapter.Queue(fakeLLMResult("selection-session", selectionJSONForFiles("harness:reviewer", "main.go", "other.go"), 10, 2))
			primary := fakeLLMResult("reviewer-session", coverageOnlyJSON("harness:reviewer", []string{"main.go"}, []string{"other.go"}, "primary skipped file"), 20, 4)
			primary.Response.ReviewerToolEvidence = &llm.ReviewerToolEvidence{DiffStatus: llm.DiffToolStatusSucceeded}
			adapter.Queue(primary)
			tc.queueRepair(adapter)

			opts := Options{
				Provider:        provider,
				Adapter:         adapter,
				Store:           store,
				Layout:          layout,
				Now:             fixedNow,
				NewSessionRowID: sequence("session"),
				NewFindingID:    findingSequence("finding"),
			}
			configureWorkbenchFixtureForTest(ctx, &opts, req.PRRef)
			if tc.failRepairClone {
				gitCommand := opts.GitCommand
				opts.GitCommand = func(gitCtx context.Context, dir string, args ...string) ([]byte, error) {
					if isReviewerCloneForTest(args, reviewerCoverageRepairIdentity("harness:reviewer")) {
						return nil, errors.New("disk full")
					}
					return gitCommand(gitCtx, dir, args...)
				}
			}
			prepared, err := prepareSelectionContext(ctx, opts, selectionSetupRequest{
				PRRef:         req.PRRef,
				Profile:       req.Profile,
				AgentDirs:     req.AgentDirs,
				ReviewBaseSHA: req.ReviewBaseSHA,
				ReviewHeadSHA: req.ReviewHeadSHA,
				ResolveArtifacts: func(gitprovider.PR) (ArtifactPaths, error) {
					return ArtifactPathsFromDir(run.ArtifactPath), nil
				},
			})
			if err != nil {
				t.Fatalf("prepareSelectionContext: %v", err)
			}
			if err := workbench.Prepare(ctx, workbenchDeps(opts), workbench.Request{
				PRRef:        req.PRRef,
				ReviewPR:     prepared.reviewPR,
				ChangedFiles: prepared.changedFiles,
				Artifacts:    prepared.artifacts,
			}); err != nil {
				t.Fatalf("workbench.Prepare: %v", err)
			}
			if err := prepareDossierArtifacts(ctx, opts, dossierPreparationRequest{
				RunID:     run.RunID,
				Profile:   req.Profile,
				Artifacts: prepared.artifacts,
			}); err != nil {
				t.Fatalf("prepareDossierArtifacts: %v", err)
			}
			selection, _, _, err := runSelectionPhase(ctx, opts, selectionPhaseRequest{
				RunID:      run.RunID,
				Profile:    req.Profile,
				ReviewPR:   prepared.reviewPR,
				Catalog:    prepared.catalog,
				ParsedDiff: prepared.parsed,
				Threads:    prepared.threads,
				Artifacts:  prepared.artifacts,
				MaxAgents:  1,
			})
			if err != nil {
				t.Fatalf("runSelectionPhase: %v", err)
			}
			agent, ok := prepared.catalog.Find(selection.SelectedAgents[0].AgentID)
			if !ok {
				t.Fatalf("selected agent %q missing from catalog", selection.SelectedAgents[0].AgentID)
			}
			execution, err := runReviewer(ctx, opts, req, run.RunID, prepared.reviewPR, prepared.parsed, prepared.artifacts, selection.SelectedAgents[0], agent, []string{orchestratorSelectionStage})
			if err != nil {
				t.Fatalf("runReviewer: %v", err)
			}
			if len(execution.sessions) != tc.wantSessions {
				t.Fatalf("sessions = %d, want %d", len(execution.sessions), tc.wantSessions)
			}
			if (execution.failure != nil) != tc.wantFailure {
				t.Fatalf("failure = %#v, want failure %t", execution.failure, tc.wantFailure)
			}
			if len(execution.primarySessions) != 1 ||
				execution.primarySessions[0].RowID != execution.sessions[0].RowID ||
				execution.primarySessions[0].ProviderReportedSessionID != "reviewer-session" {
				t.Fatalf("primary sessions = %#v, want exactly the primary pass session %q", execution.primarySessions, execution.sessions[0].RowID)
			}
		})
	}
}

func TestCombineReviewerWorkstreamTotalsKeepsMetricsAbsentFromOneDraft(t *testing.T) {
	got := combineReviewerWorkstreamTotals([]sessionDraft{
		{Model: "model", Response: llm.Response{Usage: llm.Usage{TokensIn: intPtr(7), TokensOut: intPtr(3), Speed: "standard"}, DurationMS: 100}},
		{Model: "model"},
	})
	if got.usage.TokensIn == nil || *got.usage.TokensIn != 7 || got.usage.TokensOut == nil || *got.usage.TokensOut != 3 {
		t.Fatalf("usage = %#v, want the reported primary tokens preserved", got.usage)
	}
	if got.usage.Speed != "standard" {
		t.Fatalf("speed = %q, want the only reported speed", got.usage.Speed)
	}
	if absent := combineReviewerWorkstreamTotals([]sessionDraft{{Model: "model"}, {Model: "model"}}); absent.usage.TokensIn != nil || absent.usage.Speed != "unknown" {
		t.Fatalf("usage = %#v, want absent tokens and unknown speed when no draft reports either", absent.usage)
	}
}

func TestReviewerToolEvidenceByAgentKeepsWorstStatusPerAgent(t *testing.T) {
	agentID := "harness:reviewer"
	got := reviewerToolEvidenceByAgent([]sessionDraft{
		{AgentID: &agentID, Response: llm.Response{ReviewerToolEvidence: &llm.ReviewerToolEvidence{
			DiffStatus: llm.DiffToolStatusFailed, DiffDiagnostic: "primary diff failed",
		}}},
		{AgentID: &agentID, Response: llm.Response{ReviewerToolEvidence: &llm.ReviewerToolEvidence{
			DiffStatus: llm.DiffToolStatusSucceeded,
		}}},
	})
	if evidence := got[agentID]; evidence == nil || evidence.DiffStatus != llm.DiffToolStatusFailed || evidence.DiffDiagnostic != "primary diff failed" {
		t.Fatalf("tool evidence = %#v, want primary failure preserved", evidence)
	}
}

func TestReviewerCoverageRepairFilesPreservesGeneratedLockfileExemptions(t *testing.T) {
	got := reviewerCoverageRepairFiles(
		[]string{"removed.go", "image.png", "Cargo.lock", "settings.toml", "main.go"},
		[]FilePatch{
			{Path: "removed.go", Deleted: true},
			{Path: "image.png", Binary: true},
			{Path: "Cargo.lock"},
			{Path: "settings.toml"},
			{Path: "main.go"},
		},
	)
	want := []string{"main.go", "settings.toml"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("repair files = %#v, want non-exempt readable assigned files %#v", got, want)
	}
}

func TestDryRunTypedReviewerToolEvidenceForcesIncompleteCoverage(t *testing.T) {
	tests := []struct {
		name       string
		status     llm.DiffToolStatus
		diagnostic string
		want       string
	}{
		{name: "not invoked", status: llm.DiffToolStatusNotInvoked, want: "cr_diff: not invoked"},
		{name: "incomplete", status: llm.DiffToolStatusIncomplete, want: "cr_diff: tool incomplete"},
		{name: "failed", status: llm.DiffToolStatusFailed, diagnostic: "fixed diff unavailable", want: "cr_diff: fixed diff unavailable"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			store := openPipelineStore(t)
			defer closeStore(t, store)
			provider, req := dryRunHarness(t)
			adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
			adapter.Queue(fakeLLMResult("dossier-summary-session", discussionSummaryJSON(nil, nil), 1, 1))
			adapter.Queue(fakeLLMResult("selection-session", selectionJSON("harness:reviewer", "main.go"), 1, 1))
			reviewer := fakeLLMResult("reviewer-session", coverageOnlyJSON("harness:reviewer", []string{"main.go"}, nil), 1, 1)
			reviewer.Response.ReviewerToolEvidence = &llm.ReviewerToolEvidence{DiffStatus: tt.status, DiffDiagnostic: tt.diagnostic}
			adapter.Queue(reviewer)
			adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("approve", nil), 1, 1))

			result, err := dryRunForTest(ctx, Options{
				Provider:        provider,
				Adapter:         adapter,
				Store:           store,
				Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
				Now:             fixedNow,
				NewRunID:        func() string { return "run-typed-tool-evidence" },
				NewSessionRowID: sequence("session"),
				NewFindingID:    findingSequence("finding"),
				NewActionID:     actionSequence(),
				MaxConcurrency:  1,
			}, req)
			if err != nil {
				t.Fatalf("DryRun: %v", err)
			}
			if result.Plan.Outcome != reviewplan.OutcomeComment {
				t.Fatalf("outcome = %q, want comment despite approve rollup", result.Plan.Outcome)
			}
			coverage := result.Plan.Summary.Run.ReviewerCoverage
			if len(coverage) != 1 || coverage[0].Status != reviewerCoverageIncompleteTool || coverage[0].Diagnostic != tt.want {
				t.Fatalf("coverage = %#v, want incomplete tool diagnostic %q", coverage, tt.want)
			}
		})
	}
}

func TestDryRunNormalizesReviewerFindingsFileAlias(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSON("harness:reviewer", "main.go"), 10, 2))
	adapter.Queue(fakeLLMResult("reviewer-session", findingsFileAliasJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 20, 4))
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("comment", []string{"finding-1"}), 30, 6))

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-file-alias" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if len(result.Findings) != 1 || result.Findings[0].FilePath != "main.go" {
		t.Fatalf("findings = %#v, want canonical main.go path", result.Findings)
	}
	storedFindings, err := store.ListFindings(ctx, "run-file-alias")
	if err != nil {
		t.Fatalf("ListFindings: %v", err)
	}
	if len(storedFindings) != 1 || storedFindings[0].FilePath != "main.go" {
		t.Fatalf("stored findings = %#v, want canonical main.go path", storedFindings)
	}
	data, err := os.ReadFile(result.Artifacts.FindingsJSON) // #nosec G304 -- test reads artifact path returned by the pipeline under t.TempDir.
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", result.Artifacts.FindingsJSON, err)
	}
	if !strings.Contains(string(data), `"file_path": "main.go"`) {
		t.Fatalf("findings artifact = %s, want canonical file_path", data)
	}
	if strings.Contains(string(data), `"file":`) {
		t.Fatalf("findings artifact leaked file alias: %s", data)
	}
}

func TestDryRunWithPinnedReviewSHAsUsesCompareDiffAndPinnedFileRefs(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	removeRepoAgentFixture(provider)
	writeAgentFullContent(t, req.Profile.AgentSources[0], "harness", "reviewer")
	fixture, reviewBaseSHA, reviewHeadSHA := newPinnedReviewFixtureForRef(t, req.PRRef)
	provider.pr = fixture.pr
	addRepoAgentFixture(provider)
	provider.fixtureRepoDir = fixture.repoDir
	req.ReviewBaseSHA = reviewBaseSHA
	req.ReviewHeadSHA = reviewHeadSHA
	provider.diffBetween = gitprovider.UnifiedDiff{Raw: smallDiff("main.go")}
	provider.files[fileKey{gitRef: reviewBaseSHA, path: "main.go"}] = []byte("package main\nvar changed = false\n")
	provider.files[fileKey{gitRef: reviewHeadSHA, path: "main.go"}] = []byte("package main\nvar changed = true\n")
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSON("harness:reviewer", "main.go"), 10, 2))
	adapter.Queue(fakeLLMResult("reviewer-session", findingsJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 20, 4))
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("comment", []string{"finding-1"}), 30, 6))
	layout := statepaths.NewLayout(t.TempDir(), t.TempDir())

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          layout,
		Now:             fixedNow,
		NewRunID:        func() string { return "run-pinned" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}

	if len(provider.diffBetweenCalls) != 1 || provider.diffBetweenCalls[0].baseSHA != reviewBaseSHA || provider.diffBetweenCalls[0].headSHA != reviewHeadSHA {
		t.Fatalf("diff between calls = %#v, want pinned base/head", provider.diffBetweenCalls)
	}
	if result.CurrentBaseSHA != provider.pr.Base.SHA || result.CurrentHeadSHA != provider.pr.Head.SHA ||
		result.ReviewBaseSHA != reviewBaseSHA || result.ReviewHeadSHA != reviewHeadSHA {
		t.Fatalf("result SHAs = current %s/%s review %s/%s", result.CurrentBaseSHA, result.CurrentHeadSHA, result.ReviewBaseSHA, result.ReviewHeadSHA)
	}
	if !strings.Contains(result.Artifacts.Dir, prref.ShortSHA(reviewHeadSHA)) || !strings.Contains(result.Artifacts.Dir, prref.ShortSHA(reviewBaseSHA)) {
		t.Fatalf("artifact dir = %s, want pinned short head/base SHAs", result.Artifacts.Dir)
	}
	for _, call := range provider.fileCalls {
		if call.path == "main.go" && (call.gitRef == reviewBaseSHA || call.gitRef == reviewHeadSHA) {
			t.Fatalf("file calls = %#v, want no stuffed diff file reads in reviewer workspace mode", provider.fileCalls)
		}
	}
	requests := adapter.Requests()
	if len(requests) < 1 {
		t.Fatalf("adapter requests = %d, want selection request", len(requests))
	}
	selectionPrompt := requests[0].Prompt
	if !strings.Contains(selectionPrompt, reviewBaseSHA) || !strings.Contains(selectionPrompt, reviewHeadSHA) {
		t.Fatalf("selection prompt missing pinned review SHAs: %s", selectionPrompt)
	}
	if strings.Contains(selectionPrompt, provider.pr.Head.SHA) {
		t.Fatalf("selection prompt contains current PR SHAs: %s", selectionPrompt)
	}
	if requests[1].ReviewerWorkspace == nil {
		t.Fatalf("reviewer request = %#v, want reviewer workspace", requests[1])
	}
	workspace := requests[1].ReviewerWorkspace
	if !strings.HasPrefix(workspace.RepoDir, result.Artifacts.WorkspacesRoot+string(filepath.Separator)) ||
		!strings.HasPrefix(workspace.ScratchDir, result.Artifacts.WorkbenchScratch+string(filepath.Separator)) ||
		workspace.DiffPath != result.Artifacts.DiffPatch ||
		workspace.MaxToolOutputBytes != 32*1024 {
		t.Fatalf("reviewer workspace request = %#v, want disposable repo, scratch, fixed diff, and default cap", workspace)
	}
	if provider.threadCalls != 0 {
		t.Fatalf("thread calls = %d, want no live thread reads for pinned review", provider.threadCalls)
	}
	if provider.reviewCalls != 0 || provider.issueCommentCalls != 0 {
		t.Fatalf("review/comment calls = %d/%d, want no live discussion reads for pinned review", provider.reviewCalls, provider.issueCommentCalls)
	}
	if !containsFileCall(provider.treeCalls, fileKey{gitRef: provider.pr.Base.SHA, path: ".codereview/agents"}) {
		t.Fatalf("tree calls = %#v, want repo agents loaded from current base SHA", provider.treeCalls)
	}
	if containsFileCall(provider.treeCalls, fileKey{gitRef: reviewBaseSHA, path: ".codereview/agents"}) {
		t.Fatalf("tree calls = %#v, want no repo agent load from pinned review base SHA", provider.treeCalls)
	}
	assertFileContains(t, result.Artifacts.DiffPatch, "diff --git a/main.go b/main.go")
	assertFileContains(t, filepath.Join(result.Artifacts.DossierDir, "final", "discussion.md"), "Current PR discussion omitted because this review is pinned to explicit base/head SHAs.")
}

func TestDryRunWithPinnedReviewSHAsRejectsForkHeads(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	req.ReviewBaseSHA = strings.Repeat("1", 40)
	req.ReviewHeadSHA = strings.Repeat("2", 40)
	provider.pr.Head.Owner = "fork-owner"
	provider.pr.Head.Repo = "codereview-cli-fork"

	_, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         &llm.FakeAdapter{NameValue: "fake-llm"},
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-pinned-fork" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err == nil || !strings.Contains(err.Error(), "does not support fork PR heads") {
		t.Fatalf("DryRun error = %v, want clear fork-head rejection", err)
	}
	if len(provider.diffBetweenCalls) != 0 {
		t.Fatalf("diff between calls = %#v, want rejection before compare", provider.diffBetweenCalls)
	}
}

func TestSelectionOnlyRunsSingleSelectionPhaseWithoutReviewArtifacts(t *testing.T) {
	statedirtest.Hermetic(t)
	root, err := statepaths.DataRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statepaths.NewLayout(root, "").LocksRoot(), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	provider, req := dryRunHarness(t)
	removeRepoAgentFixture(provider)
	provider.threads = []gitprovider.InlineThread{{
		ID:          "thread-1",
		Resolved:    false,
		Path:        "main.go",
		Side:        review.DiffSideRight,
		Line:        2,
		SubjectType: review.AnchorKindLine,
	}}
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("dossier-summary-session", discussionSummaryJSON(nil, []threadSummary{{path: "main.go", line: 2, status: "unresolved", summary: "Open thread at main.go:2"}}), 8, 2))
	adapter.Queue(fakeLLMResult("selection-session", selectionJSON("harness:reviewer", "main.go"), 10, 2))
	artifactDir := t.TempDir()

	result, err := selectionOnlyForTest(ctx, Options{
		Provider: provider,
		Adapter:  adapter,
		Now:      fixedNow,
	}, selectionRequestFromReview(req, artifactDir))
	if err != nil {
		t.Fatalf("SelectionOnly: %v", err)
	}

	expectedArtifacts := ArtifactPathsFromDir(artifactDir)
	if !reflect.DeepEqual(result.Artifacts, expectedArtifacts) {
		t.Fatalf("artifacts = %#v, want %#v", result.Artifacts, expectedArtifacts)
	}
	if len(adapter.Requests()) != 2 {
		t.Fatalf("adapter requests = %d, want dossier summary + selection only", len(adapter.Requests()))
	}
	if len(adapter.Resumes()) != 0 {
		t.Fatalf("adapter resumes = %#v, want none", adapter.Resumes())
	}
	expectedPRKey, err := statepaths.PRKey(req.PRRef.Host, req.PRRef.Owner, req.PRRef.Repo, req.PRRef.Number)
	if err != nil {
		t.Fatalf("PRKey: %v", err)
	}
	if result.PRKey != expectedPRKey {
		t.Fatalf("PRKey = %q, want %q", result.PRKey, expectedPRKey)
	}
	if !reflect.DeepEqual(result.PR, provider.pr) {
		t.Fatalf("PR = %#v, want %#v", result.PR, provider.pr)
	}
	if len(result.Catalog.Agents) != 1 || result.Catalog.Agents[0].ID != "harness:reviewer" {
		t.Fatalf("catalog agents = %#v, want harness:reviewer", result.Catalog.Agents)
	}
	if len(result.Selection.SelectedAgents) != 1 || result.Selection.SelectedAgents[0].AgentID != "harness:reviewer" {
		t.Fatalf("selection = %#v, want harness:reviewer", result.Selection)
	}
	if len(result.ParsedDiff.Patches) != 1 || result.ParsedDiff.Patches[0].Path != "main.go" {
		t.Fatalf("parsed diff = %#v, want main.go patch", result.ParsedDiff.Patches)
	}
	if !reflect.DeepEqual(result.ChangedFiles, []string{"main.go"}) {
		t.Fatalf("changed files = %#v, want main.go", result.ChangedFiles)
	}
	if len(result.Threads) != 1 || result.Threads[0].ID != "thread-1" {
		t.Fatalf("threads = %#v, want thread-1", result.Threads)
	}
	wantCaps := reviewplan.ProviderCaps{NativeFileLevelComments: true, ThreadResolution: true}
	if !reflect.DeepEqual(result.EffectiveCaps, wantCaps) {
		t.Fatalf("EffectiveCaps = %#v, want %#v", result.EffectiveCaps, wantCaps)
	}
	if result.AgentDefsChanged {
		t.Fatal("AgentDefsChanged = true, want false")
	}
	if result.CurrentBaseSHA != provider.pr.Base.SHA || result.CurrentHeadSHA != provider.pr.Head.SHA ||
		result.ReviewBaseSHA != provider.pr.Base.SHA || result.ReviewHeadSHA != provider.pr.Head.SHA {
		t.Fatalf("result SHAs = current %s/%s review %s/%s, want provider PR SHAs", result.CurrentBaseSHA, result.CurrentHeadSHA, result.ReviewBaseSHA, result.ReviewHeadSHA)
	}
	if result.SelectionSession.ProviderSessionID != "selection-session" || result.SelectionSession.Model != "claude-sonnet-5-6" || result.SelectionSession.Effort != "medium" {
		t.Fatalf("selection session = %#v, want selection-session claude-sonnet-5-6/medium", result.SelectionSession)
	}
	assertDossierIndexArtifact(t, result.Artifacts.DossierDir, "final/change-map.md")
	expectedLog, err := expectedArtifacts.AgentLog("orchestrator-selection")
	if err != nil {
		t.Fatalf("AgentLog: %v", err)
	}
	request := adapter.Requests()[1]
	if request.LogPath != expectedLog {
		t.Fatalf("selection log path = %q, want %q", request.LogPath, expectedLog)
	}
	if info, err := os.Stat(expectedArtifacts.AgentLogsDir); err != nil || !info.IsDir() {
		t.Fatalf("agent logs dir stat = (%v, %v), want existing dir", info, err)
	}
	if _, err := os.Stat(result.Artifacts.FindingsJSON); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("findings artifact stat error = %v, want not exist", err)
	}
	if _, err := os.Stat(result.Artifacts.RollupMarkdown); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rollup artifact stat error = %v, want not exist", err)
	}
	assertFileContains(t, filepath.Join(result.Artifacts.DossierDir, "final", "discussion.md"), "main.go:2")
	assertDossierIndexArtifact(t, result.Artifacts.DossierDir, "raw/pr-context.json")
}

func TestSelectionOnlyAllowsThreadActionsWithThreadContext(t *testing.T) {
	ctx := context.Background()
	provider, req := dryRunHarness(t)
	removeRepoAgentFixture(provider)
	human := gitprovider.Identity{Login: "human", ID: "human-id"}
	provider.threads = []gitprovider.InlineThread{
		crSettledReviewThread(t, "thread-1", "main.go", 2, req.PostingIdentity, human, "Cached settled summary"),
	}
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", `{
		"schema_version": 1,
		"selected_agents": [{
			"agent_id": "harness:reviewer",
			"rationale": "go file changed",
			"files": ["main.go"]
		}],
		"thread_actions": [{
			"thread_id": "thread-1",
			"decision": "summarize_only",
			"summary": "Thread remains settled"
		}],
		"reasoning": "select reviewer and keep cached thread context"
	}`, 10, 2))

	result, err := selectionOnlyForTest(ctx, Options{
		Provider: provider,
		Adapter:  adapter,
		Now:      fixedNow,
	}, selectionRequestFromReview(req, t.TempDir()))
	if err != nil {
		t.Fatalf("SelectionOnly: %v", err)
	}
	if len(result.Selection.ThreadActions) != 1 {
		t.Fatalf("thread actions = %#v, want one", result.Selection.ThreadActions)
	}
	got := result.Selection.ThreadActions[0]
	if got.ThreadID != "thread-1" || got.Decision != review.ThreadDecisionSummarizeOnly || got.Summary != "Thread remains settled" {
		t.Fatalf("thread action = %#v, want decoded action for normalized thread context", got)
	}
}

func TestSelectionOnlyRejectsInvalidSelection(t *testing.T) {
	ctx := context.Background()
	provider, req := dryRunHarness(t)
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSON("missing:agent", "main.go"), 10, 2))
	adapter.Queue(fakeLLMResult("selection-session-retry", selectionJSON("missing:agent", "main.go"), 10, 2))
	artifactDir := t.TempDir()

	result, err := selectionOnlyForTest(ctx, Options{
		Provider: provider,
		Adapter:  adapter,
		Now:      fixedNow,
	}, selectionRequestFromReview(req, artifactDir))
	if err == nil || !strings.Contains(err.Error(), "structured output invalid after retry") || !strings.Contains(err.Error(), "unknown selected agent") {
		t.Fatalf("SelectionOnly error = %v, want retry-wrapped unknown selected agent", err)
	}
	if !errors.Is(err, ErrStructuredOutputInvalidAfterRetry) {
		t.Fatalf("SelectionOnly error = %v, want %v", err, ErrStructuredOutputInvalidAfterRetry)
	}
	if !reflect.DeepEqual(result.Artifacts, ArtifactPathsFromDir(artifactDir)) {
		t.Fatalf("artifacts = %#v, want caller-owned dir %q", result.Artifacts, artifactDir)
	}
	if result.SelectionSession.ProviderSessionID != "selection-session-retry" {
		t.Fatalf("selection session = %#v, want retry session id", result.SelectionSession)
	}
	if got := string(result.SelectionSession.Response.StructuredOutput); !strings.Contains(got, `"missing:agent"`) {
		t.Fatalf("selection response = %q, want raw invalid retry payload", got)
	}
	if !reflect.DeepEqual(result.Selection, llm.Selection{}) {
		t.Fatalf("selection = %#v, want zero value on invalid output", result.Selection)
	}
	requests := adapter.Requests()
	if len(requests) != 2 {
		t.Fatalf("adapter requests = %#v, want initial start plus retry", requests)
	}
	if !strings.Contains(requests[1].Prompt, "failed validation") || !strings.Contains(requests[1].Prompt, "unknown selected agent") {
		t.Fatalf("retry prompt = %q, want validation retry details", requests[1].Prompt)
	}
	if len(adapter.Resumes()) != 0 {
		t.Fatalf("adapter resumes = %#v, want none", adapter.Resumes())
	}
}

func TestSelectionOnlyRequiresPostingIdentity(t *testing.T) {
	ctx := context.Background()
	provider, req := dryRunHarness(t)
	selectionReq := selectionRequestFromReview(req, t.TempDir())
	selectionReq.PostingIdentity = gitprovider.Identity{}

	_, err := selectionOnlyForTest(ctx, Options{
		Provider: provider,
		Adapter:  &llm.FakeAdapter{NameValue: "fake-llm"},
		Now:      fixedNow,
	}, selectionReq)
	if err == nil || !strings.Contains(err.Error(), "selection posting identity is required") {
		t.Fatalf("SelectionOnly error = %v, want posting identity required", err)
	}
}

func TestSelectionOnlyExplicitMaxAllowsApplicableRepoSetBeforeCap(t *testing.T) {
	ctx := context.Background()
	provider, req := dryRunHarness(t)
	rulesPath := ".codereview/agents/repo/rules"
	provider.trees[fileKey{gitRef: provider.pr.Base.SHA, path: ".codereview/agents/repo"}] = append(provider.trees[fileKey{gitRef: provider.pr.Base.SHA, path: ".codereview/agents/repo"}], gitprovider.TreeEntry{Path: rulesPath, Type: "tree"})
	provider.files[fileKey{gitRef: provider.pr.Base.SHA, path: rulesPath + "/index.yaml"}] = []byte("name: rules\ndescription: repo rules desc\nmodel_tier: medium\neffort: medium\n")
	provider.files[fileKey{gitRef: provider.pr.Base.SHA, path: rulesPath + "/prompt.md"}] = []byte("Review repository rules.")
	dir := t.TempDir()
	writeAgent(t, dir, "harness", "alpha", "alpha desc", "Review alpha files.")
	trustCurrentTempFixtures(t)
	req.Profile.AgentSources = []string{dir}
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", `{
		"schema_version": 1,
		"selected_agents": [
			{"agent_id":"repo:guidance","rationale":"repo","files":["main.go"]},
			{"agent_id":"repo:rules","rationale":"repo","files":["main.go"]}
		],
		"thread_actions": [],
		"reasoning": "too many"
	}`, 10, 2))

	selectionReq := selectionRequestFromReview(req, t.TempDir())
	selectionReq.MaxAgents = 1
	_, err := selectionOnlyForTest(ctx, Options{
		Provider: provider,
		Adapter:  adapter,
		Now:      fixedNow,
	}, selectionReq)
	if err == nil || !strings.Contains(err.Error(), "smaller than the 2 required reviewers") {
		t.Fatalf("SelectionOnly error = %v, want required reviewer cap error", err)
	}
	requests := adapter.Requests()
	if len(requests) != 1 {
		t.Fatalf("adapter requests = %#v, want one selection request", requests)
	}
	if !strings.Contains(requests[0].Prompt, `"max_selected_agents":2`) {
		t.Fatalf("selection prompt = %q, want room for all potentially required reviewers", requests[0].Prompt)
	}
}

func TestSelectionOnlyDefaultCapKeepsRepoAgentsPlusFiveShared(t *testing.T) {
	ctx := context.Background()
	provider, req := dryRunHarness(t)
	dir := t.TempDir()
	for _, name := range []string{"alpha", "beta", "gamma", "delta", "epsilon", "zeta"} {
		writeAgent(t, dir, "harness", name, name+" desc", "Review "+name+" files.")
	}
	trustCurrentTempFixtures(t)
	req.Profile.AgentSources = []string{dir}
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	var warnings bytes.Buffer
	adapter.Queue(fakeLLMResult("selection-session", selectionJSONForAgents(
		"main.go",
		"harness:alpha",
		"harness:beta",
		"harness:gamma",
		"harness:delta",
		"harness:epsilon",
		"harness:zeta",
		"repo:guidance",
	), 10, 2))

	result, err := selectionOnlyForTest(ctx, Options{
		Provider: provider,
		Adapter:  adapter,
		Now:      fixedNow,
		Warnings: &warnings,
	}, selectionRequestFromReview(req, t.TempDir()))
	if err != nil {
		t.Fatalf("SelectionOnly: %v", err)
	}
	var got []string
	for _, selected := range result.Selection.SelectedAgents {
		got = append(got, selected.AgentID)
	}
	want := []string{"repo:guidance", "harness:alpha", "harness:beta", "harness:gamma", "harness:delta", "harness:epsilon"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("selected agents = %#v, want %#v", got, want)
	}
	if got := warnings.String(); !strings.Contains(got, "orchestrator selected 6 shared agents; using first 5 due to default shared-agent limit") {
		t.Fatalf("warnings = %q, want default shared-agent cap warning", got)
	}
	requests := adapter.Requests()
	if len(requests) != 1 || !strings.Contains(requests[0].Prompt, `"max_selected_agents":6`) || !strings.Contains(requests[0].Prompt, `"required_if_applicable":true`) {
		t.Fatalf("selection prompt = %#v, want repo-required metadata and repo-plus-shared ceiling", requests)
	}
}

func TestRequiredOnMatchAgentIsInjectedWhenOrchestratorOmitsIt(t *testing.T) {
	catalog := agents.Catalog{Agents: []agents.Agent{
		{ID: "shared:optional", Provenance: agents.Provenance{Kind: agents.SourceProfile}},
		{ID: "shared:go", FileGlobs: []string{"**/*.go"}, RequiredOnMatch: true, Provenance: agents.Provenance{Kind: agents.SourceProfile}},
	}}
	selection := llm.Selection{
		SelectedAgents: []llm.SelectedAgent{{AgentID: "shared:optional", Rationale: "optional", Files: []string{"main.go"}}},
		Reasoning:      "Selected optional reviewer.",
	}

	got := ensureRequiredOnMatchAgents(selection, catalog, []string{"main.go", "internal/app/main.go"})
	if len(got.SelectedAgents) != 2 {
		t.Fatalf("selected agents = %#v, want injected required reviewer", got.SelectedAgents)
	}
	required := got.SelectedAgents[1]
	if required.AgentID != "shared:go" || required.Rationale != "required_on_match matched changed files" {
		t.Fatalf("required reviewer = %#v", required)
	}
	wantFiles := []string{"main.go", "internal/app/main.go"}
	if !reflect.DeepEqual(required.Files, wantFiles) || !reflect.DeepEqual(required.AllowedFiles, wantFiles) {
		t.Fatalf("required assignment = %#v, want matched files %#v", required, wantFiles)
	}
}

func TestRequiredOnMatchAgentsHaveCapPriorityAndCannotBeTruncated(t *testing.T) {
	catalog := agents.Catalog{Agents: []agents.Agent{
		{ID: "shared:optional", Provenance: agents.Provenance{Kind: agents.SourceProfile}},
		{ID: "shared:go", FileGlobs: []string{"**/*.go"}, RequiredOnMatch: true, Provenance: agents.Provenance{Kind: agents.SourceProfile}},
		{ID: "shared:all-go", FileGlobs: []string{"*.go"}, RequiredOnMatch: true, Provenance: agents.Provenance{Kind: agents.SourceFlag}},
	}}
	selection := ensureRequiredOnMatchAgents(llm.Selection{
		SelectedAgents: []llm.SelectedAgent{{AgentID: "shared:optional", Files: []string{"main.go"}}},
	}, catalog, []string{"main.go"})

	capped, err := (Options{}).capSelectionAgents(selection, catalog, []string{"main.go"}, 2)
	if err != nil {
		t.Fatalf("capSelectionAgents: %v", err)
	}
	got := []string{capped.SelectedAgents[0].AgentID, capped.SelectedAgents[1].AgentID}
	want := []string{"shared:go", "shared:all-go"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("capped agents = %#v, want required agents %#v", got, want)
	}
	if _, err := (Options{}).capSelectionAgents(selection, catalog, []string{"main.go"}, 1); err == nil || !strings.Contains(err.Error(), "smaller than the 2 required reviewers") {
		t.Fatalf("cap error = %v, want required reviewer conflict", err)
	}
}

func TestEnsureSelectedGlobCoverageAssignsUncoveredMatchingFiles(t *testing.T) {
	// Regression for #526: a resumed selection session anchored on stale
	// assignments and omitted files its agents' updated globs now match,
	// leaving them in the unassigned coverage bucket.
	catalog := agents.Catalog{Agents: []agents.Agent{
		{ID: "shared:go", FileGlobs: []string{"**/*.go", "**/testdata/**", "CHANGELOG.md"}},
		{ID: "shared:docs", FileGlobs: []string{"README*", "CHANGELOG.md"}},
		{ID: "shared:unrelated", FileGlobs: []string{"*.rs"}},
	}}
	selection := llm.Selection{SelectedAgents: []llm.SelectedAgent{
		{AgentID: "shared:go", Files: []string{"main.go"}},
		{AgentID: "shared:docs", Files: []string{"README.md"}, AllowedFiles: []string{"README.md"}},
		{AgentID: "shared:unrelated", Files: []string{"main.rs"}},
	}}
	changed := []string{"main.go", "README.md", "main.rs", "CHANGELOG.md", "api/testdata/fixture.json", "README.rst", "LICENSE"}

	got := ensureSelectedGlobCoverage(selection, catalog, changed)

	// Each uncovered file gains exactly one owner — the first selected agent
	// whose globs match — so a single file cannot obligate several agents.
	wantGo := []string{"main.go", "CHANGELOG.md", "api/testdata/fixture.json"}
	if !reflect.DeepEqual(got.SelectedAgents[0].Files, wantGo) {
		t.Fatalf("go files = %#v, want %#v", got.SelectedAgents[0].Files, wantGo)
	}
	if len(got.SelectedAgents[0].AllowedFiles) != 0 {
		t.Fatalf("go allowed files = %#v, want empty so scope stays Files-driven", got.SelectedAgents[0].AllowedFiles)
	}
	// README.rst matches only the docs agent, whose scope is AllowedFiles-
	// driven, so both lists widen together.
	wantDocs := []string{"README.md", "README.rst"}
	if !reflect.DeepEqual(got.SelectedAgents[1].Files, wantDocs) || !reflect.DeepEqual(got.SelectedAgents[1].AllowedFiles, wantDocs) {
		t.Fatalf("docs assignment = %#v, want CHANGELOG.md owned by shared:go only and README.rst here, files %#v", got.SelectedAgents[1], wantDocs)
	}
	if !reflect.DeepEqual(got.SelectedAgents[2].Files, []string{"main.rs"}) {
		t.Fatalf("unrelated files = %#v, want unchanged", got.SelectedAgents[2].Files)
	}
	// LICENSE matches no selected agent's globs and must stay unassigned so
	// the coverage gate still reports genuinely uncovered files.
	for _, selected := range got.SelectedAgents {
		if slices.Contains(selected.Files, "LICENSE") || slices.Contains(selected.AllowedFiles, "LICENSE") {
			t.Fatalf("LICENSE assigned to %s, want unassigned", selected.AgentID)
		}
	}
}

func TestEnsureSelectedGlobCoverageDoesNotAssignExcludedFiles(t *testing.T) {
	catalog := agents.Catalog{Agents: []agents.Agent{{
		ID: "frontend:accessibility",
		FileGlobs: []string{
			"**/*.tsx",
			"!**/*.test.*",
			"!**/*.spec.*",
			"!**/*.stories.*",
		},
	}}}
	selection := llm.Selection{SelectedAgents: []llm.SelectedAgent{{
		AgentID: "frontend:accessibility",
		Files:   []string{"components/Button.tsx"},
	}}}
	changed := []string{
		"components/Button.tsx",
		"components/Button.test.tsx",
		"components/Button.spec.tsx",
		"components/Button.stories.tsx",
	}

	got := ensureSelectedGlobCoverage(selection, catalog, changed)
	want := []string{"components/Button.tsx"}
	if !reflect.DeepEqual(got.SelectedAgents[0].Files, want) {
		t.Fatalf("assigned files = %#v, want excluded test, spec, and story files left unassigned: %#v", got.SelectedAgents[0].Files, want)
	}
}

func TestEnsureSelectedGlobCoverageRemovesExcludedDirectAssignments(t *testing.T) {
	catalog := agents.Catalog{Agents: []agents.Agent{{
		ID:        "frontend:accessibility",
		FileGlobs: []string{"**/*.tsx", "!**/*.test.*"},
	}}}
	selection := llm.Selection{SelectedAgents: []llm.SelectedAgent{{
		AgentID:      "frontend:accessibility",
		Files:        []string{"components/Button.tsx", "components/Button.test.tsx"},
		AllowedFiles: []string{"components/Button.tsx", "components/Button.test.tsx"},
	}}}
	changed := []string{"components/Button.tsx", "components/Button.test.tsx"}

	got := ensureSelectedGlobCoverage(selection, catalog, changed)
	want := []string{"components/Button.tsx"}
	if len(got.SelectedAgents) != 1 ||
		!reflect.DeepEqual(got.SelectedAgents[0].Files, want) ||
		!reflect.DeepEqual(got.SelectedAgents[0].AllowedFiles, want) {
		t.Fatalf("selection = %#v, want excluded direct assignment removed from files and allowed files", got.SelectedAgents)
	}
}

func TestEnsureSelectedGlobCoverageBoundsFilesOnlyAssignmentWithExclusions(t *testing.T) {
	catalog := agents.Catalog{Agents: []agents.Agent{{
		ID:        "frontend:accessibility",
		FileGlobs: []string{"**/*.tsx", "!**/*.test.*"},
	}}}
	selection := llm.Selection{SelectedAgents: []llm.SelectedAgent{{
		AgentID: "frontend:accessibility",
		Files:   []string{"components/Button.tsx", "components/Button.test.tsx"},
	}}}
	changed := []string{"components/Button.tsx", "components/Button.test.tsx"}

	got := ensureSelectedGlobCoverage(selection, catalog, changed)
	want := []string{"components/Button.tsx"}
	if len(got.SelectedAgents) != 1 ||
		!reflect.DeepEqual(got.SelectedAgents[0].Files, want) ||
		!reflect.DeepEqual(got.SelectedAgents[0].AllowedFiles, want) {
		t.Fatalf("selection = %#v, want files-only exclusion scope bounded as %#v", got.SelectedAgents, want)
	}
}

func TestEnsureSelectedGlobCoverageMaterializesBroadAssignmentWithExclusions(t *testing.T) {
	catalog := agents.Catalog{Agents: []agents.Agent{{
		ID:        "frontend:accessibility",
		FileGlobs: []string{"**/*.tsx", "!**/*.test.*"},
	}}}
	selection := llm.Selection{SelectedAgents: []llm.SelectedAgent{{AgentID: "frontend:accessibility"}}}
	changed := []string{"components/Button.tsx", "components/Button.test.tsx"}

	got := ensureSelectedGlobCoverage(selection, catalog, changed)
	want := []string{"components/Button.tsx"}
	if len(got.SelectedAgents) != 1 ||
		!reflect.DeepEqual(got.SelectedAgents[0].Files, want) ||
		!reflect.DeepEqual(got.SelectedAgents[0].AllowedFiles, want) {
		t.Fatalf("selection = %#v, want broad exclusion scope materialized as %#v", got.SelectedAgents, want)
	}
}

func TestEnsureSelectedGlobCoverageLeavesFullScopeAgentsAlone(t *testing.T) {
	catalog := agents.Catalog{Agents: []agents.Agent{{ID: "shared:all", FileGlobs: []string{"**"}}}}
	selection := llm.Selection{SelectedAgents: []llm.SelectedAgent{{AgentID: "shared:all"}}}

	got := ensureSelectedGlobCoverage(selection, catalog, []string{"a.go", "b.md"})

	if len(got.SelectedAgents[0].Files) != 0 || len(got.SelectedAgents[0].AllowedFiles) != 0 {
		t.Fatalf("full-scope agent = %#v, want untouched (scope already covers all changed files)", got.SelectedAgents[0])
	}
}

func TestReviewerProgressReportsWinningSourcesAndFinalAssignments(t *testing.T) {
	recorder := &reviewerProgressRecorder{}
	opts := Options{ReviewProgress: recorder}
	catalog := agents.Catalog{
		Agents: []agents.Agent{
			{ID: "shared:go", FileGlobs: []string{"**/*.go"}, RequiredOnMatch: true, Provenance: agents.Provenance{Kind: agents.SourceProfile}},
			{ID: "repo:rules", Provenance: agents.Provenance{Kind: agents.SourceRepo, Ref: "refs/heads/main", SHA: "abc123"}},
		},
		Sources: []agents.SourceInfo{{Kind: agents.SourceRepo, Status: agents.SourceStatusAvailable}},
	}
	opts.emitReviewerCatalog(catalog, []string{"main.go"})
	opts.emitReviewerSelection(catalog, llm.Selection{
		SelectedAgents: []llm.SelectedAgent{{
			AgentID: "shared:go", Rationale: "required_on_match matched changed files", Files: []string{"main.go"}, AllowedFiles: []string{"main.go"},
		}},
		Reasoning: "Go reviewer is required.",
	})

	if len(recorder.catalogs) != 1 || recorder.catalogs[0].RepoStatus != string(agents.SourceStatusAvailable) || recorder.catalogs[0].OfferedCount != 2 {
		t.Fatalf("catalog progress = %#v", recorder.catalogs)
	}
	if !recorder.catalogs[0].Reviewers[0].RequiredIfApplicable || recorder.catalogs[0].Reviewers[0].SourceKind != string(agents.SourceProfile) {
		t.Fatalf("profile required reviewer progress = %#v", recorder.catalogs[0].Reviewers[0])
	}
	if len(recorder.selections) != 1 || recorder.selections[0].Reasoning != "Go reviewer is required." || len(recorder.selections[0].Reviewers) != 1 {
		t.Fatalf("selection progress = %#v", recorder.selections)
	}
	if got := recorder.selections[0].Reviewers[0]; got.AgentID != "shared:go" || got.Rationale != "required_on_match matched changed files" || !reflect.DeepEqual(got.AllowedFiles, []string{"main.go"}) {
		t.Fatalf("assignment progress = %#v", got)
	}
}

type reviewerProgressRecorder struct {
	catalogs   []ReviewerCatalogProgress
	selections []ReviewerSelectionProgress
}

func (r *reviewerProgressRecorder) ReviewersResolved(event ReviewerCatalogProgress) {
	r.catalogs = append(r.catalogs, event)
}

func (r *reviewerProgressRecorder) ReviewersSelected(event ReviewerSelectionProgress) {
	r.selections = append(r.selections, event)
}

func TestSelectionOnlyContextBudgetFailure(t *testing.T) {
	ctx := context.Background()
	provider, req := dryRunHarness(t)
	dir := t.TempDir()
	writeAgent(t, dir, "harness", "reviewer", strings.Repeat("large ", 80), "prompt")
	trustCurrentTempFixtures(t)
	req.Profile.AgentSources = []string{dir}
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	artifactDir := t.TempDir()

	_, err := selectionOnlyForTest(ctx, Options{
		Provider: provider,
		Adapter:  adapter,
		Now:      fixedNow,
		Budget:   ContextBudget{MaxPromptBytes: 100},
	}, selectionRequestFromReview(req, artifactDir))
	if err == nil || !strings.Contains(err.Error(), "context budget exceeded for selection:") {
		t.Fatalf("SelectionOnly error = %v, want selection budget failure", err)
	}
	if len(adapter.Requests()) != 0 || len(adapter.Resumes()) != 0 {
		t.Fatalf("adapter starts/resumes = %#v/%#v, want no LLM call after budget failure", adapter.Requests(), adapter.Resumes())
	}
	if info, statErr := os.Stat(artifactDir); statErr != nil || !info.IsDir() {
		t.Fatalf("caller artifact root stat = %v, %v; want preserved directory", info, statErr)
	}
	receipt, receiptData := readPromptBudgetReceiptForTest(t, artifactDir, orchestratorSelectionStage)
	if receipt.Phase != "selection" || receipt.LimitBytes != 100 || strings.Contains(string(receiptData), "claude-sonnet") {
		t.Fatalf("selection-only receipt = %#v data=%s", receipt, receiptData)
	}
	metadata, metadataErr := llmlifecycle.ListMetadata(lifecyclePaths(ArtifactPathsFromDir(artifactDir)))
	if metadataErr != nil {
		t.Fatalf("list selection-only lifecycle metadata: %v", metadataErr)
	}
	if len(metadata) != 0 {
		t.Fatalf("selection-only lifecycle metadata = %#v, want no metadata after preflight rejection", metadata)
	}
}

func TestSelectionOnlyNoDiffSkipsLLMAndReturnsPreparedContext(t *testing.T) {
	ctx := context.Background()
	provider, req := dryRunHarness(t)
	removeRepoAgentFixture(provider)
	provider.diff = gitprovider.UnifiedDiff{}
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	artifactDir := t.TempDir()

	result, err := selectionOnlyForTest(ctx, Options{
		Provider: provider,
		Adapter:  adapter,
		Now:      fixedNow,
	}, selectionRequestFromReview(req, artifactDir))
	if err != nil {
		t.Fatalf("SelectionOnly: %v", err)
	}
	if len(adapter.Requests()) != 0 || len(adapter.Resumes()) != 0 {
		t.Fatalf("adapter was invoked: starts=%#v resumes=%#v", adapter.Requests(), adapter.Resumes())
	}
	if !reflect.DeepEqual(result.Artifacts, ArtifactPathsFromDir(artifactDir)) {
		t.Fatalf("artifacts = %#v, want caller-owned dir %q", result.Artifacts, artifactDir)
	}
	if len(result.ParsedDiff.Patches) != 0 || len(result.ChangedFiles) != 0 {
		t.Fatalf("parsed diff = %#v changed files = %#v, want empty", result.ParsedDiff.Patches, result.ChangedFiles)
	}
	if !reflect.DeepEqual(result.Selection, llm.Selection{}) || !reflect.DeepEqual(result.SelectionSession, SelectionSession{}) {
		t.Fatalf("selection result = %#v session = %#v, want zero values", result.Selection, result.SelectionSession)
	}
	if len(result.Catalog.Agents) != 1 || result.Catalog.Agents[0].ID != "harness:reviewer" {
		t.Fatalf("catalog agents = %#v, want harness:reviewer", result.Catalog.Agents)
	}
}

func TestDryRunNoDiffDoesNotResolveUnmappedModelTier(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	provider.diff = gitprovider.UnifiedDiff{}
	req.Profile.LLM = config.LLMConfig{
		Provider: config.LLMProviderAnthropic,
		Auth:     config.LLMAuthAPIKey,
		Adapter:  config.LLMAdapterAnthropicAPI,
	}
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-no-diff-unmapped" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if len(adapter.Requests()) != 0 || len(adapter.Resumes()) != 0 {
		t.Fatalf("adapter was invoked: starts=%#v resumes=%#v", adapter.Requests(), adapter.Resumes())
	}
	if result.Plan.Outcome != reviewplan.OutcomeNothingToReview {
		t.Fatalf("Plan.Outcome = %q, want %q", result.Plan.Outcome, reviewplan.OutcomeNothingToReview)
	}
}

func TestDryRunNoDiffWithMissingRepoGuidanceStillReturnsNothingToReview(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	removeRepoAgentFixture(provider)
	provider.diff = gitprovider.UnifiedDiff{}
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-no-diff-missing-repo-guidance" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if len(adapter.Requests()) != 0 || len(adapter.Resumes()) != 0 {
		t.Fatalf("adapter was invoked: starts=%#v resumes=%#v", adapter.Requests(), adapter.Resumes())
	}
	if result.Plan.Outcome != reviewplan.OutcomeNothingToReview {
		t.Fatalf("Plan.Outcome = %q, want %q", result.Plan.Outcome, reviewplan.OutcomeNothingToReview)
	}
	gotKinds := []reviewplan.ActionKind{result.Plan.Actions[0].Kind}
	if !reflect.DeepEqual(gotKinds, []reviewplan.ActionKind{reviewplan.ActionKindRollupComment}) {
		t.Fatalf("action kinds = %#v, want rollup only", gotKinds)
	}
}

func TestDryRunAgentModelTierUsesProfileModelMapOverride(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	req.Profile.LLM.ModelMap = config.ModelMap{"medium": "profile-medium-model"}
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSON("harness:reviewer", "main.go"), 10, 2))
	adapter.Queue(fakeLLMResult("reviewer-session", findingsJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 20, 4))
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("comment", []string{"finding-1"}), 30, 6))

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-model-map-override" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}

	for _, request := range adapter.Requests() {
		if request.Model != "profile-medium-model" || request.Effort != "medium" {
			t.Fatalf("request = model:%q effort:%q, want profile-medium-model/medium", request.Model, request.Effort)
		}
	}
	sessions, err := store.ListSessionsForRun(ctx, result.Run.RunID)
	if err != nil {
		t.Fatalf("ListSessionsForRun: %v", err)
	}
	for _, session := range sessions {
		if session.Model != "profile-medium-model" {
			t.Fatalf("session.Model = %q, want profile-medium-model", session.Model)
		}
	}
}

func TestDryRunReviewerBaselineTierRaisesReviewerModelFloor(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	req.Profile.LLM.ModelMap = config.ModelMap{"large": "profile-large-model"}
	req.Profile.LLM.ReviewerModelTier = config.ModelTierLarge
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSON("harness:reviewer", "main.go"), 10, 2))
	adapter.Queue(fakeLLMResult("reviewer-session", findingsJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 20, 4))
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("comment", []string{"finding-1"}), 30, 6))

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-reviewer-baseline-large" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}

	wantModels := []string{"claude-sonnet-5-6", "profile-large-model", "claude-sonnet-5-6"}
	for i, request := range adapter.Requests() {
		if request.Model != wantModels[i] {
			t.Fatalf("request[%d].Model = %q, want %q", i, request.Model, wantModels[i])
		}
	}
	assertReviewerRuntimeArtifact(t, result.Artifacts.AgentSourcesJSON, "harness:reviewer", reviewerRuntimeResolution{
		Mode:           "tier_floor",
		FloorTier:      "medium",
		BaselineTier:   "large",
		EffectiveTier:  "large",
		ResolvedModel:  "profile-large-model",
		ResolvedEffort: "medium",
		ModelMapSource: config.ModelMapSourceConfig,
	})
}

func TestDryRunMissingRepoGuidanceFallsBackToProfileAgents(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	removeRepoAgentFixture(provider)
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSON("harness:reviewer", "main.go"), 10, 2))
	adapter.Queue(fakeLLMResult("reviewer-session", findingsJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 20, 4))
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("comment", []string{"finding-1"}), 30, 6))

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-missing-repo-guidance" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	source, ok := repoGuidanceSource(result.Catalog.Sources)
	if !ok || source.Status != agents.SourceStatusMissing {
		t.Fatalf("repo source = %#v, want missing provenance", result.Catalog.Sources)
	}
	if len(result.Selection.SelectedAgents) != 1 || result.Selection.SelectedAgents[0].AgentID != "harness:reviewer" {
		t.Fatalf("selection = %#v, want profile fallback reviewer", result.Selection)
	}
	if result.Plan.Outcome != reviewplan.OutcomeComment {
		t.Fatalf("outcome = %q, want normal rollup comment", result.Plan.Outcome)
	}
}

func TestDryRunEmptyMergedCatalogFailsWithoutReviewerExecution(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	removeRepoAgentFixture(provider)
	req.Profile.AgentSources = nil
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}

	_, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-empty-catalog" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err == nil || !strings.Contains(err.Error(), "no reviewer agents available") {
		t.Fatalf("DryRun error = %v, want empty catalog error", err)
	}
	if len(adapter.Requests()) != 0 {
		t.Fatalf("adapter requests = %#v, want no LLM execution", adapter.Requests())
	}
}

func TestDryRunInvalidOrUnreadableRepoGuidanceForcesRequestChangesWithoutReviewerExecution(t *testing.T) {
	tests := []struct {
		name      string
		setupRepo func(t *testing.T, provider *readOnlyProvider)
		wantText  string
		wantState agents.SourceStatus
	}{
		{
			// A file missing beneath an agent directory is a malformed agent, not an
			// unreadable source. The agent is skipped; with no sibling to fall back
			// on the source has nothing usable, so it is invalid — and still blocking.
			name: "agent missing prompt, nothing else to load",
			setupRepo: func(t *testing.T, provider *readOnlyProvider) {
				t.Helper()
				removeRepoAgentFixture(provider)
				categoryPath := ".codereview/agents/cat"
				provider.trees[fileKey{gitRef: provider.pr.Base.SHA, path: ".codereview/agents"}] = []gitprovider.TreeEntry{{Path: "cat", Type: "tree"}}
				provider.files[fileKey{gitRef: provider.pr.Base.SHA, path: categoryPath + "/index.yaml"}] = []byte("name: cat\ndescription: cat category\nowner: owner\n")
				provider.trees[fileKey{gitRef: provider.pr.Base.SHA, path: categoryPath}] = []gitprovider.TreeEntry{{Path: categoryPath + "/agent", Type: "tree"}}
				provider.files[fileKey{gitRef: provider.pr.Base.SHA, path: categoryPath + "/agent/index.yaml"}] = []byte("name: agent\ndescription: desc\nmodel_tier: medium\neffort: medium\n")
			},
			wantText:  "Base branch `.codereview/agents/` was invalid and could not be used as trusted review guidance.",
			wantState: agents.SourceStatusInvalid,
		},
		{
			name: "invalid",
			setupRepo: func(t *testing.T, provider *readOnlyProvider) {
				t.Helper()
				removeRepoAgentFixture(provider)
				categoryPath := ".codereview/agents/cat"
				provider.trees[fileKey{gitRef: provider.pr.Base.SHA, path: ".codereview/agents"}] = []gitprovider.TreeEntry{{Path: "cat", Type: "tree"}}
				provider.files[fileKey{gitRef: provider.pr.Base.SHA, path: categoryPath + "/index.yaml"}] = []byte("name: other\ndescription: cat category\nowner: owner\n")
			},
			wantText:  "Base branch `.codereview/agents/` was invalid and could not be used as trusted review guidance.",
			wantState: agents.SourceStatusInvalid,
		},
		{
			name: "empty root tree",
			setupRepo: func(t *testing.T, provider *readOnlyProvider) {
				t.Helper()
				removeRepoAgentFixture(provider)
				provider.trees[fileKey{gitRef: provider.pr.Base.SHA, path: ".codereview/agents"}] = []gitprovider.TreeEntry{}
			},
			wantText:  "Base branch `.codereview/agents/` was invalid and could not be used as trusted review guidance.",
			wantState: agents.SourceStatusInvalid,
		},
		{
			name: "empty category",
			setupRepo: func(t *testing.T, provider *readOnlyProvider) {
				t.Helper()
				removeRepoAgentFixture(provider)
				categoryPath := ".codereview/agents/cat"
				provider.trees[fileKey{gitRef: provider.pr.Base.SHA, path: ".codereview/agents"}] = []gitprovider.TreeEntry{{Path: "cat", Type: "tree"}}
				provider.files[fileKey{gitRef: provider.pr.Base.SHA, path: categoryPath + "/index.yaml"}] = []byte("name: cat\ndescription: cat category\nowner: owner\n")
				provider.trees[fileKey{gitRef: provider.pr.Base.SHA, path: categoryPath}] = []gitprovider.TreeEntry{}
			},
			wantText:  "Base branch `.codereview/agents/` was invalid and could not be used as trusted review guidance.",
			wantState: agents.SourceStatusInvalid,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			store := openPipelineStore(t)
			defer closeStore(t, store)
			provider, req := dryRunHarness(t)
			tt.setupRepo(t, provider)
			adapter := &llm.FakeAdapter{NameValue: "fake-llm"}

			result, err := dryRunForTest(ctx, Options{
				Provider:        provider,
				Adapter:         adapter,
				Store:           store,
				Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
				Now:             fixedNow,
				NewRunID:        func() string { return "run-repo-guidance-" + tt.name },
				NewSessionRowID: sequence("session"),
				NewFindingID:    findingSequence("finding"),
				NewActionID:     actionSequence(),
				MaxConcurrency:  1,
			}, req)
			if err != nil {
				t.Fatalf("DryRun: %v", err)
			}
			source, ok := repoGuidanceSource(result.Catalog.Sources)
			if !ok || source.Status != tt.wantState {
				t.Fatalf("repo source = %#v, want %q", result.Catalog.Sources, tt.wantState)
			}
			if result.Plan.Outcome != reviewplan.OutcomeRequestChanges {
				t.Fatalf("outcome = %q, want request_changes", result.Plan.Outcome)
			}
			gotKinds := []reviewplan.ActionKind{result.Plan.Actions[0].Kind}
			if !reflect.DeepEqual(gotKinds, []reviewplan.ActionKind{reviewplan.ActionKindSubmitReview}) {
				t.Fatalf("action kinds = %#v, want submit only", gotKinds)
			}
			if submit := result.Plan.Actions[0].SubmitReview; submit == nil || submit.Event != review.ReviewEventRequestChanges || submit.Body != result.Plan.RollupMarkdown {
				t.Fatalf("submit review = %#v, want request_changes with rollup body", result.Plan.Actions[0].SubmitReview)
			}
			if !strings.Contains(result.Plan.RollupMarkdown, tt.wantText) {
				t.Fatalf("rollup = %q, want %q", result.Plan.RollupMarkdown, tt.wantText)
			}
			for _, request := range adapter.Requests() {
				if strings.Contains(request.Prompt, `"schema":"selection"`) || strings.Contains(request.Prompt, `"schema":"rollup"`) || strings.Contains(request.Prompt, `"task":"review files and return findings JSON only"`) {
					t.Fatalf("unexpected review pipeline prompt: %q", request.Prompt)
				}
			}
		})
	}
}

func TestDryRunSelectionOverridesApplyOnlyToSelection(t *testing.T) {
	tests := []struct {
		name           string
		modelOverride  string
		effortOverride string
		wantModels     []string
		wantEfforts    []string
	}{
		{
			name:           "model and effort",
			modelOverride:  "bench-model",
			effortOverride: "high",
			wantModels:     []string{"bench-model", "claude-sonnet-5-6", "claude-sonnet-5-6"},
			wantEfforts:    []string{"high", "low", "low"},
		},
		{
			name:          "model only",
			modelOverride: "bench-model",
			wantModels:    []string{"bench-model", "claude-sonnet-5-6", "claude-sonnet-5-6"},
			wantEfforts:   []string{"medium", "low", "low"},
		},
		{
			name:           "effort only",
			effortOverride: "high",
			wantModels:     []string{"claude-sonnet-5-6", "claude-sonnet-5-6", "claude-sonnet-5-6"},
			wantEfforts:    []string{"high", "low", "low"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			store := openPipelineStore(t)
			defer closeStore(t, store)
			provider, req := dryRunHarness(t)
			req.Profile.LLM.MaxEffort = config.EffortMap{"medium": "low"}
			req.SelectionModelOverride = tt.modelOverride
			req.SelectionEffortOverride = tt.effortOverride
			adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
			adapter.Queue(fakeLLMResult("selection-session", selectionJSON("harness:reviewer", "main.go"), 10, 2))
			adapter.Queue(fakeLLMResult("reviewer-session", findingsJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 20, 4))
			adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("comment", []string{"finding-1"}), 30, 6))

			result, err := dryRunForTest(ctx, Options{
				Provider:        provider,
				Adapter:         adapter,
				Store:           store,
				Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
				Now:             fixedNow,
				NewRunID:        func() string { return "run-override-" + strings.ReplaceAll(tt.name, " ", "-") },
				NewSessionRowID: sequence("session"),
				NewFindingID:    findingSequence("finding"),
				NewActionID:     actionSequence(),
				MaxConcurrency:  1,
			}, req)
			if err != nil {
				t.Fatalf("DryRun: %v", err)
			}

			requests := adapter.Requests()
			if len(requests) != 3 {
				t.Fatalf("requests len = %d, want selection/reviewer/rollup", len(requests))
			}
			for i, request := range requests {
				if request.Model != tt.wantModels[i] || request.Effort != tt.wantEfforts[i] {
					t.Fatalf("request[%d] = model:%q effort:%q, want %s/%s", i, request.Model, request.Effort, tt.wantModels[i], tt.wantEfforts[i])
				}
			}
			sessions, err := store.ListSessionsForRun(ctx, result.Run.RunID)
			if err != nil {
				t.Fatalf("ListSessionsForRun: %v", err)
			}
			if len(sessions) != 3 {
				t.Fatalf("sessions len = %d, want selection/reviewer/rollup", len(sessions))
			}
			for i, session := range sessions {
				if session.Model != tt.wantModels[i] || session.Effort == nil || *session.Effort != tt.wantEfforts[i] {
					t.Fatalf("session[%d] = model:%q effort:%v, want %s/%s", i, session.Model, session.Effort, tt.wantModels[i], tt.wantEfforts[i])
				}
			}
			data, err := os.ReadFile(result.Artifacts.AgentSourcesJSON) // #nosec G304 -- test reads artifact paths returned by the pipeline under t.TempDir.
			if err != nil {
				t.Fatalf("ReadFile(%s): %v", result.Artifacts.AgentSourcesJSON, err)
			}
			if tt.modelOverride != "" && strings.Contains(string(data), tt.modelOverride) {
				t.Fatalf("agent source artifact contains runtime override model: %s", data)
			}
			assertAgentSourcesArtifact(t, result.Artifacts.AgentSourcesJSON, "harness:reviewer")
		})
	}
}

func TestDryRunReviewerOverridesApplyOnlyToReviewers(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	req.Profile.LLM.MaxEffort = config.EffortMap{"medium": "low"}
	req.ReviewerEffortOverride = "high"
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSON("harness:reviewer", "main.go"), 10, 2))
	adapter.Queue(fakeLLMResult("reviewer-session", findingsJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 20, 4))
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("comment", []string{"finding-1"}), 30, 6))

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-reviewer-override" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}

	wantModels := []string{"claude-sonnet-5-6", "claude-sonnet-5-6", "claude-sonnet-5-6"}
	wantEfforts := []string{"low", "high", "low"}
	requests := adapter.Requests()
	for i, request := range requests {
		if request.Model != wantModels[i] || request.Effort != wantEfforts[i] {
			t.Fatalf("request[%d] = model:%q effort:%q, want %s/%s", i, request.Model, request.Effort, wantModels[i], wantEfforts[i])
		}
	}
	sessions, err := store.ListSessionsForRun(ctx, result.Run.RunID)
	if err != nil {
		t.Fatalf("ListSessionsForRun: %v", err)
	}
	for i, session := range sessions {
		if session.Model != wantModels[i] || session.Effort == nil || *session.Effort != wantEfforts[i] {
			t.Fatalf("session[%d] = model:%q effort:%v, want %s/%s", i, session.Model, session.Effort, wantModels[i], wantEfforts[i])
		}
	}
	assertReviewerRuntimeArtifact(t, result.Artifacts.AgentSourcesJSON, "harness:reviewer", reviewerRuntimeResolution{
		Mode:           "tier_floor",
		FloorTier:      "medium",
		BaselineTier:   "small",
		EffectiveTier:  "medium",
		ResolvedModel:  "claude-sonnet-5-6",
		ResolvedEffort: "high",
		ModelMapSource: config.ModelMapSourceBuiltIn,
	})
}

func TestDryRunReviewerFailureIsolation(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	writeAgent(t, req.Profile.AgentSources[0], "harness", "alpha", "alpha desc", "Review alpha.")
	writeAgent(t, req.Profile.AgentSources[0], "harness", "beta", "beta desc", "Review beta.")
	writeAgent(t, req.Profile.AgentSources[0], "harness", "gamma", "gamma desc", "Review gamma.")
	adapter := &reviewerIsolationAdapter{supportsResume: true, reviewerBarrier: newReviewerStartBarrier(3)}

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		KeepWorkbench:   true,
		NewRunID:        func() string { return "run-reviewer-isolation" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  3,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if len(result.Findings) != 2 {
		t.Fatalf("findings len = %d, want 2 successful reviewer findings", len(result.Findings))
	}
	if len(result.ReviewerFailures) != 1 || result.ReviewerFailures[0].AgentID != "harness:beta" {
		t.Fatalf("reviewer failures = %#v findings = %#v, want isolated beta failure", result.ReviewerFailures, result.Findings)
	}
	if len(result.Sessions) != 5 {
		t.Fatalf("sessions len = %d, want selection, alpha, beta retry, gamma, rollup", len(result.Sessions))
	}
	betaMeta, ok, err := llmlifecycle.ReadMetadata(lifecyclePaths(result.Artifacts), reviewerTaskID("harness:beta"))
	if err != nil || !ok {
		t.Fatalf("read beta task metadata = ok %v err %v", ok, err)
	}
	if betaMeta.Status != llmTaskStatusFailedIsolated || len(betaMeta.Attempts) != 2 {
		t.Fatalf("beta metadata = %#v, want failed_isolated with initial and retry attempts", betaMeta)
	}
	if !adapter.BetaRetrySawCleanWorkspace() {
		t.Fatalf("beta retry reused dirty reviewer workspace; want clean workspace for validation retry")
	}
	for _, attempt := range betaMeta.Attempts {
		if attempt.DecodeError == "" {
			t.Fatalf("beta attempt %#v missing decode error", attempt)
		}
		assertTaskPayloadContains(t, attempt.RawOutputPath, `"agent_id": "harness:beta"`)
	}
	for _, agentID := range []string{"harness:alpha", "harness:gamma"} {
		meta, ok, err := llmlifecycle.ReadMetadata(lifecyclePaths(result.Artifacts), reviewerTaskID(agentID))
		if err != nil || !ok {
			t.Fatalf("read %s task metadata = ok %v err %v", agentID, ok, err)
		}
		if meta.Status != llmTaskStatusSucceeded {
			t.Fatalf("%s metadata status = %q, want succeeded", agentID, meta.Status)
		}
		assertTaskPayloadContains(t, meta.ValidatedOutputPath, agentID)
	}
	if got := adapter.ReviewerStartedCount(); got != 3 {
		t.Fatalf("reviewer starts = %d, want all three reviewers to start before release", got)
	}
	for _, agentID := range []string{"harness:alpha", "harness:beta", "harness:gamma"} {
		encoded := workbench.ReviewerWorkspaceSegment(agentID)
		workspaceRoot, _ := result.Artifacts.ReviewerWorkspace(agentID, encoded)
		if _, err := os.Stat(workspaceRoot); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("reviewer workspace %s stat err = %v, want cleaned", agentID, err)
		}
		if _, err := os.Stat(filepath.Join(result.Artifacts.WorkbenchScratch, encoded)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("reviewer scratch %s stat err = %v, want cleaned", agentID, err)
		}
	}
	requests := adapter.Requests()
	if len(requests) != 6 {
		t.Fatalf("requests len = %d, want selection, three reviewers, beta retry, rollup", len(requests))
	}
	rollupPrompt := requests[len(requests)-1].Prompt
	if !strings.Contains(rollupPrompt, `"reviewer_failures"`) || !strings.Contains(rollupPrompt, `"agent_id":"harness:beta"`) {
		t.Fatalf("rollup prompt missing isolated reviewer failure context: %s", rollupPrompt)
	}
	if result.Plan.Outcome != reviewplan.OutcomeComment {
		t.Fatalf("plan outcome = %q, want comment with isolated reviewer failure", result.Plan.Outcome)
	}
	if !strings.Contains(result.Plan.RollupMarkdown, "### Reviewer Diagnostics") || !strings.Contains(result.Plan.RollupMarkdown, "harness:beta") {
		t.Fatalf("rollup markdown missing reviewer diagnostic:\n%s", result.Plan.RollupMarkdown)
	}
}

func TestDryRunReviewerProviderFailureIsolation(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	writeAgent(t, req.Profile.AgentSources[0], "harness", "alpha", "alpha desc", "Review alpha.")
	writeAgent(t, req.Profile.AgentSources[0], "harness", "beta", "beta desc", "Review beta.")
	writeAgent(t, req.Profile.AgentSources[0], "harness", "gamma", "gamma desc", "Review gamma.")
	betaErr := errors.New("provider wait failed")
	adapter := &reviewerIsolationAdapter{betaProviderErr: betaErr, reviewerBarrier: newReviewerStartBarrier(3)}

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-reviewer-provider-isolation" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  3,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if len(result.Findings) != 2 {
		t.Fatalf("findings len = %d, want 2 successful reviewer findings", len(result.Findings))
	}
	if len(result.ReviewerFailures) != 1 || result.ReviewerFailures[0].AgentID != "harness:beta" {
		t.Fatalf("reviewer failures = %#v, want isolated beta failure", result.ReviewerFailures)
	}
	betaMeta, ok, err := llmlifecycle.ReadMetadata(lifecyclePaths(result.Artifacts), reviewerTaskID("harness:beta"))
	if err != nil || !ok {
		t.Fatalf("read beta task metadata = ok %v err %v", ok, err)
	}
	if betaMeta.Status != llmTaskStatusFailedIsolated || betaMeta.ProviderSessionID != "beta-provider-session" {
		t.Fatalf("beta metadata = %#v, want isolated failure with provider session", betaMeta)
	}
	if len(betaMeta.Attempts) != 0 {
		t.Fatalf("beta attempts = %#v, want none for provider wait failure", betaMeta.Attempts)
	}
	if !strings.Contains(betaMeta.Error, "provider wait failed") {
		t.Fatalf("beta error = %q, want provider diagnostic", betaMeta.Error)
	}
	for _, agentID := range []string{"harness:alpha", "harness:gamma"} {
		meta, ok, err := llmlifecycle.ReadMetadata(lifecyclePaths(result.Artifacts), reviewerTaskID(agentID))
		if err != nil || !ok {
			t.Fatalf("read %s task metadata = ok %v err %v", agentID, ok, err)
		}
		assertTaskPayloadContains(t, meta.ValidatedOutputPath, agentID)
	}
	if got := adapter.ReviewerStartedCount(); got != 3 {
		t.Fatalf("reviewer starts = %d, want all three reviewers to start before release", got)
	}
	requests := adapter.Requests()
	if len(requests) != 5 {
		t.Fatalf("requests len = %d, want selection, three reviewers, rollup", len(requests))
	}
	rollupPrompt := requests[len(requests)-1].Prompt
	if !strings.Contains(rollupPrompt, `"reviewer_failures"`) || !strings.Contains(rollupPrompt, `"agent_id":"harness:beta"`) {
		t.Fatalf("rollup prompt missing isolated reviewer failure context: %s", rollupPrompt)
	}
	if result.Plan.Outcome != reviewplan.OutcomeComment {
		t.Fatalf("plan outcome = %q, want comment with isolated reviewer failure", result.Plan.Outcome)
	}
}

func TestLiveResumeCompletedSelectionAndReviewersRerunsOnlyRollup(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	req.SessionName = "daily"
	if err := store.UpsertNamedSession(ctx, namedSessionForRequest(req, "stored-session")); err != nil {
		t.Fatalf("UpsertNamedSession: %v", err)
	}
	run := allocateLiveRun(t, store, provider, req, "run-rollup-resume")
	firstAdapter := &llm.FakeAdapter{NameValue: "fake-llm", SupportsResumeValue: true}
	firstAdapter.Queue(fakeLLMResult("selection-session", selectionJSON("harness:reviewer", "main.go"), 10, 2))
	firstAdapter.Queue(fakeLLMResult("reviewer-session", findingsJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 20, 4))
	firstAdapter.Queue(llm.FakeResult{SessionID: "rollup-retry-session", WaitErr: errors.New("rollup provider failed")})
	findingID := func() (review.FindingID, error) { return review.FindingID("finding-1"), nil }

	_, err := liveForTest(ctx, Options{
		Provider:        provider,
		Adapter:         firstAdapter,
		Store:           store,
		NamedSessions:   store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingID,
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req, run)
	if err == nil || !errors.Is(err, errLLMTaskFailedBlocking) {
		t.Fatalf("first Live error = %v, want blocking rollup failure", err)
	}
	stored, err := store.GetRun(ctx, run.RunID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if stored.Outcome != nil {
		t.Fatalf("run outcome = %#v, want pipeline to leave live outcome ownership to reviewrun", stored.Outcome)
	}
	selectionMeta, ok, err := llmlifecycle.ReadMetadata(lifecyclePaths(ArtifactPathsFromDir(run.ArtifactPath)), orchestratorSelectionStage)
	if err != nil || !ok || selectionMeta.Status != llmTaskStatusSucceeded {
		t.Fatalf("selection metadata = %#v ok %v err %v, want succeeded", selectionMeta, ok, err)
	}
	reviewerMeta, ok, err := llmlifecycle.ReadMetadata(lifecyclePaths(ArtifactPathsFromDir(run.ArtifactPath)), reviewerTaskID("harness:reviewer"))
	if err != nil || !ok || reviewerMeta.Status != llmTaskStatusSucceeded {
		t.Fatalf("reviewer metadata = %#v ok %v err %v, want succeeded", reviewerMeta, ok, err)
	}
	rollupMeta, ok, err := llmlifecycle.ReadMetadata(lifecyclePaths(ArtifactPathsFromDir(run.ArtifactPath)), orchestratorRollupStage)
	if err != nil || !ok || rollupMeta.Status != llmTaskStatusFailedBlocking {
		t.Fatalf("rollup metadata = %#v ok %v err %v, want failed_blocking", rollupMeta, ok, err)
	}

	secondAdapter := &llm.FakeAdapter{NameValue: "fake-llm", SupportsResumeValue: true}
	secondAdapter.Queue(fakeLLMResult("rollup-fixed-session", rollupJSON("comment", []string{"finding-1"}), 30, 6))
	result, err := liveForTest(ctx, Options{
		Provider:        provider,
		Adapter:         secondAdapter,
		Store:           store,
		NamedSessions:   store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewSessionRowID: sequence("resume-session"),
		NewFindingID:    findingID,
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req, run)
	if err != nil {
		t.Fatalf("second Live: %v", err)
	}
	if len(secondAdapter.Requests()) != 0 {
		t.Fatalf("second adapter starts = %#v, want no fresh selection/reviewer/rollup start", secondAdapter.Requests())
	}
	resumes := secondAdapter.Resumes()
	if len(resumes) != 1 || resumes[0].SessionID != "rollup-retry-session" {
		t.Fatalf("second adapter resumes = %#v, want only failed rollup retry session", resumes)
	}
	if len(result.Findings) != 1 || result.Findings[0].ID != "finding-1" {
		t.Fatalf("result findings = %#v, want loaded reviewer finding", result.Findings)
	}
	if result.Rollup.ReviewEvent != review.ReviewEventComment {
		t.Fatalf("rollup = %#v, want rerun rollup result", result.Rollup)
	}
	if len(result.PlannedActions) == 0 {
		t.Fatal("planned actions len = 0, want resumed pipeline to synthesize actions")
	}
}

// A rollup that omits schema_version and proposes request_changes for a major
// finding under major_event: comment failed the whole run before this test
// existed: the first attempt reported only the missing version, and the retry,
// the last attempt, then hit the event conflict. Nothing was posted.
func TestLiveMajorFindingUnderCommentPolicyPostsCommentForConflictingRollup(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	req.MajorRequestChanges = false
	run := allocateLiveRun(t, store, provider, req, "run-major-comment-policy")
	adapter := &llm.FakeAdapter{NameValue: "fake-llm", SupportsResumeValue: true}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSON("harness:reviewer", "main.go"), 10, 2))
	adapter.Queue(fakeLLMResult("reviewer-session", findingsJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 20, 4))
	adapter.Queue(fakeLLMResult("rollup-session", `{"review_event":"request_changes","review_event_rationale":"major finding","dedupe_log":[],"ordered_findings":["finding-1"]}`, 30, 6))

	result, err := liveForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		NamedSessions:   store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewSessionRowID: sequence("session"),
		NewFindingID:    func() (review.FindingID, error) { return review.FindingID("finding-1"), nil },
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req, run)
	if err != nil {
		t.Fatalf("Live: %v", err)
	}
	if calls := len(adapter.Requests()) + len(adapter.Resumes()); calls != 3 {
		t.Fatalf("adapter calls = %d, want selection, reviewer and one rollup attempt", calls)
	}
	assertSubmittedReview(t, result, review.ReviewEventComment, "Fix this")
	if strings.Contains(result.Plan.RollupMarkdown, rollupFallbackNoteMarker) {
		t.Fatalf("valid rollup rendered the fallback note:\n%s", result.Plan.RollupMarkdown)
	}
}

// Rollup output that stays invalid after the retry must not cost the run its
// findings, and it must never turn a blocking or major finding into an approval.
func TestLiveInvalidRollupAfterRetryStillPostsEveryFinding(t *testing.T) {
	for _, tc := range []struct {
		name           string
		severity       string
		requestChanges bool
		want           review.ReviewEvent
	}{
		{"major under comment policy", "major", false, review.ReviewEventComment},
		{"major under request_changes policy", "major", true, review.ReviewEventRequestChanges},
		{"blocking", "blocking", false, review.ReviewEventRequestChanges},
		{"minor", "minor", false, review.ReviewEventApprove},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := openPipelineStore(t)
			defer closeStore(t, store)
			provider, req := dryRunHarness(t)
			req.MajorRequestChanges = tc.requestChanges
			run := allocateLiveRun(t, store, provider, req, "run-invalid-rollup")
			adapter := &llm.FakeAdapter{NameValue: "fake-llm", SupportsResumeValue: true}
			adapter.Queue(fakeLLMResult("selection-session", selectionJSON("harness:reviewer", "main.go"), 10, 2))
			adapter.Queue(fakeLLMResult("reviewer-session", findingsJSON("harness:reviewer", "main.go", tc.severity, 2, "Fix this"), 20, 4))
			adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("comment", []string{"missing-finding"}), 30, 6))
			adapter.Queue(fakeLLMResult("rollup-retry-session", rollupJSON("comment", []string{"missing-finding"}), 30, 6))
			var warnings bytes.Buffer

			result, err := liveForTest(ctx, Options{
				Provider:        provider,
				Adapter:         adapter,
				Store:           store,
				NamedSessions:   store,
				Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
				Now:             fixedNow,
				NewSessionRowID: sequence("session"),
				NewFindingID:    func() (review.FindingID, error) { return review.FindingID("finding-1"), nil },
				NewActionID:     actionSequence(),
				MaxConcurrency:  1,
				Warnings:        &warnings,
			}, req, run)
			if err != nil {
				t.Fatalf("Live: %v", err)
			}
			assertSubmittedReview(t, result, tc.want, "Fix this")
			if !result.Rollup.Fallback || !strings.Contains(result.Plan.RollupMarkdown, rollupFallbackNoteMarker) {
				t.Fatalf("rollup = %#v, body:\n%s\nwant the fallback rollup and its note", result.Rollup, result.Plan.RollupMarkdown)
			}
			if !strings.Contains(warnings.String(), "rollup output stayed invalid") {
				t.Fatalf("warnings = %q, want the fallback warning", warnings.String())
			}
			meta, ok, err := llmlifecycle.ReadMetadata(lifecyclePaths(ArtifactPathsFromDir(run.ArtifactPath)), orchestratorRollupStage)
			if err != nil || !ok || meta.Status != llmTaskStatusFailedBlocking || len(meta.Attempts) != 2 {
				t.Fatalf("rollup metadata = %#v ok %v err %v, want the failed attempts kept for diagnosis", meta, ok, err)
			}
		})
	}
}

func TestFallbackRollupKeepsEveryFindingMostSevereFirst(t *testing.T) {
	got := fallbackRollup([]review.Finding{
		{ID: "nit", Severity: review.SeverityNits},
		{ID: "major-1", Severity: review.SeverityMajor},
		{ID: "blocking", Severity: review.SeverityBlocking},
		{ID: "minor", Severity: review.SeverityMinor},
		{ID: "major-2", Severity: review.SeverityMajor},
	})
	want := []review.FindingID{"blocking", "major-1", "major-2", "minor", "nit"}
	if !reflect.DeepEqual(got.OrderedFindings, want) || !got.Fallback || got.ReviewEvent != "" || len(got.DedupeLog) != 0 {
		t.Fatalf("fallbackRollup = %#v, want ordered %v with no proposed event and no dedupe", got, want)
	}
}

const rollupFallbackNoteMarker = "duplicate findings were not merged"

func assertSubmittedReview(t *testing.T, result Result, wantEvent review.ReviewEvent, wantBody string) {
	t.Helper()
	var submit *reviewplan.SubmitReviewPayload
	for _, action := range result.Plan.Actions {
		if action.Kind == reviewplan.ActionKindSubmitReview {
			submit = action.SubmitReview
		}
	}
	if submit == nil {
		t.Fatalf("plan actions = %#v, want a submit-review action", result.Plan.Actions)
	}
	if submit.Event != wantEvent {
		t.Fatalf("submitted event = %q, want %q", submit.Event, wantEvent)
	}
	if !strings.Contains(submit.Body, wantBody) {
		t.Fatalf("submitted body omits finding %q:\n%s", wantBody, submit.Body)
	}
}

func TestRunStructuredTaskRejectsAdapterMismatchBeforeRetry(t *testing.T) {
	ctx := context.Background()
	artifacts := ArtifactPathsFromDir(t.TempDir())
	spec := llmTaskSpec{
		runID:            "run-adapter-mismatch",
		taskID:           orchestratorRollupStage,
		phase:            "rollup",
		inputFingerprint: "fingerprint",
		artifacts:        artifacts,
		role:             ledger.SessionRoleOrchestrator,
		model:            "model",
		effort:           "medium",
		prompt:           "prompt",
	}
	meta := llmlifecycle.Metadata{
		SchemaVersion:     llmlifecycle.SchemaVersion,
		TaskID:            spec.taskID,
		Phase:             spec.phase,
		InputFingerprint:  spec.inputFingerprint,
		Adapter:           "old-llm",
		Status:            llmTaskStatusFailedBlocking,
		SessionRowID:      "session-row",
		ProviderSessionID: "old-provider-session",
	}
	if err := llmlifecycle.WriteMetadata(lifecyclePaths(artifacts), meta); err != nil {
		t.Fatalf("WriteMetadata: %v", err)
	}
	adapter := &llm.FakeAdapter{NameValue: "new-llm", SupportsResumeValue: true}
	adapter.Queue(fakeLLMResult("new-session", `"ok"`, 1, 1))

	_, _, _, err := runStructuredTask[string](ctx, Options{Adapter: adapter}, spec, func(data []byte) (string, error) {
		return string(data), nil
	})
	if err == nil || !strings.Contains(err.Error(), `adapter = "old-llm", want "new-llm"`) {
		t.Fatalf("runStructuredTask error = %v, want adapter mismatch", err)
	}
	if len(adapter.Requests()) != 0 || len(adapter.Resumes()) != 0 {
		t.Fatalf("adapter invoked despite mismatch: starts=%#v resumes=%#v", adapter.Requests(), adapter.Resumes())
	}
}

func TestRunStructuredTaskRejectsEqualCountSymlinkDigestChangeOnResume(t *testing.T) {
	ctx := context.Background()
	artifacts := ArtifactPathsFromDir(t.TempDir())
	adapter := &llm.FakeAdapter{NameValue: "fake-llm", SupportsResumeValue: true}
	adapter.Queue(fakeLLMResult("reviewer-session", `{"ok":true}`, 1, 1))
	taskID := reviewerTaskID("harness:reviewer")
	move := relocationMove{OldPath: "old.go", Path: "new.go", BlobOID: strings.Repeat("a", 40), Mode: "100644"}
	fingerprint := func(manifestDigest, symlinkDigest string) string {
		state := relocationReviewState{
			Manifest: relocationManifest{Digest: manifestDigest, Moves: []relocationMove{move}},
			Symlinks: symlinkmetadata.Artifact{Digest: symlinkDigest},
		}
		assignment := state.assignment("harness:reviewer", []string{"new.go"})
		if assignment.MoveCount != 1 {
			t.Fatalf("assignment move count = %d, want 1", assignment.MoveCount)
		}
		dependencies := []string{
			"relocation-manifest=" + assignment.ManifestDigest,
			"relocation-assignment=" + assignment.AssignmentDigest,
			"symlink-metadata=" + assignment.SymlinkMetadataDigest,
			"symlink-contract=" + symlinkInspectionContractVersion,
			"context-contract=" + reviewerContextContractVersion,
		}
		return llmlifecycle.Fingerprint(adapter.Name(), taskID, "reviewer", "model", "medium", "same reviewer prompt", dependencies)
	}
	manifestDigest := strings.Repeat("b", 64)
	firstFingerprint := fingerprint(manifestDigest, strings.Repeat("d", 64))
	secondFingerprint := fingerprint(manifestDigest, strings.Repeat("e", 64))
	if firstFingerprint == secondFingerprint {
		t.Fatal("equal-count symlink metadata digest change did not change the task fingerprint")
	}
	spec := llmTaskSpec{
		taskID: taskID, phase: "reviewer", allowNoRunCache: true,
		inputFingerprint: firstFingerprint, artifacts: artifacts, role: ledger.SessionRoleReviewer,
		model: "model", effort: "medium", prompt: "same reviewer prompt",
	}
	if _, _, _, err := runStructuredTask[string](ctx, Options{Adapter: adapter}, spec, func(data []byte) (string, error) {
		return string(data), nil
	}); err != nil {
		t.Fatalf("first runStructuredTask: %v", err)
	}
	meta, ok, err := llmlifecycle.ReadMetadata(lifecyclePaths(artifacts), taskID)
	if err != nil || !ok {
		t.Fatalf("reviewer metadata = %#v ok %t err %v", meta, ok, err)
	}
	if meta.SchemaVersion != llmlifecycle.SchemaVersion {
		t.Fatalf("reviewer task schema = %d, want %d", meta.SchemaVersion, llmlifecycle.SchemaVersion)
	}

	spec.inputFingerprint = secondFingerprint
	_, _, _, err = runStructuredTask[string](ctx, Options{Adapter: adapter}, spec, func(data []byte) (string, error) {
		return string(data), nil
	})
	if err == nil || !strings.Contains(err.Error(), "input fingerprint changed") {
		t.Fatalf("equal-count symlink metadata resume error = %v, want stale fingerprint rejection", err)
	}
	if len(adapter.Requests()) != 1 || len(adapter.Resumes()) != 0 {
		t.Fatalf("adapter calls after stale resume = starts %#v resumes %#v, want only the first start", adapter.Requests(), adapter.Resumes())
	}
}

func TestRunStructuredTaskStartsDurableOrchestratorAndResumesExactSession(t *testing.T) {
	ctx := context.Background()
	adapter := &llm.FakeAdapter{NameValue: "fake-llm", SupportsResumeValue: true}
	adapter.Queue(fakeLLMResult("rollup-session", `{"ok":true}`, 1, 1))
	adapter.Queue(fakeLLMResult("continued-session", `{"ok":true}`, 1, 1))
	opts := Options{Adapter: adapter, Now: fixedNow, NewSessionRowID: sequence("session")}
	first := llmTaskSpec{
		taskID: "orchestrator-rollup-first", phase: "rollup", allowNoRunCache: true,
		inputFingerprint: "first", artifacts: ArtifactPathsFromDir(t.TempDir()), role: ledger.SessionRoleOrchestrator,
		model: "model", effort: "medium", prompt: "prompt",
	}

	_, firstSession, _, err := runStructuredTask(ctx, opts, first, func(data []byte) (bool, error) { return len(data) > 0, nil })
	if err != nil {
		t.Fatalf("first runStructuredTask: %v", err)
	}
	requests := adapter.Requests()
	if len(requests) != 1 || !requests[0].DurableSession {
		t.Fatalf("fresh orchestrator requests = %#v, want durable start", requests)
	}
	second := first
	second.taskID = "orchestrator-rollup-second"
	second.inputFingerprint = "second"
	second.artifacts = ArtifactPathsFromDir(t.TempDir())
	second.resumeSessionID = firstSession.ProviderReportedSessionID
	if _, _, _, err := runStructuredTask(ctx, opts, second, func(data []byte) (bool, error) { return len(data) > 0, nil }); err != nil {
		t.Fatalf("second runStructuredTask: %v", err)
	}
	resumes := adapter.Resumes()
	if len(resumes) != 1 || resumes[0].SessionID != "rollup-session" {
		t.Fatalf("orchestrator resumes = %#v, want exact rollup-session", resumes)
	}
}

func TestRunStructuredTaskRejectsDependencyTaskIDMismatchBeforeRetry(t *testing.T) {
	ctx := context.Background()
	artifacts := ArtifactPathsFromDir(t.TempDir())
	spec := llmTaskSpec{
		runID:             "run-dependency-mismatch",
		taskID:            orchestratorSelectionStage,
		phase:             "selection",
		dependencyTaskIDs: []string{dossierSummaryTaskID},
		inputFingerprint:  "fingerprint",
		artifacts:         artifacts,
		role:              ledger.SessionRoleOrchestrator,
		model:             "model",
		effort:            "medium",
		prompt:            "prompt",
	}
	meta := llmlifecycle.Metadata{
		SchemaVersion:     llmlifecycle.SchemaVersion,
		TaskID:            spec.taskID,
		Phase:             spec.phase,
		DependencyTaskIDs: nil,
		InputFingerprint:  spec.inputFingerprint,
		Adapter:           "fake-llm",
		Status:            llmTaskStatusFailedBlocking,
		SessionRowID:      "session-row",
		ProviderSessionID: "provider-session",
	}
	if err := llmlifecycle.WriteMetadata(lifecyclePaths(artifacts), meta); err != nil {
		t.Fatalf("WriteMetadata: %v", err)
	}
	adapter := &llm.FakeAdapter{NameValue: "fake-llm", SupportsResumeValue: true}
	adapter.Queue(fakeLLMResult("new-session", `"ok"`, 1, 1))

	_, _, _, err := runStructuredTask[string](ctx, Options{Adapter: adapter}, spec, func(data []byte) (string, error) {
		return string(data), nil
	})
	if err == nil || !strings.Contains(err.Error(), "dependency task ids") {
		t.Fatalf("runStructuredTask error = %v, want dependency task id mismatch", err)
	}
	if len(adapter.Requests()) != 0 || len(adapter.Resumes()) != 0 {
		t.Fatalf("adapter invoked despite dependency mismatch: starts=%#v resumes=%#v", adapter.Requests(), adapter.Resumes())
	}
}

func TestRunStructuredTaskReviewerStartFailureIsBlocking(t *testing.T) {
	ctx := context.Background()
	artifacts := ArtifactPathsFromDir(t.TempDir())
	startErr := errors.New("auth failed")
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(llm.FakeResult{StartErr: startErr})
	spec := llmTaskSpec{
		runID:            "run-reviewer-start-failure",
		taskID:           reviewerTaskID("harness:beta"),
		phase:            "reviewer",
		inputFingerprint: "fingerprint",
		artifacts:        artifacts,
		role:             ledger.SessionRoleReviewer,
		model:            "model",
		effort:           "medium",
		prompt:           "prompt",
		llmFailureStatus: llmTaskStatusFailedIsolated,
	}

	_, _, _, err := runStructuredTask[string](ctx, Options{Adapter: adapter}, spec, func(data []byte) (string, error) {
		return string(data), nil
	})
	if !errors.Is(err, startErr) || !errors.Is(err, errLLMTaskFailedBlocking) {
		t.Fatalf("runStructuredTask error = %v, want blocking start error wrapping %v", err, startErr)
	}
	meta, ok, readErr := llmlifecycle.ReadMetadata(lifecyclePaths(artifacts), spec.taskID)
	if readErr != nil || !ok {
		t.Fatalf("read task metadata = ok %v err %v", ok, readErr)
	}
	if meta.Status != llmTaskStatusFailedBlocking || meta.ProviderSessionID != "" {
		t.Fatalf("metadata = %#v, want failed_blocking without provider session", meta)
	}
}

func TestRunStructuredTaskReportsProgressOnExecution(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	artifacts := ArtifactPathsFromDir(t.TempDir())
	layout := statepaths.NewLayout(t.TempDir(), t.TempDir())
	allocatePipelineRun(t, store, layout, "run-progress", ledger.PostModeDryRun, fixedNow())
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("task-session", `"ok"`, 5, 3))
	progress := &fakeTaskProgress{}
	spec := llmTaskSpec{
		runID:            "run-progress",
		taskID:           orchestratorRollupStage,
		phase:            "rollup",
		inputFingerprint: "fingerprint",
		artifacts:        artifacts,
		role:             ledger.SessionRoleOrchestrator,
		model:            "gpt-5.5",
		effort:           "high",
		logPath:          filepath.Join(t.TempDir(), "rollup.jsonl"),
		prompt:           "prompt",
	}

	value, _, _, err := runStructuredTask[string](ctx, Options{
		Adapter:         adapter,
		Store:           store,
		TaskProgress:    progress,
		Now:             fixedNow,
		NewSessionRowID: sequence("session"),
	}, spec, func(data []byte) (string, error) {
		return string(data), nil
	})
	if err != nil {
		t.Fatalf("runStructuredTask: %v", err)
	}
	if value != `"ok"` {
		t.Fatalf("value = %q, want ok payload", value)
	}
	if len(progress.starts) != 1 || len(progress.ends) != 1 {
		t.Fatalf("progress starts=%d ends=%d, want 1/1", len(progress.starts), len(progress.ends))
	}
	if progress.starts[0].TaskID != orchestratorRollupStage || progress.starts[0].Phase != "rollup" || progress.starts[0].Source != "execute" {
		t.Fatalf("start = %#v, want rollup execute event", progress.starts[0])
	}
	if progress.starts[0].Model != spec.model || progress.starts[0].Effort != spec.effort || progress.starts[0].LogPath != spec.logPath {
		t.Fatalf("start fields = %#v, want model/effort/logPath from spec", progress.starts[0])
	}
	if progress.ends[0].result.Status != string(llmTaskStatusSucceeded) || progress.ends[0].result.ProviderSessionID != "task-session" || progress.ends[0].result.Cached {
		t.Fatalf("end result = %#v, want succeeded uncached task-session", progress.ends[0].result)
	}
}

func assertTaskPayloadContains(t *testing.T, path, want string) {
	t.Helper()
	if strings.TrimSpace(path) == "" {
		t.Fatalf("task payload path is empty, want file containing %q", want)
	}
	data, err := os.ReadFile(path) // #nosec G304 -- test reads artifact paths produced by the pipeline under t.TempDir.
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", path, err)
	}
	if !strings.Contains(string(data), want) {
		t.Fatalf("task payload %s = %s, want %q", path, data, want)
	}
}

type fakeTaskProgress struct {
	mu     sync.Mutex
	starts []LLMTaskProgressEvent
	ends   []fakeTaskProgressEnd
	loads  []fakeTaskProgressLoad
}

type fakeTaskProgressSpan struct {
	parent *fakeTaskProgress
	event  LLMTaskProgressEvent
}

type fakeTaskProgressEnd struct {
	event  LLMTaskProgressEvent
	err    error
	result LLMTaskProgressResult
}

type fakeTaskProgressLoad struct {
	event  LLMTaskProgressEvent
	result LLMTaskProgressResult
}

func (f *fakeTaskProgress) StartLLMTask(event LLMTaskProgressEvent) LLMTaskProgressSpan {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts = append(f.starts, event)
	return fakeTaskProgressSpan{parent: f, event: event}
}

func (f *fakeTaskProgress) LoadLLMTask(event LLMTaskProgressEvent, result LLMTaskProgressResult) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loads = append(f.loads, fakeTaskProgressLoad{event: event, result: result})
}

func (s fakeTaskProgressSpan) End(err error, result LLMTaskProgressResult) {
	s.parent.mu.Lock()
	defer s.parent.mu.Unlock()
	s.parent.ends = append(s.parent.ends, fakeTaskProgressEnd{event: s.event, err: err, result: result})
}

func TestDryRunReviewerModelTierOverrideAppliesOnlyToReviewers(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	req.Profile.LLM.ModelMap = config.ModelMap{"large": "profile-large-model"}
	req.Profile.LLM.MaxEffort = config.EffortMap{"large": "low"}
	req.ReviewerModelTierOverride = "large"
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSON("harness:reviewer", "main.go"), 10, 2))
	adapter.Queue(fakeLLMResult("reviewer-session", findingsJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 20, 4))
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("comment", []string{"finding-1"}), 30, 6))

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-reviewer-tier-override" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}

	wantModels := []string{"claude-sonnet-5-6", "profile-large-model", "claude-sonnet-5-6"}
	wantEfforts := []string{"medium", "low", "medium"}
	for i, request := range adapter.Requests() {
		if request.Model != wantModels[i] || request.Effort != wantEfforts[i] {
			t.Fatalf("request[%d] = model:%q effort:%q, want %s/%s", i, request.Model, request.Effort, wantModels[i], wantEfforts[i])
		}
	}
	assertReviewerRuntimeArtifact(t, result.Artifacts.AgentSourcesJSON, "harness:reviewer", reviewerRuntimeResolution{
		Mode:           "tier_floor",
		FloorTier:      "medium",
		BaselineTier:   "large",
		EffectiveTier:  "large",
		ResolvedModel:  "profile-large-model",
		ResolvedEffort: "low",
		ModelMapSource: config.ModelMapSourceConfig,
	})
}

func TestDryRunAgentModelIDBypassesModelMapForReviewer(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	writeAgentModelID(t, req.Profile.AgentSources[0], "harness", "reviewer", "agent-provider-model")
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSON("harness:reviewer", "main.go"), 10, 2))
	adapter.Queue(fakeLLMResult("reviewer-session", findingsJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 20, 4))
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("comment", []string{"finding-1"}), 30, 6))

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-model-id" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}

	requests := adapter.Requests()
	if len(requests) != 3 {
		t.Fatalf("requests len = %d, want selection/reviewer/rollup", len(requests))
	}
	wantModels := []string{"claude-sonnet-5-6", "agent-provider-model", "claude-sonnet-5-6"}
	for i, request := range requests {
		if request.Model != wantModels[i] || request.Effort != "medium" {
			t.Fatalf("request[%d] = model:%q effort:%q, want %s/medium", i, request.Model, request.Effort, wantModels[i])
		}
	}
	sessions, err := store.ListSessionsForRun(ctx, result.Run.RunID)
	if err != nil {
		t.Fatalf("ListSessionsForRun: %v", err)
	}
	for i, session := range sessions {
		if session.Model != wantModels[i] {
			t.Fatalf("session[%d].Model = %q, want %q", i, session.Model, wantModels[i])
		}
	}
	assertReviewerRuntimeArtifact(t, result.Artifacts.AgentSourcesJSON, "harness:reviewer", reviewerRuntimeResolution{
		Mode:           "exact_model",
		ResolvedModel:  "agent-provider-model",
		ResolvedEffort: "medium",
	})
}

func TestDryRunReviewerBaselineDoesNotAffectAgentModelID(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	writeAgentModelID(t, req.Profile.AgentSources[0], "harness", "reviewer", "agent-provider-model")
	req.Profile.LLM.ReviewerModelTier = config.ModelTierLarge
	req.Profile.LLM.ModelMap = config.ModelMap{"large": "profile-large-model"}
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSON("harness:reviewer", "main.go"), 10, 2))
	adapter.Queue(fakeLLMResult("reviewer-session", findingsJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 20, 4))
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("comment", []string{"finding-1"}), 30, 6))

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-model-id-baseline" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}

	wantModels := []string{"claude-sonnet-5-6", "agent-provider-model", "claude-sonnet-5-6"}
	for i, request := range adapter.Requests() {
		if request.Model != wantModels[i] {
			t.Fatalf("request[%d].Model = %q, want %q", i, request.Model, wantModels[i])
		}
	}
	assertReviewerRuntimeArtifact(t, result.Artifacts.AgentSourcesJSON, "harness:reviewer", reviewerRuntimeResolution{
		Mode:           "exact_model",
		ResolvedModel:  "agent-provider-model",
		ResolvedEffort: "medium",
	})
}

func TestDryRunReviewerFloorsResolveIndependentlyPerAgent(t *testing.T) {
	provider, req := dryRunHarness(t)
	_ = provider
	writeAgentWithModelTier(t, req.Profile.AgentSources[0], "harness", "senior", "large")
	catalog, err := agents.Load(context.Background(), agents.LoadOptions{
		ProfileDirs: req.Profile.AgentSources,
	})
	if err != nil {
		t.Fatalf("agents.Load: %v", err)
	}
	got := reviewerRuntimeArtifact(req, catalog, llm.Selection{
		SelectedAgents: []llm.SelectedAgent{
			{AgentID: "harness:reviewer", Files: []string{"main.go"}},
			{AgentID: "harness:senior", Files: []string{"main.go"}},
		},
	}, "", false, false)
	if got == nil {
		t.Fatal("reviewerRuntimeArtifact = nil, want selected reviewer runtime metadata")
	}
	if runtime := got["harness:reviewer"]; runtime != (reviewerRuntimeResolution{
		Mode:           "tier_floor",
		FloorTier:      "medium",
		BaselineTier:   "small",
		EffectiveTier:  "medium",
		ResolvedModel:  "claude-sonnet-5-6",
		ResolvedEffort: "medium",
		ModelMapSource: config.ModelMapSourceBuiltIn,
	}) {
		t.Fatalf("reviewer runtime = %#v", runtime)
	}
	if runtime := got["harness:senior"]; runtime != (reviewerRuntimeResolution{
		Mode:           "tier_floor",
		FloorTier:      "large",
		BaselineTier:   "small",
		EffectiveTier:  "large",
		ResolvedModel:  "claude-opus-5-6",
		ResolvedEffort: "medium",
		ModelMapSource: config.ModelMapSourceBuiltIn,
	}) {
		t.Fatalf("senior runtime = %#v", runtime)
	}
}

func TestDryRunReviewerModelOverrideBypassesAgentModelID(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	writeAgentModelID(t, req.Profile.AgentSources[0], "harness", "reviewer", "agent-provider-model")
	req.ReviewerModelOverride = "override-model"
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSON("harness:reviewer", "main.go"), 10, 2))
	adapter.Queue(fakeLLMResult("reviewer-session", findingsJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 20, 4))
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("comment", []string{"finding-1"}), 30, 6))

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-model-id-override" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}

	wantModels := []string{"claude-sonnet-5-6", "override-model", "claude-sonnet-5-6"}
	for i, request := range adapter.Requests() {
		if request.Model != wantModels[i] || request.Effort != "medium" {
			t.Fatalf("request[%d] = model:%q effort:%q, want %s/medium", i, request.Model, request.Effort, wantModels[i])
		}
	}
	assertReviewerRuntimeArtifact(t, result.Artifacts.AgentSourcesJSON, "harness:reviewer", reviewerRuntimeResolution{
		Mode:           "override",
		ResolvedModel:  "override-model",
		ResolvedEffort: "medium",
	})
}

func TestDryRunReviewerModelAndEffortOverridesBypassMaxEffortProvenance(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	req.Profile.LLM.MaxEffort = config.EffortMap{"medium": "low"}
	req.ReviewerModelOverride = "override-model"
	req.ReviewerEffortOverride = "high"
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSON("harness:reviewer", "main.go"), 10, 2))
	adapter.Queue(fakeLLMResult("reviewer-session", findingsJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 20, 4))
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("comment", []string{"finding-1"}), 30, 6))

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-reviewer-model-effort-override" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}

	requests := adapter.Requests()
	if len(requests) != 3 {
		t.Fatalf("requests len = %d, want selection/reviewer/rollup", len(requests))
	}
	if request := requests[1]; request.Model != "override-model" || request.Effort != "high" {
		t.Fatalf("reviewer request = model:%q effort:%q, want override-model/high", request.Model, request.Effort)
	}

	sessions, err := store.ListSessionsForRun(ctx, result.Run.RunID)
	if err != nil {
		t.Fatalf("ListSessionsForRun: %v", err)
	}
	reviewerSession, ok := sessionWithProviderID(sessions, "reviewer-session")
	if !ok {
		t.Fatalf("sessions = %#v, want reviewer-session", sessions)
	}
	if reviewerSession.Model != "override-model" || reviewerSession.Effort == nil || *reviewerSession.Effort != "high" {
		t.Fatalf("reviewer session = model:%q effort:%v, want override-model/high", reviewerSession.Model, reviewerSession.Effort)
	}

	assertReviewerRuntimeArtifact(t, result.Artifacts.AgentSourcesJSON, "harness:reviewer", reviewerRuntimeResolution{
		Mode:           "override",
		ResolvedModel:  "override-model",
		ResolvedEffort: "high",
	})
}

func TestDryRunFastAppliesOnlyToReviewerAndRecordsArtifact(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	req.ReviewerModelOverride = "claude-fable-5-2"
	req.ReviewerFast = true
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSON("harness:reviewer", "main.go"), 10, 2))
	reviewerResult := fakeLLMResult("reviewer-session", findingsJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 20, 4)
	reviewerResult.Response.Usage.Speed = "standard"
	adapter.Queue(reviewerResult)
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("comment", []string{"finding-1"}), 30, 6))

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-fast" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	requests := adapter.Requests()
	if len(requests) != 3 || requests[0].Fast || !requests[1].Fast || requests[2].Fast {
		t.Fatalf("requests = %#v, want fast only on reviewer", requests)
	}
	assertReviewerRuntimeArtifact(t, result.Artifacts.AgentSourcesJSON, "harness:reviewer", reviewerRuntimeResolution{
		Mode:           "override",
		ResolvedModel:  "claude-fable-5-2",
		ResolvedEffort: "medium",
		Fast:           true,
		FastIgnored:    false,
		FastDelivered:  "standard",
	})
}

func TestReviewerFastDeliveryDegradesConservatively(t *testing.T) {
	session := func(speed string) sessionDraft {
		return sessionDraft{Response: llm.Response{Usage: llm.Usage{Speed: speed}}}
	}
	for _, tt := range []struct {
		name      string
		requested bool
		sessions  []sessionDraft
		want      string
	}{
		{name: "not requested", sessions: []sessionDraft{session("fast")}, want: ""},
		{name: "all fast", requested: true, sessions: []sessionDraft{session("fast"), session("fast")}, want: "fast"},
		{name: "standard wins", requested: true, sessions: []sessionDraft{session("fast"), session("standard")}, want: "standard"},
		{name: "absent speed does not degrade", requested: true, sessions: []sessionDraft{session("fast"), session("")}, want: "fast"},
		{name: "unrecognized speed degrades fast", requested: true, sessions: []sessionDraft{session("fast"), session("mixed")}, want: "unknown"},
		{name: "standard still wins after unrecognized", requested: true, sessions: []sessionDraft{session("mixed"), session("standard")}, want: "standard"},
		{name: "only absent speeds", requested: true, sessions: []sessionDraft{session(""), session("")}, want: "unknown"},
		{name: "no sessions", requested: true, want: "unknown"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := reviewerFastDelivery(tt.requested, tt.sessions); got != tt.want {
				t.Fatalf("reviewerFastDelivery = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDryRunFastFallsBackForUnsupportedModel(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	req.ReviewerFast = true
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSON("harness:reviewer", "main.go"), 10, 2))
	adapter.Queue(fakeLLMResult("reviewer-session", findingsJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 20, 4))
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("comment", []string{"finding-1"}), 30, 6))
	var warnings bytes.Buffer

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Warnings:        &warnings,
		Now:             fixedNow,
		KeepWorkbench:   true,
		NewRunID:        func() string { return "run-fast-unsupported" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	wantWarning := "warning: fast mode is unsupported for anthropic/subscription/claude_cli model claude-sonnet-5-6; continuing at normal speed\n"
	if warnings.String() != wantWarning {
		t.Fatalf("warnings = %q, want %q", warnings.String(), wantWarning)
	}
	requests := adapter.Requests()
	if len(requests) != 3 || requests[0].Fast || requests[1].Fast || requests[2].Fast {
		t.Fatalf("requests = %#v, want normal-speed fallback", requests)
	}
	assertReviewerRuntimeArtifact(t, result.Artifacts.AgentSourcesJSON, "harness:reviewer", reviewerRuntimeResolution{
		Mode:           "tier_floor",
		FloorTier:      "medium",
		BaselineTier:   "small",
		EffectiveTier:  "medium",
		ResolvedModel:  "claude-sonnet-5-6",
		ResolvedEffort: "medium",
		ModelMapSource: config.ModelMapSourceBuiltIn,
		Fast:           true,
		FastIgnored:    true,
		FastDelivered:  "unknown",
	})
	meta, ok, err := llmlifecycle.ReadMetadata(lifecyclePaths(result.Artifacts), reviewerTaskID("harness:reviewer"))
	if err != nil || !ok {
		t.Fatalf("reviewer metadata = %#v ok %t err %v", meta, ok, err)
	}
	agent := result.Catalog.Agents[0]
	selected := result.Selection.SelectedAgents[0]
	var manifest relocationManifest
	if err := readJSONFile(result.Artifacts.RelocationsJSON, &manifest); err != nil {
		t.Fatalf("read relocation manifest: %v", err)
	}
	var symlinks symlinkmetadata.Artifact
	if err := readJSONFile(result.Artifacts.SymlinkMetadataJSON, &symlinks); err != nil {
		t.Fatalf("read symlink metadata: %v", err)
	}
	assignment := (relocationReviewState{Manifest: manifest, Symlinks: symlinks}).assignment(agent.ID, []string{"main.go"})
	prompt, promptDeps, err := buildReviewerPromptWithRelocationAssignment(result.Artifacts, result.PR, selected, agent, []string{"main.go"}, nil, assignment)
	if err != nil {
		t.Fatalf("buildReviewerPrompt: %v", err)
	}
	deps := append([]string{orchestratorSelectionStage}, promptDeps...)
	deps = append(deps, "relocation-manifest="+assignment.ManifestDigest, "relocation-assignment="+assignment.AssignmentDigest, "symlink-metadata="+assignment.SymlinkMetadataDigest, "symlink-contract="+symlinkInspectionContractVersion, "context-contract="+reviewerContextContractVersion)
	wantFingerprint := llmlifecycle.Fingerprint(adapter.Name(), reviewerTaskID(agent.ID), "reviewer", requests[1].Model, requests[1].Effort, prompt, deps)
	if meta.InputFingerprint != wantFingerprint {
		t.Fatalf("reviewer fingerprint = %q, want standard-speed %q", meta.InputFingerprint, wantFingerprint)
	}
	checkpointPrompt, _, err := buildReviewerPrompt(result.Artifacts, result.PR, selected, agent, []string{"main.go"}, reviewerDiscussionCheckpoint{
		responses: []review.ThreadResponseAction{{Kind: review.ThreadResponseSummaryReply, ThreadID: "thread-1", Body: "Human clarified null handling.", Resolve: true, Rationale: "settled"}},
		actions:   []ledger.PlannedAction{{Action: plannedactions.Action{Kind: ledger.PlannedActionThreadReply, ThreadID: "thread-1", Status: ledger.PlannedActionPosted}}},
	})
	if err != nil {
		t.Fatalf("buildReviewerPrompt checkpoint: %v", err)
	}
	for _, want := range []string{`"discussion_outcomes"`, `"thread_id":"thread-1"`, `"post_status":"posted"`, "Human clarified null handling."} {
		if !strings.Contains(checkpointPrompt, want) {
			t.Fatalf("checkpoint prompt missing %q:\n%s", want, checkpointPrompt)
		}
	}
}

func TestDryRunFastFallsBackForUnsupportedRuntime(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	req.Profile.LLM = config.LLMConfig{
		Provider: config.LLMProviderPi,
		Auth:     config.LLMAuthSubscription,
		Adapter:  config.LLMAdapterPiRPC,
		ModelMap: config.ModelMap{"medium": "pi-model"},
	}
	req.ReviewerModelOverride = "pi-model"
	req.ReviewerFast = true
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSON("harness:reviewer", "main.go"), 10, 2))
	adapter.Queue(fakeLLMResult("reviewer-session", findingsJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 20, 4))
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("comment", []string{"finding-1"}), 30, 6))
	var warnings bytes.Buffer

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Warnings:        &warnings,
		Now:             fixedNow,
		NewRunID:        func() string { return "run-fast-unsupported-runtime" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	wantWarning := "warning: fast mode is unsupported for pi/subscription/pi_rpc; continuing at normal speed\n"
	if warnings.String() != wantWarning {
		t.Fatalf("warnings = %q, want %q", warnings.String(), wantWarning)
	}
	requests := adapter.Requests()
	if len(requests) != 3 || requests[0].Fast || requests[1].Fast || requests[2].Fast {
		t.Fatalf("requests = %#v, want normal-speed fallback", requests)
	}
	assertReviewerRuntimeArtifact(t, result.Artifacts.AgentSourcesJSON, "harness:reviewer", reviewerRuntimeResolution{
		Mode:           "override",
		ResolvedModel:  "pi-model",
		ResolvedEffort: "medium",
		Fast:           true,
		FastIgnored:    true,
		FastDelivered:  "unknown",
	})
}

func TestDryRunFastResolvesEverySelectedReviewerBeforeReviewerLLM(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	// Every built-in Claude CLI tier resolves, so the reviewer's tier has to be
	// unmapped by the profile's own map for preflight to have anything to catch.
	req.Profile.LLM = config.LLMConfig{
		Provider: config.LLMProviderPi,
		Auth:     config.LLMAuthSubscription,
		Adapter:  config.LLMAdapterPiRPC,
		ModelMap: config.ModelMap{"medium": "pi-model", "large": "pi-model"},
	}
	writeAgentWithModelTier(t, req.Profile.AgentSources[0], "harness", "unmapped", "small")
	req.ReviewerFast = true
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSON("harness:unmapped", "main.go"), 10, 2))

	_, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-fast-preflight" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err == nil || !strings.Contains(err.Error(), `model_tier "small" is not mapped`) {
		t.Fatalf("DryRun error = %v, want later reviewer model resolution failure", err)
	}
	if len(adapter.Requests()) != 1 {
		t.Fatalf("LLM requests = %#v, want selection before reviewer resolution", adapter.Requests())
	}
}

func TestResolveReviewerFastModeRejectsUnsupportedRuntimeWithoutAgents(t *testing.T) {
	_, req := dryRunHarness(t)
	req.ReviewerFast = true
	req.Profile.LLM = config.LLMConfig{Provider: config.LLMProviderPi, Auth: config.LLMAuthSubscription, Adapter: config.LLMAdapterPiRPC}
	effective, warning, err := resolveReviewerFastMode(req, llm.Selection{}, agents.Catalog{})
	if err != nil || effective || warning != "warning: fast mode is unsupported for pi/subscription/pi_rpc; continuing at normal speed" {
		t.Fatalf("resolveReviewerFastMode = (%t, %q, %v), want unsupported runtime fallback", effective, warning, err)
	}
}

func TestDryRunPrunesConfiguredRetentionBeforeFetch(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSON("harness:reviewer", "main.go"), 1, 1))
	adapter.Queue(fakeLLMResult("reviewer-session", findingsJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 1, 1))
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("comment", []string{"finding-1"}), 1, 1))
	layout := statepaths.NewLayout(t.TempDir(), t.TempDir())
	oldLive := allocatePipelineRun(t, store, layout, "old-live", ledger.PostModeLive, fixedNow().Add(-31*24*time.Hour))
	newLive := allocatePipelineRun(t, store, layout, "new-live", ledger.PostModeLive, fixedNow().Add(-29*24*time.Hour))
	oldDryRun := allocatePipelineRun(t, store, layout, "old-dry", ledger.PostModeDryRun, fixedNow().Add(-8*24*time.Hour))
	provider.onGetPR = func() {
		if _, err := store.GetRun(ctx, oldLive.RunID); !errors.Is(err, ledger.ErrNotFound) {
			t.Fatalf("expired live run before provider GetPR error = %v, want ErrNotFound", err)
		}
		if _, err := store.GetRun(ctx, oldDryRun.RunID); !errors.Is(err, ledger.ErrNotFound) {
			t.Fatalf("expired dry-run before provider GetPR error = %v, want ErrNotFound", err)
		}
		if _, err := store.GetRun(ctx, newLive.RunID); err != nil {
			t.Fatalf("fresh live run before provider GetPR error = %v, want nil", err)
		}
	}

	if _, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          layout,
		Now:             fixedNow,
		NewRunID:        func() string { return "run-1" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
		Retention:       datalifecycle.RetentionPolicy{LiveMaxAge: 30 * 24 * time.Hour},
	}, req); err != nil {
		t.Fatalf("DryRun: %v", err)
	}
}

func TestDryRunManualOnlySkipsRetentionBeforeFetch(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSON("harness:reviewer", "main.go"), 1, 1))
	adapter.Queue(fakeLLMResult("reviewer-session", findingsJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 1, 1))
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("comment", []string{"finding-1"}), 1, 1))
	layout := statepaths.NewLayout(t.TempDir(), t.TempDir())
	oldLive := allocatePipelineRun(t, store, layout, "old-live", ledger.PostModeLive, fixedNow().Add(-365*24*time.Hour))
	oldDryRun := allocatePipelineRun(t, store, layout, "old-dry", ledger.PostModeDryRun, fixedNow().Add(-8*24*time.Hour))
	provider.onGetPR = func() {
		if _, err := store.GetRun(ctx, oldLive.RunID); err != nil {
			t.Fatalf("live run before provider GetPR error = %v, want nil", err)
		}
		if _, err := store.GetRun(ctx, oldDryRun.RunID); err != nil {
			t.Fatalf("dry-run before provider GetPR error = %v, want nil", err)
		}
	}

	if _, err := dryRunForTest(ctx, Options{
		Provider:            provider,
		Adapter:             adapter,
		Store:               store,
		Layout:              layout,
		Now:                 fixedNow,
		NewRunID:            func() string { return "run-1" },
		NewSessionRowID:     sequence("session"),
		NewFindingID:        findingSequence("finding"),
		NewActionID:         actionSequence(),
		MaxConcurrency:      1,
		RetentionManualOnly: true,
	}, req); err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if _, err := store.GetRun(ctx, oldLive.RunID); err != nil {
		t.Fatalf("live run after DryRun error = %v, want nil", err)
	}
	if _, err := store.GetRun(ctx, oldDryRun.RunID); err != nil {
		t.Fatalf("dry-run after DryRun error = %v, want nil", err)
	}
}

func TestLivePlansPendingActionsWithoutCompletingRun(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	req.ReviewerModelOverride = "openai-codex/gpt-5.6-luna"
	req.ReviewerEffortOverride = "high"
	prKey, err := statepaths.PRKey(req.PRRef.Host, req.PRRef.Owner, req.PRRef.Repo, req.PRRef.Number)
	if err != nil {
		t.Fatalf("PRKey: %v", err)
	}
	run, err := store.AllocateRun(ctx, ledger.AllocateRunParams{
		PRKey:           prKey,
		PRURL:           req.PRURL,
		RunID:           "run-live",
		SHA:             provider.pr.Head.SHA,
		BaseSHA:         provider.pr.Base.SHA,
		Profile:         req.ProfileName,
		PostingIdentity: req.PostingIdentity.Login,
		PostMode:        ledger.PostModeLive,
		StartedAt:       fixedNow(),
		ArtifactPath:    filepath.Join(t.TempDir(), "run-live"),
	})
	if err != nil {
		t.Fatalf("AllocateRun: %v", err)
	}
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSON("harness:reviewer", "main.go"), 10, 2))
	adapter.Queue(fakeLLMResult("reviewer-session", findingsJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 20, 4))
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("comment", []string{"finding-1"}), 30, 6))

	result, err := liveForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req, run)
	if err != nil {
		t.Fatalf("Live: %v", err)
	}
	if result.Run.RunID != run.RunID || result.Run.PostMode != ledger.PostModeLive {
		t.Fatalf("run = %#v, want supplied live run", result.Run)
	}
	storedRun, err := store.GetRun(ctx, run.RunID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if storedRun.Outcome != nil {
		t.Fatalf("stored outcome = %#v, want incomplete until outbox", storedRun.Outcome)
	}
	if len(result.PlannedActions) != 2 {
		t.Fatalf("planned actions len = %d, want inline/submit", len(result.PlannedActions))
	}
	for _, action := range result.PlannedActions {
		if action.Status != ledger.PlannedActionPending {
			t.Fatalf("action status = %q, want pending for %#v", action.Status, action)
		}
		payload, err := action.Payload()
		if err != nil {
			t.Fatalf("live payload: %v", err)
		}
		if strings.Contains(fmt.Sprint(payload), "<!-- codereview:") {
			t.Fatalf("live payload contains marker before outbox: %#v", payload)
		}
	}
	sessions, err := store.ListSessionsForRun(ctx, run.RunID)
	if err != nil {
		t.Fatalf("ListSessionsForRun: %v", err)
	}
	if len(sessions) != 3 {
		t.Fatalf("sessions len = %d, want selection/reviewer/rollup", len(sessions))
	}
	requests := adapter.Requests()
	if len(requests) != 3 || requests[1].Model != "openai-codex/gpt-5.6-luna" || requests[1].Effort != "high" {
		t.Fatalf("LLM requests = %#v, want exact Luna/high reviewer override", requests)
	}
	if requests[0].Model == "openai-codex/gpt-5.6-luna" || requests[2].Model == "openai-codex/gpt-5.6-luna" {
		t.Fatalf("selection/rollup requests = %#v, want routing unchanged", requests)
	}
	assertFileContains(t, result.Artifacts.RollupMarkdown, "Automated PR Review")
	assertAgentSourcesArtifact(t, result.Artifacts.AgentSourcesJSON, "harness:reviewer")
}

func TestLiveRejectsStageRuntimeOverrides(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	tests := []struct {
		name   string
		mutate func(*Request)
	}{
		{name: "selection model", mutate: func(req *Request) { req.SelectionModelOverride = "bench-model" }},
		{name: "selection effort", mutate: func(req *Request) { req.SelectionEffortOverride = "high" }},
		{name: "selection prompt", mutate: func(req *Request) { req.SelectionPromptInstructions = "Use applies_when." }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider, req := dryRunHarness(t)
			tt.mutate(&req)
			run := allocateLiveRun(t, store, provider, req, "run-live-override-"+strings.ReplaceAll(tt.name, " ", "-"))
			adapter := &llm.FakeAdapter{NameValue: "fake-llm"}

			_, err := liveForTest(ctx, Options{
				Provider:        provider,
				Adapter:         adapter,
				Store:           store,
				Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
				Now:             fixedNow,
				NewSessionRowID: sequence("session"),
				NewFindingID:    findingSequence("finding"),
				NewActionID:     actionSequence(),
				MaxConcurrency:  1,
			}, req, run)
			if err == nil {
				t.Fatal("Live error = nil, want stage override rejection")
			}
			if !strings.Contains(err.Error(), "selection and reviewer overrides require dry-run review") {
				t.Fatalf("Live error = %v, want stage override rejection", err)
			}
			if len(adapter.Requests()) != 0 {
				t.Fatalf("adapter requests = %#v, want none", adapter.Requests())
			}
		})
	}
}

func TestLiveReviewerModelAndEffortOverridesAreNotDryRunOnly(t *testing.T) {
	if hasDryRunStageOverrides(Request{ReviewerModelOverride: "openai-codex/gpt-5.6-luna", ReviewerEffortOverride: "high"}) {
		t.Fatal("reviewer model and effort overrides are classified as dry-run-only")
	}
	if !hasDryRunStageOverrides(Request{SelectionModelOverride: "selection-model"}) {
		t.Fatal("selection model override is not classified as dry-run-only")
	}
}

func TestDefaultSessionNameUsesPRProfileAndPostingIdentityOnly(t *testing.T) {
	_, req := dryRunHarness(t)
	want := "default:github.com_open-cli-collective_codereview-cli_29__home__review-bot"

	first, err := defaultSessionName(req)
	if err != nil {
		t.Fatalf("defaultSessionName: %v", err)
	}
	req.ReviewBaseSHA = strings.Repeat("a", 40)
	req.ReviewHeadSHA = strings.Repeat("b", 40)
	second, err := defaultSessionName(req)
	if err != nil {
		t.Fatalf("defaultSessionName with changed SHAs: %v", err)
	}
	if first != want || second != want {
		t.Fatalf("default session names = %q / %q, want %q", first, second, want)
	}
}

func TestDefaultSessionPersistsCohortAndResumesReviewerOnLiveRerun(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	layout := statepaths.NewLayout(t.TempDir(), t.TempDir())
	actionIDs := actionSequence()
	dryAdapter := &llm.FakeAdapter{NameValue: "fake-llm", SupportsResumeValue: true}
	dryAdapter.Queue(fakeLLMResult("selection-dry", selectionJSON("harness:reviewer", "main.go"), 10, 2))
	dryAdapter.Queue(fakeLLMResult("reviewer-dry", findingsJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 20, 4))
	dryAdapter.Queue(fakeLLMResult("rollup-dry", rollupJSON("comment", []string{"finding-1"}), 30, 6))

	dryResult, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         dryAdapter,
		Store:           store,
		NamedSessions:   store,
		Layout:          layout,
		Now:             fixedNow,
		NewRunID:        func() string { return "run-default-dry" },
		NewSessionRowID: sequence("session-dry"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionIDs,
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	var durableReviewerStart bool
	for _, request := range dryAdapter.Requests() {
		if request.ReviewerWorkspace != nil {
			durableReviewerStart = request.DurableSession
		}
	}
	if !durableReviewerStart {
		t.Fatal("initial reviewer request was not durable for resume-capable adapter")
	}
	if dryResult.NamedSessionCandidate == nil {
		t.Fatal("dry-run candidate = nil")
	}
	stored, err := store.GetNamedSession(ctx, dryResult.NamedSessionCandidate.Name)
	if err != nil {
		t.Fatalf("GetNamedSession after dry-run: %v", err)
	}
	if stored.ProviderSessionID != "rollup-dry" {
		t.Fatalf("stored provider session = %q, want rollup-dry", stored.ProviderSessionID)
	}

	req.Rerun = true
	run := allocateLiveRun(t, store, provider, req, "run-default-live")
	liveAdapter := &reviewerWorkspaceResumeAdapter{
		FakeAdapter:       &llm.FakeAdapter{NameValue: "fake-llm", SupportsResumeValue: true},
		reviewerSessionID: "reviewer-dry",
	}
	reviewerLive := fakeLLMResult("reviewer-live", findingsJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 20, 4)
	reviewerCost := 1.25
	reviewerLive.Response.Usage.CostUSD = &reviewerCost
	liveAdapter.Queue(reviewerLive)
	rollupLive := fakeLLMResult("rollup-live", rollupJSON("comment", []string{"live-finding-1"}), 30, 6)
	rollupCost := 2.0
	rollupLive.Response.Usage.CostUSD = &rollupCost
	liveAdapter.Queue(rollupLive)

	liveResult, err := liveForTest(ctx, Options{
		Provider:        provider,
		Adapter:         liveAdapter,
		Store:           store,
		NamedSessions:   store,
		Layout:          layout,
		Now:             fixedNow,
		NewSessionRowID: sequence("session-live"),
		NewFindingID:    findingSequence("live-finding"),
		NewActionID:     actionIDs,
		MaxConcurrency:  1,
	}, req, run)
	if err != nil {
		t.Fatalf("Live: %v", err)
	}
	resumes := liveAdapter.Resumes()
	if len(resumes) != 2 || resumes[0].SessionID != "reviewer-dry" || resumes[1].SessionID != "rollup-dry" {
		t.Fatalf("live resumes = %#v, want exact reviewer and orchestrator sessions", resumes)
	}
	if len(liveAdapter.Requests()) != 0 {
		t.Fatalf("live starts = %#v, want cohort reuse without selection or fresh provider calls", liveAdapter.Requests())
	}
	if err := liveAdapter.BoundaryError(); err != nil {
		t.Fatalf("reviewer resume workspace boundary: %v", err)
	}
	if liveResult.NamedSessionCandidate == nil || liveResult.NamedSessionCandidate.Name != stored.Name {
		t.Fatalf("live candidate = %#v, want shared default key %q", liveResult.NamedSessionCandidate, stored.Name)
	}
	if liveResult.Plan.Summary.Run.Adapter != "fake-llm" {
		t.Fatalf("live summary adapter = %q, want resumed run adapter", liveResult.Plan.Summary.Run.Adapter)
	}
	var workstreamNames []string
	for _, workstream := range liveResult.Plan.Summary.Run.Workstreams {
		workstreamNames = append(workstreamNames, workstream.Name)
	}
	if want := []string{"harness:reviewer", "orchestrator-rollup"}; !reflect.DeepEqual(workstreamNames, want) {
		t.Fatalf("live summary workstreams = %#v, want only executed workstreams %#v", workstreamNames, want)
	}
	totals := liveResult.Plan.Summary.Totals
	if totals.TokensIn == nil || *totals.TokensIn != 50 || totals.TokensOut == nil || *totals.TokensOut != 10 {
		t.Fatalf("live summary token totals = %#v, want 50 in / 10 out", totals)
	}
	if totals.CostUSD == nil || *totals.CostUSD != 3.25 {
		t.Fatalf("live summary cost total = %#v, want 3.25", totals)
	}
	if totals.ComputeDurationMS == nil || *totals.ComputeDurationMS != 246 {
		t.Fatalf("live summary compute duration = %#v, want 246ms", totals)
	}
}

func TestFreshSessionSkipsStoredDefaultWithoutChangingItsKey(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	name, err := defaultSessionName(req)
	if err != nil {
		t.Fatalf("defaultSessionName: %v", err)
	}
	stored := namedSessionForRequest(req, "stored-session")
	stored.Name = name
	if err := store.UpsertNamedSession(ctx, stored); err != nil {
		t.Fatalf("UpsertNamedSession: %v", err)
	}
	req.FreshSession = true
	run := allocateLiveRun(t, store, provider, req, "run-default-fresh")
	if err := store.ReplaceReviewerCohort(ctx, ledger.ReviewerCohort{
		Scope:   ledger.ReviewerCohortScope{PRKey: run.PRKey, Profile: req.ProfileName, PostingIdentity: runlifecycle.PostingKey(req.PostingIdentity)},
		Adapter: "fake-llm", CreatedAt: fixedNow().Add(-time.Hour), Members: []ledger.ReviewerCohortMember{{
			AgentID: "harness:reviewer", AssignmentMode: ledger.ReviewerAssignmentScoped, Files: []string{"main.go"}, Model: "claude-sonnet-5-6", Effort: "medium", ProviderSessionID: "old-reviewer-session",
		}},
	}); err != nil {
		t.Fatalf("ReplaceReviewerCohort: %v", err)
	}
	adapter := &llm.FakeAdapter{NameValue: "fake-llm", SupportsResumeValue: true}
	adapter.Queue(fakeLLMResult("selection-fresh", selectionJSON("harness:reviewer", "main.go"), 10, 2))
	adapter.Queue(fakeLLMResult("reviewer-fresh", findingsJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 20, 4))
	adapter.Queue(fakeLLMResult("rollup-fresh", rollupJSON("comment", []string{"finding-1"}), 30, 6))

	result, err := liveForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		NamedSessions:   store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req, run)
	if err != nil {
		t.Fatalf("Live: %v", err)
	}
	if resumes := adapter.Resumes(); len(resumes) != 1 || resumes[0].SessionID != "selection-fresh" {
		t.Fatalf("resumes = %#v, want no stored-session resume", resumes)
	}
	if result.NamedSessionCandidate == nil || result.NamedSessionCandidate.Name != name || result.NamedSessionCandidate.ProviderSessionID != "rollup-fresh" {
		t.Fatalf("candidate = %#v, want fresh replacement for %q", result.NamedSessionCandidate, name)
	}
	gotStored, err := store.GetNamedSession(ctx, name)
	if err != nil {
		t.Fatalf("GetNamedSession: %v", err)
	}
	if gotStored.ProviderSessionID != "rollup-fresh" {
		t.Fatalf("stored provider session = %q, want immediate fresh rollup checkpoint", gotStored.ProviderSessionID)
	}
	cohort, err := store.GetReviewerCohort(ctx, ledger.ReviewerCohortScope{PRKey: run.PRKey, Profile: req.ProfileName, PostingIdentity: runlifecycle.PostingKey(req.PostingIdentity)})
	if err != nil {
		t.Fatalf("GetReviewerCohort: %v", err)
	}
	if len(cohort.Members) != 1 || cohort.Members[0].ProviderSessionID != "reviewer-fresh" {
		t.Fatalf("fresh cohort = %#v, want replacement reviewer session", cohort)
	}
}

func TestFreshSessionSkipsStoredNamedSession(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	_, req := dryRunHarness(t)
	req.SessionName = "daily"
	req.FreshSession = true
	if err := store.UpsertNamedSession(ctx, namedSessionForRequest(req, "stored-session")); err != nil {
		t.Fatalf("UpsertNamedSession: %v", err)
	}
	state, err := prepareNamedSession(ctx, Options{
		Adapter:       &llm.FakeAdapter{NameValue: "fake-llm", SupportsResumeValue: true},
		NamedSessions: store,
	}, req, true, "claude-sonnet-5-6", fixedNow())
	if err != nil {
		t.Fatalf("prepareNamedSession: %v", err)
	}
	if state.active.Name != "daily" || state.resumeID() != "" {
		t.Fatalf("fresh named state = %#v resume %q, want daily without stored resume", state, state.resumeID())
	}
	if _, err := store.GetNamedSession(ctx, "daily"); !errors.Is(err, ledger.ErrNotFound) {
		t.Fatalf("GetNamedSession after fresh reset error = %v, want ErrNotFound", err)
	}
	if _, err := prepareNamedSession(ctx, Options{
		Adapter:       &llm.FakeAdapter{NameValue: "fake-llm", SupportsResumeValue: true},
		NamedSessions: store,
	}, req, true, "claude-sonnet-5-6", fixedNow()); err != nil {
		t.Fatalf("prepareNamedSession missing fresh row: %v", err)
	}
}

func TestLiveNamedSessionResumesOrchestratorOnlyAndReturnsCandidate(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	req.SessionName = "daily"
	run := allocateLiveRun(t, store, provider, req, "run-live-named")
	stored := namedSessionForRequest(req, "stored-session")
	stored.CreatedAt = fixedNow().Add(-time.Hour)
	stored.LastUsedAt = fixedNow().Add(-time.Minute)
	if err := store.UpsertNamedSession(ctx, stored); err != nil {
		t.Fatalf("UpsertNamedSession: %v", err)
	}

	adapter := &llm.FakeAdapter{NameValue: "fake-llm", SupportsResumeValue: true}
	adapter.Queue(fakeLLMResult("selection-new", selectionJSON("harness:reviewer", "main.go"), 10, 2))
	adapter.Queue(fakeLLMResult("reviewer-session", findingsJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 20, 4))
	adapter.Queue(fakeLLMResult("rollup-new", rollupJSON("comment", []string{"finding-1"}), 30, 6))

	result, err := liveForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		NamedSessions:   store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req, run)
	if err != nil {
		t.Fatalf("Live: %v", err)
	}

	resumes := adapter.Resumes()
	if len(resumes) != 2 {
		t.Fatalf("resumes = %#v, want selection and rollup resumes", resumes)
	}
	if resumes[0].SessionID != "stored-session" || resumes[1].SessionID != "selection-new" {
		t.Fatalf("resume session ids = %#v, want stored-session then selection-new", resumes)
	}
	requests := adapter.Requests()
	if len(requests) != 1 || !strings.Contains(requests[0].Prompt, `"schema":"findings"`) {
		t.Fatalf("fresh starts = %#v, want reviewer only", requests)
	}
	if result.NamedSessionCandidate == nil {
		t.Fatal("NamedSessionCandidate = nil, want rollup candidate")
	}
	wantCandidate := stored
	wantCandidate.ProviderSessionID = "rollup-new"
	wantCandidate.LastUsedAt = fixedNow()
	if !reflect.DeepEqual(*result.NamedSessionCandidate, wantCandidate) {
		t.Fatalf("candidate = %#v, want %#v", *result.NamedSessionCandidate, wantCandidate)
	}
	gotStored, err := store.GetNamedSession(ctx, req.SessionName)
	if err != nil {
		t.Fatalf("GetNamedSession: %v", err)
	}
	if gotStored.ProviderSessionID != "rollup-new" {
		t.Fatalf("stored provider session = %q, want immediate rollup checkpoint", gotStored.ProviderSessionID)
	}
}

func TestLiveNamedSessionMissingRowStartsFreshAndReturnsCandidate(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	req.SessionName = "daily"
	run := allocateLiveRun(t, store, provider, req, "run-live-named-first")
	adapter := &llm.FakeAdapter{NameValue: "fake-llm", SupportsResumeValue: true}
	adapter.Queue(fakeLLMResult("selection-new", selectionJSON("harness:reviewer", "main.go"), 10, 2))
	adapter.Queue(fakeLLMResult("reviewer-session", findingsJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 20, 4))
	adapter.Queue(fakeLLMResult("rollup-new", rollupJSON("comment", []string{"finding-1"}), 30, 6))

	result, err := liveForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		NamedSessions:   store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req, run)
	if err != nil {
		t.Fatalf("Live: %v", err)
	}
	resumes := adapter.Resumes()
	if len(resumes) != 1 || resumes[0].SessionID != "selection-new" {
		t.Fatalf("resumes = %#v, want rollup resume from fresh selection", resumes)
	}
	requests := adapter.Requests()
	if len(requests) != 2 {
		t.Fatalf("requests = %#v, want selection and reviewer starts", requests)
	}
	for i, request := range requests {
		wantDurable := i == 0 || request.ReviewerWorkspace != nil
		if request.DurableSession != wantDurable {
			t.Fatalf("requests[%d] = %#v, DurableSession = %t, want %t for selection/reviewer starts only", i, request, request.DurableSession, wantDurable)
		}
	}
	if result.NamedSessionCandidate == nil {
		t.Fatal("NamedSessionCandidate = nil, want first-run candidate")
	}
	wantCandidate := namedSessionForRequest(req, "rollup-new")
	if !reflect.DeepEqual(*result.NamedSessionCandidate, wantCandidate) {
		t.Fatalf("candidate = %#v, want %#v", *result.NamedSessionCandidate, wantCandidate)
	}
	if stored, err := store.GetNamedSession(ctx, req.SessionName); err != nil || stored.ProviderSessionID != "rollup-new" {
		t.Fatalf("stored named session = %#v, err = %v, want immediate rollup checkpoint", stored, err)
	}
}

func TestLiveNamedSessionPersistsProviderSessionFromSelectionFailure(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	req.SessionName = "daily"
	run := allocateLiveRun(t, store, provider, req, "run-live-selection-failure")
	providerErr := errors.New("selection provider failed")
	adapter := &llm.FakeAdapter{NameValue: "fake-llm", SupportsResumeValue: true}
	adapter.Queue(llm.FakeResult{SessionID: "selection-failed", WaitErr: providerErr})

	_, err := liveForTest(ctx, Options{
		Provider: provider, Adapter: adapter, Store: store, NamedSessions: store,
		Layout: statepaths.NewLayout(t.TempDir(), t.TempDir()), Now: fixedNow,
		NewSessionRowID: sequence("session"), NewFindingID: findingSequence("finding"), NewActionID: actionSequence(), MaxConcurrency: 1,
	}, req, run)
	if !errors.Is(err, providerErr) {
		t.Fatalf("Live error = %v, want selection provider failure", err)
	}
	stored, err := store.GetNamedSession(ctx, req.SessionName)
	if err != nil || stored.ProviderSessionID != "selection-failed" {
		t.Fatalf("stored named session = %#v, err = %v, want failed selection session", stored, err)
	}
}

func TestLiveNamedSessionCheckpointPersistenceFailureStopsPipeline(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	req.SessionName = "daily"
	run := allocateLiveRun(t, store, provider, req, "run-live-checkpoint-failure")
	adapter := &llm.FakeAdapter{NameValue: "fake-llm", SupportsResumeValue: true}
	adapter.Queue(fakeLLMResult("selection-new", selectionJSON("harness:reviewer", "main.go"), 10, 2))
	checkpointErr := errors.New("checkpoint write failed")

	_, err := liveForTest(ctx, Options{
		Provider: provider, Adapter: adapter, Store: store,
		NamedSessions: failingNamedSessionStore{Store: store, upsertErr: checkpointErr},
		Layout:        statepaths.NewLayout(t.TempDir(), t.TempDir()), Now: fixedNow,
		NewSessionRowID: sequence("session"), NewFindingID: findingSequence("finding"), NewActionID: actionSequence(), MaxConcurrency: 1,
	}, req, run)
	if !errors.Is(err, checkpointErr) {
		t.Fatalf("Live error = %v, want named-session checkpoint failure", err)
	}
}

func TestLiveNamedSessionScopeMismatchRefusesBeforeLLM(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*ledger.NamedSession)
		wantErr string
	}{
		{name: "profile", mutate: func(s *ledger.NamedSession) { s.Profile = "other" }, wantErr: "profile mismatch"},
		{name: "provider", mutate: func(s *ledger.NamedSession) { s.Provider = "openai" }, wantErr: "provider mismatch"},
		{name: "adapter", mutate: func(s *ledger.NamedSession) { s.Adapter = "other-adapter" }, wantErr: "adapter mismatch"},
		{name: "model", mutate: func(s *ledger.NamedSession) { s.Model = "claude-opus-4-8" }, wantErr: "model mismatch"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			store := openPipelineStore(t)
			defer closeStore(t, store)
			provider, req := dryRunHarness(t)
			req.SessionName = "daily"
			run := allocateLiveRun(t, store, provider, req, "run-live-named-mismatch-"+tt.name)
			stored := namedSessionForRequest(req, "stored-session")
			tt.mutate(&stored)
			if err := store.UpsertNamedSession(ctx, stored); err != nil {
				t.Fatalf("UpsertNamedSession: %v", err)
			}
			adapter := &llm.FakeAdapter{NameValue: "fake-llm", SupportsResumeValue: true}

			_, err := liveForTest(ctx, Options{
				Provider:        provider,
				Adapter:         adapter,
				Store:           store,
				NamedSessions:   store,
				Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
				Now:             fixedNow,
				NewSessionRowID: sequence("session"),
				NewFindingID:    findingSequence("finding"),
				NewActionID:     actionSequence(),
				MaxConcurrency:  1,
			}, req, run)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Live error = %v, want %q", err, tt.wantErr)
			}
			if len(adapter.Requests()) != 0 || len(adapter.Resumes()) != 0 {
				t.Fatalf("adapter was invoked: starts=%#v resumes=%#v", adapter.Requests(), adapter.Resumes())
			}
			gotStored, getErr := store.GetNamedSession(ctx, req.SessionName)
			if getErr != nil {
				t.Fatalf("GetNamedSession: %v", getErr)
			}
			if !reflect.DeepEqual(gotStored, stored) {
				t.Fatalf("stored named session = %#v, want unchanged %#v", gotStored, stored)
			}
		})
	}
}

func TestLiveDefaultSessionScopeMismatchStartsFresh(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*ledger.NamedSession)
		wantErr string
	}{
		{name: "profile", mutate: func(s *ledger.NamedSession) { s.Profile = "other" }, wantErr: "profile mismatch"},
		{name: "provider", mutate: func(s *ledger.NamedSession) { s.Provider = "openai" }, wantErr: "provider mismatch"},
		{name: "adapter", mutate: func(s *ledger.NamedSession) { s.Adapter = "other-adapter" }, wantErr: "adapter mismatch"},
		{name: "model", mutate: func(s *ledger.NamedSession) { s.Model = "claude-opus-4-8" }, wantErr: "model mismatch"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			store := openPipelineStore(t)
			defer closeStore(t, store)
			provider, req := dryRunHarness(t)
			name, err := defaultSessionName(req)
			if err != nil {
				t.Fatalf("defaultSessionName: %v", err)
			}
			run := allocateLiveRun(t, store, provider, req, "run-live-default-mismatch-"+tt.name)
			stored := namedSessionForRequest(req, "stored-session")
			stored.Name = name
			tt.mutate(&stored)
			if err := store.UpsertNamedSession(ctx, stored); err != nil {
				t.Fatalf("UpsertNamedSession: %v", err)
			}
			adapter := &llm.FakeAdapter{NameValue: "fake-llm", SupportsResumeValue: true}
			adapter.Queue(fakeLLMResult("selection-new", selectionJSON("harness:reviewer", "main.go"), 10, 2))
			adapter.Queue(fakeLLMResult("reviewer-session", findingsJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 20, 4))
			adapter.Queue(fakeLLMResult("rollup-new", rollupJSON("comment", []string{"finding-1"}), 30, 6))
			var warnings bytes.Buffer

			result, err := liveForTest(ctx, Options{
				Provider:        provider,
				Adapter:         adapter,
				Store:           store,
				NamedSessions:   store,
				Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
				Warnings:        &warnings,
				Now:             fixedNow,
				NewSessionRowID: sequence("session"),
				NewFindingID:    findingSequence("finding"),
				NewActionID:     actionSequence(),
				MaxConcurrency:  1,
			}, req, run)
			if err != nil {
				t.Fatalf("Live: %v", err)
			}
			if len(adapter.Resumes()) != 1 || adapter.Resumes()[0].SessionID != "selection-new" {
				t.Fatalf("resumes = %#v, want only within-invocation rollup resume", adapter.Resumes())
			}
			if !strings.Contains(warnings.String(), tt.wantErr) || !strings.Contains(warnings.String(), "starting fresh") {
				t.Fatalf("warnings = %q, want %q and fresh fallback", warnings.String(), tt.wantErr)
			}
			if result.NamedSessionCandidate == nil || result.NamedSessionCandidate.Name != name || result.NamedSessionCandidate.ProviderSessionID != "rollup-new" {
				t.Fatalf("candidate = %#v, want fresh rollup session", result.NamedSessionCandidate)
			}
		})
	}
}

func TestLiveNamedSessionResumeFailureLeavesStoredSessionUnchanged(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	req.SessionName = "daily"
	run := allocateLiveRun(t, store, provider, req, "run-live-named-resume-failure")
	stored := namedSessionForRequest(req, "stored-session")
	if err := store.UpsertNamedSession(ctx, stored); err != nil {
		t.Fatalf("UpsertNamedSession: %v", err)
	}
	adapter := &llm.FakeAdapter{NameValue: "fake-llm", SupportsResumeValue: true}
	resumeErr := errors.New("resume failed")
	adapter.Queue(llm.FakeResult{StartErr: resumeErr})

	_, err := liveForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		NamedSessions:   store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req, run)
	if !errors.Is(err, resumeErr) {
		t.Fatalf("Live error = %v, want resume failure", err)
	}
	if resumes := adapter.Resumes(); len(resumes) != 1 || resumes[0].SessionID != "stored-session" {
		t.Fatalf("resumes = %#v, want one stored-session resume", resumes)
	}
	gotStored, err := store.GetNamedSession(ctx, req.SessionName)
	if err != nil {
		t.Fatalf("GetNamedSession: %v", err)
	}
	if !reflect.DeepEqual(gotStored, stored) {
		t.Fatalf("stored named session = %#v, want unchanged %#v", gotStored, stored)
	}
}

func TestLiveNamedSessionCrossHostWarnsAndContinues(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	req.SessionName = "daily"
	run := allocateLiveRun(t, store, provider, req, "run-live-named-host")
	stored := namedSessionForRequest(req, "stored-session")
	stored.Host = "github.enterprise.example"
	if err := store.UpsertNamedSession(ctx, stored); err != nil {
		t.Fatalf("UpsertNamedSession: %v", err)
	}
	adapter := &llm.FakeAdapter{NameValue: "fake-llm", SupportsResumeValue: true}
	adapter.Queue(fakeLLMResult("selection-new", selectionJSON("harness:reviewer", "main.go"), 10, 2))
	adapter.Queue(fakeLLMResult("reviewer-session", findingsJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 20, 4))
	adapter.Queue(fakeLLMResult("rollup-new", rollupJSON("comment", []string{"finding-1"}), 30, 6))
	var warnings bytes.Buffer

	result, err := liveForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		NamedSessions:   store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Warnings:        &warnings,
		Now:             fixedNow,
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req, run)
	if err != nil {
		t.Fatalf("Live: %v", err)
	}
	if result.NamedSessionCandidate == nil || result.NamedSessionCandidate.Host != req.PRRef.Host {
		t.Fatalf("candidate = %#v, want active host", result.NamedSessionCandidate)
	}
	resumes := adapter.Resumes()
	if len(resumes) != 2 || resumes[0].SessionID != "stored-session" || resumes[1].SessionID != "selection-new" {
		t.Fatalf("resumes = %#v, want stored-session then selection-new", resumes)
	}
	if !strings.Contains(warnings.String(), "host mismatch") || !strings.Contains(warnings.String(), "continuing") {
		t.Fatalf("warnings = %q, want host mismatch warning", warnings.String())
	}
}

func TestLiveNamedSessionUnsupportedResumeStartsFreshAndReturnsCandidate(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	req.SessionName = "daily"
	run := allocateLiveRun(t, store, provider, req, "run-live-named-unsupported")
	stored := namedSessionForRequest(req, "stored-session")
	if err := store.UpsertNamedSession(ctx, stored); err != nil {
		t.Fatalf("UpsertNamedSession: %v", err)
	}
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-fresh", selectionJSON("harness:reviewer", "main.go"), 10, 2))
	adapter.Queue(fakeLLMResult("reviewer-session", findingsJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 20, 4))
	adapter.Queue(fakeLLMResult("rollup-fresh", rollupJSON("comment", []string{"finding-1"}), 30, 6))
	var warnings bytes.Buffer

	result, err := liveForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		NamedSessions:   store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Warnings:        &warnings,
		Now:             fixedNow,
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req, run)
	if err != nil {
		t.Fatalf("Live: %v", err)
	}
	if len(adapter.Resumes()) != 0 {
		t.Fatalf("resumes = %#v, want none for unsupported adapter", adapter.Resumes())
	}
	if len(adapter.Requests()) != 3 {
		t.Fatalf("starts = %d, want selection/reviewer/rollup", len(adapter.Requests()))
	}
	for i, request := range adapter.Requests() {
		if request.DurableSession {
			t.Fatalf("requests[%d] = %#v, do not want durable sessions for unsupported adapter", i, request)
		}
	}
	if result.NamedSessionCandidate == nil || result.NamedSessionCandidate.ProviderSessionID != "rollup-fresh" {
		t.Fatalf("candidate = %#v, want rollup-fresh", result.NamedSessionCandidate)
	}
	if !strings.Contains(warnings.String(), "does not support resume") {
		t.Fatalf("warnings = %q, want unsupported resume warning", warnings.String())
	}
}

func TestLiveNamedSessionLegacyStoredRowStartsFreshAndReturnsDurableCandidate(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	req.SessionName = "daily"
	run := allocateLiveRun(t, store, provider, req, "run-live-named-legacy")
	stored := namedSessionForRequest(req, "stored-session")
	stored.Adapter = "codex_cli"
	stored.DurableSession = false
	if err := store.UpsertNamedSession(ctx, stored); err != nil {
		t.Fatalf("UpsertNamedSession: %v", err)
	}
	adapter := &llm.FakeAdapter{NameValue: "codex_cli", SupportsResumeValue: true}
	adapter.Queue(fakeLLMResult("selection-new", selectionJSON("harness:reviewer", "main.go"), 10, 2))
	adapter.Queue(fakeLLMResult("reviewer-session", findingsJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 20, 4))
	adapter.Queue(fakeLLMResult("rollup-new", rollupJSON("comment", []string{"finding-1"}), 30, 6))
	var warnings bytes.Buffer

	result, err := liveForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		NamedSessions:   store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Warnings:        &warnings,
		Now:             fixedNow,
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req, run)
	if err != nil {
		t.Fatalf("Live: %v", err)
	}
	if len(adapter.Resumes()) != 1 || adapter.Resumes()[0].SessionID != "selection-new" {
		t.Fatalf("resumes = %#v, want only rollup resume after fresh durable selection", adapter.Resumes())
	}
	requests := adapter.Requests()
	if len(requests) < 1 || !requests[0].DurableSession {
		t.Fatalf("requests = %#v, want durable fresh selection start", requests)
	}
	if result.NamedSessionCandidate == nil || !result.NamedSessionCandidate.DurableSession {
		t.Fatalf("candidate = %#v, want durable named-session candidate", result.NamedSessionCandidate)
	}
	if !strings.Contains(warnings.String(), "predates durable resume support") {
		t.Fatalf("warnings = %q, want legacy durability warning", warnings.String())
	}
}

func TestLiveNamedSessionLegacyNonCodexRowStillResumes(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	req.SessionName = "daily"
	run := allocateLiveRun(t, store, provider, req, "run-live-named-legacy-claude")
	stored := namedSessionForRequest(req, "stored-session")
	stored.Adapter = "claude_cli"
	stored.DurableSession = false
	if err := store.UpsertNamedSession(ctx, stored); err != nil {
		t.Fatalf("UpsertNamedSession: %v", err)
	}
	adapter := &llm.FakeAdapter{NameValue: "claude_cli", SupportsResumeValue: true}
	adapter.Queue(fakeLLMResult("selection-new", selectionJSON("harness:reviewer", "main.go"), 10, 2))
	adapter.Queue(fakeLLMResult("reviewer-session", findingsJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 20, 4))
	adapter.Queue(fakeLLMResult("rollup-new", rollupJSON("comment", []string{"finding-1"}), 30, 6))
	var warnings bytes.Buffer

	result, err := liveForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		NamedSessions:   store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Warnings:        &warnings,
		Now:             fixedNow,
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req, run)
	if err != nil {
		t.Fatalf("Live: %v", err)
	}
	resumes := adapter.Resumes()
	if len(resumes) != 2 || resumes[0].SessionID != "stored-session" || resumes[1].SessionID != "selection-new" {
		t.Fatalf("resumes = %#v, want stored-session then selection-new", resumes)
	}
	if len(adapter.Requests()) != 1 || !strings.Contains(adapter.Requests()[0].Prompt, `"schema":"findings"`) {
		t.Fatalf("fresh starts = %#v, want reviewer only", adapter.Requests())
	}
	if result.NamedSessionCandidate == nil || result.NamedSessionCandidate.ProviderSessionID != "rollup-new" || !result.NamedSessionCandidate.DurableSession {
		t.Fatalf("candidate = %#v, want durable rollup-new candidate", result.NamedSessionCandidate)
	}
	if strings.Contains(warnings.String(), "predates durable resume support") {
		t.Fatalf("warnings = %q, do not want legacy durability warning", warnings.String())
	}
}

func TestLiveNamedSessionNoDiffLeavesCandidateEmpty(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	provider.diff = gitprovider.UnifiedDiff{}
	req.SessionName = "daily"
	run := allocateLiveRun(t, store, provider, req, "run-live-named-nodiff")
	stored := namedSessionForRequest(req, "stored-session")
	if err := store.UpsertNamedSession(ctx, stored); err != nil {
		t.Fatalf("UpsertNamedSession: %v", err)
	}
	adapter := &llm.FakeAdapter{NameValue: "fake-llm", SupportsResumeValue: true}
	var warnings bytes.Buffer

	result, err := liveForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		NamedSessions:   store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Warnings:        &warnings,
		Now:             fixedNow,
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req, run)
	if err != nil {
		t.Fatalf("Live: %v", err)
	}
	if result.NamedSessionCandidate != nil {
		t.Fatalf("NamedSessionCandidate = %#v, want nil", result.NamedSessionCandidate)
	}
	if len(adapter.Requests()) != 0 || len(adapter.Resumes()) != 0 {
		t.Fatalf("adapter was invoked: starts=%#v resumes=%#v", adapter.Requests(), adapter.Resumes())
	}
	gotStored, err := store.GetNamedSession(ctx, req.SessionName)
	if err != nil {
		t.Fatalf("GetNamedSession: %v", err)
	}
	if !reflect.DeepEqual(gotStored, stored) {
		t.Fatalf("stored named session = %#v, want unchanged %#v", gotStored, stored)
	}
	if !strings.Contains(warnings.String(), "no orchestrator session was produced") {
		t.Fatalf("warnings = %q, want no-orchestrator warning", warnings.String())
	}
}

func TestLiveMarksRunIncompleteAfterBlockingLLMTaskError(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	prKey, err := statepaths.PRKey(req.PRRef.Host, req.PRRef.Owner, req.PRRef.Repo, req.PRRef.Number)
	if err != nil {
		t.Fatalf("PRKey: %v", err)
	}
	run, err := store.AllocateRun(ctx, ledger.AllocateRunParams{
		PRKey:           prKey,
		PRURL:           req.PRURL,
		RunID:           "run-live-failed",
		SHA:             provider.pr.Head.SHA,
		BaseSHA:         provider.pr.Base.SHA,
		Profile:         req.ProfileName,
		PostingIdentity: req.PostingIdentity.Login,
		PostMode:        ledger.PostModeLive,
		StartedAt:       fixedNow(),
		ArtifactPath:    filepath.Join(t.TempDir(), "run-live-failed"),
	})
	if err != nil {
		t.Fatalf("AllocateRun: %v", err)
	}

	_, err = liveForTest(ctx, Options{
		Provider:        provider,
		Adapter:         &llm.FakeAdapter{NameValue: "fake-llm"},
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req, run)
	if err == nil || !strings.Contains(err.Error(), "no queued result") {
		t.Fatalf("Live error = %v, want fake LLM planning error", err)
	}
	plannerErr := err
	storedRun, err := store.GetRun(ctx, run.RunID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if storedRun.Outcome != nil {
		t.Fatalf("stored outcome = %#v, want pipeline to leave live outcome ownership to reviewrun", storedRun.Outcome)
	}
	if got := ClassifyFailure(plannerErr); got != FailureDurableBlocking {
		t.Fatalf("failure kind = %v, want durable blocking", got)
	}
}

func TestLiveLeavesRunIncompleteAfterContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	prKey, err := statepaths.PRKey(req.PRRef.Host, req.PRRef.Owner, req.PRRef.Repo, req.PRRef.Number)
	if err != nil {
		t.Fatalf("PRKey: %v", err)
	}
	run, err := store.AllocateRun(context.Background(), ledger.AllocateRunParams{
		PRKey:           prKey,
		PRURL:           req.PRURL,
		RunID:           "run-live-canceled",
		SHA:             provider.pr.Head.SHA,
		BaseSHA:         provider.pr.Base.SHA,
		Profile:         req.ProfileName,
		PostingIdentity: req.PostingIdentity.Login,
		PostMode:        ledger.PostModeLive,
		StartedAt:       fixedNow(),
		ArtifactPath:    filepath.Join(t.TempDir(), "run-live-canceled"),
	})
	if err != nil {
		t.Fatalf("AllocateRun: %v", err)
	}

	_, err = liveForTest(ctx, Options{
		Provider:        provider,
		Adapter:         &llm.FakeAdapter{NameValue: "fake-llm"},
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req, run)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Live error = %v, want context.Canceled", err)
	}
	storedRun, err := store.GetRun(context.Background(), run.RunID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if storedRun.Outcome != nil {
		t.Fatalf("stored outcome = %#v, want incomplete after cancellation", storedRun.Outcome)
	}
}

func TestDryRunNoResolveThreadsKeepsSummaryReplyOnly(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	human := gitprovider.Identity{Login: "human", ID: "human-id"}
	provider.threads = []gitprovider.InlineThread{
		markedReviewThread(t, "thread-1", "main.go", 2, req.PostingIdentity, human),
	}
	provider.caps.ThreadResolution = true
	req.NoResolveThreads = true
	req.Profile.AgentSources = nil
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("dossier-summary-session", discussionSummaryJSON(nil, nil), 1, 1))
	adapter.Queue(fakeLLMResult("selection-session", `{
		"schema_version": 1,
		"selected_agents": [],
		"thread_actions": [],
		"reasoning": "thread cleanup"
	}`, 1, 1))
	adapter.Queue(fakeLLMResult("thread-analysis-session", `{
		"schema_version": 1,
		"thread_id": "thread-1",
		"decision": "summarize",
		"reply_body": "",
		"summary": "Summary only",
		"resolve": true,
		"rationale": "safe"
	}`, 1, 1))
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("approve", nil), 1, 1))

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-threads" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if result.EffectiveCaps.ThreadResolution {
		t.Fatal("EffectiveCaps.ThreadResolution = true, want disabled by request")
	}
	requests := adapter.Requests()
	if len(requests) != 4 {
		t.Fatalf("adapter requests = %d, want dossier/selection/thread-analysis/rollup", len(requests))
	}
	if !strings.Contains(requests[1].Prompt, `"status":"pending_human_reply"`) || strings.Contains(requests[1].Prompt, "<!-- codereview:") {
		t.Fatalf("selection prompt did not use sanitized normalized thread context:\n%s", requests[1].Prompt)
	}
	meta, ok, err := llmlifecycle.ReadMetadata(lifecyclePaths(result.Artifacts), "thread-analysis-thread-1")
	if err != nil || !ok {
		t.Fatalf("read thread analysis metadata ok=%t err=%v", ok, err)
	}
	if meta.Status != llmTaskStatusSucceeded || meta.Phase != string(stagemodel.StageThreadAnalysis) {
		t.Fatalf("thread analysis metadata = %#v, want succeeded thread_analysis", meta)
	}
	// Same layout as threadrespond writes for the same thread ID.
	wantLog := filepath.Join(result.Artifacts.AgentLogsDir, "thread-analysis", statepaths.EncodeUnique("thread-1")+".jsonl")
	if meta.LogPath != wantLog {
		t.Fatalf("thread analysis log path = %q, want %q", meta.LogPath, wantLog)
	}
	// The fake adapter never opens the log, so assert the run created its directory.
	if info, err := os.Stat(filepath.Dir(wantLog)); err != nil || !info.IsDir() {
		t.Fatalf("thread-analysis log dir stat = %v info=%#v, want directory", err, info)
	}
	var sawReply, sawResolve bool
	for _, action := range result.Plan.Actions {
		switch action.Kind {
		case reviewplan.ActionKindThreadReply:
			sawReply = true
		case reviewplan.ActionKindResolveThread:
			sawResolve = true
		case reviewplan.ActionKindInlineComment, reviewplan.ActionKindRollupComment, reviewplan.ActionKindSubmitReview:
		}
	}
	if !sawReply || sawResolve {
		t.Fatalf("actions = %#v, want thread reply and no resolve action", result.Plan.Actions)
	}
}

func TestDryRunMultiAgentSessionsMapFindingsToReviewerSessions(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	dir := t.TempDir()
	writeAgent(t, dir, "harness", "alpha", "alpha desc", "Review alpha files.")
	writeAgent(t, dir, "harness", "beta", "beta desc", "Review beta files.")
	trustCurrentTempFixtures(t)
	req.Profile.AgentSources = []string{dir}
	provider.diff.Raw = smallDiff("main.go") + smallDiff("other.go")
	adapter := &promptAwareAdapter{}

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-multi-agent" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  2,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	requests := adapter.Requests()
	if len(requests) != 4 {
		t.Fatalf("adapter requests = %d, want selection, two reviewers, rollup", len(requests))
	}
	var reviewerPrompts int
	var selectionPrompts int
	for _, request := range requests {
		assertPromptOmitsLocalAgentSourceProvenance(t, request.Prompt, result.Catalog.Sources)
		if !strings.Contains(request.Prompt, `"output_contract"`) {
			t.Fatalf("prompt missing output contract: %s", request.Prompt)
		}
		if strings.Contains(request.Prompt, `"schema":"selection"`) {
			selectionPrompts++
			if !strings.Contains(request.Prompt, `"agent_id"`) ||
				!strings.Contains(request.Prompt, `"thread_actions"`) ||
				!strings.Contains(request.Prompt, `"schema_version"`) {
				t.Fatalf("selection prompt missing output schema fields: %s", request.Prompt)
			}
			if !strings.Contains(request.Prompt, `"applies_when"`) {
				t.Fatalf("selection prompt missing applies_when routing metadata: %s", request.Prompt)
			}
			for _, forbidden := range []string{"Review alpha files.", "Review beta files.", `"prompt"`, `"provenance"`, `"overridden"`} {
				if strings.Contains(request.Prompt, forbidden) {
					t.Fatalf("selection prompt leaked reviewer execution instructions %q: %s", forbidden, request.Prompt)
				}
			}
		}
		if strings.Contains(request.Prompt, `"schema":"findings"`) {
			reviewerPrompts++
			if !strings.Contains(request.Prompt, `"agent"`) || !strings.Contains(request.Prompt, `"assignment"`) || !strings.Contains(request.Prompt, `"dossier"`) || !strings.Contains(request.Prompt, `"workbench"`) {
				t.Fatalf("reviewer prompt missing checkout-native context: %s", request.Prompt)
			}
			if !strings.Contains(request.Prompt, `"file_path"`) ||
				!strings.Contains(request.Prompt, `"inspected_files"`) ||
				!strings.Contains(request.Prompt, `"skipped_files"`) ||
				!strings.Contains(request.Prompt, `"anchor"`) ||
				!strings.Contains(request.Prompt, `"Do not provide finding_id`) {
				t.Fatalf("reviewer prompt missing output schema fields: %s", request.Prompt)
			}
			if !strings.Contains(request.Prompt, `"prompt"`) {
				t.Fatalf("reviewer prompt missing agent prompt field: %s", request.Prompt)
			}
			if !strings.Contains(request.Prompt, "Review alpha files.") && !strings.Contains(request.Prompt, "Review beta files.") {
				t.Fatalf("reviewer prompt missing prompt.md body text: %s", request.Prompt)
			}
			for _, forbidden := range []string{`"diff"`, `"base_content"`, `"head_content"`, `"needs_full_file_content"`, `"provenance"`, `"overridden"`, `"model_tier"`, `"model_id"`, `"effort"`} {
				if strings.Contains(request.Prompt, forbidden) {
					t.Fatalf("reviewer prompt leaked unsupported or stuffed field %q: %s", forbidden, request.Prompt)
				}
			}
		}
		if strings.Contains(request.Prompt, `"schema":"rollup"`) &&
			(!strings.Contains(request.Prompt, `"review_event"`) ||
				!strings.Contains(request.Prompt, `"dedupe_log"`) ||
				!strings.Contains(request.Prompt, `"ordered_findings"`)) {
			t.Fatalf("rollup prompt missing output schema fields: %s", request.Prompt)
		}
		if strings.Contains(request.Prompt, `"schema":"rollup"`) {
			if strings.Contains(request.Prompt, `"anchor"`) {
				t.Fatalf("rollup prompt leaked finding anchors: %s", request.Prompt)
			}
			if !strings.Contains(request.Prompt, `"location"`) {
				t.Fatalf("rollup prompt missing finding location context: %s", request.Prompt)
			}
			if !strings.Contains(request.Prompt, `"Use finding location only to distinguish findings during dedupe; do not include finding fields such as severity, file_path, location, body, anchor, or finding_id in the response."`) {
				t.Fatalf("rollup prompt missing explicit finding-object rejection: %s", request.Prompt)
			}
		}
	}
	if reviewerPrompts != 2 {
		t.Fatalf("reviewer prompts = %d, want 2", reviewerPrompts)
	}
	if selectionPrompts != 1 {
		t.Fatalf("selection prompts = %d, want 1", selectionPrompts)
	}

	storedFindings, err := store.ListFindings(ctx, "run-multi-agent")
	if err != nil {
		t.Fatalf("ListFindings: %v", err)
	}
	sessionAgents := map[string]string{}
	for _, session := range result.Sessions {
		if session.AgentID != nil {
			sessionAgents[session.SessionRowID] = *session.AgentID
		}
	}
	got := map[string]string{}
	for _, finding := range storedFindings {
		got[finding.FilePath] = sessionAgents[finding.SessionRowID]
	}
	want := map[string]string{
		"main.go":  "harness:alpha",
		"other.go": "harness:beta",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("finding session agents = %#v, want %#v", got, want)
	}
}

func TestDryRunPlanSummaryNamesWorkstreamsInSelectionOrder(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	dir := t.TempDir()
	writeAgent(t, dir, "harness", "alpha", "alpha desc", "Review alpha files.")
	writeAgent(t, dir, "harness", "beta", "beta desc", "Review beta files.")
	trustCurrentTempFixtures(t)
	req.Profile.AgentSources = []string{dir}
	req.ToolVersion = "0.0.0-test"
	provider.diff.Raw = smallDiff("main.go") + smallDiff("other.go")

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         &promptAwareAdapter{},
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-summary" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  2,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}

	summary := result.Plan.Summary
	var workstreamNames []string
	for _, workstream := range summary.Run.Workstreams {
		workstreamNames = append(workstreamNames, workstream.Name)
	}
	wantNames := []string{"orchestrator-selection", "harness:alpha", "harness:beta", "orchestrator-rollup"}
	if !reflect.DeepEqual(workstreamNames, wantNames) {
		t.Fatalf("workstream names = %#v, want %#v", workstreamNames, wantNames)
	}
	if !reflect.DeepEqual(summary.Run.SelectedReviewers, []string{"harness:alpha", "harness:beta"}) {
		t.Fatalf("selected reviewers = %#v", summary.Run.SelectedReviewers)
	}
	if summary.Run.ToolVersion != "0.0.0-test" || summary.Run.PostingIdentity == "" {
		t.Fatalf("run summary identity = %#v", summary.Run)
	}
	if summary.Run.WallDurationMS == nil {
		t.Fatalf("wall duration missing: %#v", summary.Run)
	}
	reviewerCounts := map[string]int{}
	for _, reviewer := range summary.Reviewers {
		reviewerCounts[reviewer.Name] = reviewer.Findings
	}
	if reviewerCounts["harness:alpha"] != 1 || reviewerCounts["harness:beta"] != 1 {
		t.Fatalf("reviewer counts = %#v, want one finding each", summary.Reviewers)
	}
	for _, want := range []string{"| Reviewer | Findings |", "Per-workstream usage", "- `orchestrator-selection` —"} {
		if !strings.Contains(result.Plan.RollupMarkdown, want) {
			t.Fatalf("rollup markdown missing %q:\n%s", want, result.Plan.RollupMarkdown)
		}
	}
}

func TestDryRunUsagePopulatesRollupAndLedgerSessions(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	req.ToolVersion = "0.0.0-test"
	systemTemp := filepath.Join(t.TempDir(), "system-temp")
	if err := os.MkdirAll(systemTemp, 0o700); err != nil {
		t.Fatalf("mkdir system temp: %v", err)
	}
	t.Setenv("TMPDIR", systemTemp)
	adapter := &providerOriginUsageAdapter{name: "codex_cli"}
	adapter.Queue(newCodexUsageScriptAdapter(t, "selection-session", selectionJSON("harness:reviewer", "main.go"), llm.Usage{
		TokensIn:  intPtr(25475),
		TokensOut: intPtr(812),
		CacheRead: intPtr(19712),
	}))
	adapter.Queue(newClaudeTranscriptScriptAdapter(t, "reviewer-session", findingsJSON("harness:reviewer", "main.go", "major", 2, "Finding"), llm.Usage{
		TokensIn:      intPtr(13),
		TokensOut:     intPtr(4069),
		CacheRead:     intPtr(861774),
		CacheCreate:   intPtr(180377),
		CacheCreate5m: intPtr(377),
		CacheCreate1h: intPtr(180000),
	}))
	adapter.Queue(newCodexUsageScriptAdapter(t, "rollup-session", rollupJSON("comment", []string{"finding-1"}), llm.Usage{
		TokensIn:  intPtr(11324),
		TokensOut: intPtr(129),
		CacheRead: intPtr(4480),
	}))

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-usage" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}

	workstreamByName := map[string]reviewplan.WorkstreamUsage{}
	for _, workstream := range result.Plan.Summary.Run.Workstreams {
		workstreamByName[workstream.Name] = workstream
	}
	selection := workstreamByName[orchestratorSelectionStage]
	if selection.TokensIn == nil || *selection.TokensIn != 25475 ||
		selection.TokensOut == nil || *selection.TokensOut != 812 ||
		selection.CacheRead == nil || *selection.CacheRead != 19712 {
		t.Fatalf("selection workstream = %#v, want Codex usage values", selection)
	}
	reviewer := workstreamByName["harness:reviewer"]
	if reviewer.TokensIn == nil || *reviewer.TokensIn != 13 ||
		reviewer.TokensOut == nil || *reviewer.TokensOut != 4069 ||
		reviewer.CacheRead == nil || *reviewer.CacheRead != 861774 ||
		reviewer.CacheCreate == nil || *reviewer.CacheCreate != 180377 ||
		reviewer.CacheCreate5m == nil || *reviewer.CacheCreate5m != 377 ||
		reviewer.CacheCreate1h == nil || *reviewer.CacheCreate1h != 180000 {
		t.Fatalf("reviewer workstream = %#v, want Claude-style cache values", reviewer)
	}
	assertRollupUsageRow(t, result.Artifacts.RollupMarkdown, orchestratorSelectionStage, false)
	assertRollupUsageRow(t, result.Artifacts.RollupMarkdown, "harness:reviewer", true)
	assertRollupUsageRow(t, result.Artifacts.RollupMarkdown, orchestratorRollupStage, false)
	sessions, err := store.ListSessionsForRun(ctx, result.Run.RunID)
	if err != nil {
		t.Fatalf("ListSessionsForRun: %v", err)
	}
	sessionByProviderID := map[string]ledger.Session{}
	for _, session := range sessions {
		sessionByProviderID[session.ProviderSessionID] = session
	}
	if got := sessionByProviderID["selection-session"]; got.TokensIn == nil || *got.TokensIn != 25475 ||
		got.TokensOut == nil || *got.TokensOut != 812 ||
		got.CacheRead == nil || *got.CacheRead != 19712 {
		t.Fatalf("persisted selection session = %#v, want parsed Codex usage", got)
	}
	if got := sessionByProviderID["reviewer-session"]; got.TokensIn == nil || *got.TokensIn != 13 ||
		got.TokensOut == nil || *got.TokensOut != 4069 ||
		got.CacheRead == nil || *got.CacheRead != 861774 ||
		got.CacheCreate == nil || *got.CacheCreate != 180377 ||
		got.CacheCreate5m == nil || *got.CacheCreate5m != 377 ||
		got.CacheCreate1h == nil || *got.CacheCreate1h != 180000 {
		t.Fatalf("persisted reviewer session = %#v, want transcript-derived Claude usage", got)
	}
	if got := sessionByProviderID["rollup-session"]; got.TokensIn == nil || *got.TokensIn != 11324 ||
		got.TokensOut == nil || *got.TokensOut != 129 ||
		got.CacheRead == nil || *got.CacheRead != 4480 {
		t.Fatalf("persisted rollup session = %#v, want parsed Codex rollup usage", got)
	}
}

func TestSharedWorkstreamModel(t *testing.T) {
	ws := func(name, model string) reviewplan.WorkstreamUsage {
		return reviewplan.WorkstreamUsage{Name: name, Model: model}
	}
	cases := []struct {
		name        string
		workstreams []reviewplan.WorkstreamUsage
		want        string
	}{
		{"all same", []reviewplan.WorkstreamUsage{ws("a:x", "sonnet"), ws("b:y", "sonnet")}, "sonnet"},
		{
			"orchestrators excluded so reviewer model is the headline",
			[]reviewplan.WorkstreamUsage{
				ws("orchestrator-selection", "sonnet"),
				ws("policies:conventions", "opus"),
				ws("structure:repo-health", "opus"),
				ws("orchestrator-rollup", "sonnet"),
			},
			"opus",
		},
		{
			"mixed reviewer models are joined in first-seen order",
			[]reviewplan.WorkstreamUsage{ws("a:x", "opus"), ws("b:y", "sonnet")},
			"opus, sonnet",
		},
		{"empty reviewer model is skipped", []reviewplan.WorkstreamUsage{ws("a:x", ""), ws("b:y", "sonnet")}, "sonnet"},
		{
			"falls back to orchestrator model when there are no reviewers",
			[]reviewplan.WorkstreamUsage{ws("orchestrator-selection", "sonnet")},
			"sonnet",
		},
		{"none", nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sharedWorkstreamModel(tc.workstreams); got != tc.want {
				t.Fatalf("sharedWorkstreamModel() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestWorkstreamUsageEstimatesCostWhenAdapterReportsNone(t *testing.T) {
	in, out := 1_000_000, 1_000_000

	// Known model, adapter reported no cost → estimate is filled and marked.
	draft := sessionDraft{
		Model:    "claude-sonnet-5-6",
		Response: llm.Response{Usage: llm.Usage{TokensIn: &in, TokensOut: &out, Speed: "standard"}},
	}
	w := workstreamUsage("policies:conventions", draft)
	if w.CostUSD == nil || !w.CostEstimated {
		t.Fatalf("expected estimated cost; got CostUSD=%v estimated=%v", w.CostUSD, w.CostEstimated)
	}
	if want := 12.0; *w.CostUSD < want-1e-6 || *w.CostUSD > want+1e-6 {
		t.Fatalf("cost = %v, want %v", *w.CostUSD, want)
	}

	// An aggregate cache-write count without TTL buckets is not precise enough
	// to price. Once the split is known, each bucket uses its own multiplier.
	draft.Response.Usage.CacheCreate = intPtr(2_000_000)
	w = workstreamUsage("policies:conventions", draft)
	if w.CostUSD != nil || w.CostEstimated {
		t.Fatalf("unsplit cache writes should leave cost unavailable; got CostUSD=%v estimated=%v", w.CostUSD, w.CostEstimated)
	}
	draft.Response.Usage.CacheCreate5m = intPtr(1_000_000)
	draft.Response.Usage.CacheCreate1h = intPtr(1_000_000)
	w = workstreamUsage("policies:conventions", draft)
	if w.CostUSD == nil || !w.CostEstimated {
		t.Fatalf("split cache writes should be estimated; got CostUSD=%v estimated=%v", w.CostUSD, w.CostEstimated)
	}
	if want := 18.5; *w.CostUSD < want-1e-6 || *w.CostUSD > want+1e-6 {
		t.Fatalf("cost = %v, want %v", *w.CostUSD, want)
	}

	draft.Response.Usage.Speed = ""
	w = workstreamUsage("policies:conventions", draft)
	if w.CostUSD != nil || w.CostEstimated {
		t.Fatalf("missing-speed usage should leave cost unavailable; got CostUSD=%v estimated=%v", w.CostUSD, w.CostEstimated)
	}

	draft.Response.Usage.Speed = "mixed"
	w = workstreamUsage("policies:conventions", draft)
	if w.CostUSD != nil || w.CostEstimated {
		t.Fatalf("mixed-speed usage should leave cost unavailable; got CostUSD=%v estimated=%v", w.CostUSD, w.CostEstimated)
	}

	// Unknown model (any agent's model) → no estimate, cost stays unavailable.
	draft.Model = "vendor/unknown-model"
	w = workstreamUsage("x:y", draft)
	if w.CostUSD != nil || w.CostEstimated {
		t.Fatalf("unknown model should not be estimated; got CostUSD=%v estimated=%v", w.CostUSD, w.CostEstimated)
	}

	// Adapter reported a real cost → passes through, not marked estimated.
	realCost := 9.99
	draft.Model = "claude-sonnet-5-6"
	draft.Response.Usage.CostUSD = &realCost
	w = workstreamUsage("z:w", draft)
	if w.CostUSD == nil || *w.CostUSD != realCost || w.CostEstimated {
		t.Fatalf("real cost should pass through unmarked; got CostUSD=%v estimated=%v", w.CostUSD, w.CostEstimated)
	}
}

func TestBuildRunSummaryWorkstreamBoundaries(t *testing.T) {
	agentID := "harness:alpha"
	inputs := planRunInputs{
		hasRun:       true,
		selectionRan: true,
		selection:    sessionDraft{Adapter: "fake", Model: "sonnet", Response: llm.Response{DurationMS: 0}},
		reviewers:    []sessionDraft{{RowID: "row-1", AgentID: &agentID, Model: "sonnet", Response: llm.Response{DurationMS: 25}}},
		rollup:       sessionDraft{Model: "sonnet", StartedAt: fixedNow(), CompletedAt: fixedNow().Add(2 * time.Second)},
		selectedAgents: []llm.SelectedAgent{
			{AgentID: agentID},
			{AgentID: "harness:missing-draft"},
		},
		findingSessions: map[review.FindingID]string{"f-1": "row-1", "f-2": "row-unknown"},
		startedAt:       fixedNow(),
	}
	summary, findingReviewers := Options{Now: fixedNow, Adapter: &llm.FakeAdapter{NameValue: "fake"}}.buildRunSummary(Request{ToolVersion: "t"}, inputs)

	var names []string
	for _, workstream := range summary.Workstreams {
		names = append(names, workstream.Name)
	}
	want := []string{"orchestrator-selection", agentID, "orchestrator-rollup"}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("workstreams = %#v, want missing-draft agent skipped: %#v", names, want)
	}
	if !reflect.DeepEqual(summary.SelectedReviewers, []string{agentID, "harness:missing-draft"}) {
		t.Fatalf("selected reviewers = %#v, must keep the draft-less agent", summary.SelectedReviewers)
	}
	if summary.Workstreams[0].DurationMS != nil {
		t.Fatalf("zero duration must render unavailable, got %v", *summary.Workstreams[0].DurationMS)
	}
	if summary.Workstreams[1].DurationMS == nil || *summary.Workstreams[1].DurationMS != 25 {
		t.Fatalf("reported duration lost: %#v", summary.Workstreams[1])
	}
	if summary.Workstreams[2].DurationMS == nil || *summary.Workstreams[2].DurationMS != 2000 {
		t.Fatalf("start/complete fallback duration missing: %#v", summary.Workstreams[2])
	}
	if !reflect.DeepEqual(findingReviewers, map[review.FindingID]string{"f-1": agentID}) {
		t.Fatalf("finding reviewers = %#v, want unknown session unattributed", findingReviewers)
	}
}

func TestBuildRunSummaryReusedCohortSkipsSelectionStage(t *testing.T) {
	agentID := "harness:alpha"
	inputs := planRunInputs{
		hasRun:       true,
		selection:    sessionDraft{},
		selectionRan: false,
		reviewers:    []sessionDraft{{RowID: "row-1", AgentID: &agentID, Adapter: "fake", Model: "sonnet", Response: llm.Response{DurationMS: 25}}},
		rollup:       sessionDraft{RowID: "row-2", Adapter: "fake", Model: "sonnet", Response: llm.Response{DurationMS: 30}},
		selectedAgents: []llm.SelectedAgent{
			{AgentID: agentID},
		},
		startedAt: fixedNow(),
	}
	summary, _ := Options{Now: fixedNow, Adapter: &llm.FakeAdapter{NameValue: "fake"}}.buildRunSummary(Request{ToolVersion: "t"}, inputs)

	var names []string
	for _, workstream := range summary.Workstreams {
		names = append(names, workstream.Name)
	}
	if want := []string{agentID, "orchestrator-rollup"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("workstreams = %#v, want selection stage absent: %#v", names, want)
	}
	if summary.Adapter != "fake" {
		t.Fatalf("adapter = %q, want the run adapter", summary.Adapter)
	}
}

func TestDryRunRejectsUnsafeProfileAgentSourcesBeforeRunAllocation(t *testing.T) {
	tests := []struct {
		name       string
		source     func(t *testing.T) (string, string)
		wantDetail string
	}{
		{name: "relative", source: relativeAgentSource, wantDetail: "relative"},
		{name: "temp", source: tempAgentSource, wantDetail: "OS temp"},
		{name: "same invocation worktree", source: gitWorktreeAgentSource, wantDetail: "current invocation worktree"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			store := openPipelineStore(t)
			defer closeStore(t, store)
			provider, req := dryRunHarness(t)
			source, invocationRoot := tt.source(t)
			req.Profile.AgentSources = []string{source}

			_, err := dryRunForTest(ctx, Options{
				Provider: provider,
				Adapter:  &llm.FakeAdapter{NameValue: "fake-llm"},
				Store:    store,
				Layout:   statepaths.NewLayout(t.TempDir(), t.TempDir()),
				Now:      fixedNow,
				ResolveRepoRoot: func(context.Context) (string, error) {
					return invocationRoot, nil
				},
				NewRunID: func() string {
					t.Fatal("NewRunID called before unsafe source rejection")
					return ""
				},
			}, req)
			if !errors.Is(err, agents.ErrUnsafeSource) || !strings.Contains(err.Error(), tt.wantDetail) {
				t.Fatalf("DryRun error = %v, want ErrUnsafeSource with %q", err, tt.wantDetail)
			}
		})
	}
}

func TestDryRunAllowsSiblingGitCatalogOutsideInvocationRoot(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	provider.diff.Raw = ""
	source, _ := siblingGitCatalogSource(t)
	req.Profile.AgentSources = []string{source}

	result, err := dryRunForTest(ctx, Options{
		Provider: provider,
		Adapter:  &llm.FakeAdapter{NameValue: "fake-llm"},
		Store:    store,
		Layout:   statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:      fixedNow,
		ResolveRepoRoot: func(context.Context) (string, error) {
			return provider.fixtureRepoDir, nil
		},
		NewRunID: func() string { return "run-allow-sibling" },
	}, req)
	if err != nil {
		t.Fatalf("DryRun sibling catalog: %v", err)
	}
	if result.Artifacts.Dir == "" {
		t.Fatal("artifacts dir empty, want allocated dry-run artifacts")
	}
}

func TestDryRunRejectsSameRootProfileAgentSourceWithRealGitResolver(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	provider.fixtureRepoDir = ""
	workspace := t.TempDir()
	trustCurrentTempFixtures(t)
	repoRoot := filepath.Join(workspace, "review-repo")
	if err := os.MkdirAll(repoRoot, 0o700); err != nil {
		t.Fatalf("MkdirAll review repo: %v", err)
	}
	initGitRepoForPipelineTest(t, repoRoot)
	source := filepath.Join(repoRoot, "nested", "agents")
	writeAgent(t, source, "harness", "reviewer", "reviewer desc", "Review carefully.")
	req.Profile.AgentSources = []string{source}
	t.Chdir(repoRoot)

	_, err := dryRunForTest(ctx, Options{
		Provider: provider,
		Adapter:  &llm.FakeAdapter{NameValue: "fake-llm"},
		Store:    store,
		Layout:   statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:      fixedNow,
		NewRunID: func() string {
			t.Fatal("NewRunID called before unsafe source rejection")
			return ""
		},
	}, req)
	if !errors.Is(err, agents.ErrUnsafeSource) || !strings.Contains(err.Error(), "current invocation worktree") {
		t.Fatalf("DryRun real resolver error = %v, want ErrUnsafeSource with invocation worktree detail", err)
	}
}

func TestPrepareSelectionContextRejectsSameRootProfileSourceDuringLoad(t *testing.T) {
	ctx := context.Background()
	provider, req := dryRunHarness(t)
	source, invocationRoot := gitWorktreeAgentSource(t)
	req.Profile.AgentSources = []string{source}

	_, err := prepareSelectionContext(ctx, Options{
		Provider: provider,
		Adapter:  &llm.FakeAdapter{NameValue: "fake-llm"},
		ResolveRepoRoot: func(context.Context) (string, error) {
			return invocationRoot, nil
		},
	}, selectionSetupRequest{
		PRRef:           req.PRRef,
		Profile:         req.Profile,
		PostingIdentity: req.PostingIdentity,
		ResolveArtifacts: func(gitprovider.PR) (ArtifactPaths, error) {
			return ArtifactPathsFromDir(t.TempDir()), nil
		},
	})
	if !errors.Is(err, agents.ErrUnsafeSource) || !strings.Contains(err.Error(), "current invocation worktree") {
		t.Fatalf("prepareSelectionContext error = %v, want ErrUnsafeSource with invocation worktree detail", err)
	}
}

func TestDryRunMarksRunFailedAfterPostAllocationError(t *testing.T) {
	ctx := context.Background()
	inner := openPipelineStore(t)
	defer closeStore(t, inner)
	storeErr := errors.New("insert planned action failed")
	store := &failingStore{Store: inner, insertPlannedActionErr: storeErr}
	provider, req := dryRunHarness(t)
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSON("harness:reviewer", "main.go"), 1, 1))
	adapter.Queue(fakeLLMResult("reviewer-session", findingsJSON("harness:reviewer", "main.go", "major", 2, "Fix this"), 1, 1))
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("comment", []string{"finding-1"}), 1, 1))

	_, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-failed-after-allocation" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if !errors.Is(err, storeErr) {
		t.Fatalf("DryRun error = %v, want planned-action failure", err)
	}
	run, err := inner.GetRun(ctx, "run-failed-after-allocation")
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if run.Outcome == nil || *run.Outcome != ledger.OutcomeFailed {
		t.Fatalf("run outcome = %#v, want failed", run.Outcome)
	}
}

func TestDryRunRejectsSelfReviewWhenReviewerCredentialsMatchAuthor(t *testing.T) {
	provider, req := dryRunHarness(t)
	req.Profile.ReviewerCredentials = &config.ReviewerCredentials{AuthMode: config.GitAuthModePAT, Credential: config.CredentialLocation{Store: config.LocalOSCredentialStoreID, Name: "codereview/reviewer"}}
	req.PostingIdentity = provider.pr.Author
	adapter := &llm.FakeAdapter{QuotaErr: errors.New("quota should not be called")}

	_, err := DryRun(context.Background(), Options{
		Provider: provider,
		Adapter:  adapter,
		Store:    &noopStore{},
		Layout:   statepaths.NewLayout(t.TempDir(), t.TempDir()),
	}, req)
	if err == nil {
		t.Fatal("DryRun error = nil, want self-review guard")
	}
	if !strings.Contains(err.Error(), "--allow-self-review") {
		t.Fatalf("DryRun error = %v, want allow-self-review guidance", err)
	}
	if provider.diffCalls != 0 || provider.threadCalls != 0 || len(provider.treeCalls) != 0 {
		t.Fatalf("provider side effects = diff:%d threads:%d tree:%#v, want early self-review rejection before diff/thread/catalog work", provider.diffCalls, provider.threadCalls, provider.treeCalls)
	}
	if len(adapter.Requests()) != 0 || len(adapter.Resumes()) != 0 {
		t.Fatalf("adapter was invoked: starts=%#v resumes=%#v", adapter.Requests(), adapter.Resumes())
	}
}

func TestBuildReviewerCoverageStatuses(t *testing.T) {
	broad := buildReviewerCoverage(
		[]llm.SelectedAgent{{AgentID: "harness:broad", Files: []string{"main.go", "other.go"}}},
		[]llm.Findings{{AgentID: "harness:broad", InspectedFiles: []string{"main.go", "other.go"}}},
		nil,
		[]string{"main.go", "other.go"},
		nil,
	)
	if len(broad) != 1 || broad[0].Status != reviewerCoverageCompleteBroad {
		t.Fatalf("broad coverage = %#v, want complete broad", broad)
	}

	selected := []llm.SelectedAgent{
		{AgentID: "harness:scoped", Files: []string{"db.sql"}, AllowedFiles: []string{"db.sql"}},
		{AgentID: "harness:skipped", Files: []string{"api.go"}, AllowedFiles: []string{"api.go"}},
		{AgentID: "harness:failed", Files: []string{"worker.go"}, AllowedFiles: []string{"worker.go"}},
	}
	results := []llm.Findings{
		{AgentID: "harness:scoped", InspectedFiles: []string{"db.sql"}, Constraints: []string{"SQL-only review"}},
		{AgentID: "harness:skipped", InspectedFiles: []string{"api.go"}, SkippedFiles: []string{"api.go"}},
	}
	failures := []ReviewerFailure{{AgentID: "harness:failed", Error: "model failed"}}

	got := buildReviewerCoverage(selected, results, failures, []string{"api.go", "db.sql", "unassigned.go", "worker.go"}, nil)
	byAgent := map[string]reviewplan.ReviewerCoverageSummary{}
	for _, entry := range got {
		byAgent[entry.AgentID] = entry
	}

	if byAgent["harness:scoped"].Status != reviewerCoverageCompleteConstrained {
		t.Fatalf("scoped coverage = %#v", byAgent["harness:scoped"])
	}
	if byAgent["harness:skipped"].Status != reviewerCoverageIncompleteSkipped {
		t.Fatalf("skipped coverage = %#v", byAgent["harness:skipped"])
	}
	if byAgent["harness:failed"].Status != reviewerCoverageIncompleteFailed || byAgent["harness:failed"].Diagnostic != "model failed" {
		t.Fatalf("failed coverage = %#v", byAgent["harness:failed"])
	}
	if byAgent["unassigned"].Status != reviewerCoverageIncompleteUnassigned ||
		!reflect.DeepEqual(byAgent["unassigned"].SkippedFiles, []string{"unassigned.go"}) {
		t.Fatalf("unassigned coverage = %#v", byAgent["unassigned"])
	}
}

func TestBuildReviewerCoverageExemptsGeneratedLockfiles(t *testing.T) {
	// A reviewer that inspects the real change and skips only the churned
	// Cargo.lock is complete, not incomplete_skipped — a lockfile is not a
	// review obligation. An unassigned lockfile (yarn.lock) likewise must not
	// surface as incomplete_unassigned and block approval.
	selected := []llm.SelectedAgent{
		{AgentID: "rust:impl", Files: []string{"main.go", "Cargo.lock"}, AllowedFiles: []string{"main.go", "Cargo.lock"}},
	}
	results := []llm.Findings{
		{AgentID: "rust:impl", InspectedFiles: []string{"main.go"}, SkippedFiles: []string{"Cargo.lock"}},
	}
	got := buildReviewerCoverage(selected, results, nil, []string{"main.go", "Cargo.lock", "yarn.lock"}, nil)
	if len(got) != 1 {
		t.Fatalf("coverage = %#v, want a single reviewer entry (no lockfile coverage rows)", got)
	}
	if got[0].AgentID != "rust:impl" || got[0].Status != reviewerCoverageCompleteConstrained {
		t.Fatalf("coverage = %#v, want rust:impl complete_constrained", got)
	}
	if len(got[0].SkippedFiles) != 0 {
		t.Fatalf("skipped files = %#v, want none (Cargo.lock is exempt from coverage)", got[0].SkippedFiles)
	}
	// complete_constrained is an approvable status; had Cargo.lock counted, this
	// would be reviewerCoverageIncompleteSkipped, which blocks approval.

	// A reviewer that reports *inspecting* a lockfile: it must be dropped from
	// the coverage row too, so scope and inspected files come from one set.
	inspectedLock := buildReviewerCoverage(
		[]llm.SelectedAgent{{AgentID: "rust:impl", Files: []string{"main.go"}}},
		[]llm.Findings{{AgentID: "rust:impl", InspectedFiles: []string{"Cargo.lock", "main.go"}}},
		nil,
		[]string{"main.go", "Cargo.lock"},
		nil,
	)
	if len(inspectedLock) != 1 || !reflect.DeepEqual(inspectedLock[0].InspectedFiles, []string{"main.go"}) {
		t.Fatalf("inspected files = %#v, want [main.go] with the lockfile dropped", inspectedLock)
	}
}

func TestIsGeneratedLockfileMatchesPackageManagerLockfiles(t *testing.T) {
	for _, path := range []string{
		"bun.lock",
		"web/bun.lockb",
		"src/App.Tests/packages.lock.json",
		"Cargo.lock",
	} {
		if !isGeneratedLockfile(path) {
			t.Errorf("isGeneratedLockfile(%q) = false, want true", path)
		}
	}
	for _, path := range []string{"settings.toml", "packages.json", "bun.lock.md"} {
		if isGeneratedLockfile(path) {
			t.Errorf("isGeneratedLockfile(%q) = true, want false", path)
		}
	}
}

func TestBuildReviewerCoverageExemptsDeletedFiles(t *testing.T) {
	// A reviewer that skips a deleted file (no content at head to inspect) is
	// complete, not incomplete_skipped, and a deleted file left unassigned is
	// not incomplete_unassigned — same coverage exemption as a lockfile.
	deleted := map[string]bool{"removed.go": true, "gone.go": true}
	got := buildReviewerCoverage(
		[]llm.SelectedAgent{{AgentID: "harness:reviewer", Files: []string{"main.go", "removed.go"}}},
		[]llm.Findings{{
			AgentID:        "harness:reviewer",
			InspectedFiles: []string{"main.go"},
			SkippedFiles:   []string{"removed.go"},
		}},
		nil,
		[]string{"main.go", "removed.go", "gone.go"},
		deleted,
	)
	if len(got) != 1 {
		t.Fatalf("coverage = %#v, want a single reviewer entry (no deleted-file rows)", got)
	}
	if got[0].AgentID != "harness:reviewer" || got[0].Status != reviewerCoverageCompleteBroad {
		t.Fatalf("coverage = %#v, want complete despite skipped deletion", got)
	}
	if len(got[0].SkippedFiles) != 0 {
		t.Fatalf("skipped files = %#v, want none (removed.go is exempt from coverage)", got[0].SkippedFiles)
	}
	// gone.go (deleted, unassigned) must not surface as an incomplete_unassigned
	// coverage row that would block approval.
}

func TestContentlessPatchPathsIncludeEmptyAddedFiles(t *testing.T) {
	patches := []FilePatch{
		{Path: "main.go", Hunks: []reviewplan.DiffHunk{{}}},
		{Path: "removed.go", Deleted: true},
		{Path: "pkg/__init__.py", Added: true},
		{Path: "pkg/mod.py", Added: true, Hunks: []reviewplan.DiffHunk{{}}},
		{Path: "logo.png", Added: true, Binary: true},
	}
	got := contentlessPatchPaths(patches)
	want := map[string]bool{"removed.go": true, "pkg/__init__.py": true}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("contentless paths = %#v, want %#v", got, want)
	}
	if reviewable := reviewablePatchPaths(patches); !reflect.DeepEqual(reviewable, []string{"logo.png", "main.go", "pkg/mod.py"}) {
		t.Fatalf("reviewable paths = %#v, want the files with content at head", reviewable)
	}
}

func TestContentlessPatchPathsKeepReconstructedPatchlessFilesReviewable(t *testing.T) {
	// Provider REST reconstructions (GitHub's files listing, GitLab's diffs)
	// cannot tell an empty new file from a binary or oversized one: both arrive
	// with no patch and are written as a header-only binary entry with no mode
	// line. That shape must stay reviewable so a large file is never exempted.
	raw := strings.Join([]string{
		"diff --git a/pkg/__init__.py b/pkg/__init__.py",
		"Binary files a/pkg/__init__.py and b/pkg/__init__.py differ",
		"",
	}, "\n")
	parsed, err := parseUnifiedDiff(raw)
	if err != nil {
		t.Fatalf("parseUnifiedDiff: %v", err)
	}
	if got := contentlessPatchPaths(parsed.Patches); len(got) != 0 {
		t.Fatalf("contentless paths = %#v, want none for a reconstructed patchless file", got)
	}
}

func TestBuildReviewerCoverageExemptsEmptyAddedFiles(t *testing.T) {
	// A reviewer whose only assignment is an empty added file has no head body
	// to read, so skipping it leaves the review complete.
	patches := []FilePatch{{Path: "pkg/__init__.py", Added: true}}
	got := buildReviewerCoverage(
		[]llm.SelectedAgent{{AgentID: "harness:reviewer"}},
		[]llm.Findings{{AgentID: "harness:reviewer", SkippedFiles: []string{"pkg/__init__.py"}}},
		nil,
		reviewerAssignmentPaths(patches, nil),
		contentlessPatchPaths(patches),
	)
	if len(got) != 1 || got[0].Status != reviewerCoverageCompleteBroad || len(got[0].SkippedFiles) != 0 {
		t.Fatalf("coverage = %#v, want one complete reviewer row", got)
	}
}

func TestBuildReviewerCoverageWithholdsApprovalWhenNoReviewerRanOnExemptChange(t *testing.T) {
	// Exempt files carry no coverage obligation, but with no reviewer at all
	// nothing reviewed the change, so the run is incomplete.
	for name, patches := range map[string][]FilePatch{
		"deleted":     {{OldPath: "route.ts", Path: "route.ts", Deleted: true}},
		"empty added": {{Path: "pkg/__init__.py", Added: true}},
		"lockfile":    {{Path: "go.sum"}},
	} {
		t.Run(name, func(t *testing.T) {
			changed := reviewerAssignmentPaths(patches, nil)
			got := buildReviewerCoverage(nil, nil, nil, changed, contentlessPatchPaths(patches))
			if len(got) != 1 || got[0].Status != reviewerCoverageIncompleteUnassigned {
				t.Fatalf("coverage = %#v, want one incomplete_unassigned row", got)
			}
			if !reflect.DeepEqual(got[0].SkippedFiles, []string{patches[0].Path}) {
				t.Fatalf("skipped files = %#v, want %q", got[0].SkippedFiles, patches[0].Path)
			}
			if got[0].Diagnostic != "no reviewer ran for this change" {
				t.Fatalf("diagnostic = %q", got[0].Diagnostic)
			}
		})
	}
}

func TestReviewerAssignmentPathsAssignsContentlessPathsWhenNothingElseIsReviewable(t *testing.T) {
	patches := []FilePatch{
		{OldPath: "b.go", Path: "b.go", Deleted: true},
		{OldPath: "a.go", Path: "a.go", Deleted: true},
		{Path: "pkg/__init__.py", Added: true},
	}
	if got := reviewerAssignmentPaths(patches, nil); !reflect.DeepEqual(got, []string{"a.go", "b.go", "pkg/__init__.py"}) {
		t.Fatalf("assignment = %#v, want every contentless path", got)
	}
	if got := relocationReviewablePatchPaths(patches, nil); len(got) != 0 {
		t.Fatalf("reviewable = %#v, want none: nothing has a head body", got)
	}
	mixed := append(patches, FilePatch{Path: "main.go"})
	if got := reviewerAssignmentPaths(mixed, nil); !reflect.DeepEqual(got, []string{"main.go"}) {
		t.Fatalf("assignment = %#v, want only main.go beside other content", got)
	}
}

func TestEnsureSelectedGlobCoverageSkipsLockfiles(t *testing.T) {
	// A changed lockfile that matches an agent's globs must NOT be force-assigned
	// into that agent's scope — it is exempt from the coverage universe. Without
	// the skip the reviewer would be told to cover Cargo.lock, which the
	// accounting layer then exempts, reintroducing the split this fix removes.
	catalog := agents.Catalog{Agents: []agents.Agent{
		{ID: "rust:impl", FileGlobs: []string{"**/*.lock", "**/*.rs"}},
	}}
	selection := llm.Selection{SelectedAgents: []llm.SelectedAgent{
		{AgentID: "rust:impl", Files: []string{"main.rs"}},
	}}
	got := ensureSelectedGlobCoverage(selection, catalog, []string{"main.rs", "Cargo.lock"})
	for _, f := range got.SelectedAgents[0].Files {
		if f == "Cargo.lock" {
			t.Fatalf("Cargo.lock was force-assigned into agent scope: %#v", got.SelectedAgents[0].Files)
		}
	}
}

func TestReviewablePatchPathsKeepDeletedFilesOutOfAssignments(t *testing.T) {
	patches := []FilePatch{
		{Path: "main.go"},
		{OldPath: "removed.go", Path: "removed.go", Deleted: true},
	}
	reviewable := reviewablePatchPaths(patches)
	if !reflect.DeepEqual(reviewable, []string{"main.go"}) {
		t.Fatalf("reviewable paths = %#v, want only retained file", reviewable)
	}

	filtered := filterSelectedReviewerAssignments(llm.Selection{SelectedAgents: []llm.SelectedAgent{
		{AgentID: "deleted-only", Files: []string{"removed.go"}, AllowedFiles: []string{"removed.go"}},
		{AgentID: "mixed", Files: []string{"main.go", "removed.go"}, AllowedFiles: []string{"main.go", "removed.go"}},
		{AgentID: "broad"},
	}}, reviewable)
	if len(filtered.SelectedAgents) != 2 {
		t.Fatalf("filtered selection = %#v, want deleted-only reviewer removed", filtered.SelectedAgents)
	}
	if !reflect.DeepEqual(filtered.SelectedAgents[0].Files, []string{"main.go"}) ||
		!reflect.DeepEqual(filtered.SelectedAgents[0].AllowedFiles, []string{"main.go"}) {
		t.Fatalf("mixed assignment = %#v, want only retained file", filtered.SelectedAgents[0])
	}
	if len(filtered.SelectedAgents[1].Files) != 0 || len(filtered.SelectedAgents[1].AllowedFiles) != 0 {
		t.Fatalf("broad assignment = %#v, want broad reviewer unchanged", filtered.SelectedAgents[1])
	}

	catalog := agents.Catalog{Agents: []agents.Agent{{ID: "mixed", FileGlobs: []string{"**/*.go"}}}}
	selection := ensureSelectedGlobCoverage(llm.Selection{SelectedAgents: []llm.SelectedAgent{
		{AgentID: "mixed", Files: []string{"main.go"}},
	}}, catalog, reviewable)
	if !reflect.DeepEqual(selection.SelectedAgents[0].Files, []string{"main.go"}) {
		t.Fatalf("glob assignment = %#v, want deleted path excluded", selection.SelectedAgents[0].Files)
	}
}

func TestFilterSelectedReviewerAssignmentsDropsAllReviewersWhenNoFilesAreReviewable(t *testing.T) {
	threadActions := []review.ThreadAction{{
		ThreadID: "thread-1",
		Decision: review.ThreadDecisionSummarizeOnly,
		Summary:  "Keep the existing thread action.",
	}}
	selection := llm.Selection{
		SelectedAgents: []llm.SelectedAgent{
			{AgentID: "explicit", Files: []string{"removed.go"}, AllowedFiles: []string{"removed.go"}},
			{AgentID: "broad"},
		},
		ThreadActions: threadActions,
		Reasoning:     "the diff only deletes files",
	}

	filtered := filterSelectedReviewerAssignments(selection, nil)
	if len(filtered.SelectedAgents) != 0 {
		t.Fatalf("selected agents = %#v, want none without reviewable files", filtered.SelectedAgents)
	}
	if !reflect.DeepEqual(filtered.ThreadActions, threadActions) {
		t.Fatalf("thread actions = %#v, want %#v", filtered.ThreadActions, threadActions)
	}
	if filtered.Reasoning != selection.Reasoning {
		t.Fatalf("reasoning = %q, want %q", filtered.Reasoning, selection.Reasoning)
	}
}

func TestDryRunDeletionOnlyDiffRunsSelectedReviewer(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)

	gitCommandMustSucceed(t, provider.fixtureRepoDir, "rm", "main.go")
	gitCommandMustSucceed(t, provider.fixtureRepoDir, "commit", "-m", "delete main")
	provider.pr.Head.SHA = gitCommandMustSucceed(t, provider.fixtureRepoDir, "rev-parse", "HEAD")
	provider.diff.Raw = deletionDiff("main.go")

	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSON("harness:reviewer", "main.go"), 10, 2))
	adapter.Queue(fakeLLMResult("reviewer-session", `{
		"schema_version": 1,
		"agent_id": "harness:reviewer",
		"inspected_files": [],
		"skipped_files": ["main.go"],
		"constraints": [],
		"findings": []
	}`, 20, 4))
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("approve", nil), 10, 2))

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-deletion-only" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if len(result.Selection.SelectedAgents) != 1 || !reflect.DeepEqual(result.Selection.SelectedAgents[0].Files, []string{"main.go"}) {
		t.Fatalf("selected agents = %#v, want the reviewer assigned the deleted file", result.Selection.SelectedAgents)
	}
	if len(result.ReviewerFailures) != 0 || len(result.ReviewerCoverage) != 1 || result.ReviewerCoverage[0].Status != reviewerCoverageCompleteConstrained && result.ReviewerCoverage[0].Status != reviewerCoverageCompleteBroad {
		t.Fatalf("reviewer state = failures %#v coverage %#v, want one complete reviewer", result.ReviewerFailures, result.ReviewerCoverage)
	}
	if result.Plan.Outcome != reviewplan.OutcomeApproved {
		t.Fatalf("outcome = %q, want approve after the reviewer ran", result.Plan.Outcome)
	}
	reviewerRequests := 0
	for _, request := range adapter.Requests() {
		if strings.Contains(request.Prompt, `"schema":"findings"`) {
			reviewerRequests++
		}
	}
	if reviewerRequests != 1 {
		t.Fatalf("reviewer requests = %d, want 1 for a deletion-only diff", reviewerRequests)
	}
}

func TestDryRunDeletionOnlyDiffWithNoReviewerWithholdsApproval(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)

	gitCommandMustSucceed(t, provider.fixtureRepoDir, "rm", "main.go")
	gitCommandMustSucceed(t, provider.fixtureRepoDir, "commit", "-m", "delete main")
	provider.pr.Head.SHA = gitCommandMustSucceed(t, provider.fixtureRepoDir, "rev-parse", "HEAD")
	provider.diff.Raw = deletionDiff("main.go")

	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", `{
		"schema_version": 1,
		"selected_agents": [],
		"thread_actions": [],
		"reasoning": "the diff only deletes files"
	}`, 10, 2))
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("approve", nil), 10, 2))

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-deletion-only-unreviewed" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if len(result.Selection.SelectedAgents) != 0 {
		t.Fatalf("selected agents = %#v, want none", result.Selection.SelectedAgents)
	}
	if result.Plan.Outcome != reviewplan.OutcomeComment {
		t.Fatalf("outcome = %q, want comment when no reviewer ran", result.Plan.Outcome)
	}
	if !strings.Contains(result.Plan.RollupMarkdown, "no reviewer ran for this change") {
		t.Fatalf("rollup does not explain the withheld approval:\n%s", result.Plan.RollupMarkdown)
	}
}

func TestSelectionOnlyAcceptsRenameSourcePath(t *testing.T) {
	ctx := context.Background()
	provider, req := dryRunHarness(t)
	removeRepoAgentFixture(provider)

	gitCommandMustSucceed(t, provider.fixtureRepoDir, "mv", "main.go", "renamed.go")
	gitCommandMustSucceed(t, provider.fixtureRepoDir, "commit", "-m", "rename main")
	provider.pr.Head.SHA = gitCommandMustSucceed(t, provider.fixtureRepoDir, "rev-parse", "HEAD")
	provider.diff.Raw = gitCommandMustSucceed(t, provider.fixtureRepoDir, "diff", "--find-renames=0%", provider.pr.Base.SHA, provider.pr.Head.SHA) + "\n" + smallDiff("other.go")

	selectionPayload := `{
		"schema_version": 1,
		"selected_agents": [{
			"agent_id": "harness:reviewer",
			"rationale": "the rename source is visible in the diff",
			"files": ["main.go", "other.go"]
		}],
		"thread_actions": [],
		"reasoning": "cite the rename source path"
	}`
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionPayload, 10, 2))
	// A validation retry would consume this; the request count asserts it is unused.
	adapter.Queue(fakeLLMResult("selection-session-retry", selectionPayload, 10, 2))

	result, err := selectionOnlyForTest(ctx, Options{
		Provider: provider,
		Adapter:  adapter,
		Now:      fixedNow,
	}, selectionRequestFromReview(req, t.TempDir()))
	if err != nil {
		t.Fatalf("SelectionOnly: %v", err)
	}
	if len(adapter.Requests()) != 1 {
		t.Fatalf("adapter requests = %d, want one selection request with no validation retry", len(adapter.Requests()))
	}
	if len(result.Selection.SelectedAgents) != 1 {
		t.Fatalf("selected agents = %#v, want harness:reviewer", result.Selection.SelectedAgents)
	}
	// The rename source is not a reviewer obligation, so the assignment filter
	// drops it and glob coverage backfills the head path.
	if !reflect.DeepEqual(result.Selection.SelectedAgents[0].Files, []string{"other.go", "renamed.go"}) {
		t.Fatalf("assigned files = %#v, want reviewable head paths", result.Selection.SelectedAgents[0].Files)
	}
}

func TestSelectionOnlyAcceptsDeletedPathsWithSpaces(t *testing.T) {
	ctx := context.Background()
	provider, req := dryRunHarness(t)
	removeRepoAgentFixture(provider)

	deleted := []string{"data/2024-06-08 - a.json", "data/2024-06-08 - b.json"}
	repoDir := provider.fixtureRepoDir
	gitCommandMustSucceed(t, repoDir, "checkout", "main")
	for _, path := range deleted {
		writeFile(t, filepath.Join(repoDir, path), "{}\n")
	}
	gitCommandMustSucceed(t, repoDir, "add", "data")
	gitCommandMustSucceed(t, repoDir, "commit", "-m", "add dated files")
	provider.pr.Base.SHA = gitCommandMustSucceed(t, repoDir, "rev-parse", "HEAD")
	gitCommandMustSucceed(t, repoDir, "checkout", "-B", "feature")
	gitCommandMustSucceed(t, repoDir, append([]string{"rm", "--"}, deleted...)...)
	gitCommandMustSucceed(t, repoDir, "commit", "-m", "delete dated files")
	provider.pr.Head.SHA = gitCommandMustSucceed(t, repoDir, "rev-parse", "HEAD")
	provider.diff.Raw = gitCommandOutput(t, repoDir, "diff", provider.pr.Base.SHA, provider.pr.Head.SHA)

	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", `{
		"schema_version": 1,
		"selected_agents": [],
		"thread_actions": [],
		"reasoning": "the diff only deletes files"
	}`, 10, 2))

	result, err := selectionOnlyForTest(ctx, Options{
		Provider: provider,
		Adapter:  adapter,
		Now:      fixedNow,
	}, selectionRequestFromReview(req, t.TempDir()))
	if err != nil {
		t.Fatalf("SelectionOnly: %v", err)
	}
	if !reflect.DeepEqual(result.ChangedFiles, deleted) {
		t.Fatalf("changed files = %#v, want %#v", result.ChangedFiles, deleted)
	}
}

func TestDryRunReviewerFindingOnDeletedPathIsDecoded(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)

	gitCommandMustSucceed(t, provider.fixtureRepoDir, "rm", "main.go")
	gitCommandMustSucceed(t, provider.fixtureRepoDir, "commit", "-m", "delete main")
	provider.pr.Head.SHA = gitCommandMustSucceed(t, provider.fixtureRepoDir, "rev-parse", "HEAD")
	provider.diff.Raw = deletionDiff("main.go") + smallDiff("other.go")

	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSON("harness:reviewer", "other.go"), 10, 2))
	adapter.Queue(fakeLLMResult("reviewer-session", `{
		"schema_version": 1,
		"agent_id": "harness:reviewer",
		"inspected_files": ["other.go"],
		"skipped_files": [],
		"constraints": [],
		"findings": [{
			"severity": "major",
			"file_path": "main.go",
			"anchor": {"kind": "file"},
			"body": "deleting main.go breaks other.go"
		}]
	}`, 20, 4))
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("comment", []string{"finding-1"}), 30, 6))

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-deleted-finding" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if len(result.ReviewerFailures) != 0 {
		t.Fatalf("reviewer failures = %#v, want a decoded finding on the deleted path", result.ReviewerFailures)
	}
	if len(result.Findings) != 1 || result.Findings[0].FilePath != "main.go" {
		t.Fatalf("findings = %#v, want one finding on the deleted main.go", result.Findings)
	}
}

func TestDryRunReviewerFindingOnRenameSourcePathIsDecoded(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)

	gitCommandMustSucceed(t, provider.fixtureRepoDir, "mv", "main.go", "renamed.go")
	gitCommandMustSucceed(t, provider.fixtureRepoDir, "commit", "-m", "rename main")
	provider.pr.Head.SHA = gitCommandMustSucceed(t, provider.fixtureRepoDir, "rev-parse", "HEAD")
	provider.diff.Raw = gitCommandMustSucceed(t, provider.fixtureRepoDir, "diff", "--find-renames=0%", provider.pr.Base.SHA, provider.pr.Head.SHA)

	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSON("harness:reviewer", "renamed.go"), 10, 2))
	adapter.Queue(fakeLLMResult("reviewer-session", `{
		"schema_version": 1,
		"agent_id": "harness:reviewer",
		"inspected_files": ["renamed.go"],
		"skipped_files": [],
		"constraints": [],
		"findings": [{
			"severity": "major",
			"file_path": "main.go",
			"anchor": {"kind": "file"},
			"body": "the rename drops a caller of main.go"
		}]
	}`, 20, 4))
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("comment", []string{"finding-1"}), 30, 6))

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-rename-source-finding" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if len(result.ReviewerFailures) != 0 {
		t.Fatalf("reviewer failures = %#v, want a decoded finding on the rename source", result.ReviewerFailures)
	}
	if len(result.Findings) != 1 {
		t.Fatalf("findings = %#v, want one finding anchored from the rename source", result.Findings)
	}
}

func TestDryRunReviewerFindingOutsideAssignmentIsRejected(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	// The reviewer's **/*.go globs keep schema.sql out of its assignment, so the
	// file belongs to whichever reviewer owns SQL, never to this one.
	provider.diff.Raw = smallDiff("other.go") + smallDiff("schema.sql")

	reviewerPayload := `{
		"schema_version": 1,
		"agent_id": "harness:reviewer",
		"inspected_files": ["other.go"],
		"skipped_files": [],
		"constraints": [],
		"findings": [{
			"severity": "major",
			"file_path": "schema.sql",
			"anchor": {"kind": "file"},
			"body": "schema.sql belongs to another reviewer"
		}]
	}`
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("selection-session", selectionJSON("harness:reviewer", "other.go"), 10, 2))
	adapter.Queue(fakeLLMResult("reviewer-session", reviewerPayload, 20, 4))
	// The decode gate rejects the payload, so the reviewer gets one retry.
	adapter.Queue(fakeLLMResult("reviewer-session-retry", reviewerPayload, 20, 4))
	adapter.Queue(fakeLLMResult("rollup-session", rollupJSON("comment", []string{}), 30, 6))

	result, err := dryRunForTest(ctx, Options{
		Provider:        provider,
		Adapter:         adapter,
		Store:           store,
		Layout:          statepaths.NewLayout(t.TempDir(), t.TempDir()),
		Now:             fixedNow,
		NewRunID:        func() string { return "run-unassigned-finding" },
		NewSessionRowID: sequence("session"),
		NewFindingID:    findingSequence("finding"),
		NewActionID:     actionSequence(),
		MaxConcurrency:  1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if len(result.Findings) != 0 {
		t.Fatalf("findings = %#v, want none: schema.sql is outside the reviewer assignment", result.Findings)
	}
	if len(result.ReviewerFailures) != 1 || result.ReviewerFailures[0].AgentID != "harness:reviewer" {
		t.Fatalf("reviewer failures = %#v, want the unassigned-path payload rejected", result.ReviewerFailures)
	}
}

func TestRebaseReviewerCohortWithReviewablePathsExcludesDeletedFiles(t *testing.T) {
	req := Request{Profile: testProfile(""), ProfileName: "default"}
	cohort := ledger.ReviewerCohort{Adapter: "fake-llm", Members: []ledger.ReviewerCohortMember{{
		AgentID: "shared:general", AssignmentMode: ledger.ReviewerAssignmentBroad,
		Model: "claude-sonnet-5-6", Effort: "medium",
	}}}
	catalog := agents.Catalog{Agents: []agents.Agent{{ID: "shared:general", ModelTier: "medium", Effort: "medium"}}}
	changed := reviewablePatchPaths([]FilePatch{
		{Path: "main.go"},
		{OldPath: "removed.go", Path: "removed.go", Deleted: true},
	})

	selection, _, err := rebaseReviewerCohort(req, catalog, cohort, changed, 0, "fake-llm")
	if err != nil {
		t.Fatalf("rebaseReviewerCohort: %v", err)
	}
	if len(selection.SelectedAgents) != 1 || !reflect.DeepEqual(selection.SelectedAgents[0].Files, []string{"main.go"}) {
		t.Fatalf("rebased selection = %#v, want only retained file", selection.SelectedAgents)
	}
}

func TestBuildReviewerCoverageUsesTypedToolEvidenceInsteadOfModelConstraint(t *testing.T) {
	got := buildReviewerCoverage(
		[]llm.SelectedAgent{{AgentID: "harness:reviewer", Files: []string{"main.go"}}},
		[]llm.Findings{{
			AgentID:        "harness:reviewer",
			InspectedFiles: []string{"main.go"},
			Constraints:    []string{"cr_diff: fixed diff unavailable"},
		}},
		nil,
		[]string{"main.go"},
		nil,
		map[string]*llm.ReviewerToolEvidence{
			"harness:reviewer": {DiffStatus: llm.DiffToolStatusSucceeded},
		},
	)
	if len(got) != 1 {
		t.Fatalf("coverage entries = %#v", got)
	}
	if got[0].Status != reviewerCoverageCompleteBroad || got[0].Diagnostic != "" {
		t.Fatalf("coverage = %#v, want complete coverage from successful typed evidence", got[0])
	}
	if !reflect.DeepEqual(got[0].Constraints, []string{"cr_diff: fixed diff unavailable"}) {
		t.Fatalf("constraints = %#v, want unmodified reviewer constraints", got[0].Constraints)
	}
}

func TestReviewerToolDiagnosticNormalizesPreciseFailure(t *testing.T) {
	got := reviewerToolDiagnostic(&llm.ReviewerToolEvidence{
		DiffStatus:     llm.DiffToolStatusFailed,
		DiffDiagnostic: "fixed diff: open /private/artifacts/run/diff.patch: no such file or directory",
	}, "")
	want := "cr_diff: fixed diff: open <path> no such file or directory"
	if got != want {
		t.Fatalf("reviewerToolDiagnostic = %q, want %q", got, want)
	}
}

func TestReviewerToolDiagnosticMarksDiffNotInvokedIncomplete(t *testing.T) {
	if got := reviewerToolDiagnostic(&llm.ReviewerToolEvidence{DiffStatus: llm.DiffToolStatusNotInvoked}, t.TempDir()); got != "cr_diff: not invoked" {
		t.Fatalf("reviewerToolDiagnostic = %q, want not invoked diagnostic", got)
	}
}

func TestBuildReviewerCoverageMarksAssignedScopeMissing(t *testing.T) {
	result, err := llm.DecodeFindings([]byte(`{"schema_version":1,"agent_id":"harness:reviewer","inspected_files":["main.go","main.go"],"findings":[]}`), llm.FindingsOptions{
		KnownAgents:  map[string]bool{"harness:reviewer": true},
		ChangedFiles: map[string]bool{"main.go": true, "other.go": true},
		NewFindingID: findingSequence("unused"),
	})
	if err != nil {
		t.Fatalf("DecodeFindings: %v", err)
	}
	got := buildReviewerCoverage(
		[]llm.SelectedAgent{{AgentID: "harness:reviewer", AllowedFiles: []string{"main.go", "other.go"}}},
		[]llm.Findings{result},
		nil,
		[]string{"main.go", "other.go"},
		nil,
	)
	if len(got) != 1 {
		t.Fatalf("coverage entries = %#v", got)
	}
	if got[0].Status != reviewerCoverageIncompleteSkipped ||
		got[0].Diagnostic != "assigned review coverage remains unresolved" ||
		!reflect.DeepEqual(got[0].MissingFiles, []string{"other.go"}) {
		t.Fatalf("coverage = %#v, want incomplete missing other.go", got[0])
	}
}

func TestReviewerScopesSeparateReadAccessFromExpectedCoverage(t *testing.T) {
	changed := []string{"api.go", "main.go", "schema.sql"}
	if got := reviewerAssignmentScope(llm.SelectedAgent{
		Files:        []string{"main.go"},
		AllowedFiles: []string{"schema.sql"},
	}, changed); !reflect.DeepEqual(got, []string{"schema.sql"}) {
		t.Fatalf("allowed-files scope = %#v, want allowed files", got)
	}
	if got := reviewerAssignmentScope(llm.SelectedAgent{Files: []string{"main.go"}}, changed); !reflect.DeepEqual(got, []string{"main.go"}) {
		t.Fatalf("broad coverage scope = %#v, want selected files", got)
	}
	assignmentScope := reviewerAssignmentScope(llm.SelectedAgent{AllowedFiles: []string{"schema.sql"}}, changed)
	contract := findingsOutputContract("agent-1", assignmentScope)
	contractAllowedValues, ok := contract.AllowedValues.(map[string]any)
	if !ok {
		t.Fatalf("contract allowed values type = %T, want map", contract.AllowedValues)
	}
	if _, ok := contractAllowedValues["changed_files"]; ok {
		t.Fatalf("contract duplicated changed_files metadata: %#v", contractAllowedValues)
	}
	if !strings.Contains(strings.Join(contract.Instructions, "\n"), "assignment.scope_indices") {
		t.Fatalf("contract instructions = %#v, want authoritative scope indices", contract.Instructions)
	}
	_, err := llm.DecodeFindings([]byte(`{
		"schema_version": 1,
		"agent_id": "agent-1",
		"inspected_files": ["schema.sql"],
		"findings": [{
			"severity": "major",
			"file_path": "api.go",
			"anchor": {"kind": "file"},
			"body": "outside assignment"
		}]
	}`), llm.FindingsOptions{
		KnownAgents:  map[string]bool{"agent-1": true},
		ChangedFiles: stringSet(assignmentScope),
		NewFindingID: findingSequence("scope"),
	})
	if err == nil || !strings.Contains(err.Error(), "not in changed files") {
		t.Fatalf("DecodeFindings outside assignment error = %v, want not in changed files", err)
	}
}

func TestReviewerManifestKeepsFileAndAllowedIndicesSeparateFromScope(t *testing.T) {
	ctx := context.Background()
	provider, req := dryRunHarness(t)
	provider.diff.Raw = smallDiff("main.go") + smallDiff("other.go")
	adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
	adapter.Queue(fakeLLMResult("dossier-summary", discussionSummaryJSON(nil, nil), 4, 1))
	adapter.Queue(fakeLLMResult("selection", selectionJSON("harness:reviewer", "main.go"), 5, 1))
	result, err := selectionOnlyForTest(ctx, Options{Provider: provider, Adapter: adapter, Now: fixedNow}, selectionRequestFromReview(req, t.TempDir()))
	if err != nil {
		t.Fatalf("SelectionOnly: %v", err)
	}
	var agent agents.Agent
	for _, candidate := range result.Catalog.Agents {
		if candidate.ID == "harness:reviewer" {
			agent = candidate
			break
		}
	}
	if agent.ID == "" {
		t.Fatal("harness:reviewer not found in resolved catalog")
	}
	selected := llm.SelectedAgent{AgentID: agent.ID, Files: []string{"main.go", "other.go"}, AllowedFiles: []string{"main.go"}}
	prompt, _, err := buildReviewerPrompt(result.Artifacts, result.PR, selected, agent, []string{"main.go", "other.go"})
	if err != nil {
		t.Fatalf("buildReviewerPrompt: %v", err)
	}
	var payload struct {
		FileManifest promptFileManifest       `json:"file_manifest"`
		Assignment   reviewerPromptAssignment `json:"assignment"`
	}
	if err := json.Unmarshal([]byte(prompt), &payload); err != nil {
		t.Fatalf("decode reviewer prompt: %v", err)
	}
	if !reflect.DeepEqual(promptManifestPaths(payload.FileManifest), []string{"main.go", "other.go"}) ||
		!reflect.DeepEqual(payload.Assignment.FileIndices, []int{0, 1}) ||
		!reflect.DeepEqual(payload.Assignment.AllowedFileIndices, []int{0}) ||
		!reflect.DeepEqual(payload.Assignment.ScopeIndices, []int{0}) {
		t.Fatalf("reviewer manifest/indices = %#v / %#v, want both assignment rows but main.go-only scope", payload.FileManifest, payload.Assignment)
	}
	if !strings.Contains(strings.Join(findingsOutputContract(agent.ID, []string{"main.go"}).Instructions, "\n"), "context only") {
		t.Fatal("reviewer contract does not identify out-of-scope file_indices as context only")
	}
	_, err = llm.DecodeFindings([]byte(`{"schema_version":1,"agent_id":"harness:reviewer","inspected_files":["main.go"],"findings":[{"severity":"major","file_path":"other.go","anchor":{"kind":"file"},"body":"outside scope"}]}`), llm.FindingsOptions{
		KnownAgents: map[string]bool{agent.ID: true}, ChangedFiles: stringSet(reviewerAssignmentScope(selected, []string{"main.go", "other.go"})), NewFindingID: findingSequence("scope"),
	})
	if err == nil || !strings.Contains(err.Error(), "not in changed files") {
		t.Fatalf("out-of-scope finding error = %v, want unchanged validator rejection", err)
	}
	coverage := buildReviewerCoverage([]llm.SelectedAgent{selected}, []llm.Findings{{AgentID: agent.ID, InspectedFiles: []string{"main.go"}}}, nil, []string{"main.go", "other.go"}, nil)
	if len(coverage) == 0 || !reflect.DeepEqual(coverage[0].Scope, []string{"main.go"}) {
		t.Fatalf("coverage = %#v, want authoritative main.go-only reviewer scope", coverage)
	}
	for _, entry := range coverage {
		if slices.Contains(entry.Scope, "other.go") {
			t.Fatalf("coverage widened allowed scope to context-only other.go: %#v", coverage)
		}
	}
}

func TestMetadataHeavyDryRunKeepsPromptsCompactAndComplete(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	removeRepoAgentFixture(provider)
	dir := t.TempDir()
	writeRequiredAgentForGlob(t, dir, "go", "**/*.go")
	writeRequiredAgentForGlob(t, dir, "sql", "**/*.sql")
	trustCurrentTempFixtures(t)
	req.Profile.AgentSources = []string{dir}

	const fileCount, renameCount = 2500, 500
	paths := make([]string, 0, fileCount)
	goPaths := make([]string, 0, fileCount/2)
	sqlPaths := make([]string, 0, fileCount/2)
	var diff strings.Builder
	for i := 0; i < fileCount; i++ {
		ext := "go"
		if i%2 == 1 {
			ext = "sql"
		}
		path := fmt.Sprintf("internal/synthetic/%05d/%s/src/file-%05d.%s", i, strings.Repeat("x", 62), i, ext)
		if len(path) < 100 || len(path) > 115 {
			t.Fatalf("synthetic path length = %d, want approximately 110", len(path))
		}
		paths = append(paths, path)
		if ext == "go" {
			goPaths = append(goPaths, path)
		} else {
			sqlPaths = append(sqlPaths, path)
		}
		if i < renameCount {
			oldPath := strings.Replace(path, "file-", "legacy-file-", 1)
			diff.WriteString(contentChangingRenameDiff(oldPath, path))
		} else {
			diff.WriteString(smallDiff(path))
		}
	}
	provider.diff.Raw = diff.String()
	adapter := &metadataHeavyAdapter{FakeAdapter: &llm.FakeAdapter{NameValue: "fake-llm"}}
	result, err := dryRunForTest(ctx, Options{
		Provider: provider, Adapter: adapter, Store: store,
		Layout: statepaths.NewLayout(t.TempDir(), t.TempDir()), Now: fixedNow,
		NewRunID: func() string { return "run-metadata-heavy" }, NewSessionRowID: sequence("session"),
		NewFindingID: findingSequence("finding"), NewActionID: actionSequence(), MaxConcurrency: 1,
	}, req)
	if err != nil {
		t.Fatalf("DryRun metadata-heavy input: %v", err)
	}
	if result.Plan.Outcome != reviewplan.OutcomeApproved {
		t.Fatalf("plan outcome = %q, want approve for complete coverage", result.Plan.Outcome)
	}
	if len(result.ReviewerCoverage) != 2 {
		t.Fatalf("reviewer coverage entries = %d, want two", len(result.ReviewerCoverage))
	}
	for _, entry := range result.ReviewerCoverage {
		if entry.Status != reviewerCoverageCompleteBroad && entry.Status != reviewerCoverageCompleteConstrained {
			t.Fatalf("coverage for %s = %q, want a complete coverage status", entry.AgentID, entry.Status)
		}
	}
	requests := adapter.Requests()
	if len(requests) != 4 {
		t.Fatalf("adapter requests = %d, want selection/two reviewers/rollup", len(requests))
	}
	var selectionPayload struct {
		FileManifest   promptFileManifest     `json:"file_manifest"`
		Agents         []selectionAgentPrompt `json:"agents"`
		OutputContract outputContract         `json:"output_contract"`
	}
	if err := json.Unmarshal([]byte(requests[0].Prompt), &selectionPayload); err != nil {
		t.Fatalf("decode selection prompt: %v", err)
	}
	if got := promptManifestPaths(selectionPayload.FileManifest); !reflect.DeepEqual(got, paths) {
		t.Fatalf("selection manifest retained %d rows or changed raw order", len(got))
	}
	if want := []string{"path", "old_path", "status", "additions", "deletions", "hunk_count", "binary", "reviewable", "verified_relocation"}; !reflect.DeepEqual(selectionPayload.FileManifest.Columns, want) {
		t.Fatalf("selection manifest columns = %#v, want %#v", selectionPayload.FileManifest.Columns, want)
	}
	if first := selectionPayload.FileManifest.Rows[0]; first[1] != strings.Replace(paths[0], "file-", "legacy-file-", 1) || first[2] != "renamed" {
		t.Fatalf("first rename row = %#v, want complete old-path and renamed metadata", first)
	}
	if first := selectionPayload.FileManifest.Rows[0]; first[8] != false {
		t.Fatalf("uncertified content-changing rename row = %#v, want verified_relocation=false", first)
	}
	if ordinary := selectionPayload.FileManifest.Rows[renameCount]; ordinary[2] != "modified" || ordinary[3] != float64(1) || ordinary[4] != float64(1) || ordinary[5] != float64(1) || ordinary[7] != true {
		t.Fatalf("ordinary row metadata = %#v, want status/stats and reviewable flag", ordinary)
	}
	if len(selectionPayload.Agents) != 2 || len(selectionPayload.Agents[0].RequiredFileIndices) != len(goPaths) || len(selectionPayload.Agents[1].RequiredFileIndices) != len(sqlPaths) {
		t.Fatalf("required-agent indices = %#v, want complete matching path indices", selectionPayload.Agents)
	}
	if values, ok := selectionPayload.OutputContract.AllowedValues.(map[string]any); ok {
		if _, duplicate := values["changed_files"]; duplicate {
			t.Fatal("selection output contract duplicated changed-file path metadata")
		}
	}
	if _, duplicate := func() (json.RawMessage, bool) {
		var root map[string]json.RawMessage
		_ = json.Unmarshal([]byte(requests[0].Prompt), &root)
		value, ok := root["changed_files"]
		return value, ok
	}(); duplicate {
		t.Fatal("selection prompt duplicated changed-file path metadata at top level")
	}
	for requestIndex, request := range requests {
		if len(request.Prompt) > defaultMaxPromptBytes {
			t.Fatalf("request %d prompt bytes = %d, exceeds default %d", requestIndex, len(request.Prompt), defaultMaxPromptBytes)
		}
		phase := "reviewer"
		if requestIndex == 0 {
			phase = "selection"
		} else if requestIndex == len(requests)-1 {
			phase = "rollup"
		}
		details := promptBudgetDetails(phase, request.Prompt, defaultMaxPromptBytes)
		sectionParts := make([]string, 0, len(details.sections)+1)
		for _, section := range details.sections {
			sectionParts = append(sectionParts, fmt.Sprintf("%s=%d", section.Name, section.Bytes))
		}
		sectionParts = append(sectionParts, fmt.Sprintf("envelope=%d", len(request.Prompt)-sumPromptSectionBytes(details.sections)))
		t.Logf("phase=%s bytes=%d sections=%s", phase, len(request.Prompt), strings.Join(sectionParts, ","))
	}

	var oldProjection map[string]any
	if err := json.Unmarshal([]byte(requests[0].Prompt), &oldProjection); err != nil {
		t.Fatalf("decode old selector projection: %v", err)
	}
	oldProjection["changed_files"] = paths
	contract := oldProjection["output_contract"].(map[string]any)
	allowed := contract["allowed_values"].(map[string]any)
	allowed["changed_files"] = paths
	for _, item := range oldProjection["agents"].([]any) {
		promptAgent := item.(map[string]any)
		var required []string
		for _, rawIndex := range promptAgent["required_file_indices"].([]any) {
			index := int(rawIndex.(float64))
			required = append(required, paths[index])
		}
		promptAgent["required_files"] = required
		delete(promptAgent, "required_file_indices")
	}
	oldStyle, err := json.MarshalIndent(oldProjection, "", "  ")
	if err != nil {
		t.Fatalf("marshal old selector projection: %v", err)
	}
	if len(oldStyle) <= defaultMaxPromptBytes {
		t.Fatalf("old-style selector projection = %d bytes, want above default budget %d", len(oldStyle), defaultMaxPromptBytes)
	}
	t.Logf("old-style selector projection bytes=%d exceeds default=%d", len(oldStyle), defaultMaxPromptBytes)
}

func TestOversizedReviewerPromptPersistsReceiptBeforeReviewerStart(t *testing.T) {
	ctx := context.Background()
	store := openPipelineStore(t)
	defer closeStore(t, store)
	baselineStore := openPipelineStore(t)
	defer closeStore(t, baselineStore)
	const sentinel = "REVIEWER_PRIVATE_SENTINEL"
	agentDir := t.TempDir()
	writeRequiredAgentForGlob(t, agentDir, "reviewer", "**/*.go")
	writeFile(t, filepath.Join(agentDir, "harness", "reviewer", "prompt.md"), strings.Repeat(sentinel+" ", 1200))
	trustCurrentTempFixtures(t)

	baselineProvider, baselineReq := dryRunHarness(t)
	removeRepoAgentFixture(baselineProvider)
	baselineReq.Profile.AgentSources = []string{agentDir}
	baselineAdapter := &metadataHeavyAdapter{FakeAdapter: &llm.FakeAdapter{NameValue: "fake-llm"}}
	_, err := dryRunForTest(ctx, Options{
		Provider: baselineProvider, Adapter: baselineAdapter, Store: baselineStore,
		Layout: statepaths.NewLayout(t.TempDir(), t.TempDir()), Now: fixedNow,
		NewRunID: func() string { return "run-reviewer-budget-baseline" }, NewSessionRowID: sequence("baseline-session"),
		NewFindingID: findingSequence("baseline-finding"), NewActionID: actionSequence(),
		Budget: ContextBudget{MaxPromptBytes: -1}, MaxConcurrency: 1,
	}, baselineReq)
	if err != nil {
		t.Fatalf("unbounded baseline DryRun: %v", err)
	}
	baselineRequests := baselineAdapter.Requests()
	if len(baselineRequests) < 3 {
		t.Fatalf("baseline adapter requests = %d, want selection, reviewer, and rollup", len(baselineRequests))
	}
	selectionBytes := len(baselineRequests[0].Prompt)
	var reviewerBytes int
	for _, request := range baselineRequests {
		var payload struct {
			Schema string `json:"schema"`
		}
		if err := json.Unmarshal([]byte(request.Prompt), &payload); err != nil {
			t.Fatalf("decode baseline prompt schema: %v", err)
		}
		if payload.Schema == "findings" {
			reviewerBytes = len(request.Prompt)
		}
	}
	if reviewerBytes <= selectionBytes {
		t.Fatalf("reviewer prompt bytes=%d, selection prompt bytes=%d; want reviewer-specific content to exceed selection", reviewerBytes, selectionBytes)
	}

	provider, req := dryRunHarness(t)
	removeRepoAgentFixture(provider)
	req.Profile.AgentSources = []string{agentDir}
	adapter := &metadataHeavyAdapter{FakeAdapter: &llm.FakeAdapter{NameValue: "fake-llm"}}
	_, err = dryRunForTest(ctx, Options{
		Provider: provider, Adapter: adapter, Store: store,
		Layout: statepaths.NewLayout(t.TempDir(), t.TempDir()), Now: fixedNow,
		NewRunID: func() string { return "run-reviewer-budget-rejected" }, NewSessionRowID: sequence("rejected-session"),
		NewFindingID: findingSequence("rejected-finding"), NewActionID: actionSequence(),
		Budget: ContextBudget{MaxPromptBytes: selectionBytes}, MaxConcurrency: 1,
	}, req)
	if err == nil || !strings.Contains(err.Error(), "context budget exceeded for reviewer:") {
		t.Fatalf("DryRun oversized reviewer error = %v, want reviewer budget rejection", err)
	}
	if strings.Contains(err.Error(), sentinel) || strings.Contains(err.Error(), "claude-sonnet") || strings.Contains(err.Error(), agentDir) {
		t.Fatalf("reviewer budget error leaked private prompt/path/model data: %v", err)
	}
	requests := adapter.Requests()
	if len(requests) != 1 || !strings.Contains(requests[0].Prompt, `"schema":"selection"`) || len(adapter.Resumes()) != 0 {
		t.Fatalf("adapter starts/resumes after reviewer rejection = %#v/%#v, want only the allowed selection start", requests, adapter.Resumes())
	}
	run, getErr := store.GetRun(ctx, "run-reviewer-budget-rejected")
	if getErr != nil {
		t.Fatalf("GetRun after reviewer budget rejection: %v", getErr)
	}
	receipt, receiptData := readPromptBudgetReceiptForTest(t, run.ArtifactPath, reviewerTaskID("harness:reviewer"))
	if receipt.Phase != "reviewer" || receipt.LimitBytes != selectionBytes || receipt.TotalBytes <= receipt.LimitBytes {
		t.Fatalf("reviewer budget receipt = %#v", receipt)
	}
	if strings.Contains(string(receiptData), sentinel) || strings.Contains(string(receiptData), agentDir) || strings.Contains(string(receiptData), "claude-sonnet") {
		t.Fatalf("reviewer budget receipt leaked private prompt/path/model data: %s", receiptData)
	}
	if _, exists, metadataErr := llmlifecycle.ReadMetadata(lifecyclePaths(ArtifactPathsFromDir(run.ArtifactPath)), reviewerTaskID("harness:reviewer")); metadataErr != nil {
		t.Fatalf("read reviewer lifecycle metadata after preflight rejection: %v", metadataErr)
	} else if exists {
		t.Fatal("reviewer lifecycle metadata exists despite pre-provider budget rejection")
	}
}

type metadataHeavyAdapter struct {
	*llm.FakeAdapter
}

func (a *metadataHeavyAdapter) Start(ctx context.Context, req llm.Request) (llm.Stream, error) {
	var payload struct {
		Schema     string                   `json:"schema"`
		Agents     []selectionAgentPrompt   `json:"agents"`
		Manifest   promptFileManifest       `json:"file_manifest"`
		Assignment reviewerPromptAssignment `json:"assignment"`
	}
	if err := json.Unmarshal([]byte(req.Prompt), &payload); err != nil {
		return nil, fmt.Errorf("decode fake metadata-heavy prompt: %w", err)
	}
	var output string
	var sessionID string
	switch payload.Schema {
	case "selection":
		rows := make([]map[string]any, 0, len(payload.Agents))
		for _, agent := range payload.Agents {
			files, err := promptManifestPathsAt(payload.Manifest, agent.RequiredFileIndices)
			if err != nil {
				return nil, err
			}
			rows = append(rows, map[string]any{"agent_id": agent.ID, "rationale": "Required matching files", "files": files})
		}
		encoded, err := json.Marshal(map[string]any{
			"schema_version":  1,
			"selected_agents": rows,
			"thread_actions":  []any{},
			"reasoning":       "Select each required_on_match reviewer for its matching paths.",
		})
		if err != nil {
			return nil, err
		}
		output = string(encoded)
		sessionID = "metadata-heavy-selection"
	case "findings":
		files, err := promptManifestPathsAt(payload.Manifest, payload.Assignment.ScopeIndices)
		if err != nil {
			return nil, err
		}
		output = coverageOnlyJSON(payload.Assignment.AgentID, files, nil)
		sessionID = "metadata-heavy-reviewer-" + strings.ReplaceAll(payload.Assignment.AgentID, ":", "-")
	case "rollup":
		output = rollupJSON("approve", findingIDsFromPrompt(req.Prompt))
		sessionID = "metadata-heavy-rollup"
	default:
		output = discussionSummaryJSON(nil, nil)
		sessionID = "metadata-heavy-dossier"
	}
	a.Queue(fakeLLMResult(sessionID, output, 8, 1))
	return a.FakeAdapter.Start(ctx, req)
}

func promptManifestPathsAt(manifest promptFileManifest, indices []int) ([]string, error) {
	paths := make([]string, 0, len(indices))
	for _, index := range indices {
		if index < 0 || index >= len(manifest.Rows) || len(manifest.Rows[index]) == 0 {
			return nil, fmt.Errorf("manifest index %d is out of range", index)
		}
		path, ok := manifest.Rows[index][0].(string)
		if !ok {
			return nil, fmt.Errorf("manifest path at index %d is not a string", index)
		}
		paths = append(paths, path)
	}
	return paths, nil
}

func sumPromptSectionBytes(sections []promptBudgetSection) int {
	var total int
	for _, section := range sections {
		total += section.Bytes
	}
	return total
}

func TestRebaseReviewerCohortKeepsOrderAndDropsEmptyScopeCalls(t *testing.T) {
	catalog := agents.Catalog{Agents: []agents.Agent{
		{ID: "repo:go", ModelTier: "medium", Effort: "medium", FileGlobs: []string{"**/*.go"}},
		{ID: "repo:docs", ModelTier: "medium", Effort: "medium", FileGlobs: []string{"docs/**"}},
	}}
	cohort := ledger.ReviewerCohort{Adapter: "fake-llm", Members: []ledger.ReviewerCohortMember{
		{AgentID: "repo:docs", AssignmentMode: ledger.ReviewerAssignmentScoped, Files: []string{"docs/old.md"}, AllowedFiles: []string{"docs/old.md"}, Model: "claude-sonnet-5-6", Effort: "medium"},
		{AgentID: "repo:go", AssignmentMode: ledger.ReviewerAssignmentScoped, Files: []string{"old.go"}, AllowedFiles: []string{"old.go"}, Model: "claude-sonnet-5-6", Effort: "medium", ProviderSessionID: "go-session"},
	}}
	req := Request{Profile: testProfile(""), ProfileName: "default"}

	selection, resumes, err := rebaseReviewerCohort(req, catalog, cohort, []string{"main.go"}, 0, "fake-llm")
	if err != nil {
		t.Fatalf("rebaseReviewerCohort: %v", err)
	}
	want := []llm.SelectedAgent{{AgentID: "repo:go", Rationale: "reused reviewer cohort", Files: []string{"main.go"}, AllowedFiles: []string{"main.go"}}}
	if !reflect.DeepEqual(selection.SelectedAgents, want) {
		t.Fatalf("selected agents = %#v, want %#v", selection.SelectedAgents, want)
	}
	if !reflect.DeepEqual(resumes, map[string]string{"repo:go": "go-session"}) {
		t.Fatalf("reviewer resumes = %#v, want exact saved session", resumes)
	}
}

func TestRebaseReviewerCohortRemovesPersistedExcludedFiles(t *testing.T) {
	catalog := agents.Catalog{Agents: []agents.Agent{{
		ID:        "frontend:accessibility",
		ModelTier: "medium",
		Effort:    "medium",
		FileGlobs: []string{"**/*.tsx", "!**/*.test.*"},
	}}}
	cohort := ledger.ReviewerCohort{Adapter: "fake-llm", Members: []ledger.ReviewerCohortMember{{
		AgentID:           "frontend:accessibility",
		AssignmentMode:    ledger.ReviewerAssignmentScoped,
		Files:             []string{"components/Button.tsx", "components/Button.test.tsx"},
		AllowedFiles:      []string{"components/Button.tsx", "components/Button.test.tsx"},
		Model:             "claude-sonnet-5-6",
		Effort:            "medium",
		ProviderSessionID: "accessibility-session",
	}}}
	req := Request{Profile: testProfile(""), ProfileName: "default"}
	changed := []string{"components/Button.tsx", "components/Button.test.tsx"}

	selection, resumes, err := rebaseReviewerCohort(req, catalog, cohort, changed, 0, "fake-llm")
	if err != nil {
		t.Fatalf("rebaseReviewerCohort: %v", err)
	}
	want := []string{"components/Button.tsx"}
	if len(selection.SelectedAgents) != 1 ||
		!reflect.DeepEqual(selection.SelectedAgents[0].Files, want) ||
		!reflect.DeepEqual(selection.SelectedAgents[0].AllowedFiles, want) {
		t.Fatalf("selection = %#v, want persisted excluded file removed", selection.SelectedAgents)
	}
	if !reflect.DeepEqual(resumes, map[string]string{"frontend:accessibility": "accessibility-session"}) {
		t.Fatalf("resumes = %#v, want retained session for remaining assignment", resumes)
	}
}

func TestRebaseReviewerCohortMaterializesBroadScopeWithExclusions(t *testing.T) {
	catalog := agents.Catalog{Agents: []agents.Agent{{
		ID:        "frontend:accessibility",
		ModelTier: "medium",
		Effort:    "medium",
		FileGlobs: []string{"**/*.tsx", "!**/*.test.*"},
	}}}
	cohort := ledger.ReviewerCohort{Adapter: "fake-llm", Members: []ledger.ReviewerCohortMember{{
		AgentID:        "frontend:accessibility",
		AssignmentMode: ledger.ReviewerAssignmentBroad,
		Model:          "claude-sonnet-5-6",
		Effort:         "medium",
	}}}
	req := Request{Profile: testProfile(""), ProfileName: "default"}
	changed := []string{"components/Button.tsx", "components/Button.test.tsx"}

	selection, _, err := rebaseReviewerCohort(req, catalog, cohort, changed, 0, "fake-llm")
	if err != nil {
		t.Fatalf("rebaseReviewerCohort: %v", err)
	}
	want := []string{"components/Button.tsx"}
	if len(selection.SelectedAgents) != 1 ||
		!reflect.DeepEqual(selection.SelectedAgents[0].Files, want) ||
		!reflect.DeepEqual(selection.SelectedAgents[0].AllowedFiles, want) {
		t.Fatalf("selection = %#v, want saved broad exclusion scope materialized as %#v", selection.SelectedAgents, want)
	}
}

func TestRebaseReviewerCohortRoutesBroadExclusionsToScopedReviewer(t *testing.T) {
	catalog := agents.Catalog{Agents: []agents.Agent{
		{
			ID:        "frontend:accessibility",
			ModelTier: "medium",
			Effort:    "medium",
			FileGlobs: []string{"**/*.tsx", "!**/*.test.*"},
		},
		{
			ID:        "frontend:tests",
			ModelTier: "medium",
			Effort:    "medium",
			FileGlobs: []string{"**/*.test.*"},
		},
	}}
	cohort := ledger.ReviewerCohort{Adapter: "fake-llm", Members: []ledger.ReviewerCohortMember{
		{
			AgentID:        "frontend:accessibility",
			AssignmentMode: ledger.ReviewerAssignmentBroad,
			Model:          "claude-sonnet-5-6",
			Effort:         "medium",
		},
		{
			AgentID:        "frontend:tests",
			AssignmentMode: ledger.ReviewerAssignmentScoped,
			Model:          "claude-sonnet-5-6",
			Effort:         "medium",
		},
	}}
	req := Request{Profile: testProfile(""), ProfileName: "default"}
	changed := []string{"components/Button.tsx", "components/Button.test.tsx"}

	selection, _, err := rebaseReviewerCohort(req, catalog, cohort, changed, 0, "fake-llm")
	if err != nil {
		t.Fatalf("rebaseReviewerCohort: %v", err)
	}
	want := []llm.SelectedAgent{
		{
			AgentID:      "frontend:accessibility",
			Rationale:    "reused reviewer cohort",
			Files:        []string{"components/Button.tsx"},
			AllowedFiles: []string{"components/Button.tsx"},
		},
		{
			AgentID:      "frontend:tests",
			Rationale:    "reused reviewer cohort",
			Files:        []string{"components/Button.test.tsx"},
			AllowedFiles: []string{"components/Button.test.tsx"},
		},
	}
	if !reflect.DeepEqual(selection.SelectedAgents, want) {
		t.Fatalf("selected agents = %#v, want %#v", selection.SelectedAgents, want)
	}
}

func TestRebaseReviewerCohortAssignsNewFilesToPersistedBroadMember(t *testing.T) {
	req := Request{Profile: testProfile(""), ProfileName: "default"}
	cohort := ledger.ReviewerCohort{Adapter: "fake-llm", Members: []ledger.ReviewerCohortMember{{
		AgentID: "shared:general", AssignmentMode: ledger.ReviewerAssignmentBroad, Files: []string{"old.go"}, Model: "claude-sonnet-5-6", Effort: "medium",
	}}}
	catalog := agents.Catalog{Agents: []agents.Agent{{ID: "shared:general", ModelTier: "medium", Effort: "medium"}}}

	selection, _, err := rebaseReviewerCohort(req, catalog, cohort, []string{"main.go", "schema.sql"}, 0, "fake-llm")
	if err != nil {
		t.Fatalf("rebaseReviewerCohort: %v", err)
	}
	want := []string{"main.go", "schema.sql"}
	if len(selection.SelectedAgents) != 1 || !reflect.DeepEqual(selection.SelectedAgents[0].Files, want) || len(selection.SelectedAgents[0].AllowedFiles) != 0 {
		t.Fatalf("broad rebased selection = %#v, want files %#v without access constraint", selection.SelectedAgents, want)
	}
}

func TestRebaseReviewerCohortLeavesInherentlyUnmatchedFilesUnassigned(t *testing.T) {
	req := Request{Profile: testProfile(""), ProfileName: "default"}
	cohort := ledger.ReviewerCohort{Adapter: "fake-llm", Members: []ledger.ReviewerCohortMember{{
		AgentID: "repo:go", AssignmentMode: ledger.ReviewerAssignmentScoped,
		Files: []string{"main.go"}, AllowedFiles: []string{"main.go"},
		Model: "claude-sonnet-5-6", Effort: "medium", ProviderSessionID: "go-session",
	}}}
	catalog := agents.Catalog{Agents: []agents.Agent{{
		ID: "repo:go", ModelTier: "medium", Effort: "medium", FileGlobs: []string{"**/*.go"},
	}}}

	selection, resumes, err := rebaseReviewerCohort(req, catalog, cohort, []string{"main.go", ".github/workflows/ci.yml"}, 0, "fake-llm")
	if err != nil {
		t.Fatalf("rebaseReviewerCohort: %v", err)
	}
	want := []llm.SelectedAgent{{
		AgentID: "repo:go", Rationale: "reused reviewer cohort",
		Files: []string{"main.go"}, AllowedFiles: []string{"main.go"},
	}}
	if !reflect.DeepEqual(selection.SelectedAgents, want) {
		t.Fatalf("selected agents = %#v, want %#v", selection.SelectedAgents, want)
	}
	if !reflect.DeepEqual(resumes, map[string]string{"repo:go": "go-session"}) {
		t.Fatalf("reviewer resumes = %#v, want exact saved session", resumes)
	}
	coverage := buildReviewerCoverage(
		selection.SelectedAgents,
		[]llm.Findings{{AgentID: "repo:go", InspectedFiles: []string{"main.go"}}},
		nil,
		[]string{"main.go", ".github/workflows/ci.yml"},
		nil,
	)
	if len(coverage) != 2 || coverage[1].AgentID != "unassigned" || coverage[1].Status != reviewerCoverageIncompleteUnassigned ||
		!reflect.DeepEqual(coverage[1].SkippedFiles, []string{".github/workflows/ci.yml"}) {
		t.Fatalf("coverage = %#v, want workflow file unassigned", coverage)
	}
}

func TestReuseReviewerCohortRejectsFileCoveredByBroadCatalogAgent(t *testing.T) {
	req := Request{Profile: testProfile(""), ProfileName: "default"}
	cohort := ledger.ReviewerCohort{Adapter: "fake-llm", Members: []ledger.ReviewerCohortMember{{
		AgentID: "repo:go", AssignmentMode: ledger.ReviewerAssignmentScoped,
		Files: []string{"main.go"}, AllowedFiles: []string{"main.go"},
		Model: "claude-sonnet-5-6", Effort: "medium",
	}}}
	catalog := agents.Catalog{Agents: []agents.Agent{
		{ID: "repo:go", ModelTier: "medium", Effort: "medium", FileGlobs: []string{"**/*.go"}},
		{ID: "shared:general", ModelTier: "medium", Effort: "medium"},
	}}

	_, _, _, err := reuseReviewerCohort(req, catalog, cohort, []string{"main.go", ".github/workflows/ci.yml"}, 0, "fake-llm", fixedNow())
	if err == nil || !strings.Contains(err.Error(), ".github/workflows/ci.yml") || !strings.Contains(err.Error(), "--fresh-session") {
		t.Fatalf("reuseReviewerCohort error = %v, want broad catalog coverage to retain fresh-session guidance", err)
	}
}

func TestRebaseReviewerCohortOnlyInherentlyUnmatchedFileRemainsUnassigned(t *testing.T) {
	req := Request{Profile: testProfile(""), ProfileName: "default"}
	cohort := ledger.ReviewerCohort{Adapter: "fake-llm", Members: []ledger.ReviewerCohortMember{{
		AgentID: "repo:go", AssignmentMode: ledger.ReviewerAssignmentScoped,
		Files: []string{"main.go"}, AllowedFiles: []string{"main.go"},
		Model: "claude-sonnet-5-6", Effort: "medium",
	}}}
	catalog := agents.Catalog{Agents: []agents.Agent{{
		ID: "repo:go", ModelTier: "medium", Effort: "medium", FileGlobs: []string{"**/*.go"},
	}}}
	changedFiles := []string{".github/workflows/ci.yml"}

	selection, resumes, err := rebaseReviewerCohort(req, catalog, cohort, changedFiles, 0, "fake-llm")
	if err != nil {
		t.Fatalf("rebaseReviewerCohort: %v", err)
	}
	if len(selection.SelectedAgents) != 0 || len(resumes) != 0 {
		t.Fatalf("reused cohort selection = %#v resumes = %#v, want no assigned reviewers or resumes", selection.SelectedAgents, resumes)
	}
	coverage := buildReviewerCoverage(selection.SelectedAgents, nil, nil, changedFiles, nil)
	wantCoverage := []reviewplan.ReviewerCoverageSummary{{
		AgentID:      "unassigned",
		Status:       reviewerCoverageIncompleteUnassigned,
		SkippedFiles: changedFiles,
		Diagnostic:   "changed files were not assigned to a selected reviewer",
	}}
	if !reflect.DeepEqual(coverage, wantCoverage) {
		t.Fatalf("coverage = %#v, want exactly %#v", coverage, wantCoverage)
	}
	plan, err := reviewplan.Build(reviewplan.Request{
		PostMode: reviewplan.PostModeDryRun,
		Rollup:   review.Rollup{ReviewEvent: review.ReviewEventApprove},
		RunSummary: reviewplan.RunSummary{
			ReviewerCoverage: coverage,
		},
		Now:         fixedNow,
		NewActionID: actionSequence(),
	})
	if err != nil {
		t.Fatalf("reviewplan.Build: %v", err)
	}
	if plan.Outcome == reviewplan.OutcomeApproved {
		t.Fatalf("plan outcome = %q, want incomplete coverage to prevent approval", plan.Outcome)
	}
}

func TestPersistReviewerCohortTreatsFilesOnlyAssignmentAsScoped(t *testing.T) {
	store := openPipelineStore(t)
	defer closeStore(t, store)
	ctx := context.Background()
	provider, req := dryRunHarness(t)
	run := allocateLiveRun(t, store, provider, req, "run-files-only-scope")
	scope := ledger.ReviewerCohortScope{PRKey: run.PRKey, Profile: req.ProfileName, PostingIdentity: runlifecycle.PostingKey(req.PostingIdentity)}
	catalog := agents.Catalog{Agents: []agents.Agent{{ID: "repo:go", ModelTier: "medium", Effort: "medium", FileGlobs: []string{"**/*.go"}}}}
	selection := llm.Selection{SelectedAgents: []llm.SelectedAgent{{AgentID: "repo:go", Files: []string{"main.go"}}}}

	if err := persistReviewerCohort(ctx, Options{Store: store, Adapter: &llm.FakeAdapter{NameValue: "fake-llm"}}, req, scope, catalog, selection, fixedNow()); err != nil {
		t.Fatalf("persistReviewerCohort: %v", err)
	}
	cohort, err := store.GetReviewerCohort(ctx, scope)
	if err != nil {
		t.Fatalf("GetReviewerCohort: %v", err)
	}
	if len(cohort.Members) != 1 || cohort.Members[0].AssignmentMode != ledger.ReviewerAssignmentScoped {
		t.Fatalf("cohort members = %#v, want files-only scoped assignment", cohort.Members)
	}
	rebased, _, err := rebaseReviewerCohort(req, catalog, cohort, []string{"main.go"}, 0, "fake-llm")
	if err != nil {
		t.Fatalf("rebaseReviewerCohort: %v", err)
	}
	if len(rebased.SelectedAgents) != 1 || !reflect.DeepEqual(rebased.SelectedAgents[0].AllowedFiles, []string{"main.go"}) {
		t.Fatalf("rebased selection = %#v, want scoped Files fallback", rebased.SelectedAgents)
	}
}

func TestRestoreOrchestratorSessionFromInterruptedRunUsesLatestChainSession(t *testing.T) {
	store := openPipelineStore(t)
	defer closeStore(t, store)
	provider, req := dryRunHarness(t)
	run := allocateLiveRun(t, store, provider, req, "interrupted-orchestrator")
	artifacts := ArtifactPathsFromDir(run.ArtifactPath)
	for _, session := range []ledger.Session{
		{SessionRowID: "selection", RunID: run.RunID, ProviderSessionID: "selection-session", Role: ledger.SessionRoleOrchestrator, Adapter: "fake", Model: "model", StartedAt: fixedNow()},
		{SessionRowID: "dossier", RunID: run.RunID, ProviderSessionID: "dossier-session", Role: ledger.SessionRoleOrchestrator, Adapter: "fake", Model: "model", StartedAt: fixedNow().Add(time.Second)},
	} {
		if err := store.InsertSession(context.Background(), session); err != nil {
			t.Fatalf("InsertSession: %v", err)
		}
	}
	for _, meta := range []llmlifecycle.Metadata{
		{TaskID: orchestratorSelectionStage, Phase: "selection", SessionRowID: "selection"},
		{TaskID: dossierSummaryTaskID, Phase: "dossier", SessionRowID: "dossier"},
	} {
		if err := llmlifecycle.WriteMetadata(lifecyclePaths(artifacts), meta); err != nil {
			t.Fatalf("WriteMetadata(%s): %v", meta.TaskID, err)
		}
	}
	state := namedSessionState{enabled: true, supportsResume: true, currentProviderSessionID: "older-session"}
	if err := restoreOrchestratorSessionFromRun(context.Background(), store, run.RunID, artifacts, &state); err != nil {
		t.Fatalf("restoreOrchestratorSessionFromRun: %v", err)
	}
	if state.resumeID() != "selection-session" {
		t.Fatalf("restored orchestrator session = %q, want selection session instead of newer dossier", state.resumeID())
	}
	if err := store.InsertSession(context.Background(), ledger.Session{
		SessionRowID: "thread", RunID: run.RunID, ProviderSessionID: "thread-session", Role: ledger.SessionRoleOrchestrator,
		Adapter: "fake", Model: "model", StartedAt: fixedNow().Add(2 * time.Second),
	}); err != nil {
		t.Fatalf("InsertSession(thread): %v", err)
	}
	if err := llmlifecycle.WriteMetadata(lifecyclePaths(artifacts), llmlifecycle.Metadata{
		TaskID: "thread-analysis-thread-1", Phase: string(stagemodel.StageThreadAnalysis), SessionRowID: "thread",
	}); err != nil {
		t.Fatalf("WriteMetadata(thread): %v", err)
	}
	if err := restoreOrchestratorSessionFromRun(context.Background(), store, run.RunID, artifacts, &state); err != nil {
		t.Fatalf("restoreOrchestratorSessionFromRun after thread: %v", err)
	}
	if state.resumeID() != "thread-session" {
		t.Fatalf("restored orchestrator session = %q, want latest thread session", state.resumeID())
	}
}

func TestReuseReviewerCohortRejectsIncompatibleOrUncoveredState(t *testing.T) {
	req := Request{Profile: testProfile(""), ProfileName: "default"}
	cohort := ledger.ReviewerCohort{Adapter: "old-adapter", Members: []ledger.ReviewerCohortMember{{
		AgentID: "repo:go", AssignmentMode: ledger.ReviewerAssignmentScoped, Model: "claude-sonnet-5-6", Effort: "medium",
	}}}
	catalog := agents.Catalog{Agents: []agents.Agent{{ID: "repo:go", ModelTier: "medium", Effort: "medium", FileGlobs: []string{"**/*.go"}}}}

	for _, tc := range []struct {
		name       string
		adapter    string
		files      []string
		maxAgents  int
		wantDetail string
	}{
		{name: "runtime", adapter: "new-adapter", files: []string{"main.go"}, wantDetail: "--fresh-session"},
		{name: "uncovered", adapter: "old-adapter", files: []string{"schema.sql"}, wantDetail: "uncovered"},
		{name: "max agents", adapter: "old-adapter", files: []string{"main.go"}, maxAgents: 0, wantDetail: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := cohort
			candidateCatalog := catalog
			if tc.name == "uncovered" {
				candidateCatalog.Agents = append(candidateCatalog.Agents, agents.Agent{
					ID: "repo:sql", ModelTier: "medium", Effort: "medium", FileGlobs: []string{"**/*.sql"},
				})
			}
			if tc.name == "max agents" {
				candidate.Members = append(candidate.Members, ledger.ReviewerCohortMember{AgentID: "repo:other", AssignmentMode: ledger.ReviewerAssignmentBroad, Model: "claude-sonnet-5-6", Effort: "medium"})
				candidateCatalog.Agents = append(candidateCatalog.Agents, agents.Agent{ID: "repo:other", ModelTier: "medium", Effort: "medium"})
				tc.maxAgents = 1
				tc.wantDetail = "--max-agents"
			}
			_, _, _, err := reuseReviewerCohort(req, candidateCatalog, candidate, tc.files, tc.maxAgents, tc.adapter, fixedNow())
			if err == nil || !strings.Contains(err.Error(), tc.wantDetail) || !strings.Contains(err.Error(), "--fresh-session") {
				t.Fatalf("reuseReviewerCohort error = %v, want %q and fresh-session guidance", err, tc.wantDetail)
			}
		})
	}
}

func TestBuildReviewerCoverageAllowsBroadReviewerSplitAssignments(t *testing.T) {
	got := buildReviewerCoverage(
		[]llm.SelectedAgent{
			{AgentID: "harness:alpha", Files: []string{"main.go"}},
			{AgentID: "harness:beta", Files: []string{"other.go"}},
		},
		[]llm.Findings{
			{AgentID: "harness:alpha", InspectedFiles: []string{"main.go"}},
			{AgentID: "harness:beta", InspectedFiles: []string{"other.go"}},
		},
		nil,
		[]string{"main.go", "other.go"},
		nil,
	)
	if len(got) != 2 {
		t.Fatalf("coverage entries = %#v, want two reviewer entries", got)
	}
	for _, entry := range got {
		if entry.Status != reviewerCoverageCompleteBroad {
			t.Fatalf("coverage entry = %#v, want complete broad", entry)
		}
	}
}

func TestBuildReviewerCoverageIgnoresSkippedFilesOutsideAssignmentScope(t *testing.T) {
	got := buildReviewerCoverage(
		[]llm.SelectedAgent{{AgentID: "harness:reviewer", Files: []string{"main.go"}}},
		[]llm.Findings{{AgentID: "harness:reviewer", InspectedFiles: []string{"main.go"}, SkippedFiles: []string{"other.go"}}},
		nil,
		[]string{"main.go", "other.go"},
		nil,
	)
	if len(got) != 2 {
		t.Fatalf("coverage entries = %#v, want reviewer plus unassigned other.go", got)
	}
	if got[0].AgentID != "harness:reviewer" || got[0].Status != reviewerCoverageCompleteBroad {
		t.Fatalf("reviewer coverage = %#v, want complete broad for assigned scope", got[0])
	}
	if len(got[0].SkippedFiles) != 0 {
		t.Fatalf("reviewer skipped files = %#v, want outside-assignment skipped file filtered", got[0].SkippedFiles)
	}
	if got[1].AgentID != "unassigned" || got[1].Status != reviewerCoverageIncompleteUnassigned {
		t.Fatalf("unassigned coverage = %#v, want other.go unassigned", got[1])
	}
}

func TestDryRunContextBudgetFailures(t *testing.T) {
	tests := []struct {
		name   string
		budget int
		mutate func(t *testing.T, provider *readOnlyProvider, req *Request, adapter *llm.FakeAdapter)
		want   string
		runID  string
		queue  func(adapter *llm.FakeAdapter)
	}{
		{
			name:   "selection default model",
			budget: 100,
			mutate: func(t *testing.T, _ *readOnlyProvider, req *Request, _ *llm.FakeAdapter) {
				t.Helper()
				dir := t.TempDir()
				writeAgent(t, dir, "harness", "reviewer", strings.Repeat("large ", 80), "prompt")
				trustCurrentTempFixtures(t)
				req.Profile.AgentSources = []string{dir}
			},
			want:  "context budget exceeded for selection:",
			runID: "run-budget-selection-default",
		},
		{
			name:   "selection override model",
			budget: 100,
			mutate: func(t *testing.T, _ *readOnlyProvider, req *Request, _ *llm.FakeAdapter) {
				t.Helper()
				dir := t.TempDir()
				writeAgent(t, dir, "harness", "reviewer", strings.Repeat("large ", 80), "prompt")
				trustCurrentTempFixtures(t)
				req.Profile.AgentSources = []string{dir}
				req.SelectionModelOverride = "bench-model"
			},
			want:  "context budget exceeded for selection:",
			runID: "run-budget-selection-override",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			store := openPipelineStore(t)
			defer closeStore(t, store)
			provider, req := dryRunHarness(t)
			adapter := &llm.FakeAdapter{NameValue: "fake-llm"}
			if tt.mutate != nil {
				tt.mutate(t, provider, &req, adapter)
			}
			if tt.queue != nil {
				tt.queue(adapter)
			}
			layout := statepaths.NewLayout(t.TempDir(), t.TempDir())
			_, err := dryRunForTest(ctx, Options{
				Provider:        provider,
				Adapter:         adapter,
				Store:           store,
				Layout:          layout,
				Now:             fixedNow,
				NewRunID:        func() string { return tt.runID },
				NewSessionRowID: sequence("session"),
				NewFindingID:    findingSequence("finding"),
				NewActionID:     actionSequence(),
				Budget:          ContextBudget{MaxPromptBytes: tt.budget},
				MaxConcurrency:  1,
			}, req)
			if err == nil {
				t.Fatal("DryRun error = nil, want budget failure")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("DryRun error = %v, want substring %q", err, tt.want)
			}
			if len(adapter.Requests()) != 0 || len(adapter.Resumes()) != 0 {
				t.Fatalf("DryRun adapter starts/resumes = %#v/%#v, want no LLM work after selection rejection", adapter.Requests(), adapter.Resumes())
			}
			run, getErr := store.GetRun(ctx, tt.runID)
			if getErr != nil {
				t.Fatalf("GetRun after selection budget rejection: %v", getErr)
			}
			receipt, receiptData := readPromptBudgetReceiptForTest(t, run.ArtifactPath, orchestratorSelectionStage)
			if receipt.Phase != "selection" || receipt.LimitBytes != tt.budget || strings.Contains(string(receiptData), "claude-sonnet") || strings.Contains(string(receiptData), "bench-model") {
				t.Fatalf("DryRun selection receipt = %#v data=%s", receipt, receiptData)
			}
		})
	}
}

func TestSessionRowIDForFindingRequiresReviewerSession(t *testing.T) {
	finding := reviewplan.AnchoredFinding{FindingID: "finding-1"}
	if got, err := sessionRowIDForFinding(finding, map[review.FindingID]string{"finding-1": "session-1"}); err != nil || got != "session-1" {
		t.Fatalf("sessionRowIDForFinding = %q, %v; want session-1 nil", got, err)
	}
	if _, err := sessionRowIDForFinding(finding, map[review.FindingID]string{"other": "session-1"}); err == nil {
		t.Fatal("sessionRowIDForFinding missing error = nil, want invariant failure")
	}
	if _, err := sessionRowIDForFinding(finding, map[review.FindingID]string{"finding-1": "  "}); err == nil {
		t.Fatal("sessionRowIDForFinding blank error = nil, want invariant failure")
	}
}

type readOnlyProvider struct {
	pr                gitprovider.PR
	diff              gitprovider.UnifiedDiff
	diffCalls         int
	diffBetween       gitprovider.UnifiedDiff
	diffBetweenCalls  []shaPair
	files             map[fileKey][]byte
	fileCalls         []fileKey
	trees             map[fileKey][]gitprovider.TreeEntry
	treeCalls         []fileKey
	threads           []gitprovider.InlineThread
	reviews           []gitprovider.Review
	issueComments     []gitprovider.IssueComment
	threadCalls       int
	reviewCalls       int
	issueCommentCalls int
	caps              gitprovider.ProviderCaps
	onGetPR           func()
	fixtureRepoDir    string
}

type shaPair struct {
	baseSHA string
	headSHA string
}

type promptAwareAdapter struct {
	mu       sync.Mutex
	requests []llm.Request
}

func (a *promptAwareAdapter) Name() string {
	return "prompt-aware"
}

func (a *promptAwareAdapter) SupportsResume() bool {
	return false
}

func (a *promptAwareAdapter) ReviewerWorkspaceMode() llm.ReviewerWorkspaceMode {
	return llm.ReviewerWorkspaceWrite
}

func (a *promptAwareAdapter) SupportsCacheAccounting() bool {
	return false
}

func (a *promptAwareAdapter) SupportsCostReporting() bool {
	return false
}

func (a *promptAwareAdapter) Quota(context.Context) (llm.Quota, bool, error) {
	return llm.Quota{}, false, nil
}

func (a *promptAwareAdapter) Resume(context.Context, string, llm.Request) (llm.Stream, error) {
	return nil, errors.New("resume unsupported")
}

func (a *promptAwareAdapter) Start(_ context.Context, req llm.Request) (llm.Stream, error) {
	a.mu.Lock()
	a.requests = append(a.requests, req)
	a.mu.Unlock()

	switch {
	case strings.Contains(req.Prompt, `"schema":"selection"`):
		return staticStream{sessionID: "selection-session", output: `{
			"schema_version": 1,
			"selected_agents": [
				{"agent_id":"harness:alpha","rationale":"main","files":["main.go"]},
				{"agent_id":"harness:beta","rationale":"other","files":["other.go"]}
			],
			"thread_actions": [],
			"reasoning": "two agents"
		}`}, nil
	case strings.Contains(req.Prompt, `"schema":"rollup"`):
		return staticStream{sessionID: "rollup-session", output: rollupJSON("comment", findingIDsFromPrompt(req.Prompt))}, nil
	case strings.Contains(req.Prompt, "harness:alpha"):
		return staticStream{sessionID: "alpha-session", output: findingsJSON("harness:alpha", "main.go", "major", 2, "Alpha finding")}, nil
	case strings.Contains(req.Prompt, "harness:beta"):
		return staticStream{sessionID: "beta-session", output: findingsJSON("harness:beta", "other.go", "major", 2, "Beta finding")}, nil
	default:
		return nil, fmt.Errorf("unexpected prompt: %s", req.Prompt)
	}
}

func findingIDsFromPrompt(prompt string) []string {
	matches := regexp.MustCompile(`finding-\d+`).FindAllString(prompt, -1)
	seen := map[string]bool{}
	ids := make([]string, 0, len(matches))
	for _, match := range matches {
		if seen[match] {
			continue
		}
		seen[match] = true
		ids = append(ids, match)
	}
	return ids
}

func (a *promptAwareAdapter) Requests() []llm.Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]llm.Request(nil), a.requests...)
}

type reviewerIsolationAdapter struct {
	mu                         sync.Mutex
	requests                   []llm.Request
	supportsResume             bool
	betaAttempts               int
	betaProviderErr            error
	betaRetrySawCleanWorkspace bool
	reviewerBarrier            *reviewerStartBarrier
}

func (a *reviewerIsolationAdapter) Name() string {
	return "reviewer-isolation"
}

func (a *reviewerIsolationAdapter) SupportsResume() bool {
	return a.supportsResume
}

func (a *reviewerIsolationAdapter) ReviewerWorkspaceMode() llm.ReviewerWorkspaceMode {
	return llm.ReviewerWorkspaceWrite
}

func (a *reviewerIsolationAdapter) SupportsCacheAccounting() bool {
	return false
}

func (a *reviewerIsolationAdapter) SupportsCostReporting() bool {
	return false
}

func (a *reviewerIsolationAdapter) Quota(context.Context) (llm.Quota, bool, error) {
	return llm.Quota{}, false, nil
}

func (a *reviewerIsolationAdapter) Resume(context.Context, string, llm.Request) (llm.Stream, error) {
	return nil, errors.New("unexpected reviewer resume")
}

func (a *reviewerIsolationAdapter) Start(_ context.Context, req llm.Request) (llm.Stream, error) {
	a.mu.Lock()
	a.requests = append(a.requests, req)
	a.mu.Unlock()

	switch {
	case strings.Contains(req.Prompt, `"schema":"selection"`):
		return staticStream{sessionID: "selection-session", output: selectionJSONForAgents("main.go", "harness:alpha", "harness:beta", "harness:gamma")}, nil
	case strings.Contains(req.Prompt, `"schema":"rollup"`):
		return staticStream{sessionID: "rollup-session", output: rollupJSON("comment", findingIDsFromPrompt(req.Prompt))}, nil
	case strings.Contains(req.Prompt, `"id":"harness:alpha"`):
		a.waitReviewerStart("harness:alpha")
		return staticStream{sessionID: "alpha-session", output: findingsJSON("harness:alpha", "main.go", "major", 2, "alpha finding")}, nil
	case strings.Contains(req.Prompt, `"id":"harness:beta"`):
		a.waitReviewerStart("harness:beta")
		if a.betaProviderErr != nil {
			return staticStream{sessionID: "beta-provider-session", err: a.betaProviderErr}, nil
		}
		a.mu.Lock()
		a.betaAttempts++
		attempt := a.betaAttempts
		a.mu.Unlock()
		if req.ReviewerWorkspace != nil {
			markerPath := filepath.Join(req.ReviewerWorkspace.RepoDir, "beta-attempt-marker")
			if attempt == 1 {
				if err := os.WriteFile(markerPath, []byte("dirty"), 0o600); err != nil {
					return nil, err
				}
			} else {
				_, err := os.Stat(markerPath)
				a.mu.Lock()
				a.betaRetrySawCleanWorkspace = errors.Is(err, os.ErrNotExist)
				a.mu.Unlock()
			}
		}
		sessionID := "beta-session"
		if attempt > 1 {
			sessionID = "beta-retry-session"
		}
		return staticStream{sessionID: sessionID, output: `{"schema_version": 1, "agent_id": "harness:beta", "findings": [`}, nil
	case strings.Contains(req.Prompt, `"id":"harness:gamma"`):
		a.waitReviewerStart("harness:gamma")
		return staticStream{sessionID: "gamma-session", output: findingsJSON("harness:gamma", "main.go", "minor", 2, "gamma finding")}, nil
	default:
		return nil, fmt.Errorf("unexpected prompt: %s", req.Prompt)
	}
}

func (a *reviewerIsolationAdapter) Requests() []llm.Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]llm.Request(nil), a.requests...)
}

func (a *reviewerIsolationAdapter) waitReviewerStart(agentID string) {
	if a.reviewerBarrier != nil {
		a.reviewerBarrier.wait(agentID)
	}
}

func (a *reviewerIsolationAdapter) ReviewerStartedCount() int {
	if a.reviewerBarrier == nil {
		return 0
	}
	return a.reviewerBarrier.startedCount()
}

func (a *reviewerIsolationAdapter) BetaRetrySawCleanWorkspace() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.betaRetrySawCleanWorkspace
}

type reviewerStartBarrier struct {
	mu      sync.Mutex
	want    int
	started map[string]bool
	release chan struct{}
	closed  bool
}

func newReviewerStartBarrier(want int) *reviewerStartBarrier {
	return &reviewerStartBarrier{
		want:    want,
		started: map[string]bool{},
		release: make(chan struct{}),
	}
}

func (b *reviewerStartBarrier) wait(agentID string) {
	b.mu.Lock()
	if !b.started[agentID] {
		b.started[agentID] = true
	}
	if !b.closed && len(b.started) >= b.want {
		close(b.release)
		b.closed = true
	}
	release := b.release
	b.mu.Unlock()
	<-release
}

func (b *reviewerStartBarrier) startedCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.started)
}

type staticStream struct {
	sessionID string
	output    string
	err       error
}

func (s staticStream) SessionID() string {
	return s.sessionID
}

func (s staticStream) Wait(context.Context) (llm.Response, error) {
	if s.err != nil {
		return llm.Response{DurationMS: 1}, s.err
	}
	return llm.Response{StructuredOutput: []byte(s.output), DurationMS: 1}, nil
}

type failingStore struct {
	*ledger.Store
	insertPlannedActionErr error
}

func (s *failingStore) InsertPlanningResult(ctx context.Context, findings []ledger.Finding, actions []ledger.PlannedAction) error {
	if s.insertPlannedActionErr != nil {
		return s.insertPlannedActionErr
	}
	return s.Store.InsertPlanningResult(ctx, findings, actions)
}

type completeFailingStore struct {
	*ledger.Store
	err error
}

func (s *completeFailingStore) CompleteRun(context.Context, string, ledger.Outcome, time.Time) error {
	return s.err
}

type fileKey struct {
	gitRef string
	path   string
}

func (p *readOnlyProvider) GetPR(context.Context, gitprovider.PRRef) (gitprovider.PR, error) {
	if p.onGetPR != nil {
		p.onGetPR()
	}
	return p.pr, nil
}

func (p *readOnlyProvider) GetDiff(context.Context, gitprovider.PRRef) (gitprovider.UnifiedDiff, error) {
	p.diffCalls++
	return p.diff, nil
}

func (p *readOnlyProvider) GetDiffBetweenRefs(_ context.Context, _ gitprovider.PRRef, baseSHA, headSHA string) (gitprovider.UnifiedDiff, error) {
	p.diffBetweenCalls = append(p.diffBetweenCalls, shaPair{baseSHA: baseSHA, headSHA: headSHA})
	return p.diffBetween, nil
}

func (p *readOnlyProvider) GetFileAtRef(_ context.Context, _ gitprovider.PRRef, gitRef string, path string) ([]byte, error) {
	p.fileCalls = append(p.fileCalls, fileKey{gitRef: gitRef, path: path})
	data, ok := p.files[fileKey{gitRef: gitRef, path: path}]
	if !ok {
		return nil, gitprovider.ErrNotFound
	}
	return append([]byte(nil), data...), nil
}

func (p *readOnlyProvider) ListTreeAtRef(_ context.Context, _ gitprovider.PRRef, gitRef string, path string) ([]gitprovider.TreeEntry, error) {
	p.treeCalls = append(p.treeCalls, fileKey{gitRef: gitRef, path: path})
	entries, ok := p.trees[fileKey{gitRef: gitRef, path: path}]
	if !ok {
		return nil, gitprovider.ErrNotFound
	}
	return append([]gitprovider.TreeEntry(nil), entries...), nil
}

func (p *readOnlyProvider) ListInlineThreads(context.Context, gitprovider.PRRef) ([]gitprovider.InlineThread, error) {
	p.threadCalls++
	return append([]gitprovider.InlineThread(nil), p.threads...), nil
}

func (p *readOnlyProvider) ListReviews(context.Context, gitprovider.PRRef) ([]gitprovider.Review, error) {
	p.reviewCalls++
	return append([]gitprovider.Review(nil), p.reviews...), nil
}

func (p *readOnlyProvider) ListIssueComments(context.Context, gitprovider.PRRef) ([]gitprovider.IssueComment, error) {
	p.issueCommentCalls++
	return append([]gitprovider.IssueComment(nil), p.issueComments...), nil
}

func (p *readOnlyProvider) Capabilities() gitprovider.ProviderCaps {
	return p.caps
}

func containsFileCall(calls []fileKey, want fileKey) bool {
	for _, call := range calls {
		if call == want {
			return true
		}
	}
	return false
}

type workbenchGitFixture struct {
	repoDir string
	baseSHA string
	headSHA string
	pr      gitprovider.PR
}

func newWorkbenchGitFixture(t *testing.T) workbenchGitFixture {
	t.Helper()
	ref := gitprovider.PRRef{Host: "github.com", Owner: "open-cli-collective", Repo: "codereview-cli", Number: 370}
	return newWorkbenchGitFixtureForRef(t, ref)
}

func newWorkbenchGitFixtureForRef(t *testing.T, ref gitprovider.PRRef) workbenchGitFixture {
	t.Helper()
	repoDir := t.TempDir()
	gitCommandMustSucceed(t, repoDir, "init", "-b", "main")
	gitCommandMustSucceed(t, repoDir, "config", "user.name", "Workbench Test")
	gitCommandMustSucceed(t, repoDir, "config", "user.email", "workbench@example.com")
	gitCommandMustSucceed(t, repoDir, "remote", "add", "origin", "git@github.com:open-cli-collective/codereview-cli.git")
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\n\nvar changed = false\n"), 0o600); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "other.go"), []byte("package main\n\nvar helper = true\n"), 0o600); err != nil {
		t.Fatalf("write other.go: %v", err)
	}
	gitCommandMustSucceed(t, repoDir, "add", "main.go", "other.go")
	gitCommandMustSucceed(t, repoDir, "commit", "-m", "base")
	baseSHA := strings.TrimSpace(gitCommandOutput(t, repoDir, "rev-parse", "HEAD"))
	gitCommandMustSucceed(t, repoDir, "checkout", "-b", "feature")
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\n\nvar changed = true\n"), 0o600); err != nil {
		t.Fatalf("update main.go: %v", err)
	}
	gitCommandMustSucceed(t, repoDir, "commit", "-am", "head")
	headSHA := strings.TrimSpace(gitCommandOutput(t, repoDir, "rev-parse", "HEAD"))

	return workbenchGitFixture{
		repoDir: repoDir,
		baseSHA: baseSHA,
		headSHA: headSHA,
		pr: gitprovider.PR{
			Ref:   ref,
			Title: "Workbench fixture",
			URL:   prURL(ref),
			State: gitprovider.PRStateOpen,
			Base: gitprovider.PRBranchRef{
				Host:  ref.Host,
				Owner: ref.Owner,
				Repo:  ref.Repo,
				Name:  "main",
				Ref:   "refs/heads/main",
				SHA:   baseSHA,
			},
			Head: gitprovider.PRBranchRef{
				Host:  ref.Host,
				Owner: ref.Owner,
				Repo:  ref.Repo,
				Name:  "feature",
				Ref:   "refs/heads/feature",
				SHA:   headSHA,
			},
		},
	}
}

func newPinnedReviewFixtureForRef(t *testing.T, ref gitprovider.PRRef) (workbenchGitFixture, string, string) {
	t.Helper()
	repoDir := t.TempDir()
	gitCommandMustSucceed(t, repoDir, "init", "-b", "main")
	gitCommandMustSucceed(t, repoDir, "config", "user.name", "Workbench Test")
	gitCommandMustSucceed(t, repoDir, "config", "user.email", "workbench@example.com")
	gitCommandMustSucceed(t, repoDir, "remote", "add", "origin", "git@github.com:open-cli-collective/codereview-cli.git")
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\n\nvar changed = false\n"), 0o600); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	gitCommandMustSucceed(t, repoDir, "add", "main.go")
	gitCommandMustSucceed(t, repoDir, "commit", "-m", "base")
	reviewBaseSHA := strings.TrimSpace(gitCommandOutput(t, repoDir, "rev-parse", "HEAD"))
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\n\nvar changed = maybe\n"), 0o600); err != nil {
		t.Fatalf("update main.go for review head: %v", err)
	}
	gitCommandMustSucceed(t, repoDir, "commit", "-am", "review head")
	reviewHeadSHA := strings.TrimSpace(gitCommandOutput(t, repoDir, "rev-parse", "HEAD"))
	gitCommandMustSucceed(t, repoDir, "checkout", "-b", "feature")
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\n\nvar changed = true\n"), 0o600); err != nil {
		t.Fatalf("update main.go for current head: %v", err)
	}
	gitCommandMustSucceed(t, repoDir, "commit", "-am", "current head")
	headSHA := strings.TrimSpace(gitCommandOutput(t, repoDir, "rev-parse", "HEAD"))

	return workbenchGitFixture{
		repoDir: repoDir,
		baseSHA: reviewHeadSHA,
		headSHA: headSHA,
		pr: gitprovider.PR{
			Ref:   ref,
			Title: "Pinned review fixture",
			URL:   prURL(ref),
			State: gitprovider.PRStateOpen,
			Base: gitprovider.PRBranchRef{
				Host:  ref.Host,
				Owner: ref.Owner,
				Repo:  ref.Repo,
				Name:  "main",
				Ref:   "refs/heads/main",
				SHA:   reviewHeadSHA,
			},
			Head: gitprovider.PRBranchRef{
				Host:  ref.Host,
				Owner: ref.Owner,
				Repo:  ref.Repo,
				Name:  "feature",
				Ref:   "refs/heads/feature",
				SHA:   headSHA,
			},
		},
	}, reviewBaseSHA, reviewHeadSHA
}

func gitCommandMustSucceed(t *testing.T, dir string, args ...string) string {
	t.Helper()
	return strings.TrimSpace(gitCommandOutput(t, dir, args...))
}

func gitCommandOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...) // #nosec G204 -- tests invoke git with fixed command names and structured arguments.
	cmd.Env = gittest.Env()
	if strings.TrimSpace(dir) != "" {
		cmd.Dir = dir
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

func configureWorkbenchFixtureForTest(_ context.Context, opts *Options, ref gitprovider.PRRef) {
	if opts.ResolveRepoRoot != nil && opts.GitCommand != nil {
		return
	}
	provider, ok := opts.Provider.(*readOnlyProvider)
	if !ok || strings.TrimSpace(provider.fixtureRepoDir) == "" {
		return
	}
	repoDir := provider.fixtureRepoDir
	if opts.ResolveRepoRoot == nil {
		opts.ResolveRepoRoot = func(context.Context) (string, error) {
			return repoDir, nil
		}
	}
	if opts.GitCommand == nil {
		opts.GitCommand = workbenchGitCommandForTest(ref, repoDir)
	}
}

func workbenchGitCommandForTest(ref gitprovider.PRRef, repoDir string) func(context.Context, string, ...string) ([]byte, error) {
	return func(ctx context.Context, dir string, args ...string) ([]byte, error) {
		cmdArgs := append([]string(nil), args...)
		if len(cmdArgs) >= 3 && cmdArgs[0] == "fetch" && cmdArgs[2] == fmt.Sprintf("https://%s/%s/%s.git", ref.Host, ref.Owner, ref.Repo) {
			cmdArgs[2] = repoDir
		}
		cmd := exec.CommandContext(ctx, "git", cmdArgs...) // #nosec G204 -- tests invoke git with fixed command names and structured arguments.
		cmd.Env = gittest.Env()
		if strings.TrimSpace(dir) != "" {
			cmd.Dir = dir
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			message := strings.TrimSpace(string(out))
			if message == "" {
				message = err.Error()
			}
			return nil, fmt.Errorf("git %s: %s", strings.Join(cmdArgs, " "), message)
		}
		return out, nil
	}
}

func dryRunHarness(t *testing.T) (*readOnlyProvider, Request) {
	t.Helper()
	ref := gitprovider.PRRef{Host: "github.com", Owner: "open-cli-collective", Repo: "codereview-cli", Number: 29}
	fixture := newWorkbenchGitFixtureForRef(t, ref)
	pr := fixture.pr
	pr.Title = "CR-20 dry-run"
	pr.Body = "Default PR body."
	pr.Author = gitprovider.Identity{Login: "author", ID: "author-id"}
	dir := t.TempDir()
	writeAgent(t, dir, "harness", "reviewer", "reviewer desc", "Review carefully.")
	trustCurrentTempFixtures(t)
	provider := &readOnlyProvider{
		pr:             pr,
		diff:           gitprovider.UnifiedDiff{Raw: smallDiff("main.go")},
		files:          map[fileKey][]byte{},
		trees:          map[fileKey][]gitprovider.TreeEntry{},
		caps:           gitprovider.ProviderCaps{NativeFileLevelComments: true, ThreadResolution: true},
		fixtureRepoDir: fixture.repoDir,
	}
	addRepoAgentFixture(provider)
	req := Request{
		PRRef:           ref,
		PRURL:           pr.URL,
		ProfileName:     "home",
		Profile:         testProfile(dir),
		PostingIdentity: gitprovider.Identity{Login: "review-bot", ID: "bot-id"},
	}
	return provider, req
}

func addRepoAgentFixture(provider *readOnlyProvider) {
	categoryPath := ".codereview/agents/repo"
	agentPath := categoryPath + "/guidance"
	provider.trees[fileKey{gitRef: provider.pr.Base.SHA, path: ".codereview/agents"}] = []gitprovider.TreeEntry{{Path: "repo", Type: "tree"}}
	provider.files[fileKey{gitRef: provider.pr.Base.SHA, path: categoryPath + "/index.yaml"}] = []byte("name: repo\ndescription: repo guidance category\nowner: owner\n")
	provider.trees[fileKey{gitRef: provider.pr.Base.SHA, path: categoryPath}] = []gitprovider.TreeEntry{{Path: agentPath, Type: "tree"}}
	provider.files[fileKey{gitRef: provider.pr.Base.SHA, path: agentPath + "/index.yaml"}] = []byte("name: guidance\ndescription: repo guidance desc\nmodel_tier: medium\neffort: medium\n")
	provider.files[fileKey{gitRef: provider.pr.Base.SHA, path: agentPath + "/prompt.md"}] = []byte("Review carefully.")
}

func removeRepoAgentFixture(provider *readOnlyProvider) {
	delete(provider.trees, fileKey{gitRef: provider.pr.Base.SHA, path: ".codereview/agents"})
	delete(provider.trees, fileKey{gitRef: provider.pr.Base.SHA, path: ".codereview/agents/repo"})
	delete(provider.files, fileKey{gitRef: provider.pr.Base.SHA, path: ".codereview/agents/repo/index.yaml"})
	delete(provider.files, fileKey{gitRef: provider.pr.Base.SHA, path: ".codereview/agents/repo/guidance/index.yaml"})
	delete(provider.files, fileKey{gitRef: provider.pr.Base.SHA, path: ".codereview/agents/repo/guidance/prompt.md"})
}

func selectionRequestFromReview(req Request, artifactDir string) SelectionRequest {
	return SelectionRequest{
		PRRef:                       req.PRRef,
		ProfileName:                 req.ProfileName,
		Profile:                     req.Profile,
		PostingIdentity:             req.PostingIdentity,
		AgentDirs:                   append([]string(nil), req.AgentDirs...),
		ArtifactDir:                 artifactDir,
		ReviewBaseSHA:               req.ReviewBaseSHA,
		ReviewHeadSHA:               req.ReviewHeadSHA,
		SelectionModelOverride:      req.SelectionModelOverride,
		SelectionEffortOverride:     req.SelectionEffortOverride,
		SelectionPromptInstructions: req.SelectionPromptInstructions,
	}
}

func trustCurrentTempFixtures(t *testing.T) {
	t.Helper()
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "system-temp"))
}

func initGitRepoForPipelineTest(t *testing.T, dir string) {
	t.Helper()
	initCmd := exec.Command("git", "init", dir) // #nosec G204 -- tests invoke git with fixed arguments.
	initCmd.Env = gittest.Env()
	if out, err := initCmd.CombinedOutput(); err != nil {
		t.Fatalf("git init %s: %v\n%s", dir, err, out)
	}
}

func allocateLiveRun(t *testing.T, store *ledger.Store, provider *readOnlyProvider, req Request, runID string) ledger.Run {
	t.Helper()
	prKey, err := statepaths.PRKey(req.PRRef.Host, req.PRRef.Owner, req.PRRef.Repo, req.PRRef.Number)
	if err != nil {
		t.Fatalf("PRKey: %v", err)
	}
	run, err := store.AllocateRun(context.Background(), ledger.AllocateRunParams{
		PRKey:           prKey,
		PRURL:           req.PRURL,
		RunID:           runID,
		SHA:             provider.pr.Head.SHA,
		BaseSHA:         provider.pr.Base.SHA,
		Profile:         req.ProfileName,
		PostingIdentity: req.PostingIdentity.Login,
		PostMode:        ledger.PostModeLive,
		StartedAt:       fixedNow(),
		ArtifactPath:    filepath.Join(t.TempDir(), runID),
	})
	if err != nil {
		t.Fatalf("AllocateRun: %v", err)
	}
	return run
}

func namedSessionForRequest(req Request, providerSessionID string) ledger.NamedSession {
	return ledger.NamedSession{
		Name:              req.SessionName,
		Profile:           req.ProfileName,
		Provider:          string(req.Profile.LLM.Provider),
		Adapter:           "fake-llm",
		Model:             "claude-sonnet-5-6",
		Host:              req.PRRef.Host,
		ProviderSessionID: providerSessionID,
		DurableSession:    true,
		CreatedAt:         fixedNow(),
		LastUsedAt:        fixedNow(),
	}
}

func testProfile(agentSource string) config.Profile {
	profile := config.Profile{
		Git: config.GitConfig{
			Host:       "github.com",
			AuthMode:   config.GitAuthModePAT,
			Credential: config.CredentialLocation{Store: config.LocalOSCredentialStoreID, Name: "codereview/home"},
		},
		LLM: config.LLMConfig{
			Provider: config.LLMProviderAnthropic,
			Auth:     config.LLMAuthSubscription,
			Adapter:  config.LLMAdapterClaudeCLI,
		},
		ReviewPolicy: config.ReviewPolicy{MajorEvent: config.ReviewMajorEventComment},
	}
	if agentSource != "" {
		profile.AgentSources = []string{agentSource}
	}
	return profile
}

func openPipelineStore(t *testing.T) *ledger.Store {
	t.Helper()
	statedirtest.Hermetic(t)
	store, err := ledger.Open(context.Background(), filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("ledger.Open: %v", err)
	}
	return store
}

func closeStore(t *testing.T, store *ledger.Store) {
	t.Helper()
	if err := store.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}
}

func sessionWithProviderID(sessions []ledger.Session, providerSessionID string) (ledger.Session, bool) {
	for _, session := range sessions {
		if session.ProviderSessionID == providerSessionID {
			return session, true
		}
	}
	return ledger.Session{}, false
}

type promptValidation struct {
	stage            string
	wants            []string
	requireWorkspace bool
}

type promptValidatingAdapter struct {
	base *llm.FakeAdapter

	mu          sync.Mutex
	validations []promptValidation
}

func newPromptValidatingAdapter(base *llm.FakeAdapter, validations ...promptValidation) *promptValidatingAdapter {
	return &promptValidatingAdapter{
		base:        base,
		validations: append([]promptValidation(nil), validations...),
	}
}

func (a *promptValidatingAdapter) Name() string {
	return a.base.Name()
}

func (a *promptValidatingAdapter) SupportsResume() bool {
	return a.base.SupportsResume()
}

func (a *promptValidatingAdapter) ReviewerWorkspaceMode() llm.ReviewerWorkspaceMode {
	return a.base.ReviewerWorkspaceMode()
}

func (a *promptValidatingAdapter) SupportsCacheAccounting() bool {
	return a.base.SupportsCacheAccounting()
}

func (a *promptValidatingAdapter) SupportsCostReporting() bool {
	return a.base.SupportsCostReporting()
}

func (a *promptValidatingAdapter) Quota(ctx context.Context) (llm.Quota, bool, error) {
	return a.base.Quota(ctx)
}

func (a *promptValidatingAdapter) Start(ctx context.Context, req llm.Request) (llm.Stream, error) {
	validation, ok := a.nextValidation()
	if !ok {
		return nil, fmt.Errorf("unexpected LLM request with prompt:\n%s", req.Prompt)
	}
	if err := validation.validate(req); err != nil {
		return nil, err
	}
	return a.base.Start(ctx, req)
}

func (a *promptValidatingAdapter) Resume(ctx context.Context, sessionID string, req llm.Request) (llm.Stream, error) {
	return a.base.Resume(ctx, sessionID, req)
}

func (a *promptValidatingAdapter) Requests() []llm.Request {
	return a.base.Requests()
}

func (a *promptValidatingAdapter) AssertConsumed(t *testing.T) {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.validations) != 0 {
		t.Fatalf("unused prompt validations = %#v", a.validations)
	}
}

func (a *promptValidatingAdapter) nextValidation() (promptValidation, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.validations) == 0 {
		return promptValidation{}, false
	}
	validation := a.validations[0]
	a.validations = a.validations[1:]
	return validation, true
}

func (v promptValidation) validate(req llm.Request) error {
	var missing []string
	if v.requireWorkspace && req.ReviewerWorkspace == nil {
		missing = append(missing, "reviewer workspace")
	}
	for _, want := range v.wants {
		if !strings.Contains(req.Prompt, want) {
			missing = append(missing, want)
		}
	}
	if len(missing) != 0 {
		return fmt.Errorf("%s prompt missing %s:\n%s", v.stage, strings.Join(missing, ", "), req.Prompt)
	}
	return nil
}

func assertPromptContains(t *testing.T, prompt string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %q:\n%s", want, prompt)
		}
	}
}

func assertRollupUsageRow(t *testing.T, path string, workstream string, wantCacheCreate bool) {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- test reads an artifact path produced under t.TempDir.
	if err != nil {
		t.Fatalf("read rollup markdown: %v", err)
	}
	lines := strings.Split(string(data), "\n")
	// Coverage renders the same "- `name` —" bullet shape, so scope the
	// scan to the usage section.
	section := -1
	for i, line := range lines {
		if strings.HasPrefix(line, "**Per-workstream usage**") {
			section = i
			break
		}
	}
	if section < 0 {
		t.Fatalf("rollup markdown %s missing per-workstream usage section:\n%s", path, data)
	}
	for i := section + 1; i < len(lines); i++ {
		line := lines[i]
		if !strings.HasPrefix(line, "- `"+workstream+"` — ") {
			continue
		}
		values := map[string]string{}
		for _, sub := range lines[i+1:] {
			if !strings.HasPrefix(sub, "  - ") {
				break
			}
			if label, value, ok := strings.Cut(strings.TrimPrefix(sub, "  - "), ": "); ok {
				values[label] = value
			}
		}
		for _, label := range []string{"In", "Out", "Cache read"} {
			if values[label] == "" || values[label] == "unavailable" {
				t.Fatalf("rollup usage %q %s = %q, want populated token/cache value", workstream, label, values[label])
			}
		}
		if wantCacheCreate && (values["Cache create"] == "" || values["Cache create"] == "unavailable") {
			t.Fatalf("rollup usage %q cache create = %q, want populated value", workstream, values["Cache create"])
		}
		if !wantCacheCreate && values["Cache create"] != "unavailable" {
			t.Fatalf("rollup usage %q cache create = %q, want unavailable when provider omitted it", workstream, values["Cache create"])
		}
		return
	}
	t.Fatalf("rollup markdown %s missing usage entry for %q:\n%s", path, workstream, data)
}

func allocatePipelineRun(t *testing.T, store *ledger.Store, layout statepaths.Layout, runID string, mode ledger.PostMode, started time.Time) ledger.Run {
	t.Helper()
	artifactPath := filepath.Join(layout.DataRoot, "runs", "github_open-cli_codereview-cli_29", strings.Repeat("a", 40), strings.Repeat("b", 40), "home__review-bot", runID)
	run, err := store.AllocateRun(context.Background(), ledger.AllocateRunParams{
		PRKey:           "github_open-cli_codereview-cli_29",
		PRURL:           "https://github.com/open-cli-collective/codereview-cli/pull/29",
		RunID:           runID,
		SHA:             strings.Repeat("a", 40),
		BaseSHA:         strings.Repeat("b", 40),
		Profile:         "home",
		PostingIdentity: "review-bot",
		PostMode:        mode,
		StartedAt:       started,
		ArtifactPath:    artifactPath,
	})
	if err != nil {
		t.Fatalf("AllocateRun: %v", err)
	}
	return run
}

func allocateDryRunForProvider(t *testing.T, store *ledger.Store, layout statepaths.Layout, provider *readOnlyProvider, req Request, runID string, started time.Time) ledger.Run {
	t.Helper()
	return allocateDryRunForSHAs(t, store, layout, req, runID, provider.pr.Head.SHA, provider.pr.Base.SHA, started)
}

func allocateDryRunForSHAs(t *testing.T, store *ledger.Store, layout statepaths.Layout, req Request, runID, headSHA, baseSHA string, started time.Time) ledger.Run {
	t.Helper()
	prKey, err := statepaths.PRKey(req.PRRef.Host, req.PRRef.Owner, req.PRRef.Repo, req.PRRef.Number)
	if err != nil {
		t.Fatalf("PRKey: %v", err)
	}
	artifactPath := filepath.Join(layout.DataRoot, "runs", prKey, headSHA, baseSHA, statepaths.Encode(req.ProfileName)+"__"+statepaths.Encode(runlifecycle.PostingKey(req.PostingIdentity)), runID)
	run, err := store.AllocateRun(context.Background(), ledger.AllocateRunParams{
		PRKey:           prKey,
		PRURL:           req.PRURL,
		RunID:           runID,
		SHA:             headSHA,
		BaseSHA:         baseSHA,
		Profile:         req.ProfileName,
		PostingIdentity: runlifecycle.PostingKey(req.PostingIdentity),
		PostMode:        ledger.PostModeDryRun,
		StartedAt:       started,
		ArtifactPath:    artifactPath,
	})
	if err != nil {
		t.Fatalf("AllocateRun: %v", err)
	}
	if err := runartifact.WriteMarker(run.ArtifactPath, runartifact.KindReview, run.RunID); err != nil {
		t.Fatalf("WriteMarker review: %v", err)
	}
	return run
}

func removeReviewRunMarkerForTest(t *testing.T, artifactPath string) {
	t.Helper()
	if err := os.Remove(runartifact.MarkerPath(artifactPath, runartifact.KindReview)); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Remove review marker: %v", err)
	}
}

func writeResponseRunMarkerForTest(t *testing.T, artifactPath, runID string) {
	t.Helper()
	if err := runartifact.WriteMarker(artifactPath, runartifact.KindThreadResponse, runID); err != nil {
		t.Fatalf("WriteMarker response: %v", err)
	}
}

func fixedNow() time.Time {
	return time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
}

func sequence(prefix string) func() string {
	var counter int
	var mu sync.Mutex
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		counter++
		return fmt.Sprintf("%s-%d", prefix, counter)
	}
}

func findingSequence(prefix string) func() (review.FindingID, error) {
	next := sequence(prefix)
	return func() (review.FindingID, error) {
		return review.FindingID(next()), nil
	}
}

func actionSequence() func(reviewplan.ActionKind) (string, error) {
	counters := map[reviewplan.ActionKind]int{}
	return func(kind reviewplan.ActionKind) (string, error) {
		counters[kind]++
		return fmt.Sprintf("%s-%d", kind, counters[kind]), nil
	}
}

func markedReviewThread(t *testing.T, id, path string, line int, bot, human gitprovider.Identity) gitprovider.InlineThread {
	t.Helper()
	action, err := marker.RenderAction(marker.ActionMarker{
		RunID:    "old-run",
		ActionID: "old-action",
		Kind:     marker.ActionKindInlineComment,
		SHA:      strings.Repeat("a", 40),
		BaseSHA:  strings.Repeat("b", 40),
	})
	if err != nil {
		t.Fatalf("RenderAction: %v", err)
	}
	threadID := gitprovider.ThreadID(id)
	created := fixedNow()
	return gitprovider.InlineThread{
		ID:          threadID,
		Resolved:    false,
		Path:        path,
		Side:        review.DiffSideRight,
		Line:        line,
		SubjectType: review.AnchorKindLine,
		CommitSHA:   strings.Repeat("a", 40),
		Comments: []gitprovider.ThreadComment{
			{
				ID:          gitprovider.CommentID(id + "-cr"),
				ThreadID:    threadID,
				Body:        action + "\nOriginal finding.",
				Author:      bot,
				CommitSHA:   strings.Repeat("a", 40),
				Path:        path,
				Side:        review.DiffSideRight,
				Line:        line,
				SubjectType: review.AnchorKindLine,
				CreatedAt:   created,
				UpdatedAt:   created,
			},
			{
				ID:          gitprovider.CommentID(id + "-human"),
				ThreadID:    threadID,
				Body:        "Human reply",
				Author:      human,
				CommitSHA:   strings.Repeat("a", 40),
				Path:        path,
				Side:        review.DiffSideRight,
				Line:        line,
				SubjectType: review.AnchorKindLine,
				CreatedAt:   created.Add(time.Minute),
				UpdatedAt:   created.Add(time.Minute),
			},
		},
	}
}

func crSettledReviewThread(t *testing.T, id, path string, line int, bot, human gitprovider.Identity, summary string) gitprovider.InlineThread {
	t.Helper()
	thread := markedReviewThread(t, id, path, line, bot, human)
	summaryMarker, err := marker.RenderThreadSummary(marker.ThreadSummaryMarker{
		RunID:    "response-run",
		ActionID: "summary-" + id,
	})
	if err != nil {
		t.Fatalf("RenderThreadSummary: %v", err)
	}
	created := fixedNow().Add(2 * time.Minute)
	thread.Comments = append(thread.Comments, gitprovider.ThreadComment{
		ID:          gitprovider.CommentID(id + "-summary"),
		ThreadID:    thread.ID,
		Body:        summaryMarker + "\n\n" + summary,
		Author:      bot,
		CommitSHA:   strings.Repeat("a", 40),
		Path:        path,
		Side:        review.DiffSideRight,
		Line:        line,
		SubjectType: review.AnchorKindLine,
		CreatedAt:   created,
		UpdatedAt:   created,
	})
	return thread
}

func fakeLLMResult(sessionID, structured string, tokensIn, tokensOut int) llm.FakeResult {
	return llm.FakeResult{
		SessionID: sessionID,
		Response: llm.Response{
			StructuredOutput: []byte(structured),
			Usage:            llm.Usage{TokensIn: intPtr(tokensIn), TokensOut: intPtr(tokensOut)},
			DurationMS:       123,
		},
	}
}

type failingNamedSessionStore struct {
	*ledger.Store
	upsertErr error
}

type reviewerWorkspaceResumeAdapter struct {
	*llm.FakeAdapter
	mu                sync.Mutex
	reviewerSessionID string
	checked           bool
	boundaryErr       error
}

func (a *reviewerWorkspaceResumeAdapter) Resume(ctx context.Context, sessionID string, req llm.Request) (llm.Stream, error) {
	if sessionID == a.reviewerSessionID {
		a.mu.Lock()
		a.checked = true
		switch {
		case req.ReviewerWorkspace == nil:
			a.boundaryErr = errors.New("reviewer workspace is missing")
		case strings.TrimSpace(req.ReviewerWorkspace.RepoDir) == "":
			a.boundaryErr = errors.New("reviewer workspace repo is missing")
		case strings.TrimSpace(req.ReviewerWorkspace.ScratchDir) == "":
			a.boundaryErr = errors.New("reviewer workspace scratch is missing")
		default:
			if info, err := os.Stat(req.ReviewerWorkspace.RepoDir); err != nil {
				a.boundaryErr = fmt.Errorf("reviewer workspace repo unavailable: %w", err)
			} else if !info.IsDir() {
				a.boundaryErr = errors.New("reviewer workspace repo is not a directory")
			} else if info, err := os.Stat(req.ReviewerWorkspace.ScratchDir); err != nil {
				a.boundaryErr = fmt.Errorf("reviewer workspace scratch unavailable: %w", err)
			} else if !info.IsDir() {
				a.boundaryErr = errors.New("reviewer workspace scratch is not a directory")
			}
		}
		a.mu.Unlock()
	}
	return a.FakeAdapter.Resume(ctx, sessionID, req)
}

func (a *reviewerWorkspaceResumeAdapter) BoundaryError() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.checked {
		return errors.New("reviewer resume was not checked")
	}
	return a.boundaryErr
}

func (s failingNamedSessionStore) UpsertNamedSession(context.Context, ledger.NamedSession) error {
	return s.upsertErr
}

type providerOriginUsageAdapter struct {
	mu       sync.Mutex
	name     string
	adapters []llm.Adapter
}

func (a *providerOriginUsageAdapter) Queue(adapter llm.Adapter) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.adapters = append(a.adapters, adapter)
}

func (a *providerOriginUsageAdapter) Name() string {
	if strings.TrimSpace(a.name) != "" {
		return a.name
	}
	return "provider_origin_usage"
}

func (a *providerOriginUsageAdapter) SupportsResume() bool { return false }

func (a *providerOriginUsageAdapter) SupportsCacheAccounting() bool { return false }

func (a *providerOriginUsageAdapter) SupportsCostReporting() bool { return false }

func (a *providerOriginUsageAdapter) ReviewerWorkspaceMode() llm.ReviewerWorkspaceMode {
	return llm.ReviewerWorkspacePermissionBounded
}

func (a *providerOriginUsageAdapter) Quota(context.Context) (llm.Quota, bool, error) {
	return llm.Quota{}, false, nil
}

func (a *providerOriginUsageAdapter) Start(ctx context.Context, req llm.Request) (llm.Stream, error) {
	a.mu.Lock()
	if len(a.adapters) == 0 {
		a.mu.Unlock()
		return nil, fmt.Errorf("provider origin usage adapter: no queued adapter")
	}
	adapter := a.adapters[0]
	a.adapters = a.adapters[1:]
	a.mu.Unlock()
	return adapter.Start(ctx, req)
}

func (a *providerOriginUsageAdapter) Resume(context.Context, string, llm.Request) (llm.Stream, error) {
	return nil, fmt.Errorf("provider origin usage adapter: resume unsupported")
}

func newCodexUsageScriptAdapter(t *testing.T, sessionID string, structured string, usage llm.Usage) llm.Adapter {
	t.Helper()
	script := writeExecutableScript(t, "codex-usage", codexUsageScript(t, sessionID, structured, usage))
	return llmadapters.NewCodexCLIAdapter(llmadapters.SubprocessOptions{
		Command:                script,
		Timeout:                5 * time.Second,
		AllowBestEffortNoTools: true,
	})
}

func newClaudeTranscriptScriptAdapter(t *testing.T, sessionID string, structured string, usage llm.Usage) llm.Adapter {
	t.Helper()
	configDir := t.TempDir()
	workDir := t.TempDir()
	transcriptPath := writeClaudeUsageTranscript(t, usage)
	state := map[string]any{
		"state":        "done",
		"sessionId":    sessionID,
		"linkScanPath": transcriptPath,
		"createdAt":    "2026-06-09T20:00:00Z",
	}
	stateJSON := mustMarshalJSON(t, state)
	script := writeExecutableScript(t, "claude-transcript", claudeTranscriptScript(sessionID, structured, stateJSON))
	return llmadapters.NewClaudeCLIAdapter(llmadapters.SubprocessOptions{
		Command: script,
		Env: []string{
			"CLAUDE_CONFIG_DIR=" + configDir,
			"CR_CLAUDE_BG_WORK_DIR=" + workDir,
		},
		Timeout: 5 * time.Second,
	})
}

func codexUsageScript(t *testing.T, sessionID string, structured string, usage llm.Usage) string {
	t.Helper()
	usageFields := []string{
		fmt.Sprintf(`"input_tokens":%d`, mustInt(t, usage.TokensIn, "TokensIn")),
		fmt.Sprintf(`"output_tokens":%d`, mustInt(t, usage.TokensOut, "TokensOut")),
	}
	if usage.CacheRead != nil {
		usageFields = append(usageFields, fmt.Sprintf(`"cached_input_tokens":%d`, *usage.CacheRead))
	}
	if usage.CacheCreate != nil {
		usageFields = append(usageFields, fmt.Sprintf(`"cache_create":%d`, *usage.CacheCreate))
	}
	return fmt.Sprintf(`#!/bin/sh
cat <<'JSONL'
{"type":"thread.started","thread_id":%s}
{"type":"item.completed","item":{"id":"item_0","type":"agent_message","text":%s}}
{"type":"turn.completed","usage":{%s,"reasoning_output_tokens":271}}
JSONL
`, mustMarshalJSON(t, sessionID), mustMarshalJSON(t, structured), strings.Join(usageFields, ","))
}

func claudeTranscriptScript(sessionID string, structured string, stateJSON string) string {
	return fmt.Sprintf(`#!/bin/sh
case "$1" in
  stop|rm) exit 0 ;;
  agents) printf '[]'; exit 0 ;;
esac
add_dir=""
want_add_dir=0
for arg in "$@"; do
  if [ "$want_add_dir" = "1" ]; then
    if [ -z "$add_dir" ]; then add_dir="$arg"; fi
    want_add_dir=0
    continue
  fi
  if [ "$arg" = "--add-dir" ]; then want_add_dir=1; fi
done
job_id="job-%s"
mkdir -p "$CLAUDE_CONFIG_DIR/jobs/$job_id" "$add_dir"
cat > "$CLAUDE_CONFIG_DIR/jobs/$job_id/state.json" <<'STATE'
%s
STATE
cat > "$add_dir/cr-result.json" <<'RESULT'
%s
RESULT
printf 'backgrounded * %%s\n  claude attach %%s\n' "$job_id" "$job_id"
`, sessionID, stateJSON, structured)
}

func writeClaudeUsageTranscript(t *testing.T, usage llm.Usage) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "claude-transcript.jsonl")
	cacheCreation := map[string]any{}
	if usage.CacheCreate5m != nil {
		cacheCreation["ephemeral_5m_input_tokens"] = *usage.CacheCreate5m
	}
	if usage.CacheCreate1h != nil {
		cacheCreation["ephemeral_1h_input_tokens"] = *usage.CacheCreate1h
	}
	line := map[string]any{
		"type":      "assistant",
		"timestamp": "2026-06-09T20:00:02Z",
		"message": map[string]any{
			"id": "message-1",
			"usage": map[string]any{
				"input_tokens":                mustInt(t, usage.TokensIn, "TokensIn"),
				"output_tokens":               mustInt(t, usage.TokensOut, "TokensOut"),
				"cache_read_input_tokens":     mustInt(t, usage.CacheRead, "CacheRead"),
				"cache_creation_input_tokens": mustInt(t, usage.CacheCreate, "CacheCreate"),
				"cache_creation":              cacheCreation,
			},
		},
	}
	data := mustMarshalJSON(t, line) + "\n"
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatalf("write Claude usage transcript: %v", err)
	}
	return path
}

func writeExecutableScript(t *testing.T, name string, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name+".sh")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write %s script: %v", name, err)
	}
	if err := os.Chmod(path, 0o700); err != nil { // #nosec G302 -- test helper script must be executable and lives under t.TempDir.
		t.Fatalf("chmod %s script: %v", name, err)
	}
	return path
}

func mustMarshalJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal JSON: %v", err)
	}
	return string(data)
}

func mustInt(t *testing.T, value *int, name string) int {
	t.Helper()
	if value == nil {
		t.Fatalf("%s must be set", name)
	}
	return *value
}

func selectionJSON(agentID, file string) string {
	return fmt.Sprintf(`{
		"schema_version": 1,
		"selected_agents": [{
			"agent_id": %q,
			"rationale": "go file changed",
			"files": [%q]
		}],
		"thread_actions": [],
		"reasoning": "select reviewer"
	}`, agentID, file)
}

func selectionJSONForFiles(agentID string, files ...string) string {
	payload := map[string]any{
		"schema_version": 1,
		"selected_agents": []map[string]any{{
			"agent_id":  agentID,
			"rationale": "review changed files",
			"files":     files,
		}},
		"thread_actions": []any{},
		"reasoning":      "select reviewer",
	}
	data, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return string(data)
}

func selectionJSONForAgents(file string, agentIDs ...string) string {
	selected := make([]map[string]any, 0, len(agentIDs))
	for _, agentID := range agentIDs {
		selected = append(selected, map[string]any{
			"agent_id":  agentID,
			"rationale": "go file changed",
			"files":     []string{file},
		})
	}
	payload := map[string]any{
		"schema_version":  1,
		"selected_agents": selected,
		"thread_actions":  []any{},
		"reasoning":       "select reviewers",
	}
	data, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return string(data)
}

func findingsJSON(agentID, file, severity string, line int, body string) string {
	payload := map[string]any{
		"schema_version":  1,
		"agent_id":        agentID,
		"inspected_files": []string{file},
		"skipped_files":   []string{},
		"constraints":     []string{},
		"findings": []map[string]any{{
			"severity":  severity,
			"file_path": file,
			"anchor": map[string]any{
				"kind": "line",
				"side": "RIGHT",
				"line": line,
			},
			"body": body,
		}},
	}
	data, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return string(data)
}

func coverageOnlyJSON(agentID string, inspected, skipped []string, constraints ...string) string {
	payload := map[string]any{
		"schema_version":  1,
		"agent_id":        agentID,
		"inspected_files": inspected,
		"skipped_files":   skipped,
		"constraints":     constraints,
		"findings":        []map[string]any{},
	}
	data, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return string(data)
}

type findingJSONInput struct {
	File     string
	Severity string
	Line     int
	Body     string
}

func findingsWithCoverageJSON(agentID string, inspected, skipped, constraints []string, findings []findingJSONInput) string {
	findingPayload := make([]map[string]any, 0, len(findings))
	for _, finding := range findings {
		findingPayload = append(findingPayload, map[string]any{
			"severity":  finding.Severity,
			"file_path": finding.File,
			"anchor": map[string]any{
				"kind": "line",
				"side": "RIGHT",
				"line": finding.Line,
			},
			"body": finding.Body,
		})
	}
	payload := map[string]any{
		"schema_version":  1,
		"agent_id":        agentID,
		"inspected_files": inspected,
		"skipped_files":   skipped,
		"constraints":     constraints,
		"findings":        findingPayload,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return string(data)
}

func largeRollupFindings(count int, filePath, body string) []review.Finding {
	out := make([]review.Finding, 0, count)
	for i := 0; i < count; i++ {
		out = append(out, review.Finding{
			ID:       review.FindingID(fmt.Sprintf("finding-%d", i+1)),
			Severity: review.SeverityMajor,
			FilePath: filePath,
			Anchor: review.Anchor{
				Kind: review.AnchorKindLine,
				Side: review.DiffSideRight,
				Line: i + 2,
			},
			Body: body,
		})
	}
	return out
}

func findingsFileAliasJSON(agentID, file, severity string, line int, body string) string {
	payload := map[string]any{
		"schema_version":  1,
		"agent_id":        agentID,
		"inspected_files": []string{file},
		"skipped_files":   []string{},
		"constraints":     []string{},
		"findings": []map[string]any{{
			"severity": severity,
			"file":     file,
			"anchor": map[string]any{
				"kind": "line",
				"side": "RIGHT",
				"line": line,
			},
			"body": body,
		}},
	}
	data, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return string(data)
}

func rollupJSON(event string, ordered []string) string {
	payload := map[string]any{
		"schema_version":         1,
		"review_event":           event,
		"review_event_rationale": "policy",
		"dedupe_log":             []any{},
		"ordered_findings":       ordered,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return string(data)
}

type threadSummary struct {
	path       string
	side       string
	line       int
	anchorKind string
	resolved   bool
	status     string
	summary    string
}

func discussionSummaryJSON(topLevel []string, threads []threadSummary) string {
	topLevelPayload := make([]map[string]any, 0, len(topLevel))
	for _, summary := range topLevel {
		topLevelPayload = append(topLevelPayload, map[string]any{
			"kind":    "issue_comment",
			"author":  "reviewer",
			"summary": summary,
		})
	}
	threadPayload := make([]map[string]any, 0, len(threads))
	for _, thread := range threads {
		side := thread.side
		if side == "" {
			side = string(review.DiffSideRight)
		}
		anchorKind := thread.anchorKind
		if anchorKind == "" {
			anchorKind = string(review.AnchorKindLine)
		}
		threadPayload = append(threadPayload, map[string]any{
			"path":        thread.path,
			"side":        side,
			"line":        thread.line,
			"anchor_kind": anchorKind,
			"resolved":    thread.resolved,
			"status":      thread.status,
			"summary":     thread.summary,
		})
	}
	payload := map[string]any{
		"schema_version":     dossierSummarySchemaVersion,
		"top_level_comments": topLevelPayload,
		"inline_threads":     threadPayload,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return string(data)
}

func smallDiff(path string) string {
	return strings.Join([]string{
		"diff --git a/" + path + " b/" + path,
		"index 1111111..2222222 100644",
		"--- a/" + path,
		"+++ b/" + path,
		"@@ -1,2 +1,2 @@",
		" package main",
		"-var changed = false",
		"+var changed = true",
		"",
	}, "\n")
}

func addedDiff(path, line string) string {
	return strings.Join([]string{
		"diff --git a/" + path + " b/" + path,
		"new file mode 100644",
		"index 0000000..2222222",
		"--- /dev/null",
		"+++ b/" + path,
		"@@ -0,0 +1 @@",
		"+" + line,
		"",
	}, "\n")
}

func deletionDiff(path string) string {
	return strings.Join([]string{
		"diff --git a/" + path + " b/" + path,
		"deleted file mode 100644",
		"index 1111111..0000000",
		"--- a/" + path,
		"+++ /dev/null",
		"@@ -1,3 +0,0 @@",
		"-package main",
		"-",
		"-var changed = false",
		"",
	}, "\n")
}

func contentChangingRenameDiff(oldPath, newPath string) string {
	return strings.Join([]string{
		"diff --git a/" + oldPath + " b/" + newPath,
		"similarity index 80%",
		"rename from " + oldPath,
		"rename to " + newPath,
		"index 1111111..2222222 100644",
		"--- a/" + oldPath,
		"+++ b/" + newPath,
		"@@ -1 +1 @@",
		"-old content",
		"+new content",
		"",
	}, "\n")
}

func largeDiff(path, body string) string {
	return strings.Join([]string{
		"diff --git a/" + path + " b/" + path,
		"index 1111111..2222222 100644",
		"--- a/" + path,
		"+++ b/" + path,
		"@@ -1,1 +1,400 @@",
		"-package main",
		body,
		"",
	}, "\n")
}

func writeAgent(t *testing.T, rootDir, category, agent, description, prompt string) {
	t.Helper()
	writeFile(t, filepath.Join(rootDir, category, "index.yaml"), "name: "+category+"\ndescription: "+category+" category\nowner: owner\n")
	writeFile(t, filepath.Join(rootDir, category, agent, "index.yaml"), agentYAML(agent, description, false))
	writeFile(t, filepath.Join(rootDir, category, agent, "prompt.md"), prompt)
}

func writeRequiredAgentForGlob(t *testing.T, rootDir, name, fileGlob string) {
	t.Helper()
	category := "harness"
	writeFile(t, filepath.Join(rootDir, category, "index.yaml"), "name: "+category+"\ndescription: "+category+" category\nowner: owner\n")
	index := fmt.Sprintf("name: %s\ndescription: required %s reviewer\nmodel_tier: medium\neffort: medium\nfile_globs:\n  - '%s'\napplies_when:\n  - %s files changed\nrequired_on_match: true\nneeds_full_file_content: false\n", name, name, fileGlob, name)
	writeFile(t, filepath.Join(rootDir, category, name, "index.yaml"), index)
	writeFile(t, filepath.Join(rootDir, category, name, "prompt.md"), "Review the assigned changed files.")
}

func relativeAgentSource(t *testing.T) (string, string) {
	t.Helper()
	cwd := t.TempDir()
	source := filepath.Join(cwd, "agents")
	writeAgent(t, source, "harness", "reviewer", "reviewer desc", "Review carefully.")
	t.Chdir(cwd)
	return "agents", ""
}

func tempAgentSource(t *testing.T) (string, string) {
	t.Helper()
	tempRoot := os.TempDir()
	if err := os.MkdirAll(tempRoot, 0o700); err != nil {
		t.Fatalf("MkdirAll temp root: %v", err)
	}
	source, err := os.MkdirTemp(tempRoot, "codereview-agents-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(source); err != nil {
			t.Fatalf("RemoveAll temp agent source: %v", err)
		}
	})
	writeAgent(t, source, "harness", "reviewer", "reviewer desc", "Review carefully.")
	return source, ""
}

func gitWorktreeAgentSource(t *testing.T) (string, string) {
	t.Helper()
	workspace := t.TempDir()
	trustCurrentTempFixtures(t)
	repoRoot := filepath.Join(workspace, "review-repo")
	if err := os.MkdirAll(repoRoot, 0o700); err != nil {
		t.Fatalf("MkdirAll review repo: %v", err)
	}
	initGitRepoForPipelineTest(t, repoRoot)
	source := filepath.Join(repoRoot, "nested", "agents")
	writeAgent(t, source, "harness", "reviewer", "reviewer desc", "Review carefully.")
	return source, repoRoot
}

func siblingGitCatalogSource(t *testing.T) (string, string) {
	t.Helper()
	workspace := t.TempDir()
	trustCurrentTempFixtures(t)
	reviewRoot := filepath.Join(workspace, "review-repo")
	if err := os.MkdirAll(reviewRoot, 0o700); err != nil {
		t.Fatalf("MkdirAll review repo: %v", err)
	}
	initGitRepoForPipelineTest(t, reviewRoot)
	catalogRoot := filepath.Join(workspace, "catalog-repo")
	if err := os.MkdirAll(catalogRoot, 0o700); err != nil {
		t.Fatalf("MkdirAll catalog repo: %v", err)
	}
	initGitRepoForPipelineTest(t, catalogRoot)
	source := filepath.Join(catalogRoot, "agents")
	writeAgent(t, source, "harness", "reviewer", "reviewer desc", "Review carefully.")
	return source, reviewRoot
}

func writeAgentFullContent(t *testing.T, rootDir, category, agent string) {
	t.Helper()
	writeFile(t, filepath.Join(rootDir, category, "index.yaml"), "name: "+category+"\ndescription: "+category+" category\nowner: owner\n")
	writeFile(t, filepath.Join(rootDir, category, agent, "index.yaml"), agentYAML(agent, "full content reviewer", true))
	writeFile(t, filepath.Join(rootDir, category, agent, "prompt.md"), "Review full files.")
}

func writeAgentModelID(t *testing.T, rootDir, category, agent, modelID string) {
	t.Helper()
	writeFile(t, filepath.Join(rootDir, category, agent, "index.yaml"), fmt.Sprintf("name: %s\ndescription: %s desc\nmodel_id: %s\neffort: medium\nfile_globs:\n  - '**/*.go'\napplies_when:\n  - Go files changed\nneeds_full_file_content: false\n", agent, agent, modelID))
}

func writeAgentWithModelTier(t *testing.T, rootDir, category, agent, modelTier string) {
	t.Helper()
	writeFile(t, filepath.Join(rootDir, category, agent, "index.yaml"), fmt.Sprintf("name: %s\ndescription: %s desc\nmodel_tier: %s\neffort: medium\nfile_globs:\n  - '**/*.go'\napplies_when:\n  - Go files changed\nneeds_full_file_content: false\n", agent, agent, modelTier))
	writeFile(t, filepath.Join(rootDir, category, agent, "prompt.md"), "Review carefully.")
}

func agentYAML(name, description string, needsFullContent bool) string {
	return fmt.Sprintf("name: %s\ndescription: %s\nmodel_tier: medium\neffort: medium\nfile_globs:\n  - '**/*.go'\napplies_when:\n  - Go files changed\nneeds_full_file_content: %t\n", name, description, needsFullContent)
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("MkdirAll(%s): %v", path, err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile(%s): %v", path, err)
	}
}

func assertFileContains(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- test helper reads caller-provided paths under t.TempDir.
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", path, err)
	}
	if !strings.Contains(string(data), want) {
		t.Fatalf("file %s = %q, want substring %q", path, data, want)
	}
}

func assertAgentSourcesArtifact(t *testing.T, path, wantAgent string) {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- test helper reads caller-provided artifact paths under t.TempDir.
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", path, err)
	}
	var artifact agentSourcesArtifact
	if err := json.Unmarshal(data, &artifact); err != nil {
		t.Fatalf("Unmarshal agent sources artifact: %v\n%s", err, data)
	}
	profileSource, ok := findArtifactSource(artifact.Sources, agents.SourceProfile)
	if !ok {
		t.Fatalf("artifact sources = %#v, want profile source", artifact.Sources)
	}
	if profileSource.Status != agents.SourceStatusAvailable || profileSource.Fingerprint == "" || profileSource.CanonicalPath == "" || len(profileSource.Warnings) != 0 {
		t.Fatalf("profile source = %#v, want trusted available source with fingerprint and canonical path", profileSource)
	}
	repoSource, ok := findArtifactSource(artifact.Sources, agents.SourceRepo)
	if !ok {
		t.Fatalf("artifact sources = %#v, want repo source", artifact.Sources)
	}
	if repoSource.Status != agents.SourceStatusAvailable || !repoSource.Present || repoSource.SHA == "" {
		t.Fatalf("repo source = %#v, want available repo source anchored to base SHA", repoSource)
	}
	for _, agent := range artifact.Agents {
		if agent.ID == wantAgent &&
			agent.Source.Fingerprint == profileSource.Fingerprint &&
			agent.Source.CanonicalPath == profileSource.CanonicalPath &&
			agent.Source.Status == agents.SourceStatusAvailable {
			return
		}
	}
	t.Fatalf("artifact agents = %#v, want %s with exact profile source provenance", artifact.Agents, wantAgent)
}

func assertReviewerRuntimeArtifact(t *testing.T, path, wantAgent string, want reviewerRuntimeResolution) {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- test helper reads caller-provided artifact paths under t.TempDir.
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", path, err)
	}
	var artifact agentSourcesArtifact
	if err := json.Unmarshal(data, &artifact); err != nil {
		t.Fatalf("Unmarshal agent sources artifact: %v\n%s", err, data)
	}
	for _, agent := range artifact.Agents {
		if agent.ID != wantAgent {
			continue
		}
		if agent.ReviewerRuntime == nil {
			t.Fatalf("agent %s reviewer runtime = nil, want %#v", wantAgent, want)
		}
		if *agent.ReviewerRuntime != want {
			t.Fatalf("agent %s reviewer runtime = %#v, want %#v", wantAgent, *agent.ReviewerRuntime, want)
		}
		return
	}
	t.Fatalf("artifact agents = %#v, want reviewer runtime for %s", artifact.Agents, wantAgent)
}

func assertDossierIndexArtifact(t *testing.T, dir, wantPath string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "index.json")) // #nosec G304 -- test reads artifact path under t.TempDir.
	if err != nil {
		t.Fatalf("ReadFile(dossier index): %v", err)
	}
	var index dossierIndexArtifact
	if err := json.Unmarshal(data, &index); err != nil {
		t.Fatalf("Unmarshal dossier index: %v\n%s", err, data)
	}
	if index.HashAlgorithm != "sha256" {
		t.Fatalf("hash algorithm = %q, want sha256", index.HashAlgorithm)
	}
	if len(index.Files) == 0 {
		t.Fatal("dossier index files = 0, want artifacts")
	}
	wantHashes := map[string]string{}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("OpenRoot(%s): %v", dir, err)
	}
	defer root.Close()
	err = fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || filepath.Base(path) == "index.json" {
			return nil
		}
		fileData, err := root.ReadFile(path)
		if err != nil {
			return err
		}
		wantHashes[filepath.ToSlash(path)] = sha256Hex(fileData)
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir(dossier): %v", err)
	}
	var saw bool
	for _, file := range index.Files {
		if file.Path == wantPath {
			saw = true
		}
		if file.Path == "" || file.SHA256 == "" {
			t.Fatalf("index file = %#v, want non-empty path/hash", file)
		}
		wantHash, ok := wantHashes[file.Path]
		if !ok {
			t.Fatalf("index file = %#v, want tracked dossier artifact", file)
		}
		if file.SHA256 != wantHash {
			t.Fatalf("index hash for %s = %q, want %q", file.Path, file.SHA256, wantHash)
		}
		delete(wantHashes, file.Path)
	}
	if !saw {
		t.Fatalf("dossier index files = %#v, want %q", index.Files, wantPath)
	}
	if len(wantHashes) != 0 {
		t.Fatalf("dossier index missing files = %#v", wantHashes)
	}
}

func assertFileOmits(t *testing.T, path string, forbidden ...string) {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- test reads artifact path returned by pipeline under t.TempDir.
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", path, err)
	}
	text := string(data)
	for _, needle := range forbidden {
		if strings.Contains(text, needle) {
			t.Fatalf("artifact %s contains forbidden substring %q:\n%s", path, needle, text)
		}
	}
}

func findArtifactSource(sources []agents.SourceInfo, kind agents.SourceKind) (agents.SourceInfo, bool) {
	for _, source := range sources {
		if source.Kind == kind {
			return source, true
		}
	}
	return agents.SourceInfo{}, false
}

func assertPromptOmitsLocalAgentSourceProvenance(t *testing.T, prompt string, sources []agents.SourceInfo) {
	t.Helper()
	for _, forbidden := range []string{
		"configured_path",
		"canonical_path",
		"Source warning",
		"OS temp directory",
		"Git worktree",
	} {
		if strings.Contains(prompt, forbidden) {
			t.Fatalf("prompt contains local source provenance %q:\n%s", forbidden, prompt)
		}
	}
	for _, source := range sources {
		for _, forbidden := range []string{source.ConfiguredPath, source.CanonicalPath, source.Fingerprint} {
			if forbidden != "" && strings.Contains(prompt, forbidden) {
				t.Fatalf("prompt contains local source value %q:\n%s", forbidden, prompt)
			}
		}
		for _, warning := range source.Warnings {
			if warning != "" && strings.Contains(prompt, warning) {
				t.Fatalf("prompt contains local source warning %q:\n%s", warning, prompt)
			}
		}
	}
}

func prURL(ref gitprovider.PRRef) string {
	return fmt.Sprintf("https://%s/%s/%s/pull/%d", ref.Host, ref.Owner, ref.Repo, ref.Number)
}

func intPtr(value int) *int {
	return &value
}

func TestReadOnlyProviderDoesNotSatisfyGitProvider(t *testing.T) {
	var provider any = &readOnlyProvider{}
	if _, ok := provider.(gitprovider.GitProvider); ok {
		t.Fatal("readOnlyProvider unexpectedly satisfies gitprovider.GitProvider")
	}
	if _, ok := provider.(ReadProvider); !ok {
		t.Fatal("readOnlyProvider does not satisfy pipeline.ReadProvider")
	}
}

func TestDryRunFailsOnProviderReadError(t *testing.T) {
	errProvider := errors.New("provider failed")
	provider := &failingProvider{err: errProvider}
	_, err := DryRun(context.Background(), Options{
		Provider: provider,
		Adapter:  &llm.FakeAdapter{},
		Store:    &noopStore{},
		Layout:   statepaths.NewLayout(t.TempDir(), t.TempDir()),
	}, Request{
		PRRef:           gitprovider.PRRef{Host: "github.com", Owner: "o", Repo: "r", Number: 1},
		PRURL:           "https://github.com/o/r/pull/1",
		ProfileName:     "home",
		PostingIdentity: gitprovider.Identity{Login: "bot"},
	})
	if !errors.Is(err, errProvider) {
		t.Fatalf("DryRun error = %v, want provider read error", err)
	}
}

type failingProvider struct {
	err error
}

func (p *failingProvider) GetPR(context.Context, gitprovider.PRRef) (gitprovider.PR, error) {
	return gitprovider.PR{}, p.err
}

func (p *failingProvider) GetDiff(context.Context, gitprovider.PRRef) (gitprovider.UnifiedDiff, error) {
	return gitprovider.UnifiedDiff{}, p.err
}

func (p *failingProvider) GetFileAtRef(context.Context, gitprovider.PRRef, string, string) ([]byte, error) {
	return nil, p.err
}

func (p *failingProvider) ListTreeAtRef(context.Context, gitprovider.PRRef, string, string) ([]gitprovider.TreeEntry, error) {
	return nil, p.err
}

func (p *failingProvider) ListInlineThreads(context.Context, gitprovider.PRRef) ([]gitprovider.InlineThread, error) {
	return nil, p.err
}

func (p *failingProvider) ListReviews(context.Context, gitprovider.PRRef) ([]gitprovider.Review, error) {
	return nil, p.err
}

func (p *failingProvider) ListIssueComments(context.Context, gitprovider.PRRef) ([]gitprovider.IssueComment, error) {
	return nil, p.err
}

func (p *failingProvider) Capabilities() gitprovider.ProviderCaps {
	return gitprovider.ProviderCaps{}
}

type noopStore struct{}

func (noopStore) ListRuns(context.Context) ([]ledger.Run, error) {
	return nil, nil
}

func (noopStore) ListRunsForHeadScope(context.Context, ledger.ListRunsForHeadScopeParams) ([]ledger.Run, error) {
	return nil, nil
}

func (noopStore) DeleteRun(context.Context, string) error {
	return nil
}

func (noopStore) AllocateRun(context.Context, ledger.AllocateRunParams) (ledger.Run, error) {
	return ledger.Run{}, nil
}

func (noopStore) InsertSession(context.Context, ledger.Session) error {
	return nil
}

func (noopStore) GetSession(context.Context, string) (ledger.Session, error) {
	return ledger.Session{}, ledger.ErrNotFound
}

func (noopStore) InsertPlanningResult(context.Context, []ledger.Finding, []ledger.PlannedAction) error {
	return nil
}

func (noopStore) InsertPlannedActions(context.Context, []ledger.PlannedAction) error {
	return nil
}

func (noopStore) MergePlanningResult(context.Context, []ledger.Finding, []ledger.PlannedAction) error {
	return nil
}

func (noopStore) ListFindings(context.Context, string) ([]ledger.Finding, error) {
	return nil, nil
}

func (noopStore) ListPlannedActions(context.Context, string) ([]ledger.PlannedAction, error) {
	return nil, nil
}

func (noopStore) GetReviewerCohort(context.Context, ledger.ReviewerCohortScope) (ledger.ReviewerCohort, error) {
	return ledger.ReviewerCohort{}, ledger.ErrNotFound
}

func (noopStore) ReplaceReviewerCohort(context.Context, ledger.ReviewerCohort) error {
	return nil
}

func (noopStore) UpdateReviewerCohortSession(context.Context, ledger.ReviewerCohortScope, string, string, time.Time) error {
	return nil
}

func (noopStore) DeleteReviewerCohort(context.Context, ledger.ReviewerCohortScope) error {
	return nil
}

func (noopStore) CompleteRun(context.Context, string, ledger.Outcome, time.Time) error {
	return nil
}

func TestReviewerRuntimeConfigCapsEffortAtConfiguredTierCeiling(t *testing.T) {
	profile := config.Profile{LLM: config.LLMConfig{
		Provider:  config.LLMProviderOpenAI,
		Auth:      config.LLMAuthSubscription,
		Adapter:   config.LLMAdapterCodexCLI,
		ModelMap:  config.ModelMap{"small": "luna", "medium": "terra", "large": "sol"},
		MaxEffort: config.EffortMap{"large": "medium"},
	}}
	large := agents.Agent{ID: "architecture:solid", ModelTier: "large", Effort: "high"}
	medium := agents.Agent{ID: "policies:conventions", ModelTier: "medium", Effort: "high"}

	gotLarge, err := resolveReviewerRuntimeConfig(Request{Profile: profile}, large)
	if err != nil {
		t.Fatalf("resolveReviewerRuntimeConfig(large): %v", err)
	}
	if gotLarge.model != "sol" || gotLarge.effort != "medium" {
		t.Fatalf("large reviewer = %+v, want model sol effort medium", gotLarge)
	}
	gotOverride, err := resolveReviewerRuntimeConfig(Request{
		Profile:                profile,
		ReviewerEffortOverride: "high",
	}, large)
	if err != nil {
		t.Fatalf("resolveReviewerRuntimeConfig(override): %v", err)
	}
	if gotOverride.model != "sol" || gotOverride.effort != "high" {
		t.Fatalf("overridden reviewer = %+v, want model sol effort high", gotOverride)
	}

	gotMedium, err := resolveReviewerRuntimeConfig(Request{Profile: profile}, medium)
	if err != nil {
		t.Fatalf("resolveReviewerRuntimeConfig(medium): %v", err)
	}
	if gotMedium.model != "terra" || gotMedium.effort != "high" {
		t.Fatalf("medium reviewer = %+v, want model terra effort high", gotMedium)
	}
}

func TestReviewerRuntimeConfigCapsInheritedEffortForExactModelOverride(t *testing.T) {
	profile := config.Profile{LLM: config.LLMConfig{
		Provider:  config.LLMProviderOpenAI,
		Auth:      config.LLMAuthSubscription,
		Adapter:   config.LLMAdapterCodexCLI,
		MaxEffort: config.EffortMap{"large": "medium"},
	}}
	agent := agents.Agent{ID: "architecture:solid", ModelTier: "large", Effort: "high"}

	got, err := resolveReviewerRuntimeConfig(Request{
		Profile:               profile,
		ReviewerModelOverride: "operator-model",
	}, agent)
	if err != nil {
		t.Fatalf("resolveReviewerRuntimeConfig(inherited): %v", err)
	}
	if got.model != "operator-model" || got.effort != "medium" {
		t.Fatalf("inherited exact-model reviewer = %+v, want operator-model/medium", got)
	}

	got, err = resolveReviewerRuntimeConfig(Request{
		Profile:                profile,
		ReviewerModelOverride:  "operator-model",
		ReviewerEffortOverride: "high",
	}, agent)
	if err != nil {
		t.Fatalf("resolveReviewerRuntimeConfig(explicit): %v", err)
	}
	if got.model != "operator-model" || got.effort != "high" {
		t.Fatalf("explicit exact-model reviewer = %+v, want operator-model/high", got)
	}
}

func TestReviewerRuntimeConfigAllowsExtendedClaudeCLIEffortOverride(t *testing.T) {
	profile := config.Profile{LLM: config.LLMConfig{
		Provider: config.LLMProviderAnthropic,
		Auth:     config.LLMAuthSubscription,
		Adapter:  config.LLMAdapterClaudeCLI,
	}}
	agent := agents.Agent{ID: "go:implementation-tests", ModelTier: "small", Effort: "medium"}

	got, err := resolveReviewerRuntimeConfig(Request{
		Profile:                profile,
		ReviewerEffortOverride: "xhigh",
	}, agent)
	if err != nil || got.effort != "xhigh" {
		t.Fatalf("resolveReviewerRuntimeConfig = (%+v, %v), want xhigh effort", got, err)
	}
}

// agent.model_id intentionally bypasses the tier map, so a tier-keyed ceiling
// has no tier to key on and must leave the agent's declared effort alone.
func TestReviewerRuntimeConfigLeavesAgentModelIDUncapped(t *testing.T) {
	profile := config.Profile{LLM: config.LLMConfig{
		Provider:  config.LLMProviderOpenAI,
		Auth:      config.LLMAuthSubscription,
		Adapter:   config.LLMAdapterCodexCLI,
		ModelMap:  config.ModelMap{"large": "sol"},
		MaxEffort: config.EffortMap{"large": "medium"},
	}}
	agent := agents.Agent{ID: "vendor:pinned", ModelID: "sol", ModelTier: "large", Effort: "high"}

	got, err := resolveReviewerRuntimeConfig(Request{Profile: profile}, agent)
	if err != nil {
		t.Fatalf("resolveReviewerRuntimeConfig: %v", err)
	}
	if got.model != "sol" || got.effort != "high" {
		t.Fatalf("model_id reviewer = %+v, want model sol effort high (uncapped)", got)
	}
}

func TestMergeReviewerToolEvidenceKeepsTraceOnInvocation(t *testing.T) {
	ok := &llm.ReviewerToolEvidence{DiffStatus: llm.DiffToolStatusSucceeded, Trace: &llm.ReviewerToolTrace{Version: 1}}
	failed := &llm.ReviewerToolEvidence{DiffStatus: llm.DiffToolStatusFailed, DiffDiagnostic: "failed", Trace: &llm.ReviewerToolTrace{Version: 1}}
	for _, pair := range [][2]*llm.ReviewerToolEvidence{{nil, failed}, {failed, nil}, {failed, ok}, {ok, failed}} {
		got := mergeReviewerToolEvidence(pair[0], pair[1])
		if got == nil || got.DiffStatus != failed.DiffStatus || got.DiffDiagnostic != "failed" || got.Trace != nil || failed.Trace == nil || ok.Trace == nil {
			t.Fatalf("aggregate = %#v", got)
		}
	}
}
