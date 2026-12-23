---
phase: 13
title: "delegate-label-checks"
status: completed
priority: P2
effort: "4h"
depends_on: [12]
---

# Phase 13: Move the broker and the Go testkit onto the shared table

## Overview
- **Broker:** `internal/kernel/broker/labels.go` calls `labels.Holds`. It also keeps its own hard-coded check that the third-party tier never holds `private`, so one bad edit to `labels.json` cannot open the gate.
- **Testkit:** `sdk/go/testkit/host.go` calls `labels.Holds`. `testkit.Holds(grants, loc, l)` keeps its signature (it answers for a private-tier plugin); a new `testkit.HoldsTier` takes the tier. The change is additive, so it does not break `sdk/go` v0.1.x.

## Tests (write first)
- [ ] `TestBrokerPrivateGateHardCoded`: with a table that wrongly lets the third-party tier hold `private`, the broker still refuses it.
- [ ] `TestHoldsTier`: `HoldsTier` matches `labels.Holds`; `Holds` answers as before.
- [ ] The broker and `testkit` tests and `TestLabelTableParity` pass unchanged; `BenchmarkBroker*` stays within its 1 ms budget.

## Files
- **Modify:** `internal/kernel/broker/labels.go`
- **Modify:** `internal/kernel/broker/broker_test.go` (`TestBrokerPrivateGateHardCoded`)
- **Modify:** `sdk/go/testkit/host.go` (`HoldsTier`)
- **Modify:** `sdk/go/testkit/testkit_test.go` (`TestHoldsTier`)

## Steps
1. Write the failing tests.
2. Run the broker benchmark before and after; put both numbers in the pull request.

## Success Criteria
- [ ] Broker, host and `sdk/go` tests pass.

## Verify
`cd ~/GitHub/ryanhelms/harness-router && out=$(GOWORK=off go test -mod=readonly -count=1 -v -run '^TestBrokerPrivateGateHardCoded$' ./internal/kernel/broker) && grep -q -- '--- PASS: TestBrokerPrivateGateHardCoded' <<<"$out" && out=$(cd sdk/go && GOWORK=off go test -mod=readonly -count=1 -v -run '^TestHoldsTier$' ./testkit) && grep -q -- '--- PASS: TestHoldsTier' <<<"$out" && out=$(GOWORK=off go test -mod=readonly -count=1 -v -run '^TestLabelTableParity$' ./internal/kernel/host) && grep -q -- '--- PASS: TestLabelTableParity' <<<"$out" && make test`

## Risks
- The table lookup slows the broker → the table is decoded once at start into a map; the benchmark guards it.
