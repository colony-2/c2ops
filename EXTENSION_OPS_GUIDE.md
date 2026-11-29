# Extension ops in c2ops

The current protocol is documented in [EXTENSION_OPS.md](./EXTENSION_OPS.md).
Use [NIX_PACKAGES.md](./NIX_PACKAGES.md) for this repository's packages, CI,
Cachix setup, and dependency updates. [Execution tools](./EXECUTION_TOOLS.md)
describes c2j's explicit dependency scopes and setup lifecycle.

## Calling a published op

Use the package reference directly in `op:`. These coordinates follow
`published`, which advances only after both Linux architectures pass tests,
finish uploading, and pass download-only installation checks:

```yaml
sequence:
  - id: evaluate
    op: nix:github:colony-2/c2ops/published#rule_gate
    inputs:
      rules:
        - id: ready
          type: assert
          value: true
          message: Ready to continue.
```

The attribute identifies the operation; the worker selects its native Linux
architecture. `skill.run` uses the attribute `skill-run`. Bare op names do not
identify packages. Do not wrap Nix selectors in `extension_execution`.

Local and Git manifest selectors are also supported:

```yaml
op: ./rule_gate
# or:
op: git+https://github.com/colony-2/c2ops.git//rule_gate@main
```

Go op manifests declare their published Nix package as a dependency and invoke
it with `nix run <reference> --`. c2j prepares that package before execution and
binds the qualified command to its retained executable. Neither these manifests
nor direct Nix selectors require Go on the worker. A local manifest selects the
published executable; build and select a local flake to test local Go changes.
Python source manifests may still use `uv run --script` for library setup.

## Timeouts

These ops do not declare default execution timeouts. Set a recipe node
`timeout` when a task needs a deadline. Codex's `idle_timeout`, Kimi and Jev's
`timeout_seconds`, and the GitHub Actions ops' `timeout` inputs are opt-in.
Caller cancellation and enclosing recipe/worker limits still apply, as do
limits imposed by external services and CLI/provider internals.

## Manifests and process boundary

`op.yaml` is the schema source. `make manifests` generates each `op.json`, replacing
the development command with `bin/<package>` and retaining the schemas, defaults,
environment, and non-Nix dependency declarations. CI checks for drift.
Each Nix derivation exposes this document as `passthru.c2j` and installs the same
JSON at `$out/share/c2j/op.json`.

The process receives one JSON input object on stdin and returns a JSON envelope
on stdout. Logs go to stderr. Both input and output schemas are required. The
Nix package directory is read-only; writable paths come from inputs such as
`context.environment.op.worktree_path`, `.workdir`, `.inbox`, and `.outbox`.
Schema defaults can supply these paths and explicit inputs override them.

Op runtime tools are bound in Nix wrappers. Codex and Kimi additionally declare
versioned `pnpm:` dependencies for their CLIs; c2j prepares those before the
execution timeout starts. Library dependencies belong in the package, because
`uv:` declarations install CLI applications rather than Python project libraries.

## Objects and artifacts

Object-capable runtimes accept an `objects` map in the stdout envelope and
`$object` markers in `output`. Annotated inputs receive hydrated descriptors;
c2j supplies `C2J_OBJECT_OUTBOX` for exported state. See the
[object protocol](./GUIDE-Op-Object-Checkpoints.md) and
[Codex migration guide](./codex/MIGRATION_OBJECT_SESSIONS.md).

Extensions own their versioned contracts, such as `c2ops.codex.session/v1`,
using `x-c2j-object-type` annotations. The op validates its own metadata and
files; c2j validates references and handles storage and hydration. Treat incoming
object `ref` values as opaque JSON.

For execution issues with older c2j versions, see
[Codex troubleshooting](./codex/TROUBLESHOOTING.md). Those historical runtime
limitations are not the current Nix package contract.
## Extension task metrics

On a c2j runtime with extension metrics support, use `context.metrics.series`
or `sequence.<id>.metrics.series` in recipes, or inspect a job with
`c2j job metrics JOB --name llm_tokens_total --json`. Missing series mean no
verified measurement, not zero. Metrics are separate from op outputs.

`codex` and `skill.run` report verified task-local token deltas for Codex CLI
`0.161.0` and keep cumulative usage in their business output. They omit the
first launch from an imported session, then meter subsequent launches when
the same private session supplies a verified baseline. Cached input and
reasoning output are breakdowns, not additional tokens to add to input and
output. These ops also count started repairs, executed validation checks, and
native command completions. Cache writes, file changes, MCP calls, collaboration
calls, and web searches are not metered until their pinned-runtime behavior is
verified. `litellm` meters only explicit upstream input and output counts on its
verified `1.102.1` OpenAI SDK Chat Completions path; counts estimated by other
adapters do not enter the metrics. Both producers limit metric model labels to
recognized model IDs; unrecognized values fall back to a recognized configured
model or `unknown` without changing the business output.

`rule_gate` counts evaluated rules by type and outcome. `go.build` counts
attempted targets and samples finalized binary sizes. `release.pack` samples
finalized archive sizes. `opentofu-up` counts plan, apply, and emergency
recovery separately. Size distributions use the same inclusive byte bounds
on every worker: 1, 4, 16, 64, and 128 MiB, plus an overflow bucket.
