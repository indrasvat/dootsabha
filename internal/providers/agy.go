package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/indrasvat/dootsabha/internal/core"
)

// AgyDefaultModel is the single source of truth for agy's default model.
//
// A display name, not the `agy models` id: both work, but this is the spelling
// the CLI echoes in its own error and that status/config show render. The
// (High|Medium|Low) suffix IS the effort selector — agy rejects --effort for the
// lower tiers, so दूतसभा never emits it as a second axis.
//
// The plugin and the extension context read this. The viper default (core cannot
// import providers) and configs/default.yaml cannot; TestAgyDefaultModelSourcesAgree
// guards those. Do not add a fifth copy.
const AgyDefaultModel = "Gemini 3.7 Flash (High)"

// agyMinVersion is the first agy release whose PRINT mode accepts
// --output-format (1.1.8, per `agy changelog`). Older builds reject the flag, so
// every invocation fails before the prompt runs — HealthCheck reports that rather
// than letting `status` show an incompatible install as healthy.
const agyMinVersion = "1.1.8"

// agyPrintTimeoutMargin pads the window दूतसभा forwards to `--print-timeout`.
//
// agy's own print timeout defaults to 5m — a third of दूतसभा's default `--timeout`
// — and when it fires agy emits an ordinary ERROR envelope with exit 1,
// indistinguishable from any other failure. दूतसभा would then charge the caller
// exit 3 ("nothing usable, try another agent") for what is really exit 4
// ("raise the timeout"). Forwarding the step's remaining window plus a margin
// keeps दूतसभा's own timer first, so it retains ownership of the exit code; the
// margin clears the SIGTERM→grace→SIGKILL sequence (5s by default).
const agyPrintTimeoutMargin = 30 * time.Second

// agyAlwaysPinned are the flags दूतसभा emits on EVERY call, normalised to their
// bare names. --model and --print-timeout are conditional and handled per call.
var agyAlwaysPinned = []string{"output-format", "p", "print", "prompt"}

// agyStatusSuccess marks a clean turn. Any other value is a tool-level
// diagnostic, not an invocation failure — see Invoke.
const agyStatusSuccess = "SUCCESS"

// AgyProvider invokes the Antigravity CLI (`agy`), Google's replacement for the
// sunset Gemini CLI, and parses its `--output-format json` envelope (1.1.17).
//
// JSON is not optional: in that mode agy writes failures to STDOUT and leaves
// stderr empty, so a text-mode reader loses the error message entirely. It also
// carries the conversation id and token counts.
//
// agy reports no cost and does not echo the model, so CostUSD stays 0 and Model
// is the value दूतसभा sent.
type AgyProvider struct {
	cfg    *core.Config
	runner Runner
}

// agyResponse is the JSON envelope from `agy --output-format json`.
//
// ONLY the fields दूतसभा consumes are declared. agy also emits duration_seconds,
// num_turns and usage.{thinking,cache_read,total}_tokens; decoding a field we
// never read puts it on the failure path, where one upstream type change would
// discard a good answer — and, on a failed call, the error text with it.
type agyResponse struct {
	ConversationID string   `json:"conversation_id"`
	Status         string   `json:"status"`
	Response       string   `json:"response"`
	Error          string   `json:"error"`
	Usage          agyUsage `json:"usage"`
	// DeniedActions names the tools print mode refused (agy 1.1.27+).
	DeniedActions json.RawMessage `json:"denied_actions"`
}

// emptyError explains a turn that exited 0 with no answer.
func (r *agyResponse) emptyError() error {
	if msg := strings.TrimSpace(r.Error); msg != "" {
		return fmt.Errorf("agy: %s", core.TruncateString(msg, agyErrorMaxBytes))
	}
	if err := refusedError("agy", refusedTools(r.DeniedActions, "display_name", "action")); err != nil {
		return err
	}
	return fmt.Errorf("agy invoke: empty response")
}

// agyUsage is agy's token accounting. Counts are json.Number so a float or an
// absurd value degrades that ONE number to 0 instead of failing the whole parse.
//
// thinking_tokens is deliberately absent: verified on 1.1.17, total == in+out and
// thinking is a SUBSET of output, so adding it double-counts every reasoning turn.
type agyUsage struct {
	InputTokens  json.Number `json:"input_tokens"`
	OutputTokens json.Number `json:"output_tokens"`
}

// agyCount converts a tolerated json.Number to int, yielding 0 for anything
// unusable. Bounded by MaxInt32 because the gRPC plugin narrows to int32.
func agyCount(n json.Number) int {
	if i, err := n.Int64(); err == nil {
		if i < 0 || i > math.MaxInt32 {
			return 0
		}
		return int(i)
	}
	f, err := n.Float64()
	if err != nil || math.IsNaN(f) || f < 0 || f > math.MaxInt32 {
		return 0
	}
	return int(f)
}

// agyErrorMaxBytes bounds a surfaced agy error. Generous, because agy's most
// common failure — an unknown model — answers itself by listing every valid model
// (~750 bytes), and cutting that removes the only actionable content. Still
// capped: the field is CLI-generated, but a hostile binary could flood it.
const agyErrorMaxBytes = 2048

// NewAgyProvider constructs an AgyProvider backed by cfg and runner.
// Pass *core.SubprocessRunner as runner for production use.
func NewAgyProvider(cfg *core.Config, runner Runner) *AgyProvider {
	return &AgyProvider{cfg: cfg, runner: runner}
}

// Name returns the provider identifier.
func (p *AgyProvider) Name() string { return "agy" }

// Invoke runs `agy --model <model> --output-format json -p <prompt>`.
//
// `status` is NOT the failure discriminator: a turn whose tool call failed but
// which still answered returns exit 0 + status "ERROR" + a populated response
// (observed live — a `find` hit its deadline, the answer was still right).
// Rejecting that would discard usable output. So:
//
//	exit != 0                     → failure; message from JSON `error`, else stderr
//	exit == 0, response non-empty → success; non-SUCCESS status logged, not fatal
//	exit == 0, response empty     → failure; JSON `error`, else the refused tools
func (p *AgyProvider) Invoke(ctx context.Context, prompt string, opts InvokeOptions) (*ProviderResult, error) {
	pc := p.providerConfig()

	model := pc.Model
	if opts.Model != "" {
		model = opts.Model
	}
	if opts.ReadOnly {
		return p.invokeReview(ctx, pc, model, prompt, opts)
	}
	printTimeout := agyPrintTimeout(ctx)

	// --model and --print-timeout are pinned only when दूतसभा actually emits one,
	// so clearing providers.agy.model — or running unbounded — leaves the user's
	// own flag as their control.
	conditional := make([]string, 0, 2)
	if model != "" {
		conditional = append(conditional, "model")
	}
	if printTimeout != "" {
		conditional = append(conditional, "print-timeout")
	}

	args := make([]string, 0, len(pc.Flags)+8)
	if model != "" {
		args = append(args, "--model", model)
	}
	args = append(args, "--output-format", "json")
	if printTimeout != "" {
		args = append(args, "--print-timeout", printTimeout)
	}
	// The prompt goes BEFORE the user's flags. agy parses argv with Go's stdlib
	// flag package, which STOPS at the first non-flag token — so one stray token
	// in `flags` (a typo'd value, a bare `true`) used to swallow `-p <prompt>`
	// entirely: agy then abandoned print mode and tried to open an interactive
	// TUI. Verified against 1.1.17.
	args = append(args, "-p", prompt)
	args = append(args, stripAgyPinnedFlags(pc.Flags, conditional...)...)

	slog.Debug("agy invoke", "binary", pc.Binary, "model", model, "prompt_len", len(prompt))
	res, err := p.runner.Run(ctx, pc.Binary, args)
	if err != nil {
		return nil, fmt.Errorf("agy invoke: %w", err)
	}

	if res.ExitCode != 0 {
		return nil, fmt.Errorf("agy: %s", agyFailureMessage(res.Stdout, res.Stderr, res.ExitCode))
	}
	resp, err := parseAgyJSON(res.Stdout)
	if err != nil {
		return nil, fmt.Errorf("agy invoke: %w", err)
	}

	content := strings.TrimSpace(resp.Response)
	if content == "" {
		return nil, resp.emptyError()
	}

	// A tool failed inside a still-usable turn. Warn is the default level in text
	// mode and is raised to Error under --json, so this reaches a human without
	// ever polluting the JSON document. Never discard the answer.
	if resp.Status != agyStatusSuccess {
		slog.Warn("agy reported a degraded turn",
			"status", resp.Status,
			"error", core.TruncateString(strings.TrimSpace(resp.Error), 200),
			"conversation_id", resp.ConversationID)
	}

	return &ProviderResult{
		Content:   content,
		Duration:  res.Duration,
		Model:     model,
		SessionID: resp.ConversationID,
		TokensIn:  agyCount(resp.Usage.InputTokens),
		TokensOut: agyCount(resp.Usage.OutputTokens),
		// CostUSD stays 0 — agy reports no cost in any output format.
	}, nil
}

// agyReviewSettings are the permissions of a review of the checkout at root, for
// that session only. They replace the user's own rules.
//
// In print mode a tool that must ask ends the turn with no answer (issue #60);
// a denied one does not, so every other kind of action is denied. A read outside
// root still asks: deny outranks allow, so denying it would deny root too.
// toolPermission is set because "strict" asks even when an allow rule matches.
func agyReviewSettings(root string) (string, error) {
	b, err := json.Marshal(map[string]any{
		"toolPermission": "request-review",
		"permissions": map[string][]string{
			"allow": {"read_file(" + root + ")"},
			"deny":  {"write_file(*)", "command(*)", "read_url(*)", "execute_url(*)", "mcp(*)"},
		},
	})
	return string(b), err
}

// agyReviewPreamble goes before the prompt of a review; %s is the checkout.
const agyReviewPreamble = `The repository is at %s, not in your working directory, which is empty. ` +
	"Read its files by absolute path, and nothing outside it. You cannot run commands, write files or use the web.\n\n"

// invokeReview runs agy for a review: the prompt as one stream-json event on
// stdin, --mode plan, the schema from a file, and the answer from the result
// event. Verified on agy 1.5.18: `--print=` must be attached, or --print takes
// the next flag as its value; the input event is
// {"event":"user","message":{"content":…}}.
//
// --mode plan is only a prompt prefix; agyReviewSettings enforces read-only.
// The empty scratch directory keeps a reviewed branch's hooks and settings from
// loading. The caller's working-tree check stays as the backstop.
func (p *AgyProvider) invokeReview(ctx context.Context, pc core.ProviderConfig, model, prompt string, opts InvokeOptions) (*ProviderResult, error) {
	if opts.Root == "" {
		return nil, fmt.Errorf("agy invoke: a review needs the path of the checkout")
	}
	settings, err := agyReviewSettings(opts.Root)
	if err != nil {
		return nil, fmt.Errorf("agy invoke: %w", err)
	}
	prompt = fmt.Sprintf(agyReviewPreamble, opts.Root) + prompt
	event, err := json.Marshal(map[string]any{"event": "user", "message": map[string]string{"content": prompt}})
	if err != nil {
		return nil, fmt.Errorf("agy invoke: %w", err)
	}
	args := []string{
		"--print=", "--mode", "plan", "--input-format", "stream-json", "--output-format", "stream-json",
		"--sandbox", "--settings", settings,
	}
	if model != "" {
		args = append(args, "--model", model)
	}
	if pt := agyPrintTimeout(ctx); pt != "" {
		args = append(args, "--print-timeout", pt)
	}
	if opts.Schema != nil {
		path, cleanup, err := privateFile("agy-schema", opts.Schema)
		if err != nil {
			return nil, fmt.Errorf("agy invoke: %w", err)
		}
		defer cleanup()
		args = append(args, "--json-schema", path)
	}
	// No config flags: one could reopen auto-approval or change the mode.

	slog.Debug("agy review invoke", "binary", pc.Binary, "model", model, "prompt_len", len(prompt))
	// Resolved here, from the caller's directory: a relative binary such as
	// ./tools/agy-wrapper would not be found from the scratch directory.
	// A bare name is looked up on PATH, which the directory does not change.
	binary := pc.Binary
	if strings.ContainsRune(binary, filepath.Separator) && !filepath.IsAbs(binary) {
		if binary, err = filepath.Abs(binary); err != nil {
			return nil, fmt.Errorf("agy invoke: %w", err)
		}
	}
	scratch, err := os.MkdirTemp("", "dootsabha-agy-review-")
	if err != nil {
		return nil, fmt.Errorf("agy invoke: %w", err)
	}
	defer os.RemoveAll(scratch) //nolint:errcheck
	res, err := p.runner.Run(ctx, binary, args, core.WithStdin(append(event, '\n')), core.WithDir(scratch), core.WithReapGroup())
	if err != nil {
		return nil, fmt.Errorf("agy invoke: %w", err)
	}
	result := parseAgyStream(res.Stdout)
	if res.ExitCode != 0 {
		if result != nil && strings.TrimSpace(result.Error) != "" {
			return nil, fmt.Errorf("agy: %s", core.TruncateString(strings.TrimSpace(result.Error), agyErrorMaxBytes))
		}
		return nil, fmt.Errorf("agy: %s", agyFailureMessage(nil, res.Stderr, res.ExitCode))
	}
	if result == nil {
		return nil, fmt.Errorf("agy invoke: no result event in stream")
	}
	content := strings.TrimSpace(result.Response)
	if opts.Schema != nil && hasJSON(result.StructuredOutput) {
		content = string(result.StructuredOutput)
	}
	if content == "" {
		return nil, result.emptyError()
	}
	return &ProviderResult{
		Content:   content,
		Duration:  res.Duration,
		Model:     model,
		SessionID: result.ConversationID,
		TokensIn:  agyCount(result.Usage.InputTokens),
		TokensOut: agyCount(result.Usage.OutputTokens),
	}, nil
}

// agyStreamResult is the `result` of agy's final stream-json event: the print
// envelope plus the schema'd answer.
type agyStreamResult struct {
	agyResponse
	StructuredOutput json.RawMessage `json:"structured_output"`
}

// parseAgyStream returns the last result event's payload, or nil. Other events
// (init, step_update) and malformed lines are skipped.
func parseAgyStream(data []byte) *agyStreamResult {
	var last *agyStreamResult
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		var ev struct {
			Event  string          `json:"event"`
			Result agyStreamResult `json:"result"`
		}
		if json.Unmarshal(bytes.TrimSpace(line), &ev) != nil || ev.Event != "result" {
			continue
		}
		r := ev.Result
		last = &r
	}
	return last
}

// agyFailureMessage picks the most informative text for a non-zero exit. In JSON
// mode the reason is in the envelope and stderr is EMPTY, so the envelope wins.
//
// It is re-decoded MINIMALLY here, independently of parseAgyJSON, so that a drift
// anywhere else in the document cannot cost the user the one line explaining the
// failure — losing that is precisely the pre-707 bug.
func agyFailureMessage(stdout, stderr []byte, exitCode int) string {
	var minimal struct {
		Error string `json:"error"`
	}
	if err := json.NewDecoder(bytes.NewReader(stdout)).Decode(&minimal); err == nil {
		if msg := strings.TrimSpace(minimal.Error); msg != "" {
			return core.TruncateString(msg, agyErrorMaxBytes)
		}
	}
	if msg := strings.TrimSpace(string(stderr)); msg != "" {
		return core.TruncateString(msg, agyErrorMaxBytes)
	}
	return fmt.Sprintf("exit code %d", exitCode)
}

// parseAgyJSON decodes agy's single-document envelope. Verified on 1.1.17:
// stdout is exactly one line, on both the success and the failure path.
func parseAgyJSON(data []byte) (*agyResponse, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, fmt.Errorf("empty output from agy (expected --output-format json)")
	}
	// json.Unmarshal, NOT a Decoder: it rejects ANY trailing data, so a second
	// envelope cannot be silently dropped and the wrong turn reported as the
	// answer. Decoder.More() looks like the check for this and is not — it asks
	// "another element in the current array/object?", so it returns FALSE for
	// `{...}}{"second":...}` and lets the second document through. (parseClaudeJSON
	// uses a Decoder deliberately: claude WANTS the first of two objects.)
	var resp agyResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("json parse: %w (first 200 bytes: %q)", err, truncate(data, 200))
	}
	return &resp, nil
}

// HealthCheck runs `agy --version` to verify the binary is present.
func (p *AgyProvider) HealthCheck(ctx context.Context) (*HealthStatus, error) {
	pc := p.providerConfig()

	res, err := p.runner.Run(ctx, pc.Binary, []string{"--version"})
	if err != nil {
		return &HealthStatus{
			Healthy: false,
			Error:   err.Error(),
		}, nil
	}
	if res.ExitCode != 0 {
		return &HealthStatus{
			Healthy: false,
			Error:   strings.TrimSpace(string(res.Stderr)),
		}, nil
	}

	version := parseVersion(strings.TrimSpace(string(res.Stdout)))
	if versionOlderThan(version, agyMinVersion) {
		return &HealthStatus{
			Healthy:    false,
			CLIVersion: version,
			Model:      pc.Model,
			Error: fmt.Sprintf("agy %s predates --output-format (added in %s); run `agy update`",
				version, agyMinVersion),
		}, nil
	}

	return &HealthStatus{
		Healthy:    true,
		CLIVersion: version,
		Model:      pc.Model,
		AuthValid:  true,
	}, nil
}

// versionOlderThan compares dotted numeric versions. An UNPARSEABLE version is
// never "older": a source build or a future scheme must not be declared broken
// on a string it merely failed to recognise.
func versionOlderThan(v, minimum string) bool {
	have, want := versionParts(v), versionParts(minimum)
	if have == nil {
		return false
	}
	for i, w := range want {
		var h int
		if i < len(have) {
			h = have[i]
		}
		if h != w {
			return h < w
		}
	}
	return false
}

// versionParts splits "1.1.8-beta" into [1 1 8], stopping at the first component
// that does not start with a digit.
func versionParts(v string) []int {
	var out []int
	for field := range strings.SplitSeq(strings.TrimPrefix(v, "v"), ".") {
		end := 0
		for end < len(field) && field[end] >= '0' && field[end] <= '9' {
			end++
		}
		if end == 0 {
			break
		}
		n, err := strconv.Atoi(field[:end])
		if err != nil {
			break
		}
		out = append(out, n)
	}
	return out
}

// providerConfig returns the agy ProviderConfig, falling back to defaults if the
// config is nil or missing the "agy" key. Nil-safe like GrokProvider's: callers
// construct providers before config load fails, and panicking there is worse
// than running on defaults.
func (p *AgyProvider) providerConfig() core.ProviderConfig {
	def := core.ProviderConfig{
		Binary: "agy",
		Model:  AgyDefaultModel,
		Flags:  []string{"--dangerously-skip-permissions"},
	}
	if p.cfg == nil {
		return def
	}
	if pc, ok := p.cfg.Providers["agy"]; ok {
		return pc
	}
	return def
}

// agyPinned reports whether f is a flag दूतसभा sets itself, in ANY spelling agy
// accepts.
//
// agy parses argv with Go's stdlib flag package, so `-model` and `--model` are
// the SAME flag and a repeat is LAST-WINS. Matching only the double-dash form let
// a config `-output-format text` through and break every parse, and a config
// `-model X` silently run a different model than the one दूतसभा reports — which
// nothing downstream can detect, because the envelope never echoes the model.
//
// There is no attached short form to handle: agy's only single-letter flags are
// -c/-i/-p, so an `-m` in config reaches agy and is rejected loudly (exit 2).
func agyPinned(f string, conditional []string) bool {
	name, _, _ := strings.Cut(f, "=")
	name = strings.TrimLeft(name, "-")
	// p/print/prompt are all the same flag. दूतसभा supplies the prompt, and
	// last-wins means a config copy would REPLACE it — the agent would answer a
	// question the caller never asked.
	return slices.Contains(agyAlwaysPinned, name) || slices.Contains(conditional, name)
}

// agyPrintTimeout returns the value for --print-timeout, or "" when the step is
// unbounded and agy's own default must stand.
//
// A non-positive window is NEVER emitted: `--print-timeout 0` means zero, not
// "disabled" — verified on 1.1.17, it fails instantly with "timeout waiting for
// response". An already-expired context fails on ctx anyway.
func agyPrintTimeout(ctx context.Context) string {
	deadline, ok := ctx.Deadline()
	if !ok {
		return ""
	}
	window := time.Until(deadline)
	if window <= 0 {
		return ""
	}
	// Rounded to the second: time.Until yields nanosecond noise, and
	// "15m29.999994625s" in argv (and in ps output) is noise no one can read.
	// The margin dwarfs the rounding either way.
	return (window + agyPrintTimeoutMargin).Round(time.Second).String()
}

// stripAgyPinnedFlags drops flags दूतसभा sets itself, so config cannot duplicate
// or override them. --output-format always (a user's `text` would break every
// parse); --model only when one was resolved to re-add.
func stripAgyPinnedFlags(flags []string, conditional ...string) []string {
	out := make([]string, 0, len(flags))
	for i := 0; i < len(flags); i++ {
		f := flags[i]
		if !agyPinned(f, conditional) {
			out = append(out, f)
			continue
		}
		// Swallow the value only when the next token IS a value — otherwise
		// `["--output-format", "--dangerously-skip-permissions"]` silently drops
		// the auto-approve flag.
		if !strings.Contains(f, "=") && i+1 < len(flags) && !isFlagToken(flags[i+1]) {
			i++
		}
	}
	return out
}
