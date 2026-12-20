package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/indrasvat/dootsabha/internal/core"
)

// Pinned invocation policy for grok. These are enforced by the provider and
// stripped from user config, because each one is load-bearing:
//
//   - streaming-messages-json: `--output-format json` concatenates every assistant
//     text block (tool-call preambles included) into `.text` with no separator.
//   - read-only sandbox: `--cwd` restricts nothing; without a sandbox grok has been
//     observed reading outside the working directory.
//   - --no-plan: plan mode returns a *plan* instead of the answer.
const (
	grokOutputFormat   = "streaming-messages-json"
	grokSandbox        = "read-only"
	grokPermissionMode = "bypassPermissions"
	grokDefaultEffort  = "high"
	grokDefaultBinary  = "grok"
)

// GrokDefaultModel is the single source of truth for grok's default model.
// The plugin's advertised capabilities and the extension-context defaults both
// read it rather than repeating the literal — duplicated model ids are how
// `status` ends up claiming one model while `--agent grok` runs another.
//
// The viper default in internal/core cannot import this (core is below
// providers), and configs/default.yaml is a static file; both are covered by
// TestGrokDefaultModelSourcesAgree instead.
const GrokDefaultModel = "grok-4.6"

// grokPinnedValueFlags take an argument; grokPinnedBoolFlags do not. Both are
// removed from config-supplied flags so a stray entry cannot break parsing or
// reopen the containment hole.
var (
	grokPinnedValueFlags = []string{
		"--output-format", "--sandbox", "--permission-mode",
		"-m", "--model", "-p", "--single", "--prompt-file", "--cwd", "--max-turns",
	}
	grokPinnedBoolFlags = []string{
		"--verbatim", "--plan", "--no-plan",
		"--always-approve", "--no-subagents", "--no-auto-update",
	}
	grokEffortFlags = []string{"--reasoning-effort", "--effort"}
)

// GrokProvider invokes the xAI Grok CLI (`grok`) and parses its NDJSON stream.
//
// grok supplies the richest telemetry of any दूतसभा provider: content, session id,
// token breakdown and cost. It is run with an isolated HOME so it does not inherit
// the caller's Claude Code harness (skills, hooks, MCP servers, CLAUDE.md).
type GrokProvider struct {
	cfg    *core.Config
	runner Runner
}

// NewGrokProvider constructs a GrokProvider backed by cfg and runner.
// Pass *core.SubprocessRunner as runner for production use.
func NewGrokProvider(cfg *core.Config, runner Runner) *GrokProvider {
	return &GrokProvider{cfg: cfg, runner: runner}
}

// Name returns the provider identifier.
func (p *GrokProvider) Name() string { return "grok" }

// Invoke runs the grok CLI and returns the parsed response.
func (p *GrokProvider) Invoke(ctx context.Context, prompt string, opts InvokeOptions) (*ProviderResult, error) {
	pc := p.providerConfig()

	model := pc.Model
	if opts.Model != "" {
		model = opts.Model
	}

	effort, rest := extractGrokEffort(pc.Flags)
	rest = stripPinnedFlags(rest)

	// grok is always sandboxed read-only, so review mode only moves the prompt
	// off argv: into a private file grok opens itself.
	promptArgs := []string{"-p", prompt}
	if opts.ReadOnly {
		path, cleanup, err := privateFile("grok-prompt", []byte(prompt))
		if err != nil {
			return nil, fmt.Errorf("grok invoke: %w", err)
		}
		defer cleanup()
		// --no-memory: grok's cross-session memory (in the real GROK_HOME,
		// which auth needs) made it review the code as an earlier round saw
		// it, not the files in front of it. A review must be independent.
		promptArgs = []string{"--prompt-file", path, "--no-memory"}
		rest = dropFlags(rest, nil, []string{"--no-memory"})
	}
	args := append(promptArgs, //nolint:gocritic // promptArgs is built for this call alone
		"--output-format", grokOutputFormat,
		"-m", model,
		"--reasoning-effort", effort,
		"--sandbox", grokSandbox,
		"--permission-mode", grokPermissionMode,
		"--always-approve",
		"--no-plan",
		"--no-subagents",
		"--no-auto-update",
	)
	if opts.MaxTurns > 0 {
		args = append(args, "--max-turns", strconv.Itoa(opts.MaxTurns))
	}
	if opts.Schema != nil {
		args = append(args, "--json-schema", string(opts.Schema))
		rest = dropFlags(rest, []string{"--json-schema"}, nil)
	}
	args = append(args, rest...)

	env, err := grokIsolatedEnv(os.Environ())
	if err != nil {
		return nil, fmt.Errorf("grok invoke: %w", err)
	}
	env = append(slices.DeleteFunc(env, func(kv string) bool {
		return strings.HasPrefix(kv, grokRetryDeadlineEnv+"=")
	}), grokRetryDeadlineEnv+"="+grokRetryDeadline(ctx))

	slog.Debug("grok invoke", "binary", pc.Binary, "model", model, "effort", effort, "prompt_len", len(prompt))
	runOpts := []core.RunOption{core.WithEnv(env)}
	if opts.ReadOnly {
		runOpts = append(runOpts, core.WithReapGroup())
	}
	binary, runOpts, err := inReviewDir(pc.Binary, opts, runOpts)
	if err != nil {
		return nil, fmt.Errorf("grok invoke: %w", err)
	}
	res, err := p.runner.Run(ctx, binary, args, runOpts...)
	if err != nil {
		if res != nil && errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("grok invoke: %w (%s)", err, grokProgress(res.Stdout))
		}
		return nil, fmt.Errorf("grok invoke: %w", err)
	}

	last := parseGrokNDJSON(res.Stdout)

	// No usable result event: fall back to exit code / stderr for a diagnosis.
	if last == nil {
		if res.ExitCode != 0 {
			return nil, fmt.Errorf("grok: %s", grokFailureMessage(res))
		}
		return nil, fmt.Errorf("grok invoke: no result event in stream")
	}

	// A runtime error is still type=="result" — discriminate on is_error.
	// Provider failure wins over any content seen earlier in the stream.
	if last.IsError {
		return nil, last.failure(res)
	}
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("grok: %s", grokFailureMessage(res))
	}
	content := last.Result
	if opts.Schema != nil && hasJSON(last.StructuredOutput) {
		content = string(last.StructuredOutput) // the answer, even when the text result is empty
	}
	if strings.TrimSpace(content) == "" {
		return nil, fmt.Errorf("grok invoke: empty response")
	}
	result := &ProviderResult{
		Content:   content,
		Duration:  res.Duration,
		CostUSD:   last.TotalCostUSD,
		TokensIn:  last.Usage.InputTokens,
		TokensOut: last.Usage.OutputTokens,
		SessionID: last.SessionID,
		Model:     model, // overwritten below by the modelUsage key when present
	}
	// The modelUsage key is the *backend* model id and deliberately differs from
	// the -m value (e.g. "grok-4.6-build" vs "grok-4.6").
	for name, mu := range last.ModelUsage {
		result.Model = name
		if mu.InputTokens > 0 {
			result.TokensIn = mu.InputTokens
		}
		if mu.OutputTokens > 0 {
			result.TokensOut = mu.OutputTokens
		}
		break
	}

	return result, nil
}

// HealthCheck runs `grok --version` to verify the binary is present.
func (p *GrokProvider) HealthCheck(ctx context.Context) (*HealthStatus, error) {
	pc := p.providerConfig()

	res, err := p.runner.Run(ctx, pc.Binary, []string{"--version"})
	if err != nil {
		return &HealthStatus{Healthy: false, Error: err.Error()}, nil
	}
	if res.ExitCode != 0 {
		// Always carry a reason — a blank Error renders an unexplained red row.
		return &HealthStatus{Healthy: false, Error: grokFailureMessage(res)}, nil
	}

	return &HealthStatus{
		Healthy: true,
		// "grok 0.2.118 (1e1687c1cf6a) [stable]" -> "0.2.118"
		CLIVersion: parseVersion(strings.TrimSpace(string(res.Stdout))),
		Model:      pc.Model,
		AuthValid:  true,
	}, nil
}

// grokUsage is the token block on a streaming result event.
type grokUsage struct {
	InputTokens              int `json:"input_tokens"` // uncached only — not full prompt size
	OutputTokens             int `json:"output_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
}

// grokModelUsage is the per-backend-model breakdown, keyed by backend model id.
type grokModelUsage struct {
	InputTokens  int     `json:"inputTokens"`
	OutputTokens int     `json:"outputTokens"`
	CostUSD      float64 `json:"costUSD"`
}

// grokResult is the final `type:"result"` line of the streaming-messages-json
// stream. Verified against grok 0.2.118 and re-verified on 1.0.5 / grok-4.6 —
// the shape did not change. Note it is used for BOTH success and failure: an
// error carries is_error=true, subtype="error_during_execution", a populated
// errors[] array, and NO result field.
//
// total_cost_usd may be omitted upstream; CostUSD is a plain float64 and makes no
// claim to distinguish "unreported" from "zero". (total_cost_usd_ticks exists only
// in `--output-format json`, which दूतसभा does not use.)
type grokResult struct {
	Type         string                    `json:"type"`
	Subtype      string                    `json:"subtype"`
	IsError      bool                      `json:"is_error"`
	Result       string                    `json:"result"`
	SessionID    string                    `json:"session_id"`
	TotalCostUSD float64                   `json:"total_cost_usd"`
	Usage        grokUsage                 `json:"usage"`
	ModelUsage   map[string]grokModelUsage `json:"modelUsage"`
	Errors       []string                  `json:"errors"`
	// StructuredOutput is the --json-schema answer. snake_case here; grok's
	// `--output-format json` spells it structuredOutput (verified on 1.0.92).
	StructuredOutput json.RawMessage `json:"structured_output"`
}

// failure classifies an is_error result from its structure, never its wording:
//
//   - errors[] carries a JSON object with an error_kind (grok's runtime errors,
//     e.g. "Internal error: {…, \"error_kind\": \"retry_deadline\"}"): the kind
//     leads and the object's message follows, instead of the raw JSON blob.
//   - an empty session_id: grok failed before it opened a session — sign-in,
//     config, sandbox — so the model was never reached.
//   - anything else is reported as grok wrote it.
//
// The message falls back to the subtype and then stderr, so the user is never
// handed a bare "error".
func (r *grokResult) failure(res *core.SubprocessResult) error {
	msgs := make([]string, 0, len(r.Errors))
	kind := ""
	for _, e := range r.Errors {
		if k, m, ok := grokErrorKind(e); ok {
			kind, e = k, m
		}
		msgs = append(msgs, e)
	}
	msg := strings.TrimSpace(strings.Join(msgs, "; "))
	switch {
	case msg == "" && r.Subtype != "":
		msg = r.Subtype
	case msg == "":
		msg = grokFailureMessage(res)
	}
	switch {
	case kind != "":
		return fmt.Errorf("grok %s: %s", kind, msg)
	case r.SessionID == "":
		return fmt.Errorf("grok failed before starting a session: %s", msg)
	default:
		return fmt.Errorf("grok: %s", msg)
	}
}

// grokErrorKind parses an errors[] entry of the form "<label>: {json}" whose
// object names an error_kind, returning the kind and the object's message.
func grokErrorKind(e string) (kind, msg string, ok bool) {
	i := strings.IndexByte(e, '{')
	if i < 0 {
		return "", "", false
	}
	var obj struct {
		Message   string `json:"message"`
		ErrorKind string `json:"error_kind"`
	}
	if json.Unmarshal([]byte(e[i:]), &obj) != nil || obj.ErrorKind == "" {
		return "", "", false
	}
	if obj.Message == "" {
		obj.Message = e
	}
	return obj.ErrorKind, obj.Message, true
}

// grokProgress says what grok had done when dootsabha's own budget cut it off,
// so a slow-but-working run is not mistaken for a hang. It counts the model
// responses and tool calls in the partial stream; the session preamble alone
// is not output (grok defers it to its first real line, but a 0-response
// stream is still a run that never got an answer back from the model).
func grokProgress(stdout []byte) string {
	responses, tools := 0, 0
	for line := range bytes.SplitSeq(stdout, []byte("\n")) {
		var ev struct {
			Type    string `json:"type"`
			Message struct {
				Content []struct {
					Type string `json:"type"`
				} `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(bytes.TrimSpace(line), &ev) != nil || ev.Type != "assistant" {
			continue
		}
		responses++
		for _, c := range ev.Message.Content {
			if c.Type == "tool_use" {
				tools++
			}
		}
	}
	if responses == 0 {
		return "grok wrote no output"
	}
	return fmt.Sprintf("grok was still working: %d model responses, %d tool calls, no answer yet", responses, tools)
}

// grokRetryDeadlineEnv is grok's headless retry deadline (grok ≥1.0.116): a
// model call that goes this many seconds without output ends the run with
// exit 1, and silent high-effort thinking is no output. Its 300 s default ends
// calls dootsabha still has budget for — and turns a budget question (exit 4,
// "raise --timeout") into a provider failure (exit 3, "try another agent").
const grokRetryDeadlineEnv = "GROK_HEADLESS_RETRY_DEADLINE_SECS"

// grokRetryDeadlineMargin keeps dootsabha's timer first, so it owns the exit
// code; it clears the SIGTERM→grace→SIGKILL sequence (5 s by default). Same
// reasoning as agyPrintTimeoutMargin.
const grokRetryDeadlineMargin = 30 * time.Second

// grokRetryDeadline returns the call's remaining window plus the margin, in
// whole seconds (rounded up), or "0" — grok's "off" — for an unbounded call,
// which must not pick up a 300 s bound the caller never asked for.
func grokRetryDeadline(ctx context.Context) string {
	deadline, ok := ctx.Deadline()
	if !ok {
		return "0"
	}
	window := time.Until(deadline) + grokRetryDeadlineMargin
	return strconv.Itoa(int(math.Ceil(window.Seconds())))
}

// grokFailureMessage prefers stderr, falling back to the exit code.
func grokFailureMessage(res *core.SubprocessResult) string {
	if msg := strings.TrimSpace(string(res.Stderr)); msg != "" {
		return msg
	}
	return fmt.Sprintf("exit code %d", res.ExitCode)
}

// parseGrokNDJSON returns the last `type:"result"` event in the stream, or nil.
//
// Malformed and non-result lines are skipped defensively — the stream also carries
// system/assistant/user events. Uses bytes.Split rather than bufio.Scanner because
// real review results exceed Scanner's 64KB token limit (see parseCodexJSONL).
func parseGrokNDJSON(data []byte) *grokResult {
	var last *grokResult
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var ev grokResult
		if err := json.Unmarshal(line, &ev); err != nil {
			continue // malformed line — skip
		}
		if ev.Type == "result" {
			cur := ev
			last = &cur // last result wins
		}
	}
	return last
}

// providerConfig returns the grok ProviderConfig merged over built-in defaults.
//
// Unlike its sibling providers this is nil-safe and merges field-by-field, so a
// nil *core.Config or a partial `providers.grok` block cannot blank out the
// binary name or the pinned model.
func (p *GrokProvider) providerConfig() core.ProviderConfig {
	def := core.ProviderConfig{
		Binary: grokDefaultBinary,
		Model:  GrokDefaultModel,
	}
	if p.cfg == nil {
		return def
	}
	pc, ok := p.cfg.Providers["grok"]
	if !ok {
		return def
	}
	if pc.Binary == "" {
		pc.Binary = def.Binary
	}
	if pc.Model == "" {
		pc.Model = def.Model
	}
	return pc
}

// extractGrokEffort pulls --reasoning-effort/--effort out of flags, returning the
// requested effort (defaulting to high) and the remaining flags. Effort is
// user-tunable, so config wins — it is not a pinned correctness flag.
func extractGrokEffort(flags []string) (effort string, rest []string) {
	effort = grokDefaultEffort
	rest = make([]string, 0, len(flags))
	for i := 0; i < len(flags); i++ {
		f := flags[i]
		matched := false
		for _, ef := range grokEffortFlags {
			switch {
			case f == ef:
				// Only consume the next token when it is a real value. Treating a
				// following flag as the value would both set a nonsense effort and
				// silently drop that flag.
				if i+1 < len(flags) && !isFlagToken(flags[i+1]) {
					// Consume it either way — leaving a blank behind would forward
					// it as a stray positional — but a blank is not an effort level.
					setGrokEffort(&effort, flags[i+1])
					i++
				}
				matched = true
			case strings.HasPrefix(f, ef+"="):
				setGrokEffort(&effort, strings.TrimPrefix(f, ef+"="))
				matched = true
			}
			if matched {
				break
			}
		}
		if !matched {
			rest = append(rest, f)
		}
	}
	return effort, rest
}

// setGrokEffort assigns v as the effort unless it is unusable.
//
// Two rejections, both falling back to the default:
//
//   - Blank. `--reasoning-effort ""`, `--reasoning-effort=` and
//     `--reasoning-effort " "` all mean "no level given"; forwarding the blank
//     makes the real CLI reject the entire invocation with "unknown effort
//     level" and dootsabha exits 3 without ever reaching the model.
//   - Flag-shaped. The space form already refuses to eat a following flag as its
//     value; the equals form used to accept one, so `--reasoning-effort=-x` put
//     a leading-dash token where grok expects a level, and
//     `--reasoning-effort=--sandbox=danger-full-access` smuggled a pinned flag
//     into argv. Inert in practice (grok is clap-based and refuses
//     hyphen-leading option values, and the pinned --sandbox still wins on
//     last-wins), but containment should not lean on the downstream parser.
//
// dootsabha deliberately does NOT validate the level itself — the CLI rejects an
// unknown one with a clear message, and hard-coding an allowlist would need a
// code change every xAI release.
func setGrokEffort(effort *string, v string) {
	// Assign the TRIMMED value, not the raw one: checking TrimSpace but storing v
	// let `--reasoning-effort=" xhigh "` reach argv with its padding, which grok
	// rejects. Trimming honours the level the user meant instead of silently
	// falling back to a different one.
	t := strings.TrimSpace(v)
	if t == "" || isFlagToken(t) {
		return
	}
	*effort = t
}

// stripPinnedFlags removes provider-controlled flags (and their values) from
// config-supplied flags, so user config can never override the pinned policy.
func stripPinnedFlags(flags []string) []string {
	out := make([]string, 0, len(flags))
	for i := 0; i < len(flags); i++ {
		f := flags[i]
		if skipped, consumesValue := matchPinned(f); skipped {
			// Only swallow the next token when it is a value, not another flag —
			// otherwise `["--sandbox", "--keep-me"]` silently drops --keep-me.
			if consumesValue && !strings.Contains(f, "=") && i+1 < len(flags) && !isFlagToken(flags[i+1]) {
				i++ // drop the flag's value too
			}
			continue
		}
		out = append(out, f)
	}
	return out
}

// isFlagToken reports whether tok looks like a flag rather than a flag's value.
// A bare "-" is a conventional stdin placeholder, so it counts as a value.
func isFlagToken(tok string) bool {
	return len(tok) > 1 && tok[0] == '-'
}

// matchPinned reports whether f is a pinned flag and whether it takes a value.
func matchPinned(f string) (pinned, consumesValue bool) {
	name := f
	if before, _, ok := strings.Cut(f, "="); ok {
		name = before
	}
	if slices.Contains(grokPinnedValueFlags, name) {
		return true, true
	}
	if slices.Contains(grokPinnedBoolFlags, name) {
		return true, false
	}
	// Attached short-option form. grok is clap-based, so `-mgrok-9` parses as
	// `-m grok-9` — verified against the real binary. Splitting on "=" alone
	// misses it, and the stray flag then reaches grok and breaks the whole
	// invocation ("the argument '--model <MODEL>' cannot be used multiple
	// times"). The value is attached, so no following token is consumed.
	for _, sf := range grokPinnedValueFlags {
		if len(sf) == 2 && sf[0] == '-' && sf[1] != '-' && len(f) > 2 && strings.HasPrefix(f, sf) {
			return true, false
		}
	}
	return false, false
}

var (
	grokHomeOnce sync.Once
	grokHomeDir  string
	grokHomeErr  error
)

// grokEmptyHome returns a process-wide, harness-free directory used as $HOME for
// grok. Created 0700 via MkdirTemp, so it is race-safe and unpredictable. Only
// the first call's realHome is used — the process's HOME does not change.
func grokEmptyHome(realHome string) (string, error) {
	grokHomeOnce.Do(func() {
		dir, err := os.MkdirTemp("", "dootsabha-grok-home-")
		if err != nil {
			grokHomeErr = fmt.Errorf("create isolated grok HOME: %w", err)
			return
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			// Don't leak the directory when we refuse to use it.
			_ = os.RemoveAll(dir)
			grokHomeErr = fmt.Errorf("chmod isolated grok HOME: %w", err)
			return
		}
		if err := anchorGrokRuntimeSockets(dir, realHome); err != nil {
			_ = os.RemoveAll(dir)
			grokHomeErr = err
			return
		}
		grokHomeDir = dir
	})
	return grokHomeDir, grokHomeErr
}

// grokIsolatedEnv rewrites base so grok cannot inherit the caller's Claude Code
// harness. grok discovers ~/.claude/** off $HOME, so pointing HOME at a private
// directory severs skills, agents, plugins, MCP servers, hooks and CLAUDE.md
// injection in one move — while GROK_HOME keeps auth working.
//
// Measured effect: 6 MCP servers -> 0, 53 hooks -> 0, input tokens 22066 -> 13431.
//
// The real grok home MUST be resolved from base before HOME is overridden.
func grokIsolatedEnv(base []string) ([]string, error) {
	realHome := envLookup(base, "HOME")
	realGrokHome := envLookup(base, "GROK_HOME")
	if realGrokHome == "" && realHome != "" {
		realGrokHome = filepath.Join(realHome, ".grok")
	}

	emptyHome, err := grokEmptyHome(realHome)
	if err != nil {
		return nil, err
	}

	out := make([]string, 0, len(base)+2)
	for _, kv := range base {
		switch {
		case strings.HasPrefix(kv, "HOME="), strings.HasPrefix(kv, "GROK_HOME="):
			continue // replaced below
		default:
			out = append(out, kv)
		}
	}
	out = append(out, "HOME="+emptyHome)
	if realGrokHome != "" {
		out = append(out, "GROK_HOME="+realGrokHome)
	}
	return out, nil
}

// grokRuntimeSocketDirs are the home-relative entries of grok's read-only
// runtime-socket deny list (~/.docker/run/docker.sock and
// ~/.docker/desktop/docker.sock as of grok 1.0.70). grok anchors them at $HOME
// and refuses to start when /var/run/docker.sock links outside the list — so a
// bare isolated HOME broke every call on a machine with Docker Desktop's link
// (#31). Only these directories are carried over: the rest of ~/.docker
// (config.json credential helpers, the mcp toolkit) stays out of grok's HOME.
var grokRuntimeSocketDirs = []string{".docker/run", ".docker/desktop"}

// anchorGrokRuntimeSockets links each grokRuntimeSocketDirs entry that is a
// directory under realHome into isoHome. Anything else — missing, a file or a
// dangling link (grok refuses to start on those), an unsearchable or relative
// HOME — is skipped; if grok needed that anchor it still refuses, naming it.
// Failing to write inside isoHome, which this process just created, is a fault.
func anchorGrokRuntimeSockets(isoHome, realHome string) error {
	if !filepath.IsAbs(realHome) {
		return nil
	}
	for _, rel := range grokRuntimeSocketDirs {
		target := filepath.Join(realHome, rel)
		if info, err := os.Stat(target); err != nil || !info.IsDir() {
			slog.Debug("grok: runtime-socket dir not carried over", "path", target, "err", err)
			continue
		}
		link := filepath.Join(isoHome, rel)
		if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
			return fmt.Errorf("isolated grok HOME: %w", err)
		}
		if err := os.Symlink(target, link); err != nil {
			return fmt.Errorf("isolated grok HOME: %w", err)
		}
	}
	return nil
}

// envLookup returns the value of key in a KEY=VALUE slice, or "".
func envLookup(env []string, key string) string {
	prefix := key + "="
	for _, kv := range env {
		if after, ok := strings.CutPrefix(kv, prefix); ok {
			return after
		}
	}
	return ""
}
