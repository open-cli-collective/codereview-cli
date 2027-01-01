# Init Configuration Surface

This document is the design contract for expanding `cr init` under #164. It
binds the follow-up child issues #176 through #187: later implementation plans
should either follow the ownership and semantics below or explicitly amend this
document first.

Product-facing interaction and terminology for the interactive experience now
live in [docs/init-ux-contract.md](init-ux-contract.md).
Use that document for the workspace-builder model, user-facing terms, and
staging/commit semantics. Use this document for durable config ownership, mutation
rules, and scripted/non-interactive boundaries.

`cr init` must configure durable, non-secret `config.yml` state and credential
references. It must not turn one-shot runtime flags into durable settings, and
it must not write secret values to config, logs, stdout, stderr, or errors.

## Action Vocabulary

- **Skip**: the user does not enter a section. Existing values are preserved;
  missing values remain missing unless required to build a valid new profile.
- **Preserve**: keep the current value exactly, including custom credential
  refs and identity cache values.
- **Overwrite**: replace the field with a new value after validation.
- **Clear/reset**: remove the configured value so validation defaults or
  built-in behavior apply. This is available only where the schema supports an
  omitted value.
- **Defer**: store a valid non-secret reference but do not collect the matching
  secret yet. The command must print or render follow-up credential commands.

Second-run interactive init defaults to **preserve** for every existing value.
Optional sections must be skippable. Destructive actions such as clear/reset,
credential-ref overwrite, and secret overwrite must be explicit.

## Durable Config Inventory

Each durable config path appears once in this table. The scripted owner column
is the final non-interactive ownership decision for #187: existing init flag,
future #187 init flag, existing config command, #186 docs sequence, or
intentionally unsupported.

| Path | Interactive handling | Scripted owner | Defaults and second-run prepopulation | Mutation semantics | Helper/command owner and expected tests |
|------|----------------------|----------------|---------------------------------------|--------------------|-----------------------------------------|
| config.secrets.stores | Configure secrets storage creates and edits user-configured credential stores. The built-in OS credential store is projected as `local-os` and is not persisted here. | Interactive main-menu secrets-storage flow only. Scripted credential writes choose an existing store explicitly. | Omitted means only the built-in OS credential store is available. Existing stores are pre-populated in the inventory. | Store ids must not be `local-os`. Store metadata is non-secret. Creating, editing, and deleting configured stores never deletes credential values. | #356 establishes explicit stores and removes ambient/default credential-store selection. |
| config.repository_access | Configure repository access creates and edits reusable Git host/user credential definitions independently from review profiles. Profiles select one configured repository access item when composing a reviewer. | Interactive main-menu repository-access flow only for now. Future config commands may own scripted repository-access CRUD. | Omitted means no reusable repository access is configured yet. Existing profile Git blocks may be projected into repository access during the staged rewrite. | Repository access names are stable ids. Definitions store host, auth mode, non-secret GitHub App ID when applicable, and an explicit credential location. They never store secret values. | Repository-access data model tests and init repository-access UX tests. |
| config.llm_runtimes | Configure LLM runtimes creates and edits reusable runtime definitions independently from review profiles. Profiles select one configured runtime when composing a reviewer. | Interactive main-menu LLM runtime flow only for now. Future config commands may own scripted runtime CRUD. | Omitted means no reusable runtimes are configured yet. The profile editor can send the user to the runtime flow when no runtime exists. Existing runtimes are pre-populated in the inventory. | Runtime names are stable ids. Subscription runtimes store only non-secret provider/auth/adapter settings. API-key runtimes store an explicit credential location and never the secret value. Deleting a runtime requires affected profiles to select a replacement or be edited. | #356 makes runtime setup standalone and keeps profile composition explicit. |
| config.repository_profiles[] | Route editor opens directly with existing namespace and repo routes prefilled so the user can edit them in place or blank the field to remove all routes for the profile. | Existing `cr config route set` and `cr config route unset`; #186 documents route commands. #187 must not add a nested multi-route init grammar. | Empty or omitted means no mapping is recorded. Commands require `--profile` with or without one. Existing routes are prefilled on later runs. | Leaving the prefilled text unchanged preserves routes. Mutations must converge through shared route helpers and preserve unrelated routes. Blanking the field removes the profile's routes. | #177 extracts route helpers. #185 tests list/edit/remove, route canonicalization, and preservation. |
| config.repository_profiles[].profile | Route wizard selects the profile that a route resolves to. | Existing `cr config route set --profile <name> ...`. | No default inside an entry; required when a route exists. Existing profile is pre-populated. | Overwrite only to an existing profile. Profile rename updates matching route entries. | #177 profile rename/route reference helper. #185 tests rename updates and invalid profile rejection. |
| config.repository_profiles[].match.host | Route wizard derives from selected profile host or pasted PR URL. | Existing `cr config route set --host`. | Required for a route. Existing host is pre-populated and normalized. | Must match the target profile's `git.host`. Host edits on a profile with routes are blocked or reconciled by #185. | #177 route helper, #185 PR URL derivation and host/profile validation tests. |
| config.repository_profiles[].match.namespace | Route wizard asks for owner/org or derives from PR URL. | Existing `cr config route set --namespace`. | Required for a route. Existing namespace is pre-populated. | Overwrite validates non-empty and preserves repo-vs-namespace route identity. | #177 route helper. #185 namespace route tests. |
| config.repository_profiles[].match.repos[] | Route wizard supports namespace-wide route when omitted or repo-specific routes when provided. | Existing repeatable `cr config route set --repo` and `cr config route unset --repo`. | Omitted means namespace-wide route. Existing repos are pre-populated in deterministic order. | Preserve on skip. Add/edit/remove dedupes and sorts via shared route helper. Clear repos converts only when the user explicitly chooses namespace-wide routing. | #177 route helper. #185 repo route and namespace conversion tests. |
| config.profiles.<name> | Core profile wizard selects existing profile, creates a new profile, or renames an existing profile. | Existing global `--profile` with `cr init --non-interactive` owns scripted create/replace. `cr init` requires it. Scripted rename is `cr profiles rename`, not init. | New profile names start blank. Existing profile names are pre-populated. | Create requires a valid profile body. Rename preserves credential locations by default, updates repository routes, and does not delete old credential-store entries. | #177 profile rename helper. #180 tests create/select/rename and validation. |
| config.profiles.<name>.repository_access | Review profile composition selects one configured repository access definition. | Interactive review-profile flow only for now. Existing `cr init --git-*` flags populate or update repository access during the staged CLI rewrite. | New profiles require an explicit repository access selection. Existing legacy profile Git blocks may be projected into this field during the staged rewrite. | Must reference `config.repository_access`. Route host validation uses the selected repository access Git host. | Repository-access reference validation tests and init profile composition tests. |
| config.reviewer_entities | Configure reviewer entities creates and edits reusable posting identities independently from review profiles. Entity definitions include host, auth mode, credential location, display name, and identity cache. | Interactive main-menu reviewer-entity flow only for now. Future config commands may own scripted reviewer-entity CRUD. | Omitted means no separate reviewer identities are configured yet. Profiles can still choose `git_identity`. Existing entities are pre-populated in the inventory. | Entity names are stable ids. PAT and GitHub App entities store explicit credential locations and never the secret values. Deleting a referenced entity requires affected profiles to select a replacement or use Git identity. | First-class reviewer-entity data model tests and init reviewer-entity UX tests. |
| config.profiles.<name>.reviewer.kind | Review profile composition chooses whether posting uses the profile Git account or a configured reviewer entity. | Interactive review-profile flow only for now. | New profiles require an explicit choice. Existing value is pre-populated. | `git_identity` requires empty `reviewer.entity`; `entity` requires an existing reviewer entity whose host matches profile Git host. | First-class reviewer-reference validation tests. |
| config.profiles.<name>.reviewer.entity | Review profile composition selects one configured reviewer entity when `reviewer.kind` is `entity`. | Interactive review-profile flow only for now. | Empty for `git_identity`. Existing entity reference is pre-populated. | Must reference `config.reviewer_entities`. The entity credential must differ from Git and selected LLM runtime credentials when the store also matches. | First-class reviewer-reference validation tests. |
| config.profiles.<name>.reviewer.github_app_installation.mode | Review profile composition chooses how a GitHub App reviewer entity resolves its installation. | Interactive review-profile flow only for now. | Required when `reviewer.entity` uses GitHub App auth. New GitHub App reviewer selections default to `discover_from_repository`. | `discover_from_repository` resolves from PR repository context; `pinned` requires `installation_id`. Must be empty for PAT and Git identity reviewers. | GitHub App reviewer installation routing tests. |
| config.profiles.<name>.reviewer.github_app_installation.installation_id | Review profile composition stores an optional pinned GitHub App installation id for this profile. | Interactive review-profile flow only for now. | Empty unless installation mode is `pinned`. | Must be a decimal GitHub App installation id when present. This is profile routing data, not secret material. | GitHub App reviewer installation routing tests. |
| config.profiles.<name>.llm_runtime | Review profile composition selects one configured LLM runtime by name. | Interactive review-profile flow only for now. Future config commands may own scripted profile composition. | New profiles require an explicit runtime choice. Existing runtime reference is pre-populated. | Must reference `config.llm_runtimes`. API-key runtime credentials must differ from Git and selected reviewer entity credentials when the store also matches. | First-class LLM-runtime reference validation tests. |
| config.profiles.<name>.preflight.judge_config | Optional standalone judge YAML for author preflight. | `cr config preflight judge set <judge.yml>` and `unset`. | Profiles start with judging disabled. Replacing a profile on the same Git host preserves its saved judge. Changing the Git host clears it. | The saved path is absolute. The setter validates the file without opening credentials. Preflight handles an unavailable file as an advisory judge error. | Config set/show/unset, repository routing, and zero-candidate dispatch tests. |
| config.profiles.<name>.fast | Not shown in interactive init; fast mode is a power-user profile default. | Direct config-file management; `cr review --fast` and `--no-fast` override it per invocation. | Omitted defaults to `false`. | Unsupported runtime/model combinations warn and continue at normal speed. | Profile config and review command precedence tests. |
| config.profiles.<name>.agent_sources[] | Direct trusted-directory editor shows existing profile agent-source paths in one multiline field with explanatory notes about trust and separate repo-local `.codereview/agents` discovery. | Existing `cr init --agent-source`; existing `cr config agent-source add/remove`; #186 docs sequence. | Omitted means no additional profile-specific trusted directories. Existing values are pre-populated line-by-line. | Preserve on skip. Clearing the field removes all profile-specific agent sources. Entered paths are normalized and deduped through the shared config-edit helper. | #177 extracts helper. #183 tests add/remove/reset/preserve. #289 prompt tests cover explanatory copy, multiline entry, and Back. |
| config.profiles.<name>.hooks[].event | Not shown in interactive init; lifecycle hooks are power-user config. | Direct config-file management. | No hooks by default. | Must be one of the documented review or respond lifecycle events; the benchmark namespace is reserved. | Hook validation and runtime dispatch tests. |
| config.profiles.<name>.hooks[].argv[] | Not shown in interactive init. | Direct config-file management. | Required for each hook. | Executed directly without a shell; the command must be non-empty and no argument may contain NUL. | Hook validation and argv execution tests. |
| config.profiles.<name>.hooks[].timeout | Not shown in interactive init. | Direct config-file management. | Omitted defaults to `30s`. | Must be a positive Go duration. | Hook validation and timeout-isolation tests. |
| config.profiles.<name>.hooks[].on_dry_run | Not shown in interactive init. | Direct config-file management. | Omitted defaults to `false`. | When false, the hook is skipped for dry-run events. | Hook dry-run gating tests. |
| config.profiles.<name>.review_policy.major_event | Review-policy wizard chooses request_changes or comment. | Existing `cr init --major-event`. | Current init defaults to `request_changes`. Existing value is pre-populated. | Preserve on skip. Set validates enum. Reset clears to normalized default `request_changes`. | #183 tests prompt, reset, and validation. |
| config.profiles.<name>.review_policy.allow_self_approve | Review-policy wizard toggles durable self-approval policy. | Existing `cr init --allow-self-approve`. | Current init defaults false. Existing value is pre-populated. | Preserve on skip. Set true/false explicitly. Runtime `cr review --allow-self-approve` remains separate. | #183 tests true/false preservation. |
| config.profiles.<name>.review_policy.resolve_threads | Review-policy wizard chooses auto or never. | Existing `cr init --resolve-threads`. | Current init defaults to `auto`. Existing value is pre-populated. | Preserve on skip. Set validates enum. Runtime `--no-resolve-threads` remains one-shot. | #183 tests auto/never. |
| config.data.retention.max_age | Shares the global retention editor's `Maximum run-data age` field: a value with a unit (`8h`, `90m`, `7d`) is stored here, a bare whole number in `max_age_days`. | `cr config retention set --max-age`. #187 must not add retention init flags without amending this contract. | Omitted unless set; when set, the editor pre-populates the field with the stored string. `0` means keep forever. | Preserve on skip. Setting it removes `max_age_days`, and setting `max_age_days` removes it; config with both is invalid. Non-zero values must be at least `1h`. | Config retention tests cover parsing, the 1h floor, mutual exclusion and round trips; init tests cover days-versus-duration storage and the duration prefill; `cr config retention set --max-age` tests cover replacing `max_age_days`. |
| config.data.retention.max_age_days | Global retention editor shows one direct `Maximum run-data age` field plus explanatory run-data copy. A bare whole number is stored here. | New `cr config retention set/reset` from #178. #187 must not add retention init flags without amending this contract. | Omitted means the 3-day default unless `max_age` is set, and stays omitted on save. Explicit `0` means keep forever. An explicit value is pre-populated, including `0` for keep forever; an omitted one leaves the field blank. | Preserve on skip. Blank input leaves the window unset, so it follows the default. Set accepts non-negative days. `0` keeps posted-review run data indefinitely. | #178 command tests and #184 wizard tests cover omitted/default vs explicit 0. #290 prompt tests cover direct prefills, blank-to-default reset, and Back. |
| config.data.retention.enforcement | Not shown in interactive init; retained as command-level/power-user config. | New `cr config retention set/reset` from #178. #187 must not add retention init flags without amending this contract. | Omitted normalizes to `at_write`. Existing value is preserved when init edits retention. | Interactive init preserves the current enforcement value. `cr config retention` remains the path for explicit `at_write` vs `manual_only` changes. | #178 command tests and #184 wizard tests cover reset/manual-only. #290 init tests cover preservation when editing max age. |
| config.data.keep_workbench | Not shown in interactive init; run-workbench cleanup is power-user config. | Direct config-file management; `cr review --keep-workbench` and `--keep-workbench=false` override it per invocation. | Omitted defaults to `false`, which deletes the run workbench after a successful run. | Set `true` to retain the run workbench for successful runs. Failed runs always retain it. Interactive init preserves the current value when editing retention. | Pipeline workbench teardown tests cover default delete, fail-retain, keep-workbench opt-out, and benchmark-select cleanup. #290 init tests cover interactive preservation. |

## Profile Lifecycle Semantics

Each credential-writing workflow stores an explicit credential location:
`credential.store` plus `credential.name`. User Git locations live on
repository access definitions, reviewer locations live on reviewer entities, and
LLM API-key locations live on LLM runtimes. The built-in OS credential store is
always addressable as `local-os`, and user-configured stores live under
`secrets.stores`. Runtime code must use the credential location attached to the
specific Git, reviewer, or LLM credential being read or written; it must not
infer a destination from a profile-level or global credential-store default.

The same `credential.name` may appear in different stores. Within one profile,
credential locations must not collide when both the store and name match.

Profile selection and mutation is shared by #177 and consumed by #180:

- Creating a profile builds a complete, valid profile before saving.
- Selecting an existing profile pre-populates every editable value.
- Renaming a profile updates `config.repository_profiles[].profile` entries
  that point at the old name.
- Renaming a profile preserves all existing credential locations by default,
  even names that look auto-generated. This avoids stranding existing
  credential-store entries.
- A wizard may offer credential-name regeneration only when #181 has explicit
  migration or overwrite behavior for the affected credential-store entries.
- Rename never deletes old credential-store entries implicitly.
- Renaming a profile moves its local review state (runs, reviewer cohorts, and
  named sessions) to the new name. It is refused while a review, preflight, or
  respond under the old or the new name is running.
- A credential name derived from a profile or definition name is refused when
  another profile uses that credential, as after a rename. Enter another name.
- Rename preserves `git.identity_cache` and
  `reviewer_credentials.identity_cache`. Cache invalidation requires a future
  dedicated owner.

## Git Host And Route Safety

`repository_profiles[].match.host` must match the referenced profile's
`git.host`. Because of that validation rule, editing `git.host` can invalidate
routes.

Before #185 landed, the core wizard blocked or deferred a host edit when routes
existed for the profile. Interactive init now owns the reconciliation flow:

- show impacted routes before applying the host change
- update route hosts when the user chooses to reconcile
- preserve unrelated routes
- reject route hosts that still do not match the selected profile
- use the same route helper as `cr config route`

The route editor in interactive init accepts one route per line in any of these
forms:

- `host/namespace`
- `host/namespace/repo`
- `host/namespace [repo1, repo2]`
- `https://github.com/<owner>/<repo>/pull/<number>`

Pasted GitHub PR URLs derive `match.host`, `match.namespace`, and the repo name
from the URL and save the route as a repo-specific route for the selected
profile.

Routes may be shared by multiple profiles by storing repeated
`repository_profiles` entries for the same host/namespace/repo target and
different profile names. Interactive init edits only the selected profile's
route entries and must preserve matching entries owned by other profiles.
Routes never select a profile for a command. `cr config resolve-profile` looks
the mapping up and fails with an ambiguity error that lists the profiles when
more than one matches.

## Credential Bundle Matrix

Credential locations are non-secret config: each write has an explicit store and
name. Secret values are written only through the existing credential store
plumbing. #179 owns credential-name/key-spec planning; #181 owns interactive
secret ingress.

| Purpose | Auth/provider | Name default | Required keys | Optional keys | Keep/defer/overwrite semantics | Migration rule |
|---------|---------------|-------------|---------------|---------------|--------------------------------|----------------|
| User Git auth | `pat` | `codereview/<profile>` | `git_token` | None | Keep preserves existing store/name and key. Defer stores the credential location and prints follow-up `cr --profile <name> set-credential --store ... --name ...`. Overwrite writes `git_token` through the selected credential store only. | Profile rename preserves the credential location. Regenerate only with explicit key migration or overwrite. |
| Reviewer Git auth | `pat` | `codereview/<profile>-reviewer`, or label-derived for new interactive reviewer entities | `git_token` | None | Interactive reviewer setup collects `git_token` inline before staging a new or changed reviewer credential location. Keep preserves an unchanged credential location. Clearing the reviewer section removes the location from config but does not delete secrets. | Profile rename and reviewer label edits preserve existing credential locations. No implicit rename/migration. |
| User Git auth or reviewer entity auth | `github_app` | Same purpose-specific defaults as PAT | `github_app_private_key` | None | Keep preserves bundle. GitHub App IDs are non-secret config (`github_app.app_id`). Interactive reviewer setup collects the App ID as config and the private key as the only secret before staging a new or changed reviewer credential location. Reviewer profile installation routing is stored in `profiles.<name>.reviewer.github_app_installation`, not the credential bundle. Scripted/deferred flows print a follow-up command for the private key only. Overwrite writes only keys the user provided, with required-key validation before saving. | Migration is explicit only: never leave config pointing at a partially moved credential location. |
| Git auth | `oauth_device` | None | None | None | Unsupported in v1. The wizard must not offer it as a selectable mode. | Future OAuth work must amend this document. |
| LLM API key | `anthropic` + `api_key` | `codereview/<profile>-llm` | `anthropic_api_key` | None | Keep preserves existing credential location. Defer stores the location only if the key already exists or follow-up is clearly rendered. Overwrite writes provider key through the selected credential store. | Preserve custom locations on rename. Regeneration requires explicit migration/overwrite. |
| LLM API key | `openai` + `api_key` | `codereview/<profile>-llm` | `openai_api_key` | None | Same as Anthropic API-key auth. | Same as Anthropic API-key auth. |
| LLM adapter-managed auth | `subscription` | No credential location | None | None | Keep/preserve leaves `llm.credential` empty. Switching from API key to subscription clears `llm.credential` only after confirmation. | No credential-store migration because config no longer points at a location. |
| LLM Pi auth | `pi` + `subscription` + `pi_rpc` | No credential location | None | None | Supported adapter-managed mode. | No credential-store migration. |
| LLM Pi API key | `pi` + `api_key` | None | None | None | Unsupported in v1. The wizard must not offer this combination. | Future Pi API-key support must amend this document. |

Secret ingress rules:

- Only one stdin-backed secret source can consume stdin in a single command.
- Interactive secret entry may read a no-echo paste or clipboard value, but the
  value must be injected behind test fakes.
- Empty secret input is an error when a secret source was selected.
- `--overwrite` and interactive overwrite replace existing keyring entries only
  after preflight confirms the target bundle can be written.
- If config save fails after keyring writes, errors must identify refs needing
  cleanup without printing secret values.

## Retention Semantics

Retention is global config under `data.retention`, not profile config.

- `max_age` sets the window as a duration (`8h`, `90m`, `7d`); `max_age_days`
  sets it in whole days. Setting both is invalid. A non-zero `max_age` below
  `1h` is invalid.
- With neither set, the window is the 3-day default. Save writes neither key,
  so the config follows the default if it changes.
- Explicit `max_age_days: 0` or `max_age: "0"` means keep forever and must
  survive round trips.
- Negative `max_age_days` is invalid.
- The window applies to live runs, to dry runs when it is shorter than their
  7-day default, and to idle repository clones under the data root's `ws/`.
- Omitted `enforcement` means `at_write`, and save leaves it omitted.
- `manual_only` disables review-time pruning and leaves `cr data prune` as the
  explicit maintenance path.
- Reset removes `max_age`, `max_age_days` and `enforcement`, restoring the
  defaults: 3 days and `at_write`. Reset must never encode `max_age_days: 0`.

#178 must add retention command tests for omitted/default vs explicit zero.
#184 must use the same validation and reset behavior in interactive init.

## LLM Effort Ceiling Ownership

The canonical ceiling path is `llm_runtimes.<name>.max_effort`, and
`profiles.<name>.llm_runtime` selects that runtime. The legacy
`profiles.<name>.llm.max_effort` path is compatibility/projection only, not the
canonical storage location. The map accepts `small`, `medium`, and `large`
tier keys with `low`, `medium`, or `high` ceiling values for all runtimes;
`claude_cli`, `codex_cli`, `openai_api`, and `pi_rpc` also accept `xhigh` and
`max`. `anthropic_api` supports through `high`. Effective extended-effort
support depends on the selected model and, for CLI adapters, the installed
CLI. Interactive and
non-interactive `cr init` must preserve an existing map, including when the
profile or selected LLM runtime is staged and saved; init does not edit or
remove it. Configure it by editing `config.yml` directly. Model-map JSON-row
parity and init editing for this field are out of scope.

At review time, reviewer floors apply only to reviewer resolution. Other
tier-resolved internal stages use their own stage tier, and default effort is
capped only after that final tier is resolved. Explicit `--selection-effort`
and `--reviewer-effort` values win after the cap. Exact model overrides bypass
model-map resolution. `--selection-model` and agent `model_id` remain uncapped;
`--reviewer-model` retains the effective reviewer-tier cap when effort is
inherited, including benchmark reviewer model overrides.

## Scripted Install Ownership

Scripted installs should remain readable. The intended shape is:

1. Run `cr --profile <name> init --non-interactive` for the profile's core
   non-secret config and any secrets intentionally supplied through stdin/env ingress.
2. Use `cr --profile <name> set-credential` for scripted, deferred, or post-init credential
   bundles.
3. Use `cr config route`, `cr config agent-source`, `cr config llm models`,
   and `cr config retention` for narrow idempotent
   mutations.

Credential storage is configured from the interactive main menu under
**Configure secrets storage**. Scripted credential writes must choose a
destination explicitly with
`cr --profile <name> set-credential --store <id> --name <name>`.
The root `--backend` flag remains runtime-only compatibility behavior and must
not become durable config.

#187 adds only the durable init flags assigned to it in the inventory table:
`--git-auth-mode`, `--disable-reviewer`, `--llm-reviewer-model-tier`,
and `--clear-llm-reviewer-model-tier`.
It must not add a nested multi-route grammar, model-map flags, literal secret
flags, or hidden YAML-in-a-flag structures.

## Runtime-only Flag Audit

The following flags are intentionally not durable init configuration.

| Command | Flags | Rationale |
|---------|-------|-----------|
| Global/root | `--version` | Process output only. |
| Global/root | `--backend` | Compatibility runtime credential backend selector. It cannot override explicit credential-store destinations and must not persist to config. |
| Global/root | `--profile` | Required by every command that uses an account or credential, including `cr init`, where it names the profile to create or replace. It is not itself a durable field. |
| `cr review` execution mode | `--dry-run`, `--no-post`, `--rerun`, `--retry-posts` | Per-run execution behavior, not profile policy. |
| `cr review` report identity diagnostic | `--identity-shadow`, `--identity-shadow-config` | Explicit default-off diagnostic opt-in and standalone config path. The YAML path is not stored by init or profiles and is read only with the boolean opt-in. |
| `cr review` and `cr preflight` output/audit | `--json`, `--include-decision-context` | Decision context requires `--json` and only adds report metadata. Neither flag belongs in init or profile configuration. |
| `cr review` PR/run targeting | `--review-base-sha`, `--review-head-sha`, `--session` | Per-run targeting or session reuse. |
| `cr review` local resources | `--agents-dir`, `--max-agents`, `--max-concurrency` | Per-run resource and test controls. Durable trusted sources use `agent_sources`. |
| `cr review` dry-run model overrides | `--selection-model`, `--selection-effort`, `--selection-prompt`, `--reviewer-model`, `--reviewer-model-tier`, `--reviewer-effort` | Dry-run override surface for experiments. Durable reviewer baseline is `llm.reviewer_model_tier`; durable tier-to-model mapping is `llm.model_map`. |
| `cr review` posting gates | `--fail-on`, `--allow-self-review`, `--allow-self-approve`, `--no-resolve-threads` | One-shot live review gates. Durable self-approval and thread policy are `review_policy.allow_self_approve` and `review_policy.resolve_threads`. |
| `cr review` run-data retention | `--keep-workbench` | Per-run override of durable `data.keep_workbench`. |
| `cr init` control | `--non-interactive`, `--replace-profile` | Command flow controls. They select scripted mode and replacement behavior but do not create durable config fields. |
| `cr init` secret ingress | `--git-token-stdin`, `--git-token-from-env`, `--reviewer-token-stdin`, `--reviewer-token-from-env`, `--llm-api-key-stdin`, `--llm-api-key-from-env`, `--overwrite` | Secret ingress and overwrite controls. They may be part of init interaction, but their values must never become config. |
| `cr set-credential` | `--store`, `--name`, `--key`, `--stdin`, `--from-env`, `--overwrite`, `--json` | Credential-store operation, not config schema. A credential that only other profiles declare, or that the config also reaches through another store id, is refused. |
| `cr config` read/output | `--json`, `--dry-run` where present | Presentation or preview-only behavior. |
| `cr config route` | `--host`, `--namespace`, `--repo` | Command arguments for route mutation. The durable result is `repository_profiles`. |
| `cr config llm models reset` | `--provider` | Safety guard for reset, not stored config. |
| `cr config clear` | `--all`, `--dry-run`, `--json` | Cleanup command behavior, not config. |
| `cr data prune` | `--dry-run`, `--older-than`, `--keep-last`, `--pr`, `--json` | Manual maintenance operation. Durable automatic retention uses `data.retention`. |
| `cr data purge` | `--dry-run`, `--yes`, `--json` | Manual destructive operation. |
| `cr data show` | `--json` | Presentation only. |
| `cr agents` | `--agents-dir`, `--json` | Per-run inspection inputs and output. Durable trusted sources use `agent_sources`. |
| `cr me` | `--all`, `--json` | Identity refresh/read behavior, not wizard configuration. |
| `cr invites` | `--owner`, `--repo`, `--dry-run`, `--json` | Per-run allowlist, filter, and preview controls for accepting the posting identity's repository invitations, not profile config. |
| `cr profiles` | `--force`, `--json` | Profile management controls. The profile is an argument, not a flag. |
| `cr sessions` | `--json` | Presentation only. |
| `cr benchmark` | `--candidate`, `--case`, `--results-dir`, `--cr-bin`, `--json` | Benchmark harness controls, outside init. |

## Follow-up Issue Ownership

- #176: init plan/apply architecture with no behavior change.
- #177: shared mutation helpers for profile rename, routes, agent sources,
  retention validation, and optional clear/reset behavior.
- #178: `cr config retention` command surface.
- #179: credential-location and key-spec planning.
- #180: non-secret core interactive wizard.
- #181: interactive secret ingress and safe keyring writes.
- #182: interactive `llm.model_map`.
- #183: interactive `agent_sources` and `review_policy`.
- #184: interactive global `data.retention` and secrets-storage settings.
- #185: interactive repository routes and host reconciliation.
- #186: scripted installer documentation.
- #187: maintainable non-interactive init parity flags.

## Independent Reasoning Effort Preferences

`llm_runtimes.<name>.effort_map` selects reasoning effort independently of
`model_map`. It uses the same tier keys and runtime effort validation as
`max_effort`. A configured preference replaces the agent/stage effort before
applying the ceiling; an explicit CLI effort override wins over both. Exact
model overrides with no tier retain the agent/stage effort.

```yaml
model_map:
  small: gpt-6-luna
  medium: gpt-6.1-sol
  large: gpt-6.1-sol
effort_map:
  small: max
  medium: low
  large: medium
```

Inspect with `cr --profile <name> config llm efforts list --json`, set an entry
with `cr --profile <name> config llm efforts set small max`, or remove it with
`cr --profile <name> config llm efforts unset small`. These commands edit the selected profile's
shared LLM runtime, so other profiles referencing it see the same changes.
Both interactive and non-interactive init preserve the map.

The first normal live `cr review` for a Codex CLI runtime automatically sets
small to `gpt-6-luna` / `max`, medium to `gpt-6.1-sol` / `low`, and large to
`gpt-6.1-sol` / `medium`. It removes the old effort ceilings, saves the original
config beside `config.yml` as `config.yml.before-review-defaults-v1`, and saves
`review_defaults_version: 1` on the shared runtime. A one-time stderr notice
reports the changes and the model/effort edit commands before runtime startup.
The notice stays off JSON stdout and is shown even with `--quiet`.

The version marker survives init, so later model pins, effort edits, unsets,
and ceilings are preserved. Other profiles using that runtime share the upgrade.
Dry-run/no-post, posting recovery, other commands, and non-Codex runtimes do not
trigger it. A backup or save failure stops before starting the review; the next
invocation can retry the upgrade.

Config saves serialize writes and reject stale loaded drafts with a retry message, so a concurrent edit cannot undo migration or be erased by it. The automatic migration reloads and retries when another config edit wins.
