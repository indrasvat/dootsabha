package core

import (
	"context"
	"errors"
	"time"
)

// DefaultInvokeTimeout bounds a single provider call when neither a flag nor
// the config supplies one. Lives here because both the CLI and the strategy
// plugin need it, and two copies of a default are two chances to disagree.
const DefaultInvokeTimeout = 15 * time.Minute

// TimeoutScope names which of a pipeline's two deadlines fired. A timeout is
// only actionable if the caller knows which knob to turn.
const (
	TimeoutScopeInvocation = "invocation"
	TimeoutScopeSession    = "session"
)

// Budget separates the two deadlines a multi-agent pipeline needs: `timeout` is
// what ONE provider invocation may take, `session_timeout` is what the whole
// pipeline may take.
//
// Sharing a single deadline across every call — the behaviour before GitHub
// issue #20 — turns the budget into a race between stages. A `review` run with
// `--timeout 8m` gave the author 5m38s and the reviewer whatever was left, then
// reported the reviewer as the thing that timed out. The author was the cost;
// the reviewer was the symptom.
//
// Step hands out a fresh per-invocation context each time, parented to the
// session context so the pipeline ceiling still binds. A zero or negative
// duration disables that bound.
type Budget struct {
	ctx       context.Context
	cancel    context.CancelFunc
	perInvoke time.Duration
	session   time.Duration
	windows   map[string]time.Duration // a provider's own per-call window
	notes     map[string]string        // why a provider's window is short
}

// WithWindows gives the named providers their own per-call windows; every
// other provider keeps perInvoke. notes explain a window shorter than the
// provider's default, for the timeout message. Call before the first step.
func (b *Budget) WithWindows(windows map[string]time.Duration, notes map[string]string) *Budget {
	b.windows, b.notes = windows, notes
	return b
}

// PerInvokeFor returns provider's per-invocation limit (0 = unbounded).
func (b *Budget) PerInvokeFor(provider string) time.Duration {
	if d, ok := b.windows[provider]; ok {
		return d
	}
	return b.perInvoke
}

// Windows returns every provider-specific window, for the engine's InvokeOptions.
func (b *Budget) Windows() map[string]time.Duration { return b.windows }

// NoteFor explains why provider's window is shorter than its default, or "".
func (b *Budget) NoteFor(provider string) string { return b.notes[provider] }

// StepFor is Step with provider's own window.
func (b *Budget) StepFor(provider string) (context.Context, context.CancelFunc) {
	return StepContext(b.ctx, b.PerInvokeFor(provider))
}

// NewBudget creates a pipeline budget. Either duration may be 0 (or negative,
// which is normalised to 0) to disable that bound.
func NewBudget(perInvoke, session time.Duration) *Budget {
	if perInvoke < 0 {
		perInvoke = 0
	}
	if session < 0 {
		session = 0
	}
	b := &Budget{perInvoke: perInvoke, session: session}
	if session > 0 {
		b.ctx, b.cancel = context.WithTimeout(context.Background(), session)
	} else {
		b.ctx, b.cancel = context.WithCancel(context.Background())
	}
	return b
}

// Session returns the pipeline-wide context. Pass it to anything that spans
// stages; pass Step's context to a single provider call.
func (b *Budget) Session() context.Context { return b.ctx }

// PerInvoke returns the per-invocation limit (0 = unbounded).
func (b *Budget) PerInvoke() time.Duration { return b.perInvoke }

// SessionLimit returns the whole-pipeline limit (0 = unbounded).
func (b *Budget) SessionLimit() time.Duration { return b.session }

// Step returns a fresh context for one provider invocation. The caller must
// call the returned cancel when that invocation finishes — deferring it to the
// end of a multi-step pipeline would hold one timer per step.
//
// Safe for concurrent use: council dispatches agents in parallel.
func (b *Budget) Step() (context.Context, context.CancelFunc) {
	return StepContext(b.ctx, b.perInvoke)
}

// Close cancels the session context and, with it, every outstanding step. It is
// the caller's deferred cleanup, so a killed pipeline takes its provider
// subprocesses down with it rather than orphaning them.
func (b *Budget) Close() { b.cancel() }

// SessionExpired reports whether the pipeline-wide deadline fired, as opposed to
// the budget simply having been closed.
func (b *Budget) SessionExpired() bool {
	return errors.Is(b.ctx.Err(), context.DeadlineExceeded)
}

// TimeoutScope names the deadline responsible for a failure. A step context
// inherits DeadlineExceeded from an expired session, so the two are told apart
// by asking the session directly rather than by inspecting the step's error.
//
// Prefer ScopeOf when the step's own context is available: this answers "is the
// session spent now?", which can differ from "which timer killed that call" if
// the session expires while a killed subprocess is still in its grace period.
func (b *Budget) TimeoutScope() string {
	if b.SessionExpired() {
		return TimeoutScopeSession
	}
	return TimeoutScopeInvocation
}

// ScopeOf names the deadline that bounded a step, decided from the deadlines
// themselves rather than from which timer happened to fire first.
//
// A step's deadline is the earlier of (now + per-invocation) and the session's.
// If the step's deadline is not earlier than the session's, the session is what
// bounded it. Comparing the two is exact and free of the timing race that
// asking "has the session expired yet?" after the fact would have.
func (b *Budget) ScopeOf(step context.Context) string {
	sessionDeadline, hasSession := b.ctx.Deadline()
	if !hasSession {
		return TimeoutScopeInvocation
	}
	stepDeadline, hasStep := step.Deadline()
	if !hasStep || !stepDeadline.Before(sessionDeadline) {
		return TimeoutScopeSession
	}
	return TimeoutScopeInvocation
}

// StepContext derives a per-invocation context from parent, bounded by d.
// d <= 0 means no per-invocation bound — parent's deadline, if any, still binds.
//
// Context semantics do the clipping: the effective deadline is always the
// earlier of parent's and d, so a per-invocation budget can never outlive the
// session ceiling.
func StepContext(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if d <= 0 {
		return context.WithCancel(parent)
	}
	return context.WithTimeout(parent, d)
}
