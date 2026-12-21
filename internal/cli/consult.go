package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/spf13/cobra"

	"github.com/indrasvat/dootsabha/internal/core"
	"github.com/indrasvat/dootsabha/internal/output"
	"github.com/indrasvat/dootsabha/internal/providers"
)

func newConsultCmd() *cobra.Command {
	var (
		agent    string
		model    string
		maxTurns int
	)

	cmd := &cobra.Command{
		Use:     "consult <prompt>",
		Aliases: []string{"paraamarsh", "परामर्श"},
		Short:   "consult (paraamarsh) — Query a single agent",
		Long: `Query a single AI agent with a prompt and receive its response.

परामर्श (paraamarsh) — एकल AI एजेंट से परामर्श करें।

Exit codes: 0 success, 2 bad command, 3 provider failed, 4 timeout, 6 config error`,
		Args:         usageArgs(cobra.ExactArgs(1)),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := startProgress(cmd); err != nil {
				return err
			}
			// Resolve bilingual flag aliases (Spike 0.6 Finding 6).
			if doota, _ := cmd.Flags().GetString("doota"); doota != "" && agent == "" {
				agent = doota
			}
			if pratyaya, _ := cmd.Flags().GetString("pratyaya"); pratyaya != "" && model == "" {
				model = pratyaya
			}

			if agent == "" {
				return &ExitError{Code: core.ExitUsage, Message: "--agent (or --doota) is required"}
			}

			prompt := args[0]

			cfg, err := core.LoadConfig(configFile)
			if err != nil {
				return &ExitError{Code: core.ExitConfig, Message: fmt.Sprintf("load config: %s", err)}
			}

			timeout := globalTimeout
			if timeout <= 0 {
				timeout = cfg.Providers[agent].Timeout
			}
			if timeout <= 0 {
				timeout = cfg.Timeout
			}
			if timeout <= 0 {
				timeout = core.DefaultInvokeTimeout
			}

			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()

			runner := &core.SubprocessRunner{}
			prov, err := getProvider(agent, cfg, runner)
			if err != nil {
				return &ExitError{Code: core.ExitUsage, Message: err.Error()}
			}
			warnGrokInTempDir([]string{agent})

			rc := output.NewRenderContext(os.Stdout, jsonOutput)

			slog.Info("consult starting", "agent", agent, "model", model, "prompt_len", len(prompt))
			progress.runStarted(run{command: "consult", agents: []string{agent}, timeout: timeout})
			var result *providers.ProviderResult
			// consult has no session ceiling, so its one deadline is the call's own.
			err = progress.call("consult", agent, core.TimeoutScopeInvocation, func() (err error) {
				result, err = prov.Invoke(ctx, prompt, providers.InvokeOptions{
					Model:    model,
					MaxTurns: maxTurns,
					Timeout:  timeout,
				})
				return err
			})
			if err != nil {
				exitCode := core.ExitProvider
				msg := fmt.Sprintf("provider error: %s", err)
				if errors.Is(err, context.DeadlineExceeded) {
					exitCode = core.ExitTimeout
					msg = fmt.Sprintf("timeout after %s: %s", timeout, err)
				}
				if rc.IsJSON() {
					// Emit error JSON so programmatic callers can parse the failure.
					emitErrorJSON(agent, msg)
				}
				return &ExitError{Code: exitCode, Message: msg}
			}

			if rc.IsJSON() {
				return emitJSON(result)
			}

			renderConsultResult(rc, prov.Name(), result)
			return nil
		},
	}

	f := cmd.Flags()
	f.StringVarP(&agent, "agent", "a", "", "Agent to query: claude, codex, agy, grok")
	f.String("doota", "", "Alias for --agent (दूत)")
	_ = cmd.Flags().MarkHidden("doota")
	f.StringVar(&model, "model", "", "Override model for this invocation")
	f.String("pratyaya", "", "Alias for --model (प्रत्यय)")
	_ = cmd.Flags().MarkHidden("pratyaya")
	f.IntVar(&maxTurns, "max-turns", 0, "Maximum agent turns (0 = no limit)")
	addProgressFlag(cmd)

	return cmd
}

// getProvider constructs the named provider backed by cfg and runner.
func getProvider(name string, cfg *core.Config, runner providers.Runner) (providers.Provider, error) {
	switch name {
	case "claude":
		return providers.NewClaudeProvider(cfg, runner), nil
	case "codex":
		return providers.NewCodexProvider(cfg, runner), nil
	case "agy":
		return providers.NewAgyProvider(cfg, runner), nil
	case "grok":
		return providers.NewGrokProvider(cfg, runner), nil
	default:
		return nil, fmt.Errorf("unknown provider: %q — valid values: claude, codex, agy, grok", name)
	}
}

// validateChair rejects an unknown chair name up front.
//
// Without this, `--chair bogus` was silently accepted: synthesis fell back to
// another agent and the command exited 0, so a typo looked like success while a
// different agent wrote the answer. `--agent` already rejects unknown names.
// An empty chair means "use the configured default" and stays valid.
func validateChair(name string) error {
	if name == "" {
		return nil
	}
	if _, err := getProvider(name, nil, nil); err != nil {
		return fmt.Errorf("unknown chair: %q — valid values: claude, codex, agy, grok", name)
	}
	return nil
}

// splitAgentList splits a comma-separated agent list, trimming whitespace but
// PRESERVING empty entries so validateAgentNames can reject them.
//
// Silently dropping empties hides a real footgun: `--agents "$UNSET,codex"`
// would quietly become a one-agent run instead of the two the user meant.
func splitAgentList(raw string) []string {
	parts := strings.Split(raw, ",")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}

// validateAgentNames rejects unknown or empty agent names up front, before any
// model call is made.
//
// Without this, `refine --reviewers typo` spent a real invocation on the author
// and only then "skipped" the unknown reviewer, reporting a partial result (5)
// for what is really a bad command (2). consult, council and review all reject
// unknown names, so refine was the odd one out.
func validateAgentNames(names []string, flag string) error {
	for _, name := range names {
		if name == "" {
			return &ExitError{
				Code:    core.ExitUsage,
				Message: fmt.Sprintf("%s contains an empty agent name", flag),
			}
		}
		if _, err := getProvider(name, nil, nil); err != nil {
			return &ExitError{
				Code:    core.ExitUsage,
				Message: fmt.Sprintf("%s: unknown agent %q — valid values: claude, codex, agy, grok", flag, name),
			}
		}
	}
	return nil
}

// providerColor returns the lipgloss color for a given provider name.
func providerColor(name string) lipgloss.Color {
	switch name {
	case "claude":
		return output.ClaudeColor
	case "codex":
		return output.CodexColor
	case "agy":
		return output.AgyColor
	case "grok":
		return output.GrokColor
	default:
		return output.MutedColor
	}
}

// renderConsultResult formats a ProviderResult to stdout.
//
// TTY + color: provider dot + name header, content body, separator + footer.
// TTY + NO_COLOR: same layout, no ANSI.
// Piped: content only, no decoration.
func renderConsultResult(rc *output.RenderContext, provName string, result *providers.ProviderResult) {
	dot := output.ProviderDot(rc, providerColor(provName))

	if rc.IsTTY {
		fmt.Fprintf(os.Stdout, "%s %s\n\n", dot, provName) //nolint:errcheck
	}

	fmt.Fprintln(os.Stdout, result.Content) //nolint:errcheck

	if rc.IsTTY {
		// Footer separator.
		fmt.Fprintln(os.Stdout, output.ContentSeparator(rc)) //nolint:errcheck

		// Footer metrics.
		parts := []string{fmt.Sprintf("%.1fs", result.Duration.Seconds())}
		if result.CostUSD > 0 {
			parts = append(parts, fmt.Sprintf("$%.4f", result.CostUSD))
		}
		if result.Model != "" {
			parts = append(parts, result.Model)
		}
		fmt.Fprintln(os.Stdout, output.FooterMetrics(rc, parts...)) //nolint:errcheck
	}
}
