package reviewplan

import (
	"errors"
	"strings"

	"github.com/open-cli-collective/codereview-cli/internal/review"
)

// DecisionPreview is a local explanation of a completed plan. Nothing here
// participates in choosing the event, merging findings or creating actions.
type DecisionPreview struct {
	SourceOutcome   string     `json:"source_outcome,omitempty"`
	SchemaVersion   int        `json:"schema_version"`
	HeadSHA         string     `json:"head_sha,omitempty"`
	BaseSHA         string     `json:"base_sha,omitempty"`
	Outcome         string     `json:"outcome"`
	Incomplete      bool       `json:"incomplete"`
	FailOnTriggered bool       `json:"fail_on_triggered"`
	AdvisoryCount   int        `json:"advisory_count"`
	Next            []NextStep `json:"next"`
}

// NextStep references the evidence for one next action, without any review prose.
type NextStep struct {
	Reason      string   `json:"reason,omitempty"`
	Action      string   `json:"action"`
	FindingIDs  []string `json:"finding_ids,omitempty"`
	ReviewerIDs []string `json:"reviewer_ids,omitempty"`
	ThreadIDs   []string `json:"thread_ids,omitempty"`
}

// DecisionFinding contains only the fields needed to explain a retained finding.
// Kind is optional. Neither a file name nor a reviewer's identity implies intent.
type DecisionFinding struct {
	ID       string          `json:"id"`
	Severity review.Severity `json:"severity"`
	Kind     string          `json:"kind,omitempty"`
}

// ExplainDecision projects the effective event, including any policy downgrade.
// The caller supplies retained findings only, including rollup-only items.
func ExplainDecision(outcome Outcome, findings []DecisionFinding, run RunSummary, guidanceUnavailable bool) (DecisionPreview, error) {
	p := DecisionPreview{SchemaVersion: 1, Outcome: string(outcome)}
	if !outcome.Valid() {
		return DecisionPreview{}, errors.New("invalid review outcome")
	}
	inspect := NextStep{Action: "investigate_inspection"}
	if guidanceUnavailable {
		inspect.Reason = "guidance_unavailable"
	}
	reviewers := make(map[string]bool)
	addReviewer := func(id string) {
		if !reviewers[id] {
			inspect.ReviewerIDs = append(inspect.ReviewerIDs, id)
			reviewers[id] = true
		}
	}
	for _, c := range run.ReviewerCoverage {
		if !coverageStatusComplete(c.Status) {
			addReviewer(c.AgentID)
		} else if len(c.SkippedFiles) > 0 || len(c.MissingFiles) > 0 || len(uninspectedFiles([]ReviewerCoverageSummary{c})) > 0 {
			return DecisionPreview{}, errors.New("complete reviewer coverage includes skipped or missing files")
		}
	}
	for _, f := range run.ReviewerFailures {
		addReviewer(f.AgentID)
	}
	for _, f := range run.ThreadAnalysisFailures {
		inspect.ThreadIDs = append(inspect.ThreadIDs, f.ThreadID)
	}
	p.Incomplete = guidanceUnavailable || len(inspect.ReviewerIDs) > 0 || len(inspect.ThreadIDs) > 0
	if outcome == OutcomeNothingToReview {
		if p.Incomplete || len(findings) != 0 {
			return DecisionPreview{}, errors.New("empty diff conflicts with review evidence")
		}
		p.Next = []NextStep{{Action: "no_diff"}}
		return p, nil
	}
	if p.Incomplete {
		if outcome == OutcomeApproved {
			return DecisionPreview{}, errors.New("approval conflicts with incomplete inspection")
		}
		p.Next = append(p.Next, inspect)
	}

	repair := NextStep{Action: "repair"}
	evidence := NextStep{Action: "supply_evidence"}
	unknown := NextStep{Action: "unclassified"}
	optional := NextStep{Action: "advisory"}
	seen := make(map[string]bool)
	for _, f := range findings {
		if strings.TrimSpace(f.ID) == "" || seen[f.ID] || !f.Severity.Valid() {
			return DecisionPreview{}, errors.New("invalid or duplicate retained finding")
		}
		seen[f.ID] = true
		if !f.Severity.AtLeast(review.SeverityMajor) {
			optional.FindingIDs = append(optional.FindingIDs, f.ID)
			continue
		}
		if outcome == OutcomeApproved || (f.Severity == review.SeverityBlocking && outcome != OutcomeRequestChanges) {
			return DecisionPreview{}, errors.New("effective event conflicts with retained severity")
		}
		switch f.Kind {
		case "defect":
			repair.FindingIDs = append(repair.FindingIDs, f.ID)
		case "evidence":
			evidence.FindingIDs = append(evidence.FindingIDs, f.ID)
		default:
			unknown.FindingIDs = append(unknown.FindingIDs, f.ID)
		}
	}
	p.AdvisoryCount = len(optional.FindingIDs)
	if guidanceUnavailable && (outcome != OutcomeRequestChanges || len(findings) != 0) {
		return DecisionPreview{}, errors.New("review event conflicts with repository guidance state")
	}
	if outcome == OutcomeRequestChanges && p.AdvisoryCount == len(findings) && !guidanceUnavailable {
		return DecisionPreview{}, errors.New("change request has no supporting finding or inspection gap")
	}
	for _, step := range []NextStep{repair, evidence, unknown, optional} {
		if len(step.FindingIDs) > 0 {
			p.Next = append(p.Next, step)
		}
	}
	if len(p.Next) == 0 {
		p.Next = []NextStep{{Action: "no_findings"}}
	}
	return p, nil
}
