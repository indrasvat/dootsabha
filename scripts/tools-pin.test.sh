#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."

tmp=$(mktemp -d)
tmp=$(cd "$tmp" && pwd -P)
trap 'rm -rf "$tmp"' EXIT
export TOOL_PIN_LOG="$tmp/tools.log"
: >"$TOOL_PIN_LOG"
mkdir -p "$tmp/path" "$tmp/project" "$tmp/pinned"
cp "${1:-.}/Makefile" "${1:-.}/go.mod" "$tmp/project/"
export EXPECTED_GO PIN_TEST_TOOLS PIN_TEST_STUBS
EXPECTED_GO="go$(awk '/^go /{print $2}' "$tmp/project/go.mod")"
PIN_TEST_TOOLS="$tmp/project/.local/bin/$EXPECTED_GO"
PIN_TEST_STUBS="$tmp/pinned"

for tool in golangci-lint gofumpt lefthook; do
  # shellcheck disable=SC2016 # variables expand when the stub runs
  printf '#!/bin/sh\nprintf "PATH: %%s\\n" "${0##*/}" >>"$TOOL_PIN_LOG"\nexit 97\n' >"$tmp/path/$tool"
  # shellcheck disable=SC2016 # variables expand when the stub runs
  printf '#!/bin/sh\ntest "$GOTOOLCHAIN" = "$EXPECTED_GO" || exit 98\nprintf "pinned: %%s %%s\\n" "${0##*/}" "$*" >>"$TOOL_PIN_LOG"\n' >"$PIN_TEST_STUBS/$tool"
  chmod +x "$PIN_TEST_STUBS/$tool" "$tmp/path/$tool"
done
cat >"$tmp/path/go" <<'SH'
#!/bin/sh
set -eu
test "$GOTOOLCHAIN" = "$EXPECTED_GO"
if [ "$1" = install ]; then
  package=${2%@*}
  test "$GOBIN" = "$PIN_TEST_TOOLS/${2##*@}"
  mkdir -p "$GOBIN"
  cp "$PIN_TEST_STUBS/${package##*/}" "$GOBIN/"
fi
SH
chmod +x "$tmp/path/go"

status=0
env -u MAKEFLAGS -u MFLAGS -u GIT_DIR -u GIT_WORK_TREE -u GIT_COMMON_DIR -u GIT_INDEX_FILE -u GIT_PREFIX \
  GIT_CEILING_DIRECTORIES="$tmp" PATH="$tmp/path:$PATH" GOTOOLCHAIN=local \
  make -C "$tmp/project" lint lint-fix fmt fmt-check hooks || status=$?
if grep '^PATH:' "$TOOL_PIN_LOG"; then
  printf 'A check tool ran from PATH.\n' >&2
  exit 1
fi
test "$status" -eq 0
for call in 'golangci-lint run' 'golangci-lint run --fix' 'gofumpt -w' 'gofumpt -l' 'lefthook install'; do
  if ! grep -F "pinned: $call" "$TOOL_PIN_LOG" >/dev/null; then
    printf 'Missing pinned invocation: %s\n' "$call" >&2
    exit 1
  fi
done
printf 'Tool provenance OK (%s)\n' "$EXPECTED_GO"
