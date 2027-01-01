package benchmarkcmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/open-cli-collective/cli-common/statedirtest"

	"github.com/open-cli-collective/codereview-cli/internal/app"
	"github.com/open-cli-collective/codereview-cli/internal/benchmark"
	"github.com/open-cli-collective/codereview-cli/internal/cmd/cmdtest"
	"github.com/open-cli-collective/codereview-cli/internal/cmd/exitcode"
	"github.com/open-cli-collective/codereview-cli/internal/cmd/root"
	"github.com/open-cli-collective/codereview-cli/internal/config"
	"github.com/open-cli-collective/codereview-cli/internal/configedit"
	"github.com/open-cli-collective/codereview-cli/internal/datalifecycle"
	"github.com/open-cli-collective/codereview-cli/internal/gitprovider"
	"github.com/open-cli-collective/codereview-cli/internal/ledger"
	"github.com/open-cli-collective/codereview-cli/internal/pipeline"
	"github.com/open-cli-collective/codereview-cli/internal/reviewrun"
)

func TestRunRejectsInProcessWithCRBinBeforeArtifacts(t *testing.T) {
	cmd, _ := newTestCommand(t)
	suitePath := writeBenchmarkSuite(t, validBenchmarkSuite(t))
	resultsDir := filepath.Join(t.TempDir(), "results")

	err := root.Execute(cmd, []string{
		"--profile", "home", "benchmark", "run", suitePath,
		"--results-dir", resultsDir,
		"--in-process",
		"--cr-bin", "cr",
	})
	if err == nil || exitcode.FromError(err) != exitcode.UsageError {
		t.Fatalf("Execute error = %v, want usage error", err)
	}
	if !strings.Contains(err.Error(), "--in-process and --cr-bin") {
		t.Fatalf("error = %v, want flag conflict", err)
	}
	if _, statErr := os.Stat(resultsDir); !os.IsNotExist(statErr) {
		t.Fatalf("results dir stat error = %v, want not created", statErr)
	}
}

func TestRunInProcessManifestUsesExplicitMarker(t *testing.T) {
	statedirtest.Hermetic(t)
	cmd, out := newTestCommand(t)
	suitePath := writeBenchmarkSuite(t, validBenchmarkSuite(t))
	resultsDir := filepath.Join(t.TempDir(), "results")
	withBenchmarkRunSeams(t, fixedBenchmarkTime(), func(context.Context, string, []string) reviewCommandResult {
		return reviewCommandResult{Stdout: reviewDryRunJSON(t, "in-process-run"), ExitCode: exitcode.Success}
	})

	if err := root.Execute(cmd, []string{
		"--profile", "home", "benchmark", "run", suitePath,
		"--candidate", "first",
		"--case", "case_one",
		"--results-dir", resultsDir,
		"--in-process",
		"--json",
	}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	var got benchmarkSuiteSummary
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("summary JSON: %v", err)
	}
	if got.CRBin != benchmarkInProcessCRBin {
		t.Fatalf("cr_bin = %q, want %q", got.CRBin, benchmarkInProcessCRBin)
	}
	var manifest benchmarkManifest
	data, err := os.ReadFile(got.Artifacts.Manifest)
	if err != nil {
		t.Fatalf("ReadFile manifest: %v", err)
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatalf("manifest JSON: %v", err)
	}
	if manifest.CRBin != benchmarkInProcessCRBin {
		t.Fatalf("manifest cr_bin = %q, want %q", manifest.CRBin, benchmarkInProcessCRBin)
	}
}

// saveTeamConfig saves the test config with a profile team that uses home's
// credentials, and returns its path.
func saveTeamConfig(t *testing.T) string {
	t.Helper()
	statedirtest.Hermetic(t)
	cfg := testConfig()
	cfg.Profiles["team"] = cfg.Profiles["home"]
	path := filepath.Join(t.TempDir(), "config.yml")
	if err := config.Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	return path
}

func renameProfile(path, from, to string) func() error {
	return func() error {
		return config.Edit(path, nil, func(cfg *config.File) error {
			renamed, _, err := configedit.RenameProfile(*cfg, from, to)
			*cfg = renamed
			return err
		})
	}
}

// inProcessRun is a benchmark command line and the suite it reads.
type inProcessRun struct {
	profile       string // --profile
	first, second string // the candidates' profiles
	selected      string // --candidate
}

func (r inProcessRun) args(t *testing.T) (args []string, resultsDir string) {
	t.Helper()
	parts := strings.Split(validBenchmarkSuite(t), "profile: home")
	if len(parts) != 3 {
		t.Fatalf("suite names profile home %d times, want 2", len(parts)-1)
	}
	suitePath := writeBenchmarkSuite(t, parts[0]+"profile: "+r.first+parts[1]+"profile: "+r.second+parts[2])
	resultsDir = filepath.Join(t.TempDir(), "results")
	args = []string{"--profile", r.profile, "benchmark", "run", suitePath, "--case", "case_one", "--results-dir", resultsDir, "--in-process"}
	if r.selected != "" {
		args = append(args, "--candidate", r.selected)
	}
	return args, resultsDir
}

func TestRunInProcessHoldsEveryCandidatesProfile(t *testing.T) {
	path := saveTeamConfig(t)
	still := func() error { return nil }
	renames := []map[string]string{{"team": "staff"}, {"home": "house"}}
	runs := 0
	withBenchmarkRunSeams(t, fixedBenchmarkTime(), func(ctx context.Context, _ string, _ []string) reviewCommandResult {
		// The profile that this candidate does not use is held too.
		if err := datalifecycle.RenameProfiles(ctx, nil, renames[runs], still, still); !errors.Is(err, datalifecycle.ErrProfileBusy) {
			t.Errorf("rename %v during the run = %v, want ErrProfileBusy", renames[runs], err)
		}
		runs++
		return reviewCommandResult{Stdout: reviewDryRunJSON(t, "run"), ExitCode: exitcode.Success}
	})
	cmd, _, _ := cmdtest.New(&root.Options{ConfigPath: path, Quiet: true}, Register)
	args, _ := inProcessRun{profile: "home", first: "home", second: "team"}.args(t)
	if err := root.Execute(cmd, args); err != nil {
		t.Fatal(err)
	}
	if runs != 2 {
		t.Fatalf("runs = %d, want 2", runs)
	}
	for _, rename := range renames {
		if err := datalifecycle.RenameProfiles(context.Background(), nil, rename, still, still); err != nil {
			t.Errorf("rename %v after the run = %v", rename, err)
		}
	}
}

// Each case does what the error says, literally, and runs again.
func TestRunInProcessStopsWhenTheConfigChangedWhileItWaited(t *testing.T) {
	const suiteRemedy = "update the suite file with the new name, or another profile"
	for _, tc := range []struct {
		name      string
		run       inProcessRun
		renames   [][2]string // none is an unrelated edit
		exit      int
		want      string
		unwanted  string
		corrected inProcessRun
	}{
		{
			name:    "only --profile is gone",
			run:     inProcessRun{profile: "home", first: "team", second: "team"},
			renames: [][2]string{{"home", "house"}},
			exit:    exitcode.UsageError,
			want:    `no profile "home"; profiles: house, team — it was renamed or removed while this command was starting; pass the new name, or another profile, to --profile`, unwanted: "suite file",
			corrected: inProcessRun{profile: "house", first: "team", second: "team"},
		},
		{
			name:    "only a candidate's is gone",
			run:     inProcessRun{profile: "home", first: "home", second: "team"},
			renames: [][2]string{{"team", "staff"}},
			exit:    exitcode.UsageError,
			want:    `candidate second names profile "team", which is no longer configured; profiles: home, staff`, unwanted: "to --profile",
			corrected: inProcessRun{profile: "home", first: "home", second: "staff"},
		},
		{
			name:      "both are gone, one profile",
			run:       inProcessRun{profile: "home", first: "home", second: "team"},
			renames:   [][2]string{{"home", "house"}},
			exit:      exitcode.UsageError,
			want:      `candidate first names profile "home", which is no longer configured; profiles: house, team — a rename or removal finished while this command was starting; ` + suiteRemedy + `; "home" is gone too, so pass its new name, or another profile, to --profile`,
			corrected: inProcessRun{profile: "house", first: "house", second: "team"},
		},
		{
			name:      "both are gone, two profiles",
			run:       inProcessRun{profile: "home", first: "team", second: "team"},
			renames:   [][2]string{{"home", "house"}, {"team", "staff"}},
			exit:      exitcode.UsageError,
			want:      `candidate first names profile "team"; candidate second names profile "team", which is no longer configured; profiles: house, staff — a rename or removal finished while this command was starting; ` + suiteRemedy + `; "home" is gone too, so pass its new name, or another profile, to --profile`,
			corrected: inProcessRun{profile: "house", first: "staff", second: "staff"},
		},
		{
			name:      "an unselected candidate's and --profile are gone",
			run:       inProcessRun{profile: "home", first: "home", second: "team", selected: "second"},
			renames:   [][2]string{{"home", "house"}},
			exit:      exitcode.UsageError,
			want:      `candidate first names profile "home"`,
			corrected: inProcessRun{profile: "house", first: "house", second: "team", selected: "second"},
		},
		{
			name: "neither, an unrelated edit",
			run:  inProcessRun{profile: "home", first: "home", second: "team"},
			exit: exitcode.Failure, want: config.ErrChanged.Error(),
			corrected: inProcessRun{profile: "home", first: "home", second: "team"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := saveTeamConfig(t)
			runs := 0
			withBenchmarkRunSeams(t, fixedBenchmarkTime(), func(context.Context, string, []string) reviewCommandResult {
				runs++
				return reviewCommandResult{Stdout: reviewDryRunJSON(t, "run"), ExitCode: exitcode.Success}
			})
			execute := func(args []string) error {
				cmd, _, _ := cmdtest.New(&root.Options{ConfigPath: path, Quiet: true}, Register)
				return root.Execute(cmd, args)
			}
			args, resultsDir := tc.run.args(t)
			done := make(chan error, 1)
			// The command waits for team's lock while the config changes.
			if err := datalifecycle.RenameProfiles(context.Background(), nil, map[string]string{"team": "staff"}, func() error { return nil }, func() error {
				go func() { done <- execute(args) }()
				select {
				case err := <-done:
					t.Errorf("benchmark ended before the config changed: %v", err)
					done <- err
				case <-time.After(300 * time.Millisecond):
				}
				for _, rename := range tc.renames {
					if err := renameProfile(path, rename[0], rename[1])(); err != nil {
						return err
					}
				}
				if len(tc.renames) > 0 {
					return nil
				}
				return config.Edit(path, nil, func(cfg *config.File) error {
					cfg.Data.KeepWorkbench = !cfg.Data.KeepWorkbench
					return nil
				})
			}); err != nil {
				t.Fatal(err)
			}
			err := <-done
			if exitcode.FromError(err) != tc.exit || runs != 0 {
				t.Fatalf("benchmark = %v (exit %d) after %d runs, want exit %d before any", err, exitcode.FromError(err), runs, tc.exit)
			}
			if !strings.Contains(err.Error(), tc.want) || tc.unwanted != "" && strings.Contains(err.Error(), tc.unwanted) {
				t.Errorf("benchmark = %q\nwant it to contain %q and not %q", err, tc.want, tc.unwanted)
			}
			if _, err := os.Stat(resultsDir); !os.IsNotExist(err) {
				t.Errorf("results dir = %v, want not created", err)
			}
			args, _ = tc.corrected.args(t)
			if err := execute(args); err != nil || runs == 0 {
				t.Errorf("benchmark run as the error says = %v after %d runs", err, runs)
			}
		})
	}
}

func TestInProcessExecutorOpensAndCleansRuntimePerCell(t *testing.T) {
	var openCount, cleanupCount int
	var openRequests []app.OpenRequest
	var pipelineRequests []pipeline.Request
	var progressOutput bytes.Buffer
	opts := &root.Options{Stderr: &progressOutput}
	logger := root.NewProgressLogger(opts)
	cfg := testConfig()
	cfg.Data.KeepWorkbench = true
	executor := inProcessExecutor{
		opts:   opts,
		cfg:    cfg,
		logger: logger,
		open: func(_ context.Context, req app.OpenRequest) (app.Runtime, error) {
			if cleanupCount != openCount {
				t.Fatalf("cleanup count before open = %d, want %d", cleanupCount, openCount)
			}
			openCount++
			openRequests = append(openRequests, req)
			runID := fmt.Sprintf("in-process-run-%d", req.PRRef.Number)
			return app.Runtime{
				Runner: benchmarkTestRunner{dryRun: func(_ context.Context, req pipeline.Request) (pipeline.Result, error) {
					pipelineRequests = append(pipelineRequests, req)
					return pipeline.Result{
						Run:               ledger.Run{RunID: runID, ArtifactPath: t.TempDir()},
						WithoutDiscussion: req.WithoutDiscussion,
						PR:                gitprovider.PR{URL: req.PRURL},
					}, nil
				}},
				Cleanup: func() { cleanupCount++ },
			}, nil
		},
	}
	candidate := benchmark.Candidate{
		Profile:        "home",
		MaxAgents:      5,
		MaxConcurrency: 3,
		Stages: benchmark.CandidateStages{
			Selection: benchmark.SelectionStage{Model: "selector"},
			Reviewers: benchmark.ReviewerStage{Model: "reviewer"},
		},
	}
	cases := []benchmark.Case{
		{PR: "https://github.com/open-cli-collective/codereview-cli/pull/1"},
		{PR: "https://github.com/open-cli-collective/codereview-cli/pull/2", ReviewBaseSHA: "1111111", ReviewHeadSHA: "2222222"},
	}
	for _, benchCase := range cases {
		got := executor.Execute(context.Background(), reviewExecutionRequest{Candidate: candidate, Case: benchCase})
		if got.Err != nil || got.Review == nil || got.FailureClassification != failureNone {
			t.Fatalf("Execute(%s) = %#v, want typed success", benchCase.PR, got)
		}
		var persisted map[string]any
		if err := json.Unmarshal(got.Stdout, &persisted); err != nil {
			t.Fatalf("stdout JSON: %v", err)
		}
	}
	if openCount != 2 || cleanupCount != 2 {
		t.Fatalf("runtime lifecycle = opens:%d cleanups:%d, want 2/2", openCount, cleanupCount)
	}
	if openRequests[0].PRRef.Number != 1 || openRequests[1].PRRef.Number != 2 {
		t.Fatalf("open PR refs = %d/%d, want per-case refs", openRequests[0].PRRef.Number, openRequests[1].PRRef.Number)
	}
	for _, req := range openRequests {
		if req.MaxAgents != 5 || req.MaxConcurrency != 3 || req.Command != "benchmark.run" || req.Progress != logger || req.Warnings == nil {
			t.Fatalf("open request = %#v, want candidate limits and benchmark sinks", req)
		}
		if !req.KeepWorkbench {
			t.Fatalf("open request KeepWorkbench = false, want true from benchmark config")
		}
	}
	if pipelineRequests[1].ReviewBaseSHA != "1111111" || pipelineRequests[1].ReviewHeadSHA != "2222222" {
		t.Fatalf("second pipeline request = %#v, want case SHAs", pipelineRequests[1])
	}
	if pipelineRequests[0].WithoutDiscussion || !pipelineRequests[1].WithoutDiscussion {
		t.Fatalf("discussion policy = %t/%t, want live:false pinned:true", pipelineRequests[0].WithoutDiscussion, pipelineRequests[1].WithoutDiscussion)
	}
	for _, req := range pipelineRequests {
		if req.ReviewerEffortOverride != "" {
			t.Fatalf("reviewer effort override = %q, want inherited effort", req.ReviewerEffortOverride)
		}
	}
}

func TestInProcessExecutorRecoversPipelinePanicAfterCleanup(t *testing.T) {
	cleanupCount := 0
	executor := inProcessExecutor{
		cfg: testConfig(),
		open: func(context.Context, app.OpenRequest) (app.Runtime, error) {
			return app.Runtime{
				Runner: benchmarkTestRunner{dryRun: func(context.Context, pipeline.Request) (pipeline.Result, error) {
					panic("boom")
				}},
				Cleanup: func() { cleanupCount++ },
			}, nil
		},
	}
	got := executor.Execute(context.Background(), reviewExecutionRequest{
		Candidate: benchmark.Candidate{Profile: "home"},
		Case:      benchmark.Case{PR: "https://github.com/open-cli-collective/codereview-cli/pull/1"},
	})
	if got.ExitCode != -1 || got.FailureClassification != failureChildProcessError || got.Err == nil {
		t.Fatalf("panic result = %#v, want isolated child-process failure", got)
	}
	if cleanupCount != 1 || !strings.Contains(string(got.Stderr), "review pipeline panic: boom") {
		t.Fatalf("cleanup=%d stderr=%q, want cleanup before recovered failure", cleanupCount, got.Stderr)
	}
}

func TestClassifyInProcessFailureMatchesSubprocessTaxonomy(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{name: "none", want: failureNone},
		{name: "usage", err: exitcode.Usage(errors.New("usage")), want: failureUsageError},
		{name: "auth", err: exitcode.AuthConfig(errors.New("auth")), want: failureAuthConfigError},
		{name: "upstream", err: exitcode.Upstream(errors.New("upstream")), want: failureUpstreamError},
		{name: "generic", err: errors.New("failed"), want: failureChildExitNonzero},
		{name: "canceled", err: context.Canceled, want: failureChildProcessError},
		{name: "deadline", err: context.DeadlineExceeded, want: failureChildProcessError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := classifyInProcessFailure(tt.err); got != tt.want {
				t.Fatalf("classification = %q, want %q", got, tt.want)
			}
		})
	}
}

type benchmarkTestRunner struct {
	dryRun func(context.Context, pipeline.Request) (pipeline.Result, error)
}

func (r benchmarkTestRunner) DryRun(ctx context.Context, req pipeline.Request) (pipeline.Result, error) {
	return r.dryRun(ctx, req)
}

func (benchmarkTestRunner) Live(context.Context, pipeline.Request, reviewrun.Flags) (reviewrun.Result, error) {
	return reviewrun.Result{}, errors.New("unexpected live review")
}
