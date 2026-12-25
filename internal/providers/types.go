// Package providers defines the Provider interface and shared types for
// all दूतसभा agent backends (Claude, Codex, Antigravity, Grok).
package providers

import (
	"context"
	"time"

	"github.com/indrasvat/dootsabha/internal/core"
)

// Runner abstracts subprocess execution so providers can be unit-tested
// without spawning real processes. *core.SubprocessRunner satisfies this
// interface directly.
type Runner interface {
	Run(ctx context.Context, binary string, args []string, opts ...core.RunOption) (*core.SubprocessResult, error)
}

// Provider is the interface all agent providers implement.
type Provider interface {
	Name() string
	Invoke(ctx context.Context, prompt string, opts InvokeOptions) (*ProviderResult, error)
	HealthCheck(ctx context.Context) (*HealthStatus, error)
}

// InvokeOptions configures a single provider invocation.
type InvokeOptions struct {
	Model    string        // override default model (empty = use config default)
	MaxTurns int           // max agent turns (0 = no limit)
	Timeout  time.Duration // per-invocation timeout (0 = use config default)

	// ReadOnly runs the agent for a review: it may read the repository but not
	// write it, and the prompt travels on stdin or in a private file, never in
	// argv. Each provider's Invoke says how its CLI does that.
	ReadOnly bool
	// Schema asks the CLI for output in this JSON schema. When the CLI returns
	// it, Content is that JSON document; otherwise Content is the reply text.
	Schema []byte
	// Dir is the checkout a review reads, when it is not the caller's working
	// directory (a range is reviewed in a worktree of its end).
	Dir string
	// Root is the top of the checkout a review reads. Only agy uses it: it runs
	// outside the checkout, so its prompt must say where the files are.
	Root string
}

// ProviderResult holds the structured output of a successful provider invocation.
type ProviderResult struct {
	Content   string
	Model     string
	Duration  time.Duration
	CostUSD   float64
	TokensIn  int
	TokensOut int
	SessionID string
}

// HealthStatus reports the current health of a provider CLI.
type HealthStatus struct {
	Healthy    bool
	CLIVersion string
	Model      string
	AuthValid  bool
	Error      string
}
