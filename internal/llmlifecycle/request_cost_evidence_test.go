package llmlifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/open-cli-collective/cli-common/statedirtest"
	"github.com/open-cli-collective/codereview-cli/internal/llm"
	"github.com/open-cli-collective/codereview-cli/internal/runlock"
)

type lifecycleCostAdapter struct{ *llm.FakeAdapter }

func (*lifecycleCostAdapter) RequestCostEvidenceSource() string { return "openai_responses" }
func lifecycleCostPtr[T any](v T) *T                            { return &v }
func lifecycleCostResponse(id, text string) llm.Response {
	return llm.Response{StructuredOutput: []byte(text), ReviewerToolEvidence: &llm.ReviewerToolEvidence{DiffStatus: llm.DiffToolStatusSucceeded}, RequestCostEvidence: &llm.RequestCostEvidence{
		Version: 1, Source: "openai_responses", Scope: "invocation", AttemptsObserved: 1, AttemptCountExact: true,
		Attempts: []llm.RequestCostAttempt{{Ordinal: 1, AdapterAttempt: 1, ValidationPhase: "initial", RuntimeID: "openai-api-key", EndpointKind: "official_global", TransportMode: "single_send_v1", Dispatch: "possibly_dispatched", HTTPStatus: lifecycleCostPtr(200), BodyState: "complete", ProviderResponseID: lifecycleCostPtr(id), ObservedModel: lifecycleCostPtr("observed"), ObservedServiceTier: lifecycleCostPtr("default"), ResponseStatus: lifecycleCostPtr("completed"), RequestedModel: "model-1", Usage: &llm.OpenAIRequestUsage{InputTokens: lifecycleCostPtr(int64(10)), OutputTokens: lifecycleCostPtr(int64(3)), CacheReadTokens: lifecycleCostPtr(int64(2)), CacheWriteTokens: lifecycleCostPtr(int64(0))}}},
	}}
}
func newLifecycleCostAdapter() *lifecycleCostAdapter {
	return &lifecycleCostAdapter{&llm.FakeAdapter{NameValue: "openai_api"}}
}
func requireCostAttempts(t *testing.T, e *llm.RequestCostEvidence, ids ...string) {
	t.Helper()
	if e == nil || len(e.Attempts) != len(ids) {
		t.Fatalf("cost history=%#v, want %v", e, ids)
	}
	for i, id := range ids {
		if e.Attempts[i].ProviderResponseID == nil || *e.Attempts[i].ProviderResponseID != id {
			t.Fatalf("receipt %d=%#v, want %s", i, e.Attempts[i], id)
		}
	}
	if e.AttemptCountExact || !slices.Contains(e.Gaps, llm.CostGapLegacy) {
		t.Fatal("task history acquired an unestablished fresh origin")
	}
}

func TestRequestCostLifecycleSuccessCacheAndValidation(t *testing.T) {
	for _, noRun := range []bool{false, true} {
		t.Run(fmt.Sprint(noRun), func(t *testing.T) {
			a := newLifecycleCostAdapter()
			a.Queue(llm.FakeResult{SessionID: "provider-A", Response: lifecycleCostResponse("A", `invalid`)})
			a.Queue(llm.FakeResult{SessionID: "provider-B", Response: lifecycleCostResponse("B", `{"ok":true}`)})
			store := newLifecycleStore()
			req := lifecycleRequest(t, store, a)
			if noRun {
				req.RunID = ""
				req.AllowNoRunCache = true
				req.Store = nil
			}
			first, err := RunStructured(context.Background(), req, decodeLifecyclePayload)
			if err != nil {
				t.Fatal(err)
			}
			requireCostAttempts(t, first.Draft.Response.RequestCostEvidence, "A", "B")
			cached, err := RunStructured(context.Background(), req, decodeLifecyclePayload)
			if err != nil || !cached.Cached {
				t.Fatalf("cache err=%v", err)
			}
			requireCostAttempts(t, cached.Draft.Response.RequestCostEvidence, "A", "B")
			if !reflect.DeepEqual(first.Draft.Response.RequestCostEvidence, cached.Draft.Response.RequestCostEvidence) || len(a.Requests()) != 2 {
				t.Fatal("reload changed/counted history or called provider")
			}
			if !noRun && len(store.inserted) != 1 {
				t.Fatal("cache inserted another session")
			}
			*cached.Draft.Response.RequestCostEvidence.Attempts[0].Usage.InputTokens = 900
			if *first.Draft.Response.RequestCostEvidence.Attempts[0].Usage.InputTokens != 10 {
				t.Fatal("cache aliases response")
			}
		})
	}
}

func TestRequestCostIsolatedFailureWithAndWithoutLedgerSession(t *testing.T) {
	for _, sessionID := range []string{"", "provider-A"} {
		a := newLifecycleCostAdapter()
		a.Queue(llm.FakeResult{SessionID: sessionID, Response: lifecycleCostResponse("A", `invalid`)})
		a.Queue(llm.FakeResult{SessionID: sessionID, Response: lifecycleCostResponse("B", `invalid`)})
		req := lifecycleRequest(t, newLifecycleStore(), a)
		req.FailureStatus = StatusFailedIsolated
		first, err := RunStructured(context.Background(), req, decodeLifecyclePayload)
		if err == nil {
			t.Fatal("invalid output succeeded")
		}
		requireCostAttempts(t, first.Draft.Response.RequestCostEvidence, "A", "B")
		cached, ok, err := LoadStructured(context.Background(), req, decodeLifecyclePayload)
		if !ok || err == nil || !cached.Cached {
			t.Fatalf("isolated cache ok=%t err=%v", ok, err)
		}
		requireCostAttempts(t, cached.Draft.Response.RequestCostEvidence, "A", "B")
		if len(a.Requests()) != 2 {
			t.Fatal("isolated cache dispatched again")
		}
	}
}

func TestRequestCostResetRetainsMetadataPrefixAfterMissingSidecar(t *testing.T) {
	a := newLifecycleCostAdapter()
	a.Queue(llm.FakeResult{Response: lifecycleCostResponse("A", `invalid`)})
	a.Queue(llm.FakeResult{Response: lifecycleCostResponse("B", `{"ok":true}`)})
	req := lifecycleRequest(t, newLifecycleStore(), a)
	first, err := RunStructured(context.Background(), req, decodeLifecyclePayload)
	if err != nil {
		t.Fatal(err)
	}
	requireCostAttempts(t, first.Draft.Response.RequestCostEvidence, "A", "B")
	path, _ := req.Paths.RequestCostCheckpoint(req.TaskID)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	checkMissing := func(e *llm.RequestCostEvidence) {
		t.Helper()
		requireCostAttempts(t, e, "A", "B")
		if !slices.Contains(e.Gaps, llm.CostGapCheckpoint) || slices.Contains(e.Gaps, llm.CostGapConflict) {
			t.Fatalf("missing sidecar gaps: %v", e.Gaps)
		}
	}
	got, ok, err := LoadStructured(context.Background(), req, decodeLifecyclePayload)
	if err != nil || !ok || !got.Value.OK {
		t.Fatalf("load: %v", err)
	}
	checkMissing(got.Draft.Response.RequestCostEvidence)
	if err := ResetIfInputFingerprintChanged(req.Paths, req.TaskID, "changed"); err != nil {
		t.Fatal(err)
	}
	preserved, gap := readCostCheckpoint(req.Paths, req.TaskID, req.RunID, false)
	if gap != "" {
		t.Fatalf("preserved checkpoint gap=%s", gap)
	}
	checkMissing(preserved.Evidence)
	if preserved.GenerationsObserved < 1 || preserved.OmittedGenerations < 1 {
		t.Fatal("metadata-only known generation reported as zero")
	}
	req.InputFingerprint = "changed"
	req.Model = "changed-model"
	a.Queue(llm.FakeResult{Response: lifecycleCostResponse("C", `{"ok":true}`)})
	last, err := RunStructured(context.Background(), req, decodeLifecyclePayload)
	if err != nil {
		t.Fatal(err)
	}
	requireCostAttempts(t, last.Draft.Response.RequestCostEvidence, "A", "B", "C")
	if !slices.Contains(last.Draft.Response.RequestCostEvidence.Gaps, llm.CostGapCheckpoint) {
		t.Fatal("missing sidecar gap healed")
	}
	final, gap := readCostCheckpoint(req.Paths, req.TaskID, req.RunID, false)
	if gap != "" || final.GenerationsObserved < 2 || final.OmittedGenerations < 1 {
		t.Fatal("retained A/B/C generation lower bound lost")
	}
}

func TestRequestCostInterruptionAndFinalBeforeLedger(t *testing.T) {
	a := newLifecycleCostAdapter()
	req := lifecycleRequest(t, newLifecycleStore(), a)
	if _, err := beginCostGeneration(req, "interrupted", nil); err != nil {
		t.Fatal(err)
	}
	a.Queue(llm.FakeResult{Response: lifecycleCostResponse("C", `{"ok":true}`)})
	got, err := RunStructured(context.Background(), req, decodeLifecyclePayload)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(got.Draft.Response.RequestCostEvidence.Gaps, llm.CostGapInterrupted) {
		t.Fatal("pending generation erased")
	}
	reloaded, issue := readCostCheckpoint(req.Paths, req.TaskID, req.RunID, false)
	if issue != "" || reloaded == nil || len(reloaded.Generations) != 1 || reloaded.OmittedGenerations != 1 || slices.Contains(reloaded.Evidence.Gaps, llm.CostGapOverflow) {
		t.Fatalf("lost resumed descriptor or reported overflow: checkpoint=%#v gap=%q", reloaded, issue)
	}
	descriptor := reloaded.Generations[0]
	if descriptor.GenerationID != got.Draft.RowID || descriptor.InputFingerprint != req.InputFingerprint || !isCostDigest(descriptor.EvidenceDigest) {
		t.Fatalf("resumed descriptor = %#v", descriptor)
	}
	b := newLifecycleCostAdapter()
	b.Queue(llm.FakeResult{SessionID: "reported", Response: lifecycleCostResponse("D", `{"ok":true}`)})
	store := newLifecycleStore()
	store.insertErr = errors.New("ledger failure")
	req = lifecycleRequest(t, store, b)
	checked := false
	store.beforeInsert = func() {
		checkpoint, gap := readCostCheckpoint(req.Paths, req.TaskID, req.RunID, false)
		if gap != "" || checkpoint == nil || checkpoint.Pending != nil || len(checkpoint.Generations) != 1 {
			t.Fatal("generation not finalized before ledger insert")
		}
		requireCostAttempts(t, checkpoint.Evidence, "D")
		checked = true
	}
	got, err = RunStructured(context.Background(), req, decodeLifecyclePayload)
	if err == nil {
		t.Fatal("ledger failure hidden")
	}
	if !checked {
		t.Fatal("ledger insert not attempted")
	}
	if !reflect.DeepEqual(got, Result[lifecyclePayload]{}) {
		t.Fatal("ledger failure exposed an uncommitted session")
	}
	checkpoint, gap := readCostCheckpoint(req.Paths, req.TaskID, req.RunID, false)
	if gap != "" || checkpoint.Pending != nil {
		t.Fatalf("final checkpoint missing before ledger: %s", gap)
	}
	requireCostAttempts(t, checkpoint.Evidence, "D")
}

func TestRequestCostCheckpointFailurePreventsDispatchAndReset(t *testing.T) {
	a := newLifecycleCostAdapter()
	a.Queue(llm.FakeResult{Response: lifecycleCostResponse("A", `{"ok":true}`)})
	req := lifecycleRequest(t, newLifecycleStore(), a)
	path, _ := req.Paths.RequestCostCheckpoint(req.TaskID)
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := RunStructured(context.Background(), req, decodeLifecyclePayload); err == nil || len(a.Requests()) != 0 {
		t.Fatal("dispatched without pending checkpoint")
	}
	history, err := newCostCheckpoint(req.Paths, req.TaskID, req.RunID)
	if err != nil {
		t.Fatal(err)
	}
	receipt := lifecycleCostResponse("A", "").RequestCostEvidence.Attempts[0]
	receipt.GenerationID = "prior"
	history.Evidence.Attempts = []llm.RequestCostAttempt{receipt}
	history.Evidence.AttemptsObserved = 1
	meta := Metadata{SchemaVersion: SchemaVersion, TaskID: req.TaskID, InputFingerprint: "old", Adapter: "openai_api", RequestCostEvidence: history.Evidence}
	if err := WriteMetadata(req.Paths, meta); err != nil {
		t.Fatal(err)
	}
	if err := ResetIfInputFingerprintChanged(req.Paths, req.TaskID, "new"); err == nil {
		t.Fatal("reset without preservation")
	}
	if _, ok, _ := ReadMetadata(req.Paths, req.TaskID); !ok {
		t.Fatal("reset erased unpreserved metadata")
	}
}

func TestRequestCostBothSchema4ReadersIsolateOptionalCorruption(t *testing.T) {
	for _, raw := range []string{`"bad"`, `{"version":2}`, `{"version":1,"attempts":"bad"}`, `{"version":1,"version":1}`, `{"huge":"` + strings.Repeat("x", llm.MaxRequestCostEvidenceBytes) + `"}`} {
		paths := Paths{LLMTasksDir: t.TempDir()}
		path, _ := paths.Metadata("task")
		data := []byte(`{"schema_version":4,"task_id":"task","status":"succeeded","reviewer_tool_evidence":{"diff_status":"succeeded","trace":{"version":1,"source":"pi_rpc","calls":[]}},"request_cost_evidence":` + raw + `}`)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		meta, ok, err := ReadMetadata(paths, "task")
		if err != nil || !ok {
			t.Fatalf("ReadMetadata rejected optional cost: %v", err)
		}
		all, err := ListMetadata(paths)
		if err != nil || len(all) != 1 {
			t.Fatalf("ListMetadata rejected optional cost: %v", err)
		}
		for _, m := range []Metadata{meta, all[0]} {
			if m.ReviewerToolEvidence == nil || m.ReviewerToolEvidence.Trace == nil || m.ReviewerToolEvidence.DiffStatus != llm.DiffToolStatusSucceeded || m.RequestCostEvidence == nil || m.RequestCostEvidence.AttemptCountExact {
				t.Fatal("cost corruption damaged valid tool metadata or became complete")
			}
		}
	}
	var meta Metadata
	if decodeMetadata([]byte(`{"schema_version":4`), &meta) == nil {
		t.Fatal("malformed whole metadata accepted")
	}
}

type blockingCostAdapter struct {
	*lifecycleCostAdapter
	entered chan struct{}
	release chan struct{}
}

func (a *blockingCostAdapter) Start(ctx context.Context, req llm.Request) (llm.Stream, error) {
	close(a.entered)
	<-a.release
	return a.lifecycleCostAdapter.Start(ctx, req)
}
func TestRequestCostConcurrentRunNoRunAndResetOwnership(t *testing.T) {
	for _, noRun := range []bool{false, true} {
		t.Run(fmt.Sprint(noRun), func(t *testing.T) {
			a := &blockingCostAdapter{newLifecycleCostAdapter(), make(chan struct{}), make(chan struct{})}
			a.Queue(llm.FakeResult{Response: lifecycleCostResponse("A", `{"ok":true}`)})
			req := lifecycleRequest(t, newLifecycleStore(), a)
			if noRun {
				req.RunID = ""
				req.AllowNoRunCache = true
				req.Store = nil
			}
			finished := make(chan error, 1)
			go func() { _, err := RunStructured(context.Background(), req, decodeLifecyclePayload); finished <- err }()
			release := sync.OnceFunc(func() { close(a.release) })
			t.Cleanup(release)
			select {
			case <-a.entered:
			case err := <-finished:
				t.Fatalf("owner exited early: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("owner never entered")
			}
			check := func(name string, call func() error) {
				t.Helper()
				result := make(chan error, 1)
				go func() { result <- call() }()
				select {
				case err := <-result:
					if !errors.Is(err, runlock.ErrHeld) {
						t.Errorf("concurrent %s=%v", name, err)
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("concurrent %s blocked", name)
				}
			}
			check("run", func() error { _, err := RunStructured(context.Background(), req, decodeLifecyclePayload); return err })
			check("load", func() error {
				_, _, err := LoadStructured(context.Background(), req, decodeLifecyclePayload)
				return err
			})
			check("reset", func() error { return ResetIfInputFingerprintChanged(req.Paths, req.TaskID, "changed") })
			release()
			select {
			case err := <-finished:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("owner never finished")
			}
			if len(a.Requests()) != 1 {
				t.Fatal("multiple dispatch owners")
			}
		})
	}
}

func TestRequestCostGenerationAndByteBoundsKeepPendingSpace(t *testing.T) {
	paths := Paths{LLMTasksDir: t.TempDir()}
	c, err := newCostCheckpoint(paths, "task", "run")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 65; i++ {
		c.Pending = &pendingCostGeneration{GenerationID: fmt.Sprint(i), InputFingerprint: "fingerprint"}
		if err := writeCostCheckpoint(paths, c); err != nil {
			t.Fatal(err)
		}
		if err := finishCostGeneration(paths, c, lifecycleCostResponse(fmt.Sprint(i), "").RequestCostEvidence); err != nil {
			t.Fatal(err)
		}
	}
	if len(c.Generations) != 64 || c.OmittedGenerations != 1 || len(c.Evidence.Attempts) != 64 || !c.Evidence.Truncated {
		t.Fatalf("bounds=%#v", c)
	}
	c.Pending = &pendingCostGeneration{GenerationID: "still-pending", InputFingerprint: "fingerprint"}
	if err := writeCostCheckpoint(paths, c); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(c)
	if len(b) > llm.MaxRequestCostEvidenceBytes || c.Pending == nil {
		t.Fatal("full prefix prevented pending marker")
	}
	got, gap := readCostCheckpoint(paths, "task", "other-run", false)
	if got != nil || gap != llm.CostGapScope {
		t.Fatal("cross-run checkpoint imported")
	}
}

func TestRequestCostCheckpointDigestIncludesScopePendingAndFingerprint(t *testing.T) {
	c, _ := newCostCheckpoint(Paths{LLMTasksDir: t.TempDir()}, "task", "run")
	c.Pending = &pendingCostGeneration{GenerationID: "generation", InputFingerprint: "first"}
	a, _ := checkpointDigest(c)
	c.Pending.InputFingerprint = "second"
	b, _ := checkpointDigest(c)
	c.Pending = nil
	d, _ := checkpointDigest(c)
	c.RunID = "other"
	e, _ := checkpointDigest(c)
	if a == b || b == d || d == e {
		t.Fatal("digest omitted scoped pending or fingerprint state")
	}
}

// Temporarily hide the pending marker behind an unavailable history directory.
// This models a failed write without depending on the runner's permissions.
func obstructCostDirectory(t *testing.T, path string) func() {
	t.Helper()
	dir := filepath.Dir(path)
	if err := os.Rename(dir, dir+".held"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := os.Remove(dir); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(dir+".held", dir); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRequestCostFinalizationFailureKeepsPendingCheckpoint(t *testing.T) {
	req := lifecycleRequest(t, nil, newLifecycleCostAdapter())
	c, err := beginCostGeneration(req, "generation", nil)
	if err != nil {
		t.Fatal(err)
	}
	path, _ := req.Paths.RequestCostCheckpoint(req.TaskID)
	restore := obstructCostDirectory(t, path)
	e := lifecycleCostResponse("A", "").RequestCostEvidence
	e.Attempts[0].Ordinal = 1
	if err := finishCostGeneration(req.Paths, c, e); err == nil {
		t.Fatal("finalization failure hidden")
	}
	restore()
	persisted, gap := readCostCheckpoint(req.Paths, req.TaskID, req.RunID, false)
	if gap != "" || persisted.Pending == nil || persisted.Pending.GenerationID != "generation" {
		t.Fatal("failed finalization overwrote pending marker")
	}
}

func TestRequestCostMetadataAndOutputFailuresKeepFinalCheckpoint(t *testing.T) {
	for _, target := range []string{"metadata.json", "validated-output.json"} {
		a := newLifecycleCostAdapter()
		a.Queue(llm.FakeResult{Response: lifecycleCostResponse("A", `{"ok":true}`)})
		req := lifecycleRequest(t, newLifecycleStore(), a)
		dir, _ := req.Paths.TaskDir(req.TaskID)
		// Block the final rename after pre-dispatch metadata reads.
		got, err := RunStructured(context.Background(), req, func(data []byte) (lifecyclePayload, error) {
			if err := os.MkdirAll(filepath.Join(dir, target), 0o700); err != nil {
				t.Fatal(err)
			}
			return decodeLifecyclePayload(data)
		})
		if err == nil {
			t.Fatal("artifact failure hidden")
		}
		if !reflect.DeepEqual(got, Result[lifecyclePayload]{}) {
			t.Fatal("artifact failure exposed an uncommitted result")
		}
		c, gap := readCostCheckpoint(req.Paths, req.TaskID, req.RunID, false)
		if gap != "" || c.Pending != nil {
			t.Fatal("artifact error erased final cost checkpoint")
		}
		requireCostAttempts(t, c.Evidence, "A")
	}
}

func TestRequestCostReconciliationCorruptMissingConflictingAndLegacy(t *testing.T) {
	for _, damage := range []string{"missing", "corrupt", "oversized", "wrong-scope"} {
		a := newLifecycleCostAdapter()
		a.Queue(llm.FakeResult{Response: lifecycleCostResponse("A", `{"ok":true}`)})
		req := lifecycleRequest(t, newLifecycleStore(), a)
		if _, err := RunStructured(context.Background(), req, decodeLifecyclePayload); err != nil {
			t.Fatal(err)
		}
		path, _ := req.Paths.RequestCostCheckpoint(req.TaskID)
		switch damage {
		case "missing":
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		case "corrupt":
			if err := os.WriteFile(path, []byte(`{`), 0o600); err != nil {
				t.Fatal(err)
			}
		case "oversized":
			if err := os.WriteFile(path, []byte(strings.Repeat("x", llm.MaxRequestCostEvidenceBytes+1)), 0o600); err != nil {
				t.Fatal(err)
			}
		case "wrong-scope":
			c, _ := newCostCheckpoint(req.Paths, "other", req.RunID)
			c.Digest, _ = checkpointDigest(c)
			b, _ := json.Marshal(c)
			if err := os.WriteFile(path, b, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		got, ok, err := LoadStructured(context.Background(), req, decodeLifecyclePayload)
		if err != nil || !ok || !got.Value.OK {
			t.Fatalf("cost damage broke output reuse: %s %v", damage, err)
		}
		requireCostAttempts(t, got.Draft.Response.RequestCostEvidence, "A")
		if len(got.Draft.Response.RequestCostEvidence.Gaps) < 2 || len(a.Requests()) != 1 {
			t.Fatal("gap repaired by assumption or provider call")
		}
	}
	paths := Paths{LLMTasksDir: t.TempDir()}
	c, _ := newCostCheckpoint(paths, "task", "run")
	e := lifecycleCostResponse("A", "").RequestCostEvidence
	e.Scope = "task_artifact_history"
	e.ArtifactScope = c.ArtifactScope
	e.TaskID = c.TaskID
	e.RunID = c.RunID
	e.Attempts[0].GenerationID = "g"
	e.Attempts[0].Ordinal = 1
	mergeCostObservations(c, e)
	mergeCostObservations(c, e)
	if len(c.Evidence.Attempts) != 1 {
		t.Fatal("duplicate cache reference counted twice")
	}
	conflict := llm.CloneRequestCostEvidence(e)
	*conflict.Attempts[0].Usage.InputTokens = 99
	mergeCostObservations(c, conflict)
	if len(c.Evidence.Attempts) != 1 || !slices.Contains(c.Evidence.Gaps, llm.CostGapConflict) {
		t.Fatal("same identity conflict silently selected")
	}
	e.Attempts[0].GenerationID = "other-generation"
	mergeCostObservations(c, e)
	if !slices.Contains(c.Evidence.Gaps, llm.CostGapDuplicate) {
		t.Fatal("repeated provider response ID silently deduplicated")
	}
	freshLooking, _ := reconcileCostCheckpoint(Paths{LLMTasksDir: filepath.Join(t.TempDir(), "absent")}, "task", "run", nil, false)
	if freshLooking.Evidence.AttemptCountExact || !slices.Contains(freshLooking.Evidence.Gaps, llm.CostGapLegacy) {
		t.Fatal("directory absence became origin proof")
	}
}

func TestRequestCostCheckpointCanonicalGolden(t *testing.T) {
	for file, expected := range map[string]string{
		"testdata/request-cost-checkpoint-v1.golden.json":           "3b909dbf6714f12b12b8a5a508f7fd63d4af3d640907d729c37a57a5abb74cc8",
		"testdata/request-cost-checkpoint-v1-populated.golden.json": "ab86a7a5ed0c289f366c5d964a8671912765496ad8bcc753871cd8bca9bd6a37",
	} {
		want, err := os.ReadFile(file) // #nosec G304 -- fixed golden fixture names above.
		if err != nil {
			t.Fatal(err)
		}
		var c costCheckpointProjection
		if json.Unmarshal(want, &c) != nil {
			t.Fatal("golden fixture")
		}
		checkpoint := &costCheckpoint{costCheckpointProjection: c}
		got, err := costCheckpointBytes(checkpoint)
		if err != nil || string(got) != string(want) {
			t.Fatalf("canonical bytes changed: %s %v", got, err)
		}
		digest, err := checkpointDigest(checkpoint)
		if err != nil || digest != expected {
			t.Fatalf("digest=%s err=%v", digest, err)
		}
	}
}

func TestRequestCostResetForeignRunSidecarPreservesMetadataPrefix(t *testing.T) {
	a := newLifecycleCostAdapter()
	a.Queue(llm.FakeResult{Response: lifecycleCostResponse("A", `invalid`)})
	a.Queue(llm.FakeResult{Response: lifecycleCostResponse("B", `{"ok":true}`)})
	req := lifecycleRequest(t, newLifecycleStore(), a)
	if _, err := RunStructured(context.Background(), req, decodeLifecyclePayload); err != nil {
		t.Fatal(err)
	}
	foreign, _ := newCostCheckpoint(req.Paths, req.TaskID, "foreign-run")
	if err := writeCostCheckpoint(req.Paths, foreign); err != nil {
		t.Fatal(err)
	}
	if err := ResetIfInputFingerprintChanged(req.Paths, req.TaskID, "changed"); err != nil {
		t.Fatal(err)
	}
	preserved, gap := readCostCheckpoint(req.Paths, req.TaskID, req.RunID, false)
	if gap != "" {
		t.Fatal(gap)
	}
	requireCostAttempts(t, preserved.Evidence, "A", "B")
	if !slices.Contains(preserved.Evidence.Gaps, llm.CostGapScope) {
		t.Fatal("foreign-run mismatch gap missing")
	}
	req.InputFingerprint = "changed"
	a.Queue(llm.FakeResult{Response: lifecycleCostResponse("C", `{"ok":true}`)})
	got, err := RunStructured(context.Background(), req, decodeLifecyclePayload)
	if err != nil {
		t.Fatal(err)
	}
	requireCostAttempts(t, got.Draft.Response.RequestCostEvidence, "A", "B", "C")
}

func TestRequestCostNearByteLimitMetadataReadersAndReset(t *testing.T) {
	statedirtest.Hermetic(t)
	paths := Paths{LLMTasksDir: t.TempDir()}
	c, _ := newCostCheckpoint(paths, "task", "run")
	for i := 0; i < 64; i++ {
		a := lifecycleCostResponse(fmt.Sprint(i), "").RequestCostEvidence.Attempts[0]
		a.GenerationID = fmt.Sprintf("%02d", i) + strings.Repeat("<", 254)
		a.RequestedModel = strings.Repeat("<", 256)
		a.ProviderResponseID = lifecycleCostPtr(fmt.Sprintf("%02d", i) + strings.Repeat("x", 254))
		a.ObservedModel = lifecycleCostPtr(strings.Repeat("m", 256))
		a.RequestedServiceTier = lifecycleCostPtr("priority")
		a.ObservedServiceTier = lifecycleCostPtr("priority")
		if !appendCostAttempt(c, a) {
			break
		}
		c.Evidence.AttemptsObserved++
	}
	if len(c.Evidence.Attempts) < 2 {
		t.Fatal("near-cap fixture did not retain observations")
	}
	if err := writeCostCheckpoint(paths, c); err != nil {
		t.Fatal(err)
	}
	meta := Metadata{SchemaVersion: SchemaVersion, TaskID: "task", InputFingerprint: "before", ReviewerToolEvidence: &llm.ReviewerToolEvidence{DiffStatus: llm.DiffToolStatusSucceeded}, RequestCostEvidence: llm.CloneRequestCostEvidence(c.Evidence), RequestCostCheckpoint: checkpointBinding(c)}
	pretty, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	var prettyFields map[string]json.RawMessage
	if err := json.Unmarshal(pretty, &prettyFields); err != nil {
		t.Fatal(err)
	}
	if len(prettyFields["request_cost_evidence"]) <= llm.MaxRequestCostEvidenceBytes {
		t.Fatal("near-cap fixture does not expose the historical indented-envelope overflow")
	}
	if err := WriteMetadata(paths, meta); err != nil {
		t.Fatal(err)
	}
	read, ok, err := ReadMetadata(paths, "task")
	if err != nil || !ok {
		t.Fatal(err)
	}
	listed, err := ListMetadata(paths)
	if err != nil || len(listed) != 1 {
		t.Fatal(err)
	}
	for _, m := range []Metadata{read, listed[0]} {
		if m.RequestCostEvidence == nil || len(m.RequestCostEvidence.Attempts) != len(c.Evidence.Attempts) || m.ReviewerToolEvidence == nil {
			t.Fatal("durable formatting inflated cost envelope beyond reader bound")
		}
	}
	path, _ := paths.RequestCostCheckpoint("task")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := ResetIfInputFingerprintChanged(paths, "task", "after"); err != nil {
		t.Fatal(err)
	}
	preserved, gap := readCostCheckpoint(paths, "task", "run", false)
	if gap != "" || len(preserved.Evidence.Attempts) != len(c.Evidence.Attempts) {
		t.Fatal("near-cap metadata prefix lost at reset")
	}
}

func TestRequestCostReadersRejectCaseFoldedDuplicateCostFields(t *testing.T) {
	for _, tc := range []struct {
		fields string
		gap    llm.CostEvidenceGap
	}{
		{`"request_cost_evidence":{"version":1},"REQUEST_COST_EVIDENCE":{"version":2}`, llm.CostGapDuplicate},
		{`"request_cost_evidence":{"version":1,"VERSION":1,"source":"openai_responses","scope":"invocation","attempts_observed":0,"attempt_count_exact":true,"gaps":[],"attempts":[]}`, llm.CostGapInvalid},
		{`"request_cost_checkpoint":null,"REQUEST_COST_CHECKPOINT":null`, llm.CostGapDuplicate},
	} {
		paths := Paths{LLMTasksDir: t.TempDir()}
		path, _ := paths.Metadata("task")
		body := []byte(`{"schema_version":4,"task_id":"task","reviewer_tool_evidence":{"diff_status":"succeeded"},` + tc.fields + `}`)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatal(err)
		}
		meta, ok, err := ReadMetadata(paths, "task")
		if err != nil || !ok {
			t.Fatal(err)
		}
		listed, err := ListMetadata(paths)
		if err != nil || len(listed) != 1 {
			t.Fatal(err)
		}
		for _, m := range []Metadata{meta, listed[0]} {
			if m.ReviewerToolEvidence == nil || m.RequestCostEvidence == nil || !slices.Contains(m.RequestCostEvidence.Gaps, tc.gap) || m.RequestCostEvidence.AttemptCountExact {
				t.Fatalf("case-folded duplicate did not produce expected %s gap", tc.gap)
			}
		}
	}
}

func TestRequestCostSidecarNamesPreserveExistingLongTaskIDs(t *testing.T) {
	for _, length := range []int{234, 238, 242} {
		for _, direct := range []bool{false, true} {
			fake := &llm.FakeAdapter{}
			var adapter llm.Adapter = fake
			if direct {
				adapter = &lifecycleCostAdapter{fake}
			}
			fake.Queue(llm.FakeResult{Response: lifecycleCostResponse("A", `{"ok":true}`)})
			req := lifecycleRequest(t, newLifecycleStore(), adapter)
			req.TaskID = strings.Repeat("a", length)
			if _, err := RunStructured(context.Background(), req, decodeLifecyclePayload); err != nil {
				t.Fatalf("length=%d direct=%t error=%v", length, direct, err)
			}
			path, err := req.Paths.RequestCostCheckpoint(req.TaskID)
			if err != nil || len(filepath.Base(path)) > 255 {
				t.Fatal("sidecar suffix exceeds filename budget")
			}
			if err := ResetIfInputFingerprintChanged(req.Paths, req.TaskID, "changed"); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestRequestCostResetInvalidMetadataRunIDKeepsNewerValidSidecar(t *testing.T) {
	for _, badRunID := range []string{"bad\nrun", strings.Repeat("x", 257)} {
		a := newLifecycleCostAdapter()
		a.Queue(llm.FakeResult{Response: lifecycleCostResponse("A", `{"ok":true}`)})
		req := lifecycleRequest(t, newLifecycleStore(), a)
		if _, err := RunStructured(context.Background(), req, decodeLifecyclePayload); err != nil {
			t.Fatal(err)
		}
		metadataPath, _ := req.Paths.Metadata(req.TaskID)
		metadataRoot, err := os.OpenRoot(filepath.Dir(metadataPath))
		if err != nil {
			t.Fatal(err)
		}
		data, err := metadataRoot.ReadFile(filepath.Base(metadataPath))
		_ = metadataRoot.Close()
		if err != nil {
			t.Fatal(err)
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(data, &raw); err != nil {
			t.Fatal(err)
		}
		var evidence map[string]json.RawMessage
		if err := json.Unmarshal(raw["request_cost_evidence"], &evidence); err != nil {
			t.Fatal(err)
		}
		evidence["run_id"], _ = json.Marshal(badRunID)
		raw["request_cost_evidence"], _ = json.Marshal(evidence)
		corrupt, _ := json.Marshal(raw)
		if err := os.WriteFile(metadataPath, corrupt, 0o600); err != nil {
			t.Fatal(err)
		}
		checkpoint, gap := readCostCheckpoint(req.Paths, req.TaskID, req.RunID, false)
		if gap != "" {
			t.Fatal(gap)
		}
		checkpoint.Pending = &pendingCostGeneration{GenerationID: "newer-generation", InputFingerprint: req.InputFingerprint}
		if err := finishCostGeneration(req.Paths, checkpoint, lifecycleCostResponse("B", "").RequestCostEvidence); err != nil {
			t.Fatal(err)
		}
		if err := ResetIfInputFingerprintChanged(req.Paths, req.TaskID, "changed"); err != nil {
			t.Fatal(err)
		}
		preserved, gap := readCostCheckpoint(req.Paths, req.TaskID, req.RunID, false)
		if gap != "" {
			t.Fatal(gap)
		}
		requireCostAttempts(t, preserved.Evidence, "A", "B")
		if preserved.RunID != req.RunID || !slices.Contains(preserved.Evidence.Gaps, llm.CostGapScope) {
			t.Fatal("invalid metadata RunID became authoritative no-run scope")
		}
	}
}

func TestRequestCostResetUntrustedBindingCannotDisplaceNewerSidecar(t *testing.T) {
	for _, rawScope := range []string{"invalid", "overlong", "null", "missing"} {
		for _, actualRunID := range []string{"run-1", ""} {
			for _, bindingRun := range []string{"foreign-run", ""} {
				runLabel := actualRunID
				if runLabel == "" {
					runLabel = "no-run"
				}
				t.Run(rawScope+"/"+runLabel+"/"+bindingRun, func(t *testing.T) {
					adapter := newLifecycleCostAdapter()
					adapter.Queue(llm.FakeResult{Response: lifecycleCostResponse("A", `{"ok":true}`)})
					req := lifecycleRequest(t, newLifecycleStore(), adapter)
					req.RunID = actualRunID
					if actualRunID == "" {
						req.AllowNoRunCache = true
						req.Store = nil
					}
					if _, err := RunStructured(context.Background(), req, decodeLifecyclePayload); err != nil {
						t.Fatal(err)
					}
					metadataPath, _ := req.Paths.Metadata(req.TaskID)
					metadataRoot, err := os.OpenRoot(filepath.Dir(metadataPath))
					if err != nil {
						t.Fatal(err)
					}
					data, err := metadataRoot.ReadFile(filepath.Base(metadataPath))
					_ = metadataRoot.Close()
					if err != nil {
						t.Fatal(err)
					}
					var raw map[string]json.RawMessage
					if err := json.Unmarshal(data, &raw); err != nil {
						t.Fatal(err)
					}
					var evidence map[string]json.RawMessage
					if err := json.Unmarshal(raw["request_cost_evidence"], &evidence); err != nil {
						t.Fatal(err)
					}
					switch rawScope {
					case "invalid":
						evidence["run_id"], _ = json.Marshal("bad\nrun")
					case "overlong":
						evidence["run_id"], _ = json.Marshal(strings.Repeat("x", 257))
					case "null":
						evidence["run_id"] = json.RawMessage(`null`)
					case "missing":
						delete(evidence, "run_id")
					}
					var binding map[string]json.RawMessage
					if err := json.Unmarshal(raw["request_cost_checkpoint"], &binding); err != nil {
						t.Fatal(err)
					}
					binding["run_id"], _ = json.Marshal(bindingRun)
					raw["request_cost_evidence"], _ = json.Marshal(evidence)
					raw["request_cost_checkpoint"], _ = json.Marshal(binding)
					corrupt, _ := json.Marshal(raw)
					if err := os.WriteFile(metadataPath, corrupt, 0o600); err != nil {
						t.Fatal(err)
					}
					checkpoint, gap := readCostCheckpoint(req.Paths, req.TaskID, req.RunID, false)
					if gap != "" {
						t.Fatal(gap)
					}
					checkpoint.Pending = &pendingCostGeneration{GenerationID: "newer-generation", InputFingerprint: req.InputFingerprint}
					if err := finishCostGeneration(req.Paths, checkpoint, lifecycleCostResponse("B", "").RequestCostEvidence); err != nil {
						t.Fatal(err)
					}
					if err := ResetIfInputFingerprintChanged(req.Paths, req.TaskID, "changed"); err != nil {
						t.Fatal(err)
					}
					preserved, gap := readCostCheckpoint(req.Paths, req.TaskID, req.RunID, false)
					if gap != "" {
						t.Fatal(gap)
					}
					requireCostAttempts(t, preserved.Evidence, "A", "B")
					if preserved.RunID != req.RunID || !slices.Contains(preserved.Evidence.Gaps, llm.CostGapScope) || !slices.Contains(preserved.Evidence.Gaps, llm.CostGapConflict) {
						t.Fatal("untrusted binding displaced the newer sidecar or hid ambiguity")
					}
					req.InputFingerprint = "changed"
					adapter.Queue(llm.FakeResult{Response: lifecycleCostResponse("C", `{"ok":true}`)})
					result, err := RunStructured(context.Background(), req, decodeLifecyclePayload)
					if err != nil {
						t.Fatal(err)
					}
					requireCostAttempts(t, result.Draft.Response.RequestCostEvidence, "A", "B", "C")
				})
			}
		}
	}
}

func TestRequestCostSidecarOwnRawRunScopeMustBeValid(t *testing.T) {
	for _, mutation := range []string{"invalid", "overlong", "missing", "null", "nested-missing", "nested-null", "actual-empty"} {
		paths := Paths{LLMTasksDir: t.TempDir()}
		checkpoint, err := newCostCheckpoint(paths, "task", "")
		if err != nil {
			t.Fatal(err)
		}
		if mutation == "invalid" {
			checkpoint.RunID = "bad\nrun"
			checkpoint.Evidence.RunID = checkpoint.RunID
		}
		if mutation == "overlong" {
			checkpoint.RunID = strings.Repeat("x", 257)
			checkpoint.Evidence.RunID = checkpoint.RunID
		}
		checkpoint.Digest, err = checkpointDigest(checkpoint)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(checkpoint)
		if err != nil {
			t.Fatal(err)
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(encoded, &raw); err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(mutation, "nested-") {
			var nested map[string]json.RawMessage
			if err := json.Unmarshal(raw["evidence"], &nested); err != nil {
				t.Fatal(err)
			}
			if mutation == "nested-missing" {
				delete(nested, "run_id")
			} else {
				nested["run_id"] = json.RawMessage("null")
			}
			raw["evidence"], err = json.Marshal(nested)
			if err != nil {
				t.Fatal(err)
			}
		}
		if mutation == "missing" {
			delete(raw, "run_id")
		}
		if mutation == "null" {
			raw["run_id"] = json.RawMessage(`null`)
		}
		encoded, err = json.Marshal(raw)
		if err != nil {
			t.Fatal(err)
		}
		path, _ := paths.RequestCostCheckpoint("task")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, encoded, 0o600); err != nil {
			t.Fatal(err)
		}
		got, gap := readCostCheckpoint(paths, "task", "", true)
		if mutation == "actual-empty" {
			if got == nil || gap != "" {
				t.Fatal("genuine empty no-run scope rejected")
			}
		} else if got != nil || gap != llm.CostGapScope {
			t.Fatal("invalid sidecar run scope became authoritative")
		}
	}
}

func TestRequestCostFinalWriteFailurePreservesValidatedResult(t *testing.T) {
	for _, noRun := range []bool{false, true} {
		t.Run(fmt.Sprint(noRun), func(t *testing.T) {
			a := newLifecycleCostAdapter()
			a.Queue(llm.FakeResult{SessionID: "provider-A", Response: lifecycleCostResponse("A", `{"ok":true}`)})
			store := newLifecycleStore()
			req := lifecycleRequest(t, store, a)
			if noRun {
				req.AllowNoRunCache = true
				req.RunID = ""
				req.Store = nil
			}
			path, err := req.Paths.RequestCostCheckpoint(req.TaskID)
			if err != nil {
				t.Fatal(err)
			}
			var restore func()
			got, err := RunStructured(context.Background(), req, func(data []byte) (lifecyclePayload, error) {
				// Fail the final atomic write after the pending marker is durable.
				restore = obstructCostDirectory(t, path)
				return decodeLifecyclePayload(data)
			})
			if err != nil || !got.Value.OK || got.Cached {
				t.Fatalf("fresh result=%#v err=%v", got, err)
			}
			restore()
			c, gap := readCostCheckpoint(req.Paths, req.TaskID, req.RunID, false)
			if gap != "" || c.Pending == nil || c.Pending.GenerationID != got.Draft.RowID {
				t.Fatalf("pending marker lost: %#v gap=%q", c, gap)
			}
			meta, ok, err := ReadMetadata(req.Paths, req.TaskID)
			if err != nil || !ok || meta.RequestCostCheckpoint != nil || meta.RequestCostEvidence == nil || !slices.Contains(meta.RequestCostEvidence.Gaps, llm.CostGapCheckpoint) {
				t.Fatalf("invalid binding or missing uncertainty: %#v err=%v", meta, err)
			}
			cached, err := RunStructured(context.Background(), req, decodeLifecyclePayload)
			if err != nil || !cached.Cached || !cached.Value.OK || len(a.Requests()) != 1 || (!noRun && len(store.inserted) != 1) {
				t.Fatalf("cache reuse=%t dispatches=%d rows=%d err=%v", cached.Cached, len(a.Requests()), len(store.inserted), err)
			}
			requireCostAttempts(t, cached.Draft.Response.RequestCostEvidence, "A")
			if slices.Contains(cached.Draft.Response.RequestCostEvidence.Gaps, llm.CostGapConflict) {
				t.Fatal("unbound cache marked conflicting")
			}
			if !slices.Contains(cached.Draft.Response.RequestCostEvidence.Gaps, llm.CostGapCheckpoint) {
				t.Fatal("cache lost checkpoint gap")
			}
			req.InputFingerprint = "replacement"
			if err := ResetIfInputFingerprintChanged(req.Paths, req.TaskID, req.InputFingerprint); err != nil {
				t.Fatal(err)
			}
			a.Queue(llm.FakeResult{SessionID: "provider-B", Response: lifecycleCostResponse("B", `{"ok":true}`)})
			last, err := RunStructured(context.Background(), req, decodeLifecyclePayload)
			if err != nil || last.Cached || !last.Value.OK {
				t.Fatalf("replacement err=%v cached=%t", err, last.Cached)
			}
			reloaded, issue := readCostCheckpoint(req.Paths, req.TaskID, req.RunID, false)
			if issue != "" || reloaded == nil || reloaded.Pending != nil || reloaded.OmittedGenerations != 1 || reloaded.GenerationsObserved != 2 || len(reloaded.Generations) != 1 || reloaded.Generations[0].GenerationID != last.Draft.RowID {
				t.Fatalf("incorrect generation counts after recovery: %#v %q", reloaded, issue)
			}
			requireCostAttempts(t, reloaded.Evidence, "A", "B")
			if slices.Contains(reloaded.Evidence.Gaps, llm.CostGapConflict) {
				t.Fatal("reset introduced conflict")
			}
		})
	}
}

func TestRequestCostResetSkipsCheckpointWithoutHistory(t *testing.T) {
	statedirtest.Hermetic(t)
	paths := Paths{LLMTasksDir: t.TempDir()}
	meta := Metadata{SchemaVersion: SchemaVersion, TaskID: "ordinary", Adapter: "claude_cli", InputFingerprint: "before"}
	if err := WriteMetadata(paths, meta); err != nil {
		t.Fatal(err)
	}
	path, err := paths.RequestCostCheckpoint(meta.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := ResetIfInputFingerprintChanged(paths, meta.TaskID, "after"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected checkpoint: %v", err)
	}
	if _, ok, err := ReadMetadata(paths, meta.TaskID); err != nil || ok {
		t.Fatalf("task was not reset: %v", err)
	}
}

func TestRequestCostUnavailableStorageDoesNotBlockCachedOutput(t *testing.T) {
	for _, producing := range []bool{false, true} {
		t.Run(fmt.Sprint(producing), func(t *testing.T) {
			a := newLifecycleCostAdapter()
			req := lifecycleRequest(t, newLifecycleStore(), a)
			response := lifecycleCostResponse("A", `{"ok":true}`)
			if !producing {
				a.NameValue = "claude_cli"
				req.Adapter = a.FakeAdapter
				response.RequestCostEvidence = nil
			}
			a.Queue(llm.FakeResult{SessionID: "provider-A", Response: response})
			if _, err := RunStructured(context.Background(), req, decodeLifecyclePayload); err != nil {
				t.Fatal(err)
			}
			path, err := req.Paths.RequestCostCheckpoint(req.TaskID)
			if err != nil {
				t.Fatal(err)
			}
			dir := filepath.Dir(path)
			if producing {
				if err := os.Rename(dir, dir+".unavailable"); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(dir, []byte("not a directory"), 0o600); err != nil {
				t.Fatal(err)
			}
			cached, ok, err := LoadStructured(context.Background(), req, decodeLifecyclePayload)
			if err != nil || !ok || !cached.Cached || !cached.Value.OK {
				t.Fatalf("load hit=%t err=%v", ok, err)
			}
			cached, err = RunStructured(context.Background(), req, decodeLifecyclePayload)
			if err != nil || !cached.Cached || !cached.Value.OK || len(a.Requests()) != 1 {
				t.Fatalf("reuse err=%v requests=%d", err, len(a.Requests()))
			}
			if producing {
				req.TaskID = "fresh"
				if _, err := RunStructured(context.Background(), req, decodeLifecyclePayload); err == nil || !strings.Contains(err.Error(), "before dispatch") || len(a.Requests()) != 1 {
					t.Fatalf("unprotected dispatch: %v", err)
				}
			}
		})
	}
}

func TestRequestCostReservedDirectoriesAreNotTasks(t *testing.T) {
	paths := Paths{LLMTasksDir: t.TempDir()}
	if err := WriteMetadata(paths, Metadata{TaskID: "task", SchemaVersion: SchemaVersion}); err != nil {
		t.Fatal(err)
	}
	for _, reserved := range []string{costHistoryDir, taskLocksDir} {
		// A directory in place of a file forces a read error even as root.
		if err := os.MkdirAll(filepath.Join(paths.LLMTasksDir, reserved, "metadata.json"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	all, err := ListMetadata(paths)
	if err != nil || len(all) != 1 || all[0].TaskID != "task" {
		t.Fatalf("listed %#v: %v", all, err)
	}
}

func TestRequestCostResetIgnoresMalformedOptionalHistory(t *testing.T) {
	statedirtest.Hermetic(t)
	for _, raw := range []string{`"bad"`, `{"version":99}`, `{"version":1,"attempts":"bad"}`} {
		paths := Paths{LLMTasksDir: t.TempDir()}
		path, err := paths.Metadata("task")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		data := []byte(`{"task_id":"task","schema_version":4,"adapter":"claude_cli","input_fingerprint":"before","request_cost_evidence":` + raw + `}`)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(paths.LLMTasksDir, costHistoryDir), []byte("unavailable"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := ResetIfInputFingerprintChanged(paths, "task", "after"); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stale task was not reset: %v", err)
		}
	}
}

func TestRequestCostResetEmptyForeignEnvelopeCannotReplaceHistory(t *testing.T) {
	a := newLifecycleCostAdapter()
	req := lifecycleRequest(t, newLifecycleStore(), a)
	a.Queue(llm.FakeResult{Response: lifecycleCostResponse("A", `{"ok":true}`)})
	if _, err := RunStructured(context.Background(), req, decodeLifecyclePayload); err != nil {
		t.Fatal(err)
	}
	meta, ok, err := ReadMetadata(req.Paths, req.TaskID)
	if err != nil || !ok || meta.RequestCostCheckpoint == nil {
		t.Fatalf("missing binding: %v", err)
	}
	foreign, err := newCostCheckpoint(req.Paths, req.TaskID, "different")
	if err != nil {
		t.Fatal(err)
	}
	meta.RequestCostEvidence = foreign.Evidence
	if err := WriteMetadata(req.Paths, meta); err != nil {
		t.Fatal(err)
	}
	if err := ResetIfInputFingerprintChanged(req.Paths, req.TaskID, "changed"); err != nil {
		t.Fatal(err)
	}
	c, gap := readCostCheckpoint(req.Paths, req.TaskID, req.RunID, false)
	if gap != "" || c == nil || c.RunID != req.RunID {
		t.Fatalf("lost original checkpoint: %q", gap)
	}
	requireCostAttempts(t, c.Evidence, "A")
}

func TestRequestCostReadOnlyCacheReuse(t *testing.T) {
	for _, producer := range []bool{false, true} {
		a := newLifecycleCostAdapter()
		req := lifecycleRequest(t, newLifecycleStore(), a)
		response := lifecycleCostResponse("A", `{"ok":true}`)
		if !producer {
			req.Adapter = a.FakeAdapter
			a.NameValue = "claude_cli"
			response.RequestCostEvidence = nil
		}
		a.Queue(llm.FakeResult{SessionID: "provider-A", Response: response})
		if _, err := RunStructured(context.Background(), req, decodeLifecyclePayload); err != nil {
			t.Fatal(err)
		}
		root := req.Paths.LLMTasksDir
		// Also obstruct the old lock location for privileged test runners.
		if err := os.WriteFile(filepath.Join(root, taskLocksDir), []byte("reserved"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(root, 0o500); err != nil { // #nosec G302 -- temporary directory needs owner traversal but no writes.
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Chmod(root, 0o700); err != nil { // #nosec G302 -- restore owner-only directory access for cleanup.
				t.Error(err)
			}
		})
		loaded, ok, err := LoadStructured(context.Background(), req, decodeLifecyclePayload)
		if err != nil || !ok || !loaded.Cached || !loaded.Value.OK {
			t.Fatalf("load=%t err=%v", ok, err)
		}
		reused, err := RunStructured(context.Background(), req, decodeLifecyclePayload)
		if err != nil || !reused.Cached || !reused.Value.OK || len(a.Requests()) != 1 {
			t.Fatalf("calls=%d err=%v", len(a.Requests()), err)
		}
	}
}

func TestRequestCostLockSurvivesDirectoryCreationAndAliases(t *testing.T) {
	statedirtest.Hermetic(t)
	dir := t.TempDir()
	root := filepath.Join(dir, "artifact", "llm-tasks")
	lock, err := acquireTaskLock(Paths{LLMTasksDir: root}, " task ")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := lock.Release(); err != nil {
			t.Error(err)
		}
	}()
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	check := func(name string) {
		t.Helper()
		other, err := acquireTaskLock(Paths{LLMTasksDir: name}, "task")
		if err == nil {
			_ = other.Release()
		}
		if !errors.Is(err, runlock.ErrHeld) {
			t.Fatalf("overlapping task lock: %v", err)
		}
	}
	check(root)
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(root, alias); err == nil {
		check(alias)
	}
}

func TestRequestCostAliasResetRetainsOriginalAttempts(t *testing.T) {
	a := newLifecycleCostAdapter()
	req := lifecycleRequest(t, newLifecycleStore(), a)
	original := req.Paths
	a.Queue(llm.FakeResult{SessionID: "first", Response: lifecycleCostResponse("A", `{"ok":true}`)})
	if _, err := RunStructured(context.Background(), req, decodeLifecyclePayload); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(original.LLMTasksDir, alias); err != nil {
		t.Skipf("directory symlinks unavailable: %v", err)
	}
	req.Paths.LLMTasksDir = alias
	req.InputFingerprint = "second"
	if err := ResetIfInputFingerprintChanged(req.Paths, req.TaskID, req.InputFingerprint); err != nil {
		t.Fatal(err)
	}
	a.Queue(llm.FakeResult{SessionID: "second", Response: lifecycleCostResponse("B", `{"ok":true}`)})
	got, err := RunStructured(context.Background(), req, decodeLifecyclePayload)
	if err != nil || got.Cached {
		t.Fatalf("alias retry: %v", err)
	}
	for _, paths := range []Paths{original, req.Paths} {
		c, gap := readCostCheckpoint(paths, req.TaskID, req.RunID, false)
		if gap != "" || c == nil || slices.Contains(c.Evidence.Gaps, llm.CostGapScope) {
			t.Fatalf("aliased scope mismatch: %s", gap)
		}
		requireCostAttempts(t, c.Evidence, "A", "B")
	}
}

func TestRequestCostBindingRequiresExplicitRunID(t *testing.T) {
	statedirtest.Hermetic(t)
	for _, value := range []string{"missing", "null", "empty", "missing-sequence", "null-sequence", "zero-sequence"} {
		t.Run(value, func(t *testing.T) {
			paths := Paths{LLMTasksDir: t.TempDir()}
			scope, err := artifactCostScope(paths)
			if err != nil {
				t.Fatal(err)
			}
			binding := map[string]any{"version": 1, "artifact_scope": scope, "task_id": "task", "sequence": 1, "digest": strings.Repeat("a", 64)}
			switch value {
			case "null":
				binding["run_id"] = nil
			case "empty":
				binding["run_id"] = ""
			case "missing-sequence", "null-sequence", "zero-sequence":
				binding["run_id"] = ""
				switch value {
				case "missing-sequence":
					delete(binding, "sequence")
				case "null-sequence":
					binding["sequence"] = nil
				case "zero-sequence":
					binding["sequence"] = 0
				}
			}
			data, err := json.Marshal(map[string]any{"task_id": "task", "input_fingerprint": "old", "request_cost_checkpoint": binding})
			if err != nil {
				t.Fatal(err)
			}
			path, err := paths.Metadata("task")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			meta, ok, err := ReadMetadata(paths, "task")
			if err != nil || !ok || (meta.RequestCostCheckpoint != nil) != (value == "empty") {
				t.Fatalf("binding=%#v err=%v", meta.RequestCostCheckpoint, err)
			}
			if err := os.WriteFile(filepath.Join(paths.LLMTasksDir, costHistoryDir), []byte("unavailable"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := ResetIfInputFingerprintChanged(paths, "task", "new"); (err != nil) != (value == "empty") {
				t.Fatalf("reset error = %v", err)
			}
		})
	}
}

func TestRequestCostRootCaseMatchesFilesystem(t *testing.T) {
	statedirtest.Hermetic(t)
	parent := t.TempDir()
	first := Paths{LLMTasksDir: filepath.Join(parent, "Example")}
	second := Paths{LLMTasksDir: filepath.Join(parent, "example")}
	for _, paths := range []Paths{first, second} {
		if err := os.MkdirAll(paths.LLMTasksDir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	a, err := os.Stat(first.LLMTasksDir)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.Stat(second.LLMTasksDir)
	if err != nil {
		t.Fatal(err)
	}
	same := os.SameFile(a, b)
	t.Logf("case aliases on this volume: %t", same)
	one, err := artifactCostScope(first)
	if err != nil {
		t.Fatal(err)
	}
	two, err := artifactCostScope(second)
	if err != nil || (one == two) != same {
		t.Fatalf("scope identity disagrees with filesystem: %v", err)
	}
	lock, err := acquireTaskLock(first, "task")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Release() }()
	other, err := acquireTaskLock(second, "task")
	if err == nil {
		_ = other.Release()
	}
	if same && !errors.Is(err, runlock.ErrHeld) || !same && err != nil {
		t.Fatalf("case alias=%t lock err=%v", same, err)
	}
}

func TestRequestCostResetRefusesTwoRecoverableRuns(t *testing.T) {
	a := newLifecycleCostAdapter()
	req := lifecycleRequest(t, newLifecycleStore(), a)
	a.Queue(llm.FakeResult{Response: lifecycleCostResponse("A", `{"ok":true}`)})
	if _, err := RunStructured(context.Background(), req, decodeLifecyclePayload); err != nil {
		t.Fatal(err)
	}
	foreign, err := newCostCheckpoint(req.Paths, req.TaskID, "other")
	if err != nil {
		t.Fatal(err)
	}
	foreign.Pending = &pendingCostGeneration{GenerationID: "next", InputFingerprint: "later"}
	attempt := lifecycleCostResponse("B", "").RequestCostEvidence.Attempts[0]
	attempt.GenerationID = "previous"
	if !appendCostAttempt(foreign, attempt) {
		t.Fatal("append failed")
	}
	foreign.Evidence.AttemptsObserved = 1
	if err := writeCostCheckpoint(req.Paths, foreign); err != nil {
		t.Fatal(err)
	}
	metaPath, _ := req.Paths.Metadata(req.TaskID)
	costPath, _ := req.Paths.RequestCostCheckpoint(req.TaskID)
	read := func(path string) string {
		t.Helper()
		data, err := os.ReadFile(path) // #nosec G304 -- caller-owned fixture paths.
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	beforeMeta, beforeCost := read(metaPath), read(costPath)
	cached, ok, err := LoadStructured(context.Background(), req, decodeLifecyclePayload)
	if err != nil || !ok || !cached.Cached || !cached.Value.OK {
		t.Fatalf("load: %v", err)
	}
	e := cached.Draft.Response.RequestCostEvidence
	requireCostAttempts(t, e, "A")
	if !slices.Contains(e.Gaps, llm.CostGapScope) || beforeMeta != read(metaPath) || beforeCost != read(costPath) {
		t.Fatal("foreign checkpoint did not remain isolated")
	}
	if err := ResetIfInputFingerprintChanged(req.Paths, req.TaskID, "changed"); err == nil {
		t.Fatal("overwrote foreign history")
	}
	meta, ok, err := ReadMetadata(req.Paths, req.TaskID)
	if err != nil || !ok {
		t.Fatal("metadata lost")
	}
	requireCostAttempts(t, meta.RequestCostEvidence, "A")
	c, gap := readCostCheckpoint(req.Paths, req.TaskID, "other", false)
	if gap != "" || c == nil || c.Pending == nil || c.Digest != foreign.Digest {
		t.Fatal("checkpoint changed")
	}
	requireCostAttempts(t, c.Evidence, "B")
}

func TestRequestCostLedgerFailureLeavesAgreeingOlderMetadata(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(fmt.Sprint(missing), func(t *testing.T) {
			a := newLifecycleCostAdapter()
			store := newLifecycleStore()
			req := lifecycleRequest(t, store, a)
			for _, id := range []string{"A", "B"} {
				a.Queue(llm.FakeResult{Response: lifecycleCostResponse(id, "invalid")})
			}
			if _, err := RunStructured(context.Background(), req, decodeLifecyclePayload); err == nil {
				t.Fatal("invalid output succeeded")
			}
			if missing {
				path, err := req.Paths.RequestCostCheckpoint(req.TaskID)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			store.insertErr = errors.New("ledger failure")
			a.Queue(llm.FakeResult{SessionID: "reported", Response: lifecycleCostResponse("C", `{"ok":true}`)})
			if _, err := RunStructured(context.Background(), req, decodeLifecyclePayload); !errors.Is(err, store.insertErr) {
				t.Fatalf("ledger error: %v", err)
			}
			store.insertErr = nil
			a.Queue(llm.FakeResult{SessionID: "new", Response: lifecycleCostResponse("D", `{"ok":true}`)})
			got, err := RunStructured(context.Background(), req, decodeLifecyclePayload)
			if err != nil {
				t.Fatal(err)
			}
			e := got.Draft.Response.RequestCostEvidence
			requireCostAttempts(t, e, "A", "B", "C", "D")
			if slices.Contains(e.Gaps, llm.CostGapConflict) {
				t.Fatal("older matching metadata misclassified as conflict")
			}
		})
	}

}

func TestRequestCostForeignRetryWithoutSidecar(t *testing.T) {
	a := newLifecycleCostAdapter()
	req := lifecycleRequest(t, newLifecycleStore(), a)
	for _, id := range []string{"A", "B"} {
		a.Queue(llm.FakeResult{Response: lifecycleCostResponse(id, "invalid")})
	}
	if _, err := RunStructured(context.Background(), req, decodeLifecyclePayload); err == nil {
		t.Fatal("invalid output succeeded")
	}
	p, _ := req.Paths.RequestCostCheckpoint(req.TaskID)
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	req.RunID = "other"
	if _, err := RunStructured(context.Background(), req, decodeLifecyclePayload); err == nil || len(a.Requests()) != 2 {
		t.Fatal("foreign run retried")
	}
	if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("pending marker written")
	}
	meta, ok, err := ReadMetadata(req.Paths, req.TaskID)
	if err != nil || !ok {
		t.Fatal("metadata lost")
	}
	requireCostAttempts(t, meta.RequestCostEvidence, "A", "B")
}

func TestRequestCostStandardRunAliasContends(t *testing.T) {
	statedirtest.Hermetic(t)
	dir := t.TempDir()
	run := filepath.Join(dir, "runs", "pr", "head", "base", "scope", "run-1")
	root := filepath.Join(run, "llm-tasks")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "alias")
	if err := os.Symlink(run, alias); err != nil {
		t.Skip(err)
	}
	owner, err := acquireTaskLock(Paths{LLMTasksDir: root}, "task")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Release() }()
	if err := ResetIfInputFingerprintChanged(Paths{LLMTasksDir: filepath.Join(alias, "llm-tasks")}, "task", "new"); !errors.Is(err, runlock.ErrHeld) {
		t.Fatalf("alias reset: %v", err)
	}
}

func TestRequestCostMissingRootReadAndResetDoNotLock(t *testing.T) {
	req := lifecycleRequest(t, nil, newLifecycleCostAdapter())
	parent := filepath.Dir(req.Paths.LLMTasksDir)
	req.Paths.LLMTasksDir = filepath.Join(parent, "Example")
	owner, err := acquireTaskLock(req.Paths, req.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Release() }()
	if _, ok, err := LoadStructured(context.Background(), req, decodeLifecyclePayload); err != nil || ok {
		t.Fatalf("load: %v %t", err, ok)
	}
	if err := ResetIfInputFingerprintChanged(req.Paths, req.TaskID, "changed"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(parent, "example"), 0o700); err != nil {
		t.Fatal(err)
	}
}

func TestRequestCostRetargetedAliasKeepsOriginalRoot(t *testing.T) {
	a := newLifecycleCostAdapter()
	req := lifecycleRequest(t, newLifecycleStore(), a)
	original := req.Paths
	other := Paths{LLMTasksDir: t.TempDir()}
	if err := os.MkdirAll(original.LLMTasksDir, 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(original.LLMTasksDir, alias); err != nil {
		t.Skip(err)
	}
	req.Paths.LLMTasksDir = alias
	a.Queue(llm.FakeResult{Response: lifecycleCostResponse("A", `{"ok":true}`)})
	_, err := RunStructured(context.Background(), req, func(data []byte) (lifecyclePayload, error) {
		if err := os.Remove(alias); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(other.LLMTasksDir, alias); err != nil {
			t.Fatal(err)
		}
		return decodeLifecyclePayload(data)
	})
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(other.LLMTasksDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("alias redirected writes: %v %v", entries, err)
	}
	c, gap := readCostCheckpoint(original, req.TaskID, req.RunID, false)
	if gap != "" || c == nil || c.Pending != nil {
		t.Fatal("original checkpoint unfinished")
	}
	req.Paths = original
	got, ok, err := LoadStructured(context.Background(), req, decodeLifecyclePayload)
	if err != nil || !ok || !got.Value.OK {
		t.Fatalf("original cache missing: %v", err)
	}
	requireCostAttempts(t, got.Draft.Response.RequestCostEvidence, "A")
}

func TestRequestCostInvalidRequestLeavesNoArtifacts(t *testing.T) {
	req := lifecycleRequest(t, nil, newLifecycleCostAdapter())
	dir := t.TempDir()
	t.Chdir(dir)
	for _, root := range []string{"   ", "llm-tasks"} {
		req.Paths.LLMTasksDir = root
		req.RunID = ""
		req.AllowNoRunCache = root != "llm-tasks"
		if _, err := RunStructured(context.Background(), req, decodeLifecyclePayload); err == nil {
			t.Fatal("invalid request accepted")
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("unexpected state: %v %v", entries, err)
	}
}

func TestRequestCostBindingOnlyDetectsOlderCheckpoint(t *testing.T) {
	a := newLifecycleCostAdapter()
	req := lifecycleRequest(t, newLifecycleStore(), a)
	a.Queue(llm.FakeResult{Response: lifecycleCostResponse("A", `{"ok":true}`)})
	if _, err := RunStructured(context.Background(), req, decodeLifecyclePayload); err != nil {
		t.Fatal(err)
	}
	meta, ok, err := ReadMetadata(req.Paths, req.TaskID)
	if err != nil || !ok || meta.RequestCostCheckpoint == nil {
		t.Fatal("missing binding")
	}
	meta.RequestCostEvidence = nil
	meta.RequestCostCheckpoint.Sequence++
	meta.RequestCostCheckpoint.Digest = strings.Repeat("c", 64)
	if err := WriteMetadata(req.Paths, meta); err != nil {
		t.Fatal(err)
	}
	cached, ok, err := LoadStructured(context.Background(), req, decodeLifecyclePayload)
	if err != nil || !ok || !cached.Value.OK || !slices.Contains(cached.Draft.Response.RequestCostEvidence.Gaps, llm.CostGapConflict) {
		t.Fatal("newer binding overlooked")
	}
	if err := ResetIfInputFingerprintChanged(req.Paths, req.TaskID, "changed"); err != nil {
		t.Fatal(err)
	}
	c, gap := readCostCheckpoint(req.Paths, req.TaskID, req.RunID, false)
	if gap != "" || c == nil || !slices.Contains(c.Evidence.Gaps, llm.CostGapConflict) {
		t.Fatal("reset lost binding conflict")
	}
}

func TestRequestCostInvalidAttemptDoesNotForceResetWrite(t *testing.T) {
	for _, attempt := range []string{"null", "{}", `{"generation_id":"g","ordinal":2,"validation_phase":"initial","adapter_attempt":1}`} {
		t.Run(attempt, func(t *testing.T) {
			paths := Paths{LLMTasksDir: filepath.Join(t.TempDir(), "llm-tasks")}
			path, err := paths.Metadata("task")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			scope, err := artifactCostScope(paths)
			if err != nil {
				t.Fatal(err)
			}
			data := fmt.Sprintf(`{"task_id":"task","input_fingerprint":"before","request_cost_evidence":{"version":1,"source":"openai_responses","scope":"task_artifact_history","artifact_scope":%q,"task_id":"task","run_id":"run","attempts":[%s]}}`, scope, attempt)
			if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(paths.LLMTasksDir, costHistoryDir), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := ResetIfInputFingerprintChanged(paths, "task", "after"); err != nil {
				t.Fatal(err)
			}
		})
	}

}

func TestRequestCostSequenceAuthorityRequiresMatchingScope(t *testing.T) {
	for _, variant := range []string{"same", "digest", "task", "run", "root"} {
		t.Run(variant, func(t *testing.T) {
			a := newLifecycleCostAdapter()
			req := lifecycleRequest(t, newLifecycleStore(), a)
			a.Queue(llm.FakeResult{Response: lifecycleCostResponse("A", `{"ok":true}`)})
			if _, err := RunStructured(context.Background(), req, decodeLifecyclePayload); err != nil {
				t.Fatal(err)
			}
			meta, ok, err := ReadMetadata(req.Paths, req.TaskID)
			if err != nil || !ok {
				t.Fatal("missing metadata")
			}
			extra := lifecycleCostResponse("B", "").RequestCostEvidence.Attempts[0]
			extra.GenerationID = "other"
			meta.RequestCostEvidence.Attempts = append(meta.RequestCostEvidence.Attempts, extra)
			meta.RequestCostEvidence.AttemptsObserved++
			want := []string{"A"}
			switch variant {
			case "run", "task", "root":
				want = append(want, "B")
				switch variant {
				case "run":
					meta.RequestCostCheckpoint.RunID = "foreign"
				case "task":
					meta.RequestCostCheckpoint.TaskID = "foreign"
				case "root":
					meta.RequestCostCheckpoint.ArtifactScope = strings.Repeat("b", 64)
				}
			case "digest":
				meta.RequestCostCheckpoint.Digest = strings.Repeat("d", 64)
			}
			if err := WriteMetadata(req.Paths, meta); err != nil {
				t.Fatal(err)
			}
			cached, ok, err := LoadStructured(context.Background(), req, decodeLifecyclePayload)
			if err != nil || !ok || !cached.Value.OK {
				t.Fatalf("cache: %v", err)
			}
			requireCostAttempts(t, cached.Draft.Response.RequestCostEvidence, want...)
			if !slices.Contains(cached.Draft.Response.RequestCostEvidence.Gaps, llm.CostGapConflict) {
				t.Fatal("conflict missing on load")
			}
			if err := ResetIfInputFingerprintChanged(req.Paths, req.TaskID, "after"); err != nil {
				t.Fatal(err)
			}
			c, gap := readCostCheckpoint(req.Paths, req.TaskID, req.RunID, false)
			if gap != "" || c == nil || !slices.Contains(c.Evidence.Gaps, llm.CostGapConflict) {
				t.Fatal("conflict not preserved")
			}
			requireCostAttempts(t, c.Evidence, want...)
		})
	}

}

func TestRequestCostFinalizationReclaimsPendingBytes(t *testing.T) {
	req := lifecycleRequest(t, nil, newLifecycleCostAdapter())
	req.RunID = ""
	req.AllowNoRunCache = true
	paths := req.Paths
	c, err := newCostCheckpoint(paths, req.TaskID, req.RunID)
	if err != nil {
		t.Fatal(err)
	}
	invocation := lifecycleCostResponse("last", "").RequestCostEvidence
	pending := &pendingCostGeneration{GenerationID: strings.Repeat("<", 256), InputFingerprint: strings.Repeat(">", 256)}
	final := invocation.Attempts[0]
	final.GenerationID = pending.GenerationID
	for i := 0; i < 64; i++ {
		a := lifecycleCostResponse(fmt.Sprint(i), "").RequestCostEvidence.Attempts[0]
		a.GenerationID = fmt.Sprintf("%03d", i) + strings.Repeat("<", 253)
		a.RequestedModel = strings.Repeat("<", 256)
		a.ObservedModel = lifecycleCostPtr(strings.Repeat("x", 256))
		a.ProviderResponseID = lifecycleCostPtr(fmt.Sprintf("%03d", i) + strings.Repeat("y", 253))
		if !appendCostAttempt(c, a) {
			break
		}
		c.Evidence.AttemptsObserved++
		c.Pending = pending
		probe := *c
		probe.Evidence = llm.CloneRequestCostEvidence(c.Evidence)
		if !appendCostAttempt(&probe, final) {
			probe.Pending = nil
			if appendCostAttempt(&probe, final) {
				if err := writeCostCheckpoint(paths, c); err != nil {
					t.Fatal(err)
				}
				path, _ := paths.RequestCostCheckpoint(req.TaskID)
				restore := obstructCostDirectory(t, path)
				if err := finishCostGeneration(paths, c, invocation); err == nil {
					t.Fatal("expected failed final write")
				}
				restore()
				if c.Evidence.Truncated || len(c.Evidence.Attempts) != i+2 {
					t.Fatal("pending marker displaced final attempt")
				}
				meta := BaseMetadata(req, SessionDraft{})
				meta.Status = StatusSucceeded
				meta.RequestCostEvidence = c.Evidence
				if err := WriteSuccess(paths, &meta, []byte(`{"ok":true}`)); err != nil {
					t.Fatal(err)
				}
				check := func(e *llm.RequestCostEvidence) {
					t.Helper()
					if e == nil || e.Truncated || len(e.Attempts) != i+2 {
						t.Fatal("recovered prefix truncated")
					}
					last := e.Attempts[i+1]
					if last.ProviderResponseID == nil || *last.ProviderResponseID != "last" {
						t.Fatal("last observation lost")
					}
				}
				got, ok, err := LoadStructured(context.Background(), req, decodeLifecyclePayload)
				if err != nil || !ok || !got.Value.OK {
					t.Fatalf("cache load: %v", err)
				}
				check(got.Draft.Response.RequestCostEvidence)
				if err := ResetIfInputFingerprintChanged(paths, req.TaskID, "after"); err != nil {
					t.Fatal(err)
				}
				saved, gap := readCostCheckpoint(paths, req.TaskID, req.RunID, false)
				if gap != "" || saved == nil || saved.Pending == nil {
					t.Fatal("pending marker lost")
				}
				check(saved.Evidence)
				return
			}
		}
		c.Pending = nil
	}
	t.Fatal("fixture did not reach byte boundary")
}

func TestRequestCostResetKeepsOnlyRecoverableAttempts(t *testing.T) {
	paths := Paths{LLMTasksDir: filepath.Join(t.TempDir(), "llm-tasks")}
	c, err := newCostCheckpoint(paths, "task", "run")
	if err != nil {
		t.Fatal(err)
	}
	a := lifecycleCostResponse("A", "").RequestCostEvidence.Attempts[0]
	a.GenerationID = "g"
	c.Evidence.Attempts = []llm.RequestCostAttempt{a, {}}
	c.Evidence.AttemptsObserved = 2
	meta := Metadata{SchemaVersion: SchemaVersion, TaskID: "task", InputFingerprint: "old", RequestCostEvidence: c.Evidence}
	if err := WriteMetadata(paths, meta); err != nil {
		t.Fatal(err)
	}
	if err := ResetIfInputFingerprintChanged(paths, "task", "new"); err != nil {
		t.Fatal(err)
	}
	got, gap := readCostCheckpoint(paths, "task", "run", false)
	if gap != "" || got == nil || got.Evidence.AttemptsObserved != 2 || got.Evidence.DroppedAttempts != 1 || !slices.Contains(got.Evidence.Gaps, llm.CostGapInvalid) {
		t.Fatal("invalid record counted or valid history lost")
	}
	requireCostAttempts(t, got.Evidence, "A")
}

func TestRequestCostResetCombinesDisjointOmissions(t *testing.T) {
	paths := Paths{LLMTasksDir: filepath.Join(t.TempDir(), "llm-tasks")}
	c, err := newCostCheckpoint(paths, "task", "run")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < llm.MaxRequestCostAttempts-1; i++ {
		a := lifecycleCostResponse(fmt.Sprint(i), "").RequestCostEvidence.Attempts[0]
		a.GenerationID = fmt.Sprint(i)
		if !appendCostAttempt(c, a) {
			t.Fatal("fixture did not fit")
		}
		c.Evidence.AttemptsObserved++
	}
	c.Evidence.Truncated = true
	if err := writeCostCheckpoint(paths, c); err != nil {
		t.Fatal(err)
	}
	e := llm.CloneRequestCostEvidence(c.Evidence)
	extra := lifecycleCostResponse("extra", "").RequestCostEvidence.Attempts[0]
	extra.GenerationID = "extra"
	e.Attempts = append(e.Attempts, extra)
	e.Truncated = true
	e.DroppedAttempts = 1
	e.AttemptsObserved = llm.MaxRequestCostAttempts + 1
	meta := Metadata{SchemaVersion: SchemaVersion, TaskID: "task", InputFingerprint: "old", RequestCostEvidence: e}
	for range 2 {
		if err := WriteMetadata(paths, meta); err != nil {
			t.Fatal(err)
		}
		if err := ResetIfInputFingerprintChanged(paths, "task", "new"); err != nil {
			t.Fatal(err)
		}
		saved, gap := readCostCheckpoint(paths, "task", "run", false)
		if gap != "" || saved == nil || saved.Evidence.DroppedAttempts != 2 || saved.Evidence.AttemptsObserved != llm.MaxRequestCostAttempts+1 {
			t.Fatal("disjoint omissions lost or counted twice")
		}
	}
}

func TestRequestCostCustomRootSharesLockAcrossDataRoots(t *testing.T) {
	paths := Paths{LLMTasksDir: filepath.Join(t.TempDir(), "custom")}
	if err := os.MkdirAll(paths.LLMTasksDir, 0o700); err != nil {
		t.Fatal(err)
	}
	statedirtest.Hermetic(t)
	owner, err := acquireTaskLock(paths, "task")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Release() }()
	statedirtest.Hermetic(t)
	other, err := acquireTaskLock(paths, "task")
	if err == nil {
		_ = other.Release()
	}
	if !errors.Is(err, runlock.ErrHeld) {
		t.Fatalf("alias lock: %v", err)
	}
}

func TestRequestCostMixedTypesAndUnprovenOrigin(t *testing.T) {
	for _, bad := range []string{"type", "duplicate", "issues", "unicode"} {
		t.Run(bad, func(t *testing.T) {
			paths := Paths{LLMTasksDir: filepath.Join(t.TempDir(), "llm-tasks")}
			c, err := newCostCheckpoint(paths, "task", "run")
			if err != nil {
				t.Fatal(err)
			}
			a := lifecycleCostResponse("A", "").RequestCostEvidence.Attempts[0]
			a.GenerationID = "g"
			c.Evidence.Attempts = []llm.RequestCostAttempt{a}
			c.Evidence.AttemptsObserved = 1
			c.Evidence.Gaps = nil
			c.Evidence.AttemptCountExact = true
			meta := Metadata{SchemaVersion: SchemaVersion, TaskID: "task", InputFingerprint: "before", ReviewerToolEvidence: &llm.ReviewerToolEvidence{DiffStatus: llm.DiffToolStatusSucceeded}, RequestCostEvidence: c.Evidence}
			if err := WriteMetadata(paths, meta); err != nil {
				t.Fatal(err)
			}
			read, ok, err := ReadMetadata(paths, "task")
			if err != nil || !ok {
				t.Fatal(err)
			}
			list, err := ListMetadata(paths)
			if err != nil || len(list) != 1 {
				t.Fatal("list failed")
			}
			for _, m := range []Metadata{read, list[0]} {
				requireCostAttempts(t, m.RequestCostEvidence, "A")
				if m.RequestCostEvidence.AttemptCountExact || !slices.Contains(m.RequestCostEvidence.Gaps, llm.CostGapLegacy) || m.ReviewerToolEvidence == nil || m.ReviewerToolEvidence.DiffStatus != llm.DiffToolStatusSucceeded {
					t.Fatal("incorrect metadata origin or tool evidence")
				}
			}
			path, _ := paths.Metadata("task")
			b, err := os.ReadFile(path) // #nosec G304 -- fixture.
			if err != nil {
				t.Fatal(err)
			}

			var fields map[string]json.RawMessage
			if err := json.Unmarshal(b, &fields); err != nil {
				t.Fatal(err)
			}
			var cost map[string]json.RawMessage
			if err := json.Unmarshal(fields["request_cost_evidence"], &cost); err != nil {
				t.Fatal(err)
			}
			second := lifecycleCostResponse("B", "").RequestCostEvidence.Attempts[0]
			second.GenerationID = "other"
			expected := llm.CostGapInvalid
			if bad == "issues" {
				expected = llm.CostGapOverflow
				second.Issues = make([]llm.CostEvidenceGap, llm.MaxRequestCostGaps+1)
				for i := range second.Issues {
					second.Issues[i] = llm.CostGapMissing
				}
			}
			secondData, err := json.Marshal(second)
			if err != nil {
				t.Fatal(err)
			}
			entry := string(secondData)
			if bad == "unicode" {
				entry = strings.Replace(entry, `"observed_model":"observed"`, `"observed_model":"\ud800"`, 1)
			}
			if bad == "duplicate" {
				entry = strings.Replace(entry, `"input_tokens":10`, `"input_tokens":10,"INPUT_TOKENS":2`, 1)
			}
			if bad == "type" {
				entry = strings.Replace(entry, `"input_tokens":10`, `"input_tokens":"bad"`, 1)
			}
			cost["attempts"] = json.RawMessage(strings.TrimSuffix(string(cost["attempts"]), "]") + "," + entry + "]")
			cost["attempts_observed"] = json.RawMessage("5")
			cost["dropped_attempts"] = json.RawMessage("3")
			cost["truncated"] = json.RawMessage("true")
			fields["request_cost_evidence"], err = json.Marshal(cost)
			if err != nil {
				t.Fatal(err)
			}
			b, err = json.Marshal(fields)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, b, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := ResetIfInputFingerprintChanged(paths, "task", "after"); err != nil {
				t.Fatal(err)
			}
			saved, gap := readCostCheckpoint(paths, "task", "run", false)
			if gap != "" || saved == nil || !slices.Contains(saved.Evidence.Gaps, expected) || saved.Evidence.AttemptsObserved != 5 || saved.Evidence.DroppedAttempts != 4 {
				t.Fatal("lost typed prefix or omitted observations")
			}
			requireCostAttempts(t, saved.Evidence, "A")
		})
	}

}

func TestRequestCostRejectsForeignGapsAndReorderedRecovery(t *testing.T) {
	a := newLifecycleCostAdapter()
	req := lifecycleRequest(t, newLifecycleStore(), a)
	a.Queue(llm.FakeResult{Response: lifecycleCostResponse("A", `{"ok":true}`)})
	if _, err := RunStructured(context.Background(), req, decodeLifecyclePayload); err != nil {
		t.Fatal(err)
	}
	meta, ok, err := ReadMetadata(req.Paths, req.TaskID)
	if err != nil || !ok {
		t.Fatal("metadata")
	}
	c, gap := readCostCheckpoint(req.Paths, req.TaskID, req.RunID, false)
	if gap != "" || c == nil {
		t.Fatal(gap)
	}
	foreign := llm.CloneRequestCostEvidence(c.Evidence)
	foreign.RunID = "different"
	foreign.Gaps = []llm.CostEvidenceGap{llm.CostGapOverflow}
	mergeCostObservations(c, foreign)
	if slices.Contains(c.Evidence.Gaps, llm.CostGapOverflow) || !slices.Contains(c.Evidence.Gaps, llm.CostGapScope) {
		t.Fatal("imported foreign diagnostics")
	}
	b := lifecycleCostResponse("B", "").RequestCostEvidence.Attempts[0]
	b.GenerationID = "b"
	last := lifecycleCostResponse("C", "").RequestCostEvidence.Attempts[0]
	last.GenerationID = "c"
	meta.RequestCostEvidence.Attempts = append(meta.RequestCostEvidence.Attempts, b, last)
	meta.RequestCostEvidence.AttemptsObserved = 3
	if err := WriteMetadata(req.Paths, meta); err != nil {
		t.Fatal(err)
	}
	c.Evidence.Attempts = append(c.Evidence.Attempts, last)
	c.Evidence.AttemptsObserved = 2
	if err := writeCostCheckpoint(req.Paths, c); err != nil {
		t.Fatal(err)
	}
	cached, ok, err := LoadStructured(context.Background(), req, decodeLifecyclePayload)
	if err != nil || !ok || !cached.Value.OK {
		t.Fatal(err)
	}
	requireCostAttempts(t, cached.Draft.Response.RequestCostEvidence, "A", "C")
	if err := ResetIfInputFingerprintChanged(req.Paths, req.TaskID, "after"); err != nil {
		t.Fatal(err)
	}
	saved, gap := readCostCheckpoint(req.Paths, req.TaskID, req.RunID, false)
	if gap != "" || saved == nil || !slices.Contains(saved.Evidence.Gaps, llm.CostGapConflict) {
		t.Fatal("conflict missing")
	}
	requireCostAttempts(t, saved.Evidence, "A", "C")
}

func TestRequestCostDuplicateBindingPreservesEvidence(t *testing.T) {
	a := newLifecycleCostAdapter()
	req := lifecycleRequest(t, newLifecycleStore(), a)
	a.Queue(llm.FakeResult{Response: lifecycleCostResponse("A", `{"ok":true}`)})
	if _, err := RunStructured(context.Background(), req, decodeLifecyclePayload); err != nil {
		t.Fatal(err)
	}
	path, _ := req.Paths.Metadata(req.TaskID)
	data, err := os.ReadFile(path) // #nosec G304 -- fixture metadata.
	if err != nil {
		t.Fatal(err)
	}
	altered := strings.Replace(string(data), `{`, `{"REQUEST_COST_CHECKPOINT":null,`, 1)
	if err := os.WriteFile(path, []byte(altered), 0o600); err != nil { // #nosec G703 -- fixture metadata path from lifecycleRequest.
		t.Fatal(err)
	}
	sidecar, _ := req.Paths.RequestCostCheckpoint(req.TaskID)
	if err := os.Remove(sidecar); err != nil {
		t.Fatal(err)
	}
	cached, ok, err := LoadStructured(context.Background(), req, decodeLifecyclePayload)
	if err != nil || !ok || !cached.Value.OK {
		t.Fatal(err)
	}
	requireCostAttempts(t, cached.Draft.Response.RequestCostEvidence, "A")
	if err := ResetIfInputFingerprintChanged(req.Paths, req.TaskID, "new"); err != nil {
		t.Fatal(err)
	}
	saved, gap := readCostCheckpoint(req.Paths, req.TaskID, req.RunID, false)
	if gap != "" || saved == nil || !slices.Contains(saved.Evidence.Gaps, llm.CostGapDuplicate) {
		t.Fatal("duplicate binding gap lost")
	}
	requireCostAttempts(t, saved.Evidence, "A")
}

func TestRequestCostFingerprintMatchesReuse(t *testing.T) {
	for _, fp := range []string{"", " explicit "} {
		a := newLifecycleCostAdapter()
		req := lifecycleRequest(t, newLifecycleStore(), a)
		req.InputFingerprint = fp
		a.Queue(llm.FakeResult{Response: lifecycleCostResponse("A", `{"ok":true}`)})
		if _, err := RunStructured(context.Background(), req, decodeLifecyclePayload); err != nil {
			t.Fatal(err)
		}
		c, gap := readCostCheckpoint(req.Paths, req.TaskID, req.RunID, false)
		m, ok, err := ReadMetadata(req.Paths, req.TaskID)
		if err != nil || !ok || gap != "" || c == nil || len(c.Generations) != 1 || m.InputFingerprint != c.Generations[0].InputFingerprint || ValidateMetadata(m, req, a.Name()) != nil {
			t.Fatal("inconsistent task identity")
		}
	}
}

func TestRequestCostCacheRejectsDifferentLedgerAdapter(t *testing.T) {
	a := newLifecycleCostAdapter()
	store := newLifecycleStore()
	req := lifecycleRequest(t, store, a)
	req.Model = "claude-sonnet-5-6"
	a.Queue(llm.FakeResult{SessionID: "provider", Response: lifecycleCostResponse("A", `{"ok":true}`)})
	got, err := RunStructured(context.Background(), req, decodeLifecyclePayload)
	if err != nil {
		t.Fatal(err)
	}
	row := store.sessions[got.Draft.RowID]
	row.Adapter = "claude_cli"
	store.sessions[got.Draft.RowID] = row
	cached, _, err := LoadStructured(context.Background(), req, decodeLifecyclePayload)
	if err == nil || !strings.Contains(err.Error(), "adapter") || cached.Cached || cached.Draft.Adapter != "" {
		t.Fatalf("unrelated pricing adapter returned: %v", err)
	}
}

func TestRequestCostNormalizationAliasesContend(t *testing.T) {
	parent := t.TempDir()
	first := Paths{LLMTasksDir: filepath.Join(parent, "caf\u00e9")}
	second := Paths{LLMTasksDir: filepath.Join(parent, "cafe\u0301")}
	if err := os.Mkdir(first.LLMTasksDir, 0o700); err != nil {
		t.Fatal(err)
	}
	a, err := os.Stat(first.LLMTasksDir)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.Stat(second.LLMTasksDir)
	if os.IsNotExist(err) || (err == nil && !os.SameFile(a, b)) {
		t.Skip("distinct Unicode names on this volume")
	}
	if err != nil {
		t.Fatal(err)
	}
	owner, err := acquireTaskLock(first, "task")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Release() }()
	contender, err := acquireTaskLock(second, "task")
	if err == nil {
		_ = contender.Release()
	}
	if !errors.Is(err, runlock.ErrHeld) {
		t.Fatalf("normalization alias acquired lock: %v", err)
	}
}

func TestRequestCostResetSkipsUnchangedSnapshot(t *testing.T) {
	a := newLifecycleCostAdapter()
	req := lifecycleRequest(t, newLifecycleStore(), a)
	a.Queue(llm.FakeResult{Response: lifecycleCostResponse("A", `{"ok":true}`)})
	if _, err := RunStructured(context.Background(), req, decodeLifecyclePayload); err != nil {
		t.Fatal(err)
	}
	old, gap := readCostCheckpoint(req.Paths, req.TaskID, req.RunID, false)
	if gap != "" || old == nil {
		t.Fatal(gap)
	}
	if err := ResetIfInputFingerprintChanged(req.Paths, req.TaskID, "new"); err != nil {
		t.Fatal(err)
	}
	after, gap := readCostCheckpoint(req.Paths, req.TaskID, req.RunID, false)
	if gap != "" || after == nil || old.Digest != after.Digest || old.Sequence != after.Sequence {
		t.Fatal("unchanged snapshot rewritten")
	}
}

func readCostCheckpoint(paths Paths, taskID, runID string, anyRun bool) (*costCheckpoint, llm.CostEvidenceGap) {
	c, gap, _ := loadCostCheckpoint(paths, taskID, runID, anyRun)
	return c, gap
}

func TestRequestCostMetadataLossOverlapsVerifiedSuffix(t *testing.T) {
	a := newLifecycleCostAdapter()
	req := lifecycleRequest(t, newLifecycleStore(), a)
	a.Queue(llm.FakeResult{Response: lifecycleCostResponse("A", "invalid")})
	a.Queue(llm.FakeResult{Response: lifecycleCostResponse("B", `{"ok":true}`)})
	if _, err := RunStructured(context.Background(), req, decodeLifecyclePayload); err != nil {
		t.Fatal(err)
	}
	meta, ok, err := ReadMetadata(req.Paths, req.TaskID)
	if err != nil || !ok {
		t.Fatal(err)
	}
	meta.RequestCostCheckpoint = nil
	meta.RequestCostEvidence.Attempts[1] = llm.RequestCostAttempt{}
	if err := WriteMetadata(req.Paths, meta); err != nil {
		t.Fatal(err)
	}
	cached, ok, err := LoadStructured(context.Background(), req, decodeLifecyclePayload)
	if err != nil || !ok || !cached.Value.OK {
		t.Fatal(err)
	}
	e := cached.Draft.Response.RequestCostEvidence
	requireCostAttempts(t, e, "A", "B")
	if e.DroppedAttempts != 0 || e.AttemptsObserved != 2 || e.Truncated || !slices.Contains(e.Gaps, llm.CostGapInvalid) {
		t.Fatal("verified suffix double counted")
	}
	req.InputFingerprint = "after"
	if err := ResetIfInputFingerprintChanged(req.Paths, req.TaskID, req.InputFingerprint); err != nil {
		t.Fatal(err)
	}
	a.Queue(llm.FakeResult{Response: lifecycleCostResponse("C", `{"ok":true}`)})
	got, err := RunStructured(context.Background(), req, decodeLifecyclePayload)
	if err != nil {
		t.Fatal(err)
	}
	requireCostAttempts(t, got.Draft.Response.RequestCostEvidence, "A", "B", "C")
}

func TestRequestCostInconsistentTruncationAllowsLaterAttempts(t *testing.T) {
	a := newLifecycleCostAdapter()
	req := lifecycleRequest(t, newLifecycleStore(), a)
	a.Queue(llm.FakeResult{Response: lifecycleCostResponse("A", `{"ok":true}`)})
	if _, err := RunStructured(context.Background(), req, decodeLifecyclePayload); err != nil {
		t.Fatal(err)
	}
	meta, ok, err := ReadMetadata(req.Paths, req.TaskID)
	if err != nil || !ok {
		t.Fatal(err)
	}
	meta.RequestCostEvidence.Truncated = true
	meta.RequestCostEvidence.DroppedAttempts = 4
	if err := WriteMetadata(req.Paths, meta); err != nil {
		t.Fatal(err)
	}
	path, _ := req.Paths.RequestCostCheckpoint(req.TaskID)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	req.InputFingerprint = "after"
	if err := ResetIfInputFingerprintChanged(req.Paths, req.TaskID, req.InputFingerprint); err != nil {
		t.Fatal(err)
	}
	a.Queue(llm.FakeResult{Response: lifecycleCostResponse("B", `{"ok":true}`)})
	result, err := RunStructured(context.Background(), req, decodeLifecyclePayload)
	if err != nil {
		t.Fatal(err)
	}
	e := result.Draft.Response.RequestCostEvidence
	requireCostAttempts(t, e, "A", "B")
	if e.Truncated || !slices.Contains(e.Gaps, llm.CostGapInvalid) {
		t.Fatal("invalid truncation survived recovery")
	}
}

func TestRequestCostFutureCheckpointIsReadOnly(t *testing.T) {
	a := newLifecycleCostAdapter()
	req := lifecycleRequest(t, newLifecycleStore(), a)
	a.Queue(llm.FakeResult{Response: lifecycleCostResponse("A", `{"ok":true}`)})
	if _, err := RunStructured(context.Background(), req, decodeLifecyclePayload); err != nil {
		t.Fatal(err)
	}
	path, _ := req.Paths.RequestCostCheckpoint(req.TaskID)
	const future = `{"version":2,"evidence":"new-format"}`
	if err := os.WriteFile(path, []byte(future), 0o600); err != nil {
		t.Fatal(err)
	}
	got, ok, err := LoadStructured(context.Background(), req, decodeLifecyclePayload)
	if err != nil || !ok || !got.Value.OK || !slices.Contains(got.Draft.Response.RequestCostEvidence.Gaps, llm.CostGapCheckpoint) {
		t.Fatal("validated cache unavailable or missing gap")
	}
	requireCostAttempts(t, got.Draft.Response.RequestCostEvidence, "A")
	if err := ResetIfInputFingerprintChanged(req.Paths, req.TaskID, "new"); err == nil {
		t.Fatal("reset replaced unsupported checkpoint")
	}
	if _, err := beginCostGeneration(req, "new", nil); err == nil {
		t.Fatal("dispatched over unsupported checkpoint")
	}
	after, err := os.ReadFile(path) // #nosec G304 -- test checkpoint.
	if err != nil || string(after) != future {
		t.Fatal("unsupported checkpoint changed")
	}
}
