---
type: Reference
title: CLI, MCP Tools & Configuration Reference
description: Complete code-verified reference of Harness Router CLI commands, all 44 MCP tools, YAML/JSON state files, HTTP endpoints, and environment variables.
status: stable
tags: [reference, cli, mcp, configuration, api, environment]
generated:
  by: plugin-forge/0.4.0
  at: "2026-12-13T21:37:00Z"
stale_after: "2027-06-13T21:37:00Z"
---

# CLI, MCP Tools & Configuration Reference

This reference documents the exact CLI subcommands (`cmd/harness-router/`), 44 stdio MCP tools (`internal/mcp/`), HTTP loopback routes (`internal/ingress/`, `internal/ui/`), state files, and environment variables in this checkout.

## CLI Command Surface

### Daemon, Dashboard & Diagnostics

| Command | Description |
| --- | --- |
| `harness-router start [--dev-ui DIR] [--debug-payloads]` | Start or reuse the singleton loopback daemon and print runtime JSON. |
| `harness-router serve [--port-80] [--dev-ui DIR] [--debug-payloads]` | Run the daemon in the foreground (used by OS service managers). |
| `harness-router stop` | Gracefully stop the running daemon. |
| `harness-router status` | Print active runtime metadata (`url`, `port`, `build`, `pid`) as JSON. |
| `harness-router reload` | Reload `~/.harness-router/config.yaml` and `decision-setup.json` (fail-closed on error). |
| `harness-router ui [--print]` | Mint a workspace-scoped single-use dashboard ticket and open the browser (or print the ticket URL). |
| `harness-router logs` | Stream `~/.harness-router/daemon.log` to stdout. |
| `harness-router doctor [--json]` | Verify setup receipt, adapter health, running daemon status, and SHA-256 wrapper pin parity. |
| `harness-router service <install\|uninstall\|status> [--port-80] [--dry-run]` | Manage per-user LaunchAgent (macOS), systemd unit (Linux), or scheduled task (Windows). |
| `harness-router version [--json]` | Print release version (`0.3.1`) or detailed `buildinfo` JSON. |

### Decision Setup, Evaluation & Image Workers

| Command | Description |
| --- | --- |
| `harness-router setup` / `init` | Interactive System One setup or scripted flags: `--provider local\|subq\|systemone`, `--model ID`, `--id ALIAS`, `--local-url URL`, `--url URL`, `--key-env VAR`, or `--current`. |
| `harness-router test-route <prompt>` | Dry-run routing for `<prompt>` in the current workspace without invoking a generator. |
| `harness-router eval-router [--fixture FILE] [--decision-model ID]` | Run synthetic calibration or a workspace-local JSONL policy fixture without generating answers. |
| `harness-router enable-images [--model ming\|flux3]` | Register an installed local Apple Silicon MLX image worker and seed/update the global `image-generation` work type. |

### Headless Config, Rules & Harness Adapters

| Command | Description |
| --- | --- |
| `harness-router config <get\|preview\|apply\|try\|verify>` | JSON stdin/stdout policy inspection, draft preview, revision-checked save, prompt dry run, and live decision verification. |
| `harness-router rules <get\|schema\|preview\|apply\|reset>` | JSON stdin/stdout inspection, schema, selector preview, revision-checked save, and reset of ordered routing rules. |
| `harness-router mcp` | Run the stdio JSON-RPC MCP server bound to the current physical working directory (takes no arguments). |
| `harness-router detect [--all\|--json]` | Detect installed coding harnesses (with `--all` or `--json`, returns `harness list --json`). |
| `harness-router attach <name\|all>` / `detach <name>` | Install or remove reusable harness launchers (`claude-code`, `codex`, `pi`, or `copilot` in `tier_first`). |
| `harness-router run <name> -- [args...]` | Launch a harness with launch-scoped hooks (`provider_first`) or gateway configuration (`tier_first`). |
| `harness-router print-env <protocol>` | Print gateway base URL, auth, and context prefix variables for explicit `tier_first` clients. |
| `harness-router native-turn [--harness NAME]` | Evaluate one version-1 native turn JSON object on stdin and print `provider`, `local`, or `block`. |
| `harness-router install-skill [--dir PATH]` | Install a standalone portable skill bundle + pinned binary (default `~/.agents/skills/harness-router`). |

### Harness SPI agent invocation

| Command | Description |
| --- | --- |
| `harness-router spi-register [--force]` | Register this executable for `agent-invocation@0.1`. Check the JSON response for the descriptor path or a skipped registration. |
| `harness-router spi-provider [--contract agent-invocation@0.1]` | Serve SPI 0.2 requests on standard input and emit one JSON response per line. |

Successful setup attempts registration automatically. After upgrading an existing installation, register the new binary to refresh the executable path. The descriptor lives under `contracts/agent-invocation@0.1/providers/harness-router.json` in the SPI configuration directory. Set `HARNESS_SPI_HOME` to select that directory explicitly. When `HARNESS_ROUTER_HOME` is set without `HARNESS_SPI_HOME` or `XDG_CONFIG_HOME`, registration skips the global directory unless you pass `--force` or set `HARNESS_ROUTER_FORCE_SPI_REGISTER=1`.

Use `spi.ping` to check connectivity and `list-targets` with `includeUnavailable` to inspect readiness. Neither operation runs a turn. For a read-only turn, send `invoke-turn` with `readOnly` set to `true`, a ready target ID and a prompt. Check both the response envelope and the result for success. Keep the returned `sessionId` and `target` together for a follow-up in the same workspace and mode. Use `list-sessions` to inspect workspace sessions.

Send separate `invoke-turn` requests for distinct prompts. Use `fanout` for a single shared prompt and check each target’s result independently. The provider accepts up to eight distinct targets. It runs up to three at once unless you set `maxConcurrency`. The smaller of `timeoutMs` and the SPI deadline applies, with a five-minute ceiling. Each completed child keeps its own session ID. A requested model must match the target profile and the model the native harness reports. Use `claude`, `codex` and `gemini-neon` for the built-in Claude Code, Codex and Antigravity profiles. Restart an older router daemon after upgrading so it understands the new native session checks.

### Native Harnesses, Sessions, Fan-Out, Stats & Jobs

| Group | Subcommands | Key Options |
| --- | --- | --- |
| `harness` | `list`, `doctor`, `profiles`, `set-profile`, `reset-profile`, `install`, `login`, `ensure`, `operation`, `cancel` | `--target`, `--scope global\|workspace`, `--revision`, `--install-if-missing`, `--sign-in`, `--sso`, `--interactive`, `--key` |
| `session` | `start`, `list`, `get`, `send`, `attach`, `events`, `claim`, `release`, `approve`, `interrupt`, `stop`, `diff`, `retry` | `--mode read-only\|isolated`, `--interactive`, `--prompt`, `--prompt-stdin`, `--after`, `--wait-ms`, `--limit`, `--controller`, `--approval`, `--allow`, `--key` |
| `fanout` | `run`, `watch`, `events`, `results`, `retry`, `synthesize`, `share` | Repeatable `--target`, `--prompt` / `--prompt-stdin`, `--mode read-only\|isolated`, `--room`, `--key`, `--after`, `--wait-ms`, `--limit` |
| `stats` | `get` (default), `traces` | `--since`, `--until`, `--harness`, `--tier`, `--stage`, `--status`, `--after`, `--limit` |
| `jobs` | `list` (default), `get`, `cancel`, `retry` | `--id`, `--after`, `--limit`, `--key`, `--prompt` |

All five operational groups (`harness`, `session`, `fanout`, `stats`, `jobs`) also accept a single JSON object on stdin (up to `1 MiB`) when invoked without CLI flags.

#### Native token accounting

Use `harness-router session get <turn-id> --json` to inspect a completed turn.
Input includes cache reads and writes. Output includes thinking. The optional
`cache_read_tokens`, `cache_write_tokens` and `thinking_tokens` fields describe
parts of those totals. Add only `input_tokens` and `output_tokens` for the total.
Missing measurements are unknown.

Claude Code reports separate cache counters. Router computes per-turn changes
from cumulative Codex and Antigravity counters. When Antigravity omits usage,
Router can read new generation metadata from the matching local conversation
database in read-only mode. The change applies to newly recorded turns.

## MCP Server & Complete 44-Tool Catalog

`.mcp.json` embeds a Node.js launcher that verifies the cached binary's SHA-256 against the platform pin before executing `harness-router mcp` in the host's launch directory. The server supports MCP protocol versions `2025-11-25`, `2025-06-18`, `2025-03-26`, and `2024-11-05`, enforces strict JSON-schema input validation (rejecting unknown or duplicate keys and inputs over `1 MiB`), caps responses at `4 MiB`, and returns both compact text and `structuredContent`.

| Group | Count | MCP Tool Names | CLI Mapping |
| --- | ---: | --- | --- |
| **Config & Decision Policy** | 5 | `get_config`, `preview_changes`, `apply_changes`, `try_prompt`, `verify_decision_model` | `config get\|preview\|apply\|try\|verify` |
| **Routing Rules** | 5 | `get_rules`, `rule_schema`, `preview_rules`, `apply_rules`, `reset_rules` | `rules get\|schema\|preview\|apply\|reset` |
| **Harness Inventory & Profiles** | 10 | `harness_list`, `harness_doctor`, `harness_install`, `harness_login`, `harness_ensure`, `harness_operation`, `harness_cancel`, `harness_profiles`, `harness_set_profile`, `harness_reset_profile` | `harness <verb>` |
| **Native Sessions** | 12 | `session_start`, `session_list`, `session_get`, `session_send`, `session_events`, `session_diff`, `session_retry`, `session_claim`, `session_release`, `session_approve`, `session_interrupt`, `session_stop` | `session <verb>` |
| **Multi-Harness Fan-Out** | 6 | `fanout_run`, `fanout_events`, `fanout_results`, `fanout_retry`, `fanout_synthesize`, `fanout_share` | `fanout <verb>` |
| **Observability & Image Jobs** | 6 | `get_stats`, `get_traces`, `list_jobs`, `get_job`, `cancel_job`, `retry_job` | `stats get\|traces`, `jobs list\|get\|cancel\|retry` |

> **Total:** 44 tools (`internal/mcp/tools.go` + `internal/mcp/operations.go`). All write tools require revision tokens (for config/rules/profiles) or explicit user intent (for install, login, synthesis, and room sharing).

## State Directory & Configuration Files

State lives under `HARNESS_ROUTER_HOME` (default `~/.harness-router`):

| Path | Purpose |
| --- | --- |
| `config.yaml` | Global policy (`routing_mode`, `models`, `tiers`, `work_types`, `rules`, `decision_models`, `min_confidence`, `work_type_margin`, `decision_timeout_ms`, `private_paths`, `workspace_overrides`, `cache_stickiness_tokens`, `large_context_tokens`, `stickiness`, `port_80`, `jsonl_mirror`). |
| `decision-setup.json` | Local verification receipt proving this machine passed live approval/deferral probes for the active decision selection. |
| `.env` | Private environment file (must be mode `0600` on Unix) holding `HARNESS_ROUTER_TOKEN` and optional remote keys such as `SUBQ_API_KEY`. |
| `runtime.json` | Active singleton daemon address, port, PID, and build metadata. |
| `harness-profiles.json` | Global and exact-workspace native harness aliases (`codex`, `claude`, `gemini-neon`, `pi`, `copilot`, plus custom aliases up to 48 entries). |
| `agent-bus-share.json` | Optional global operator binding (`plugin_root`, `sha256`, optional `node`, optional `pass_slack_bot_token`) for `fanout share`. |
| `bin/<os>-<arch>/<sha256>/` | Checksum-verified native executables cached by `scripts/ensure-binary.sh` / `.ps1`. |
| `media/` | Sandboxed MLX virtual environments, verified checkpoints, and image job receipts. |
| `daemon.log`, `debug-payloads.jsonl` | Daemon runtime logs and opt-in capped (`64 KiB`) raw payload captures. |

### Key `config.yaml` Defaults (`internal/config/config.go`)

- `routing_mode`: `provider_first` (default when omitted; opt in to `tier_first` for multi-protocol gateway proxying).
- `decision_timeout_ms`: `1500` default (dashboard/MCP configurable up to `config.MaxDecisionTimeoutMS`).
- `min_confidence`: `0.65` default (`0.0`–`1.0`).
- `work_type_margin`: `0.05` default (`0.0`–`1.0` required lead between top two competing work types).
- `cache_stickiness_tokens`: `2048` · `large_context_tokens`: `16000` · `stickiness`: `session` (`session` | `turn`).

## HTTP Loopback Endpoints

| Route | Auth | Purpose |
| --- | --- | --- |
| `GET /health` | None (loopback + `Host` allowlist) | Signed singleton daemon health probe. |
| `POST /_router/native-turn` | Bearer token | Version-1 native prompt evaluation (`provider`, `local`, `block`). |
| `POST /_router/native-complete` | Bearer token | Host completion receipt recording (`Stop` / `StopFailure` / `Interrupt` hooks). |
| `POST /_router/operate` | Bearer token | Workspace-scoped `harness`, `session`, `fanout`, `stats`, and `jobs` operations. |
| `POST /_router/test-route` | Bearer token | Dry-run routing decision for a prompt and `cwd`. |
| `POST /_router/context` | Bearer token | Register a workspace directory and receive a `/h/<harness>/w/<id>/` prefix ID. |
| `POST /_router/ui/ticket` | Bearer token | Mint a 60-second single-use 64-hex ticket bound to an exact canonical `cwd`. |
| `POST /_router/reload`, `POST /_router/stop` | Bearer token | Fail-closed config reload and clean daemon shutdown. |
| `GET /v1/models`, `POST /v1/messages`, `POST /v1/messages/count_tokens`, `POST /v1/responses`, `POST /v1/chat/completions`, `POST /v1beta/models/<m>:generateContent\|streamGenerateContent` | Bearer token (`x-api-key`, `x-goog-api-key`, or `Authorization`) | Multi-protocol inference gateway routes (primarily used in `tier_first` mode). |
| `POST /_router/ui/exchange`, `GET /api/metrics`, `GET /api/events/stream`, `GET/POST /api/routing*`, `/api/work-types*`, `/api/decision-settings`, `/api/operations`, `/api/jobs*` | View-scoped `HttpOnly` `SameSite=Strict` cookie + `X-Harness-Router-View` | Exact-workspace dashboard APIs and live SSE trace stream. |

## Environment Variables

| Variable | Purpose |
| --- | --- |
| `HARNESS_ROUTER_HOME` | Override state directory (default `~/.harness-router`). |
| `HARNESS_ROUTER_TOKEN` | Admin/gateway bearer token (auto-generated into `~/.harness-router/.env` during setup if unset). |
| `SUBQ_API_KEY` | Bearer key for SubQ Snap 1.3 remote System One decisions. |
| `HARNESS_ROUTER_REPLAY_RETENTION` | Opt-in encrypted native session transcript retention duration (e.g. `1h`, max `24h`). |
| `HARNESS_ROUTER_DEV_UI` | Directory of live dashboard HTML/CSS/JS assets for hot reload (`start --dev-ui`). |
| `HARNESS_ROUTER_DEBUG_PAYLOADS` | Set to `1` to enable capped `64 KiB` raw payload capture to `debug-payloads.jsonl`. |
| `HARNESS_ROUTER_RELEASE_BASE_URL` | Override HTTPS mirror URL when bootstrapping thin release binaries via `ensure-binary.sh` / `.ps1`. |
| `GOMEMLIMIT` | Override the default `32 MiB` Go runtime memory limit. |

## Related Documentation

- [Harness Router Overview](../getting-started/overview.md) — First-run setup and System One quickstart.
- [Harness Integration & Local Services](../guides/harness-integration.md) — Plugin installation, wrappers, MLX image workers, and Port 80 services.
- [Native Sessions & Multi-Harness Fan-Out](../guides/native-sessions-and-fanout.md) — Session control, worktrees, synthesis, and Agent Bus room sharing.
- [Routing, Privacy & Gateway Architecture](../architecture/routing-and-privacy.md) — Internal request flow, privacy rules, and dashboard auth model.
- [Verification & Benchmarks](../architecture/verification.md) — Test commands and latency/memory budgets.
- [Harness Router Brand Kit](brand-kit.md) — Confluence logos, icon matrix, colors, and typography.
