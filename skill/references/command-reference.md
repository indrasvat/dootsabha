# Command Reference

Complete flag and output schema reference for all दूतसभा commands.

- [Provider matrix](#provider-matrix) — which agent reports tokens/cost, which are defaults
- [Global flags](#global-flags)
- [`council`](#council-sabha--सभा) — dispatch → peer review → synthesis
- [`consult`](#consult-paraamarsh--परामर्श) — query one agent
- [`review`](#review-sameeksha--समीक्षा) — `--diff`: read-only code review ([review-diff.md](review-diff.md)); prompt: author + reviewer
- [`refine`](#refine-sanshodhan--संशोधन) — sequential review + incorporation
- [`status`](#status-sthiti--स्थिति) — agent health
- [`config show`](#config-show-vinyaas--विन्यास) · [`config migrate`](#config-migrate)
- [`plugin list` / `inspect`](#plugin-list--inspect-vistaarak--विस्तारक)

Each command section lists: flags, pipeline, JSON output schema, exit codes.

## Provider Matrix

| Provider | Binary | Tokens | Cost | Session ID | Writes files? | In default council? |
|---|---|---|---|---|---|---|
| `claude` | `claude` | ✅ | ✅ | ✅ | yes | ✅ (standalone only) |
| `codex` | `codex` | ✅ | — | — | yes | ✅ |
| `agy` | `agy` | ✅ | — | ✅ | yes | ✅ |
| `grok` | `grok` | ✅ | ✅ | ✅ | read-only, except under temp dirs | ❌ **opt-in only** |

"Writes files?" is for `consult`, `council`, `refine` and `review <prompt>`. Under
`review --diff` codex, claude and grok run read-only, and every reviewer is covered
by a working-tree check (see [review-diff.md](review-diff.md#reviewers)).

`dootsabha config show --json` shows the models in effect, and `status --json`
shows each agent's.

**`agy`** is driven with `--output-format json`, so `tokens_in`, `tokens_out` and
`session_id` (its conversation id) are populated. `cost_usd` stays `0` — the
Antigravity CLI reports no cost, and दूतसभा does not estimate one.

Its model is a **display name**, not the id in column 1 of `agy models`; the
`(High|Medium|Low)` suffix selects reasoning effort, and `agy` rejects a separate
`--effort` for the lower tiers.

दूतसभा forwards its per-call budget to `agy --print-timeout`, so an agy timeout
exits **4** (raise the timeout) rather than **3** (try another agent). Without
that, agy's own 5m default would fire first on any `--timeout` above 5m and
report as an ordinary provider failure.

**`grok`** (xAI Grok CLI) is never selected automatically — pass `--agent grok`,
`--agents claude,codex,grok`, `--chair grok`, or `--reviewers codex,grok`.
Notes when using it:

- Reasoning effort defaults to `high`; override via `providers.grok.flags`
  (`--reasoning-effort xhigh|high|medium|low`). Its time goes into reasoning
  output, so effort is the one lever on its speed.
- दूतसभा never rewrites an explicitly configured `providers.grok.model`.
- It is the slowest agent: at high effort one review in three runs past 15m
  (p90 1276 s over 36 runs), so grok's calls get their own 25m window
  (`providers.grok.timeout`) while the others keep `timeout`. `--timeout` still
  sets every agent's window. A config `timeout` applies to grok too unless the
  config also sets `providers.grok.timeout` (the shipped skeleton does). Below
  25m, a grok timeout then names it: `(timeout 10m in <file> is shorter than
  grok's 25m default; raise it, or set providers.grok.timeout)`.
- दूतसभा forwards its per-call budget to grok's headless retry deadline
  (`GROK_HEADLESS_RETRY_DEADLINE_SECS`), the same way it forwards agy's. grok
  1.0.116 otherwise ends any model call that thinks silently for 300 s, which
  exits **3** for a call that still had budget.
- A grok failure names its kind: `grok retry_deadline: …` (grok's own
  `error_kind`), `grok failed before starting a session: …` (sign-in or config;
  the model was never reached), or `grok: …`. A timeout adds what grok had done:
  `grok was still working: 21 model responses, 34 tool calls, no answer yet`, or
  `grok had not returned a model response yet`. Neither means hung: one
  high-effort call has thought for 476 s before its first output.
- dootsabha runs grok **read-only** (`--sandbox read-only`) and with an isolated
  `$HOME`, so it cannot write files and does not inherit the caller's Claude Code
  skills, hooks, MCP servers, or `CLAUDE.md`.
- Correctness-critical flags (`--output-format`, `--sandbox`, `--permission-mode`,
  `-m`, `--no-plan`) are pinned by the provider and stripped from user config.

---

## Global Flags

| Flag | Short | Default | Description |
|------|-------|---------|-------------|
| `--json` | | `false` | Output as structured JSON |
| `--verbose` | `-v` | `0` | Verbosity level (-v=info, -vv=debug, -vvv=debug+source) |
| `--quiet` | `-q` | `false` | Suppress non-essential output |
| `--timeout` | | `15m` (grok `25m`) | Budget for ONE agent call — each call in a pipeline gets its own window |
| `--session-timeout` | | `75m` | Ceiling for the whole pipeline, across every call (0 = unbounded) |
| `--config` | | auto-detected | Path to config file (YAML) |

`--timeout` and `--session-timeout` are independent budgets. `review --timeout 8m
--session-timeout 20m` gives the author up to 8m and the reviewer up to 8m, while
the run as a whole cannot exceed 20m. Exit code `4` covers both; the message says
which fired (`invocation timeout after …` vs `session timeout after …`).

`consult`, `council`, `review` and `refine` also take `--progress-file <path>`
(env `DOOTSABHA_PROGRESS_FILE`): one JSON line per call start and finish, ending
with `run_finished` and the exit code. See [progress-file.md](progress-file.md).

## council (sabha / सभा)

Multi-agent deliberation with dispatch, peer review, and synthesis.

```bash
dootsabha council [flags] "<prompt>"
```

| Flag | Short | Default | Description |
|------|-------|---------|-------------|
| `--agents` | | `codex,agy` (inside Claude Code) / `claude,codex,agy` (standalone) | Comma-separated agent names |
| `--chair` | | from config (`claude`) | Agent for synthesis |
| `--rounds` | | from config (`1`) | Number of deliberation rounds (max 5) |
| `--parallel` | | `true` | Run dispatch in parallel |

### Pipeline

1. **Dispatch** — Send prompt to all agents (parallel or sequential)
2. **Peer Review** — Each agent reviews other agents' outputs (skipped if <2 succeed)
3. **Synthesis** — Chair agent synthesizes all responses and reviews into a final answer

### JSON Output Schema

Written directly (no envelope wrapper). All fields snake_case.

```json
{
  "dispatch": [{
    "provider": "string",
    "model": "string",
    "content": "string",
    "duration_ms": 0,
    "cost_usd": 0.0,
    "tokens_in": 0,
    "tokens_out": 0,
    "error": "string (omitted if success)"
  }],
  "reviews": [{
    "reviewer": "string",
    "reviewed": ["string"],
    "content": "string",
    "error": "string (omitted if success)"
  }],
  "synthesis": {
    "chair": "string",
    "chair_fallback": "string (omitted if no fallback)",
    "content": "string"
  },
  "meta": {
    "schema_version": 1,
    "strategy": "council",
    "duration_ms": 0,
    "total_cost_usd": 0.0,
    "total_tokens_in": 0,
    "total_tokens_out": 0,
    "providers": { "claude": "ok", "codex": "ok", "agy": "ok" }
  }
}
```

> **Note on `agy`:** `agy` contributes `tokens_in`/`tokens_out`, but its
> `cost_usd` is always `0` — the Antigravity CLI reports no cost. Only `claude`
> and `grok` contribute to `total_cost_usd`. Session IDs are **not** part of the
> council schema for any provider; `consult` exposes them, council does not.

### Exit Codes

Canonical table: [exit-codes.md](exit-codes.md). Command-specific:

`3` only when **every** agent failed. A peer-review or synthesis failure after a successful dispatch is `5` — the agent output is in the payload and usable.

## consult (paraamarsh / परामर्श)

Query a single AI agent.

```bash
dootsabha consult [flags] --agent <name> "<prompt>"
```

| Flag | Short | Default | Description |
|------|-------|---------|-------------|
| `--agent` | `-a` | (required) | Agent name: claude, codex, agy, or grok |
| `--model` | | from config | Override model for this invocation |
| `--max-turns` | | `0` (no limit) | Maximum agent turns |

### JSON Output Schema

Wrapped in envelope. Fields are PascalCase (no json tags on ProviderResult struct).
`Duration` is `time.Duration` in nanoseconds, not milliseconds.

```json
{
  "meta": { "schema_version": 1 },
  "data": {
    "Content": "string",
    "Model": "string",
    "Duration": 0,
    "CostUSD": 0.0,
    "TokensIn": 0,
    "TokensOut": 0,
    "SessionID": "string"
  }
}
```

Extract content: `jq -r '.data.Content'`

> **Note on `agy`:** `--agent agy` runs the Antigravity CLI with
> `--output-format json`, so `TokensIn`, `TokensOut` and `SessionID` (its
> conversation id) are populated. `CostUSD` is always `0` — agy reports no cost,
> and दूतसभा does not estimate one. Needs `agy` **1.1.8+**; on anything older
> `status` reports the provider unhealthy rather than failing every call.

### Exit Codes

Canonical table: [exit-codes.md](exit-codes.md). Command-specific:

Single agent, so there is no partial state: a provider failure is `3`.

## review (sameeksha / समीक्षा)

Two modes. **To review code, use `review --diff`**: independent read-only
reviewers, findings as data, a computed verdict, and `--prior` rounds that
re-check only the fix. Its flags, JSON and exit codes are in
[review-diff.md](review-diff.md).

```bash
dootsabha review --diff <rev|A..B|A...B> [--prior r1.json] [flags]
```

The prompt mode below has an author produce content and a reviewer critique it.

```bash
dootsabha review [flags] "<prompt>"
```

| Flag | Short | Default | Description |
|------|-------|---------|-------------|
| `--author` | | `codex` | Agent that produces output |
| `--reviewer` | | `claude` | Agent that reviews output |
| `--model` | | from config | Override model for both agents |

### Pipeline

1. **Author** generates output from the prompt
2. **Reviewer** reviews the author's output with context

### JSON Output Schema

Written directly (no envelope wrapper). All fields snake_case.

```json
{
  "author": {
    "provider": "string",
    "model": "string",
    "content": "string",
    "duration_ms": 0,
    "cost_usd": 0.0,
    "tokens_in": 0,
    "tokens_out": 0
  },
  "review": {
    "provider": "string",
    "model": "string",
    "content": "string",
    "duration_ms": 0,
    "cost_usd": 0.0,
    "tokens_in": 0,
    "tokens_out": 0
  },
  "meta": {
    "schema_version": 1,
    "strategy": "review",
    "duration_ms": 0,
    "total_cost_usd": 0.0,
    "total_tokens_in": 0,
    "total_tokens_out": 0,
    "providers": { "codex": "ok", "claude": "ok" }
  }
}
```

### Exit Codes

Canonical table: [exit-codes.md](exit-codes.md). Command-specific:

`3` if the **author** fails (nothing to review). A failed **reviewer** is `5` — the author's content is still in the payload.

## refine (sanshodhan / संशोधन)

Sequential review and incorporation pipeline.

```bash
dootsabha refine [flags] "<prompt>"
```

| Flag | Short | Default | Description |
|------|-------|---------|-------------|
| `--author` | | `claude` | Agent that produces and refines |
| `--reviewers` | | `codex,agy` | Comma-separated ordered reviewer list |
| `--anonymous` | | `true` | Anonymize reviewer identities in prompts |
| `--model` | | from config | Override model for all agents |

### Pipeline

1. **Author** generates v1 from prompt
2. For each reviewer in order:
   - **Reviewer** critiques current version
   - **Author** incorporates feedback → new version
3. Output contains full version history

### JSON Output Schema

Written directly (no envelope wrapper). All fields snake_case.

```json
{
  "versions": [{
    "version": 1,
    "provider": "string",
    "content": "string",
    "reviewer": "string (empty for v1)",
    "review": "string (empty for v1)",
    "duration_ms": 0,
    "cost_usd": 0.0,
    "tokens_in": 0,
    "tokens_out": 0
  }],
  "final": {
    "version": 0,
    "content": "string"
  },
  "meta": {
    "schema_version": 1,
    "strategy": "refine",
    "anonymous": true,
    "duration_ms": 0,
    "total_cost_usd": 0.0,
    "total_tokens_in": 0,
    "total_tokens_out": 0,
    "providers": { "claude": "ok", "codex": "ok", "agy": "ok" }
  }
}
```

> **Note on `agy`:** its `tokens_in` / `tokens_out` are reported like any other
> agent's; its `cost_usd` is always `0` — the Antigravity CLI reports no cost.

### Exit Codes

Canonical table: [exit-codes.md](exit-codes.md). Command-specific:

`5` if a reviewer fails; `4` if one times out (a deadline outranks a partial
result). Either way the versions produced so far are in the payload.

## status (sthiti / स्थिति)

Show health status of all configured agents.

```bash
dootsabha status [flags]
```

No command-specific flags.

### JSON Output Schema

Wrapped in envelope. Fields are PascalCase (no json tags on healthRow struct).

```json
{
  "meta": { "schema_version": 1 },
  "data": [{
    "Name": "string",
    "Healthy": true,
    "Version": "string",
    "Model": "string",
    "Reachable": "string",
    "Error": "string",
    "Installed": true
  }]
}
```

Extract healthy agents: `jq '[.data[] | select(.Healthy)] | length'`

`Installed` reports whether the provider's binary resolved on `$PATH`. It separates
the two reasons a provider can be unhealthy:

| `Healthy` | `Installed` | Meaning | STATUS column |
|---|---|---|---|
| `true` | `true` | usable (but see the quota caveat in SKILL.md) | `OK` |
| `false` | `false` | CLI not installed | `not installed (optional)` for opt-in agents, else `FAIL` |
| `false` | `true` | installed but broken — bad auth, crash, wrong version | `FAIL <reason>` |

An **opt-in** provider (`grok`) that is not installed does not fail the command —
`status` still exits 0. A required provider that is absent, or any provider that is
installed but broken, exits 5 while another is healthy, and 3 when none is.

### Exit Codes

Canonical table: [exit-codes.md](exit-codes.md). Command-specific:

`0` all usable · `5` degraded (some broken, at least one usable) · `3` nothing usable. An opt-in provider that is not installed is reported but does not degrade.

## config show (vinyaas / विन्यास)

View current configuration.

```bash
dootsabha config show [flags]
```

| Flag | Default | Description |
|------|---------|-------------|
| `--json` | `false` | Output as JSON |
| `--reveal` | `false` | Show sensitive values (tokens, keys) |
| `--commented` | `false` | Include field descriptions as YAML comments |

Every key, its meaning and its value in effect: `dootsabha config show --commented`.
A string, duration or true/false key can be overridden for one run from the environment as
`DOOTSABHA_` + the key in upper case with dots as underscores:

```bash
DOOTSABHA_PROVIDERS_GROK_MODEL=<model> DOOTSABHA_PROVIDERS_GROK_TIMEOUT=40m dootsabha council …
```

Two kinds of key cannot be set this way, because the environment supplies a string:
`council.rounds` fails validation (exit 6) — use `--rounds` or YAML; and a list
such as `providers.<name>.flags` loads as one string, with no error — set it in YAML.

### Exit Codes

Canonical table: [exit-codes.md](exit-codes.md). Command-specific:

`6` for a missing, unreadable or invalid config.

## config migrate

Migrate a stale `gemini` provider block in your config to the new `agy`
(Antigravity CLI) provider. The Gemini CLI is retired and is
replaced by `agy`. A timestamped backup is written to `<config>.bak` before any
changes are made.

```bash
dootsabha config migrate [flags]
```

| Flag | Default | Description |
|------|---------|-------------|
| `--dry-run` | `false` | Show what would change without writing |
| `--json` | `false` | Output the migration result as JSON |

### Exit Codes

Canonical table: [exit-codes.md](exit-codes.md). Command-specific:

`6` for a missing, unreadable or invalid config.

## plugin list / inspect (vistaarak / विस्तारक)

Discover and inspect plugins and extensions.

```bash
dootsabha plugin list [flags]
dootsabha plugin inspect <name> [flags]
```

### JSON Output Schema (list)

Wrapped in envelope:

```json
{
  "meta": { "schema_version": 1 },
  "data": [{
    "name": "string",
    "type": "string",
    "path": "string",
    "status": "string"
  }]
}
```

Type values: `plugin`, `extension`, `provider`, `strategy`, `hook`.
Status values: `installed`, `available`.
