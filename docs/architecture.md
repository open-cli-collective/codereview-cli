# Architecture Decisions

This document records review-pipeline boundaries that are intended to stay
stable as the implementation evolves.

The canonical runtime sequence, state ownership, rerun/fresh-session semantics,
and interrupted-run recovery contract live in
[review-lifecycle.md](review-lifecycle.md).

## Durable LLM Execution Boundary

All production structured LLM actions must flow through
`internal/llmlifecycle`. Callers describe the task ID, phase, prompt input,
structured output contract, model/effort, artifact paths, and run/session
scope. The lifecycle runner owns provider invocation, structured-output retry,
provider-session resume, pre-flight reuse, task metadata, accepted-output
artifacts, session persistence, progress breadcrumbs, and failure
classification.

The final commit marker for a task is
`llm-tasks/<encoded-task-id>/metadata.json`. Writers must publish validated
output or failed-attempt payloads first, persist the ledger session row when
the task is run-owned, and write metadata last. Resume code must trust only the
final metadata path, never temporary files or partial payloads.

New LLM-backed components must not call `internal/llm` structured helpers
directly. They should call `llmlifecycle` through explicit, fakeable
dependencies in unit tests and should return domain results rather than
posting comments or mutating provider state.
`internal/architecture/llm_lifecycle_test.go` enforces that direct structured
helper calls stay inside `internal/llm` and `internal/llmlifecycle`. Direct
provider-adapter calls should also stay behind `llmlifecycle` for production
structured tasks; code review owns that broader boundary until a stronger
static guardrail exists.

Most lifecycle tasks are run-owned and must have a matching ledger session row
when a provider session is available. Caller-owned no-run tasks are allowed only
where no review run exists yet, such as `SelectionOnly` and the pre-run approval
override classifier. Those tasks may reuse artifact metadata without a ledger
session row, but they still use the same metadata schema and lifecycle runner.

## Stage Model Resolution

Runtime model choice must be resolved through `internal/stagemodel`. Code that
executes an LLM stage must not hard-code model IDs and must not call
`config.ResolveModelTier` or `config.ResolveMaxEffort` directly.

`stagemodel.ResolveStageModel` is the single runtime path from profile
preferences and command overrides to a concrete model and effort. The request
must include the named stage, requested tier, default effort, and any explicit
operator override. The resolver applies the selected runtime's `model_map` values,
built-in provider defaults, and configured tier floors before returning the
concrete runtime choice.

This boundary exists so model catalog data, provider capabilities, token costs,
and reviewer-resolution tier floors can be added without touching individual
review stages. Runtime hard-coding bypasses user preference and is a bug.

For reviewer tier-based requests, the resolver's authoritative ordering is:
resolve the effective tier after applying the profile reviewer-tier floor and
agent floor; resolve the model for that tier; select the runtime `effort_map`
entry for that tier (falling back to built-in presets for built-in models, then agent/stage effort); cap that
effort with the selected runtime's `max_effort` entry for that final tier; then apply
`EffortOverride`. This means `--reviewer-model-tier` is still capped at the tier
it ultimately resolves, while `--selection-effort` and `--reviewer-effort` win
after the ceiling. Other tier-resolved internal stages use their own stage
tier before applying `max_effort` at that final tier.

An explicit `ModelOverride` bypasses model-map resolution, but a request with
a tier still uses its independent `effort_map` preference. Explicit effort
still bypasses `max_effort`; inherited reviewer effort is capped when the
request carries an effective reviewer tier. `--reviewer-model` uses that tier,
including benchmark reviewer model overrides. `--selection-model` and agent
`model_id` do not carry one and remain uncapped. Runtime capability validation
happens after stage resolution, before adapter startup, so unsupported extended
effort levels fail without opening a model session.

Reviewer `agent.model_id` is an exact provider-specific model override. It must
still enter runtime execution through `stagemodel.ResolveStageModel` as a model
override rather than bypassing the resolver, but it intentionally bypasses the
tier map because the agent author selected a concrete model.

The reviewer execution request, cohort member, session row, and
`agent-sources.json` reviewer provenance must all use the same final resolved
model and effort, including explicit reviewer model and effort overrides.

Direct `config.ResolveModelTier` and `config.ResolveMaxEffort` calls are
allowed only for config inspection and inside the resolver implementation.
`internal/architecture/model_resolution_test.go` enforces that both direct
calls stay inside approved packages. Hard-coded
runtime model IDs remain a code-review concern until model-catalog guardrails
exist.

## Git Provider Writes

Provider writes have one durable path: planned actions in the ledger followed
by outbox execution. Commands and domain analyzers should not post comments,
reply to review threads, resolve threads, submit reviews, or mutate provider
state directly.

This keeps markers, retries, reconciliation, idempotency, and resume behavior in
one place. New commands such as `cr respond` should produce planned thread
actions and let the reviewplan/ledger/outbox flow perform provider writes.

The GitHub client retries only reads, in one place: `retrySafeOperation` in
`internal/gitprovider/github/retry.go` lists what may be re-sent, and everything
else, including any operation added later, gets one attempt. A write can land at
GitHub and still return 5xx, so a blind retry would post twice. Writes are retried
by the outbox, which waits for GitHub's 10-second processing limit to pass, re-reads
the PR, and sends again only when the action's marker is absent. If that read fails,
the write stays pending rather than being sent unverified. The wait comes from the
provider's `ProviderCaps.WriteSettle`. A provider that declares none, as GitLab does
because nothing bounds its proxy and application timeouts, gets no resend in the run.

Accepting a repository invitation is the one exception. It changes the posting
identity's account, not a pull request, so it has no marker, no run, and
nothing to reconcile, and accepting an invitation that is already gone fails
harmlessly. `cr invites accept` therefore writes directly through
`gitprovider.RepositoryInvitations`, a seam separate from `GitProvider` so the
review runtime wrappers never carry it. Only `internal/invitations`, which
enforces the required owner/repository allowlist and `--dry-run`, may call
`AcceptRepositoryInvitation`; `internal/architecture/invitation_writes_test.go`
enforces that.

## Authenticated Git Reads

`internal/gitexec` is the narrow transport adapter for non-interactive Git
commands. The application composition roots construct it from the configured
repository/read provider's refreshable token source and inject its command
function into review and selection pipelines. Authentication is host-scoped
and process-only; posting/reviewer credentials are not checkout credentials.

The pipeline validates the requested, fetched, base, and head repository
identities before invoking Git. `internal/workbench.RunPreparer` then owns only
run-workbench creation, exact-commit fetching, validation, reuse, and metadata.
It does not inspect the caller's current directory or local Git origin.

## Command And Review Harness Guardrails

Command packages should stay thin: parse args and flags, load runtime
dependencies, call typed helpers, render through the view layer, and return
errors. Feature command packages should not import sibling feature command
packages; shared command infrastructure belongs in packages such as
`internal/cmd/cmderr`, `internal/cmd/cmdruntime`, `internal/cmd/exitcode`, and
`internal/cmd/root`. Command-independent helpers used to compose review and
response application runtimes, such as retention-policy conversion and
repository-root resolution, belong in `internal/appruntime` rather than
`internal/cmd/cmdruntime`. Production review lifecycle assembly belongs in
`internal/app`; `cr review` and `cr respond` command packages should construct
`app.OpenRequest` values and keep CLI-only validation, rendering, config-path
selection, and error mapping at the command boundary.

Application packages outside `internal/cmd` and `internal/view` should not
depend on Cobra, command packages, or view packages. Those packages should
return typed domain data so command and view code remain replaceable shells.
`internal/architecture/command_boundaries_test.go` enforces these dependency
directions with narrow allowances for command-tree integration tests and keeps
review/response application runtime contracts out of `internal/cmd/cmdruntime`.
The architecture checks enforce package ownership and dependency direction;
the command-runtime checks leave helper names free to change, the
planned-action payload check leaves its source filename free to change, and
the thread-lifecycle checks do not prescribe per-file call counts.

Review behavior should be protected through named acceptance harnesses rather
than cloned broad assertions. The command-level harness verifies `cr review`
composition from config, profile, flags, runtime setup, and rendering. The
pipeline harnesses verify review composition and durable-task resume with fake
provider, fake LLM, real ledger, temp state layout, deterministic IDs, dossier
context, workbench preparation, planned actions, prompt inputs, and preserved
task metadata.

### Offline Report-Identity Replay

`internal/reportidentity` is a pure helper for replaying caller-recorded finding
and prior-thread identity observations. Its production imports are limited to
the standard library and `internal/review`; only
`internal/cmd/benchmarkcmd`, `internal/identityexperiment`, and
`internal/identityshadow` may import it. Review pipeline, planner, provider,
configuration, lifecycle, and posting packages must not call it. The
`cr benchmark replay` command reads one explicitly named JSON fixture, joins
recorded decisions to deterministic pair hashes, and returns the original
records with complete, unresolved, or error status. Its rollup fields are a
compatibility projection and do not select a live review event or action.

### Report-Identity Inference

`internal/reportidentityinference` validates retained report pairs and projects them into one versioned, provider-neutral question and compact state. Its `Project` and `ParseChoice` APIs own the shared report projection and same/different/abstain semantics. Its `Request` and `ParseAnswer` APIs preserve the existing System One request bytes and answer behavior. The exported `ProtocolVersion` is the single version owner for projected state and inference receipts.

`internal/identityexperiment` owns the command-independent sequential inference loop, request preflight, receipt validation, accounting, output reservation and manifest-last publisher. Its stages are `Prepare`, `ReserveOutput`, `Execute` and `Publisher.Publish`; preparation retains exact fixture bytes and has no file, environment or network access, while execution can start only after a caller reserves a fresh private output directory. The package may import `reportidentity`, `reportidentityinference`, `review` and the System One client. Only `internal/cmd/benchmarkcmd` and `internal/identityshadow` may import `identityexperiment`.

`internal/reportidentitysnapshot` carries copied report values and the exact
accepted planner baseline without importing pipeline, provider, ledger or
credential packages. `internal/identityshadow` is the private, default-off
observer: only `internal/app` constructs it, and it receives a cloned snapshot,
a validated run-owned artifact path, and a resolver for one fixed System One
credential key. It has no return value that can affect review decisions. The
review runner invokes it synchronously only after a successful newly planned
dry-run or a successful terminal live run, after dispatching `run.completed`.
All `DecisionResume` and other recovery paths skip it, even if resumed planning
produces a new snapshot. Runs without a fresh pipeline snapshot also skip it. The
standalone YAML is read only after that boundary; a config path by itself is
inert. Its inference timer begins after synchronous credential lookup, so the
network timeout does not bound the full added command latency.

The saved finding partition and exact prior-thread identity rule describe
observed authoritative behavior, not gold labels or findings validity. Native
planning/rollup metrics cover the full review workstream and cannot establish
identity-only performance.

`internal/systemone` is a standard-library HTTP client for the choice-question subset of System One. It accepts caller-supplied state, named questions, model IDs and endpoint/auth settings, validates answers against those requests and records bounded sanitized metadata. `internal/openaidecisions` is a standard-library HTTP client for the string-choice subset of OpenAI Decisions. It accepts the complete projected state as the exact input string and uses fixed Bearer authentication. `internal/cloudflareclef` sends the shared choice request to a fixed Workers AI route derived from an account ID and one of the supported Clef model selectors; it reuses System One's bounded request encoding and answer codec, and uses fixed Bearer authentication. These clients contain no report types, identity prompt text or price policy. Only `internal/cmd/benchmarkcmd` may import the OpenAI Decisions or Cloudflare Clef clients. The System One client may be imported only by `internal/cmd/benchmarkcmd`, `internal/identityexperiment`, `internal/cloudflareclef` or `internal/reportidentityinference`. Application, live review, lifecycle, provider, configuration, ledger, planner and posting packages cannot import these inference transports.

`cr benchmark run` handles the command-local `task: report_identity` suite alongside the unchanged review-suite path. Its strict provider map separates a user-selected connection name from the adapter kind; each run selects exactly one provider and model or one complete candidate. The command prepares a complete local fixture, reserves its new results directory, executes the shared runner and publishes through the shared publisher before rendering the unchanged summary. The runner calls the selected provider route once per pair and verifies replay and request hashes. OpenAI cache usage stays cost-unknown unless both cached-input and cache-write counts are known zero. Cloudflare Clef derives its fixed endpoint from the configured account ID and selected model; because Clef does not attest that it consumed the complete context, the command requires explicit acknowledgement and records every Clef configuration and attempt as unverified. This command is separate from network-free `cr benchmark replay` and is not a production review stage or an automatic source of review decisions.

## Inline Thread Lifecycle

Inline PR discussion threads are domain input, not provider-specific prompt
data. The intended decomposition is:

- `internal/threadcontext` normalizes `gitprovider.InlineThread`, detects
  codereview-authored finding threads, detects latest human replies, strips
  shared markers, collapses provider-resolved threads to the latest sanitized
  comment, recognizes CR-authored settled summary replies when provider
  resolution is unavailable, and produces file-scoped reviewer context.
- `internal/threadanalysis` accepts normalized thread context and returns
  reusable domain decisions: thread ID, decision, reply body, summary, resolve
  flag, and rationale.

Settled inline threads should not be reprocessed as full conversations on every
review. Provider-resolved context is the latest sanitized comment on a thread
whose provider state is resolved. CR-settled context is the latest CR-authored
inline reply carrying a valid `codereview:thread-summary` marker when no newer
human reply follows it, even if the provider still reports the thread as
unresolved. Reviewer prompts should receive compact file-scoped summaries for
both sources so agents avoid re-raising issues that have already been discussed
and settled, while command output keeps provider resolution distinct from
CR-settled cache metadata.

`cr review` and `cr respond` should share the same normalization, filtering,
model resolution, LLM execution, and action-planning components. `cr respond`
is a command-shaped reuse of the thread-response portion of the review
pipeline, not a separate posting system.

## Retention And Cleanup

Durable run-owned LLM tasks, thread-analysis results, and artifacts must be
owned by a run and must be safe to delete through the existing data lifecycle
commands. Database rows should reference `runs(run_id)` with cascade delete
semantics, and large artifacts should live under the run artifact directory.

When the retention window elapses, normal prune/GC commands should remove these
results along with the rest of the run. If a user deletes retained state, a
future review may need to spend time and tokens recreating it; that is the
expected tradeoff for user-controlled local data retention.

The retention window is `data.retention.max_age` (a duration) or
`max_age_days`. It is applied at the start of each review
and by `cr data prune`, and covers ledger rows, run artifact directories,
repository clones under `ws/`, and per-run lock files. Pruning never waits for
other reviews to finish; it skips each run in progress instead:

- Every review and response run holds its run activity lock
  (`locks/runs/<run-id>.lock`) shared for its duration. Prune takes it
  exclusively, together with a live run's resume-key lock, before deleting the
  run, so a run is either in progress (and skipped) or claimed (and no process
  can resume it while its data goes).
- A run with no outcome counts as in progress while its artifacts keep
  changing: within the last hour for a run that took its activity lock, and
  within the last 24 hours for a run that never did. The longer quiet period
  covers runs that a cr version from before the activity lock may still be
  working on. A lock file prune creates only to probe such a run is removed
  again, so the run keeps reading as never locked.
- A review or response run that resumes an earlier run takes that run's
  activity lock first, then reads the run again; if a prune removed it in the
  meantime, it starts a fresh run.
- A repository clone is removed once its run is gone, or once it has sat idle
  past the window and its run is not in progress.
- A ledger row older than an hour whose artifact directory is gone is removed.
- `cr data prune --pr <PR URL>` selects every run of one pull request,
  whatever its age, under the same skip rules. Once no run of it remains it
  also removes the PR's ledger row, which cascades to its reviewer cohorts;
  age-based prunes never do, since a PR still under review reuses its cohort.
- The prune lock (`locks/prune.lock`) keeps two prunes from racing. The
  data-root active-runs lock is still held shared by every run; only
  `cr data purge` requires it exclusively.
- `cr data show` counts orphans (data no run owns) with the same rule and grace
  as prune under the configured window, and reports every clone under `ws/`
  separately. Runs and clones past the window are not orphans; a dry-run prune
  previews them.

Caller-owned no-run task artifacts must live under the configured data root or
an explicit caller artifact root. If no run is eventually allocated for that
artifact root, the directory is treated as orphaned local data and must be safe
for `cr data purge` to remove.
