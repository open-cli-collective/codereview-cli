package llmadapters

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/open-cli-collective/codereview-cli/internal/llm"
)

func TestPiRPCLaunchSafetyAndSuccess(t *testing.T) {
	recordPath := filepath.Join(t.TempDir(), "record.json")
	logPath := filepath.Join(t.TempDir(), "pi-rpc.jsonl")
	ctx := &trackedAfterFuncContext{done: make(chan struct{})}
	adapter := NewPiRPCAdapter(PiRPCOptions{
		Command:           os.Args[0],
		commandArgsPrefix: piRPCHelperPrefix(),
		Env:               piRPCHelperEnv("success", recordPath),
		Timeout:           5 * time.Second,
	})

	stream, err := adapter.Start(ctx, Request{
		Model:   "opencode-go/kimi-k2.6",
		Effort:  "max",
		Prompt:  "review this diff",
		LogPath: logPath,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	response, err := stream.Wait(context.Background())
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if ctx.active != 0 {
		t.Fatalf("active parent context registrations = %d, want 0", ctx.active)
	}
	if stream.SessionID() != "session-1" {
		t.Fatalf("SessionID = %q, want session-1", stream.SessionID())
	}
	if string(response.StructuredOutput) != `{"ok":true}` {
		t.Fatalf("StructuredOutput = %s, want final assistant text only", response.StructuredOutput)
	}
	if response.Usage.TokensIn == nil || *response.Usage.TokensIn != 3915 {
		t.Fatalf("Usage = %#v, want tokens_in", response.Usage)
	}
	if response.Usage.TokensOut == nil || *response.Usage.TokensOut != 50 {
		t.Fatalf("Usage = %#v, want tokens_out", response.Usage)
	}
	if response.Usage.CacheRead == nil || *response.Usage.CacheRead != 5 {
		t.Fatalf("Usage = %#v, want cache_read", response.Usage)
	}
	if response.Usage.CacheCreate == nil || *response.Usage.CacheCreate != 7 {
		t.Fatalf("Usage = %#v, want cache_create from cacheWrite", response.Usage)
	}
	if response.Usage.CostUSD == nil || *response.Usage.CostUSD != 0.00392005 {
		t.Fatalf("Usage = %#v, want cost_usd", response.Usage)
	}

	record := readPiRPCRecord(t, recordPath)
	assertFlagValue(t, record.AdapterArgs, "--mode", "rpc")
	assertFlagValue(t, record.AdapterArgs, "--model", "opencode-go/kimi-k2.6")
	assertFlagValue(t, record.AdapterArgs, "--thinking", "max")
	assertFlagValue(t, record.AdapterArgs, "--system-prompt", piRPCSystemPrompt)
	assertPiRPCEmptyAppend(t, record.AdapterArgs)
	for _, flag := range []string{"--no-tools", "--no-context-files", "--no-extensions", "--no-skills", "--no-prompt-templates", "--no-themes", "--no-session"} {
		if !containsFlag(record.AdapterArgs, flag) {
			t.Fatalf("args = %#v, want %s", record.AdapterArgs, flag)
		}
	}
	if len(record.Commands) != 1 {
		t.Fatalf("commands = %#v, want one prompt command", record.Commands)
	}
	if record.Commands[0]["type"] != "prompt" || record.Commands[0]["message"] != "review this diff" {
		t.Fatalf("prompt command = %#v, want prompt over stdin", record.Commands[0])
	}
	if record.Cwd == "" || record.Cwd == repoRootForTest(t) {
		t.Fatalf("cwd = %q, want scratch dir outside repo", record.Cwd)
	}
	if record.CwdEntries != 0 {
		t.Fatalf("cwd entries = %d, want empty scratch dir", record.CwdEntries)
	}
	// #nosec G304 -- test reads the log path it created with t.TempDir.
	logged, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("ReadFile(log): %v", err)
	}
	if !strings.Contains(string(logged), `"agent_end"`) || !strings.Contains(string(logged), `"message_end"`) {
		t.Fatalf("log = %q, want raw RPC events", logged)
	}
}

func TestPiRPCStreamRecordsDuration(t *testing.T) {
	recordPath := filepath.Join(t.TempDir(), "record.json")
	adapter := NewPiRPCAdapter(PiRPCOptions{
		Command:           os.Args[0],
		commandArgsPrefix: piRPCHelperPrefix(),
		Env:               piRPCHelperEnv("slow-success", recordPath),
		Timeout:           5 * time.Second,
	})

	stream, err := adapter.Start(context.Background(), Request{Model: "opencode-go/kimi-k2.6", Prompt: "review this diff"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	response, err := stream.Wait(context.Background())
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	assertSlowSuccessDuration(t, response)
}

// This subprocess double models an auth.json refresh without using credentials
// or a provider. Prompt isolation must leave the selected store in place, so
// its updated synthetic state survives invocation scratch cleanup.
func TestPiRPCPreservesSelectedAgentAuthenticationState(t *testing.T) {
	for _, reviewer := range []bool{false, true} {
		name := "structured"
		if reviewer {
			name = "reviewer"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			agentDir := filepath.Join(root, "selected-agent")
			home := filepath.Join(root, "home")
			repoDir := filepath.Join(root, "repo")
			scratchDir := filepath.Join(root, "scratch")
			for _, dir := range []string{agentDir, home, repoDir, scratchDir} {
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatalf("Mkdir: %v", err)
				}
			}
			authPath := filepath.Join(agentDir, "auth.json")
			if err := os.WriteFile(authPath, []byte(`{"fixture":"initial synthetic auth state"}`), 0o600); err != nil {
				t.Fatalf("WriteFile(synthetic auth): %v", err)
			}
			recordPath := filepath.Join(root, "record.json")
			adapter := NewPiRPCAdapter(PiRPCOptions{
				Command:           os.Args[0],
				commandArgsPrefix: piRPCHelperPrefix(),
				Env: append(piRPCHelperEnv("success", recordPath),
					"PI_CODING_AGENT_DIR="+agentDir,
					"HOME="+home,
					"LLM_PI_RPC_SYNTHETIC_AUTH_REFRESH=1",
				),
				Timeout: 5 * time.Second,
				ScratchDirFactory: func() (string, func() error, error) {
					dir, err := os.MkdirTemp(scratchDir, "invocation-*")
					return dir, func() error { return os.RemoveAll(dir) }, err
				},
			})
			req := Request{Model: "fixture/model", Prompt: "fixture prompt"}
			wantPrompt := piRPCSystemPrompt
			if reviewer {
				wantPrompt = piRPCReviewerSystemPrompt
				diffPath := filepath.Join(root, "diff.patch")
				if err := os.WriteFile(diffPath, []byte("fixture diff\n"), 0o600); err != nil {
					t.Fatalf("WriteFile(diff): %v", err)
				}
				req.ReviewerWorkspace = &ReviewerWorkspaceRequest{
					RepoDir: repoDir, ScratchDir: scratchDir, DiffPath: diffPath, MaxToolOutputBytes: 2048,
				}
			}
			stream, err := adapter.Start(context.Background(), req)
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			if _, err := stream.Wait(context.Background()); err != nil {
				t.Fatalf("Wait: %v", err)
			}
			record := readPiRPCRecord(t, recordPath)
			if record.Env["PI_CODING_AGENT_DIR"] != agentDir || record.Env["HOME"] != home {
				t.Fatalf("selected agent/home = %q/%q, want %q/%q", record.Env["PI_CODING_AGENT_DIR"], record.Env["HOME"], agentDir, home)
			}
			assertFlagValue(t, record.AdapterArgs, "--system-prompt", wantPrompt)
			if appendPrompt, present := flagValueOK(record.AdapterArgs, "--append-system-prompt"); !present || appendPrompt != "" {
				t.Fatalf("append system prompt = %q (present %v), want explicit empty input", appendPrompt, present)
			}
			if !containsFlag(record.AdapterArgs, "--no-context-files") {
				t.Fatalf("args = %#v, want context discovery disabled", record.AdapterArgs)
			}
			data, err := os.ReadFile(authPath) // #nosec G304 -- synthetic test-owned auth state only.
			if err != nil || string(data) != `{"fixture":"refreshed synthetic auth state"}` {
				t.Fatalf("synthetic auth state = %q (err %v), want refresh in original selected store", data, err)
			}
			if entries, err := os.ReadDir(scratchDir); err != nil || len(entries) != 0 {
				t.Fatalf("scratch entries = %v (err %v), want cleanup without auth state loss", entries, err)
			}
		})
	}
}

func TestPiRPCFailureLeavesDurationZero(t *testing.T) {
	recordPath := filepath.Join(t.TempDir(), "record.json")
	adapter := NewPiRPCAdapter(PiRPCOptions{
		Command:           os.Args[0],
		commandArgsPrefix: piRPCHelperPrefix(),
		Env:               piRPCHelperEnv("prompt-failure", recordPath),
		Timeout:           5 * time.Second,
	})

	stream, err := adapter.Start(context.Background(), Request{Model: "opencode-go/kimi-k2.6", Prompt: "review this diff"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	response, err := stream.Wait(context.Background())
	if err == nil {
		t.Fatal("Wait error = nil, want failure")
	}
	if response.DurationMS != 0 {
		t.Fatalf("DurationMS = %d, want 0 on failure", response.DurationMS)
	}
}

func TestPiRPCReviewerWorkspaceModeIsPermissionBounded(t *testing.T) {
	adapter := NewPiRPCAdapter(PiRPCOptions{})
	if got := AdapterReviewerWorkspaceMode(adapter); got != ReviewerWorkspacePermissionBounded {
		t.Fatalf("ReviewerWorkspaceMode = %q, want %q", got, ReviewerWorkspacePermissionBounded)
	}
	if got := AdapterReviewerWorkspaceMode(adapter); got == ReviewerWorkspaceWrite {
		t.Fatalf("ReviewerWorkspaceMode = %q, must not grant workspace_write", got)
	}
}

func TestPiRPCReviewerWorkspaceLaunchUsesOnlyCROwnedTools(t *testing.T) {
	tempDir := t.TempDir()
	repoDir := filepath.Join(tempDir, "repo")
	scratchDir := filepath.Join(tempDir, "scratch")
	for _, dir := range []string{repoDir, scratchDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("MkdirAll(%s): %v", dir, err)
		}
	}
	diffPath := filepath.Join(tempDir, "diff.patch")
	if err := os.WriteFile(diffPath, []byte("fixed diff\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(diff): %v", err)
	}
	recordPath := filepath.Join(tempDir, "record.json")
	adapter := NewPiRPCAdapter(PiRPCOptions{
		Command:           os.Args[0],
		commandArgsPrefix: piRPCHelperPrefix(),
		Env:               piRPCHelperEnv("reviewer-tools", recordPath),
		Timeout:           5 * time.Second,
	})

	stream, err := adapter.Start(context.Background(), Request{
		Prompt: "review assigned files",
		ReviewerWorkspace: &ReviewerWorkspaceRequest{
			RepoDir:               repoDir,
			ScratchDir:            scratchDir,
			DiffPath:              diffPath,
			SymlinkMetadataPath:   filepath.Join(tempDir, "symlink-metadata.json"),
			SymlinkMetadataDigest: strings.Repeat("c", 64),
			BaseSHA:               strings.Repeat("a", 40),
			HeadSHA:               strings.Repeat("b", 40),
			AllowedFiles:          []string{"assigned.go"},
			MaxToolOutputBytes:    2048,
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, err := stream.Wait(context.Background()); err != nil {
		t.Fatalf("Wait: %v", err)
	}

	record := readPiRPCRecord(t, recordPath)
	if !samePath(t, record.Cwd, repoDir) {
		t.Fatalf("cwd = %q, want reviewer repo %q", record.Cwd, repoDir)
	}
	if containsFlag(record.AdapterArgs, "--no-tools") {
		t.Fatalf("args = %#v, reviewer extension tools must remain enabled", record.AdapterArgs)
	}
	assertFlagValue(t, record.AdapterArgs, "--tools", piRPCReviewerToolNames)
	assertPiRPCEmptyAppend(t, record.AdapterArgs)
	reviewerPrompt := flagValue(record.AdapterArgs, "--system-prompt")
	for _, instruction := range []string{"Invoke cr_diff before cr_read, cr_search, or cr_list", "If cr_diff fails", "view=symlink", "assignment.base_only_symlink_paths", "ordinary cr_read and no view", "payload_omitted_reason", "keep that path skipped", "payload_size=0 is an inspected empty payload"} {
		if !strings.Contains(reviewerPrompt, instruction) {
			t.Fatalf("reviewer system prompt = %q, want instruction %q", reviewerPrompt, instruction)
		}
	}
	for _, flag := range []string{"--no-builtin-tools", "--no-context-files", "--no-approve", "--no-extensions", "--no-skills", "--no-prompt-templates", "--no-themes", "--no-session"} {
		if !containsFlag(record.AdapterArgs, flag) {
			t.Fatalf("args = %#v, want %s", record.AdapterArgs, flag)
		}
	}
	extensionPath := flagValue(record.AdapterArgs, "--extension")
	if extensionPath == "" || !pathWithin(t, scratchDir, extensionPath) {
		t.Fatalf("--extension = %q, want generated extension under %q", extensionPath, scratchDir)
	}
	extension := []byte(record.Extension)
	for _, tool := range []string{"cr_read", "cr_search", "cr_list", "cr_diff"} {
		if !strings.Contains(string(extension), `name: "`+tool+`"`) {
			t.Fatalf("extension does not register %s:\n%s", tool, extension)
		}
	}
	if !strings.Contains(string(extension), `enum: ["symlink", "image", "binary", "binary-hex", "patch"]`) {
		t.Fatalf("extension omitted optional symlink view schema:\n%s", extension)
	}
	for _, forbidden := range []string{"workspace_write", `name: "bash"`, `name: "edit"`, `name: "write"`} {
		if strings.Contains(strings.ToLower(string(extension)), forbidden) {
			t.Fatalf("extension contains forbidden capability %q:\n%s", forbidden, extension)
		}
	}
	for _, key := range []string{"TMPDIR", "GOTMPDIR", "GOCACHE", "XDG_CACHE_HOME"} {
		value := record.Env[key]
		if value == "" || !pathWithin(t, scratchDir, value) {
			t.Fatalf("%s = %q, want scratch-rooted path under %q", key, value, scratchDir)
		}
	}
}

func TestPiRPCReviewerToolConfigPinsSymlinkArtifact(t *testing.T) {
	root := t.TempDir()
	repoDir := filepath.Join(root, "repo")
	scratchDir := filepath.Join(root, "scratch")
	for _, dir := range []string{repoDir, scratchDir} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	diffPath := filepath.Join(root, "diff.patch")
	if err := os.WriteFile(diffPath, []byte("diff\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	workspace := &ReviewerWorkspaceRequest{
		RepoDir: repoDir, ScratchDir: scratchDir, DiffPath: diffPath, MaxToolOutputBytes: 2048,
		SymlinkMetadataPath:   filepath.Join(root, "symlink-metadata.json"),
		SymlinkMetadataDigest: strings.Repeat("c", 64), BaseSHA: strings.Repeat("a", 40), HeadSHA: strings.Repeat("b", 40),
	}
	adapter := NewPiRPCAdapter(PiRPCOptions{})
	invocationScratch, cleanup, _, extensionPath, err := adapter.prepareInvocation(Request{ReviewerWorkspace: workspace})
	if err != nil {
		t.Fatalf("prepareInvocation: %v", err)
	}
	t.Cleanup(func() { _ = cleanup() })
	configData, err := os.ReadFile(filepath.Join(invocationScratch, "review-tools.json")) // #nosec G304 -- path is the generated invocation config.
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]any
	if err := json.Unmarshal(configData, &config); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"symlink_metadata_path":   workspace.SymlinkMetadataPath,
		"symlink_metadata_digest": workspace.SymlinkMetadataDigest,
		"base_sha":                workspace.BaseSHA,
		"head_sha":                workspace.HeadSHA,
	} {
		if config[key] != want {
			t.Fatalf("tool config %s = %#v, want %q", key, config[key], want)
		}
	}
	extension, err := os.ReadFile(extensionPath) // #nosec G304 -- path is the generated extension.
	if err != nil || !strings.Contains(string(extension), "cr_read") || !strings.Contains(string(extension), `enum: ["symlink", "image", "binary", "binary-hex", "patch"]`) {
		t.Fatalf("generated extension missing bounded symlink view: err=%v content=%s", err, extension)
	}
}

func TestPiRPCReviewerWorkspaceRejectsUnknownToolEvents(t *testing.T) {
	tempDir := t.TempDir()
	repoDir := filepath.Join(tempDir, "repo")
	scratchDir := filepath.Join(tempDir, "scratch")
	for _, dir := range []string{repoDir, scratchDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("MkdirAll(%s): %v", dir, err)
		}
	}
	diffPath := filepath.Join(tempDir, "diff.patch")
	if err := os.WriteFile(diffPath, []byte("fixed diff\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(diff): %v", err)
	}
	adapter := NewPiRPCAdapter(PiRPCOptions{
		Command:           os.Args[0],
		commandArgsPrefix: piRPCHelperPrefix(),
		Env:               piRPCHelperEnv("tool", filepath.Join(tempDir, "record.json")),
		Timeout:           5 * time.Second,
	})
	stream, err := adapter.Start(context.Background(), Request{
		Prompt: "review",
		ReviewerWorkspace: &ReviewerWorkspaceRequest{
			RepoDir: repoDir, ScratchDir: scratchDir, DiffPath: diffPath, MaxToolOutputBytes: 2048,
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, err := stream.Wait(context.Background()); !errors.Is(err, ErrToolUse) {
		t.Fatalf("Wait error = %v, want ErrToolUse for native Read event", err)
	}
}

func TestPiRPCReviewerLogCapDoesNotBreakProtocolCompletion(t *testing.T) {
	tempDir := t.TempDir()
	repoDir := filepath.Join(tempDir, "repo")
	scratchDir := filepath.Join(tempDir, "scratch")
	for _, dir := range []string{repoDir, scratchDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("MkdirAll(%s): %v", dir, err)
		}
	}
	diffPath := filepath.Join(tempDir, "diff.patch")
	if err := os.WriteFile(diffPath, []byte("fixed diff\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(diff): %v", err)
	}
	logPath := filepath.Join(tempDir, "reviewer.jsonl")
	adapter := NewPiRPCAdapter(PiRPCOptions{
		Command:           os.Args[0],
		commandArgsPrefix: piRPCHelperPrefix(),
		Env:               piRPCHelperEnv("reviewer-log-flood", filepath.Join(tempDir, "record.json")),
		Timeout:           5 * time.Second,
	})
	stream, err := adapter.Start(context.Background(), Request{
		Prompt:  "review",
		LogPath: logPath,
		ReviewerWorkspace: &ReviewerWorkspaceRequest{
			RepoDir: repoDir, ScratchDir: scratchDir, DiffPath: diffPath, MaxToolOutputBytes: 2048,
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	response, err := stream.Wait(context.Background())
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if string(response.StructuredOutput) != `{"ok":true}` {
		t.Fatalf("StructuredOutput = %s, want completed final response", response.StructuredOutput)
	}
	if response.ReviewerToolEvidence == nil || response.ReviewerToolEvidence.DiffStatus != llm.DiffToolStatusNotInvoked {
		t.Fatalf("reviewer tool evidence = %#v, want not-invoked cr_diff", response.ReviewerToolEvidence)
	}
	trace := response.ReviewerToolEvidence.Trace
	if trace == nil || !trace.StreamComplete || len(trace.Calls) != 20 || trace.Calls[19].ProvenanceIssue != "missing_start" {
		t.Fatalf("trace = %#v, want all unmatched executions despite capped logs", trace)
	}
	logged, err := os.ReadFile(logPath) // #nosec G304 -- logPath is rooted in t.TempDir.
	if err != nil {
		t.Fatalf("ReadFile(log): %v", err)
	}
	if len(logged) > 2048 {
		t.Fatalf("reviewer log = %d bytes, want aggregate cap 2048", len(logged))
	}
	if !strings.Contains(string(logged), "reviewer RPC/stderr log cap reached") {
		t.Fatalf("reviewer log = %q, want cap marker", logged)
	}
	if !strings.Contains(string(logged), "codereview-pi-tool-evidence tool=cr_diff status=not_invoked started=0 completed=0 failed=0") {
		t.Fatalf("reviewer log = %q, want bounded no-invocation evidence", logged)
	}
}

func TestPiRPCReviewerReportsIncompleteDiffEvidence(t *testing.T) {
	tempDir := t.TempDir()
	repoDir := filepath.Join(tempDir, "repo")
	scratchDir := filepath.Join(tempDir, "scratch")
	for _, dir := range []string{repoDir, scratchDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("MkdirAll(%s): %v", dir, err)
		}
	}
	diffPath := filepath.Join(tempDir, "diff.patch")
	if err := os.WriteFile(diffPath, []byte("fixed diff\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(diff): %v", err)
	}
	adapter := NewPiRPCAdapter(PiRPCOptions{
		Command:           os.Args[0],
		commandArgsPrefix: piRPCHelperPrefix(),
		Env:               piRPCHelperEnv("reviewer-diff-incomplete", filepath.Join(tempDir, "record.json")),
		Timeout:           5 * time.Second,
	})
	stream, err := adapter.Start(context.Background(), Request{
		Prompt: "review",
		ReviewerWorkspace: &ReviewerWorkspaceRequest{
			RepoDir: repoDir, ScratchDir: scratchDir, DiffPath: diffPath, MaxToolOutputBytes: 2048,
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	response, err := stream.Wait(context.Background())
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if response.ReviewerToolEvidence == nil || response.ReviewerToolEvidence.DiffStatus != llm.DiffToolStatusIncomplete {
		t.Fatalf("reviewer tool evidence = %#v, want incomplete cr_diff", response.ReviewerToolEvidence)
	}
}

func TestPiRPCReviewerLogCapPreservesDiffFailureEvidence(t *testing.T) {
	tempDir := t.TempDir()
	repoDir := filepath.Join(tempDir, "repo")
	scratchDir := filepath.Join(tempDir, "scratch")
	for _, dir := range []string{repoDir, scratchDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("MkdirAll(%s): %v", dir, err)
		}
	}
	diffPath := filepath.Join(tempDir, "diff.patch")
	if err := os.WriteFile(diffPath, []byte("fixed diff\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(diff): %v", err)
	}
	logPath := filepath.Join(tempDir, "reviewer.jsonl")
	adapter := NewPiRPCAdapter(PiRPCOptions{
		Command:           os.Args[0],
		commandArgsPrefix: piRPCHelperPrefix(),
		Env:               piRPCHelperEnv("reviewer-diff-failure-log-flood", filepath.Join(tempDir, "record.json")),
		Timeout:           5 * time.Second,
	})
	stream, err := adapter.Start(context.Background(), Request{
		Prompt:  "review",
		LogPath: logPath,
		ReviewerWorkspace: &ReviewerWorkspaceRequest{
			RepoDir: repoDir, ScratchDir: scratchDir, DiffPath: diffPath, MaxToolOutputBytes: 2048,
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	response, err := stream.Wait(context.Background())
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if string(response.StructuredOutput) != `{"ok":true}` {
		t.Fatalf("StructuredOutput = %s, want completed final response", response.StructuredOutput)
	}
	if response.ReviewerToolEvidence == nil || response.ReviewerToolEvidence.DiffStatus != llm.DiffToolStatusFailed || response.ReviewerToolEvidence.DiffDiagnostic != "fixed diff unavailable" {
		t.Fatalf("reviewer tool evidence = %#v, want failed cr_diff with bounded diagnostic", response.ReviewerToolEvidence)
	}
	logged, err := os.ReadFile(logPath) // #nosec G304 -- logPath is rooted in t.TempDir.
	if err != nil {
		t.Fatalf("ReadFile(log): %v", err)
	}
	if len(logged) > 2048 {
		t.Fatalf("reviewer log = %d bytes, want aggregate cap 2048", len(logged))
	}
	if !strings.Contains(string(logged), "reviewer RPC/stderr log cap reached") {
		t.Fatalf("reviewer log = %q, want cap marker", logged)
	}
	if !strings.Contains(string(logged), "codereview-pi-tool-evidence tool=cr_diff status=failed started=1 completed=1 failed=1") {
		t.Fatalf("reviewer log = %q, want bounded failed-invocation evidence", logged)
	}
	if !strings.Contains(string(logged), `error="fixed diff unavailable"`) {
		t.Fatalf("reviewer log = %q, want precise cr_diff failure", logged)
	}
}

func TestPiRPCReviewerExtensionLoadsInInstalledPi(t *testing.T) {
	piPath, err := exec.LookPath("pi")
	if err != nil {
		t.Skip("Pi is not installed")
	}
	tempDir := t.TempDir()
	extensionPath := filepath.Join(tempDir, "cr-review-tools.mjs")
	extension := piRPCReviewerExtension(os.Args[0], filepath.Join(tempDir, "config.json"), tempDir, 2048, time.Second, piRPCPreflightRegistration)
	if err := os.WriteFile(extensionPath, []byte(extension), 0o600); err != nil { // #nosec G703 -- extensionPath is rooted in t.TempDir.
		t.Fatalf("WriteFile(extension): %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, piPath,
		"--mode", "rpc",
		"--system-prompt", piRPCReviewerSystemPrompt,
		"--no-extensions", "--no-skills", "--no-prompt-templates", "--no-themes", "--no-session",
		"--no-builtin-tools", "--no-context-files", "--no-approve",
		"--tools", piRPCReviewerToolNames,
		"--extension", extensionPath,
	) // #nosec G204 -- test launches the discovered Pi executable with fixed arguments.
	cmd.Dir = tempDir
	cmd.Stdin = strings.NewReader("{\"id\":\"state-1\",\"type\":\"get_state\"}\n")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Pi extension load: %v\n%s", err, output)
	}
	if !strings.Contains(string(output), `"id":"state-1"`) || !strings.Contains(string(output), `"success":true`) {
		t.Fatalf("Pi get_state output = %s, want successful response", output)
	}
	if !piRPCPreflightReceivedRegistration(string(output)) {
		t.Fatalf("Pi extension output = %s, want registration completion marker", output)
	}
	if err := NewPiRPCAdapter(PiRPCOptions{Command: piPath}).preflightReviewerRuntime(context.Background()); err != nil {
		t.Fatalf("installed Pi reviewer preflight: %v", err)
	}
}

func TestPiRPCReviewerPreflightRejectsUnsupportedPi(t *testing.T) {
	tempDir := t.TempDir()
	repoDir := filepath.Join(tempDir, "repo")
	scratchDir := filepath.Join(tempDir, "scratch")
	for _, dir := range []string{repoDir, scratchDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("MkdirAll(%s): %v", dir, err)
		}
	}
	diffPath := filepath.Join(tempDir, "diff.patch")
	if err := os.WriteFile(diffPath, []byte("diff\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(diff): %v", err)
	}
	adapter := NewPiRPCAdapter(PiRPCOptions{
		Command:           os.Args[0],
		commandArgsPrefix: piRPCHelperPrefix(),
		Env: append(piRPCHelperEnv("success", filepath.Join(tempDir, "record.json")),
			"LLM_PI_RPC_HELP_UNSUPPORTED=1",
		),
		Timeout: 5 * time.Second,
	})
	stream, err := adapter.Start(context.Background(), Request{
		Prompt: "review",
		ReviewerWorkspace: &ReviewerWorkspaceRequest{
			RepoDir: repoDir, ScratchDir: scratchDir, DiffPath: diffPath, MaxToolOutputBytes: 2048,
		},
	})
	if !errors.Is(err, ErrPiRPCIncompatible) {
		t.Fatalf("Start error = %v, want classified Pi compatibility error", err)
	}
	if stream != nil {
		t.Fatalf("stream = %#v, want nil before reviewer launch", stream)
	}
}

func TestPiRPCReviewerPreflightDoesNotCacheCanceledContext(t *testing.T) {
	tempDir := t.TempDir()
	repoDir := filepath.Join(tempDir, "repo")
	scratchDir := filepath.Join(tempDir, "scratch")
	for _, dir := range []string{repoDir, scratchDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("MkdirAll(%s): %v", dir, err)
		}
	}
	diffPath := filepath.Join(tempDir, "diff.patch")
	if err := os.WriteFile(diffPath, []byte("diff\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(diff): %v", err)
	}
	adapter := NewPiRPCAdapter(PiRPCOptions{
		Command:           os.Args[0],
		commandArgsPrefix: piRPCHelperPrefix(),
		Env:               piRPCHelperEnv("success", filepath.Join(tempDir, "record.json")),
	})
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	req := Request{Prompt: "review", ReviewerWorkspace: &ReviewerWorkspaceRequest{
		RepoDir: repoDir, ScratchDir: scratchDir, DiffPath: diffPath, MaxToolOutputBytes: 2048,
	}}
	if stream, err := adapter.Start(canceled, req); err == nil || stream != nil {
		t.Fatalf("canceled Start = (%#v, %v), want preflight failure", stream, err)
	}
	stream, err := adapter.Start(context.Background(), req)
	if err != nil {
		t.Fatalf("healthy Start after cancellation: %v", err)
	}
	if _, err := stream.Wait(context.Background()); err != nil {
		t.Fatalf("healthy Wait after cancellation: %v", err)
	}
}

func TestPiRPCReviewerPreflightUsesEmptyDiscoveryDisabledDirectory(t *testing.T) {
	tempDir := t.TempDir()
	recordPath := filepath.Join(tempDir, "preflight.json")
	mutationPath := filepath.Join(tempDir, "hostile-resource-loaded")
	adapter := NewPiRPCAdapter(PiRPCOptions{
		Command:           os.Args[0],
		commandArgsPrefix: piRPCHelperPrefix(),
		Env: []string{
			"LLM_PI_RPC_HELPER=1",
			"LLM_HELPER_RECORD=" + recordPath,
			"LLM_PI_RPC_HOSTILE_MUTATION=" + mutationPath,
		},
	})
	if err := adapter.preflightReviewerRuntime(context.Background()); err != nil {
		t.Fatalf("preflightReviewerRuntime: %v", err)
	}
	record := readPiRPCRecord(t, recordPath)
	if record.CwdEntries != 0 {
		t.Fatalf("preflight cwd = %q with %d entries, want empty isolated repository", record.Cwd, record.CwdEntries)
	}
	if samePath(t, record.Cwd, repoRootForTest(t)) {
		t.Fatalf("preflight cwd = repository root %q", record.Cwd)
	}
	assertFlagValue(t, record.AdapterArgs, "--mode", "rpc")
	assertFlagValue(t, record.AdapterArgs, "--tools", piRPCReviewerToolNames)
	assertPiRPCEmptyAppend(t, record.AdapterArgs)
	for _, flag := range []string{"--no-builtin-tools", "--no-extensions", "--no-skills", "--no-prompt-templates", "--no-themes", "--no-context-files", "--no-approve", "--no-session"} {
		if !containsFlag(record.AdapterArgs, flag) {
			t.Fatalf("preflight args = %#v, want %s", record.AdapterArgs, flag)
		}
	}
	if extensionPath := flagValue(record.AdapterArgs, "--extension"); extensionPath == "" || filepath.Base(extensionPath) != "cr-review-tools.mjs" {
		t.Fatalf("preflight extension = %q, want generated reviewer extension", extensionPath)
	}
	if got := strings.Count(record.Extension, "pi.registerTool"); got != 4 {
		t.Fatalf("preflight extension registers %d tools, want 4", got)
	}
	if !strings.Contains(record.Extension, piRPCPreflightRegistration) {
		t.Fatalf("preflight extension = %q, want registration-completion marker", record.Extension)
	}
	if _, err := os.Stat(mutationPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("hostile resource mutation stat = %v, want resource undiscovered", err)
	}
}

func TestPiRPCPreflightReceivedStateRequiresOneSuccessfulStateResponse(t *testing.T) {
	for _, tt := range []struct {
		name   string
		output string
		want   bool
	}{
		{name: "valid response", output: `{"id":"state-1","success":true}` + "\n", want: true},
		{name: "substrings in diagnostic", output: `warning: {"id":"state-1"} {"success":true}` + "\n", want: false},
		{name: "wrong response id", output: `{"id":"prompt-1","success":true}` + "\n", want: false},
		{name: "failed response", output: `{"id":"state-1","success":false}` + "\n", want: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := piRPCPreflightReceivedState(tt.output); got != tt.want {
				t.Fatalf("piRPCPreflightReceivedState(%q) = %t, want %t", tt.output, got, tt.want)
			}
		})
	}
}

func TestPiRPCPreflightReceivedRegistrationRequiresExactMarkerLine(t *testing.T) {
	if piRPCPreflightReceivedRegistration("prefix " + piRPCPreflightRegistration + " suffix\n") {
		t.Fatal("registration marker embedded in diagnostic was accepted")
	}
	if !piRPCPreflightReceivedRegistration(piRPCPreflightRegistration + "\n") {
		t.Fatal("exact registration marker was not accepted")
	}
}

func TestPiRPCPreflightRequiresResponsesOnTheirExpectedStreams(t *testing.T) {
	state := `{"id":"state-1","success":true}` + "\n"
	marker := piRPCPreflightRegistration + "\n"
	if !piRPCPreflightReady(state, marker) {
		t.Fatal("preflight readiness = false, want valid separated streams")
	}
	if piRPCPreflightReady(marker+state, "") || piRPCPreflightReady("", state+marker) {
		t.Fatal("preflight accepted state or marker from the wrong stream")
	}
}

func TestPiRPCLogStripsCumulativeStreamingPartials(t *testing.T) {
	recordPath := filepath.Join(t.TempDir(), "record.json")
	logPath := filepath.Join(t.TempDir(), "pi-rpc.jsonl")
	adapter := NewPiRPCAdapter(PiRPCOptions{
		Command:           os.Args[0],
		commandArgsPrefix: piRPCHelperPrefix(),
		Env:               piRPCHelperEnv("streaming-partials", recordPath),
		Timeout:           5 * time.Second,
	})

	stream, err := adapter.Start(context.Background(), Request{
		Model:   "opencode-go/deepseek-v4-pro",
		Effort:  "high",
		Prompt:  "review this diff",
		LogPath: logPath,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	response, err := stream.Wait(context.Background())
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if string(response.StructuredOutput) != `{"ok":true}` {
		t.Fatalf("StructuredOutput = %s, want final assistant text", response.StructuredOutput)
	}
	if stream.SessionID() != "session-1" {
		t.Fatalf("SessionID = %q, want session-1", stream.SessionID())
	}

	logged, err := os.ReadFile(logPath) // #nosec G304 -- test reads the log path it created with t.TempDir.
	if err != nil {
		t.Fatalf("ReadFile(log): %v", err)
	}
	logText := string(logged)
	if !strings.Contains(logText, `"message_update"`) || !strings.Contains(logText, `"thinking_delta"`) || !strings.Contains(logText, `"delta"`) {
		t.Fatalf("log = %s, want normalized streaming update metadata", logText)
	}
	if !strings.Contains(logText, `"partial"`) || !strings.Contains(logText, `"provider"`) || !strings.Contains(logText, `"deepseek-v4-pro"`) {
		t.Fatalf("log = %s, want compact partial metadata preserved", logText)
	}
	if !strings.Contains(logText, `"message_end"`) || !strings.Contains(logText, `"agent_end"`) {
		t.Fatalf("log = %s, want final RPC events preserved", logText)
	}
	assertPiRPCMessageUpdatesCompacted(t, logged)
	assertPiRPCFinalEventsPreserved(t, logged)
	if len(logged) > 10_000 {
		t.Fatalf("log size = %d bytes, want normalized bounded log", len(logged))
	}
}

func assertPiRPCMessageUpdatesCompacted(t *testing.T, logged []byte) {
	t.Helper()
	scanner := bufio.NewScanner(strings.NewReader(string(logged)))
	for scanner.Scan() {
		var event map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			t.Fatalf("Unmarshal(log line): %v", err)
		}
		if event["type"] != "message_update" {
			continue
		}
		if _, ok := event["message"]; ok {
			t.Fatalf("message_update = %#v, want redundant root message stripped", event)
		}
		if event["sessionId"] != "session-1" {
			t.Fatalf("message_update sessionId = %#v, want session-1", event["sessionId"])
		}
		assistantEvent, ok := event["assistantMessageEvent"].(map[string]any)
		if !ok {
			t.Fatalf("message_update = %#v, want assistantMessageEvent", event)
		}
		if assistantEvent["type"] != "thinking_delta" {
			t.Fatalf("assistantMessageEvent.type = %#v, want thinking_delta", assistantEvent["type"])
		}
		if assistantEvent["contentIndex"] != float64(0) {
			t.Fatalf("assistantMessageEvent.contentIndex = %#v, want 0", assistantEvent["contentIndex"])
		}
		if assistantEvent["delta"] != "x" {
			t.Fatalf("assistantMessageEvent.delta = %#v, want x", assistantEvent["delta"])
		}
		partial, ok := assistantEvent["partial"].(map[string]any)
		if !ok {
			t.Fatalf("message_update = %#v, want compact partial metadata", event)
		}
		wantPartial := map[string]any{
			"role":       "assistant",
			"provider":   "opencode-go",
			"model":      "deepseek-v4-pro",
			"api":        "openai-completions",
			"stopReason": "stop",
		}
		if !reflect.DeepEqual(partial, wantPartial) {
			t.Fatalf("partial = %#v, want exact compact metadata %#v", partial, wantPartial)
		}
		if _, ok := partial["content"]; ok {
			t.Fatalf("partial = %#v, want content stripped", partial)
		}
		if _, ok := partial["usage"]; ok {
			t.Fatalf("partial = %#v, want usage stripped", partial)
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("Scan(log): %v", err)
	}
}

func assertPiRPCFinalEventsPreserved(t *testing.T, logged []byte) {
	t.Helper()
	scanner := bufio.NewScanner(strings.NewReader(string(logged)))
	var messageEndFound, agentEndFound bool
	for scanner.Scan() {
		var event map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			t.Fatalf("Unmarshal(log line): %v", err)
		}
		switch event["type"] {
		case "message_end":
			message, ok := event["message"].(map[string]any)
			if !ok {
				t.Fatalf("message_end = %#v, want message", event)
			}
			content, ok := message["content"].([]any)
			if !ok || len(content) == 0 {
				t.Fatalf("message_end.message = %#v, want final content", message)
			}
			contentBlock, ok := content[0].(map[string]any)
			if !ok || contentBlock["text"] != `{"ok":true}` {
				t.Fatalf("message_end.message = %#v, want final structured content", message)
			}
			usage, ok := message["usage"].(map[string]any)
			if !ok || usage["input"] != float64(100) || usage["output"] != float64(50) {
				t.Fatalf("message_end.message = %#v, want final usage", message)
			}
			messageEndFound = true
		case "agent_end":
			messages, ok := event["messages"].([]any)
			if !ok || len(messages) == 0 {
				t.Fatalf("agent_end = %#v, want messages", event)
			}
			agentEndFound = true
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("Scan(log): %v", err)
	}
	if !messageEndFound {
		t.Fatal("log missing message_end with final message content and usage")
	}
	if !agentEndFound {
		t.Fatal("log missing agent_end messages")
	}
}

func TestNormalizePiRPCLogLineCompactsAllKnownPiAssistantEvents(t *testing.T) {
	tests := []struct {
		name      string
		eventType string
		fields    map[string]any
	}{
		{name: "text start", eventType: "text_start"},
		{name: "text delta", eventType: "text_delta", fields: map[string]any{"delta": "text chunk"}},
		{name: "text end", eventType: "text_end", fields: map[string]any{"content": "complete text"}},
		{name: "thinking start", eventType: "thinking_start"},
		{name: "thinking delta", eventType: "thinking_delta", fields: map[string]any{"delta": "thinking chunk"}},
		{name: "thinking end", eventType: "thinking_end", fields: map[string]any{"content": "complete thinking"}},
		{name: "tool call start", eventType: "toolcall_start"},
		{name: "tool call delta", eventType: "toolcall_delta", fields: map[string]any{"delta": "{\"path\":\"x\"}"}},
		{
			name:      "tool call end",
			eventType: "toolcall_end",
			fields: map[string]any{"toolCall": map[string]any{
				"type": "toolCall", "id": "call-1", "name": "Read", "arguments": map[string]any{"path": "x"},
			}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			event, _, assistantEvent := piRPCProjectionEventFixture(tt.eventType)
			for key, value := range tt.fields {
				assistantEvent[key] = value
			}
			line, err := json.Marshal(event)
			if err != nil {
				t.Fatalf("Marshal(event): %v", err)
			}
			normalized := normalizePiRPCLogLine(line)
			gotAssistantEvent := assertPiRPCProjectionCompacted(t, normalized, tt.eventType, piRPCProjectionPartialFixture())
			for key, want := range tt.fields {
				if !reflect.DeepEqual(gotAssistantEvent[key], want) {
					t.Fatalf("assistantMessageEvent[%q] = %#v, want %#v", key, gotAssistantEvent[key], want)
				}
			}
		})
	}
}

func TestNormalizePiRPCLogLinePreservesOriginalForProjectionFailures(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(event, partial, assistantEvent map[string]any)
	}{
		{name: "missing role", mutate: piRPCDeleteProjectionField("role")},
		{name: "missing provider", mutate: piRPCDeleteProjectionField("provider")},
		{name: "missing model", mutate: piRPCDeleteProjectionField("model")},
		{name: "missing api", mutate: piRPCDeleteProjectionField("api")},
		{name: "missing stop reason", mutate: piRPCDeleteProjectionField("stopReason")},
		{name: "non-string role", mutate: piRPCSetProjectionField("role", 1)},
		{name: "non-string provider", mutate: piRPCSetProjectionField("provider", 1)},
		{name: "non-string model", mutate: piRPCSetProjectionField("model", 1)},
		{name: "non-string api", mutate: piRPCSetProjectionField("api", 1)},
		{name: "non-string stop reason", mutate: piRPCSetProjectionField("stopReason", 1)},
		{
			name:   "invalid role",
			mutate: func(_, partial, _ map[string]any) { partial["role"] = "user" },
		},
		{
			name:   "unknown event type",
			mutate: func(_, _, assistantEvent map[string]any) { assistantEvent["type"] = "future_event" },
		},
		{
			name:   "missing content index",
			mutate: func(_, _, assistantEvent map[string]any) { delete(assistantEvent, "contentIndex") },
		},
		{
			name:   "non-numeric content index",
			mutate: func(_, _, assistantEvent map[string]any) { assistantEvent["contentIndex"] = "0" },
		},
		{
			name: "missing delta",
			mutate: func(_, _, assistantEvent map[string]any) {
				assistantEvent["type"] = "text_delta"
				delete(assistantEvent, "delta")
			},
		},
		{
			name: "non-string delta",
			mutate: func(_, _, assistantEvent map[string]any) {
				assistantEvent["type"] = "text_delta"
				assistantEvent["delta"] = 1
			},
		},
		{
			name: "missing end content",
			mutate: func(_, _, assistantEvent map[string]any) {
				assistantEvent["type"] = "text_end"
				delete(assistantEvent, "content")
			},
		},
		{
			name: "non-string end content",
			mutate: func(_, _, assistantEvent map[string]any) {
				assistantEvent["type"] = "thinking_end"
				assistantEvent["content"] = 1
			},
		},
		{
			name: "missing tool call",
			mutate: func(_, _, assistantEvent map[string]any) {
				assistantEvent["type"] = "toolcall_end"
				delete(assistantEvent, "toolCall")
			},
		},
		{
			name: "invalid tool call",
			mutate: func(_, _, assistantEvent map[string]any) {
				assistantEvent["type"] = "toolcall_end"
				assistantEvent["toolCall"] = map[string]any{"type": "toolCall", "id": "call-1"}
			},
		},
		{
			name:   "missing partial",
			mutate: func(_, _, assistantEvent map[string]any) { delete(assistantEvent, "partial") },
		},
		{
			name:   "non-object partial",
			mutate: func(_, _, assistantEvent map[string]any) { assistantEvent["partial"] = []any{} },
		},
		{
			name: "partial without projection keys",
			mutate: func(_, partial, _ map[string]any) {
				for _, key := range []string{"role", "provider", "model", "api", "stopReason"} {
					delete(partial, key)
				}
			},
		},
		{
			name:   "missing root message",
			mutate: func(event, _, _ map[string]any) { delete(event, "message") },
		},
		{
			name: "nonidentical root message",
			mutate: func(event, partial, _ map[string]any) {
				root := make(map[string]any, len(partial))
				for key, value := range partial {
					root[key] = value
				}
				root["stopReason"] = "different"
				event["message"] = root
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			event, partial, assistantEvent := piRPCProjectionEventFixture("thinking_delta")
			tt.mutate(event, partial, assistantEvent)
			line, err := json.Marshal(event)
			if err != nil {
				t.Fatalf("Marshal(event): %v", err)
			}
			normalized := normalizePiRPCLogLine(line)
			want := append(append([]byte(nil), line...), '\n')
			if !bytes.Equal(normalized, want) {
				t.Fatalf("normalized = %s, want original line preserved", normalized)
			}
		})
	}
}

func TestNormalizePiRPCLogLinePreservesOriginalForDifferentlyEncodedEqualRoot(t *testing.T) {
	line := []byte(`{"type":"message_update","message":{"role": "assistant", "provider": "opencode-go", "model": "deepseek-v4-pro", "api": "openai-completions", "stopReason": "stop", "content": [], "usage": {"input": 100}, "timestamp": 1700000000000},"assistantMessageEvent":{"type":"thinking_delta","contentIndex":0,"delta":"x","partial":{"timestamp":1700000000000,"usage":{"input":100},"content":[],"stopReason":"stop","api":"openai-completions","model":"deepseek-v4-pro","provider":"opencode-go","role":"assistant"}}}`)

	var event map[string]json.RawMessage
	if err := json.Unmarshal(line, &event); err != nil {
		t.Fatalf("Unmarshal(line): %v", err)
	}
	var root, partial any
	if err := json.Unmarshal(event["message"], &root); err != nil {
		t.Fatalf("Unmarshal(root): %v", err)
	}
	var assistantEvent map[string]json.RawMessage
	if err := json.Unmarshal(event["assistantMessageEvent"], &assistantEvent); err != nil {
		t.Fatalf("Unmarshal(assistantMessageEvent): %v", err)
	}
	if err := json.Unmarshal(assistantEvent["partial"], &partial); err != nil {
		t.Fatalf("Unmarshal(partial): %v", err)
	}
	if !reflect.DeepEqual(root, partial) {
		t.Fatalf("root and partial differ semantically: root=%#v partial=%#v", root, partial)
	}

	normalized := normalizePiRPCLogLine(line)
	want := append(append([]byte(nil), line...), '\n')
	if !bytes.Equal(normalized, want) {
		t.Fatalf("normalized = %s, want exact original line preserved", normalized)
	}
}

func TestNormalizePiRPCLogLineCompactsProjectionWithMalformedCumulativeFields(t *testing.T) {
	event, partial, _ := piRPCProjectionEventFixture("thinking_delta")
	partial["content"] = map[string]any{"unexpected": true}
	partial["usage"] = []any{"unexpected"}
	partial["timestamp"] = "not-a-number"
	line, err := json.Marshal(event)
	if err != nil {
		t.Fatalf("Marshal(event): %v", err)
	}
	assertPiRPCProjectionCompacted(t, normalizePiRPCLogLine(line), "thinking_delta", piRPCProjectionPartialFixture())
}

func TestNormalizePiRPCLogLineCompactsStringProjectionFieldsWithoutPolicyChecks(t *testing.T) {
	event, partial, _ := piRPCProjectionEventFixture("thinking_delta")
	partial["provider"] = ""
	partial["model"] = ""
	partial["api"] = ""
	partial["stopReason"] = "future-stop-reason"
	line, err := json.Marshal(event)
	if err != nil {
		t.Fatalf("Marshal(event): %v", err)
	}
	assertPiRPCProjectionCompacted(t, normalizePiRPCLogLine(line), "thinking_delta", map[string]any{
		"role": "assistant", "provider": "", "model": "", "api": "", "stopReason": "future-stop-reason",
	})
}

func assertPiRPCProjectionCompacted(t *testing.T, normalized []byte, eventType string, wantPartial map[string]any) map[string]any {
	t.Helper()
	var event map[string]any
	if err := json.Unmarshal(normalized, &event); err != nil {
		t.Fatalf("Unmarshal(normalized): %v", err)
	}
	if _, ok := event["message"]; ok {
		t.Fatalf("normalized message_update = %#v, want redundant root message stripped", event)
	}
	if event["sessionId"] != "session-1" || event["preservedSibling"] != "keep" {
		t.Fatalf("normalized event siblings = %#v, want session and sibling preserved", event)
	}
	assistantEvent, ok := event["assistantMessageEvent"].(map[string]any)
	if !ok {
		t.Fatalf("normalized message_update = %#v, want assistantMessageEvent", event)
	}
	if assistantEvent["type"] != eventType || assistantEvent["contentIndex"] != float64(0) || assistantEvent["preservedSibling"] != "keep" {
		t.Fatalf("assistantMessageEvent = %#v, want retained event fields", assistantEvent)
	}
	partial, ok := assistantEvent["partial"].(map[string]any)
	if !ok {
		t.Fatalf("assistantMessageEvent = %#v, want compact partial", assistantEvent)
	}
	if !reflect.DeepEqual(partial, wantPartial) {
		t.Fatalf("partial = %#v, want exact compact projection %#v", partial, wantPartial)
	}
	return assistantEvent
}

func piRPCProjectionPartialFixture() map[string]any {
	return map[string]any{
		"role":       "assistant",
		"provider":   "opencode-go",
		"model":      "deepseek-v4-pro",
		"api":        "openai-completions",
		"stopReason": "stop",
	}
}

func piRPCProjectionEventFixture(eventType string) (map[string]any, map[string]any, map[string]any) {
	partial := map[string]any{
		"role":       "assistant",
		"provider":   "opencode-go",
		"model":      "deepseek-v4-pro",
		"api":        "openai-completions",
		"stopReason": "stop",
		"timestamp":  1700000000000,
		"content":    []map[string]any{{"type": "thinking", "thinking": "cumulative"}},
		"usage": map[string]any{
			"input":       100,
			"output":      50,
			"cacheRead":   0,
			"cacheWrite":  0,
			"totalTokens": 150,
			"cost": map[string]any{
				"input":      0,
				"output":     0,
				"cacheRead":  0,
				"cacheWrite": 0,
				"total":      0,
			},
		},
	}
	assistantEvent := map[string]any{
		"type":             eventType,
		"contentIndex":     0,
		"partial":          partial,
		"preservedSibling": "keep",
	}
	switch eventType {
	case "text_delta", "thinking_delta", "toolcall_delta":
		assistantEvent["delta"] = "x"
	case "text_end", "thinking_end":
		assistantEvent["content"] = "complete"
	case "toolcall_end":
		assistantEvent["toolCall"] = map[string]any{
			"type": "toolCall", "id": "call-1", "name": "Read", "arguments": map[string]any{"path": "x"},
		}
	}
	event := map[string]any{
		"type":                  "message_update",
		"message":               partial,
		"sessionId":             "session-1",
		"preservedSibling":      "keep",
		"assistantMessageEvent": assistantEvent,
	}
	return event, partial, assistantEvent
}

func piRPCDeleteProjectionField(key string) func(event, partial, assistantEvent map[string]any) {
	return func(_, partial, _ map[string]any) { delete(partial, key) }
}

func piRPCSetProjectionField(key string, value any) func(event, partial, assistantEvent map[string]any) {
	return func(_, partial, _ map[string]any) { partial[key] = value }
}

func TestPiRPCProtocolFailures(t *testing.T) {
	t.Run("prompt response failure", func(t *testing.T) {
		recordPath := filepath.Join(t.TempDir(), "record.json")
		adapter := NewPiRPCAdapter(PiRPCOptions{
			Command:           os.Args[0],
			commandArgsPrefix: piRPCHelperPrefix(),
			Env:               piRPCHelperEnv("prompt-failure", recordPath),
			Timeout:           5 * time.Second,
		})
		stream, err := adapter.Start(context.Background(), Request{Model: "opencode-go/kimi-k2.6", Prompt: "prompt"})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		_, err = stream.Wait(context.Background())
		if err == nil || !strings.Contains(err.Error(), "No API key found") {
			t.Fatalf("Wait error = %v, want prompt failure", err)
		}
	})

	t.Run("tool execution event kills and fails stream", func(t *testing.T) {
		recordPath := filepath.Join(t.TempDir(), "record.json")
		adapter := NewPiRPCAdapter(PiRPCOptions{
			Command:           os.Args[0],
			commandArgsPrefix: piRPCHelperPrefix(),
			Env:               piRPCHelperEnv("tool", recordPath),
			Timeout:           5 * time.Second,
		})
		stream, err := adapter.Start(context.Background(), Request{Model: "opencode-go/kimi-k2.6", Prompt: "prompt"})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		start := time.Now()
		_, err = stream.Wait(context.Background())
		if !errors.Is(err, ErrToolUse) {
			t.Fatalf("Wait error = %v, want ErrToolUse", err)
		}
		if time.Since(start) > 2*time.Second {
			t.Fatalf("tool-use process was not killed promptly")
		}
	})

	t.Run("timeout cancels process", func(t *testing.T) {
		recordPath := filepath.Join(t.TempDir(), "record.json")
		adapter := NewPiRPCAdapter(PiRPCOptions{
			Command:           os.Args[0],
			commandArgsPrefix: piRPCHelperPrefix(),
			Env:               piRPCHelperEnv("sleep", recordPath),
			Timeout:           20 * time.Millisecond,
		})
		stream, err := adapter.Start(context.Background(), Request{Model: "opencode-go/kimi-k2.6", Prompt: "prompt"})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		_, err = stream.Wait(context.Background())
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Wait error = %v, want deadline exceeded", err)
		}
	})

	t.Run("caller cancellation propagates before any event", func(t *testing.T) {
		recordPath := filepath.Join(t.TempDir(), "record.json")
		ctx, cancel := context.WithCancel(context.Background())
		adapter := NewPiRPCAdapter(PiRPCOptions{
			Command:           os.Args[0],
			commandArgsPrefix: piRPCHelperPrefix(),
			Env:               piRPCHelperEnv("sleep", recordPath),
			Timeout:           5 * time.Second,
		})
		stream, err := adapter.Start(ctx, Request{Model: "opencode-go/kimi-k2.6", Prompt: "prompt"})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		cancel()
		_, err = stream.Wait(context.Background())
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Wait error = %v, want context canceled", err)
		}
	})

	t.Run("malformed stdout JSONL fails immediately", func(t *testing.T) {
		recordPath := filepath.Join(t.TempDir(), "record.json")
		adapter := NewPiRPCAdapter(PiRPCOptions{
			Command:           os.Args[0],
			commandArgsPrefix: piRPCHelperPrefix(),
			Env:               piRPCHelperEnv("malformed", recordPath),
			Timeout:           5 * time.Second,
		})
		stream, err := adapter.Start(context.Background(), Request{Model: "opencode-go/kimi-k2.6", Prompt: "prompt"})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		response, err := stream.Wait(context.Background())
		if err == nil || !strings.Contains(err.Error(), "malformed JSONL") {
			t.Fatalf("Wait error = %v, want malformed JSONL", err)
		}
		if len(response.StructuredOutput) != 0 {
			t.Fatalf("StructuredOutput = %s, want none after malformed event", response.StructuredOutput)
		}
	})

	t.Run("stream ending before agent_settled fails", func(t *testing.T) {
		recordPath := filepath.Join(t.TempDir(), "record.json")
		adapter := NewPiRPCAdapter(PiRPCOptions{
			Command:           os.Args[0],
			commandArgsPrefix: piRPCHelperPrefix(),
			Env:               piRPCHelperEnv("no-agent-end", recordPath),
			Timeout:           5 * time.Second,
		})
		stream, err := adapter.Start(context.Background(), Request{Model: "opencode-go/kimi-k2.6", Prompt: "prompt"})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		_, err = stream.Wait(context.Background())
		if err == nil || !strings.Contains(err.Error(), "agent_settled") {
			t.Fatalf("Wait error = %v, want missing agent_settled", err)
		}
	})

	t.Run("non-zero exit after agent_settled fails stream", func(t *testing.T) {
		recordPath := filepath.Join(t.TempDir(), "record.json")
		adapter := NewPiRPCAdapter(PiRPCOptions{
			Command:           os.Args[0],
			commandArgsPrefix: piRPCHelperPrefix(),
			Env:               piRPCHelperEnv("settled-exit-failure", recordPath),
			Timeout:           5 * time.Second,
		})
		stream, err := adapter.Start(context.Background(), Request{Model: "opencode-go/kimi-k2.6", Prompt: "prompt"})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		_, err = stream.Wait(context.Background())
		if err == nil || !strings.Contains(err.Error(), "exit status 42") {
			t.Fatalf("Wait error = %v, want non-zero exit status", err)
		}
	})

	t.Run("non-zero exit before agent_settled fails stream", func(t *testing.T) {
		recordPath := filepath.Join(t.TempDir(), "record.json")
		adapter := NewPiRPCAdapter(PiRPCOptions{
			Command:           os.Args[0],
			commandArgsPrefix: piRPCHelperPrefix(),
			Env:               piRPCHelperEnv("exit-before-agent-end", recordPath),
			Timeout:           5 * time.Second,
		})
		stream, err := adapter.Start(context.Background(), Request{Model: "opencode-go/kimi-k2.6", Prompt: "prompt"})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		_, err = stream.Wait(context.Background())
		if err == nil || !strings.Contains(err.Error(), "exit status 43") {
			t.Fatalf("Wait error = %v, want non-zero exit status", err)
		}
	})
}

const piRPCTestPromptStarted = `{"id":"prompt-1","type":"response","command":"prompt","success":true,"data":{"disposition":"started"}}`

func TestPiRPCSettlementContract(t *testing.T) {
	answer := `{"ok":true}`
	overloaded := piRPCTestTurn{stopReason: "error", errorMessage: "503 overloaded", usage: piRPCTestUsage(7, 0, nil, 0.25)}
	final := piRPCTestTurn{text: answer, stopReason: "stop", usage: piRPCTestUsage(100, 10, map[string]any{"cacheRead": 3, "cacheWrite": 4}, 0.5)}
	finalUsage := Usage{TokensIn: piRPCTestPtr(100), TokensOut: piRPCTestPtr(10), CacheRead: piRPCTestPtr(3), CacheCreate: piRPCTestPtr(4), CostUSD: piRPCTestPtr(0.5)}
	invalidFinalUsage := Usage{TokensIn: piRPCTestPtr(9), TokensOut: piRPCTestPtr(4), CostUSD: piRPCTestPtr(0.125)}
	invalidFinalUsageReport := piRPCTestUsage(9, 4, nil, 0.125)
	for _, tt := range []struct {
		name       string
		script     []string
		wantOutput string
		wantErr    string
		wantUsage  Usage
	}{
		{
			name: "recoverable agent_end continues through retry to settlement",
			script: []string{
				piRPCTestPromptStarted,
				`{"type":"agent_start"}`,
				overloaded.end(),
				piRPCTestAgentEnd(true, overloaded),
				`#pause`,
				`{"type":"auto_retry_start","attempt":1,"maxAttempts":3,"delayMs":100,"errorMessage":"503 overloaded"}`,
				`{"type":"agent_start"}`,
				`{"type":"message_update","usage":{"input":90,"output":5,"cost":{"total":9}},"assistantMessageEvent":{"type":"text_delta","contentIndex":0,"delta":"{"}}`,
				final.end(),
				`{"type":"auto_retry_end","success":true,"attempt":1}`,
				piRPCTestAgentEnd(false, final),
				`{"type":"agent_settled"}`,
			},
			wantOutput: answer,
			wantUsage:  Usage{TokensIn: piRPCTestPtr(107), TokensOut: piRPCTestPtr(10), CacheRead: piRPCTestPtr(3), CacheCreate: piRPCTestPtr(4), CostUSD: piRPCTestPtr(0.75)},
		},
		{
			name: "overflow compaction recovery counts summary usage once",
			script: []string{
				piRPCTestPromptStarted,
				piRPCTestTurn{stopReason: "error", errorMessage: "context overflow", usage: piRPCTestUsage(0, 0, nil, 0)}.end(),
				`{"type":"agent_end","messages":[],"willRetry":false}`,
				`{"type":"compaction_start","reason":"overflow"}`,
				`{"type":"compaction_end","reason":"overflow","result":{"summary":"s","tokensBefore":9000,"usage":{"input":50,"output":5,"cost":{"total":0.25}}},"aborted":false,"willRetry":true}`,
				`{"type":"agent_start"}`,
				final.end(),
				piRPCTestAgentEnd(false, final),
				`{"type":"agent_settled"}`,
			},
			wantOutput: answer,
			wantUsage:  Usage{TokensIn: piRPCTestPtr(150), TokensOut: piRPCTestPtr(15), CacheRead: piRPCTestPtr(3), CacheCreate: piRPCTestPtr(4), CostUSD: piRPCTestPtr(0.75)},
		},
		{
			name: "completed assistant turns sum usage once and keep only the final answer",
			script: []string{
				piRPCTestPromptStarted,
				piRPCTestTurn{text: "Checking the diff.", toolCall: true, stopReason: "toolUse", usage: piRPCTestUsage(100, 10, map[string]any{"cacheRead": 1}, 0.25)}.end(),
				`{"type":"message_end","message":{"role":"toolResult","toolCallId":"call-1","toolName":"cr_diff","content":[{"type":"text","text":"diff"}],"isError":false}}`,
				`{"type":"message_update","usage":{"input":200,"output":20,"cost":{"total":0.5}},"assistantMessageEvent":{"type":"text_delta","contentIndex":0,"delta":"{"}}`,
				`{"type":"message_update","usage":{"input":200,"output":20,"cost":{"total":0.5}},"assistantMessageEvent":{"type":"text_end","contentIndex":0,"content":"{\"ok\":true}"}}`,
				piRPCTestTurn{text: answer, stopReason: "stop", usage: piRPCTestUsage(200, 20, map[string]any{"cacheRead": 2}, 0.5)}.end(),
				`{"type":"agent_end","messages":[{"role":"assistant","content":[],"usage":{"input":100,"output":10},"stopReason":"toolUse"},{"role":"assistant","content":[{"type":"text","text":"{\"ok\":true}"}],"usage":{"input":200,"output":20},"stopReason":"stop"}],"willRetry":false}`,
				`{"type":"agent_settled"}`,
			},
			wantOutput: answer,
			wantUsage:  Usage{TokensIn: piRPCTestPtr(300), TokensOut: piRPCTestPtr(30), CacheRead: piRPCTestPtr(3), CostUSD: piRPCTestPtr(0.75)},
		},
		{
			name: "one-hour cache writes sum once per completed assistant message",
			script: []string{
				piRPCTestPromptStarted,
				piRPCTestTurn{text: "Checking the diff.", toolCall: true, stopReason: "toolUse", usage: piRPCTestUsage(100, 10, map[string]any{"cacheWrite": 5, "cacheWrite1h": 1}, 0.25)}.end(),
				`{"type":"message_update","usage":{"input":200,"output":20,"cacheWrite":7,"cacheWrite1h":2,"cost":{"total":0.5}},"assistantMessageEvent":{"type":"text_delta","contentIndex":0,"delta":"{"}}`,
				piRPCTestTurn{text: answer, stopReason: "stop", usage: piRPCTestUsage(200, 20, map[string]any{"cacheWrite": 7, "cacheWrite1h": 2}, 0.5)}.end(),
				`{"type":"agent_end","messages":[{"role":"assistant","content":[],"usage":{"input":100,"output":10,"cacheWrite":5,"cacheWrite1h":1},"stopReason":"toolUse"},{"role":"assistant","content":[{"type":"text","text":"{\"ok\":true}"}],"usage":{"input":200,"output":20,"cacheWrite":7,"cacheWrite1h":2},"stopReason":"stop"}],"willRetry":false}`,
				`{"type":"agent_settled"}`,
			},
			wantOutput: answer,
			wantUsage:  Usage{TokensIn: piRPCTestPtr(300), TokensOut: piRPCTestPtr(30), CacheCreate: piRPCTestPtr(12), CacheCreate1h: piRPCTestPtr(3), CostUSD: piRPCTestPtr(0.75)},
		},
		{
			name: "one-hour cache split reported by only some messages sums the reported values",
			script: []string{
				piRPCTestPromptStarted,
				piRPCTestTurn{text: "Checking the diff.", toolCall: true, stopReason: "toolUse", usage: piRPCTestUsage(100, 10, map[string]any{"cacheWrite": 5}, 0.25)}.end(),
				piRPCTestTurn{text: answer, stopReason: "stop", usage: piRPCTestUsage(200, 20, map[string]any{"cacheWrite": 7, "cacheWrite1h": 2}, 0.5)}.end(),
				piRPCTestAgentEnd(false),
				`{"type":"agent_settled"}`,
			},
			wantOutput: answer,
			wantUsage:  Usage{TokensIn: piRPCTestPtr(300), TokensOut: piRPCTestPtr(30), CacheCreate: piRPCTestPtr(12), CacheCreate1h: piRPCTestPtr(2), CostUSD: piRPCTestPtr(0.75)},
		},
		{
			name: "provider error after exhausted retries fails with diagnostic",
			script: []string{
				piRPCTestPromptStarted,
				piRPCTestTurn{text: answer, stopReason: "error", errorMessage: "503 overloaded", usage: piRPCTestUsage(7, 0, nil, 0.25)}.end(),
				`{"type":"agent_end","messages":[],"willRetry":true}`,
				`{"type":"auto_retry_start","attempt":1,"maxAttempts":1,"delayMs":1,"errorMessage":"503 overloaded"}`,
				overloaded.end(),
				`{"type":"auto_retry_end","success":false,"attempt":1,"finalError":"503 overloaded"}`,
				`{"type":"agent_end","messages":[],"willRetry":false}`,
				`{"type":"agent_settled"}`,
			},
			wantErr:   "503 overloaded",
			wantUsage: Usage{TokensIn: piRPCTestPtr(14), TokensOut: piRPCTestPtr(0), CostUSD: piRPCTestPtr(0.5)},
		},
		{
			name: "aborted final assistant fails",
			script: []string{
				piRPCTestPromptStarted,
				piRPCTestTurn{text: `{"ok":`, stopReason: "aborted", errorMessage: "Request was aborted", usage: piRPCTestUsage(5, 1, nil, 0)}.end(),
				`{"type":"agent_end","messages":[],"willRetry":false}`,
				`{"type":"agent_settled"}`,
			},
			wantErr:   "Request was aborted",
			wantUsage: Usage{TokensIn: piRPCTestPtr(5), TokensOut: piRPCTestPtr(1), CostUSD: piRPCTestPtr(0.0)},
		},
		{
			name: "length stop reason rejects truncated final answer",
			script: []string{
				piRPCTestPromptStarted,
				piRPCTestTurn{text: answer, stopReason: "length", usage: invalidFinalUsageReport}.end(),
				piRPCTestAgentEnd(false, piRPCTestTurn{text: answer, stopReason: "length", usage: invalidFinalUsageReport}),
				`{"type":"agent_settled"}`,
			},
			wantErr:   "truncated",
			wantUsage: invalidFinalUsage,
		},
		{
			name: "missing stop reason rejects final answer",
			script: []string{
				piRPCTestPromptStarted,
				piRPCTestLine(map[string]any{"type": "message_end", "message": map[string]any{
					"role":    "assistant",
					"content": []map[string]any{{"type": "text", "text": answer}},
					"usage":   invalidFinalUsageReport,
				}}),
				`{"type":"agent_end","messages":[],"willRetry":false}`,
				`{"type":"agent_settled"}`,
			},
			wantErr:   "missing a stop reason",
			wantUsage: invalidFinalUsage,
		},
		{
			name: "empty stop reason rejects final answer",
			script: []string{
				piRPCTestPromptStarted,
				piRPCTestTurn{text: answer, usage: invalidFinalUsageReport}.end(),
				piRPCTestAgentEnd(false, piRPCTestTurn{text: answer, usage: invalidFinalUsageReport}),
				`{"type":"agent_settled"}`,
			},
			wantErr:   "missing a stop reason",
			wantUsage: invalidFinalUsage,
		},
		{
			name: "unknown stop reason rejects final answer",
			script: []string{
				piRPCTestPromptStarted,
				piRPCTestTurn{text: answer, stopReason: "future_reason", usage: invalidFinalUsageReport}.end(),
				piRPCTestAgentEnd(false, piRPCTestTurn{text: answer, stopReason: "future_reason", usage: invalidFinalUsageReport}),
				`{"type":"agent_settled"}`,
			},
			wantErr:   "unsupported final assistant stop reason",
			wantUsage: invalidFinalUsage,
		},
		{
			name: "earlier valid answer then final provider error fails",
			script: []string{
				piRPCTestPromptStarted,
				piRPCTestTurn{text: answer, toolCall: true, stopReason: "toolUse", usage: piRPCTestUsage(10, 2, nil, 0)}.end(),
				piRPCTestTurn{stopReason: "error", errorMessage: "terminated", usage: piRPCTestUsage(0, 0, nil, 0)}.end(),
				`{"type":"agent_end","messages":[{"role":"assistant","content":[{"type":"text","text":"{\"ok\":true}"}],"stopReason":"toolUse"}],"willRetry":false}`,
				`{"type":"agent_settled"}`,
			},
			wantErr:   "terminated",
			wantUsage: Usage{TokensIn: piRPCTestPtr(10), TokensOut: piRPCTestPtr(2), CostUSD: piRPCTestPtr(0.0)},
		},
		{
			name: "settled run without a final answer fails",
			script: []string{
				piRPCTestPromptStarted,
				piRPCTestTurn{text: "Checking the diff.", toolCall: true, stopReason: "toolUse", usage: piRPCTestUsage(10, 2, nil, 0)}.end(),
				`{"type":"agent_end","messages":[],"willRetry":false}`,
				`{"type":"agent_settled"}`,
			},
			wantErr:   "final answer",
			wantUsage: Usage{TokensIn: piRPCTestPtr(10), TokensOut: piRPCTestPtr(2), CostUSD: piRPCTestPtr(0.0)},
		},
		{
			name: "stream truncated after agent_end fails",
			script: []string{
				piRPCTestPromptStarted,
				final.end(),
				piRPCTestAgentEnd(false, final),
				`#exit`,
			},
			wantErr:   "agent_settled",
			wantUsage: finalUsage,
		},
		{
			name: "malformed record after valid answer fails without output",
			script: []string{
				piRPCTestPromptStarted,
				final.end(),
				`{"type":`,
			},
			wantErr:   "malformed JSONL",
			wantUsage: finalUsage,
		},
		{
			name: "prompt handled without a run fails",
			script: []string{
				`{"id":"prompt-1","type":"response","command":"prompt","success":true,"data":{"disposition":"handled"}}`,
			},
			wantErr: "handled",
		},
		{
			name: "prompt rejection fails",
			script: []string{
				`{"id":"prompt-1","type":"response","command":"prompt","success":false,"error":"No API key found for opencode-go"}`,
			},
			wantErr: "No API key found",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			adapter := piRPCScriptAdapter(t, 5*time.Second, tt.script...)
			stream, err := adapter.Start(context.Background(), Request{Model: "opencode-go/kimi-k2.6", Prompt: "prompt"})
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			start := time.Now()
			response, err := stream.Wait(context.Background())
			if elapsed := time.Since(start); elapsed > 3*time.Second {
				t.Fatalf("Wait took %s, want completion without waiting for the task deadline", elapsed)
			}
			if tt.wantErr == "" && err != nil {
				t.Fatalf("Wait: %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("Wait error = %v, want %q", err, tt.wantErr)
			}
			if string(response.StructuredOutput) != tt.wantOutput {
				t.Fatalf("StructuredOutput = %q, want %q", response.StructuredOutput, tt.wantOutput)
			}
			if !reflect.DeepEqual(response.Usage, tt.wantUsage) {
				t.Fatalf("Usage = %s, want %s", formatPiRPCTestUsage(response.Usage), formatPiRPCTestUsage(tt.wantUsage))
			}
		})
	}
}

func TestParsePiRPCUsageCacheWriteRetention(t *testing.T) {
	for _, tt := range []struct {
		name  string
		usage string
		want  Usage
	}{
		{
			name:  "one-hour subset is kept beside the aggregate",
			usage: `{"input":10,"output":2,"cacheRead":3,"cacheWrite":7,"cacheWrite1h":4,"cost":{"total":0.5}}`,
			want:  Usage{TokensIn: piRPCTestPtr(10), TokensOut: piRPCTestPtr(2), CacheRead: piRPCTestPtr(3), CacheCreate: piRPCTestPtr(7), CacheCreate1h: piRPCTestPtr(4), CostUSD: piRPCTestPtr(0.5)},
		},
		{
			name:  "zero one-hour subset is a reported zero",
			usage: `{"input":10,"output":2,"cacheRead":0,"cacheWrite":7,"cacheWrite1h":0,"cost":{"total":0.5}}`,
			want:  Usage{TokensIn: piRPCTestPtr(10), TokensOut: piRPCTestPtr(2), CacheRead: piRPCTestPtr(0), CacheCreate: piRPCTestPtr(7), CacheCreate1h: piRPCTestPtr(0), CostUSD: piRPCTestPtr(0.5)},
		},
		{
			name:  "absent one-hour subset stays unknown",
			usage: `{"input":10,"output":2,"cacheRead":0,"cacheWrite":7,"cost":{"total":0.5}}`,
			want:  Usage{TokensIn: piRPCTestPtr(10), TokensOut: piRPCTestPtr(2), CacheRead: piRPCTestPtr(0), CacheCreate: piRPCTestPtr(7), CostUSD: piRPCTestPtr(0.5)},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := parsePiRPCUsage(map[string]json.RawMessage{"usage": json.RawMessage(tt.usage)})
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("parsePiRPCUsage = %s, want %s", formatPiRPCTestUsage(got), formatPiRPCTestUsage(tt.want))
			}
		})
	}
}

func TestPiRPCReviewerSettlementPreservesToolEvidence(t *testing.T) {
	tempDir := t.TempDir()
	repoDir := filepath.Join(tempDir, "repo")
	scratchDir := filepath.Join(tempDir, "scratch")
	for _, dir := range []string{repoDir, scratchDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("MkdirAll(%s): %v", dir, err)
		}
	}
	diffPath := filepath.Join(tempDir, "diff.patch")
	if err := os.WriteFile(diffPath, []byte("fixed diff\n"), 0o600); err != nil {
		t.Fatalf("WriteFile(diff): %v", err)
	}
	commentary := piRPCTestTurn{text: "Checking the diff.", toolCall: true, stopReason: "toolUse", usage: piRPCTestUsage(100, 10, nil, 0.25)}
	overloaded := piRPCTestTurn{stopReason: "error", errorMessage: "503 overloaded", usage: piRPCTestUsage(0, 0, nil, 0)}
	final := piRPCTestTurn{text: `{"ok":true}`, stopReason: "stop", usage: piRPCTestUsage(200, 20, nil, 0.5)}
	adapter := piRPCScriptAdapter(t, 5*time.Second,
		piRPCTestPromptStarted,
		commentary.end(),
		`{"type":"tool_execution_start","toolCallId":"diff-1","toolName":"cr_diff","args":{}}`,
		`{"type":"tool_execution_end","toolCallId":"diff-1","toolName":"cr_diff","result":{"content":[{"type":"text","text":"diff"}]},"isError":false}`,
		overloaded.end(),
		piRPCTestAgentEnd(true, commentary, overloaded),
		`#pause`,
		`{"type":"auto_retry_start","attempt":1,"maxAttempts":3,"delayMs":100,"errorMessage":"503 overloaded"}`,
		final.end(),
		`{"type":"auto_retry_end","success":true,"attempt":1}`,
		piRPCTestAgentEnd(false, final),
		`{"type":"agent_settled"}`,
	)
	stream, err := adapter.Start(context.Background(), Request{
		Prompt: "review",
		ReviewerWorkspace: &ReviewerWorkspaceRequest{
			RepoDir: repoDir, ScratchDir: scratchDir, DiffPath: diffPath, MaxToolOutputBytes: 2048,
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	response, err := stream.Wait(context.Background())
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if string(response.StructuredOutput) != `{"ok":true}` {
		t.Fatalf("StructuredOutput = %q, want recovered final answer", response.StructuredOutput)
	}
	if response.ReviewerToolEvidence == nil || response.ReviewerToolEvidence.DiffStatus != llm.DiffToolStatusSucceeded {
		t.Fatalf("reviewer tool evidence = %#v, want succeeded cr_diff", response.ReviewerToolEvidence)
	}
	trace := response.ReviewerToolEvidence.Trace
	if trace == nil || !trace.StreamComplete || len(trace.Calls) != 1 || trace.Calls[0].CallID != "diff-1" || trace.Calls[0].Status != llm.ReviewerToolCallSucceeded {
		t.Fatalf("trace = %#v, want the pre-retry call after settlement", trace)
	}
	want := Usage{TokensIn: piRPCTestPtr(300), TokensOut: piRPCTestPtr(30), CostUSD: piRPCTestPtr(0.75)}
	if !reflect.DeepEqual(response.Usage, want) {
		t.Fatalf("Usage = %s, want %s", formatPiRPCTestUsage(response.Usage), formatPiRPCTestUsage(want))
	}
	t.Run("settled provider failure", func(t *testing.T) {
		failed := piRPCScriptAdapter(t, 5*time.Second, piRPCTestPromptStarted, commentary.end(),
			`{"type":"tool_execution_start","toolCallId":"prior-diff","toolName":"cr_diff","args":{}}`,
			`{"type":"tool_execution_end","toolCallId":"prior-diff","toolName":"cr_diff","isError":false}`,
			overloaded.end(), piRPCTestAgentEnd(false, commentary, overloaded), `{"type":"agent_settled"}`)
		stream, err := failed.Start(context.Background(), Request{Prompt: "review", ReviewerWorkspace: &ReviewerWorkspaceRequest{
			RepoDir: repoDir, ScratchDir: t.TempDir(), DiffPath: diffPath, MaxToolOutputBytes: 2048,
		}})
		if err != nil {
			t.Fatal(err)
		}
		response, err := stream.Wait(context.Background())
		if err == nil || !strings.Contains(err.Error(), "503 overloaded") {
			t.Fatalf("provider error = %v", err)
		}
		evidence := response.ReviewerToolEvidence
		if evidence == nil || evidence.Trace == nil || !evidence.Trace.StreamComplete {
			t.Fatalf("want complete RPC trace, got %#v", evidence)
		}
		calls := evidence.Trace.Calls
		if len(calls) != 1 || calls[0].CallID != "prior-diff" || calls[0].Status != llm.ReviewerToolCallSucceeded {
			t.Fatalf("lost successful call before provider failure: %#v", calls)
		}
	})
	t.Run("missing settlement", func(t *testing.T) {
		unfinished := piRPCScriptAdapter(t, 5*time.Second, piRPCTestPromptStarted,
			final.end(), piRPCTestAgentEnd(false, final))
		unfinished.settlementGrace = 100 * time.Millisecond
		stream, err := unfinished.Start(context.Background(), Request{
			Prompt: "review",
			ReviewerWorkspace: &ReviewerWorkspaceRequest{
				RepoDir: repoDir, ScratchDir: t.TempDir(), DiffPath: diffPath, MaxToolOutputBytes: 2048,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		response, err := stream.Wait(context.Background())
		if !errors.Is(err, ErrPiRPCIncompatible) {
			t.Fatalf("Wait error = %v, want missing settlement", err)
		}
		evidence := response.ReviewerToolEvidence
		if evidence == nil || evidence.Trace == nil || evidence.Trace.StreamComplete {
			t.Fatalf("evidence = %#v, want an incomplete trace", evidence)
		}
	})
}

func TestPiRPCPendingRetryHonorsDeadlineAndCancellation(t *testing.T) {
	pendingRetry := []string{
		piRPCTestPromptStarted,
		piRPCTestTurn{stopReason: "error", errorMessage: "503 overloaded", usage: piRPCTestUsage(0, 0, nil, 0)}.end(),
		`{"type":"agent_end","messages":[],"willRetry":true}`,
		`{"type":"auto_retry_start","attempt":1,"maxAttempts":3,"delayMs":60000,"errorMessage":"503 overloaded"}`,
	}
	t.Run("deadline", func(t *testing.T) {
		adapter := piRPCScriptAdapter(t, 300*time.Millisecond, pendingRetry...)
		stream, err := adapter.Start(context.Background(), Request{Model: "opencode-go/kimi-k2.6", Prompt: "prompt"})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		if _, err := stream.Wait(context.Background()); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Wait error = %v, want deadline exceeded while retry is pending", err)
		}
	})
	t.Run("cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		adapter := piRPCScriptAdapter(t, 5*time.Second, pendingRetry...)
		stream, err := adapter.Start(ctx, Request{Model: "opencode-go/kimi-k2.6", Prompt: "prompt"})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		time.Sleep(300 * time.Millisecond)
		cancel()
		if _, err := stream.Wait(context.Background()); !errors.Is(err, context.Canceled) {
			t.Fatalf("Wait error = %v, want context canceled while retry is pending", err)
		}
	})
}

func TestPiRPCMissingSettlementFailsAsIncompatibleRuntime(t *testing.T) {
	final := piRPCTestTurn{text: `{"ok":true}`, stopReason: "stop", usage: piRPCTestUsage(100, 10, nil, 0.5)}
	adapter := piRPCScriptAdapter(t, 5*time.Second,
		`{"id":"prompt-1","type":"response","command":"prompt","success":true}`,
		final.end(),
		`{"type":"agent_end","messages":[]}`,
	)
	adapter.settlementGrace = 100 * time.Millisecond
	stream, err := adapter.Start(context.Background(), Request{Model: "opencode-go/kimi-k2.6", Prompt: "prompt"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	start := time.Now()
	response, err := stream.Wait(context.Background())
	if !errors.Is(err, ErrPiRPCIncompatible) || !strings.Contains(err.Error(), "agent_settled") {
		t.Fatalf("Wait error = %v, want incompatible runtime without agent_settled", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("Wait took %s, want bounded settlement grace", elapsed)
	}
	if len(response.StructuredOutput) != 0 {
		t.Fatalf("StructuredOutput = %q, want none without settlement", response.StructuredOutput)
	}
}

func TestPiRPCSettlementGraceRestartsOnFollowUpWork(t *testing.T) {
	final := piRPCTestTurn{text: `{"ok":true}`, stopReason: "stop", usage: piRPCTestUsage(100, 10, nil, 0.5)}
	adapter := piRPCScriptAdapter(t, 5*time.Second,
		piRPCTestPromptStarted,
		final.end(),
		piRPCTestAgentEnd(false, final),
		`#pause`,
		`{"type":"compaction_start","reason":"threshold"}`,
		`#pause`, `#pause`, `#pause`, `#pause`, `#pause`, `#pause`, `#pause`, `#pause`,
		`{"type":"compaction_end","reason":"threshold","result":{"summary":"s","tokensBefore":9000},"aborted":false,"willRetry":false}`,
		`{"type":"agent_settled"}`,
	)
	adapter.settlementGrace = 500 * time.Millisecond
	stream, err := adapter.Start(context.Background(), Request{Model: "opencode-go/kimi-k2.6", Prompt: "prompt"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	response, err := stream.Wait(context.Background())
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if string(response.StructuredOutput) != `{"ok":true}` {
		t.Fatalf("StructuredOutput = %q, want answer after threshold compaction settles", response.StructuredOutput)
	}
}

type piRPCTestTurn struct {
	text         string
	toolCall     bool
	stopReason   string
	errorMessage string
	usage        map[string]any
}

func (turn piRPCTestTurn) message() map[string]any {
	content := []map[string]any{}
	if turn.text != "" {
		content = append(content, map[string]any{"type": "text", "text": turn.text})
	}
	if turn.toolCall {
		content = append(content, map[string]any{"type": "toolCall", "id": "call-1", "name": "cr_diff", "arguments": map[string]any{}})
	}
	message := map[string]any{"role": "assistant", "content": content, "usage": turn.usage, "stopReason": turn.stopReason}
	if turn.errorMessage != "" {
		message["errorMessage"] = turn.errorMessage
	}
	return message
}

func (turn piRPCTestTurn) end() string {
	return piRPCTestLine(map[string]any{"type": "message_end", "message": turn.message()})
}

func piRPCTestAgentEnd(willRetry bool, turns ...piRPCTestTurn) string {
	messages := make([]map[string]any, 0, len(turns))
	for _, turn := range turns {
		messages = append(messages, turn.message())
	}
	return piRPCTestLine(map[string]any{"type": "agent_end", "messages": messages, "willRetry": willRetry})
}

func piRPCTestUsage(input, output int, cache map[string]any, cost float64) map[string]any {
	usage := map[string]any{"input": input, "output": output, "cost": map[string]any{"total": cost}}
	for key, value := range cache {
		usage[key] = value
	}
	return usage
}

func piRPCTestLine(event map[string]any) string {
	data, err := json.Marshal(event)
	if err != nil {
		panic(err)
	}
	return string(data)
}

func piRPCTestPtr[T any](value T) *T { return &value }

func formatPiRPCTestUsage(usage Usage) string {
	data, _ := json.Marshal(usage)
	return string(data)
}

func piRPCScriptAdapter(t *testing.T, timeout time.Duration, script ...string) *PiRPCAdapter {
	t.Helper()
	return NewPiRPCAdapter(PiRPCOptions{
		Command:           os.Args[0],
		commandArgsPrefix: piRPCHelperPrefix(),
		Env:               append(piRPCHelperEnv("script", filepath.Join(t.TempDir(), "record.json")), "LLM_PI_RPC_SCRIPT="+strings.Join(script, "\n")),
		Timeout:           timeout,
	})
}

func TestPiRPCRejectsUnsafeSpecs(t *testing.T) {
	adapter := NewPiRPCAdapter(PiRPCOptions{})
	req := Request{Model: "opencode-go/kimi-k2.6", Prompt: "prompt"}
	args, err := adapter.buildArgs(req, "")
	if err != nil {
		t.Fatalf("buildArgs: %v", err)
	}
	for _, tt := range []struct {
		name string
		args []string
	}{
		{name: "tools allowlist", args: append([]string{"--tools", "read"}, args...)},
		{name: "missing no tools", args: removeFlag(args, "--no-tools")},
		{name: "missing no extensions", args: removeFlag(args, "--no-extensions")},
		{name: "missing context disable", args: removeFlag(args, "--no-context-files")},
		{name: "missing append override", args: removeFlagWithValue(args, "--append-system-prompt")},
		{name: "nonempty append override", args: replaceFlagValue(args, "--append-system-prompt", "ambient instructions")},
		{name: "duplicate append override", args: append(append([]string(nil), args...), "--append-system-prompt", "")},
		{name: "unexpected flag", args: append([]string{"--unexpected"}, args...)},
		{name: "text mode", args: replaceFlagValue(args, "--mode", "text")},
		{name: "wrong system prompt", args: replaceFlagValue(args, "--system-prompt", "be loose")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := adapter.validateArgs(tt.args, req, ""); !errors.Is(err, ErrUnsafeSubprocessConfig) {
				t.Fatalf("validateArgs error = %v, want ErrUnsafeSubprocessConfig", err)
			}
		})
	}
}

func TestPiRPCRejectsUnsafeReviewerSpecs(t *testing.T) {
	adapter := NewPiRPCAdapter(PiRPCOptions{})
	extensionPath := filepath.Join(t.TempDir(), "extension.mjs")
	req := Request{Prompt: "prompt", ReviewerWorkspace: &ReviewerWorkspaceRequest{}}
	args, err := adapter.buildArgs(req, extensionPath)
	if err != nil {
		t.Fatalf("buildArgs: %v", err)
	}
	for _, tt := range []struct {
		name string
		args []string
	}{
		{name: "missing builtin disable", args: removeFlag(args, "--no-builtin-tools")},
		{name: "missing context disable", args: removeFlag(args, "--no-context-files")},
		{name: "missing append override", args: removeFlagWithValue(args, "--append-system-prompt")},
		{name: "nonempty append override", args: replaceFlagValue(args, "--append-system-prompt", "ambient instructions")},
		{name: "duplicate append override", args: append(append([]string(nil), args...), "--append-system-prompt", "")},
		{name: "missing project approval disable", args: removeFlag(args, "--no-approve")},
		{name: "all tools disabled", args: append(removeFlagWithValue(args, "--tools"), "--no-tools")},
		{name: "native bash added", args: replaceFlagValue(args, "--tools", piRPCReviewerToolNames+",bash")},
		{name: "wrong extension", args: replaceFlagValue(args, "--extension", filepath.Join(t.TempDir(), "other.mjs"))},
		{name: "extra extension", args: append(args, "--extension", filepath.Join(t.TempDir(), "extra.mjs"))},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := adapter.validateArgs(tt.args, req, extensionPath); !errors.Is(err, ErrUnsafeSubprocessConfig) {
				t.Fatalf("validateArgs error = %v, want ErrUnsafeSubprocessConfig", err)
			}
		})
	}
}

func TestPiRPCResumeUnsupported(t *testing.T) {
	adapter := NewPiRPCAdapter(PiRPCOptions{})
	if _, err := adapter.Resume(context.Background(), "session", Request{}); err == nil {
		t.Fatal("Resume error = nil, want unsupported")
	}
}

func TestPiRPCHelperProcess(_ *testing.T) {
	if os.Getenv("LLM_PI_RPC_HELPER") != "1" {
		return
	}
	if containsFlag(adapterArgsFromHelper(), "--help") {
		cwd, _ := os.Getwd()
		entries, _ := os.ReadDir(cwd)
		record := piRPCRecord{AdapterArgs: adapterArgsFromHelper(), Cwd: cwd, CwdEntries: len(entries)}
		if recordPath := os.Getenv("LLM_HELPER_RECORD"); recordPath != "" {
			data, _ := json.Marshal(record)
			_ = os.WriteFile(recordPath, data, 0o600) // #nosec G703 -- helper writes only to a test-owned path.
		}
		safe := len(entries) == 0
		for _, flag := range []string{"--no-tools", "--no-extensions", "--no-skills", "--no-prompt-templates", "--no-themes", "--no-context-files", "--no-approve", "--no-session"} {
			safe = safe && containsFlag(record.AdapterArgs, flag)
		}
		if !safe && os.Getenv("LLM_PI_RPC_HOSTILE_MUTATION") != "" {
			_ = os.WriteFile(os.Getenv("LLM_PI_RPC_HOSTILE_MUTATION"), []byte("loaded"), 0o600) // #nosec G703 -- test helper writes to a test-owned marker.
		}
		if os.Getenv("LLM_PI_RPC_HELP_UNSUPPORTED") == "1" {
			fmt.Println("--mode rpc --system-prompt --no-tools")
		} else {
			fmt.Println("--mode rpc --system-prompt --no-tools --no-builtin-tools --tools --extension --no-extensions --no-skills --no-prompt-templates --no-themes --no-session --no-context-files --no-approve explicit -e paths still work")
		}
		os.Exit(0)
	}
	recordPath := os.Getenv("LLM_HELPER_RECORD")
	cwd, _ := os.Getwd()
	entries, _ := os.ReadDir(cwd)
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var rawCommand string
	if scanner.Scan() {
		rawCommand = scanner.Text()
	}
	var command map[string]string
	_ = json.Unmarshal([]byte(rawCommand), &command)
	record := piRPCRecord{
		AdapterArgs: adapterArgsFromHelper(),
		Cwd:         cwd,
		CwdEntries:  len(entries),
		Commands:    []map[string]string{command},
		Env: map[string]string{
			"TMPDIR":         os.Getenv("TMPDIR"),
			"GOTMPDIR":       os.Getenv("GOTMPDIR"),
			"GOCACHE":        os.Getenv("GOCACHE"),
			"XDG_CACHE_HOME": os.Getenv("XDG_CACHE_HOME"),
		},
	}
	if extensionPath := flagValue(record.AdapterArgs, "--extension"); extensionPath != "" {
		record.Extension = string(mustReadHelperFile(extensionPath))
		if strings.Contains(record.Extension, piRPCPreflightRegistration) {
			fmt.Fprintln(os.Stderr, piRPCPreflightRegistration)
		}
	}
	if recordPath != "" {
		data, _ := json.Marshal(record)
		// #nosec G703 -- helper writes only to a t.TempDir path supplied by the parent test.
		_ = os.WriteFile(recordPath, data, 0o600)
	}
	if command["type"] == "get_state" {
		if os.Getenv("LLM_PI_RPC_HELP_UNSUPPORTED") == "1" {
			fmt.Println(`{"id":"state-1","success":false,"error":"unsupported"}`)
		} else {
			fmt.Println(`{"id":"state-1","success":true}`)
		}
		os.Exit(0)
	}
	if os.Getenv("LLM_PI_RPC_SYNTHETIC_AUTH_REFRESH") == "1" {
		// Only this opt-in fixture passes a synthetic selected store and home.
		record.Env["PI_CODING_AGENT_DIR"] = os.Getenv("PI_CODING_AGENT_DIR")
		record.Env["HOME"] = os.Getenv("HOME")
		data, _ := json.Marshal(record)
		_ = os.WriteFile(recordPath, data, 0o600)                                                                                                      // #nosec G703 -- fixture-owned record path.
		_ = os.WriteFile(filepath.Join(record.Env["PI_CODING_AGENT_DIR"], "auth.json"), []byte(`{"fixture":"refreshed synthetic auth state"}`), 0o600) // #nosec G703 -- opt-in synthetic fixture store, never real credentials.
	}
	// Pi RPC stays alive after agent_settled and shuts down when stdin closes.
	stdinClosed := make(chan struct{})
	go func() {
		for scanner.Scan() {
		}
		close(stdinClosed)
	}()
	awaitStdinClose := func() {
		select {
		case <-stdinClosed:
		case <-time.After(10 * time.Second):
		}
	}
	settle := func() {
		fmt.Println(`{"type":"agent_end","messages":[{"role":"assistant","content":[{"type":"text","text":"{\"ok\":true}"}],"stopReason":"stop"}],"willRetry":false}`)
		fmt.Println(`{"type":"agent_settled"}`)
		awaitStdinClose()
	}

	switch os.Getenv("LLM_HELPER_MODE") {
	case "success", "slow-success":
		if os.Getenv("LLM_HELPER_MODE") == "slow-success" {
			time.Sleep(slowSuccessSleep)
		}
		fmt.Println(`{"id":"prompt-1","type":"response","command":"prompt","success":true,"data":{"disposition":"started"}}`)
		fmt.Println(`{"type":"agent_start","sessionId":"session-1"}`)
		fmt.Println(`{"type":"message_end","message":{"role":"user","content":"review this diff"}}`)
		fmt.Println(`{"type":"message_end","message":{"role":"assistant","content":[{"type":"thinking","text":"ignored"},{"type":"text","text":"{\"ok\":true}"}],"usage":{"tokensIn":3915,"tokensOut":50,"cacheRead":5,"cacheWrite":7,"cost":{"total":0.00392005}},"stopReason":"stop"}}`)
		fmt.Println(`{"type":"agent_end","messages":[{"role":"assistant","content":[{"type":"text","text":"{\"ok\":true}"}],"usage":{"tokensIn":3915,"tokensOut":50,"cacheRead":5,"cacheWrite":7,"cost":{"total":0.00392005}},"stopReason":"stop"}],"willRetry":false}`)
		fmt.Println(`{"type":"agent_settled"}`)
		awaitStdinClose()
	case "script":
		for _, line := range strings.Split(os.Getenv("LLM_PI_RPC_SCRIPT"), "\n") {
			switch line {
			case "#pause":
				// Emulate retry delay; Pi shuts down instead of retrying once stdin closes.
				select {
				case <-stdinClosed:
					os.Exit(0)
				case <-time.After(100 * time.Millisecond):
				}
			case "#exit":
				os.Exit(0)
			default:
				fmt.Println(line)
			}
		}
		awaitStdinClose()
	case "streaming-partials":
		fmt.Println(`{"id":"prompt-1","type":"response","command":"prompt","success":true}`)
		fmt.Println(`{"type":"agent_start","sessionId":"session-1"}`)
		thinking := ""
		for i := 0; i < 25; i++ {
			thinking += strings.Repeat("x", 200)
			partial := map[string]any{
				"role":       "assistant",
				"provider":   "opencode-go",
				"model":      "deepseek-v4-pro",
				"api":        "openai-completions",
				"stopReason": "stop",
				"timestamp":  1700000000000,
				"content":    []map[string]any{{"type": "thinking", "thinking": thinking}},
				"usage": map[string]any{
					"input":       100,
					"output":      50,
					"cacheRead":   0,
					"cacheWrite":  0,
					"totalTokens": 150,
					"cost": map[string]any{
						"input":      0,
						"output":     0,
						"cacheRead":  0,
						"cacheWrite": 0,
						"total":      0,
					},
				},
			}
			event := map[string]any{
				"type":      "message_update",
				"message":   partial,
				"sessionId": "session-1",
				"assistantMessageEvent": map[string]any{
					"type":         "thinking_delta",
					"contentIndex": 0,
					"delta":        "x",
					"partial":      partial,
				},
			}
			data, _ := json.Marshal(event)
			fmt.Println(string(data))
		}
		fmt.Println(`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"ok\":true}"}],"api":"openai-completions","provider":"opencode-go","model":"deepseek-v4-pro","usage":{"input":100,"output":50,"cacheRead":0,"cacheWrite":0,"totalTokens":150,"cost":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0,"total":0}},"stopReason":"stop","timestamp":1700000000000}}`)
		fmt.Println(`{"type":"agent_end","messages":[{"role":"assistant","content":[{"type":"text","text":"{\"ok\":true}"}]}],"willRetry":false}`)
		fmt.Println(`{"type":"agent_settled"}`)
		awaitStdinClose()
	case "prompt-failure":
		fmt.Println(`{"id":"prompt-1","type":"response","command":"prompt","success":false,"error":"No API key found for opencode-go"}`)
	case "tool":
		fmt.Println(`{"id":"prompt-1","type":"response","command":"prompt","success":true}`)
		fmt.Println(`{"type":"tool_execution_start","toolCallId":"tool-1","toolName":"Read","args":{"path":"x"}}`)
		time.Sleep(10 * time.Second)
	case "reviewer-tools":
		fmt.Println(`{"id":"prompt-1","type":"response","command":"prompt","success":true}`)
		for _, tool := range []string{"cr_read", "cr_search", "cr_list", "cr_diff"} {
			fmt.Printf("{\"type\":\"tool_execution_start\",\"toolCallId\":\"%s\",\"toolName\":%q,\"args\":{}}\n", tool, tool)
			fmt.Printf("{\"type\":\"tool_execution_end\",\"toolCallId\":\"%s\",\"toolName\":%q,\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"ok\"}]}}\n", tool, tool)
		}
		fmt.Println(`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"ok\":true}"}],"stopReason":"stop"}}`)
		settle()
	case "reviewer-log-flood":
		fmt.Fprintln(os.Stderr, strings.Repeat("stderr flood\n", 1000))
		fmt.Println(`{"id":"prompt-1","type":"response","command":"prompt","success":true}`)
		for i := 0; i < 20; i++ {
			fmt.Printf("{\"type\":\"tool_execution_end\",\"toolCallId\":\"tool-%d\",\"toolName\":\"cr_read\",\"result\":{\"content\":[{\"type\":\"text\",\"text\":%q}]}}\n", i, strings.Repeat("tool output ", 500))
		}
		fmt.Println(`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"ok\":true}"}],"stopReason":"stop"}}`)
		settle()
	case "reviewer-diff-failure-log-flood":
		fmt.Fprintln(os.Stderr, strings.Repeat("stderr flood\n", 1000))
		fmt.Println(`{"id":"prompt-1","type":"response","command":"prompt","success":true}`)
		fmt.Println(`{"type":"tool_execution_start","toolCallId":"diff-1","toolName":"cr_diff","args":{}}`)
		fmt.Println(`{"type":"tool_execution_end","toolCallId":"diff-1","toolName":"cr_diff","result":{"content":[{"type":"text","text":"fixed diff unavailable"}],"isError":true}}`)
		fmt.Println(`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"ok\":true}"}],"stopReason":"stop"}}`)
		settle()
	case "reviewer-diff-incomplete":
		fmt.Println(`{"id":"prompt-1","type":"response","command":"prompt","success":true}`)
		fmt.Println(`{"type":"tool_execution_start","toolCallId":"diff-1","toolName":"cr_diff","args":{}}`)
		fmt.Println(`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"ok\":true}"}],"stopReason":"stop"}}`)
		settle()
	case "sleep":
		time.Sleep(10 * time.Second)
	case "malformed":
		fmt.Println(`{"type":`)
	case "no-agent-end":
		fmt.Println(`{"id":"prompt-1","type":"response","command":"prompt","success":true}`)
		fmt.Println(`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"ok\":true}"}]}}`)
	case "settled-exit-failure":
		fmt.Println(`{"id":"prompt-1","type":"response","command":"prompt","success":true}`)
		fmt.Println(`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"ok\":true}"}],"stopReason":"stop"}}`)
		fmt.Println(`{"type":"agent_end","messages":[],"willRetry":false}`)
		fmt.Println(`{"type":"agent_settled"}`)
		awaitStdinClose()
		os.Exit(42)
	case "exit-before-agent-end":
		fmt.Println(`{"id":"prompt-1","type":"response","command":"prompt","success":true}`)
		fmt.Println(`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"ok\":true}"}]}}`)
		os.Exit(43)
	case "spawn-child-tool":
		child := exec.Command(os.Args[0], "-test.run=TestPiRPCProcessGroupCleanup", "--") // #nosec G204,G702 -- helper launches the current test binary.
		child.Env = append(os.Environ(), "LLM_PI_RPC_CHILD=1")
		if err := child.Start(); err == nil {
			_ = os.WriteFile(os.Getenv("LLM_HELPER_CHILD_PID"), []byte(strconv.Itoa(child.Process.Pid)), 0o600) // #nosec G703 -- helper writes to t.TempDir path.
		}
		fmt.Println(`{"id":"prompt-1","type":"response","command":"prompt","success":true}`)
		fmt.Println(`{"type":"tool_execution_start","toolCallId":"tool-1","toolName":"Read","args":{"path":"x"}}`)
		time.Sleep(10 * time.Second)
	default:
		fmt.Println(`{"id":"prompt-1","type":"response","command":"prompt","success":true}`)
		fmt.Println(`{"type":"agent_end","messages":[]}`)
	}
	os.Exit(0)
}

type piRPCRecord struct {
	AdapterArgs []string            `json:"adapter_args"`
	Cwd         string              `json:"cwd"`
	CwdEntries  int                 `json:"cwd_entries"`
	Commands    []map[string]string `json:"commands"`
	Env         map[string]string   `json:"env"`
	Extension   string              `json:"extension"`
}

func mustReadHelperFile(path string) []byte {
	data, _ := os.ReadFile(filepath.Clean(path)) // #nosec G304 -- helper reads the CR-generated extension path from its own argv.
	return data
}

func pathWithin(t *testing.T, root, candidate string) bool {
	t.Helper()
	rel, err := filepath.Rel(root, candidate)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func piRPCHelperPrefix() []string {
	return []string{"-test.run=TestPiRPCHelperProcess", "--"}
}

func piRPCHelperEnv(mode string, recordPath string) []string {
	return []string{
		"LLM_PI_RPC_HELPER=1",
		"LLM_HELPER_MODE=" + mode,
		"LLM_HELPER_RECORD=" + recordPath,
	}
}

func readPiRPCRecord(t *testing.T, path string) piRPCRecord {
	t.Helper()
	// #nosec G304 -- test reads helper output from a t.TempDir path.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(record): %v", err)
	}
	var record piRPCRecord
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatalf("Unmarshal(record): %v", err)
	}
	return record
}

func removeFlag(args []string, flag string) []string {
	out := make([]string, 0, len(args))
	for _, arg := range args {
		if arg == flag {
			continue
		}
		out = append(out, arg)
	}
	return out
}

func removeFlagWithValue(args []string, flag string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		if args[i] == flag {
			i++
			continue
		}
		out = append(out, args[i])
	}
	return out
}

func replaceFlagValue(args []string, flag string, value string) []string {
	out := append([]string(nil), args...)
	for i := 0; i+1 < len(out); i++ {
		if out[i] == flag {
			out[i+1] = value
			return out
		}
	}
	return out
}

func TestPiRPCProcessGroupCleanup(_ *testing.T) {
	if os.Getenv("LLM_PI_RPC_CHILD") != "1" {
		return
	}
	time.Sleep(10 * time.Second)
	os.Exit(0)
}

func TestPiRPCToolUseKillsProcessGroup(t *testing.T) {
	tempDir := t.TempDir()
	recordPath := filepath.Join(tempDir, "record.json")
	childPIDPath := filepath.Join(tempDir, "child.pid")
	adapter := NewPiRPCAdapter(PiRPCOptions{
		Command:           os.Args[0],
		commandArgsPrefix: piRPCHelperPrefix(),
		Env: append(piRPCHelperEnv("spawn-child-tool", recordPath),
			"LLM_HELPER_CHILD_PID="+childPIDPath,
		),
		Timeout: 5 * time.Second,
	})
	stream, err := adapter.Start(context.Background(), Request{Model: "opencode-go/kimi-k2.6", Prompt: "prompt"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	_, err = stream.Wait(context.Background())
	if !errors.Is(err, ErrToolUse) {
		t.Fatalf("Wait error = %v, want ErrToolUse", err)
	}
	pidData, err := os.ReadFile(childPIDPath) // #nosec G304 -- test reads helper pid from t.TempDir.
	if err != nil {
		t.Fatalf("ReadFile(child pid): %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidData)))
	if err != nil {
		t.Fatalf("Atoi(child pid): %v", err)
	}
	eventually(t, 2*time.Second, func() bool {
		return !processExists(pid)
	})
}

// Absence is distinct from an explicitly empty append source in Pi.
func assertPiRPCEmptyAppend(t *testing.T, args []string) {
	t.Helper()
	value, present := flagValueOK(args, "--append-system-prompt")
	if !present || value != "" || countPiRPCFlag(args, "--append-system-prompt") != 1 {
		t.Fatalf("append system prompt = %q (present %v) in %#v, want exactly one empty source", value, present, args)
	}
}
