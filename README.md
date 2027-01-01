# codereview-cli

`cr` is the Open CLI Collective code-review CLI. It runs automated pull-request
reviews, records review state locally, posts review output back to GitHub, and
keeps enough durable metadata to resume, repair, inspect, and prune runs.

## Not GitHub Code Review

This project is not affiliated with GitHub and is not a replacement for human
review. It is a CLI for orchestrating LLM-backed review agents against GitHub
pull requests.

Use `cr` when you want to:

- preview review actions before posting anything;
- run a live PR review with idempotent posting and resume behavior;
- reuse a fixed PR-scoped reviewer cohort and its LLM sessions by default;
- inspect trusted reviewer agents available to a repository;
- manage local review run data and credentials from the terminal.

## Installation

Package-manager installs are available for versions after their
package-channel release jobs publish successfully.

### Homebrew

```bash
brew install --cask open-cli-collective/tap/codereview-cli
```

### Windows Package Managers

```powershell
winget install OpenCLICollective.codereview-cli
choco install codereview-cli
```

### Linux Packages

`cr` release builds include `.deb` and `.rpm` packages for the
[open-cli-collective/linux-packages](https://github.com/open-cli-collective/linux-packages)
repository.

### Arch Linux / Omarchy

Add the signed [Open CLI Collective pacman repository](https://github.com/open-cli-collective/linux-packages#arch-linux-pacman) once. Native Arch packages are published with new releases and updated by `sudo pacman -Syu`. Package names are listed in that repository; executable names remain unchanged.

### Binary Download

Download a release archive from the
[Releases page](https://github.com/open-cli-collective/codereview-cli/releases).

### From Source

```bash
go install github.com/open-cli-collective/codereview-cli/cmd/cr@latest
```

### Manual Build

```bash
git clone https://github.com/open-cli-collective/codereview-cli.git
cd codereview-cli
make build
```

## Platform Support

`cr` stores secrets in explicit credential stores through the shared
`cli-common/credstore` library. A built-in `local-os` store is always available
for the current user.

| Platform | Built-in `local-os` backend |
|----------|----------------------------|
| macOS | Keychain |
| Windows | Credential Manager |
| Linux | Secret Service |

On macOS, `cr` reads Keychain secrets through the system `/usr/bin/security`
executable, so access granted once carries across `cr` upgrades. The first read
of an item that does not yet trust `security` raises one prompt naming `security`;
choose **Always Allow**. Reads of that item do not prompt again. `cr set-credential`
and other writes still run as the `cr` binary, and a newly created item raises that
one prompt on its first read. A prompt left unanswered fails the read after 60
seconds.

Configured stores can also target `1Password` desktop, service account, or
Connect backends, `pass`, encrypted file storage, or in-memory storage. Configure
additional stores from interactive `cr init` under **Configure secrets
storage**. The built-in `local-os` store is read-only configuration and cannot
be removed.

Interactive `cr init` treats credential stores, repository access, LLM runtimes,
reviewer entities, and review profiles as separate reusable building blocks.
Configure repository access to define how `cr` accesses Git repositories as the
current user; review profiles then select one configured repository-access entry
instead of editing Git credentials inline.

Interactive `cr init` discovers available secrets backends by default so it can
offer local 1Password account/vault choices and passive backend availability
checks. Use `cr --profile <name> init --secret-backend-discovery=safe` to skip active inventory
probes, or `--secret-backend-discovery=off` to skip backend discovery entirely.
The `CR_SECRET_BACKEND_DISCOVERY` environment variable accepts the same
`full`, `safe`, and `off` values when the flag is not supplied.

Secrets are never written to `config.yml`. Non-secret config lives in the
`codereview` config directory resolved by the operating system, and durable
review data lives under the OS data directory for the `cr` binary.

`cr` ships no reviewer agents: a review needs at least one agent source, either
a profile `agent_sources` directory, a repository's `.codereview/agents/`, or
`--agents-dir`. [`starter-agents/`](starter-agents/README.md) is a
general-purpose catalog to start from, with instructions for using it as a
profile source and for adding repository-specific reviewers on top of it.

For repo review guidance, reviewer-facing dossier context, and dossier/workbench
retention conventions, see [docs/review-guidance.md](docs/review-guidance.md).
For first runs, reruns, fresh sessions, thread checkpoints, and interrupted-run
recovery, see [docs/review-lifecycle.md](docs/review-lifecycle.md).

## Profiles

A profile names the accounts and settings one command runs with: repository
access, reviewer identity, and LLM runtime. Every command that uses an account
or its credentials needs `--profile <name>`. There is no default or current
profile: no environment variable, config setting, or repository mapping picks
one, even when only one profile is configured. Without the flag the command
exits 2 before it opens a credential store and lists the configured profiles.

```bash
cr profiles add work            # or: cr --profile work init
cr profiles list
cr --profile work config show
cr --profile work review --dry-run https://github.com/OWNER/REPO/pull/123
```

These commands use no account and take no profile: `--help`, `--version`,
`version`, `profiles`, `preview`, `data`, `sessions`, `catalog`,
`config path`, `config route list`, `config resolve-profile`,
`config retention`, `config credential-store`, and `benchmark validate`,
`doctor`, `compare`, and `replay`.

Upgrading from a version that chose a profile for you:

- Add `--profile <name>` to every script, hook, and job that calls `cr`. The
  config file and the stored credentials stay as they are.
- If `repository_profiles` used to choose, `cr config resolve-profile <PR URL>`
  prints the profile mapped to a pull request, to pass explicitly.
- `cr init` without `--profile` used to write a profile named `default`. It is
  an ordinary profile now: `--profile default`, or rename it with
  `cr profiles rename default <name>`.
- Profile names are 1-64 ASCII letters, digits, `-`, or `_`. Rename any other
  name with `cr profiles rename <old> <new>`; renaming keeps the credentials
  and the local review state.
- `cr --profile <name> me --all` refreshes the identities of that profile, not
  of every profile. Run it once per profile.

## Authentication And Setup

`cr` supports GitHub (personal access token or GitHub App) and GitLab
(personal access token) authentication for Git-host operations. The credential
key for Git-host PATs is `git_token`.

Quick setup with adapter-managed LLM credentials:

```bash
cr --profile work init --non-interactive \
  --git-token-from-env GITHUB_TOKEN
```

Setup with Pi's local RPC runtime. Install Pi's coding agent and make sure the
`pi` binary is available on `PATH` before running `cr review`. Use Pi 1.0 or
newer from the current npm package (`@earendil-works/pi-coding-agent`). CR
relies on Pi 1.0's RPC completion contract: it keeps reading events through
automatic retries and compaction recovery until `agent_settled`, takes the
answer only from the final completed assistant message, and sums usage from
each completed assistant message and compaction summary. A final provider
error or abort fails the task with Pi's diagnostic. Older runtimes, including
installs from the previous npm scope, that end a run without `agent_settled`
fail with an incompatible-runtime error after a short grace period instead of
returning a result.

CR also preflights the reviewer controls it requires before starting a Pi
reviewer: RPC/system-prompt mode; `--no-builtin-tools` with an exact `--tools`
allowlist; explicit `--extension` loading while `--no-extensions` disables
discovery; and `--no-context-files`, `--no-approve`, `--no-skills`,
`--no-prompt-templates`, `--no-themes`, and `--no-session`. It returns an
incompatible-runtime error when any control is unavailable.

Every CR-owned Pi request disables `AGENTS.md`/`CLAUDE.md` context discovery,
supplies its own system prompt, and passes an explicit empty
`--append-system-prompt` source. This also suppresses ambient `SYSTEM.md` and
`APPEND_SYSTEM.md` inputs, including those in the selected agent directory.
CR leaves Pi's selected agent directory and authentication storage in place;
credentials are never copied into disposable scratch state, so Pi can persist
OAuth refresh updates to its original store. Resource discovery remains
disabled, and only reviewers load the CR-owned read-only tool extension.

```bash
cr --profile work init --non-interactive \
  --llm-provider pi \
  --llm-auth subscription \
  --llm-adapter pi_rpc \
  --git-token-from-env GITHUB_TOKEN
```

Setup with Codex CLI subscription auth. Install Codex CLI, log in with your
subscription, and make sure the `codex` binary is available on `PATH` before
running `cr review`. This path is supported for review, but remains
best-effort/beta until Codex exposes an explicit all-tools-disabled flag.

```bash
cr --profile work init --non-interactive \
  --llm-provider openai \
  --llm-auth subscription \
  --llm-adapter codex_cli \
  --git-token-from-env GITHUB_TOKEN
```

Setup with a direct LLM API key:

```bash
cr --profile work init --non-interactive \
  --llm-auth api_key \
  --llm-adapter anthropic_api \
  --llm-api-key-from-env ANTHROPIC_API_KEY \
  --git-token-from-env GITHUB_TOKEN
```

Setup with an agent source:

```bash
cr --profile work init --non-interactive \
  --git-token-from-env GITHUB_TOKEN \
  --agent-source ~/.config/codereview/agents
```

For scripted installs, use `cr --profile <name> init --non-interactive` for the
core profile and then layer narrow config mutations with the dedicated config
commands. A typical sequence looks like:

```bash
cr --profile work init --non-interactive \
  --git-host github.com \
  --git-auth-mode pat \
  --llm-provider anthropic \
  --llm-auth subscription \
  --llm-adapter claude_cli \
  --llm-reviewer-model-tier medium

cr --profile work config route set \
  --host github.com \
  --namespace open-cli-collective \
  --repo codereview-cli

cr --profile work config agent-source add ~/.config/codereview/agents
cr --profile work config llm models set medium claude-sonnet-5-6
cr config retention set --max-age-days 30 --enforcement manual_only
printf '%s' "$GITHUB_TOKEN" | cr --profile work set-credential \
  --store local-os \
  --name codereview/work \
  --key git_token \
  --stdin \
  --overwrite
```

Use `cr config route` to record which profile a repository belongs to,
`cr config agent-source` for
trusted source paths, `cr config llm models` for `llm.model_map`, and
`cr config retention` for durable run-data policy. Use interactive `cr init` to
configure additional credential stores. Use `--disable-reviewer` to remove
separate reviewer credentials, `--llm-reviewer-model-tier` or
`--clear-llm-reviewer-model-tier` for the durable reviewer baseline.

`repository_profiles` records which profiles belong to a repository. It never
chooses the profile a command runs as:

```yaml
repository_profiles:
  - profile: personal-reviewer-a
    match:
      host: github.com
      namespace: rianjs
      repos: [bar, baz]
  - profile: personal-reviewer-b
    match:
      host: github.com
      namespace: rianjs
      repos: [bar, baz]
  - profile: work
    match:
      host: github.com
      namespace: open-cli-collective
  - profile: personal
    match:
      host: github.com
      namespace: rianjs
profiles:
  personal: ...
  personal-reviewer-a: ...
  personal-reviewer-b: ...
  work: ...
```

Route matching is deterministic: `host + namespace + repo` routes beat
`host + namespace` routes, omitted `repos` means all repos in that namespace,
and the same route may be listed for multiple profiles. Host matching is
case-insensitive after normalization, while namespace and repo matching are
case-sensitive after trimming whitespace.

`cr` uses the mapping in three places:

- `cr config resolve-profile <PR URL>` prints the mapped profile, or fails when
  none or more than one matches.
- A PR command without `--profile` fails, and the error names the mapped
  profile.
- A PR command whose `--profile` is not a mapped one runs as `--profile` and
  prints a note on stderr. `--quiet` hides the note.

For GitHub App reviewer entities, the review profile chooses whether `cr review`
discovers the installation from each PR owner/repo or uses one pinned
installation ID stored in profile config. Discovery is the normal choice for
profiles routed to multiple organizations or users; pinning is only appropriate
when every route for that profile uses the same installation.

Add or replace one credential later:

```bash
printf '%s' "$GITHUB_TOKEN" | cr --profile work set-credential \
  --store local-os \
  --name codereview/work \
  --key git_token \
  --stdin \
  --overwrite
```

Credential names use the visible `codereview/<name>` form. `cr` accepts secrets
by `--stdin` or `--from-env` during setup and credential writes; it does not
read runtime tokens directly from arbitrary environment variables. Reviewer
credentials use a separate credential name that also stores key `git_token`;
keep it distinct from the user Git credential in the same store.

### GitLab

GitLab merge requests (gitlab.com and self-managed instances) are reviewed
with the same commands as GitHub pull requests. A GitLab profile sets
`git.provider: gitlab` and authenticates with a personal access token holding
the `api` scope, stored under the same `git_token` credential key:

```yaml
profiles:
  gitlab-work:
    git:
      provider: gitlab
      host: gitlab.example.com
      auth_mode: pat
      credential:
        store: local-os
        name: codereview/gitlab-work
```

```bash
printf '%s' "$GITLAB_TOKEN" | cr --profile gitlab-work set-credential \
  --store local-os \
  --name codereview/gitlab-work \
  --key git_token \
  --stdin

cr --profile gitlab-work review https://gitlab.example.com/group/subgroup/project/-/merge_requests/42
```

`git.provider` defaults to `github` when omitted, so existing configs are
unaffected. GitLab specifics worth knowing:

- Inline findings post as diff discussions and thread resolution uses the
  discussions API, so `resolve_threads` works as on GitHub.
- GitLab has no review-object equivalent of a GitHub review: an `approve`
  verdict calls the approvals API and the review summary posts as a
  merge-request note; `request_changes` revokes any active approval by the
  posting identity before posting the summary.
- `pat` is the only supported `auth_mode` for GitLab; there is no GitHub App
  equivalent.
- The `cr init` wizard does not offer GitLab yet — add the profile to
  `config.yml` directly (validated on load) and store the token with
  `cr --profile <name> set-credential`.
- Reading merge-request diffs requires GitLab 15.7 or newer for the raw diff
  endpoint; older instances fall back to per-file diff reconstruction.

### Org Deployment / MDM

For managed rollouts, ship non-secret config and pre-stage secrets in the
target user's credential store. The staging commands must run as the target OS
user who will run `cr`, not as root, SYSTEM, or an administrator account whose
keyring is different from the target user's keyring.

`reviewer_credentials` may use a PAT or GitHub App auth. A shared reviewer PAT
is an access secret even when distributed org-wide. A GitHub App private key is
also a deployment secret; `cr` signs short-lived JWTs locally, mints
installation tokens as needed, and never stores those minted tokens in
`config.yml`. Pre-stage reviewer credentials into each target user's credential
store, rotate or revoke them with the same `set-credential --overwrite` flow,
and do not store them in config files, agent sources, installers, logs, or
shell profiles.

For GitHub App reviewer credentials, grant the app only the repository
permissions needed by the enabled review workflow:

| GitHub App permission | Access | Used for |
|-----------------------|--------|----------|
| Metadata | Read | Required by GitHub for repository access and installation lookup. |
| Contents | Read | Reading diffs, files, and tree entries during review. |
| Pull requests | Read and write | Reading PR metadata/reviews/threads and posting PR reviews or inline comments. |
| Issues | Read and write | Reading and posting issue comments on PR conversations. |

Thread resolution uses the pull request review-thread GraphQL surface, so keep
Pull requests write access when `review_policy.resolve_threads` is enabled.
GitHub Apps can still hit a platform limitation here: they can post reviews,
inline replies, and summary comments, but GitHub may refuse thread resolution
with `Resource not accessible by integration`. In that case `cr` keeps the
posted review artifacts, warns, and relies on the summary comment metadata as
the durable cached-review artifact.

Example non-secret config template:

```yaml
secrets:
  stores:
    work-1password:
      display_name: 1Password Work
      backend:
        kind: op-desktop
        onepassword:
          account_url: signalft.1password.com
          vault_name: Employee
profiles:
  work:
    git:
      host: github.com
      auth_mode: pat
      credential:
        store: local-os
        name: codereview/work
    reviewer_credentials:
      auth_mode: github_app
      credential:
        store: work-1password
        name: codereview/work-reviewer-app
    llm:
      provider: anthropic
      auth: api_key
      adapter: anthropic_api
      credential:
        store: work-1password
        name: codereview/work-llm
      model_map:
        medium: claude-sonnet-5-6
    agent_sources:
      - ~/.config/codereview/agents
    review_policy:
      major_event: request_changes
      resolve_threads: auto
```

For adapter-managed LLM credentials, use `auth: subscription` and omit
`llm.credential`. Codex-backed profiles must set `provider: openai`,
`auth: subscription`, and `adapter: codex_cli` together. Pi-backed profiles
must set `provider: pi`, `auth: subscription`, and `adapter: pi_rpc` together:

```yaml
llm:
  provider: openai
  auth: subscription
  adapter: codex_cli
```

```yaml
llm:
  provider: pi
  auth: subscription
  adapter: pi_rpc
```

Agent definitions are non-secret deployment material, not credentials. Ship
them separately from keyring pre-staging and point `agent_sources` at the
managed directory. Recommended managed paths:

| Platform | Example managed agent source |
|----------|------------------------------|
| macOS | `/Library/Application Support/codereview/agents` |
| Windows | `C:\ProgramData\codereview\agents` |
| Linux | `/etc/codereview/agents` |

Use the standard agent layout under that directory:

```text
agents/
  security/
    index.yaml
    secrets/
      index.yaml
      prompt.md
```

Agent `index.yaml` files must declare exactly one model selector and an
explicit effort:

```yaml
name: secrets
description: Reviews credential and secret-handling changes.
model_tier: medium
effort: medium
file_globs:
  - "**/*.go"
  - "!**/*_test.go"
applies_when:
  - Go files changed
required_on_match: true
needs_full_file_content: false
```

Prefix a `file_globs` entry with `!` to exclude matching paths from that
agent's scope. Exclusions apply after all includes, regardless of declaration
order, and every nonempty `file_globs` list must contain at least one include.
For example, `**/*.tsx` plus `!**/*.test.*` matches rendered TypeScript files
without assigning their tests to the reviewer.

Use `model_tier: small|medium|large` for portable shared catalogs. It means the
minimum acceptable reviewer tier for that agent, not a direct model pick. Use
`model_id: <provider-model-id>` only when an agent intentionally requires one
provider-specific model. `effort` is required and must be one of `low`,
`medium`, `high`, `xhigh`, or `max`. Built-in tiers pair the model with an effort
preset; configured model mappings and exact model IDs use agent effort.

`applies_when` is the selector's routing contract. Keep it focused on when the
agent should be chosen for a change. Reviewer execution instructions belong in
`prompt.md` and are not sent to the selector.

cr wraps every agent prompt in its own output contract. One rule in it forbids
quoting a suspected credential, secret, or personal or financial value from the
change in any posted text. Findings name the kind of value and its location
instead, masked to at most its last 2 characters ("account number ending
..21"). Agent prompts do not need to repeat the rule; see
[Sensitive Values In Model-Written Text](docs/checkout-native-review-contract.md#sensitive-values-in-model-written-text).

Set `required_on_match: true` when an agent must run whenever `file_globs`
matches a changed file. This applies to profile, repo, and `--agents-dir`
sources; invalid globs fail catalog loading, and an explicit `--max-agents`
smaller than the combined set of applicable repo-local and matching
`required_on_match` reviewers fails rather than dropping reviewers. The
guarantee holds on follow-up reviews that reuse the PR's saved reviewer cohort:
a matching required reviewer the cohort lacks joins it, and a required member
gains every matching file.

Legacy agent files that use `model: sonnet` or another provider-specific
`model` value must be updated. Replace portable intent with `model_tier`
and move provider-specific defaults into profile `llm.model_map`; use
`model_id` only for intentionally non-portable agents.

`cr config show --json` reports each configured source by path, presence,
status, canonical path, warnings, and SHA-256 fingerprint prefix without
inlining `index.yaml` or `prompt.md`. Missing or unreadable sources are shown as
deployment status in `config show`; commands that actually load agents, such as
`cr agents` and `cr review`, fail fast until the source is fixed.

Avoid profile sources under temp directories or relative paths. Git-backed
catalogs are allowed, but PR-shaped commands reject profile sources whose
canonical path resolves inside the current invocation worktree for the review
command because that checkout may be author-controlled. Other Git worktrees stay
allowed with provenance warnings. Symlinked sources are accepted, and `cr`
records the canonical path plus fingerprints of the resolved files.

When deploying a profile without the interactive wizard, run
`cr --profile <name> init --non-interactive` first to write the core non-secret
profile shape, then use `set-credential` only for secrets that you are
intentionally staging outside init. Example:

GitHub App reviewer credentials store the App ID and private key only. The
review profile stores installation routing: `discover_from_repository` for PR
context lookup, or `pinned` with one numeric installation ID when every route for
that profile shares the same installation.

```bash
cr --profile work init --non-interactive \
  --git-host github.com \
  --git-credential-ref codereview/work \
  --reviewer-auth-mode github_app \
  --reviewer-github-app-id "$GITHUB_APP_ID" \
  --reviewer-credential-ref codereview/work-reviewer-app \
  --llm-provider anthropic \
  --llm-auth api_key \
  --llm-adapter anthropic_api \
  --llm-credential-ref codereview/work-llm

printf '%s' "$USER_GITHUB_TOKEN" | cr --profile work set-credential \
  --store local-os \
  --name codereview/work \
  --key git_token \
  --stdin \
  --overwrite

printf '%s' "$GITHUB_APP_PRIVATE_KEY" | cr --profile work set-credential \
  --store local-os \
  --name codereview/work-reviewer-app \
  --key github_app_private_key \
  --stdin \
  --overwrite

printf '%s' "$ANTHROPIC_API_KEY" | cr --profile work set-credential \
  --store local-os \
  --name codereview/work-llm \
  --key anthropic_api_key \
  --stdin \
  --overwrite
```

Then apply any config that intentionally lives outside init flags:

```bash
cr --profile work config route set \
  --host github.com \
  --namespace open-cli-collective \
  --repo codereview-cli

cr --profile work config agent-source add ~/.config/codereview/agents
cr --profile work config llm models set medium claude-sonnet-5-6
cr config retention set --max-age-days 30 --enforcement manual_only
```

Then verify the deployed profile:

```bash
cr --profile work config show --json
cr --profile work me --all --json
```

Use `set-credential` only for deferred or multi-key credential bundles that are
clearer to manage outside init.

Environment variables in the examples above are setup ingress only. Runtime
commands resolve service credentials from `config.yml` and the configured
credential backend.

## Configuration

Run `cr --profile <name> config show` to inspect a profile and its credential
status.

```yaml
profiles:
  work:
    fast: false
    git:
      host: github.com
      auth_mode: pat
      credential:
        store: local-os
        name: codereview/work
    llm:
      provider: anthropic
      auth: subscription
      adapter: claude_cli
      reviewer_model_tier: small
    agent_sources:
      - ~/.config/codereview/agents
    review_policy:
      major_event: request_changes
      allow_self_approve: false
      resolve_threads: auto
```

### Lifecycle hooks

Profiles may run observe-only lifecycle commands. Commands receive one JSON
payload on stdin, execute directly from `argv` without a shell, and never alter
the run outcome. They start asynchronously; `cr` drains commands still running
at exit, with each invocation bounded by its timeout.

```yaml
profiles:
  work:
    hooks:
      - event: reviewer.completed
        argv: ["/usr/local/bin/review-notify", "--reviewer-done"]
        timeout: 10s
        on_dry_run: true
      - event: run.completed
        argv: ["/usr/local/bin/review-notify", "--finished"]
        # timeout defaults to 30s; on_dry_run defaults to false
```

Review events are `run.started`, `workspace.prepared`, `dossier.ready`,
`selection.completed`, `reviewer.completed`, `plan.ready`, `posting.action`,
`run.completed`, and `run.failed`. Respond exposes only matching lifecycle
events: `respond.run.started`, `respond.plan.ready`,
`respond.posting.action`, `respond.run.completed`, and `respond.run.failed`.
The `benchmark.*` namespace is reserved and benchmark commands do not dispatch
hooks.

Every payload contains `event`, `pr_url`, `run_id`, `profile`, `pass_number`
(the ledger attempt), `artifact_dir`, and `dry_run`; terminal events also contain
`outcome`. `author` carries the pull request author's git-host login (GitHub
login, GitLab username) from the moment the run reads the pull request, which is
every event after `run.started`, and is omitted when a run fails before that
read. It is observed from the snapshot the run already fetches, so a hook that
addresses the author costs no extra host call. `reviewer.completed` adds
`reviewer_id` and `reviewer_status`,
`posting.action` adds `action_kind` and the canonical `action_marker` when the
provider call carries one, and `selection.completed` adds sorted `agents` plus
an agent-to-model `models` object. Values not yet allocated at an early event,
such as the run ID at `run.started`, are empty. The common fields are also
available as `CR_EVENT`, `CR_PR_URL`, `CR_RUN_ID`, `CR_AUTHOR`, `CR_OUTCOME`,
`CR_PROFILE`, `CR_PASS_NUMBER`, `CR_ARTIFACT_DIR`, and `CR_DRY_RUN`.

Missing commands, non-zero exits, and timeouts write warnings to stderr with
combined command output capped at 8 KiB. They never change the pipeline result
or exit code. During dry-run, only entries with `on_dry_run: true` run, and only
for lifecycle moments the dry-run actually reaches.

Supported values:

| Field | Values |
|-------|--------|
| `git.auth_mode` | `pat` and `github_app` are implemented for GitHub. `oauth_device` is reserved; config recognizes the mode but validation rejects it in v1. |
| `llm.provider` | `anthropic`, `openai`, `pi` |
| `llm.auth` | `subscription`, `api_key` |
| `llm.adapter` | `claude_cli`, `anthropic_api`, `openai_api`, `pi_rpc`, and `codex_cli` are usable for review. `codex_cli` requires `provider: openai` and `auth: subscription`, and is currently best-effort/beta because Codex does not yet expose an explicit all-tools-disabled flag. |
| `llm.model_map` keys | `small`, `medium`, `large` |
| `llm_runtimes.<name>.max_effort` keys | `small`, `medium`, `large`; values `low`, `medium`, `high`, plus `xhigh` and `max` for `claude_cli`, `codex_cli`, `openai_api`, and `pi_rpc`. `anthropic_api` supports through `high`. Effective extended-effort support depends on the selected model and, for CLI adapters, the installed CLI. |
| `llm.reviewer_model_tier` | `small`, `medium`, `large` |
| `review_policy.major_event` | `comment`, `request_changes`. Sets the review event when the highest severity is major. Blocking findings always request changes, a major finding never approves, and the rollup model's proposed event cannot override either rule. Under `request_changes`, the rollup model may soften a major-only review to a comment. |
| `review_policy.resolve_threads` | `auto`, `never` |
| `data.retention.max_age` | How long local run data is kept, as a duration: `8h`, `90m`, `7d`. At least `1h`; `0` keeps live runs forever. Use it or `max_age_days`, not both. The window covers live runs, dry runs (whose default is 7 days, shortened to a shorter window), and repository clones under the data root's `ws/` that sit idle past it. |
| `data.retention.max_age_days` | The same window in whole days. Defaults to 3 when neither key is set; `0` keeps live runs forever. A config saved by an earlier release may hold `90`, the old default, until `cr config retention reset` removes it. |
| `data.retention.enforcement` | `at_write` applies the window at the start of each `cr review`; `manual_only` disables that and leaves `cr data prune` as the explicit maintenance path. Pruning runs while other reviews are running: it skips each run that is in progress (its run lock is held, or it has no outcome and wrote artifacts in the last hour, or the last 24 hours for a run started by a cr version without run locks) and removes the rest. Two prunes never run at once; a review whose start-of-run prune finds another one running skips its own. |
| `data.keep_workbench` | `true` retains the run workbench (`workbench/` and its checkout under the data root's `ws/`) after a successful run. Failed and errored runs always retain it. |

`subscription` LLM auth means the adapter owns its own credentials, such as a
logged-in CLI or local runtime. `api_key` LLM auth requires `llm.credential`
and stores a provider-specific API key in the selected credential store.

Reviewer agents use provider-neutral `model_tier` values as minimum floors. At
runtime, `cr` combines the profile's `llm.reviewer_model_tier` baseline with
the agent floor and resolves the higher tier through the selected profile's
`llm.model_map` plus provider+adapter built-ins. User `llm.model_map` entries
override built-ins, and model IDs are opaque strings so future provider models
can be configured without a CLI update.

Effective reviewer tier is:

```text
max(llm.reviewer_model_tier, agent.model_tier)
```

When `llm.reviewer_model_tier` is omitted, `cr` defaults it to `small`.
`model_id` stays an exact provider-specific selection and does not participate
in the tier-floor calculation.

Migration note: older releases treated reviewer `model_tier` as a direct map
lookup. Current releases treat it as a minimum acceptable tier, so profiles can
raise the reviewer baseline without editing shared agent catalogs.

### Model-Tier Floors and Effort Ceilings

Agent catalogs declare an `effort` (`low`, `medium`, `high`, `xhigh`, or `max`).
Built-in tiers select a model and effort preset; configured model mappings and
exact model IDs use the agent's effort. For reviewer resolution,
`agent.model_tier` and `llm.reviewer_model_tier` are minimum floors for model
selection. The selected runtime's `max_effort`
(`llm_runtimes.<name>.max_effort`) is a ceiling for default effort at the final
resolved tier; it does not raise effort or select a model by itself.

For reviewer resolution, `cr` applies this order:

1. Resolve the effective reviewer tier as the higher of the agent tier and the
   profile reviewer-tier floor.
2. Resolve `model_map[effective tier]`, including provider built-ins and their effort presets.
3. Cap the selected effort with `max_effort[effective tier]`.
4. Apply an explicit effort override, which wins over the ceiling.

Other tier-resolved internal stages use their own stage tier; `max_effort` is
applied at that stage's final resolved tier, without the reviewer floors.

Configure ceilings manually in `config.yml`:

```yaml
llm_runtimes:
  review:
    provider: openai
    auth: subscription
    adapter: codex_cli
    model_map:
      large: openai-codex/gpt-6.2-sol
      medium: openai-codex/gpt-6.1-terra
    max_effort:
      large: medium
profiles:
  work:
    llm_runtime: review
```

A tier absent from `max_effort` is uncapped. Built-in model tiers select their
own effort preset; configured `model_map` entries use the agent or stage effort.
An explicit `--reviewer-effort` or `--selection-effort` overrides the preset.
The cap is a ceiling only: an agent
declaring `low` under a `medium` ceiling still runs at `low`. Reviewer floors
apply only to reviewer resolution; other tier-resolved internal stages use
their own final tier for the ceiling.

The complete precedence and bypass table is:

| Input or path | Model selection | Default effort | `max_effort` on selected runtime |
|---------------|-----------------|----------------|-----------------|
| Reviewer resolution with no explicit override | `max(llm.reviewer_model_tier, agent.model_tier)`, then `model_map` | Built-in preset or agent effort for a configured mapping | Caps the selected effort at the final reviewer tier |
| `--reviewer-model-tier` | Raises the reviewer baseline before the agent floor is applied | Built-in preset or agent effort for a configured mapping | Caps at the final resolved tier |
| Other tier-resolved internal stage | That stage's own tier, then `model_map` | Built-in preset or stage effort for a configured mapping | Caps the selected effort at the stage's final tier |
| `--selection-effort` or `--reviewer-effort` | Normal tier or exact-model selection | Requested effort | Explicit effort wins after the ceiling |
| `--selection-model` | Exact requested model ID | Stage effort or explicit effort | Bypassed; selection exact-model overrides do not carry a reviewer tier |
| `--reviewer-model` | Exact requested model ID | Agent effort or explicit effort | Inherited agent effort is capped at the effective reviewer tier; explicit effort bypasses the cap |
| Agent `model_id` | Exact agent model ID | Agent effort | Bypassed; exact model selection intentionally bypasses tier resolution and the cap |
| `cr benchmark run` stage model/effort overrides | Exact benchmark model when supplied; otherwise normal tier selection | Explicit benchmark effort when supplied; inherited agent effort when reviewer effort is omitted | Explicit benchmark overrides bypass the profile ceiling; inherited reviewer effort retains it |

For example, with `agent.model_tier: small`, `effort: high`,
`llm.reviewer_model_tier: large`, and the selected runtime's
`max_effort.large: medium`, the reviewer
runs with the large model at medium effort. Adding `--reviewer-effort high`
runs that same large model at high effort. Adding only
`--reviewer-model my-provider/model` selects that exact model while retaining
the inherited medium ceiling; combining it with `--reviewer-effort high`
selects the exact model at high effort. `--selection-effort high` follows the
same post-ceiling override rule for selection.

`cr init` preserves runtime `max_effort` but cannot yet edit it; set
`llm_runtimes.<name>.max_effort` by hand in `config.yml`.

Dry-run and no-post runs also record selected reviewer runtime resolution in
`agent-sources.json` for auditability. Each selected agent may include
`reviewer_runtime` with:

| Field | Meaning |
|-------|---------|
| `mode` | `tier_floor` for portable tier resolution, `exact_model` for agent `model_id` passthrough, or `override` for `--reviewer-model` |
| `floor_tier` | Declared agent `model_tier` floor when `mode=tier_floor` |
| `baseline_tier` | Effective operator baseline tier used for this run |
| `effective_tier` | Higher of baseline and agent floor |
| `resolved_model` | Actual provider model, from the active model map for `tier_floor`, agent `model_id` for `exact_model`, or `--reviewer-model` for `override` |
| `resolved_effort` | Actual reviewer effort after the tier ceiling and any explicit reviewer-effort override |
| `model_map_source` | `built_in` or `config` for the resolved tier mapping |

The bundled catalog includes these review models for both API keys and subscriptions.

- OpenAI supports `gpt-6.3-astra`, `gpt-6.2-astra`, `gpt-6.2-sol`, `gpt-6.1-terra`, and `gpt-6-luna`.
- Anthropic supports `claude-fable-5-2`, `claude-opus-5-6`, `claude-sonnet-5-6`, and `claude-haiku-5-5`. The catalog also retains `claude-opus-5-5` and `claude-sonnet-5-5` for existing profiles.

The `claude_cli` adapter requires [Claude Code 2.1.354 or later](https://code.claude.com/docs/en/model-config) whenever it runs Opus 5.6 or Sonnet 5.6. This includes explicit model IDs, bundled defaults in a new CR binary, and defaults downloaded by `cr catalog update`. The updater does not check your Claude Code version, so a successful refresh can leave an older CLI unable to start the next review. The `anthropic_api` adapter calls the API directly and does not require Claude Code.

If you need to stay on an older CLI, pin compatible models and efforts before upgrading CR or refreshing the catalog. The commands below restore the previous defaults for **every profile sharing the named LLM runtime** used by `work`. If only `work` should stay on 5.5, give it a dedicated runtime first.

```bash
cr --profile work config llm models set small claude-sonnet-5-5
cr --profile work config llm models set medium claude-sonnet-5-5
cr --profile work config llm models set large claude-opus-5-5
cr --profile work config llm efforts set small low
cr --profile work config llm efforts set medium medium
cr --profile work config llm efforts set large medium
```

Explicit mappings take precedence over catalog defaults. Pinning a model alone can change the effort because the reviewer's requested effort can replace the built-in preset. To resume a saved cohort, preserve each reviewer's resolved model and effort. Use `--fresh-session` to select a new cohort when changing either value. That flag alone leaves local review gates in place. To force a new live review on an already reviewed PR, use [`--rerun --fresh-session`](docs/review-lifecycle.md#fresh-session).

Use `--reviewer-model` for one review. Availability depends on your account and CLI version.

Built-in model maps:

| Provider | Adapter | small | medium | large |
|----------|---------|-------|--------|-------|
| `openai` | `codex_cli` | `gpt-6-luna` at max | `gpt-6.2-sol` at low | `gpt-6.2-sol` at medium |
| `openai` | `openai_api` | `gpt-6-luna` at max | `gpt-6.2-sol` at low | `gpt-6.2-sol` at medium |
| `anthropic` | `claude_cli` | `claude-sonnet-5-6` at low | `claude-sonnet-5-6` at medium | `claude-opus-5-6` at medium |
| `anthropic` | `anthropic_api` | unset | unset | unset |
| `pi` | `pi_rpc` | unset | unset | unset |

`anthropic_api` and `pi_rpc` require explicit `llm.model_map` entries for every
tier an agent asks for; an unmapped tier fails the run and names the entry to
add. A built-in mapping is a floor, not a recommendation: override the tier in
`llm.model_map` when a stage deserves a stronger model than its tier implies.

For Anthropic subscription profiles, `adapter: claude_cli` runs Claude Code
background jobs, writes the full review task to `cr-prompt.txt` in an
adapter-owned scratch directory, and starts `claude --bg` with a compact
positional prompt that allows only `Read,Write`. The adapter reads the review
result from `cr-result.json` in that scratch directory and records the Claude
provider session returned by the job state. Background jobs run from a stable
cache workdir so Claude Code can resolve resumed sessions consistently; set
`CR_CLAUDE_BG_WORK_DIR` to override that workdir. For checkout-native reviewer
execution, Claude CLI receives a disposable reviewer workspace, run-owned
scratch/temp/cache directories, and `Read,Write,Bash` tools through Claude Code
directory permissions. Every Claude request passes `--safe-mode`, so the
operator's `CLAUDE.md` files, skills, plugins, hooks, and MCP servers do not
reach any review task; subscription auth and the requested tools still work.
The adapter rejects an argv without it.

For OpenAI subscription profiles, `adapter: codex_cli` runs `codex exec` in an
adapter-owned scratch directory with `--json`, `--ephemeral`,
`--skip-git-repo-check`, `--ignore-user-config`, `--ignore-rules`,
`-c project_doc_max_bytes=0`, a read-only sandbox, and a scratch `--cd`. For
checkout-native reviewer execution, Codex CLI uses `workspace-write` with the
disposable reviewer workspace as `--cd`, plus run-owned scratch/temp/cache
environment variables for verification commands. The project-doc limit keeps
Codex from loading the PR head's `AGENTS.md` files as instructions, so a PR
cannot change the instructions its own review runs under. Codex has no flag
that skips the user-level `$CODEX_HOME/AGENTS.md`, and `cr` does not move
`CODEX_HOME` because it also holds Codex auth, so that file still reaches
Codex tasks. The adapter rejects unsafe flags. Non-reviewer Codex requests
remain best-effort/beta because Codex CLI does not yet expose a first-class
all-tools-disabled flag.

Repository guidance reaches reviewers through trusted agent prompts, which can
tell a reviewer to read `AGENTS.md`, `CLAUDE.md`, or `docs/` from the checkout
as files. See [docs/review-guidance.md](docs/review-guidance.md).

Credential key matrix:

| Profile field | Purpose | Auth/provider | Required keys | Optional keys | v1 behavior |
|---------------|---------|---------------|---------------|---------------|-------------|
| `git.credential` | User Git host auth | `pat` | `git_token` | None | Supported |
| `reviewer_credentials.credential` | Reviewer Git host auth | `pat` | `git_token` | None | Supported; must use a distinct credential location from `git.credential` in the same profile |
| `git.github_app.app_id` / reviewer entity `github_app.app_id` | Git host auth | `github_app` | Config field, not a credential key | None | Non-secret GitHub App ID stored in config. Scripted init uses `--git-github-app-id` or `--reviewer-github-app-id` |
| `git.credential` / reviewer entity credential | Git host auth | `github_app` | `github_app_private_key` | None | Supported for GitHub. Reviewer GitHub App installation routing lives on `profiles.<name>.reviewer.github_app_installation`, not in the credential bundle |
| `git.credential` / `reviewer_credentials.credential` | Git host auth | `oauth_device` | None | None | Reserved; config recognizes the mode but v1 rejects it and does not accept future keys such as `git_oauth_access_token` or `git_oauth_refresh_token` |
| `llm.credential` | Anthropic direct API auth | `api_key` + `anthropic` | `anthropic_api_key` | None | Supported |
| `llm.credential` | OpenAI direct API auth | `api_key` + `openai` | `openai_api_key` | None | Supported |
| Omitted `llm.credential` | Adapter-managed LLM auth | `subscription` + `anthropic`/`openai`/`pi` | None | None | Supported; credentials are owned by the selected adapter. `openai + codex_cli` is best-effort/beta until Codex exposes an explicit all-tools-disabled flag |
| `llm.credential` | Pi direct API auth | `api_key` + `pi` | None | None | Unsupported; use adapter-managed `subscription` auth with `pi_rpc` |

Upgrade note: pre-matrix versions used the generic `llm_api_key` key for direct
LLM API credentials. Re-provision API-key LLM refs with `anthropic_api_key` or
`openai_api_key`; `llm_api_key` is not accepted by v1 `set-credential`.

## Common Workflows

Check your draft PR before requesting review:

```bash
cr --profile work preflight https://github.com/OWNER/REPO/pull/123
```

Inspect the local findings and run the relevant tests before requesting formal
review. Use [an optional judge configuration](#cr-preflight) on follow-ups to
check for findings that may repeat a thread opened by the selected review identity.

Preview a review action plan without posting:

```bash
cr --profile work review --dry-run https://github.com/OWNER/REPO/pull/123
```

Run a live review:

```bash
cr --profile work review https://github.com/OWNER/REPO/pull/123
```

The PR URL and `--profile` are the repository inputs. `cr review` may be
run outside a Git checkout or from an unrelated repository; it fetches the
PR's exact base and head commits into the run-owned workbench using the
profile's repository credential.

Run a live review and fail the command when a major or blocking finding exists:

```bash
cr --profile work review --fail-on major https://github.com/OWNER/REPO/pull/123
```

Force a fresh local live review instead of using existing approval, override,
resume, or marker gates while continuing the PR's orchestrator and reviewer
sessions:

```bash
cr --profile work review --rerun https://github.com/OWNER/REPO/pull/123
```

Start both a fresh local review and fresh orchestrator and reviewer
conversations, including reviewer reselection:

```bash
cr --profile work review --rerun --fresh-session https://github.com/OWNER/REPO/pull/123
```

Retry missing or failed required posts without rerunning the LLM review:

```bash
cr --profile work review --retry-posts https://github.com/OWNER/REPO/pull/123
```

Approve after a prior agentic pass when the PR author explicitly asks to skip a
low-value rerun:

```bash
# Comment on the PR after the latest codereview marker, for example:
# "These findings are low-value; please approve the pull request."
cr --profile work review https://github.com/OWNER/REPO/pull/123
```

By default, dry-run and live reviews of the same PR, profile, and posting
identity reuse one orchestrator session and one PR-scoped reviewer cohort
across pushes. Override only the orchestrator scope with a named session for a
series of related live reviews:

```bash
cr --profile work review --session release-train https://github.com/OWNER/REPO/pull/123
cr sessions show release-train
```

Inspect trusted agents for a PR:

```bash
cr --profile work agents list https://github.com/OWNER/REPO/pull/123
cr --profile work agents show harness:reviewer https://github.com/OWNER/REPO/pull/123
```

Inspect and clean local data:

```bash
cr data show
cr data prune --dry-run
cr data prune --keep-last 10
cr data prune --pr https://github.com/OWNER/REPO/pull/123
cr data purge --dry-run
cr config retention set --max-age 8h
```

`cr data prune` with no selector applies `data.retention`; `--older-than` and
`--keep-last` replace the window for that run. Once a pull request has merged
or closed, `cr data prune --pr <PR URL>` removes all of its review data at
once instead of waiting for the window. Every prune skips runs in
progress and also removes ledger rows whose artifact directory is gone,
artifact directories no row references, and repository clones under `ws/`
that no running review holds once their run is gone or they have sat idle
past the window. `cr data purge` still refuses while any review is running.

Validate and run a benchmark suite:

```bash
cr benchmark validate .codereview/benchmarks/reviewer.yml
cr benchmark doctor .codereview/benchmarks/reviewer.yml --json
cr --profile work benchmark select .codereview/benchmarks/reviewer.yml \
  --candidate claude-sonnet-medium \
  --case merged-security-pr
cr --profile work benchmark run .codereview/benchmarks/reviewer.yml \
  --candidate claude-sonnet-medium \
  --case merged-security-pr
```

See [BENCHMARKING.md](BENCHMARKING.md) for suite schema, terminology, artifact
layout, privacy guidance, and metric caveats.

## Command Reference

All commands accept the global flags:

| Flag | Semantics |
|------|-----------|
| `--profile <name>` | The profile to act as. Required by every command that uses an account or credential; see [Profiles](#profiles). Commands that use none ignore it, except `config resolve-profile`, which refuses it. |
| `--backend <name>` | Compatibility/runtime backend selector. It cannot override an explicit credential store destination. |
| `--quiet` | Suppress structured progress logs on stderr. Command stdout and stderr error reporting stay unchanged. |

Progress-bearing commands emit one-line structured events on stderr in the
form `cr progress event=<start|finish|error> command="..." op="..." target="..." ...`.
This output is intended for human progress visibility and simple substring
parsers. JSON and text results continue to write to stdout only. In this slice,
structured progress is enabled for `benchmark run`, `benchmark select`,
`benchmark compare`, `data prune`, `data purge`, `config clear`, and
`sessions delete`.

### `cr`

```text
cr [flags]
cr [command]
```

With no subcommand, `cr` prints help. `cr --version` prints the same version
line as `cr version`. Unknown commands and malformed flags return usage errors.

### `cr version`

```text
cr version
```

Prints the build version as `cr <version-info>`. It takes no arguments.

### `cr profiles`

```text
cr profiles list [--json]
cr profiles add <name>
cr profiles rename <old> <new>
cr profiles remove <name> [--force]
```

Manages the configured profiles. These commands take the profile as an argument
instead of `--profile`.

`list` prints the profile names. `add` writes a profile with the `init`
defaults and prints the `set-credential` command that gives it a token; use
`cr --profile <name> init` to choose the settings.

`rename` renames the profile, its `repository_profiles` routes, and the local
review state recorded under it: runs, reviewer cohorts, and named sessions. A
review that was partly posted under the old name continues under the new one.
The credentials keep their names, so nothing is entered again. A rename is
refused while a `review`, `preflight`, `respond`, or `benchmark run --in-process`
under the old or the new name is running. One of these started during a rename
may fail; run it again with the new name, after changing it in a benchmark suite
that names the old one. If a rename is interrupted, run the same command again
to finish it. If it cannot save the config, the review state goes back to what it
was.

`remove` deletes the profile, its routes, and the stored credentials nothing else
in the config uses. It names each credential it keeps. It asks for confirmation
unless `--force` is given. If a credential cannot be deleted, the profile stays
configured.

Two store ids can lead to one storage: two `keychain` stores, `local-os` and a
store with the same OS backend, or two 1Password stores on one vault. `cr`
compares the storage and the credential name, not the store ids. When the config
does not say whether two 1Password stores share a vault, because one has no
`vault_id`, `cr` assumes they do: `remove` and `config clear` keep the credential,
and `set-credential` and `init` refuse to write it.

### `cr init`

```text
cr --profile <name> init [flags]
```

Creates or updates the profile named by `--profile`, which does not have to
exist yet. If it exists, pass `--replace-profile` to replace the profile config.
A credential name that `init` derives from the profile name is refused when
another profile uses that credential, as after `cr profiles rename`. Name a
different one with `--git-credential-ref`, `--reviewer-credential-ref`, or
`--llm-credential-ref`, or type one in the interactive editor.

Without `--non-interactive`, `cr init` opens an interactive workspace builder.
The main menu stages changes in reusable areas before a final commit:

1. Configure secrets storage
2. Configure repository access
3. Configure LLM runtimes
4. Configure reviewer entities
5. Configure review profiles
6. Configure global settings

Review profiles compose repository access, reviewer entity, and LLM runtime
selections. Repository access must be configured before creating a review
profile.

Flags:

| Flag | Semantics |
|------|-----------|
| `--non-interactive` | Run without prompts. |
| `--git-host <host>` | Git host, default `github.com`. The PR host must match this value. |
| `--git-credential-ref <name>` | Credential name for Git auth. Defaults to `codereview/<profile>`. |
| `--git-token-stdin` | Read the Git token from stdin and write key `git_token`. |
| `--git-token-from-env <env>` | Read the Git token from an environment variable and write key `git_token`. |
| `--reviewer-credential-ref <name>` | Credential name for reviewer Git auth. Defaults to `codereview/<profile>-reviewer` when reviewer credentials are requested. |
| `--reviewer-auth-mode <mode>` | Reviewer Git auth mode, default `pat`. `github_app` writes config and prints follow-up credential commands. |
| `--reviewer-token-stdin` | Read the reviewer Git token from stdin and write key `git_token`; PAT reviewer auth only. |
| `--reviewer-token-from-env <env>` | Read the reviewer Git token from an environment variable and write key `git_token`; PAT reviewer auth only. |
| `--llm-provider <provider>` | LLM provider, default `anthropic`; also selects whether API-key ingress writes `anthropic_api_key` or `openai_api_key`. `pi` is adapter-managed and does not accept API-key ingress. |
| `--llm-auth <mode>` | LLM auth mode, default `subscription`. Use `api_key` for credential-store-managed direct API keys. |
| `--llm-adapter <adapter>` | LLM adapter, default `claude_cli`. |
| `--llm-credential-ref <name>` | Credential name for LLM API-key auth. Defaults to `codereview/<profile>-llm` when `--llm-auth api_key`. |
| `--llm-api-key-stdin` | Read the LLM API key from stdin and write `anthropic_api_key` or `openai_api_key` according to `--llm-provider`. |
| `--llm-api-key-from-env <env>` | Read the LLM API key from an environment variable and write `anthropic_api_key` or `openai_api_key` according to `--llm-provider`. |
| `--secret-backend-discovery <mode>` | Interactive secrets-backend discovery mode: `full` runs active inventory probes such as 1Password account/vault lookup, `safe` uses only passive availability checks, and `off` skips backend discovery. Defaults to `full`; `CR_SECRET_BACKEND_DISCOVERY` can set the same value when the flag is omitted. |
| `--agent-source <path>` | Add a trusted agent source directory. Repeatable. |
| `--major-event <policy>` | `comment` or `request_changes`. Controls review event for major findings. Defaults to `request_changes`. |
| `--allow-self-approve` | Store profile policy allowing self approval. Live review can still require `--allow-self-approve` depending on invocation. |
| `--resolve-threads <policy>` | `auto` or `never`. Defaults to `auto`. |
| `--overwrite` | Replace existing keyring entries written by this command. |
| `--replace-profile` | Replace an existing profile config. |

Only one stdin secret ingress flag may be used at a time. PAT reviewer
credentials use key `git_token` under their own credential name, so
`--reviewer-credential-ref` must differ from `--git-credential-ref`. GitHub App
reviewers store their non-secret App ID in config via `--reviewer-github-app-id`
and use `github_app_private_key` as the only credential-store key; installation
routing is profile config, not a credential key. `init` does not accept
reviewer token ingress for `--reviewer-auth-mode github_app`. LLM API-key ingress requires
`--llm-auth api_key`. `--overwrite` with API-key auth requires an LLM key
ingress flag. `--allow-self-review` is intentionally runtime-only on
`cr review`; `init` only stores the profile-level self-approval policy.

### `cr set-credential`

```text
cr --profile <name> set-credential --store <id> --name <credential-name> --key <key> (--stdin | --from-env <env>) [flags]
```

Writes one secret value to the selected credential store. The profile must be
configured first, with `cr init` or `cr profiles add`. A credential that only
other profiles declare is refused; one that no profile declares, such as a
judge or identity-benchmark credential, is accepted. A credential that the
config also reaches through another store id is refused; see
[`cr profiles`](#cr-profiles). Globally allowed keys are
`git_token`, `github_app_private_key`, `anthropic_api_key`, `openai_api_key`,
`system_one_api_key`, and `cloudflare_api_key`. When
`config.yml` declares the target credential location, `set-credential` narrows
that global allowlist to the exact key set expected for that credential. PAT
user Git credentials and PAT reviewer credentials use `git_token`; GitHub App
credentials use `github_app_private_key`; Anthropic
LLM API-key credentials use `anthropic_api_key`; OpenAI LLM API-key credentials use
`openai_api_key`; System One identity inference uses `system_one_api_key`; and
Cloudflare Clef identity inference uses `cloudflare_api_key`.

Flags:

| Flag | Semantics |
|------|-----------|
| `--store <id>` | Required credential store id, such as `local-os` or a configured store. |
| `--name <credential-name>` | Required credential name, such as `codereview/work`. |
| `--key <key>` | Required key name. Git credentials accept the keys described in the credential key matrix; LLM API-key credentials accept `anthropic_api_key` or `openai_api_key`. |
| `--stdin` | Read the secret from stdin. |
| `--from-env <env>` | Read the secret from an environment variable. |
| `--overwrite` | Replace an existing key. Without it, existing keys are not overwritten. |
| `--json` | Emit a JSON result. |

Exactly one of `--stdin` or `--from-env` is required.

### `cr config show`

```text
cr --profile <name> config show [--json]
```

Shows the profile named by `--profile`, selected credential backend and source,
credential locations, non-secret profile config, review policy, and data
retention. For each declared credential location, it reports whether expected
keys are present and labels optional keys as optional.
For each configured agent source, it reports deployment-material status,
canonical path, warnings, and SHA-256 fingerprint prefix without inlining agent
definition contents.

`--json` emits the same information as structured JSON.

### `cr config route`

```text
cr config route list [--json]
cr --profile <profile> config route set --host <host> --namespace <namespace> [--repo <repo> ...]
cr --profile <profile> config route unset --host <host> --namespace <namespace> [--repo <repo> ...]
cr config resolve-profile <PR> [--json]
```

Inspects and updates `repository_profiles`, the record of which profile a
repository belongs to. It does not select the profile for a command. `set` and
`unset` change only the routes of the profile named by `--profile` and preserve
matching routes of other profiles, so a route can be shared. Omit `--repo` to
make the route namespace-wide, or repeat `--repo` for repo-specific routes.

`resolve-profile` prints the profile mapped to a pull request, to pass to the
next command with `--profile`. It refuses `--profile`.

Use this command for scripted route parity instead of trying to encode routing
inside `cr init --non-interactive`.

### `cr config agent-source`

```text
cr --profile <name> config agent-source list [--json]
cr --profile <name> config agent-source add <path>
cr --profile <name> config agent-source remove <path>
```

Inspects and updates the selected profile's `agent_sources`. `add` normalizes the
path, skips duplicates, and preserves unrelated sources. `remove` removes only
matching normalized paths from the selected profile.

Before each `cr review`, cr checks whether every profile agent source is
current. For a source in a Git checkout whose branch tracks an upstream, cr
fetches that upstream (up to 15 seconds). If the checkout is behind, cr prints
a warning on stderr with the commit count and the `git merge --ff-only` command
that updates it, so reviewers merged upstream don't go missing without notice.
If the fetch fails, cr compares against the last fetched upstream state and
notes that it could not confirm the source is current. A
source outside Git, or on a branch with no upstream, gets a one-line note that
cr cannot check it. The check never fails a review.

### `cr config retention`

```text
cr config retention get [--json]
cr config retention set [--max-age <duration> | --max-age-days <days>] [--enforcement <policy>]
cr config retention reset
```

Inspects and updates global `data.retention`. `set` accepts `--max-age` as a
duration (`8h`, `90m`, `1h30m`, `7d`; at least `1h`) or a non-negative
`--max-age-days`; in both, `0` means keep forever. The two flags are mutually
exclusive, and each removes the key the other one writes. `--enforcement`
takes `at_write` or `manual_only`. `reset` removes both keys, so the defaults
apply: a 3-day window and `at_write`. cr never writes a retention key the user
did not set, so a config without one follows the defaults as they change.

`get --json` always reports `max_age`, the effective window in `max_age`
syntax (`"8h"`, `"3d"`, or `"0"` for keep forever). It reports
`max_age_days` only when the window is a whole number of days. The text output
prints `Max age days: <n>` for a whole number of days and `Max age: <duration>`
otherwise.

### `cr config llm models`

```text
cr --profile <name> config llm models list [--json]
cr --profile <name> config llm models resolve <tier> [--json]
cr --profile <name> config llm models set <tier> <model>
cr --profile <name> config llm models unset <tier>
cr --profile <name> config llm models reset [--provider <provider>]
```

Inspects and updates the selected profile's `llm.model_map`. `list` shows the
effective `small`/`medium`/`large` map, including whether each value came from
profile config, built-in defaults, or is unset. `resolve` prints the concrete
provider model ID for one tier under the selected profile.

`set`, `unset`, and `reset` mutate only the selected profile. `reset` clears the
configured map so built-ins apply again; `--provider` is a safety guard and
must match the selected profile provider.

### `cr config clear`

```text
cr --profile <name> config clear [--all] [--dry-run] [--json]
```

Deletes the stored credentials only the selected profile uses, each from its own
store. A credential that another profile or an unselected definition may also use
stays, and the result lists it under `kept`.

Flags:

| Flag | Semantics |
|------|-----------|
| `--all` | Also remove the selected profile from `config.yml` and clear the disposable cache root. Other profiles and durable data are not touched. |
| `--dry-run` | Report the credential locations, config profile reset, and cache cleanup that would happen without deleting credentials, config, cache, or data. |
| `--json` | Emit a JSON result. |

Without `--all`, this removes secret keyring entries only and leaves
`config.yml` intact. If `--all` resets the last profile, `config.yml` is
removed.

`config clear` never touches durable review data. Use `cr data purge` for the
data pillar.

When progress logging is enabled, `config clear` brackets config load, profile
resolution, credential-store open, credential deletion, optional profile-config
removal, and optional cache cleanup on stderr. Partial-success failures still
render their JSON or text result on stdout before returning the final error.

### `cr me`

```text
cr --profile <name> me [--all] [--json]
```

Resolves the active git-host identity using configured posting credentials and
caches the identity in config. With `--all`, refreshes and verifies both the
user Git and the reviewer identity of the profile when it declares both.
`--json` emits structured output.

### `cr invites list`

```text
cr invites list --profile <name> [--owner <login> ...] [--repo <owner/name> ...] [--json]
```

Lists the pending repository invitations addressed to the profile's posting
identity, the identity `cr review` posts as: its `reviewer_credentials` when
the profile declares them, otherwise its Git credential. Each invitation shows
the repository, inviter, permission, creation time, and whether it has
expired. `--owner` and `--repo` narrow the list; matching ignores case.

On GitHub, an `APPROVE` counts toward a required review only when the posting
identity has write access to the repository. When the repository owner invites
that identity as a collaborator, `cr invites accept` accepts the invitation
with the token `cr` already holds. The token is never printed or exported.

Requires a GitHub personal access token for the posting identity. GitHub App
credentials and GitLab profiles fail with a configuration error before the
credential store is opened. GitLab adds existing users as project members
directly, so it has no invitation to accept.

### `cr invites accept`

```text
cr invites accept --profile <name> (--owner <login> | --repo <owner/name>)... [--dry-run] [--json]
```

Accepts the pending invitations whose repository matches the allowlist. At
least one `--owner` or `--repo` is required; without one the command fails with
a usage error and reads nothing.

| Flag | Semantics |
|------|-----------|
| `--owner <login>` | Accept invitations to repositories owned by this login (user or organization). Repeatable. |
| `--repo <owner/name>` | Accept the invitation to this repository. Repeatable. |
| `--dry-run` | Report what would be accepted without accepting anything. |
| `--json` | Emit JSON. |

Every pending invitation gets one result: `accepted`, `would_accept` under
`--dry-run`, `skipped` with a reason (not on the allowlist, or expired), or
`failed` with the host's error. One failure does not stop the remaining
accepts. After printing every result, the command exits `1` if any accept
failed. JSON output carries the identity (`profile`, `credential_source`,
`host`, `login`), `dry_run`, the `allowlist`, the per-invitation `results`, and
a `summary` count per status. Each skipped or failed result carries a stable
`reason_code` for scripts and a human-readable `reason`. Skips use
`not_allowlisted` or `expired`. Failures use `auth`, `permission`, `not_found`,
`conflict`, `retryable`, `canceled`, or `error`.

### `cr agents list`

```text
cr --profile <name> agents list [PR] [--agents-dir <path> ...] [--json]
```

Lists trusted review agents. If a PR URL is supplied, repo-local agents are
loaded from the PR base branch under `.codereview/agents`, not from the PR head.
This keeps unreviewed agent changes from affecting their own review.
Filesystem profile and flag sources include structured provenance with
configured path, canonical path, warnings, and SHA-256 fingerprint prefix so an
operator can verify which org-shipped agent version was used.

Agent source precedence is profile sources, repo-local base-branch agents, then
`--agents-dir` sources. Later sources override earlier agents with the same ID.

Flags:

| Flag | Semantics |
|------|-----------|
| `--agents-dir <path>` | Additional trusted agents directory. Repeatable. |
| `--json` | Emit JSON. |

### `cr agents show`

```text
cr --profile <name> agents show <name> [PR] [--agents-dir <path> ...] [--json]
```

Shows one agent, including category metadata, `model_tier` or `model_id`,
effort, file globs, `applies_when`, `required_on_match`,
`needs_full_file_content`, prompt,
provenance, and trust note when repo-local agents are considered.

### `cr review`

```text
cr --profile <name> review <PR> [flags]
```

Runs the automated review pipeline for a GitHub pull request URL or a GitLab
merge request URL. The PR host must match the selected profile's `git.host`, and
the URL's provider family must match the profile's `git.provider`.

Modes:

| Flag | Semantics |
|------|-----------|
| `--dry-run` | Plan review actions, write local artifacts, and print the plan without posting. |
| `--no-post` | Alias for `--dry-run`. |
| `--rerun` | Bypass existing local approval, approval-override, resume, and marker gates and start a new live review while reusing the PR's original reviewer cohort plus reviewer and orchestrator sessions. Mutually exclusive with `--retry-posts`. |
| `--retry-posts` | Retry missing or failed required posts for an existing run without rerunning LLM planning or checking approval overrides. Mutually exclusive with `--rerun` and incompatible with `--session`. |
| `--fresh-session` | Reset the PR-scoped reviewer cohort, reselect reviewers, and start fresh reviewer and orchestrator conversations without changing local review gates. Incompatible with `--retry-posts`, which does not run LLM planning. |
| `--fast` | Enable fast execution for reviewer agents, overriding the profile default. Incompatible with `--retry-posts`. |
| `--no-fast` | Disable fast execution for reviewer agents, overriding the profile default. Mutually exclusive with `--fast`. |
| `--identity-shadow` | Default off. After a successful newly planned review and its completion hook, run a private diagnostic using the explicitly configured System One provider. It can make an inference request and write private local artifacts, but it does not change the review result, gates, posts, or normal output. Recovery and unsuccessful paths skip it. |
| `--identity-shadow-config <path>` | Path to the standalone diagnostic YAML. Read only with `--identity-shadow`; a config path by itself is inert and does not change profile or init configuration. |
| `--judge-config <path>` | Opt in to [prior-thread suggestions](#cr-judge-prior-threads) after an eligible review. Uses the provider named in the standalone YAML and writes private receipts. Incompatible with `--identity-shadow` and `--retry-posts`. |

Review selection and execution flags:

| Flag | Semantics |
|------|-----------|
| `--agents-dir <path>` | Additional trusted agents directory. Repeatable. |
| `--max-agents <n>` | Set a hard total reviewer limit. Omit the flag or pass `0` to run all applicable repo-local reviewers and all matching `required_on_match` reviewers, plus up to 5 optional shared reviewers. A positive value below that combined required set fails. Negative values are rejected. |
| `--max-concurrency <n>` | Limit concurrent reviewer agents. Omit the flag or pass `0` for the default limit of 5. Negative values are rejected. |
| `--selection-model <model>` | Exact provider model ID passthrough for the selection stage only. Bypasses the default medium-tier selection model resolution. Requires `--dry-run` or `--no-post`. |
| `--selection-effort <effort>` | Override selection-stage effort with `low`, `medium`, `high`, `xhigh`, or `max`, subject to runtime support. Requires `--dry-run` or `--no-post`. |
| `--selection-prompt <path>` | Load selection-stage instruction text from a file while preserving the structured JSON selection protocol. Requires `--dry-run` or `--no-post`. |
| `--reviewer-model <model>` | Exact provider model ID passthrough for reviewer stages only. Bypasses reviewer agent `model_tier`, `model_id`, and profile model-map resolution. Available for dry-run, no-post, and live reviews. |
| `--reviewer-model-tier <tier>` | Override the reviewer baseline tier only with `small`, `medium`, or `large`. This still respects higher agent `model_tier` floors. Requires `--dry-run` or `--no-post`. |
| `--reviewer-effort <effort>` | Override reviewer-stage effort with `low`, `medium`, `high`, `xhigh`, or `max`, subject to runtime support. Available for dry-run, no-post, and live reviews. |
| `--review-base-sha <sha>` | Review this base commit SHA instead of the PR's current base SHA. Requires `--review-head-sha` and `--dry-run` or `--no-post`. |
| `--review-head-sha <sha>` | Review this head commit SHA instead of the PR's current head SHA. Requires `--review-base-sha` and `--dry-run` or `--no-post`. |
| `--without-discussion` | Replay the pinned review as a first pass. cr reads no review threads, thread outcomes, issue comments, or prior reviews, and neither resumes nor updates the PR's orchestrator session or reviewer cohort sessions, so the discussion is not in any selection, reviewer, or rollup prompt; the PR title, description, and diff still are. Reviewers also get a narrower tool surface: the review checkouts have no git remotes, `claude_cli` reviewers are denied WebFetch, WebSearch, and Bash commands such as `gh`, `curl`, `wget`, and `git fetch`/`pull`/`ls-remote`, and `codex_cli` reviewers run with web search and sandbox network access off. That blocks the obvious lookups but is not a network sandbox, so a reviewer with a shell could still reach the network another way. The run marker (`review-run.json`), dossier discussion artifacts, and `--json` run output record `without_discussion: true`, and such a run never resumes an incomplete run made with discussion (or the reverse). Requires `--review-base-sha`, `--review-head-sha`, and `--dry-run` or `--no-post`; cannot be combined with `--fresh-session`. |
| `--session <name>` | Override the PR's default orchestrator session with a named live-review session. Reviewer cohorts remain PR-scoped. Not allowed with `--dry-run`, `--no-post`, or `--retry-posts`. |

Review progress on stderr reports the merged reviewer catalog, final selected
IDs and reasoning, and each reviewer assignment with winning provenance and
file scope. `--quiet` suppresses these records.

An app that runs `cr` can show a review as it goes. Set `STATUS_FEED_DIR` to a
directory that exists, and `cr review` and `cr preflight` write a
[status feed](https://github.com/piekstra/status-feed/blob/v0.1.1/SPEC.md) there with the pull request,
each reviewer as it works and ends, the share finished, and the exit code and
outcome. It changes nothing cr prints, and `--quiet` does not turn it off.

At a terminal, `cr` sends [OSC 9;4](https://learn.microsoft.com/en-us/windows/terminal/tutorials/progress-bar-sequences)
to stderr for a progress bar. It starts indeterminate, shows the percentage of
selected reviewers finished, and clears on exit. [OSC 7501](https://www.superlogical.com/rex/docs/build/program-status)
also carries the review state, reviewer count and outcome. Both are disabled
with `--json`, with `TERM=dumb`, or when stderr is not a terminal (on Windows, a
console that interprets escape sequences). `--quiet` does not turn them off,
since they print nothing.

Policy and output flags:

| Flag | Semantics |
|------|-----------|
| `--fail-on <severity>` | Exit 1 if any finding is at or above `blocking`, `major`, `minor`, or `nits`. |
| `--allow-self-review` | Allow reviewer credentials that resolve to the PR author. |
| `--allow-self-approve` | Allow approval when the posting identity is the PR author. |
| `--no-resolve-threads` | Do not plan thread-resolution actions. Also implied by profile `resolve_threads: never`. |
| `--keep-workbench` | Retain the run checkout (`workbench/`) after a successful review, overriding `data.keep_workbench`. Pass `--keep-workbench=false` to force deletion even when the config sets it true. Failed and errored runs always retain their workbench. |
| `--include-decision-context` | Include retained finding IDs and inspection state for dry runs, or recorded gate information for an early exit or override. Requires `--json`. A live review still posts. |
| `--json` | Emit JSON. |

#### Report identity shadow diagnostic

The report identity shadow is an opt-in diagnostic, not part of normal review
execution. It runs synchronously after a successful authoritative review and
the `run.completed` hook dispatch. A dry run still makes no Git-provider
writes, while `--identity-shadow` can make the explicitly configured inference
request. Approval fast paths, retry-posts, all resumed or recovery runs (even
when resumed planning produces a new snapshot), aborted or incomplete posting,
and authoritative failures skip inference. The config file is opened only
after an eligible run completes.

The standalone YAML selects one `system_one` provider, an HTTPS endpoint, the
explicit model and exact expected response model, an authentication scheme,
and a credential store/name. Store `system_one_api_key` with the existing
credential command; never put a secret in the YAML. The strict v1 config also
sets per-call state/request limits, a complete-run call/aggregate-request-byte
budget, a 10-second per-call timeout, and a 30-second `inference_timeout` for
the network phase. The default qualification envelope is 6,144 state bytes,
8,192 request bytes, 40 calls, and 327,680 aggregate request bytes. Budgets
refuse the whole pair set instead of sampling it. They do not promise a hard
dollar ceiling; absent or uncertain usage/prices remain unknown.

```yaml
schema_version: 1
provider:
  kind: system_one
  endpoint: https://inference.example/v1/systemone
  credential:
    store: local-os # or an explicitly configured cr store ID
    name: codereview/identity
  auth_scheme: bearer
model: "explicit-provider-model-id"
expected_model: "exact-qualified-response-model-id"
limits:
  max_state_bytes: 6144
  max_request_bytes: 8192
budget:
  max_calls: 40
  max_total_request_bytes: 327680
timeout: 10s
inference_timeout: 30s
```

Replace the example endpoint and model placeholders with values explicitly
qualified for the selected provider. `expected_model` must match the provider's
returned model exactly.

The inference timer starts after synchronous credential lookup. On macOS, the
existing Keychain backend has its own 60-second bound and cannot be interrupted
through `Reader.Get`; other configured stores keep their backend-specific
behavior. Credential lookup, inference, and local publication can therefore
take longer than 30 seconds together. User cancellation during a synchronous
lookup is observed when that lookup returns, and prevents subsequent HTTP.

Private attempts live under the existing run artifact directory at
`identity-shadow/attempt-<UUID>/` and follow that run's configured retention and
prune/purge behavior. They retain complete report values, so treat the run
artifact directory as private local data. The saved accepted finding partition
and exact prior-thread rule are observed authoritative baselines, not gold
labels. A disagreement does not establish which side is correct, and native
whole-rollup timing/cost metrics are not identity-only performance evidence.
The diagnostic does not affect findings, plans, thread actions, ledger state,
hooks, gates, posting, fail-on behavior, or stdout.

Fast mode defaults off; set `fast: true` on a profile to enable it by default.
`--fast` and `--no-fast` override the profile. Unsupported runtime/model
combinations warn and continue at normal speed. Fast mode supports `claude_cli`
and `anthropic_api` with `claude-fable-5-2` or `claude-opus-5-5`,
and `codex_cli` and `openai_api` with the OpenAI models in the bundled catalog,
including `gpt-6.3-astra` and `gpt-6.2-sol`.
For Fable 5.2, use Claude Code 2.1.321 or later and enable `/fast` while
Fable 5.2 is selected before requesting fast mode from `cr`.
Claude CLI receives a per-session
`fastMode` setting, Anthropic API
requests use its fast-mode beta, and Codex CLI receives `service_tier="fast"`.
Fast mode has premium pricing and applies only to reviewer agents, not
selection, synthesis, approval-override classification, or `cr respond` thread
analysis.
Anthropic API fast mode requires account access;
requests without access fail as upstream errors during the run. Subscription
fast mode bills usage credits, requires owner enablement on Team and Enterprise,
and can silently degrade to standard speed when credits or fast capacity are
unavailable. Reviewer runtime artifacts therefore record the fast request,
whether it was ignored as unsupported, and the speed actually reported by the
provider, or `unknown` when unavailable.

Local run state and provider session state are independent. By default, each
PR/profile/posting-identity tuple gets one durable orchestrator session and one
ordered reviewer cohort whose members retain their own provider sessions. Plain
follow-up reviews and `--rerun` reuse that cohort and those exact sessions even
when the PR head changes. `--session` selects an explicit named orchestrator
session only; the reviewer cohort remains PR-scoped. `--fresh-session` clears
both scopes for the invocation, runs selection again, and persists the new
orchestrator session and reviewer cohort.

Live review uses a local gate before planning or posting. If the posting
identity has already approved the PR, `cr review` exits immediately in Go code
before any LLM classifier or reviewer loop runs; this is true even if newer
commits made the approval stale. Use `--rerun` to force a new local review
while still resuming the provider session, or combine it with
`--fresh-session` to make both layers fresh.

If there is no existing approval, `cr review` looks for an explicit PR-author
approval override request newer than the latest codereview marker from the
posting identity. This check only runs after at least one prior codereview marker
exists. Candidate comments are filtered in Go to PR-author issue comments,
review bodies, and inline-thread comments newer than that marker; a small-tier
LLM classifier only decides whether those comments ask for approval override. A
positive classification skips the reviewer loop and posts an approving review
through the normal ledger/outbox path. Only ordering relative to the latest
codereview marker is enforced; the tool intentionally does not require the
request to be newer than a later head update.

If matching complete markers already exist for the current
head/base/profile/posting identity, `cr review` exits early. If a prior
compatible partial run exists, it resumes or repairs posting from durable local
state. If the PR base moved, live review aborts with an upstream exit. `--rerun`
starts fresh and bypasses the approval/override fast paths. `--retry-posts`
replays required posts that are missing or failed without rerunning the LLM
review or checking approval overrides.

Dry-run output contains planned actions and artifact paths. Dry-run action
markers are reported as omitted because nothing is posted.

Live text output includes run ID, gate status, decision, outcome, PR, artifacts,
and post counts. JSON output includes `run`, `status`, `decision`, `message`,
`outbox`, `artifacts`, and `fail_on_triggered`.

### `cr preview`

Explain a saved review decision locally. Preview reads one JSON file or standard
input (up to 16 MiB). It needs no profile, never follows artifact paths, and
does not call a reviewer, contact a host, run hooks or create posts.

```sh
cr preview report.json
cr preview --json - < report.json
```

To save a new report, run a separate preflight. This step runs your configured
reviewers and can contact the host. Treat the full report as private. Use
a fresh owner-only file to store finding bodies and rollup text.

```sh
report=$(mktemp) || exit 1
status=0
cr --profile work preflight https://github.com/OWNER/REPO/pull/123 --json --include-decision-context > "$report" || status=$?
if [ "$status" -gt 1 ] || [ ! -s "$report" ]; then
  echo "No usable preflight report" >&2
  exit 1
fi
cr preview "$report"
```

Preview also accepts `review --dry-run --json` reports. Add
`--include-decision-context` when saving either format to preserve the exact
retained IDs after deduplication, including findings shown only in the rollup.
Without this metadata, ambiguous retained IDs after deduplication cause exit 2.
Save a new report with the flag to include them. The flag adds metadata only. **A normal live `review` still posts.** From live
JSON, preview accepts only completed approval overrides and prior-review exits.
Exits without a recorded approval, including those saved without the flag,
are labeled as a prior review.
Revisions are shown only when recorded.

The first line shows the planned event and next action. For live gates,
the first line and JSON `outcome` show the gate status instead. JSON schema version 1
includes `outcome`, `incomplete`, `advisory_count`, `fail_on_triggered` and a
`next` array with supporting finding, reviewer or thread IDs. Multiple causes
stay separate. A major or blocking finding with an explicit `kind` of `defect`
or `evidence` maps to `repair` or `supply_evidence`. Standard reports do not yet
include this optional field. Missing and unknown kinds stay `unclassified`.
Preview never infers intent from prose. Minor findings and nits are advisory.

Validate `schema_version` before reading the result. Each `next` entry omits
`finding_ids`, `reviewer_ids` and `thread_ids` when they do not apply.

```json
{
  "schema_version": 1,
  "head_sha": "abcdef0",
  "source_outcome": "dry_run",
  "outcome": "approved",
  "incomplete": false,
  "fail_on_triggered": false,
  "advisory_count": 1,
  "next": [{"action": "advisory", "finding_ids": ["f1"]}]
}
```

An inspection step with `reason` set to `guidance_unavailable` indicates
that the base branch’s `.codereview/agents/` definitions were unreadable or
invalid. Check that directory first. This failure occurs before reviewers run.

Version 1 uses the following values.

| Field | Values |
|---|---|
| `outcome` for plans | `approved`, `comment`, `request_changes`, `nothing_to_review` |
| `outcome` for gates | `early_exit`, `approval_override_executed` |
| `next[].action` for plans | `repair`, `supply_evidence`, `unclassified`, `investigate_inspection`, `advisory`, `no_findings`, `no_diff` |
| `next[].action` for gates | `already_approved`, `prior_review`, `approval_override` |

For plans, `source_outcome` is `dry_run` or `incomplete`. The latter identifies
an incomplete preflight. Saving an incomplete preflight with
`--include-decision-context` is required for replay. Without the source
command, even a current incomplete preflight can be indistinguishable
from an older resumed dry run. Preview rejects this ambiguity and
normalizes a conclusively completed retry to `dry_run`.

For a validated report, a `--fail-on` hit or incomplete preflight prints the explanation and
exits 1. A regular dry run with incomplete coverage can exit 0. Check `outcome`
first. For plans, inspect `incomplete` to detect gaps. For gates, a false
`incomplete` value does not establish inspection coverage. On older resumed
runs, only an approval or empty diff can disambiguate a stale incomplete
status. Complete reviewer rows alone cannot establish whether coverage
for unassigned files was lost.
Invalid, inconsistent or ambiguous reports exit 2 without a preview. This
includes a finding-free change request without evidence of unavailable
repository guidance. All comments and change requests require
`--include-decision-context` for replay. The saved context preserves the
expected reviewer scopes and inspection results. A visible failure alone
cannot establish whether other gaps were lost. Save such reports with `--include-decision-context`.
An unreadable file also exits 1 with no preview. Scripts should validate
stdout as preview JSON before interpreting a review result.
Preview explains the saved event and does not check the current PR state.

### `cr preflight`

```sh
cr --profile work preflight <PR> [--judge-config judge.yml | --no-judge] [--json [--include-decision-context]]
```

Preflight checks the current GitHub pull request or GitLab merge request,
including drafts. It uses the profile named by `--profile`, its configured reviewers,
and current PR discussion. The check can run on your own PR with your own
reviewer credentials. Each invocation starts fresh conversations, skips lifecycle
hooks, and records a private dry-run report with the findings, reviewer coverage,
and artifact paths. It makes no review posts or thread updates. JSON uses the
dry-run result format, where actions describe the local plan. If the reviewers
could not complete coverage or analyze required context, preflight preserves the
report, records an incomplete outcome, and exits with status 1.

Preflight runs the reviewers alone by default. To enable prior-thread judging
for a profile, set its [judge YAML](#cr-judge-prior-threads):

```sh
cr --profile work config preflight judge set path/to/judge.yml
cr --profile work config show
cr --profile work config preflight judge unset
```

Setting a judge stores an absolute path under `profiles.<profile>.preflight.judge_config`.
Future preflights with that profile can send eligible finding and thread
text to the provider in that file. The judge considers earlier CR finding threads
opened by the selected profile's review identity. For example, a profile using
your personal identity cannot match threads opened by a separate review bot. Use a file you control and a provider
appropriate for every repository reviewed with the profile. Older binaries may drop
the setting when they rewrite the profile.

`--judge-config <path>` selects a different YAML for one preflight, including
on a profile with no saved judge. `--no-judge` runs the reviewers alone for one
invocation and bypasses the saved file, even if it is missing. The flags are
mutually exclusive. The saved setting is specific to `cr preflight`. A formal
`cr review` takes its own explicit `--judge-config`.

The judge makes zero calls and resolves no judge credentials when there are no
eligible pairs. Preflight prints the judge status and any attempt path to stderr.
A skipped or unavailable judge can produce no suggestions file. When judging
completes, inspect `suggestions.json` alongside the findings before acting.

### `cr judge prior-threads`

```sh
cr --profile work review https://github.com/OWNER/REPO/pull/NUMBER --judge-config judge.yml
cr --profile work judge prior-threads path/to/input.json --config judge.yml --results-dir path/to/new-attempt
```

The judge suggests which earlier thread may describe the same defect as a current finding. Review-time judging runs after the normal review and dispatch of the `run.completed` hook. It uses the prior threads already eligible for the native planner under the review's posting identity. The planner, verdict, posts, and stdout follow the normal review path. The same option works with a fresh dry run. Recovery, skipped, and failed reviews skip the judge.

Use the standalone command to rerun judging on a saved `input.json`. It uses the configured inference provider without invoking the review pipeline. It also accepts a v1 `prior_threads` replay fixture with an empty `decisions` array. Use `--json` for the suggestion report on stdout. Each attempt needs a new output directory.

Use a separate judge YAML. For Jev, configure its System One endpoint and model with `auth_scheme: bearer`. For Baseten Mammoth, use its System One endpoint and model with `auth_scheme: api-key`. Both read `system_one_api_key`. For OpenAI Decisions, set `kind: openai_decisions` and the Decisions endpoint, omit `auth_scheme` and `service_tier`, and store `openai_api_key`. The [provider setup and credential commands](BENCHMARKING.md#cr-benchmark-run-with-task-report_identity) also apply here.

```yaml
schema_version: 1
provider:
  kind: system_one
  endpoint: https://inference.example/v1/systemone
  credential:
    store: local-os
    name: codereview/prior-thread-judge
  auth_scheme: bearer
model: "explicit-provider-model-id"
expected_model: "exact-provider-response-model-id"
limits:
  max_state_bytes: 6144
  max_request_bytes: 8192
budget:
  max_calls: 12
  max_total_request_bytes: 98304
timeout: 5s
inference_timeout: 20s
minimum_confidence: 0.90
```

An eligible exact match stays with the native rule. The judge considers remaining pairs that share a file or enough terms across files. The endpoint receives the full selected finding and thread text. The combined call and byte budgets are checked before inference. A suggestion requires one confident match and confident rejections of any other selected candidates for the finding. Provider failures leave receipts and withhold suggestions. Optional `prices` record estimated usage cost when usage and rates are available.

Review-time attempts live under `judge/attempt-<UUID>/` in the run artifacts. Read `suggestions.json` for advisory matches and `receipts.json` for call accounting. The replay and input retain private report text and raw comparison outcomes, including comparisons withheld from suggestions. This command covers prior-thread matching. Grouping findings within a review continues through the regular review pipeline.

### `cr benchmark`

```text
cr benchmark <command>
```

Validates, inspects, runs, compares, and replays offline benchmark data. See
[BENCHMARKING.md](BENCHMARKING.md) for the full benchmark guide.

### `cr benchmark validate`

```text
cr benchmark validate <suite.yml>
```

Validates benchmark suite schema and configured profile compatibility without
running reviews. For the current full-pipeline commands, this includes
stage-recipe validation and selection prompt file readiness checks.

### `cr benchmark doctor`

```text
cr benchmark doctor <suite.yml> [--candidate <id> ...] [--case <id> ...] [--results-dir <path>] [--cr-bin <path>] [--json]
```

Inspects benchmark readiness without running reviews. It reports the selected
candidates and cases, resolved results directory, selected `cr` binary, profile
availability, selection/reviewer/synthesis stage recipes, reviewer agent
directories, and warnings.

### `cr benchmark run`

```text
cr --profile <name> benchmark run <suite.yml> [--candidate <id> ...] [--case <id> ...] [--results-dir <path>] [--cr-bin <path>] [--json]
```

Runs the selected candidate x case matrix by invoking `cr --profile
<candidate.profile> review --dry-run --json` for each run. `--profile` names the
account the benchmark uses. Candidates may name other profiles, but each may
declare only credentials that profile also declares; otherwise the command
exits 2 before anything runs. It always uses dry-run review mode, captures stdout and
stderr separately, records each child exit code, and writes generated artifacts
under `.cr-bench/results/<suite-id>/<timestamp>/` unless `--results-dir` is set.

Use `--candidate` and `--case` for benchmark selection. Candidate YAML fields
such as `stages.selection`, `stages.reviewers`, `max_agents`, and
`max_concurrency` control review runtime overrides. `stages.selection.model`
and `stages.selection.effort` map to `--selection-model` and
`--selection-effort`; optional `stages.selection.prompt` maps to
`--selection-prompt`. `stages.reviewers.model` remains the exact-model bypass,
while `stages.reviewers.model_tier` maps to `--reviewer-model-tier`.
When present, `stages.reviewers.effort` maps to `--reviewer-effort`; when
omitted, reviewer effort is inherited from normal agent/profile resolution.
`stages.reviewers.agent_dirs[]` maps to repeated `--agents-dir` flags. Case YAML fields
`review_base_sha` and `review_head_sha` pin the exact base/head commit pair
reviewed by the dry-run child command. Optional `stages.synthesis` metadata is
reserved for future benchmark support and does not change `benchmark run`
execution yet.

`benchmark run` emits progress on stderr for suite load and selection, results
directory creation, each matrix run, child `cr review` subprocess execution,
suite artifact writes, and comparison artifact generation. Child review
subprocesses are invoked with `--quiet` so their internal progress does not
pollute captured benchmark stderr artifacts.

### `cr benchmark select`

```text
cr --profile <name> benchmark select <suite.yml> [--candidate <id> ...] [--case <id> ...] [--results-dir <path>] [--json]
```

Runs the selected candidate x case matrix through the extracted in-process
selection phase only. `--profile` limits candidates as it does for
`benchmark run`. It reuses the same profile, provider, adapter, and agent
catalog loading semantics as `cr review`, but stops after selector execution.
It does not spawn a child `cr review`, does not run reviewer agents, and does
not run synthesis.

Candidate `stages.selection.model` and `stages.selection.effort` map to
selection overrides directly. Optional `stages.selection.prompt` is loaded from
disk into selection instructions, and optional
`stages.reviewers.agent_dirs[]` are passed into the selector catalog so
candidate reviewer packs still influence routing. Case YAML
`review_base_sha` and `review_head_sha` still pin the exact base/head commit
pair used to build the selector diff view.

Optional `stages.synthesis` metadata is preserved in summaries and selector
`recipe.json` artifacts, but selector-only benchmarking still stops after
selection. Dedicated synthesis benchmarking is future work.

Selector benchmarks write selector-specific per-run artifacts such as
`selection.json`, `recipe.json`, `metrics.json`, and selection log metadata.
When one selector run fails after partial execution, `benchmark select` records
that run as failed and continues the remaining matrix when it can still write
trustworthy suite artifacts.

`benchmark select` emits progress on stderr for suite load and selection,
results directory creation, per-profile runtime open, each selector run,
selection pipeline execution, and artifact generation.

### `cr benchmark compare`

```text
cr benchmark compare <results-dir> [--json]
```

Reads an existing benchmark results directory and writes deterministic
`comparison.json` and `comparison.md` artifacts. Comparison is local-only: it
does not invoke models, read live PR state, mutate Git provider state, or
require provider credentials. `cr benchmark run` and `cr benchmark select`
write the same comparison artifacts automatically.

`benchmark compare` emits progress on stderr while it loads the suite summary,
builds the comparison model, and writes JSON and Markdown artifacts.

### `cr benchmark replay`

```text
cr benchmark replay <fixture.json>
```

Replays caller-recorded report-identity decisions from one explicit local JSON
fixture and emits one compact JSON result. It uses no profile, model catalog,
ledger, provider, adapter, or model call. Complete and unresolved results exit
0; a recorded error or I/O failure exits 1; invalid arguments or fixture
content exits 2. See [BENCHMARKING.md](BENCHMARKING.md) for the v1 schema and
uncertainty rules.

### `cr benchmark run` for report identity

```text
cr --profile <name> benchmark run <identity.yml> (--provider NAME --model ID | --candidate ID) --max-calls N --results-dir DIR
```

Runs one complete offline report-identity fixture through one explicitly configured provider and model, and may incur provider charges. System One and OpenAI Decisions suites name an HTTPS endpoint; Cloudflare Clef names an account ID and uses the fixed account/model route. Every provider includes a non-secret `credential` map with its selected store ID and `codereview/<profile>` credential name. The key name is fixed by provider kind; `api_key_env` is rejected, there is no runtime environment-variable override, and no key value belongs in the suite. System One also names its authentication scheme, while OpenAI Decisions and Clef use fixed Bearer authentication and reject configurable auth schemes and service tiers. Set up each credential with the existing `cr set-credential` command; for example, `cr --profile work set-credential --store local-os --name codereview/identity-baseten --key system_one_api_key --stdin`. There is no implicit provider, model or price. Direct mode requires both `--provider` and `--model`; a candidate supplies both. `--max-calls` must cover every expected pair.

The runner preflights every pair, creates private artifacts in a new directory, retains all originals and stops on the first failed request. Empty pair sets make no calls and open no credential store. OpenAI Decisions cost remains unknown unless both cache counts are known zero, while base token totals remain available independently. Cloudflare Clef requires `--allow-unverified-context` and marks every configuration and attempt `unverified` because its response does not attest that it consumed the complete input. The provider-neutral report projection and replay are shared by the selected adapter; live review behavior is unaffected. See [BENCHMARKING.md](BENCHMARKING.md) for the strict suite schema, flags, artifacts, accounting rules and links to the [Decisions API reference](https://developers.openai.com/api/reference/resources/decisions/methods/create), [Decisions guide](https://developers.openai.com/api/docs/guides/decisions), [Cloudflare Clef model reference](https://developers.cloudflare.com/workers-ai/models/clef/) and [Cloudflare REST API guide](https://developers.cloudflare.com/workers-ai/get-started/rest-api/).

### `cr sessions list`

```text
cr sessions list [--json]
```

Lists named orchestrator sessions in name order. Reviewer cohorts are automatic
PR-scoped state and are not listed here. Text output shows name, profile,
provider, adapter, model, host, and last-used time. JSON output includes the
provider session ID plus created and last-used timestamps.

### `cr sessions show`

```text
cr sessions show <name> [--json]
```

Shows one named orchestrator session. Missing sessions return an error. Text
output includes the provider session ID.

### `cr sessions delete`

```text
cr sessions delete <name> [--json]
```

Deletes one named orchestrator session row. It does not delete provider-side
session state or the PR-scoped reviewer cohort. Missing sessions return an
error.

`sessions delete` emits progress on stderr for layout resolution, legacy
migration, ledger open, and session deletion.

### `cr data show`

```text
cr data show [--json]
```

Shows local durable data usage: data root, ledger path, runs root, run counts,
live/dry-run counts, outcome counts in JSON, oldest/newest run timestamps,
artifact bytes, the count and bytes of repository clones under `ws/`
(`workspace_count`, `workspace_bytes`; included in artifact bytes), and orphan
counts/bytes. Orphans are data no run owns any more: artifact directories no
ledger row references, and clones whose run directory is gone or that never
recorded an owner. They are counted with the grace `cr data prune` uses under
the configured `data.retention` window. Runs past the window, and clones idle
past it, are not orphans; `cr data prune --dry-run` lists everything a prune
would remove.

### `cr data prune`

```text
cr data prune [--older-than <duration> | --keep-last <n> | --pr <PR URL>] [--dry-run] [--json]
```

Prunes selected ledger runs and their artifacts, then removes ledger rows whose
artifact directory is gone, orphan artifact directories, and repository clones
under the data root's `ws/`. With no selector it applies the configured
`data.retention` window (`max_age` or `max_age_days`; 3 days when neither is
set) to live runs, and the same window or 7 days, whichever is shorter, to
dry-run runs.

Flags:

| Flag | Semantics |
|------|-----------|
| `--older-than <duration>` | Prune runs older than the given positive duration, which replaces the configured window. Mutually exclusive with `--keep-last`. |
| `--keep-last <n>` | Keep the newest non-negative `n` runs per post mode and prune the rest. Clones still follow the configured window. Mutually exclusive with `--older-than`. |
| `--pr <PR URL>` | Prune every run of one pull or merge request, whatever its age: for use once it has merged or closed. Its clones go with its runs, and once no run of it remains, its ledger row and reviewer cohorts too. A run of it still in progress is skipped and left to the configured window. Reads no remote state. Mutually exclusive with `--older-than` and `--keep-last`. |
| `--dry-run` | Report what would be removed without deleting. Creates no lock files. |
| `--json` | Emit JSON with `selected_runs`, `deleted_runs`, `skipped_runs` (chosen but in progress), `missing_artifact_runs` (rows whose artifact directory is gone), `orphans_removed` (artifact directories and clones), `pr_state_removed` (`--pr` removed the PR's ledger row and reviewer cohorts; never set by a dry run), and `warnings`. |

Prune runs while other reviews are running and skips each run in progress: a
run whose activity lock or (for a live run) resume-key lock another process
holds, or a run with no outcome whose artifacts changed in the last hour (in
the last 24 hours for a run that never took its activity lock, as runs from cr
versions before it never did). Before deleting a run it holds that run's locks, so nothing can resume the run
while its data goes. Only one prune runs at a time; a second `cr data prune`
waits up to 2 minutes for the first.

Prune deletes the ledger row first, then removes artifact directories best
effort. Unsafe artifact paths and remove failures are reported as warnings after
the ledger row is deleted. A ledger row older than an hour whose artifact
directory is gone is removed. Orphan directories modified within the last 24
hours, or within the window when it is shorter (never less than an hour), are
exempt from the sweep: an unreferenced directory can belong to a run that is
still being set up. A clone under `ws/` is removed once its run directory is
gone, or once it has sat idle past its run's window, but never while its run is
in progress.

When progress logging is enabled, `data prune` emits stderr brackets for layout
resolution, optional legacy migration, ledger open, run selection, delete
actions, orphan discovery and removal, and the dry-run legacy check.

### `cr data purge`

```text
cr data purge --yes [--json]
cr data purge --dry-run [--json]
```

Purges the whole local data root. `--yes` is required unless `--dry-run` is set.
Purge does not open the ledger database, so it can remove a corrupt local data
root. `--json` emits the data root, dry-run status, and removed status. Unlike
`cr data prune`, which runs beside active reviews, purge refuses while any
review or respond run on the machine holds the data-root active-runs lock.

`data purge` emits progress on stderr for layout resolution and the purge
action itself.

Flags:

| Flag | Semantics |
|------|-----------|
| `--yes` | Confirm permanent deletion. Required unless `--dry-run` is set. |
| `--dry-run` | Report the data root without deleting. |
| `--json` | Emit JSON. |

## Operational Semantics

### Local State

`cr` keeps non-secret config in the OS config directory for service
`codereview`. Durable review data lives under the OS data directory for
the `cr` binary and includes:

- `ledger.db`: runs, sessions, findings, planned actions, and named sessions;
- `runs/...`: per-run artifacts such as `diff.patch`, `findings.json`,
  `rollup.md`, diff slices, and agent JSONL logs;
- `locks/...`: advisory locks for running reviews and responses, and per-profile
  locks that keep a profile rename and those commands apart.

The HTTP cache is under the OS cache directory for the `cr` binary.

Releases before this state-layout alignment wrote data/cache below a nested
`codereview` child inside the `cr` root. Commands that write review state
migrate those legacy entries into the `cr` root without changing config or
credential locations.

### Posting, Markers, And Idempotency

Live posting records hidden `codereview` markers on comments/reviews created by
the posting identity. Markers let later invocations classify the PR as complete,
partial, stale-base, or fresh for the current head/base context. The outbox
reconciles markers only from the posting identity, so unrelated comments from
other users do not satisfy `cr`'s idempotency checks.

Planned actions can include inline comments, file-level or rollup comments,
review submission, thread summary replies, and thread resolution. Thread
summary content uses separate summary markers. When GitHub App credentials
cannot resolve review threads, the summary comment still carries the metadata
used to observe and reuse cached review output. Model-generated marker-looking
text is escaped before posting.

### Session Reuse

Default and named session metadata lives in `ledger.db`'s existing
`named_sessions` table. The default key contains the PR identity, profile, and
posting identity, but not head or base SHAs. Both session kinds validate name,
profile, provider, adapter, model, and host before resume. A mismatch in the
derived default scope warns and starts fresh. An explicit named-session scope
mismatch aborts before invoking the LLM so the named context is not overwritten.
A host mismatch warns and continues. If the active adapter does not support
resume, `cr` starts fresh and records the new provider session when available.
`claude_cli` supports resume by launching a new Claude Code background job with
the stored provider session.

### Retention

`cr review` applies retention before fetching the PR or allocating the next run
when `data.retention.enforcement` is `at_write`, without waiting for other
reviews: runs in progress are skipped. The window is `data.retention.max_age`,
a duration such as `8h` or `7d` (at least `1h`), or `data.retention.max_age_days`
in whole days; set one or the other. It defaults to 3 days, and `0` keeps live
runs forever. Earlier releases defaulted to 90 days and wrote
`max_age_days: 90` into `config.yml` whenever they saved it; such a config
keeps 90 days until `cr config retention reset` or `set` changes it. Dry-run runs remain throwaway data: they are kept for the window
or 7 days, whichever is shorter.

Set `data.retention.enforcement: manual_only` to disable review-time pruning for
both live and dry-run invocations. The explicit `cr data prune --dry-run`
command remains the safe preview path for manual maintenance, and no-selector
`cr data prune` applies the same configured window.

Successful runs delete their run checkout (`workbench/`, plus the git checkout
kept under the data root's `ws/` directory) once the run reaches a successful
terminal state. Git checkouts live in `ws/` rather than inside the run directory
so their `.git` paths fit Git for Windows' 220-character limit; retention also
removes any checkout whose run is gone or that has sat idle past the window. Failed and errored runs retain it for inspection, and
`data.keep_workbench: true` retains it for successful runs too. `cr review
--keep-workbench` overrides the config for one invocation; an explicit
`--keep-workbench=false` forces deletion even when `data.keep_workbench: true`.

## Development

```bash
make tidy
make lint
make test
make build
make snapshot
make check
```

The main binary lives in `cmd/cr`. Command wiring is in `internal/cmd`, provider
boundaries are under `internal/gitprovider`, and review orchestration is split
between `internal/pipeline`, `internal/reviewrun`, `internal/reviewplan`, and
`internal/outbox`.

See [docs/development.md](docs/development.md) for local development notes.
