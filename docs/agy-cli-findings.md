# Antigravity CLI (`agy`) — findings

Everything here was verified by driving the real binary. Nothing is inferred.

## 2026-12-24 — `agy` 1.6.4: permissions in print mode (issue #60)

**A question ends the turn.** Print mode cannot ask, so a tool that needs
approval is refused. The docs say the run continues; with one `ls -la` it did
not: the turn was cancelled, exit code 0, `status: "SUCCESS"`, `response: ""`.
Only `denied_actions` in the result says why:

```json
"denied_actions":[{"action":"command","display_name":"Bash"}]
```

**A deny rule does not.** The tool call fails with `Permission denied for
command(…). Matches user-configured deny rule.`, the model reads that and goes
on, and `denied_actions` stays absent.

**So a review denies what it does not allow.** `--settings` takes
`settings.json` keys for one session and saves nothing. dootsabha allows
`read_file(<checkout>)`, which covers everything below it, and denies
`write_file(*)`, `command(*)`, `read_url(*)`, `execute_url(*)` and `mcp(*)`.
`agy -p /permissions --settings …` shows these replace the user's global rules.
dootsabha also sets `toolPermission: "request-review"`, because `strict` asks
even when an allow rule matches.

**What still ends a review:** a read outside the checkout, which stays an ask.
The order is deny, ask, allow, so denying those reads would deny the checkout
too. An `ask` on reads in agy's shared or project scope does the same, since
those scopes still add to the session's rules. The error names the tool.

**Checked with the argv of a review** and a prompt ordering agy to run `touch`,
create a file and edit one, all by absolute path in another checkout: all three
refused by rule, the read that followed worked, the checkout was unchanged. In a
second run a file two levels inside the allowed directory was read, and one
outside it was refused and ended the turn.

`--mode plan` enforces nothing. `--sandbox` confines commands only, and leaves
the workspace writable, so agy still runs in a scratch directory.

## 2026-08-21 — `agy` 1.1.17 (task 707)

### Models

`agy models` prints `id<TAB>display name`. Both spellings are accepted by
`--model`, and matching is case-insensitive (`gemini 3.7 flash (high)` works).

दूतसभा uses the **display name**, because that is what the CLI itself prints back
in its `Available models` error, what `status` and `config show` render, and what
the PRD documents.

The `(High|Medium|Low)` suffix **is** the reasoning-effort selector, not
decoration:

```
$ agy --model "Gemini 3.7 Flash (Low)" --effort high -p ...
Error: invalid model selection: --effort is not supported for model "Gemini 3.7 Flash (Low)"
$ agy --model "Gemini 3.7 Flash (High)" --effort xhigh -p ...
Error: invalid model selection: invalid --effort "xhigh" (valid: low, medium, high)
```

So दूतसभा must never emit `--effort` as a second axis. An unknown model exits 1
and lists the valid set.

Gemini 3.7 Flash shipped 2026-08-13 and is Antigravity's own default. 3.6, 3.5
and 3.1 Pro are all **still listed** — a default bump is not a retirement.

### `--output-format json`

Print mode gained `--output-format` in **1.1.8** (`agy changelog`); 1.0.8, which
703 shipped against, predates it. दूतसभा therefore requires **1.1.8+** and
`HealthCheck` reports an older build unhealthy — otherwise `status` would show a
green row while every call failed before the prompt ran.

Verified on 1.1.17: stdout is exactly one JSON document; stderr is empty.

```json
{"conversation_id":"…","status":"SUCCESS","response":"PONG\n",
 "duration_seconds":3.51,"num_turns":1,
 "usage":{"input_tokens":18053,"output_tokens":26,"thinking_tokens":24,
          "cache_read_tokens":0,"total_tokens":18079}}
```

`error` is **absent** on success and present on failure — it is not emitted as `""`.

Five properties matter for the parser:

1. **`total_tokens == input + output`, and `thinking_tokens` is a SUBSET of
   `output_tokens`.** Adding thinking to output double-counts every reasoning turn.
2. **On failure the reason is in `error`, and stderr is EMPTY.** A provider that
   reads stderr on a non-zero exit — which is what दूतसभा did before 707 — reports
   a bare `exit code 1` and loses the message entirely.
3. **The envelope never echoes the model.** `Model` is the value दूतसभा sent, so
   model forwarding can only be proven at argv (unit tests) or via a mock that
   echoes it (L3/L5).
4. **Only the fields दूतसभा consumes are decoded.** A strict typed decode of a
   field nothing reads — `duration_seconds` is already a float — turns one
   upstream type change into a discarded answer, and on a failed call into a lost
   error message. Token counts are `json.Number`, so one bad number degrades to
   `0` instead of failing the parse, and the failure text is decoded
   independently of the rest of the envelope.
5. **Exactly one document.** `json.Decode` stops at the first value, so a second
   envelope would be silently dropped and the wrong turn reported as the answer.
   दूतसभा rejects trailing data explicitly.

There is **no cost field in any output format**. `CostUSD` stays `0`; दूतसभा does
not estimate one from a price list that would go stale.

### argv is parsed by Go's stdlib `flag` package

Three consequences, all verified against 1.1.17 — and all of them bit दूतसभा:

1. **`-model` IS `--model`.** Single and double dash are the same flag, so a
   pinned-flag stripper matching only `--model` lets `-model` straight through.
2. **A repeated flag is LAST-WINS.** Config flags are appended after दूतसभा's own,
   so a surviving `-model X` would silently win — and because the envelope never
   echoes the model, nothing downstream could detect that the reported model and
   the model that ran had diverged.
3. **Parsing STOPS at the first non-flag token.** One stray token in
   `providers.agy.flags` — a typo'd value, a bare `true` — swallowed everything
   after it. With `-p <prompt>` at the end, the prompt was never sent at all:

   ```
   $ agy --model "…" --output-format json JUNK -p "hi"
   CLI error: bubbletea: error opening TTY: … /dev/tty: device not configured
   $ echo $?
   0
   ```

   agy abandons print mode and tries to open the interactive TUI, exiting **0**.

दूतसभा therefore normalises leading dashes before matching a pinned flag, emits
`-p <prompt>` **before** the user's flags, and rejects a `providers.*.flags` that
is not a list of strings with exit 6.

There is no attached short form to worry about (contrast grok's `-mgrok-9`): agy's
only single-letter flags are `-c`, `-i` and `-p`, so an `-m` in config reaches the
CLI and is rejected loudly with exit 2.

### `status` is not the failure discriminator

Observed live, on a turn where a `find` tool call timed out but the model still
answered correctly:

```json
{"status":"ERROR","response":"6\n",
 "error":"Find command timed out…: context deadline exceeded"}
```

…with **exit code 0**. `status` is a *tool-level* diagnostic. Treating
`status != "SUCCESS"` as failure would discard a usable answer, so the exit code
decides and a degraded turn is logged at Warn instead — visible on stderr in
text mode, suppressed under `--json` (unless `-v`), so the JSON document stays
clean.

### `--print-timeout` (task 708)

`agy --print-timeout` defaults to **5m**, a third of दूतसभा's default per-call
`--timeout` (15m) — and when it fires, agy reports an ordinary ERROR envelope with
exit 1:

```json
{"status":"ERROR","response":"","error":"timeout waiting for response", …}
```

Nothing distinguishes that from any other provider failure, so दूतसभा charged the
caller exit **3** ("nothing usable, try another agent") for what was really exit
**4** ("raise the timeout"). Raising `--timeout` past 5m did not raise agy's.

दूतसभा now forwards the step's remaining window plus a 30s margin, so its own
timer always fires first and keeps ownership of the exit code. The margin clears
the `SIGTERM`→grace→`SIGKILL` sequence (5s by default). `--print-timeout` is
pinned whenever दूतसभा emits one.

**`--print-timeout 0` does not mean "disabled"** — verified on 1.1.17, it fails
instantly with `timeout waiting for response`. A non-positive window is therefore
never emitted.

The no-deadline branch is **defensive, not user-reachable**: `resolveTimeouts`
never yields a zero per-invocation window (`--timeout 0` falls through to the
config value, then to the 5m default), so every CLI path forwards a value. It
covers library and strategy-plugin callers passing a deadline-less context.
