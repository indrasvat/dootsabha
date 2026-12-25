#!/usr/bin/env bash
# check() evals its single-quoted condition at check time, on purpose.
# shellcheck disable=SC2016
# L5: review --diff / --prior contract with mock providers (issue #44).
# Each case builds a fixture repo, runs the real binary, and checks the JSON
# document and exit code an agent would branch on.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
BINARY="${DOOTSABHA_TEST_BINARY:-$ROOT/bin/dootsabha}"
# Run from a git hook, git exports GIT_DIR and friends; the fixtures below must
# be their own repositories.
while IFS='=' read -r name _; do
  case $name in GIT_*) unset "$name" ;; esac
done < <(env)
MOCK_DIR="$ROOT/testdata/mock-providers"
export DOOTSABHA_PROVIDERS_CLAUDE_BINARY="$MOCK_DIR/mock-claude"
export DOOTSABHA_PROVIDERS_CODEX_BINARY="$MOCK_DIR/mock-codex"
export DOOTSABHA_PROVIDERS_AGY_BINARY="$MOCK_DIR/mock-agy"
export DOOTSABHA_PROVIDERS_GROK_BINARY="$MOCK_DIR/mock-grok"

PASS=0 FAIL=0
pass() { printf '  \033[32m✓\033[0m %s\n' "$1"; PASS=$((PASS + 1)); }
fail() { printf '  \033[31m✗ %s\033[0m\n' "$1"; FAIL=$((FAIL + 1)); }
check() { if eval "$2"; then pass "$1"; else fail "$1"; fi; }

W=$(mktemp -d)
trap 'rm -rf "$W"' EXIT
OUT="$W/out"
mkdir -p "$OUT"

P0='{"severity":"P0","file":"bank.go","line":4,"claim":"Withdraw error discarded","failing_scenario":"balance 10, amt 20: the destination is credited anyway","fix":"return the error"}'
P1='{"severity":"P1","file":"ledger.go","line":4,"claim":"Entries is unsynchronised","failing_scenario":"two goroutines append at once and an entry is lost","fix":"guard it with a mutex"}'
answer() { printf '{"findings":[%s],"prior":[%s],"notes":"%s"}' "$1" "${2:-}" "${3:-}"; }

# fixture: base commit, then an uncommitted change with a planted P0 and P1.
fixture() {
  local r="$W/repo-$1"
  mkdir -p "$r" && cd "$r"
  git init -q -b main
  printf 'package bank\n\nfunc Transfer(from, to *Account, amt int) error {\n\treturn nil\n}\n' > bank.go
  printf 'package bank\n\n// Ledger\n' > ledger.go
  git add bank.go ledger.go && git -c user.name=t -c user.email=t@t commit -qm base
  printf 'package bank\n\nfunc Transfer(from, to *Account, amt int) error {\n\t_ = from.Withdraw(amt)\n\tto.Balance += amt\n\treturn nil\n}\n' > bank.go
  printf 'package bank\n\n// Ledger records transfers.\nvar Entries []int\n' > ledger.go
}

# run <name> <args...>: run the binary in --json mode, recording exit code and document.
run() {
  local name=$1; shift
  set +e
  "$BINARY" review "$@" --json > "$OUT/$name.json" 2> "$OUT/$name.err"
  echo $? > "$OUT/$name.rc"
  set -e
}
rc() { cat "$OUT/$1.rc"; }
q() { jq -r "$2" "$OUT/$1.json"; }
onedoc() { python3 -c 'import json,sys; json.loads(open(sys.argv[1]).read())' "$OUT/$1.json" 2>/dev/null; }

echo "Running review --diff contract tests..."

# 1. A planted P0 comes back as a finding with a host id, and the verdict is FIX.
fixture p0
MOCK_CODEX_REVIEW=$(answer "$P0") run p0 --diff main --reviewers codex,grok
check "planted P0: exit 0 (a FIX verdict is a completed review)" '[ "$(rc p0)" = 0 ]'
check "planted P0: verdict FIX" '[ "$(q p0 .data.verdict)" = FIX ]'
check "planted P0: id f1, raised_by codex, status open" \
  '[ "$(q p0 '"'"'.data.findings[0] | "\(.id) \(.raised_by|join(",")) \(.status) \(.file):\(.line)"'"'"')" = "f1 codex open bank.go:4" ]'
check "planted P0: meta is JSON v2 with a snapshot" '[ "$(q p0 .meta.schema_version)" = 2 ] && [ "$(q p0 '"'"'.meta.snapshot|length'"'"')" = 40 ]'
check "planted P0: one JSON document" 'onedoc p0'
check "every list is an array, never null (votes on a new finding included)" \
  '[ "$(q p0 '"'"'[.data.findings, .data.out_of_scope, .data.findings[0].votes, .meta.baseline_reviewers, .errors] | map(type) | unique | join(",")'"'"')" = array ]'

# 2. Union: disjoint findings from two reviewers are all kept.
fixture union
MOCK_CODEX_REVIEW=$(answer "$P0") MOCK_GROK_REVIEW=$(answer "$P1") run union --diff main --reviewers codex,grok
check "union: 1 + 1 findings, ids f1 f2" '[ "$(q union '"'"'[.data.findings[].id]|join(" ")'"'"')" = "f1 f2" ]'

# 3. A reviewer that writes: tree_changed, exit 5, the other's findings kept.
fixture write
MOCK_GROK_WRITE=WROTE.txt MOCK_CODEX_REVIEW=$(answer "$P0") run write --diff main --reviewers codex,grok
check "writer: exit 5" '[ "$(rc write)" = 5 ]'
check "writer: meta.tree_changed true" '[ "$(q write .meta.tree_changed)" = true ]'
check "writer: codex finding kept, verdict FIX" '[ "$(q write '"'"'.data.findings|length'"'"')" = 1 ] && [ "$(q write .data.verdict)" = FIX ]'

# 4. Prose: one repair call, raw_text kept; exit 5 with another reviewer, 3 alone.
fixture prose
MOCK_REVIEW_LOG="$W/log-prose" MOCK_GROK_PROSE=1 MOCK_CODEX_REVIEW=$(answer "$P0") run prose --diff main --reviewers codex,grok
check "prose: exactly one repair call (2 grok calls)" '[ "$(ls "$W/log-prose" | grep -c "^grok\..*\.prompt$")" = 2 ]'
check "prose: second call is the repair, carrying only the answer" 'grep -q "did not match the required JSON schema" "$W/log-prose/grok.2.prompt" && ! grep -q "diff --git" "$W/log-prose/grok.2.prompt"'
check "prose: raw_text kept, parse failed" '[ "$(q prose '"'"'.data.reviewers[]|select(.provider=="grok")|"\(.parse) \(.raw_text)"'"'"')" = "failed Looks fine to me, ship it." ]'
check "prose + a good reviewer: exit 5" '[ "$(rc prose)" = 5 ]'
MOCK_GROK_PROSE=1 MOCK_CODEX_PROSE=1 run prose-all --diff main --reviewers codex,grok
check "prose from every reviewer: exit 3" '[ "$(rc prose-all)" = 3 ]'
MOCK_GROK_PROSE=1 MOCK_GROK_REPAIR_OK=1 MOCK_GROK_REVIEW=$(answer "$P1") run repaired --diff main --reviewers grok
check "a repair that parses counts as success: exit 0, P1 found" '[ "$(rc repaired)" = 0 ] && [ "$(q repaired .data.findings[0].severity)" = P1 ]'

# 5. The diff never reaches argv (ps can read argv); the prompt still arrives.
fixture argv
MOCK_REVIEW_LOG="$W/log-argv" run argv --diff main --reviewers codex,claude,grok,agy
check "argv: all four reviewers ran (exit 0)" '[ "$(rc argv)" = 0 ]'
check "argv: no reviewer's argv holds the diff" '! grep -l "from.Withdraw" "$W"/log-argv/*.argv'
check "argv: every reviewer got the diff in its prompt" '[ "$(grep -l "from.Withdraw" "$W"/log-argv/*.prompt | wc -l | tr -d " ")" = 4 ]'

# 6-8. Round 2: statuses need evidence, the delta holds only the fix, new
# findings off the fix lines are out of scope.
fixture r2
MOCK_CODEX_REVIEW=$(answer "$P0,$P1") run r2-round1 --diff main --reviewers codex,grok
cp "$OUT/r2-round1.json" "$W/r1.json"
# The fix: the discarded error is handled in bank.go; ledger.go is not touched.
printf 'package bank\n\nfunc Transfer(from, to *Account, amt int) error {\n\tif err := from.Withdraw(amt); err != nil {\n\t\treturn err\n\t}\n\tto.Balance += amt\n\treturn nil\n}\n' > bank.go
V_CLOSED='{"id":"f1","status":"closed","evidence":"bank.go:4"},{"id":"f2","status":"closed","evidence":"claims fixed"}'
OOS='{"severity":"P2","file":"bank.go","line":1,"claim":"package comment","failing_scenario":"s","fix":"f"}'
MOCK_REVIEW_LOG="$W/log-r2" MOCK_CODEX_REVIEW=$(answer "$OOS" "$V_CLOSED") run r2 --diff main --prior "$W/r1.json"
check "round 2: exit 0, round 2, reviewers carried from round 1" '[ "$(rc r2)" = 0 ] && [ "$(q r2 .meta.round)" = 2 ] && [ "$(q r2 '"'"'.meta.reviewers|join(",")'"'"')" = codex,grok ]'
check "round 2: f1 closed (the fix reached it)" '[ "$(q r2 '"'"'.data.findings[]|select(.id=="f1").status'"'"')" = closed ]'
check "round 2: f2 still_open (a closed vote, but the fix never came near ledger.go)" '[ "$(q r2 '"'"'.data.findings[]|select(.id=="f2").status'"'"')" = still_open ]'
check "round 2: verdict FIX on the still-open P1" '[ "$(q r2 .data.verdict)" = FIX ]'
check "round 2: an off-fix finding is out_of_scope, id continues at f3" '[ "$(q r2 '"'"'.data.out_of_scope[0].id'"'"')" = f3 ] && [ "$(q r2 '"'"'.data.findings|length'"'"')" = 2 ]'
check "round 2: the uncommitted fix is in the delta" 'grep -q "+	if err := from.Withdraw(amt); err != nil {" "$W/log-r2/codex.1.prompt"'
check "round 2: round-1 dirt is not in the delta" '! grep -q "^+	to.Balance += amt" "$W/log-r2/codex.1.prompt"'
cp "$OUT/r2.json" "$W/r2.json"
MOCK_CODEX_REVIEW=$(answer "") run r3 --diff main --prior "$W/r2.json" --dismiss "f2=by design: callers validate amt"
check "round 3: an omitted id stays still_open... unless dismissed" '[ "$(q r3 '"'"'.data.findings[]|select(.id=="f2")|"\(.status) \(.dismiss_reason)"'"'"')" = "dismissed by design: callers validate amt" ]'
check "round 3: dismissed does not block, verdict SHIP" '[ "$(q r3 .data.verdict)" = SHIP ]'
check "round 3 with no change since round 2: no agent called" '[ "$(q r3 .meta.providers.codex)" = not_run ]'
printf '// Package bank moves money.\n' >> bank.go # a real change, so codex runs
MOCK_CODEX_REVIEW=$(answer "") run r3b --diff main --prior "$W/r2.json"
check "round 3: a finding no reviewer mentions stays still_open" '[ "$(q r3b '"'"'.data.findings[]|select(.id=="f2").status'"'"')" = still_open ]'

# 9. The round cap: exit 2, stopped round_cap, and no agent is called.
jq '.meta.round = 5' "$W/r2.json" > "$W/r5.json"
MOCK_REVIEW_LOG="$W/log-cap" run cap --diff main --prior "$W/r5.json"
check "round cap: exit 2" '[ "$(rc cap)" = 2 ]'
check "round cap: meta.stopped round_cap" '[ "$(q cap .meta.stopped)" = round_cap ]'
check "round cap: no agent called" '[ ! -d "$W/log-cap" ]'
check "round cap: one JSON document" 'onedoc cap'

# 10. A diff over the cap exits 2 and says how big it is.
fixture big
python3 -c 'print("\n".join("line %d" % i for i in range(40000)))' > big.txt
run big --diff main --reviewers codex
check "diff over the cap: exit 2" '[ "$(rc big)" = 2 ]'
check "diff over the cap: message states the size" 'grep -Eq "the diff is [0-9]+ bytes, over the 262144-byte cap" "$OUT/big.err"'

# Usage errors that protect the loop.
fixture usage
# Fixtures built in the same second get the same base commit; this one must not.
git -c user.name=t -c user.email=t@t commit -q --allow-empty -m "usage's own history"
run lineage --diff HEAD --prior "$W/r1.json"
check "--prior from another repository: exit 2, not from this repository" '[ "$(rc lineage)" = 2 ] && grep -q "pruned, or another clone" "$OUT/lineage.err"'
git stash -q
run empty --diff main --reviewers codex
git stash pop -q
check "an empty diff: exit 2" '[ "$(rc empty)" = 2 ]'
set +e; ( cd "$W/repo-usage" && "$BINARY" review --diff main --reviewers codex --json > r1.json 2> "$OUT/redirect.err" ); echo $? > "$OUT/redirect.rc"; set -e
check "stdout redirected into the tree: exit 2, says why" '[ "$(rc redirect)" = 2 ] && grep -q "a file in the working tree under review" "$OUT/redirect.err"'
rm -f "$W/repo-usage/r1.json"
echo "the change handles Withdraw errors" > "$W/repo-usage/brief.md"
run brief-in --diff main --reviewers codex --brief "$W/repo-usage/brief.md"
check "--brief inside the tree: exit 2, says why" '[ "$(rc brief-in)" = 2 ] && grep -q "inside the working tree under review" "$OUT/brief-in.err"'
rm -f "$W/repo-usage/brief.md"
run dismiss-r1 --diff main --reviewers codex --dismiss f1=x
check "--dismiss without --prior: exit 2" '[ "$(rc dismiss-r1)" = 2 ]'
run mixed --diff main --author claude
check "--diff with --author: exit 2" '[ "$(rc mixed)" = 2 ]'
set +e; "$BINARY" review "a prompt" --prior x.json > /dev/null 2>&1; r=$?; set -e
check "--prior without --diff: exit 2" '[ "$r" = 2 ]'
MOCK_CODEX_DELAY=3 run slow --diff main --reviewers codex,grok --timeout 1s
check "a reviewer timing out: exit 4, kind timeout" '[ "$(rc slow)" = 4 ] && [ "$(q slow '"'"'.errors[0].kind'"'"')" = timeout ]'
check "a reviewer timing out: the other's answer kept, verdict INCOMPLETE" '[ "$(q slow '"'"'.meta.providers.grok'"'"')" = ok ] && [ "$(q slow .data.verdict)" = INCOMPLETE ]'
run alias-run --antar main --sameekshak agy --seema P2
check "Devanagari aliases drive the same review" '[ "$(rc alias-run)" = 0 ] && [ "$(q alias-run .meta.fail_on)" = P2 ] && [ "$(q alias-run '"'"'.meta.reviewers|join(",")'"'"')" = agy ]'
check "--antar records its base, so its own next round accepts it" '[ "$(q alias-run .meta.base)" = main ]'
cp "$OUT/alias-run.json" "$W/alias1.json"
run alias-r2 --antar main --purva "$W/alias1.json"
check "--antar round 2 with --purva: exit 0, round 2" '[ "$(rc alias-r2)" = 0 ] && [ "$(q alias-r2 .meta.round)" = 2 ]'

# Round-1 dogfood findings, each pinned (dootsabha reviewing this very change).
fixture base
MOCK_GROK_FAIL=1 run inc1 --diff main --reviewers codex,grok
cp "$OUT/inc1.json" "$W/inc1.json"
check "an incomplete round sets no baseline" '[ "$(q inc1 .meta.baseline)" = null ] && [ "$(rc inc1)" = 5 ]'
MOCK_REVIEW_LOG="$W/log-inc" run inc2 --diff main --prior "$W/inc1.json"
check "after an incomplete round, the same tree is reviewed in full again, not skipped" \
  'grep -q "Review this change" "$W/log-inc/grok.1.prompt" && [ "$(q inc2 .meta.providers.grok)" = ok ]'
check "a complete round sets the baseline to its snapshot" '[ "$(q inc2 .meta.baseline)" = "$(q inc2 .meta.snapshot)" ]'
git branch base
run moved1 --diff base --reviewers codex
cp "$OUT/moved1.json" "$W/moved1.json"
git -c user.name=t -c user.email=t@t commit -q --allow-empty -m "elsewhere" && git branch -f base HEAD
run moved2 --diff base --prior "$W/moved1.json"
check "the base moved between rounds, touching nothing of the change: round 2, delta" \
  '[ "$(rc moved2)" = 0 ] && [ "$(q moved2 .meta.round)" = 2 ] && [ "$(q moved2 .meta.scope)" = delta ]'
git checkout -q -b topic && git -c user.name=t -c user.email=t@t commit -qam "the change" && git checkout -q main
MOCK_REVIEW_LOG="$W/log-away" run range-away --diff main..topic --reviewers codex
check "a range whose end is not checked out is reviewed in a checkout of its end" \
  '[ "$(rc range-away)" = 0 ] && [ "$(sed -n 2p "$W/log-away/codex.1.cwd")" = "$(git rev-parse topic)" ]'
check "...outside temp dirs and the caller checkout, gone afterwards, and never registered in the repo" \
  'd=$(sed -n 1p "$W/log-away/codex.1.cwd"); case $d in /tmp/*|/private/*|"$PWD"*) false ;; esac && [ ! -e "$d" ] && [ "$(git worktree list | wc -l)" -eq 1 ]'
git checkout -q topic
run range-ok --diff main...topic --reviewers codex
check "a range whose end is checked out, clean: exit 0" '[ "$(rc range-ok)" = 0 ]'

# A range follows a fix commit (issue #47): round 1 on main..B, the fix lands as
# C on B, round 2 on main..C sees only B..C.
B=$(git rev-parse HEAD)
MOCK_CODEX_REVIEW=$(answer "$P0") run range-r1 --diff "main..$B" --reviewers codex
cp "$OUT/range-r1.json" "$W/range-r1.json"
printf 'package bank\n\nfunc Transfer(from, to *Account, amt int) error {\n\tif err := from.Withdraw(amt); err != nil {\n\t\treturn err\n\t}\n\tto.Balance += amt\n\treturn nil\n}\n' > bank.go
git -c user.name=t -c user.email=t@t commit -qam "the fix"
C=$(git rev-parse HEAD)
MOCK_REVIEW_LOG="$W/log-range" MOCK_CODEX_REVIEW=$(answer "" '{"id":"f1","status":"closed","evidence":"returns the error"}') \
  run range-r2 --diff "main..$C" --prior "$W/range-r1.json"
check "a range whose end moved to a descendant: exit 0, round 2, f1 closed" \
  '[ "$(rc range-r2)" = 0 ] && [ "$(q range-r2 .meta.round)" = 2 ] && [ "$(q range-r2 .data.findings[0].status)" = closed ]'
check "that round reviews only the fix commit, from the prior round's snapshot" \
  '[ "$(q range-r2 .meta.prior_snapshot)" = "$(q range-r1 .meta.snapshot)" ] && grep -q "err != nil" "$W/log-range/codex.1.prompt" && ! grep -q "Ledger records transfers" "$W/log-range/codex.1.prompt"'
cp "$OUT/range-r2.json" "$W/range-r2.json"
run range-wt --diff main --prior "$W/range-r2.json"
check "the working tree can follow a range once it holds that commit: exit 0, round 3" \
  '[ "$(rc range-wt)" = 0 ] && [ "$(q range-wt .meta.round)" = 3 ]'
git checkout -q -b elsewhere main && printf 'x\n' > other.txt && git add other.txt && git -c user.name=t -c user.email=t@t commit -q -m "unrelated"
D=$(git rev-parse HEAD)
run range-unrelated --diff "main..$D" --prior "$W/range-r1.json"
check "a range that changes none of the reviewed files: exit 2, says why" \
  '[ "$(rc range-unrelated)" = 2 ] && grep -q "it is another change" "$OUT/range-unrelated.err"'
git checkout -q topic && echo qa > scratch.log && echo qa > "$(printf 'x\033]0;T\007.log')" && printf '// wip\n' >> ledger.go
MOCK_REVIEW_LOG="$W/log-dirty" MOCK_CODEX_WRITE="$PWD/edited-meanwhile.txt" run range-dirty --diff "main..$C" --reviewers codex
check "a range reviews its end with untracked files and edits in the checkout, and edits made meanwhile" \
  '[ "$(rc range-dirty)" = 0 ] && [ "$(q range-dirty .meta.tree_changed)" = false ] && [ "$(sed -n 2p "$W/log-dirty/codex.1.cwd")" = "$C" ] && [ "$(q range-dirty ".meta.checkout_changed|length")" = 1 ] && [ "$(q range-dirty .meta.checkout_changed[0])" = edited-meanwhile.txt ]'
check "...and reviewers never see edits made in the caller checkout" '! grep -q "wip" "$W/log-dirty/codex.1.prompt"'
rm edited-meanwhile.txt
MOCK_CODEX_WRITE=planted.txt run range-tamper --diff "main..$C" --reviewers codex
check "a reviewer writing into the checkout it reviews: tree_changed, exit 5" \
  '[ "$(rc range-tamper)" = 5 ] && [ "$(q range-tamper .meta.tree_changed)" = true ] && [ ! -e planted.txt ]'
MOCK_CODEX_WRITE="$PWD/.git/HEAD" run range-head --diff "main..$C" --reviewers codex
printf 'ref: refs/heads/topic\n' > .git/HEAD
check "a reviewer rewriting your own checkout's .git/HEAD during a range review: tree_changed, exit 5" \
  '[ "$(rc range-head)" = 5 ] && [ "$(q range-head .meta.tree_changed)" = true ]'
set +e
mkdir -p "$W/home"; HOME="$W/home" XDG_CACHE_HOME="$W/home/.cache" MOCK_CODEX_DELAY=20 "$BINARY" review --diff "main..$C" --reviewers codex --json --progress-file "$W/int.ndjson" > "$OUT/int.json" 2>/dev/null &
pid=$!
for _ in $(seq 100); do grep -q call_started "$W/int.ndjson" 2>/dev/null && break; sleep 0.1; done
kill -TERM "$pid"; wait "$pid"; echo $? > "$OUT/int.rc"
set -e
check "a signal during a range review removes its checkout" '[ "$(rc int)" = 143 ] && [ -n "$(find "$W/home" -type d -name checkouts)" ] && [ -z "$(find "$W/home" -path "*/checkouts/*" -prune)" ] && [ "$(git worktree list | wc -l)" -eq 1 ]'
# The previous round's command rerun with the fix left uncommitted: it would review nothing.
git add "$(printf 'x\033]0;T\007.log')"
run range-stale --diff "main..$C" --prior "$W/range-r2.json"
check "a rerun range that reviews nothing while the fix is uncommitted: exit 2, says commit it" \
  '[ "$(rc range-stale)" = 2 ] && grep -q "commit your fix" "$OUT/range-stale.err" && grep -qF -- "end the range at HEAD: --diff main..HEAD" "$OUT/range-stale.err"'
check "control bytes in a path are quoted, never written to the terminal" \
  'grep -qF "x\x1b]0;T\a.log" "$OUT/range-stale.err" && ! grep -q "$(printf "\033")" "$OUT/range-stale.err"'
git reset -q && rm scratch.log x*.log && git checkout -q -- ledger.go
printf '// later\n' >> ledger.go && git -c user.name=t -c user.email=t@t commit -qam "a later fix"
run range-stale2 --diff "main..$C" --prior "$W/range-r2.json"
check "...and with the fix committed past the range's end: exit 2, names main..HEAD" \
  '[ "$(rc range-stale2)" = 2 ] && grep -qF -- "--diff main..HEAD" "$OUT/range-stale2.err"'
git reset -q --hard HEAD~1
printf 'more\n' >> ledger.go
run wt-r1 --diff main --reviewers codex
cp "$OUT/wt-r1.json" "$W/wt-r1.json"
run wt-r2 --diff "$(git rev-parse main)" --prior "$W/wt-r1.json"
check "the working tree's base respelt, change uncommitted: exit 0, round 2" \
  '[ "$(rc wt-r2)" = 0 ] && [ "$(q wt-r2 .meta.round)" = 2 ]'
git checkout -q -- ledger.go
jq '.meta.snapshot = "0000000000000000000000000000000000000000"' "$W/range-r1.json" > "$W/pruned.json"
run range-pruned --diff "main..$C" --prior "$W/pruned.json"
check "a respelt range on a pruned prior says pruned, not \"not the same change\"" \
  '[ "$(rc range-pruned)" = 2 ] && grep -q "pruned, or another clone" "$OUT/range-pruned.err"'

# A round a reviewer missed, on uncommitted work, then the fix committed: the
# range follows from the last complete round's baseline, not that round's tree.
fixture follow
git checkout -q -b topic && git -c user.name=t -c user.email=t@t commit -qam "B"
run fo1 --diff "main..$(git rev-parse HEAD)" --reviewers codex,grok
cp "$OUT/fo1.json" "$W/fo1.json"
printf '// wip\n' >> bank.go
MOCK_GROK_FAIL=1 run fo2 --diff main --prior "$W/fo1.json"
cp "$OUT/fo2.json" "$W/fo2.json"
printf '// final\n' >> bank.go && git -c user.name=t -c user.email=t@t commit -qam "C"
MOCK_REVIEW_LOG="$W/log-fo3" run fo3 --diff "main..$(git rev-parse HEAD)" --prior "$W/fo2.json"
check "after an incomplete round on uncommitted work, the committed fix follows: exit 0, round 3" \
  '[ "$(rc fo2)" = 5 ] && [ "$(rc fo3)" = 0 ] && [ "$(q fo3 .meta.round)" = 3 ]'
check "...and grok, who missed round 2, is shown everything since round 1" \
  'grep -q "// wip" "$W/log-fo3/grok.1.prompt" && grep -q "// final" "$W/log-fo3/grok.1.prompt"'

# The branch is rebased onto a newer main between rounds (issue #50).
fixture rebase
g() { git -c user.name=t -c user.email=t@t "$@"; }
git checkout -q -b topic && g commit -qam "the change"
MOCK_CODEX_REVIEW=$(answer "$P0") run rb1 --diff main..HEAD --reviewers codex
cp "$OUT/rb1.json" "$W/rb1.json"
git checkout -q main && printf 'upstream work\n' > upstream.txt && git add upstream.txt && g commit -qm upstream && git checkout -q topic
g rebase -q main
printf 'package bank\n\nfunc Transfer(from, to *Account, amt int) error {\n\tif err := from.Withdraw(amt); err != nil {\n\t\treturn err\n\t}\n\tto.Balance += amt\n\treturn nil\n}\n' > bank.go
g commit -qam "the fix"
MOCK_REVIEW_LOG="$W/log-rb2" MOCK_CODEX_REVIEW=$(answer "" '{"id":"f1","status":"closed","evidence":"returns the error"}') \
  run rb2 --diff main..HEAD --prior "$W/rb1.json"
check "rebased onto a main that changed other files: round 2, delta, f1 closed" \
  '[ "$(rc rb2)" = 0 ] && [ "$(q rb2 .meta.round)" = 2 ] && [ "$(q rb2 .meta.scope)" = delta ] && [ "$(q rb2 .data.findings[0].status)" = closed ]'
check "...and reviewers see only the fix, not new work on main or the reviewed change" \
  'grep -q "err != nil" "$W/log-rb2/codex.1.prompt" && ! grep -q "upstream work" "$W/log-rb2/codex.1.prompt" && ! grep -q "Ledger records" "$W/log-rb2/codex.1.prompt"'
cp "$OUT/rb2.json" "$W/rb2.json"
git checkout -q main && printf '\n// upstream note\n' >> bank.go && g commit -qam "upstream touches bank.go" && git checkout -q topic
g rebase -q main && printf '// more\n' >> ledger.go && g commit -qam "more"
MOCK_REVIEW_LOG="$W/log-rb3" run rb3 --diff main..HEAD --prior "$W/rb2.json"
check "rebased onto a main that changed the change's own file: a full round 3, saying why, findings carried" \
  '[ "$(rc rb3)" = 0 ] && [ "$(q rb3 .meta.round)" = 3 ] && [ "$(q rb3 .meta.scope)" = full ] && q rb3 .meta.scope_reason | grep -q "bank.go" && [ "$(q rb3 .data.findings[0].id)" = f1 ]'
check "...and the full round still leaves the changes made on main out of the diff" \
  'grep -q "Review this change" "$W/log-rb3/codex.1.prompt" && ! grep -q "upstream work" "$W/log-rb3/codex.1.prompt"'

# The fix is amended into the reviewed commit, and the range spelt by SHA.
fixture amend
git checkout -q -b topic && g commit -qam "the change"
MOCK_CODEX_REVIEW=$(answer "$P0") run am1 --diff "main..$(git rev-parse HEAD)" --reviewers codex
cp "$OUT/am1.json" "$W/am1.json"
printf '// fixed\n' >> bank.go && g commit -q --amend -am "the change, fixed"
MOCK_REVIEW_LOG="$W/log-am2" run am2 --diff "main..$(git rev-parse HEAD)" --prior "$W/am1.json"
check "an amended commit spelt by its new SHA: round 2, delta of the fix alone" \
  '[ "$(rc am2)" = 0 ] && [ "$(q am2 .meta.round)" = 2 ] && grep -q "// fixed" "$W/log-am2/codex.1.prompt" && ! grep -q "Ledger records" "$W/log-am2/codex.1.prompt"'
git checkout -q -b rename main && git checkout -q -- . && printf 'package bank\n' > old.go && git add old.go && g commit -qm "add old.go"
run mv1 --diff "main..$(git rev-parse HEAD)" --reviewers codex
cp "$OUT/mv1.json" "$W/mv1.json"
git mv old.go new.go && g commit -q --amend -m "add new.go"
run mv2 --diff "main..$(git rev-parse HEAD)" --prior "$W/mv1.json"
check "an amend that only renames the reviewed file is the same change: round 2" '[ "$(rc mv2)" = 0 ] && [ "$(q mv2 .meta.round)" = 2 ]'

# Round-1 review findings on #50, each pinned.
fixture r1pin
git checkout -q -b topic && g commit -qam "the change"
ABS='{"severity":"P1","file":"@PWD@/bank.go","line":4,"claim":"c","failing_scenario":"s","fix":"f"}'
MOCK_CODEX_REVIEW=$(answer "$ABS") run abs --diff main..HEAD --reviewers codex
check "a range finding reported by its absolute path in the review checkout still blocks: FIX" \
  '[ "$(q abs .data.verdict)" = FIX ] && [ "$(q abs .data.findings[0].file)" = bank.go ]'
cp "$OUT/abs.json" "$W/abs.json"
echo note > notes.txt
run untracked --diff main..HEAD --prior "$W/abs.json"
check "an untracked file alone does not refuse an unchanged range round" '[ "$(rc untracked)" = 0 ]'
rm notes.txt
git checkout -q -b other main && printf 'other\n' > other.txt && git add other.txt && g commit -qm other
run samespell --diff main..HEAD --prior "$W/abs.json"
check "the same --diff spelling naming another branch change: exit 2" '[ "$(rc samespell)" = 2 ] && grep -q "another change" "$OUT/samespell.err"'
GIT_DIR="$PWD/.git" GIT_WORK_TREE="$PWD" MOCK_REVIEW_LOG="$W/log-gitdir" run gitdir --diff main..topic --reviewers codex
check "GIT_DIR exported by a hook does not bind the review checkout or its reviewers to the caller" \
  '[ "$(rc gitdir)" = 0 ] && [ "$(sed -n 2p "$W/log-gitdir/codex.1.cwd")" = "$(git rev-parse topic)" ]'
git checkout -q topic
# main fast-forwards onto the reviewed commit; the follow-up touches another file.
g branch -f main HEAD && printf '// more\n' >> ledger.go && g commit -qam more
run ff --diff main..HEAD --prior "$W/abs.json"
check "main fast-forwarded onto the reviewed commit, follow-up elsewhere: accepted, delta" \
  '[ "$(rc ff)" = 0 ] && [ "$(q ff .meta.round)" = 2 ] && [ "$(q ff .meta.scope)" = delta ]'
# A rebase onto a main that edits near a finding, with no fix: a closed vote cannot close it.
fixture nearby
git checkout -q -b topic && g commit -qam "the change"
MOCK_CODEX_REVIEW=$(answer "$P0") run nb1 --diff main..HEAD --reviewers codex
cp "$OUT/nb1.json" "$W/nb1.json"
git checkout -q main && printf 'package bank\n// upstream note\nfunc Transfer(from, to *Account, amt int) error {\n\treturn nil\n}\n' > bank.go && g commit -qam note && git checkout -q topic
g rebase -q main
MOCK_CODEX_REVIEW=$(answer "" '{"id":"f1","status":"closed","evidence":"looks fixed"}') run nb2 --diff main..HEAD --prior "$W/nb1.json"
check "upstream edits near a finding never count as its fix: still_open, FIX" \
  '[ "$(rc nb2)" = 0 ] && [ "$(q nb2 .data.findings[0].status)" = still_open ] && [ "$(q nb2 .data.verdict)" = FIX ]'
# Round-2 review findings on #50, each pinned.
fixture ownfix
git checkout -q -b topic && g commit -qam "the change"
MOCK_CODEX_REVIEW=$(answer "$P0") run of1 --diff main..HEAD --reviewers codex
cp "$OUT/of1.json" "$W/of1.json"
git checkout -q main && printf '\n// upstream tail\nfunc Helper() {}\n' >> bank.go && g commit -qam tail && git checkout -q topic
g rebase -q main
printf 'package bank\n\nfunc Transfer(from, to *Account, amt int) error {\n\tif err := from.Withdraw(amt); err != nil {\n\t\treturn err\n\t}\n\tto.Balance += amt\n\treturn nil\n}\n\n// upstream tail\nfunc Helper() {}\n' > bank.go
g commit -qam fix
OLD='{"severity":"P1","file":"ledger.go","line":4,"claim":"old","failing_scenario":"s","fix":"f"}'
MOCK_CODEX_REVIEW=$(answer "$OLD" '{"id":"f1","status":"closed","evidence":"returns the error"}') run of2 --diff main..HEAD --prior "$W/of1.json"
check "after a rebase that touched the finding's file, your own fix near it closes it" '[ "$(q of2 .data.findings[0].status)" = closed ]'
check "...and a fresh finding on an unchanged, already-reviewed line never blocks: out of scope, SHIP" \
  '[ "$(q of2 .meta.scope)" = full ] && [ "$(q of2 .data.out_of_scope[0].file)" = ledger.go ] && [ "$(q of2 .data.verdict)" = SHIP ]'
echo note > notes.txt && echo staged > staged.txt
MOCK_CODEX_RUN="git -C '$PWD' add staged.txt" run stage --diff main..HEAD --reviewers codex
check "a reviewer staging into your index during a range review is reported in checkout_changed" \
  '[ "$(q stage ".meta.checkout_changed|index(\"staged.txt\") != null")" = true ]'
git reset -q && rm staged.txt
objs=$(find .git/objects -type f | wc -l)
run objs --diff main..HEAD --reviewers codex
check "a range review writes no object into your repository" '[ "$(find .git/objects -type f | wc -l)" = "$objs" ]'
rm notes.txt
git checkout -q -b nothing main
run empty --diff main..HEAD --prior "$W/of1.json"
check "an empty change never inherits the prior of another change: exit 2" '[ "$(rc empty)" = 2 ] && grep -q "changes nothing" "$OUT/empty.err"'
mkdir -p "$W/sha256" && cd "$W/sha256" && git init -q --object-format=sha256 -b main
echo a > a.txt && git add a.txt && g commit -qm a && echo b >> a.txt && g commit -qam b
run sha256 --diff HEAD~1..HEAD --reviewers codex
check "a range in a SHA-256 repository is reviewed" '[ "$(rc sha256)" = 0 ]'
# Round-3 review findings on #50, each pinned.
fixture retryfull
git checkout -q -b topic && g commit -qam "the change"
run rf1 --diff main..HEAD --reviewers codex,grok
cp "$OUT/rf1.json" "$W/rf1.json"
git checkout -q main && printf '\n// upstream tail\nfunc Helper() {}\n' >> bank.go && g commit -qam tail && git checkout -q topic && g rebase -q main
MOCK_GROK_FAIL=1 run rf2 --diff main..HEAD --prior "$W/rf1.json"
cp "$OUT/rf2.json" "$W/rf2.json"
MOCK_REVIEW_LOG="$W/log-rf3" run rf3 --diff main..HEAD --prior "$W/rf2.json"
check "after an incomplete full round on a rebase, the retry reviews the whole change again, not an empty delta" \
  '[ "$(rc rf2)" = 5 ] && [ "$(q rf2 .meta.scope)" = full ] && [ -e "$W/log-rf3/codex.1.prompt" ] && [ "$(q rf3 .meta.scope)" = full ]'

fixture failed
python3 -c 'print("\n".join("line %d" % i for i in range(40000)))' > big.txt
run failed1 --diff main --reviewers codex
cp "$OUT/failed1.json" "$W/failed1.json"
rm big.txt
run failed2 --diff main --prior "$W/failed1.json"
check "a refused round cannot be a --prior (it reviewed nothing)" '[ "$(q failed1 .meta.stopped)" = usage ] && [ "$(rc failed2)" = 2 ]'

fixture tamper
MOCK_CODEX_WRITE=.git/hooks/pre-commit run hook --diff main --reviewers codex,grok
check "a reviewer that plants a git hook: tree_changed, exit 5, never SHIP" \
  '[ "$(rc hook)" = 5 ] && [ "$(q hook .meta.tree_changed)" = true ] && [ "$(q hook .data.verdict)" != SHIP ]'
rm -f .git/hooks/pre-commit
# shellcheck disable=SC2034  # read by check's eval
BEFORE=$(git status --porcelain; cat bank.go)
MOCK_REVIEW_LOG="$W/log-agy" MOCK_AGY_WRITE="$PWD/bank.go" run agy-write --diff main --reviewers agy
check "agy writing to the checkout by absolute path: refused, the checkout is unchanged, exit 0" \
  '[ "$(rc agy-write)" = 0 ] && [ "$(q agy-write .meta.tree_changed)" = false ] && [ "$(git status --porcelain; cat bank.go)" = "$BEFORE" ]'
check "agy runs outside the checkout and is told where it is" \
  '[ "$(sed -n 1p "$W/log-agy/agy.1.cwd")" != "$(pwd -P)" ] && grep -qF "$(git rev-parse --show-toplevel)" "$W/log-agy/agy.1.prompt"'
MOCK_AGY_RUN="ls -la" MOCK_AGY_REVIEW=$(answer "$P0") run agy-command --diff main --reviewers agy
check "agy wanting to run a command still returns its verdict (#60)" \
  '[ "$(rc agy-command)" = 0 ] && [ "$(q agy-command .data.verdict)" = FIX ]'
printf 'keep me\n' > notes.txt && git add notes.txt && git -c user.name=t -c user.email=t@t commit -qm notes
set +e; "$BINARY" review --diff main --reviewers codex --json >> notes.txt 2> "$OUT/tracked.err"; echo $? > "$OUT/tracked.rc"; set -e
check "stdout appended to a tracked file: exit 2, and not one byte is added to it" \
  '[ "$(rc tracked)" = 2 ] && [ "$(cat notes.txt)" = "keep me" ] && grep -q "a file in the working tree" "$OUT/tracked.err"'
git checkout -q -- notes.txt
cp notes.txt progress-here.txt && git add progress-here.txt && git -c user.name=t -c user.email=t@t commit -qm p
set +e; "$BINARY" review --diff main --reviewers codex --json --progress-file progress-here.txt > "$OUT/inprog.json" 2>/dev/null; echo $? > "$OUT/inprog.rc"; set -e
check "a progress file inside the tree: exit 2, and it is never emptied" '[ "$(rc inprog)" = 2 ] && [ "$(cat progress-here.txt)" = "keep me" ]'
MOCK_CODEX_REVIEW='{"findings":null,"prior":null,"notes":null}' run nulls --diff main --reviewers codex
check "an all-null answer is not a clean review (exit 3, never SHIP)" '[ "$(rc nulls)" = 3 ] && [ "$(q nulls .data.verdict)" != SHIP ]'
DOT='{"severity":"P0","file":"./bank.go","line":4,"claim":"c","failing_scenario":"s","fix":"f"}'
MOCK_CODEX_REVIEW=$(answer "$DOT") run dotpath --diff main --reviewers codex
check "a finding on ./bank.go is bank.go: in scope, verdict FIX" '[ "$(q dotpath .data.verdict)" = FIX ] && [ "$(q dotpath .data.findings[0].file)" = bank.go ]'

# Adversarial-pass findings, each pinned.
fixture adv
MOCK_CODEX_REVIEW=$(answer "$P0") run adv1 --diff main --reviewers codex
jq 'del(.data)' "$OUT/adv1.json" > "$W/nodata.json"
run nodata --diff main --prior "$W/nodata.json"
check "a --prior with no data.findings: exit 2 (its blockers must not vanish)" '[ "$(rc nodata)" = 2 ]'
run both --diff main --antar HEAD --reviewers codex
check "a flag and its alias together: exit 2, one v2 document" '[ "$(rc both)" = 2 ] && [ "$(q both .meta.schema_version)" = 2 ]'
run prompt-arg --diff main "look at bank.go" --reviewers codex
check "a prompt argument with --diff: exit 2, says so, v2 document" \
  '[ "$(rc prompt-arg)" = 2 ] && grep -q "takes no prompt argument" "$OUT/prompt-arg.err" && [ "$(q prompt-arg .meta.mode)" = diff ]'
printf '\n// fixed\n' >> bank.go
MOCK_CODEX_REVIEW=$(answer "" '{"id":"f1","status":"closed","evidence":"bank.go:4"}') run adv2 --diff main --prior "$OUT/adv1.json"
cp "$OUT/adv2.json" "$W/adv2.json"
run dismiss-closed --diff main --prior "$W/adv2.json" --dismiss "f1=not needed"
check "the fix reached f1, so its closed vote stands" '[ "$(q adv2 '"'"'.data.findings[0].status'"'"')" = closed ]'
check "--dismiss on a closed finding: exit 2 (closed stays closed)" '[ "$(rc dismiss-closed)" = 2 ] && grep -q "already closed" "$OUT/dismiss-closed.err"'
MOCK_CODEX_DELAY=3 run scoped --diff main --reviewers codex --timeout 1s
check "a timeout names its budget in errors[].scope" '[ "$(q scoped '"'"'.errors[0].scope'"'"')" = invocation ]'
EVIL='{"severity":"P0","file":"bank.go","line":4,"claim":"real\u001b[2K\u001b]0;pwned\u0007 bug","failing_scenario":"s","fix":"f"}'
set +e; MOCK_CODEX_REVIEW=$(answer "$EVIL") "$BINARY" review --diff main --reviewers codex > "$OUT/esc.txt" 2>/dev/null; set -e
check "text mode strips a reviewer's terminal escapes" '! grep -q "$(printf "\033")" "$OUT/esc.txt" && ! grep -q "$(printf "\007")" "$OUT/esc.txt" && grep -q "real" "$OUT/esc.txt"'

# Round-2 dogfood findings, each pinned.
fixture r2df
MOCK_CODEX_REVIEW=$(answer "$P0") run cov1 --diff main --reviewers codex
cp "$OUT/cov1.json" "$W/cov1.json"
MOCK_REVIEW_LOG="$W/log-cov" run cov2 --diff main --prior "$W/cov1.json" --reviewers codex,grok
check "a reviewer added after the baseline round gets a full review, not an empty delta" \
  'grep -q "Review this change" "$W/log-cov/grok.1.prompt" && [ "$(q cov2 .meta.providers.grok)" = ok ]'
# Round 2 fixes f1's line but its only reviewer times out; round 3 retries the same tree.
printf 'package bank\n\nfunc Transfer(from, to *Account, amt int) error {\n\tif err := from.Withdraw(amt); err != nil {\n\t\treturn err\n\t}\n\tto.Balance += amt\n\treturn nil\n}\n' > bank.go
MOCK_CODEX_DELAY=3 run retry2 --diff main --prior "$W/cov1.json" --timeout 1s
cp "$OUT/retry2.json" "$W/retry2.json"
MOCK_CODEX_REVIEW=$(answer "" '{"id":"f1","status":"closed","evidence":"bank.go:4"}') run retry3 --diff main --prior "$W/retry2.json"
check "a close after a timed-out round counts: the reviewer saw the fix since the baseline" \
  '[ "$(rc retry2)" = 4 ] && [ "$(q retry3 '"'"'.data.findings[]|select(.id=="f1").status'"'"')" = closed ] && [ "$(q retry3 .data.verdict)" = SHIP ]'

# A close voted in a round a reviewer failed, then the fix discarded (#48).
fixture held
MOCK_CODEX_REVIEW=$(answer "$P1") run h1 --diff main --reviewers codex,grok
cp "$OUT/h1.json" "$W/h1.json"
printf '\n// guarded\n' >> ledger.go
MOCK_GROK_FAIL=1 MOCK_CODEX_REVIEW=$(answer "" '{"id":"f1","status":"closed","evidence":"ledger.go:5"}') run h2 --diff main --prior "$W/h1.json"
cp "$OUT/h2.json" "$W/h2.json"
check "a close voted in a round a reviewer failed is held as unverified, never SHIP" \
  '[ "$(rc h2)" = 5 ] && [ "$(q h2 .data.findings[0].status)" = unverified ] && [ "$(q h2 .data.verdict)" != SHIP ]'
printf 'package bank\n\n// Ledger records transfers.\nvar Entries []int\n' > ledger.go
MOCK_REVIEW_LOG="$W/log-h3" run h3 --diff main --prior "$W/h2.json"
cp "$OUT/h3.json" "$W/h3.json"
check "...and with the fix discarded, the next round asks again and does not SHIP" \
  '[ -e "$W/log-h3/codex.1.prompt" ] && [ "$(q h3 .data.findings[0].status)" = still_open ] && [ "$(q h3 .data.verdict)" = FIX ]'
printf '\n// guarded\n' >> ledger.go
CLOSE1='{"id":"f1","status":"closed","evidence":"ledger.go:5"}'
MOCK_CODEX_REVIEW=$(answer "" "$CLOSE1") MOCK_GROK_REVIEW=$(answer "" "$CLOSE1") run h4 --diff main --prior "$W/h3.json"
check "...and a complete round confirms a kept fix: closed, SHIP" '[ "$(q h4 .data.findings[0].status)" = closed ] && [ "$(q h4 .data.verdict)" = SHIP ]'

# A fix confirmed by a complete round, then reverted: the close is asked again (#48 review).
fixture revert
MOCK_CODEX_REVIEW=$(answer "$P1") run rv1 --diff main --reviewers codex,grok
cp "$OUT/rv1.json" "$W/rv1.json"
printf '\n// guarded\n' >> ledger.go
MOCK_CODEX_REVIEW=$(answer "" "$CLOSE1") MOCK_GROK_REVIEW=$(answer "" "$CLOSE1") run rv2 --diff main --prior "$W/rv1.json"
cp "$OUT/rv2.json" "$W/rv2.json"
printf 'package bank\n\n// Ledger records transfers.\nvar Entries []int\n' > ledger.go
MOCK_REVIEW_LOG="$W/log-rv3" run rv3 --diff main --prior "$W/rv2.json"
check "a confirmed fix reverted later: the close is asked again and, with no vote, blocks" \
  '[ "$(q rv2 .data.findings[0].status)" = closed ] && grep -q "f1 \[P1\]" "$W/log-rv3/codex.1.prompt" && [ "$(q rv3 .data.findings[0].status)" = still_open ] && [ "$(q rv3 .data.verdict)" = FIX ]'
# A held confirmation whose own round fails stays unverified, and is asked again.
fixture rehold
MOCK_CODEX_REVIEW=$(answer "$P1") run rh1 --diff main --reviewers codex,grok
cp "$OUT/rh1.json" "$W/rh1.json"
printf '\n// guarded\n' >> ledger.go
UNV='{"id":"f1","status":"unverified","evidence":"cannot tell"}'
MOCK_CODEX_REVIEW=$(answer "" "$UNV") MOCK_GROK_REVIEW=$(answer "" "$UNV") run rh2 --diff main --prior "$W/rh1.json"
cp "$OUT/rh2.json" "$W/rh2.json"
MOCK_CODEX_FAIL=1 MOCK_GROK_FAIL=1 run rh3 --diff main --prior "$W/rh2.json"
cp "$OUT/rh3.json" "$W/rh3.json"
MOCK_CODEX_REVIEW=$(answer "" "$CLOSE1") MOCK_GROK_REVIEW=$(answer "" "$CLOSE1") run rh4 --diff main --prior "$W/rh3.json"
check "an unverified finding whose re-check round fails stays unverified, and a later complete round closes it" \
  '[ "$(q rh3 .data.findings[0].status)" = unverified ] && [ "$(q rh4 .data.findings[0].status)" = closed ] && [ "$(q rh4 .data.verdict)" = SHIP ]'
# A blocker left by a failed round, then the reviewed tree restored exactly: it is asked again, not stuck.
fixture restore
MOCK_CODEX_REVIEW=$(answer "$P1") run rs1 --diff main --reviewers codex,grok
cp "$OUT/rs1.json" "$W/rs1.json"
printf '\n// guarded\n' >> ledger.go
MOCK_CODEX_REVIEW=$(answer "" "$CLOSE1") MOCK_GROK_REVIEW=$(answer "" "$CLOSE1") run rs2 --diff main --prior "$W/rs1.json"
cp "$OUT/rs2.json" "$W/rs2.json"
cp ledger.go "$W/guarded.go"
printf 'package bank\n\n// Ledger records transfers.\nvar Entries []int\n' > ledger.go
MOCK_GROK_FAIL=1 MOCK_CODEX_REVIEW=$(answer "" '{"id":"f1","status":"still_open","evidence":"the guard is gone"}') run rs3 --diff main --prior "$W/rs2.json"
cp "$OUT/rs3.json" "$W/rs3.json"
cp "$W/guarded.go" ledger.go
MOCK_CODEX_REVIEW=$(answer "" "$CLOSE1") MOCK_GROK_REVIEW=$(answer "" "$CLOSE1") run rs4 --diff main --prior "$W/rs3.json"
check "a blocker from a failed round on a tree restored to the reviewed one is asked again and can close" \
  '[ "$(q rs3 .data.findings[0].status)" = still_open ] && [ "$(q rs4 .data.findings[0].status)" = closed ] && [ "$(q rs4 .data.verdict)" = SHIP ]'

# A range review whose stdout reader is gone dies by SIGPIPE (#52).
fixture pipe
git checkout -q -b topic && g commit -qam "the change" && git checkout -q main
mkdir -p "$W/pipehome"
set +e
HOME="$W/pipehome" XDG_CACHE_HOME="$W/pipehome/.cache" MOCK_CODEX_DELAY=2 "$BINARY" review --diff main..topic --reviewers codex --json 2>/dev/null | true
set -e
check "a range review killed by SIGPIPE leaves no checkout behind" \
  '[ -n "$(find "$W/pipehome" -type d -name checkouts)" ] && [ -z "$(find "$W/pipehome" -path "*/checkouts/*" -prune)" ]'

echo
echo "review --diff: $PASS passed, $FAIL failed"
[ "$FAIL" -eq 0 ]
