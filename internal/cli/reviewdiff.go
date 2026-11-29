package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/spf13/cobra"

	"github.com/indrasvat/dootsabha/internal/core"
	"github.com/indrasvat/dootsabha/internal/output"
	"github.com/indrasvat/dootsabha/internal/providers"
)

// maxDiffBytes caps the diff sent to reviewers in one round. Past this a
// review is mostly noise; the caller should narrow the range or split it.
const maxDiffBytes = 256 << 10

const (
	defaultDiffReviewers = "codex,grok"
	defaultFailOn        = "P1"
	defaultMaxRounds     = 5
)

// diffReview holds `review --diff` flags as given.
type diffReview struct {
	diff, prior, brief, failOn, reviewers, model string
	dismiss                                      []string
	maxRounds                                    int
}

// reviewDoc is the JSON v2 document `review --diff` writes, and the file
// --prior reads back.
type reviewDoc struct {
	Meta   reviewDiffMeta `json:"meta"`
	Data   reviewDiffData `json:"data"`
	Errors []reviewError  `json:"errors"`
}

type reviewDiffMeta struct {
	SchemaVersion int               `json:"schema_version"`
	Command       string            `json:"command"`
	Mode          string            `json:"mode"`
	ReviewSchema  int               `json:"review_schema"`
	Round         int               `json:"round"`
	MaxRounds     int               `json:"max_rounds"`
	Base          string            `json:"base"`
	From          string            `json:"from"`
	Snapshot      string            `json:"snapshot"`
	PriorSnapshot *string           `json:"prior_snapshot"`
	DiffBytes     int               `json:"diff_bytes"`
	FailOn        string            `json:"fail_on"`
	TreeChanged   bool              `json:"tree_changed"`
	Stopped       *string           `json:"stopped"`
	DurationMs    int64             `json:"duration_ms"`
	Reviewers     []string          `json:"reviewers"`
	Providers     map[string]string `json:"providers"`
}

type reviewDiffData struct {
	Verdict    string          `json:"verdict"`
	Findings   []core.Finding  `json:"findings"`
	OutOfScope []core.Finding  `json:"out_of_scope"`
	Reviewers  []reviewerEntry `json:"reviewers"`
	Brief      string          `json:"brief"`
}

type reviewerEntry struct {
	Provider   string   `json:"provider"`
	Model      string   `json:"model"`
	Parse      string   `json:"parse"` // ok | failed | not_run
	Notes      string   `json:"notes"`
	RawText    *string  `json:"raw_text"`
	DurationMs int64    `json:"duration_ms"`
	CostUSD    *float64 `json:"cost_usd"`
	TokensIn   *int     `json:"tokens_in"`
	TokensOut  *int     `json:"tokens_out"`
}

type reviewError struct {
	Provider string `json:"provider"`
	Stage    string `json:"stage"`
	Kind     string `json:"kind"` // provider | timeout | usage | config
	Scope    string `json:"scope,omitempty"`
	Message  string `json:"message"`
}

var objectID = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// runDiffReview is `review --diff`: independent read-only reviewers, findings
// as data, a verdict dootsabha computes, and rounds that re-check only the fix.
//
// Like every pipeline it decides nothing about provider failures itself: each
// reviewer goes through outcome.InvokeReport and the exit comes from
// outcome.Exit. TestPipelineCommandsReachExitThroughOutcome inspects this body.
func runDiffReview(cmd *cobra.Command, o diffReview) error {
	start := time.Now()
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	doc := &reviewDoc{
		Meta: reviewDiffMeta{
			SchemaVersion: 2, Command: "review", Mode: "diff", ReviewSchema: core.ReviewSchemaVersion,
			Round: 1, Base: o.diff, Providers: map[string]string{},
		},
		Data:   reviewDiffData{Findings: []core.Finding{}, OutOfScope: []core.Finding{}, Reviewers: []reviewerEntry{}},
		Errors: []reviewError{},
	}
	usage := func(format string, a ...any) error {
		return failDoc(doc, core.ExitUsage, "usage", fmt.Sprintf(format, a...))
	}

	// ── Everything that can be wrong with the command line, before any call ──
	var prior *reviewDoc
	if o.prior != "" {
		var err error
		if prior, err = readPrior(o.prior); err != nil {
			return usage("--prior %s: %s", o.prior, err)
		}
		if prior.Meta.Base != o.diff {
			return usage("--prior %s reviewed --diff %q, not %q; a round must keep the same --diff", o.prior, prior.Meta.Base, o.diff)
		}
	}
	reviewers, failOn, maxRounds := resolveRoundSettings(cmd, o, prior)
	doc.Meta.FailOn, doc.Meta.MaxRounds, doc.Meta.Reviewers = failOn, maxRounds, reviewers
	if !core.ValidFailOn(failOn) {
		return usage("--fail-on %q: use P0, P1 or P2", failOn)
	}
	if maxRounds < 1 {
		return usage("--max-rounds must be at least 1")
	}
	if err := validateAgentNames(reviewers, "--reviewers"); err != nil {
		return failDoc(doc, core.ExitUsage, "usage", err.Error())
	}
	if dup := firstDuplicate(reviewers); dup != "" {
		return usage("--reviewers names %s twice", dup)
	}
	dismiss, err := parseDismissals(o.dismiss, prior)
	if err != nil {
		return usage("%s", err)
	}
	if prior != nil {
		doc.Meta.Round = prior.Meta.Round + 1
		doc.Data.Brief = prior.Data.Brief
		doc.Data.Findings = prior.Data.Findings
	}
	if doc.Meta.Round > maxRounds {
		// The cap is checked before any agent is built, so a capped loop
		// costs nothing. The verdict stands as the last round left it.
		stopped := "round_cap"
		doc.Meta.Stopped = &stopped
		doc.Meta.Round = prior.Meta.Round
		doc.Data.Verdict = prior.Data.Verdict
		return failDoc(doc, core.ExitUsage, "usage", fmt.Sprintf(
			"round cap reached: %s was round %d of --max-rounds %d; stop reviewing and decide on verdict %s",
			o.prior, prior.Meta.Round, maxRounds, doc.Data.Verdict))
	}
	if o.brief != "" {
		b, err := os.ReadFile(o.brief)
		if err != nil {
			return usage("--brief: %s", err)
		}
		doc.Data.Brief = string(b)
	}

	cfg, err := core.LoadConfig(configFile)
	if err != nil {
		return failDoc(doc, core.ExitConfig, "config", fmt.Sprintf("load config: %s", err))
	}

	// ── The change under review ──
	cwd, err := os.Getwd()
	if err != nil {
		return usage("%s", err)
	}
	repo, err := core.OpenRepo(ctx, cwd)
	if err != nil {
		return usage("%s", err)
	}
	// The review's own files must stay out of the tree it snapshots, or round 2
	// reviews the round-1 result and a progress file trips the write check.
	own := []struct{ flag, path string }{{"--prior", o.prior}, {"--brief", o.brief}, {"--progress-file", target.path}}
	for _, p := range own {
		if p.path == "" {
			continue
		}
		if in, err := repo.InWorkingTree(ctx, p.path); err != nil {
			return usage("%s %s: %s", p.flag, p.path, err)
		} else if in {
			return usage("%s %s is inside the working tree under review, so it would become part of the change; "+
				"keep review files outside it (e.g. in \"$(git rev-parse --git-dir)\") or gitignore them", p.flag, p.path)
		}
	}
	if rel, err := repo.UntrackedFile(ctx, os.Stdout); err != nil {
		return usage("%s", err)
	} else if rel != "" {
		return usage("stdout is %s, an untracked file in the working tree under review, so the result would become "+
			"part of the change; redirect it outside (e.g. > \"$(git rev-parse --git-dir)/r1.json\") or gitignore it", rel)
	}
	spec, err := repo.ResolveDiffSpec(ctx, o.diff)
	if err != nil {
		return usage("%s", err)
	}
	doc.Meta.From = spec.From
	treeBefore, err := repo.Snapshot(ctx)
	if err != nil {
		return failDoc(doc, core.ExitError, "provider", err.Error())
	}
	snapshot := treeBefore
	if spec.IsRange {
		if snapshot, err = repo.TreeOf(ctx, spec.To); err != nil {
			return usage("%s", err)
		}
	}
	doc.Meta.Snapshot = snapshot

	diffFrom := spec.From
	if prior != nil {
		ps := prior.Meta.Snapshot
		if !objectID.MatchString(ps) || !repo.HasObject(ctx, ps) {
			return usage("--prior %s: its snapshot %q is not in this repository (pruned, or from another clone); start again at round 1", o.prior, ps)
		}
		doc.Meta.PriorSnapshot = &ps
		diffFrom = ps
	}
	diff, err := repo.Diff(ctx, diffFrom, snapshot, 3)
	if err != nil {
		return failDoc(doc, core.ExitError, "provider", err.Error())
	}
	doc.Meta.DiffBytes = len(diff)
	if len(diff) > maxDiffBytes {
		return usage("the diff is %d bytes, over the %d-byte cap; narrow --diff or review in parts", len(diff), maxDiffBytes)
	}
	if prior == nil && strings.TrimSpace(diff) == "" {
		return usage("--diff %s: nothing to review, the diff is empty", o.diff)
	}
	zero, err := repo.Diff(ctx, diffFrom, snapshot, 0)
	if err != nil {
		return failDoc(doc, core.ExitError, "provider", err.Error())
	}
	touched := core.ParseTouchedLines(zero)
	inScope := func(file string, line int) bool {
		if prior == nil {
			return touched.Has(file)
		}
		return touched.Touches(file, line)
	}

	var open []core.Finding
	for _, f := range doc.Data.Findings {
		if core.Unresolved(f) && dismiss[f.ID] == "" {
			open = append(open, f)
		}
	}

	// ── The reviewers, in parallel, through the ledger ──
	budget := newBudget(cmd, cfg, 2) // a review call, and at most one repair
	defer budget.Close()
	outcome := newOutcome(budget)
	runner := &core.SubprocessRunner{}

	progress.runStarted(run{
		command: "review", agents: reviewers,
		timeout: budget.PerInvoke(), sessionTimeout: budget.SessionLimit(),
	})

	rc := output.NewRenderContext(os.Stdout, jsonOutput)
	reports := make([]core.NamedReport, len(reviewers))
	entries := make([]reviewerEntry, len(reviewers))
	callErrs := make([]error, len(reviewers))
	skipCalls := prior != nil && strings.TrimSpace(diff) == ""
	if skipCalls {
		for i, name := range reviewers {
			entries[i] = reviewerEntry{Provider: name, Parse: "not_run"}
		}
	} else {
		prompt := core.BuildReviewPrompt(doc.Meta.Round, o.diff, doc.Data.Brief, diff, open)
		opts := providers.InvokeOptions{Model: o.model, Timeout: budget.PerInvoke(), ReadOnly: true, Schema: core.ReviewSchema}
		provs := make([]providers.Provider, len(reviewers))
		for i, name := range reviewers {
			if provs[i], err = getProvider(name, cfg, runner); err != nil { // validated above
				return failDoc(doc, core.ExitError, "provider", err.Error())
			}
		}
		var wg sync.WaitGroup
		for i, name := range reviewers {
			prov := provs[i]
			wg.Go(func() {
				var report *core.Report
				parse := func(s string) error {
					r, err := core.ParseReport(s)
					report = r
					return err
				}
				res, raw, err := outcome.InvokeReport(prov, name, prompt, opts, parse, core.BuildRepairPrompt)
				callErrs[i] = err
				entries[i] = toReviewerEntry(name, res, report, raw, err)
				if err == nil {
					reports[i] = core.NamedReport{Provider: name, Report: report}
				}
			})
		}
		wg.Wait()
	}

	treeAfter, err := repo.Snapshot(ctx)
	if err != nil {
		outcome.Fail("working-tree", err)
	} else if treeAfter != treeBefore {
		doc.Meta.TreeChanged = true
		outcome.Fail("working-tree", fmt.Errorf("the working tree changed while reviewers ran (%s → %s); a reviewer wrote to the repository", short(treeBefore), short(treeAfter)))
	}

	// ── Findings, statuses, verdict: decided here, never by a model ──
	files := map[string]string{}
	fileAt := func(tree, file string) string {
		key := tree + ":" + file
		if c, ok := files[key]; ok {
			return c
		}
		c, _, _ := repo.Show(ctx, tree, file)
		files[key] = c
		return c
	}
	anchorOf := func(file string, line int) *string {
		return core.AnchorAt(strings.Split(fileAt(snapshot, file), "\n"), line)
	}
	anchorUntouched := func(f core.Finding) bool {
		now := core.AnchorCount(fileAt(snapshot, f.File), *f.Anchor)
		before := core.AnchorCount(fileAt(prior.Meta.Snapshot, f.File), *f.Anchor)
		return now > 0 && now >= before
	}
	votes := map[string][]core.Vote{}
	for _, nr := range reports {
		if nr.Report == nil {
			continue
		}
		for _, v := range nr.Report.Prior {
			votes[v.ID] = append(votes[v.ID], core.Vote{Provider: nr.Provider, Status: v.Status, Evidence: v.Evidence})
		}
	}
	reconciled := core.ReconcilePrior(doc.Data.Findings, votes, anchorUntouched, dismiss)
	nextID := 0
	if prior != nil {
		nextID = core.MaxFindingID(prior.Data.Findings, prior.Data.OutOfScope)
	}
	fresh, outOfScope := core.SplitScope(core.NewFindings(reports, doc.Meta.Round, nextID, anchorOf), inScope)
	reconciled = append(reconciled, fresh...)
	doc.Data.Findings = reconciled
	if outOfScope != nil {
		doc.Data.OutOfScope = outOfScope
	}
	reviewerFailed := doc.Meta.TreeChanged || slices.ContainsFunc(callErrs, func(e error) bool { return e != nil })
	doc.Data.Verdict = core.ComputeVerdict(doc.Data.Findings, failOn, reviewerFailed)
	doc.Data.Reviewers = entries
	for i, e := range entries {
		doc.Meta.Providers[e.Provider] = map[bool]string{true: "ok", false: "error"}[callErrs[i] == nil]
		if e.Parse == "not_run" {
			doc.Meta.Providers[e.Provider] = "not_run"
		}
		if err := callErrs[i]; err != nil {
			doc.Errors = append(doc.Errors, providerError(e.Provider, err))
		}
	}
	if doc.Meta.TreeChanged {
		doc.Errors = append(doc.Errors, reviewError{
			Stage: "tree_check", Kind: "provider",
			Message: "the working tree changed while reviewers ran; inspect `git status` before trusting it",
		})
	}
	doc.Meta.DurationMs = time.Since(start).Milliseconds()

	if rc.IsJSON() {
		if err := emitReviewDoc(doc); err != nil {
			return &ExitError{Code: core.ExitError, Message: err.Error()}
		}
	} else {
		renderDiffReview(rc, doc)
	}
	return outcome.Exit(fmt.Sprintf("verdict %s; see errors for the reviewers that failed", doc.Data.Verdict))
}

// resolveRoundSettings applies a later round's defaults: what the prior round
// used, unless this command line says otherwise.
func resolveRoundSettings(cmd *cobra.Command, o diffReview, prior *reviewDoc) (reviewers []string, failOn string, maxRounds int) {
	failOn, maxRounds, raw := o.failOn, o.maxRounds, o.reviewers
	if prior != nil {
		if !flagSet(cmd, "fail-on", "seema") {
			failOn = prior.Meta.FailOn
		}
		if !flagSet(cmd, "max-rounds", "avadhi") {
			maxRounds = prior.Meta.MaxRounds
		}
		if !flagSet(cmd, "reviewers", "sameekshak") && len(prior.Meta.Reviewers) > 0 {
			raw = strings.Join(prior.Meta.Reviewers, ",")
		}
	}
	return splitAgentList(raw), failOn, maxRounds
}

// resolveDiffAliases copies each Devanagari alias into its flag when only the
// alias was given.
func resolveDiffAliases(cmd *cobra.Command, o *diffReview) error {
	fs := cmd.Flags()
	for _, p := range []struct {
		name, alias string
		dst         *string
	}{
		{"diff", "antar", &o.diff},
		{"prior", "purva", &o.prior},
		{"reviewers", "sameekshak", &o.reviewers},
		{"brief", "saar", &o.brief},
		{"fail-on", "seema", &o.failOn},
	} {
		if fs.Changed(p.alias) && !fs.Changed(p.name) {
			*p.dst, _ = fs.GetString(p.alias)
		}
	}
	if fs.Changed("tyaag") {
		extra, _ := fs.GetStringArray("tyaag")
		o.dismiss = append(o.dismiss, extra...)
	}
	if fs.Changed("avadhi") && !fs.Changed("max-rounds") {
		o.maxRounds, _ = fs.GetInt("avadhi")
	}
	if fs.Changed("diff") || fs.Changed("antar") {
		if strings.TrimSpace(o.diff) == "" {
			return &ExitError{Code: core.ExitUsage, Message: "--diff needs a revision or range, e.g. --diff main"}
		}
	}
	return nil
}

func flagSet(cmd *cobra.Command, names ...string) bool {
	for _, n := range names {
		if f := cmd.Flags().Lookup(n); f != nil && f.Changed {
			return true
		}
	}
	return false
}

// readPrior loads and checks a result file from an earlier round.
func readPrior(path string) (*reviewDoc, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var d reviewDoc
	if err := json.Unmarshal(b, &d); err != nil {
		return nil, fmt.Errorf("not a review result: %w", err)
	}
	switch {
	case d.Meta.SchemaVersion != 2 || d.Meta.Command != "review" || d.Meta.Mode != "diff":
		return nil, fmt.Errorf("not a `review --diff --json` result")
	case d.Meta.ReviewSchema != core.ReviewSchemaVersion:
		return nil, fmt.Errorf("written with review schema %d; this dootsabha uses %d", d.Meta.ReviewSchema, core.ReviewSchemaVersion)
	case d.Meta.Stopped != nil:
		return nil, fmt.Errorf("that run stopped (%s) without reviewing; pass the last completed round", *d.Meta.Stopped)
	case d.Meta.Round < 1 || d.Meta.Snapshot == "":
		return nil, fmt.Errorf("incomplete result: no round or snapshot")
	}
	return &d, nil
}

// parseDismissals reads --dismiss id=reason, against the prior round's ids.
func parseDismissals(raw []string, prior *reviewDoc) (map[string]string, error) {
	out := map[string]string{}
	if len(raw) == 0 {
		return out, nil
	}
	if prior == nil {
		return nil, fmt.Errorf("--dismiss needs --prior: it names findings from an earlier round")
	}
	for _, d := range raw {
		id, reason, ok := strings.Cut(d, "=")
		id, reason = strings.TrimSpace(id), strings.TrimSpace(reason)
		if !ok || id == "" || reason == "" {
			return nil, fmt.Errorf("--dismiss %q: use <id>=<reason>", d)
		}
		if !slices.ContainsFunc(prior.Data.Findings, func(f core.Finding) bool { return f.ID == id }) {
			return nil, fmt.Errorf("--dismiss %s: no such finding in --prior", id)
		}
		out[id] = reason
	}
	return out, nil
}

func firstDuplicate(names []string) string {
	seen := map[string]bool{}
	for _, n := range names {
		if seen[n] {
			return n
		}
		seen[n] = true
	}
	return ""
}

func toReviewerEntry(name string, res *providers.ProviderResult, report *core.Report, raw string, err error) reviewerEntry {
	e := reviewerEntry{Provider: name, Parse: "ok"}
	if err != nil {
		e.Parse = "failed"
	}
	if raw != "" && err != nil {
		e.RawText = &raw
	}
	if report != nil && err == nil {
		e.Notes = report.Notes
	}
	if res != nil {
		j := toAgentJSON(name, res)
		e.Model, e.DurationMs, e.CostUSD, e.TokensIn, e.TokensOut = j.Model, j.DurationMs, j.CostUSD, j.TokensIn, j.TokensOut
	}
	return e
}

func providerError(name string, err error) reviewError {
	e := reviewError{Provider: name, Stage: "review", Kind: "provider", Message: err.Error()}
	if errors.Is(err, context.DeadlineExceeded) {
		e.Kind, e.Scope = "timeout", deadlineScope(err)
	}
	return e
}

// failDoc ends the run with a usage, config or internal error, still writing
// the one JSON document --json promises.
func failDoc(doc *reviewDoc, code int, kind, msg string) error {
	if jsonOutput {
		doc.Errors = append(doc.Errors, reviewError{Stage: "review", Kind: kind, Message: msg})
		if doc.Data.Verdict == "" {
			doc.Data.Verdict = core.VerdictIncomplete
		}
		_ = emitReviewDoc(doc)
	}
	return &ExitError{Code: code, Message: msg}
}

func emitReviewDoc(doc *reviewDoc) error {
	markJSONWritten()
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return fmt.Errorf("write json: %w", err)
	}
	return nil
}

func short(sha string) string {
	if len(sha) > 10 {
		return sha[:10]
	}
	return sha
}

// renderDiffReview writes the human view: the verdict, then each finding.
func renderDiffReview(rc *output.RenderContext, doc *reviewDoc) {
	style := func(c lipgloss.Color, bold bool, s string) string {
		if !rc.HasColor {
			return s
		}
		return lipgloss.NewStyle().Foreground(c).Bold(bold).Render(s)
	}
	m, d := doc.Meta, doc.Data
	target := "working tree"
	if strings.Contains(m.Base, "..") {
		target = m.Base
	}
	info := fmt.Sprintf("round %d of %d · %s → %s · %s", m.Round, m.MaxRounds, m.Base, target, strings.Join(m.Reviewers, ", "))
	if rc.IsTTY {
		fmt.Fprintln(os.Stdout, output.CommandHeader(rc, "Review", info)) //nolint:errcheck
		fmt.Fprintln(os.Stdout)                                           //nolint:errcheck
	} else {
		fmt.Fprintf(os.Stdout, "review --diff %s\n", info) //nolint:errcheck
	}
	verdictColor := map[string]lipgloss.Color{core.VerdictShip: output.SuccessColor, core.VerdictFix: output.ErrorColor, core.VerdictIncomplete: output.WarnColor}[d.Verdict]
	blocking := 0
	for _, f := range d.Findings {
		if core.Blocking(f.Severity, m.FailOn) && (f.Status == core.StatusOpen || f.Status == core.StatusStillOpen) {
			blocking++
		}
	}
	fmt.Fprintf(os.Stdout, "%s  %s\n\n", style(verdictColor, true, d.Verdict), //nolint:errcheck
		style(output.MutedColor, false, fmt.Sprintf("%d blocking at %s · %d findings · %d out of scope", blocking, m.FailOn, len(d.Findings), len(d.OutOfScope))))

	statusColor := map[string]lipgloss.Color{
		core.StatusOpen: output.ErrorColor, core.StatusStillOpen: output.ErrorColor, core.StatusClosed: output.SuccessColor,
		core.StatusUnverified: output.WarnColor, core.StatusDismissed: output.MutedColor,
	}
	line := func(f core.Finding) {
		sev := f.Severity
		if core.Blocking(f.Severity, m.FailOn) {
			sev = style(output.ErrorColor, true, sev)
		}
		fmt.Fprintf(os.Stdout, "  %-4s %s  %-10s %s  %s\n", f.ID, sev, //nolint:errcheck
			style(statusColor[f.Status], false, f.Status), style(output.AccentColor, false, fmt.Sprintf("%s:%d", f.File, f.Line)), oneLineCLI(f.Claim))
		if f.Status == core.StatusOpen || f.Status == core.StatusStillOpen {
			if f.FailingScenario != "" {
				fmt.Fprintf(os.Stdout, "       %s %s\n", style(output.MutedColor, false, "scenario:"), oneLineCLI(f.FailingScenario)) //nolint:errcheck
			}
			if f.Fix != "" {
				fmt.Fprintf(os.Stdout, "       %s %s\n", style(output.MutedColor, false, "fix:"), oneLineCLI(f.Fix)) //nolint:errcheck
			}
		}
	}
	for _, f := range d.Findings {
		line(f)
	}
	if len(d.OutOfScope) > 0 {
		fmt.Fprintf(os.Stdout, "\n%s\n", style(output.MutedColor, true, "out of scope (never blocks)")) //nolint:errcheck
		for _, f := range d.OutOfScope {
			line(f)
		}
	}
	for _, r := range d.Reviewers {
		if r.Notes == "" && r.Parse == "ok" {
			continue
		}
		dot := output.ProviderDot(rc, providerColor(r.Provider))
		note := r.Notes
		if r.Parse == "failed" {
			note = style(output.ErrorColor, false, "no usable answer") + " " + note
		}
		fmt.Fprintf(os.Stdout, "\n%s %s  %s\n", dot, r.Provider, oneLineCLI(note)) //nolint:errcheck
	}
	for _, e := range doc.Errors {
		fmt.Fprintf(os.Stdout, "%s %s %s\n", output.StatusFail(rc), e.Provider, oneLineCLI(e.Message)) //nolint:errcheck
	}
	if rc.IsTTY {
		fmt.Fprintln(os.Stdout, output.ContentSeparator(rc))                                                                               //nolint:errcheck
		fmt.Fprintln(os.Stdout, output.FooterMetrics(rc, fmt.Sprintf("%.1fs", float64(m.DurationMs)/1000), "snapshot "+short(m.Snapshot))) //nolint:errcheck
	}
}

func oneLineCLI(s string) string { return strings.Join(strings.Fields(s), " ") }
