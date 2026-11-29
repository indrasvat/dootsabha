package core

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// Finding statuses. A reviewer may only report closed, still_open or
// unverified for a prior finding; open and dismissed are set by dootsabha.
const (
	StatusOpen       = "open"
	StatusStillOpen  = "still_open"
	StatusClosed     = "closed"
	StatusUnverified = "unverified"
	StatusDismissed  = "dismissed"
)

// Verdicts. The model never sets one: ComputeVerdict derives it.
const (
	VerdictShip       = "SHIP"
	VerdictFix        = "FIX"
	VerdictIncomplete = "INCOMPLETE"
)

// ReviewSchemaVersion versions ReviewSchema. Bump it with any change to the
// schema, because callers keep result files between rounds.
const ReviewSchemaVersion = 1

// ReviewSchema is the one schema every reviewer answers in, in codex's strict
// form (every object closed, every key required), which all four CLIs accept.
// Round 1 sends no prior findings, so "prior" comes back empty.
var ReviewSchema = []byte(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["findings", "prior", "notes"],
  "properties": {
    "findings": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["severity", "file", "line", "claim", "failing_scenario", "fix"],
        "properties": {
          "severity": {"type": "string", "enum": ["P0", "P1", "P2", "P3"]},
          "file": {"type": "string", "description": "repo-relative path"},
          "line": {"type": "integer", "description": "line in the file as it is now"},
          "claim": {"type": "string"},
          "failing_scenario": {"type": "string", "description": "concrete input or state that goes wrong"},
          "fix": {"type": "string"}
        }
      }
    },
    "prior": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["id", "status", "evidence"],
        "properties": {
          "id": {"type": "string"},
          "status": {"type": "string", "enum": ["closed", "still_open", "unverified"]},
          "evidence": {"type": "string", "description": "file:line and what you saw"}
        }
      }
    },
    "notes": {"type": "string", "description": "anything else worth saying; never affects the verdict"}
  }
}`)

// Report is one reviewer's answer, as the schema shapes it.
type Report struct {
	Findings []ReportedFinding `json:"findings"`
	Prior    []PriorVote       `json:"prior"`
	Notes    string            `json:"notes"`
}

// ReportedFinding is a finding as the model reported it.
type ReportedFinding struct {
	Severity        string `json:"severity"`
	File            string `json:"file"`
	Line            int    `json:"line"`
	Claim           string `json:"claim"`
	FailingScenario string `json:"failing_scenario"`
	Fix             string `json:"fix"`
}

// PriorVote is a reviewer's status for one prior finding.
type PriorVote struct {
	ID       string `json:"id"`
	Status   string `json:"status"`
	Evidence string `json:"evidence"`
}

// NamedReport pairs a report with the reviewer that produced it.
type NamedReport struct {
	Provider string
	Report   *Report
}

// Vote is one reviewer's status for a prior finding, kept on the finding.
type Vote struct {
	Provider string `json:"provider"`
	Status   string `json:"status"`
	Evidence string `json:"evidence"`
}

// Finding is a finding as dootsabha records it: the model's fields plus the id,
// anchor, provenance and status that dootsabha owns.
type Finding struct {
	ID              string   `json:"id"`
	Severity        string   `json:"severity"`
	File            string   `json:"file"`
	Line            int      `json:"line"`
	Anchor          *string  `json:"anchor"`
	Claim           string   `json:"claim"`
	FailingScenario string   `json:"failing_scenario"`
	Fix             string   `json:"fix"`
	RaisedBy        []string `json:"raised_by"`
	Status          string   `json:"status"`
	RoundRaised     int      `json:"round_raised"`
	Votes           []Vote   `json:"votes,omitempty"`
	DismissReason   string   `json:"dismiss_reason,omitempty"`
}

var fencedJSON = regexp.MustCompile("(?s)^```[a-zA-Z]*\\s*(.*?)\\s*```$")

// ParseReport decodes and validates a reviewer's answer. Anything that would
// let a malformed answer move the verdict (an unknown severity, a finding
// without a file, an unknown status) is rejected, so the caller can repair it
// or count the reviewer as failed.
func ParseReport(raw string) (*Report, error) {
	s := strings.TrimSpace(raw)
	if m := fencedJSON.FindStringSubmatch(s); m != nil {
		s = m[1]
	}
	if !strings.HasPrefix(s, "{") {
		return nil, fmt.Errorf("not a JSON object")
	}
	// The schema, enforced here too: every key present and not null, no
	// unknown keys, nothing after the object. A CLI that ignored its schema
	// must not slip a {"findings":null} through as a clean review.
	if err := requireKeys([]byte(s), "", "findings", "prior", "notes"); err != nil {
		return nil, err
	}
	var top struct {
		Findings []json.RawMessage `json:"findings"`
		Prior    []json.RawMessage `json:"prior"`
	}
	_ = json.Unmarshal([]byte(s), &top) // shape checked by the strict decode below
	for i, f := range top.Findings {
		if err := requireKeys(f, fmt.Sprintf("finding %d", i), "severity", "file", "line", "claim", "failing_scenario", "fix"); err != nil {
			return nil, err
		}
	}
	for i, p := range top.Prior {
		if err := requireKeys(p, fmt.Sprintf("prior %d", i), "id", "status", "evidence"); err != nil {
			return nil, err
		}
	}
	dec := json.NewDecoder(strings.NewReader(s))
	dec.DisallowUnknownFields()
	var r Report
	if err := dec.Decode(&r); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	if rest := strings.TrimSpace(s[dec.InputOffset():]); rest != "" {
		return nil, fmt.Errorf("text after the JSON object")
	}
	for i, f := range r.Findings {
		if severityRank(f.Severity) < 0 {
			return nil, fmt.Errorf("finding %d: severity %q is not P0-P3", i, f.Severity)
		}
		if strings.TrimSpace(f.File) == "" {
			return nil, fmt.Errorf("finding %d: no file", i)
		}
		if f.Line < 0 {
			return nil, fmt.Errorf("finding %d: negative line", i)
		}
		if strings.TrimSpace(f.Claim) == "" || strings.TrimSpace(f.FailingScenario) == "" {
			return nil, fmt.Errorf("finding %d: a finding needs a claim and a failing scenario", i)
		}
	}
	for i, v := range r.Prior {
		switch v.Status {
		case StatusClosed, StatusStillOpen, StatusUnverified:
		default:
			return nil, fmt.Errorf("prior %d: status %q is not closed, still_open or unverified", i, v.Status)
		}
	}
	return &r, nil
}

// requireKeys checks that the object raw has every key, none of them null.
func requireKeys(raw []byte, where string, keys ...string) error {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return fmt.Errorf("%s: not a JSON object", strings.TrimSpace("decode "+where))
	}
	prefix := ""
	if where != "" {
		prefix = where + ": "
	}
	for _, k := range keys {
		v, ok := m[k]
		if !ok || strings.TrimSpace(string(v)) == "null" {
			return fmt.Errorf("%smissing %q", prefix, k)
		}
	}
	// Exact names only. Go's decoder matches keys case-insensitively, so a
	// "Findings": [] after "findings": [P1] would silently replace the P1.
	for k := range m {
		if !slices.Contains(keys, k) {
			return fmt.Errorf("%sunexpected key %q", prefix, k)
		}
	}
	return nil
}

// minAnchorLen keeps trivial lines out of anchors. A line like "}" or "return
// nil" says nothing about which code a finding is about.
const minAnchorLen = 8

// AnchorAt returns the trimmed text of 1-based line in lines, or nil when the
// line does not exist or is too generic to identify the code it flags.
func AnchorAt(lines []string, line int) *string {
	if line < 1 || line > len(lines) {
		return nil
	}
	a := strings.TrimSpace(lines[line-1])
	if len(a) < minAnchorLen || !strings.ContainsFunc(a, unicode.IsLetter) {
		return nil
	}
	return &a
}

// NewFindings turns this round's reports into findings: a union, never
// deduplicated, numbered from startID+1 in reviewer order. anchorOf reads the
// flagged line from the snapshot under review.
func NewFindings(reports []NamedReport, round, startID int, anchorOf func(file string, line int) *string) []Finding {
	var out []Finding
	next := startID
	for _, nr := range reports {
		if nr.Report == nil {
			continue
		}
		for _, rf := range nr.Report.Findings {
			next++
			out = append(out, Finding{
				ID:              "f" + strconv.Itoa(next),
				Severity:        rf.Severity,
				File:            rf.File,
				Line:            rf.Line,
				Anchor:          anchorOf(rf.File, rf.Line),
				Claim:           rf.Claim,
				FailingScenario: rf.FailingScenario,
				Fix:             rf.Fix,
				RaisedBy:        []string{nr.Provider},
				Status:          StatusOpen,
				RoundRaised:     round,
			})
		}
	}
	return out
}

// MaxFindingID returns the highest numeric id in findings ("f7" → 7).
func MaxFindingID(findings ...[]Finding) int {
	maxID := 0
	for _, list := range findings {
		for _, f := range list {
			if n, err := strconv.Atoi(strings.TrimPrefix(f.ID, "f")); err == nil && n > maxID {
				maxID = n
			}
		}
	}
	return maxID
}

// Unresolved reports whether a prior finding still needs a reviewer's look.
func Unresolved(f Finding) bool {
	return f.Status == StatusOpen || f.Status == StatusStillOpen || f.Status == StatusUnverified
}

// ReconcilePrior decides each prior finding's status from this round's votes.
//
//   - dismissed stays dismissed; closed stays closed.
//   - any still_open vote → still_open.
//   - a closed vote → closed, but only if fixReached says the change came
//     near the finding (Delta.Reaches); a vote alone is not evidence → still_open.
//   - only unverified votes → unverified.
//   - no vote at all → still_open. A reviewer can add findings, never erase one.
//
// dismiss maps ids to reasons and is applied first.
func ReconcilePrior(prior []Finding, votes map[string][]Vote, fixReached func(Finding) bool, dismiss map[string]string) []Finding {
	out := make([]Finding, 0, len(prior))
	for _, f := range prior {
		if reason, ok := dismiss[f.ID]; ok {
			f.Status, f.DismissReason = StatusDismissed, reason
		}
		if !Unresolved(f) {
			out = append(out, f)
			continue
		}
		vs := votes[f.ID]
		f.Votes = vs
		var anyOpen, anyClosed, anyUnverified bool
		for _, v := range vs {
			switch v.Status {
			case StatusStillOpen:
				anyOpen = true
			case StatusClosed:
				anyClosed = true
			case StatusUnverified:
				anyUnverified = true
			}
		}
		switch {
		case anyOpen:
			f.Status = StatusStillOpen
		case anyClosed:
			if fixReached(f) {
				f.Status = StatusClosed
			} else {
				f.Status = StatusStillOpen
			}
		case anyUnverified:
			f.Status = StatusUnverified
		default:
			f.Status = StatusStillOpen
		}
		out = append(out, f)
	}
	return out
}

// SplitScope separates findings that may block from those that may not.
func SplitScope(findings []Finding, inScope func(file string, line int) bool) (in, out []Finding) {
	for _, f := range findings {
		if inScope(f.File, f.Line) {
			in = append(in, f)
		} else {
			out = append(out, f)
		}
	}
	return in, out
}

// severityRank maps P0..P3 to 0..3, and anything else to -1.
func severityRank(s string) int {
	switch s {
	case "P0":
		return 0
	case "P1":
		return 1
	case "P2":
		return 2
	case "P3":
		return 3
	}
	return -1
}

// ValidFailOn reports whether s is a usable --fail-on threshold.
func ValidFailOn(s string) bool { r := severityRank(s); return r >= 0 && r <= 2 }

// Blocking reports whether a finding of this severity blocks at failOn.
func Blocking(severity, failOn string) bool {
	r := severityRank(severity)
	return r >= 0 && r <= severityRank(failOn)
}

// ComputeVerdict is the whole verdict rule:
//
//	FIX         a blocking finding is open or still_open
//	INCOMPLETE  otherwise, a reviewer failed or a blocking finding is unverified
//	SHIP        otherwise
func ComputeVerdict(findings []Finding, failOn string, reviewerFailed bool) string {
	unverified := false
	for _, f := range findings {
		if !Blocking(f.Severity, failOn) {
			continue
		}
		switch f.Status {
		case StatusOpen, StatusStillOpen:
			return VerdictFix
		case StatusUnverified:
			unverified = true
		}
	}
	if reviewerFailed || unverified {
		return VerdictIncomplete
	}
	return VerdictShip
}

// scopeSlack is how far from a changed line a NEW finding may sit and still be
// about the fix. Models cite lines one off; any wider and the untouched code
// around a fix starts producing new blockers every round.
const scopeSlack = 1

// closeWindow is how near the fix must come to a finding for a "closed" vote
// to count. A fix often adds a guard a few lines above the flagged line rather
// than editing it, so the flagged line itself need not change; but a fix ten
// lines away, or in another file, is not evidence. Such a finding stays open
// until a reviewer sees the fix there, or the caller dismisses it.
const closeWindow = 10

// Hunk is one changed region of a file, in -U0 line numbers. A count of 0 is a
// pure insertion (old side) or pure deletion (new side) after Start.
type Hunk struct {
	OldStart, OldCount, NewStart, NewCount int
}

// Delta is what changed between two snapshots: file → hunks. A file present
// with no hunks changed without text lines (binary, mode): it is in the change,
// but no line of it was touched, so it neither scopes a new finding nor closes one.
type Delta map[string][]Hunk

// Has reports whether the change touched file at all.
func (d Delta) Has(file string) bool {
	_, ok := d[file]
	return ok
}

// TouchesNew reports whether line (new-side numbering) is within scopeSlack of
// a changed range: whether a new finding there is about this change.
func (d Delta) TouchesNew(file string, line int) bool {
	hs, ok := d[file]
	if !ok {
		return false
	}
	for _, h := range hs {
		end := h.NewStart + h.NewCount - 1
		if h.NewCount == 0 {
			end = h.NewStart + 1 // a deletion sits between NewStart and NewStart+1
		}
		if line >= h.NewStart-scopeSlack && line <= end+scopeSlack {
			return true
		}
	}
	return false
}

// Reaches reports whether the change came within closeWindow lines of line
// (old-side numbering) in file.
func (d Delta) Reaches(file string, line int) bool {
	hs, ok := d[file]
	if !ok {
		return false
	}
	for _, h := range hs {
		end := h.OldStart + h.OldCount - 1
		if h.OldCount == 0 {
			end = h.OldStart + 1 // an insertion sits between OldStart and OldStart+1
		}
		if line >= h.OldStart-closeWindow && line <= end+closeWindow {
			return true
		}
	}
	return false
}

// Inverse is the same change seen backwards, new side to old.
func (d Delta) Inverse() Delta {
	inv := make(Delta, len(d))
	for f, hs := range d {
		out := make([]Hunk, len(hs))
		for i, h := range hs {
			out[i] = Hunk{OldStart: h.NewStart, OldCount: h.NewCount, NewStart: h.OldStart, NewCount: h.OldCount}
		}
		inv[f] = out
	}
	return inv
}

// MapLine moves an old-side line number to where that line is now. A line the
// change rewrote or deleted maps to the start of its hunk on the new side.
func (d Delta) MapLine(file string, line int) int {
	offset := 0
	for _, h := range d[file] {
		switch {
		case h.OldCount > 0 && line >= h.OldStart && line < h.OldStart+h.OldCount:
			return max(h.NewStart, 1)
		case (h.OldCount > 0 && line >= h.OldStart+h.OldCount) || (h.OldCount == 0 && line > h.OldStart):
			offset += h.NewCount - h.OldCount
		default:
			return line + offset
		}
	}
	return line + offset
}
