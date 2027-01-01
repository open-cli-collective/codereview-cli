package view

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"

	"strings"

	"github.com/open-cli-collective/codereview-cli/internal/pipeline"
	"github.com/open-cli-collective/codereview-cli/internal/plannedactions"
	"github.com/open-cli-collective/codereview-cli/internal/review"
	"github.com/open-cli-collective/codereview-cli/internal/reviewplan"
)

// DecisionContext records the information that a summary count alone cannot recover.
type DecisionContext struct {
	Coverage            []coverageRecord `json:"coverage,omitempty"`
	FailedThreads       []string         `json:"failed_threads,omitempty"`
	Command             string           `json:"command"`
	GuidanceUnavailable bool             `json:"guidance_unavailable,omitempty"`
	FailedReviewers     []string         `json:"failed_reviewers,omitempty"`
	RetainedIDs         []string         `json:"retained_finding_ids"`
	Incomplete          *bool            `json:"incomplete"`
}

type coverageRecord struct {
	Scope   []string `json:"scope,omitempty"`
	AgentID string   `json:"agent_id"`
	Status  string   `json:"status"`
}

func inspectionRecords(summary ReviewRunSummary) ([]coverageRecord, []string) {
	var coverage []coverageRecord
	for _, c := range summary.ReviewerCoverage {
		coverage = append(coverage, coverageRecord{AgentID: c.AgentID, Status: c.Status, Scope: slices.Clone(c.Scope)})
	}
	var threads []string
	for _, failure := range summary.ThreadAnalysisFailures {
		threads = append(threads, failure.ThreadID)
	}
	return coverage, threads
}

// IncludeDecisionContext adds the accepted rollup partition to opt-in JSON only.
func (r *ReviewDryRun) IncludeDecisionContext(result pipeline.Result, preflight bool) {
	command := "review"
	if preflight {
		command = "preflight"
	}
	ids := make([]string, 0, len(result.Plan.AnchoredFindings))
	if len(result.Rollup.OrderedFindings) > 0 {
		for _, id := range result.Rollup.OrderedFindings {
			ids = append(ids, id.String())
		}
	} else {
		for _, f := range result.Plan.AnchoredFindings {
			ids = append(ids, f.FindingID.String())
		}
	}
	r.DecisionContext = &DecisionContext{Command: command, GuidanceUnavailable: result.Plan.GuidanceUnavailable, RetainedIDs: ids, Incomplete: new(result.Plan.Incomplete)}
	r.DecisionContext.Coverage, r.DecisionContext.FailedThreads = inspectionRecords(r.Summary.Run)
	for _, f := range result.Plan.Summary.Run.ReviewerFailures {
		r.DecisionContext.FailedReviewers = append(r.DecisionContext.FailedReviewers, f.AgentID)
	}
}

// Read only recorded decisions. In particular, never open artifact paths in a
// report or interpret comment bodies, reviewer names or log messages as policy.
type savedReview struct {
	Context       *DecisionContext `json:"decision_context"`
	PriorApproval bool             `json:"prior_approval"`
	Run           *ReviewRun       `json:"run"`
	Summary       *struct {
		Run       ReviewRunSummary `json:"run"`
		Reviewers []struct {
			Name     string `json:"name"`
			Findings *int   `json:"findings"`
			Ran      *bool  `json:"ran"`
		} `json:"reviewers"`
	} `json:"summary"`
	RawFindings jsontext.Value               `json:"findings"`
	Findings    []reviewplan.DecisionFinding `json:"-"`
	Actions     []struct {
		ID        string                      `json:"id"`
		Kind      plannedactions.ActionKind   `json:"kind"`
		Status    plannedactions.ActionStatus `json:"status"`
		Required  bool                        `json:"required"`
		FindingID string                      `json:"finding_id"`
		Payload   *struct {
			Event review.ReviewEvent `json:"event"`
		} `json:"payload"`
	} `json:"actions"`
	FailOn   *bool  `json:"fail_on_triggered"`
	Status   string `json:"status"`
	Decision string `json:"decision"`
	Outbox   *struct {
		Outcome        string `json:"outcome"`
		ExitCode       *int   `json:"exit_code"`
		Posted         *int   `json:"posted"`
		Pending        *int   `json:"pending"`
		FailedTerminal *int   `json:"failed_terminal"`
		Aborted        *bool  `json:"aborted"`
	} `json:"outbox"`
}

var previewSHA = regexp.MustCompile("^[0-9a-fA-F]{7,64}$")

// DecodePreview accepts a saved review report. A dry run has a bookkeeping
// outcome of dry_run; the submit action carries the actual review event.
func DecodePreview(data []byte) (reviewplan.DecisionPreview, error) {
	var r savedReview
	if err := json.Unmarshal(data, &r); err != nil || r.Run == nil || r.FailOn == nil {
		return reviewplan.DecisionPreview{}, errors.New("invalid review report")
	}
	for _, sha := range []string{r.Run.BaseSHA, r.Run.HeadSHA} {
		if sha != "" && !previewSHA.MatchString(sha) {
			return reviewplan.DecisionPreview{}, errors.New("invalid review revision")
		}
	}
	var p reviewplan.DecisionPreview
	var err error
	if r.Run.PostMode == "dry_run" {
		// Empty reports explicitly encode findings as null. Missing data is ambiguous.
		if len(r.RawFindings) == 0 || json.Unmarshal(r.RawFindings, &r.Findings) != nil {
			return reviewplan.DecisionPreview{}, errors.New("missing or invalid findings")
		}
		if *r.FailOn && len(r.Findings) == 0 {
			return reviewplan.DecisionPreview{}, errors.New("threshold triggered without findings")
		}
		p, err = r.dryPreview()
	} else {
		p, err = r.gatePreview()
	}
	if err != nil {
		return reviewplan.DecisionPreview{}, err
	}
	p.SourceOutcome = r.Run.Outcome
	p.HeadSHA, p.BaseSHA, p.FailOnTriggered = r.Run.HeadSHA, r.Run.BaseSHA, *r.FailOn
	return p, nil
}

func (r savedReview) gatePreview() (reviewplan.DecisionPreview, error) {
	var empty reviewplan.DecisionPreview
	if r.Context != nil || r.Summary != nil || len(r.RawFindings) != 0 || len(r.Actions) != 0 || r.Outbox == nil || (r.Run.PostMode != "" && r.Run.PostMode != "live") {
		return empty, errors.New("expected a dry run or a recorded review gate")
	}
	box := r.Outbox
	if box.Aborted == nil || box.Pending == nil || box.FailedTerminal == nil || box.ExitCode == nil || box.Posted == nil {
		return empty, errors.New("missing gate completion metadata")
	}
	if box.Outcome != r.Run.Outcome || *box.Aborted || *box.Pending != 0 || *box.FailedTerminal != 0 || *box.ExitCode != 0 || *r.FailOn {
		return empty, errors.New("gate did not finish successfully")
	}
	var action string
	switch {
	case !r.PriorApproval && r.Status == "approval_override_executed" && r.Decision == "approval_override" && r.Run.Outcome == "approved" && *box.Posted > 0:
		action = "approval_override"
	case r.Status == "early_exit" && r.Decision == "early_exit" && *box.Posted == 0:
		switch {
		case r.Run.Outcome == "approved" || (r.PriorApproval && r.Run.Outcome == ""):
			action = "already_approved"
		case r.Run.Outcome == "":
			// Older reports use the same early_exit for approval and other
			// completed reviews. An empty outcome cannot confirm approval.
			action = "prior_review"
		default:
			return empty, errors.New("unsupported early exit outcome")
		}
	default:
		return empty, errors.New("report has no replayable review plan or completed gate")
	}
	return reviewplan.DecisionPreview{SchemaVersion: 1, Outcome: r.Status, Next: []reviewplan.NextStep{{Action: action}}}, nil
}

func (r savedReview) dryPreview() (reviewplan.DecisionPreview, error) {
	var empty reviewplan.DecisionPreview
	if r.PriorApproval || r.Summary == nil || r.Summary.Reviewers == nil || r.Run.HeadSHA == "" || r.Status != "" || r.Decision != "" || r.Outbox != nil || (r.Run.Outcome != "dry_run" && r.Run.Outcome != "incomplete") {
		return empty, errors.New("missing or inconsistent dry-run metadata")
	}
	var outcome reviewplan.Outcome
	inline := make(map[string]bool)
	ids := make(map[string]bool)
	for _, a := range r.Actions {
		if a.ID == "" || ids[a.ID] || !a.Kind.Valid() || a.Status != plannedactions.ActionStatusPlannedOnly || a.Payload == nil {
			return empty, errors.New("invalid dry-run action")
		}
		if a.Kind != plannedactions.ActionKindSubmitReview && a.Payload.Event != "" {
			return empty, errors.New("unexpected event on non-review action")
		}
		ids[a.ID] = true
		switch a.Kind {
		case plannedactions.ActionKindSubmitReview:
			if !a.Required || outcome != "" || !a.Payload.Event.Valid() {
				return empty, errors.New("invalid or conflicting review events")
			}
			outcome, _ = reviewplan.OutcomeFromReviewEvent(a.Payload.Event)
		case plannedactions.ActionKindRollupComment:
			if !a.Required || len(r.Actions) != 1 {
				return empty, errors.New("unexpected rollup action")
			}
			outcome = reviewplan.OutcomeNothingToReview
		case plannedactions.ActionKindInlineComment:
			if a.FindingID == "" || inline[a.FindingID] {
				return empty, errors.New("invalid inline finding reference")
			}
			inline[a.FindingID] = true
		case plannedactions.ActionKindResolveThread, plannedactions.ActionKindThreadReply:
			// Existing thread actions do not change the event.
		}
	}
	if outcome == "" {
		return empty, errors.New("report has no effective review event")
	}
	run := reviewplan.RunSummary{ThreadAnalysisFailures: r.Summary.Run.ThreadAnalysisFailures}
	for _, f := range run.ThreadAnalysisFailures {
		if strings.TrimSpace(f.ThreadID) == "" {
			return empty, errors.New("missing thread identity")
		}
	}
	for _, c := range r.Summary.Run.ReviewerCoverage {
		if strings.TrimSpace(c.AgentID) == "" || strings.TrimSpace(c.Status) == "" {
			return empty, errors.New("missing reviewer coverage metadata")
		}
		run.ReviewerCoverage = append(run.ReviewerCoverage, reviewplan.ReviewerCoverageSummary{AgentID: c.AgentID, Status: c.Status, Scope: c.Scope, InspectedFiles: c.InspectedFiles, RelocationReviewedFiles: c.RelocationReviewedFiles, SkippedFiles: c.SkippedFiles, MissingFiles: c.MissingFiles})
	}
	failed := make(map[string]bool)
	if r.Context != nil {
		for _, id := range r.Context.FailedReviewers {
			if strings.TrimSpace(id) == "" || failed[id] {
				return empty, errors.New("missing or duplicate failed reviewer ID")
			}
			failed[id] = true
			run.ReviewerFailures = append(run.ReviewerFailures, reviewplan.ReviewerFailureSummary{AgentID: id})
		}
	}
	produced := reviewplan.ReviewersProducedResults(run.ReviewerCoverage)
	for _, id := range r.Summary.Run.SelectedReviewers {
		if _, ok := produced[id]; !ok && !failed[id] {
			return empty, errors.New("selected reviewer coverage missing")
		}
	}
	kept := 0
	reviewers := make(map[string]bool)
	for _, row := range r.Summary.Reviewers {
		if strings.TrimSpace(row.Name) == "" || reviewers[row.Name] || row.Findings == nil || *row.Findings < 0 || *row.Findings > len(r.Findings)-kept {
			return empty, errors.New("invalid reviewer finding count")
		}
		if ran, known := produced[row.Name]; row.Ran != nil && ((!known && *row.Ran) || (known && ran != *row.Ran)) {
			return empty, errors.New("reviewer status conflicts with coverage")
		}
		reviewers[row.Name] = true
		kept += *row.Findings
		if row.Ran != nil && !*row.Ran && !failed[row.Name] {
			run.ReviewerFailures = append(run.ReviewerFailures, reviewplan.ReviewerFailureSummary{AgentID: row.Name})
		}
	}
	// The findings array includes pre-deduplication rows. Without explicit
	// context we need all rows to survive or inline actions for every survivor.
	if len(r.Summary.Reviewers) == 0 {
		if r.Context != nil {
			kept = len(r.Context.RetainedIDs)
		} else if len(inline) == len(r.Findings) {
			kept = len(inline)
		}
	}
	if r.Context != nil {
		if r.Context.RetainedIDs == nil || len(r.Context.RetainedIDs) != kept {
			return empty, errors.New("retained IDs conflict with reviewer counts")
		}
		retainedIDs := make(map[string]bool, kept)
		for _, id := range r.Context.RetainedIDs {
			if retainedIDs[id] {
				return empty, errors.New("duplicate retained finding ID")
			}
			retainedIDs[id] = true
		}
		for id := range inline {
			if !retainedIDs[id] {
				return empty, errors.New("inline finding excluded from decision context")
			}
		}
		inline = retainedIDs
	}
	if len(inline) > kept || (kept != len(r.Findings) && (kept == 0 || kept != len(inline))) {
		return empty, errors.New("report cannot identify the retained findings after deduplication")
	}
	retained := make([]reviewplan.DecisionFinding, 0, kept)
	seen := make(map[string]bool)
	for _, f := range r.Findings {
		if strings.TrimSpace(f.ID) == "" || seen[f.ID] || !f.Severity.Valid() {
			return empty, errors.New("invalid or duplicate finding")
		}
		seen[f.ID] = true
		if kept == len(r.Findings) || inline[f.ID] {
			retained = append(retained, f)
		}
		delete(inline, f.ID)
	}
	if len(inline) != 0 || len(retained) != kept {
		return empty, errors.New("inline actions and retained findings disagree")
	}
	// Only an explicit guidance failure supports a finding-free change
	// request. Coverage gaps alone can withhold approval but cannot demand changes.
	p, err := reviewplan.ExplainDecision(outcome, retained, run, r.Context != nil && r.Context.GuidanceUnavailable)
	if err != nil {
		return empty, err
	}
	// Without context, even a visible failure cannot prove that every
	// inspection gap survived. Only approval and no-diff exclude gaps.
	if r.Context == nil && (outcome == reviewplan.OutcomeComment || outcome == reviewplan.OutcomeRequestChanges) {
		return empty, errors.New("missing explicit inspection state: save a report with --include-decision-context")
	}
	if r.Context != nil {
		c := r.Context
		coverage, threads := inspectionRecords(r.Summary.Run)
		if !slices.EqualFunc(coverage, c.Coverage, func(a, b coverageRecord) bool {
			return a.AgentID == b.AgentID && a.Status == b.Status && slices.Equal(a.Scope, b.Scope)
		}) || !slices.Equal(threads, c.FailedThreads) {
			return empty, errors.New("inspection records conflict with decision context")
		}
		if c.Command != "review" && c.Command != "preflight" {
			return empty, errors.New("missing or unknown review command")
		}
		if c.Incomplete == nil || p.Incomplete != *c.Incomplete || (r.Run.Outcome == "incomplete") != (c.Command == "preflight" && *c.Incomplete) {
			return empty, errors.New("inspection state conflicts with decision context")
		}
	} else if r.Run.Outcome == "incomplete" {
		// A legacy incomplete preflight and a resumed dry run with a gap
		// have indistinguishable metadata but different exit semantics.
		if p.Incomplete || (outcome != reviewplan.OutcomeNothingToReview && outcome != reviewplan.OutcomeApproved) {
			return empty, errors.New("ambiguous incomplete run: save a report with --include-decision-context")
		}
		r.Run.Outcome = "dry_run"
	}
	return p, nil
}

var stepLabels = map[string]string{
	"repair":                 "Repair the defect",
	"supply_evidence":        "Supply the missing evidence",
	"unclassified":           "Inspect the unclassified findings",
	"investigate_inspection": "Investigate incomplete inspection",
	"advisory":               "Consider optional suggestions",
	"no_findings":            "No required changes reported",
	"no_diff":                "No changes to review",
	"already_approved":       "Already approved. No new review ran",
	"prior_review":           "No new review ran. Check the prior decision",
	"approval_override":      "Explicit approval override. No new review ran",
}

// RenderPreviewText writes only the next steps, pins and supporting identifiers.
func RenderPreviewText(w io.Writer, p reviewplan.DecisionPreview) error {
	if len(p.Next) == 0 {
		return errors.New("missing preview action")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s · %s\n", p.Outcome, stepLabels[p.Next[0].Action])
	if p.HeadSHA != "" {
		fmt.Fprintf(&b, "Head %s\n", p.HeadSHA)
	}
	if p.BaseSHA != "" {
		fmt.Fprintf(&b, "Base %s\n", p.BaseSHA)
	}
	for i, step := range p.Next {
		if i != 0 {
			fmt.Fprintln(&b, stepLabels[step.Action])
		}
		if step.Reason == "guidance_unavailable" {
			fmt.Fprintln(&b, "  Repository guidance was unavailable. Restore access and rerun the review.")
		}
		for _, item := range []struct {
			name string
			ids  []string
		}{{"Findings", step.FindingIDs}, {"Reviewers", step.ReviewerIDs}, {"Threads", step.ThreadIDs}} {
			if len(item.ids) > 0 {
				fmt.Fprintf(&b, "  %s %q\n", item.name, item.ids)
			}
		}
	}
	fmt.Fprintf(&b, "Optional findings %d\n", p.AdvisoryCount)
	if p.FailOnTriggered {
		fmt.Fprintln(&b, "The recorded severity threshold was reached.")
	}
	_, err := io.WriteString(w, b.String())
	return err
}
