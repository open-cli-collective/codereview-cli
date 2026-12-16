package reviewplan

import (
	"fmt"
	"sort"
	"strings"

	"github.com/open-cli-collective/codereview-cli/internal/review"
)

// UnattributedReviewer labels rendered findings with no reviewer attribution.
const UnattributedReviewer = "unattributed"

const unavailableValue = "unavailable"

// Summary is the complete derived rollup metadata contract. The rendered
// rollup comment and dry-run JSON both consume this object, so they cannot
// disagree.
type Summary struct {
	Reviewers []ReviewerSummary
	Threads   ThreadCounts
	Run       RunSummary
	// Totals is derived from Run.Workstreams by Build; it lives here rather
	// than on the caller-supplied RunSummary so callers cannot populate a
	// value that Build would silently overwrite.
	Totals AggregateUsage
}

// ReviewerSummary is one reviewer row in the rollup summary table.
type ReviewerSummary struct {
	Name     string
	Findings int
}

// ReviewerCoverageSummary retains the complete path and diagnostic evidence
// for one selected reviewer. Public rollup rendering samples this evidence so
// large reviews stay readable without changing the typed source data.
type ReviewerCoverageSummary struct {
	AgentID                 string
	Status                  string
	Scope                   []string
	InspectedFiles          []string
	SkippedFiles            []string
	MissingFiles            []string
	ContextFiles            []string
	RelocationReviewedFiles []string
	Constraints             []string
	Diagnostic              string
}

// ThreadCounts summarizes PR discussion thread handling.
type ThreadCounts struct {
	Considered int
	Summarized int
	Resolved   int
}

// RunSummary is the execution metadata input for the rollup footer. Usage
// fields are nullable: nil means the adapter did not report the value.
type RunSummary struct {
	// ToolVersion is the raw version string (e.g. "0.3.63"); the renderer
	// adds the "cr " prefix.
	ToolVersion            string
	Adapter                string
	Model                  string
	PostingIdentity        string
	SelectedReviewers      []string
	ReviewerFailures       []ReviewerFailureSummary
	ThreadAnalysisFailures []ThreadAnalysisFailureSummary
	ReviewerCoverage       []ReviewerCoverageSummary
	WallDurationMS         *int64
	// Workstreams holds the stages that ran in this round; a stage skipped by
	// reuse (e.g. selection under a reused reviewer cohort) is absent rather
	// than present with empty usage, which is what lets AggregateUsage's
	// every-workstream-reports rule produce totals for the round.
	Workstreams []WorkstreamUsage
}

// ReviewerFailureSummary is a reviewer task diagnostic rendered in the rollup.
type ReviewerFailureSummary struct {
	AgentID string
	Error   string
}

// ThreadAnalysisFailureSummary identifies an existing discussion that could not
// be analyzed. Its absence from thread responses does not imply it was settled.
type ThreadAnalysisFailureSummary struct {
	ThreadID string `json:"thread_id"`
	Error    string `json:"error"`
}

// WorkstreamUsage is adapter-reported usage for one workstream: the reserved
// orchestrator stage names or a reviewer agent ID.
type WorkstreamUsage struct {
	Name          string
	Model         string
	TokensIn      *int
	TokensOut     *int
	CacheRead     *int
	CacheCreate   *int
	CacheCreate5m *int
	CacheCreate1h *int
	CostUSD       *float64
	// CostEstimated is true when CostUSD was derived from token prices because
	// the adapter did not report a real cost.
	CostEstimated     bool
	CostEstimateBasis string
	DurationMS        *int64
}

// AggregateUsage holds run-wide totals. Each field is non-nil only when every
// workstream reports it; availability is decided here in data, once, so the
// rendered footer and dry-run JSON cannot disagree.
type AggregateUsage struct {
	TokensIn          *int
	TokensOut         *int
	CacheRead         *int
	CacheCreate       *int
	CacheCreate5m     *int
	CacheCreate1h     *int
	CostUSD           *float64
	CostEstimated     bool
	CostEstimateBasis string
	ComputeDurationMS *int64
}

func (r RunSummary) hasData() bool {
	return r.ToolVersion != "" || r.Adapter != "" || r.Model != "" ||
		r.PostingIdentity != "" || len(r.SelectedReviewers) > 0 ||
		len(r.ReviewerFailures) > 0 || len(r.ThreadAnalysisFailures) > 0 || len(r.ReviewerCoverage) > 0 || r.WallDurationMS != nil ||
		len(r.Workstreams) > 0
}

func (b *builder) deriveSummary(rendered []review.Finding) Summary {
	run := b.req.RunSummary
	threads := threadSummaryCounts(b.req.ThreadActions, b.req.ProviderCaps)
	threads = addThreadCounts(threads, threadResponseSummaryCounts(b.req.ThreadResponses, b.req.ProviderCaps))
	threads = addThreadCounts(threads, threadSummaryCounts(b.approvalCloses, b.req.ProviderCaps))
	summary := Summary{
		Threads: threads,
		Run:     run,
		Totals:  aggregateUsage(run.Workstreams),
	}
	// Without any attribution data the rollup keeps its severity-table
	// shape; an all-"unattributed" reviewer table would be noise.
	if len(b.req.FindingReviewers) > 0 || len(run.SelectedReviewers) > 0 {
		summary.Reviewers = b.reviewerSummaries(rendered)
	}
	return summary
}

func addThreadCounts(left, right ThreadCounts) ThreadCounts {
	return ThreadCounts{
		Considered: left.Considered + right.Considered,
		Summarized: left.Summarized + right.Summarized,
		Resolved:   left.Resolved + right.Resolved,
	}
}

// reviewerSummaries lists every selected reviewer in selection order with its
// rendered finding count (zero included), then any attributed reviewers
// missing from the selection (sorted), then unattributed findings last.
func (b *builder) reviewerSummaries(rendered []review.Finding) []ReviewerSummary {
	counts := map[string]int{}
	unattributed := 0
	for _, finding := range rendered {
		name := b.req.FindingReviewers[finding.ID]
		if name == "" {
			unattributed++
			continue
		}
		counts[name]++
	}
	var out []ReviewerSummary
	seen := map[string]bool{}
	for _, name := range b.req.RunSummary.SelectedReviewers {
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, ReviewerSummary{Name: name, Findings: counts[name]})
		delete(counts, name)
	}
	extras := make([]string, 0, len(counts))
	for name := range counts {
		extras = append(extras, name)
	}
	sort.Strings(extras)
	for _, name := range extras {
		out = append(out, ReviewerSummary{Name: name, Findings: counts[name]})
	}
	if unattributed > 0 {
		out = append(out, ReviewerSummary{Name: UnattributedReviewer, Findings: unattributed})
	}
	return out
}

func aggregateUsage(workstreams []WorkstreamUsage) AggregateUsage {
	if len(workstreams) == 0 {
		return AggregateUsage{}
	}
	return AggregateUsage{
		TokensIn:          sumInts(workstreams, func(w WorkstreamUsage) *int { return w.TokensIn }),
		TokensOut:         sumInts(workstreams, func(w WorkstreamUsage) *int { return w.TokensOut }),
		CacheRead:         sumInts(workstreams, func(w WorkstreamUsage) *int { return w.CacheRead }),
		CacheCreate:       sumInts(workstreams, func(w WorkstreamUsage) *int { return w.CacheCreate }),
		CacheCreate5m:     sumInts(workstreams, func(w WorkstreamUsage) *int { return w.CacheCreate5m }),
		CacheCreate1h:     sumInts(workstreams, func(w WorkstreamUsage) *int { return w.CacheCreate1h }),
		CostUSD:           sumFloats(workstreams, func(w WorkstreamUsage) *float64 { return w.CostUSD }),
		CostEstimated:     allCostEstimated(workstreams),
		CostEstimateBasis: sharedCostEstimateBasis(workstreams),
		ComputeDurationMS: sumDurations(workstreams, func(w WorkstreamUsage) *int64 { return w.DurationMS }),
	}
}

func sharedCostEstimateBasis(workstreams []WorkstreamUsage) string {
	basis := ""
	for _, workstream := range workstreams {
		if !workstream.CostEstimated || workstream.CostEstimateBasis == "" {
			return ""
		}
		if basis == "" {
			basis = workstream.CostEstimateBasis
			continue
		}
		if workstream.CostEstimateBasis != basis {
			return ""
		}
	}
	return basis
}

// allCostEstimated reports whether every workstream's cost was estimated, so the
// aggregate is marked an estimate only when it is fully estimated — a mostly-real
// total is not labeled "(est.)".
func allCostEstimated(workstreams []WorkstreamUsage) bool {
	if len(workstreams) == 0 {
		return false
	}
	for _, w := range workstreams {
		if !w.CostEstimated {
			return false
		}
	}
	return true
}

func sumInts(workstreams []WorkstreamUsage, field func(WorkstreamUsage) *int) *int {
	total := 0
	for _, w := range workstreams {
		value := field(w)
		if value == nil {
			return nil
		}
		total += *value
	}
	return &total
}

func sumFloats(workstreams []WorkstreamUsage, field func(WorkstreamUsage) *float64) *float64 {
	total := 0.0
	for _, w := range workstreams {
		value := field(w)
		if value == nil {
			return nil
		}
		total += *value
	}
	return &total
}

func sumDurations(workstreams []WorkstreamUsage, field func(WorkstreamUsage) *int64) *int64 {
	var total int64
	for _, w := range workstreams {
		value := field(w)
		if value == nil {
			return nil
		}
		total += *value
	}
	return &total
}

// writeReviewerTable renders the headline per-reviewer counts.
//
// A reviewer that never produced a result must not be shown as "0". Zero
// findings and "did not run" are the same number and opposite meanings: the
// first says the code is clean, the second says nothing was examined. Rendering
// both as 0 let a run where four of five reviewers failed to start read as a
// clean review, with the failure visible only further down in the coverage
// section that a reader skimming the summary never reaches.
func writeReviewerTable(out *strings.Builder, reviewers []ReviewerSummary, coverage []ReviewerCoverageSummary) {
	produced := make(map[string]bool, len(coverage))
	for _, entry := range coverage {
		produced[entry.AgentID] = coverageResultProduced(entry.Status)
	}
	out.WriteString("| Reviewer | Findings |\n")
	out.WriteString("|----------|----------|\n")
	for _, reviewer := range reviewers {
		// Absent from coverage means nothing was reported either way; only an
		// explicit non-producing status is called out, so this cannot mask a
		// genuine zero.
		if ran, known := produced[reviewer.Name]; known && !ran {
			fmt.Fprintf(out, "| %s | ⚠️ did not run |\n", escapeCell(reviewer.Name))
			continue
		}
		fmt.Fprintf(out, "| %s | %d |\n", escapeCell(reviewer.Name), reviewer.Findings)
	}
	out.WriteString("\n")
}

func writeReviewerFailureDiagnostics(out *strings.Builder, failures []ReviewerFailureSummary) {
	if len(failures) == 0 {
		return
	}
	out.WriteString("### Reviewer Diagnostics\n\n")
	for _, failure := range failures {
		fmt.Fprintf(out, "- %s — failed: %s\n", codeSpan(failure.AgentID), escapeCell(samplePublicDiagnostic(failure.Error)))
	}
	out.WriteString("\n")
}

func writeThreadAnalysisDiagnostics(out *strings.Builder, failures []ThreadAnalysisFailureSummary) {
	if len(failures) == 0 {
		return
	}
	out.WriteString("### Unanalyzed Threads\n\n")
	examples := ThreadAnalysisFailureExamples(failures)
	out.WriteString(threadAnalysisFailureCount(len(failures)))
	if omitted := len(failures) - len(examples); omitted > 0 {
		fmt.Fprintf(out, "; showing %d examples; %d omitted", len(examples), omitted)
	}
	out.WriteString(".\n\n")
	for _, failure := range examples {
		fmt.Fprintf(out, "- %s — not analyzed: %s\n", codeSpan(failure.ThreadID), escapeCell(failure.Error))
	}
	out.WriteString("\nThese threads were left untouched. Complete failure evidence remains in the local task artifacts. Isolated analysis failures are cached on resume; use `--rerun` to retry with a fresh run.\n\n")
}

const maxPublicThreadExamples = 5

// ThreadAnalysisFailureExamples returns deterministic, bounded display samples.
// The complete typed failure collection is left unchanged for local evidence,
// JSON presentation and safe cache fingerprinting.
func ThreadAnalysisFailureExamples(failures []ThreadAnalysisFailureSummary) []ThreadAnalysisFailureSummary {
	examples := append([]ThreadAnalysisFailureSummary(nil), failures...)
	sort.Slice(examples, func(i, j int) bool {
		if examples[i].ThreadID != examples[j].ThreadID {
			return examples[i].ThreadID < examples[j].ThreadID
		}
		return examples[i].Error < examples[j].Error
	})
	if len(examples) > maxPublicThreadExamples {
		examples = examples[:maxPublicThreadExamples]
	}
	for i := range examples {
		examples[i].ThreadID = samplePublicDiagnostic(examples[i].ThreadID)
		examples[i].Error = samplePublicDiagnostic(examples[i].Error)
	}
	return examples
}

func threadAnalysisFailureCount(count int) string {
	if count == 1 {
		return "1 thread was not analyzed"
	}
	return fmt.Sprintf("%d threads were not analyzed", count)
}

// GitHub tables offer no column-width control, so variable-length values
// (paths, constraint prose) wrap mid-word and repeat per row. Coverage is
// rendered as a list instead, with bounded path examples and unknown fields
// omitted rather than rendered as "unavailable".
func writeReviewerCoverageDiagnostics(out *strings.Builder, coverage []ReviewerCoverageSummary) {
	if len(coverage) == 0 {
		return
	}
	out.WriteString("### Reviewer Coverage\n\n")
	out.WriteString("Complete coverage details are retained in the local `coverage.json` artifact.\n\n")
	for _, entry := range coverage {
		fmt.Fprintf(out, "- %s — %s", codeSpan(entry.AgentID), coverageStatusLabel(entry.Status))
		var notes []string
		if len(entry.Scope) > 0 {
			notes = append(notes, formatPathList("scope", entry.Scope))
		}
		if len(entry.InspectedFiles) > 0 {
			notes = append(notes, formatPathList("body-inspected", entry.InspectedFiles))
		}
		if len(entry.SkippedFiles) > 0 {
			notes = append(notes, formatPathList("skipped", entry.SkippedFiles))
		} else if coverageResultProduced(entry.Status) {
			notes = append(notes, "skipped: none")
		}
		if len(entry.MissingFiles) > 0 {
			notes = append(notes, formatPathList("missing", entry.MissingFiles))
		}
		if len(entry.ContextFiles) > 0 {
			notes = append(notes, formatPathList("context (not coverage)", entry.ContextFiles))
		}
		if len(entry.RelocationReviewedFiles) > 0 {
			notes = append(notes, formatPathList("relocation-impact-reviewed (not body-inspected)", entry.RelocationReviewedFiles))
		}
		if len(entry.Constraints) > 0 {
			// Constraints are independent sentences of reviewer prose; a
			// space joins them without stacking punctuation.
			notes = append(notes, "constraints: "+escapeCell(samplePublicDiagnostic(strings.Join(entry.Constraints, " "))))
		} else if coverageResultProduced(entry.Status) {
			notes = append(notes, "constraints: none")
		}
		if strings.TrimSpace(entry.Diagnostic) != "" {
			notes = append(notes, "diagnostic: "+escapeCell(samplePublicDiagnostic(entry.Diagnostic)))
		}
		if len(notes) > 0 {
			out.WriteString("; ")
			out.WriteString(strings.Join(notes, "; "))
		}
		out.WriteString("\n")
	}
	out.WriteString("\n")
}

// ReviewersProducedResults maps each reviewer to whether it actually produced
// a result. Both the rendered rollup and the JSON view derive their
// "did not run" state from this, so the two cannot disagree -- which is what
// Summary's contract promises and what a markdown-only fix would have broken.
func ReviewersProducedResults(coverage []ReviewerCoverageSummary) map[string]bool {
	produced := make(map[string]bool, len(coverage))
	for _, entry := range coverage {
		produced[entry.AgentID] = coverageResultProduced(entry.Status)
	}
	return produced
}

func coverageResultProduced(status string) bool {
	switch strings.TrimSpace(status) {
	case "complete_broad", "complete_constrained", "incomplete_skipped", "incomplete_tool":
		return true
	default:
		return false
	}
}

// coverageStatusLabel humanizes the coverage status enum; the healthy states
// stay quiet and the exceptional ones lead with a marker so they stand out
// in the list. Unknown values pass through untranslated.
func coverageStatusLabel(status string) string {
	switch status {
	case "complete_broad":
		return "complete (broad)"
	case "complete_constrained":
		return "complete (constrained)"
	case "incomplete_skipped":
		return "⚠️ incomplete (skipped files)"
	case "incomplete_tool":
		return "⚠️ incomplete (tool failure)"
	case "incomplete_failed":
		return "⚠️ failed"
	case "incomplete_unassigned":
		return "⚠️ unassigned"
	default:
		return escapeCell(status)
	}
}

// coverageStatusComplete reports whether a coverage status means the reviewer
// met its obligation. It is the single classification of the status enum: the
// approval gate and the explanation that follows it both read from here, so a
// new status cannot be complete for one and incomplete for the other. Unknown
// values are treated as incomplete, so a status added elsewhere fails toward
// withholding approval and toward being explained rather than being silently
// waved through.
func coverageStatusComplete(status string) bool {
	switch strings.TrimSpace(status) {
	case "", "complete_broad", "complete_constrained":
		return true
	default:
		return false
	}
}

// uninspectedFiles returns paths for which no reviewer supplied either body
// inspection or a valid relocation-impact review: everything any reviewer was
// accountable for, minus both forms of accepted coverage.
//
// Accountability is the reviewer's scope, not its skip list. A reviewer that
// crashed carries a scope and no file lists at all, and one that omitted a file
// from both its inspected and skipped lists carries the paths only in its
// diagnostic; reading skips alone would drop the files those two cases left
// unread, which are the cases most in need of naming.
//
// The subtraction matters in the other direction. Coverage is an obligation on
// the review rather than on each reviewer separately, so a file one reviewer
// declined and another read is covered and does not belong in this list.
// Reporting it anyway would send a reader looking for a gap already closed.
func uninspectedFiles(coverage []ReviewerCoverageSummary) []string {
	covered := map[string]bool{}
	for _, entry := range coverage {
		for _, file := range entry.InspectedFiles {
			covered[file] = true
		}
		for _, file := range entry.RelocationReviewedFiles {
			covered[file] = true
		}
	}
	seen := map[string]bool{}
	var out []string
	for _, entry := range coverage {
		// Scope is empty on the unassigned pseudo-entry, which carries its
		// paths as skips instead, so both lists feed the obligation set.
		for _, file := range append(append([]string(nil), entry.Scope...), entry.SkippedFiles...) {
			if covered[file] || seen[file] {
				continue
			}
			seen[file] = true
			out = append(out, file)
		}
	}
	sort.Strings(out)
	return out
}

// incompleteCoverageLines returns one line per reviewer whose coverage was not
// complete, carrying whichever of its diagnostic and skip list it recorded.
//
// Every such reviewer gets a line, including one whose skips another reviewer
// read and whose status therefore carries no diagnostic. That reviewer is why
// the gate fired, and the gate is per reviewer, so leaving it out is what
// produces a withheld review whose explanation is empty. Reviewers already
// named as failures are omitted so a crash is not reported twice.
//
// A skip list is spelled out only where it says something the unread-file list
// below it does not. When the two coincide, the line keeps the attribution and
// drops the paths rather than printing them twice in the same short block.
func incompleteCoverageLines(coverage []ReviewerCoverageSummary, failures []ReviewerFailureSummary, uninspected []string) []string {
	failed := make(map[string]bool, len(failures))
	for _, failure := range failures {
		failed[failure.AgentID] = true
	}
	unread := make(map[string]bool, len(uninspected))
	for _, file := range uninspected {
		unread[file] = true
	}
	var out []string
	for _, entry := range coverage {
		if coverageStatusComplete(entry.Status) || failed[entry.AgentID] {
			continue
		}
		line := fmt.Sprintf("- %s — %s", codeSpan(entry.AgentID), coverageStatusLabel(entry.Status))
		if diagnostic := strings.TrimSpace(entry.Diagnostic); diagnostic != "" {
			line += ": " + escapeCell(samplePublicDiagnostic(diagnostic))
		} else if listed := filesNotIn(entry.SkippedFiles, unread); len(listed) > 0 {
			line += "; " + formatPathList("skipped", listed)
		}
		out = append(out, line)
	}
	return out
}

func filesNotIn(files []string, exclude map[string]bool) []string {
	var out []string
	for _, file := range files {
		if !exclude[file] {
			out = append(out, file)
		}
	}
	return out
}

// writeApprovalWithheld says why an otherwise-clean review did not approve.
//
// The caller decides whether to render this: it is called exactly when the
// approve-to-comment coercion in buildReview fired, so the section can never
// disagree with the gate about whether coverage was incomplete. Deciding that
// again from the evidence would put the definition of incomplete coverage in
// two places, and the states the two definitions disagreed about are the ones
// most in need of an explanation.
//
// Something has to be said in every such run, because the two outcomes are
// otherwise indistinguishable at a glance: a review that approved and a review
// that found nothing but could not approve both render as a table of zeros,
// with the cause visible only to a reader who reaches the coverage list and
// already knows that incomplete coverage downgrades the event. Re-running does
// not clear it either, since a reviewer that declined a file declines it again,
// so a reader given no cause has no next step.
func writeApprovalWithheld(out *strings.Builder, failures []ReviewerFailureSummary, coverage []ReviewerCoverageSummary, threadFailures []ThreadAnalysisFailureSummary) {
	out.WriteString("### Approval Withheld\n\n")
	threadOnly := len(failures) == 0 && !hasIncompleteReviewerCoverage(coverage) && len(threadFailures) > 0
	if threadOnly {
		out.WriteString("No blocking or major findings were reported. Approval is withheld because existing discussions could not be analyzed:\n\n")
	} else {
		out.WriteString("No blocking or major findings were reported. Approval is withheld because at least one reviewer did not complete its assigned review obligations:\n\n")
	}
	if len(threadFailures) > 0 {
		examples := ThreadAnalysisFailureExamples(threadFailures)
		ids := make([]string, 0, len(examples))
		for _, failure := range examples {
			ids = append(ids, codeSpan(failure.ThreadID))
		}
		fmt.Fprintf(out, "- %s; examples: %s", threadAnalysisFailureCount(len(threadFailures)), strings.Join(ids, ", "))
		if omitted := len(threadFailures) - len(examples); omitted > 0 {
			fmt.Fprintf(out, "; %d omitted", omitted)
		}
		out.WriteString(".\n")
	}
	if threadOnly {
		out.WriteString("\nSee Unanalyzed Threads below for diagnostics and retry guidance.\n\n")
		return
	}
	for _, failure := range failures {
		fmt.Fprintf(out, "- %s did not produce a result: %s\n", codeSpan(failure.AgentID), escapeCell(samplePublicDiagnostic(failure.Error)))
	}
	uninspected := uninspectedFiles(coverage)
	for _, line := range incompleteCoverageLines(coverage, failures, uninspected) {
		out.WriteString(line)
		out.WriteString("\n")
	}
	if len(uninspected) > 0 {
		fmt.Fprintf(out, "- %s had no body inspection or relocation-impact review by any reviewer; %s\n", pluralFiles(len(uninspected)), formatPathExamples(uninspected))
	}
	out.WriteString("\n")
	if len(uninspected) == 0 && len(failures) == 0 {
		// Worth saying outright: the reader's next question is which file is
		// missing, and the answer is none. The gate is per reviewer while
		// coverage is per review, so a reviewer's declined file that another
		// reviewer read still withholds approval.
		out.WriteString("Every changed file was either body-inspected or received relocation-impact review by some reviewer. The withhold comes from the per-reviewer statuses above, which are evaluated one reviewer at a time.\n\n")
		return
	}
	out.WriteString("Re-running the same review may reproduce this. Closing the gap means resolving the incomplete obligations above, either by having the assigned reviewer inspect the remaining file content or establish that a certified relocation needs no body reread after its impact was reviewed.\n\n")
}

func pluralFiles(n int) string {
	return fmt.Sprintf("%d %s", n, fileNoun(n))
}

func fileNoun(n int) string {
	if n == 1 {
		return "file"
	}
	return "files"
}

// codeSpan wraps a dynamic value in a markdown code span; backticks are
// replaced so the value cannot terminate the span early.
func codeSpan(value string) string {
	value = strings.ToValidUTF8(value, "�")
	cleaned := strings.NewReplacer("`", "'", "\n", " ", "\r", " ").Replace(sanitize(value))
	return "`" + strings.TrimSpace(cleaned) + "`"
}

func pathCodeSpan(value string) string {
	value = strings.ToValidUTF8(value, "�")
	return codeSpan(redactAbsolutePaths(value))
}

const maxPublicPathExamples = 5

func formatPathList(label string, files []string) string {
	paths := append([]string(nil), files...)
	sort.Strings(paths)
	count := len(paths)
	examples := paths
	if len(examples) > maxPublicPathExamples {
		examples = examples[:maxPublicPathExamples]
	}
	result := fmt.Sprintf("%s: %d %s", label, count, fileNoun(count))
	if len(examples) > 0 {
		result += "; examples: " + pathCodeSpanList(examples)
	}
	if omitted := count - len(examples); omitted > 0 {
		result += fmt.Sprintf("; %d omitted", omitted)
	}
	return result
}

func formatPathExamples(files []string) string {
	paths := append([]string(nil), files...)
	sort.Strings(paths)
	examples := paths
	if len(examples) > maxPublicPathExamples {
		examples = examples[:maxPublicPathExamples]
	}
	result := "examples: " + pathCodeSpanList(examples)
	if omitted := len(paths) - len(examples); omitted > 0 {
		result += fmt.Sprintf("; %d omitted", omitted)
	}
	return result
}

func samplePublicDiagnostic(value string) string {
	const maxPublicDiagnosticRunes = 500
	value = strings.ToValidUTF8(value, "�")
	value = sanitize(value)
	runes := []rune(value)
	if len(runes) <= maxPublicDiagnosticRunes {
		return value
	}
	return string(runes[:maxPublicDiagnosticRunes-1]) + "…"
}

func pathCodeSpanList(values []string) string {
	spans := make([]string, 0, len(values))
	for _, value := range values {
		spans = append(spans, pathCodeSpan(value))
	}
	return strings.Join(spans, ", ")
}

func writeRunFooter(out *strings.Builder, run RunSummary, totals AggregateUsage) {
	if !run.hasData() {
		return
	}
	out.WriteString("\n---\n<details>\n<summary>Completed in ")
	out.WriteString(formatDurationMS(run.WallDurationMS))
	// The summary line has no field labels, so an unknown cost is omitted
	// rather than rendered as a bare "unavailable"; the labeled Cost row in
	// the table below still reports it.
	if totals.CostUSD != nil {
		out.WriteString(" | ")
		out.WriteString(formatUSDEst(totals.CostUSD, totals.CostEstimated))
	}
	out.WriteString(" | ")
	out.WriteString(escapeCell(orUnavailable(run.Model)))
	out.WriteString(" | cr ")
	out.WriteString(escapeCell(orUnavailable(run.ToolVersion)))
	out.WriteString("</summary>\n\n")

	out.WriteString("| Field | Value |\n|---|---|\n")
	writeFooterRow(out, "Model", orUnavailable(run.Model))
	writeFooterRow(out, "Reviewers", orUnavailable(strings.Join(run.SelectedReviewers, ", ")))
	engine := unavailableValue
	if run.Adapter != "" || run.Model != "" {
		engine = orUnavailable(run.Adapter) + " · " + orUnavailable(run.Model)
	}
	writeFooterRow(out, "Engine", engine)
	reviewedBy := unavailableValue
	if strings.TrimSpace(run.PostingIdentity) != "" {
		reviewedBy = "cr · " + run.PostingIdentity
	}
	writeFooterRow(out, "Reviewed by", reviewedBy)
	duration := formatDurationMS(run.WallDurationMS)
	if totals.ComputeDurationMS != nil {
		duration += " wall · " + formatDurationMS(totals.ComputeDurationMS) + " compute"
	}
	writeFooterRow(out, "Duration", duration)
	writeFooterRow(out, "Cost", formatUSDEst(totals.CostUSD, totals.CostEstimated))
	if totals.CostEstimated && totals.CostEstimateBasis != "" {
		writeFooterRow(out, "Pricing basis", totals.CostEstimateBasis)
	}
	tokens := unavailableValue
	if totals.TokensIn != nil || totals.TokensOut != nil {
		tokens = formatTokens(totals.TokensIn) + " in / " + formatTokens(totals.TokensOut) + " out"
	}
	writeFooterRow(out, "Tokens", tokens)

	if len(run.Workstreams) > 0 {
		out.WriteString("\n**Per-workstream usage**\n\n")
		// Nested bullets rather than an eight-column table: GitHub gives
		// tables no width control, so workstream names and headers wrap
		// mid-word. Labels make each value self-describing, so unknown
		// values stay as "unavailable" here (unlike the unlabeled summary
		// line, which omits them).
		for _, workstream := range run.Workstreams {
			fmt.Fprintf(out, "- %s — %s\n", codeSpan(workstream.Name), escapeCell(orUnavailable(workstream.Model)))
			fmt.Fprintf(out, "  - In: %s\n", formatTokens(workstream.TokensIn))
			fmt.Fprintf(out, "  - Out: %s\n", formatTokens(workstream.TokensOut))
			fmt.Fprintf(out, "  - Cache read: %s\n", formatTokens(workstream.CacheRead))
			fmt.Fprintf(out, "  - Cache create: %s\n", formatTokens(workstream.CacheCreate))
			fmt.Fprintf(out, "  - Cost: %s\n", formatUSDEst(workstream.CostUSD, workstream.CostEstimated))
			fmt.Fprintf(out, "  - Duration: %s\n", formatDurationMS(workstream.DurationMS))
		}
	}
	out.WriteString("\n</details>\n")
}

func writeFooterRow(out *strings.Builder, field, value string) {
	fmt.Fprintf(out, "| %s | %s |\n", field, escapeCell(value))
}

func orUnavailable(value string) string {
	if strings.TrimSpace(value) == "" {
		return unavailableValue
	}
	return value
}

var cellEscaper = strings.NewReplacer(
	"|", "\\|",
	"\n", " ",
	"\r", " ",
	"<", "&lt;",
	">", "&gt;",
)

// escapeCell makes a dynamic value safe for the public rollup comment:
// marker-prefix escaping plus markdown-table and HTML neutralization.
func escapeCell(value string) string {
	value = strings.ToValidUTF8(value, "�")
	return strings.TrimSpace(cellEscaper.Replace(sanitize(value)))
}

func formatTokens(value *int) string {
	if value == nil {
		return unavailableValue
	}
	v := float64(*value)
	switch {
	case v >= 1_000_000:
		return fmt.Sprintf("%.1fM", v/1_000_000)
	case v >= 1_000:
		return fmt.Sprintf("%.1fk", v/1_000)
	default:
		return fmt.Sprintf("%d", *value)
	}
}

// formatUSDEst renders a dollar amount, marking it as an estimate
// ("~$X.XX (est.)") when the cost was derived from token prices rather than
// reported by the adapter.
func formatUSDEst(value *float64, estimated bool) string {
	if value == nil {
		return unavailableValue
	}
	if estimated {
		return fmt.Sprintf("~$%.2f (est.)", *value)
	}
	return fmt.Sprintf("$%.2f", *value)
}

func formatDurationMS(value *int64) string {
	if value == nil {
		return unavailableValue
	}
	totalSeconds := *value / 1000
	hours := totalSeconds / 3600
	minutes := (totalSeconds % 3600) / 60
	seconds := totalSeconds % 60
	switch {
	case hours > 0:
		return fmt.Sprintf("%dh %02dm", hours, minutes)
	case minutes > 0:
		return fmt.Sprintf("%dm %02ds", minutes, seconds)
	case totalSeconds == 0 && *value > 0:
		return "<1s"
	default:
		return fmt.Sprintf("%ds", seconds)
	}
}
