// Package reviewplan builds the pure PR review action plan.
package reviewplan

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/open-cli-collective/codereview-cli/internal/plannedactions"
	"github.com/open-cli-collective/codereview-cli/internal/prref"
	"github.com/open-cli-collective/codereview-cli/internal/review"
)

const (
	defaultMaxInlineComments = 100
	inlineFooter             = "*Reply inline to this comment.*"
	fileLevelFallbackPrefix  = "_File-level note:_ "
	markerPrefix             = "<!-- codereview:"
	htmlCommentClose         = "-->"
	escapedMarkerPrefix      = "&lt;!-- codereview:"
)

// PostMode controls whether planned actions are postable or inspect-only.
type PostMode string

// PostMode values.
const (
	PostModeLive   PostMode = "live"
	PostModeDryRun PostMode = "dry_run"
)

// Valid reports whether m is a known post mode.
func (m PostMode) Valid() bool {
	switch m {
	case PostModeLive, PostModeDryRun:
		return true
	default:
		return false
	}
}

// Outcome is the planner-local review outcome.
type Outcome string

// Outcome values.
const (
	OutcomeApproved        Outcome = "approved"
	OutcomeComment         Outcome = "comment"
	OutcomeRequestChanges  Outcome = "request_changes"
	OutcomeNothingToReview Outcome = "nothing_to_review"
)

// Valid reports whether o is a known planner outcome.
func (o Outcome) Valid() bool {
	switch o {
	case OutcomeApproved, OutcomeComment, OutcomeRequestChanges, OutcomeNothingToReview:
		return true
	default:
		return false
	}
}

// ActionKind is an alias for the canonical planned action kind.
type ActionKind = plannedactions.ActionKind

// Action kind values.
const (
	ActionKindInlineComment = plannedactions.ActionKindInlineComment
	ActionKindThreadReply   = plannedactions.ActionKindThreadReply
	ActionKindResolveThread = plannedactions.ActionKindResolveThread
	ActionKindRollupComment = plannedactions.ActionKindRollupComment
	ActionKindSubmitReview  = plannedactions.ActionKindSubmitReview
)

// ActionStatus is an alias for the canonical planned action status.
type ActionStatus = plannedactions.ActionStatus

// Action status values.
const (
	ActionStatusPending     = plannedactions.ActionStatusPending
	ActionStatusPlannedOnly = plannedactions.ActionStatusPlannedOnly
)

// ProviderCaps contains host capabilities that affect planning choices.
type ProviderCaps struct {
	NativeFileLevelComments bool
	ThreadResolution        bool
}

// EventOptions controls default review-event mapping.
type EventOptions struct {
	MajorEventRequestsChanges bool
	PostingIdentityIsPRAuthor bool
	AllowSelfApprove          bool
}

// ActionIDGenerator allocates a deterministic action id for an action kind.
type ActionIDGenerator func(ActionKind) (string, error)

// ExistingThread is a review thread this identity already opened on the PR.
//
// Only threads this identity authored are carried: a human quoting the same
// code is not this review repeating itself, and must not suppress a finding.
type ExistingThread struct {
	// Path is the file the thread is anchored to.
	Path string
	// Body is the thread's opening comment, as it was posted, including the
	// decorations Build added to it.
	Body string
}

// Request is the pure input to Build.
type Request struct {
	PostMode  PostMode
	Preflight bool

	ProviderCaps ProviderCaps
	Diff         Diff

	Findings      []review.Finding
	Rollup        review.Rollup
	ThreadActions []review.ThreadAction
	// ThreadResponses are lifecycle-domain replies/resolutions for existing
	// inline discussion threads.
	ThreadResponses []review.ThreadResponseAction
	// ExistingThreads are the review threads already on the PR that this
	// identity authored. A finding repeating one of them is demoted to the
	// rollup rather than posted again.
	ExistingThreads []ExistingThread
	// AwaitingThreads are open finding threads this identity authored where
	// a human replied and this identity answered last without resolving.
	// Nothing re-analyzes such a thread until a human replies again, so an
	// approving review closes it.
	AwaitingThreads []AwaitingThread
	EventOptions    EventOptions

	NoDiff                        bool
	RepoGuidanceUnavailable       bool
	RepoGuidanceUnavailableReason string
	Profile                       string
	PostingIdentity               string
	HeadSHA                       string
	AgentDefinitionsChanged       bool
	MaxInlineComments             int

	// RunSummary is the execution metadata rendered in the rollup footer.
	RunSummary RunSummary
	// FindingReviewers maps each finding to the reviewer agent ID that
	// produced it; findings absent from the map group as unattributed.
	FindingReviewers map[review.FindingID]string

	Now         func() time.Time
	NewActionID ActionIDGenerator
}

// ThreadResponseRequest is the pure input to BuildThreadResponses.
type ThreadResponseRequest struct {
	PostMode     PostMode
	ProviderCaps ProviderCaps
	Responses    []review.ThreadResponseAction

	Now         func() time.Time
	NewActionID ActionIDGenerator
}

// Diff is the planner-owned diff metadata needed for anchoring.
type Diff struct {
	Files []DiffFile
}

// DiffFile describes one changed file in the PR diff.
type DiffFile struct {
	OldPath string
	Path    string
	Binary  bool
	Deleted bool
	// HostPatchOmitted reports that the host served no patch for this file and the
	// hunks were recovered locally. Hosts can reject a comment on such a file, and
	// one rejected comment can fail the whole review, so findings on it go in the
	// rollup.
	HostPatchOmitted bool
	Hunks            []DiffHunk
}

// DiffHunk describes line ranges and fallback target metadata for one hunk.
type DiffHunk struct {
	OldStart     int
	OldEnd       int
	NewStart     int
	NewEnd       int
	FallbackSide review.DiffSide
	FallbackLine int
	DiffPosition int
}

// Plan is the complete pure action plan.
type Plan struct {
	Outcome Outcome
	// Incomplete means evidence or coverage was missing during the review.
	Incomplete          bool
	GuidanceUnavailable bool
	RollupMarkdown      string
	Actions             []Action
	AnchoredFindings    []AnchoredFinding
	// Summary is the derived rollup metadata the rendered markdown was
	// built from; dry-run JSON exposes the same object.
	Summary Summary
}

// Action is one planner-local planned action.
type Action struct {
	plannedactions.Action
	Marker MarkerPlacement
}

// MarkerPlacement records where the post phase should place markers.
type MarkerPlacement struct {
	BodyBearing   bool
	Skip          bool
	ThreadSummary bool
	ActionKind    ActionKind
	Outcome       Outcome
}

// AnchoredFinding records durable finding anchoring after normalization.
type AnchoredFinding struct {
	FindingID    review.FindingID
	Severity     review.Severity
	FilePath     string
	Anchoring    review.Anchoring
	Side         *review.DiffSide
	Line         *int
	DiffPosition *int
	Body         string
}

// InlineCommentPayload is an alias for the canonical inline comment payload.
type InlineCommentPayload = plannedactions.InlineCommentPayload

// ThreadReplyPayload is an alias for the canonical thread reply payload.
type ThreadReplyPayload = plannedactions.ThreadReplyPayload

// ResolveThreadPayload is an alias for the canonical resolve-thread payload.
type ResolveThreadPayload = plannedactions.ResolveThreadPayload

// RollupCommentPayload is an alias for the canonical rollup comment payload.
type RollupCommentPayload = plannedactions.RollupCommentPayload

// SubmitReviewPayload is an alias for the canonical submit-review payload.
type SubmitReviewPayload = plannedactions.SubmitReviewPayload

type builder struct {
	req          Request
	status       ActionStatus
	now          time.Time
	usedIDs      map[string]bool
	inlineCount  int
	maxInline    int
	findingsByID map[review.FindingID]review.Finding
	anchoredByID map[review.FindingID]AnchoredFinding
	// approvalCloses are planner-decided closes of threads left waiting on
	// this identity, set only when the review approves.
	approvalCloses []review.ThreadAction
}

// Build turns validated review-domain values into a deterministic action plan.
func Build(req Request) (Plan, error) {
	// Selection runs before analysis. Its proposed thread actions cannot make
	// an unanalyzed discussion safe to reply to or resolve.
	if len(req.RunSummary.ThreadAnalysisFailures) > 0 {
		failed := make(map[string]bool, len(req.RunSummary.ThreadAnalysisFailures))
		for _, failure := range req.RunSummary.ThreadAnalysisFailures {
			failed[strings.TrimSpace(failure.ThreadID)] = true
		}
		var actions []review.ThreadAction
		for _, action := range req.ThreadActions {
			if !failed[strings.TrimSpace(action.ThreadID)] {
				actions = append(actions, action)
			}
		}
		var responses []review.ThreadResponseAction
		for _, response := range req.ThreadResponses {
			if !failed[strings.TrimSpace(response.ThreadID)] {
				responses = append(responses, response)
			}
		}
		req.ThreadActions, req.ThreadResponses = actions, responses
	}
	b, err := newBuilder(req)
	if err != nil {
		return Plan{}, err
	}
	if req.NoDiff {
		return b.buildNoDiff()
	}
	if req.RepoGuidanceUnavailable {
		return b.buildRepoGuidanceUnavailable()
	}
	return b.buildReview()
}

// BuildThreadResponses turns thread response-domain values into a response-only
// action plan. It never creates rollup comments or submit-review actions.
func BuildThreadResponses(req ThreadResponseRequest) (Plan, error) {
	b, err := newBuilder(Request{
		PostMode:     req.PostMode,
		ProviderCaps: req.ProviderCaps,
		Now:          req.Now,
		NewActionID:  req.NewActionID,
	})
	if err != nil {
		return Plan{}, err
	}
	actions, err := b.threadResponseActions(req.Responses)
	if err != nil {
		return Plan{}, err
	}
	outcome := OutcomeNothingToReview
	if len(actions) > 0 {
		outcome = OutcomeComment
	}
	return Plan{
		Outcome: outcome,
		Actions: actions,
	}, nil
}

// OutcomeFromReviewEvent maps a review-domain event into a planner outcome.
func OutcomeFromReviewEvent(event review.ReviewEvent) (Outcome, error) {
	switch event {
	case review.ReviewEventApprove:
		return OutcomeApproved, nil
	case review.ReviewEventComment:
		return OutcomeComment, nil
	case review.ReviewEventRequestChanges:
		return OutcomeRequestChanges, nil
	default:
		return "", fmt.Errorf("reviewplan: invalid review event %q", event)
	}
}

// ReviewEventForFindings implements the default event mapping from severity.
func ReviewEventForFindings(findings []review.Finding, opts EventOptions) review.ReviewEvent {
	var blocking, major bool
	for _, finding := range findings {
		switch finding.Severity {
		case review.SeverityBlocking:
			blocking = true
		case review.SeverityMajor:
			major = true
		case review.SeverityMinor, review.SeverityNits:
		}
	}
	switch {
	case blocking:
		return review.ReviewEventRequestChanges
	case major && opts.MajorEventRequestsChanges:
		return review.ReviewEventRequestChanges
	case major:
		return review.ReviewEventComment
	case opts.PostingIdentityIsPRAuthor && !opts.AllowSelfApprove:
		return review.ReviewEventComment
	default:
		return review.ReviewEventApprove
	}
}

// effectiveReviewEvent resolves the posted review event from finding severities
// and the review policy. The rollup model proposes an event, but the proposal
// can only soften a major-only request_changes to a comment. It cannot approve
// over a blocking or major finding, cannot request changes against the policy,
// and cannot withhold approval from minor and nit findings, which are
// suggestions rather than gates.
func effectiveReviewEvent(rollupEvent review.ReviewEvent, findings []review.Finding, opts EventOptions) review.ReviewEvent {
	event := ReviewEventForFindings(findings, opts)
	if event == review.ReviewEventRequestChanges && rollupEvent == review.ReviewEventComment && !hasBlockingFinding(findings) {
		return review.ReviewEventComment
	}
	return event
}

func hasBlockingFinding(findings []review.Finding) bool {
	for _, finding := range findings {
		if finding.Severity == review.SeverityBlocking {
			return true
		}
	}
	return false
}

func applySelfApprovalPolicy(event review.ReviewEvent, opts EventOptions) review.ReviewEvent {
	if event == review.ReviewEventApprove && opts.PostingIdentityIsPRAuthor && !opts.AllowSelfApprove {
		return review.ReviewEventComment
	}
	return event
}

// hasIncompleteReviewerCoverage reports whether any reviewer fell short of its
// coverage obligation. The status classification lives in
// coverageStatusComplete, shared with the explanation this decision produces, so
// a new status cannot be complete for the gate and incomplete for the rollup.
func hasIncompleteReviewerCoverage(coverage []ReviewerCoverageSummary) bool {
	for _, entry := range coverage {
		if !coverageStatusComplete(entry.Status) {
			return true
		}
	}
	return false
}

// AwaitingThread is an open finding thread left waiting on this identity.
type AwaitingThread struct {
	ThreadID string
	// Path and Body are the opening finding, as in ExistingThread.
	Path string
	Body string
}

func newBuilder(req Request) (*builder, error) {
	if !req.PostMode.Valid() {
		return nil, fmt.Errorf("reviewplan: invalid post mode %q", req.PostMode)
	}
	if req.NewActionID == nil {
		return nil, errors.New("reviewplan: action ID generator is required")
	}
	status := ActionStatusPending
	if req.PostMode == PostModeDryRun {
		status = ActionStatusPlannedOnly
	}
	now := time.Now().UTC()
	if req.Now != nil {
		now = req.Now().UTC()
	}
	maxInline := req.MaxInlineComments
	if maxInline <= 0 {
		maxInline = defaultMaxInlineComments
	}
	findingsByID := make(map[review.FindingID]review.Finding, len(req.Findings))
	for _, finding := range req.Findings {
		if err := finding.Validate(); err != nil {
			return nil, fmt.Errorf("reviewplan: invalid finding %q: %w", finding.ID, err)
		}
		if !finding.ID.Assigned() {
			return nil, errors.New("reviewplan: finding ID is required")
		}
		if findingsByID[finding.ID].ID.Assigned() {
			return nil, fmt.Errorf("reviewplan: duplicate finding ID %q", finding.ID)
		}
		findingsByID[finding.ID] = finding
	}
	return &builder{
		req:          req,
		status:       status,
		now:          now,
		usedIDs:      map[string]bool{},
		maxInline:    maxInline,
		findingsByID: findingsByID,
		anchoredByID: map[review.FindingID]AnchoredFinding{},
	}, nil
}

func (b *builder) buildNoDiff() (Plan, error) {
	if len(b.req.Findings) > 0 {
		return Plan{}, errors.New("reviewplan: no-diff plan cannot contain findings")
	}
	body := b.renderNoDiffRollup()
	rollup, err := b.newAction(ActionKindRollupComment)
	if err != nil {
		return Plan{}, err
	}
	rollup.Required = true
	rollup.Marker = actionMarker(ActionKindRollupComment, OutcomeNothingToReview)
	rollup.RollupComment = &RollupCommentPayload{Body: body}
	return Plan{
		Outcome:        OutcomeNothingToReview,
		RollupMarkdown: body,
		Actions:        []Action{rollup},
	}, nil
}

func (b *builder) buildRepoGuidanceUnavailable() (Plan, error) {
	summary := b.deriveSummary(nil)
	body := redactAbsolutePaths(b.renderRepoGuidanceUnavailableRollup(summary))

	submit, err := b.newAction(ActionKindSubmitReview)
	if err != nil {
		return Plan{}, err
	}
	submit.Required = true
	submit.Marker = actionMarker(ActionKindSubmitReview, "")
	submit.SubmitReview = &SubmitReviewPayload{
		Body:  body,
		Event: review.ReviewEventRequestChanges,
	}

	return Plan{
		Outcome:             OutcomeRequestChanges,
		Incomplete:          true,
		GuidanceUnavailable: true,
		RollupMarkdown:      body,
		Actions:             []Action{submit},
		Summary:             summary,
	}, nil
}

func (b *builder) buildReview() (Plan, error) {
	ordered, err := b.orderedFindings()
	if err != nil {
		return Plan{}, err
	}
	if proposed := b.req.Rollup.ReviewEvent; proposed != "" && !proposed.Valid() {
		return Plan{}, fmt.Errorf("reviewplan: invalid rollup review event %q", proposed)
	}
	event := effectiveReviewEvent(b.req.Rollup.ReviewEvent, ordered, b.req.EventOptions)
	event = applySelfApprovalPolicy(event, b.req.EventOptions)
	incomplete := len(b.req.RunSummary.ReviewerFailures) > 0 ||
		len(b.req.RunSummary.ThreadAnalysisFailures) > 0 ||
		hasIncompleteReviewerCoverage(b.req.RunSummary.ReviewerCoverage)
	approvalWithheld := event == review.ReviewEventApprove && incomplete
	if approvalWithheld {
		event = review.ReviewEventComment
	}
	outcome, err := OutcomeFromReviewEvent(event)
	if err != nil {
		return Plan{}, err
	}

	b.populateAnchoredFindings()
	b.demoteFindingsAlreadyRaised()
	if event == review.ReviewEventApprove {
		b.approvalCloses = b.approvalClosesAwaitingThreads()
	}

	var actions []Action
	threadReplies, resolves, err := b.threadActions(append(append([]review.ThreadAction(nil), b.req.ThreadActions...), b.approvalCloses...))
	if err != nil {
		return Plan{}, err
	}
	actions = append(actions, threadReplies...)
	actions = append(actions, resolves...)
	responseActions, err := b.threadResponseActions(b.req.ThreadResponses)
	if err != nil {
		return Plan{}, err
	}
	actions = append(actions, responseActions...)

	commentActions, err := b.commentActions(ordered)
	if err != nil {
		return Plan{}, err
	}
	actions = append(actions, commentActions...)

	anchored := b.anchoredForOrdered(ordered)
	summary := b.deriveSummary(ordered)
	rollupBody := redactAbsolutePaths(b.renderRollup(ordered, anchored, summary, approvalWithheld))
	submit, err := b.newAction(ActionKindSubmitReview)
	if err != nil {
		return Plan{}, err
	}
	submit.Required = true
	submit.Marker = actionMarker(ActionKindSubmitReview, "")
	submit.SubmitReview = &SubmitReviewPayload{
		Body:  rollupBody,
		Event: event,
	}
	actions = append(actions, submit)

	return Plan{
		Outcome:          outcome,
		Incomplete:       incomplete,
		RollupMarkdown:   rollupBody,
		Actions:          actions,
		AnchoredFindings: b.anchoredInInputOrder(),
		Summary:          summary,
	}, nil
}

func (b *builder) orderedFindings() ([]review.Finding, error) {
	if len(b.req.Rollup.OrderedFindings) == 0 {
		if len(b.req.Rollup.DedupeLog) > 0 && len(b.req.Findings) > 0 {
			return nil, errors.New("reviewplan: ordered findings are required when dedupe log is present")
		}
		return append([]review.Finding(nil), b.req.Findings...), nil
	}
	dropped, err := b.droppedFindings()
	if err != nil {
		return nil, err
	}
	ordered := make([]review.Finding, 0, len(b.req.Rollup.OrderedFindings))
	seen := map[review.FindingID]bool{}
	for _, id := range b.req.Rollup.OrderedFindings {
		if dropped[id] {
			return nil, fmt.Errorf("reviewplan: dropped finding %q cannot be ordered", id)
		}
		finding, ok := b.findingsByID[id]
		if !ok {
			return nil, fmt.Errorf("reviewplan: ordered finding %q is unknown", id)
		}
		if seen[id] {
			return nil, fmt.Errorf("reviewplan: ordered finding %q appears more than once", id)
		}
		seen[id] = true
		ordered = append(ordered, finding)
	}
	for _, entry := range b.req.Rollup.DedupeLog {
		if !seen[entry.Kept] {
			return nil, fmt.Errorf("reviewplan: dedupe kept finding %q is not ordered", entry.Kept)
		}
	}
	for _, finding := range b.req.Findings {
		if seen[finding.ID] || dropped[finding.ID] {
			continue
		}
		return nil, fmt.Errorf("reviewplan: finding %q is neither ordered nor dropped", finding.ID)
	}
	return ordered, nil
}

func (b *builder) droppedFindings() (map[review.FindingID]bool, error) {
	dropped := map[review.FindingID]bool{}
	for _, entry := range b.req.Rollup.DedupeLog {
		if _, ok := b.findingsByID[entry.Kept]; !ok {
			return nil, fmt.Errorf("reviewplan: dedupe kept finding %q is unknown", entry.Kept)
		}
		for _, id := range entry.Dropped {
			if _, ok := b.findingsByID[id]; !ok {
				return nil, fmt.Errorf("reviewplan: dedupe dropped finding %q is unknown", id)
			}
			if id == entry.Kept {
				return nil, fmt.Errorf("reviewplan: dedupe kept finding %q cannot be dropped", id)
			}
			if dropped[id] {
				return nil, fmt.Errorf("reviewplan: dedupe dropped finding %q appears more than once", id)
			}
			dropped[id] = true
		}
	}
	return dropped, nil
}

func (b *builder) populateAnchoredFindings() {
	for _, finding := range b.req.Findings {
		anchored := b.anchorFinding(finding)
		b.anchoredByID[finding.ID] = anchored
	}
}

// demoteFindingsAlreadyRaised keeps a finding out of a second inline thread
// when this identity has already opened one saying the same thing about the
// same file.
//
// Nothing else prevents this. A finding fixed by a later commit still sits in
// the cumulative diff, so it anchors again; posting is idempotent on run and
// action id, which a later run never matches. The result is the same finding
// posted repeatedly, most visibly against text that no longer exists at head,
// which teaches a reader to skim rather than read.
//
// Demotion, not deletion: the finding stays in the rollup, so a reviewer that
// still believes it is on record. A resolved thread is treated the same as an
// open one; both mean it has been said, and the open thread is still there to
// be read.
func (b *builder) demoteFindingsAlreadyRaised() {
	if len(b.req.ExistingThreads) == 0 {
		return
	}
	raised := make(map[string]struct{}, len(b.req.ExistingThreads))
	for _, thread := range b.req.ExistingThreads {
		if key, ok := findingKey(thread.Path, thread.Body); ok {
			raised[key] = struct{}{}
		}
	}
	if len(raised) == 0 {
		return
	}
	for id, anchored := range b.anchoredByID {
		if anchored.Anchoring == review.AnchoringRollupOnly {
			continue
		}
		key, ok := findingKey(anchored.FilePath, anchored.Body)
		if !ok {
			continue
		}
		if _, already := raised[key]; !already {
			continue
		}
		anchored.Anchoring = review.AnchoringRollupOnly
		anchored.Side = nil
		anchored.Line = nil
		anchored.DiffPosition = nil
		b.anchoredByID[id] = anchored
	}
}

// approvalClosesAwaitingThreads resolves the threads left waiting on this
// identity when the review approves. Thread analysis cannot read the code, so
// it can answer a fix claim with "not yet verified", and nothing revisits the
// thread until a human replies again. An approval is the reviewers' read of
// the head: a thread they raised again by the same text stays open, and any
// reworded repeat is reported by this review as its own finding.
func (b *builder) approvalClosesAwaitingThreads() []review.ThreadAction {
	if len(b.req.AwaitingThreads) == 0 || !b.req.ProviderCaps.ThreadResolution {
		return nil
	}
	raised := make(map[string]struct{}, len(b.anchoredByID))
	for _, anchored := range b.anchoredByID {
		if key, ok := findingKey(anchored.FilePath, anchored.Body); ok {
			raised[key] = struct{}{}
		}
	}
	answered := make(map[string]struct{}, len(b.req.ThreadResponses)+len(b.req.ThreadActions))
	for _, response := range b.req.ThreadResponses {
		answered[response.ThreadID] = struct{}{}
	}
	for _, action := range b.req.ThreadActions {
		answered[action.ThreadID] = struct{}{}
	}
	body := "Resolving: this review approved the head with no blocking finding, and its reviewers did not raise this finding again."
	if sha := prref.ShortSHA(b.req.HeadSHA); sha != "" {
		body = "Resolving: this review approved `" + sha + "` with no blocking finding, and its reviewers did not raise this finding again."
	}
	var out []review.ThreadAction
	for _, thread := range b.req.AwaitingThreads {
		if strings.TrimSpace(thread.ThreadID) == "" {
			continue
		}
		if _, ok := answered[thread.ThreadID]; ok {
			continue
		}
		key, ok := findingKey(thread.Path, thread.Body)
		if !ok {
			// Without a comparable opening finding the plan cannot tell
			// whether this run raised it again, so the thread stays open.
			continue
		}
		if _, again := raised[key]; again {
			continue
		}
		out = append(out, review.ThreadAction{
			ThreadID:               thread.ThreadID,
			Decision:               review.ThreadDecisionSummarizeAndResolve,
			Summary:                body,
			SafeToResolveRationale: "approving review closes a thread left waiting on this identity",
		})
	}
	return out
}

// findingKey identifies a finding by its file and its text, with everything
// Build adds to a posted comment stripped back off, so a body read from the
// host compares equal to the body about to be posted.
//
// The line is deliberately not part of the key. A fix shifts the lines around
// it, and the repeats worth suppressing are the ones that moved.
//
// Equality is exact after normalization rather than fuzzy. A near-match is a
// different claim often enough that suppressing it would lose real findings,
// and the repeats this exists for are identical.
func findingKey(path, body string) (string, bool) {
	text := normalizeFindingText(body)
	if text == "" {
		return "", false
	}
	return strings.TrimSpace(path) + "\x00" + text, true
}

// PriorFindingIdentityKey exposes the exact path-and-normalized-body key used
// by the planner to suppress a finding already raised in a prior thread.
func PriorFindingIdentityKey(path, body string) (string, bool) {
	return findingKey(path, body)
}

// normalizeFindingText strips everything a posted comment carries that is not
// the finding, and folds whitespace so that formatting alone cannot make the
// same text look new.
func normalizeFindingText(body string) string {
	text := stripMarkerComments(body)
	text = stripFileLevelPrefix(text)
	text = strings.ReplaceAll(text, inlineFooter, " ")
	return strings.ToLower(strings.Join(strings.Fields(text), " "))
}

// stripMarkerComments removes this tool's own `<!-- codereview:... -->` spans,
// which carry a run id that differs on every run and would otherwise make every
// comparison fail.
//
// Only those spans. A finding may legitimately quote an HTML, XML, or JSX
// comment out of the diff, and dropping that would take real text out of the
// comparison while leaving it in the posted body, so two findings differing
// only inside a quoted comment would collapse to one key.
func stripMarkerComments(text string) string {
	var out strings.Builder
	for {
		start := strings.Index(text, markerPrefix)
		if start < 0 {
			out.WriteString(text)
			return out.String()
		}
		out.WriteString(text[:start])
		out.WriteString(" ")
		rest := text[start+len(markerPrefix):]
		end := strings.Index(rest, htmlCommentClose)
		if end < 0 {
			// An unterminated marker. Emitting its text would put a run id into
			// the key, so everything from here is dropped.
			return out.String()
		}
		text = rest[end+len(htmlCommentClose):]
	}
}

// stripFileLevelPrefix removes the file-level fallback header, which is the
// prefix followed by the interpolated file path on the same line.
//
// Dropping only the literal prefix would leave the path in the text, so a
// stored file-level comment would never match the finding it came from. On a
// host without native file-level comments that is every file-anchored finding,
// which is the class most in need of this: such a finding re-anchors to the
// first hunk on every run.
func stripFileLevelPrefix(text string) string {
	start := strings.Index(text, fileLevelFallbackPrefix)
	if start < 0 {
		return text
	}
	rest := text[start+len(fileLevelFallbackPrefix):]
	if end := strings.IndexByte(rest, '\n'); end >= 0 {
		return text[:start] + " " + rest[end+1:]
	}
	return text[:start] + " "
}

func (b *builder) anchorFinding(finding review.Finding) AnchoredFinding {
	body := sanitize(finding.Body)
	anchored := AnchoredFinding{
		FindingID: finding.ID,
		Severity:  finding.Severity,
		FilePath:  finding.FilePath,
		Anchoring: review.AnchoringRollupOnly,
		Body:      body,
	}
	diffFile, ok := b.findDiffFile(finding.FilePath)
	if !ok {
		return anchored
	}
	anchored.FilePath = diffFile.Path
	if diffFile.Binary || diffFile.Deleted || diffFile.HostPatchOmitted {
		return anchored
	}
	if finding.Anchor.Kind == review.AnchorKindLine && lineInHunk(diffFile, finding.Anchor.Side, finding.Anchor.Line) {
		anchored.Anchoring = review.AnchoringInline
		anchored.Side = sidePtr(finding.Anchor.Side)
		anchored.Line = intPtr(finding.Anchor.Line)
		return anchored
	}
	if b.req.ProviderCaps.NativeFileLevelComments {
		anchored.Anchoring = review.AnchoringFileLevelNative
		return anchored
	}
	hunk, ok := firstFallbackHunk(diffFile)
	if !ok {
		return anchored
	}
	anchored.Anchoring = review.AnchoringFileLevelFallback
	anchored.Side = sidePtr(hunk.FallbackSide)
	anchored.Line = intPtr(hunk.FallbackLine)
	anchored.DiffPosition = intPtr(hunk.DiffPosition)
	return anchored
}

func (b *builder) findDiffFile(path string) (DiffFile, bool) {
	for _, file := range b.req.Diff.Files {
		if file.Path == path || file.OldPath == path {
			if file.Path == "" {
				file.Path = path
			}
			return file, true
		}
	}
	return DiffFile{}, false
}

func (b *builder) threadActions(threadActions []review.ThreadAction) ([]Action, []Action, error) {
	var replies []Action
	var resolves []Action
	for _, thread := range threadActions {
		switch thread.Decision {
		case review.ThreadDecisionSkip:
			continue
		case review.ThreadDecisionSummarizeOnly, review.ThreadDecisionSummarizeAndResolve:
		default:
			return nil, nil, fmt.Errorf("reviewplan: invalid thread decision %q", thread.Decision)
		}
		if strings.TrimSpace(thread.ThreadID) == "" {
			return nil, nil, errors.New("reviewplan: thread action ID is required")
		}
		if strings.TrimSpace(thread.Summary) == "" {
			return nil, nil, fmt.Errorf("reviewplan: thread %q summary is required", thread.ThreadID)
		}
		reply, err := b.newAction(ActionKindThreadReply)
		if err != nil {
			return nil, nil, err
		}
		reply.ThreadID = thread.ThreadID
		reply.Marker = MarkerPlacement{BodyBearing: true, ThreadSummary: true}
		reply.ThreadReply = &ThreadReplyPayload{Body: sanitize(thread.Summary), Summary: true}
		replies = append(replies, reply)
		if thread.Decision != review.ThreadDecisionSummarizeAndResolve || !b.req.ProviderCaps.ThreadResolution {
			continue
		}
		resolve, err := b.newAction(ActionKindResolveThread)
		if err != nil {
			return nil, nil, err
		}
		resolve.ThreadID = thread.ThreadID
		resolve.ResolveThread = &ResolveThreadPayload{}
		resolves = append(resolves, resolve)
	}
	return replies, resolves, nil
}

func (b *builder) threadResponseActions(responses []review.ThreadResponseAction) ([]Action, error) {
	var replies []Action
	var resolves []Action
	for _, response := range responses {
		if err := response.Validate(); err != nil {
			return nil, fmt.Errorf("reviewplan: invalid thread response: %w", err)
		}
		reply, err := b.newAction(ActionKindThreadReply)
		if err != nil {
			return nil, err
		}
		reply.Required = true
		reply.ThreadID = response.ThreadID
		reply.Marker = MarkerPlacement{
			BodyBearing:   true,
			ThreadSummary: response.Kind == review.ThreadResponseSummaryReply,
		}
		reply.ThreadReply = &ThreadReplyPayload{
			Body:    sanitize(response.Body),
			Summary: response.Kind == review.ThreadResponseSummaryReply,
		}
		replies = append(replies, reply)
		if !response.Resolve || !b.req.ProviderCaps.ThreadResolution {
			continue
		}
		resolve, err := b.newAction(ActionKindResolveThread)
		if err != nil {
			return nil, err
		}
		resolve.Required = true
		resolve.ThreadID = response.ThreadID
		resolve.ResolveThread = &ResolveThreadPayload{}
		resolves = append(resolves, resolve)
	}
	actions := make([]Action, 0, len(replies)+len(resolves))
	actions = append(actions, replies...)
	actions = append(actions, resolves...)
	return actions, nil
}

func (b *builder) commentActions(ordered []review.Finding) ([]Action, error) {
	var actions []Action
	for _, finding := range ordered {
		anchored := b.anchoredByID[finding.ID]
		if anchored.Anchoring == review.AnchoringRollupOnly {
			continue
		}
		if b.inlineCount >= b.maxInline {
			anchored.Anchoring = review.AnchoringRollupOnly
			anchored.Side = nil
			anchored.Line = nil
			anchored.DiffPosition = nil
			b.anchoredByID[finding.ID] = anchored
			continue
		}
		action, err := b.newAction(ActionKindInlineComment)
		if err != nil {
			return nil, err
		}
		action.FindingID = finding.ID
		action.Marker = actionMarker(ActionKindInlineComment, "")
		action.InlineComment = inlinePayload(anchored)
		actions = append(actions, action)
		b.inlineCount++
	}
	return actions, nil
}

func inlinePayload(anchored AnchoredFinding) *InlineCommentPayload {
	payload := &InlineCommentPayload{
		Body:         commentBody(anchored),
		Path:         anchored.FilePath,
		SubjectType:  review.AnchorKindFile,
		DiffPosition: 0,
	}
	switch anchored.Anchoring {
	case review.AnchoringInline, review.AnchoringFileLevelFallback:
		payload.SubjectType = review.AnchorKindLine
		if anchored.Side != nil {
			payload.Side = *anchored.Side
		}
		if anchored.Line != nil {
			payload.Line = *anchored.Line
		}
		if anchored.DiffPosition != nil {
			payload.DiffPosition = *anchored.DiffPosition
		}
	case review.AnchoringFileLevelNative, review.AnchoringRollupOnly:
	}
	return payload
}

func commentBody(anchored AnchoredFinding) string {
	body := strings.TrimSpace(anchored.Body)
	if anchored.Anchoring == review.AnchoringFileLevelFallback {
		body = fileLevelFallbackPrefix + anchored.FilePath + "\n\n" + body
	}
	return body + "\n\n" + inlineFooter
}

func (b *builder) newAction(kind ActionKind) (Action, error) {
	id, err := b.req.NewActionID(kind)
	if err != nil {
		return Action{}, fmt.Errorf("reviewplan: allocate %s action ID: %w", kind, err)
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return Action{}, fmt.Errorf("reviewplan: %s action ID is empty", kind)
	}
	if b.usedIDs[id] {
		return Action{}, fmt.Errorf("reviewplan: duplicate action ID %q", id)
	}
	b.usedIDs[id] = true
	return Action{Action: plannedactions.Action{
		ActionID:  id,
		Kind:      kind,
		PlannedAt: b.now,
		Status:    b.status,
	}}, nil
}

func actionMarker(kind ActionKind, outcome Outcome) MarkerPlacement {
	return MarkerPlacement{
		BodyBearing: true,
		Skip:        true,
		ActionKind:  kind,
		Outcome:     outcome,
	}
}

func lineInHunk(file DiffFile, side review.DiffSide, line int) bool {
	if line <= 0 || !side.Valid() {
		return false
	}
	for _, hunk := range file.Hunks {
		switch side {
		case review.DiffSideLeft:
			if hunk.OldStart <= line && line <= hunk.OldEnd {
				return true
			}
		case review.DiffSideRight:
			if hunk.NewStart <= line && line <= hunk.NewEnd {
				return true
			}
		}
	}
	return false
}

func firstFallbackHunk(file DiffFile) (DiffHunk, bool) {
	for _, hunk := range file.Hunks {
		if hunk.FallbackSide.Valid() && hunk.FallbackLine > 0 && hunk.DiffPosition > 0 {
			return hunk, true
		}
	}
	return DiffHunk{}, false
}

func (b *builder) renderRollup(ordered []review.Finding, anchored []AnchoredFinding, summary Summary, approvalWithheld bool) string {
	var out strings.Builder
	rollupHeader(&out, b.req)
	// Rendered after the counts, not before them: the table of zeros is what
	// misleads, so the explanation has to be the next thing read.
	withheld := func() {
		if approvalWithheld && !b.req.Preflight {
			writeApprovalWithheld(&out, summary.Run.ReviewerFailures, summary.Run.ReviewerCoverage, summary.Run.ThreadAnalysisFailures)
		}
	}
	if len(summary.Reviewers) > 0 {
		writeReviewerTable(&out, summary.Reviewers, summary.Run.ReviewerCoverage)
		withheld()
		b.writeReviewerSections(&out, anchored, summary.Reviewers)
		writeReviewerCoverageDiagnostics(&out, summary.Run.ReviewerCoverage)
		writeReviewerFailureDiagnostics(&out, summary.Run.ReviewerFailures)
	} else {
		counts := severityCounts(ordered)
		out.WriteString("| Severity | Findings |\n")
		out.WriteString("|----------|----------|\n")
		for _, severity := range review.SeverityOrder() {
			out.WriteString("| ")
			out.WriteString(severity.String())
			out.WriteString(" | ")
			fmt.Fprint(&out, counts[severity])
			out.WriteString(" |\n")
		}
		out.WriteString("\n")
		withheld()
		for _, finding := range anchored {
			writeFindingBlock(&out, finding)
		}
	}
	if len(summary.Reviewers) == 0 {
		writeReviewerCoverageDiagnostics(&out, summary.Run.ReviewerCoverage)
		writeReviewerFailureDiagnostics(&out, summary.Run.ReviewerFailures)
	}
	writeThreadAnalysisDiagnostics(&out, summary.Run.ThreadAnalysisFailures)
	writeThreadCountsLine(&out, summary.Threads, b.req.Preflight)
	if b.req.Rollup.Fallback {
		out.WriteString("\n---\n\n")
		out.WriteString("> Note: The rollup step did not return valid output, so duplicate findings were not merged. The review event comes from finding severities and the review policy.\n")
	}
	if b.req.AgentDefinitionsChanged {
		out.WriteString("\n---\n\n")
		out.WriteString("> Note: This PR modifies reviewer definitions under `.codereview/agents/`. The review was conducted using base-branch versions; changes will affect future reviews after merge.\n")
	}
	writeRunFooter(&out, summary.Run, summary.Totals)
	return strings.TrimSpace(out.String())
}

// writeReviewerSections renders findings grouped per reviewer in summary
// order, each group inside a collapsible details block.
func (b *builder) writeReviewerSections(out *strings.Builder, anchored []AnchoredFinding, reviewers []ReviewerSummary) {
	grouped := map[string][]AnchoredFinding{}
	for _, finding := range anchored {
		name := b.req.FindingReviewers[finding.FindingID]
		if name == "" {
			name = UnattributedReviewer
		}
		grouped[name] = append(grouped[name], finding)
	}
	for _, reviewer := range reviewers {
		findings := grouped[reviewer.Name]
		if len(findings) == 0 {
			continue
		}
		label := fmt.Sprintf("%s (%d finding", escapeCell(reviewer.Name), len(findings))
		if len(findings) > 1 {
			label += "s"
		}
		label += ")"
		out.WriteString("<details>\n<summary><strong>")
		out.WriteString(label)
		out.WriteString("</strong></summary>\n\n")
		for _, finding := range findings {
			writeFindingBlock(out, finding)
		}
		out.WriteString("</details>\n\n")
	}
}

func writeFindingBlock(out *strings.Builder, finding AnchoredFinding) {
	out.WriteString("### ")
	out.WriteString(displaySeverity(finding.Severity))
	out.WriteString(" - `")
	out.WriteString(finding.FilePath)
	if finding.Line != nil {
		out.WriteString(":")
		fmt.Fprint(out, *finding.Line)
	}
	out.WriteString("`\n\n")
	out.WriteString("> ")
	out.WriteString(strings.ReplaceAll(finding.Body, "\n", "\n> "))
	out.WriteString("\n\n")
}

func (b *builder) renderNoDiffRollup() string {
	var out strings.Builder
	rollupHeader(&out, b.req)
	out.WriteString("Nothing to review for this diff.")
	return strings.TrimSpace(out.String())
}

func (b *builder) renderRepoGuidanceUnavailableRollup(summary Summary) string {
	var out strings.Builder
	rollupHeader(&out, b.req)
	if b.req.Preflight {
		out.WriteString("Preflight is incomplete because trusted repo-local review guidance could not be loaded from `.codereview/agents/` on the PR base branch.\n\n")
	} else {
		out.WriteString("Requesting changes because trusted repo-local review guidance could not be loaded from `.codereview/agents/` on the PR base branch.\n\n")
	}
	if reason := strings.TrimSpace(b.req.RepoGuidanceUnavailableReason); reason != "" {
		out.WriteString(sanitize(reason))
		out.WriteString("\n\n")
	}
	writeThreadCountsLine(&out, summary.Threads, b.req.Preflight)
	writeRunFooter(&out, summary.Run, summary.Totals)
	return strings.TrimSpace(out.String())
}

func rollupHeader(out *strings.Builder, req Request) {
	if req.Preflight {
		out.WriteString("## PR Preflight\n\n")
	} else {
		out.WriteString("## Automated PR Review\n\n")
	}
	writeRunMetadata(out, req)
	out.WriteString("### Summary\n\n")
}

func writeThreadCountsLine(out *strings.Builder, counts ThreadCounts, preflight bool) {
	if preflight {
		fmt.Fprintf(out, "*%d PR discussion threads considered. %d summarized.*\n", counts.Considered, counts.Summarized)
		return
	}
	fmt.Fprintf(out, "*%d PR discussion threads considered. %d summarized; %d resolved.*\n", counts.Considered, counts.Summarized, counts.Resolved)
}

func writeRunMetadata(out *strings.Builder, req Request) {
	sha := prref.ShortSHA(req.HeadSHA)
	if sha != "" {
		out.WriteString("**Reviewed commit:** `")
		out.WriteString(sha)
		out.WriteString("`\n")
	}
	if strings.TrimSpace(req.Profile) != "" || strings.TrimSpace(req.PostingIdentity) != "" {
		out.WriteString("**Profile:** `")
		out.WriteString(sanitize(req.Profile))
		if req.Preflight {
			out.WriteString("` - **Thread identity:** `")
		} else {
			out.WriteString("` - **Posting as:** `")
		}
		out.WriteString(sanitize(req.PostingIdentity))
		out.WriteString("`\n")
	}
	out.WriteString("\n")
}

func severityCounts(findings []review.Finding) map[review.Severity]int {
	counts := map[review.Severity]int{}
	for _, finding := range findings {
		counts[finding.Severity]++
	}
	return counts
}

func threadSummaryCounts(actions []review.ThreadAction, caps ProviderCaps) ThreadCounts {
	var counts ThreadCounts
	for _, action := range actions {
		if action.Decision == review.ThreadDecisionSkip {
			continue
		}
		counts.Considered++
		counts.Summarized++
		if action.Decision == review.ThreadDecisionSummarizeAndResolve && caps.ThreadResolution {
			counts.Resolved++
		}
	}
	return counts
}

func threadResponseSummaryCounts(responses []review.ThreadResponseAction, caps ProviderCaps) ThreadCounts {
	var counts ThreadCounts
	for _, response := range responses {
		if strings.TrimSpace(response.ThreadID) == "" {
			continue
		}
		counts.Considered++
		if response.Kind == review.ThreadResponseSummaryReply {
			counts.Summarized++
		}
		if response.Resolve && caps.ThreadResolution {
			counts.Resolved++
		}
	}
	return counts
}

func (b *builder) anchoredInInputOrder() []AnchoredFinding {
	anchored := make([]AnchoredFinding, 0, len(b.req.Findings))
	for _, finding := range b.req.Findings {
		anchored = append(anchored, b.anchoredByID[finding.ID])
	}
	return anchored
}

func (b *builder) anchoredForOrdered(ordered []review.Finding) []AnchoredFinding {
	anchored := make([]AnchoredFinding, 0, len(ordered))
	for _, finding := range ordered {
		anchored = append(anchored, b.anchoredByID[finding.ID])
	}
	return anchored
}

func displaySeverity(severity review.Severity) string {
	value := severity.String()
	if value == "" {
		return ""
	}
	return strings.ToUpper(value[:1]) + value[1:]
}

func sanitize(text string) string {
	return strings.ReplaceAll(text, markerPrefix, escapedMarkerPrefix)
}

// absolutePathRE matches POSIX and Windows absolute paths, including spaces
// inside path segments; repo-relative paths are left untouched. The leading
// group preserves the boundary character.
var absolutePathRE = regexp.MustCompile(`(^|[^\w./~\\<>-])((?:[A-Za-z]:[\\/]|/)(?:[^\s/\\"'\x60<>()\[\]{};,|]+(?:\s+[^\s/\\"'\x60<>()\[\]{};,|]+)*[\\/])*[^\s/\\"'\x60<>()\[\]{};,|]+)`)

// redactAbsolutePaths replaces local absolute filesystem paths in a composed
// review body with the <path> token. It backstops per-field redaction at the
// output boundary.
func redactAbsolutePaths(markdown string) string {
	return absolutePathRE.ReplaceAllString(markdown, "${1}<path>")
}

func sidePtr(side review.DiffSide) *review.DiffSide {
	value := side
	return &value
}

func intPtr(value int) *int {
	return &value
}
