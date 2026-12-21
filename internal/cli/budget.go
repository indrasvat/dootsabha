package cli

import (
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/indrasvat/dootsabha/internal/core"
)

// defaultInvokeTimeout bounds a single provider invocation when neither the
// --timeout flag nor the config supplies one.
const defaultInvokeTimeout = core.DefaultInvokeTimeout

// resolveTimeouts picks the per-invocation and session budgets, preferring the
// flag, then the config, then the built-in default.
//
// sessionSet distinguishes "--session-timeout was not given" from
// "--session-timeout 0" — the latter is how a user disables the pipeline
// ceiling, and must not silently fall through to the config value.
func resolveTimeouts(flagInvoke, flagSession time.Duration, sessionSet bool, cfg *core.Config) (perInvoke, session time.Duration) {
	perInvoke = flagInvoke
	if perInvoke <= 0 {
		perInvoke = cfg.Timeout
	}
	if perInvoke <= 0 {
		perInvoke = defaultInvokeTimeout
	}

	session = cfg.SessionTimeout
	if sessionSet {
		session = flagSession
	}
	if session < 0 {
		session = 0
	}
	return perInvoke, session
}

// sessionTimeoutSet reports whether the user asked for a specific session
// ceiling, through either spelling of the flag.
func sessionTimeoutSet(cmd *cobra.Command) bool {
	pf := cmd.Root().PersistentFlags()
	return pf.Changed("session-timeout") || pf.Changed("satra-seema")
}

// newBudget builds the two-deadline budget a multi-step command runs under.
// Callers must defer Close.
//
// steps is how many provider invocations the pipeline will make at most; it is
// used only to warn about a ceiling too small to fit them.
func newBudget(cmd *cobra.Command, cfg *core.Config, steps int, agents []string) *core.Budget {
	perInvoke, session := resolveTimeouts(globalTimeout, sessionTimeout, sessionTimeoutSet(cmd), cfg)
	b := core.NewBudget(perInvoke, session).WithWindows(providerWindows(globalTimeout, cfg))
	// Written to stderr even in JSON mode: stdout stays exactly one document,
	// and a budget that silently truncates every call is worth a line in the
	// log of a scripted run too.
	if w := budgetWarning(longestWindow(b, agents), session, steps); w != "" && !quiet {
		fmt.Fprintln(os.Stderr, "Warning: "+w) //nolint:errcheck
	}
	return b
}

// budgetWarning describes a session ceiling too small for the pipeline it is
// about to bound, or "" when the pair is coherent.
//
// Neither case is an error — the ceiling simply wins — but both are almost
// never what the user meant, and staying silent means finding out only after
// the pipeline has been cut short. Two shapes are caught:
//
//   - one call cannot fit: `--timeout 40m --session-timeout 30m`
//   - the calls cannot fit together: `refine --reviewers a,b,c` is 7 calls, so
//     the default 15m × 7 overruns the default 75m ceiling
func budgetWarning(perInvoke, session time.Duration, steps int) string {
	if session <= 0 {
		return ""
	}
	if perInvoke > session {
		return fmt.Sprintf(
			"--timeout %s is larger than --session-timeout %s, so every invocation is cut short at %s — raise --session-timeout (or session_timeout in config)",
			perInvoke, session, session,
		)
	}
	if steps > 1 && perInvoke*time.Duration(steps) > session {
		return fmt.Sprintf(
			"this pipeline makes up to %d calls of %s (%s), more than the --session-timeout of %s — it may be cut short partway; raise --session-timeout (or session_timeout in config)",
			steps, perInvoke, perInvoke*time.Duration(steps), session,
		)
	}
	return ""
}

// timeoutMessage renders a deadline failure so the reader knows which limit
// fired and which knob to turn. An empty scope asks the budget to classify.
//
// Issue #20's whole user-visible symptom was one message shape for both cases:
// a run that blew its 8m pipeline budget reported "timeout after 8m0s" against
// the reviewer, which read as "the reviewer is broken" when the reviewer had
// been healthy all along.
func timeoutMessage(b *core.Budget, scope string, err error) string {
	return providerTimeoutMessage(b, "", scope, err)
}

// providerTimeoutMessage is timeoutMessage for one provider's call: it names
// that provider's own window, and why the window is short when a configured
// timeout overrode the provider's longer default.
func providerTimeoutMessage(b *core.Budget, provider, scope string, err error) string {
	if scope == "" {
		scope = b.TimeoutScope()
	}
	limit := b.PerInvokeFor(provider)
	if scope == core.TimeoutScopeSession {
		limit = b.SessionLimit()
	}
	msg := fmt.Sprintf("%s timeout: %s", scope, err)
	if limit > 0 {
		msg = fmt.Sprintf("%s timeout after %s: %s", scope, core.ShortDuration(limit), err)
	}
	if note := b.NoteFor(provider); note != "" && scope == core.TimeoutScopeInvocation {
		msg += " (" + note + ")"
	}
	return msg
}

// providerWindows gives each provider with its own configured window that
// window, unless --timeout was given: the flag is the caller's answer for
// every provider in the run.
func providerWindows(flagInvoke time.Duration, cfg *core.Config) (windows map[string]time.Duration, notes map[string]string) {
	if flagInvoke > 0 {
		return nil, nil
	}
	windows, notes = map[string]time.Duration{}, map[string]string{}
	for name, pc := range cfg.Providers {
		if pc.Timeout > 0 {
			windows[name] = pc.Timeout
		}
		if pc.TimeoutNote != "" {
			notes[name] = pc.TimeoutNote
		}
	}
	return windows, notes
}

// longestWindow is the largest per-call window any of agents gets.
func longestWindow(b *core.Budget, agents []string) time.Duration {
	longest := b.PerInvoke()
	for _, name := range agents {
		longest = max(longest, b.PerInvokeFor(name))
	}
	return longest
}
