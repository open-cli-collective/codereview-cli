// Package llm defines provider-neutral LLM adapter contracts and structured
// output validation for review planning.
package llm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

const maxValidationErrorSummaryLen = 500

var validationQuotedValueRE = regexp.MustCompile(`"([^"\\]|\\.)*"`)
var validationUnknownFieldRE = regexp.MustCompile(`json: unknown field "([^"\\]+)"`)

// ErrStructuredOutputInvalidAfterRetry marks a structured-output request whose
// initial response and single validation retry both failed decoding.
var ErrStructuredOutputInvalidAfterRetry = errors.New("structured output invalid after retry")

// Adapter is the provider-neutral LLM boundary.
type Adapter interface {
	Name() string
	SupportsResume() bool
	SupportsCacheAccounting() bool
	SupportsCostReporting() bool
	Quota(context.Context) (Quota, bool, error)
	Start(context.Context, Request) (Stream, error)
	Resume(context.Context, string, Request) (Stream, error)
}

// ReviewerWorkspaceMode identifies how an adapter can use a prepared reviewer
// workspace.
type ReviewerWorkspaceMode string

// Diff tool evidence terminal states.
const (
	// ReviewerWorkspaceNone means the adapter cannot inspect a caller-provided workspace.
	ReviewerWorkspaceNone ReviewerWorkspaceMode = "none"
	// ReviewerWorkspacePermissionBounded means the adapter can inspect a workspace
	// through adapter/tool permissions.
	ReviewerWorkspacePermissionBounded ReviewerWorkspaceMode = "permission_bounded"
	// ReviewerWorkspaceWrite means the adapter can run against a writable
	// disposable workspace.
	ReviewerWorkspaceWrite ReviewerWorkspaceMode = "workspace_write"
)

// ReviewerWorkspaceCapable reports the adapter's reviewer workspace support.
type ReviewerWorkspaceCapable interface {
	ReviewerWorkspaceMode() ReviewerWorkspaceMode
}

// ReviewerWorkspaceRequest describes the disposable workspace for one reviewer
// task. RepoDir is the reviewer-visible working tree root and ScratchDir owns
// per-invocation writable directories. Env is appended before invocation-owned
// toolchain paths are applied.
type ReviewerWorkspaceRequest struct {
	RepoDir               string
	ScratchDir            string
	DiffPath              string
	SymlinkMetadataPath   string
	SymlinkMetadataDigest string
	BaseSHA               string
	HeadSHA               string
	Env                   []string
	AllowedFiles          []string
	AddedPatchBlobs       map[string]string
	MaxToolOutputBytes    int
	// NoNetwork asks the adapter to deny reviewer tools that reach the network
	// (git hosts, web fetch, web search), so a reviewer cannot look up live PR
	// state such as discussion. It narrows the tool surface; it is not a sandbox.
	NoNetwork bool
}

// ErrReviewerWorkspaceUnsupported reports that an adapter cannot use a prepared
// reviewer workspace.
var ErrReviewerWorkspaceUnsupported = errors.New("llm adapter: missing reviewer workspace capability")

// AdapterReviewerWorkspaceMode returns the adapter's reviewer workspace mode.
func AdapterReviewerWorkspaceMode(adapter Adapter) ReviewerWorkspaceMode {
	capable, ok := adapter.(ReviewerWorkspaceCapable)
	if ok {
		switch level := capable.ReviewerWorkspaceMode(); level {
		case ReviewerWorkspacePermissionBounded, ReviewerWorkspaceWrite:
			return level
		case ReviewerWorkspaceNone:
			return ReviewerWorkspaceNone
		default:
			return ReviewerWorkspaceNone
		}
	}
	return ReviewerWorkspaceNone
}

// SupportsReviewerWorkspace reports whether adapter can use a prepared reviewer
// workspace.
func SupportsReviewerWorkspace(adapter Adapter) bool {
	return AdapterReviewerWorkspaceMode(adapter) != ReviewerWorkspaceNone
}

// RequireReviewerWorkspace returns a stable error when adapter cannot inspect a
// prepared reviewer workspace.
func RequireReviewerWorkspace(adapter Adapter) error {
	if SupportsReviewerWorkspace(adapter) {
		return nil
	}
	name := "<nil>"
	if adapter != nil {
		name = adapter.Name()
	}
	return fmt.Errorf("%w: %s", ErrReviewerWorkspaceUnsupported, name)
}

// Request describes one LLM invocation.
type Request struct {
	Model   string
	Effort  string
	Prompt  string
	LogPath string
	Fast    bool

	DurableSession              bool
	ReviewerWorkspace           *ReviewerWorkspaceRequest
	FreshValidationRetrySession bool
	OnValidationRetry           func(*Request) error
}

// Stream is a started LLM request.
type Stream interface {
	SessionID() string
	Wait(context.Context) (Response, error)
}

// Response is the completed LLM result.
type Response struct {
	StructuredOutput     []byte
	Usage                Usage
	DurationMS           int64
	ReviewerToolEvidence *ReviewerToolEvidence
	RequestCostEvidence  *RequestCostEvidence
}

// DiffToolStatus records the terminal state of the required reviewer diff tool.
type DiffToolStatus string

const (
	// DiffToolStatusNotInvoked means the reviewer never invoked cr_diff.
	DiffToolStatusNotInvoked DiffToolStatus = "not_invoked"
	// DiffToolStatusIncomplete means the reviewer started but did not complete cr_diff.
	DiffToolStatusIncomplete DiffToolStatus = "incomplete"
	// DiffToolStatusSucceeded means the reviewer completed cr_diff without failure.
	DiffToolStatusSucceeded DiffToolStatus = "succeeded"
	// DiffToolStatusFailed means the reviewer observed a cr_diff failure.
	DiffToolStatusFailed DiffToolStatus = "failed"
)

// ReviewerToolEvidence records bounded, machine-significant reviewer tool state.
// It is absent when the adapter does not provide reviewer tool evidence.
type ReviewerToolEvidence struct {
	DiffStatus     DiffToolStatus     `json:"diff_status"`
	DiffDiagnostic string             `json:"diff_diagnostic,omitempty"`
	Trace          *ReviewerToolTrace `json:"trace,omitempty"`
}

// Usage records nullable usage metrics.
type Usage struct {
	TokensIn      *int
	TokensOut     *int
	CacheRead     *int
	CacheCreate   *int
	CacheCreate5m *int
	CacheCreate1h *int
	CostUSD       *float64
	Speed         string
}

// Quota records adapter quota state. A value of -1 means unknown.
type Quota struct {
	BlockRemainingPct  float64
	WeeklyRemainingPct float64
}

// Decoder validates and maps structured output bytes.
type Decoder[T any] func([]byte) (T, error)

// StructuredResult contains the validated structured value and adapter metadata.
type StructuredResult[T any] struct {
	Value              T
	Response           Response
	SessionID          string
	ValidationAttempts []StructuredValidationAttempt
	AcceptedOutput     []byte
}

// StructuredValidationAttempt records one failed schema-validation attempt.
type StructuredValidationAttempt struct {
	Label       string
	SessionID   string
	Response    Response
	DecodeError error
}

// StructuredValidationError carries both invalid structured-output attempts
// when the validation correction retry also fails.
type StructuredValidationError struct {
	Attempts []StructuredValidationAttempt
}

func (e *StructuredValidationError) Error() string {
	first, second := "unknown", "unknown"
	if len(e.Attempts) > 0 && e.Attempts[0].DecodeError != nil {
		first = e.Attempts[0].DecodeError.Error()
	}
	if len(e.Attempts) > 1 && e.Attempts[1].DecodeError != nil {
		second = e.Attempts[1].DecodeError.Error()
	}
	return fmt.Sprintf("%s: first: %s; second: %s", ErrStructuredOutputInvalidAfterRetry, first, second)
}

// Is matches ErrStructuredOutputInvalidAfterRetry for errors.Is callers.
func (e *StructuredValidationError) Is(target error) bool {
	return target == ErrStructuredOutputInvalidAfterRetry
}

// RunStructuredWithSessionResume runs a structured request, starting from an
// existing provider session ID when provided. A resume whose provider
// conversation no longer exists is retried once as a fresh conversation
// instead of failing; callers that store the session for later reuse must
// persist the returned SessionID, which replaces a dangling stored one.
func RunStructuredWithSessionResume[T any](ctx context.Context, adapter Adapter, resumeSessionID string, req Request, decode Decoder[T]) (result StructuredResult[T], resultErr error) {
	collector := newRequestCostCollector(adapter)
	defer func() {
		result.Response = cloneResponse(result.Response)
		result.Response.RequestCostEvidence = collector.snapshot()
		// Validation error payload and returned snapshots must not share mutable
		// response evidence with each other or with the adapter.
		var copied []StructuredValidationAttempt
		if result.ValidationAttempts != nil {
			copied = make([]StructuredValidationAttempt, len(result.ValidationAttempts))
		}
		for i, attempt := range result.ValidationAttempts {
			attempt.Response = cloneResponse(attempt.Response)
			copied[i] = attempt
		}
		result.ValidationAttempts = copied
	}()
	var zero T
	sessionID, response, err := runOnceWithSession(ctx, adapter, resumeSessionID, req, collector, "initial")
	if err != nil {
		return StructuredResult[T]{Response: response, SessionID: sessionID}, err
	}
	value, acceptedOutput, decodeErr := decodeStructuredAccepted(decode, response.StructuredOutput)
	if decodeErr == nil {
		return StructuredResult[T]{Value: value, Response: response, SessionID: sessionID, AcceptedOutput: acceptedOutput}, nil
	}
	attempts := []StructuredValidationAttempt{{
		Label:       "initial",
		SessionID:   sessionID,
		Response:    cloneResponse(response),
		DecodeError: decodeErr,
	}}

	retryReq := req
	if retryReq.OnValidationRetry != nil {
		if err := retryReq.OnValidationRetry(&retryReq); err != nil {
			return StructuredResult[T]{Response: response, SessionID: sessionID, ValidationAttempts: attempts}, err
		}
	}
	retryReq.Prompt = retryPrompt(req.Prompt, decodeErr)
	retryResumeSessionID := ""
	if !retryReq.FreshValidationRetrySession {
		retryResumeSessionID = sessionID
	}
	if strings.TrimSpace(retryResumeSessionID) == "" && !retryReq.FreshValidationRetrySession {
		retryResumeSessionID = resumeSessionID
	}
	retrySessionID, retryResponse, err := runOnceWithSession(ctx, adapter, retryResumeSessionID, retryReq, collector, "correction")
	if err != nil {
		return StructuredResult[T]{Response: retryResponse, SessionID: retrySessionID, ValidationAttempts: attempts}, err
	}
	retryValue, retryAcceptedOutput, retryErr := decodeStructuredAccepted(decode, retryResponse.StructuredOutput)
	if retryErr != nil {
		attempts = append(attempts, StructuredValidationAttempt{
			Label:       "retry",
			SessionID:   retrySessionID,
			Response:    cloneResponse(retryResponse),
			DecodeError: retryErr,
		})
		return StructuredResult[T]{Value: zero, Response: retryResponse, SessionID: retrySessionID, ValidationAttempts: attempts}, &StructuredValidationError{Attempts: attempts}
	}
	return StructuredResult[T]{Value: retryValue, Response: retryResponse, SessionID: retrySessionID, ValidationAttempts: attempts, AcceptedOutput: retryAcceptedOutput}, nil
}

// decodeStructuredAccepted strict-decodes data, then on failure decodes each
// balanced top-level JSON object found in the surrounding prose with the same
// schema decoder. Exactly one candidate passing the schema is accepted; zero or
// several keep the strict error, except a lone failing candidate reports its
// own schema error because that describes the real violation.
func decodeStructuredAccepted[T any](decode Decoder[T], data []byte) (T, []byte, error) {
	value, err := decode(data)
	if err == nil {
		return value, data, nil
	}
	var zero T
	candidates := extractJSONObjects(data)
	if len(candidates) == 0 || (len(candidates) == 1 && bytes.Equal(candidates[0], data)) {
		return zero, nil, err
	}
	var (
		accepted       T
		acceptedOutput []byte
		candidateErr   error
		passed         int
	)
	for _, candidate := range candidates {
		candidateValue, decodeErr := decode(candidate)
		if decodeErr != nil {
			candidateErr = decodeErr
			continue
		}
		accepted, acceptedOutput = candidateValue, candidate
		passed++
	}
	switch {
	case passed == 1:
		return accepted, acceptedOutput, nil
	case len(candidates) == 1:
		return zero, nil, candidateErr
	default:
		return zero, nil, err
	}
}

// runOnceWithSession runs a single attempt and retries transient provider
// failures with bounded jittered exponential backoff. A non-transient error, a
// canceled context, or exhausting the retry budget returns the last error
// (still wrapping ErrTransient when applicable, so a give-up remains
// classifiable). Decode-validation retries are handled one layer up.
//
// A resume whose conversation no longer exists is retried once without it. That
// case is not a provider failure and no amount of retrying the same call fixes
// it, but starting a new conversation always can: reuse saves cost and carries
// prior context, neither of which the review depends on. Without the fallback a
// dangling session ID fails the task outright, and a whole round of reviewers
// can fail before doing any work while still reporting zero findings.
func runOnceWithSession(ctx context.Context, adapter Adapter, resumeSessionID string, req Request, collector *requestCostCollector, phase string) (string, Response, error) {
	var adapterAttempt uint32
	sessionDropped := false
	for attempt := 0; ; attempt++ {
		if adapterAttempt < ^uint32(0) {
			adapterAttempt++
		}
		sid, resp, err := runOnceAttempt(ctx, adapter, resumeSessionID, req)
		collector.observe(resp, phase, adapterAttempt)
		if err == nil {
			return sid, resp, nil
		}
		if !sessionDropped && strings.TrimSpace(resumeSessionID) != "" &&
			errors.Is(err, ErrMissingProviderSession) && ctx.Err() == nil {
			sessionDropped = true
			resumeSessionID = ""
			// The dropped resume is not a provider failure, so it must not
			// spend the transient budget: -1 leaves attempt at 0 after the
			// loop's increment.
			attempt = -1
			continue
		}
		if attempt >= activeRetryPolicy.MaxRetries || !errors.Is(err, ErrTransient) || ctx.Err() != nil {
			return sid, resp, err
		}
		if waitErr := sleepBackoff(ctx, activeRetryPolicy, attempt); waitErr != nil {
			return sid, resp, err
		}
	}
}

func runOnceAttempt(ctx context.Context, adapter Adapter, resumeSessionID string, req Request) (string, Response, error) {
	var (
		stream Stream
		err    error
	)
	if req.ReviewerWorkspace != nil {
		if err := RequireReviewerWorkspace(adapter); err != nil {
			return "", nonDispatchedCostResponse(adapter, req), err
		}
	}
	resuming := strings.TrimSpace(resumeSessionID) != "" && adapter.SupportsResume()
	if resuming {
		stream, err = adapter.Resume(ctx, resumeSessionID, req)
	} else {
		stream, err = adapter.Start(ctx, req)
	}
	if err != nil {
		if stream == nil && !resuming {
			return "", nonDispatchedCostResponse(adapter, req), err
		}
		return "", Response{}, err
	}
	response, err := stream.Wait(ctx)
	return stream.SessionID(), response, err
}

func cloneResponse(response Response) Response {
	response.StructuredOutput = append([]byte(nil), response.StructuredOutput...)
	response.Usage.TokensIn = costCopy(response.Usage.TokensIn)
	response.Usage.TokensOut = costCopy(response.Usage.TokensOut)
	response.Usage.CacheRead = costCopy(response.Usage.CacheRead)
	response.Usage.CacheCreate = costCopy(response.Usage.CacheCreate)
	response.Usage.CacheCreate5m = costCopy(response.Usage.CacheCreate5m)
	response.Usage.CacheCreate1h = costCopy(response.Usage.CacheCreate1h)
	response.Usage.CostUSD = costCopy(response.Usage.CostUSD)
	response.ReviewerToolEvidence = CloneReviewerToolEvidence(response.ReviewerToolEvidence)
	response.RequestCostEvidence = CloneRequestCostEvidence(response.RequestCostEvidence)
	return response
}

func retryPrompt(prompt string, err error) string {
	return prompt + "\n\nThe previous structured output failed validation: " + validationErrorSummary(err) + "\nReturn corrected JSON only. Do not wrap the JSON in markdown fences, add prose, or include any leading or trailing text."
}

func validationErrorSummary(err error) string {
	summary := strings.Join(strings.Fields(strings.TrimSpace(err.Error())), " ")
	unknownField := safeUnknownFieldName(summary)
	summary = validationQuotedValueRE.ReplaceAllString(summary, `"<value>"`)
	if unknownField != "" {
		summary = strings.Replace(summary, `json: unknown field "<value>"`, fmt.Sprintf(`json: unknown field %q`, unknownField), 1)
	}
	return truncateRunes(summary, maxValidationErrorSummaryLen)
}

func safeUnknownFieldName(summary string) string {
	matches := validationUnknownFieldRE.FindStringSubmatch(summary)
	if len(matches) != 2 || !safeJSONFieldName(matches[1]) {
		return ""
	}
	return matches[1]
}

func safeJSONFieldName(value string) bool {
	if value == "" || len(value) > 64 {
		return false
	}
	for _, ch := range value {
		if (ch >= 'a' && ch <= 'z') ||
			(ch >= 'A' && ch <= 'Z') ||
			(ch >= '0' && ch <= '9') ||
			ch == '_' || ch == '-' {
			continue
		}
		return false
	}
	return true
}

func truncateRunes(value string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(value) <= maxRunes {
		return value
	}
	runes := []rune(value)
	return string(runes[:maxRunes]) + "..."
}
