package providers_test

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/indrasvat/dootsabha/internal/core"
	"github.com/indrasvat/dootsabha/internal/providers"
)

// reviewRunner records argv and everything a review call hands the CLI off
// argv: stdin, and the contents of any file argument, read while it exists.
type reviewRunner struct {
	stdout []byte
	args   []string
	stdin  string
	// dir is the working directory the call ran in ("" = the caller's);
	// dirEntries counts what was in it at the time.
	dir        string
	dirEntries int
	files      map[string]string // flag → file content
}

func (r *reviewRunner) Run(_ context.Context, _ string, args []string, opts ...core.RunOption) (*core.SubprocessResult, error) {
	r.args = args
	r.stdin = string(core.StdinOf(opts))
	r.dir = core.DirOf(opts)
	if r.dir != "" {
		entries, _ := os.ReadDir(r.dir)
		r.dirEntries = len(entries)
	}
	r.files = map[string]string{}
	for i, a := range args {
		if (a == "--prompt-file" || a == "--output-schema" || (a == "--json-schema" && i+1 < len(args) && !strings.HasPrefix(args[i+1], "{"))) && i+1 < len(args) {
			b, err := os.ReadFile(args[i+1])
			if err != nil {
				return nil, err
			}
			r.files[a] = string(b)
		}
	}
	return &core.SubprocessResult{Stdout: r.stdout}, nil
}

const (
	secretDiff = "+	_ = from.Withdraw(amt) // SECRET-DIFF-LINE"
	answer     = `{"findings":[],"prior":[],"notes":"ok"}`
)

// TestReviewModeKeepsThePromptOffArgvAndIsReadOnly is the per-provider
// contract from issue #44: the read-only option is in argv, the diff is not,
// the prompt still reaches the CLI, and the schema'd answer becomes Content.
func TestReviewModeKeepsThePromptOffArgvAndIsReadOnly(t *testing.T) {
	cases := []struct {
		name     string
		make     func(*core.Config, providers.Runner) providers.Provider
		stdout   string
		readOnly []string // contiguous argv that must appear
		banned   []string // flags config supplies that must be gone
		prompt   func(r *reviewRunner) string
		schema   func(r *reviewRunner) string
	}{
		{
			name:     "codex",
			make:     func(c *core.Config, r providers.Runner) providers.Provider { return providers.NewCodexProvider(c, r) },
			stdout:   `{"type":"item.completed","item":{"id":"i","type":"agent_message","text":` + jsonQuote(answer) + `}}` + "\n",
			readOnly: []string{"--sandbox", "read-only"},
			banned:   []string{"danger-full-access"},
			prompt:   func(r *reviewRunner) string { return r.stdin },
			schema:   func(r *reviewRunner) string { return r.files["--output-schema"] },
		},
		{
			name:     "claude",
			make:     func(c *core.Config, r providers.Runner) providers.Provider { return providers.NewClaudeProvider(c, r) },
			stdout:   `{"is_error":false,"result":"done","structured_output":` + answer + `}`,
			readOnly: []string{"--permission-mode", "dontAsk", "--allowedTools", "Read,Grep,Glob"},
			banned:   []string{"--dangerously-skip-permissions"},
			prompt:   func(r *reviewRunner) string { return r.stdin },
			schema:   func(r *reviewRunner) string { return argAfter(r.args, "--json-schema") },
		},
		{
			name:     "grok",
			make:     func(c *core.Config, r providers.Runner) providers.Provider { return providers.NewGrokProvider(c, r) },
			stdout:   `{"type":"result","subtype":"success","is_error":false,"result":"done","structured_output":` + answer + `}` + "\n",
			readOnly: []string{"--sandbox", "read-only"},
			banned:   []string{"-p"},
			prompt:   func(r *reviewRunner) string { return r.files["--prompt-file"] },
			schema:   func(r *reviewRunner) string { return argAfter(r.args, "--json-schema") },
		},
		{
			name:     "agy",
			make:     func(c *core.Config, r providers.Runner) providers.Provider { return providers.NewAgyProvider(c, r) },
			stdout:   `{"event":"init"}` + "\n" + `{"event":"result","result":{"status":"SUCCESS","response":"done","structured_output":` + answer + `}}` + "\n",
			readOnly: []string{"--print=", "--mode", "plan", "--input-format", "stream-json"},
			banned:   []string{"--dangerously-skip-permissions", "-p"},
			prompt:   func(r *reviewRunner) string { return r.stdin },
			schema:   func(r *reviewRunner) string { return r.files["--json-schema"] },
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := &reviewRunner{stdout: []byte(c.stdout)}
			prompt := "Review this diff.\n" + secretDiff
			res, err := c.make(defaultConfig(t), r).Invoke(context.Background(), prompt,
				providers.InvokeOptions{ReadOnly: true, Schema: core.ReviewSchema})
			if err != nil {
				t.Fatalf("Invoke: %v", err)
			}
			argv := strings.Join(r.args, "\x00")
			if strings.Contains(argv, "SECRET-DIFF-LINE") {
				t.Errorf("the diff is in argv, visible to ps: %q", r.args)
			}
			if !strings.Contains(argv, strings.Join(c.readOnly, "\x00")) {
				t.Errorf("argv lacks read-only %v: %q", c.readOnly, r.args)
			}
			for _, b := range c.banned {
				if slices.Contains(r.args, b) {
					t.Errorf("argv still has %q: %q", b, r.args)
				}
			}
			if got := c.prompt(r); !strings.Contains(got, "SECRET-DIFF-LINE") {
				t.Errorf("the prompt never reached the CLI off argv; got %q", got)
			}
			if got := c.schema(r); !strings.Contains(got, `"failing_scenario"`) {
				t.Errorf("schema not passed: %q", got)
			}
			if c.name == "agy" {
				// agy cannot be made read-only, so it runs where there is
				// nothing to write over: an empty directory, removed after.
				if r.dir == "" || r.dirEntries != 0 {
					t.Errorf("agy ran in %q with %d entries; want a fresh empty directory", r.dir, r.dirEntries)
				}
				if _, err := os.Stat(r.dir); err == nil {
					t.Errorf("agy's scratch directory %s was not removed", r.dir)
				}
			} else if r.dir != "" {
				t.Errorf("%s ran in %q; want the caller's directory (the repo)", c.name, r.dir)
			}
			if res.Content != answer {
				t.Errorf("Content = %q, want the structured answer", res.Content)
			}
		})
	}
}

// TestNormalModeIsUnchanged — consult and council keep today's argv.
func TestNormalModeIsUnchanged(t *testing.T) {
	r := &reviewRunner{stdout: []byte(`{"is_error":false,"result":"hi"}`)}
	if _, err := providers.NewClaudeProvider(defaultConfig(t), r).Invoke(context.Background(), "hello", providers.InvokeOptions{}); err != nil {
		t.Fatal(err)
	}
	if r.args[0] != "-p" || r.args[1] != "hello" || r.stdin != "" {
		t.Fatalf("normal claude call changed: %q stdin=%q", r.args, r.stdin)
	}
}

func argAfter(args []string, flag string) string {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

func jsonQuote(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
}

// TestGrokReviewUsesStructuredOutputWhenTextIsEmpty — the schema'd answer is
// the result; an empty free-text field must not fail the call.
func TestGrokReviewUsesStructuredOutputWhenTextIsEmpty(t *testing.T) {
	r := &reviewRunner{stdout: []byte(`{"type":"result","subtype":"success","is_error":false,"result":"","structured_output":` + answer + `}` + "\n")}
	res, err := providers.NewGrokProvider(defaultConfig(t), r).Invoke(context.Background(), "p",
		providers.InvokeOptions{ReadOnly: true, Schema: core.ReviewSchema})
	if err != nil || res.Content != answer {
		t.Fatalf("got %v, %v; want the structured answer", res, err)
	}
}
