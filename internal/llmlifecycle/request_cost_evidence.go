package llmlifecycle

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/open-cli-collective/codereview-cli/internal/fsatomic"
	"github.com/open-cli-collective/codereview-cli/internal/llm"
)

const (
	maxCostGenerations = 64
	taskLocksDir       = ".task-locks"
	costHistoryDir     = ".request-cost"
)

// RequestCostCheckpointBinding binds optional telemetry, never output reuse.
type RequestCostCheckpointBinding struct {
	Version       int    `json:"version"`
	ArtifactScope string `json:"artifact_scope"`
	RunID         string `json:"run_id"`
	TaskID        string `json:"task_id"`
	Sequence      uint64 `json:"sequence"`
	Digest        string `json:"digest"`
}

type costGeneration struct {
	GenerationID     string `json:"generation_id"`
	InputFingerprint string `json:"input_fingerprint"`
	EvidenceDigest   string `json:"evidence_digest"`
}

type pendingCostGeneration struct {
	GenerationID     string `json:"generation_id"`
	InputFingerprint string `json:"input_fingerprint"`
}

// Map-free fixed-order v1 digest projection; only self-digest is excluded.
type costCheckpointProjection struct {
	Version             int                      `json:"version"`
	ArtifactScope       string                   `json:"artifact_scope"`
	RunID               string                   `json:"run_id"`
	TaskID              string                   `json:"task_id"`
	Sequence            uint64                   `json:"sequence"`
	FreshOrigin         bool                     `json:"fresh_origin"`
	GenerationsObserved uint64                   `json:"generations_observed"`
	OmittedGenerations  uint64                   `json:"omitted_generations"`
	Evidence            *llm.RequestCostEvidence `json:"evidence"`
	Generations         []costGeneration         `json:"generations"`
	Pending             *pendingCostGeneration   `json:"pending"`
}

type costCheckpoint struct {
	costCheckpointProjection
	Digest string `json:"digest"`
}

// RequestCostCheckpoint lives outside the resettable task directory but inside
// the caller/run-owned artifact root covered by existing retention/purge.
func (p Paths) RequestCostCheckpoint(taskID string) (string, error) {
	if _, err := p.TaskDir(taskID); err != nil {
		return "", err
	}
	// Keep the checkpoint name inside NAME_MAX even when
	// the existing encoded task directory already uses that component budget.
	identity := sha256.Sum256([]byte(strings.TrimSpace(taskID)))
	return filepath.Join(p.LLMTasksDir, costHistoryDir, hex.EncodeToString(identity[:])+".json"), nil
}

func artifactCostScope(paths Paths) (string, error) {
	p, err := resolvedTaskRoot(paths)
	if err != nil {
		return "", err
	}
	h := sha256.Sum256([]byte(p))
	return hex.EncodeToString(h[:]), nil
}

func newCostCheckpoint(paths Paths, taskID, runID string) (*costCheckpoint, error) {
	scope, err := artifactCostScope(paths)
	if err != nil {
		return nil, err
	}
	if !llm.SafeCostString(strings.TrimSpace(taskID), 256) || (runID != "" && !llm.SafeCostString(runID, 256)) {
		return nil, errors.New("llmlifecycle: invalid request-cost scope identity")
	}
	e := llm.UnknownRequestCostEvidence(llm.CostGapLegacy)
	e.Scope = "task_artifact_history"
	e.ArtifactScope = scope
	e.TaskID = strings.TrimSpace(taskID)
	e.RunID = runID
	return &costCheckpoint{costCheckpointProjection: costCheckpointProjection{Version: 1, ArtifactScope: scope, TaskID: e.TaskID, RunID: runID, Evidence: e, Generations: []costGeneration{}}}, nil
}

func costCheckpointBytes(c *costCheckpoint) ([]byte, error) {
	return json.Marshal(c.costCheckpointProjection)
}
func checkpointDigest(c *costCheckpoint) (string, error) {
	b, err := costCheckpointBytes(c)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, _ = h.Write([]byte("cr-request-cost-checkpoint/v1\n"))
	_, _ = h.Write(b)
	return hex.EncodeToString(h.Sum(nil)), nil
}
func costGap(c *costCheckpoint, gap llm.CostEvidenceGap) {
	c.Evidence.Gaps = llm.AddCostGap(c.Evidence.Gaps, gap)
	c.Evidence.AttemptCountExact = false
}
func isCostDigest(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func loadCostCheckpoint(paths Paths, taskID, runID string, anyRun bool) (*costCheckpoint, llm.CostEvidenceGap, error) {
	p, err := paths.RequestCostCheckpoint(taskID)
	if err != nil {
		return nil, llm.CostGapCheckpoint, err
	}
	info, err := os.Lstat(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, llm.CostGapCheckpoint, nil
	}
	if err == nil && !info.Mode().IsRegular() {
		err = &os.PathError{Op: "read", Path: p, Err: os.ErrInvalid}
	}
	if err != nil {
		return nil, llm.CostGapCheckpoint, err
	}
	// A replacement FIFO must not block while we hold the task lock.
	f, err := os.OpenFile(p, os.O_RDONLY|checkpointReadFlags, 0) // #nosec G304 -- path is derived from the caller-owned root.
	if err != nil {
		return nil, llm.CostGapCheckpoint, err
	}
	defer f.Close()
	info, err = f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = &os.PathError{Op: "read", Path: p, Err: os.ErrInvalid}
	}
	if err != nil {
		return nil, llm.CostGapCheckpoint, err
	}
	b, err := io.ReadAll(io.LimitReader(f, llm.MaxRequestCostEvidenceBytes+1))
	if err != nil {
		return nil, llm.CostGapCheckpoint, err
	}
	// Do not overwrite data produced by a newer writer, even if its
	// payload cannot be represented by the current checkpoint structure.
	if len(b) > llm.MaxRequestCostEvidenceBytes {
		return nil, llm.CostGapOverflow, errors.New("llmlifecycle: checkpoint exceeds supported size")
	}
	var header struct {
		Version json.RawMessage `json:"version"`
	}
	if json.Unmarshal(b, &header) == nil && len(header.Version) > 0 && string(header.Version) != "1" {
		return nil, llm.CostGapCheckpoint, errors.New("llmlifecycle: unsupported request-cost checkpoint version")
	}
	c, gap := decodeCostCheckpoint(paths, taskID, runID, anyRun, b)
	return c, gap, nil
}

func decodeCostCheckpoint(paths Paths, taskID, runID string, anyRun bool, b []byte) (*costCheckpoint, llm.CostEvidenceGap) {
	var c costCheckpoint
	if !llm.RequestCostJSONValid(b) || json.Unmarshal(b, &c) != nil || c.Version != 1 || c.Evidence == nil {
		return nil, llm.CostGapCheckpoint
	}
	var rawScope struct {
		Evidence json.RawMessage `json:"evidence"`
		RunID    *string         `json:"run_id"`
	}
	if json.Unmarshal(b, &rawScope) != nil || !validRawMetadataCostScope(rawScope.Evidence) || rawScope.RunID == nil || (*rawScope.RunID != "" && !llm.SafeCostString(*rawScope.RunID, 256)) {
		return nil, llm.CostGapScope
	}
	scope, err := artifactCostScope(paths)
	if err != nil || c.ArtifactScope != scope || c.TaskID != strings.TrimSpace(taskID) || (!anyRun && c.RunID != runID) {
		return nil, llm.CostGapScope
	}
	if len(c.Generations) > maxCostGenerations || len(c.Evidence.Attempts) > llm.MaxRequestCostAttempts || len(c.Evidence.Gaps) > llm.MaxRequestCostGaps {
		return nil, llm.CostGapOverflow
	}
	if c.FreshOrigin || c.Evidence.Version != 1 || c.Evidence.Source != "openai_responses" || c.Evidence.Scope != "task_artifact_history" || c.Evidence.ArtifactScope != c.ArtifactScope || c.Evidence.RunID != c.RunID || c.Evidence.TaskID != c.TaskID {
		return nil, llm.CostGapScope
	}
	digest, err := checkpointDigest(&c)
	if err != nil || digest != c.Digest {
		return nil, llm.CostGapConflict
	}
	c.Evidence = llm.NormalizeRequestCostEvidence(c.Evidence)
	seen := map[string]bool{}
	for _, g := range c.Generations {
		if !llm.SafeCostString(g.GenerationID, 256) || (g.InputFingerprint != "" && !llm.SafeCostString(g.InputFingerprint, 256)) || (g.EvidenceDigest != "" && !isCostDigest(g.EvidenceDigest)) {
			return nil, llm.CostGapInvalid
		}
		if seen[g.GenerationID] {
			costGap(&c, llm.CostGapDuplicate)
		}
		seen[g.GenerationID] = true
	}
	if c.Pending != nil && (!llm.SafeCostString(c.Pending.GenerationID, 256) || !llm.SafeCostString(c.Pending.InputFingerprint, 256)) {
		return nil, llm.CostGapInvalid
	}
	if c.Pending != nil && seen[c.Pending.GenerationID] {
		costGap(&c, llm.CostGapDuplicate)
	}
	if c.GenerationsObserved < uint64(len(c.Generations)) {
		costGap(&c, llm.CostGapInvalid)
	}
	validateCostAttemptIdentities(&c)
	costGap(&c, llm.CostGapLegacy)
	return &c, ""
}

func validateCostAttemptIdentities(c *costCheckpoint) {
	seen := map[string]bool{}
	ids := map[string]string{}
	ordinals := map[string]uint32{}
	for _, a := range c.Evidence.Attempts {
		key := fmt.Sprintf("%s/%d", a.GenerationID, a.Ordinal)
		if a.GenerationID == "" || a.Ordinal == 0 || a.AdapterAttempt == 0 || (a.ValidationPhase != "initial" && a.ValidationPhase != "correction") || seen[key] || a.Ordinal != ordinals[a.GenerationID]+1 {
			costGap(c, llm.CostGapDuplicate)
		}
		seen[key] = true
		ordinals[a.GenerationID] = a.Ordinal
		if a.ProviderResponseID != nil {
			if old, ok := ids[*a.ProviderResponseID]; ok && old != key {
				costGap(c, llm.CostGapDuplicate)
			}
			ids[*a.ProviderResponseID] = key
		}
	}
}
func sameCostAttempt(a, b llm.RequestCostAttempt) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

// Admit only new records into the retained prefix, leaving framing/pending
// capacity. A later generation must not evict an earlier observation to fit.
func appendCostAttempt(c *costCheckpoint, a llm.RequestCostAttempt) bool {
	if len(c.Evidence.Attempts) >= llm.MaxRequestCostAttempts {
		return false
	}
	c.Evidence.Attempts = append(c.Evidence.Attempts, a)
	b, _ := costCheckpointBytes(c)
	if len(b) > llm.MaxRequestCostEvidenceBytes-llm.RequestCostReservedBytes {
		c.Evidence.Attempts = c.Evidence.Attempts[:len(c.Evidence.Attempts)-1]
		return false
	}
	return true
}
func appendCostGeneration(c *costCheckpoint, g costGeneration) bool {
	// An omitted descriptor can reflect interruption or recovery from
	// metadata alone. Only the actual count and byte limits exhaust space.
	if len(c.Generations) >= maxCostGenerations {
		return false
	}
	c.Generations = append(c.Generations, g)
	b, _ := costCheckpointBytes(c)
	if len(b) > llm.MaxRequestCostEvidenceBytes-llm.RequestCostReservedBytes {
		c.Generations = c.Generations[:len(c.Generations)-1]
		return false
	}
	return true
}

// Repeated snapshots are references, not new charges. A conflicting same-identity
// copy keeps the existing prefix and a sticky ambiguity/loss reason.
func mergeCostObservations(c *costCheckpoint, other *llm.RequestCostEvidence) {
	if other == nil {
		return
	}
	e := llm.NormalizeRequestCostEvidence(other)
	if e.Scope != "task_artifact_history" || e.ArtifactScope != c.ArtifactScope || e.RunID != c.RunID || e.TaskID != c.TaskID {
		costGap(c, llm.CostGapScope)
		return
	}
	for _, gap := range e.Gaps {
		costGap(c, gap)
	}
	// Only an ordered extension of the verified prefix establishes
	// what came next. Never splice missing records into a different order.
	for i := 0; i < min(len(c.Evidence.Attempts), len(e.Attempts)); i++ {
		left, right := c.Evidence.Attempts[i], e.Attempts[i]
		if !sameCostAttempt(left, right) {
			costGap(c, llm.CostGapConflict)
			if left.GenerationID != right.GenerationID && left.ProviderResponseID != nil && right.ProviderResponseID != nil && *left.ProviderResponseID == *right.ProviderResponseID {
				costGap(c, llm.CostGapDuplicate)
			}
			return
		}
	}
	index := map[string]llm.RequestCostAttempt{}
	for _, a := range c.Evidence.Attempts {
		index[fmt.Sprintf("%s/%d", a.GenerationID, a.Ordinal)] = a
	}
	// Pending state uses the reserved framing bytes. Retain the marker
	// on disk, but give recovered attempts the same budget as finalization.
	budget := *c
	budget.Pending = nil
	blocked := c.Evidence.Truncated
	var omitted uint64
	for _, a := range e.Attempts {
		key := fmt.Sprintf("%s/%d", a.GenerationID, a.Ordinal)
		if prior, ok := index[key]; ok {
			if !sameCostAttempt(prior, a) {
				costGap(c, llm.CostGapConflict)
			}
			continue
		}
		if blocked || !appendCostAttempt(&budget, a) {
			blocked = true
			c.Evidence.Truncated = true
			omitted = llm.SaturatingCostAdd(omitted, 1)
			costGap(c, llm.CostGapOverflow)
			continue
		}
		index[key] = a
	}
	// Rejected metadata records were still present in that snapshot, so
	// its existing omissions are disjoint. Prior checkpoint omissions may
	// overlap both sets and must not be counted again on repeated recovery.
	// A longer verified prefix may already contain the metadata omissions.
	suffix := uint64(max(0, len(c.Evidence.Attempts)-len(e.Attempts)))
	unseen := e.DroppedAttempts - min(suffix, e.DroppedAttempts)
	dropped := llm.SaturatingCostAdd(unseen, omitted)
	c.Evidence.DroppedAttempts = max(c.Evidence.DroppedAttempts, dropped)
	known := llm.SaturatingCostAdd(uint64(len(c.Evidence.Attempts)), c.Evidence.DroppedAttempts)
	c.Evidence.AttemptsObserved = max(c.Evidence.AttemptsObserved, e.AttemptsObserved, known)
	c.Evidence.Truncated = c.Evidence.Truncated || (e.Truncated && (suffix == 0 || unseen > 0))
	validateCostAttemptIdentities(c)
	reconcileKnownCostGenerations(c)
}

// Metadata-only observations establish a lower bound on observed generations,
// but cannot recreate missing finalized fingerprints/digests. Keep those missing
// descriptors as omissions with a gap rather than reporting a zero count.
func reconcileKnownCostGenerations(c *costCheckpoint) {
	known := map[string]bool{}
	described := map[string]bool{}
	for _, g := range c.Generations {
		known[g.GenerationID] = true
		described[g.GenerationID] = true
	}
	for _, a := range c.Evidence.Attempts {
		// A failed final write may leave attempts in metadata and the
		// matching pending marker on disk. Count that generation once,
		// when beginCostGeneration retires the marker.
		if a.GenerationID != "" && (c.Pending == nil || c.Pending.GenerationID != a.GenerationID) {
			known[a.GenerationID] = true
		}
	}
	var missing uint64
	for id := range known {
		if !described[id] {
			missing++
		}
	}
	if uint64(len(known)) > c.GenerationsObserved {
		c.GenerationsObserved = uint64(len(known))
	}
	if missing > 0 {
		costGap(c, llm.CostGapMissing)
		if missing > c.OmittedGenerations {
			c.OmittedGenerations = missing
		}
	}
}

// Unknown placeholders from malformed optional data carry no recoverable
// task history. A binding must refer to this artifact root and task.
func hasTaskCostHistory(paths Paths, taskID string, meta Metadata) (bool, error) {
	taskID = strings.TrimSpace(taskID)
	if strings.TrimSpace(meta.TaskID) != taskID || (!meta.requestCostScopeValid && meta.RequestCostCheckpoint == nil) {
		return false, nil
	}
	scope, err := artifactCostScope(paths)
	if err != nil {
		return false, err
	}
	if b := meta.RequestCostCheckpoint; b != nil && b.ArtifactScope == scope && b.TaskID == taskID {
		return true, nil
	}
	return recoverableTaskObservations(meta, scope, taskID), nil
}

func recoverableTaskObservations(meta Metadata, scope, taskID string) bool {
	e := meta.RequestCostEvidence
	return meta.requestCostScopeValid && e != nil && e.Version == 1 && e.Source == "openai_responses" && e.Scope == "task_artifact_history" && e.ArtifactScope == scope && e.TaskID == taskID && (len(e.Attempts) > 0 || (e.Truncated && e.DroppedAttempts > 0 && e.AttemptsObserved == e.DroppedAttempts))
}

// The same bounded metadata-plus-sidecar reconciliation is used for execution,
// cache load, and reset, so reset cannot erase the last known A/B observations.
func reconcileCostCheckpoint(paths Paths, taskID, runID string, meta *Metadata, anyRun bool) (*costCheckpoint, error) {
	// Reset has no explicit RunID argument. Valid same-root/task metadata is
	// authoritative for its known observations; a foreign-run sidecar must not
	// win and cause that sole metadata prefix to be discarded before deletion.
	if anyRun && meta != nil && strings.TrimSpace(meta.TaskID) == strings.TrimSpace(taskID) {
		scope, err := artifactCostScope(paths)
		if err == nil && recoverableTaskObservations(*meta, scope, strings.TrimSpace(taskID)) {
			runID = meta.RequestCostEvidence.RunID
			anyRun = false
		}
	}
	// With no valid raw scope, retain an independently valid same-root/task
	// sidecar first. A binding is only a reference to a checkpoint: syntactic
	// validity alone cannot authorize replacing an existing checkpoint under
	// another run identity, including with an invented empty/no-run scope.
	c, gap, readErr := loadCostCheckpoint(paths, taskID, runID, true)
	if readErr != nil {
		return nil, &TaskError{status: StatusFailedBlocking, err: fmt.Errorf("llmlifecycle: read request-cost checkpoint: %w", readErr)}
	}
	if c != nil && !anyRun && c.RunID != runID {
		if c.Pending != nil || c.GenerationsObserved > 0 || len(c.Generations) > 0 || len(c.Evidence.Attempts) > 0 || c.Evidence.AttemptsObserved > 0 || c.Evidence.DroppedAttempts > 0 {
			return nil, errForeignCostHistory
		}
		c, gap = nil, llm.CostGapScope
	}
	if c == nil {
		if anyRun && meta != nil && meta.RequestCostCheckpoint != nil {
			b := meta.RequestCostCheckpoint
			scope, err := artifactCostScope(paths)
			if err == nil && b.Version == 1 && b.ArtifactScope == scope && b.TaskID == strings.TrimSpace(taskID) && (b.RunID == "" || llm.SafeCostString(b.RunID, 256)) {
				runID = b.RunID
			}
		}
		var err error
		c, err = newCostCheckpoint(paths, taskID, runID)
		if err != nil {
			return nil, err
		}
		costGap(c, gap)
	}

	if meta != nil {
		if strings.TrimSpace(meta.TaskID) != c.TaskID {
			costGap(c, llm.CostGapScope)
		} else {
			b := meta.RequestCostCheckpoint
			// A verified snapshot owns its sequence. Compare a parallel copy
			// without importing observations, even if its digest disagrees.
			sameHistory := b != nil && b.Version == 1 && b.ArtifactScope == c.ArtifactScope && b.RunID == c.RunID && b.TaskID == c.TaskID
			verified := c.Digest != ""
			if sameHistory && !verified {
				// A lost sidecar leaves a sequence floor, not a verified digest.
				c.Sequence = b.Sequence
			}
			sameSequence := sameHistory && verified && b.Sequence == c.Sequence
			if meta.requestCostScopeValid && sameSequence && meta.RequestCostEvidence != nil {
				left, _ := llm.RequestCostEvidenceDigest(c.Evidence)
				right, _ := llm.RequestCostEvidenceDigest(meta.RequestCostEvidence)
				if left != right {
					costGap(c, llm.CostGapConflict)
				}
			} else if meta.requestCostScopeValid {
				mergeCostObservations(c, meta.RequestCostEvidence)
			} else if meta.RequestCostEvidence != nil {
				costGap(c, llm.CostGapScope)
				for _, gap := range meta.RequestCostEvidence.Gaps {
					costGap(c, gap)
				}
			}
			if meta.RequestCostEvidence != nil && b == nil {
				costGap(c, llm.CostGapCheckpoint)
			} else if b != nil && ((meta.RequestCostEvidence != nil && !meta.requestCostScopeValid) || !sameHistory || (verified && b.Sequence > c.Sequence) || (sameSequence && b.Digest != c.Digest)) {
				costGap(c, llm.CostGapConflict)
			}
		}
	}
	if c.Pending != nil {
		costGap(c, llm.CostGapInterrupted)
	}
	c.Evidence = llm.NormalizeRequestCostEvidence(c.Evidence)
	return c, nil
}

func boundCostCheckpoint(c *costCheckpoint) {
	c.FreshOrigin = false
	costGap(c, llm.CostGapLegacy)
	c.Evidence = llm.NormalizeRequestCostEvidence(c.Evidence)
	if c.Generations == nil {
		c.Generations = []costGeneration{}
	}
	if len(c.Generations) > maxCostGenerations {
		c.OmittedGenerations = llm.SaturatingCostAdd(c.OmittedGenerations, uint64(len(c.Generations[maxCostGenerations:])))
		c.Generations = c.Generations[:maxCostGenerations]
		costGap(c, llm.CostGapOverflow)
	}
	for {
		b, _ := costCheckpointBytes(c)
		if len(b) <= llm.MaxRequestCostEvidenceBytes-128 {
			break
		}
		costGap(c, llm.CostGapOverflow)
		if len(c.Evidence.Attempts) > 0 {
			c.Evidence.Attempts = c.Evidence.Attempts[:len(c.Evidence.Attempts)-1]
			c.Evidence.DroppedAttempts = llm.SaturatingCostAdd(c.Evidence.DroppedAttempts, 1)
			c.Evidence.Truncated = true
		} else if len(c.Generations) > 0 {
			c.Generations = c.Generations[:len(c.Generations)-1]
			c.OmittedGenerations = llm.SaturatingCostAdd(c.OmittedGenerations, 1)
		} else {
			break
		}
	}
}

func writeCostCheckpoint(paths Paths, c *costCheckpoint) error {
	boundCostCheckpoint(c)
	if c.Sequence == ^uint64(0) {
		costGap(c, llm.CostGapOverflow)
	} else {
		c.Sequence++
	}
	digest, err := checkpointDigest(c)
	if err != nil {
		return err
	}
	c.Digest = digest
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	if len(b)+1 > llm.MaxRequestCostEvidenceBytes {
		return errors.New("llmlifecycle: request-cost checkpoint exceeds limit")
	}
	p, err := paths.RequestCostCheckpoint(c.TaskID)
	if err != nil {
		return err
	}
	return fsatomic.WritePrivateFile(p, append(b, '\n'))
}

func beginCostGeneration(req Request, id string, observed *Metadata) (*costCheckpoint, error) {
	if observed != nil {
		scope, err := artifactCostScope(req.Paths)
		if err != nil {
			return nil, err
		}
		if recoverableTaskObservations(*observed, scope, strings.TrimSpace(req.TaskID)) && observed.RequestCostEvidence.RunID != req.RunID {
			return nil, errors.New("llmlifecycle: refusing to replace task observations from another run")
		}
	}
	c, err := reconcileCostCheckpoint(req.Paths, req.TaskID, req.RunID, observed, false)
	if err != nil {
		return nil, fmt.Errorf("llmlifecycle: checkpoint before dispatch: %w", err)
	}
	fingerprint := effectiveInputFingerprint(req, adapterName(req.Adapter))
	if !llm.SafeCostString(id, 256) || !llm.SafeCostString(fingerprint, 256) {
		return nil, errors.New("llmlifecycle: invalid cost generation identity")
	}
	for _, g := range c.Generations {
		if g.GenerationID == id {
			return nil, errors.New("llmlifecycle: duplicate cost generation identity")
		}
	}
	for _, a := range c.Evidence.Attempts {
		if a.GenerationID == id {
			return nil, errors.New("llmlifecycle: duplicate cost generation identity")
		}
	}
	if c.Pending != nil {
		if c.Pending.GenerationID == id {
			return nil, errors.New("llmlifecycle: duplicate pending cost generation identity")
		}
		c.GenerationsObserved = llm.SaturatingCostAdd(c.GenerationsObserved, 1)
		c.OmittedGenerations = llm.SaturatingCostAdd(c.OmittedGenerations, 1)
		costGap(c, llm.CostGapInterrupted)
	}
	c.Pending = &pendingCostGeneration{GenerationID: id, InputFingerprint: fingerprint}
	if err := writeCostCheckpoint(req.Paths, c); err != nil {
		return nil, &TaskError{status: StatusFailedBlocking, err: fmt.Errorf("llmlifecycle: checkpoint before dispatch: %w", err)}
	}
	return c, nil
}

func finishCostGeneration(paths Paths, c *costCheckpoint, invocation *llm.RequestCostEvidence) error {
	if c == nil || c.Pending == nil {
		return errors.New("llmlifecycle: missing pending cost generation")
	}
	// Only the finalized projection consumes the retained byte budget. The
	// durable pending marker remains in place until the final rename succeeds.
	pending := c.Pending
	c.Pending = nil
	e := llm.NormalizeRequestCostEvidence(invocation)
	if e == nil || e.Scope != "invocation" {
		e = llm.UnknownRequestCostEvidence(llm.CostGapMissing)
	}
	for _, gap := range e.Gaps {
		costGap(c, gap)
	}
	c.Evidence.AttemptsObserved = llm.SaturatingCostAdd(c.Evidence.AttemptsObserved, e.AttemptsObserved)
	c.Evidence.DroppedAttempts = llm.SaturatingCostAdd(c.Evidence.DroppedAttempts, e.DroppedAttempts)
	// Preserve the invocation's retained prefix even when that invocation was
	// truncated; later attempts must not replace an already full task prefix.
	wasTruncated := c.Evidence.Truncated
	for _, a := range e.Attempts {
		a.GenerationID = pending.GenerationID
		if wasTruncated || !appendCostAttempt(c, a) {
			wasTruncated = true
			c.Evidence.Truncated = true
			c.Evidence.DroppedAttempts = llm.SaturatingCostAdd(c.Evidence.DroppedAttempts, 1)
			costGap(c, llm.CostGapOverflow)
		}
	}
	c.Evidence.Truncated = c.Evidence.Truncated || e.Truncated
	digest, err := llm.RequestCostEvidenceDigest(e)
	if err != nil {
		return err
	}
	c.GenerationsObserved = llm.SaturatingCostAdd(c.GenerationsObserved, 1)
	if !appendCostGeneration(c, costGeneration{GenerationID: pending.GenerationID, InputFingerprint: pending.InputFingerprint, EvidenceDigest: digest}) {
		c.OmittedGenerations = llm.SaturatingCostAdd(c.OmittedGenerations, 1)
		costGap(c, llm.CostGapOverflow)
	}

	validateCostAttemptIdentities(c)
	return writeCostCheckpoint(paths, c)
}

func checkpointBinding(c *costCheckpoint) *RequestCostCheckpointBinding {
	if c == nil {
		return nil
	}
	return &RequestCostCheckpointBinding{Version: 1, ArtifactScope: c.ArtifactScope, RunID: c.RunID, TaskID: c.TaskID, Sequence: c.Sequence, Digest: c.Digest}
}

var errForeignCostHistory = errors.New("llmlifecycle: refusing to replace request history from another run")

func overlayCostMetadata(paths Paths, taskID, runID string, meta *Metadata) {
	c, err := reconcileCostCheckpoint(paths, taskID, runID, meta, false)
	if err != nil {
		gap := llm.CostGapCheckpoint
		if errors.Is(err, errForeignCostHistory) {
			gap = llm.CostGapScope
		}
		scope, scopeErr := artifactCostScope(paths)
		if scopeErr == nil && recoverableTaskObservations(*meta, scope, strings.TrimSpace(taskID)) && meta.RequestCostEvidence.RunID == runID {
			e := llm.CloneRequestCostEvidence(meta.RequestCostEvidence)
			e.Gaps = llm.AddCostGap(e.Gaps, gap)
			e.AttemptCountExact = false
			meta.RequestCostEvidence = e
		} else {
			meta.RequestCostEvidence = llm.UnknownRequestCostEvidence(gap)
		}
		return
	}
	meta.RequestCostEvidence = llm.CloneRequestCostEvidence(c.Evidence)
}

// Both schema-4 readers share this decoder. Optional cost corruption must not
// invalidate valid output/tool fields. The existing whole metadata read remains
// unbounded; the nested cost envelope is bounded before typed nested decoding.
func decodeMetadata(data []byte, meta *Metadata) error {
	type ordinary Metadata
	var raw struct {
		*ordinary
		Cost    json.RawMessage `json:"request_cost_evidence"`
		Binding json.RawMessage `json:"request_cost_checkpoint"`
	}
	raw.ordinary = (*ordinary)(meta)
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	meta.requestCostScopeValid = validRawMetadataCostScope(raw.Cost)
	meta.RequestCostEvidence = llm.DecodeRequestCostEvidence(raw.Cost)
	if e := meta.RequestCostEvidence; e != nil && e.Scope == "task_artifact_history" {
		e.AttemptCountExact = false
		e.Gaps = llm.AddCostGap(e.Gaps, llm.CostGapLegacy)
	}
	meta.RequestCostCheckpoint = nil
	if len(raw.Binding) > 0 && string(raw.Binding) != "null" {
		b := decodeCostBinding(raw.Binding)
		if b == nil {
			if meta.RequestCostEvidence == nil {
				meta.RequestCostEvidence = llm.UnknownRequestCostEvidence(llm.CostGapInvalid)
			} else {
				meta.RequestCostEvidence.Gaps = llm.AddCostGap(meta.RequestCostEvidence.Gaps, llm.CostGapInvalid)
				meta.RequestCostEvidence.AttemptCountExact = false
			}
		} else {
			meta.RequestCostCheckpoint = b
		}
	}
	if len(raw.Cost) == 0 && len(raw.Binding) == 0 {
		return nil
	}
	dupEvidence, dupBinding := duplicateMetadataCostFields(data)
	if dupEvidence {
		meta.RequestCostEvidence = llm.UnknownRequestCostEvidence(llm.CostGapDuplicate)
		meta.requestCostScopeValid = false
	}
	if dupBinding {
		meta.RequestCostCheckpoint = nil
		if meta.RequestCostEvidence == nil {
			meta.RequestCostEvidence = llm.UnknownRequestCostEvidence(llm.CostGapDuplicate)
		} else {
			meta.RequestCostEvidence.Gaps = llm.AddCostGap(meta.RequestCostEvidence.Gaps, llm.CostGapDuplicate)
			meta.RequestCostEvidence.AttemptCountExact = false
		}
	}
	return nil
}

func decodeCostBinding(raw json.RawMessage) *RequestCostCheckpointBinding {
	// An explicit empty string identifies a no-run task. An absent or
	// null run ID cannot establish that scope.
	var wire struct {
		RequestCostCheckpointBinding
		RunID *string `json:"run_id"`
	}
	if len(raw) > llm.RequestCostReservedBytes || !llm.RequestCostJSONValid(raw) || json.Unmarshal(raw, &wire) != nil || wire.RunID == nil {
		return nil
	}
	b := wire.RequestCostCheckpointBinding
	b.RunID = *wire.RunID
	if b.Version != 1 || b.Sequence == 0 || !isCostDigest(b.Digest) || !llm.SafeCostString(b.TaskID, 256) || !isCostDigest(b.ArtifactScope) || (b.RunID != "" && !llm.SafeCostString(b.RunID, 256)) {
		return nil
	}
	return &b
}

func duplicateMetadataCostFields(data []byte) (evidence, binding bool) {
	d := json.NewDecoder(bytes.NewReader(data))
	token, err := d.Token()
	if err != nil || token != json.Delim('{') {
		return evidence, binding
	}
	seen := map[string]bool{}
	for d.More() {
		token, err = d.Token()
		if err != nil {
			return evidence, binding
		}
		key, ok := token.(string)
		if !ok {
			return evidence, binding
		}
		canonical := ""
		if strings.EqualFold(key, "request_cost_evidence") {
			canonical = "request_cost_evidence"
		}
		if strings.EqualFold(key, "request_cost_checkpoint") {
			canonical = "request_cost_checkpoint"
		}
		if canonical != "" {
			if seen[canonical] {
				if canonical == "request_cost_evidence" {
					evidence = true
				} else {
					binding = true
				}
			}
			seen[canonical] = true
		}
		var ignored json.RawMessage
		if d.Decode(&ignored) != nil {
			return evidence, binding
		}
	}
	return evidence, binding
}

// Scope validity is measured on the raw envelope before normalization can omit
// invalid strings. In particular, an omitted invalid RunID is not proof of an
// actual empty/no-run scope. Only this raw fact (or a valid binding) can guide
// reset's scope selection; it never establishes complete accounting history.
func validRawMetadataCostScope(raw json.RawMessage) bool {
	if len(raw) == 0 || len(raw) > llm.MaxRequestCostEvidenceBytes || !llm.RequestCostEnvelopeValid(raw) {
		return false
	}
	var scope struct {
		Version       int     `json:"version"`
		Source        string  `json:"source"`
		Scope         string  `json:"scope"`
		ArtifactScope string  `json:"artifact_scope"`
		RunID         *string `json:"run_id"`
		TaskID        string  `json:"task_id"`
	}
	if json.Unmarshal(raw, &scope) != nil {
		return false
	}
	return scope.Version == 1 && scope.Source == "openai_responses" && scope.Scope == "task_artifact_history" && isCostDigest(scope.ArtifactScope) && llm.SafeCostString(scope.TaskID, 256) && scope.RunID != nil && (*scope.RunID == "" || llm.SafeCostString(*scope.RunID, 256))
}
