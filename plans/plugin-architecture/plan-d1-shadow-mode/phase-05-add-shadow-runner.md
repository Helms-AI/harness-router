---
phase: 5
title: "add-shadow-runner"
status: completed
priority: P1
effort: "1d"
depends_on: [3, 4]
---

# Phase 5: Run non-internal voters in shadow mode

## Overview
Every non-internal voter contribution starts in shadow mode. After the live decision is final, the router hands a shadow job to a bounded queue and returns. Workers ask each shadow voter the same question and pass both verdicts to a sink (Phase 6 stores them). The live decision never waits for, reads or changes because of a shadow verdict.

A turn is skipped, before it is queued, when it is private or local-only. Phase 1's broker gate is the second, independent gate. `eval-router` and previews never queue shadow jobs.

`cmd` builds the plugin voters from the loaded `kernel.decision.voter` contributions through Phase 3's adapter.

## Tests (write first)
- [x] `TestShadowSkipsPrivateAndLocalOnly`: a recording shadow voter gets nothing for a private turn, and nothing for a non-private turn whose work-type example looks like a credential.
- [x] `TestShadowNeverChangesDecision`: a shadow voter that always disagrees leaves the decision, reason, voter count and deadline split identical to a run without it.
- [x] `TestShadowRunsAfterDecision`: a shadow voter that blocks for 5 s does not delay `Decide`.
- [x] `TestShadowQueueDropsWhenFull`: with the queue full, the turn does not block and the drop counter rises.
- [x] Shadow calls get their own deadline (`decision_timeout_ms`), detached from the request's cancellation.

## Files
- **Create:** `internal/router/shadow.go` (queue, workers, sink, drop counter)
- **Create:** `internal/router/shadow_test.go`
- **Modify:** `internal/router/plugin_voters.go` (enqueue after the decision)
- **Modify:** `cmd/harness-router/plugins.go` (plugin voters from loaded contributions; queue closed at shutdown)

## Steps
1. Write the failing tests.
2. Queue size 64, two workers; both are settings in code, not in `config.yaml`.
3. The job holds the prompt in memory only; the sink receives verdicts and identifiers, never text.

## Success Criteria
- [x] Router tests pass with `-race`; after shutdown no shadow goroutine is left (checked with `runtime.NumGoroutine` before and after).

## Verify
`cd ~/GitHub/ryanhelms/harness-router && out=$(GOWORK=off go test -mod=readonly -race -count=1 -v -run '^TestShadow' ./internal/router) && grep -q -- '--- PASS: TestShadowSkipsPrivateAndLocalOnly' <<<"$out" && grep -q -- '--- PASS: TestShadowNeverChangesDecision' <<<"$out" && grep -q -- '--- PASS: TestShadowRunsAfterDecision' <<<"$out" && make test`

## Risks
- Shadow calls double the voter traffic of ordinary turns → off unless a non-internal voter is loaded; drops are counted and shown by `stats shadow`.
