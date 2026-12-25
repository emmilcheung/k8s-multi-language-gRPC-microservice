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
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# A test file that stays out of the tagged build (`integration && windows`, a
# _windows_test.go name) would never run here. Compared with the files on disk,
# because `./...` silently drops a directory whose files are all excluded.
find "$(pwd -P)" -type f -name '*_test.go' | LC_ALL=C sort > "$work/on-disk"
go list -e -tags integration \
  -f '{{$d := .Dir}}{{range .TestGoFiles}}{{$d}}/{{.}}{{"\n"}}{{end}}{{range .XTestGoFiles}}{{$d}}/{{.}}{{"\n"}}{{end}}' \
  ./... | sed '/^$/d' | LC_ALL=C sort > "$work/selected"
left_out=$(LC_ALL=C comm -23 "$work/on-disk" "$work/selected")
if [ -n "$left_out" ]; then
  echo "FAIL: test files excluded from the integration build:"
  echo "$left_out"
  exit 1
fi

go test -json -list . ./... > "$work/default.json"
go test -json -list . -tags integration ./... > "$work/tagged.json"

go test -json -tags integration -count=1 -p 1 -parallel 1 -timeout 10m ./... |
  python3 "$scripts/check-integration-results.py" "$work/default.json" "$work/tagged.json"
