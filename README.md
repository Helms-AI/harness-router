# Harness Router

**Documentation:** [harness-router.helms.ai/docs](https://harness-router.helms.ai/docs) · [Knowledge Graph](https://harness-router.helms.ai/docs/graph) · [`/llms.txt`](https://harness-router.helms.ai/llms.txt)

Harness Router keeps ordinary requests in the calling harness, using its existing provider, selected model and login. A native prompt hook can intercept a standalone task for a local model when an enabled rule matches and a decision model confirms the work fits. The router runs as a single process on loopback.

From this directory on macOS or Linux:

```sh
router="$(./scripts/ensure-binary.sh)"
"$router" setup
"$router" start
"$router" detect
"$router" test-route "Compare two approaches to database locking."
"$router" ui
```

The marketplace installation and thin archive download the native binary from the pinned GitHub release. Sign in to GitHub CLI with an account that can read `Helms-AI/harness-router`. The bundled archive also works offline.

For development from source, run `make build` in this directory and set `router="$PWD/bin/harness-router"` to use the CLI that matches the checkout.

You can also complete setup from the dashboard. Run `"$router" ui` and open **Work types → Decision settings**. Choose a decision model, set the minimum confidence and timeout, then select **Verify & apply**. You can order additional models as fallbacks. The verified selection takes effect globally, including in workspaces with their own routing rules. On a fresh install, the dashboard opens directly to setup and routing stays locked until verification succeeds.

For local decisions, run Ollama 0.35 or later on loopback with **Tev1 4B** installed. Choose **Tev1 0.8B** on a machine with less memory. For remote decisions, choose **SubQ Snap 1.3** and enter its API key in the dashboard, or supply `SUBQ_API_KEY` to the CLI and daemon. Private prompts require a verified local decision model. [Ollama Tev1 models](https://ollama.com/library/tev1) · [SubQ model catalog](https://docs.subq.ai/using-the-api/models/)

Pick one setup command for your environment.

```sh
"$router" setup --provider local --model tev1:4b
"$router" setup --provider local --model tev1:0.8b
"$router" setup --provider subq --model subq-snap-1.3
```

For local setup, download the selected weights with `ollama pull tev1:4b` or `ollama pull tev1:0.8b`. Use `--local-url http://127.0.0.1:PORT` when the direct Ollama listener uses another port. For CLI setup with SubQ, place `SUBQ_API_KEY` in the router’s private `.env` file, mode 0600 on Unix, or supply it to the environment of both processes. Restart the service when its environment changes.

The same rule works with any compatible decision model. For another installed Ollama decision model, supply its tag to `setup --provider local --model`. For another hosted implementation, use its HTTPS base URL and its model ID, for example `"$router" setup --provider systemone --model my-decision-model --url https://decisions.example/v1 --key-env MY_DECISION_KEY`. Omit `--key-env` when the endpoint requires no credential. To switch back to an existing entry, run `"$router" setup --id <alias>`. Selecting a replacement reruns the probes and preserves existing rules.

A fresh provider-first setup can hand ordinary work to your native harness immediately. To produce local answers, register a separate generation model in `models` and point a work rule at it or at a populated local tier. Tev1 and Snap score eligible work types and candidate preferences through the same `POST /v1/systemone` interface. The router compares their probabilities with `min_confidence`.

When upgrading a provider-first configuration that used Qwen chat or SubQ Savant for decisions, rerun setup with one of the System One selections above. The old setup receipt cannot enable this decision interface. Use `setup --current` to verify an existing System One selection. [Model setup and migration](references/decision-models.md)

On Windows, resolve the executable with `$router = & .\scripts\ensure-binary.ps1` and invoke it with `& $router`. State lives under `~/.harness-router`; `HARNESS_ROUTER_HOME` selects a different state directory.

Install the Claude Code or Codex marketplace plugin as `harness-router@ryanhelms`, load this directory with `claude --plugin-dir`, or install it as a local Pi package with `pi install /absolute/path/to/harness-router`. Agents supporting the Agent Skills format can use `skills/harness-router/SKILL.md` or run `install-skill`.

Read the [setup skill](skills/harness-router/SKILL.md) for calibration and attachment. Build a bundled or thin release using the [vendoring guide](references/vendoring.md). For performance measurements, use `python3 scripts/measure-process.py /absolute/path/to/harness-router` on a macOS or Linux host. On Linux, add `--cold-executable` to evict the executable pages before each start and verify their initial residency with `mincore`.

[View the routing and execution diagram](references/routing-flow.svg) · [Mermaid source](references/routing-flow.mmd)

## Configure from a harness

After bootstrapping this release, open Claude Code or Codex in the project and ask “Show the work types and rules for this workspace.” The plugin registers a local stdio MCP server. You can preview rule and work-type changes, try a prompt against a decision model, and apply a reviewed change to the workspace or global defaults. The same operations are available as JSON commands for scripts. [MCP tools, setup and CLI examples](references/mcp-configuration.md)

## Native sessions and fan-out

Ask “Start a Codex session” to get a session ID. Ask “Use Claude, Codex and Gemini Neon to execute this prompt: review the error handling in this workspace” to get an independently attributed result from each. Open **Sessions** in the workspace dashboard to follow output, answer an approval, interrupt a child, or reconnect. Each harness uses its native login. An explicit request to choose a harness uses the configured System One decision model and the descriptions of saved harness profiles.

```sh
harness-router harness list
harness-router session start codex
harness-router session attach <session-id> --interactive
printf '%s' 'Review the error handling. Include one concrete example.' |
  harness-router fanout run --target claude --target codex --target gemini-neon --prompt-stdin
harness-router fanout watch <group-id>
harness-router fanout results <group-id>
```

Read-only mode is the default. Use `--mode isolated` for a writable worktree per target and `session diff <session-id>` to retrieve its changes. Retry an individual failed child with its **turn ID**, original prompt, and a new request key. Request a separate synthesis with `fanout synthesize <group-id> --target <harness> --key <request-key> --prompt <instructions>`. Use `fanout share <group-id> --room <room>` to send target names and statuses to an authorized Agent Bus room.

Run `harness doctor <target>` for native CLI, account, capability and model readiness. Installation and login are explicit actions. Use `harness install gemini-neon` to install the verified Antigravity binary and `harness login gemini-neon --interactive` for a private native login. Supply `--install-if-missing` or `--sign-in` with a session or fan-out submission to authorize those steps for that request. The global harness profile registry lives at `~/.harness-router/harness-profiles.json`. Read or change aliases through `harness profiles`, `harness set-profile`, and `harness reset-profile`; use `--scope workspace` for an exact-directory override.

Run `stats get` for workspace totals and `stats traces --limit 50` for individual traces. Use `jobs list`, `jobs get <id>`, and the owner dashboard to manage image work. Host completion receipts add measured usage when the provider reports it. Persisted native session replay is opt-in via `HARNESS_ROUTER_REPLAY_RETENTION` (for example `1h`, maximum `24h`).

## Native prompt hooks

| Harness | How it handles the prompt |
| --- | --- |
| Claude Code | The `UserPromptSubmit` hook lets ordinary prompts continue. For an approved local answer, the hook stops the submission and displays the answer as its reason. |
| Codex CLI | Trust the plugin hook in `/hooks`. Its `UserPromptSubmit` hook can continue the prompt or stop it and display the local answer interactively. `codex exec --json` omits the blocked-turn answer. Use `native-turn` when automation needs the returned text. |
| Pi | The input extension can continue the normal turn or mark the input handled and display the local answer. |
| Copilot CLI | Its command hooks cannot display a replacement answer. Use a standalone `native-turn` integration or explicitly select the tier-first gateway. Provider-first `run` and `attach` reject unsupported hosts. |

The local model receives the submitted text. The native harness retains its tools and conversation history. In Claude Code and Codex, the local answer appears as a hook message. For a native handoff, the dashboard records the routing decision. Provider-side token use, latency and completion status are visible to that harness.

Other harnesses can implement the same [native turn request and response](references/native-turn.md).

Protected prompts need a working interception hook. When the router receives a private turn, an approved local rule and verified local engines are required. Otherwise it blocks the turn. The hook-based policy applies in clients where the hook is enabled and runs.

## Choose models for different work

Run `harness-router ui` from the directory you want to monitor. The tab shows requests from that exact working directory, including live traces. Opening the dashboard from another directory gives that tab its own scope. The CLI uses the daemon’s admin token to issue a single-use ticket. The browser receives a workspace-bound session. Keep the admin token private.

Open **Work types** and choose **Global defaults** or **This workspace**. Give each work type a name, a description of its deliverable, examples that should match, and examples that should stay in the harness. Choose text or image output and add compatible local models in fallback order. You can create, duplicate, disable or remove work types. Rules can reference a work type by its stable ID. The editor shows references that must be updated before removing it.

For example, define **Rewrite supplied text**, put your general writer first, and give a second, smaller model the preference “Use when the user explicitly asks for a quick rough draft.” For an eligible standalone prompt, the decision model scores each work type and its candidate preferences together. The highest qualifying work type wins. A qualifying preference moves its model to the front of the execution order. Otherwise the configured order applies. **Try a prompt** runs the decision model against the draft and shows the destination and reason without generating an answer or saving the draft.

An explicit rule can narrow selection to one work type by harness, path or literal phrase. The first matching enabled rule takes precedence. When no explicit rule matches, enabled work types compete on the prompt. Ordinary requests that lack an approved local route continue in the calling harness. Private requests require a verified local route.

Global settings live in `~/.harness-router/config.yaml`. A workspace inherits its work types by ID. Changing one leaves other global types inherited. Restoring inheritance removes the workspace overrides. The dashboard session is bound to the exact CWD. Under **Advanced: legacy routing**, you can copy a saved tier into a disabled work-type draft, review its eligible models, and choose when to enable it. Existing rules keep their original targets.

### Local image generation

On a supported Apple Silicon Mac, install either pinned local worker and register its starter work type. This setup uses Ming. Run these from the plugin directory after decision-model setup.

```sh
python3.14 scripts/install-ming.py
"$router" enable-images
"$router" reload
```

“Draw a fox reading a book” can produce a square PNG in the submitting workspace. “Write me a prompt for a picture of a fox” stays in the harness. Accepted image submissions return a job link immediately. Open **Image jobs** to follow progress or view the result. [Installation, supported sizes and job receipts](references/local-images.md)

To select the installed FLUX 3 Image Klein worker globally, run `"$router" enable-images --model flux3` and then `"$router" reload`.

### Tier-first gateway

The default `routing_mode` is `provider_first`, including for older files that omit the field. Set `routing_mode: tier_first` in the router’s global YAML to use the original authenticated gateway. In that mode, configure each upstream in `models` and each fallback chain in `tiers`. The gateway accepts Anthropic Messages, OpenAI Responses, Chat Completions and Gemini, selects a compatible backend and relays the result. See the [decision model reference](references/decision-models.md) for calibration and selection in both modes.

## Follow dashboard development

From the plugin source directory, start a fresh daemon with the development assets and open its UI.

```sh
"$router" start --dev-ui "$PWD/internal/ui/public"
"$router" ui
```

The tab keeps its workspace and time filter across edits. HTML, CSS and JavaScript reload from disk. A normal start serves the embedded dashboard. A running daemon keeps its original asset mode until its next start.

For explicitly enabled local request diagnostics, use `serve --debug-payloads`. Captures go to a separate private `debug-payloads.jsonl` file with a 64 KiB limit per request. The ordinary telemetry database and JSONL mirror contain decision metadata.
