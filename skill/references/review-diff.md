# `review --diff` reference

Contents: [Flags](#flags) · [The JSON document](#the-json-document) ·
[Statuses](#statuses) · [Scope](#scope) · [Following a change](#following-a-change) ·
[Where reviewers read](#where-reviewers-read) · [Reviewers](#reviewers) ·
[Errors and exit codes](#errors-and-exit-codes)

## Flags

| Flag | Alias | Default | Meaning |
|---|---|---|---|
| `--diff <rev\|A..B\|A...B>` | `--antar` | — | The change. A revision compares the working tree (untracked, non-ignored files included); `A..B` and `A...B` compare commits, as in `git diff`. A range is reviewed in a throwaway checkout of `B`, so your own checkout does not matter (see [Where reviewers read](#where-reviewers-read)). |
| `--prior <file>` | `--purva` | — | The previous round's `--json` result. Re-checks only the fix since then. `--diff` may change between rounds: the end may move on (`A..B`, then `A..C` or `A..HEAD`), commits may be amended or squashed, and the start may move after a rebase. It must still be the same change: see [Following a change](#following-a-change). |
| `--reviewers a,b` | `--sameekshak` | `codex,grok` (round 2+: the prior round's) | Any of `claude`, `codex`, `agy`, `grok`, each once. |
| `--brief <file>` | `--saar` | — (round 2+: the prior round's) | What the change is for and where to look. |
| `--fail-on P0\|P1\|P2` | `--seema` | `P1` (round 2+: the prior round's) | The lowest severity that blocks. |
| `--dismiss <id>=<reason>` | `--tyaag` | — | Rejects an open prior finding. Repeatable; needs `--prior`. A closed, dismissed or out-of-scope id exits 2. |
| `--max-rounds N` | `--avadhi` | `5` (round 2+: the prior round's) | A round past N exits 2 without calling an agent. |
| `--model`, `--timeout`, `--session-timeout`, `--progress-file` | | | As for every command. |

`--diff` cannot be combined with a prompt argument or with `--author`/`--reviewer`,
and a flag cannot be given together with its alias. Write each round's result to a
new file: `--prior r1.json > r1.json` empties the prior before it is read.
The diff sent in one round is capped at 256 KiB; over that, the command exits 2
and states the size. Narrow `--diff`, or review in parts.

## The JSON document

```json
{
  "meta": {
    "schema_version": 2, "command": "review", "mode": "diff", "review_schema": 1,
    "round": 2, "max_rounds": 5, "base": "main", "from": "<commit sha>",
    "snapshot": "<tree sha>", "prior_snapshot": "<tree sha>", "baseline": "<tree sha>",
    "baseline_reviewers": ["codex", "grok"],
    "scope": "delta", "scope_reason": "only what changed since the last round every reviewer completed",
    "last_id": 7, "diff_bytes": 1840,
    "fail_on": "P1", "tree_changed": false, "checkout_changed": [], "stopped": null, "duration_ms": 41210,
    "reviewers": ["codex", "grok"], "providers": {"codex": "ok", "grok": "ok"}
  },
  "data": {
    "verdict": "FIX",
    "findings": [{
      "id": "f2", "severity": "P1", "file": "bank.go", "line": 18,
      "claim": "…", "failing_scenario": "…", "fix": "…",
      "raised_by": ["codex"], "status": "still_open", "round_raised": 1, "reached": false,
      "votes": [{"provider": "codex", "status": "still_open", "evidence": "bank.go:18 …"}]
    }],
    "out_of_scope": [],
    "reviewers": [{"provider": "codex", "model": "…", "parse": "ok", "notes": "…", "raw_text": null,
                   "duration_ms": 30211, "cost_usd": null, "tokens_in": 9120, "tokens_out": 811}],
    "brief": "…"
  },
  "errors": []
}
```

- `snapshot` is a git tree of the reviewed state. `baseline` is the snapshot of
  the last round every reviewer completed (`null` until one has); the next round
  reviews the change since `baseline`, so a round a reviewer missed is reviewed
  again rather than skipped. `baseline_reviewers` gave that coverage: a reviewer
  added since gets a full review that round, while those already covered stay
  held to the change since the baseline. Both are unreferenced objects: git prunes them after
  about two weeks, after which `--prior` exits 2 and you start again at round 1.
- `scope` is what reviewers were shown: `full` (the whole change, every round 1)
  or `delta` (only what changed since `baseline`). `scope_reason` says why, in
  words: a reviewer that failed or joined, or a rebase onto a start that changed
  the change's own files, makes a later round `full`. Findings carry over either way.
- `last_id` is the highest finding number assigned so far; ids are never reused.
- `stopped` is `null` for a review that ran. Anything else (`round_cap`, `usage`,
  `config`) means no reviewer ran, and such a document is refused as `--prior`.
- `findings[]` holds every finding still tracked, from all rounds, in id order.
  dootsabha sets `id`, `raised_by`, `status`, `round_raised`, `reached`, `votes`,
  and `dismiss_reason` (present only on a dismissed finding), and keeps `line`
  current as later fixes move the code.
- `reviewers[].notes` is free text from each reviewer. It never affects the verdict.
- `reviewers[].parse` is `ok`, `failed` (no answer in the schema, even after one
  repair call; `raw_text` holds what it said) or `not_run`.
- The findings are a union. Two reviewers reporting the same bug produce two
  findings; nothing is dropped or merged.

## Statuses

| Status | Set by | Blocks at `--fail-on`? |
|---|---|---|
| `open` | raised this round | yes |
| `still_open` | a reviewer said so, nobody mentioned it, or a reviewer said `closed` but the fix did not come within 10 lines of the finding | yes |
| `closed` | a reviewer said `closed`, and `reached` is true: some round's change since the finding was raised came within 10 lines of it, or deleted its file | no |
| `unverified` | every reviewer that mentioned it said it cannot tell, or it was closed in a round where a reviewer failed (held until a complete round confirms the close) | makes the verdict `INCOMPLETE` |
| `dismissed` | `--dismiss` | no, in every later round |

Votes combine as: any `still_open` wins, then `closed` (subject to the 10-line
check), then `unverified`. A dismissed finding is never re-asked; a closed one is
re-asked (as `unverified`) when a later change comes within 10 lines of it. A
fix made far from the finding (another file, a caller) cannot close it: dismiss
it with the reason. Carried findings keep their line numbers current: each round
moves them through the change since the last.

## Scope

- **Round 1:** a finding on a file the diff does not change goes to
  `out_of_scope[]`.
- **Round 2+:** a new finding goes to `out_of_scope[]` unless its line is within
  1 line of a hunk the fix changed. This is what makes rounds converge: the area
  a blocker can come from shrinks to the fix itself.
- A file changed with no text lines (a mode change, a binary) is in the diff,
  but no line of it counts as touched.
- `out_of_scope[]` is per round. It is shown, never blocks, and does not carry over.
- A round with no change since the last complete one calls no agent when nothing
  is unresolved; otherwise reviewers re-check the open findings against the files
  as they are. A round that only dismisses the last blockers is free.

## Following a change

| Between rounds you | Round N+1 |
|---|---|
| committed a fix on top, or amended or squashed | delta: what changed since the reviewed tree |
| rebased onto a start that changed **other** files | delta: the reviewed change is replayed onto the new start (`git merge-tree`), so only your new edits are sent; how they meet the new start's work is not re-reviewed |
| rebased onto a start that changed **the change's own** files | `scope: "full"`: the whole change is shown again; only lines you changed since can raise blockers or close findings |
| pointed `--prior` at another change (no file in common, reviewed tree not in its history) | exit 2 |
| reran a range whose end did not move while your checkout moved on | exit 2, naming the `--diff` to run |
| rebased onto a start that renamed a finding's file | the finding can't close at its old path; dismiss it with the reason |

## Where reviewers read

A working-tree diff is reviewed in your checkout. A range `A..B` is checked out
in a throwaway repository under your cache directory
(`~/Library/Caches/dootsabha/checkouts`, `~/.cache/dootsabha/checkouts`; never a
temp dir, where grok's sandbox can write) that borrows your objects read-only
(git alternates), and deleted afterwards, a signal included. No ref, index, config
or worktree registration is written to your repository (only, after a rebase,
unreferenced objects from replaying the reviewed change, which `git gc` prunes), and
its local config, hooks, filters and sparse patterns don't apply there; LFS
files stay pointers, and submodules and ignored files are absent. Your files and
index may change meanwhile: `meta.checkout_changed` lists what did, so you can
tell a reviewer's write from your own. Your `.git` may not: a change to
its HEAD file (switching branch), config, hooks or info sets `tree_changed`.
A run killed with SIGKILL can leave a checkout behind; delete it.

## Reviewers

| Agent | How it is kept read-only | How the prompt travels |
|---|---|---|
| codex | `--sandbox read-only` | stdin |
| claude | `--tools Read,Grep,Glob` (no other tool exists), `--permission-mode dontAsk`, `--strict-mcp-config`, `--setting-sources user` (a reviewed branch's `.claude/settings.json` hooks never load) | stdin |
| grok | `--sandbox read-only` (allows temp-dir writes by design), `--no-memory` (its cross-session memory made it review an earlier version) | a private temp file |
| agy | `--settings` for that session: reads of the checkout allowed; writes, commands, web and MCP denied, in place of your own rules. A read elsewhere is refused and ends its review. `--sandbox`. Runs outside the checkout, so a reviewed branch's hooks never load. Needs agy 1.5.8+ | stdin, as a stream-json event |

The diff is in the prompt, so no agent needs tools to see it. The prompt never
appears in argv, where any local user could read it with `ps`. In review mode a
reviewer's argv is fixed: flags from your config are not passed (codex keeps its
reasoning effort), so no config can widen what a reviewer may do. Anything a
reviewer leaves running is killed when it returns. Every reviewer is covered by
the tree check on the checkout it reads (yours, or a range's temporary one): its
files, its index (a staged hunk would land in your next commit), its HEAD and
branch, and git's config, hooks and info files, before and after the run. Any
difference sets
`meta.tree_changed`, adds a `tree_check` error, and makes the verdict
`INCOMPLETE` or `FIX`, never `SHIP`. dootsabha runs its own git commands with
hooks disabled.

**Limits:** files inside a git submodule are not checked, nor ignored files, nor
branches and tags other than this checkout's (they are shared with every
worktree, so another worktree's commit would look like a reviewer's). A write is
detected after the fact, not undone. Closing is a heuristic: once a fix has come
within 10 lines of a finding, a later `closed` vote closes it even if that fix
was a nearby edit to something else.

## Errors and exit codes

`errors[]` entries are `{provider, stage, kind, scope?, message}`. `kind` is
`provider`, `timeout`, `usage` or `config`; `scope` (`invocation` or `session`)
says which budget a timeout hit. `stage: "tree_check"` reports a changed tree.
`agy was refused permission to use Bash, …` names the tool an agent stopped on
(agy, claude and codex report it; grok does not).

| Exit | When |
|---|---|
| 0 | the review completed, whatever the verdict |
| 5 | a reviewer failed or gave no usable answer, or the tree changed; the rest of the findings are there |
| 4 | a reviewer timed out (outranks 3 and 5) |
| 3 | no reviewer gave a usable answer (outranks 5, even when the tree also changed: check `meta.tree_changed`) |
| 2 | bad flags or range; a range whose fresh checkout a filter rewrites; empty diff; diff over the cap; `--prior` from another change, refused, unreadable or pruned; a rerun range round that would review nothing while your checkout moved on; a review file or stdout inside the working tree; the round cap (`meta.stopped: "round_cap"`, no agent called) |
| 6 | config error |

Every exit, including 2, writes one JSON document under `--json`.
