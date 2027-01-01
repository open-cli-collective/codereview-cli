package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-cli-collective/cli-common/statedirtest"
	"github.com/open-cli-collective/codereview-cli/internal/cmd/exitcode"
	"github.com/open-cli-collective/codereview-cli/internal/reviewplan"
)

const previewFixture = `{
    "decision_context":{"command":"review","retained_finding_ids":["f1"],"incomplete":false},
    "run":{"post_mode":"dry_run","head_sha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","outcome":"dry_run"},
    "summary":{"reviewers":[{"name":"checker","findings":1}],"run":{}},
    "actions":[{"id":"s","kind":"submit_review","status":"planned_only","required":true,"payload":{"event":"request_changes","body":"omitted content"}}],
    "findings":[{"id":"f1","severity":"blocking","kind":"evidence","body":"omitted content"}],
    "fail_on_triggered":false
}`

func TestPreviewOffline(t *testing.T) {
	statedirtest.Hermetic(t)
	path := filepath.Join(t.TempDir(), "report.json")
	if err := os.WriteFile(path, []byte(previewFixture), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := runCR("", "preview", path)
	if code != 0 || errOut != "" || !strings.HasPrefix(out, "request_changes · Supply the missing evidence") || !strings.Contains(out, "f1") || strings.Contains(out, "omitted content") {
		t.Fatalf("%d, %q, %q", code, out, errOut)
	}
	failed := strings.Replace(previewFixture, `"fail_on_triggered":false`, `"fail_on_triggered":true`, 1)
	code, out, _ = runCR(failed, "preview", "-", "--json")
	var p reviewplan.DecisionPreview
	if code != exitcode.Failure || json.Unmarshal([]byte(out), &p) != nil || !p.FailOnTriggered || p.SchemaVersion != 1 || len(p.Next) != 1 || p.Next[0].Action != "supply_evidence" || strings.Contains(out, "omitted content") {
		t.Fatalf("%d, %q", code, out)
	}
	partial := strings.Replace(previewFixture, `"outcome":"dry_run"`, `"outcome":"incomplete"`, 1)
	partial = strings.Replace(partial, `"run":{}`, `"run":{"reviewer_coverage":[{"agent_id":"checker","status":"incomplete_failed"}]}`, 1)
	partial = strings.Replace(partial, `"command":"review"`, `"command":"preflight"`, 1)
	partial = strings.Replace(partial, `"incomplete":false`, `"coverage":[{"agent_id":"checker","status":"incomplete_failed"}],"incomplete":true`, 1)
	code, out, _ = runCR(partial, "preview", "-")
	if code != exitcode.Failure || !strings.Contains(out, "Investigate incomplete inspection") {
		t.Fatalf("%d, %q", code, out)
	}
}

func TestPreviewRejectsConflictingOrMalformedReports(t *testing.T) {
	statedirtest.Hermetic(t)
	for _, bad := range []string{
		"{}",
		previewFixture + "{}",
		strings.Replace(previewFixture, `"incomplete":false`, `"incomplete":null`, 1),
		strings.Replace(previewFixture, `"status":"planned_only"`, `"status":"posted"`, 1),
		strings.Replace(previewFixture, `"post_mode":"dry_run"`, `"post_mode":"live"`, 1),
		strings.Replace(previewFixture, `"event":"request_changes"`, `"event":"approve"`, 1),
		strings.Replace(previewFixture, `"event":"request_changes"`, `"event":"approve","event":"request_changes"`, 1),
		strings.Replace(previewFixture, `"findings":1`, `"findings":0`, 1),
		strings.Replace(previewFixture, `"severity":"blocking"`, `"severity":"invalid"`, 1),
		strings.Replace(previewFixture, `"id":"f1"`, `"id":""`, 1),
		strings.Replace(previewFixture, strings.Repeat("a", 40), "123456", 1),
		strings.Replace(previewFixture, `"head_sha":"a`, `"head_sha":"xxxa`, 1),
		strings.Replace(previewFixture, `"fail_on_triggered":false`, `"fail_on_triggered":null`, 1),
	} {
		if code, out, errOut := runCR(bad, "preview", "--json", "-"); code != exitcode.UsageError || out != "" || strings.Contains(errOut, "omitted content") {
			t.Fatalf("invalid report resulted in %d, %q, %q", code, out, errOut)
		}
	}
}

func TestPreviewMissingFindingData(t *testing.T) {
	statedirtest.Hermetic(t)
	const clean = `{"run":{"post_mode":"dry_run","head_sha":"abcdef0","outcome":"dry_run"},"summary":{"reviewers":[{"name":"checker","findings":0}]},"actions":[{"id":"s","kind":"submit_review","status":"planned_only","required":true,"payload":{"event":"approve"}}],"findings":null,"fail_on_triggered":false}`
	if code, _, errOut := runCR(clean, "preview", "-"); code != 0 {
		t.Fatalf("explicit empty report: %s", errOut)
	}
	for _, field := range []string{"inspected_files", "relocation_reviewed_files"} {
		valid := strings.Replace(clean, `"reviewers":`, `"run":{"reviewer_coverage":[{"agent_id":"checker","status":"complete_broad","scope":["x"],"`+field+`":["x"]}]},"reviewers":`, 1)
		if code, _, errOut := runCR(valid, "preview", "-"); code != 0 {
			t.Fatalf("valid inspection: %s", errOut)
		}
	}
	for _, bad := range []string{
		strings.Replace(clean, `"reviewers":`, `"run":{"reviewer_coverage":[{"agent_id":"checker","status":"complete_broad","scope":["x"]}]},"reviewers":`, 1),
		strings.Replace(clean, `"fail_on_triggered":false`, `"fail_on_triggered":true`, 1),
		strings.Replace(clean, `"reviewers":`, `"run":{"reviewer_coverage":[{"agent_id":"checker","status":"complete_broad","skipped_files":["x"]}]},"reviewers":`, 1),
		strings.Replace(clean, `"reviewers":`, `"run":{"reviewer_coverage":[{"agent_id":"checker","status":"complete_constrained","missing_files":["x"]}]},"reviewers":`, 1),
		strings.Replace(clean, `"findings":null,`, "", 1),
		strings.Replace(clean, `,"findings":0`, "", 1),
		strings.Replace(clean, `"findings":0`, `"findings":null`, 1),
		strings.Replace(clean, `"approve"`, `"request_changes"`, 1),
	} {
		if code, out, _ := runCR(bad, "preview", "-"); code != exitcode.UsageError || out != "" {
			t.Fatalf("got %d %q", code, out)
		}
	}
}
