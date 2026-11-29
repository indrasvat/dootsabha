package core

import (
	"encoding/json"
	"testing"
)

func TestAnchorCountMatchesWholeTrimmedLines(t *testing.T) {
	content := "\tx := a + b\nx := a + b // not this\n  x := a + b  \n"
	if n := AnchorCount(content, "x := a + b"); n != 2 {
		t.Fatalf("AnchorCount = %d, want 2 (whole lines only)", n)
	}
}

func anchorFrom(lines map[string][]string) func(string, int) *string {
	return func(file string, line int) *string {
		return AnchorAt(lines[file], line)
	}
}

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
	}
	for name, raw := range cases {
		if _, err := ParseReport(raw); err == nil {
			t.Errorf("%s: accepted %q", name, raw)
		}
	}
}

func TestNewFindingsIsAUnionWithHostIDs(t *testing.T) {
	lines := map[string][]string{"bank.go": {"package bank", "func Transfer(from, to *Account, amt int) error {", "}"}}
	reports := []NamedReport{
		{Provider: "codex", Report: &Report{Findings: []ReportedFinding{{Severity: "P0", File: "bank.go", Line: 2, Claim: "a"}}}},
		{Provider: "grok", Report: &Report{Findings: []ReportedFinding{
			{Severity: "P1", File: "bank.go", Line: 3, Claim: "b"},
			{Severity: "P2", File: "other.go", Line: 9, Claim: "c"},
		}}},
	}
	got := NewFindings(reports, 2, 4, anchorFrom(lines))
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
	if got[0].Anchor == nil || *got[0].Anchor != "func Transfer(from, to *Account, amt int) error {" {
		t.Errorf("anchor not recorded from the flagged line: %v", got[0].Anchor)
	}
	if got[1].Anchor != nil {
		t.Errorf("a bare brace must not be an anchor (it would block every close): %q", *got[1].Anchor)
	}
	if got[0].RaisedBy[0] != "codex" || got[1].RaisedBy[0] != "grok" {
		t.Errorf("raised_by not kept: %v %v", got[0].RaisedBy, got[1].RaisedBy)
	}
}

func TestReconcilePriorNeedsEvidenceToClose(t *testing.T) {
	anchor := func(s string) *string { return &s }
	prior := []Finding{
		{ID: "f1", Severity: "P0", File: "bank.go", Anchor: anchor("_ = from.Withdraw(amt)"), Status: StatusOpen},
		{ID: "f2", Severity: "P1", File: "bank.go", Anchor: anchor("to.Balance += amt"), Status: StatusOpen},
		{ID: "f3", Severity: "P1", File: "bank.go", Anchor: anchor("if amt == 0 {"), Status: StatusStillOpen},
		{ID: "f4", Severity: "P0", File: "bank.go", Status: StatusOpen},
		{ID: "f5", Severity: "P2", File: "bank.go", Status: StatusOpen},
		{ID: "f6", Severity: "P1", File: "bank.go", Status: StatusDismissed, DismissReason: "by design"},
		{ID: "f7", Severity: "P1", File: "gone.go", Anchor: anchor("removed entirely"), Status: StatusOpen},
		{ID: "f8", Severity: "P3", File: "bank.go", Status: StatusClosed},
	}
	// The prior snapshot had two copies of f2's line; the fix changed neither.
	before := map[string]string{"bank.go": "_ = from.Withdraw(amt)\n to.Balance += amt\nto.Balance += amt\n"}
	current := map[string]string{"bank.go": "package bank\n  to.Balance += amt\nto.Balance += amt\n"}
	has := func(f Finding) bool {
		return AnchorCount(current[f.File], *f.Anchor) >= AnchorCount(before[f.File], *f.Anchor) &&
			AnchorCount(current[f.File], *f.Anchor) > 0
	}
	votes := map[string][]Vote{
		"f1": {{Provider: "codex", Status: "closed"}, {Provider: "grok", Status: "closed"}}, // anchor gone → closed
		"f2": {{Provider: "codex", Status: "closed"}},                                       // anchor still there → still_open
		"f4": {{Provider: "codex", Status: "closed"}, {Provider: "grok", Status: "still_open"}},
		"f5": {{Provider: "codex", Status: "unverified"}},
		"f6": {{Provider: "codex", Status: "still_open"}}, // dismissal outranks a vote
		"f7": {{Provider: "grok", Status: "closed"}},
		// f3 mentioned by nobody → still_open
	}
	got := ReconcilePrior(prior, votes, has, nil)
	want := map[string]string{
		"f1": StatusClosed, "f2": StatusStillOpen, "f3": StatusStillOpen, "f4": StatusStillOpen,
		"f5": StatusUnverified, "f6": StatusDismissed, "f7": StatusClosed, "f8": StatusClosed,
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
		func(file string, line int) bool { return file == "a.go" })
	if len(in) != 1 || in[0].ID != "f1" || len(out) != 1 || out[0].ID != "f2" {
		t.Fatalf("in=%v out=%v", in, out)
	}
}

func TestTouchedLinesFromZeroContextDiff(t *testing.T) {
	diff := `diff --git a/bank.go b/bank.go
--- a/bank.go
+++ b/bank.go
@@ -18 +18,2 @@ func Transfer(from, to *Account, amt int) error {
-	_ = from.Withdraw(amt)
+	if err := from.Withdraw(amt); err != nil {
+		return err
@@ -40,2 +41,0 @@
-gone
-gone
diff --git a/new.go b/new.go
--- /dev/null
+++ b/new.go
@@ -0,0 +1,3 @@
+a
+b
+c
diff --git a/old.go b/old.go
--- a/old.go
+++ /dev/null
@@ -1 +0,0 @@
-x
`
	tl := ParseTouchedLines(diff)
	cases := []struct {
		file string
		line int
		want bool
	}{
		{"bank.go", 18, true},
		{"bank.go", 19, true},
		{"bank.go", 20, true}, // 1-line slack
		{"bank.go", 21, false},
		{"bank.go", 30, false},
		{"bank.go", 41, true}, // pure deletion touches its insertion point
		{"new.go", 2, true},
		{"old.go", 1, false},
		{"other.go", 1, false},
	}
	for _, c := range cases {
		if got := tl.Touches(c.file, c.line); got != c.want {
			t.Errorf("Touches(%s,%d)=%v want %v", c.file, c.line, got, c.want)
		}
	}
	if files := tl.Files(); len(files) != 3 {
		t.Errorf("changed files %v, want bank.go,new.go,old.go", files)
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
