# Task 714: `review --diff` and `--prior` — read-only diff review that converges

## Status: DONE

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

- `review --diff <rev|A..B|A...B>`: reviewers run in parallel with a fixed,
  read-only argv (codex `--sandbox read-only`; claude `--tools Read,Grep,Glob`,
  `dontAsk`, `--strict-mcp-config`; grok's pinned sandbox and `--no-memory`; agy
  `--mode plan` in an empty scratch dir), the prompt on stdin or in a private
  file, never argv, and one fixed schema in codex strict form. Config flags do
  not reach a reviewer's argv; each reviewer's process group is reaped on return.
- `internal/core/findings.go`: union, host ids, reconcile, scope, verdict, and
  `Delta` (per-file hunks: scope, reach, line moves). `internal/core/gitreview.go`:
  snapshot trees in a throwaway index with hooks off, `GitState` (HEAD, refs,
  index, config, hooks, info), range resolution, per-file deltas.
  `internal/cli/reviewdiff.go`: the round flow, JSON v2.
- `--prior`: the next round reviews the change since the last round every
  reviewer completed (`baseline`), so a missed round is reviewed again. A
  `closed` vote counts only if the fix came within 10 lines of the finding; an
  unmentioned finding stays `still_open`; a new finding blocks only within 1
  line of a changed hunk; carried findings move with each delta. A moved base,
  a refused round as `--prior`, and the round cap exit 2 before any agent runs.
- `Outcome.InvokeReport`: one ledger entry per reviewer, one repair call for an
  unparseable answer, so all-prose exits 3 and a timeout still exits 4.
- The outcome guards now also inspect `run*` pipeline functions that take a budget.
- #45: a Warn when grok runs from a temp dir; README and skill corrected.

Review history: three rounds of `review --diff` on this branch itself (codex +
grok), four adversarial testers, a takshaka deletion pass, and a four-agent skill
test (claude, codex, grok, agy each given only the skill and a planted bug).

## Verification

- L1/L2: `make ci`.
- L3: `make test-binary` (temp-dir warning).
- L5: `scripts/test-review-diff.sh` (every Done item of #44), run by `make test-agent`.
- L4: real codex + grok, round 1 and round 2, in shux; four agents using the skill.

## Visual Test Results

L4, all in shux with the real CLIs (codex 0.172, grok 1.0.92, claude 2.1.332, agy 1.5.18);
frames attached to the PR's evidence comment. Capture scripts:
`.shux/scripts/review-diff-evidence.sh` (BEFORE/AFTER frames into `.shux/out/714/`) and
`.shux/scripts/review-diff-agents.sh` (the four-agent skill test, 2×2 in one shux window).

| Run | Result |
|---|---|
| BEFORE: v0.12.0 `review --diff main` | `unknown flag: --diff`, exit 2 |
| AFTER, round 1 (codex) on a planted-bug fixture | exit 0, FIX: 2 P0, 2 P1, 1 P2 |
| AFTER, round 2 `--prior` after the fix | f1–f3 closed; the unfixed P1 and P2 still open; 1 new P1 on the fix's own line; a side remark kept in notes; exit 0 |
| Self-review, 4 rounds (codex + grok) on this branch | 29, 12, 7 and 7 new findings; each round's real ones fixed; round 4 checked only fixes, tree unchanged, exit 0 |
| Four agents, each given only the skill and a planted bug | claude SHIP in 4 rounds (11 → 1 → 1 → 0), codex 3 (8 → 4 → 0), grok 3 (10 → 1 → 0), agy 3 (12 → 1 → 0); working tree unchanged in every round |
| Landing page band, desktop 1440 and phone 390 (agent-browser) | renders and animates; phone layout checked |

Gates (once, after review froze): `make check` green (L3 43/43, installer),
`make test-agent` green on re-run (review suite 70/70; the first run hit a
pre-existing pgid-reuse flake in `scripts/signal-case.py`), `make test-plugins` 9/9.
