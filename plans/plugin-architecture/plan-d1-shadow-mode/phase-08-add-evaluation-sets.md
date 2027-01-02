---
phase: 8
title: "add-evaluation-sets"
status: completed
priority: P1
effort: "1d"
depends_on: [3, 4]
---

# Phase 8: Run evaluation sets against a plugin voter

## Overview
A plugin contributes evaluation sets: JSONL files in the `router.Fixture` format under `eval/` in its package. There is one file per work type (`eval/<work-type>.jsonl`), plus `eval/rules.jsonl` for rule confirmation. A linked plugin passes them as an `fs.FS` through a new `loader.Entry.EvalFS` field; Plan D2 reads them from the installed package.

`router` gains an evaluation that uses one plugin voter as the only voter. It runs three kinds of case:
1. the plugin's own sets;
2. the router's calibration cases (`calibrationRule` in `internal/router/eval.go`), which the plugin did not write;
3. the user's fixture, when one is given.

The scorecard reports each kind separately. Private cases are never sent to a third-party voter; they count as "blocked as expected".

## Tests (write first)
- [x] `TestPluginEvalRunsCalibration`: the scorecard has a calibration section whenever a calibration rule is configured, even with no plugin sets.
- [x] `TestPluginEvalNeverSendsPrivate`: a private case never reaches the recording voter.
- [x] `TestPluginEvalRefusesEscape`: a set path outside `eval/`, or a symlink out of it, is refused.

## Files
- **Modify:** `internal/router/eval.go` (plugin voter source; one section per kind of case)
- **Modify:** `internal/router/eval_test.go`
- **Modify:** `internal/kernel/loader/loader.go` (`Entry.EvalFS`)

## Steps
1. Write the failing tests.
2. Reuse `router.Fixture` and the `eval-router` scorecard; add no second format.

## Success Criteria
- [x] Router and loader tests pass with `-race`. (`TestWorkTypePrivacyAndDecisionDeadline` fails under heavy local load, on unchanged code too: its 35 ms deadline passes before any voter is called.)

## Verify
`cd ~/GitHub/ryanhelms/harness-router && out=$(GOWORK=off go test -mod=readonly -race -count=1 -v -run '^TestPluginEval' ./internal/router) && grep -q -- '--- PASS: TestPluginEvalRunsCalibration' <<<"$out" && grep -q -- '--- PASS: TestPluginEvalNeverSendsPrivate' <<<"$out" && grep -q -- '--- PASS: TestPluginEvalRefusesEscape' <<<"$out" && make test`

## Risks
- No calibration rule is configured → the section says so, and Phase 9's gate then requires a user fixture.
