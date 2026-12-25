#!/usr/bin/env bash
# Usage: scripts/check-tagged-tests-ran.sh <go test -v log>   (run from the service root)
#
# `go test` exits 0 when tests are skipped, or when a missing -tags flag leaves
# their files out of the build. This fails unless every test declared in an
# `integration`-tagged file passed in the log, and none of them skipped.
set -euo pipefail

log="${1:?usage: $0 <go test -v log>}"

files=$(grep -rlE '^//go:build integration$' --include='*_test.go' . || true)
if [ -z "$files" ]; then
  echo "FAIL: no test files carry the integration build tag"
  exit 1
fi

# shellcheck disable=SC2086 # one file per line, no spaces in Go file names
names=$(sed -nE 's/^func (Test[A-Za-z0-9_]*)\(.*\*testing\.T\).*/\1/p' $files)
if [ -z "$names" ]; then
  echo "FAIL: the integration-tagged files declare no tests"
  exit 1
fi

failed=0
count=0
for name in $names; do
  count=$((count + 1))
  if grep -qE -- "--- SKIP: ${name}(/| )" "$log"; then
    echo "FAIL: ${name} (or one of its subtests) was skipped"
    failed=1
  elif ! grep -qE -- "^--- PASS: ${name} " "$log"; then
    echo "FAIL: ${name} did not run and pass"
    failed=1
  fi
done

[ "$failed" -eq 0 ] || exit 1
echo "OK: all ${count} integration-tagged tests ran and passed"
