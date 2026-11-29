package core

import (
	"encoding/json"
	"testing"
)

func TestParseReportAcceptsSchemaShapedJSONAndFences(t *testing.T) {
	raw := "```json\n" + `{"findings":[{"severity":"P0","file":"bank.go","line":18,"claim":"c","failing_scenario":"s","fix":"f"}],"prior":[],"notes":"n"}` + "\n```"
	r, err := ParseReport(raw)
	if err != nil {
		t.Fatalf("ParseReport: %v", err)
	}
	if len(r.Findings) != 1 || r.Findings[0].Severity != "P0" || r.Notes != "n" {
		t.Fatalf("unexpected report: %+v", r)
	}
}

func TestParseReportRejectsWhatWouldCorruptTheVerdict(t *testing.T) {
	cases := map[string]string{
		"prose":          "Looks good to me, ship it.",
		"bad severity":   `{"findings":[{"severity":"HIGH","file":"a.go","line":1,"claim":"c","failing_scenario":"s","fix":"f"}],"prior":[],"notes":""}`,
		"empty file":     `{"findings":[{"severity":"P1","file":"","line":1,"claim":"c","failing_scenario":"s","fix":"f"}],"prior":[],"notes":""}`,
		"bad status":     `{"findings":[],"prior":[{"id":"f1","status":"fixed","evidence":"e"}],"notes":""}`,
		"missing arrays": `{"notes":"only notes"}`,
		"null arrays":    `{"findings":null,"prior":null,"notes":null}`,
		"unknown key":    `{"findings":[],"prior":[],"notes":"","verdict":"SHIP"}`,
		"missing fix":    `{"findings":[{"severity":"P1","file":"a.go","line":1,"claim":"c","failing_scenario":"s"}],"prior":[],"notes":""}`,
		"no scenario":    `{"findings":[{"severity":"P1","file":"a.go","line":1,"claim":"c","failing_scenario":" ","fix":"f"}],"prior":[],"notes":""}`,
		"line as text":   `{"findings":[{"severity":"P1","file":"a.go","line":"1","claim":"c","failing_scenario":"s","fix":"f"}],"prior":[],"notes":""}`,
		"trailing text":  `{"findings":[],"prior":[],"notes":""} and also ship it`,
		"prior no id":    `{"findings":[],"prior":[{"status":"closed","evidence":"e"}],"notes":""}`,
		"case variant":   `{"findings":[{"severity":"P1","file":"a.go","line":1,"claim":"c","failing_scenario":"s","fix":"f"}],"Findings":[],"prior":[],"notes":""}`,
		"nested variant": `{"findings":[{"severity":"P1","Severity":"P3","file":"a.go","line":1,"claim":"c","failing_scenario":"s","fix":"f"}],"prior":[],"notes":""}`,
	}
	for name, raw := range cases {
		if _, err := ParseReport(raw); err == nil {
			t.Errorf("%s: accepted %q", name, raw)
		}
	}
}

func TestNewFindingsIsAUnionWithHostIDs(t *testing.T) {
	reports := []NamedReport{
		{Provider: "codex", Report: &Report{Findings: []ReportedFinding{{Severity: "P0", File: "bank.go", Line: 2, Claim: "a"}}}},
		{Provider: "grok", Report: &Report{Findings: []ReportedFinding{
			{Severity: "P1", File: "bank.go", Line: 3, Claim: "b"},
			{Severity: "P2", File: "other.go", Line: 9, Claim: "c"},
		}}},
	}
	got := NewFindings(reports, 2, 4)
	if len(got) != 3 {
		t.Fatalf("union lost findings: got %d, want 3", len(got))
	}
	wantIDs := []string{"f5", "f6", "f7"}
	for i, f := range got {
		if f.ID != wantIDs[i] {
			t.Errorf("finding %d id %q, want %q", i, f.ID, wantIDs[i])
		}
		if f.Status != StatusOpen || f.RoundRaised != 2 {
			t.Errorf("finding %s: status %q round %d", f.ID, f.Status, f.RoundRaised)
		}
	}
	if got[0].RaisedBy[0] != "codex" || got[1].RaisedBy[0] != "grok" {
		t.Errorf("raised_by not kept: %v %v", got[0].RaisedBy, got[1].RaisedBy)
	}
}

func TestReconcilePriorNeedsEvidenceToClose(t *testing.T) {
	prior := []Finding{
		{ID: "f1", Severity: "P0", File: "bank.go", Line: 18, Status: StatusOpen},
		{ID: "f2", Severity: "P1", File: "bank.go", Line: 60, Status: StatusOpen},      // far from the fix
		{ID: "f3", Severity: "P1", File: "bank.go", Line: 25, Status: StatusStillOpen}, // nobody votes
		{ID: "f4", Severity: "P0", File: "bank.go", Line: 20, Status: StatusOpen},      // split vote
		{ID: "f5", Severity: "P2", File: "bank.go", Line: 20, Status: StatusOpen},      // unverified only
		{ID: "f6", Severity: "P1", File: "bank.go", Line: 20, Status: StatusDismissed, DismissReason: "by design"},
		{ID: "f7", Severity: "P1", File: "gone.go", Line: 3, Status: StatusOpen}, // file deleted
		{ID: "f8", Severity: "P3", File: "bank.go", Status: StatusClosed},
		{ID: "f9", Severity: "P0", File: "bank.go", Line: 999, Status: StatusOpen}, // no such line: a vote alone cannot close it
		{ID: "f10", Severity: "P1", File: "bank.go", Line: 30, Status: StatusOpen}, // a guard added 8 lines above still counts
	}
	// The fix rewrote bank.go:18-19 and inserted after line 22; gone.go was deleted.
	delta := Delta{
		"bank.go": {{OldStart: 18, OldCount: 2, NewStart: 18, NewCount: 3}, {OldStart: 22, OldCount: 0, NewStart: 24, NewCount: 2}},
		"gone.go": {{OldStart: 1, OldCount: 10, NewStart: 0, NewCount: 0}},
	}
	closed := func(p string) Vote { return Vote{Provider: p, Status: "closed"} }
	votes := map[string][]Vote{
		"f1":  {closed("codex"), closed("grok")},
		"f2":  {closed("codex")},
		"f4":  {closed("codex"), {Provider: "grok", Status: "still_open"}},
		"f5":  {{Provider: "codex", Status: "unverified"}},
		"f6":  {{Provider: "codex", Status: "still_open"}},
		"f7":  {closed("grok")},
		"f9":  {closed("grok")},
		"f10": {closed("grok")},
	}
	got := ReconcilePrior(prior, votes, func(f Finding) bool { return delta.Reaches(f.File, f.Line) }, nil)
	want := map[string]string{
		"f1": StatusClosed, "f2": StatusStillOpen, "f3": StatusStillOpen, "f4": StatusStillOpen, "f5": StatusUnverified,
		"f6": StatusDismissed, "f7": StatusClosed, "f8": StatusClosed, "f9": StatusStillOpen, "f10": StatusClosed,
	}
	for _, f := range got {
		if f.Status != want[f.ID] {
			t.Errorf("%s: status %q, want %q", f.ID, f.Status, want[f.ID])
		}
	}
	if len(got[0].Votes) != 2 {
		t.Errorf("votes not recorded on the finding: %+v", got[0].Votes)
	}
}

func TestReconcilePriorAppliesDismissals(t *testing.T) {
	prior := []Finding{{ID: "f1", Severity: "P0", Status: StatusOpen}}
	got := ReconcilePrior(prior, nil, func(Finding) bool { return false }, map[string]string{"f1": "false positive"})
	if got[0].Status != StatusDismissed || got[0].DismissReason != "false positive" {
		t.Fatalf("dismissal not applied: %+v", got[0])
	}
}

func TestVerdict(t *testing.T) {
	f := func(sev, status string) Finding { return Finding{Severity: sev, Status: status} }
	cases := []struct {
		name     string
		findings []Finding
		failOn   string
		failed   bool
		want     string
	}{
		{"clean", nil, "P1", false, VerdictShip},
		{"blocking open", []Finding{f("P1", StatusOpen)}, "P1", false, VerdictFix},
		{"below threshold", []Finding{f("P2", StatusOpen)}, "P1", false, VerdictShip},
		{"threshold lowered", []Finding{f("P2", StatusOpen)}, "P2", false, VerdictFix},
		{"still open blocks", []Finding{f("P0", StatusStillOpen)}, "P0", false, VerdictFix},
		{"closed and dismissed do not block", []Finding{f("P0", StatusClosed), f("P0", StatusDismissed)}, "P1", false, VerdictShip},
		{"reviewer failed", nil, "P1", true, VerdictIncomplete},
		{"fix outranks incomplete", []Finding{f("P0", StatusOpen)}, "P1", true, VerdictFix},
		{"blocking unverified", []Finding{f("P1", StatusUnverified)}, "P1", false, VerdictIncomplete},
	}
	for _, c := range cases {
		if got := ComputeVerdict(c.findings, c.failOn, c.failed); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

func TestScopeSplitsOutOfScope(t *testing.T) {
	in, out := SplitScope([]Finding{{ID: "f1", File: "a.go", Line: 10}, {ID: "f2", File: "b.go", Line: 1}},
		func(f Finding) bool { return f.File == "a.go" })
	if len(in) != 1 || in[0].ID != "f1" || len(out) != 1 || out[0].ID != "f2" {
		t.Fatalf("in=%v out=%v", in, out)
	}
}

func TestDeltaScopeReachAndLineMapping(t *testing.T) {
	patch := "diff --git a/bank.go b/bank.go\n--- a/bank.go\n+++ b/bank.go\n" +
		"@@ -18 +18,2 @@ func Transfer(from, to *Account, amt int) error {\n-\t_ = x\n+\tif err := x; err != nil {\n+\t\treturn err\n" +
		"@@ -40,2 +41,0 @@\n-gone\n-gone\n" +
		"+++ not a header, a hunk line\n" +
		"@@ -50,0 +50,3 @@\n+a\n+b\n+c\n"
	d := Delta{"bank.go": parseHunks(patch), "bin.dat": nil}
	if len(d["bank.go"]) != 3 {
		t.Fatalf("hunks = %+v, want 3", d["bank.go"])
	}
	scope := []struct {
		line int
		want bool
	}{{17, true}, {18, true}, {19, true}, {20, true}, {21, false}, {41, true}, {42, true}, {45, false}, {52, true}}
	for _, c := range scope {
		if got := d.TouchesNew("bank.go", c.line); got != c.want {
			t.Errorf("TouchesNew(bank.go, %d) = %v, want %v", c.line, got, c.want)
		}
	}
	if !d.Has("bin.dat") || d.TouchesNew("bin.dat", 400) || d.Reaches("bin.dat", 400) || d.TouchesNew("other.go", 1) {
		t.Error("a mode-only or binary change is in the diff, but touches no line: it must not scope or close anything")
	}
	if !d.Reaches("bank.go", 8) || d.Reaches("bank.go", 7) || !d.Reaches("bank.go", 28) || d.Reaches("bank.go", 29) {
		t.Errorf("Reaches window wrong around 18 (±%d)", closeWindow)
	}
	// Old line → new line: before the first hunk unchanged; a rewritten line goes
	// to its hunk; after +1 (2 for 1), then -2 (deletion of 40-41), then +3.
	maps := [][2]int{{10, 10}, {18, 18}, {30, 31}, {40, 41}, {45, 44}, {50, 49}, {51, 53}}
	for _, m := range maps {
		if got := d.MapLine("bank.go", m[0]); got != m[1] {
			t.Errorf("MapLine(bank.go, %d) = %d, want %d", m[0], got, m[1])
		}
	}
	if d.MapLine("untouched.go", 7) != 7 {
		t.Error("a file the change did not touch keeps its line numbers")
	}
}

func TestReviewSchemaIsStrictForCodex(t *testing.T) {
	var s map[string]any
	if err := json.Unmarshal(ReviewSchema, &s); err != nil {
		t.Fatalf("schema is not JSON: %v", err)
	}
	// codex --output-schema rejects any object without additionalProperties:false
	// and with a property missing from required; walk every object to prove both.
	var walk func(path string, v any)
	walk = func(path string, v any) {
		m, ok := v.(map[string]any)
		if !ok {
			return
		}
		if m["type"] == "object" {
			if m["additionalProperties"] != false {
				t.Errorf("%s: additionalProperties must be false", path)
			}
			props, _ := m["properties"].(map[string]any)
			req, _ := m["required"].([]any)
			if len(req) != len(props) {
				t.Errorf("%s: %d properties but %d required", path, len(props), len(req))
			}
		}
		for k, child := range m {
			walk(path+"."+k, child)
		}
	}
	walk("$", s)
}

// TestReconcilePriorReachedIsSticky — a fix made in a round whose reviewers did
// not credit it (a timeout, a reviewer reading stale code) must still let a
// later closed vote stand, though that later round's own change is elsewhere.
func TestReconcilePriorReachedIsSticky(t *testing.T) {
	f := []Finding{{ID: "f1", Severity: "P1", File: "bank.go", Line: 18, Status: StatusOpen}}
	fixNear := func(Finding) bool { return true }
	fixElsewhere := func(Finding) bool { return false }
	// Round 2: the fix lands near f1, but the only reviewer says still_open.
	r2 := ReconcilePrior(f, map[string][]Vote{"f1": {{Provider: "grok", Status: "still_open"}}}, fixNear, nil)
	if r2[0].Status != StatusStillOpen || !r2[0].Reached {
		t.Fatalf("round 2: %+v; want still_open and reached", r2[0])
	}
	// Round 3: nothing changes near f1, and both reviewers now say closed.
	r3 := ReconcilePrior(r2, map[string][]Vote{"f1": {{Provider: "codex", Status: "closed"}, {Provider: "grok", Status: "closed"}}}, fixElsewhere, nil)
	if r3[0].Status != StatusClosed {
		t.Fatalf("round 3: %q; a fix reached in round 2 must let round 3's closed votes stand", r3[0].Status)
	}
	// Never reached: a closed vote alone is not evidence.
	never := ReconcilePrior(f, map[string][]Vote{"f1": {{Provider: "codex", Status: "closed"}}}, fixElsewhere, nil)
	if never[0].Status != StatusStillOpen || never[0].Reached {
		t.Fatalf("never reached: %+v; want still_open", never[0])
	}
}
