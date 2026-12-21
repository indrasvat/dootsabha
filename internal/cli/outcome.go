package cli

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/indrasvat/dootsabha/internal/core"
	"github.com/indrasvat/dootsabha/internal/providers"
)

// Outcome is the fate of every provider call a pipeline made, and the single
// input to that pipeline's exit code.
//
// Before this, review, refine and council each decided their own exit code from
// their own bookkeeping: inline errors.Is at two call sites in one, a
// hand-tracked deadline/partial pair in another, three result slices in the
// third. Six defects came out of that shape in a single change, four of them
// the same defect — a failure recorded somewhere the aggregator did not look:
//
//	a chair that timed out but whose fallback succeeded carried no error at all
//	a chair that timed out with no fallback had its error replaced on the way out
//	a chair that timed out in round 1 was erased by a healthy round 2
//	a peer review that failed for any non-deadline reason was never counted
//
// The fix is not a second place to record failures — the result types already
// carry them. It is that every command must reach its exit code through the
// same function, and that adding a stage or a result type must be impossible to
// half-finish. TestOutcomeConsumesEveryResultError enforces the second half.
type Outcome struct {
	budget *core.Budget
	mu     sync.Mutex // review --diff runs its reviewers in parallel
	calls  []call
}

// call is one provider invocation's fate. A nil err is a success, which is what
// separates exit 5 ("some failed, output is usable") from exit 3 ("every
// requested agent failed").
type call struct {
	provider string
	scope    string // which budget bounded it; "" means ask the budget
	err      error
}

// newOutcome starts an empty ledger for one pipeline run.
func newOutcome(b *core.Budget) *Outcome { return &Outcome{budget: b} }

// Invoke runs ONE provider call in a fresh per-invocation window and records
// how it went. It is the only way review and refine may call a provider, so
// neither can produce a result the exit decision never sees.
//
// The scope is captured here, from the context that actually bounded the call,
// rather than by asking the budget afterwards — a subprocess sitting in its
// SIGTERM grace period can let a later session expiry rewrite the diagnosis.
//
// stage names the call in the progress file.
func (o *Outcome) Invoke(stage string, prov providers.Provider, name, prompt string, opts providers.InvokeOptions) (*providers.ProviderResult, error) {
	ctx, cancel := o.budget.StepFor(name)
	defer cancel()
	scope := o.budget.ScopeOf(ctx)
	var res *providers.ProviderResult
	err := progress.call(stage, name, scope, func() (err error) {
		res, err = prov.Invoke(ctx, prompt, opts)
		return err
	})
	o.record(name, scope, err)
	return res, err
}

// Fail records a failure that happened without an invocation — an agent that
// could not be constructed, or a stage abandoned before it ran. Without this
// such failures are invisible to the exit decision, which is the whole class of
// defect this type exists to close.
func (o *Outcome) Fail(provider string, err error) { o.record(provider, "", err) }

// FailSynthesis records a synthesis that produced nothing. When the fallback
// failed too, each failure goes to its own agent. The fallback is recorded
// first: when both ran out of time, the later deadline (often the session's)
// is the one to report.
func (o *Outcome) FailSynthesis(chair string, err error) {
	var fb *core.FallbackError
	if !errors.As(err, &fb) {
		o.Fail(chair, err)
		return
	}
	o.Fail(fb.Fallback, fb.Err)
	if fb.ChairErr != nil {
		o.Fail(fb.Chair, fb.ChairErr)
	}
}

func (o *Outcome) record(provider, scope string, err error) {
	if scope == "" {
		scope = deadlineScope(err)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.calls = append(o.calls, call{provider: provider, scope: scope, err: err})
}

// InvokeReport runs one reviewer whose answer must parse as a review report,
// and records it as ONE entry: a success only if an answer parsed.
//
// An answer that does not parse gets one repair call, carrying only that
// answer. If the repair parses, the reviewer succeeded; if not, it failed with
// the parse error, so a run where every reviewer answered in prose exits 3
// ("nothing usable"), not 0. A deadline on either call is recorded as such,
// so it still exits 4. raw is the unparsed answer, kept for the caller; res
// carries what the calls cost, success or not.
func (o *Outcome) InvokeReport(prov providers.Provider, name, prompt string, opts providers.InvokeOptions,
) (report *core.Report, res *providers.ProviderResult, raw string, err error) {
	attempt := func(stage, p string) (*providers.ProviderResult, string, error) {
		ctx, cancel := o.budget.StepFor(name)
		defer cancel()
		scope := o.budget.ScopeOf(ctx)
		var r *providers.ProviderResult
		callErr := progress.call(stage, name, scope, func() (err error) {
			r, err = prov.Invoke(ctx, p, opts)
			return err
		})
		if callErr != nil {
			// Carries the scope to the caller's errors[] entry, as the engine's
			// results carry it for council.
			callErr = &scopedError{scope: scope, err: callErr}
		}
		return r, scope, callErr
	}

	res, scope, err := attempt("review", prompt)
	if err != nil {
		o.record(name, scope, err)
		return nil, nil, "", err
	}
	if report, perr := core.ParseReport(res.Content); perr == nil {
		o.record(name, scope, nil)
		return report, res, "", nil
	}
	raw = res.Content
	first := res
	res, scope, err = attempt("repair", core.BuildRepairPrompt(raw))
	if err != nil {
		o.record(name, scope, err)
		return nil, first, raw, err
	}
	// One reviewer, two calls: report what both cost.
	res.Duration += first.Duration
	res.CostUSD += first.CostUSD
	res.TokensIn += first.TokensIn
	res.TokensOut += first.TokensOut
	report, perr := core.ParseReport(res.Content)
	if perr != nil {
		err = fmt.Errorf("%s answered outside the review schema, and the repair did too: %w", name, perr)
		o.record(name, "", err)
		return nil, res, raw, err // raw: the reviewer's own words, not the failed rewrite
	}
	o.record(name, scope, nil)
	return report, res, "", nil
}

// AddDispatches, AddReviews and AddSynthesis fold the engine's results into the
// ledger. The engine invokes agents itself, so its outcomes arrive as data
// rather than through Invoke — and arriving as data is what lets an
// out-of-process strategy plugin reach the same exit decision, since its gRPC
// response converts to these same types.
//
// An error without a scopedError (an out-of-process strategy plugin) leaves
// the budget to be asked at Exit time.
func (o *Outcome) AddDispatches(ds []core.DispatchResult) {
	for _, d := range ds {
		o.record(d.Provider, "", d.Error)
	}
}

func (o *Outcome) AddReviews(rs []core.ReviewResult) {
	for _, r := range rs {
		o.record(r.Reviewer, "", r.Error)
	}
}

// AddSynthesis records the chair's fate. A chair that failed and was replaced
// still failed, so ChairError is recorded even when the fallback produced the
// answer; the synthesis itself is recorded as the agent that actually ran.
func (o *Outcome) AddSynthesis(s *core.SynthesisResult) {
	if s == nil {
		return
	}
	if s.ChairError != nil {
		o.record(s.Chair, "", s.ChairError)
	}
	if s.ChairFallback != "" {
		o.record(s.ChairFallback, "", nil)
	} else if s.ChairError == nil {
		o.record(s.Chair, "", nil)
	}
}

// deadline returns the first call that died on a deadline, with the scope
// recorded when it ran.
func (o *Outcome) deadline() (provider, scope string, err error) {
	for _, c := range o.calls {
		if errors.Is(c.err, context.DeadlineExceeded) {
			return c.provider, c.scope, c.err
		}
	}
	return "", "", nil
}

// laterNote is the short-window note of another agent that also ran out of its
// own window, so the exit names it even when an earlier timeout leads.
func (o *Outcome) laterNote(first string) (provider, note string) {
	for _, c := range o.calls {
		if c.provider != first && c.scope == core.TimeoutScopeInvocation && errors.Is(c.err, context.DeadlineExceeded) {
			if note := o.budget.NoteFor(c.provider); note != "" {
				return c.provider, note
			}
		}
	}
	return "", ""
}

// succeeded reports whether any call produced output.
func (o *Outcome) succeeded() bool {
	for _, c := range o.calls {
		if c.err == nil {
			return true
		}
	}
	return false
}

// failed reports whether any call did not.
func (o *Outcome) failed() bool {
	for _, c := range o.calls {
		if c.err != nil {
			return true
		}
	}
	return false
}

// Exit is the single exit-code decision for every pipeline command.
//
//	4  any call hit a deadline — outranks the partial result it causes
//	0  nothing failed
//	5  something failed but a call succeeded, so there is output to use
//	3  every call failed, so there is nothing to use
//
// "Nothing usable" is derived from the ledger rather than judged per command:
// exit 3 means "every requested agent failed", which is exactly "no call
// succeeded". That is one fewer thing for a new command to get wrong.
//
// A session that expires after the last call succeeded is deliberately NOT a
// timeout: the work finished inside its budget, and only rendering crossed the
// line. Every case where the ceiling actually cut work short shows up as a call
// that failed on a deadline, and is caught above.
func (o *Outcome) Exit(what string) error {
	if provider, scope, err := o.deadline(); err != nil {
		msg := providerTimeoutMessage(o.budget, provider, scope, err)
		if other, note := o.laterNote(provider); note != "" {
			msg += fmt.Sprintf(" (%s also ran out of time: %s)", other, note)
		}
		return &ExitError{Code: core.ExitTimeout, Message: msg}
	}
	if !o.failed() {
		return nil
	}
	if o.succeeded() {
		return &ExitError{
			Code:    core.ExitPartial,
			Message: fmt.Sprintf("partial result: %s", what),
		}
	}
	return &ExitError{Code: core.ExitProvider, Message: what}
}
