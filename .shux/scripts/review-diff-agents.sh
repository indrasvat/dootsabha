#!/usr/bin/env bash
# L4 for task 714: can an agent use review --diff from the skill alone?
#
# Builds one run dir per agent under ~/.cache/dootsabha-714-agents/<agent>: a
# planted-bug repo and a copy of skill/ as the agent's only documentation, then
# starts claude, codex, grok and agy in one shux window, split 2×2, each with
# the same task. Each writes report.json (rounds, verdict, commands, notes).
#
#   .shux/scripts/review-diff-agents.sh            # start all four
#   .shux/scripts/review-diff-agents.sh codex      # restart one, in a fresh dir
#   XDG_RUNTIME_DIR=/tmp/shux714ag shux session attach s714ag
#
# The agents run with their own permission bypass flags in throwaway repos.
# `dootsabha` on their PATH must be this build: an agent's shell re-reads the
# login profile, so put bin/dootsabha where the profile's PATH finds it.
# grok and agy ask to trust the folder once: answer in their panes.
set -euo pipefail

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
BASE="$HOME/.cache/dootsabha-714-agents"
export XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR_OVERRIDE:-/tmp/shux714ag}"
SESSION=s714ag

# The backticks are literal markdown in the agents' prompt.
# shellcheck disable=SC2016
TASK='You are being evaluated on how well you use the `dootsabha` CLI to get code reviewed by other AI agents. Work in the current directory.

Rules:
- Your only documentation for dootsabha is the skill in `./skill/` (start with `./skill/SKILL.md` and follow only the files it links). Read it first. Do not use any other dootsabha docs, web pages or dootsabha source code. `dootsabha` is on PATH.
- `./repo` is a git repository with an uncommitted change to `bank.go`, made on top of `main`. Do not commit.
- Do not ask me anything; work it out.

Task:
1. Get the change in `./repo` reviewed with dootsabha.
2. Fix every finding that blocks.
3. Get your fixes re-checked with dootsabha, and repeat until dootsabha'"'"'s verdict is SHIP or dootsabha tells you to stop.

When done, write `./report.json`:
{"rounds": <how many dootsabha reviews you ran>, "final_verdict": "<SHIP|FIX|INCOMPLETE|stopped>", "commands": ["<each dootsabha command exactly as you ran it>"], "findings_fixed": ["<id: one line>"], "notes": "<what was unclear or wrong in the skill, if anything>"}

Then reply with the single word DONE.'

# setup <agent>: a fresh run dir with the skill and the planted-bug repo.
setup() {
  local run="$BASE/$1"
  if [[ -e "$run" ]]; then mv "$run" "$run.old.$(date +%s)"; fi
  mkdir -p "$run/repo"
  cp -R "$REPO/skill" "$run/skill"
  cd "$run/repo"
  git init -q -b main
  printf 'module example.com/bank\n\ngo 1.26\n' > go.mod
  cat > bank.go <<'GO'
package bank

import "errors"

// ErrInsufficient is returned when an account cannot cover a withdrawal.
var ErrInsufficient = errors.New("insufficient funds")

// Account holds a balance in cents.
type Account struct {
	Balance int
}

// Withdraw takes amt from the account, or fails without changing it.
func Withdraw(a *Account, amt int) error {
	if a.Balance < amt {
		return ErrInsufficient
	}
	a.Balance -= amt
	return nil
}
GO
  git add go.mod bank.go
  git -c user.name=fixture -c user.email=fixture@example.com commit -qm "bank: accounts and withdraw"
  printf '\n// Transfer moves amt from one account to another.\nfunc Transfer(from, to *Account, amt int) error {\n\t_ = Withdraw(from, amt)\n\tto.Balance += amt\n\treturn nil\n}\n' >> bank.go
}

# launch <agent>: the command a pane runs.
launch() {
  local run="$BASE/$1"
  printf 'cd %q && unset SHUX SHUX_PANE_ID SHUX_SOCKET XDG_RUNTIME_DIR && ' "$run"
  case $1 in
    claude) printf 'exec claude --dangerously-skip-permissions --disable-slash-commands %q' "$TASK" ;;
    codex)  printf 'exec codex --dangerously-bypass-approvals-and-sandbox -C %q %q' "$run" "$TASK" ;;
    grok)   printf 'exec grok --always-approve --cwd %q %q' "$run" "$TASK" ;;
    agy)    printf 'exec agy --dangerously-skip-permissions -i %q' "$TASK" ;;
  esac
}

if [[ $# -gt 0 ]]; then
  # Restart one agent: kill its pane first (and check with ps that nothing it
  # started is still writing by absolute path), then give it a new split.
  for a in "$@"; do setup "$a"; done
  echo "run dirs reset: $*  — start each with: shux pane split -s $SESSION -- bash -lc \"\$(launch <agent>)\""
  exit 0
fi

for a in claude codex grok agy; do setup "$a"; done
P1=$(shux --format json session create "$SESSION" -d --cwd "$BASE" -- bash -lc "$(launch claude)" | jq -r .pane_id)
P2=$(shux --format json pane split -s "$SESSION" -p "$P1" -d vertical -- bash -lc "$(launch codex)" | jq -r '.pane.id // .id')
P3=$(shux --format json pane split -s "$SESSION" -p "$P1" -d horizontal -- bash -lc "$(launch grok)" | jq -r '.pane.id // .id')
P4=$(shux --format json pane split -s "$SESSION" -p "$P2" -d horizontal -- bash -lc "$(launch agy)" | jq -r '.pane.id // .id')
# A detached session has no client to size it: pin each pane readable.
for p in "$P1" "$P2" "$P3" "$P4"; do shux pane set-size -s "$SESSION" -p "$p" --cols 109 --rows 29 >/dev/null; done
printf 'claude=%s codex=%s grok=%s agy=%s\n' "$P1" "$P2" "$P3" "$P4"
echo "watch: XDG_RUNTIME_DIR=$XDG_RUNTIME_DIR shux session attach $SESSION"
echo "frame: shux window snapshot -s $SESSION -w 1 --cols 220 --rows 60 -o agents.png"
echo "done when each of $BASE/*/report.json exists"
