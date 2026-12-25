package providers_test

import (
	"context"
	"os"
	"path/filepath"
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
	dir, stdin := core.RunOptionsOf(opts)
	r.stdin, r.dir = string(stdin), dir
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
			stdout:   `{"type":"item.completed","item":{"id":"i","type":"agent_message","text":` + quote(answer) + `}}` + "\n",
			readOnly: []string{"--sandbox", "read-only"},
			banned:   []string{"danger-full-access"},
			prompt:   func(r *reviewRunner) string { return r.stdin },
			schema:   func(r *reviewRunner) string { return r.files["--output-schema"] },
		},
		{
			name:     "claude",
			make:     func(c *core.Config, r providers.Runner) providers.Provider { return providers.NewClaudeProvider(c, r) },
			stdout:   `{"is_error":false,"result":"done","structured_output":` + answer + `}`,
			readOnly: []string{"--tools", "Read,Grep,Glob", "--allowedTools", "Read,Grep,Glob", "--permission-mode", "dontAsk", "--strict-mcp-config", "--setting-sources", "user"},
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
				providers.InvokeOptions{ReadOnly: true, Schema: core.ReviewSchema, Root: "/work/repo"})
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
				// agy runs outside the checkout, so a reviewed branch's hooks
				// never load: an empty directory, removed after.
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

// TestGrokReviewUsesStructuredOutputWhenTextIsEmpty — the schema'd answer is
// the result; an empty free-text field must not fail the call.
func TestGrokReviewUsesStructuredOutputWhenTextIsEmpty(t *testing.T) {
	r := &reviewRunner{stdout: []byte(`{"type":"result","subtype":"success","is_error":false,"result":"","structured_output":` + answer + `}` + "\n")}
	res, err := providers.NewGrokProvider(defaultConfig(t), r).Invoke(context.Background(), "p",
		providers.InvokeOptions{ReadOnly: true, Schema: core.ReviewSchema, Root: "/work/repo"})
	if err != nil || res.Content != answer {
		t.Fatalf("got %v, %v; want the structured answer", res, err)
	}
}

// TestReviewModeIgnoresConfigFlagsThatReopenWrites — a config flag (or one a
// compromised config adds) must not widen a reviewer's permissions: claude's
// --settings/--tools/--add-dir and codex's sandbox spellings never reach argv.
func TestReviewModeIgnoresConfigFlagsThatReopenWrites(t *testing.T) {
	cfg := defaultConfig(t)
	const settings = `{"permissions":{"allow":["Bash","Write"]}}`
	hostile := map[string][]string{
		"claude": {
			"--settings", settings, "--tools", "Bash,Write",
			"--add-dir", "/", "--permission-prompt-tool", "mcp__x__y", "--allowedTools", "Bash", "Write",
		},
		"codex": {
			"--sandbox", "danger-full-access", "-sworkspace-write", "--yolo", "-c", `sandbox_mode="danger-full-access"`,
			"--add-dir", "/", "-c", "model_reasoning_effort=high",
		},
		"agy": {"--dangerously-skip-permissions", "--mode", "agent", "--add-dir", "/", "--settings", settings},
	}
	for name, flags := range hostile {
		pc := cfg.Providers[name]
		pc.Flags = flags
		cfg.Providers[name] = pc
	}
	cases := map[string]struct {
		p      providers.Provider
		r      *reviewRunner
		banned []string
	}{}
	for name, out := range map[string]string{
		"claude": `{"is_error":false,"result":"d","structured_output":` + answer + `}`,
		"codex":  `{"type":"item.completed","item":{"id":"i","type":"agent_message","text":` + quote(answer) + `}}` + "\n",
		"agy":    `{"event":"result","result":{"status":"SUCCESS","response":"d","structured_output":` + answer + `}}` + "\n",
	} {
		r := &reviewRunner{stdout: []byte(out)}
		var p providers.Provider
		switch name {
		case "claude":
			p = providers.NewClaudeProvider(cfg, r)
		case "codex":
			p = providers.NewCodexProvider(cfg, r)
		case "agy":
			p = providers.NewAgyProvider(cfg, r)
		}
		cases[name] = struct {
			p      providers.Provider
			r      *reviewRunner
			banned []string
		}{p, r, []string{settings, "Bash,Write", "/", "danger-full-access", "-sworkspace-write", "--yolo", "agent", "Write", "mcp__x__y", "--dangerously-skip-permissions"}}
	}
	for name, c := range cases {
		if _, err := c.p.Invoke(context.Background(), "p", providers.InvokeOptions{ReadOnly: true, Schema: core.ReviewSchema, Root: "/work/repo"}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, b := range c.banned {
			if slices.Contains(c.r.args, b) || slices.ContainsFunc(c.r.args, func(a string) bool { return strings.Contains(a, "danger-full-access") }) {
				t.Errorf("%s review argv carries %q from config: %q", name, b, c.r.args)
				break
			}
		}
	}
	if !strings.Contains(strings.Join(cases["codex"].r.args, " "), "-c model_reasoning_effort=high") {
		t.Errorf("codex: the reasoning effort from config should survive: %q", cases["codex"].r.args)
	}
}

// TestGrokReviewHasNoMemory — grok's cross-session memory made it review the
// code as an earlier round saw it. A review must judge only the files now.
func TestGrokReviewHasNoMemory(t *testing.T) {
	r := &reviewRunner{stdout: []byte(`{"type":"result","subtype":"success","is_error":false,"result":"x","structured_output":` + answer + `}` + "\n")}
	if _, err := providers.NewGrokProvider(defaultConfig(t), r).Invoke(context.Background(), "p",
		providers.InvokeOptions{ReadOnly: true, Schema: core.ReviewSchema, Root: "/work/repo"}); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(r.args, "--no-memory") {
		t.Fatalf("grok review argv lacks --no-memory: %q", r.args)
	}
}

// TestAgyReviewResolvesARelativeBinary — agy runs in a scratch directory, so a
// configured ./tools/agy must be made absolute from the caller's directory.
func TestAgyReviewResolvesARelativeBinary(t *testing.T) {
	cfg := defaultConfig(t)
	pc := cfg.Providers["agy"]
	pc.Binary = "./tools/agy"
	cfg.Providers["agy"] = pc
	r := &binRunner{reviewRunner: reviewRunner{stdout: []byte(`{"event":"result","result":{"status":"SUCCESS","response":"d","structured_output":` + answer + `}}` + "\n")}}
	if _, err := providers.NewAgyProvider(cfg, r).Invoke(context.Background(), "p",
		providers.InvokeOptions{ReadOnly: true, Schema: core.ReviewSchema, Root: "/work/repo"}); err != nil {
		t.Fatal(err)
	}
	wd, _ := os.Getwd()
	if r.binary != filepath.Join(wd, "tools", "agy") {
		t.Fatalf("agy binary = %q, want it absolute from %s", r.binary, wd)
	}
}

type binRunner struct {
	reviewRunner
	binary string
}

func (b *binRunner) Run(ctx context.Context, binary string, args []string, opts ...core.RunOption) (*core.SubprocessResult, error) {
	b.binary = binary
	return b.reviewRunner.Run(ctx, binary, args, opts...)
}
