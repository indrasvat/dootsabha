package providers_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/indrasvat/dootsabha/internal/core"
	"github.com/indrasvat/dootsabha/internal/providers"
)

// agyRefused is the result agy 1.6.4 returned when a review wanted to run
// `ls -la`: print mode refused, the turn ended empty, and the exit code was 0.
const agyRefused = `{"conversation_id":"ba969d0c","status":"SUCCESS","response":"","num_turns":1,"denied_actions":[{"action":"command","display_name":"Bash"}]}`

// TestARefusedPermissionIsNamed (issue #60): an agent that stopped because a
// permission was refused used to fail with "empty response".
func TestARefusedPermissionIsNamed(t *testing.T) {
	review := providers.InvokeOptions{ReadOnly: true, Schema: core.ReviewSchema, Root: "/work/repo"}
	cases := []struct {
		name   string
		make   func(*core.Config, providers.Runner) providers.Provider
		opts   providers.InvokeOptions
		stdout string
		want   string
	}{
		{"agy review", newAgy, review, `{"event":"init"}` + "\n" + `{"event":"result","result":` + agyRefused + `}` + "\n", "Bash"},
		{
			"agy consult, two tools, one twice", newAgy,
			providers.InvokeOptions{},
			`{"status":"SUCCESS","response":"","denied_actions":[{"action":"command","display_name":"Bash"},{"action":"read_url"},{"action":"command","display_name":"Bash"}]}`, "Bash, read_url",
		},
		{
			"claude",
			func(c *core.Config, r providers.Runner) providers.Provider { return providers.NewClaudeProvider(c, r) },
			review,
			`{"is_error":false,"result":"","permission_denials":[{"tool_name":"Bash","tool_use_id":"t","tool_input":{"command":"ls"}}]}`, "Bash",
		},
		{
			"codex",
			func(c *core.Config, r providers.Runner) providers.Provider { return providers.NewCodexProvider(c, r) },
			review,
			`{"type":"item.completed","item":{"id":"i","type":"command_execution","command":"ls -la","status":"declined"}}` + "\n" + `{"type":"turn.completed"}` + "\n", "command_execution",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := c.make(defaultConfig(t), &reviewRunner{stdout: []byte(c.stdout)}).Invoke(context.Background(), "p", c.opts)
			if err == nil {
				t.Fatal("a refused turn with no answer succeeded")
			}
			if !strings.Contains(err.Error(), "refused permission to use "+c.want+",") {
				t.Errorf("error does not name the refused tool %s: %v", c.want, err)
			}
		})
	}
}

// TestARefusalDoesNotDiscardAnAnswer — a refusal the agent worked around is not
// a failure.
func TestARefusalDoesNotDiscardAnAnswer(t *testing.T) {
	r := &reviewRunner{stdout: []byte(`{"event":"result","result":{"status":"SUCCESS","response":"x","structured_output":` + answer +
		`,"denied_actions":[{"action":"command","display_name":"Bash"}]}}` + "\n")}
	res, err := newAgy(defaultConfig(t), r).Invoke(context.Background(), "p", providers.InvokeOptions{ReadOnly: true, Schema: core.ReviewSchema, Root: "/work/repo"})
	if err != nil || res.Content != answer {
		t.Fatalf("got %v, %v; want the answer", res, err)
	}
}

// TestAgyReviewPermissions — in print mode a permission agy must ask for ends the
// turn. So a review denies every action but reading, and allows reading only the
// checkout: a hostile diff could ask for a private file elsewhere.
func TestAgyReviewPermissions(t *testing.T) {
	r := &reviewRunner{stdout: []byte(`{"event":"result","result":{"response":"x","structured_output":` + answer + `}}` + "\n")}
	if _, err := newAgy(defaultConfig(t), r).Invoke(context.Background(), "the prompt",
		providers.InvokeOptions{ReadOnly: true, Schema: core.ReviewSchema, Root: "/work/my repo"}); err != nil {
		t.Fatal(err)
	}
	var s struct {
		ToolPermission string
		Permissions    struct{ Allow, Deny []string }
	}
	if err := json.Unmarshal([]byte(argAfter(r.args, "--settings")), &s); err != nil {
		t.Fatalf("--settings is not JSON: %v in %q", err, r.args)
	}
	if s.ToolPermission != "request-review" {
		t.Errorf("toolPermission = %q; a user's \"strict\" would ask even for reads", s.ToolPermission)
	}
	if !slices.Equal(s.Permissions.Allow, []string{"read_file(/work/my repo)"}) {
		t.Errorf("allow = %q, want reads of the checkout only", s.Permissions.Allow)
	}
	for _, d := range []string{"write_file(*)", "command(*)", "read_url(*)", "execute_url(*)", "mcp(*)"} {
		if !slices.Contains(s.Permissions.Deny, d) {
			t.Errorf("deny lacks %s: %q", d, s.Permissions.Deny)
		}
	}
	if !slices.Contains(r.args, "--sandbox") {
		t.Errorf("argv lacks --sandbox: %q", r.args)
	}
	// agy runs in an empty directory, so it must be told where the code is.
	if !strings.Contains(r.stdin, "/work/my repo") || !strings.Contains(r.stdin, "the prompt") {
		t.Errorf("stdin lacks the repository path or the prompt: %q", r.stdin)
	}
}

// TestAgyReviewNeedsACheckout — a read rule with no path could cover every file.
func TestAgyReviewNeedsACheckout(t *testing.T) {
	r := &reviewRunner{}
	_, err := newAgy(defaultConfig(t), r).Invoke(context.Background(), "p", providers.InvokeOptions{ReadOnly: true})
	if err == nil || r.args != nil {
		t.Fatalf("agy ran with no checkout to read: err=%v argv=%q", err, r.args)
	}
}

func newAgy(c *core.Config, r providers.Runner) providers.Provider {
	return providers.NewAgyProvider(c, r)
}
