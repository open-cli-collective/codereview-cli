package llmadapters

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/open-cli-collective/codereview-cli/internal/llm"
)

var (
	// ErrToolUse reports a subprocess no-IO contract violation.
	ErrToolUse = errors.New("llm subprocess: tool use event")

	// ErrUnsafeSubprocessConfig reports a launch spec missing required safety flags.
	ErrUnsafeSubprocessConfig = errors.New("llm subprocess: unsafe configuration")
)

// SubprocessOptions configures subprocess LLM adapters.
type SubprocessOptions struct {
	Command string
	Env     []string
	// Timeout bounds a single LLM task (one subprocess run, or one background
	// job launch + result wait). Zero applies defaultLLMTaskTimeout — without a
	// deadline, one hung CLI worker or never-terminal background job hangs the
	// entire review until something external kills it. Negative disables the
	// bound explicitly.
	Timeout                time.Duration
	ScratchDirFactory      ScratchDirFactory
	AllowBestEffortNoTools bool
	FastModeModels         []string
	commandArgsPrefix      []string
	// sessionIDGrace overrides how long a completed job is given to publish
	// a session id. Unexported beside commandArgsPrefix: the seam exists for
	// tests, which would otherwise wait out the real window.
	sessionIDGrace time.Duration
	// startGrace overrides how long a job may go without a worker reporting
	// in before it counts as never started. A test seam, like sessionIDGrace.
	startGrace time.Duration
}

// defaultLLMTaskTimeout bounds a single LLM task when the caller does not set
// SubprocessOptions.Timeout. Healthy reviewer tasks finish in a few minutes;
// fourteen is generous headroom for slow models while still converting "one worker
// hung" from an indefinite review stall into a timely, clearly-attributed task
// failure. Mirrors defaultAPIClientTimeout on the API adapter.
const defaultLLMTaskTimeout = 14 * time.Minute

type subprocessKind string

const (
	subprocessClaude  subprocessKind = "claude_cli"
	subprocessCodex   subprocessKind = "codex_cli"
	logBytesUnlimited                = -1

	claudeBGPromptFilename  = "cr-prompt.txt"
	claudeBGResultFilename  = "cr-result.json"
	claudeBGPollInterval    = 500 * time.Millisecond
	claudeBGSessionIDGrace  = 10 * time.Second
	claudeBGControlTimeout  = 10 * time.Second
	claudeBGInspectMaxDepth = 8
	// A worker that runs a job reports its cliVersion in the job state within
	// a minute. A job with none after this long, or one that has written no
	// state file at all, was accepted and never run, and waiting longer only
	// spends the budget the foreground retry needs.
	claudeBGStartGrace = 2 * time.Minute
	// Stale metadata GC only touches jobs whose state has been idle for at least a day.
	// Shorter windows risk racing manually resumed or slow-to-settle background sessions.
	claudeBGStaleJobAge = 24 * time.Hour
)

// ErrClaudeBGTransport marks a failure of the Claude job-service transport
// itself: the job never ran the task to completion because it was blocked,
// stopped, failed to register, or lost the scratch it was told to read. It
// says nothing about the review, so the same request can be retried on
// another transport. A job that DID complete and wrote nothing usable is a
// model failure and is not marked, since retrying would only repeat it.
var ErrClaudeBGTransport = errors.New("llm subprocess: Claude background transport failed")

// isClaudeAddedFolderUntrustedDetail reports whether a --bg launch was refused
// because an --add-dir folder sits in a git repository the Claude CLI has not
// trusted (Claude CLI 2.1.326 and later).
func isClaudeAddedFolderUntrustedDetail(detail string) bool {
	return strings.Contains(strings.ToLower(detail), "added folder not trusted")
}

// errClaudeBGNotStarted marks the transport failure where no worker ever
// ran the job. Its session holds no conversation, so it must not be
// reported for a later resume.
var errClaudeBGNotStarted = errors.New("job never started")

var (
	claudeBGJobIDDirectRE = regexp.MustCompile(`backgrounded\s+.\s+([A-Za-z0-9_-]+)`)
	claudeBGJobIDAttachRE = regexp.MustCompile(`\bclaude\s+attach\s+([A-Za-z0-9_-]+)\b`)
	claudeBGJobIDRE       = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	claudeBGUserCacheDir  = os.UserCacheDir
	claudeBGTerminalState = map[string]bool{
		"done":    true,
		"failed":  true,
		"waiting": true,
		"stopped": true,
		"blocked": true,
	}
)

// SubprocessAdapter runs a subscription CLI as an LLM adapter.
type SubprocessAdapter struct {
	kind                   subprocessKind
	command                string
	commandArgsPrefix      []string
	env                    []string
	timeout                time.Duration
	scratchDirFactory      ScratchDirFactory
	allowBestEffortNoTools bool
	fastModeModels         []string
	// sessionIDGrace is how long a completed job is given to publish a
	// session id, already resolved to the value in effect.
	sessionIDGrace time.Duration
	// startGrace is how long a job may go without a worker, already resolved
	// to the value in effect.
	startGrace time.Duration
}

// Claude CLI and Codex CLI share this concrete implementation.
var _ llm.Adapter = (*SubprocessAdapter)(nil)

// NewClaudeCLIAdapter returns a Claude Code subprocess adapter.
func NewClaudeCLIAdapter(opts SubprocessOptions) *SubprocessAdapter {
	return newSubprocessAdapter(subprocessClaude, "claude", opts)
}

// NewCodexCLIAdapter returns a Codex CLI subprocess adapter.
func NewCodexCLIAdapter(opts SubprocessOptions) *SubprocessAdapter {
	return newSubprocessAdapter(subprocessCodex, "codex", opts)
}

func newSubprocessAdapter(kind subprocessKind, defaultCommand string, opts SubprocessOptions) *SubprocessAdapter {
	command := opts.Command
	if command == "" {
		command = defaultCommand
	}
	factory := opts.ScratchDirFactory
	if factory == nil {
		factory = defaultScratchDir
	}
	timeout := opts.Timeout
	if timeout == 0 {
		timeout = defaultLLMTaskTimeout
	}
	sessionIDGrace := opts.sessionIDGrace
	if sessionIDGrace <= 0 {
		sessionIDGrace = claudeBGSessionIDGrace
	}
	startGrace := opts.startGrace
	if startGrace <= 0 {
		startGrace = claudeBGStartGrace
	}
	return &SubprocessAdapter{
		kind:                   kind,
		command:                command,
		commandArgsPrefix:      append([]string(nil), opts.commandArgsPrefix...),
		env:                    append([]string(nil), opts.Env...),
		timeout:                timeout,
		scratchDirFactory:      factory,
		allowBestEffortNoTools: opts.AllowBestEffortNoTools,
		fastModeModels:         append([]string(nil), opts.FastModeModels...),
		sessionIDGrace:         sessionIDGrace,
		startGrace:             startGrace,
	}
}

// Name returns the adapter name.
func (a *SubprocessAdapter) Name() string { return string(a.kind) }

// SupportsResume reports whether subprocess session resume is implemented.
func (a *SubprocessAdapter) SupportsResume() bool {
	return a.kind == subprocessClaude || a.kind == subprocessCodex
}

// ReviewerWorkspaceMode reports the subprocess adapter's reviewer workspace mode.
func (a *SubprocessAdapter) ReviewerWorkspaceMode() ReviewerWorkspaceMode {
	switch a.kind {
	case subprocessClaude:
		return ReviewerWorkspacePermissionBounded
	case subprocessCodex:
		return ReviewerWorkspaceWrite
	default:
		return ReviewerWorkspaceNone
	}
}

// SupportsCacheAccounting reports whether cache usage metrics are guaranteed.
func (a *SubprocessAdapter) SupportsCacheAccounting() bool { return false }

// SupportsCostReporting reports whether cost metrics are guaranteed.
func (a *SubprocessAdapter) SupportsCostReporting() bool { return false }

// Quota reports unsupported quota for subscription CLI adapters.
func (a *SubprocessAdapter) Quota(context.Context) (Quota, bool, error) {
	return Quota{}, false, nil
}

// Start launches the configured subprocess in a fresh scratch directory.
func (a *SubprocessAdapter) Start(ctx context.Context, req Request) (Stream, error) {
	if err := validateFastMode(a.Name(), a.fastModeModels, req); err != nil {
		return nil, err
	}
	if a.kind == subprocessClaude {
		return a.startClaude(ctx, req, "")
	}
	if a.kind == subprocessCodex && !a.allowBestEffortNoTools {
		return nil, fmt.Errorf("%w: codex_cli requires AllowBestEffortNoTools until Codex exposes an all-tools-disabled flag", ErrUnsafeSubprocessConfig)
	}
	return a.startJSONLSubprocess(ctx, req, "")
}

func (a *SubprocessAdapter) startJSONLSubprocess(ctx context.Context, req Request, resumeSessionID string) (Stream, error) {
	scratch, cleanup, err := a.invocationScratchDir(req)
	if err != nil {
		return nil, err
	}
	if cleanup == nil {
		cleanup = func() error { return nil }
	}
	scratch, err = validateScratchDir(scratch)
	if err != nil {
		_ = cleanup()
		return nil, err
	}
	args, err := a.buildArgsForSession(req, scratch, resumeSessionID)
	if err != nil {
		_ = cleanup()
		return nil, err
	}
	if err := a.validateArgs(args, scratch, req); err != nil {
		_ = cleanup()
		return nil, err
	}

	execArgs := append(append([]string(nil), a.commandArgsPrefix...), args...)
	launchDir := scratch
	if a.kind == subprocessCodex && resumeSessionID != "" && req.ReviewerWorkspace != nil {
		// Codex resume rejects --sandbox/--cd/--add-dir. Launching from the new
		// disposable checkout rebinds its workspace while processEnv keeps tool
		// caches and temporary writes inside the new invocation scratch root.
		launchDir = req.ReviewerWorkspace.RepoDir
	}
	env, err := a.processEnv(req, scratch)
	if err != nil {
		_ = cleanup()
		return nil, err
	}
	process, err := launchProcess(ctx, a.command, execArgs, launchDir, env, a.timeout, req.LogPath, cleanup, false)
	if err != nil {
		return nil, err
	}

	stream := &subprocessStream{
		baseStream:   llm.NewProcessStream(process, cleanup),
		logBytesLeft: reviewerWorkspaceLogBytes(req),
		allowToolUse: req.ReviewerWorkspace != nil,
	}
	go stream.run(process.Context(), process.Command(), process.Stdout(), process.Stderr())
	return stream, nil
}

func (a *SubprocessAdapter) startClaudeBG(ctx context.Context, req Request, resumeSessionID string) (Stream, error) {
	scratch, cleanup, err := a.invocationScratchDir(req)
	if err != nil {
		return nil, err
	}
	if cleanup == nil {
		cleanup = func() error { return nil }
	}
	scratch, err = validateScratchDir(scratch)
	if err != nil {
		_ = cleanup()
		return nil, err
	}
	if err := writeClaudeBGPromptFile(req.Prompt, scratch, req.ReviewerWorkspace); err != nil {
		_ = cleanup()
		return nil, err
	}
	args, err := a.buildArgsForSession(req, scratch, resumeSessionID)
	if err != nil {
		_ = cleanup()
		return nil, err
	}
	if err := a.validateArgs(args, scratch, req); err != nil {
		_ = cleanup()
		return nil, err
	}
	workDir, err := claudeBGWorkingDir(a.env)
	if err != nil {
		_ = cleanup()
		return nil, err
	}

	execArgs := append(append([]string(nil), a.commandArgsPrefix...), args...)
	// Never launch inside the reviewer checkout: Claude would load the PR's
	// .claude/ project settings. The checkout is reachable through --add-dir.
	env, err := a.processEnv(req, scratch)
	if err != nil {
		_ = cleanup()
		return nil, err
	}
	process, err := launchProcess(ctx, a.command, execArgs, workDir, env, a.timeout, req.LogPath, cleanup, false)
	if err != nil {
		return nil, err
	}

	stream := &subprocessStream{
		baseStream:   llm.NewProcessStream(process, cleanup),
		logBytesLeft: reviewerWorkspaceLogBytes(req),
	}
	go stream.runClaudeBG(process.Context(), a, process.Command(), process.Stdout(), process.Stderr(), scratch, workDir)
	return stream, nil
}

// claudeForegroundEnabled reports whether Claude tasks should run in foreground
// print mode instead of --bg. Background mode depends on the Claude CLI's
// job-service layer (detached daemon, job state files, result polling), which
// has proven fragile in production: sessions intermittently die mid-turn
// without ever writing their state file, starving the review until its task
// deadline. Foreground mode is a plain child process — its lifetime, output,
// and teardown are fully owned by cr (bounded by the task timeout, cleaned up
// by the process-group kill and pipe-close teardown).
func claudeForegroundEnabled(env []string) bool {
	for i := len(env) - 1; i >= 0; i-- {
		if strings.HasPrefix(env[i], "CR_CLAUDE_FOREGROUND=") {
			return isTruthyEnvValue(strings.TrimPrefix(env[i], "CR_CLAUDE_FOREGROUND="))
		}
	}
	return isTruthyEnvValue(os.Getenv("CR_CLAUDE_FOREGROUND"))
}

func isTruthyEnvValue(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// buildClaudeForegroundArgs mirrors the Claude background args with the job
// service swapped for headless print mode. The prompt-file/result-file
// contract is unchanged: the model writes its structured result to
// cr-result.json in the scratch dir. The permission mode matches background
// too: acceptEdits denies every Bash call in print mode, so a workspace
// reviewer could not read its own diff.
func buildClaudeForegroundArgs(req Request, scratch string, resumeSessionID string) []string {
	tools := "Read,Write"
	if req.ReviewerWorkspace != nil {
		tools = "Read,Write,Bash"
	}
	args := []string{
		"-p",
		"--safe-mode",
		"--enable-auto-mode",
		"--output-format", "json",
		"--tools", tools,
		"--permission-mode", "auto",
		"--add-dir", scratch,
	}
	if workspace := req.ReviewerWorkspace; workspace != nil {
		args = append(args, "--add-dir", workspace.RepoDir)
	}
	args = appendClaudeNoNetworkArgs(args, req)
	if resumeSessionID != "" {
		args = append(args, "--resume", resumeSessionID)
	}
	if req.Model != "" {
		args = append(args, "--model", req.Model)
	}
	if req.Effort != "" {
		args = append(args, "--effort", req.Effort)
	}
	if req.Fast {
		args = append(args, "--settings", `{"fastMode":true}`)
	}
	return append(args, "--", claudeBGPositionalPrompt(scratch))
}

// claudeNoNetworkDisallowedTools denies the ways a Claude reviewer could look
// up live PR state from its workspace: web tools, the GitHub CLI, HTTP
// clients, and git commands that talk to a remote. Bash can still reach the
// network by other means, so this narrows the tool surface; it is not a sandbox.
var claudeNoNetworkDisallowedTools = strings.Join([]string{
	"WebFetch",
	"WebSearch",
	"Bash(gh *)",
	"Bash(curl *)",
	"Bash(wget *)",
	"Bash(git fetch *)",
	"Bash(git pull *)",
	"Bash(git ls-remote *)",
	"Bash(git clone *)",
	"Bash(git remote *)",
	"Bash(git -C * fetch *)",
	"Bash(git -C * pull *)",
	"Bash(git -C * ls-remote *)",
}, ",")

func appendClaudeNoNetworkArgs(args []string, req Request) []string {
	if req.ReviewerWorkspace == nil || !req.ReviewerWorkspace.NoNetwork {
		return args
	}
	return append(args, "--disallowedTools", claudeNoNetworkDisallowedTools)
}

// startClaude picks the transport for a Claude task. Background mode is the
// default and foreground is the documented-sturdier fallback, so a background
// job that fails without producing a result is retried once in foreground
// rather than failing the task.
//
// Without that retry, one flaky job service costs a whole reviewer: a review
// that reports no findings because a reviewer never ran is not the same as a
// review that found nothing, and callers that gate on coverage cannot tell
// them apart from the outside.
func (a *SubprocessAdapter) startClaude(ctx context.Context, req Request, resumeSessionID string) (Stream, error) {
	if claudeForegroundEnabled(a.env) {
		return a.startClaudeForeground(ctx, req, resumeSessionID)
	}
	bg, err := a.startClaudeBG(ctx, req, resumeSessionID)
	if err != nil {
		// Not retried: a launch fails on configuration, a missing binary, or
		// a scratch dir that could not be made, and foreground would fail on
		// the same thing. The retry is for a job service that accepted the
		// task and then did not run it, which is a failure of the wait.
		return nil, err
	}
	return &claudeFallbackStream{
		adapter: a,
		req:     req,
		resume:  resumeSessionID,
		primary: bg,
		// One budget for the task, not one per attempt: the Timeout contract
		// bounds a task, and a retry that started its own full window would
		// make a Claude task take twice as long as callers size for.
		deadline: taskDeadline(ctx, a.timeout),
	}, nil
}

// taskDeadline is when this task's whole budget runs out, so a retry gets
// what is left rather than a fresh window. Zero means unbounded.
func taskDeadline(ctx context.Context, timeout time.Duration) time.Time {
	deadlines := make([]time.Time, 0, 2)
	if timeout > 0 {
		deadlines = append(deadlines, time.Now().Add(timeout))
	}
	if ctxDeadline, ok := ctx.Deadline(); ok {
		deadlines = append(deadlines, ctxDeadline)
	}
	earliest := time.Time{}
	for _, d := range deadlines {
		if earliest.IsZero() || d.Before(earliest) {
			earliest = d
		}
	}
	return earliest
}

// claudeFallbackStream waits on the background job and, when the job service
// fails it, runs the same request again in foreground.
type claudeFallbackStream struct {
	adapter  *SubprocessAdapter
	req      Request
	resume   string
	primary  Stream
	deadline time.Time

	mu sync.Mutex
	// winner is the stream whose response Wait returned. Until then the
	// primary is the only one that has run.
	winner Stream
}

// SessionID reports the session of the stream that produced the response, and
// nothing else. Reporting the background job's session alongside a foreground
// response would pair a live result with a session that is gone, and a resume
// against it spends an attempt discovering that.
func (s *claudeFallbackStream) SessionID() string {
	s.mu.Lock()
	winner := s.winner
	s.mu.Unlock()
	if winner != nil {
		return winner.SessionID()
	}
	return s.primary.SessionID()
}

func (s *claudeFallbackStream) Wait(ctx context.Context) (Response, error) {
	response, err := s.primary.Wait(ctx)
	if err == nil || ctx.Err() != nil || !errors.Is(err, ErrClaudeBGTransport) {
		return response, err
	}

	retryCtx := ctx
	if !s.deadline.IsZero() {
		var cancel context.CancelFunc
		retryCtx, cancel = context.WithDeadline(ctx, s.deadline)
		defer cancel()
	}
	req := s.req
	req.LogPath = foregroundRetryLogPath(s.req.LogPath)
	fallback, startErr := s.adapter.startClaudeForeground(retryCtx, req, s.resume)
	if startErr != nil {
		// The original failure is the one worth reporting: the fallback not
		// starting is a second symptom, not the cause.
		return response, err
	}
	fallbackResponse, fallbackErr := fallback.Wait(retryCtx)
	if fallbackErr != nil {
		// Report what actually went wrong first. The retry failing too says
		// nothing new, and burying the transport failure under it is how a
		// job-service problem gets read as a reviewer problem. The primary's
		// log still describes the error being returned.
		return response, err
	}
	s.mu.Lock()
	s.winner = fallback
	s.mu.Unlock()
	return fallbackResponse, nil
}

// foregroundRetryLogPath is where the retry writes. Task logs are opened with
// os.Create, so reusing the primary's path would truncate the record of the
// failure being retried — the one artifact that explains why a retry happened
// at all, and the only account of the error this stream still reports when the
// retry fails too. An empty path stays empty: no log was wanted.
func foregroundRetryLogPath(primary string) string {
	if strings.TrimSpace(primary) == "" {
		return primary
	}
	ext := filepath.Ext(primary)
	return strings.TrimSuffix(primary, ext) + ".foreground" + ext
}

// startClaudeForeground runs a Claude task as a plain foreground child in
// headless print mode. Same scratch, prompt-file, env, and result-file
// contract as background mode — only the transport differs.
func (a *SubprocessAdapter) startClaudeForeground(ctx context.Context, req Request, resumeSessionID string) (Stream, error) {
	scratch, cleanup, err := a.invocationScratchDir(req)
	if err != nil {
		return nil, err
	}
	if cleanup == nil {
		cleanup = func() error { return nil }
	}
	scratch, err = validateScratchDir(scratch)
	if err != nil {
		_ = cleanup()
		return nil, err
	}
	if err := writeClaudeBGPromptFile(req.Prompt, scratch, req.ReviewerWorkspace); err != nil {
		_ = cleanup()
		return nil, err
	}
	args := buildClaudeForegroundArgs(req, scratch, resumeSessionID)
	if err := a.validateArgs(args, scratch, req); err != nil {
		_ = cleanup()
		return nil, err
	}
	workDir, err := claudeBGWorkingDir(a.env)
	if err != nil {
		_ = cleanup()
		return nil, err
	}
	execArgs := append(append([]string(nil), a.commandArgsPrefix...), args...)
	env, err := a.processEnv(req, scratch)
	if err != nil {
		_ = cleanup()
		return nil, err
	}
	process, err := launchProcess(ctx, a.command, execArgs, workDir, env, a.timeout, req.LogPath, cleanup, false)
	if err != nil {
		return nil, err
	}
	stream := &subprocessStream{
		baseStream:   llm.NewProcessStream(process, cleanup),
		logBytesLeft: reviewerWorkspaceLogBytes(req),
	}
	go stream.runClaudeForeground(process.Context(), process.Command(), process.Stdout(), process.Stderr(), scratch)
	return stream, nil
}

// claudeForegroundOutput is the trailing JSON document `claude -p
// --output-format json` prints on exit.
type claudeForegroundOutput struct {
	SessionID    string                        `json:"session_id"`
	IsError      bool                          `json:"is_error"`
	Result       string                        `json:"result"`
	TotalCostUSD *float64                      `json:"total_cost_usd"`
	Usage        *claudeForegroundUsagePayload `json:"usage"`
}

// claudeForegroundUsagePayload mirrors the `usage` object in the print-mode
// result envelope. All token counts are nullable so a field the CLI omits
// stays unavailable rather than being recorded as a real zero.
type claudeForegroundUsagePayload struct {
	InputTokens         *int   `json:"input_tokens"`
	OutputTokens        *int   `json:"output_tokens"`
	CacheReadTokens     *int   `json:"cache_read_input_tokens"`
	CacheCreationTokens *int   `json:"cache_creation_input_tokens"`
	Speed               string `json:"speed"`
	CacheCreation       struct {
		Ephemeral5mInputTokens *int `json:"ephemeral_5m_input_tokens"`
		Ephemeral1hInputTokens *int `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
}

// usage projects the print-mode result envelope onto the adapter Usage type.
// The bg transport recovered this from the session transcript; the foreground
// transport gets it directly from the envelope claude prints on exit. Without
// it, every foreground session records empty token/cost columns and the review
// footer reads "unavailable".
func (o claudeForegroundOutput) usage() Usage {
	u := Usage{CostUSD: o.TotalCostUSD}
	if o.Usage != nil {
		u.TokensIn = o.Usage.InputTokens
		u.TokensOut = o.Usage.OutputTokens
		u.CacheRead = o.Usage.CacheReadTokens
		u.CacheCreate = o.Usage.CacheCreationTokens
		u.CacheCreate5m = o.Usage.CacheCreation.Ephemeral5mInputTokens
		u.CacheCreate1h = o.Usage.CacheCreation.Ephemeral1hInputTokens
		u.Speed = o.Usage.Speed
	}
	return u
}

// parseClaudeForegroundOutput extracts the print-mode result document from
// captured stdout. The CLI may print banners or warnings before the trailing
// JSON, so scan lines from the end and take the last one that parses as a JSON
// object — never a leading '{' from unrelated preamble.
func parseClaudeForegroundOutput(out []byte) (claudeForegroundOutput, bool) {
	lines := bytes.Split(out, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		line := bytes.TrimSpace(lines[i])
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var parsed claudeForegroundOutput
		if err := json.Unmarshal(line, &parsed); err == nil {
			return parsed, true
		}
	}
	return claudeForegroundOutput{}, false
}

func (s *subprocessStream) runClaudeForeground(ctx context.Context, cmd *exec.Cmd, stdout io.Reader, stderr io.Reader, scratch string) {
	start := time.Now()
	stderrDone := make(chan bytes.Buffer, 1)
	go func() {
		var stderrBuf bytes.Buffer
		if s.HasLog() {
			_, _ = io.Copy(io.MultiWriter(subprocessLogWriter{stream: s}, &stderrBuf), stderr)
		} else {
			_, _ = io.Copy(&stderrBuf, stderr)
		}
		stderrDone <- stderrBuf
	}()

	outBytes, readErr := io.ReadAll(stdout)
	if len(outBytes) > 0 {
		s.WriteLog(outBytes)
	}
	waitErr := cmd.Wait()
	stderrBuf := <-stderrDone

	result := subprocessResult{}
	switch {
	case readErr != nil:
		result.err = readErr
	case ctx.Err() != nil:
		result.err = fmt.Errorf("llm subprocess: Claude foreground task timed out: %w", ctx.Err())
	case waitErr != nil:
		detail := strings.TrimSpace(stderrBuf.String())
		if detail == "" {
			detail = strings.TrimSpace(string(outBytes))
		}
		if detail != "" {
			runErr := fmt.Errorf("llm subprocess: Claude foreground task failed: %w: %s", waitErr, detail)
			result.err = classifyCLIDetail(runErr, detail)
		} else {
			result.err = waitErr
		}
	}

	s.CloseProcessGroup()

	if result.err == nil {
		parsed, ok := parseClaudeForegroundOutput(outBytes)
		if !ok {
			// The session id is only needed for resume, so a parse failure must
			// not fail the task — but it must be diagnosable in the task log.
			s.WriteLog([]byte("llm subprocess: could not parse Claude foreground output JSON\n"))
		}
		if parsed.SessionID != "" {
			s.SetSessionID(parsed.SessionID)
		}
		output, err := readFirstNonEmptyFile([]string{filepath.Join(scratch, claudeBGResultFilename)})
		switch {
		case err == nil:
			result.response = Response{StructuredOutput: output, Usage: parsed.usage()}
		case parsed.IsError:
			detail := strings.TrimSpace(parsed.Result)
			runErr := fmt.Errorf("llm subprocess: Claude foreground task errored: %s", detail)
			result.err = classifyCLIDetail(runErr, detail)
		default:
			result.err = fmt.Errorf("llm subprocess: Claude foreground task completed without a result file: %w", err)
		}
	}

	recordRequestDuration(&result.response, start, result.err)
	s.Cancel()
	s.CloseLog()
	s.runCleanup()
	s.Finish(result.response, result.err)
}

func (a *SubprocessAdapter) processEnv(req Request, scratch string) ([]string, error) {
	env := append(os.Environ(), a.env...)
	if req.ReviewerWorkspace == nil {
		return env, nil
	}
	env = append(env, req.ReviewerWorkspace.Env...)
	return reviewerInvocationEnv(env, scratch)
}

func reviewerInvocationEnv(env []string, scratch string) ([]string, error) {
	tempDir := filepath.Join(scratch, "tmp")
	cacheDir := filepath.Join(scratch, "cache")
	goTmpDir := filepath.Join(tempDir, "go")
	goCacheDir := filepath.Join(cacheDir, "go-build")
	xdgCacheDir := filepath.Join(cacheDir, "xdg")
	clangCacheDir := filepath.Join(cacheDir, "clang-module-cache")
	for _, dir := range []string{tempDir, goTmpDir, goCacheDir, xdgCacheDir, clangCacheDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("llm subprocess: create reviewer toolchain dir: %w", err)
		}
	}

	clangFlag := "-fmodules-cache-path=" + clangCacheDir
	overrides := []string{
		"TMPDIR=" + tempDir,
		"TMP=" + tempDir,
		"TEMP=" + tempDir,
		"GOTMPDIR=" + goTmpDir,
		"GOCACHE=" + goCacheDir,
		"XDG_CACHE_HOME=" + xdgCacheDir,
		"CGO_CFLAGS=" + appendCompilerFlag(envValue(env, "CGO_CFLAGS"), clangFlag),
		"CGO_CXXFLAGS=" + appendCompilerFlag(envValue(env, "CGO_CXXFLAGS"), clangFlag),
	}
	keys := make(map[string]bool, len(overrides))
	for _, entry := range overrides {
		key, _, _ := strings.Cut(entry, "=")
		keys[key] = true
	}
	filtered := env[:0]
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if !keys[key] {
			filtered = append(filtered, entry)
		}
	}
	return append(filtered, overrides...), nil
}

func appendCompilerFlag(existing, flag string) string {
	if existing == "" {
		return flag
	}
	return existing + " " + flag
}

// Resume starts a subprocess request from an existing provider session when the
// adapter supports provider-side session reuse.
func (a *SubprocessAdapter) Resume(ctx context.Context, sessionID string, req Request) (Stream, error) {
	if err := validateFastMode(a.Name(), a.fastModeModels, req); err != nil {
		return nil, err
	}
	sessionID = strings.TrimSpace(sessionID)
	switch a.kind {
	case subprocessClaude:
		if sessionID == "" {
			// A blank session id is treated as a fresh start so callers can pass
			// through optional resume state without special-casing the first run.
			return a.Start(ctx, req)
		}
		return a.startClaude(ctx, req, sessionID)
	case subprocessCodex:
		if !a.allowBestEffortNoTools {
			return nil, fmt.Errorf("%w: codex_cli requires AllowBestEffortNoTools until Codex exposes an all-tools-disabled flag", ErrUnsafeSubprocessConfig)
		}
		if sessionID == "" {
			return a.Start(ctx, req)
		}
		return a.startJSONLSubprocess(ctx, req, sessionID)
	default:
		return nil, fmt.Errorf("llm subprocess: resume unsupported for %s", a.kind)
	}
}

func (a *SubprocessAdapter) buildArgs(req Request, scratch string) ([]string, error) {
	return a.buildArgsForSession(req, scratch, "")
}

func (a *SubprocessAdapter) buildArgsForSession(req Request, scratch string, resumeSessionID string) ([]string, error) {
	switch a.kind {
	case subprocessClaude:
		tools := "Read,Write"
		if req.ReviewerWorkspace != nil {
			tools = "Read,Write,Bash"
		}
		args := []string{
			"--bg",
			"--safe-mode",
			"--enable-auto-mode",
			"--tools", tools,
			"--permission-mode", "auto",
			"--add-dir", scratch,
		}
		if workspace := req.ReviewerWorkspace; workspace != nil {
			args = append(args, "--add-dir", workspace.RepoDir)
		}
		args = appendClaudeNoNetworkArgs(args, req)
		if resumeSessionID != "" {
			args = append(args, "--resume", resumeSessionID)
		}
		if req.Model != "" {
			args = append(args, "--model", req.Model)
		}
		if req.Effort != "" {
			args = append(args, "--effort", req.Effort)
		}
		if req.Fast {
			args = append(args, "--settings", `{"fastMode":true}`)
		}
		return append(args, "--", claudeBGPositionalPrompt(scratch)), nil
	case subprocessCodex:
		workspace := req.ReviewerWorkspace
		args := subprocessCodexBaseArgs([]string{"exec"}, "read-only", scratch, req.DurableSession)
		if workspace != nil {
			args = subprocessCodexBaseArgs([]string{"exec"}, "workspace-write", workspace.RepoDir, req.DurableSession)
			args = append(args, "--add-dir", scratch)
		}
		if req.Model != "" {
			args = append(args, "--model", req.Model)
		}
		if req.Effort != "" {
			args = append(args, "-c", "model_reasoning_effort="+req.Effort)
		}
		if req.Fast {
			args = append(args, "-c", `service_tier="fast"`)
		}
		args = appendCodexNoNetworkArgs(args, req)
		if resumeSessionID != "" {
			args = subprocessCodexResumeArgs()
			if req.Model != "" {
				args = append(args, "--model", req.Model)
			}
			if req.Effort != "" {
				args = append(args, "-c", "model_reasoning_effort="+req.Effort)
			}
			if req.Fast {
				args = append(args, "-c", `service_tier="fast"`)
			}
			args = appendCodexNoNetworkArgs(args, req)
			args = append(args, resumeSessionID)
		}
		return append(args, "--", req.Prompt), nil
	default:
		return nil, fmt.Errorf("%w: unknown subprocess adapter %q", ErrUnsafeSubprocessConfig, a.kind)
	}
}

// codexNoNetworkConfig turns off Codex web search (on by default, in cached
// mode) and pins the workspace-write sandbox's network access off, so a
// reviewer cannot look up live PR state.
var codexNoNetworkConfig = []string{
	`web_search="disabled"`,
	"sandbox_workspace_write.network_access=false",
}

func appendCodexNoNetworkArgs(args []string, req Request) []string {
	if req.ReviewerWorkspace == nil || !req.ReviewerWorkspace.NoNetwork {
		return args
	}
	for _, value := range codexNoNetworkConfig {
		args = append(args, "-c", value)
	}
	return args
}

// codexNoProjectDocsConfig stops Codex from loading AGENTS.md files from the
// working directory. A reviewer's cwd is the PR head checkout, and a PR must not
// change the instructions its own review runs under.
const codexNoProjectDocsConfig = "project_doc_max_bytes=0"

func subprocessCodexBaseArgs(prefix []string, sandbox, cwd string, durable bool) []string {
	args := append([]string(nil), prefix...)
	args = append(args, "--json")
	if !durable {
		args = append(args, "--ephemeral")
	}
	args = append(args,
		"--skip-git-repo-check",
		"--ignore-user-config",
		"--ignore-rules",
		"-c", codexNoProjectDocsConfig,
		"--sandbox", sandbox,
		"--cd", cwd,
	)
	return args
}

// Codex exec resume requires a persisted rollout; ephemeral sessions cannot resume.
func subprocessCodexResumeArgs() []string {
	return []string{
		"exec", "resume",
		"--json",
		"--skip-git-repo-check",
		"--ignore-user-config",
		"--ignore-rules",
		"-c", codexNoProjectDocsConfig,
	}
}

func (a *SubprocessAdapter) validateArgs(args []string, scratch string, req Request) error {
	checkedArgs := argsBeforePrompt(args)
	if containsFlag(checkedArgs, "--search") {
		return fmt.Errorf("%w: unsafe tool-enabling flag present", ErrUnsafeSubprocessConfig)
	}
	if flagValue(checkedArgs, "--sandbox") == "danger-full-access" {
		return fmt.Errorf("%w: unsafe sandbox mode", ErrUnsafeSubprocessConfig)
	}
	switch a.kind {
	case subprocessClaude:
		if len(checkedArgs)+2 != len(args) || args[len(checkedArgs)] != "--" || strings.TrimSpace(args[len(checkedArgs)+1]) == "" {
			return fmt.Errorf("%w: claude_cli must receive a positional background prompt", ErrUnsafeSubprocessConfig)
		}
		if err := validateAllowedFlags("claude_cli", checkedArgs, map[string]bool{
			"--bg":               false,
			"--safe-mode":        false,
			"--enable-auto-mode": false,
			"-p":                 false,
			"--output-format":    true,
			"--tools":            true,
			"--permission-mode":  true,
			"--add-dir":          true,
			"--resume":           true,
			"--model":            true,
			"--effort":           true,
			"--settings":         true,
			"--disallowedTools":  true,
		}); err != nil {
			return err
		}
		if err := validateClaudeNoNetworkArgs(checkedArgs, req); err != nil {
			return err
		}
		// Safe mode keeps the operator's CLAUDE.md, skills, plugins, hooks and
		// MCP servers out of every task, so a review depends on the repository
		// and the agent catalog rather than on the machine that runs it.
		if !containsFlag(checkedArgs, "--safe-mode") {
			return fmt.Errorf("%w: claude_cli must pass --safe-mode", ErrUnsafeSubprocessConfig)
		}
		// Exactly one transport: the detached job service (--bg) or headless
		// foreground print mode (-p, see claudeForegroundEnabled).
		if containsFlag(checkedArgs, "--bg") == containsFlag(checkedArgs, "-p") {
			return fmt.Errorf(
				"%w: claude_cli must use exactly one of --bg or -p", ErrUnsafeSubprocessConfig)
		}
		requiredTools := "Read,Write"
		if req.ReviewerWorkspace != nil {
			requiredTools = "Read,Write,Bash"
		}
		required := map[string]string{
			"--tools":           requiredTools,
			"--permission-mode": "auto",
		}
		for flag, value := range required {
			got, ok := flagValueOK(checkedArgs, flag)
			if !ok || got != value {
				return fmt.Errorf("%w: missing %s %q", ErrUnsafeSubprocessConfig, flag, value)
			}
		}
		if !containsFlag(checkedArgs, "--enable-auto-mode") {
			return fmt.Errorf("%w: claude_cli must pass --enable-auto-mode", ErrUnsafeSubprocessConfig)
		}
		if err := validateClaudeAddDirs(checkedArgs, scratch, req.ReviewerWorkspace); err != nil {
			return err
		}
	case subprocessCodex:
		workspace := req.ReviewerWorkspace
		if workspace == nil && containsFlag(checkedArgs, "--add-dir") {
			return fmt.Errorf("%w: unsafe tool-enabling flag present", ErrUnsafeSubprocessConfig)
		}
		if len(checkedArgs) == 0 || checkedArgs[0] != "exec" {
			return fmt.Errorf("%w: codex_cli must use exec", ErrUnsafeSubprocessConfig)
		}
		if len(checkedArgs) > 1 && checkedArgs[1] == "resume" {
			for _, flag := range []string{"--sandbox", "--cd", "--add-dir"} {
				if containsFlag(checkedArgs, flag) {
					return fmt.Errorf("%w: codex_cli resume must not pass %s", ErrUnsafeSubprocessConfig, flag)
				}
			}
		} else {
			wantSandbox := "read-only"
			wantCWD := scratch
			if workspace != nil {
				wantSandbox = "workspace-write"
				wantCWD = workspace.RepoDir
			}
			if flagValue(checkedArgs, "--sandbox") != wantSandbox {
				return fmt.Errorf("%w: codex_cli must use %s sandbox", ErrUnsafeSubprocessConfig, wantSandbox)
			}
			if flagValue(checkedArgs, "--cd") != wantCWD {
				return fmt.Errorf("%w: codex_cli must use configured cwd", ErrUnsafeSubprocessConfig)
			}
			if workspace != nil {
				addDir, ok := flagValueOK(checkedArgs, "--add-dir")
				if !ok || !sameCleanPath(addDir, scratch) {
					return fmt.Errorf("%w: codex_cli must add only the invocation scratch dir", ErrUnsafeSubprocessConfig)
				}
			}
			if req.DurableSession {
				if containsFlag(checkedArgs, "--ephemeral") {
					return fmt.Errorf("%w: codex_cli durable sessions must not use --ephemeral", ErrUnsafeSubprocessConfig)
				}
			} else if !containsFlag(checkedArgs, "--ephemeral") {
				return fmt.Errorf("%w: codex_cli fresh sessions must use --ephemeral unless durability is requested", ErrUnsafeSubprocessConfig)
			}
		}
		for _, flag := range []string{"--json", "--skip-git-repo-check", "--ignore-user-config", "--ignore-rules"} {
			if !containsFlag(checkedArgs, flag) {
				return fmt.Errorf("%w: missing %s", ErrUnsafeSubprocessConfig, flag)
			}
		}
		if !slices.Contains(flagValues(checkedArgs, "-c"), codexNoProjectDocsConfig) {
			return fmt.Errorf("%w: codex_cli must pass -c %s", ErrUnsafeSubprocessConfig, codexNoProjectDocsConfig)
		}
		if workspace != nil && workspace.NoNetwork {
			configs := flagValues(checkedArgs, "-c")
			for _, want := range codexNoNetworkConfig {
				if !slices.Contains(configs, want) {
					return fmt.Errorf("%w: codex_cli offline reviewer must pass -c %s", ErrUnsafeSubprocessConfig, want)
				}
			}
		}
	}
	return nil
}

func validateClaudeNoNetworkArgs(args []string, req Request) error {
	got, ok := flagValueOK(args, "--disallowedTools")
	if req.ReviewerWorkspace != nil && req.ReviewerWorkspace.NoNetwork {
		if !ok || got != claudeNoNetworkDisallowedTools {
			return fmt.Errorf("%w: claude_cli offline reviewer must deny network tools", ErrUnsafeSubprocessConfig)
		}
		return nil
	}
	if ok {
		return fmt.Errorf("%w: claude_cli must not pass --disallowedTools without an offline reviewer workspace", ErrUnsafeSubprocessConfig)
	}
	return nil
}

func validateClaudeAddDirs(args []string, scratch string, workspace *ReviewerWorkspaceRequest) error {
	addDirs := flagValues(args, "--add-dir")
	if workspace == nil {
		if len(addDirs) != 1 || !sameCleanPath(addDirs[0], scratch) {
			return fmt.Errorf("%w: claude_cli must restrict add-dir to scratch dir", ErrUnsafeSubprocessConfig)
		}
		return nil
	}
	if strings.TrimSpace(workspace.RepoDir) == "" {
		return fmt.Errorf("%w: reviewer workspace repo dir is required", ErrUnsafeSubprocessConfig)
	}
	if len(addDirs) != 2 {
		return fmt.Errorf("%w: claude_cli reviewer workspace requires exactly scratch and repo add-dir roots", ErrUnsafeSubprocessConfig)
	}
	want := []string{scratch, workspace.RepoDir}
	seen := make([]bool, len(want))
	for _, addDir := range addDirs {
		matched := -1
		for i, wantDir := range want {
			if sameCleanPath(addDir, wantDir) {
				matched = i
				break
			}
		}
		if matched == -1 {
			return fmt.Errorf("%w: claude_cli reviewer workspace add-dir %q is outside scratch and repo roots", ErrUnsafeSubprocessConfig, addDir)
		}
		if seen[matched] {
			return fmt.Errorf("%w: claude_cli reviewer workspace duplicate add-dir %q", ErrUnsafeSubprocessConfig, addDir)
		}
		seen[matched] = true
	}
	for i, ok := range seen {
		if !ok {
			return fmt.Errorf("%w: claude_cli reviewer workspace missing add-dir %q", ErrUnsafeSubprocessConfig, want[i])
		}
	}
	return nil
}

func (a *SubprocessAdapter) invocationScratchDir(req Request) (string, func() error, error) {
	workspace := req.ReviewerWorkspace
	if workspace == nil {
		return a.scratchDirFactory()
	}
	if err := RequireReviewerWorkspace(a); err != nil {
		return "", nil, err
	}
	root := strings.TrimSpace(workspace.ScratchDir)
	if root == "" {
		return "", nil, fmt.Errorf("%w: reviewer workspace scratch dir is required", ErrUnsafeSubprocessConfig)
	}
	if strings.TrimSpace(workspace.RepoDir) == "" {
		return "", nil, fmt.Errorf("%w: reviewer workspace repo dir is required", ErrUnsafeSubprocessConfig)
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", nil, fmt.Errorf("llm subprocess: create reviewer workspace scratch root: %w", err)
	}
	scratch, err := os.MkdirTemp(root, "llm-subprocess-*")
	if err != nil {
		return "", nil, fmt.Errorf("llm subprocess: create reviewer workspace scratch dir: %w", err)
	}
	return scratch, func() error { return os.RemoveAll(scratch) }, nil
}

type subprocessStream struct {
	baseStream

	logBytesLeft int
	logCapped    bool
	allowToolUse bool
}

func (s *subprocessStream) run(ctx context.Context, cmd *exec.Cmd, stdout io.Reader, stderr io.Reader) {
	start := time.Now()
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		if s.HasLog() {
			_, _ = io.Copy(subprocessLogWriter{stream: s}, stderr)
			return
		}
		_, _ = io.Copy(io.Discard, stderr)
	}()

	scanResult := s.scanStdout(stdout)
	waitErr := cmd.Wait()
	<-stderrDone

	result := subprocessResult{response: scanResult.response}
	switch {
	case scanResult.err != nil:
		result.err = scanResult.err
	case ctx.Err() != nil:
		result.err = ctx.Err()
	case waitErr != nil:
		result.err = waitErr
	case len(scanResult.response.StructuredOutput) == 0:
		result.err = errors.New("llm subprocess: no structured output")
	}
	recordRequestDuration(&result.response, start, result.err)
	s.Cancel()
	s.CloseProcessGroup()
	s.CloseLog()
	s.Cleanup()
	s.Finish(result.response, result.err)
}

func (s *subprocessStream) runClaudeBG(ctx context.Context, adapter *SubprocessAdapter, cmd *exec.Cmd, stdout io.Reader, stderr io.Reader, scratch string, workDir string) {
	start := time.Now()
	stderrDone := make(chan bytes.Buffer, 1)
	go func() {
		var stderrBuf bytes.Buffer
		if s.HasLog() {
			_, _ = io.Copy(io.MultiWriter(subprocessLogWriter{stream: s}, &stderrBuf), stderr)
		} else {
			_, _ = io.Copy(&stderrBuf, stderr)
		}
		stderrDone <- stderrBuf
	}()

	launchStdout, readErr := io.ReadAll(stdout)
	if len(launchStdout) > 0 {
		s.WriteLog(launchStdout)
	}
	waitErr := cmd.Wait()
	stderrBuf := <-stderrDone

	result := subprocessResult{}
	jobID := ""
	if readErr != nil {
		result.err = readErr
	} else if ctx.Err() != nil {
		result.err = ctx.Err()
	} else if waitErr != nil {
		detail := strings.TrimSpace(stderrBuf.String())
		if detail == "" {
			detail = strings.TrimSpace(string(launchStdout))
		}
		if detail != "" {
			launchErr := fmt.Errorf("llm subprocess: Claude bg launch failed: %w: %s", waitErr, detail)
			if isClaudeAddedFolderUntrustedDetail(detail) {
				// The job service refused the launch before any job existed, so
				// it is a transport failure with no session behind it. Print mode
				// accepts the same added folder, and the fallback stream retries
				// there; trusting the folder cannot help, because every review
				// gets a new reviewer checkout.
				result.err = fmt.Errorf("%w: %w: %w", ErrClaudeBGTransport, errClaudeBGNotStarted, launchErr)
			} else {
				result.err = classifyCLIDetail(launchErr, detail)
			}
		} else {
			result.err = waitErr
		}
	} else {
		jobID = extractClaudeBGJobID(string(launchStdout))
		if jobID == "" {
			result.err = fmt.Errorf("%w: could not parse Claude background job id", ErrClaudeBGTransport)
		}
	}

	s.CloseProcessGroup()
	s.finishClaudeBG(ctx, adapter, jobID, scratch, workDir, start, result)
}

// finishClaudeBG owns result polling and cleanup after the launcher has exited.
// The caller keeps the launch and this phase under the same task context.
func (s *subprocessStream) finishClaudeBG(ctx context.Context, adapter *SubprocessAdapter, jobID string, scratch string, workDir string, start time.Time, result subprocessResult) {
	if result.err == nil {
		var sessionID string
		result.response, sessionID, result.err = adapter.waitForClaudeBGResult(ctx, jobID, scratch)
		if sessionID != "" {
			s.SetSessionID(sessionID)
		}
		recordRequestDuration(&result.response, start, result.err)
	}
	if jobID != "" {
		if err := adapter.cleanupClaudeBGJob(context.WithoutCancel(ctx), jobID, result.err, workDir); err != nil {
			s.writeCleanupWarning(err)
		}
	}

	s.Cancel()
	s.CloseLog()
	s.runCleanup()
	s.Finish(result.response, result.err)
}

type scanResult struct {
	response Response
	err      error
}

func (s *subprocessStream) scanStdout(stdout io.Reader) scanResult {
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var result scanResult
	for scanner.Scan() {
		line := append([]byte(nil), scanner.Bytes()...)
		s.writeLog(append(line, '\n'))
		event, err := parseSubprocessEvent(line)
		if err != nil {
			s.Cancel()
			result.err = err
			return result
		}
		if event.sessionID != "" {
			s.SetSessionID(event.sessionID)
		}
		if event.toolUse && !s.allowToolUse {
			s.Cancel()
			result.err = ErrToolUse
			return result
		}
		if len(event.structuredOutput) > 0 {
			result.response.StructuredOutput = event.structuredOutput
		}
		result.response.Usage = mergeUsage(result.response.Usage, event.usage)
	}
	if err := scanner.Err(); err != nil && result.err == nil {
		result.err = err
	}
	return result
}

type subprocessLogWriter struct {
	stream *subprocessStream
}

func (w subprocessLogWriter) Write(p []byte) (int, error) {
	if !w.stream.HasLog() {
		return len(p), nil
	}
	return w.stream.WithLogFile(func(logFile *os.File) (int, error) {
		if w.stream.logBytesLeft == 0 {
			if !w.stream.logCapped {
				if _, err := logFile.Write([]byte("warning: reviewer workspace tool output cap reached; further subprocess logs truncated\n")); err != nil {
					return 0, err
				}
				w.stream.logCapped = true
			}
			return len(p), nil
		}
		writeBytes := p
		if w.stream.logBytesLeft > 0 && len(writeBytes) > w.stream.logBytesLeft {
			writeBytes = writeBytes[:w.stream.logBytesLeft]
		}
		n, err := logFile.Write(writeBytes)
		if w.stream.logBytesLeft > 0 {
			w.stream.logBytesLeft -= n
		}
		if w.stream.logBytesLeft == 0 && !w.stream.logCapped {
			if _, writeErr := logFile.Write([]byte("warning: reviewer workspace tool output cap reached; further subprocess logs truncated\n")); writeErr != nil && err == nil {
				err = writeErr
			}
			w.stream.logCapped = true
		}
		if err != nil {
			return n, err
		}
		return len(p), nil
	})
}

func (s *subprocessStream) writeLog(p []byte) {
	if !s.HasLog() {
		return
	}
	_, _ = subprocessLogWriter{stream: s}.Write(p)
}

func (s *subprocessStream) writeCleanupWarning(err error) {
	if err == nil {
		return
	}
	s.writeLog([]byte("warning: " + err.Error() + "\n"))
}

func (s *subprocessStream) runCleanup() {
	s.Cleanup()
}

func reviewerWorkspaceLogBytes(req Request) int {
	workspace := req.ReviewerWorkspace
	if workspace == nil {
		return logBytesUnlimited
	}
	if workspace.MaxToolOutputBytes == logBytesUnlimited {
		return logBytesUnlimited
	}
	if workspace.MaxToolOutputBytes < 0 {
		return 0
	}
	return workspace.MaxToolOutputBytes
}

type subprocessEvent struct {
	sessionID        string
	structuredOutput []byte
	usage            Usage
	toolUse          bool
}

const maxToolUseScanDepth = 64

func parseSubprocessEvent(line []byte) (subprocessEvent, error) {
	var decoded any
	if err := json.Unmarshal(line, &decoded); err != nil {
		return subprocessEvent{}, fmt.Errorf("llm subprocess: malformed JSONL event: %w", err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(line, &raw); err != nil {
		return subprocessEvent{}, fmt.Errorf("llm subprocess: malformed JSONL event: %w", err)
	}
	eventType := rawString(raw, "type")
	eventName := rawString(raw, "name")
	event := subprocessEvent{
		toolUse: eventIndicatesToolUse(eventType) || eventIndicatesToolUse(eventName) || valueIndicatesToolUse(decoded),
		usage:   parseUsage(raw),
	}
	if id := rawString(raw, "session_id"); id != "" {
		event.sessionID = id
	} else if id := rawString(raw, "thread_id"); id != "" {
		event.sessionID = id
	} else if strings.Contains(strings.ToLower(eventType), "session") {
		event.sessionID = rawString(raw, "id")
	}
	if output := rawStructuredOutput(raw); len(output) > 0 {
		event.structuredOutput = output
	}
	return event, nil
}

func rawString(raw map[string]json.RawMessage, key string) string {
	value, ok := raw[key]
	if !ok {
		return ""
	}
	var out string
	if err := json.Unmarshal(value, &out); err != nil {
		return ""
	}
	return out
}

func rawStructuredOutput(raw map[string]json.RawMessage) []byte {
	if value, ok := raw["structured_output"]; ok {
		return rawJSONValue(value)
	}
	if value, ok := raw["structuredOutput"]; ok {
		return rawJSONValue(value)
	}
	if value, ok := raw["response"]; ok {
		var nested map[string]json.RawMessage
		if err := json.Unmarshal(value, &nested); err == nil {
			if output, ok := nested["structured_output"]; ok {
				return rawJSONValue(output)
			}
			if output, ok := nested["structuredOutput"]; ok {
				return rawJSONValue(output)
			}
		}
	}
	if value, ok := raw["item"]; ok {
		var nested map[string]json.RawMessage
		if err := json.Unmarshal(value, &nested); err == nil {
			if rawString(nested, "type") == "agent_message" {
				if text := rawString(nested, "text"); strings.TrimSpace(text) != "" {
					return []byte(text)
				}
			}
		}
	}
	return nil
}

func rawJSONValue(value json.RawMessage) []byte {
	var asString string
	if err := json.Unmarshal(value, &asString); err == nil {
		return []byte(asString)
	}
	if len(value) == 0 || string(value) == "null" {
		return nil
	}
	return append([]byte(nil), value...)
}

func eventIndicatesToolUse(value string) bool {
	normalized := strings.ToLower(strings.TrimSpace(value))
	return strings.Contains(normalized, "tool_use") ||
		strings.Contains(normalized, "tool_call") ||
		strings.Contains(normalized, "function_call")
}

func valueIndicatesToolUse(value any) bool {
	return valueIndicatesToolUseAtDepth(value, 0)
}

func valueIndicatesToolUseAtDepth(value any, depth int) bool {
	if depth > maxToolUseScanDepth {
		return false
	}
	switch typed := value.(type) {
	case map[string]any:
		return mapIndicatesToolUse(typed, depth)
	case []any:
		for _, item := range typed {
			if valueIndicatesToolUseAtDepth(item, depth+1) {
				return true
			}
		}
	}
	return false
}

func mapIndicatesToolUse(raw map[string]any, depth int) bool {
	for key, value := range raw {
		normalized := strings.ToLower(key)
		if normalized == "tool_use" || normalized == "tool_call" || normalized == "function_call" {
			return toolUseFieldIndicatesUse(value)
		}
		if (normalized == "type" || normalized == "name") && eventIndicatesToolUse(fmt.Sprint(value)) {
			return true
		}
		if valueIndicatesToolUseAtDepth(value, depth+1) {
			return true
		}
	}
	return false
}

func toolUseFieldIndicatesUse(value any) bool {
	switch typed := value.(type) {
	case nil:
		return false
	case bool:
		return typed
	case string:
		return strings.TrimSpace(typed) != ""
	case map[string]any:
		return len(typed) > 0
	case []any:
		return len(typed) > 0
	default:
		return false
	}
}

func parseUsage(raw map[string]json.RawMessage) Usage {
	value, ok := raw["usage"]
	if !ok {
		return Usage{}
	}
	var usageRaw map[string]json.RawMessage
	if err := json.Unmarshal(value, &usageRaw); err != nil {
		return Usage{}
	}
	return Usage{
		TokensIn:    firstRawIntPtr(usageRaw, "tokens_in", "tokensIn", "input_tokens", "inputTokens", "input", "promptTokens", "prompt_tokens"),
		TokensOut:   firstRawIntPtr(usageRaw, "tokens_out", "tokensOut", "output_tokens", "outputTokens", "output", "completionTokens", "completion_tokens"),
		CacheRead:   firstRawIntPtr(usageRaw, "cache_read", "cacheRead", "cached_input_tokens", "cachedInputTokens"),
		CacheCreate: firstRawIntPtr(usageRaw, "cache_create", "cacheCreate", "cache_write", "cacheWrite"),
		CostUSD:     rawFloatPtr(usageRaw, "cost_usd"),
		Speed:       rawString(usageRaw, "speed"),
	}
}

func rawIntPtr(raw map[string]json.RawMessage, key string) *int {
	value, ok := raw[key]
	if !ok || string(value) == "null" {
		return nil
	}
	var out int
	if err := json.Unmarshal(value, &out); err != nil {
		return nil
	}
	return &out
}

func rawFloatPtr(raw map[string]json.RawMessage, key string) *float64 {
	value, ok := raw[key]
	if !ok || string(value) == "null" {
		return nil
	}
	var out float64
	if err := json.Unmarshal(value, &out); err != nil {
		return nil
	}
	return &out
}

func mergeUsage(current Usage, next Usage) Usage {
	if next.TokensIn != nil {
		current.TokensIn = next.TokensIn
	}
	if next.TokensOut != nil {
		current.TokensOut = next.TokensOut
	}
	if next.CacheRead != nil {
		current.CacheRead = next.CacheRead
	}
	if next.CacheCreate != nil {
		current.CacheCreate = next.CacheCreate
	}
	if next.CacheCreate5m != nil {
		current.CacheCreate5m = next.CacheCreate5m
	}
	if next.CacheCreate1h != nil {
		current.CacheCreate1h = next.CacheCreate1h
	}
	if next.CostUSD != nil {
		current.CostUSD = next.CostUSD
	}
	if next.Speed == "standard" || current.Speed == "" {
		current.Speed = next.Speed
	} else if next.Speed == "fast" && current.Speed != "standard" {
		current.Speed = "fast"
	}
	return current
}

func (a *SubprocessAdapter) waitForClaudeBGResult(ctx context.Context, jobID string, scratch string) (Response, string, error) {
	resultPaths := []string{
		filepath.Join(scratch, claudeBGResultFilename),
		filepath.Join(claudeConfigDirFromEnv(a.env), "jobs", jobID, "tmp", claudeBGResultFilename),
	}
	state, err := a.waitForClaudeBGState(ctx, jobID, resultPaths)
	if errors.Is(err, errClaudeBGNotStarted) {
		return Response{}, "", err
	}
	if err != nil {
		return Response{}, extractClaudeBGSessionID(state), err
	}
	sessionID := extractClaudeBGSessionID(state)
	if sessionID == "" {
		sessionID, state = a.waitForClaudeBGSessionID(ctx, jobID, state)
	}
	// The result first, and the session id second. A job that ran to
	// completion and wrote its result is done, and re-running the whole task
	// because its state file never carried a session id would spend a second
	// model run on output already sitting on disk. An empty session id costs
	// a later resume, which callers already handle, and the foreground
	// transport takes the same position on the same condition.
	output, err := readFirstNonEmptyFile(resultPaths)
	if err == nil {
		return Response{StructuredOutput: output, Usage: claudeBGTranscriptUsage(state)}, sessionID, nil
	}
	if sessionID == "" && errors.Is(err, errClaudeMissingResultFile) {
		// Neither a result nor a session: the job left nothing behind, which
		// is the only shape here that can mean the transport never ran the
		// task. An empty result file is the other case, and falls through as
		// the model failure it is: the job ran, and running it again would
		// only repeat it.
		return Response{}, "", fmt.Errorf("%w: job completed without session id: %s", ErrClaudeBGTransport, claudeBGStateDetail(state))
	}
	return Response{}, sessionID, fmt.Errorf("llm subprocess: Claude background job: %w", err)
}

func (a *SubprocessAdapter) waitForClaudeBGState(ctx context.Context, jobID string, resultPaths []string) (map[string]any, error) {
	statePath := filepath.Join(claudeConfigDirFromEnv(a.env), "jobs", jobID, "state.json")
	lastState := map[string]any{"state": "starting", "job_id": jobID}
	startBy := time.Now().Add(a.startGrace)
	seenState := false
	ticker := time.NewTicker(claudeBGPollInterval)
	defer ticker.Stop()

	for {
		state, ok := readClaudeBGState(statePath)
		if ok {
			state["job_id"] = jobID
			lastState = state
			stateName := strings.TrimSpace(fmt.Sprint(state["state"]))
			if claudeBGIdleWithResultFile(state, resultPaths) {
				state["state"] = "done"
				state["result_file_ready_state"] = stateName
				return state, nil
			}
			if claudeBGTerminalState[stateName] {
				if stateName == "done" {
					return state, nil
				}
				detail := claudeBGStateDetail(state)
				jobErr := fmt.Errorf("%w: job %s: %s", ErrClaudeBGTransport, stateName, detail)
				return state, classifyCLIDetail(jobErr, detail)
			}
			if claudeBGNoWorker(state) && !time.Now().Before(startBy) {
				return state, fmt.Errorf("%w: %w: job %s (state %s) has no worker after %s",
					ErrClaudeBGTransport, errClaudeBGNotStarted, jobID, stateName, a.startGrace)
			}
		} else if !seenState && !time.Now().Before(startBy) {
			return lastState, fmt.Errorf("%w: %w: job %s wrote no state file within %s",
				ErrClaudeBGTransport, errClaudeBGNotStarted, jobID, a.startGrace)
		}
		seenState = seenState || ok

		select {
		case <-ctx.Done():
			lastState["state"] = "timeout"
			if detail := claudeBGStateDetail(lastState); detail != "" && detail != "no detail" {
				return lastState, fmt.Errorf("llm subprocess: Claude background job timed out: %s: %w", detail, ctx.Err())
			}
			return lastState, ctx.Err()
		case <-ticker.C:
		}
	}
}

func (a *SubprocessAdapter) waitForClaudeBGSessionID(ctx context.Context, jobID string, lastState map[string]any) (string, map[string]any) {
	statePath := filepath.Join(claudeConfigDirFromEnv(a.env), "jobs", jobID, "state.json")
	deadline := time.NewTimer(a.sessionIDGrace)
	defer deadline.Stop()
	ticker := time.NewTicker(claudeBGPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return "", lastState
		case <-deadline.C:
			return "", lastState
		case <-ticker.C:
			state, ok := readClaudeBGState(statePath)
			if !ok {
				continue
			}
			state["job_id"] = jobID
			lastState = state
			if sessionID := extractClaudeBGSessionID(state); sessionID != "" {
				return sessionID, state
			}
		}
	}
}

// claudeBGNoWorker reports whether the job matches one of the two shapes of a
// job no worker ever ran. A worker that runs a job writes its cliVersion and
// inFlight into the state, and the job service alone writes everything else,
// so both shapes have neither:
//   - the record the job was created with, updatedAt still equal to createdAt;
//   - a job whose worker died starting up and was respawned, which the service
//     moves to "running" with an empty detail. updatedAt moves here, so the
//     timestamps alone cannot show it.
//
// Anything else counts as started: a job that shows any sign of a worker is
// never cut off, at the cost of waiting out a stuck job of some other shape.
// A state without createdAt is not from the job service and never matches.
func claudeBGNoWorker(state map[string]any) bool {
	createdAt := claudeBGStateString(state, "createdAt")
	if createdAt == "" || claudeBGStateString(state, "cliVersion") != "" || claudeBGStateString(state, "inFlight") != "" {
		return false
	}
	if createdAt == claudeBGStateString(state, "updatedAt") {
		return true
	}
	return claudeBGStateString(state, "state") == "running" && claudeBGStateString(state, "detail") == ""
}

func readClaudeBGState(path string) (map[string]any, bool) {
	// #nosec G304 -- Claude bg state path is derived from adapter env and job id.
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var state map[string]any
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, false
	}
	return state, true
}

func claudeBGIdleWithResultFile(state map[string]any, resultPaths []string) bool {
	stateName := strings.TrimSpace(fmt.Sprint(state["state"]))
	if stateName != "working" {
		return false
	}
	tempo, hasTempo := state["tempo"]
	if !hasTempo || strings.TrimSpace(fmt.Sprint(tempo)) != "idle" {
		return false
	}
	if inFlight, ok := state["inFlight"].(map[string]any); ok {
		if numericStateValue(inFlight["tasks"]) != 0 || numericStateValue(inFlight["queued"]) != 0 {
			return false
		}
	}
	return anyNonEmptyFile(resultPaths)
}

func numericStateValue(value any) int {
	switch typed := value.(type) {
	case float64:
		return int(typed)
	case int:
		return typed
	case string:
		parsed, _ := strconv.Atoi(strings.TrimSpace(typed))
		return parsed
	default:
		return 0
	}
}

func anyNonEmptyFile(paths []string) bool {
	for _, path := range paths {
		info, err := os.Stat(path)
		if err == nil && !info.IsDir() && info.Size() > 0 {
			return true
		}
	}
	return false
}

// errClaudeEmptyResultFile and errClaudeMissingResultFile separate "the run
// wrote nothing usable" from "the run wrote nothing at all". Both transports
// read result files through this helper and each supplies its own prefix, so
// these describe the file and not who was reading it. Callers tell the two
// apart with errors.Is rather than by message text.
var (
	errClaudeEmptyResultFile   = errors.New("result file is empty")
	errClaudeMissingResultFile = errors.New("no result file")
)

func readFirstNonEmptyFile(paths []string) ([]byte, error) {
	for _, path := range paths {
		// #nosec G304 -- result paths are adapter-owned scratch/job tmp paths.
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if len(strings.TrimSpace(string(data))) == 0 {
			return nil, errClaudeEmptyResultFile
		}
		return data, nil
	}
	return nil, errClaudeMissingResultFile
}

func claudeBGStateDetail(state map[string]any) string {
	for _, key := range []string{"detail", "error", "message", "needs"} {
		if value := strings.TrimSpace(fmt.Sprint(state[key])); value != "" && value != "<nil>" {
			return value
		}
	}
	if output, ok := state["output"].(map[string]any); ok {
		for _, key := range []string{"error", "message"} {
			if value := strings.TrimSpace(fmt.Sprint(output[key])); value != "" && value != "<nil>" {
				return value
			}
		}
	}
	return "no detail"
}

func extractClaudeBGSessionID(state map[string]any) string {
	for _, key := range []string{"sessionId", "session_id", "resumeSessionId", "resume_session_id"} {
		if value := strings.TrimSpace(fmt.Sprint(state[key])); value != "" && value != "<nil>" {
			return value
		}
	}
	if output, ok := state["output"].(map[string]any); ok {
		for _, key := range []string{"sessionId", "session_id"} {
			if value := strings.TrimSpace(fmt.Sprint(output[key])); value != "" && value != "<nil>" {
				return value
			}
		}
	}
	return ""
}

func (a *SubprocessAdapter) cleanupClaudeBGJob(ctx context.Context, jobID string, resultErr error, workDir string) error {
	if !claudeBGJobIDRE.MatchString(jobID) {
		return fmt.Errorf("llm subprocess: invalid Claude background job id %q", jobID)
	}
	var cleanupErr error
	if resultErr != nil {
		if err := a.runClaudeBGControl(ctx, workDir, "stop", jobID); err != nil {
			cleanupErr = errors.Join(cleanupErr, err)
		}
	}
	if err := a.runClaudeBGControl(ctx, workDir, "rm", jobID); err != nil {
		cleanupErr = errors.Join(cleanupErr, err)
	}
	if err := a.gcClaudeBGJobs(ctx, workDir); err != nil {
		cleanupErr = errors.Join(cleanupErr, err)
	}
	return cleanupErr
}

func (a *SubprocessAdapter) runClaudeBGControl(ctx context.Context, workDir string, verb string, jobID string) error {
	stdout, stderr, err := a.runClaudeBGCommand(ctx, workDir, verb, jobID)
	if err != nil {
		detail := strings.TrimSpace(string(stderr))
		if detail == "" {
			detail = strings.TrimSpace(string(stdout))
		}
		if detail != "" {
			return fmt.Errorf("llm subprocess: Claude bg cleanup %s failed: %w: %s", verb, err, detail)
		}
		return fmt.Errorf("llm subprocess: Claude bg cleanup %s failed: %w", verb, err)
	}
	return nil
}

func (a *SubprocessAdapter) runClaudeBGCommand(ctx context.Context, workDir string, args ...string) ([]byte, []byte, error) {
	cmdCtx, cancel := context.WithTimeout(ctx, claudeBGControlTimeout)
	defer cancel()
	execArgs := append(append([]string(nil), a.commandArgsPrefix...), args...)
	// #nosec G204 -- control verbs target the adapter-owned Claude CLI binary and validated job id.
	cmd := exec.CommandContext(cmdCtx, a.command, execArgs...)
	cmd.Dir = workDir
	if len(a.env) > 0 {
		cmd.Env = append(os.Environ(), a.env...)
	}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

func (a *SubprocessAdapter) gcClaudeBGJobs(ctx context.Context, workDir string) error {
	jobsDir := filepath.Join(claudeConfigDirFromEnv(a.env), "jobs")
	entries, err := os.ReadDir(jobsDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("llm subprocess: Claude bg stale-job scan failed: %w", err)
	}
	if len(entries) == 0 {
		return nil
	}
	now := time.Now()
	staleJobIDs := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		jobID := strings.TrimSpace(entry.Name())
		if !claudeBGJobIDRE.MatchString(jobID) {
			continue
		}
		statePath := filepath.Join(jobsDir, jobID, "state.json")
		stateInfo, err := os.Stat(statePath)
		if err != nil || stateInfo.IsDir() || now.Sub(stateInfo.ModTime()) < claudeBGStaleJobAge {
			continue
		}
		staleJobIDs = append(staleJobIDs, jobID)
	}
	if len(staleJobIDs) == 0 {
		return nil
	}
	activeJobs, err := a.listActiveClaudeBGJobs(ctx, workDir)
	if err != nil {
		// Fail closed when the active job set is unavailable so stale GC cannot
		// remove a job that might still be running.
		return err
	}
	var cleanupErr error
	for _, jobID := range staleJobIDs {
		if activeJobs[jobID] {
			continue
		}
		jobDir := filepath.Join(jobsDir, jobID)
		statePath := filepath.Join(jobDir, "state.json")
		state, ok := readClaudeBGState(statePath)
		if !ok || !claudeBGOwnsJob(state, workDir) {
			continue
		}
		if err := a.removeStaleClaudeBGJobDir(ctx, workDir, jobID, jobDir); err != nil {
			cleanupErr = errors.Join(cleanupErr, err)
		}
	}
	return cleanupErr
}

func (a *SubprocessAdapter) removeStaleClaudeBGJobDir(ctx context.Context, workDir string, jobID string, jobDir string) error {
	if err := a.runClaudeBGControl(ctx, workDir, "rm", jobID); err != nil {
		if removeErr := os.RemoveAll(jobDir); removeErr != nil {
			return fmt.Errorf("llm subprocess: Claude bg stale metadata cleanup failed for %s: %w", jobID, errors.Join(err, removeErr))
		}
	}
	return nil
}

func (a *SubprocessAdapter) listActiveClaudeBGJobs(ctx context.Context, workDir string) (map[string]bool, error) {
	stdout, stderr, err := a.runClaudeBGCommand(ctx, workDir, "agents", "--json")
	if err != nil {
		detail := strings.TrimSpace(string(stderr))
		if detail == "" {
			detail = strings.TrimSpace(string(stdout))
		}
		if detail != "" {
			return nil, fmt.Errorf("llm subprocess: Claude bg active-agent discovery failed: %w: %s", err, detail)
		}
		return nil, fmt.Errorf("llm subprocess: Claude bg active-agent discovery failed: %w", err)
	}
	activeJobs, err := parseClaudeBGActiveJobs(stdout)
	if err != nil {
		return nil, fmt.Errorf("llm subprocess: Claude bg active-agent discovery failed: %w", err)
	}
	return activeJobs, nil
}

func parseClaudeBGActiveJobs(data []byte) (map[string]bool, error) {
	var jsonRoot any
	if err := json.Unmarshal(data, &jsonRoot); err != nil {
		return nil, fmt.Errorf("malformed JSON: %w", err)
	}
	activeJobs := map[string]bool{}
	collectClaudeBGActiveJobs(jsonRoot, 0, activeJobs)
	if len(activeJobs) == 0 && claudeBGJSONShapeNonEmpty(jsonRoot) && !isClaudeSessionListing(jsonRoot) {
		return nil, errors.New("unrecognized non-empty JSON shape")
	}
	return activeJobs, nil
}

// isClaudeSessionListing reports whether value is the session listing
// `claude agents --json` prints: an array of session objects, each carrying a
// sessionId. Only background sessions carry a job id, so a listing of
// interactive sessions alone is a recognized shape with no active jobs.
func isClaudeSessionListing(value any) bool {
	sessions, ok := value.([]any)
	if !ok || len(sessions) == 0 {
		return false
	}
	for _, session := range sessions {
		fields, ok := session.(map[string]any)
		if !ok || claudeBGStateString(fields, "sessionId") == "" {
			return false
		}
	}
	return true
}

func collectClaudeBGActiveJobs(value any, depth int, activeJobs map[string]bool) {
	if depth > claudeBGInspectMaxDepth {
		return
	}
	switch typed := value.(type) {
	case []any:
		for _, item := range typed {
			collectClaudeBGActiveJobs(item, depth+1, activeJobs)
		}
	case map[string]any:
		if jobID := claudeBGStateString(typed, "id", "jobId", "job_id"); jobID != "" && claudeBGJobIDRE.MatchString(jobID) {
			activeJobs[jobID] = true
		}
		for _, nested := range typed {
			collectClaudeBGActiveJobs(nested, depth+1, activeJobs)
		}
	}
}

func claudeBGJSONShapeNonEmpty(value any) bool {
	switch typed := value.(type) {
	case []any:
		return len(typed) > 0
	case map[string]any:
		return len(typed) > 0
	default:
		return claudeBGSprintedValue(typed) != ""
	}
}

func claudeBGOwnsJob(state map[string]any, workDir string) bool {
	if cwd := claudeBGStateString(state, "cwd"); cwd != "" && sameCleanPath(cwd, workDir) {
		return true
	}
	if claudeBGIntentOwnsJob(state["intent"]) {
		return true
	}
	if claudeBGRespawnFlagsOwnJob(state["respawnFlags"]) {
		return true
	}
	return false
}

func claudeBGIntentOwnsJob(value any) bool {
	for _, candidate := range flattenStateStrings(value, 0) {
		if strings.Contains(candidate, claudeBGPromptFilename) || strings.Contains(candidate, claudeBGResultFilename) || strings.Contains(candidate, "codereview-llm-") {
			return true
		}
	}
	return false
}

func claudeBGRespawnFlagsOwnJob(value any) bool {
	tokens := flattenCommandTokens(value)
	for i := 0; i < len(tokens); i++ {
		token := tokens[i]
		// #nosec G101 -- this compares a known CLI flag name, not a secret token.
		if token == "--add-dir" && i+1 < len(tokens) && isCodereviewScratchDir(tokens[i+1]) {
			return true
		}
		if addDirPath, ok := strings.CutPrefix(token, "--add-dir="); ok && isCodereviewScratchDir(addDirPath) {
			return true
		}
	}
	return false
}

func flattenStateStrings(value any, depth int) []string {
	if depth > claudeBGInspectMaxDepth {
		return nil
	}
	switch typed := value.(type) {
	case string:
		if strings.TrimSpace(typed) == "" {
			return nil
		}
		return []string{typed}
	case []string:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			out = append(out, flattenStateStrings(item, depth+1)...)
		}
		return out
	case []any:
		var out []string
		for _, item := range typed {
			out = append(out, flattenStateStrings(item, depth+1)...)
		}
		return out
	case map[string]any:
		var out []string
		for _, item := range typed {
			out = append(out, flattenStateStrings(item, depth+1)...)
		}
		return out
	default:
		return nil
	}
}

func flattenCommandTokens(value any) []string {
	stringsOnly := flattenStateStrings(value, 0)
	tokens := make([]string, 0, len(stringsOnly))
	for _, item := range stringsOnly {
		tokens = append(tokens, strings.Fields(item)...)
	}
	return tokens
}

func isCodereviewScratchDir(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	return strings.HasPrefix(filepath.Base(filepath.Clean(path)), "codereview-llm-")
}

func claudeBGStateString(state map[string]any, keys ...string) string {
	for _, key := range keys {
		if value := claudeBGSprintedValue(state[key]); value != "" {
			return value
		}
	}
	return ""
}

func claudeBGSprintedValue(value any) string {
	stringValue := strings.TrimSpace(fmt.Sprint(value))
	if stringValue == "" || stringValue == "<nil>" {
		return ""
	}
	return stringValue
}

func writeClaudeBGPromptFile(prompt string, scratch string, workspace *ReviewerWorkspaceRequest) error {
	promptPath := filepath.Join(scratch, claudeBGPromptFilename)
	resultPath := filepath.Join(scratch, claudeBGResultFilename)
	if workspace != nil {
		prompt = claudeReviewerWorkspaceNote(workspace.RepoDir) + "\n\n" + prompt
	}
	if err := os.WriteFile(promptPath, []byte(wrapClaudeBGPrompt(prompt, resultPath)), 0o600); err != nil {
		return fmt.Errorf("llm subprocess: writing Claude bg prompt file: %w", err)
	}
	return nil
}

func claudeReviewerWorkspaceNote(repoDir string) string {
	return fmt.Sprintf("The pull request checkout is at %s. Repository-relative paths in these instructions are relative to it. Your shell does not start there: run commands with `cd %q && ...` or `git -C %q`.", repoDir, repoDir, repoDir)
}

func claudeBGPositionalPrompt(scratch string) string {
	promptPath := filepath.Join(scratch, claudeBGPromptFilename)
	resultPath := filepath.Join(scratch, claudeBGResultFilename)
	return fmt.Sprintf("Read %s and follow its instructions exactly. Use the Write tool to write the final structured result to %s. Do not answer in chat.", promptPath, resultPath)
}

func wrapClaudeBGPrompt(prompt string, resultPath string) string {
	return strings.TrimSpace(prompt) + "\n\n" + strings.TrimSpace(fmt.Sprintf(`codereview-cli completion contract:
- When the review is complete, use the Write tool to write the final structured JSON result to this exact file path: %s
- The file contents must be only the final JSON value requested by the review instructions.
- Do not wrap the JSON in markdown fences.
- Do not write any explanatory text before or after the JSON in that file.`, resultPath)) + "\n"
}

func extractClaudeBGJobID(output string) string {
	for _, re := range []*regexp.Regexp{claudeBGJobIDDirectRE, claudeBGJobIDAttachRE} {
		match := re.FindStringSubmatch(output)
		if len(match) == 2 && claudeBGJobIDRE.MatchString(match[1]) {
			return match[1]
		}
	}
	return ""
}

func claudeConfigDirFromEnv(env []string) string {
	for i := len(env) - 1; i >= 0; i-- {
		if strings.HasPrefix(env[i], "CLAUDE_CONFIG_DIR=") {
			if value := strings.TrimSpace(strings.TrimPrefix(env[i], "CLAUDE_CONFIG_DIR=")); value != "" {
				return value
			}
		}
	}
	if value := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); value != "" {
		return value
	}
	if home := strings.TrimSpace(os.Getenv("HOME")); home != "" {
		return filepath.Join(home, ".claude")
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		return filepath.Join(home, ".claude")
	}
	return ".claude"
}

func claudeBGWorkingDir(env []string) (string, error) {
	if value := envValue(env, "CR_CLAUDE_BG_WORK_DIR"); value != "" {
		return ensureClaudeBGWorkingDir(value)
	}
	if value := strings.TrimSpace(os.Getenv("CR_CLAUDE_BG_WORK_DIR")); value != "" {
		return ensureClaudeBGWorkingDir(value)
	}
	base, err := claudeBGUserCacheDir()
	if err != nil || strings.TrimSpace(base) == "" {
		base = os.TempDir()
	}
	return ensureClaudeBGWorkingDir(filepath.Join(base, "codereview-cli", "claude-bg-workdir"))
}

func ensureClaudeBGWorkingDir(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(abs, 0o700); err != nil { // #nosec G703 -- path is an intentional user-configured private cache directory.
		return "", err
	}
	return abs, nil
}

func envValue(env []string, key string) string {
	prefix := key + "="
	for i := len(env) - 1; i >= 0; i-- {
		if strings.HasPrefix(env[i], prefix) {
			return strings.TrimSpace(strings.TrimPrefix(env[i], prefix))
		}
	}
	return ""
}

func sameCleanPath(left string, right string) bool {
	leftAbs, leftErr := filepath.Abs(left)
	rightAbs, rightErr := filepath.Abs(right)
	if leftErr == nil {
		left = leftAbs
	}
	if rightErr == nil {
		right = rightAbs
	}
	return filepath.Clean(left) == filepath.Clean(right)
}

func validateAllowedFlags(adapterName string, args []string, allowed map[string]bool) error {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "-") {
			continue
		}
		flag := arg
		inlineValue := false
		if name, _, ok := strings.Cut(arg, "="); ok {
			flag = name
			inlineValue = true
		}
		hasValue, ok := allowed[flag]
		if !ok {
			return fmt.Errorf("%w: unexpected %s flag %s", ErrUnsafeSubprocessConfig, adapterName, arg)
		}
		if inlineValue {
			if !hasValue {
				return fmt.Errorf("%w: %s flag %s does not accept a value", ErrUnsafeSubprocessConfig, adapterName, flag)
			}
			continue
		}
		if hasValue {
			i++
		}
	}
	return nil
}

func containsFlag(args []string, flag string) bool {
	for _, arg := range args {
		if arg == flag {
			return true
		}
	}
	return false
}

func flagValue(args []string, flag string) string {
	value, _ := flagValueOK(args, flag)
	return value
}

func flagValues(args []string, flag string) []string {
	var values []string
	for i, arg := range args {
		if arg == flag && i+1 < len(args) {
			values = append(values, args[i+1])
			continue
		}
		if value, ok := strings.CutPrefix(arg, flag+"="); ok {
			values = append(values, value)
		}
	}
	return values
}

func flagValueOK(args []string, flag string) (string, bool) {
	for i, arg := range args {
		if arg == flag && i+1 < len(args) {
			return args[i+1], true
		}
		if value, ok := strings.CutPrefix(arg, flag+"="); ok {
			return value, true
		}
	}
	return "", false
}

func argsBeforePrompt(args []string) []string {
	for i, arg := range args {
		if arg == "--" {
			return args[:i]
		}
	}
	return args
}

func validateScratchDir(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		return "", err
	}
	if len(entries) != 0 {
		return "", fmt.Errorf("%w: scratch dir is not empty", ErrUnsafeSubprocessConfig)
	}
	return abs, nil
}

func defaultScratchDir() (string, func() error, error) {
	dir, err := os.MkdirTemp("", "codereview-llm-*")
	if err != nil {
		return "", nil, err
	}
	return dir, func() error { return os.RemoveAll(dir) }, nil
}
