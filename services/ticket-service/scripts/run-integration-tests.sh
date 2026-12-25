#!/usr/bin/env bash
# Runs every package's tests with -tags integration and fails unless each test
# that the tag adds to the build ran and passed. Run from a Go module root.
#
# `go test` exits 0 when a test skips or when no test is selected, so the expected
# tests are listed by Go itself and matched against its results by package and name.
set -euo pipefail

scripts=$(cd "$(dirname "$0")" && pwd -P)
# Go reports directories as it finds them in $PWD; resolve symlinks to match `find`.
cd "$(pwd -P)"
# Flags such as -run, -skip or -short from GOFLAGS (or `go env -w`) would drop
# subtests unnoticed. A non-empty value replaces both; this one is the default.
export GOFLAGS=-mod=readonly
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# A test file that asks for the tag but is not built with it (`integration &&
# windows`) would never run. Every file whose build line names `integration`
# without `!` must be selected. Directories that Go ignores are skipped.
find "$(pwd -P)" \( -name testdata -o -name vendor -o -name '_*' -o -name '.*' \) -prune -o \
  -name '*_test.go' -exec grep -qE \
  '^[[:space:]]*//(go:build| *\+build)[[:space:]](.*[^![:alnum:]_.])?integration([^[:alnum:]_.]|$)' {} \; \
  -print | LC_ALL=C sort > "$work/tagged-files"
go list -e -tags integration \
  -f '{{$d := .Dir}}{{range .TestGoFiles}}{{$d}}/{{.}}{{"\n"}}{{end}}{{range .XTestGoFiles}}{{$d}}/{{.}}{{"\n"}}{{end}}' \
  ./... | sed '/^$/d' | LC_ALL=C sort > "$work/selected"
left_out=$(LC_ALL=C comm -23 "$work/tagged-files" "$work/selected")
if [ -n "$left_out" ]; then
  echo "FAIL: test files tagged integration but excluded from the build:"
  echo "$left_out"
  exit 1
fi

# The JSON holds any compile errors, so print it when listing fails.
go test -json -list . ./... > "$work/default.json" || { cat "$work/default.json"; exit 1; }
go test -json -list . -tags integration ./... > "$work/tagged.json" || { cat "$work/tagged.json"; exit 1; }

go test -json -tags integration -count=1 -p 1 -parallel 1 -timeout 10m ./... |
  python3 "$scripts/check-integration-results.py" "$work/default.json" "$work/tagged.json"
