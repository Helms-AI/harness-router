---
phase: 2
title: "add-go-serve-runtime"
status: completed
priority: P1
effort: "1d"
depends_on: [1]  # also D1 Phase 2
---

# Phase 2: Add `serve.Run` and an example voter

## Overview
`serve.Run(p sdk.Plugin)` runs a Go plugin as a process over stdin and stdout:
- `initialize`: check the schema version, return the manifest.
- `register`: run `Register` against a recording registrar and return the `Registration`.
- `slot.call`: decode `params` into the contract's generated request type, call the contribution, return its validated reply.

The `sdk.Host` a process plugin gets speaks the protocol:
- `State()` uses `host.state.get|put|delete`;
- the recorder uses `host.record`;
- `Broker()` uses `slot.call`, for slots the plugin owns;
- `Workspace` returns an "unavailable in 0.1" error, because there is no `host.workspace` method;
- `Dir()` is empty: a process plugin keeps data through `State()`.

Add `sdk/examples/go/keyword-voter`: a `voter.v1` plugin that votes from keyword lists. D2, D3 and D4 use it as the reference process plugin.

## Tests (write first)
- [ ] `TestServeInitializeRegister`: over in-memory pipes, `initialize` with schema `0.1` returns the manifest; `0.2` fails with `invalid_request`.
- [ ] `TestServeSlotCall`: a `confirm_rule` call reaches the voter; an invalid request never reaches it.
- [ ] `TestServeHostState`: `State().Put` then `Get` round-trip through a fake host.
- [ ] `TestServeWorkspaceUnavailable`.
- [ ] `TestKeywordVoter`: the example answers its own cases.

## Files
- **Create:** `sdk/go/serve/serve.go`
- **Create:** `sdk/go/serve/host.go` (the protocol-backed `sdk.Host`)
- **Create:** `sdk/go/serve/serve_test.go`
- **Create:** `sdk/examples/go/keyword-voter/main.go` (`serve.Run`)
- **Create:** `sdk/examples/go/keyword-voter/plugin_test.go`

## Steps
1. Write the failing tests.
2. Reuse `Contract.Adapt` and the generated `Validate`; add no second decoder.
3. Register must start nothing; `serve` answers `register` before any work.

## Success Criteria
- [ ] `sdk/go` and example tests pass with `-race`.

## Verify
`cd ~/GitHub/ryanhelms/harness-router && out=$(cd sdk/go && GOWORK=off go test -mod=readonly -race -count=1 -v ./serve) && grep -q -- '--- PASS: TestServeSlotCall' <<<"$out" && grep -q -- '--- PASS: TestServeHostState' <<<"$out" && out=$(GOWORK=off go test -mod=readonly -count=1 -v ./sdk/examples/go/keyword-voter) && grep -q -- '--- PASS: TestKeywordVoter' <<<"$out" && make test`

## Risks
- Process and in-process hosts behave differently → D1 Phases 12–13 give both one label table, and D4 Phase 2 runs the vectors through the process path.
