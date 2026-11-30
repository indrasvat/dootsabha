package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	SchemaVersion int     `json:"schema_version"`
	Command       string  `json:"command"`
	Mode          string  `json:"mode"`
	ReviewSchema  int     `json:"review_schema"`
	Round         int     `json:"round"`
	MaxRounds     int     `json:"max_rounds"`
	Base          string  `json:"base"`
	From          string  `json:"from"`
	Snapshot      string  `json:"snapshot"`
	PriorSnapshot *string `json:"prior_snapshot"`
	Baseline      *string `json:"baseline"` // snapshot of the last round every reviewer completed
	// BaselineReviewers gave that coverage; a reviewer not among them gets a full review.
	BaselineReviewers []string          `json:"baseline_reviewers"`
	LastID            int               `json:"last_id"` // highest finding number ever assigned in this loop
	DiffBytes         int               `json:"diff_bytes"`
	FailOn            string            `json:"fail_on"`
	TreeChanged       bool              `json:"tree_changed"`
	Stopped           *string           `json:"stopped"`
	DurationMs        int64             `json:"duration_ms"`
	Reviewers         []string          `json:"reviewers"`
	Providers         map[string]string `json:"providers"`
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
func runDiffReview(cmd *cobra.Command, args []string, o diffReview) error {
	start := time.Now()
	ctx := cmd.Context() // cobra always sets one
	doc := &reviewDoc{
		Meta: reviewDiffMeta{
			SchemaVersion: 2, Command: "review", Mode: "diff", ReviewSchema: core.ReviewSchemaVersion,
			Round: 1, Base: o.diff, Providers: map[string]string{},
		},
		Data:   reviewDiffData{Findings: []core.Finding{}, OutOfScope: []core.Finding{}, Reviewers: []reviewerEntry{}},
		Errors: []reviewError{},
	}
	usage := func(format string, a ...any) error {
		// A run refused before its progress file was checked and opened
		// must never open it, not even to write run_finished at exit.
		vetoProgress()
		return failDoc(doc, core.ExitUsage, "usage", fmt.Sprintf(format, a...))
	}
	if err := resolveDiffAliases(cmd, &o); err != nil {
		return usage("%s", err)
	}
	doc.Meta.Base = o.diff // --antar is only known now
	if len(args) > 0 {
		return usage("--diff reviews a change and takes no prompt argument (got %q); say what to look for with --brief", args[0])
	}
	if flagSet(cmd, "author", "kartaa", "reviewer", "pareekshak") {
		return usage("--diff takes --reviewers, not --author/--reviewer")
	}
	// ── The review's own files stay out of the tree it snapshots. Checked
	// before the progress file is opened, because opening empties it. ──
	cwd, err := os.Getwd()
	if err != nil {
		return usage("%s", err)
	}
	repo, err := core.OpenRepo(ctx, cwd)
	if err != nil {
		return usage("%s", err)
	}
	own := []struct{ flag, path string }{{"--progress-file", progressPath()}, {"--prior", o.prior}, {"--brief", o.brief}}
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
	if rel, err := repo.FileInTree(ctx, os.Stdout); err != nil {
		return usage("%s", err)
	} else if rel != "" {
		// Not one byte to stdout: it is the file being protected. Marking the
		// document written also stops Execute's own error envelope.
		vetoProgress()
		markJSONWritten()
		return &ExitError{Code: core.ExitUsage, Message: fmt.Sprintf("stdout is %s, a file in the working tree under "+
			"review, so the result would become part of the change; redirect it outside "+
			"(e.g. > \"$(git rev-parse --git-dir)/r1.json\")", rel)}
	}
	if err := startProgress(cmd); err != nil {
		return failDoc(doc, core.ExitUsage, "usage", err.Error())
	}

	// ── Everything else that can be wrong, before any agent is built ──
	var prior *reviewDoc
	if o.prior != "" {
		if prior, err = readPrior(o.prior); err != nil {
			return usage("--prior %s: %s", o.prior, err)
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
		doc.Meta.LastID = prior.Meta.LastID
		doc.Data.Brief = prior.Data.Brief
		doc.Data.Findings = prior.Data.Findings
	}
	if doc.Meta.Round > maxRounds {
		// The verdict stands as the last round left it.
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
	spec, err := repo.ResolveDiffSpec(ctx, o.diff)
	if err != nil {
		return usage("%s", err)
	}
	doc.Meta.From = spec.From
	if prior != nil && prior.Meta.From != spec.From {
		return usage("--diff %s now starts at %s, but --prior %s reviewed from %s: the base moved, so the delta would hide "+
			"changes no reviewer saw; start again at round 1", o.diff, short(spec.From), o.prior, short(prior.Meta.From))
	}
	if prior != nil {
		for _, sha := range []*string{&prior.Meta.Snapshot, prior.Meta.Baseline} {
			if sha == nil {
				continue
			}
			if !objectID.MatchString(*sha) || !repo.IsTree(ctx, *sha) {
				return usage("--prior %s: snapshot %q is not a tree in this repository (pruned, or another clone); start again at round 1", o.prior, *sha)
			}
		}
		// The start is checked above; the end may move past what the prior
		// round reviewed. Two working-tree rounds from one start are one review.
		bothWorkingTree := spec.To == "" && !strings.Contains(prior.Meta.Base, "..")
		if prior.Meta.Base != o.diff && !bothWorkingTree {
			// Either tree will do: the round's own, or the last complete
			// round's, which is where the delta starts when a reviewer missed it.
			end := cmp.Or(spec.To, "HEAD") // a working-tree diff ends at HEAD
			in := false
			for _, tree := range []*string{&prior.Meta.Snapshot, prior.Meta.Baseline} {
				if tree != nil && !in {
					if in, err = repo.RangeHasTree(ctx, spec.From, end, *tree); err != nil {
						return usage("--prior %s: %s", o.prior, err)
					}
				}
			}
			if !in {
				return usage("--prior %s reviewed --diff %q, and no commit under %s has the exact tree that round reviewed "+
					"(%s), so this is not the same change moved on; commit what it reviewed and build on that commit, "+
					"or start again at round 1", o.prior, prior.Meta.Base, end, short(prior.Meta.Snapshot))
			}
		}
	}
	stateBefore, err := repo.GitState(ctx)
	if err != nil {
		return usage("read the repository's state: %s", err)
	}
	treeBefore, err := repo.Snapshot(ctx)
	if err != nil {
		return usage("snapshot the working tree: %s", err)
	}
	snapshot := treeBefore
	if spec.To != "" {
		// Reviewers read files from the checkout, so it must be the tree under
		// review; otherwise they judge one version and the anchors another.
		if snapshot, err = repo.TreeOf(ctx, spec.To); err != nil {
			return usage("%s", err)
		}
		if snapshot != treeBefore {
			changes, err := repo.ChangedPaths(ctx, snapshot, treeBefore)
			if err != nil {
				return usage("%s", err)
			}
			return usage("--diff %s reviews commits, but the working tree is not %s: %s. Reviewers read the checkout, so "+
				"check out %s with no other changes (untracked files count; gitignore them or move them out), "+
				"or review the working tree with --diff <base>", o.diff, short(spec.To), describeChanges(changes), short(spec.To))
		}
	}
	doc.Meta.Snapshot = snapshot

	// Round 2+ reviews the change since the last COMPLETE round (its
	// baseline). A round a reviewer missed never advances the baseline, so
	// what that reviewer did not see is reviewed again, not skipped.
	diffFrom, deltaMode := spec.From, false
	if prior != nil {
		ps := prior.Meta.Snapshot
		doc.Meta.PriorSnapshot = &ps
		// The baseline is coverage only for the reviewers who gave it: one
		// added since never saw the change, so the round reviews it in full.
		covered := !slices.ContainsFunc(reviewers, func(r string) bool { return !slices.Contains(prior.Meta.BaselineReviewers, r) })
		if prior.Meta.Baseline != nil && covered {
			diffFrom, deltaMode = *prior.Meta.Baseline, true
		}
	}
	diff, err := repo.Diff(ctx, diffFrom, snapshot, 3)
	if err != nil {
		return usage("%s", err)
	}
	doc.Meta.DiffBytes = len(diff)
	if len(diff) > maxDiffBytes {
		return usage("the diff is %d bytes, over the %d-byte cap; narrow --diff or review in parts", len(diff), maxDiffBytes)
	}
	if !deltaMode && strings.TrimSpace(diff) == "" {
		return usage("--diff %s: nothing to review, the diff is empty", o.diff)
	}
	reviewDelta, err := repo.Delta(ctx, diffFrom, snapshot)
	if err != nil {
		return usage("%s", err)
	}
	// Carried findings are numbered in the prior round's snapshot; this is
	// how that snapshot changed, for moving them and for judging a close.
	lineDelta := core.Delta{}
	if prior != nil {
		if lineDelta, err = repo.Delta(ctx, prior.Meta.Snapshot, snapshot); err != nil {
			return usage("%s", err)
		}
	}
	var open []core.Finding
	for _, f := range doc.Data.Findings {
		if core.Unresolved(f) && dismiss[f.ID] == "" {
			f.Line = lineDelta.MapLine(f.File, f.Line)
			open = append(open, f)
		}
	}

	// ── The reviewers, in parallel, through the ledger ──
	budget := newBudget(cmd, cfg, 2) // a review call, and at most one repair
	defer budget.Close()
	outcome := newOutcome(budget)
	runner := &core.SubprocessRunner{}
	warnGrokInTempDir(reviewers)
	progress.runStarted(run{
		command: "review", agents: reviewers,
		timeout: budget.PerInvoke(), sessionTimeout: budget.SessionLimit(),
	})

	rc := output.NewRenderContext(os.Stdout, jsonOutput)
	reports := make([]core.NamedReport, len(reviewers))
	entries := make([]reviewerEntry, len(reviewers))
	callErrs := make([]error, len(reviewers))
	skipCalls := deltaMode && strings.TrimSpace(diff) == ""
	if skipCalls {
		for i, name := range reviewers {
			entries[i] = reviewerEntry{Provider: name, Parse: "not_run"}
		}
	} else {
		prompt := core.BuildReviewPrompt(!deltaMode, doc.Meta.Round, o.diff, doc.Data.Brief, diff, open)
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
				report, res, raw, err := outcome.InvokeReport(prov, name, prompt, opts)
				callErrs[i] = err
				entries[i] = toReviewerEntry(name, res, report, raw, err)
				if err == nil {
					reports[i] = core.NamedReport{Provider: name, Report: normalizeReport(report, repo.Root)}
				}
			})
		}
		wg.Wait()
	}

	// ── Did anything change while they ran? ──
	checkFailed := false
	tamper := func(msg string) {
		doc.Meta.TreeChanged = true
		outcome.Fail("working-tree", errors.New(msg))
		doc.Errors = append(doc.Errors, reviewError{Stage: "tree_check", Kind: "provider", Message: msg})
	}
	if stateAfter, err := repo.GitState(ctx); err != nil {
		checkFailed = true
	} else if stateAfter != stateBefore {
		// Not snapshotting again: a filter or hook planted in .git/config
		// would run inside that `git add`.
		tamper("this checkout's HEAD, index, or git's config, hooks or info files changed while reviewers ran; inspect .git before trusting it")
	} else if treeAfter, err := repo.Snapshot(ctx); err != nil {
		checkFailed = true
	} else if treeAfter != treeBefore {
		tamper(fmt.Sprintf("the working tree changed while reviewers ran (%s → %s); inspect `git status` before trusting it",
			short(treeBefore), short(treeAfter)))
	}
	if checkFailed {
		msg := "could not check the working tree after the review; treat it as possibly changed"
		outcome.Fail("working-tree", errors.New(msg))
		doc.Errors = append(doc.Errors, reviewError{Stage: "tree_check", Kind: "provider", Message: msg})
	}

	// ── Findings, statuses, verdict: decided here, never by a model ──
	votes := map[string][]core.Vote{}
	for _, nr := range reports {
		if nr.Report == nil {
			continue
		}
		for _, v := range nr.Report.Prior {
			votes[v.ID] = append(votes[v.ID], core.Vote{Provider: nr.Provider, Status: v.Status, Evidence: v.Evidence})
		}
	}
	var carried []core.Finding
	if skipCalls {
		// Nothing changed and no one looked: statuses stand, dismissals apply.
		for _, f := range doc.Data.Findings {
			if reason, ok := dismiss[f.ID]; ok && core.Unresolved(f) {
				f.Status, f.DismissReason = core.StatusDismissed, reason
			}
			carried = append(carried, f)
		}
	} else {
		// The change since the prior round, in the prior snapshot's numbering.
		// Reached is sticky, so a fix made in a round nobody credited still
		// counts when a later vote says closed.
		fixReached := func(f core.Finding) bool { return lineDelta.Reaches(f.File, f.Line) }
		carried = core.ReconcilePrior(doc.Data.Findings, votes, fixReached, dismiss)
	}
	for i := range carried {
		carried[i].Line = lineDelta.MapLine(carried[i].File, carried[i].Line)
	}
	doc.Meta.LastID = max(doc.Meta.LastID, core.MaxFindingID(doc.Data.Findings))
	// A reviewer the baseline already covers is held to the change since then,
	// even in a round that is a full review for a reviewer added since.
	var baseDelta core.Delta
	if !deltaMode && prior != nil && prior.Meta.Baseline != nil {
		if baseDelta, err = repo.Delta(ctx, *prior.Meta.Baseline, snapshot); err != nil {
			return usage("%s", err)
		}
	}
	inScope := func(f core.Finding) bool {
		switch {
		case deltaMode:
			return reviewDelta.TouchesNew(f.File, f.Line)
		case baseDelta != nil && slices.Contains(prior.Meta.BaselineReviewers, f.RaisedBy[0]):
			return baseDelta.TouchesNew(f.File, f.Line)
		default:
			return reviewDelta.Has(f.File)
		}
	}
	fresh, outOfScope := core.SplitScope(core.NewFindings(reports, doc.Meta.Round, doc.Meta.LastID), inScope)
	doc.Meta.LastID = max(doc.Meta.LastID, core.MaxFindingID(fresh, outOfScope))
	carried = append(carried, fresh...)
	doc.Data.Findings = carried
	if outOfScope != nil {
		doc.Data.OutOfScope = outOfScope
	}
	reviewerFailed := doc.Meta.TreeChanged || checkFailed || slices.ContainsFunc(callErrs, func(e error) bool { return e != nil })
	doc.Data.Verdict = core.ComputeVerdict(doc.Data.Findings, failOn, reviewerFailed)
	// The baseline advances only past a round every reviewer completed.
	switch {
	case !reviewerFailed:
		doc.Meta.Baseline, doc.Meta.BaselineReviewers = &snapshot, reviewers
	case prior != nil:
		doc.Meta.Baseline, doc.Meta.BaselineReviewers = prior.Meta.Baseline, prior.Meta.BaselineReviewers
	}
	doc.Data.Reviewers = entries
	for i, e := range entries {
		switch {
		case e.Parse == "not_run":
			doc.Meta.Providers[e.Provider] = "not_run"
		case callErrs[i] == nil:
			doc.Meta.Providers[e.Provider] = "ok"
		default:
			doc.Meta.Providers[e.Provider] = "error"
			doc.Errors = append(doc.Errors, providerError(e.Provider, callErrs[i]))
		}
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

// normalizeReport rewrites each finding's file as the repo-relative path git
// uses, so "./bank.go" or an absolute path inside the repo means bank.go.
func normalizeReport(r *core.Report, root string) *core.Report {
	for i, f := range r.Findings {
		p := f.File
		if filepath.IsAbs(p) {
			if rel, err := filepath.Rel(core.ResolveExisting(root), core.ResolveExisting(p)); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				p = rel
			}
		}
		r.Findings[i].File = filepath.ToSlash(filepath.Clean(p))
	}
	return r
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
		if fs.Changed(p.alias) && fs.Changed(p.name) {
			return fmt.Errorf("--%s and --%s are the same flag; give one", p.name, p.alias)
		}
		if fs.Changed(p.alias) {
			*p.dst, _ = fs.GetString(p.alias)
		}
	}
	if fs.Changed("tyaag") {
		extra, _ := fs.GetStringArray("tyaag")
		o.dismiss = append(o.dismiss, extra...)
	}
	if fs.Changed("avadhi") && fs.Changed("max-rounds") {
		return fmt.Errorf("--max-rounds and --avadhi are the same flag; give one")
	}
	if fs.Changed("avadhi") {
		o.maxRounds, _ = fs.GetInt("avadhi")
	}
	if strings.TrimSpace(o.diff) == "" {
		return fmt.Errorf("--diff needs a revision or range, e.g. --diff main")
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
	// A truncated or hand-edited result must not drop its blocking findings
	// on the way in: the findings list has to be there, as a list.
	var shape struct {
		Data *struct {
			Findings *[]json.RawMessage `json:"findings"`
		} `json:"data"`
	}
	_ = json.Unmarshal(b, &shape)
	switch {
	case shape.Data == nil || shape.Data.Findings == nil:
		return nil, fmt.Errorf("incomplete result: no data.findings")
	case d.Meta.Round > 1000:
		return nil, fmt.Errorf("round %d is not a real round", d.Meta.Round)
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
		i := slices.IndexFunc(prior.Data.Findings, func(f core.Finding) bool { return f.ID == id })
		switch {
		case i < 0:
			return nil, fmt.Errorf("--dismiss %s: no such finding in --prior (out-of-scope findings never block, so there is nothing to dismiss)", id)
		case !core.Unresolved(prior.Data.Findings[i]):
			return nil, fmt.Errorf("--dismiss %s: it is already %s", id, prior.Data.Findings[i].Status)
		}
		if _, dup := out[id]; dup {
			return nil, fmt.Errorf("--dismiss %s is given twice", id)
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
	if raw != "" { // only ever set when the answer did not parse
		e.RawText = &raw
	}
	if report != nil {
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
//
// The document is marked stopped, so it can never serve as a --prior: no
// reviewer looked at anything.
func failDoc(doc *reviewDoc, code int, kind, msg string) error {
	if doc.Meta.Stopped == nil {
		doc.Meta.Stopped = &kind
	}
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
	// Every list is an array, never null: `.votes | map(…)` in a caller's jq
	// must not die on a finding no round has voted on yet.
	arr := func(fs []core.Finding) []core.Finding {
		if fs == nil {
			fs = []core.Finding{}
		}
		for i := range fs {
			if fs[i].Votes == nil {
				fs[i].Votes = []core.Vote{}
			}
		}
		return fs
	}
	doc.Data.Findings, doc.Data.OutOfScope = arr(doc.Data.Findings), arr(doc.Data.OutOfScope)
	if doc.Data.Reviewers == nil {
		doc.Data.Reviewers = []reviewerEntry{}
	}
	if doc.Meta.Reviewers == nil {
		doc.Meta.Reviewers = []string{}
	}
	if doc.Meta.BaselineReviewers == nil {
		doc.Meta.BaselineReviewers = []string{}
	}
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

// describeChanges names how the checkout differs from a commit, the first few
// paths quoted: `"scratch/qa.log" (not in the commit), "main.go" (modified)`.
// Quoting keeps a name's control bytes off the terminal and its commas from
// reading as separators.
func describeChanges(cs []core.FileChange) string {
	const shown = 5
	how := map[string]string{"A": "not in the commit", "D": "missing", "M": "modified", "T": "type changed"}
	var parts []string
	for _, c := range cs[:min(len(cs), shown)] {
		h := how[c.Status]
		if h == "" {
			h = c.Status
		}
		parts = append(parts, fmt.Sprintf("%q (%s)", c.Path, h))
	}
	if len(cs) > shown {
		parts = append(parts, fmt.Sprintf("and %d more", len(cs)-shown))
	}
	return strings.Join(parts, ", ")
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
			style(statusColor[f.Status], false, f.Status), style(output.AccentColor, false, fmt.Sprintf("%s:%d", oneLineCLI(f.File), f.Line)), oneLineCLI(f.Claim))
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

// oneLineCLI makes reviewer text safe to print on one terminal line. Text from
// a model is untrusted: an escape sequence in a claim could erase the real
// verdict and print a fake SHIP, or retitle the window. Control characters
// (C0, DEL, C1) and bidi overrides are dropped; whitespace runs become a space.
func oneLineCLI(s string) string {
	clean := strings.Map(func(r rune) rune {
		switch {
		case r == '\t' || r == '\n' || r == '\r':
			return ' '
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
			return -1
		case (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069) || r == 0x200e || r == 0x200f || r == 0x061c:
			return -1
		}
		return r
	}, s)
	return strings.Join(strings.Fields(clean), " ")
}
