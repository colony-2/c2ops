# `codex`

Go-backed Codex op with immutable object sessions and outbox artifacts.

The Nix packages include the native **Codex CLI 0.161.0** from our pinned
nixpkgs. Both entrypoints share one CLI store path and invoke it explicitly;
no pnpm or Node setup is needed. Local/Git manifests declare the prebuilt
`nix:github:colony-2/c2ops/published#codex` or `#skill-run` op package and invoke
it with qualified `nix run`; they require no Go toolchain. `C2OPS_CODEX_BIN` can explicitly override the binary for
fixtures or compatibility experiments; the package wrapper defaults it to the
native CLI's absolute path.

Checkpoint producers must use **Codex CLI 0.148.0 or later**; both entrypoints
enforce this minimum with no upper bound. See the
[compatibility results](./CLI_COMPATIBILITY.md).

**Breaking change:** resume with `session`, not `sessionId` or a
`codex-home-state` artifact. Read [the migration guide](./MIGRATION_OBJECT_SESSIONS.md)
for required runtime versions, recipe changes, and session forwarding.

For authentication failures or hangs, see [troubleshooting](./TROUBLESHOOTING.md). Both Codex
ops write live phase and activity records to `codex-progress.jsonl` in the
artifact outbox, with a copy on process stderr. Its `exec.config` record shows the
launch mode, proxy URL, credential source/presence, model override, and fallback
reason without recording keys. It is written before launch and retained on 401
failures; see [custom API diagnostics](./TROUBLESHOOTING.md#diagnose-a-custom-api-401).

## Selector

Configure the [`colony2` cache](../NIX_PACKAGES.md) before using a Nix selector.

Use this op from the repo root as:

```yaml
op: ./codex
```

Nix package selector:

```yaml
op: nix:github:colony-2/c2ops/published#codex
```

## What It Does

- Reads one JSON payload from stdin
- Runs a prebuilt Go executable from the Nix package, including through local/Git manifests; Go is not required on workers
- Returns a `codex.exec`-style result in the extension-op `{"output": ..., "objects": ...}` envelope

## Inputs

- `prompt`
- `instructions` (optional; new sessions only)
- `instructions_file`, `prompt_prefix_file` (optional artifact references; see below)
- `session` (optional `c2ops.codex.session/v1` reference)
- `model`
- `api` (optional external Responses API: `base_url`, `api_key`; legacy `api_key_env`)
- `env`
- `skills`, `skill_dirs` (optional skill sources)
- `output.schema` and `output.max_repair_attempts` (optional)
- `idle_timeout`
- `workdir_path`, `worktree_path`
- `artifact_inbox_path`, `artifact_outbox_path`

`idle_timeout` is an optional Go duration string; omitted or `"0"` disables the byte-idle watchdog. When explicitly set, no stdout/stderr activity for that duration terminates the Codex process group. Separately, `codex.exec` stops Codex after two minutes of reconnecting without meaningful progress or five minutes without startup progress. Normal tool execution is not a startup stall. There is no default run-duration limit, and caller cancellation and recipe deadlines still apply. `skill.run` keeps its existing timeout and retry behavior.

### Skill sources

The `codex` op discovers skills from the cell's `.agents/skills`, optional Git
skill refs in `skills`, and optional local roots in `skill_dirs`. Each root
contains skill subdirectories, for example `review/SKILL.md` and any supporting
files. With a c2j version that supports named recipe resources:

```yaml
resources:
  runtime: git+https://github.com/colony-2/recipes.git//runtime@main
sequence:
  - id: review
    op: nix:github:colony-2/c2ops/published#codex
    inputs:
      prompt: >-
        Review the changes. Look for guidance in
        {{ context.environment.op.workdir }}/resources/runtime and use relevant skills.
      skill_dirs:
        - '{{ context.environment.op.workdir }}/resources/runtime/skills'
```

The resource URL is illustrative. Recipes must publish the resource and wire its
own workflow; c2j stages it and Codex does not fetch it again. Use `published`
once the c2ops release containing `skill_dirs` is promoted, or pin that published
commit as `nix:github:colony-2/c2ops/<verified-commit-sha>#codex`.

Relative entries are resolved from the operation workdir, not from the cell
checkout. Absolute entries must also be below that workdir. Each explicitly
listed root must exist and be a directory. Blank paths, `..` components, and
paths that resolve outside the workdir are errors. Whitespace in a nonblank
path is preserved. A root symlink may resolve to another directory below the
workdir. The op selects immediate skill subdirectories with a regular
`SKILL.md`. Those directories cannot contain symlinks or special files: linking
the whole directory would expose those entries instead of skipping them.

The op links the selected skills into its private Codex home without copying
their contents or modifying the checkout or staged roots. The links point at
the staged files, so the source permissions apply; the links are not read-only
copies. Duplicate resolved roots are only used at their first occurrence.
Among those roots, the last one with a given skill directory name wins. Its
whole directory replaces that name from earlier local roots or cell/Git
sources, including nested manifests in a replaced cell directory. Unrelated
skills remain available. Explicitly listing the cell's
`.agents/skills` can select those skills over Git sources. Omitting `skill_dirs`
leaves the existing cell/Git copy and merge behavior unchanged. Skills are not
saved in the session checkpoint; supply the current invocation's roots again
on resume.

### Provider failures and retries

Only a runtime advertising timed EAGAIN v2 can park `codex.exec` after a temporary provider failure. The runtime schedules paced retries without holding a worker, honors a provider minimum when the CLI reports one, and may not restart Codex at or after the earlier of the enclosing deadline and six hours from the first safe retryable failure. The wrapper never switches providers or models.

- An early failure with no new work or possible tool effect can retry from the original inputs. If work was done, the wrapper requires a verified session export before retrying. It checks the committed marker and export on relaunch, then asks the same thread to continue without repeating completed work.
- If the route cannot retry, the wrapper fails with a code rather than sending an unsupported control response. A verified export on a route that retains failed-task artifacts appears under `codex-retry-checkpoint/`. It is for explicit recovery only, not a published session object. If the work cannot be verified, the wrapper fails rather than resuming an older session or replaying the original request.
- Terminal wrapper failures produce one short coded stderr summary and no task output. If verified metrics exist, stdout carries only the metrics envelope with `output: null`. Inspect `codex-error.json`, `stdout.jsonl`, `stderr.txt`, and `codex-progress.jsonl` on the failed task when those artifacts are available.

## Initial session instructions

Both `codex` and `skill-run` accept optional `instructions`:

```yaml
inputs:
  instructions: |
    Follow the repository's coding conventions.
    Explain any tests you could not run.
  prompt: Fix the failing tests.
```

The op passes these as Codex developer instructions only when starting a new
session. On continuations, the input is ignored, even if its value changes.
The existing conversation rollout supplies the original instructions. This also
applies to schema and artifact repair attempts. A recipe loop can therefore keep
one op definition with the same inputs and pass its previous `session` output
back on each iteration. No separate instruction field is added to checkpoint
metadata. The ordinary `prompt` remains the user message for each invocation.

## Reusable instructions and prompt context

`codex` accepts optional `instructions_file` and `prompt_prefix_file` artifact
references directly, without separate inbox bindings or path inputs:

```yaml
op: nix:github:colony-2/c2ops/published#codex
inputs:
  instructions_file: '${{ sequence.shared.artifacts["instructions.md"] }}'
  prompt_prefix_file: '${{ sequence.shared.artifacts["context.md"] }}'
  prompt: Fix the failing tests.
```

Omit either input when absent. Stored artifacts and external `file:`, `http:`
and `https:` references are supported. Raw paths, null and caller-built
`{ref, path}` objects are rejected. Same-named artifacts from different producers
retain their identities. Existing inline inputs need no migration. `skill-run`
does not expose these file inputs.

This requires c2j commit `0c59f7b976b3d00f64dc0482ad0fbf53998081b9` or a
compatible successor on every compiler/preparer and executing worker. Older
runtimes do not interpret `x-c2j-artifact-file`; upgrading this library's test
dependency alone does not upgrade deployed runtimes. The runtime stages a private
regular file and supplies its descriptor only to subprocess stdin. Codex reads it
during the invocation; callers never provide that descriptor themselves.

Stored references provide stable bytes across attempts. External references fetch
their current contents; local file URLs must be accessible on the executing worker.

Files must contain UTF-8 text without NUL bytes. Instruction text retains its
exact bytes and its developer role; nonblank inline `instructions` conflicts
with `instructions_file`. Blank instruction text adds no developer instruction.
File instructions apply only to new sessions. Supplied files must remain
available and valid on resumed invocations too; change instructions by starting
a new session.

The operation trims the task's surrounding whitespace and sends
`prefix + "\n\n" + task`. An empty prefix adds nothing; a whitespace-only prefix
is preserved. The task remains required and nonblank. Artifact text is literal:
expressions, Unicode, CRLF and trailing newlines are not transformed. Generated
execution-contract guidance wraps the combined request. Each recipe invocation,
including a resume, gets its current prefix once; internal schema repairs do
not repeat it.

Recorded operation inputs retain references, without embedding fetched bodies or
staging paths. Resolved text and paths are not added to checkpoint metadata, but
the existing Codex conversation and CLI logs can contain the delivered text.
The runtime cleans staging files after ordinary completion, failure and cooperative
cancellation; abrupt process or machine death can leave files behind.

## External API / CLIProxyAPI

Both `codex` and `skill-run` can send model requests to an external
[CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) server or another
Responses-compatible endpoint. Both manifests automatically bind their API
settings to these tenant values in JobDB:

- Config `codex_api_base_url`: the API root, such as `http://192.168.1.122:8317/v1`.
- Secret `codex_api_key`: the proxy's client API key.

```yaml
sequence:
  - id: code_task
    op: nix:github:colony-2/c2ops/published#codex
    inputs:
      prompt: Fix the failing tests in this repository.
```

No `api` input is needed. Keep your existing `model` input; the same defaults
apply to `skill-run`, including resumed sessions. See the
[complete example](examples/proxy-config.yaml).

This requires c2j's extension reference-default support, currently on `main`;
tests pin `v0.0.76-0.20261015024712-66010fb85af6`. c2j v0.0.75 and earlier do not
support these secret defaults. Invoke the op directly using its selector, as
above; the lower-level `extension_execution` form cannot prepare these defaults.

The manifests provide these default bindings:

```yaml
api:
  base_url: '${{ context.config.?codex_api_base_url.orValue(null) }}'
  api_key: '${{ context.secrets.?codex_api_key.orValue(null) }}'
```

To disable the bindings for one invocation and use the worker's normal Codex
setup without any settings lookup, set `api: null`. A partial `api` object
fills only missing fields from the manifest defaults. Explicit fields win;
for example, `api: {base_url: "https://other-proxy.example/v1"}` keeps the default
secret binding. To select another key, supply an explicit `api_key` secret
reference. If that reference is unavailable, c2j applies its fallback without
trying the default tenant key.

**The override activates only when both settings are available.** Missing config
resolves to null; a missing optional secret omits `api_key`. If either is absent,
the op retains its normal Codex provider and authentication setup, including
loading the worker's `CODEX_HOME` (or `$HOME/.codex`) files. Null or empty URL
config also retains that behavior. An empty secret is invalid; a settings-provider
outage or an unconfigured provider still fails the task rather than silently
changing providers. Use `api: null` on workers without a settings provider.

c2j resolves these references inside the consuming task. The manifest marks
`api_key` with `x-secret`; put a secret reference there, never a literal key.
The op passes the resolved key through the Codex child process environment,
not command arguments or generated configuration. The proxy holds subscription
credentials and handles their refresh; in external mode the worker needs neither
subscription `auth.json` nor Codex `config.toml`.

Codex appends `/responses` to `api.base_url`. HTTP and HTTPS are supported;
credentials, query strings, and fragments in the URL are rejected. The op sets
`wire_api="responses"`, disables OpenAI-specific authentication and WebSockets,
and uses Responses streaming over HTTP/SSE. No additional provider settings are
needed in the recipe.

For compatibility, `api_key_env` can name a nonempty worker environment variable
instead of using the tenant secret. An explicit `api_key_env` takes precedence
over `api_key`, including its default; the unused resolved key is not forwarded
to Codex. An explicitly named but missing environment variable is an error.
Prefer the default secret binding for new recipes.

With the override active, the op skips importing the worker's Codex authentication
and configuration files. The same settings apply to skill output repair. Each
invocation obtains its own settings; repeat any explicit overrides or `api: null`
when resuming a session. Workspace commands still execute inside the worker.

The regular `make -C codex test` suite checks c2j reference resolution against both
manifests and runs the packaged Codex CLI against local mock Responses servers.
It covers omitted and overridden API inputs, authentication, default behavior
when either setting is absent, tool execution, skill repair, and session resume.
CI runs this suite on both AMD64 and ARM64 without a subscription login or live
proxy.

## Sandbox

Sandboxing is controlled by the reserved extension-op `sandbox` recipe input. The Codex op itself invokes the Codex CLI directly and does not create an additional Shai/Docker sandbox.

## Recipe

```yaml
sequence:
  - id: code_task
    op: nix:github:colony-2/c2ops/published#codex
    inputs:
      prompt: Fix the failing tests in this repository.
      worktree_path: "{{ context.environment.op.worktree_path }}"
      artifact_outbox_path: "{{ context.environment.op.outbox }}"
```

## Outputs

The model returns its answer directly. The op no longer requests the old
`status` / `assistantSummary` / `pendingDependencies` JSON envelope from Codex.
The c2j process envelope (`output`, `objects`) and durable session references
remain part of the extension protocol.

| Field | Meaning |
| --- | --- |
| `response` | Final answer as a string without a schema, or the validated JSON value with a schema. Null if no answer is available or validation fails. |
| `usage` | Native cumulative session usage, including resumed turns, repair attempts, and any additional counters Codex emits. Do not sum snapshots for the same session. |
| `exit_code` | Last CLI process exit code; -1 for a signal or failure without an exit code, null if no process result is available. |
| `status`, `errorMessage` | Execution/validation result derived by the op, independent of the answer's contents. |
| `session`, `sessionId` | Durable checkpoint and diagnostic thread ID. Resume with `session`. |
| `skills_installed` | Resolved Git skill refs from `skills`; does not list local roots or cell skills. |
| `workflow` | Optional status-artifact interpretation, present only with explicit `status_contract.path`. |
| `output_schema_valid`, `output_schema_errors` | Local validation result when a response schema is supplied. |
| `output_repair_attempts`, `schema_mode` | Correction count and `native` or `prompt` enforcement mode. |

A completed turn means the CLI finished successfully; it does not establish that
the requested task was fulfilled. A tool command can fail and Codex can recover
within the same turn. Inspect item statuses and command exit codes in
`stdout.jsonl` for details.
Transient `error` events are retained but do not override a later successful turn.

**Migration:** use `response` for both plain-text and schema-validated answers.
`events`, `items`, `response_text`, and `terminal_event` are no longer inline
output fields in either `codex` or `skill-run`. Read the `stdout.jsonl` artifact
for the complete trace, including original final-answer text and invalid answers.
Item snapshots can be reconstructed from its `item.*` events, with IDs scoped
to each turn. The caller's response schema and `response` value are unchanged.

The generic op no longer outputs `incompleteReason`,
`incompleteCategory`, or `pendingDependencies`. If a recipe needs semantic task
status, request those fields in its own response schema with instructions defining
their meaning, or explicitly configure a status artifact and read `workflow`.

## Optional response schema

```yaml
op: nix:github:colony-2/c2ops/published#codex
inputs:
  prompt: Assess this repository and report a summary and whether tests passed.
  output:
    schema:
      type: object
      additionalProperties: false
      required: [summary, tests_passed]
      properties:
        summary: {type: string}
        tests_passed: {type: boolean}
    max_repair_attempts: 3
```

The exact schema is passed to `codex exec --output-schema`, including on resume.
The final answer must parse as exactly one JSON value and pass local JSON Schema
validation before it is exposed as `response`. Markdown fences and trailing JSON
are rejected. Without a schema (or with `schema: null`), no native output schema
is supplied and `response` is the final text string.

An invalid answer triggers up to three corrections after the initial attempt.
Set `max_repair_attempts: 0` to fail immediately, or another nonnegative integer
to change the limit. Corrections resume the same conversation with validation
feedback. An explicit provider rejection of native structured output before any
tool activity switches to schema instructions in the prompt and local validation;
this fallback also consumes a correction attempt. Authentication, process, and
other execution failures are not retried as schema repairs.

Exhaustion fails the op without publishing output or a successor session. It reports
`[codex_schema]` and retains the raw answer and event stream in the diagnostic artifacts.
Repair prompts ask Codex to correct only its answer;
a resumed model still has the same tool access as the original invocation.

## Execution events and questions

The pinned CLI emits agent messages, reasoning summaries, command executions
(including output, status, and exit code), file changes, MCP tool calls,
collaboration tool calls, web searches, todo/plan updates, and error items.
The complete native stream is retained as `stdout.jsonl` in the outbox,
including intermediate updates, unknown event fields/types, and every repair
attempt. It is not duplicated in the inline op result. `stderr.txt` and
`codex-progress.jsonl` remain separate diagnostic artifacts. These artifacts
are retained on execution and validation failures; failed-task artifact
upload/visibility depends on the c2j runner. Successful session objects are unchanged.

`usage` remains inline. It copies the terminal event's cumulative session
counters, which include prior resumed turns. Summing successive snapshots
would double-count tokens. Per-invocation usage would require subtracting the
incoming checkpoint's counters from the final counters; the op does not
currently expose that delta.

Codex CLI 0.161.0's `exec` mode rejects `request_user_input` and has no dedicated
question event. A question in an ordinary agent message remains answer text;
the op does not infer a `needs_user_input` state from punctuation. A recipe can
request an explicit question/status field in its own schema and resume with a
subsequent prompt. Interactive structured questions, approvals, and MCP
elicitation require an app-server integration, which this op does not implement.
See the official [exec stream](https://learn.chatgpt.com/docs/non-interactive-mode)
and [app-server requests](https://learn.chatgpt.com/docs/app-server) documentation.

## `run_skill`

This module also exposes a nested selector-backed op for running one requested
skill:

```yaml
op: nix:github:colony-2/c2ops/published#skill-run
```

`run_skill` uses the same Codex execution path as this op, but generates the
skill invocation prompt from structured inputs and validates the declared JSON
output artifact after Codex exits. Its required input is `skill`; `prompt` is
optional supplemental text.

Both selectors use the same object type. Every successful call, including a clean
`incomplete` return, produces a successor checkpoint. Omitting `session` starts a
new private session. Old session caches and inbox home-state directories are not
used. Git workspace state and user deliverables continue through c2j's existing
workspace/artifact channels.

`run_skill` also accepts `env` for invocation credentials and provider settings.
Output repair shares the invocation's private state and publishes only after
validation finishes. No successful checkpoint is returned for a failed op.

`run_skill` also returns `response` and execution metadata, with the full
execution trace in `stdout.jsonl`. Its legacy `assistantSummary` output is a compatibility alias for the
final answer, not a field the model must fill. Its existing artifact validation
and optional status-contract outputs remain available. `output.from: response`
selects the final answer for JSON validation (`assistantSummary` remains an
accepted source alias); with a schema, this also uses native schema enforcement
and the same response repair mechanism (configure `output.max_repair_attempts`).
Final-answer schemas always fail the op on exhaustion; artifact validation retains
its existing `output.validation.on_error` policy. Artifact output schemas constrain the
artifact, not the model's final summary.

### Tenant model and reasoning defaults

Both `codex` and `skill.run` resolve omitted `model` and
`reasoning_effort` inputs from tenant settings `codex_model` and
`codex_reasoning_effort`. These settings work with native Codex authentication
and with an external API. Neither setting requires an API URL or credential.

Each field resolves independently: an explicit string overrides its tenant
setting; explicit `null`, an empty string, or whitespace opts out for that
field. Values are trimmed. Missing, null, empty, or whitespace-only settings
leave the choice to native Codex configuration. Invalid types and configuration
lookup failures are errors. No universal model or effort is built in.

For example, with tenant settings `codex_model: gpt-5.3-codex` and
`codex_reasoning_effort: high`, these invocation inputs keep the tenant model
but request medium effort:

```yaml
prompt: Review this change.
reasoning_effort: medium
```

Add `model: null` to leave model selection to native Codex instead.
Direct stdin and Go callers supply these values themselves; the operation does
not query tenant settings. Go callers use `Options.ReasoningEffort`,
`ExecOpInput.ReasoningEffort`, or `SkillRunInput.ReasoningEffort`.

Every launch, including a resumed session and response or artifact repairs,
uses the current invocation's values. Tenant choices are not stored in session
metadata; a later invocation can resolve changed defaults. Effort is sent as a
quoted `model_reasoning_effort` CLI configuration override, and model as
`--model`. The CLI/provider validates supported effort levels and model
combinations.
