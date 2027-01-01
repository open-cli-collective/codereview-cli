package reviewcmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	report "github.com/open-cli-collective/cli-common/progress"
	"github.com/open-cli-collective/cli-common/statedirtest"
	"github.com/spf13/cobra"

	"github.com/open-cli-collective/codereview-cli/internal/agents"
	"github.com/open-cli-collective/codereview-cli/internal/app"
	"github.com/open-cli-collective/codereview-cli/internal/appruntime"
	"github.com/open-cli-collective/codereview-cli/internal/cmd/cmdtest"
	"github.com/open-cli-collective/codereview-cli/internal/cmd/exitcode"
	"github.com/open-cli-collective/codereview-cli/internal/cmd/root"
	"github.com/open-cli-collective/codereview-cli/internal/config"
	"github.com/open-cli-collective/codereview-cli/internal/config/configtest"
	"github.com/open-cli-collective/codereview-cli/internal/datalifecycle"
	"github.com/open-cli-collective/codereview-cli/internal/feedtest"
	"github.com/open-cli-collective/codereview-cli/internal/gateio"
	"github.com/open-cli-collective/codereview-cli/internal/gitprovider"
	"github.com/open-cli-collective/codereview-cli/internal/ledger"
	"github.com/open-cli-collective/codereview-cli/internal/llm"
	"github.com/open-cli-collective/codereview-cli/internal/modelcatalog"
	"github.com/open-cli-collective/codereview-cli/internal/outbox"
	"github.com/open-cli-collective/codereview-cli/internal/pipeline"
	"github.com/open-cli-collective/codereview-cli/internal/plannedactions"
	"github.com/open-cli-collective/codereview-cli/internal/pricing"
	"github.com/open-cli-collective/codereview-cli/internal/reportidentitysnapshot"
	"github.com/open-cli-collective/codereview-cli/internal/review"
	"github.com/open-cli-collective/codereview-cli/internal/reviewplan"
	"github.com/open-cli-collective/codereview-cli/internal/reviewrun"
	"github.com/open-cli-collective/codereview-cli/internal/threadrespond"
	"github.com/open-cli-collective/codereview-cli/internal/view"
)

// A review that is still building its runtime has no run row yet.
func TestReviewHoldsItsProfileFromTheStart(t *testing.T) {
	const prURL = "https://github.com/open-cli-collective/codereview-cli/pull/29"
	for _, command := range []string{"preflight", "review"} {
		t.Run(command, func(t *testing.T) {
			renames := map[string]string{"home": "office"}
			fail := func() error { t.Error("rename went ahead while a review was starting"); return nil }
			cmd, _ := newTestCommand(t, testConfig(), func(ctx context.Context, _ app.OpenRequest) (app.Runtime, error) {
				if err := datalifecycle.RenameProfiles(ctx, nil, renames, fail, fail); !errors.Is(err, datalifecycle.ErrProfileBusy) {
					t.Errorf("rename while %s starts = %v, want ErrProfileBusy", command, err)
				}
				return app.Runtime{Runner: &fakeRunner{result: testPipelineResult(false)}}, nil
			})
			args := []string{"--profile", "home", command, prURL}
			if command == "review" {
				args = append(args, "--dry-run")
			}
			if err := root.Execute(cmd, args); err != nil {
				t.Fatal(err)
			}
			ok := func() error { return nil }
			if err := datalifecycle.RenameProfiles(context.Background(), nil, renames, ok, ok); err != nil {
				t.Errorf("rename after %s = %v", command, err)
			}
		})
	}
}

func TestAuthorPreflightUsesDryRunAndOptionalJudge(t *testing.T) {
	runner := &fakeRunner{result: testPipelineResult(false)}
	var opened app.OpenRequest
	cmd, out := newTestCommand(t, testConfig(), func(_ context.Context, opts app.OpenRequest) (app.Runtime, error) {
		opened = opts
		return app.Runtime{
			Runner:          runner,
			PostingIdentity: gitprovider.Identity{Login: "author"},
		}, nil
	})
	const prURL = "https://github.com/open-cli-collective/codereview-cli/pull/29"
	if err := root.Execute(cmd, []string{"--profile", "home", "preflight", prURL, "--judge-config", "judge.yml"}); err != nil {
		t.Fatal(err)
	}
	if opened.Command != "preflight" || !opened.Preflight || opened.JudgeConfigPath != "judge.yml" || opened.RequireOpinionatedReviewAuthority {
		t.Fatalf("preflight runtime flags = %#v", opened)
	}
	if len(runner.requests) != 1 || len(runner.liveRequests) != 0 {
		t.Fatalf("preflight ran %d dry runs and %d live runs", len(runner.requests), len(runner.liveRequests))
	}
	req := runner.requests[0]
	if !req.Preflight || !req.AllowSelfReview || req.AllowSelfApprove || req.WithoutDiscussion || req.PRRef.Number != 29 {
		t.Fatalf("preflight pipeline flags = %#v", req)
	}
	got := out.String()
	if !strings.Contains(got, "Preflight (private author check)") || strings.Contains(got, "Planned actions:") {
		t.Fatalf("unexpected preflight report: %s", got)
	}
}

func TestAuthorPreflightJudgeFollowsProfile(t *testing.T) {
	t.Chdir(t.TempDir())
	homeJudge := filepath.Join(t.TempDir(), "missing-home-judge.yml")
	workJudge := filepath.Join(t.TempDir(), "missing-work-judge.yml")
	cfg := testConfig()
	home := cfg.Profiles["home"]
	home.Preflight.JudgeConfigPath = homeJudge
	cfg.Profiles["home"] = home
	work := home
	work.Preflight.JudgeConfigPath = workJudge
	cfg.Profiles["work"] = work
	cfg.RepositoryProfiles = []config.RepositoryProfile{
		{Profile: "home", Match: config.RepositoryProfileMatch{Host: "github.com", Namespace: "example"}},
		{Profile: "work", Match: config.RepositoryProfileMatch{Host: "github.com", Namespace: "example", Repos: []string{"work"}}},
	}
	const homePR = "https://github.com/example/home/pull/29"
	const workPR = "https://github.com/example/work/pull/29"
	for _, tc := range []struct {
		name, profile, judge string
		args                 []string
	}{
		{"mapped profile", "home", homeJudge, []string{"--profile", "home", "preflight", homePR}},
		{"other mapped profile", "work", workJudge, []string{"--profile", "work", "preflight", workPR}},
		{"explicit profile", "home", homeJudge, []string{"--profile", "home", "preflight", workPR}},
		{"override", "work", "one-off.yml", []string{"--profile", "work", "preflight", workPR, "--judge-config", "one-off.yml"}},
		{"bypass missing saved file", "work", "", []string{"--profile", "work", "preflight", workPR, "--no-judge"}},
		{"ordinary dry run", "work", "", []string{"--profile", "work", "review", workPR, "--dry-run"}},
		{"ordinary dry run explicit judge", "work", "one-off.yml", []string{"--profile", "work", "review", workPR, "--dry-run", "--judge-config", "one-off.yml"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &fakeRunner{result: testPipelineResult(false)}
			cmd, _ := newTestCommand(t, cfg, func(_ context.Context, req app.OpenRequest) (app.Runtime, error) {
				if req.ProfileName != tc.profile || req.JudgeConfigPath != tc.judge {
					t.Fatalf("resolved profile %q and judge %q, want %q and %q", req.ProfileName, req.JudgeConfigPath, tc.profile, tc.judge)
				}
				return app.Runtime{Runner: runner}, nil
			})
			if err := root.Execute(cmd, tc.args); err != nil {
				t.Fatal(err)
			}
			if len(runner.requests) != 1 {
				t.Fatalf("expected one reviewer pass, got %d", len(runner.requests))
			}
		})
	}
}

func TestAuthorPreflightEmitsIncompleteJSONAndFails(t *testing.T) {
	result := testPipelineResult(false)
	result.Plan.Incomplete = true
	outcome := ledger.OutcomeIncomplete
	result.Run.Outcome = &outcome
	runner := &fakeRunner{result: result}
	cmd, out := newTestCommand(t, testConfig(), func(context.Context, app.OpenRequest) (app.Runtime, error) {
		return app.Runtime{Runner: runner}, nil
	})
	err := root.Execute(cmd, []string{"--profile", "home", "preflight", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--json"})
	if exitcode.FromError(err) != exitcode.Failure {
		t.Fatalf("preflight incomplete error = %v", err)
	}
	var rendered view.ReviewDryRun
	if err := json.Unmarshal(out.Bytes(), &rendered); err != nil {
		t.Fatalf("invalid JSON report: %v", err)
	}
	if rendered.Run.Outcome != outcome.String() {
		t.Fatalf("run outcome = %q, want %q", rendered.Run.Outcome, outcome)
	}
}

func TestAuthorPreflightRejectsReviewControlFlags(t *testing.T) {
	const prURL = "https://github.com/open-cli-collective/codereview-cli/pull/29"
	for _, args := range [][]string{
		{"--dry-run=false"}, {"--retry-posts"}, {"--fresh-session"}, {"--allow-self-approve"},
		{"--judge-config="}, {"--judge-config=judge.yml", "--no-judge"},
		{"--judge-config=judge.yml", "--no-judge=false"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			cmd, _ := newTestCommand(t, testConfig(), func(context.Context, app.OpenRequest) (app.Runtime, error) {
				t.Fatal("invalid preflight flags opened a runtime")
				return app.Runtime{}, nil
			})
			if err := root.Execute(cmd, append([]string{"--profile", "home", "preflight", prURL}, args...)); exitcode.FromError(err) != exitcode.UsageError {
				t.Fatal("invalid preflight flags succeeded")
			}
		})
	}
}

func TestReviewDryRunCallsRunnerAndRendersText(t *testing.T) {
	runner := &fakeRunner{result: testPipelineResult(false)}
	var gotRuntime app.OpenRequest
	var cleanupCalled bool
	cmd, out := newTestCommand(t, testConfig(), func(_ context.Context, opts app.OpenRequest) (app.Runtime, error) {
		gotRuntime = opts
		return app.Runtime{
			Runner:          runner,
			PostingIdentity: gitprovider.Identity{Login: "review-bot", ID: "bot-id"},
			Cleanup:         func() { cleanupCalled = true },
		}, nil
	})

	err := root.Execute(cmd, []string{
		"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29",
		"--dry-run",
		"--agents-dir", "/tmp/agents",
		"--fail-on", "minor",
		"--max-agents", "3",
		"--max-concurrency", "2",
		"--allow-self-review",
		"--allow-self-approve",
		"--no-resolve-threads",
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(runner.requests) != 1 {
		t.Fatalf("runner calls = %d, want 1", len(runner.requests))
	}
	req := runner.requests[0]
	if req.PRRef.Number != 29 || req.ProfileName != "home" || req.PostingIdentity.Login != "review-bot" {
		t.Fatalf("request identity/ref = %#v", req)
	}
	if req.FailOn == nil || *req.FailOn != review.SeverityMinor {
		t.Fatalf("FailOn = %#v, want minor", req.FailOn)
	}
	if len(req.AgentDirs) != 1 || req.AgentDirs[0] != "/tmp/agents" || !req.AllowSelfReview || !req.AllowSelfApprove || !req.NoResolveThreads || !req.MajorRequestChanges {
		t.Fatalf("request flags = %#v", req)
	}
	if req.SelectionModelOverride != "" || req.SelectionEffortOverride != "" ||
		req.SelectionPromptInstructions != "" ||
		req.ReviewerModelOverride != "" || req.ReviewerEffortOverride != "" || req.ReviewerFast {
		t.Fatalf("stage overrides = %#v, want empty when flags omitted", req)
	}
	if gotRuntime.MaxAgents != 3 || gotRuntime.MaxConcurrency != 2 {
		t.Fatalf("runtime opts = %#v, want max agents/concurrency", gotRuntime)
	}
	if gotRuntime.Command != "review" || gotRuntime.Progress == nil || gotRuntime.Warnings != out {
		t.Fatalf("runtime command/progress/warnings = %#v/%#v/%#v, want review/progress/stdout-stderr", gotRuntime.Command, gotRuntime.Progress, gotRuntime.Warnings)
	}
	if !cleanupCalled {
		t.Fatal("runtime cleanup was not called")
	}
	if text := out.String(); !strings.Contains(text, "Post mode: dry_run") || !strings.Contains(text, "Planned actions:") {
		t.Fatalf("stdout = %q, want dry-run render", text)
	}
}

func TestReviewIdentityShadowFlagsAreOptInAndDoNotChangeNormalOutput(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "not-read-shadow.yml")
	tests := []struct {
		name       string
		flags      []string
		wantEnable bool
		wantPath   string
	}{
		{name: "default off"},
		{name: "config path alone is inert", flags: []string{"--identity-shadow-config", configPath}, wantPath: configPath},
		{name: "explicit opt in", flags: []string{"--identity-shadow", "--identity-shadow-config", configPath}, wantEnable: true, wantPath: configPath},
	}
	var normalOutput []byte
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			runner := &fakeRunner{result: testPipelineResult(false)}
			runner.result.ReportIdentity = &reportidentitysnapshot.Snapshot{
				Source:   reportidentitysnapshot.Source{RunID: "private-snapshot"},
				Findings: []review.Finding{{Body: "private shadow body sentinel"}},
			}
			var runtimeRequest app.OpenRequest
			cmd, out := newTestCommand(t, testConfig(), func(_ context.Context, request app.OpenRequest) (app.Runtime, error) {
				runtimeRequest = request
				return app.Runtime{Runner: runner, PostingIdentity: gitprovider.Identity{Login: "review-bot", ID: "bot-id"}}, nil
			})
			args := []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--dry-run", "--json"}
			args = append(args, test.flags...)
			if err := root.Execute(cmd, args); err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if runtimeRequest.IdentityShadow != test.wantEnable || runtimeRequest.IdentityShadowConfigPath != test.wantPath {
				t.Fatalf("runtime shadow request = enabled:%t path:%q, want enabled:%t path:%q", runtimeRequest.IdentityShadow, runtimeRequest.IdentityShadowConfigPath, test.wantEnable, test.wantPath)
			}
			if len(runner.requests) != 1 || runner.requests[0].WithoutDiscussion {
				t.Fatalf("ordinary pipeline request changed: %#v", runner.requests)
			}
			if strings.Contains(out.String(), "private shadow body sentinel") || strings.Contains(out.String(), "private-snapshot") || strings.Contains(out.String(), "identity_shadow") {
				t.Fatalf("shadow data entered normal stdout: %s", out.String())
			}
			if test.name == "default off" {
				normalOutput = append([]byte(nil), out.Bytes()...)
			} else if !bytes.Equal(out.Bytes(), normalOutput) {
				t.Fatalf("normal stdout changed for %s:\n%s\nwant:\n%s", test.name, out.Bytes(), normalOutput)
			}
		})
	}
	if _, err := os.Stat(configPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("config path without opt-in was read or created: %v", err)
	}
}

func TestReviewIdentityShadowFlagsPreserveFailOnExitAndJSON(t *testing.T) {
	var baselineOutput []byte
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("enabled_%t", enabled), func(t *testing.T) {
			runner := &fakeRunner{result: testPipelineResult(true)}
			var runtimeRequest app.OpenRequest
			cmd, out := newTestCommand(t, testConfig(), func(_ context.Context, request app.OpenRequest) (app.Runtime, error) {
				runtimeRequest = request
				return app.Runtime{Runner: runner, PostingIdentity: gitprovider.Identity{Login: "review-bot", ID: "bot-id"}}, nil
			})
			args := []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--dry-run", "--json", "--fail-on", "major"}
			if enabled {
				args = append(args, "--identity-shadow", "--identity-shadow-config", filepath.Join(t.TempDir(), "invalid-shadow.yml"))
			}
			err := root.Execute(cmd, args)
			if err == nil || exitcode.FromError(err) != exitcode.Failure {
				t.Fatalf("fail-on error = %v, want ordinary failure", err)
			}
			if runtimeRequest.IdentityShadow != enabled || len(runner.requests) != 1 {
				t.Fatalf("runtime opt-in/request = %t/%d, want %t/1", runtimeRequest.IdentityShadow, len(runner.requests), enabled)
			}
			if enabled {
				if !bytes.Equal(out.Bytes(), baselineOutput) {
					t.Fatalf("identity shadow changed fail-on JSON:\n%s\nwant:\n%s", out.Bytes(), baselineOutput)
				}
			} else {
				baselineOutput = append([]byte(nil), out.Bytes()...)
			}
		})
	}
}

func TestReviewCarriesChangedCatalogSnapshotThroughRuntimeAndFakeReview(t *testing.T) {
	catalog, catalogDir := reviewTestCatalog(t)
	cfg := testConfig()
	cfg.LLMRuntimes = map[string]config.LLMConfig{}
	cfg.LLMRuntimes["custom-openai"] = config.LLMConfig{
		Provider:   config.LLMProviderOpenAI,
		Auth:       config.LLMAuthAPIKey,
		Adapter:    config.LLMAdapterOpenAIAPI,
		Credential: config.CredentialLocation{Store: "test-memory", Name: "codereview/home-llm"},
		ModelMap:   config.ModelMap{string(config.ModelTierMedium): "custom-review-model"},
		EffortMap:  config.EffortMap{string(config.ModelTierMedium): "low"},
	}
	profile := cfg.Profiles["home"]
	profile.LLMRuntime = "custom-openai"
	profile.Fast = false
	cfg.Profiles["home"] = profile

	in, outTokens := 1_000_000, 1_000_000
	cost := 10.0
	runner := &fakeRunner{result: testPipelineResult(false)}
	runner.result.Plan.Summary.Run.Workstreams = []reviewplan.WorkstreamUsage{{
		Name: "reviewer", Model: "custom-review-model", TokensIn: &in, TokensOut: &outTokens,
		CostUSD: &cost, CostEstimated: true, CostEstimateBasis: "review-command-custom/pricing",
	}}
	runner.result.Plan.Summary.Totals = reviewplan.AggregateUsage{
		TokensIn: &in, TokensOut: &outTokens, CostUSD: &cost,
		CostEstimated: true, CostEstimateBasis: "review-command-custom/pricing",
	}
	var runtimeRequest app.OpenRequest
	cmd, out := newTestCommandWithCatalog(t, cfg, catalogDir, func(_ context.Context, req app.OpenRequest) (app.Runtime, error) {
		runtimeRequest = req
		// The command has already selected and loaded its catalog. Removing the
		// source now proves later runtime and runner stages use that snapshot.
		if err := os.RemoveAll(catalogDir); err != nil {
			t.Fatalf("remove catalog source after selection: %v", err)
		}
		return app.Runtime{
			Runner:          runner,
			PostingIdentity: gitprovider.Identity{Login: "review-bot", ID: "bot-id"},
		}, nil
	})

	if err := root.Execute(cmd, []string{
		"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29",
		"--dry-run", "--json", "--fast",
	}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(runner.requests) != 1 {
		t.Fatalf("runner calls = %d, want 1", len(runner.requests))
	}
	configRevision, profileRevision := "", ""
	if selected := runtimeRequest.Config.Catalog(); selected != nil {
		configRevision = selected.Revision()
	}
	if selected := runtimeRequest.Profile.LLM.Catalog(); selected != nil {
		profileRevision = selected.Revision()
	}
	if configRevision != catalog.Revision() || profileRevision != catalog.Revision() {
		t.Fatalf("runtime catalog revisions = config:%q profile:%q want selected:%q", configRevision, profileRevision, catalog.Revision())
	}
	reviewRequest := runner.requests[0]
	runnerRevision := ""
	if selected := reviewRequest.Profile.LLM.Catalog(); selected != nil {
		runnerRevision = selected.Revision()
	}
	if runnerRevision != catalog.Revision() {
		t.Fatalf("runner catalog revision = %q, want selected %q", runnerRevision, catalog.Revision())
	}
	if got := reviewRequest.Profile.LLM.ModelMap[string(config.ModelTierMedium)]; got != "custom-review-model" {
		t.Fatalf("runner medium model = %q, want custom catalog-backed config", got)
	}
	if got := reviewRequest.Profile.LLM.EffortMap[string(config.ModelTierMedium)]; got != "low" {
		t.Fatalf("runner medium effort = %q, want explicit config override", got)
	}
	if !reviewRequest.ReviewerFast {
		t.Fatal("runner fast request = false, want --fast override over profile default")
	}
	cost, ok := pricing.EstimateUsageUSDFor(reviewRequest.Profile.LLM.Catalog(), "custom-review-model", pricing.Usage{
		TokensIn: &in, TokensOut: &outTokens, Speed: "standard",
	})
	if !ok || cost != 10 {
		t.Fatalf("custom catalog pricing = (%v,%t), want ($10,true)", cost, ok)
	}
	if got := pricing.EstimateBasis(reviewRequest.Profile.LLM.Catalog()); got != "review-command-custom/pricing" {
		t.Fatalf("pricing basis = %q, want cached selected revision", got)
	}
	var rendered map[string]any
	if err := json.Unmarshal(out.Bytes(), &rendered); err != nil {
		t.Fatalf("decode review JSON: %v\n%s", err, out.String())
	}
	assertJSONPath(t, rendered, "artifacts", "dir", "/tmp/run-1")
	assertJSONPath(t, rendered, "summary", "run", "workstreams", 0, "model", "custom-review-model")
}

func TestReviewCommandAcceptanceHarnessComposesDryRun(t *testing.T) {
	result := testPipelineResult(false)
	result.Plan.Summary = reviewplan.Summary{
		Reviewers: []reviewplan.ReviewerSummary{{Name: "harness:reviewer", Findings: 1}},
		Run: reviewplan.RunSummary{
			Adapter:           "fake-llm",
			Model:             "claude-sonnet-4-6",
			PostingIdentity:   "review-bot",
			SelectedReviewers: []string{"harness:reviewer"},
		},
	}
	runner := &fakeRunner{result: result}
	var gotRuntime app.OpenRequest
	var cleanupCalled bool
	cmd, out, errOut := newTestCommandWithStderr(t, testConfig(), func(_ context.Context, opts app.OpenRequest) (app.Runtime, error) {
		gotRuntime = opts
		if opts.Profile.Git.Credential.Name != "codereview/home" {
			t.Fatalf("runtime profile credential ref = %q, want repository-routed home profile", opts.Profile.Git.Credential.Name)
		}
		return app.Runtime{
			Runner:          runner,
			PostingIdentity: gitprovider.Identity{Login: "review-bot", ID: "bot-id"},
			Cleanup:         func() { cleanupCalled = true },
		}, nil
	}, false)

	err := root.Execute(cmd, []string{
		"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29",
		"--dry-run",
		"--json",
		"--quiet",
		"--agents-dir", "/tmp/agents",
		"--fail-on", "minor",
		"--max-agents", "3",
		"--max-concurrency", "2",
		"--allow-self-review",
		"--allow-self-approve",
		"--no-resolve-threads",
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if errOut.Len() != 0 {
		t.Fatalf("stderr = %q, want empty when --quiet is set", errOut.String())
	}
	if !cleanupCalled {
		t.Fatal("runtime cleanup was not called")
	}
	if gotRuntime.MaxAgents != 3 || gotRuntime.MaxConcurrency != 2 {
		t.Fatalf("runtime opts = %#v, want max agents/concurrency", gotRuntime)
	}
	if gotRuntime.PRRef.Number != 29 || gotRuntime.PRRef.Owner != "open-cli-collective" || gotRuntime.PRRef.Repo != "codereview-cli" {
		t.Fatalf("runtime PR ref = %#v, want parsed issue fixture PR", gotRuntime.PRRef)
	}
	if gotRuntime.Command != "review" || gotRuntime.Progress == nil || gotRuntime.Warnings != errOut {
		t.Fatalf("runtime command/progress/warnings = %#v/%#v/%#v, want review/progress/stderr", gotRuntime.Command, gotRuntime.Progress, gotRuntime.Warnings)
	}
	if gotRuntime.RequireOpinionatedReviewAuthority {
		t.Fatal("dry-run runtime should not require opinionated review authority")
	}
	if !gotRuntime.CheckAgentSourceFreshness {
		t.Fatal("dry-run runtime should check agent source freshness")
	}
	if len(runner.requests) != 1 {
		t.Fatalf("runner calls = %d, want 1", len(runner.requests))
	}
	req := runner.requests[0]
	if req.PRRef.Number != 29 || req.ProfileName != "home" || req.PostingIdentity.Login != "review-bot" {
		t.Fatalf("request identity/ref = %#v", req)
	}
	if req.FailOn == nil || *req.FailOn != review.SeverityMinor {
		t.Fatalf("FailOn = %#v, want minor", req.FailOn)
	}
	if len(req.AgentDirs) != 1 || req.AgentDirs[0] != "/tmp/agents" || !req.AllowSelfReview || !req.AllowSelfApprove || !req.NoResolveThreads || !req.MajorRequestChanges {
		t.Fatalf("request flags = %#v", req)
	}

	var rendered map[string]any
	if err := json.Unmarshal(out.Bytes(), &rendered); err != nil {
		t.Fatalf("unmarshal dry-run JSON: %v\n%s", err, out.String())
	}
	assertJSONPath(t, rendered, "run", "run_id", "run-1")
	assertJSONPath(t, rendered, "run", "post_mode", "dry_run")
	if _, ok := rendered["findings"].([]any); !ok {
		t.Fatalf("findings JSON field = %T, want array", rendered["findings"])
	}
	if _, ok := rendered["actions"].([]any); !ok {
		t.Fatalf("actions JSON field = %T, want array", rendered["actions"])
	}
	assertJSONOmitsKeys(t, rendered, map[string]bool{
		"provider_session_id": true,
		"session_row_id":      true,
		"retry":               true,
		"ledger":              true,
		"outbox":              true,
		"gate":                true,
	})
}

func TestReviewActsAsTheProfileNamedOverTheMappedOne(t *testing.T) {
	cfg := testConfig()
	work := cfg.Profiles["home"]
	work.Git.Credential.Name = "codereview/work"
	cfg.Profiles["work"] = work
	cfg.RepositoryProfiles = []config.RepositoryProfile{{
		Profile: "work",
		Match: config.RepositoryProfileMatch{
			Host:      "github.com",
			Namespace: "rianjs",
			Repos:     []string{"bar"},
		},
	}}
	for _, quiet := range []bool{false, true} {
		t.Run(fmt.Sprintf("quiet=%v", quiet), func(t *testing.T) {
			runner := &fakeRunner{result: testPipelineResult(false)}
			cmd, _, errOut := newTestCommandWithStderr(t, cfg, func(_ context.Context, req app.OpenRequest) (app.Runtime, error) {
				if req.Profile.Git.Credential.Name != "codereview/home" {
					t.Fatalf("runtime profile credential ref = %q, want explicit home", req.Profile.Git.Credential.Name)
				}
				return app.Runtime{Runner: runner, PostingIdentity: gitprovider.Identity{Login: "review-bot", ID: "bot-id"}}, nil
			}, quiet)

			if err := root.Execute(cmd, []string{"--profile", "home", "review", "https://github.com/rianjs/bar/pull/29", "--dry-run"}); err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if len(runner.requests) != 1 || runner.requests[0].ProfileName != "home" {
				t.Fatalf("request profile = %#v, want home", runner.requests)
			}
			if quiet {
				if errOut.Len() != 0 {
					t.Fatalf("stderr = %q, want nothing with --quiet", errOut.String())
				}
				return
			}
			if want := "note: repository_profiles maps github.com/rianjs/bar to work; acting as home, named by --profile"; !strings.Contains(errOut.String(), want) {
				t.Fatalf("stderr = %q, want %q", errOut.String(), want)
			}
		})
	}
}

func TestReviewWithoutProfileFailsBeforeRuntime(t *testing.T) {
	cfg := testConfig()
	cfg.RepositoryProfiles = []config.RepositoryProfile{{
		Profile: "home",
		Match:   config.RepositoryProfileMatch{Host: "github.com", Namespace: "example"},
	}}
	for _, args := range [][]string{
		{"review", "https://github.com/example/widget/pull/29", "--dry-run"},
		{"--profile", "", "review", "https://github.com/example/widget/pull/29", "--dry-run"},
		{"preflight", "https://github.com/example/widget/pull/29"},
	} {
		cmd, _ := newTestCommand(t, cfg, func(context.Context, app.OpenRequest) (app.Runtime, error) {
			t.Fatal("runtime opened without --profile")
			return app.Runtime{}, nil
		})
		err := root.Execute(cmd, args)
		if got := exitcode.FromError(err); got != exitcode.UsageError {
			t.Fatalf("%v exit code = %d, want %d", args, got, exitcode.UsageError)
		}
		for _, want := range []string{"profiles: home", "maps github.com/example/widget to home but no longer selects a profile", "cr --profile home"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("%v error = %q, want %q", args, err, want)
			}
		}
	}
}

func TestReviewExplicitProfileHostMismatch(t *testing.T) {
	cfg := testConfig()
	home := cfg.Profiles["home"]
	home.Git.Host = "gitlab.com"
	cfg.Profiles["home"] = home
	cfg.RepositoryProfiles = nil
	work := home
	work.Git.Host = "github.com"
	work.Git.Credential.Name = "codereview/work"
	cfg.Profiles["work"] = work
	cmd, _ := newTestCommand(t, cfg, func(context.Context, app.OpenRequest) (app.Runtime, error) {
		t.Fatal("runtime factory should not be called when route profile host mismatches")
		return app.Runtime{}, nil
	})

	err := root.Execute(cmd, []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--dry-run"})
	if err == nil {
		t.Fatal("Execute error = nil, want host mismatch")
	}
	if got := exitcode.FromError(err); got != exitcode.UsageError {
		t.Fatalf("exit code = %d, want usage", got)
	}
	if !strings.Contains(err.Error(), `PR host "github.com" must match configured git host "gitlab.com"`) {
		t.Fatalf("error = %v, want host mismatch detail", err)
	}
}

func TestReviewHelpDocumentsApprovalFastPaths(t *testing.T) {
	cmd, out := newTestCommand(t, testConfig(), func(context.Context, app.OpenRequest) (app.Runtime, error) {
		t.Fatal("runtime factory should not be called for help")
		return app.Runtime{}, nil
	})

	if err := root.Execute(cmd, []string{"--profile", "home", "review", "--help"}); err != nil {
		t.Fatalf("Execute help: %v", err)
	}
	text := out.String()
	for _, want := range []string{
		"already approved the PR",
		"--rerun to bypass these local gates",
		"--rerun reuse the PR's original reviewer cohort",
		"--session scopes only the orchestrator conversation",
		"--fresh-session",
		"reselects the reviewer cohort",
		"--fast requests fast execution for reviewer agents only",
		"approval override request newer than that marker",
		"--retry-posts is recovery-only",
		"--identity-shadow optionally runs a private report identity diagnostic",
		"--identity-shadow-config",
		"With --dry-run, it makes no Git-provider writes",
		"private diagnostic artifacts beneath the completed run's",
		"artifact directory",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("help = %q, want substring %q", text, want)
		}
	}
}

func TestReviewNoPostIsDryRunAlias(t *testing.T) {
	runner := &fakeRunner{result: testPipelineResult(false)}
	cmd, _ := newTestCommand(t, testConfig(), fakeFactory(runner))

	if err := root.Execute(cmd, []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--no-post"}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(runner.requests) != 1 {
		t.Fatalf("runner calls = %d, want 1", len(runner.requests))
	}
}

func TestReviewDryRunRerunFlagCallsDryRunner(t *testing.T) {
	runner := &fakeRunner{result: testPipelineResult(false)}
	cmd, _ := newTestCommand(t, testConfig(), fakeFactory(runner))

	if err := root.Execute(cmd, []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--dry-run", "--rerun"}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(runner.requests) != 1 {
		t.Fatalf("dry runner calls = %d, want 1", len(runner.requests))
	}
	if len(runner.liveRequests) != 0 {
		t.Fatalf("live runner calls = %d, want 0", len(runner.liveRequests))
	}
	if !runner.requests[0].Rerun {
		t.Fatalf("dry-run request = %#v, want rerun propagated", runner.requests[0])
	}
}

func TestReviewDryRunPassesStageOverrides(t *testing.T) {
	runner := &fakeRunner{result: testPipelineResult(false)}
	cmd, _ := newTestCommand(t, testConfig(), fakeFactory(runner))
	promptPath := filepath.Join(t.TempDir(), "selection.md")
	writeReviewFile(t, promptPath, "Use applies_when as the routing contract.")

	err := root.Execute(cmd, []string{
		"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29",
		"--dry-run",
		"--selection-model", " bench-selection-model ",
		"--selection-effort", " high ",
		"--selection-prompt", promptPath,
		"--reviewer-model", " bench-reviewer-model ",
		"--reviewer-effort", " low ",
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(runner.requests) != 1 {
		t.Fatalf("runner calls = %d, want 1", len(runner.requests))
	}
	req := runner.requests[0]
	if req.SelectionModelOverride != "bench-selection-model" || req.SelectionEffortOverride != "high" {
		t.Fatalf("selection overrides = model:%q effort:%q, want bench-selection-model/high", req.SelectionModelOverride, req.SelectionEffortOverride)
	}
	if req.ReviewerModelOverride != "bench-reviewer-model" || req.ReviewerEffortOverride != "low" {
		t.Fatalf("reviewer overrides = model:%q effort:%q, want bench-reviewer-model/low", req.ReviewerModelOverride, req.ReviewerEffortOverride)
	}
	if req.SelectionPromptInstructions != "Use applies_when as the routing contract." {
		t.Fatalf("selection prompt override instructions = %q", req.SelectionPromptInstructions)
	}
}

func TestReviewDryRunPassesReviewerModelTierOverride(t *testing.T) {
	runner := &fakeRunner{result: testPipelineResult(false)}
	cmd, _ := newTestCommand(t, testConfig(), fakeFactory(runner))

	err := root.Execute(cmd, []string{
		"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29",
		"--dry-run",
		"--reviewer-model-tier", " medium ",
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(runner.requests) != 1 {
		t.Fatalf("runner calls = %d, want 1", len(runner.requests))
	}
	if got := runner.requests[0].ReviewerModelTierOverride; got != "medium" {
		t.Fatalf("reviewer model tier override = %q, want medium", got)
	}
}

func TestReviewNoPostPassesReviewerEffortOverride(t *testing.T) {
	runner := &fakeRunner{result: testPipelineResult(false)}
	cmd, _ := newTestCommand(t, testConfig(), fakeFactory(runner))

	err := root.Execute(cmd, []string{
		"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29",
		"--no-post",
		"--reviewer-effort", "medium",
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(runner.requests) != 1 {
		t.Fatalf("runner calls = %d, want 1", len(runner.requests))
	}
	req := runner.requests[0]
	if req.SelectionModelOverride != "" || req.SelectionEffortOverride != "" || req.ReviewerModelOverride != "" || req.ReviewerModelTierOverride != "" || req.ReviewerEffortOverride != "medium" {
		t.Fatalf("stage overrides = %#v, want reviewer effort only", req)
	}
}

func TestReviewNoPostPassesReviewerModelTierOverride(t *testing.T) {
	runner := &fakeRunner{result: testPipelineResult(false)}
	cmd, _ := newTestCommand(t, testConfig(), fakeFactory(runner))

	err := root.Execute(cmd, []string{
		"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29",
		"--no-post",
		"--reviewer-model-tier", "large",
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(runner.requests) != 1 {
		t.Fatalf("runner calls = %d, want 1", len(runner.requests))
	}
	req := runner.requests[0]
	if req.ReviewerModelTierOverride != "large" || req.ReviewerModelOverride != "" {
		t.Fatalf("reviewer overrides = %#v, want reviewer model tier only", req)
	}
}

func TestReviewDryRunPassesReviewSHAOverrides(t *testing.T) {
	runner := &fakeRunner{result: testPipelineResult(false)}
	cmd, _ := newTestCommand(t, testConfig(), fakeFactory(runner))

	err := root.Execute(cmd, []string{
		"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29",
		"--dry-run",
		"--review-base-sha", " 1111111 ",
		"--review-head-sha", " 2222222 ",
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(runner.requests) != 1 {
		t.Fatalf("runner calls = %d, want 1", len(runner.requests))
	}
	req := runner.requests[0]
	if req.ReviewBaseSHA != "1111111" || req.ReviewHeadSHA != "2222222" {
		t.Fatalf("review SHAs = base:%q head:%q, want 1111111/2222222", req.ReviewBaseSHA, req.ReviewHeadSHA)
	}
}

func TestReviewRejectsInvalidReviewSHAOverrides(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "base only", args: []string{"--dry-run", "--review-base-sha", "1111111"}},
		{name: "head only", args: []string{"--dry-run", "--review-head-sha", "2222222"}},
		{name: "blank base", args: []string{"--dry-run", "--review-base-sha", " ", "--review-head-sha", "2222222"}},
		{name: "invalid head", args: []string{"--dry-run", "--review-base-sha", "1111111", "--review-head-sha", "notsha"}},
		{name: "live", args: []string{"--review-base-sha", "1111111", "--review-head-sha", "2222222"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var factoryCalled bool
			cmd, _ := newTestCommand(t, testConfig(), func(context.Context, app.OpenRequest) (app.Runtime, error) {
				factoryCalled = true
				return app.Runtime{Runner: &fakeRunner{result: testPipelineResult(false)}}, nil
			})

			args := append([]string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29"}, tt.args...)
			err := root.Execute(cmd, args)
			if err == nil {
				t.Fatal("Execute error = nil, want usage error")
			}
			if got := exitcode.FromError(err); got != exitcode.UsageError {
				t.Fatalf("exit code = %d, want usage", got)
			}
			if factoryCalled {
				t.Fatal("runtime factory was called for invalid review SHA override")
			}
		})
	}
}

func TestReviewDryRunPassesWithoutDiscussion(t *testing.T) {
	for _, mode := range []string{"--dry-run", "--no-post"} {
		t.Run(mode, func(t *testing.T) {
			runner := &fakeRunner{result: testPipelineResult(false)}
			cmd, _ := newTestCommand(t, testConfig(), fakeFactory(runner))

			err := root.Execute(cmd, []string{
				"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29",
				mode,
				"--review-base-sha", "1111111",
				"--review-head-sha", "2222222",
				"--without-discussion",
			})
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if len(runner.requests) != 1 {
				t.Fatalf("runner calls = %d, want 1", len(runner.requests))
			}
			if !runner.requests[0].WithoutDiscussion {
				t.Fatal("WithoutDiscussion = false, want true")
			}
		})
	}
}

func TestReviewRejectsWithoutDiscussionOutsidePinnedDryRun(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "live with SHAs", args: []string{"--review-base-sha", "1111111", "--review-head-sha", "2222222", "--without-discussion"}, wantErr: "require --dry-run or --no-post"},
		{name: "live without SHAs", args: []string{"--without-discussion"}, wantErr: "--without-discussion requires --dry-run or --no-post"},
		{name: "dry run without SHAs", args: []string{"--dry-run", "--without-discussion"}, wantErr: "--without-discussion requires --review-base-sha and --review-head-sha"},
		{name: "no post without SHAs", args: []string{"--no-post", "--without-discussion"}, wantErr: "--without-discussion requires --review-base-sha and --review-head-sha"},
		{name: "dry run with base only", args: []string{"--dry-run", "--review-base-sha", "1111111", "--without-discussion"}, wantErr: "must be set together"},
		{name: "fresh session", args: []string{"--dry-run", "--review-base-sha", "1111111", "--review-head-sha", "2222222", "--without-discussion", "--fresh-session"}, wantErr: "--fresh-session cannot be used with --without-discussion"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var factoryCalled bool
			cmd, _ := newTestCommand(t, testConfig(), func(context.Context, app.OpenRequest) (app.Runtime, error) {
				factoryCalled = true
				return app.Runtime{Runner: &fakeRunner{result: testPipelineResult(false), liveResult: testLiveResult(false)}}, nil
			})

			args := append([]string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29"}, tt.args...)
			err := root.Execute(cmd, args)
			if err == nil {
				t.Fatal("Execute error = nil, want usage error")
			}
			if got := exitcode.FromError(err); got != exitcode.UsageError {
				t.Fatalf("exit code = %d, want usage", got)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %q, want %q", err.Error(), tt.wantErr)
			}
			if factoryCalled {
				t.Fatal("runtime factory was called for invalid --without-discussion use")
			}
		})
	}
}

func TestReviewLiveRejectsStageOverridesBeforeRuntimeFactory(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "selection model", args: []string{"--selection-model", "bench-model"}},
		{name: "selection effort", args: []string{"--selection-effort", "high"}},
		{name: "selection prompt", args: []string{"--selection-prompt", "selection.md"}},
		{name: "reviewer model tier", args: []string{"--reviewer-model-tier", "medium"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var factoryCalled bool
			cmd, _ := newTestCommand(t, testConfig(), func(context.Context, app.OpenRequest) (app.Runtime, error) {
				factoryCalled = true
				return app.Runtime{Runner: &fakeRunner{liveResult: testLiveResult(false)}}, nil
			})

			args := append([]string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29"}, tt.args...)
			err := root.Execute(cmd, args)
			if err == nil {
				t.Fatal("Execute error = nil, want usage error")
			}
			if got := exitcode.FromError(err); got != exitcode.UsageError {
				t.Fatalf("exit code = %d, want usage", got)
			}
			if factoryCalled {
				t.Fatal("runtime factory was called for invalid live stage override")
			}
		})
	}
}

func TestReviewRejectsEmptyStageOverridesBeforeRuntimeFactory(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "selection model", args: []string{"--dry-run", "--selection-model", " \t "}},
		{name: "selection effort", args: []string{"--dry-run", "--selection-effort", " \t "}},
		{name: "selection prompt", args: []string{"--dry-run", "--selection-prompt", " \t "}},
		{name: "reviewer model", args: []string{"--dry-run", "--reviewer-model", " \t "}},
		{name: "reviewer model tier", args: []string{"--dry-run", "--reviewer-model-tier", " \t "}},
		{name: "reviewer effort", args: []string{"--dry-run", "--reviewer-effort", " \t "}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var factoryCalled bool
			cmd, _ := newTestCommand(t, testConfig(), func(context.Context, app.OpenRequest) (app.Runtime, error) {
				factoryCalled = true
				return app.Runtime{Runner: &fakeRunner{result: testPipelineResult(false)}}, nil
			})

			args := append([]string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29"}, tt.args...)
			err := root.Execute(cmd, args)
			if err == nil {
				t.Fatal("Execute error = nil, want usage error")
			}
			if got := exitcode.FromError(err); got != exitcode.UsageError {
				t.Fatalf("exit code = %d, want usage", got)
			}
			if factoryCalled {
				t.Fatal("runtime factory was called for empty stage override")
			}
		})
	}
}

func TestReviewEmptyStageOverrideErrorPrecedence(t *testing.T) {
	cmd, _ := newTestCommand(t, testConfig(), func(context.Context, app.OpenRequest) (app.Runtime, error) {
		t.Fatal("runtime factory was called for empty stage overrides")
		return app.Runtime{}, nil
	})

	err := root.Execute(cmd, []string{
		"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29",
		"--dry-run",
		"--selection-effort", "xhigh",
		"--selection-prompt", " ",
	})
	if err == nil || err.Error() != "--selection-prompt must be non-empty" {
		t.Fatalf("Execute error = %v, want empty selection-prompt error", err)
	}
}

func TestReviewRejectsInvalidModelEffortBeforeRuntimeFactory(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "selection", args: []string{"--dry-run", "--selection-effort", "ultra"}},
		{name: "reviewer", args: []string{"--dry-run", "--reviewer-effort", "ultra"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var factoryCalled bool
			cmd, _ := newTestCommand(t, testConfig(), func(context.Context, app.OpenRequest) (app.Runtime, error) {
				factoryCalled = true
				return app.Runtime{Runner: &fakeRunner{result: testPipelineResult(false)}}, nil
			})

			err := root.Execute(cmd, append([]string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29"}, tt.args...))
			if err == nil {
				t.Fatal("Execute error = nil, want usage error")
			}
			if got := exitcode.FromError(err); got != exitcode.UsageError {
				t.Fatalf("exit code = %d, want usage", got)
			}
			if factoryCalled {
				t.Fatal("runtime factory was called for invalid effort")
			}
		})
	}
}

func TestReviewPassesExtendedClaudeCLIEffortToRuntimeFactory(t *testing.T) {
	for _, effort := range []string{"xhigh", "max"} {
		t.Run(effort, func(t *testing.T) {
			var factoryCalled bool
			cmd, _ := newTestCommand(t, testConfig(), func(context.Context, app.OpenRequest) (app.Runtime, error) {
				factoryCalled = true
				return app.Runtime{Runner: &fakeRunner{result: testPipelineResult(false)}}, nil
			})

			err := root.Execute(cmd, []string{
				"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29",
				"--dry-run", "--reviewer-effort", effort,
			})
			if err != nil {
				t.Fatalf("Execute error = %v", err)
			}
			if !factoryCalled {
				t.Fatal("runtime factory was not called for supported effort")
			}
		})
	}
}

func TestReviewPassesExtendedPiEffortOverrides(t *testing.T) {
	cfg := testConfig()
	profile := cfg.Profiles["home"]
	profile.LLM = config.LLMConfig{
		Provider: config.LLMProviderPi,
		Auth:     config.LLMAuthSubscription,
		Adapter:  config.LLMAdapterPiRPC,
	}
	cfg.Profiles["home"] = profile
	runner := &fakeRunner{result: testPipelineResult(false)}
	cmd, _ := newTestCommand(t, cfg, fakeFactory(runner))

	err := root.Execute(cmd, []string{
		"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29",
		"--dry-run",
		"--selection-effort", "xhigh",
		"--reviewer-effort", "max",
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(runner.requests) != 1 {
		t.Fatalf("runner calls = %d, want 1", len(runner.requests))
	}
	req := runner.requests[0]
	if req.SelectionEffortOverride != "xhigh" || req.ReviewerEffortOverride != "max" {
		t.Fatalf("effort overrides = %q/%q, want xhigh/max", req.SelectionEffortOverride, req.ReviewerEffortOverride)
	}
}

func TestReviewRejectsInvalidReviewerModelTierBeforeRuntimeFactory(t *testing.T) {
	var factoryCalled bool
	cmd, _ := newTestCommand(t, testConfig(), func(context.Context, app.OpenRequest) (app.Runtime, error) {
		factoryCalled = true
		return app.Runtime{Runner: &fakeRunner{result: testPipelineResult(false)}}, nil
	})

	err := root.Execute(cmd, []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--dry-run", "--reviewer-model-tier", "flagship"})
	if err == nil {
		t.Fatal("Execute error = nil, want usage error")
	}
	if got := exitcode.FromError(err); got != exitcode.UsageError {
		t.Fatalf("exit code = %d, want usage", got)
	}
	if factoryCalled {
		t.Fatal("runtime factory was called for invalid reviewer model tier")
	}
}

func TestReviewRejectsReviewerModelAndReviewerModelTierTogether(t *testing.T) {
	var factoryCalled bool
	cmd, _ := newTestCommand(t, testConfig(), func(context.Context, app.OpenRequest) (app.Runtime, error) {
		factoryCalled = true
		return app.Runtime{Runner: &fakeRunner{result: testPipelineResult(false)}}, nil
	})

	err := root.Execute(cmd, []string{
		"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29",
		"--dry-run",
		"--reviewer-model", "bench-model",
		"--reviewer-model-tier", "medium",
	})
	if err == nil {
		t.Fatal("Execute error = nil, want usage error")
	}
	if got := exitcode.FromError(err); got != exitcode.UsageError {
		t.Fatalf("exit code = %d, want usage", got)
	}
	if factoryCalled {
		t.Fatal("runtime factory was called for conflicting reviewer model flags")
	}
}

func TestReviewRejectsRemovedLLMFlags(t *testing.T) {
	for _, args := range [][]string{
		{"--dry-run", "--llm-model", "bench-model"},
		{"--dry-run", "--llm-effort", "high"},
	} {
		cmd, _ := newTestCommand(t, testConfig(), fakeFactory(&fakeRunner{result: testPipelineResult(false)}))
		err := root.Execute(cmd, append([]string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29"}, args...))
		if err == nil {
			t.Fatal("Execute error = nil, want usage error")
		}
		if got := exitcode.FromError(err); got != exitcode.UsageError {
			t.Fatalf("exit code = %d, want usage", got)
		}
	}
}

func TestReviewRejectsInvalidSelectionPromptFileBeforeRuntimeFactory(t *testing.T) {
	tests := []struct {
		name string
		path string
	}{
		{name: "missing", path: filepath.Join(t.TempDir(), "missing.md")},
		{name: "directory", path: t.TempDir()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var factoryCalled bool
			cmd, _ := newTestCommand(t, testConfig(), func(context.Context, app.OpenRequest) (app.Runtime, error) {
				factoryCalled = true
				return app.Runtime{Runner: &fakeRunner{result: testPipelineResult(false)}}, nil
			})
			err := root.Execute(cmd, []string{
				"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29",
				"--dry-run",
				"--selection-prompt", tt.path,
			})
			if err == nil {
				t.Fatal("Execute error = nil, want usage error")
			}
			if got := exitcode.FromError(err); got != exitcode.UsageError {
				t.Fatalf("exit code = %d, want usage", got)
			}
			if factoryCalled {
				t.Fatal("runtime factory was called for invalid selection prompt path")
			}
		})
	}
}

func TestReviewRejectsEmptySelectionPromptFileBeforeRuntimeFactory(t *testing.T) {
	promptPath := filepath.Join(t.TempDir(), "selection.md")
	writeReviewFile(t, promptPath, "  \n\t  ")
	var factoryCalled bool
	cmd, _ := newTestCommand(t, testConfig(), func(context.Context, app.OpenRequest) (app.Runtime, error) {
		factoryCalled = true
		return app.Runtime{Runner: &fakeRunner{result: testPipelineResult(false)}}, nil
	})

	err := root.Execute(cmd, []string{
		"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29",
		"--dry-run",
		"--selection-prompt", promptPath,
	})
	if err == nil {
		t.Fatal("Execute error = nil, want usage error")
	}
	if got := exitcode.FromError(err); got != exitcode.UsageError {
		t.Fatalf("exit code = %d, want usage", got)
	}
	if factoryCalled {
		t.Fatal("runtime factory was called for empty selection prompt file")
	}
}

func TestReviewProfileResolveThreadsNeverDisablesThreadResolution(t *testing.T) {
	cfg := testConfig()
	profile := cfg.Profiles["home"]
	profile.ReviewPolicy.ResolveThreads = config.ResolveThreadsNever
	cfg.Profiles["home"] = profile
	runner := &fakeRunner{result: testPipelineResult(false)}
	cmd, _ := newTestCommand(t, cfg, fakeFactory(runner))

	if err := root.Execute(cmd, []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--dry-run"}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(runner.requests) != 1 || !runner.requests[0].NoResolveThreads {
		t.Fatalf("request NoResolveThreads = %#v, want true from profile", runner.requests)
	}
}

func TestReviewPassesRetentionConfigToRuntimeFactory(t *testing.T) {
	tests := []struct {
		name           string
		maxAgeDays     int
		enforcement    config.RetentionEnforcement
		keepWorkbench  bool
		wantLiveMaxAge time.Duration
		wantForever    bool
		wantManualOnly bool
	}{
		{
			name:           "manual forever",
			maxAgeDays:     0,
			enforcement:    config.RetentionManualOnly,
			wantForever:    true,
			wantManualOnly: true,
		},
		{
			name:           "automatic positive max age",
			maxAgeDays:     30,
			wantLiveMaxAge: 30 * 24 * time.Hour,
			wantManualOnly: false,
		},
		{
			name:           "workbench retention opt-out",
			maxAgeDays:     90,
			keepWorkbench:  true,
			wantLiveMaxAge: 90 * 24 * time.Hour,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.Data.Retention = config.RetentionConfig{
				MaxAgeDays:  &tt.maxAgeDays,
				Enforcement: tt.enforcement,
			}
			cfg.Data.KeepWorkbench = tt.keepWorkbench
			runner := &fakeRunner{result: testPipelineResult(false)}
			var got app.OpenRequest
			cmd, _ := newTestCommand(t, cfg, func(_ context.Context, opts app.OpenRequest) (app.Runtime, error) {
				got = opts
				return app.Runtime{Runner: runner, PostingIdentity: gitprovider.Identity{Login: "review-bot", ID: "bot-id"}}, nil
			})

			if err := root.Execute(cmd, []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--dry-run"}); err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if got.Retention.LiveForever != tt.wantForever || got.Retention.LiveMaxAge != tt.wantLiveMaxAge || got.RetentionManualOnly != tt.wantManualOnly {
				t.Fatalf("runtime retention = %#v manual %v, want forever=%v max_age=%s manual=%v", got.Retention, got.RetentionManualOnly, tt.wantForever, tt.wantLiveMaxAge, tt.wantManualOnly)
			}
			if got.KeepWorkbench != tt.keepWorkbench {
				t.Fatalf("runtime KeepWorkbench = %v, want %v", got.KeepWorkbench, tt.keepWorkbench)
			}
		})
	}
}

func TestReviewKeepWorkbenchFlagOverridesConfig(t *testing.T) {
	for _, tt := range []struct {
		name        string
		configValue bool
		flags       []string
		want        bool
	}{
		{name: "config true without flag", configValue: true, want: true},
		{name: "config false without flag", want: false},
		{name: "flag overrides config false", flags: []string{"--keep-workbench"}, want: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.Data.KeepWorkbench = tt.configValue
			runner := &fakeRunner{result: testPipelineResult(false)}
			var got app.OpenRequest
			cmd, _ := newTestCommand(t, cfg, func(_ context.Context, opts app.OpenRequest) (app.Runtime, error) {
				got = opts
				return app.Runtime{Runner: runner, PostingIdentity: gitprovider.Identity{Login: "review-bot", ID: "bot-id"}}, nil
			})
			args := []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--dry-run"}
			args = append(args, tt.flags...)
			if err := root.Execute(cmd, args); err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if got.KeepWorkbench != tt.want {
				t.Fatalf("runtime KeepWorkbench = %v, want %v", got.KeepWorkbench, tt.want)
			}
		})
	}
}

func TestRetentionPolicyFromConfigDefaultsWhenMaxAgeOmitted(t *testing.T) {
	got, err := appruntime.RetentionPolicyFromConfig(config.RetentionConfig{})
	if err != nil {
		t.Fatalf("RetentionPolicyFromConfig: %v", err)
	}
	if got.LiveForever || got.LiveMaxAge != 3*24*time.Hour || got.DryRunMaxAge != 0 {
		t.Fatalf("retention policy = %#v, want the 3-day default window", got)
	}
}

func TestReviewLiveCallsRunnerAndRendersText(t *testing.T) {
	runner := &fakeRunner{liveResult: testLiveResult(false)}
	cmd, _ := newTestCommand(t, testConfig(), fakeFactory(runner))

	if err := root.Execute(cmd, []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--rerun"}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(runner.liveRequests) != 1 {
		t.Fatalf("live runner calls = %d, want 1", len(runner.liveRequests))
	}
	if len(runner.requests) != 0 {
		t.Fatalf("dry runner calls = %d, want 0", len(runner.requests))
	}
	if !runner.liveFlags[0].Rerun || runner.liveFlags[0].RetryPosts {
		t.Fatalf("live flags = %#v, want rerun only", runner.liveFlags[0])
	}
	if !runner.liveRequests[0].Rerun || runner.liveRequests[0].FreshSession {
		t.Fatalf("pipeline request = %#v, want rerun with reusable provider session", runner.liveRequests[0])
	}
}

func TestReviewLiveFailureRendersStatusOnStdoutAndExitsUpstream(t *testing.T) {
	failure := gitprovider.WrapError(gitprovider.ErrRetryable, gitprovider.OperationGetPR, errors.New("github: status 502 (gave up after 6 attempts)"))
	tests := []struct {
		name    string
		factory func(*fakeRunner) RuntimeFactory
	}{
		{name: "runner failure", factory: fakeFactory},
		{name: "runtime failure", factory: func(*fakeRunner) RuntimeFactory {
			return func(context.Context, app.OpenRequest) (app.Runtime, error) { return app.Runtime{}, failure }
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd, out, _ := newTestCommandWithStderr(t, testConfig(), tt.factory(&fakeRunner{liveErr: failure}), true)
			err := root.Execute(cmd, []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29"})
			if exitcode.FromError(err) != exitcode.UpstreamError {
				t.Fatalf("exit = %d for %v, want upstream", exitcode.FromError(err), err)
			}
			for _, want := range []string{"Status: error\n", "Exit code: 5\n", "gave up after 6 attempts"} {
				if !strings.Contains(out.String(), want) {
					t.Fatalf("stdout = %q, want %q", out.String(), want)
				}
			}
			if strings.Contains(out.String(), "Run: ") {
				t.Fatalf("stdout = %q, want no empty run line", out.String())
			}

			cmd, out, _ = newTestCommandWithStderr(t, testConfig(), tt.factory(&fakeRunner{liveErr: failure}), true)
			err = root.Execute(cmd, []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--json"})
			if exitcode.FromError(err) != exitcode.UpstreamError {
				t.Fatalf("json exit = %d for %v, want upstream", exitcode.FromError(err), err)
			}
			var rendered map[string]any
			if decodeErr := json.Unmarshal(out.Bytes(), &rendered); decodeErr != nil {
				t.Fatalf("decode %q: %v", out.String(), decodeErr)
			}
			assertJSONPath(t, rendered, "status", "error")
			assertJSONPath(t, rendered, "message", failure.Error())
			assertJSONPath(t, rendered, "outbox", "exit_code", float64(exitcode.UpstreamError))
		})
	}
}

func TestReviewDryRunFailureLeavesStdoutEmpty(t *testing.T) {
	failure := gitprovider.WrapError(gitprovider.ErrRetryable, gitprovider.OperationGetPR, errors.New("github: status 502"))
	cmd, out, _ := newTestCommandWithStderr(t, testConfig(), fakeFactory(&fakeRunner{err: failure}), true)
	err := root.Execute(cmd, []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--dry-run"})
	if exitcode.FromError(err) != exitcode.UpstreamError {
		t.Fatalf("exit = %d for %v, want upstream", exitcode.FromError(err), err)
	}
	if out.Len() != 0 {
		t.Fatalf("stdout = %q, want empty", out.String())
	}
}

func TestReviewLiveIncompletePostsNameTheCause(t *testing.T) {
	result := testLiveResult(false)
	result.ExitCode = exitcode.UpstreamError
	result.Outbox = outbox.Result{Outcome: ledger.OutcomeIncomplete, ExitCode: exitcode.UpstreamError, Pending: 2, PendingError: "SubmitReview: github: status 502"}
	cmd, out, _ := newTestCommandWithStderr(t, testConfig(), fakeFactory(&fakeRunner{liveResult: result}), true)

	err := root.Execute(cmd, []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29"})
	if exitcode.FromError(err) != exitcode.UpstreamError {
		t.Fatalf("exit = %d for %v, want upstream", exitcode.FromError(err), err)
	}
	for _, text := range []string{err.Error(), out.String()} {
		if !strings.Contains(text, "2 post(s) still pending") || !strings.Contains(text, "status 502") || !strings.Contains(text, "run cr review again") {
			t.Fatalf("text = %q, want pending count, cause and next step", text)
		}
	}
}

func TestReviewLivePassesReviewerModelAndEffortOverrides(t *testing.T) {
	runner := &fakeRunner{liveResult: testLiveResult(false)}
	cmd, _ := newTestCommand(t, testConfig(), fakeFactory(runner))

	if err := root.Execute(cmd, []string{
		"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29",
		"--rerun",
		"--reviewer-model", "openai-codex/gpt-5.6-luna",
		"--reviewer-effort", "high",
	}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(runner.liveRequests) != 1 {
		t.Fatalf("live runner calls = %d, want 1", len(runner.liveRequests))
	}
	req := runner.liveRequests[0]
	if req.ReviewerModelOverride != "openai-codex/gpt-5.6-luna" || req.ReviewerEffortOverride != "high" {
		t.Fatalf("reviewer overrides = model:%q effort:%q, want Luna/high", req.ReviewerModelOverride, req.ReviewerEffortOverride)
	}
}

func TestReviewFreshSessionPropagatesWithoutChangingRunMode(t *testing.T) {
	liveRunner := &fakeRunner{liveResult: testLiveResult(false)}
	liveCmd, _ := newTestCommand(t, testConfig(), fakeFactory(liveRunner))
	if err := root.Execute(liveCmd, []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--rerun", "--fresh-session", "--session", "daily"}); err != nil {
		t.Fatalf("live Execute: %v", err)
	}
	if len(liveRunner.liveRequests) != 1 || !liveRunner.liveRequests[0].Rerun || !liveRunner.liveRequests[0].FreshSession || liveRunner.liveRequests[0].SessionName != "daily" {
		t.Fatalf("live request = %#v, want rerun/fresh named session", liveRunner.liveRequests)
	}

	dryRunner := &fakeRunner{result: testPipelineResult(false)}
	dryCmd, _ := newTestCommand(t, testConfig(), fakeFactory(dryRunner))
	if err := root.Execute(dryCmd, []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--dry-run", "--fresh-session"}); err != nil {
		t.Fatalf("dry-run Execute: %v", err)
	}
	if len(dryRunner.requests) != 1 || !dryRunner.requests[0].FreshSession || dryRunner.requests[0].Rerun {
		t.Fatalf("dry-run request = %#v, want fresh provider session with ordinary local gates", dryRunner.requests)
	}
}

func TestReviewFastPropagatesToPipelineRequest(t *testing.T) {
	runner := &fakeRunner{result: testPipelineResult(false)}
	cmd, _ := newTestCommand(t, testConfig(), fakeFactory(runner))
	if err := root.Execute(cmd, []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--dry-run", "--fast", "--reviewer-model", "claude-fable-5-2"}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(runner.requests) != 1 || !runner.requests[0].ReviewerFast {
		t.Fatalf("requests = %#v, want reviewer fast", runner.requests)
	}
}

func TestReviewFastPreferencePrecedence(t *testing.T) {
	for _, tt := range []struct {
		name        string
		profileFast bool
		flags       []string
		want        bool
	}{
		{name: "default off"},
		{name: "profile default", profileFast: true, want: true},
		{name: "flag enables", flags: []string{"--fast"}, want: true},
		{name: "explicit fast false overrides profile", profileFast: true, flags: []string{"--fast=false"}},
		{name: "no-fast overrides profile", profileFast: true, flags: []string{"--no-fast"}},
		{name: "explicit no-fast false enables", flags: []string{"--no-fast=false"}, want: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testConfig()
			profile := cfg.Profiles["home"]
			profile.Fast = tt.profileFast
			cfg.Profiles["home"] = profile
			runner := &fakeRunner{result: testPipelineResult(false)}
			cmd, _ := newTestCommand(t, cfg, fakeFactory(runner))
			args := []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--dry-run"}
			args = append(args, tt.flags...)
			if err := root.Execute(cmd, args); err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if len(runner.requests) != 1 || runner.requests[0].ReviewerFast != tt.want {
				t.Fatalf("requests = %#v, want ReviewerFast=%t", runner.requests, tt.want)
			}
		})
	}
}

func TestReviewRetryPostsUsesEffectiveFastPreference(t *testing.T) {
	cfg := testConfig()
	profile := cfg.Profiles["home"]
	profile.Fast = true
	cfg.Profiles["home"] = profile

	t.Run("profile fast rejects before runtime construction", func(t *testing.T) {
		factoryCalled := false
		cmd, _ := newTestCommand(t, cfg, func(context.Context, app.OpenRequest) (app.Runtime, error) {
			factoryCalled = true
			return app.Runtime{}, nil
		})
		err := root.Execute(cmd, []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--retry-posts"})
		if exitcode.FromError(err) != exitcode.UsageError || factoryCalled {
			t.Fatalf("Execute error = %v, factory called = %t, want usage before runtime", err, factoryCalled)
		}
	})

	t.Run("no-fast permits retry", func(t *testing.T) {
		runner := &fakeRunner{liveResult: testLiveResult(false)}
		cmd, _ := newTestCommand(t, cfg, fakeFactory(runner))
		if err := root.Execute(cmd, []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--retry-posts", "--no-fast"}); err != nil {
			t.Fatalf("Execute: %v", err)
		}
		if len(runner.liveRequests) != 1 || runner.liveRequests[0].ReviewerFast {
			t.Fatalf("live requests = %#v, want standard-speed retry", runner.liveRequests)
		}
	})
}

func TestReviewLiveSessionPassesNamedSession(t *testing.T) {
	runner := &fakeRunner{liveResult: testLiveResult(false)}
	cmd, _ := newTestCommand(t, testConfig(), fakeFactory(runner))

	if err := root.Execute(cmd, []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--session", " daily "}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(runner.liveRequests) != 1 {
		t.Fatalf("live runner calls = %d, want 1", len(runner.liveRequests))
	}
	if runner.liveRequests[0].SessionName != "daily" {
		t.Fatalf("SessionName = %q, want daily", runner.liveRequests[0].SessionName)
	}
}

func TestReviewLiveRetryPostsCallsRunner(t *testing.T) {
	runner := &fakeRunner{liveResult: testLiveResult(false)}
	cmd, _ := newTestCommand(t, testConfig(), fakeFactory(runner))

	if err := root.Execute(cmd, []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--retry-posts"}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(runner.liveRequests) != 1 {
		t.Fatalf("live runner calls = %d, want 1", len(runner.liveRequests))
	}
	if runner.liveFlags[0].Rerun || !runner.liveFlags[0].RetryPosts {
		t.Fatalf("live flags = %#v, want retry-posts only", runner.liveFlags[0])
	}
}

func TestReviewRejectsInvalidInputs(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "missing pr", args: []string{"--profile", "home", "review", "--dry-run"}},
		{name: "bad url", args: []string{"--profile", "home", "review", "not-a-url", "--dry-run"}},
		{name: "wrong host", args: []string{"--profile", "home", "review", "https://gitlab.com/open-cli-collective/codereview-cli/pull/29", "--dry-run"}},
		{name: "bad fail on", args: []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--dry-run", "--fail-on", "urgent"}},
		{name: "negative agents", args: []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--dry-run", "--max-agents", "-1"}},
		{name: "negative concurrency", args: []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--dry-run", "--max-concurrency", "-1"}},
		{name: "rerun retry conflict", args: []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--rerun", "--retry-posts"}},
		{name: "session dry run", args: []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--dry-run", "--session", "daily"}},
		{name: "session no post", args: []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--no-post", "--session", "daily"}},
		{name: "session retry posts", args: []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--retry-posts", "--session", "daily"}},
		{name: "fresh session retry posts", args: []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--retry-posts", "--fresh-session"}},
		{name: "fast retry posts", args: []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--retry-posts", "--fast"}},
		{name: "fast flag conflict", args: []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--dry-run", "--fast", "--no-fast"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runner := &fakeRunner{result: testPipelineResult(false)}
			cmd, _ := newTestCommand(t, testConfig(), fakeFactory(runner))
			err := root.Execute(cmd, tt.args)
			if err == nil {
				t.Fatal("Execute error = nil, want usage failure")
			}
			if got := exitcode.FromError(err); got != exitcode.UsageError {
				t.Fatalf("exit code = %d, want usage", got)
			}
			if len(runner.requests) != 0 {
				t.Fatalf("runner calls = %d, want 0", len(runner.requests))
			}
		})
	}
}

func TestReviewDryRunJSONHasNoTextQuotaPrefix(t *testing.T) {
	runner := &fakeRunner{result: testPipelineResult(false)}
	cmd, out := newTestCommand(t, testConfig(), fakeFactory(runner))

	if err := root.Execute(cmd, []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--dry-run", "--json"}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if strings.Contains(out.String(), "Quota:") {
		t.Fatalf("JSON output contains text quota prefix: %s", out.String())
	}
	var decoded view.ReviewDryRun
	if err := json.Unmarshal(out.Bytes(), &decoded); err != nil {
		t.Fatalf("Unmarshal: %v\n%s", err, out.String())
	}
	if decoded.Run.RunID != "run-1" || decoded.Quota == nil || len(decoded.Actions) != 1 {
		t.Fatalf("decoded = %#v", decoded)
	}
	if decoded.FailOnTriggered || decoded.Artifacts.FindingsJSON != "/tmp/run-1/findings.json" || decoded.Artifacts.RollupMarkdown != "/tmp/run-1/rollup.md" {
		t.Fatalf("decoded artifacts/fail-on = %#v", decoded)
	}
}

func TestReviewDryRunProgressWritesToStderr(t *testing.T) {
	runner := &fakeRunner{result: testPipelineResult(false)}
	cmd, out, errOut := newTestCommandWithStderr(t, testConfig(), fakeFactory(runner), false)

	if err := root.Execute(cmd, []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--dry-run", "--json"}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	stderr := errOut.String()
	for _, want := range []string{
		`command="review" op="load_config" target="config"`,
		`command="review" op="parse_pr" target="pr"`,
		`command="review" op="resolve_profile" target="profile"`,
		`command="review" op="build_runtime" target="runtime"`,
		`command="review" op="execute_dry_run" target="pr"`,
		`command="review" op="render_result" target="stdout"`,
	} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("stderr = %q, want substring %q", stderr, want)
		}
	}
	if strings.Contains(out.String(), "cr progress") {
		t.Fatalf("stdout leaked progress = %q", out.String())
	}
}

func TestReviewQuietSuppressesProgressOnly(t *testing.T) {
	runner := &fakeRunner{result: testPipelineResult(false)}
	cmd, out, errOut := newTestCommandWithStderr(t, testConfig(), fakeFactory(runner), true)

	if err := root.Execute(cmd, []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--dry-run", "--json"}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if errOut.Len() != 0 {
		t.Fatalf("stderr = %q, want no progress output", errOut.String())
	}
	var decoded view.ReviewDryRun
	if err := json.Unmarshal(out.Bytes(), &decoded); err != nil {
		t.Fatalf("Unmarshal: %v\n%s", err, out.String())
	}
	if decoded.Run.PostMode != "dry_run" {
		t.Fatalf("decoded post mode = %q, want dry_run", decoded.Run.PostMode)
	}
}

func TestReviewQuietSuppressesProgressOnlyForTextOutput(t *testing.T) {
	runner := &fakeRunner{result: testPipelineResult(false)}
	cmd, out, errOut := newTestCommandWithStderr(t, testConfig(), fakeFactory(runner), true)

	if err := root.Execute(cmd, []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--dry-run"}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if errOut.Len() != 0 {
		t.Fatalf("stderr = %q, want no progress output", errOut.String())
	}
	if strings.Contains(out.String(), "cr progress") {
		t.Fatalf("stdout leaked progress = %q", out.String())
	}
	if !strings.Contains(out.String(), "Post mode: dry_run") {
		t.Fatalf("stdout = %q, want text dry-run render", out.String())
	}
}

func TestReviewDryRunTextProgressWritesStructuredStderrWithoutStdoutLeak(t *testing.T) {
	runner := &fakeRunner{result: testPipelineResult(false)}
	cmd, out, errOut := newTestCommandWithStderr(t, testConfig(), fakeFactory(runner), false)

	if err := root.Execute(cmd, []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--dry-run"}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if strings.Contains(out.String(), "cr progress") {
		t.Fatalf("stdout leaked progress = %q", out.String())
	}
	if !strings.Contains(out.String(), "Post mode: dry_run") {
		t.Fatalf("stdout = %q, want text dry-run render", out.String())
	}
	assertProgressOutput(t, errOut.String(), []string{
		`command="review" op="load_config" target="config"`,
		`command="review" op="execute_dry_run" target="pr"`,
		`command="review" op="render_result" target="stdout"`,
	})
}

func assertProgressOutput(t *testing.T, stderr string, wants []string) {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(stderr), "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) == "" {
		t.Fatal("stderr has no progress lines")
	}
	for _, line := range lines {
		if !strings.HasPrefix(line, "cr progress ") {
			t.Fatalf("stderr line = %q, want progress prefix", line)
		}
		if !strings.Contains(line, " event=") || !strings.Contains(line, ` command="`) || !strings.Contains(line, ` op="`) || !strings.Contains(line, ` target="`) {
			t.Fatalf("stderr line = %q, want structured progress fields", line)
		}
	}
	for _, want := range wants {
		if !strings.Contains(stderr, want) {
			t.Fatalf("stderr = %q, want substring %q", stderr, want)
		}
	}
}

func TestReviewFailOnReturnsFailureAfterRendering(t *testing.T) {
	runner := &fakeRunner{result: testPipelineResult(true)}
	cmd, out := newTestCommand(t, testConfig(), fakeFactory(runner))

	err := root.Execute(cmd, []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--dry-run", "--fail-on", "major"})
	if err == nil {
		t.Fatal("Execute error = nil, want fail-on failure")
	}
	if got := exitcode.FromError(err); got != exitcode.Failure {
		t.Fatalf("exit code = %d, want failure", got)
	}
	if !strings.Contains(out.String(), "Automated PR Review") {
		t.Fatalf("stdout = %q, want rendered review before fail-on error", out.String())
	}
}

func TestReviewLiveFailOnReturnsFailureAfterRendering(t *testing.T) {
	runner := &fakeRunner{liveResult: testLiveResult(true)}
	cmd, out := newTestCommand(t, testConfig(), fakeFactory(runner))

	err := root.Execute(cmd, []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--fail-on", "major"})
	if err == nil {
		t.Fatal("Execute error = nil, want fail-on failure")
	}
	if got := exitcode.FromError(err); got != exitcode.Failure {
		t.Fatalf("exit code = %d, want failure", got)
	}
	if !strings.Contains(out.String(), "Status: continue") {
		t.Fatalf("stdout = %q, want live render before fail-on error", out.String())
	}
	if !strings.Contains(out.String(), "Fail-on: triggered") {
		t.Fatalf("stdout = %q, want live fail-on signal", out.String())
	}
}

func TestReviewLiveOutboxExitReturnsAfterRendering(t *testing.T) {
	live := testLiveResult(false)
	live.ExitCode = exitcode.UpstreamError
	live.Outbox.ExitCode = exitcode.UpstreamError
	live.Message = "review premises moved"
	runner := &fakeRunner{liveResult: live}
	cmd, out := newTestCommand(t, testConfig(), fakeFactory(runner))

	err := root.Execute(cmd, []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29"})
	if err == nil {
		t.Fatal("Execute error = nil, want upstream failure")
	}
	if got := exitcode.FromError(err); got != exitcode.UpstreamError {
		t.Fatalf("exit code = %d, want upstream", got)
	}
	if !strings.Contains(out.String(), "Message: review premises moved") {
		t.Fatalf("stdout = %q, want live render before exit error", out.String())
	}
}

func TestReviewLiveNonUpstreamExitCodesReturnAfterRendering(t *testing.T) {
	tests := []struct {
		name string
		code int
	}{
		{name: "failure", code: exitcode.Failure},
		{name: "auth", code: exitcode.AuthConfigError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			live := testLiveResult(false)
			live.ExitCode = tt.code
			live.Outbox.ExitCode = tt.code
			runner := &fakeRunner{liveResult: live}
			cmd, out := newTestCommand(t, testConfig(), fakeFactory(runner))

			err := root.Execute(cmd, []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29"})
			if err == nil {
				t.Fatal("Execute error = nil, want live exit failure")
			}
			if got := exitcode.FromError(err); got != tt.code {
				t.Fatalf("exit code = %d, want %d", got, tt.code)
			}
			if !strings.Contains(out.String(), "Exit code: "+strconv.Itoa(tt.code)) {
				t.Fatalf("stdout = %q, want rendered exit code %d", out.String(), tt.code)
			}
		})
	}
}

func TestNewReviewDryRunRejectsInvalidPlannedPayload(t *testing.T) {
	result := testPipelineResult(false)
	result.PlannedActions[0].PayloadDecodeError = errors.New("invalid payload JSON")

	_, err := view.NewReviewDryRun(result)
	if err == nil {
		t.Fatal("newReviewDryRun error = nil, want invalid payload failure")
	}
	if !strings.Contains(err.Error(), "invalid payload JSON") {
		t.Fatalf("newReviewDryRun error = %v, want payload JSON failure", err)
	}
}

func TestNewReviewDryRunMapsPlanSummary(t *testing.T) {
	tokensIn := 1200
	wall := int64(5000)
	result := testPipelineResult(false)
	result.Plan.Summary = reviewplan.Summary{
		Reviewers: []reviewplan.ReviewerSummary{{Name: "go:tests", Findings: 2}},
		Threads:   reviewplan.ThreadCounts{Considered: 3, Summarized: 2, Resolved: 1},
		Run: reviewplan.RunSummary{
			ToolVersion:       "0.0.0-test",
			Adapter:           "claude_cli",
			Model:             "sonnet",
			PostingIdentity:   "review-bot",
			SelectedReviewers: []string{"go:tests"},
			ReviewerCoverage: []reviewplan.ReviewerCoverageSummary{{
				AgentID:        "go:tests",
				Status:         "complete_broad",
				Scope:          []string{"main.go"},
				InspectedFiles: []string{"main.go"},
			}},
			WallDurationMS: &wall,
			Workstreams:    []reviewplan.WorkstreamUsage{{Name: "go:tests", Model: "sonnet", TokensIn: &tokensIn}},
		},
		Totals: reviewplan.AggregateUsage{TokensIn: &tokensIn},
	}

	rendered, err := view.NewReviewDryRun(result)
	if err != nil {
		t.Fatalf("newReviewDryRun: %v", err)
	}
	summary := rendered.Summary
	if len(summary.Reviewers) != 1 || summary.Reviewers[0].Name != "go:tests" || summary.Reviewers[0].Findings != 2 {
		t.Fatalf("summary reviewers = %#v", summary.Reviewers)
	}
	if summary.Threads != (view.ReviewThreadCounts{Considered: 3, Summarized: 2, Resolved: 1}) {
		t.Fatalf("summary threads = %#v", summary.Threads)
	}
	run := summary.Run
	if run.ToolVersion != "0.0.0-test" || run.Adapter != "claude_cli" || run.Model != "sonnet" ||
		run.PostingIdentity != "review-bot" || len(run.SelectedReviewers) != 1 ||
		run.WallDurationMS == nil || *run.WallDurationMS != wall {
		t.Fatalf("summary run = %#v", run)
	}
	if len(run.Workstreams) != 1 || run.Workstreams[0].Name != "go:tests" ||
		run.Workstreams[0].TokensIn == nil || *run.Workstreams[0].TokensIn != tokensIn ||
		run.Workstreams[0].CostUSD != nil {
		t.Fatalf("summary workstreams = %#v", run.Workstreams)
	}
	if len(run.ReviewerCoverage) != 1 ||
		run.ReviewerCoverage[0].AgentID != "go:tests" ||
		run.ReviewerCoverage[0].Status != "complete_broad" ||
		len(run.ReviewerCoverage[0].InspectedFiles) != 1 ||
		run.ReviewerCoverage[0].InspectedFiles[0] != "main.go" {
		t.Fatalf("reviewer coverage = %#v", run.ReviewerCoverage)
	}
	if rendered.Summary.Totals.TokensIn == nil || *rendered.Summary.Totals.TokensIn != tokensIn || rendered.Summary.Totals.CostUSD != nil {
		t.Fatalf("summary totals = %#v", rendered.Summary.Totals)
	}
}

func TestReviewMapsRunnerError(t *testing.T) {
	runner := &fakeRunner{err: gitprovider.ErrRetryable}
	cmd, _ := newTestCommand(t, testConfig(), fakeFactory(runner))

	err := root.Execute(cmd, []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--dry-run"})
	if err == nil {
		t.Fatal("Execute error = nil, want runner error")
	}
	if got := exitcode.FromError(err); got != exitcode.UpstreamError {
		t.Fatalf("exit code = %d, want upstream", got)
	}
}

func TestReviewMapsUnsafeAgentSourceError(t *testing.T) {
	runner := &fakeRunner{err: fmt.Errorf("%w: profile agent source agents is not trusted", agents.ErrUnsafeSource)}
	cmd, _ := newTestCommand(t, testConfig(), fakeFactory(runner))

	err := root.Execute(cmd, []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--dry-run"})
	if err == nil {
		t.Fatal("Execute error = nil, want runner error")
	}
	if got := exitcode.FromError(err); got != exitcode.UsageError {
		t.Fatalf("exit code = %d, want usage", got)
	}
}

type fakeRunner struct {
	result          pipeline.Result
	err             error
	requests        []pipeline.Request
	liveResult      reviewrun.Result
	liveErr         error
	liveRequests    []pipeline.Request
	liveFlags       []reviewrun.Flags
	respondResult   threadrespond.Result
	respondErr      error
	respondRequests []threadrespond.Request
}

func (r *fakeRunner) DryRun(_ context.Context, req pipeline.Request) (pipeline.Result, error) {
	r.requests = append(r.requests, req)
	if r.err != nil {
		return pipeline.Result{}, r.err
	}
	return r.result, nil
}

func (r *fakeRunner) Live(_ context.Context, req pipeline.Request, flags reviewrun.Flags) (reviewrun.Result, error) {
	r.liveRequests = append(r.liveRequests, req)
	r.liveFlags = append(r.liveFlags, flags)
	if r.liveErr != nil {
		return reviewrun.Result{}, r.liveErr
	}
	return r.liveResult, nil
}

func (r *fakeRunner) Respond(_ context.Context, req threadrespond.Request) (threadrespond.Result, error) {
	r.respondRequests = append(r.respondRequests, req)
	if r.respondErr != nil {
		return threadrespond.Result{}, r.respondErr
	}
	return r.respondResult, nil
}

func fakeFactory(runner *fakeRunner) RuntimeFactory {
	return func(context.Context, app.OpenRequest) (app.Runtime, error) {
		return app.Runtime{Runner: runner, Responder: runner, PostingIdentity: gitprovider.Identity{Login: "review-bot", ID: "bot-id"}}, nil
	}
}

func assertJSONPath(t *testing.T, root any, path ...any) {
	t.Helper()
	current := root
	for _, segment := range path[:len(path)-1] {
		switch key := segment.(type) {
		case string:
			object, ok := current.(map[string]any)
			if !ok {
				t.Fatalf("JSON path %v segment %q reached %T, want object", path, key, current)
			}
			current = object[key]
		case int:
			array, ok := current.([]any)
			if !ok {
				t.Fatalf("JSON path %v segment %d reached %T, want array", path, key, current)
			}
			if key < 0 || key >= len(array) {
				t.Fatalf("JSON path %v segment %d out of bounds len %d", path, key, len(array))
			}
			current = array[key]
		default:
			t.Fatalf("unsupported JSON path segment %T", segment)
		}
	}
	want := path[len(path)-1]
	if got := current; got != want {
		t.Fatalf("JSON path %v = %#v, want %#v", path[:len(path)-1], got, want)
	}
}

func assertJSONOmitsKeys(t *testing.T, value any, forbidden map[string]bool) {
	t.Helper()
	switch typed := value.(type) {
	case map[string]any:
		for key, child := range typed {
			if forbidden[key] {
				t.Fatalf("dry-run JSON leaked harness-only key %q", key)
			}
			assertJSONOmitsKeys(t, child, forbidden)
		}
	case []any:
		for _, child := range typed {
			assertJSONOmitsKeys(t, child, forbidden)
		}
	}
}

func newTestCommand(t *testing.T, cfg config.File, factory RuntimeFactory) (*cobra.Command, *bytes.Buffer) {
	t.Helper()
	statedirtest.Hermetic(t)
	path := filepath.Join(t.TempDir(), "config.yml")
	if err := config.Save(path, cfg); err != nil {
		t.Fatalf("Save config: %v", err)
	}
	opts := &root.Options{
		ConfigPath: path,
		Quiet:      true,
		Stdin:      strings.NewReader(""),
	}
	cmd, out, _ := cmdtest.New(opts, func(cmd *cobra.Command, opts *root.Options) {
		RegisterWithFactory(cmd, opts, factory)
		registerPreflightWithFactory(cmd, opts, factory)
	})
	opts.Stderr = out
	return cmd, out
}

func newTestCommandWithCatalog(t *testing.T, cfg config.File, catalogDir string, factory RuntimeFactory) (*cobra.Command, *bytes.Buffer) {
	t.Helper()
	statedirtest.Hermetic(t)
	path := filepath.Join(t.TempDir(), "config.yml")
	if err := config.Save(path, cfg); err != nil {
		t.Fatalf("Save config: %v", err)
	}
	opts := &root.Options{
		ConfigPath:  path,
		CatalogPath: catalogDir,
		Quiet:       true,
		Stdin:       strings.NewReader(""),
	}
	cmd, out, _ := cmdtest.New(opts, func(cmd *cobra.Command, opts *root.Options) {
		RegisterWithFactory(cmd, opts, factory)
	})
	opts.Stderr = out
	return cmd, out
}

func newTestCommandWithStderr(t *testing.T, cfg config.File, factory RuntimeFactory, quiet bool) (*cobra.Command, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	statedirtest.Hermetic(t)
	path := filepath.Join(t.TempDir(), "config.yml")
	if err := config.Save(path, cfg); err != nil {
		t.Fatalf("Save config: %v", err)
	}
	cmd, out, errOut := cmdtest.New(&root.Options{
		ConfigPath: path,
		Quiet:      quiet,
		Stdin:      strings.NewReader(""),
	}, func(cmd *cobra.Command, opts *root.Options) {
		RegisterWithFactory(cmd, opts, factory)
	})
	return cmd, out, errOut
}

func testConfig() config.File {
	return configtest.File()
}

func reviewTestCatalog(t *testing.T) (*modelcatalog.Catalog, string) {
	t.Helper()
	_, testFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	source := t.TempDir()
	dataDir := filepath.Join(filepath.Dir(testFile), "..", "..", "modelcatalog", "data")
	files := map[string][]byte{}
	for _, name := range []string{"manifest.json", "runtimes.csv", "models.csv", "defaults.csv", "pricing.csv"} {
		body, err := os.ReadFile(filepath.Join(dataDir, name)) // #nosec G304 -- dataDir is the repository fixture.
		if err != nil {
			t.Fatalf("read catalog %s: %v", name, err)
		}
		files[name] = body
	}
	files["models.csv"] = append(files["models.csv"], []byte("openai-api-key,custom-review-model,low|medium,Y,,,https://example.invalid/custom-review-model,2026-10-03\n")...)
	files["defaults.csv"] = []byte(strings.Replace(string(files["defaults.csv"]), "openai-api-key,medium,gpt-6.2-sol,low,", "openai-api-key,medium,custom-review-model,medium,", 1))
	files["pricing.csv"] = append(files["pricing.csv"], []byte("custom-review-model,standard,all,3,7,1,0.5,,,https://example.invalid/custom-review-model,2026-10-03\n")...)
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(source, name), body, 0o600); err != nil { // #nosec G703 -- source is under t.TempDir.
			t.Fatalf("write catalog %s: %v", name, err)
		}
	}
	manifestBody, err := os.ReadFile(filepath.Join(source, "manifest.json")) // #nosec G304 -- source is under t.TempDir.
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var manifest modelcatalog.Manifest
	if err := json.Unmarshal(manifestBody, &manifest); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	manifest.Revision = "review-command-custom"
	for _, name := range []string{"models.csv", "defaults.csv", "pricing.csv"} {
		manifest.Files[name] = fmt.Sprintf("%x", sha256.Sum256(files[name]))
	}
	manifestBody, err = json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatalf("encode manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(source, "manifest.json"), append(manifestBody, '\n'), 0o600); err != nil { // #nosec G703 -- source is under t.TempDir.
		t.Fatalf("write manifest: %v", err)
	}
	catalog, err := modelcatalog.LoadPath(source)
	if err != nil {
		t.Fatalf("LoadPath: %v", err)
	}
	return catalog, source
}

func testPipelineResult(failOnTriggered bool) pipeline.Result {
	ref := gitprovider.PRRef{Host: "github.com", Owner: "open-cli-collective", Repo: "codereview-cli", Number: 29}
	side := review.DiffSideRight
	line := 2
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	return pipeline.Result{
		Run: ledger.Run{
			RunID:           "run-1",
			PRKey:           "github.com_open-cli-collective_codereview-cli_29",
			PostMode:        ledger.PostModeDryRun,
			PostingIdentity: "review-bot",
			ArtifactPath:    "/tmp/run-1",
		},
		PR: gitprovider.PR{
			Ref:   ref,
			Title: "CR-20",
			URL:   "https://github.com/open-cli-collective/codereview-cli/pull/29",
		},
		PRKey: "github.com_open-cli-collective_codereview-cli_29",
		Artifacts: pipeline.ArtifactPaths{
			Dir:            "/tmp/run-1",
			DiffPatch:      "/tmp/run-1/diff.patch",
			SlicesDir:      "/tmp/run-1/slices",
			FindingsJSON:   "/tmp/run-1/findings.json",
			RollupMarkdown: "/tmp/run-1/rollup.md",
			AgentLogsDir:   "/tmp/run-1/agent-logs",
		},
		QuotaSupported:  true,
		Quota:           llm.Quota{BlockRemainingPct: 87, WeeklyRemainingPct: 64},
		FailOnTriggered: failOnTriggered,
		Plan: reviewplan.Plan{
			RollupMarkdown: "## Automated PR Review\n\nBody.",
			AnchoredFindings: []reviewplan.AnchoredFinding{{
				FindingID: "finding-1",
				Severity:  review.SeverityMajor,
				FilePath:  "main.go",
				Anchoring: review.AnchoringInline,
				Side:      &side,
				Line:      &line,
				Body:      "Fix this",
			}},
			Actions: []reviewplan.Action{{
				Action: plannedactions.Action{
					ActionID: "inline_comment-1", Kind: reviewplan.ActionKindInlineComment, FindingID: "finding-1",
					PlannedAt: now, Status: reviewplan.ActionStatusPlannedOnly,
					InlineComment: &reviewplan.InlineCommentPayload{
						Body: "Fix this", Path: "main.go", Side: review.DiffSideRight, Line: 2, SubjectType: review.AnchorKindLine,
					},
				},
				Marker: reviewplan.MarkerPlacement{BodyBearing: true},
			}},
		},
		PlannedActions: []ledger.PlannedAction{{
			Action: plannedactions.Action{
				ActionID: "inline_comment-1", Kind: ledger.PlannedActionInlineComment, FindingID: "finding-1", PlannedAt: now,
				InlineComment: &plannedactions.InlineCommentPayload{Body: "Fix this", Path: "main.go"}, Status: ledger.PlannedActionPlannedOnly,
			},
			RunID: "run-1",
		}},
	}
}

func testLiveResult(failOnTriggered bool) reviewrun.Result {
	ref := gitprovider.PRRef{Host: "github.com", Owner: "open-cli-collective", Repo: "codereview-cli", Number: 29}
	return reviewrun.Result{
		Status: gateio.StatusContinue,
		Run: ledger.Run{
			RunID:           "run-live",
			PRKey:           "github.com_open-cli-collective_codereview-cli_29",
			PostMode:        ledger.PostModeLive,
			PostingIdentity: "review-bot",
			ArtifactPath:    "/tmp/run-live",
		},
		PR: gitprovider.PR{
			Ref:   ref,
			Title: "CR-21",
			URL:   "https://github.com/open-cli-collective/codereview-cli/pull/29",
		},
		PRKey:           "github.com_open-cli-collective_codereview-cli_29",
		Outbox:          outbox.Result{Outcome: ledger.OutcomeComment, ExitCode: 0, Posted: 2},
		FailOnTriggered: failOnTriggered,
	}
}

func writeReviewFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
}

func TestFakeFactoryErrorIsReturned(t *testing.T) {
	factoryErr := errors.New("factory failed")
	cmd, _ := newTestCommand(t, testConfig(), func(context.Context, app.OpenRequest) (app.Runtime, error) {
		return app.Runtime{}, factoryErr
	})
	err := root.Execute(cmd, []string{"--profile", "home", "review", "https://github.com/open-cli-collective/codereview-cli/pull/29", "--dry-run"})
	if !errors.Is(err, factoryErr) {
		t.Fatalf("Execute error = %v, want factory error", err)
	}
}

func TestReviewWritesAStatusFeedAndLeavesItsOutputAlone(t *testing.T) {
	const pr = "https://github.com/open-cli-collective/codereview-cli/pull/29"
	run := func(runner *fakeRunner) (string, string, error) {
		cmd, out, errOut := newTestCommandWithStderr(t, testConfig(), fakeFactory(runner), true)
		err := root.Execute(cmd, []string{"--profile", "home", "--quiet", "review", pr})
		return out.String(), errOut.String(), err
	}
	for _, tt := range []struct {
		name   string
		runner func() *fakeRunner
		state  string
	}{
		{"posted", func() *fakeRunner { return &fakeRunner{liveResult: testLiveResult(false)} }, "done"},
		{"failed", func() *fakeRunner { return &fakeRunner{liveErr: errors.New("upstream gave up")} }, "error"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(report.EnvDir, "")
			plainOut, plainErr, _ := run(tt.runner())
			dir := t.TempDir()
			t.Setenv(report.EnvDir, dir)
			out, errOut, err := run(tt.runner())
			if out != plainOut || errOut != plainErr {
				t.Errorf("the feed changed the output:\n%s%s\nwas:\n%s%s", out, errOut, plainOut, plainErr)
			}
			files, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
			if len(files) != 1 {
				t.Fatalf("feeds = %v, want one", files)
			}
			feed, readErr := feedtest.ReadFile(files[0])
			if readErr != nil {
				t.Fatal(readErr)
			}
			if feed.Run.Title != "review open-cli-collective/codereview-cli#29" || feed.End == nil || feed.End.State != tt.state || feed.End.Exit != exitcode.FromError(err) {
				t.Errorf("run %+v end %+v, cr exits %d", feed.Run, feed.End, exitcode.FromError(err))
			}
			if tt.state == "done" && (feed.End.Outcome["outcome"] != ledger.OutcomeComment.String() || feed.End.Msg != "Outcome: "+ledger.OutcomeComment.String()) {
				t.Errorf("end %+v, want the posted outcome", feed.End)
			}
		})
	}
}
