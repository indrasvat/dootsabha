package core

import (
	"fmt"
	"strings"
)

const reviewRubric = `You are a code REVIEWER. You may read files in this repository. Never edit, create or delete a file, and never run a command that changes anything. Answer with one JSON object that matches the schema you were given.

Severity:
  P0  crash, data loss, security hole, or a wrong result on a normal path
  P1  a wrong result or hang on a realistic edge case, or a broken contract
  P2  a real defect with a narrow trigger
  P3  polish: naming, clarity, small cleanups

Every finding needs: file (repo-relative), line (as the file is now), claim, failing_scenario (a concrete input or state, and what goes wrong), fix. A finding without a concrete failing scenario is not a finding. Never rate a style preference above P3.
`

// BuildReviewPrompt writes the prompt for one review round.
//
// full reviews the whole change: round 1, or a later round whose earlier
// rounds were never completed by every reviewer. Otherwise the diff is only
// the fix since the last complete round, and a new finding may sit only on a
// line that fix changed — the rule that makes rounds converge instead of
// rediscovering untouched code. open lists earlier findings to re-check.
func BuildReviewPrompt(full bool, round int, base, brief, diff string, open []Finding) string {
	var b strings.Builder
	b.WriteString(reviewRubric)
	if s := strings.TrimSpace(brief); s != "" {
		fmt.Fprintf(&b, "\nWhat the change is meant to do, from its author:\n%s\n", s)
	}
	if len(open) > 0 {
		fmt.Fprintf(&b, "\nThis is round %d. These findings from earlier rounds are not resolved (lines as the files are now):\n\n", round)
		for _, f := range open {
			fmt.Fprintf(&b, "- %s [%s] %s:%d — %s\n", f.ID, f.Severity, f.File, f.Line, oneLine(f.Claim))
			if f.FailingScenario != "" {
				fmt.Fprintf(&b, "    scenario: %s\n", oneLine(f.FailingScenario))
			}
		}
	}
	switch {
	case full:
		fmt.Fprintf(&b, "\nReview this change (git diff %s):\n\n```diff\n%s\n```\n", base, strings.TrimRight(diff, "\n"))
		b.WriteString("\nReport every defect the change introduces or exposes.\n")
	case strings.TrimSpace(diff) == "":
		// Asked only to confirm closes a round with a failed reviewer could not.
		b.WriteString("\nNothing changed since the last round every reviewer completed. Re-check each finding above " +
			"against the files as they are now; report no new findings.\n")
	default:
		fmt.Fprintf(&b, "\nThe diff below is ONLY the fix made since the last round:\n\n```diff\n%s\n```\n", strings.TrimRight(diff, "\n"))
		b.WriteString("\nPut a finding in \"findings\" ONLY if it is on a line this fix changed — a bug the fix itself introduced. " +
			"Anything else you notice goes in \"notes\"; it does not block.\n")
	}
	if len(open) > 0 {
		b.WriteString(`For EVERY id above, add one entry to "prior": "closed" (evidence: the file:line that fixes it), "still_open" (evidence: why the fix does not), or "unverified" (you cannot tell).` + "\n")
	} else {
		b.WriteString("\"prior\" must be [].\n")
	}
	return b.String()
}

// BuildRepairPrompt asks an agent to restate an answer that did not match the
// schema. It carries only that answer: the agent must not review again.
func BuildRepairPrompt(raw string) string {
	return "Your previous answer did not match the required JSON schema. Rewrite it as ONE JSON object that matches the schema exactly, keeping the same findings and statuses. Do not review the code again and add nothing new.\n\nPrevious answer:\n\n" + raw
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
