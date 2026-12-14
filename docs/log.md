# Documentation Log

## 2026-12-14

- Install commands use the `helms-ai` marketplace name. The catalog was renamed from `ryanhelms`.

- Adopted `github.com/Helms-AI/mcp-kit-go v0.1.0` (`guards` and `audit`) across `internal/mcp` and `internal/ops`, adding `HARNESS_ROUTER_READ_ONLY` / `x-mcp-read-only` read-only gating, `HARNESS_ROUTER_AUDIT_LOG` JSONL audit logging, canonical `operations.spec.json` (`OperationSpec v1` for all 44 CLI + MCP operations), and the 5-layer MCP conformance testing gate (`internal/mcp/conformance_test.go`).

## 2026-12-13

- Updated the Go module to `github.com/Helms-AI/harness-router` and the installation instructions to use `Helms-AI/marketplace`. The installed catalog alias remains `ryanhelms`.

- Documented [native token accounting](reference/cli-and-mcp.md#native-token-accounting) for Harness Router 0.3.1.
- Added [Plugin Forge checks](architecture/verification.md#plugin-forge-checks) for staged metadata and pull requests.
- Documented [Harness SPI registration and agent invocation](reference/cli-and-mcp.md#harness-spi-agent-invocation), including read-only turns, session continuation and shared-prompt fan-out.
- Switched the [project and site](architecture/verification.md) to the public `plugin-full` pack from `ryanhelms/rulebook-global-hub` and regenerated the lockfile and harness instructions.

## 2026-12-12

- Scoped [Dependabot registry access](architecture/verification.md) to npm directories configured for GitHub Packages.
- Updated [site dependency sync](architecture/verification.md) and its workflow generator to request a repository-scoped token from Helms AI Site Sync.
- Updated [package setup](architecture/verification.md) to use the `@helms-ai` scope on GitHub Packages. Other dependencies continue to install from npm. Website provisioning now uses `Helms-AI/plugin-deploy-vault`.
- Kept the development-only `CLAUDE.md` in the source repository and excluded it from the two [release archives](architecture/verification.md) to pass strict plugin validation.
- [Version 0.2.1](architecture/verification.md) — Download pinned binaries from Helms-AI/harness-router and use the transferred site deployment settings.
- Updated the [website configuration](architecture/verification.md) to point to `Helms-AI/harness-router` after the GitHub transfer.
- Updated [website verification](architecture/verification.md) for the shared Helms design system, local fonts and licenses, and optional guide navigation.
- Documented how to preview updates with `npm run sync:deps -- --dry-run`. A failed package lookup leaves all manifests unchanged. Harness Router uses pull requests. Direct updates require successful verification and a GitHub App token.

## 2026-12-10

- Migrated canonical rulebook subscription from the original plugin hub to the former site hub (`plugin-full` pack) and wired tracked `.githooks/pre-commit` docs-sync, OKF 0.2, version-parity, and rulebook-drift checks into `site/scripts/` and `site/src/precommit.spec.ts`.
- Conducted a full code-to-docs audit against `origin/main` (`v0.2.0`): added canonical OKF 0.2 concepts for implemented [Routing, Privacy & Gateway Architecture](architecture/routing-and-privacy.md), [Harness Integration & Local Services](guides/harness-integration.md), [Native Sessions & Multi-Harness Fan-Out](guides/native-sessions-and-fanout.md), and [CLI, MCP Tools & Configuration Reference](reference/cli-and-mcp.md) (all 44 MCP tools and CLI groups).
- Expanded [Harness Router Overview](getting-started/overview.md), noted Phase 0 completion in [Plugin Architecture (RFC)](architecture/plugin-architecture.md) and `v0.2.0` release verification in [Verification & Benchmarks](architecture/verification.md), refreshed `stale_after` timestamps across all 8 concepts, and updated `site/plugin.site.json` harness commands, capabilities, quickstart, and release history.
- Converted `VERIFICATION.md`, `design/plugin-architecture.md`, and `brand/README.md` into canonical OKF 0.2 concepts under `docs/` and removed the loose files.
- Kept runtime `references/*.md` and `skills/harness-router/SKILL.md` untouched and mounted them read-only into `harness-router.helms.ai/docs`.
- Upgraded `site/` to `@ryanhelms/ui@0.16.0` (`PluginSiteTemplate`) and `@ryanhelms/docs@0.2.1`.
