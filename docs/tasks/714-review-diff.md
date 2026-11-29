# Task 714: `review --diff` and `--prior` — read-only diff review that converges

## Status: IN PROGRESS

## Depends On
705 (per-call budgets), 712 (progress file). Issues #44 and #45.

## Problem

About 470 agent invocations over six months used `consult` as a code reviewer
194 times, restated "do NOT edit" 218 times, pasted a diff 215 times, invented a
P0–P3 rubric 130 times and rebuilt follow-up rounds by hand 94 times. Each round
was a fresh full review, so loops never converged. Separately (#45), codex,
claude and agy ran with write access, grok's sandbox allows temp-dir writes, and
the skill recommended a `/tmp` worktree for reviews.

## Design

- `review --diff <rev|A..B|A...B>`: reviewers run in parallel, read-only
  (codex `--sandbox read-only`, claude `dontAsk` + `Read,Grep,Glob`, grok's
  pinned sandbox, agy `--mode plan` with the diff inline), with the prompt on
  stdin or in a private file, never argv. One fixed schema in codex strict form.
- `internal/core/findings.go`: union, host ids, anchors, reconcile, scope,
  verdict. `internal/core/gitreview.go`: snapshot trees in a throwaway index,
  range resolution, diffs. `internal/cli/reviewdiff.go`: the round flow, JSON v2.
- `--prior`: the delta is prior snapshot → current snapshot. A `closed` vote
  counts only if the flagged line's count in the file dropped; unmentioned
  findings stay `still_open`; new findings block only within 1 line of a changed
  hunk. The round cap exits 2 before any provider is built.
- `Outcome.InvokeReport`: one ledger entry per reviewer, one repair call for an
  unparseable answer, so all-prose exits 3 and a timeout still exits 4.
- The outcome guards now also inspect `run*` pipeline functions that take a budget.
- #45: a Warn when grok runs from a temp dir; README and skill corrected.

## Verification

- L1/L2: `make ci`.
- L3: `make test-binary` (temp-dir warning).
- L5: `scripts/test-review-diff.sh` (every Done item of #44), run by `make test-agent`.
- L4: real codex + grok, round 1 and round 2, in shux; four agents using the skill.

## Visual Test Results

Pending: filled in with the L4 shux evidence before this task is marked DONE.
