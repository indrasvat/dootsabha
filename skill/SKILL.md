---
name: dootsabha
description: >
  Gets a code review or a second opinion from other AI coding agents (codex,
  grok, agy, claude) through the dootsabha CLI: one command, one JSON document
  on stdout, an exit code to branch on. Use `review --diff` to review a diff,
  branch, PR or uncommitted change before merging, and `--prior` to check that
  fixes closed the findings without starting a new full review. Use `consult` or
  `council` to validate a PRD, design or plan, compare approaches, or ask
  "codex/grok, check my work". Triggers: dootsabha, दूतसभा, code review, review
  my diff, adversarial review, convergence review, second opinion, cross-review,
  ask codex, ask grok, council, sabha. Prefer it over calling `codex exec`,
  `grok -p` or `agy -p` directly. Not for delegating implementation work.
allowed-tools: Bash(dootsabha:*), Bash(./bin/dootsabha:*)
---

# दूतसभा — other agents' reviews and opinions, as JSON

## 1. Pick the command

| You want | Run | Read |
|---|---|---|
| **A code change reviewed** (a diff, branch, PR, uncommitted work) | `dootsabha review --diff main --json > "$R/r1.json"` | `.data.verdict`, `.data.findings[]` |
| **Your fixes re-checked** | `dootsabha review --diff main --prior "$R/r1.json" --json > "$R/r2.json"` | same |
| One agent's view of a plan, design or question | `dootsabha consult --agent codex --json "…"` | `.data.Content` |
| Several views, cross-reviewed, merged | `dootsabha council --agents codex,grok --chair codex --json "…"` | `.synthesis.content` |
| Which agent CLIs start | `dootsabha status --json` | `.data[]` (`.Name`, `.Healthy`) |

Always `--json`: stdout is exactly one JSON document, on failure too. For code,
use `review --diff`; `consult` and `council` are for text with no diff.
`review <prompt>` and `refine` (an author drafts, reviewers critique) are in
[references/command-reference.md](references/command-reference.md).

## 2. Review a code change

```bash
R="$(git rev-parse --git-dir)/dootsabha"; mkdir -p "$R"   # results live OUTSIDE the working tree
dootsabha review --diff main --brief "$R/brief.md" --json --progress-file "$R/r1.ndjson" > "$R/r1.json"
```

- **`--diff` works like `git diff`.** `main` reviews the working tree against
  `main`, staged, unstaged and untracked files included. `main..HEAD` reviews
  commits only: dootsabha checks the range's end out in a throwaway repository and
  reviewers read that, so your checkout, its untracked files and edits you make
  while it runs don't matter.
- **Write a brief** (`--brief FILE`): what the change is meant to do and where a
  bug would hurt. Without one, reviewers give generic findings.
- **Defaults:** reviewers `codex,grok` (`--reviewers` to change), blocking at
  `P1` (`--fail-on P0|P1|P2`), at most 5 rounds (`--max-rounds`).
- **Reviewers cannot change your files unnoticed.** codex, claude and grok run
  read-only, and agy in an empty scratch directory. dootsabha also compares the
  working tree and `.git` (HEAD, index, config, hooks) before and after: a change
  sets `.meta.tree_changed: true`, exits 5, and the verdict is never `SHIP`.
  With a working-tree diff, don't edit while it runs (your edits trip it too). A
  range review lets you keep working and lists files changed meanwhile in
  `.meta.checkout_changed`: any you didn't edit, a reviewer did.
- **Keep result, brief and progress files out of the working tree.** dootsabha
  exits 2 if one is inside it (it would become part of the change); the git dir
  above is ignored by git.

**Act on the verdict** (`.data.verdict`), which dootsabha computes; no model sets it:

| Verdict | Means | Do |
|---|---|---|
| `FIX` | a finding at or above `--fail-on` is `open` or `still_open` | fix those, then run round 2 |
| `INCOMPLETE` | a reviewer failed, or a blocking finding is `unverified` | read `.errors[]`; rerun, or decide yourself |
| `SHIP` | every reviewer answered and nothing blocks | done |

Each finding: `id`, `severity`, `file`, `line`, `claim`, `failing_scenario`,
`fix`, `raised_by`, `status`. List the blockers:

```bash
jq -r '.data.findings[] | select(.status=="open" or .status=="still_open") | "\(.id) \(.severity) \(.file):\(.line) \(.claim)"' "$R/r1.json"
```

## 3. Re-check fixes: `--prior`

Fix the findings, then rerun the **same command** with the last result:

```bash
dootsabha review --diff main --prior "$R/r1.json" --json > "$R/r2.json"        # working tree
dootsabha review --diff main..HEAD --prior "$R/r1.json" --json > "$R/r2.json"  # commits only: commit the fix first
```

- **The change may move between rounds**: fix commits on top, an amend, a
  squash, a rebase onto a newer `main`. End a range at `HEAD`, not a SHA.
- **`.meta.scope`** says what reviewers saw: `delta` (only what changed since the
  last round every reviewer completed) or `full`, and `.meta.scope_reason` why.
  After a rebase, a delta skips how your change meets `main`'s new work; when
  that matters, start a fresh round 1.
- Each open finding comes back `closed`, `still_open` or `unverified`. `closed`
  counts only if your fix changed lines within 10 lines of it (or deleted its
  file); one reviewer's `still_open` outranks another's `closed`, and a finding
  nobody mentions stays `still_open`.
- A new finding blocks only on a line the fix touched; the rest go to
  `.data.out_of_scope[]` and never block.
- **Reject a false positive or a duplicate, or record a fix made elsewhere**:
  `--dismiss f3="callers already validate amt"` (repeatable; it sticks). When a
  vote's `.votes[].evidence` cites code that no longer exists, check the line and
  dismiss, rather than run another round.
- Reviewers, `--fail-on` and the brief carry over unless you pass them again.
- **Exit 2 says what to run instead**: a `--prior` from another change, a rerun
  that would review nothing, or past `--max-rounds` (`.meta.stopped:
  "round_cap"`; every run counts). At the cap, stop: fix the remaining P0/P1 or
  record them.
- **Exit 5 with `.meta.tree_changed`**: something changed files during the run.
  Check `git status`, undo what you didn't write, rerun the same command.
- **Needs dootsabha v0.14.0+** (`dootsabha --version`); older builds refuse these
  flows with exit 2. Upgrade (`curl -fsSL https://dootsabha.pages.dev/install.sh | sh`);
  never fall back to `review "<prompt>"`: it has no verdict and no rounds.

Field-by-field detail, the status rules and the JSON shape:
[references/review-diff.md](references/review-diff.md).

## 4. Run it from an agent

Reviews and councils take minutes and print nothing until they end, and most
agent harnesses kill a foreground command long before that (Claude Code's Bash
tool: 2 minutes by default, 10 at most).

- **Run `review` and `council` in the background** (in Claude Code,
  `run_in_background: true`), stdout redirected to a file, with
  `--progress-file`. The progress file has one JSON line per call; the last line
  of a finished run is `run_finished`, with its `exit_code`.
- **Never `ps | grep` for liveness**, and never `pkill -f dootsabha`: other runs
  match too. To cancel, `kill` the pid in the progress file's `run_started`.
- **Budgets:** `--timeout` bounds each agent call, `--session-timeout` the whole
  run (built-in 15m and 75m; a config file can set others: `dootsabha config
  show --json`). With grok, use `--timeout 25m`: at high effort, one review
  in three runs past 15m, whatever the diff's size.
- Watching a progress file, or parsing its other events:
  [references/progress-file.md](references/progress-file.md).

## 5. Branch on the exit code

| Code | Means | Do |
|---|---|---|
| 0 | complete (a `FIX` verdict is a complete review) | act on the verdict |
| 5 | some agents failed, or the working tree changed; output usable | use it; see `.errors[]` (council: `.dispatch[].error`); check `git status` if `.meta.tree_changed` |
| 4 | an agent ran out of time | the message names `--timeout` or `--session-timeout`; if it says the agent "was still working", retry with a longer `--timeout` |
| 3 | no agent gave a usable answer | read the errors; retry with other agents |
| 2 | bad command, or the round cap | fix the command, or stop reviewing |
| 6 | config missing or invalid | fix the config |
| 1 | internal bug | report it |

A script that branches on several at once: [references/exit-codes.md](references/exit-codes.md).

## 6. consult and council

- The prompt is **one argument**: `"$(cat prompt.md)"` for anything long.
- **Name the agents** (`--agents codex,grok`). If one fails on quota or auth
  (`.meta.providers` says `error`), drop it from the next run.
- **These agents can write.** codex, claude and agy run with full permissions in
  your directory. grok is sandboxed read-only, but its sandbox allows writes
  under `/tmp`, `/var/tmp` and the macOS temp dirs (dootsabha warns). For code,
  use `review --diff`; otherwise say "Do not modify any file".
- `consult` and `status` answer as `{meta, data}` with **PascalCase** fields
  (`.data.Content`; a failure has `.data.error`). `council` is top-level
  snake_case. When a council's synthesis failed, use the agents' own answers:
  `jq -r '.synthesis.content // (.dispatch[] | select(.error == null) | .content)'`.
- **Never assume model names:** `dootsabha config show --json` shows what is in
  effect; `config show --commented` lists every key. A flag or field not shown
  here: [references/command-reference.md](references/command-reference.md).

## References — open only when a step above sends you there

| File | Open it when |
|---|---|
| [review-diff.md](references/review-diff.md) | you need a `review --diff` field, status rule or flag not shown above |
| [command-reference.md](references/command-reference.md) | you need another command's flag, field or config key |
| [progress-file.md](references/progress-file.md) | you watch or parse a progress file |
| [exit-codes.md](references/exit-codes.md) | you write a script that branches on exit codes |
