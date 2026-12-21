package providers_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/indrasvat/dootsabha/internal/core"
	"github.com/indrasvat/dootsabha/internal/providers"
)

// fakeGrok writes a grok stand-in that answers with the retry deadline it was
// started with, so a test sees what actually reached the child's environment.
func fakeGrok(t *testing.T) *core.Config {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "grok")
	script := "#!/bin/sh\n" +
		`printf '{"type":"result","subtype":"success","is_error":false,"session_id":"s","result":"deadline=%s"}\n' ` +
		`"${GROK_HEADLESS_RETRY_DEADLINE_SECS-unset}"` + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := defaultConfig(t)
	pc := cfg.Providers["grok"]
	pc.Binary = bin
	cfg.Providers["grok"] = pc
	return cfg
}

func deadlineSeen(t *testing.T, ctx context.Context, cfg *core.Config) string {
	t.Helper()
	res, err := providers.NewGrokProvider(cfg, &core.SubprocessRunner{}).Invoke(ctx, "hi", providers.InvokeOptions{})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	return strings.TrimPrefix(res.Content, "deadline=")
}

// grok must get the call's window plus a margin, so dootsabha's timer fires first.
func TestGrokProviderForwardsCallBudgetAsRetryDeadline(t *testing.T) {
	// An inherited value (a stale shell export) must not win over the budget.
	t.Setenv("GROK_HEADLESS_RETRY_DEADLINE_SECS", "20")
	cfg := fakeGrok(t)

	for _, window := range []time.Duration{2 * time.Minute, 15 * time.Minute, 40 * time.Minute} {
		t.Run(window.String(), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), window)
			defer cancel()
			raw := deadlineSeen(t, ctx, cfg)
			secs, err := strconv.Atoi(raw)
			if err != nil {
				t.Fatalf("GROK_HEADLESS_RETRY_DEADLINE_SECS = %q, want whole seconds", raw)
			}
			got := time.Duration(secs) * time.Second
			if got <= window {
				t.Errorf("retry deadline %s does not exceed the %s call window; grok's timer could fire first", got, window)
			}
			if got > window+2*time.Minute {
				t.Errorf("retry deadline %s overshoots the %s call window", got, window)
			}
		})
	}
}

// The margin must not wrap a window near the largest Duration into a negative.
func TestGrokProviderRetryDeadlineSurvivesHugeWindow(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(math.MaxInt64))
	defer cancel()
	raw := deadlineSeen(t, ctx, fakeGrok(t))
	if secs, err := strconv.ParseInt(raw, 10, 64); err != nil || secs <= 0 {
		t.Errorf("GROK_HEADLESS_RETRY_DEADLINE_SECS = %q, want a positive whole number", raw)
	}
}

// An unbounded call must not inherit grok's 300 s bound: 0 turns it off.
func TestGrokProviderUnboundedCallDisablesRetryDeadline(t *testing.T) {
	t.Setenv("GROK_HEADLESS_RETRY_DEADLINE_SECS", "20")
	if got := deadlineSeen(t, context.Background(), fakeGrok(t)); got != "0" {
		t.Errorf("GROK_HEADLESS_RETRY_DEADLINE_SECS = %q, want 0 for an unbounded call", got)
	}
}

// Verbatim from grok 1.0.116 with the deadline lowered to 10 s.
const grokRetryDeadlineResult = `{"type":"result","subtype":"error_during_execution","is_error":true,` +
	`"num_turns":1,"stop_reason":null,"total_cost_usd":0.0,"modelUsage":{},` +
	`"errors":["Internal error: {\n  \"message\": \"The model did not answer within 10s, the headless retry deadline.\",\n  \"error_kind\": \"retry_deadline\"\n}"],` +
	`"session_id":"01a295bb-5f97-7752-8785-197dcc037a68"}`

// Verbatim from grok 1.0.116 with an empty GROK_HOME: no session was opened.
const grokSignedOutResult = `{"type":"result","subtype":"error_during_execution","is_error":true,` +
	`"num_turns":0,"stop_reason":null,"total_cost_usd":0.0,"modelUsage":{},` +
	"\"errors\":[\"Not signed in. Run `grok login` to authenticate (or `grok login --device-code` if no browser is available).\"]," +
	`"session_id":""}`

func TestGrokProviderClassifiesFailures(t *testing.T) {
	for _, tc := range []struct {
		name, stream string
		want, never  []string
	}{
		{
			name:   "grok's own retry deadline names its kind, not a JSON blob",
			stream: grokSystemLine + "\n" + grokRetryDeadlineResult,
			want:   []string{"grok retry_deadline:", "The model did not answer within 10s, the headless retry deadline."},
			never:  []string{"Internal error", "{", `\n`},
		},
		{
			name:   "a run that never opened a session failed at startup",
			stream: grokSignedOutResult,
			want:   []string{"grok failed before starting a session:", "Not signed in."},
		},
		{
			name: "a label with braces before the JSON object",
			stream: grokSystemLine + "\n" + `{"type":"result","is_error":true,"session_id":"x",` +
				`"errors":["Internal error {upstream}: {\"message\":\"expired\",\"error_kind\":\"retry_deadline\"}"]}`,
			want:  []string{"grok retry_deadline: expired"},
			never: []string{"{"},
		},
		{
			name: "each structured error keeps its own kind",
			stream: grokSystemLine + "\n" + `{"type":"result","is_error":true,"session_id":"x","errors":[` +
				`"Internal error: {\"message\":\"model did not answer\",\"error_kind\":\"retry_deadline\"}",` +
				`"Internal error: {\"message\":\"could not close session\",\"error_kind\":\"cleanup_failure\"}"]}`,
			want: []string{"grok retry_deadline: model did not answer; cleanup_failure: could not close session"},
		},
		{
			name: "an object with no label separator is not a classified error",
			stream: grokSystemLine + "\n" + `{"type":"result","is_error":true,"session_id":"x",` +
				`"errors":["See example {\"message\":\"expired\",\"error_kind\":\"retry_deadline\"}"]}`,
			want:  []string{`grok: See example {"message"`},
			never: []string{"grok retry_deadline"},
		},
		{
			name: "a kind without a message keeps grok's detail",
			stream: grokSystemLine + "\n" + `{"type":"result","is_error":true,"session_id":"x",` +
				`"errors":["Internal error: {\"error_kind\":\"cleanup_failure\",\"detail\":\"lock held\"}"]}`,
			want: []string{"grok cleanup_failure: Internal error:", "lock held"},
		},
		{
			name: "an error without a kind inside a session stays as grok wrote it",
			stream: grokSystemLine + "\n" + `{"type":"result","subtype":"error_during_execution","is_error":true,` +
				`"errors":["stream aborted"],"session_id":"x"}`,
			want:  []string{"grok: stream aborted"},
			never: []string{"before starting a session", "retry_deadline"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := providers.NewGrokProvider(defaultConfig(t), &mockRunner{stdout: []byte(tc.stream), exitCode: 1})
			_, err := p.Invoke(context.Background(), "x", providers.InvokeOptions{})
			if err == nil {
				t.Fatal("expected an error")
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q lacks %q", err, w)
				}
			}
			for _, n := range tc.never {
				if strings.Contains(err.Error(), n) {
					t.Errorf("error %q contains %q", err, n)
				}
			}
			if errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("grok's own failure must not read as dootsabha's timeout (exit 4): %v", err)
			}
		})
	}
}

// deadlineRunner is what core.SubprocessRunner returns when the call's context
// expires: the output grok wrote before it was stopped, and the deadline.
type deadlineRunner struct{ stdout string }

func (r *deadlineRunner) Run(_ context.Context, binary string, _ []string, _ ...core.RunOption) (*core.SubprocessResult, error) {
	return &core.SubprocessResult{Stdout: []byte(r.stdout), ExitCode: -1},
		fmt.Errorf("subprocess %q: %w", binary, context.DeadlineExceeded)
}

// A bare "context deadline exceeded" reads as a hang. Every grok cut off in the
// logs was still working, so the timeout must say which it was.
func TestGrokProviderTimeoutSaysWhetherGrokWasWorking(t *testing.T) {
	toolTurn := `{"type":"assistant","message":{"content":[{"type":"thinking","thinking":""},` +
		`{"type":"tool_use","id":"a","name":"read_file"},{"type":"tool_use","id":"b","name":"grep"}]}}`
	result := `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"a"}]}}`
	textTurn := `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"c","name":"read_file"}]}}`

	for _, tc := range []struct {
		name, stdout, want string
	}{
		{
			"still working", strings.Join([]string{grokSystemLine, toolTurn, result, textTurn}, "\n"),
			"grok was still working: 2 model responses, 3 tool calls, no answer yet",
		},
		// No response is not a hang: grok has thought for 476 s before its first.
		{"silent", "", "grok had not returned a model response yet"},
		{"only the session preamble", grokSystemLine, "grok had not returned a model response yet"},
		{"first response cut mid-line", grokSystemLine + "\n" + toolTurn[:40], "grok had not returned a model response yet"},
		{
			"answered, then stalled on the way out", strings.Join([]string{grokSystemLine, textTurn, resultLine("done", 1, 1, 0)}, "\n"),
			"grok had answered but had not exited",
		},
		{
			// Verbatim from grok 1.0.116 on SIGTERM: the result answers dootsabha's
			// own stop, so it says nothing about how far grok got.
			"stopped by dootsabha", strings.Join([]string{
				grokSystemLine, toolTurn, result, textTurn,
				`{"type":"result","subtype":"error_during_execution","is_error":true,"num_turns":2,` +
					`"stop_reason":"cancelled","errors":["cancelled"],"session_id":"01a295fb"}`,
			}, "\n"),
			"grok was still working: 2 model responses, 3 tool calls, no answer yet",
		},
		{
			"failed, then stalled on the way out", grokSystemLine + "\n" + grokSignedOutResult,
			"grok had failed but had not exited: grok failed before starting a session: Not signed in.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := providers.NewGrokProvider(defaultConfig(t), &deadlineRunner{stdout: tc.stdout})
			_, err := p.Invoke(context.Background(), "x", providers.InvokeOptions{})
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("a timeout must stay a deadline (exit 4): %v", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q lacks %q", err, tc.want)
			}
		})
	}
}
