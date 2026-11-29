#!/usr/bin/env bash
# L4 evidence for task 714: `review --diff` and `--prior`, BEFORE and AFTER.
#
# Real CLIs only: the BEFORE frame is the last release (which has no --diff),
# the AFTER frames are bin/dootsabha with a real codex reviewer, on a fixture
# repo with a planted bug, outside temp dirs (grok's sandbox may write there).
#
#   OLD_DOOTSABHA=~/.local/bin/dootsabha.v0.12.0 .shux/scripts/review-diff-evidence.sh
#
# Frames land in .shux/out/714/. Completion is a file marker, never on screen.
set -euo pipefail

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
OUT="$REPO/.shux/out/714"
NEW="$REPO/bin/dootsabha"
OLD="${OLD_DOOTSABHA:?set OLD_DOOTSABHA to a dootsabha release without review --diff}"
export XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR_OVERRIDE:-/tmp/shux714}"
mkdir -p "$XDG_RUNTIME_DIR" "$OUT"
COLS="${COLS:-116}"

FIX="$(mktemp -d "$HOME/.cache/dootsabha-714.XXXX")"
SESSIONS=()
cleanup() {
  for s in "${SESSIONS[@]:-}"; do
    [[ -n "$s" ]] && shux session kill "$s" >/dev/null 2>&1 || true
  done
  shux daemon stop >/dev/null 2>&1 || true
}
trap cleanup EXIT

DONE_DIR="$OUT/.done"
mkdir -p "$DONE_DIR"
rm -f "$DONE_DIR"/*

wait_done() {
  local name="$1" max="$2" waited=0
  while [[ "$waited" -lt "$max" ]]; do
    [[ -e "$DONE_DIR/$name" ]] && { sleep 1; return 0; }
    sleep 2
    waited=$((waited + 2))
  done
  return 1
}

# frame <name> <max-seconds> <rows> <shell-command>: run in a fresh pane in the
# fixture, wait for the marker, snapshot.
frame() {
  local name="$1" max="$2" rows="$3" cmd="$4" sess="f714-$1"
  printf '  ▸ %-14s ' "$name"
  shux session create "$sess" -d --title "$name" --cwd "$FIX" \
    -- bash -lc "cd '$FIX' && clear && { $cmd; } ; touch '$DONE_DIR/$name'; sleep 3600" >/dev/null
  SESSIONS+=("$sess")
  shux pane set-size -s "$sess" --cols "$COLS" --rows "$rows" >/dev/null
  if wait_done "$name" "$max"; then
    shux pane snapshot -s "$sess" -o "$OUT/$name.png" >/dev/null
    printf '\033[32m✓\033[0m %s\n' "$OUT/$name.png"
  else
    printf '\033[31m✗ timed out\033[0m\n'
    return 1
  fi
}

# The fixture: Transfer discards Withdraw's error (P0) and takes negative amounts.
cd "$FIX"
git init -q -b main
cat > bank.go <<'GO'
package bank

import "errors"

var ErrInsufficient = errors.New("insufficient funds")

type Account struct{ Balance int }

func Withdraw(a *Account, amt int) error {
	if a.Balance < amt {
		return ErrInsufficient
	}
	a.Balance -= amt
	return nil
}
GO
git add bank.go && git -c user.name=fixture -c user.email=fixture@example.com commit -qm base
printf '\nfunc Transfer(from, to *Account, amt int) error {\n\t_ = Withdraw(from, amt)\n\tto.Balance += amt\n\treturn nil\n}\n' >> bank.go
R="$(git rev-parse --git-dir)/dootsabha"
mkdir -p "$R"

C=$'\033[1;36m' Y=$'\033[1;33m' N=$'\033[0m'
echo "review --diff evidence → $OUT"
frame before 30 8 "printf '${Y}── BEFORE · dootsabha %s${N}\n${C}\$ dootsabha review --diff main${N}\n' \"\$('$OLD' --version | awk '{print \$3}')\"; '$OLD' review --diff main; echo \"exit \$?\""
frame round1 600 24 "printf '${Y}── AFTER · round 1: the whole change${N}\n${C}\$ dootsabha review --diff main --reviewers codex --json > r1.json${N}\n'; '$NEW' review --diff main --reviewers codex --json > '$R/r1.json'; echo \"exit \$?\"; jq -C '{verdict: .data.verdict, findings: [.data.findings[] | \"\(.id) \(.severity) \(.status) \(.file):\(.line)\"]}' '$R/r1.json'"
# The fix: return Withdraw's error and reject amounts that are not positive.
cat > "$FIX/bank.go.fixed" <<'GO'
package bank

import "errors"

var ErrInsufficient = errors.New("insufficient funds")

type Account struct{ Balance int }

func Withdraw(a *Account, amt int) error {
	if a.Balance < amt {
		return ErrInsufficient
	}
	a.Balance -= amt
	return nil
}

func Transfer(from, to *Account, amt int) error {
	if amt <= 0 || from == nil || to == nil {
		return errors.New("invalid transfer")
	}
	if err := Withdraw(from, amt); err != nil {
		return err
	}
	to.Balance += amt
	return nil
}
GO
mv "$FIX/bank.go.fixed" "$FIX/bank.go"
frame round2 600 48 "printf '${Y}── AFTER · round 2: only the fix${N}\n${C}\$ dootsabha review --diff main --prior r1.json${N}\n'; '$NEW' review --diff main --prior '$R/r1.json'; echo \"exit \$?\""
echo "✓ frames in $OUT (fixture kept at $FIX)"
