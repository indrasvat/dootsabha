package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/indrasvat/dootsabha/internal/core"
)

func loadIsolatedConfig(t *testing.T, yaml string) (*core.Config, string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("DOOTSABHA_TIMEOUT", "")
	t.Setenv("DOOTSABHA_PROVIDERS_GROK_TIMEOUT", "")
	path := os.DevNull
	if yaml != "" {
		path = filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := core.LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	return cfg, path
}

// grok's review and council calls get 25m by default; --timeout still decides
// for every provider when given.
func TestGrokGetsItsOwnWindowUnlessTimeoutIsGiven(t *testing.T) {
	cfg, _ := loadIsolatedConfig(t, "")
	b := core.NewBudget(resolveTimeouts(0, 0, false, cfg)).WithWindows(providerWindows(0, cfg))
	defer b.Close()
	if got := b.PerInvokeFor("grok"); got != 25*time.Minute {
		t.Errorf("grok window = %s, want 25m", got)
	}
	if got := b.PerInvokeFor("codex"); got != 15*time.Minute {
		t.Errorf("codex window = %s, want 15m", got)
	}
	opts := core.InvokeOptions{Timeout: b.PerInvoke(), Timeouts: b.Windows()}
	if got := opts.TimeoutFor("grok"); got != 25*time.Minute {
		t.Errorf("council's grok window = %s, want 25m", got)
	}

	flagged := core.NewBudget(resolveTimeouts(5*time.Minute, 0, false, cfg)).WithWindows(providerWindows(5*time.Minute, cfg))
	defer flagged.Close()
	if got := flagged.PerInvokeFor("grok"); got != 5*time.Minute {
		t.Errorf("--timeout 5m: grok window = %s, want 5m", got)
	}
}

// A config that still says `timeout: 10m` keeps grok at 10m, and the timeout
// says so once, naming the file and the key to change.
func TestShortConfiguredTimeoutIsFlaggedOnceWhenGrokRunsOut(t *testing.T) {
	cfg, path := loadIsolatedConfig(t, "timeout: 10m\n")
	b := core.NewBudget(resolveTimeouts(0, 0, false, cfg)).WithWindows(providerWindows(0, cfg))
	defer b.Close()
	o := newOutcome(b)
	deadline := fmt.Errorf("grok invoke: %w (grok was still working)", context.DeadlineExceeded)
	o.record("grok", core.TimeoutScopeInvocation, deadline)
	o.record("grok", core.TimeoutScopeInvocation, deadline) // a repair call that also ran out

	err := o.Exit("x")
	msg := err.Error()
	for _, want := range []string{"invocation timeout after 10m:", "grok was still working", "timeout 10m in " + path, "grok's 25m default", "providers.grok.timeout"} {
		if !strings.Contains(msg, want) {
			t.Errorf("exit message lacks %q:\n%s", want, msg)
		}
	}
	if n := strings.Count(msg, "grok's 25m default"); n != 1 {
		t.Errorf("flagged %d times, want once:\n%s", n, msg)
	}

	scoped := &scopedError{scope: core.TimeoutScopeInvocation, err: deadline} // as InvokeReport returns it
	e := providerError(b, "grok", scoped)
	if e.Kind != "timeout" || !strings.Contains(e.Message, "providers.grok.timeout") {
		t.Errorf("errors[] entry = %+v, want a timeout carrying the note", e)
	}
	if e := providerError(b, "codex", scoped); strings.Contains(e.Message, "default") {
		t.Errorf("codex entry carries grok's note: %q", e.Message)
	}
}

// A synthesis whose fallback also failed is charged to each agent: the chair's
// provider error to the chair, the fallback's timeout to the fallback's window.
func TestFailedSynthesisFallbackIsChargedToTheFallback(t *testing.T) {
	cfg, _ := loadIsolatedConfig(t, "timeout: 10m\n")
	b := core.NewBudget(resolveTimeouts(0, 0, false, cfg)).WithWindows(providerWindows(0, cfg))
	defer b.Close()
	o := newOutcome(b)
	o.FailSynthesis("grok", &core.FallbackError{
		Chair: "grok", ChairErr: fmt.Errorf("grok: API error"),
		Fallback: "codex", Err: &scopedError{scope: core.TimeoutScopeInvocation, err: fmt.Errorf("codex invoke: %w", context.DeadlineExceeded)},
	})
	msg := o.Exit("x").Error()
	if !strings.Contains(msg, "codex invoke") || strings.Contains(msg, "grok's 25m default") {
		t.Errorf("exit charges the fallback's timeout to the chair:\n%s", msg)
	}
}

// The short-window note survives an earlier timeout from another agent.
func TestShortWindowNoteSurvivesAnEarlierTimeout(t *testing.T) {
	cfg, _ := loadIsolatedConfig(t, "timeout: 10m\n")
	b := core.NewBudget(resolveTimeouts(0, 0, false, cfg)).WithWindows(providerWindows(0, cfg))
	defer b.Close()
	o := newOutcome(b)
	o.record("codex", core.TimeoutScopeInvocation, fmt.Errorf("codex invoke: %w", context.DeadlineExceeded))
	o.record("grok", core.TimeoutScopeInvocation, fmt.Errorf("grok invoke: %w", context.DeadlineExceeded))
	msg := o.Exit("x").Error()
	if n := strings.Count(msg, "grok's 25m default"); n != 1 {
		t.Errorf("note appears %d times, want once:\n%s", n, msg)
	}
	if !strings.Contains(msg, "grok also ran out of time:") {
		t.Errorf("the note does not say it is about grok, not the leading codex timeout:\n%s", msg)
	}
}

// When chair and fallback both run out, the fallback's deadline (here the
// session's) is the one reported, as it was before failures were split.
func TestBothSynthesisTimeoutsReportTheFallbacksDeadline(t *testing.T) {
	cfg, _ := loadIsolatedConfig(t, "")
	b := core.NewBudget(resolveTimeouts(0, 0, false, cfg)).WithWindows(providerWindows(0, cfg))
	defer b.Close()
	o := newOutcome(b)
	o.FailSynthesis("grok", &core.FallbackError{
		Chair: "grok", ChairErr: &scopedError{scope: core.TimeoutScopeInvocation, err: fmt.Errorf("grok invoke: %w", context.DeadlineExceeded)},
		Fallback: "codex", Err: &scopedError{scope: core.TimeoutScopeSession, err: fmt.Errorf("codex invoke: %w", context.DeadlineExceeded)},
	})
	if msg := o.Exit("x").Error(); !strings.HasPrefix(msg, "session timeout") {
		t.Errorf("exit = %q, want the fallback's session timeout", msg)
	}
}

// run_started says which agents get a window other than timeout_ms.
func TestProgressRunStartedNamesPerAgentWindows(t *testing.T) {
	p, path := newTestLog(t)
	p.runStarted(run{
		command: "review", agents: []string{"codex", "grok"}, timeout: 15 * time.Minute,
		windows: map[string]time.Duration{"grok": 25 * time.Minute, "agy": 30 * time.Minute},
	})
	ev := readEvents(t, path)[0]
	got, ok := ev["timeouts_ms"].(map[string]any)
	if !ok || len(got) != 1 || got["grok"] != float64(1500000) {
		t.Errorf("timeouts_ms = %v, want {grok: 1500000} only", ev["timeouts_ms"])
	}
}
