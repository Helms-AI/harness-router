---
phase: 2
title: "add-landlock"
status: completed
priority: P1
effort: "1d"
depends_on: [1]
---

# Phase 2: Confine files on Linux with Landlock

## Overview
On Linux the shim applies a Landlock ruleset from `Spec.Files` before the seccomp filter, using `golang.org/x/sys/unix` (`LandlockRulesetAttr`, `LandlockPathBeneathAttr`, `SYS_LANDLOCK_*`):
- **Read:** the listed read paths: system paths, `/proc/<pid>`, the plugin's `pkg/`, the interpreter prefix.
- **Execute:** the resolved target, interpreter and router binary.
- **Write:** the listed write paths only (a scratch directory and `/dev/null`).
- **ABI 3 and later:** add the truncate right.
- **ABI 6 and later:** set `Scoped = LANDLOCK_SCOPE_ABSTRACT_UNIX_SOCKET | LANDLOCK_SCOPE_SIGNAL`, so a plugin can neither reach abstract sockets nor signal processes outside its own domain.

Every path is resolved with `EvalSymlinks` first. The ABI version comes from `LANDLOCK_CREATE_RULESET_VERSION`. If Landlock is missing, `Command` returns `ErrConfinementUnavailable` for any spec with `Files`.

## Tests (write first)
- [ ] `TestLandlockReadsOnlyListed`: a child reads a listed file and fails on a marker file in an unlisted directory.
- [ ] `TestLandlockWritesOnlyScratch`.
- [ ] `TestLandlockExecOnlyListed`: exec of `/bin/sh` fails unless listed.
- [ ] `TestLandlockScopedSignal` (ABI 6 and later; otherwise the test asserts the ABI is lower and says so).
- [ ] `TestLandlockMissingFailsClosed`: with the ABI probe faked to fail, `Command` returns `ErrConfinementUnavailable`.

## Files
- **Create:** `internal/kernel/sandbox/landlock_linux.go`
- **Create:** `internal/kernel/sandbox/landlock_test.go`
- **Modify:** `internal/kernel/sandbox/sandbox.go` (the shim applies Landlock, then seccomp, then limits)

## Steps
1. Write the failing tests.
2. Handle only the rights the running kernel reports.

## Success Criteria
- [ ] Landlock tests pass on `ubuntu-latest`.

## Verify
`cd ~/GitHub/ryanhelms/harness-router && out=$(GOWORK=off go test -mod=readonly -race -count=1 -v -run '^TestLandlock' ./internal/kernel/sandbox) && grep -Eq -- '--- (PASS|SKIP): TestLandlockReadsOnlyListed' <<<"$out" && grep -q -- '--- PASS: TestLandlockMissingFailsClosed' <<<"$out" && make test`

## Risks
- `go test` on macOS skips the Linux tests → Phase 3's CI runs them on `ubuntu-latest`, where a SKIP of `TestLandlockReadsOnlyListed` fails the job (`CI=true`).
