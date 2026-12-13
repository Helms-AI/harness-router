---
type: Overview
title: Harness Router Overview
description: Single-process loopback Go router for workspace model routing, System One decision scoring, native session supervision, multi-harness fan-out, and local Apple Silicon image generation.
status: stable
tags: [overview, harness-router, routing, systemone, sessions, fanout, mcp]
generated:
  by: plugin-forge/0.4.0
  at: "2026-12-13T22:08:00Z"
stale_after: "2027-06-13T22:08:00Z"
---

# Harness Router Overview

**Harness Router** (`v0.2.0`, module `github.com/Helms-AI/harness-router`) runs as a single, CGO-free loopback Go process (`GOMEMLIMIT=32 MiB` by default). In its default `provider_first` mode, ordinary turns stay inside your calling harness (Claude Code, Codex CLI, or Pi) with its existing provider, model, and login. When an enabled explicit rule or dynamic work type qualifies—and a verified System One decision model confirms the fit—Harness Router offloads eligible standalone tasks to local text models or sandboxed Apple Silicon MLX image workers.

Beyond prompt-level routing, Harness Router acts as a local **workspace control plane** exposing **44 typed MCP tools** over stdio (`harness-router mcp`) and matching JSON CLI commands to manage routing policy, supervise reconnectable Claude Code, Codex, and Antigravity (`gemini-neon`) sessions, run parallel multi-harness fan-outs, inspect SQLite telemetry, and manage local image jobs.

## Core Capabilities

| Capability | How it works | Deep Dive |
| --- | --- | --- |
| **Provider-first prompt routing** | Native `UserPromptSubmit` hooks (Claude Code, Codex CLI) and Pi's input extension call `harness-router native-hook` / `POST /_router/native-turn`; ordinary work passes through untouched (`provider`), approved standalone tasks execute locally (`local`), and unapproved private prompts fail closed (`block`). | [Routing, Privacy & Gateway Architecture](../architecture/routing-and-privacy.md) |
| **System One decision scoring** | Ordered decision models (local Ollama **Tev1 4B** / **0.8B**, remote **SubQ Snap 1.3**, or custom System One HTTPS/loopback services) evaluate work types and candidate preferences via `POST /v1/systemone` binary `noul` probabilities against `min_confidence` and `work_type_margin` (default `0.05`). | [Routing, Privacy & Gateway Architecture](../architecture/routing-and-privacy.md) |
| **Native sessions & fan-out** | Supervises `claude` (`claude-stream-json`), `codex` (`codex-app-server`), and `gemini-neon` (`antigravity-acp`, OS-sandboxed via `sandbox-exec`/`bwrap`) in `read-only` or `isolated` git worktrees, with diffing, synthesis, and Agent Bus room sharing. | [Native Sessions & Multi-Harness Fan-Out](../guides/native-sessions-and-fanout.md) |
| **44-tool stdio MCP server** | Embedded checksum-verifying launcher in `.mcp.json` binds `harness-router mcp` to the host's physical launch directory for revision-checked config/rule edits, harness readiness, sessions, fan-out, stats, and jobs. | [CLI, MCP Tools & Configuration Reference](../reference/cli-and-mcp.md) |
| **Local Apple Silicon image workers** | Sandboxed MLX workers (`mlx/ming` and `mlx/flux3-klein`) render 1024 × 1024 and 2048 × 2048 PNGs directly into the submitting workspace with shareable 24-hour signed receipts and worker fallback chains. | [Harness Integration & Local Services](../guides/harness-integration.md) |
| **Workspace-scoped live dashboard** | `harness-router ui` issues a 60-second single-use ticket bound to your exact canonical CWD for live SSE traces, decision verification, rule/work-type editing, prompt dry runs, session monitoring, and image job views. | [Routing, Privacy & Gateway Architecture](../architecture/routing-and-privacy.md) |

## Quickstart

### 1. Bootstrap the checksum-verified binary

Marketplace installs and thin release archives verify and cache the native binary under `~/.harness-router/bin/<target>/<sha256>/` (or `HARNESS_ROUTER_HOME`). Because `Helms-AI/harness-router` may be private, sign in with `gh auth login` first when downloading thin releases, or build from source with `make build`.

```sh
# macOS / Linux (from plugin directory)
router="$(./scripts/ensure-binary.sh)"

# Windows PowerShell
$router = & .\scripts\ensure-binary.ps1
```

### 2. Verify a System One decision model

Routing remains locked (returning HTTP 412 for inference and native turns) until a live approval-and-deferral verification probe writes `decision-setup.json`:

```sh
# Recommended local decision model (Ollama 0.35+ on loopback; required for private prompts)
ollama pull tev1:4b
"$router" setup --provider local --model tev1:4b

# Lower-memory local alternative
ollama pull tev1:0.8b
"$router" setup --provider local --model tev1:0.8b

# Remote SubQ Snap 1.3 (supply SUBQ_API_KEY in ~/.harness-router/.env mode 0600 or env)
"$router" setup --provider subq --model subq-snap-1.3
```

You can also complete setup interactively with `"$router" setup` or in the browser by running `"$router" ui` and opening **Work types → Decision settings**.

### 3. Start the daemon, test routing, and open the dashboard

```sh
"$router" start
"$router" detect
"$router" test-route "Compare two approaches to database locking."
"$router" ui
```

### 4. Run a multi-harness fan-out

```sh
"$router" harness list
printf '%s' 'Review the error handling. Include one concrete example.' |
  "$router" fanout run --target claude --target codex --target gemini-neon --prompt-stdin
"$router" fanout watch <group-id>
"$router" fanout results <group-id>
```

## Documentation Map

- **Guides:**
  - [Harness Integration & Local Services](../guides/harness-integration.md) — Connecting Claude Code, Codex CLI, Pi, Copilot CLI, Antigravity, local MLX image workers, and OS services / Port 80.
  - [Native Sessions & Multi-Harness Fan-Out](../guides/native-sessions-and-fanout.md) — Harness profiles, OS sandboxing, `read-only` vs `isolated` worktrees, interactive attach, synthesis, and Agent Bus status sharing.
- **Architecture & Verification:**
  - [Routing, Privacy & Gateway Architecture](../architecture/routing-and-privacy.md) — Implemented v0.2.0 runtime architecture, privacy guarantees, System One voting, legacy `tier_first` gateway, and dashboard security.
  - [Plugin Architecture (RFC)](../architecture/plugin-architecture.md) — Proposed locked kernel, three-tier plugin slots, replaceable config stores, and multi-language SDK roadmap (Phase 0 landed in v0.2.0).
  - [Verification & Benchmarks](../architecture/verification.md) — Release test suites, Stage A / SSE / cold-start / MLX measurements, and reproduction commands.
- **Reference & Read-Only Runtime Mounts:**
  - [CLI, MCP Tools & Configuration Reference](../reference/cli-and-mcp.md) — All CLI commands, all 44 MCP tools, config schemas, HTTP routes, and environment variables.
  - [Harness Router Brand Kit](../reference/brand-kit.md) — Confluence logo marks, icon matrix, sRGB color tokens, and variable typography.
  - **Plugin References** (mounted read-only from `references/`): `decision-models.md`, `local-images.md`, `mcp-configuration.md`, `native-turn.md`, `port-80.md`, and `vendoring.md`.
  - **Skills & Commands** (mounted read-only from `skills/`): `skills/harness-router/SKILL.md` for guided setup, calibration, and session workflows.
