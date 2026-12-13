---
type: Guide
title: Harness Integration & Local Services
description: Connecting Claude Code, Codex CLI, Pi, Copilot CLI, Antigravity, local Apple Silicon MLX image workers, and Port 80 OS services to Harness Router.
status: stable
tags: [guide, harnesses, hooks, adapters, images, mlx, service, port-80]
generated:
  by: plugin-forge/0.4.0
  at: "2026-12-13T22:08:00Z"
stale_after: "2027-06-13T22:08:00Z"
---

# Harness Integration & Local Services

Harness Router integrates with coding harnesses in two ways: **native prompt interception** (the default `provider_first` mode, which leaves provider auth, model selection, tools, and history with the calling harness) and **authenticated gateway proxying** (the opt-in `tier_first` mode). Before connecting a harness, complete decision-model verification as outlined in [Harness Router Overview](../getting-started/overview.md).

## Harness Support Matrix

| Harness | Native Hook (`provider_first`) | Wrapper (`run` / `attach`) | MCP Server | Managed Session Target | Notes |
| --- | --- | --- | --- | --- | --- |
| **Claude Code** | `UserPromptSubmit` (`onFailure: "block"`, 90s) + `Stop`/`StopFailure` (3s) | Supported (`claude-code`) | `.mcp.json` (44 tools) | `claude` (`claude-stream-json`) | Rejects conflicting `--file`, `--bare`, `--safe-mode`, `--settings`, `--remote`, `--teleport`, or `CLAUDE_CODE_SIMPLE=1` in wrapper launches. |
| **Codex CLI** | `UserPromptSubmit` (90s) + `Stop`/`Interrupt` (3s) | Supported (`codex`) | `.mcp.json` (44 tools) | `codex` (`codex-app-server`) | Wrapper queries `codex app-server` `hooks/list` to confirm the hook is trusted; `codex exec --json` omits blocked-turn text (use `native-turn`). |
| **Pi** | `adapters/pi-native.mjs` input extension | Supported (`pi`) | Via CLI / package | Profiled (`pi`) | Reports pasted image attachments via `has_attachments: true` without sending image bytes. |
| **Copilot CLI** | Not supported natively | `tier_first` only (`copilot`) | Via CLI | Profiled (`copilot`) | Command hooks cannot display a replacement answer; use `harness-router native-turn --harness copilot` or explicit `routing_mode: tier_first`. |
| **Antigravity / Agent Skills** | Via `native-turn` or standalone skill | Standalone skill via `install-skill` | Stdio `harness-router mcp` | `gemini-neon` (`antigravity-acp`, `agy`) | `harness-router install-skill` packages a portable skill and pinned binary in `~/.agents/skills/harness-router`. |

## Installing the Plugin by Harness

### Claude Code

1. Add the marketplace and install the plugin:
   ```text
   /plugin marketplace add Helms-AI/marketplace
   /plugin install harness-router@ryanhelms
   ```
   (For local development, pass `claude --plugin-dir /path/to/harness-router`.)
2. Run `./scripts/ensure-binary.sh` (Windows: `.\scripts\ensure-binary.ps1`) once inside the installed plugin directory to verify and cache the native executable against `vendor/checksums.json`. Ensure Node.js is on `PATH` for the checksum-verifying `.mcp.json` launcher and packaged hooks.
3. Open a session in your project and run `/mcp` to verify the 44 tools from `harness-router`.

### OpenAI Codex CLI

1. Register the marketplace and add the plugin:
   ```sh
   codex plugin marketplace add Helms-AI/marketplace
   codex plugin add harness-router@ryanhelms
   ```
2. Bootstrap the binary once via `./scripts/ensure-binary.sh` (or `ensure-binary.ps1`).
3. Review and trust the plugin's `UserPromptSubmit` hook in `/hooks`. When launching via `harness-router run codex`, the router validates trust via `codex app-server` `hooks/list`; if untrusted, it prints the exact `codex -c …` review command so you can trust it in `/hooks` before submitting prompts.

### Pi

Install the repository directly as a local Pi package (`package.json` exposes `pi.skills` and `pi.extensions: ["./adapters/pi-native.mjs"]`):

```sh
pi install /absolute/path/to/harness-router
```

Because Pi's extension observes pasted media, it sets `has_attachments: true` on `native-turn` calls without transmitting image bytes. Prefer Pi or an attachment-aware `native-turn` caller when handling private media, since Claude Code and Codex prompt hooks receive text only.

### Standalone Agent Skills (Antigravity & Other Hosts)

Any agent supporting the Agent Skills specification can install a self-contained skill bundle with its own `SKILL.md`, scripts, references, and SHA-256-pinned executable:

```sh
"$router" install-skill                       # defaults to ~/.agents/skills/harness-router
"$router" install-skill --dir /custom/skills  # custom parent directory
```

## Wrappers, `attach`, and `native-turn`

- **Launch-scoped wrapper:** `harness-router run claude-code -- [args...]`, `harness-router run codex -- [args...]`, or `harness-router run pi -- [args...]`.
- **Reusable launcher:** `harness-router attach <name|all>` installs a reusable wrapper; `harness-router detach <name>` removes it. Re-run `attach` after upgrading the router binary.
- **Custom / headless integrations (`native-turn`):** Pipe a version-1 JSON object (`schema_version`, `harness`, `cwd`, `prompt`, optional `has_attachments`, optional `request_id`) to `harness-router native-turn --harness <slug>` or `POST /_router/native-turn` with `Authorization: Bearer $HARNESS_ROUTER_TOKEN`. Inspect the returned `action` (`provider`, `local`, or `block`); for accepted image jobs, `action` is `local` and includes `job_id` and `job_url`. See [Routing, Privacy & Gateway Architecture](../architecture/routing-and-privacy.md) and the read-only mounted `references/native-turn.md`.
- **Legacy `tier_first` gateway:** Set `routing_mode: tier_first` in `~/.harness-router/config.yaml`, then use `attach`, `run`, or `harness-router print-env <protocol> --harness <slug> --cwd <path>` to export base URL, auth token, and virtual `auto` model selection.

## Local Apple Silicon Image Generation

On Apple Silicon macOS (native arm64 Python 3.14), Harness Router supports two sandboxed local MLX image workers:

- **`mlx/ming`** (MIT-licensed `Ming-Image-0.2-Design-MLX`, ~35 GB free disk, 32 GB unified memory for 1024 × 1024, 48 GB recommended for 2048 × 2048).
- **`mlx/flux3-klein`** (8-bit `FLUX-3-Image-Klein-MLX-8bit`, ~10 GB checkpoint; noncommercial license with limited commercial-output exception).

Install a worker from the plugin or installed skill directory, register it globally, and reload the daemon:

```sh
# Install Ming (default) or FLUX 3 Image Klein
python3.14 scripts/install-ming.py
"$router" enable-images
"$router" reload

# Or install and select FLUX 3 Image Klein
python3.14 scripts/install-flux3.py
"$router" enable-images --model flux3
"$router" reload
```

Each worker runs inside a macOS sandbox denying network access and reads of unrelated user files while keeping one pipeline warm for up to 45 seconds of idle time. Accepted prompts enqueue up to 1 active + 3 waiting jobs (5-minute render timeout, 15 minutes for FLUX 2048 × 2048), write a private `harness-image-<job-id>.png` directly into the submitting workspace, and return a 24-hour signed receipt URL viewable in **Image jobs** inside `harness-router ui`. Worker fallback chains retry failed renders across multiple configured image workers before publication.

## Auto-Start Services & Port 80

For background startup without running `harness-router start` manually:

```sh
"$router" service install               # register OS service on loopback
"$router" service install --port-80     # request short http://harness-router.localhost URL
"$router" service status                # inspect registration and active URL
"$router" service uninstall             # remove OS service registration
```

Platform backends in `internal/service/`:
- **macOS:** Per-user LaunchAgent requesting `127.0.0.1:80` via launchd sockets (falls back to an ephemeral loopback port if privileged bind is unavailable).
- **Linux:** User systemd unit with socket activation; standalone binaries can alternatively use `sudo setcap 'cap_net_bind_service=+ep' /path/to/harness-router`.
- **Windows:** Per-user scheduled task (falls back to a free loopback port if HTTP.sys or IIS holds port 80).

Because OS service managers do not inherit interactive shell exports, keep credentials such as `SUBQ_API_KEY` and `HARNESS_ROUTER_TOKEN` inside `~/.harness-router/.env` (mode `0600` on Unix) and run `harness-router doctor` after installation.

## Related Documentation

- [Harness Router Overview](../getting-started/overview.md) — First-run setup and System One presets.
- [Native Sessions & Multi-Harness Fan-Out](native-sessions-and-fanout.md) — Driving Claude, Codex, and Antigravity sessions and parallel fan-outs.
- [Routing, Privacy & Gateway Architecture](../architecture/routing-and-privacy.md) — How native hooks, System One voting, and privacy boundaries work internally.
- [CLI, MCP Tools & Configuration Reference](../reference/cli-and-mcp.md) — Exact flags, 44 MCP tools, and environment variables.
- [Verification & Benchmarks](../architecture/verification.md) — Real-hardware MLX timings and native hook verification results.
