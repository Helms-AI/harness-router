# Configure Harness Router from Claude Code or Codex

Ask “Which work types and rules apply in this workspace?” The installed plugin exposes the same operations as the `harness-router config` and `harness-router rules` commands through a local MCP server. Both interfaces can inspect a new installation, verify a decision model, and make revision-checked changes. You can keep the dashboard closed.

## Connect a host

Install `harness-router@ryanhelms` from this marketplace. Make Node.js available on the host application's PATH. Run the installed plugin's `scripts/ensure-binary.sh` on macOS or Linux, or `scripts/ensure-binary.ps1` on Windows, once for this release. The bootstrap returns the path to the cached native executable. The plugin's stdio launcher checks that executable against the package's SHA-256 pin each time the host connects.

- In Claude Code, use `/plugin marketplace add Helms-AI/marketplace` and `/plugin install harness-router@ryanhelms`. Open a new session in your project and use `/mcp` to check the plugin server. [Claude Code plugin components](https://code.claude.com/docs/en/plugins/manifest-reference)
- In Codex, use `codex plugin marketplace add Helms-AI/marketplace` and `codex plugin add harness-router@ryanhelms`. Start Codex in the project and check `/mcp`. [Codex marketplace installation](https://developers.openai.com/plugins/build/plugins)

The server binds to its launch directory. Choose `workspace` to change settings for that exact directory or `global` to update defaults. The default scope is `global`. For another directory, open a new host session there. For development, build with `make build` and configure a stdio MCP client to run the absolute path to `bin/harness-router` with argument `mcp` from the desired directory. The release install continues to use its packaged pins.

## Tools and terminal commands

Each command accepts one JSON object on stdin and returns JSON. MCP tools take that same object as their arguments. Read the revision, preview the draft, then apply the same draft against the reviewed revision. A concurrent edit returns `revision_conflict`. Read the new configuration and review the draft again.

| MCP tool | CLI | What it does |
| --- | --- | --- |
| `get_config` | `config get` | Read the effective work types, candidate catalog, routing rules, decision settings and revision. |
| `preview_changes` | `config preview` | Validate a draft containing related rules, work types, or global decision settings and inspect the resulting policy. |
| `apply_changes` | `config apply` | Commit all reviewed edits as one revision. Decision policy changes must pass fresh verification. |
| `try_prompt` | `config try` | Run decision inference for a sample against saved or draft work types. Return the destination, candidates, selected model and reason. No text or image job starts. |
| `verify_decision_model` | `config verify` | Test the proposed global policy against the selected decision providers with synthetic prompts. The saved policy stays active. |
| `get_rules` | `rules get` | Read visible ordered rules, available targets and the revision. |
| `rule_schema` | `rules schema` | Read the schemas for rule records and commands. |
| `preview_rules` | `rules preview` | Validate a complete ordered rules draft. Add a sample `prompt` and optional `harness` to check selectors without a model call. |
| `apply_rules` | `rules apply` | Save the reviewed visible rule list in order. Each rule targets a registered model, tier or work type. |
| `reset_rules` | `rules reset` | Restore workspace rules to global defaults. Include an optional rule ID to restore just that rule. A global reset clears the visible global rules. |

For “Disable image work in this project,” read `get_config({"scope":"workspace"})`, set `enabled: false` on the desired entry in `work.work_types`, and pass that full ordered array to `preview_changes` with the scope and revision. Review the affected work type and candidates, then submit the same arguments to `apply_changes`. To restore inherited workspace work types, send `reset_work_types: true` with the scope and current revision in place of the array. To try a draft before saving, pass its `work_types`, `revision`, `prompt` and scope to `try_prompt`.

For an explicit rule, read `get_rules` for the desired scope. An editable rule needs a name, an enabled flag, a target ID, and at least one selector among harness, workspace and keyword phrases. Enter `.` for the current directory and its descendants as a rule selector. A workspace-scoped configuration change applies only to the exact launch directory. Pass the **full visible rule list** when previewing or applying. A new rule's position determines its priority.

Rules have stable `id` values. Preserve each returned ID when renaming or reordering the rule. The workspace stores only its changed rules and priority moves. Newly added global rules and unrelated global priority changes reach the workspace. `rule_sources` identifies each visible rule's scope. An older workspace with an explicitly configured full `rules` list keeps that list until a workspace reset.

To restore one rule, pass `{"scope":"workspace","revision":"REVISION","id":"RULE_ID"}` to `reset_rules`. The `reset_ids` field also lists hidden-by-deletion rules that can be restored. `diagnostics` returns a warning with both rule names when an earlier visible rule covers every selector in a later one. A validation error rejects the entire save.

To rename a work type, read the current rule and work-type arrays. Change its `id` in `work_types` and update each visible referring rule's `target`. Send both arrays, scope, and revision together to `preview_changes` and then `apply_changes`. Each successful save reports its saved revision. `activation.status` is `applied` when a verified running daemon acknowledges that revision. An offline save remains `pending` until the daemon loads it. A concurrent later save can supersede it.

## Native operations and observability

These tools execute the corresponding CLI command in the physical workspace where the MCP server started.

| Purpose | MCP tools |
| --- | --- |
| Discover native readiness | `harness_list`, `harness_doctor` |
| Explicit install and native login | `harness_install`, `harness_login`, `harness_ensure`, `harness_operation`, `harness_cancel` |
| Maintain versioned profiles | `harness_profiles`, `harness_set_profile`, `harness_reset_profile` |
| Run and observe a session | `session_start`, `session_send`, `session_list`, `session_get`, `session_events` |
| Control a session or recover work | `session_claim`, `session_release`, `session_approve`, `session_interrupt`, `session_stop`, `session_diff`, `session_retry` |
| Compare native results | `fanout_run`, `fanout_events`, `fanout_results`, `fanout_retry`, `fanout_synthesize` |
| Share a requested group status | `fanout_share` |
| Inspect routing and image jobs | `get_stats`, `get_traces`, `list_jobs`, `get_job`, `cancel_job`, `retry_job` |

For a fan-out, submit `{"targets":["codex","claude","gemini-neon"],"prompt":"Review the current change","key":"review-1"}` to `fanout_run`. Give the user its group ID. Pass the returned `next` cursor as `after` to `fanout_events`, then fetch `fanout_results` for the individual answers. A repeated submission with the same key and arguments returns the existing group. Installation, native sign-in, synthesis, and sharing each require a request from the user.

## First setup and credentials

Read the global configuration to obtain its revision. A first-run setup can use the following policy. Replace `REVISION_FROM_GET` with the returned value and supply the object to `preview_changes`, `verify_decision_model` or `apply_changes`. Only apply writes the config.

```json
{
  "scope": "global",
  "revision": "REVISION_FROM_GET",
  "decision_policy": {
    "decision_models": [{"provider": "local", "model": "tev1:4b"}],
    "min_confidence": 0.8,
    "work_type_margin": 0.05,
    "decision_timeout_ms": 10000
  }
}
```

Install Tev1 in local Ollama first, or choose `{"provider":"subq"}` for SubQ Snap. A saved model uses `{"provider":"saved","id":"REGISTERED_ID"}`. A compatible System One endpoint uses `{"provider":"systemone","model":"MODEL","url":"HTTPS_BASE"}`. Put SubQ's `SUBQ_API_KEY` in the router's private environment or use local CLI setup for a backend requiring its own credential binding. MCP tool arguments accept model selections and settings. Credentials belong in local setup and should stay out of a host conversation. A live verification contacts the chosen providers. See the [decision-model reference](decision-models.md).

From the directory you want to inspect, set `router` to the bootstrapped executable's absolute path. These examples only read configuration.

```sh
printf '%s\n' '{"scope":"workspace"}' | "$router" config get
printf '%s\n' '{"scope":"workspace"}' | "$router" rules get
printf '%s\n' '{}' | "$router" rules schema
```
