package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/indrasvat/dootsabha/internal/core"
	"github.com/indrasvat/dootsabha/internal/output"
	"github.com/indrasvat/dootsabha/internal/providers"
)

// reviewJSON is the top-level JSON output for the review command.
type reviewJSON struct {
	Author reviewAgentJSON `json:"author"`
	Review reviewAgentJSON `json:"review"`
	Meta   reviewMeta      `json:"meta"`
}

// reviewAgentJSON holds per-agent results in JSON output.
type reviewAgentJSON struct {
	Provider   string   `json:"provider"`
	Model      string   `json:"model"`
	Content    string   `json:"content"`
	DurationMs int64    `json:"duration_ms"`
	CostUSD    *float64 `json:"cost_usd"`
	TokensIn   *int     `json:"tokens_in"`
	TokensOut  *int     `json:"tokens_out"`
}

// reviewMeta holds aggregate metadata for the review pipeline.
type reviewMeta struct {
	SchemaVersion  int               `json:"schema_version"`
	Strategy       string            `json:"strategy"`
	DurationMs     int64             `json:"duration_ms"`
	TotalCostUSD   float64           `json:"total_cost_usd"`
	TotalTokensIn  int               `json:"total_tokens_in"`
	TotalTokensOut int               `json:"total_tokens_out"`
	Providers      map[string]string `json:"providers"`
}

func newReviewCmd() *cobra.Command {
	var (
		author   string
		reviewer string
		model    string
		dr       diffReview
	)

	cmd := &cobra.Command{
		Use:     "review <prompt> | review --diff <rev|range>",
		Aliases: []string{"sameeksha", "समीक्षा"},
		Short:   "review (sameeksha) — Review a diff read-only, or run author + reviewer",
		Long: `review --diff <rev|range>: independent, read-only reviewers check a code
change and return findings as data; dootsabha computes the verdict (SHIP, FIX or
INCOMPLETE). --diff works like git diff: a revision compares the working tree
(untracked files included), A..B and A...B compare commits. Round 2 onwards:
--prior <round result> re-checks only the fix against the findings still open.
A range is reviewed in a temporary checkout of its end, so your own checkout
never has to match it. Between rounds --diff may move on: a fix committed on
top (A..B, then A..HEAD), an amend, or a rebase onto a newer start; .meta.scope
says whether reviewers saw the whole change or only what changed since.

review <prompt>: one agent produces output, another reviews it.

समीक्षा (sameeksha) — कोड परिवर्तन की केवल-पठन समीक्षा, या एक एजेंट बनाए और दूसरा परखे।

  R="$(git rev-parse --git-dir)/dootsabha"; mkdir -p "$R"   # outside the working tree
  echo "What the change does; where a bug would hurt" > "$R/brief.md"
  dootsabha review --diff main --brief "$R/brief.md" --json > "$R/r1.json"
  dootsabha review --diff main --prior "$R/r1.json" --json > "$R/r2.json"

Exit codes: 0 success (a FIX verdict is a successful review), 2 bad command or
round cap reached, 3 no reviewer usable, 4 timeout, 5 a reviewer failed or the
working tree changed, 6 config error`,
		Args: func(cmd *cobra.Command, args []string) error {
			if flagSet(cmd, "diff", "antar") {
				return nil // runDiffReview refuses a prompt with a message of its own
			}
			return usageArgs(cobra.ExactArgs(1))(cmd, args)
		},
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if flagSet(cmd, "diff", "antar") {
				// Diff mode opens the progress file itself, after checking it
				// is not inside the working tree under review.
				dr.model = model
				return runDiffReview(cmd, args, dr)
			}
			if err := startProgress(cmd); err != nil {
				return err
			}
			if flagSet(cmd, "prior", "purva", "brief", "saar", "fail-on", "seema", "dismiss", "tyaag", "max-rounds", "avadhi", "reviewers", "sameekshak") {
				return &ExitError{Code: core.ExitUsage, Message: "--prior, --brief, --fail-on, --dismiss, --max-rounds and --reviewers need --diff"}
			}
			// Resolve bilingual flag aliases (Spike 0.6 Finding 6).
			if kartaa, _ := cmd.Flags().GetString("kartaa"); kartaa != "" && author == "" {
				author = kartaa
			}
			if pareekshak, _ := cmd.Flags().GetString("pareekshak"); pareekshak != "" && reviewer == "" {
				reviewer = pareekshak
			}

			prompt := args[0]

			cfg, err := core.LoadConfig(configFile)
			if err != nil {
				return &ExitError{Code: core.ExitConfig, Message: fmt.Sprintf("load config: %s", err)}
			}

			// Author and reviewer each get their own invocation window, inside
			// one pipeline ceiling (issue #20). Two calls.
			budget := newBudget(cmd, cfg, 2, []string{author, reviewer})
			defer budget.Close()
			outcome := newOutcome(budget)

			runner := &core.SubprocessRunner{}

			authorProv, err := getProvider(author, cfg, runner)
			if err != nil {
				return &ExitError{Code: core.ExitUsage, Message: err.Error()}
			}
			reviewerProv, err := getProvider(reviewer, cfg, runner)
			if err != nil {
				return &ExitError{Code: core.ExitUsage, Message: err.Error()}
			}
			warnGrokInTempDir([]string{author, reviewer})

			rc := output.NewRenderContext(os.Stdout, jsonOutput)
			invokeOpts := providers.InvokeOptions{
				Model:   model,
				Timeout: budget.PerInvoke(),
			}

			// Render header (TTY only, not JSON).
			if rc.IsTTY && !rc.IsJSON() {
				info := fmt.Sprintf("author: %s · reviewer: %s", author, reviewer)
				fmt.Fprintln(os.Stdout, output.CommandHeader(rc, "Review", info)) //nolint:errcheck
				fmt.Fprintln(os.Stdout)                                           //nolint:errcheck
			}

			progress.runStarted(run{
				command: "review", agents: []string{author, reviewer}, author: author,
				timeout: budget.PerInvoke(), windows: budget.Windows(), sessionTimeout: budget.SessionLimit(),
			})

			// Step 1: Invoke author.
			totalStart := time.Now()
			authorResult, err := outcome.Invoke("author", authorProv, author, prompt, invokeOpts)
			if err != nil {
				exit := outcome.Exit(fmt.Sprintf("author (%s) failed: %s", author, err))
				if rc.IsJSON() {
					emitErrorJSON(author, exit.Error())
				}
				return exit
			}

			// Step 2: Construct review prompt and invoke reviewer.
			reviewPrompt := fmt.Sprintf(
				"Review the following output from %s. Identify strengths, weaknesses, errors. Be specific.\n\n%s",
				author, authorResult.Content,
			)
			reviewerResult, err := outcome.Invoke("review", reviewerProv, reviewer, reviewPrompt, invokeOpts)
			totalDuration := time.Since(totalStart)

			if err != nil {
				// Reviewer failed — return author result with error.
				if rc.IsJSON() {
					_ = renderReviewJSON(authorResult, nil, author, reviewer, totalDuration)
				} else {
					renderReviewSection(rc, author, "(author)", authorResult)
				}
				// The author already produced content, which is in the payload, so
				// this is a partial result rather than nothing — a distinction
				// Exit draws from the ledger, not from a judgement here.
				return outcome.Exit(fmt.Sprintf("reviewer (%s) failed: %s", reviewer, err))
			}

			// Render output.
			if rc.IsJSON() {
				if err := renderReviewJSON(authorResult, reviewerResult, author, reviewer, totalDuration); err != nil {
					return err
				}
				return outcome.Exit(fmt.Sprintf("author (%s) or reviewer (%s) failed", author, reviewer))
			}

			renderReviewTTY(rc, author, reviewer, authorResult, reviewerResult, totalDuration)
			return outcome.Exit(fmt.Sprintf("author (%s) or reviewer (%s) failed", author, reviewer))
		},
	}

	f := cmd.Flags()
	f.StringVar(&author, "author", "codex", "Agent that produces initial output (claude, codex, agy, grok)")
	f.String("kartaa", "", "Alias for --author (कर्ता)")
	_ = f.MarkHidden("kartaa")
	f.StringVar(&reviewer, "reviewer", "claude", "Agent that reviews the output (claude, codex, agy, grok)")
	f.String("pareekshak", "", "Alias for --reviewer (परीक्षक)")
	_ = f.MarkHidden("pareekshak")
	f.StringVar(&model, "model", "", "Override model for every agent")

	// review --diff
	f.StringVar(&dr.diff, "diff", "", "Review this change read-only: a revision (vs the working tree), A..B or A...B")
	f.String("antar", "", "Alias for --diff (अन्तर)")
	f.StringVar(&dr.prior, "prior", "", "Result JSON of the previous round: re-check only the fix")
	f.String("purva", "", "Alias for --prior (पूर्व)")
	f.StringVar(&dr.reviewers, "reviewers", defaultDiffReviewers, "Comma-separated reviewers for --diff (claude, codex, agy, grok)")
	f.String("sameekshak", "", "Alias for --reviewers (समीक्षक)")
	f.StringVar(&dr.brief, "brief", "", "File saying what the change is meant to do and where to look")
	f.String("saar", "", "Alias for --brief (सार)")
	f.StringVar(&dr.failOn, "fail-on", defaultFailOn, "Lowest severity that blocks: P0, P1 or P2")
	f.String("seema", "", "Alias for --fail-on (सीमा)")
	f.StringArrayVar(&dr.dismiss, "dismiss", nil, "Reject a prior finding: <id>=<reason> (repeatable)")
	f.StringArray("tyaag", nil, "Alias for --dismiss (त्याग)")
	f.IntVar(&dr.maxRounds, "max-rounds", defaultMaxRounds, "Refuse a round past this one (exit 2, no agent called)")
	f.Int("avadhi", 0, "Alias for --max-rounds (अवधि)")
	for _, alias := range []string{"antar", "purva", "sameekshak", "saar", "seema", "tyaag", "avadhi"} {
		_ = f.MarkHidden(alias)
	}
	addProgressFlag(cmd)

	return cmd
}

// toAgentJSON converts a ProviderResult to JSON output, handling nil results.
func toAgentJSON(name string, r *providers.ProviderResult) reviewAgentJSON {
	if r == nil {
		return reviewAgentJSON{Provider: name}
	}
	j := reviewAgentJSON{
		Provider:   name,
		Model:      r.Model,
		Content:    r.Content,
		DurationMs: r.Duration.Milliseconds(),
	}
	if r.CostUSD > 0 {
		cost := r.CostUSD
		j.CostUSD = &cost
	}
	if r.TokensIn > 0 {
		t := r.TokensIn
		j.TokensIn = &t
	}
	if r.TokensOut > 0 {
		t := r.TokensOut
		j.TokensOut = &t
	}
	return j
}

// renderReviewJSON writes the review result as JSON to stdout.
func renderReviewJSON(authorResult, reviewerResult *providers.ProviderResult, authorName, reviewerName string, totalDuration time.Duration) error {
	providerStatus := map[string]string{authorName: "ok"}
	if reviewerResult != nil {
		providerStatus[reviewerName] = "ok"
	} else {
		providerStatus[reviewerName] = "error"
	}

	var totalCost float64
	var totalIn, totalOut int
	if authorResult != nil {
		totalCost += authorResult.CostUSD
		totalIn += authorResult.TokensIn
		totalOut += authorResult.TokensOut
	}
	if reviewerResult != nil {
		totalCost += reviewerResult.CostUSD
		totalIn += reviewerResult.TokensIn
		totalOut += reviewerResult.TokensOut
	}

	data := reviewJSON{
		Author: toAgentJSON(authorName, authorResult),
		Review: toAgentJSON(reviewerName, reviewerResult),
		Meta: reviewMeta{
			SchemaVersion:  1,
			Strategy:       "review",
			DurationMs:     totalDuration.Milliseconds(),
			TotalCostUSD:   totalCost,
			TotalTokensIn:  totalIn,
			TotalTokensOut: totalOut,
			Providers:      providerStatus,
		},
	}

	markJSONWritten()
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(data); err != nil {
		return fmt.Errorf("write json: %w", err)
	}
	return nil
}

// renderReviewSection renders a single agent's output section with a SectionDivider.
func renderReviewSection(rc *output.RenderContext, provName, role string, result *providers.ProviderResult) {
	if rc.IsTTY {
		fmt.Fprintln(os.Stdout, output.SectionDivider(rc, fmt.Sprintf("%s: %s", role, provName), "")) //nolint:errcheck
		fmt.Fprintln(os.Stdout)                                                                       //nolint:errcheck
	}
	fmt.Fprintln(os.Stdout, result.Content) //nolint:errcheck
}

// renderReviewTTY renders the full review pipeline output to the terminal.
func renderReviewTTY(rc *output.RenderContext, authorName, reviewerName string, authorResult, reviewerResult *providers.ProviderResult, totalDuration time.Duration) {
	renderReviewSection(rc, authorName, "Author", authorResult)

	if rc.IsTTY {
		fmt.Fprintln(os.Stdout) //nolint:errcheck
	}

	renderReviewSection(rc, reviewerName, "Review", reviewerResult)

	if rc.IsTTY {
		// Footer.
		fmt.Fprintln(os.Stdout, output.ContentSeparator(rc)) //nolint:errcheck

		totalCost := authorResult.CostUSD + reviewerResult.CostUSD
		totalIn := authorResult.TokensIn + reviewerResult.TokensIn
		totalOut := authorResult.TokensOut + reviewerResult.TokensOut

		parts := []string{fmt.Sprintf("%.1fs", totalDuration.Seconds())}
		if totalCost > 0 {
			parts = append(parts, fmt.Sprintf("$%.3f", totalCost))
		}
		if totalIn > 0 || totalOut > 0 {
			parts = append(parts, fmt.Sprintf("%s in · %s out", fmtTokens(totalIn), fmtTokens(totalOut)))
		}
		fmt.Fprintln(os.Stdout, output.FooterMetrics(rc, parts...)) //nolint:errcheck
	}
}

// fmtTokens formats a token count with comma separators.
func fmtTokens(n int) string {
	if n < 1000 {
		return fmt.Sprintf("%d", n)
	}
	return fmt.Sprintf("%d,%03d", n/1000, n%1000)
}
