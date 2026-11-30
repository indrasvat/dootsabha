#!/usr/bin/env bash
# Shared review mode (`review --diff`) for the mock providers. Sourced, not run.
#
# review_answer <provider> <prompt> sets ANSWER (the structured output the CLI
# would return) and REVIEW_PROSE (1 when the answer is prose instead). Called
# directly, never in $(...), so MOCK_P_FAIL can exit the mock itself.
# Per-provider knobs (P = CODEX, CLAUDE, AGY, GROK):
#
#   MOCK_P_REVIEW=<json>   the answer (default: no findings); @PWD@ in it becomes the mock's directory
#   MOCK_P_PROSE=1         answer in prose instead; the repair call too, unless
#   MOCK_P_REPAIR_OK=1     ...this is set, which makes the repair return MOCK_P_REVIEW
#   MOCK_P_WRITE=<path>    write that file in the cwd first (a reviewer that edits)
#   MOCK_P_RUN=<command>   run that shell command first (a reviewer that runs git, say)
#   MOCK_P_FAIL=1          exit 1 with no answer
#   MOCK_REVIEW_LOG=<dir>  record each call's prompt and argv as <dir>/<provider>.N.{prompt,argv},
#                          and where it ran as <provider>.N.cwd: its directory, then that checkout's HEAD
#
# MOCK_ARGV must hold the mock's original argv.
# shellcheck disable=SC2034  # ANSWER and REVIEW_PROSE are read by the sourcing mock

review_answer() {
  local p=$1 prompt=$2 up
  up=$(printf '%s' "$p" | tr '[:lower:]' '[:upper:]')
  local review="MOCK_${up}_REVIEW" prose="MOCK_${up}_PROSE" repair="MOCK_${up}_REPAIR_OK"
  local write="MOCK_${up}_WRITE" fail="MOCK_${up}_FAIL"
  if [[ -n "${MOCK_REVIEW_LOG:-}" ]]; then
    mkdir -p "$MOCK_REVIEW_LOG"
    local n=1
    while [[ -e "$MOCK_REVIEW_LOG/$p.$n.prompt" ]]; do n=$((n + 1)); done
    printf '%s' "$prompt" > "$MOCK_REVIEW_LOG/$p.$n.prompt"
    printf '%s\n' "${MOCK_ARGV[@]}" > "$MOCK_REVIEW_LOG/$p.$n.argv"
    { pwd -P; git rev-parse HEAD 2>/dev/null || true; } > "$MOCK_REVIEW_LOG/$p.$n.cwd"
  fi
  if [[ -n "${!write:-}" ]]; then printf 'written by a reviewer\n' > "${!write}"; fi
  local run="MOCK_${up}_RUN"
  if [[ -n "${!run:-}" ]]; then bash -c "${!run}"; fi
  if [[ -n "${!fail:-}" ]]; then echo "mock $p: forced failure" >&2; exit 1; fi
  REVIEW_PROSE=""
  if [[ -n "${!prose:-}" ]]; then
    if [[ -z "${!repair:-}" || "$prompt" != *"did not match the required JSON schema"* ]]; then
      REVIEW_PROSE=1
      ANSWER='Looks fine to me, ship it.'
      return
    fi
  fi
  local default="{\"findings\":[],\"prior\":[],\"notes\":\"mock $p: nothing found\"}"
  ANSWER=${!review:-$default}
  ANSWER=${ANSWER//@PWD@/$(pwd -P)} # a finding's absolute path in the checkout it reads
}

json_str() { python3 -c 'import json,sys; sys.stdout.write(json.dumps(sys.stdin.read()))'; }
