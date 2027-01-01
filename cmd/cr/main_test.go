package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/open-cli-collective/cli-common/statedirtest"
	"github.com/open-cli-collective/codereview-cli/internal/config"
	"github.com/open-cli-collective/codereview-cli/internal/modelcatalog"
	"github.com/open-cli-collective/codereview-cli/internal/version"
)

func TestRun(t *testing.T) {
	tests := []struct {
		name                string
		args                []string
		wantCode            int
		wantStdout          string
		wantStdoutSubstring bool
		wantStderr          string
		wantEmptyStdout     bool
	}{
		{name: "version flag", args: []string{"--version"}, wantCode: 0, wantStdout: "cr " + version.Info() + "\n"},
		{name: "version subcommand", args: []string{"version"}, wantCode: 0, wantStdout: "cr " + version.Info() + "\n"},
		{name: "no args shows usage", args: nil, wantCode: 0, wantStdout: "Usage:", wantStdoutSubstring: true},
		{name: "profile flag accepted", args: []string{"--profile", "work", "version"}, wantCode: 0, wantStdout: "cr " + version.Info() + "\n"},
		{name: "json deferred", args: []string{"--json"}, wantCode: 2, wantStderr: "unknown flag", wantEmptyStdout: true},
		{name: "verbose deferred", args: []string{"--verbose"}, wantCode: 2, wantStderr: "unknown flag", wantEmptyStdout: true},
		{name: "dash-v is not version", args: []string{"-v"}, wantCode: 2, wantStderr: "unknown shorthand flag", wantEmptyStdout: true},
		{name: "help flag shows usage", args: []string{"--help"}, wantCode: 0, wantStdout: "Usage:", wantStdoutSubstring: true},
		{name: "me command wired", args: []string{"me", "--help"}, wantCode: 0, wantStdout: "Resolve and cache", wantStdoutSubstring: true},
		{name: "invites command wired", args: []string{"invites", "--help"}, wantCode: 0, wantStdout: "List and accept the pending repository invitations", wantStdoutSubstring: true},
		{name: "invites accept command wired", args: []string{"invites", "accept", "--help"}, wantCode: 0, wantStdout: "Accept the pending invitations whose repository is on the allowlist", wantStdoutSubstring: true},
		{name: "agents command wired", args: []string{"agents", "--help"}, wantCode: 0, wantStdout: "Inspect trusted review agents", wantStdoutSubstring: true},
		{name: "review command wired", args: []string{"review", "--help"}, wantCode: 0, wantStdout: "Run an automated pull-request review", wantStdoutSubstring: true},
		{name: "sessions command wired", args: []string{"sessions", "--help"}, wantCode: 0, wantStdout: "Manage named orchestrator sessions", wantStdoutSubstring: true},
		{name: "data command wired", args: []string{"data", "--help"}, wantCode: 0, wantStdout: "Manage local review data", wantStdoutSubstring: true},
		{name: "benchmark command wired", args: []string{"benchmark", "--help"}, wantCode: 0, wantStdout: "Validate, inspect, and run benchmark suites", wantStdoutSubstring: true},
		{name: "benchmark select command wired", args: []string{"benchmark", "select", "--help"}, wantCode: 0, wantStdout: "Run selector-only benchmark suites", wantStdoutSubstring: true},
		{name: "benchmark run command wired", args: []string{"benchmark", "run", "--help"}, wantCode: 0, wantStdout: "Run a benchmark suite", wantStdoutSubstring: true},
		{name: "benchmark compare command wired", args: []string{"benchmark", "compare", "--help"}, wantCode: 0, wantStdout: "Compare benchmark results", wantStdoutSubstring: true},
		{name: "unknown command", args: []string{"bogus"}, wantCode: 2, wantStderr: "unknown command", wantEmptyStdout: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(tt.args, strings.NewReader(""), &stdout, &stderr)
			if code != tt.wantCode {
				t.Errorf("run(%q) exit code = %d, want %d", tt.args, code, tt.wantCode)
			}
			if tt.wantStdout != "" && tt.wantStdoutSubstring && !strings.Contains(stdout.String(), tt.wantStdout) {
				t.Errorf("run(%q) stdout = %q, want substring %q", tt.args, stdout.String(), tt.wantStdout)
			}
			if tt.wantStdout != "" && !tt.wantStdoutSubstring && stdout.String() != tt.wantStdout {
				t.Errorf("run(%q) stdout = %q, want %q", tt.args, stdout.String(), tt.wantStdout)
			}
			if tt.wantStderr != "" && !strings.Contains(stderr.String(), tt.wantStderr) {
				t.Errorf("run(%q) stderr = %q, want substring %q", tt.args, stderr.String(), tt.wantStderr)
			}
			if tt.wantEmptyStdout && stdout.String() != "" {
				t.Errorf("run(%q) stdout = %q, want empty on failure", tt.args, stdout.String())
			}
		})
	}
}

func TestRunPiReviewerToolHiddenCommand(t *testing.T) {
	tempDir := t.TempDir()
	repoDir := filepath.Join(tempDir, "repo")
	if err := os.MkdirAll(repoDir, 0o700); err != nil {
		t.Fatalf("MkdirAll(repo): %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(main.go): %v", err)
	}
	diffPath := filepath.Join(tempDir, "diff.patch")
	if err := os.WriteFile(diffPath, []byte("fixed diff\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(diff): %v", err)
	}
	configPath := filepath.Join(tempDir, "config.json")
	configBytes, err := json.Marshal(map[string]any{
		"repo_dir": repoDir, "diff_path": diffPath, "max_output_bytes": 2048, "timeout_ms": 1000,
	})
	if err != nil {
		t.Fatalf("Marshal(config): %v", err)
	}
	if err := os.WriteFile(configPath, configBytes, 0o600); err != nil {
		t.Fatalf("WriteFile(config): %v", err)
	}
	var stdout, stderr bytes.Buffer
	code := run([]string{"__pi-review-tool", "--config", configPath}, strings.NewReader(`{"tool":"cr_read","path":"main.go"}`), &stdout, &stderr)
	if code != 0 || stdout.String() != "package main\n" || stderr.Len() != 0 {
		t.Fatalf("run helper = %d, stdout %q, stderr %q", code, stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"--help"}, strings.NewReader(""), &stdout, &stderr); code != 0 || strings.Contains(stdout.String(), "__pi-review-tool") {
		t.Fatalf("root help code = %d, stdout %q, hidden helper must stay hidden", code, stdout.String())
	}
}

func TestRunConfigShowJSON(t *testing.T) {
	statedirtest.Hermetic(t)
	path, err := config.Path()
	if err != nil {
		t.Fatalf("config Path: %v", err)
	}
	if err := config.Save(path, mainTestConfig()); err != nil {
		t.Fatalf("config Save: %v", err)
	}

	var stdout, stderr bytes.Buffer
	code := run([]string{"--profile", "home", "config", "show", "--json"}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("run exit code = %d, want 0; stderr = %q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), `"active_profile": "home"`) {
		t.Fatalf("stdout = %q, want active profile JSON", stdout.String())
	}
}

func TestRunCatalogShowAndUpdate(t *testing.T) {
	statedirtest.Hermetic(t)
	_, testFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	sourceDir := filepath.Join(filepath.Dir(testFile), "..", "..", "internal", "modelcatalog", "data")
	targetDir, err := modelcatalog.InstalledDir()
	if err != nil {
		t.Fatalf("catalog InstalledDir: %v", err)
	}

	var stdout, stderr bytes.Buffer
	code := run([]string{"catalog", "update", sourceDir, "--json"}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("catalog update exit code = %d, stderr = %q", code, stderr.String())
	}
	var update map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &update); err != nil {
		t.Fatalf("catalog update JSON: %v\n%s", err, stdout.String())
	}
	source, sourceOK := update["source"].(map[string]any)
	revision, revisionOK := update["revision"].(string)
	if !sourceOK || source["kind"] != "installed" || !revisionOK || strings.TrimSpace(revision) == "" {
		t.Fatalf("catalog update JSON = %#v, want installed source and revision", update)
	}
	pointerBefore, err := os.ReadFile(filepath.Join(targetDir, "catalog.current")) // #nosec G304 -- targetDir is the hermetic test data directory.
	if err != nil {
		t.Fatalf("read catalog pointer: %v", err)
	}

	stdout.Reset()
	stderr.Reset()
	code = run([]string{"catalog", "show", "--json"}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("catalog show exit code = %d, stderr = %q", code, stderr.String())
	}
	var show map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &show); err != nil {
		t.Fatalf("catalog show JSON: %v\n%s", err, stdout.String())
	}
	manifest, ok := show["manifest"].(map[string]any)
	if !ok || manifest["schema_version"] == nil || manifest["revision"] == nil {
		t.Fatalf("catalog show manifest = %#v, want snake_case metadata", show["manifest"])
	}
	defaults, ok := show["defaults"].([]any)
	if !ok || len(defaults) == 0 {
		t.Fatalf("catalog show defaults = %#v, want rows", show["defaults"])
	}
	if _, ok := defaults[0].(map[string]any)["runtime_id"]; !ok {
		t.Fatalf("catalog show default = %#v, want runtime_id", defaults[0])
	}

	badSource := filepath.Join(t.TempDir(), "bad")
	if err := copyCatalogFiles(sourceDir, badSource); err != nil {
		t.Fatalf("copy bad catalog: %v", err)
	}
	modelsPath := filepath.Join(badSource, "models.csv")
	models, err := os.ReadFile(modelsPath) // #nosec G304 -- test path is under t.TempDir.
	if err != nil {
		t.Fatalf("read bad models: %v", err)
	}
	if err := os.WriteFile(modelsPath, append(models, '\n'), 0o600); err != nil { // #nosec G703 -- test path is under t.TempDir.
		t.Fatalf("write bad models: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	code = run([]string{"catalog", "update", badSource}, strings.NewReader(""), &stdout, &stderr)
	if code == 0 || !strings.Contains(stderr.String(), "checksum") {
		t.Fatalf("failed catalog update code=%d stderr=%q, want checksum failure", code, stderr.String())
	}
	pointerAfter, err := os.ReadFile(filepath.Join(targetDir, "catalog.current")) // #nosec G304 -- targetDir is the hermetic test data directory.
	if err != nil {
		t.Fatalf("read catalog pointer after failure: %v", err)
	}
	if string(pointerAfter) != string(pointerBefore) {
		t.Fatalf("catalog pointer changed after failed update: before %q after %q", pointerBefore, pointerAfter)
	}
}

func TestRunCatalogShowUsesExplicitCatalogCapabilities(t *testing.T) {
	statedirtest.Hermetic(t)
	_, testFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	sourceDir := filepath.Join(filepath.Dir(testFile), "..", "..", "internal", "modelcatalog", "data")
	var stdout, stderr bytes.Buffer
	code := run([]string{"--catalog", sourceDir, "catalog", "show", "--json"}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("catalog show exit code = %d, stderr = %q", code, stderr.String())
	}
	var show struct {
		Source struct {
			Kind     string `json:"kind"`
			Revision string `json:"revision"`
		} `json:"source"`
		Models []struct {
			RuntimeID  string `json:"runtime_id"`
			ModelID    string `json:"model_id"`
			Fast       bool   `json:"fast"`
			FastKnown  bool   `json:"fast_known"`
			Ultrafast  bool   `json:"ultrafast"`
			UltraKnown bool   `json:"ultrafast_known"`
		} `json:"models"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &show); err != nil {
		t.Fatalf("catalog show JSON: %v\n%s", err, stdout.String())
	}
	if show.Source.Kind != "local" || show.Source.Revision == "" {
		t.Fatalf("source = %#v, want local revision", show.Source)
	}
	var foundFast, foundUnknown bool
	for _, model := range show.Models {
		if model.RuntimeID == "openai-api-key" && model.ModelID == "gpt-6.2-sol" {
			foundFast = model.Fast && model.FastKnown && model.Ultrafast && model.UltraKnown
		}
		if model.RuntimeID == "anthropic-api-key" && model.ModelID == "claude-sonnet-5-5" {
			foundUnknown = !model.Fast && !model.FastKnown && !model.Ultrafast && !model.UltraKnown
		}
	}
	if !foundFast || !foundUnknown {
		t.Fatalf("catalog capability rows missing expected states: foundFast=%v foundUnknown=%v", foundFast, foundUnknown)
	}
}

func copyCatalogFiles(sourceDir, targetDir string) error {
	if err := os.MkdirAll(targetDir, 0o700); err != nil {
		return err
	}
	for _, name := range []string{"manifest.json", "runtimes.csv", "models.csv", "defaults.csv", "pricing.csv"} {
		body, err := os.ReadFile(filepath.Join(sourceDir, name)) // #nosec G304 -- sourceDir is the repository's bundled test catalog.
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(targetDir, name), body, 0o600); err != nil { // #nosec G703 -- test path is under t.TempDir.
			return err
		}
	}
	return nil
}

func TestRunBenchmarkCommands(t *testing.T) {
	statedirtest.Hermetic(t)
	path, err := config.Path()
	if err != nil {
		t.Fatalf("config Path: %v", err)
	}
	if err := config.Save(path, mainTestConfig()); err != nil {
		t.Fatalf("config Save: %v", err)
	}
	suitePath := filepath.Join(t.TempDir(), "suite.yml")
	if err := os.WriteFile(suitePath, []byte(`
suite:
  id: suite1
candidates:
  - id: cand1
    profile: home
    stages:
      selection:
        model: claude-sonnet-4-6
        effort: high
      reviewers:
        model: claude-sonnet-4-6
        effort: high
        agent_dirs: []
cases:
  - id: case1
    pr: https://github.com/open-cli-collective/codereview-cli/pull/1
`), 0o600); err != nil {
		t.Fatalf("WriteFile suite: %v", err)
	}

	var stdout, stderr bytes.Buffer
	code := run([]string{"benchmark", "validate", suitePath}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("validate exit code = %d, want 0; stderr = %q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Benchmark suite \"suite1\" is valid") {
		t.Fatalf("validate stdout = %q, want success summary", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = run([]string{"benchmark", "doctor", suitePath, "--json"}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("doctor exit code = %d, want 0; stderr = %q", code, stderr.String())
	}
	var decoded map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &decoded); err != nil {
		t.Fatalf("Unmarshal doctor JSON: %v\n%s", err, stdout.String())
	}
	if decoded["suite_id"] != "suite1" {
		t.Fatalf("doctor JSON = %#v, want suite1", decoded)
	}
}

func TestRunCredentialCommandsDoNotLeakSecrets(t *testing.T) {
	statedirtest.Hermetic(t)
	t.Setenv("CODEREVIEW_KEYRING_PASSPHRASE", "test-passphrase")
	path, err := config.Path()
	if err != nil {
		t.Fatalf("config Path: %v", err)
	}
	if err := config.Save(path, mainCredentialCommandTestConfig()); err != nil {
		t.Fatalf("config Save: %v", err)
	}
	const (
		firstSecret  = "distinctive-secret-one"
		secondSecret = "distinctive-secret-two"
	)
	t.Setenv("CR_TOKEN_ONE", firstSecret)
	t.Setenv("CR_TOKEN_TWO", secondSecret)

	runs := []struct {
		name     string
		args     []string
		stdin    string
		wantCode int
	}{
		{
			name: "set initial credential",
			args: []string{
				"--profile", "default", "set-credential",
				"--store", "test-file",
				"--name", "codereview/default",
				"--key", "git_token",
				"--from-env", "CR_TOKEN_ONE",
			},
		},
		{
			name:     "config show",
			args:     []string{"--profile", "default", "config", "show", "--json"},
			wantCode: 0,
		},
		{
			name: "existing credential failure",
			args: []string{
				"--profile", "default", "set-credential",
				"--store", "test-file",
				"--name", "codereview/default",
				"--key", "git_token",
				"--from-env", "CR_TOKEN_TWO",
			},
			wantCode: 2,
		},
		{
			name: "set overwrite",
			args: []string{
				"--profile", "default", "set-credential",
				"--store", "test-file",
				"--name", "codereview/default",
				"--key", "git_token",
				"--from-env", "CR_TOKEN_TWO",
				"--overwrite",
			},
			wantCode: 0,
		},
		{
			name:     "config clear",
			args:     []string{"--profile", "default", "config", "clear", "--json"},
			wantCode: 0,
		},
	}

	for _, runCase := range runs {
		t.Run(runCase.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(runCase.args, strings.NewReader(runCase.stdin), &stdout, &stderr)
			if code != runCase.wantCode {
				t.Fatalf("run exit code = %d, want %d; stderr=%q", code, runCase.wantCode, stderr.String())
			}
			assertNoSecretLeak(t, stdout.String(), firstSecret, secondSecret)
			assertNoSecretLeak(t, stderr.String(), firstSecret, secondSecret)
		})
	}
}

func mainTestConfig() config.File {
	return config.File{
		Profiles: map[string]config.Profile{
			"home": {
				Git: config.GitConfig{
					Host:     "github.com",
					AuthMode: config.GitAuthModePAT,
					Credential: config.CredentialLocation{
						Store: config.LocalOSCredentialStoreID,
						Name:  "codereview/home",
					},
				},
				LLM: config.LLMConfig{
					Provider: config.LLMProviderAnthropic,
					Auth:     config.LLMAuthSubscription,
					Adapter:  config.LLMAdapterClaudeCLI,
				},
				ReviewPolicy: config.ReviewPolicy{MajorEvent: config.ReviewMajorEventComment},
			},
		},
	}
}

func mainCredentialCommandTestConfig() config.File {
	cfg := mainTestConfig()
	cfg.Secrets = config.SecretsConfig{
		Stores: map[string]config.SecretsStore{
			"test-file": {
				DisplayName: "Test file store",
				Backend: config.SecretsStoreBackend{
					Kind: config.SecretsBackendKind("file"),
				},
			},
		},
	}
	profile := cfg.Profiles["home"]
	profile.Git.Credential = config.CredentialLocation{Store: "test-file", Name: "codereview/default"}
	cfg.Profiles = map[string]config.Profile{"default": profile}
	return cfg
}

func assertNoSecretLeak(t *testing.T, output string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if strings.Contains(output, secret) {
			t.Fatalf("output leaked secret %q: %q", secret, output)
		}
	}
}
