package core_test

import (
	"strings"
	"testing"
	"time"

	"github.com/indrasvat/dootsabha/internal/core"
)

// A high-effort grok review runs past 15m one time in three (p90 1276 s over 36
// real runs, #54), so grok's own default window is 25m while every other
// provider keeps the global 15m.
func TestGrokDefaultWindowIs25m(t *testing.T) {
	clearTimeoutEnv(t)
	cfg, err := core.LoadConfig("")
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if got := cfg.Providers["grok"].Timeout; got != 25*time.Minute {
		t.Errorf("grok window = %s, want 25m", got)
	}
	if note := cfg.Providers["grok"].TimeoutNote; note != "" {
		t.Errorf("built-in defaults carry a note: %q", note)
	}
	for _, name := range []string{"claude", "codex", "agy"} {
		if got := cfg.Providers[name].Timeout; got != 0 {
			t.Errorf("%s window = %s, want 0 (the global timeout)", name, got)
		}
	}
	if cfg.Timeout != 15*time.Minute {
		t.Errorf("global timeout = %s, want 15m", cfg.Timeout)
	}
}

func TestConfiguredWindowsForGrok(t *testing.T) {
	tests := []struct {
		name     string
		yaml     string
		env      string
		want     time.Duration
		noteHas  []string // empty: no note
		noteFrom string
	}{
		{
			// The user's own number wins — and the exit message says it is
			// shorter than grok needs, instead of keeping it silently.
			name: "global below grok's default is kept and flagged",
			yaml: "timeout: 10m\n", want: 10 * time.Minute,
			noteHas: []string{"timeout 10m", "grok's 25m default", "providers.grok.timeout"}, noteFrom: "config",
		},
		{
			name: "global above grok's default is kept quietly",
			yaml: "timeout: 40m\n", want: 40 * time.Minute,
		},
		{
			name: "grok's own key wins over the global",
			yaml: "timeout: 10m\nproviders:\n  grok:\n    timeout: 30m\n", want: 30 * time.Minute,
		},
		{
			name: "a grok key below the default is the user's explicit choice",
			yaml: "providers:\n  grok:\n    timeout: 12m\n", want: 12 * time.Minute,
		},
		{
			name: "global 0 means the default, so grok keeps 25m",
			yaml: "timeout: 0\n", want: 25 * time.Minute,
		},
		{
			name: "DOOTSABHA_TIMEOUT counts as configured",
			env:  "8m", want: 8 * time.Minute,
			noteHas: []string{"DOOTSABHA_TIMEOUT=8m", "grok's 25m default"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearTimeoutEnv(t)
			if tt.env != "" {
				t.Setenv("DOOTSABHA_TIMEOUT", tt.env)
			}
			path := writeTempConfig(t, tt.yaml)
			cfg, err := core.LoadConfig(path)
			if err != nil {
				t.Fatalf("LoadConfig: %v", err)
			}
			grok := cfg.Providers["grok"]
			if grok.Timeout != tt.want {
				t.Errorf("grok window = %s, want %s", grok.Timeout, tt.want)
			}
			if len(tt.noteHas) == 0 && grok.TimeoutNote != "" {
				t.Errorf("unexpected note: %q", grok.TimeoutNote)
			}
			for _, s := range tt.noteHas {
				if !strings.Contains(grok.TimeoutNote, s) {
					t.Errorf("note %q lacks %q", grok.TimeoutNote, s)
				}
			}
			if tt.noteFrom != "" && !strings.Contains(grok.TimeoutNote, path) {
				t.Errorf("note %q does not name the config file %s", grok.TimeoutNote, path)
			}
		})
	}
}

// clearTimeoutEnv isolates HOME and drops any timeout override the developer
// exported, so each case sets only what it means to.
func clearTimeoutEnv(t *testing.T) {
	t.Helper()
	isolateHome(t)
	t.Setenv("DOOTSABHA_TIMEOUT", "")
	t.Setenv("DOOTSABHA_PROVIDERS_GROK_TIMEOUT", "")
}

// config show reports the window grok's calls actually get.
func TestConfigShowReportsTheEffectiveGrokWindow(t *testing.T) {
	clearTimeoutEnv(t)
	cfg, err := core.LoadConfig(writeTempConfig(t, "timeout: 10m\n"))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	grok := cfg.RedactedView(true)["providers"].(map[string]any)["grok"].(map[string]any)
	if grok["timeout"] != "10m" {
		t.Errorf("config show: providers.grok.timeout = %v, want the 10m grok runs with", grok["timeout"])
	}
}

func TestProviderTimeoutMustBeADuration(t *testing.T) {
	clearTimeoutEnv(t)
	path := writeTempConfig(t, "providers:\n  grok:\n    timeout: 25 minutes\n")
	_, err := core.LoadConfig(path)
	if err == nil || !strings.Contains(err.Error(), "providers.grok.timeout") {
		t.Fatalf("LoadConfig error = %v, want one naming providers.grok.timeout", err)
	}
	t.Setenv("DOOTSABHA_PROVIDERS_GROK_TIMEOUT", "soon")
	if _, err := core.LoadConfig(writeTempConfig(t, "")); err == nil || !strings.Contains(err.Error(), "providers.grok.timeout") {
		t.Fatalf("bad env value: LoadConfig error = %v, want one naming providers.grok.timeout", err)
	}
}

func TestInvokeOptionsTimeoutFor(t *testing.T) {
	opts := core.InvokeOptions{Timeout: 15 * time.Minute, Timeouts: map[string]time.Duration{"grok": 25 * time.Minute}}
	if got := opts.TimeoutFor("grok"); got != 25*time.Minute {
		t.Errorf("grok = %s, want 25m", got)
	}
	if got := opts.TimeoutFor("codex"); got != 15*time.Minute {
		t.Errorf("codex = %s, want 15m", got)
	}
}

func TestBudgetStepForUsesTheProviderWindow(t *testing.T) {
	b := core.NewBudget(15*time.Minute, 0).WithWindows(
		map[string]time.Duration{"grok": 25 * time.Minute},
		map[string]string{"grok": "a note"},
	)
	defer b.Close()
	step, cancel := b.StepFor("grok")
	assertWindow(t, step, 25*time.Minute, time.Second, "grok step")
	cancel()
	step, cancel = b.StepFor("codex")
	assertWindow(t, step, 15*time.Minute, time.Second, "codex step")
	cancel()
	if b.PerInvokeFor("grok") != 25*time.Minute || b.PerInvokeFor("codex") != 15*time.Minute {
		t.Errorf("PerInvokeFor: grok %s, codex %s", b.PerInvokeFor("grok"), b.PerInvokeFor("codex"))
	}
	if b.NoteFor("grok") != "a note" || b.NoteFor("codex") != "" {
		t.Errorf("NoteFor: grok %q, codex %q", b.NoteFor("grok"), b.NoteFor("codex"))
	}
}
