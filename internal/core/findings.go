package core

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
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
	var probe map[string]json.RawMessage
	if err := json.Unmarshal([]byte(s), &probe); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	for _, key := range []string{"findings", "prior", "notes"} {
		if _, ok := probe[key]; !ok {
			return nil, fmt.Errorf("missing %q", key)
		}
	}
	var r Report
	if err := json.Unmarshal([]byte(s), &r); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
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

// minAnchorLen keeps trivial lines out of anchors. A line like "}" or "return
// nil" is in almost every file, so as an anchor it would block every close.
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
//   - a closed vote → closed, unless anchorUntouched says the flagged line is
//     still there as it was, which means the fix never reached it → still_open.
//   - only unverified votes → unverified.
//   - no vote at all → still_open. A reviewer can add findings, never erase one.
//
// dismiss maps ids to reasons and is applied first.
func ReconcilePrior(prior []Finding, votes map[string][]Vote, anchorUntouched func(Finding) bool, dismiss map[string]string) []Finding {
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
			if f.Anchor != nil && anchorUntouched(f) {
				f.Status = StatusStillOpen
			} else {
				f.Status = StatusClosed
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

// touchSlack is how far from a changed line a finding may sit and still count
// as being about the change. Models cite lines one off; any wider and the
// untouched code around a fix starts producing new blockers every round.
const touchSlack = 1

// AnchorCount counts the lines of content whose trimmed text is anchor. A fix
// that reached the flagged line lowers it; the same line elsewhere does not.
func AnchorCount(content, anchor string) int {
	n := 0
	for line := range strings.SplitSeq(content, "\n") {
		if strings.TrimSpace(line) == anchor {
			n++
		}
	}
	return n
}

// TouchedLines records, per file, the new-side line ranges a diff changed.
type TouchedLines map[string][][2]int

var hunkHeader = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@`)

// ParseTouchedLines reads a unified diff (best with -U0) and records the
// new-side range of every hunk. A file the diff deletes has no new side, so
// nothing in it can be touched.
func ParseTouchedLines(diff string) TouchedLines {
	tl := TouchedLines{}
	file := ""
	for line := range strings.SplitSeq(diff, "\n") {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			file = ""
			// "diff --git a/x b/x": the b/ path is the fallback for a mode-only
			// change, which has no +++ line.
			if i := strings.LastIndex(line, " b/"); i >= 0 {
				file = line[i+3:]
				if _, ok := tl[file]; !ok {
					tl[file] = nil
				}
			}
		case strings.HasPrefix(line, "+++ "):
			p := strings.TrimPrefix(line, "+++ ")
			if p == "/dev/null" {
				// Deleted: it stays listed as changed, with no lines to touch.
				file = ""
				continue
			}
			file = strings.TrimPrefix(p, "b/")
			if _, ok := tl[file]; !ok {
				tl[file] = nil
			}
		default:
			m := hunkHeader.FindStringSubmatch(line)
			if m == nil || file == "" {
				continue
			}
			start, _ := strconv.Atoi(m[1])
			count := 1
			if m[2] != "" {
				count, _ = strconv.Atoi(m[2])
			}
			end := start + count - 1
			if count == 0 {
				// A pure deletion: git reports the line before the gap.
				end = start + 1
			}
			tl[file] = append(tl[file], [2]int{start, end})
		}
	}
	return tl
}

// Touches reports whether line in file is within touchSlack of a changed range.
func (tl TouchedLines) Touches(file string, line int) bool {
	for _, r := range tl[file] {
		if line >= r[0]-touchSlack && line <= r[1]+touchSlack {
			return true
		}
	}
	return false
}

// Has reports whether the diff changed file at all.
func (tl TouchedLines) Has(file string) bool {
	_, ok := tl[file]
	return ok
}

// Files returns the changed files, sorted.
func (tl TouchedLines) Files() []string {
	files := make([]string, 0, len(tl))
	for f := range tl {
		files = append(files, f)
	}
	sort.Strings(files)
	return files
}
