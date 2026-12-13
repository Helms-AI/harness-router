---
type: Reference
title: Verification & Benchmarks
description: Plugin Forge lifecycle checks, release checks, Go race and acceptance tests, latency and RSS measurements, and website design and dependency checks.
status: stable
tags: [verification, benchmarks, performance, testing, website]
generated:
  by: process:codex
  at: "2026-12-13T05:56:33Z"
stale_after: "2027-06-13T05:56:33Z"
---

# Harness Router verification

## Plugin Forge checks

Plugin Forge 0.14.0 records the root Claude and Codex manifests, package metadata and selected repository files in `.forge/`. The pre-commit hook uses Node.js 24 to check staged versions and adoption metadata before the existing documentation checks. The read-only Forge workflow checks pull requests, runs weekly and supports manual runs. Review drift against the baseline before accepting changes.

The Pi extension, native prompt hooks, Harness SPI behavior and binary distribution still need their own tests. Forge does not publish releases or deploy the site. Run the Go race tests, build both archives and verify them with the existing CI targets before release.

## 0.2.0 release

The router moved to the standalone `github.com/ryanhelms/harness-router` Go module with dedicated GitHub Actions CI (`.github/workflows/ci.yml` running `make test`, `make dist`, and `make check-release`) and a tag-driven `v<version>` release workflow (`.github/workflows/release.yml`) that rebuilds all six CGO-free targets, verifies committed checksum pins in `vendor/checksums.json` and `.mcp.json`, and publishes both `harness-router-bundle.tar.gz` and `harness-router-thin.tar.gz`. The optional `fanout share` Agent Bus integration was updated to pin Agent Bus `0.5.0` and resolve installed caches via `CODEX_HOME` and `CLAUDE_CONFIG_DIR` (or an operator override in `~/.harness-router/agent-bus-share.json`).

## 0.1.2 release

Fresh Claude Code and Codex profiles each loaded 44 tools from the packaged MCP launcher and returned the routing rule schema. The bootstrap selected the macOS arm64 executable and verified its SHA-256 against the wrapper. The release script also built macOS amd64, Linux arm64 and amd64, and Windows arm64 and amd64. The archive checks bootstrap both thin and self-contained packages.

The isolated-worktree integration passed 30 consecutive runs with the Go race detector. An eight-target regression passed 24 rounds and covered failed checkout recovery, cancellation and preservation of the caller’s files and Git index. The job listing acceptance test checks the default page size, an explicit page size and rejection of an explicit zero through the CLI operation used by MCP.

The optional room-sharing integration targets Agent Bus 0.2.0. Its release suite passed 524 tests. The two clean profiles exercised the complete local room lifecycle through MCP. The separate Agent Bus design plan tracks NATS room support.

## FLUX 3 Image Klein

The pinned 8-bit MLX worker rendered a 1024 × 1024 poster in 27.53 seconds and a 2048 × 2048 product photograph in 191.46 seconds on the Apple M5 Max. All 15 checkpoint files passed SHA-256 verification. The worker sandbox denied network access and reads of unrelated artifacts.

The running development daemon selected `mlx/flux3-klein` for a new image request using Tev1 at 0.979 confidence. A request to write an image prompt continued with its native harness. The real image job completed as a 1024 × 1024 PNG, with identical bytes available through the authenticated workspace dashboard and the exact-job receipt. The switch preserved earlier model entries, work-type descriptions, rules and workspace overrides.

## Headless configuration and rule saves

Claude Code 2.1.339 and Codex CLI 0.174.0 loaded the checkout-built marketplace plugin in disposable profiles. Both discovered all ten MCP tools and called `get_config` with the expected project scope. The Codex check started the app server in a different directory from its project thread.

The stdio integration executed the installed Tev1 setup flow through the CLI in a fresh router home. Preview and verification left the YAML unwritten. Apply saved the policy after a successful probe. A rule with a missing target and a save with a stale revision were rejected without changing the file. A workspace override left a sibling on the global rules, and resetting restored inheritance. Prompt checks created zero generation jobs.

The race suite, vet, all six platform builds, and bootstrap of both staged archives passed.

## Dynamic work types and local image jobs

On an Apple M5 Max, the installed Tev1 4B selected Ming for “Draw a fox reading a book,” a launch poster, and a snowy cabin. Match probabilities were 0.995, 0.979 and 0.997. A Python thumbnail script, an explanation of image generation, a request to write an image prompt, and an unsupported 16:9 render went to the native harness before scoring. A separate live translation fixture assigned French and Spanish preferences to two installed text models. With the same source sentence Tev1 selected Qwen 2.5 1.5B for French and Qwen 3 0.6B for Spanish, preserving the other as fallback. The translation check sent zero generation requests.

Actual Chrome exercised work-type creation, duplication, editing, candidate ordering, disablement, deletion, reference protection, legacy-tier import, workspace inheritance, revision conflicts and draft recovery against a disposable gateway. **Try a prompt** called the decision endpoint and started zero generation jobs. Job views rendered a verified 1024 × 1024 fixture PNG through a signed workspace session and separately through a job-specific receipt. The catalog fit a 375-pixel viewport. Already open Overview and Work types pages discovered a new image job within 15.1 seconds and showed completion three seconds later. Hidden tabs suspended polling.

The Go race suite, vet, six cgo-free cross-builds, and clean bootstrap of both staged plugin archives passed. The thin archive fetched its matching binary from a temporary local HTTPS mirror. The Stage A benchmark including IR parsing measured 10.1 µs per request on this Mac. With 50 concurrent streams the gateway added 0.41 ms median and 0.50 ms P95 to time to first token.

The MIT-licensed Ming MLX checkpoint rendered a 1024² teapot photograph in 28.09 s, a 2048² paper-cut fox illustration in 130.03 s, and a 1024² poster in 33.80 s. The worker's measured peak MLX memory was 18.89, 24.41 and 18.90 GiB, respectively. Apple Vision read the poster's two lines exactly as “MAKE ROOM” and “FOR ART.” These are single-run measurements from submission to a verified local PNG. The worker ran with network and unrelated user-file access denied.

Claude Code 2.1.339 and Codex CLI 0.174.0 then submitted distinct image prompts from the marketplace checkout to the running development daemon using isolated client profiles. Each client displayed its actual job receipt and made zero generation requests to its instrumented provider endpoint. Claude's lighthouse and Codex's snowy cabin appeared as successful jobs in the signed workspace dashboard. Both output PNGs decoded at 1024² and matched their stored digests. The Codex job waited behind Claude's render.

## System One decision models

Tev1 4B ran on a direct loopback Ollama 0.40.21 server on an Apple M5 Max. The installed model advertised the decision capability. All four provider-first evaluation cases passed. For the two cases that queried the model, Tev1 assigned a 0.960 probability of a match to the requested conversion and a 0.310 probability to the programming task that mentioned the keyword. The private case made zero remote calls. The live integration also verified that a separate local generation model returned the approved answer.

The model replacement test switched a running router to a second System One endpoint and repeated the same request. The new model's verdict took effect while the rule and generation backend remained the same. The SubQ Snap preset and custom bearer-authenticated service were exercised against protocol fixtures.

## Earlier provider-first development build

The full Go race suite passed. The native integration and setup checks used isolated profiles and configurations. Cross-builds and clean installs used staging archives, independently of the published marketplace binaries.

| Gates | Development verification |
| --- | --- |
| 1. Performance and cross-build | Stage A with a 2,691-byte normalized request took 15.6 µs median on macOS arm64. At 50 concurrent streams, the gateway added 0.37 ms median and 0.87 ms P95 to first token. Nine cold Linux arm64 launches reached the first authenticated model-list response in 4.90–10.22 ms with a maximum idle RSS of 11.3 MB. Six cgo-free binaries compiled. |
| 2. Singleton, host and service | The service tests exercised signed identity, cross-home exclusion, restart and port changes. The running development service retained its two loopback ports. With an unverified configuration it served the workspace dashboard and returned HTTP 412 for both native turns and inference. |
| 3–6. Protocols, continuations, handoff and fallback | Live Ollama generation passed through all four wire protocols, including streaming and token counting. Protocol, tool-loop, handoff and upstream retry fixtures passed. The provider-first integration verified native handoff without upstream generation, local model execution after rule approval, and a privacy block. |
| 7–9. Deadlines, privacy and calibration | The installed Qwen2.5 1.5B passed the positive and negative setup probes, all four provider-first evaluation cases and all 15 tier-first cases. Private calibration cases made zero remote calls. An actual local turn returned the uppercased word; the classifier deferred an unrelated programming task containing the same keyword. Timeout, malformed verdict, revoked setup, model change and workspace privacy tests passed. SubQ used a simulated transport. |
| 10. Dashboard | Browser checks covered exact workspace scope, global defaults and workspace overrides, setup state, the ordered decision models, and all four preview outcomes. Native handoffs have no provider completion status, token count or downstream latency. |
| 11. Plugin and adapters | Bundle and thin bootstrap verification passed against the staged hashes. Real Claude Code, Codex CLI and Pi ran native hook tests in disposable profiles. Explicit tier-first integrations for those clients and Copilot survived daemon port changes. |

## 0.1.0 release

The live inference checks ran on an Apple M5 Max with 128 GiB unified memory. The router connected directly to the on-device Ollama engine running Qwen2.5 1.5B. Deterministic HTTP fixtures exercised provider errors and wire-format edge cases without cloud credentials.

| Gate | Executed checks |
| --- | --- |
| 1. Performance and cross-build | Timed canonical IR plus Stage A, compared direct and proxied SSE at 50 simultaneous streams, measured fresh-process startup and OS RSS, and compiled six release binaries with cgo disabled. See measurements below. |
| 2. Singleton, host and service | Tested cross-process exclusion, cross-home discovery, signed health challenges, stale runtime recovery, repeated restarts, loopback binding and invalid Host rejection. Validated generated service files, including launchd plist lint and Linux systemd unit verification. |
| 3. Streaming and token counting | Compared native SSE bytes and Content-Type for Messages, Responses, Chat Completions and Gemini. Sent streamed and non-streamed prompts through all four protocols to Ollama. Verified a token-count request including tool schemas. |
| 4. Tool-loop stickiness | Exercised Anthropic tool results, Responses function outputs, Chat tool messages and Gemini function responses. Verified that continuations skip classification and prefer the recorded backend. |
| 5. Cross-provider handoff | Tested signed reasoning removal, tool call/result pairing, explicit provider changes, scoped response IDs, and all 16 source/target streaming protocol combinations. A live Ollama follow-up recovered the previous turn through its response ID. |
| 6. Capability filtering and failover | A mock upstream returned HTTP 429. The gateway skipped an incompatible backend and completed the request on the compatible fallback. Separate disconnect tests verified retry before the first byte and no retry after a committed stream. |
| 7. Decision timeout | A stalled decision endpoint triggered the 1,500 ms deadline and the coding request completed on the default backend within two seconds. Invalid JSON and low-confidence handling are covered by router tests. |
| 8. Privacy | Private paths, inline tags, credentials, external resources and retained private history were tested against instrumented local and remote backends. Private classification and fallback remained local. Private Ollama calls check the installed model manifest. |
| 9. Live calibration | The 15-case suite executed the routing pipeline against the local classifier. CLI dry runs and an HTTP call counter verified that `test-route` does not invoke an upstream coding model. |
| 10. Dashboard | Tested combined filters against SQLite metrics and live SSE. In a browser, selecting `/tmp/org` included the two child repos and excluded the sibling tree. Checked exact selection, Windows drive and UNC parents, expanded metadata, persisted filters, and full-window charts beyond the 200-row table limit. Verified automatic asset reload with the session and filter retained. |
| 11. Plugin and adapters | Validated native manifests, skill frontmatter, the bundled bootstrap, pinned HTTPS bootstrap, hash-mismatch handling, external vendoring and standalone skill installation. Exercised attach, doctor, detach and native inference for the four detected harnesses in isolated profiles. |

## Measurements

| Check | Measured result | Budget |
| --- | --- | --- |
| Stage A including canonical IR, macOS arm64 | 13.54 µs median for a 2,691-byte request. The smaller Go benchmark averaged 9.83 µs. | 500 µs |
| Added time to first token, 50 concurrent SSE streams | macOS arm64 added 0.365 ms P50 and 0.656 ms P95. Linux arm64 added 0.391 ms P50 and 1.310 ms P95. | 2 ms |
| Cold executable start, Linux arm64 | 9.22 ms median, range 4.02–10.89 ms across nine launches. Each started with zero of 2,881 executable pages resident. | 20 ms |
| Peak observed idle RSS | 10.63 MB on Linux arm64 and 19.32 MB on macOS arm64 | 20 MB |
| Live decision evaluation, local Qwen2.5 1.5B | 15/15 correct, 100% valid classifier output, 114.82 ms P50, 126.01 ms P95, zero remote calls on private inputs | ≥85% correct, 100% valid, 1,500 ms timeout, zero private egress |

On macOS, post-assessment launches ranged from 11.87 to 19.72 ms. The first launch of a newly built binary took approximately 514 ms including the one-time OS executable assessment. Bootstrap triggers that assessment during installation.

Claude Fable 5 used the Frontend Design and Hallmark skills to produce the dashboard and its development reload client. The frontend runs locally without a build step or CDN.

## Reproduce

Run in the plugin source directory. The optional live checks require an installed `qwen2.5:1.5b` and a direct loopback Ollama URL. Set `HARNESS_ROUTER_TEST_NATIVE_CLI=1` to include the installed-harness integration. Those tests use temporary profiles.

```sh
go test -race ./...
go test -bench=. ./...
HARNESS_ROUTER_LIVE_DECISION_URL=http://127.0.0.1:11435 go test -count=1 -v ./internal/router ./internal/ingress
make dist
make check-release
```

The cold-start probe requires a host where the machine singleton is available. On Linux, it evicts and checks executable pages before each measured launch. macOS can spend additional time assessing a newly built executable on its first use. Bootstrap performs a version check as part of installation. Windows releases were cross-compiled and checked for executable format and checksums. Windows service registration was validated from its generated task definition.

```sh
python3 scripts/measure-process.py bin/linux-arm64/harness-router --cold-executable
```

## Website checks

Both `.rules/config.json` and `site/deploy.config.json` select the public `plugin-full` pack from [ryanhelms/rulebook-global-hub](https://github.com/ryanhelms/rulebook-global-hub). Review the commit and file hashes in `.rules/hub-lock.json` when refreshing the pack. Rulebook 0.8.0 imports `AGENTS.md` through `.claude/rules/rulebook-agent-instructions.md` so project instructions stay out of the plugin root.

Use [Helms-AI/harness-router](https://github.com/Helms-AI/harness-router) as the repository in both `site/plugin.site.json` and `site/deploy.config.json`. The shared packages use the `@helms-ai` scope.

The [Harness Router site](https://harness-router.helms.ai) uses the shared Helms design system. `@helms-ai/tokens` supplies the dark and light themes, `@helms-ai/ui` supplies the components and fonts, and `@helms-ai/docs` renders the documentation. The build serves Space Grotesk, Geist and Geist Mono from the site alongside their SIL Open Font Licenses. The landing page and `/docs` work without a guide extension.

Run these checks from `site/` with Node.js 22 or newer. Use a `NODE_AUTH_TOKEN` with read access to the `@helms-ai` packages on GitHub Packages.

```sh
npm ci --ignore-scripts --no-fund --no-audit
npm run check:rules
npm run validate:deploy
npm run typecheck
npm test
npm run build
```

The design tests check stylesheet order, theme tokens, keyboard focus, reduced motion and local font files. Verify that `dist/version.json` matches the plugin version and that `dist/docs-index.json` and `dist/docs.json` have the same `digest`.

### Preview shared package updates

From `site/`, run `npm run sync:deps -- --dry-run` to list proposed changes without editing either manifest. The updater checks the repository root and `site/` as configured in `site/deploy.config.json`. If a package lookup fails or returns an invalid version, the updater exits before writing any manifest. Check package read access and retry the preview.

Helms AI Site Sync uses the `HELMS_SITE_APP_PRIVATE_KEY` Actions secret to request a token for this repository only. When adding a site, grant the repository access to both the app installation and the organization secret.

Dependabot checks the root package on npmjs.org and uses GitHub Packages for `/site` only.

The `sync-ryanhelms-deps` workflow runs on package notifications, daily and on manual dispatch. Harness Router uses pull request mode (`pr`). The workflow refreshes lockfiles, runs the affected packages’ checks and reports the result in the pull request. In `direct` mode, a push to `main` requires both successful verification and a GitHub App token. If either is missing, the workflow opens or updates a pull request for review.

See also [Routing, Privacy & Gateway Architecture](routing-and-privacy.md), [Plugin Architecture (RFC)](plugin-architecture.md), [Harness Integration & Local Services](../guides/harness-integration.md), [Native Sessions & Multi-Harness Fan-Out](../guides/native-sessions-and-fanout.md), [CLI, MCP Tools & Configuration Reference](../reference/cli-and-mcp.md), and [Harness Router Overview](../getting-started/overview.md).
