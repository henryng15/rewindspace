#!/usr/bin/env bash
# Builds and tests each package of the main module on this machine and prints
# a Markdown table with the first errors of the failures (spike S8, question 12).
set -uo pipefail
log="$(mktemp -d)"
echo "## main module on $(uname -sm), $(go version | awk '{print $3}')"
echo
echo "| package | CGO_ENABLED=0 build | vet (builds the tests) | go test |"
echo "|---|---|---|---|"
for p in $(GOFLAGS=-e go list ./... 2>/dev/null); do
  n="${p#github.com/henryng15/rewindspace/}"
  f="$log/$(echo "$n" | tr / _)"
  b=ok; v=ok; t=ok
  CGO_ENABLED=0 go build "$p" >"$f.build" 2>&1 || b=FAIL
  go vet "$p" >"$f.vet" 2>&1 || v=FAIL
  go test -timeout 5m "$p" >"$f.test" 2>&1 || t=FAIL
  echo "| $n | $b | $v | $t |"
done
echo
for f in "$log"/*; do
  grep -qE '^(FAIL|--- FAIL|panic:|#)|FAIL' "$f" || continue
  echo "### $(basename "$f")"
  echo '```'
  # Compile errors, failed tests and their first messages.
  grep -E -A2 '^(#|--- FAIL|panic:|FAIL)|^\S+\.go:[0-9]+:[0-9]+:|^vet:' "$f" | sed "s|$HOME|\$HOME|g" | head -60
  echo '```'
done
