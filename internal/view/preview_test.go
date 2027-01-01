package view

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/open-cli-collective/codereview-cli/internal/ledger"
	"github.com/open-cli-collective/codereview-cli/internal/pipeline"
	"github.com/open-cli-collective/codereview-cli/internal/review"
	"github.com/open-cli-collective/codereview-cli/internal/reviewplan"
)

const previewHead = "1111111111111111111111111111111111111111"
const previewBase = "2222222222222222222222222222222222222222"

func dryReport(t *testing.T, req reviewplan.Request, failOn bool, withContext ...bool) []byte {
	t.Helper()
	req.PostMode = reviewplan.PostModeDryRun
	req.HeadSHA = previewHead
	req.FindingReviewers = make(map[review.FindingID]string)
	for _, f := range req.Findings {
		req.FindingReviewers[f.ID] = "checks"
	}
	next := 0
	req.NewActionID = func(_ reviewplan.ActionKind) (string, error) { next++; return fmt.Sprintf("a%d", next), nil }
	plan, err := reviewplan.Build(req)
	if err != nil {
		t.Fatal(err)
	}
	result := pipeline.Result{Run: ledger.Run{PostMode: ledger.PostModeDryRun, RunID: "fixture"}, ReviewBaseSHA: previewBase, ReviewHeadSHA: previewHead, Plan: plan, Rollup: req.Rollup, FailOnTriggered: failOn}
	if req.Preflight && plan.Incomplete {
		outcome := ledger.OutcomeIncomplete
		result.Run.Outcome = &outcome
	}
	v, err := NewReviewDryRun(result)
	if err != nil {
		t.Fatal(err)
	}
	if len(withContext) != 0 && withContext[0] {
		v.IncludeDecisionContext(result, req.Preflight)
	}
	var out bytes.Buffer
	if err := RenderReviewDryRunJSON(&out, v); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func previewFinding(id string, sev review.Severity) review.Finding {
	return review.Finding{ID: review.FindingID(id), FilePath: "a.go", Body: "supply evidence (must not be classified from body)", Severity: sev, Anchor: review.Anchor{Kind: review.AnchorKindFile}}
}

func TestPreviewReplaysPlannerWithoutChangingReport(t *testing.T) {
	major := previewFinding("m", review.SeverityMajor)
	blocking := previewFinding("b", review.SeverityBlocking)
	minor := previewFinding("n", review.SeverityMinor)
	failure := reviewplan.RunSummary{SelectedReviewers: []string{"reader"}, ReviewerCoverage: []reviewplan.ReviewerCoverageSummary{{AgentID: "reader", Status: "incomplete_failed"}}, ReviewerFailures: []reviewplan.ReviewerFailureSummary{{AgentID: "reader", Error: "private diagnostic"}}, ThreadAnalysisFailures: []reviewplan.ThreadAnalysisFailureSummary{{ThreadID: "t", Error: "private diagnostic"}}}
	inspect := reviewplan.NextStep{Action: "investigate_inspection", ReviewerIDs: []string{"reader"}, ThreadIDs: []string{"t"}}
	complete := reviewplan.RunSummary{ReviewerCoverage: []reviewplan.ReviewerCoverageSummary{{AgentID: "checks", Status: "complete_broad"}}}
	optional := reviewplan.NextStep{Action: "advisory", FindingIDs: []string{"n"}}
	for _, tt := range []struct {
		name               string
		req                reviewplan.Request
		outcome            string
		next               []reviewplan.NextStep
		failOn, incomplete bool
	}{
		{"clean", reviewplan.Request{}, "approved", []reviewplan.NextStep{{Action: "no_findings"}}, false, false},
		{"empty diff", reviewplan.Request{NoDiff: true}, "nothing_to_review", []reviewplan.NextStep{{Action: "no_diff"}}, false, false},
		{"optional", reviewplan.Request{Findings: []review.Finding{minor}}, "approved", []reviewplan.NextStep{optional}, true, false},
		{"forced comment", reviewplan.Request{RunSummary: complete, Findings: []review.Finding{minor}, EventOptions: reviewplan.EventOptions{PostingIdentityIsPRAuthor: true}}, "comment", []reviewplan.NextStep{optional}, false, false},
		{"softened major", reviewplan.Request{RunSummary: complete, Findings: []review.Finding{major}, EventOptions: reviewplan.EventOptions{MajorEventRequestsChanges: true}, Rollup: review.Rollup{ReviewEvent: review.ReviewEventComment}}, "comment", []reviewplan.NextStep{{Action: "unclassified", FindingIDs: []string{"m"}}}, false, false},
		{"blocked", reviewplan.Request{Findings: []review.Finding{blocking}, Rollup: review.Rollup{ReviewEvent: review.ReviewEventApprove}}, "request_changes", []reviewplan.NextStep{{Action: "unclassified", FindingIDs: []string{"b"}}}, true, false},
		{"mixed", reviewplan.Request{Findings: []review.Finding{blocking, minor}, RunSummary: failure}, "request_changes", []reviewplan.NextStep{inspect, {Action: "unclassified", FindingIDs: []string{"b"}}, optional}, true, true},
		{"failed preflight", reviewplan.Request{Preflight: true, RunSummary: failure}, "comment", []reviewplan.NextStep{inspect}, false, true},
		{"coverage", reviewplan.Request{RunSummary: reviewplan.RunSummary{ReviewerCoverage: []reviewplan.ReviewerCoverageSummary{{AgentID: "partial", Status: "incomplete_skipped"}}}}, "comment", []reviewplan.NextStep{{Action: "investigate_inspection", ReviewerIDs: []string{"partial"}}}, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			raw := dryReport(t, tt.req, tt.failOn, tt.req.Preflight || tt.outcome == "comment" || tt.outcome == "request_changes")
			snapshot := bytes.Clone(raw)
			got, err := DecodePreview(raw)
			if err != nil {
				t.Fatalf("%v: %s", err, raw)
			}
			if !bytes.Equal(snapshot, raw) || got.SchemaVersion != 1 || got.Outcome != tt.outcome || !reflect.DeepEqual(got.Next, tt.next) || got.HeadSHA != previewHead || got.BaseSHA != previewBase || got.Incomplete != tt.incomplete || got.FailOnTriggered != tt.failOn {
				t.Fatalf("preview = %#v, want %s %#v", got, tt.outcome, tt.next)
			}
			withIDs, err := DecodePreview(dryReport(t, tt.req, tt.failOn, true))
			if err != nil || !reflect.DeepEqual(withIDs, got) {
				t.Fatalf("preview with context = %#v, %v", withIDs, err)
			}
			var text bytes.Buffer
			if err := RenderPreviewText(&text, got); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(text.String(), "private diagnostic") || strings.Contains(text.String(), "classified from body") || !strings.Contains(text.String(), previewHead) || !strings.Contains(text.String(), previewBase) {
				t.Fatalf("unexpected text %s", text.String())
			}
		})
	}
}

func TestPreviewUsesKeptIDsOnly(t *testing.T) {
	req := reviewplan.Request{
		ProviderCaps: reviewplan.ProviderCaps{NativeFileLevelComments: true},
		Diff:         reviewplan.Diff{Files: []reviewplan.DiffFile{{Path: "a.go"}}},
		Findings:     []review.Finding{previewFinding("before", review.SeverityMajor), previewFinding("after", review.SeverityMinor)},
		Rollup:       review.Rollup{OrderedFindings: []review.FindingID{"after"}, DedupeLog: []review.DedupeEntry{{Kept: "after", Dropped: []review.FindingID{"before"}}}},
	}
	data := dryReport(t, req, true)
	got, err := DecodePreview(data)
	if err != nil || got.AdvisoryCount != 1 || got.Next[0].FindingIDs[0] != "after" || !got.FailOnTriggered || got.Outcome != "approved" {
		t.Fatalf("preview = %#v, %v", got, err)
	}
	req.ProviderCaps.NativeFileLevelComments = false
	if _, err = DecodePreview(dryReport(t, req, true)); err == nil {
		t.Fatal("accepted ambiguous rollup-only identity")
	}
	raw := dryReport(t, req, true, true)
	withIDs, err := DecodePreview(raw)
	if err != nil || !reflect.DeepEqual(withIDs, got) {
		t.Fatalf("rollup-only preview = %#v, %v", withIDs, err)
	}
	var report ReviewDryRun
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]string{{}, {"missing"}, {"after", "after"}, {"before"}} {
		report.DecisionContext.RetainedIDs = bad
		changed, err := json.Marshal(report)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := DecodePreview(changed); err == nil {
			t.Fatalf("accepted conflicting retained IDs %s", bad)
		}
	}
}

func TestPreviewClassifiesOnlyStructuredKinds(t *testing.T) {
	req := reviewplan.Request{Findings: []review.Finding{previewFinding("repair", review.SeverityMajor), previewFinding("prove", review.SeverityBlocking), previewFinding("other", review.SeverityMajor)}}
	var report map[string]any
	if err := json.Unmarshal(dryReport(t, req, false, true), &report); err != nil {
		t.Fatal(err)
	}
	for i, k := range []string{"defect", "evidence", "unknown"} {
		report["findings"].([]any)[i].(map[string]any)["kind"] = k
	}
	data, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	p, err := DecodePreview(data)
	want := []reviewplan.NextStep{{Action: "repair", FindingIDs: []string{"repair"}}, {Action: "supply_evidence", FindingIDs: []string{"prove"}}, {Action: "unclassified", FindingIDs: []string{"other"}}}
	if err != nil || !reflect.DeepEqual(p.Next, want) {
		t.Fatalf("preview = %#v, %v", p, err)
	}
}

func TestPreviewSavedGates(t *testing.T) {
	for _, tt := range []struct {
		status, decision, outcome string
		posted                    int
		action                    string
	}{
		{"approval_override_executed", "approval_override", "approved", 1, "approval_override"},
		{"early_exit", "early_exit", "approved", 0, "already_approved"},
		{"early_exit", "early_exit", "", 0, "prior_review"},
		{"approval_override_executed", "approval_override", "failed", 0, ""},
		{"continue", "fresh", "approved", 1, ""},
	} {
		r := ReviewLive{Run: ReviewRun{Outcome: tt.outcome}, Status: tt.status, Decision: tt.decision, Message: "review already approved", Outbox: ReviewOutbox{Outcome: tt.outcome, Posted: tt.posted}}
		data, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		p, err := DecodePreview(data)
		if tt.action == "" {
			if err == nil {
				t.Fatal("accepted an unsupported gate")
			}
			continue
		}
		if err != nil || p.Next[0].Action != tt.action || p.HeadSHA != "" {
			t.Fatalf("gate = %#v, %v", p, err)
		}
	}
}

func TestPreviewIdentifiesFailureWithoutCoverageRow(t *testing.T) {
	req := reviewplan.Request{RunSummary: reviewplan.RunSummary{SelectedReviewers: []string{"checker"}, ReviewerFailures: []reviewplan.ReviewerFailureSummary{{AgentID: "checker", Error: "unavailable"}}}}
	p, err := DecodePreview(dryReport(t, req, false, true))
	if err != nil || !p.Incomplete || !reflect.DeepEqual(p.Next, []reviewplan.NextStep{{Action: "investigate_inspection", ReviewerIDs: []string{"checker"}}}) {
		t.Fatalf("preview = %#v, %v", p, err)
	}
}

func TestPreviewPreservesPlannedThreadWrites(t *testing.T) {
	req := reviewplan.Request{
		ProviderCaps:    reviewplan.ProviderCaps{ThreadResolution: true},
		AwaitingThreads: []reviewplan.AwaitingThread{{ThreadID: "waiting", Path: "doc.md", Body: "old behavior"}},
		Findings:        []review.Finding{previewFinding("note", review.SeverityMinor)},
		RunSummary:      reviewplan.RunSummary{ReviewerCoverage: []reviewplan.ReviewerCoverageSummary{{AgentID: "checks", Status: "complete_broad"}}},
	}
	original, withContext := dryReport(t, req, true), dryReport(t, req, true, true)
	p, err := DecodePreview(withContext)
	if err != nil || p.Outcome != "approved" || !p.FailOnTriggered {
		t.Fatalf("preview = %#v, %v", p, err)
	}
	var before, after map[string]any
	if err := json.Unmarshal(original, &before); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(withContext, &after); err != nil {
		t.Fatal(err)
	}
	delete(after, "decision_context")
	if !reflect.DeepEqual(before, after) || !bytes.Contains(original, []byte("resolve_thread")) || !bytes.Contains(original, []byte("thread_reply")) {
		t.Fatalf("expected unchanged report with reply and resolution, got %s", withContext)
	}
}

func TestPreviewGateRequiresRecordedCompletion(t *testing.T) {
	for _, field := range []string{"run", "exit_code", "pending", "posted", "failed_terminal", "aborted"} {
		data, err := json.Marshal(ReviewLive{Status: "early_exit", Decision: "early_exit", PriorApproval: true})
		if err != nil {
			t.Fatal(err)
		}
		var report map[string]any
		if err := json.Unmarshal(data, &report); err != nil {
			t.Fatal(err)
		}
		target := report
		if field != "run" {
			target = report["outbox"].(map[string]any)
		}
		for _, missing := range []bool{true, false} {
			if missing {
				delete(target, field)
			} else {
				target[field] = nil
			}
			b, err := json.Marshal(report)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := DecodePreview(b); err == nil {
				t.Fatalf("accepted missing or null %s", field)
			}
		}
	}
}

func TestPreviewAbbreviatedRevisionsAndGuidance(t *testing.T) {
	raw := dryReport(t, reviewplan.Request{RepoGuidanceUnavailable: true}, false, true)
	raw = bytes.ReplaceAll(raw, []byte(previewHead), []byte("abcdef0"))
	raw = bytes.ReplaceAll(raw, []byte(previewBase), []byte("abcde123"))
	p, err := DecodePreview(raw)
	if err != nil || p.HeadSHA != "abcdef0" || p.BaseSHA != "abcde123" {
		t.Fatalf("%#v %v", p, err)
	}
	var text bytes.Buffer
	if err := RenderPreviewText(&text, p); err != nil || !strings.Contains(text.String(), "Repository guidance was unavailable") {
		t.Fatalf("guidance text %s: %v", text.String(), err)
	}
	encoded, err := json.Marshal(p)
	if err != nil || !bytes.Contains(encoded, []byte(`"reason":"guidance_unavailable"`)) {
		t.Fatalf("guidance JSON %s: %v", encoded, err)
	}
	raw = bytes.ReplaceAll(raw, []byte("guidance_unavailable"), []byte("unknown"))
	if _, err := DecodePreview(raw); err == nil {
		t.Fatal("accepted unsupported change request")
	}
}

func TestPreviewRequiresIndependentInspectionEvidence(t *testing.T) {
	for _, req := range []reviewplan.Request{{}, {RepoGuidanceUnavailable: true}} {
		raw := dryReport(t, req, false)
		raw = bytes.ReplaceAll(raw, []byte(`"approve"`), []byte(`"request_changes"`))
		if _, err := DecodePreview(raw); err == nil {
			t.Fatal("accepted unexplained change request")
		}
	}
}
func TestPreviewResumedEmptyDiff(t *testing.T) {
	raw := dryReport(t, reviewplan.Request{NoDiff: true}, false)
	var report ReviewDryRun
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatal(err)
	}
	report.Run.Outcome = "incomplete"
	b, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodePreview(b)
	if err != nil || got.SourceOutcome != "dry_run" || got.Incomplete || got.Outcome != "nothing_to_review" {
		t.Fatalf("%#v %v", got, err)
	}
}

func TestPreviewLegacyNonemptyRetry(t *testing.T) {
	for _, sev := range []review.Severity{review.SeverityMinor, review.SeverityMajor} {
		req := reviewplan.Request{Findings: []review.Finding{previewFinding("one", sev)}, RunSummary: reviewplan.RunSummary{SelectedReviewers: []string{"checks"}, ReviewerCoverage: []reviewplan.ReviewerCoverageSummary{{AgentID: "checks", Status: "complete_broad"}}}}
		var report ReviewDryRun
		if err := json.Unmarshal(dryReport(t, req, false), &report); err != nil {
			t.Fatal(err)
		}
		report.Run.Outcome = "incomplete"
		b, err := json.Marshal(report)
		if err != nil {
			t.Fatal(err)
		}
		got, err := DecodePreview(b)
		if sev == review.SeverityMajor {
			if err == nil {
				t.Fatal("accepted ambiguous legacy comment")
			}
		} else if err != nil || got.Incomplete || got.SourceOutcome != "dry_run" {
			t.Fatalf("retry %#v %v", got, err)
		}
	}
	req := reviewplan.Request{Preflight: true, RunSummary: reviewplan.RunSummary{ReviewerCoverage: []reviewplan.ReviewerCoverageSummary{{AgentID: "checks", Status: "incomplete_failed"}}}}
	data := dryReport(t, req, false, true)
	got, err := DecodePreview(data)
	if err != nil || !got.Incomplete || got.SourceOutcome != "incomplete" {
		t.Fatalf("preflight %#v %v", got, err)
	}
	if _, err := DecodePreview(bytes.ReplaceAll(data, []byte(`"comment"`), []byte(`"request_changes"`))); err == nil {
		t.Fatal("coverage gap cannot justify a change request")
	}
}

func TestPreviewSeparatesSourceFromCoverage(t *testing.T) {
	req := reviewplan.Request{RunSummary: reviewplan.RunSummary{SelectedReviewers: []string{"checks"}, ReviewerCoverage: []reviewplan.ReviewerCoverageSummary{{AgentID: "checks", Status: "incomplete_skipped"}}}}
	for _, preflight := range []bool{false, true} {
		req.Preflight = preflight
		got, err := DecodePreview(dryReport(t, req, false, true))
		if err != nil || !got.Incomplete || (got.SourceOutcome == "incomplete") != preflight {
			t.Fatalf("%#v %v", got, err)
		}
	}
	req.Preflight = false
	var report ReviewDryRun
	if err := json.Unmarshal(dryReport(t, req, false), &report); err != nil {
		t.Fatal(err)
	}
	for _, stale := range []bool{true, false} {
		if stale {
			report.Run.Outcome = "incomplete"
		} else {
			report.Run.Outcome = "dry_run"
			report.Summary.Run.ReviewerCoverage = nil
		}
		raw, err := json.Marshal(report)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := DecodePreview(raw); err == nil {
			t.Fatal("accepted ambiguous legacy coverage")
		}
	}
}

func TestPreviewRequiresConsistentCommentCoverage(t *testing.T) {
	for _, test := range []struct{ id, status string }{{"unassigned", "incomplete_skipped"}, {"checks", "complete_constrained"}} {
		req := reviewplan.Request{EventOptions: reviewplan.EventOptions{PostingIdentityIsPRAuthor: true}, RunSummary: reviewplan.RunSummary{ReviewerCoverage: []reviewplan.ReviewerCoverageSummary{{AgentID: test.id, Status: test.status}}}}
		if test.id == "checks" {
			req.RunSummary.SelectedReviewers = []string{test.id}
		}
		raw := dryReport(t, req, false, true)
		got, err := DecodePreview(raw)
		if err != nil || got.Outcome != "comment" || got.Incomplete != (test.id == "unassigned") {
			t.Fatalf("%#v %v", got, err)
		}
		var report ReviewDryRun
		if err := json.Unmarshal(raw, &report); err != nil {
			t.Fatal(err)
		}
		if test.id == "checks" {
			*report.Summary.Reviewers[0].Ran = false
		} else {
			report.Summary.Run.ReviewerCoverage = nil
		}
		data, err := json.Marshal(report)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := DecodePreview(data); err == nil {
			t.Fatalf("accepted inconsistent coverage for %s", test.id)
		}
	}
}

func TestPreviewRejectsTruncatedCoverage(t *testing.T) {
	for _, context := range []bool{true, false} {
		req := reviewplan.Request{Preflight: true, RunSummary: reviewplan.RunSummary{SelectedReviewers: []string{"checks"}, ReviewerCoverage: []reviewplan.ReviewerCoverageSummary{{AgentID: "checks", Status: "complete_broad"}}}}
		if !context {
			req.RunSummary.ReviewerCoverage = append(req.RunSummary.ReviewerCoverage, reviewplan.ReviewerCoverageSummary{AgentID: "unassigned", Status: "incomplete_skipped"})
		}
		var report ReviewDryRun
		if err := json.Unmarshal(dryReport(t, req, false, context), &report); err != nil {
			t.Fatal(err)
		}
		if context {
			report.Summary.Run.ReviewerCoverage = nil
			report.Summary.Reviewers[0].Ran = nil
		} else {
			report.Summary.Run.ReviewerCoverage = report.Summary.Run.ReviewerCoverage[:1]
		}
		data, err := json.Marshal(report)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := DecodePreview(data); err == nil {
			t.Fatalf("accepted truncated coverage, context=%v", context)
		}
	}
}

func TestPreviewCompleteRowsCannotRuleOutLostUnassignedScope(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		req := reviewplan.Request{RunSummary: reviewplan.RunSummary{
			SelectedReviewers: []string{"checks"},
			ReviewerCoverage:  []reviewplan.ReviewerCoverageSummary{{AgentID: "checks", Status: "complete_broad"}, {AgentID: "unassigned", Status: "incomplete_unassigned"}},
		}}
		if blocked {
			req.Findings = []review.Finding{previewFinding("one", review.SeverityBlocking)}
		}
		for _, context := range []bool{true, false} {
			raw := dryReport(t, req, false, context)
			got, err := DecodePreview(raw)
			if !context && err == nil {
				t.Fatal("accepted context-free comment or change request")
			}
			if context && (err != nil || !got.Incomplete) {
				t.Fatalf("%#v %v", got, err)
			}
			var report ReviewDryRun
			if err := json.Unmarshal(raw, &report); err != nil {
				t.Fatal(err)
			}
			report.Summary.Run.ReviewerCoverage = report.Summary.Run.ReviewerCoverage[:1]
			data, err := json.Marshal(report)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := DecodePreview(data); err == nil {
				t.Fatal("accepted lost unassigned scope")
			}
		}
	}
}

func TestPreviewRejectsOneLostGapAmongSeveral(t *testing.T) {
	req := reviewplan.Request{RunSummary: reviewplan.RunSummary{
		ReviewerFailures:       []reviewplan.ReviewerFailureSummary{{AgentID: "failed"}},
		ReviewerCoverage:       []reviewplan.ReviewerCoverageSummary{{AgentID: "failed", Status: "incomplete_failed"}, {AgentID: "unassigned", Status: "incomplete_unassigned"}},
		ThreadAnalysisFailures: []reviewplan.ThreadAnalysisFailureSummary{{ThreadID: "thread"}},
	}}
	raw := dryReport(t, req, false, true)
	if got, err := DecodePreview(raw); err != nil || !got.Incomplete {
		t.Fatalf("%#v %v", got, err)
	}
	for _, dropThread := range []bool{true, false} {
		var report ReviewDryRun
		if err := json.Unmarshal(raw, &report); err != nil {
			t.Fatal(err)
		}
		if dropThread {
			report.Summary.Run.ThreadAnalysisFailures = nil
		} else {
			report.Summary.Run.ReviewerCoverage = report.Summary.Run.ReviewerCoverage[:1]
		}
		data, err := json.Marshal(report)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := DecodePreview(data); err == nil {
			t.Fatal("accepted a lost gap")
		}
	}
}

func TestPreviewRejectsLostScopeAndInspection(t *testing.T) {
	req := reviewplan.Request{RunSummary: reviewplan.RunSummary{SelectedReviewers: []string{"checks"}, ReviewerCoverage: []reviewplan.ReviewerCoverageSummary{{AgentID: "checks", Status: "complete_broad", Scope: []string{"main.go"}, InspectedFiles: []string{"main.go"}}}}}
	raw := dryReport(t, req, false, true)
	if _, err := DecodePreview(raw); err != nil {
		t.Fatal(err)
	}
	var report ReviewDryRun
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatal(err)
	}
	row := &report.Summary.Run.ReviewerCoverage[0]
	row.Scope, row.InspectedFiles = nil, nil
	data, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodePreview(data); err == nil {
		t.Fatal("accepted missing scope and inspection")
	}
}
