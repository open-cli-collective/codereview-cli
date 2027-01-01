package reviewcmd

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/open-cli-collective/codereview-cli/internal/cmd/root"
	"github.com/open-cli-collective/codereview-cli/internal/gate"
	"github.com/open-cli-collective/codereview-cli/internal/gateio"
	"github.com/open-cli-collective/codereview-cli/internal/ledger"
	"github.com/open-cli-collective/codereview-cli/internal/reviewplan"
	"github.com/open-cli-collective/codereview-cli/internal/reviewrun"
	"github.com/open-cli-collective/codereview-cli/internal/view"
)

const previewPR = "https://github.com/open-cli-collective/codereview-cli/pull/29"

func TestDecisionContextOnlyAddsReportMetadata(t *testing.T) {
	for _, args := range [][]string{{"review", "--dry-run"}, {"preflight"}} {
		t.Run(args[0], func(t *testing.T) {
			var original map[string]any
			for _, enabled := range []bool{false, true} {
				runner := &fakeRunner{result: testPipelineResult(false)}
				cmd, out := newTestCommand(t, testConfig(), fakeFactory(runner))
				flags := append([]string{"--profile", "home"}, args...)
				flags = append(flags, previewPR, "--json")
				if enabled {
					flags = append(flags, "--include-decision-context")
				}
				if err := root.Execute(cmd, flags); err != nil {
					t.Fatal(err)
				}
				if len(runner.requests) != 1 || len(runner.liveRequests) != 0 {
					t.Fatal("changed review mode")
				}
				var report map[string]any
				if err := json.Unmarshal(out.Bytes(), &report); err != nil {
					t.Fatal(err)
				}
				context, hasContext := report["decision_context"]
				if hasContext != enabled {
					t.Fatalf("context = %#v, enabled=%v", context, enabled)
				}
				if !enabled {
					original = report
					continue
				}
				delete(report, "decision_context")
				want := map[string]any{"command": args[0], "retained_finding_ids": []any{"finding-1"}, "incomplete": false}
				if !reflect.DeepEqual(context, want) || !reflect.DeepEqual(report, original) {
					t.Fatalf("unexpected JSON change: %s", out)
				}
			}
		})
	}
}

func TestPreviewRecordedActiveApproval(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		runner := &fakeRunner{liveResult: reviewrun.Result{
			Status:   gateio.StatusEarlyExit,
			Decision: gate.Decision{Kind: gate.DecisionEarlyExit, Outcome: gate.PROutcomeApproved},
		}}
		cmd, out := newTestCommand(t, testConfig(), fakeFactory(runner))
		args := []string{"--profile", "home", "review", previewPR, "--json"}
		want := "prior_review"
		if enabled {
			args = append(args, "--include-decision-context")
			want = "already_approved"
		}
		if err := root.Execute(cmd, args); err != nil {
			t.Fatal(err)
		}
		p, err := view.DecodePreview(out.Bytes())
		if err != nil || !reflect.DeepEqual(p.Next, []reviewplan.NextStep{{Action: want}}) || len(runner.liveRequests) != 1 {
			t.Fatalf("preview = %#v, %v, report = %s", p, err, out)
		}
	}
}

func TestDecisionContextRequiresJSON(t *testing.T) {
	runner := &fakeRunner{}
	cmd, _ := newTestCommand(t, testConfig(), fakeFactory(runner))
	err := root.Execute(cmd, []string{"--profile", "home", "review", previewPR, "--include-decision-context"})
	if err == nil || !strings.Contains(err.Error(), "requires --json") || len(runner.liveRequests)+len(runner.requests) != 0 {
		t.Fatalf("expected early flag error, got %v", err)
	}
}

func TestPreviewOverrideUsesRecordedRevisions(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		live := testLiveResult(false)
		live.Status = gateio.StatusApprovalOverride
		live.Decision.Kind = "approval_override"
		live.Outbox.Outcome = ledger.OutcomeApproved
		live.Run.SHA, live.Run.BaseSHA = strings.Repeat("a", 40), strings.Repeat("b", 40)
		live.PR.Head.SHA, live.PR.Base.SHA = strings.Repeat("c", 40), strings.Repeat("d", 40)
		cmd, out := newTestCommand(t, testConfig(), fakeFactory(&fakeRunner{liveResult: live}))
		args := []string{"--profile", "home", "review", previewPR, "--json"}
		wantHead, wantBase := "", ""
		if enabled {
			args = append(args, "--include-decision-context")
			wantHead, wantBase = live.Run.SHA, live.Run.BaseSHA
		}
		if err := root.Execute(cmd, args); err != nil {
			t.Fatal(err)
		}
		got, err := view.DecodePreview(out.Bytes())
		if err != nil || got.HeadSHA != wantHead || got.BaseSHA != wantBase || got.Next[0].Action != "approval_override" {
			t.Fatalf("override = %#v %v", got, err)
		}
	}
}
