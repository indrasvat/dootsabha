package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/indrasvat/dootsabha/internal/core"
)

// ClaudeProvider invokes the claude CLI and parses its JSON output.
type ClaudeProvider struct {
	cfg    *core.Config
	runner Runner
}

// NewClaudeProvider constructs a ClaudeProvider backed by cfg and runner.
// Pass *core.SubprocessRunner as runner for production use.
func NewClaudeProvider(cfg *core.Config, runner Runner) *ClaudeProvider {
	return &ClaudeProvider{cfg: cfg, runner: runner}
}

// Name returns the provider identifier.
func (p *ClaudeProvider) Name() string { return "claude" }

// claudeResponse is the JSON envelope from `claude --output-format json`.
// All fields verified against claude 2.1.63 (Spike 0.2).
type claudeResponse struct {
	IsError      bool                   `json:"is_error"`
	Result       string                 `json:"result"`
	StopReason   *string                `json:"stop_reason"` // nullable
	SessionID    string                 `json:"session_id"`
	TotalCostUSD float64                `json:"total_cost_usd"`
	DurationMs   int                    `json:"duration_ms"`
	Usage        claudeUsage            `json:"usage"`
	ModelUsage   map[string]claudeModel `json:"modelUsage"` // empty map on error
	// StructuredOutput is the --json-schema answer (claude 2.1.332).
	StructuredOutput json.RawMessage `json:"structured_output"`
	// PermissionDenials names the tools claude was refused.
	PermissionDenials json.RawMessage `json:"permission_denials"`
}

type claudeUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

type claudeModel struct {
	InputTokens  int     `json:"inputTokens"`
	OutputTokens int     `json:"outputTokens"`
	CostUSD      float64 `json:"costUSD"`
}

// Invoke runs `claude -p <prompt> --output-format json` and returns the
// parsed response. CLAUDECODE env vars are stripped per Spike 0.2.
func (p *ClaudeProvider) Invoke(ctx context.Context, prompt string, opts InvokeOptions) (*ProviderResult, error) {
	pc := p.providerConfig()

	var args []string
	var runOpts []core.RunOption
	flags := pc.Flags
	if opts.ReadOnly {
		// -p with no prompt reads it from stdin. dontAsk refuses every tool not
		// allowed below, so Edit, Write and Bash are refused rather than asked
		// about (plan mode also blocks writes, but returns a plan).
		//
		// The argv is fixed: no config flag reaches it. --settings, --add-dir
		// or a permission tool from config, or allow rules in any settings file
		// (the reviewed repo's own .claude/settings.json included), could
		// otherwise reopen Bash or Write. --tools removes every other built-in
		// tool outright, so no allow rule can grant one; --strict-mcp-config
		// loads no MCP server, so no MCP tool exists either.
		args = []string{
			"-p", "--output-format", "json",
			"--tools", "Read,Grep,Glob", "--allowedTools", "Read,Grep,Glob",
			// --setting-sources user: a reviewed branch's .claude/settings.json
			// could otherwise add hooks that run commands outside the allowlist.
			"--permission-mode", "dontAsk", "--strict-mcp-config", "--setting-sources", "user",
			"--no-session-persistence",
		}
		flags = nil
		runOpts = append(runOpts, core.WithStdin([]byte(prompt)), core.WithReapGroup())
	} else {
		args = []string{"-p", prompt, "--output-format", "json"}
	}
	if opts.Schema != nil {
		args = append(args, "--json-schema", string(opts.Schema))
	}
	args = append(args, flags...)

	model := pc.Model
	if opts.Model != "" {
		model = opts.Model
	}
	if model != "" {
		args = append(args, "--model", model)
	}

	slog.Debug("claude invoke", "binary", pc.Binary, "model", model, "prompt_len", len(prompt), "read_only", opts.ReadOnly)
	// No per-invocation env sanitization needed — CleanSessionEnv() is called
	// once at startup in Execute(), so os.Environ() is already clean.
	binary, runOpts, err := inReviewDir(pc.Binary, opts, runOpts)
	if err != nil {
		return nil, fmt.Errorf("claude invoke: %w", err)
	}
	res, err := p.runner.Run(ctx, binary, args, runOpts...)
	if err != nil {
		return nil, fmt.Errorf("claude invoke: %w", err)
	}

	resp, err := parseClaudeJSON(res.Stdout)
	if err != nil {
		return nil, fmt.Errorf("claude invoke: %w", err)
	}
	if resp.IsError {
		return nil, fmt.Errorf("claude error: %s", resp.Result)
	}

	content := resp.Result
	if opts.Schema != nil && hasJSON(resp.StructuredOutput) {
		content = string(resp.StructuredOutput)
	}
	if strings.TrimSpace(content) == "" {
		if err := refusedError("claude", refusedTools(resp.PermissionDenials, "tool_name")); err != nil {
			return nil, err
		}
	}
	result := &ProviderResult{
		Content:   content,
		Duration:  res.Duration,
		CostUSD:   resp.TotalCostUSD,
		TokensIn:  resp.Usage.InputTokens,
		TokensOut: resp.Usage.OutputTokens,
		SessionID: resp.SessionID,
		Model:     model, // fallback; overwritten by modelUsage key below
	}

	// Extract the model name and per-model token counts from the modelUsage
	// map. The key is the model ID string. Only one entry is expected per call.
	for modelName, mu := range resp.ModelUsage {
		result.Model = modelName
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

// HealthCheck runs `claude --version` to verify the binary is present.
func (p *ClaudeProvider) HealthCheck(ctx context.Context) (*HealthStatus, error) {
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

	return &HealthStatus{
		Healthy:    true,
		CLIVersion: parseVersion(strings.TrimSpace(string(res.Stdout))),
		Model:      pc.Model,
		AuthValid:  true,
	}, nil
}

// providerConfig returns the claude ProviderConfig, falling back to defaults
// if the config map is missing the "claude" key.
func (p *ClaudeProvider) providerConfig() core.ProviderConfig {
	if pc, ok := p.cfg.Providers["claude"]; ok {
		return pc
	}
	return core.ProviderConfig{
		Binary: "claude",
		Model:  "claude-opus-4-8",
		Flags:  []string{"--dangerously-skip-permissions", "--no-session-persistence"},
	}
}

// parseClaudeJSON decodes the first JSON object from claude's stdout.
// Using json.NewDecoder (not json.Unmarshal) handles the double-JSON edge
// case documented in Spike 0.2 §2 — on model errors claude may emit the
// JSON object twice; Decoder stops after the first complete object.
func parseClaudeJSON(data []byte) (*claudeResponse, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("empty stdout — possible CLAUDECODE nested session error")
	}
	var resp claudeResponse
	if err := json.NewDecoder(bytes.NewReader(data)).Decode(&resp); err != nil {
		return nil, fmt.Errorf("json parse: %w (first 200 bytes: %q)", err, truncate(data, 200))
	}
	return &resp, nil
}

// parseVersion extracts the semver-like version from CLI --version output.
// Scans for the first token starting with a digit and strips surrounding parens.
//
// Real outputs: "2.1.63 (Claude Code)" → "2.1.63",
// "codex-cli 0.106.0" → "0.106.0", "0.30.0" → "0.30.0".
func parseVersion(output string) string {
	for tok := range strings.FieldsSeq(output) {
		if len(tok) > 0 && tok[0] >= '0' && tok[0] <= '9' {
			return strings.Trim(tok, "()")
		}
	}
	return output
}

// truncate returns at most n bytes from data.
func truncate(data []byte, n int) []byte {
	if len(data) <= n {
		return data
	}
	return data[:n]
}
