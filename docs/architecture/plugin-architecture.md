---
type: Architecture
title: Plugin Architecture
description: Proposed locked kernel, sealed/extend/replace slot contracts, sandboxed third-party plugins, pluggable config stores, and schema-first SDKs.
status: draft
tags: [architecture, plugins, sdk, slots, security]
generated:
  by: plugin-forge/0.4.0
  at: "2026-12-13T22:08:00Z"
stale_after: "2027-06-13T22:08:00Z"
---

# Plugin architecture

Status: proposed RFC, 2026-12-08 (Phase 0—standalone `Helms-AI/harness-router` repository move, Go module rename, CI, and tag-driven 6-platform release workflow—landed in `v0.2.0`; Phases 1–8 remain proposed). For the **implemented `v0.2.0` runtime architecture**, see [Routing, Privacy & Gateway Architecture](routing-and-privacy.md).

This document is for maintainers of Harness Router. It describes how to turn the router into a small locked kernel with an SDK-based plugin system, how to make the configuration store replaceable, and how to move the router and its SDK into their own repository. Read it before starting any of the phases in [Build order](#build-order).

## Decisions

1. **One contract for every plugin.** Internal, private and third-party plugins use the same SDK. The tier decides loading, trust and failure behaviour, never the API.
2. **The kernel stays locked.** Sealed slots accept only internal contributions. The one replaceable kernel piece is configuration *storage* (`config.Backend`) and configuration *layers* (`config.Layer`). Decoding, validation, the setup receipt and the fail-closed reload stay sealed.
3. **Any plugin can declare its own slots.** Other plugins fill them through the kernel broker, so grants and privacy rules hold at every depth.
4. **Third-party code runs out of process.** JSON-RPC over stdio now, WASM later for pure functions. Go's `plugin` package is ruled out: the build is `CGO_ENABLED=0`, ships Windows targets and would need an exact toolchain match.
5. **The SDK is schema-first and published per language.** JSON Schema is the source of truth. Go, TypeScript and Python packages are generated from it and released separately.
6. **The router and the SDK move to `Helms-AI/harness-router`.** The marketplace keeps only the thin, checksum-pinned plugin wrapper.

## Today's seams and where they are hard-coded

| Seam | Today | Target slot |
|---|---|---|
| Harness adapters | `adapters/*.yaml`, overridable from `~/.harness-router/adapters`; native support fixed in `internal/adapters/native.go:supportsNative` | `kernel.adapter` |
| Privacy | `router.sensitive`, `private_paths`, `@private` | `kernel.privacy` |
| Intents | Regexes and `aliasName` in `internal/ingress/intent.go` | `kernel.intent`, `sessions.intent-alias` |
| Rules | `workRule` matches harness, path and literal phrase | `kernel.rules.matcher` |
| Decision voters | `protocol: systemone` models over HTTP | `kernel.decision.voter` |
| Generators and codecs | Protocol switch in `internal/egress/codec.go`; `execute` tests `d.Capability == "image.generate"` | `kernel.generate`, `gateway.codec` |
| Failover | Equal budget split in `ingress.execute` | `kernel.execution.policy` |
| Image workers | `init()` in `internal/config/worktype.go` | `images.worker` |
| Session drivers | `Kind` switch in `internal/sessions/process.go:nativeDriver.Open` | `sessions.driver` |
| Routing state | In-memory `Engine.sessions` map | `kernel.state` |
| Telemetry | `telemetry.Store` (SQLite plus optional JSONL) | `kernel.observe`, `kernel.observe.sink` |
| Operations and MCP tools | `operation.groups` map, `internal/mcp/operations.go` | `kernel.operation` |
| Dashboard | Fixed file allowlist in `ui.Handles` | `kernel.ui.panel` |
| Configuration storage | Direct reads of `config.yaml` in seven files plus `atomicChecked`; `main.go:watch` polls `os.Stat` | `kernel.config.backend`, `kernel.config.layer` |

## Tiers

The loader assigns the tier from how a plugin arrived. A manifest cannot claim a tier.

| | Internal | Private (first-party) | Third-party |
|---|---|---|---|
| Purpose | Required to run | Extends the core; the router runs without it | Anything else |
| Loading | Linked in; registered explicitly from `main` | Linked in behind a build tag, or a sidecar signed by the release key | Separate process only |
| Disable | No | Yes, in `config.yaml` | Off until installed and granted |
| Trust anchor | The binary pin in `vendor/checksums.json` | Release key (Ed25519) plus pin | SHA-256 pinned by the user |
| Capabilities | All | As declared in the signed manifest | Only what the user grants |
| On failure | Router reports unhealthy; ordinary turns go to the provider, private turns block | Feature turns off; routing continues | Quarantined after repeated failures |

### Proposed split of today's code

- **Kernel (not a plugin):** `config.Store` snapshot and validation, `service`, the `ingress` HTTP shell and auth, the decision pipeline, the telemetry store, the slot registry and broker, the `ui` shell, `buildinfo`.
- **Internal plugins:** native-turn protocol and provider handoff, the `systemone` decision client, privacy detectors, rules and work types, the local text codec, the Claude Code and Codex adapters, the file configuration backend.
- **Private plugins:** `images` (`media/`, image eligibility, jobs, `enable-images`), `native-sessions` (`sessions/`, `harnesses/`, intents, synthesis), `agent-bus-share`, `tier-first-gateway` (`/v1/*`, the Anthropic, Responses and Gemini codecs, `egress/stream.go`), the `pi` and `copilot` adapters, `debug-payloads`.

## Slots

Every slot has an owner, an openness and a minimum tier.

| Openness | Meaning |
|---|---|
| Sealed | Only the owner's tier can contribute. The contract is not in the public SDK. |
| Extend | Others can add contributions. They cannot replace or reorder the owner's. |
| Replace | Exactly one provider, chosen outside the policy. |

| Kernel slot | Openness | Notes |
|---|---|---|
| `kernel.pipeline`, `kernel.native-turn`, `kernel.setup-receipt`, `kernel.config.decode`, `kernel.execution.policy`, `kernel.state` | Sealed | Execution policy and state backends are configurable, not replaceable by outside code |
| `kernel.config.backend` | Replace | Selected only by the local bootstrap file |
| `kernel.config.layer` | Extend | Enforced-field rules apply |
| `kernel.privacy` | Extend | Results are combined with OR; a contributor can only escalate to private |
| `kernel.decision.voter`, `kernel.generate`, `kernel.intent`, `kernel.adapter`, `kernel.rules.matcher`, `kernel.augment`, `kernel.budget` | Extend | Outputs are validated; private turns are gated |
| `kernel.observe`, `kernel.observe.sink` | Extend | Asynchronous; redacted events only |
| `kernel.operation`, `kernel.ui.panel`, `kernel.secrets` | Extend | Namespaced as `<plugin-id>.*` |

The pipeline order is fixed by the kernel:

```
privacy → dispatch ticket → intents → rules → work-type eligibility → vote → execute → observe
```

Privacy always runs first. No plugin's eligibility filter runs before it.

### Contribution order

Order comes from configuration, with the internal tier first. A plugin cannot set its own priority. A tie is a load-time error.

## Enforcement

1. **Compile time.** Sealed contracts live in `internal/kernel/contracts`. Outside modules cannot import them. An import-boundary test in `packaging/` fails the build if code under `internal/plugins/private/` imports `internal/kernel`.
2. **Registration.** The registrar checks slot openness, minimum tier, caller tier and grants. This is the only gate for process plugins, which can send any slot name.
3. **Calls.** Every call goes through the kernel broker. Each call carries data labels such as `prompt`, `private` and `workspace-path`. The broker refuses to deliver a label the contributor has no grant for, applies the remaining deadline and size limits, and validates the reply against the contract schema.
4. **Locality is enforced, not declared.** A plugin that claims `locality: local` runs in an OS sandbox with the network denied: `sandbox-exec` on macOS, Landlock and seccomp on Linux, an AppContainer or Job object on Windows. Where the sandbox cannot be applied, the plugin counts as network. Private turns reach only internal plugins and sandbox-verified local plugins.
5. **Scoped host.** Each plugin gets a `Host` view with its grants: a configuration view, credentials limited to its `key_env`, a recorder, a workspace resolver and `Host.State()`, a private key-value store under its own directory (mode 0600, encrypted like the sessions ledger). It never receives a kernel pointer or a path into the router home.
6. **Limits and revocation.** Process plugins get memory and CPU limits and a restart budget. Every release ships a revocation list of pins and keys, checked at load.

## Nested slots

Any plugin can declare slots, namespaced by its ID:

```go
func (p images) Register(r sdk.Registrar) error {
    workers := r.DeclareSlot(sdk.SlotSpec[imagev1.Worker]{
        ID: "images.worker", Openness: sdk.Extend, MinTier: sdk.ThirdParty,
        Labels: []sdk.Label{sdk.Prompt},
    })
    r.Contribute(generatev1.Slot, generatev1.Generator{Capability: "image.generate", Run: p.run(workers)})
    r.Contribute(imagev1.WorkerSlot(workers), mingWorker{})
    return nil
}
```

Rules:

- A contribution runs with its own plugin's grants, never the owner's.
- An owner cannot open a slot wider than the kernel slot its data came from, and cannot pass a label it does not hold.
- Plugins never call each other directly. Calls go owner → broker → contributor, also across processes.
- Contributing to `X.slot` implies `requires: X`. Cycles are rejected. Nesting depth is capped at 4. A nested call gets the remainder of its caller's deadline.
- Disabling a plugin disables every contribution to its slots. `doctor` lists the affected plugins.

| Owner | Slot | Replaces |
|---|---|---|
| `images` | `images.worker` | `init()` in `config/worktype.go` |
| `native-sessions` | `sessions.driver`, `sessions.intent-alias` | `nativeDriver.Open` switch, `aliasName` |
| `config-layers` | `config.layer.source` | Hard-coded Git, HTTP and repository-file sources |
| `tier-first-gateway` | `gateway.codec` | Protocol switch in `egress/codec.go` |

## Configuration store

`config.Store` keeps the snapshot, strict decoding, private-path resolution, `Revision()`, the setup fingerprint and `revokeActiveSetup()`. Storage moves behind a backend:

```go
type Document struct {
    Raw      []byte // canonical YAML, decoded strictly by the kernel
    Revision string // opaque to the kernel
}

type Backend interface {
    ID() string
    Read(ctx context.Context, k Key) (Document, error)
    Write(ctx context.Context, k Key, raw []byte, expect string) (Document, error) // compare-and-swap
    Watch(ctx context.Context, keys ...Key) (<-chan Key, error)                   // nil means poll
    Capabilities() Caps                                                           // Writable, Watch, MultiKeyTx, Signed
}

type Tx interface {
    Raw() []byte
    Commit(ctx context.Context, raw []byte) error
    Close()
}
```

The file backend is today's code behind this interface: `EvalSymlinks`, `atomicChecked`, `unchanged()` and the setup lock. The direct reads of `config.yaml` in seven files (`config.go`, `routing.go`, `rule_editor.go`, `worktype_store.go`, `policy_edit.go`, `decision_policy.go` and `setup.go`) and `main.go:watch` go through it.

### What the backend holds

| Data | Location |
|---|---|
| Policy: models, tiers, rules, work types, workspace overrides, enabled plugins | Pluggable backend |
| Setup receipt (`decision-setup.json`) | Always local. It proves this machine verified this decision selection. |
| Secrets | A separate `kernel.secrets` seam. Policy holds only `key_env` references. |
| Harness profiles, adapter state, wrappers | Local |
| Telemetry, session ledger, jobs | Local runtime state |
| Backend selection and its pin | Local bootstrap file `~/.harness-router/store.yaml` or `HARNESS_ROUTER_CONFIG_STORE` |

Setup commits the policy through `Tx` first and writes the receipt second. If either step fails, routing stays locked.

### Layers

```
kernel defaults → org policy (read-only, signed) → user global → workspace (overrides or repository file)
```

- Merging reuses today's workspace override rules.
- An upper layer can enforce fields so lower layers can only tighten them: `private_paths` only grows, `min_confidence` has a floor, `decision_models` has an allowed list, network generators can be denied.
- Each scope has one writable source. Writes to a read-only layer fail with "managed by org policy".

### Remote stores

- Network generation targets join `setupFingerprint`. A remote change that adds one relocks routing until a local `verify`.
- Signed backends verify an Ed25519 signature before the kernel decodes.
- A local last-known-good copy (mode 0600) covers outages. `on_unavailable` is `last_known_good` (default, with a maximum age) or `block`. Today a read error stops routing, so this is new behaviour.

## Kernel type changes

- The SDK has its own versioned data types. The broker converts them from `ir.Request`, `router.Decision` and `telemetry.Event`, so kernel types can change freely.
- `Decision` and `telemetry.Event` get a namespaced `Extensions map[string]json.RawMessage`. Plugin-specific fields (`JobID`, `Native`, `ImageSize`, `WorkerReadiness`) move there.
- A capability registry replaces string checks such as `d.Capability == "image.generate"`.
- Plugin panels load from `/plugins/<id>/` on the same origin as web components. They are limited to `/api/plugins/<id>/*` and the workspace-bound session. The current CSP (`default-src 'none'`, no `frame-src`) stays.
- Lost routing state after a restart fails toward private, never open.
- Native turn protocol version 2 adds `augment`: continue in the provider with extra context. It is always denied on private turns.

## SDK

### Repository layout

The SDK lives in the router repository under `sdk/`:

```
harness-router/                         module github.com/Helms-AI/harness-router
  cmd/ internal/ adapters/ hooks/ skills/ scripts/ references/
  sdk/
    schema/          contracts as JSON Schema 2020-12, RPC methods as OpenRPC
    conformance/     language-neutral test vectors and fixtures
    examples/        one runnable plugin per contract and language
    tools/codegen/   schema → Go, TypeScript, Python types
    go/              module github.com/Helms-AI/harness-router/sdk/go
    typescript/      npm @ryanhelms/harness-router-sdk
    python/          PyPI harness-router-sdk
```

Generated types are committed. Each language writes its runtime by hand: the plugin interface, the `serve` loop, the broker client and `testkit`. Sealed contracts are never in `sdk/`.

```go
type Plugin interface {
    Manifest() sdk.Manifest
    Register(r sdk.Registrar) error
}

func main() { serve.Run(myPlugin{}) }
```

### Versions and releases

| Package | Tag | Registry |
|---|---|---|
| Schema | `sdk/schema/v0.1.0` | GitHub release |
| Go | `sdk/go/v0.1.0` | Go module proxy |
| TypeScript | `sdk/typescript/v0.1.0` | npm, with provenance |
| Python | `sdk/python/v0.1.0` | PyPI, trusted publishing |

- Minor versions move together: every SDK `0.1.x` implements schema `0.1`. Patches are independent.
- Contract versions (`decision/v1`) change only when the wire format changes. The router declares its supported range, and `initialize` negotiates the version. The kernel supports the current and previous contract version.
- Each release generates a compatibility matrix: router × SDK × contract versions.
- Release builds of the router require a tagged `sdk/go` version and vendor it. Local development uses `replace`. The Makefile sets `GOWORK := off`, so a workspace file affects only commands run by hand.

### Developer tools

| Tool | Purpose |
|---|---|
| `harness-router plugin new --contract <c> --lang go\|ts\|python` | Template with manifest, stub and tests |
| `testkit` (each language) | Fake host and broker; conformance suites such as `ConfigBackend`, `Voter`, `Slot` |
| `harness-router plugin conformance --contract <c> -- <command>` | Runs the shared vectors against any plugin process. Every language's CI uses it. |
| `harness-router plugin dev <dir>` | Hot reload into a development daemon |
| `plugin validate`, `pack`, `sign`, `install` | Schema and import-boundary checks, pinned archive with SBOM and provenance, signing, installation |

## Enhancements

- **Shadow mode.** Run a new voter, matcher or layer beside the live one and record both decisions. Act only on the live one. Required before any non-internal plugin reaches the hot path.
- **Evaluation sets per work type.** Plugins contribute sets; `plugin verify` and `eval-router` run them.
- **Staged rollout.** Enable a plugin for one workspace before enabling it globally.
- **Budgets.** `kernel.budget` uses token telemetry to stop routing to paid generators past a limit.
- **Typed event bus.** Versioned `config.changed`, `plugin.health`, `job.state` and `session.event`.
- **Tracing.** One span per plugin call. `doctor` shows which plugins use the most decision budget.

## Repository move

The plugin directory already supports a standalone source repository: see [Vendoring Harness Router](https://harness-router.helms.ai/docs/references/vendoring). Use the thin wrapper. Keep the pinned source submodule as an option for source builds only.

1. Split with history: `git subtree split --prefix=plugins/harness-router`, then push to `Helms-AI/harness-router`.
2. Rename the module from `github.com/Helms-AI/marketplace/plugins/harness-router` to `github.com/Helms-AI/harness-router` in `go.mod` and every import.
3. Release from the new repository with tags starting at `v0.2.0`. In thin-wrapper mode, `ensure-binary.sh` already accepts any `github.com/<owner>/<repo>/releases/download/<tag>` URL. Separately, its pinned-submodule source-build mode builds either a standalone repository or the `plugins/harness-router` subdirectory.
4. Replace `marketplace/plugins/harness-router` with the `make thin` output. `marketplace.json` keeps `source: ./plugins/harness-router`. Trim the Pi `package.json` `files` list.
5. Have the router release workflow open a marketplace pull request with the new wrapper. Until then, run `make thin` and commit by hand.
6. Keep the `harness-router-0.1.x` releases and assets in `Helms-AI/marketplace`. Existing installs pin them.
7. Update `README.md`, `AGENTS.md` and `vendoring.md`.

Visibility: while the repository is private, only accounts with access can use the SDK. Make it public before third-party plugins (phase 7).

## Build order

Each phase is one or more pull requests with no unplanned behaviour change. The existing race and acceptance tests define "unchanged".

| Phase | Work | Fixes or enables |
|---|---|---|
| 0 | Repository move and CI (`make test`, `make dist`, `check-release`) — **landed in `v0.2.0`** | Independent releases |
| 1 | SDK data types, `Extensions` fields, capability registry | Kernel types stop leaking |
| 2 | `config.Backend`, `Tx`, file backend; `Watch` replaces polling | Replaceable storage |
| 3 | Slot registry, broker, configuration-based ordering; latency budget and benchmark | Locking and nesting |
| 4 | `sdk/` schema, codegen, Go runtime, `testkit`, import-boundary test | Plugin development |
| 5 | Extract `images` with `images.worker`, `Host.State()` and its UI panel | First private plugin and first nested slot |
| 6 | Shadow mode and evaluation sets | Safe rollout |
| 7 | Process host: sandbox-enforced locality, limits, revocation; TypeScript and Python SDKs; public repository | Third-party plugins |
| 8 | Remaining private extractions, layers and remote stores, `kernel.rules.matcher`, `kernel.state`, sinks, native-turn version 2 | Full plugin surface |
| 8 | `agent-bus-share` trusts the agent-bus that the marketplace installed, checked against the runtime checksums that agent-bus publishes with each release, in place of the router's compiled-in hash | Agent-bus releases no longer need a router release |

## Risks

- **Hot-path latency.** Decisions have about 1.5 s (`decision_timeout_ms`). Set a broker budget before phase 3, for example under 1 ms per in-process call, and measure it with `make bench` and `scripts/measure-native-hook.py`.
- **Trust.** A pin proves which bytes run, not that they are safe. Network plugins see every ordinary prompt they handle.
- **Large refactors.** Phases 2, 3 and 5 touch `ingress/server.go`, `router/worktype.go` and the configuration editors. Keep each pull request free of behaviour changes.
- **Drift between repositories.** A wrapper can point at a release that is missing an asset. Add a marketplace check that downloads each pinned asset and verifies its digest.
- **Signing key.** Private-tier trust needs a release key that does not exist yet. Until it does, private sidecars are pinned like third-party plugins.

## Non-goals

- The router stays on loopback. A shared team gateway needs its own design.
- Nothing runs between the prompt hook and the kernel. The path `native-hook.sh` → pinned binary stays internal.
- No third-party Go code runs inside the router process.

See also [Routing, Privacy & Gateway Architecture](routing-and-privacy.md), [Verification & Benchmarks](verification.md), [Native Sessions & Multi-Harness Fan-Out](../guides/native-sessions-and-fanout.md), [CLI, MCP Tools & Configuration Reference](../reference/cli-and-mcp.md), and [Harness Router Overview](../getting-started/overview.md).
