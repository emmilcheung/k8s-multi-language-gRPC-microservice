#!/usr/bin/env bash
# Regression test for run-integration-tests.sh, on throwaway modules.
set -euo pipefail

run="$(cd "$(dirname "$0")" && pwd -P)/run-integration-tests.sh"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
failed=0

# put <file> <build constraint line, or ''> <package> <test name> <body>
put() {
  mkdir -p "$(dirname "$1")"
  printf '%s\n\npackage %s\n\nimport "testing"\n\nfunc %s(t *testing.T) { %s }\n' \
    "$2" "$3" "$4" "$5" > "$1"
}

fixture() {
  name=$1
  cd "$work" && rm -rf case && mkdir case && cd case
  printf 'module fixture\n\ngo 1.25\n' > go.mod
  echo 'package fixture' > doc.go
  put test/a_test.go '//go:build integration' test_test TestTagged ''
}

# expect <pass|fail> [text the output must contain]
expect() {
  local outcome=pass out
  out=$(bash "$run" 2>&1) || outcome=fail
  if [ "$outcome" != "$1" ] || ! grep -qF -- "${2:-}" <<<"$out"; then
    echo "FAIL: $name: expected $1 ${2:-}, got $outcome:"
    echo "$out"
    failed=1
  fi
}

skip='t.Skip("no service")'

fixture "tagged test passes"
expect pass "all 1 integration-tagged tests"

fixture "tagged test in another directory passes"
put other/b_test.go '//go:build integration' other TestElsewhere ''
expect pass "all 2 integration-tagged tests"

fixture "tagged test skips"
put test/b_test.go '//go:build integration' test_test TestExtra "$skip"
expect fail "fixture/test TestExtra"

fixture "compound constraint"
put test/b_test.go '//go:build integration && !windows' test_test TestExtra "$skip"
expect fail "fixture/test TestExtra"

fixture "two spaces after go:build"
put test/b_test.go '//go:build  integration' test_test TestExtra "$skip"
expect fail "fixture/test TestExtra"

fixture "subtest skips"
put test/b_test.go '//go:build integration' test_test TestParent \
  't.Run("child", func(t *testing.T) { t.Skip() })'
expect fail "TestParent (or one of its subtests) was skipped"

fixture "tagged test in another directory"
put other/b_test.go '//go:build integration' other TestElsewhere "$skip"
expect fail "fixture/other TestElsewhere"

fixture "same name passes in another package"
put other/b_test.go '//go:build integration' other TestTagged "$skip"
expect fail "fixture/other TestTagged"

fixture "tagged test fails"
put test/b_test.go '//go:build integration' test_test TestBroken 't.Fatal("broken")'
expect fail "TestBroken did not run and pass"

fixture "test file excluded from the tagged build"
put other/b_test.go '//go:build integration && windows' other TestNever ''
expect fail "b_test.go"

fixture "files that are not meant for the integration build"
echo 'package test_test' > test/platform_windows_test.go
mkdir test/testdata && printf '//go:build integration\n\npackage data\n' > test/testdata/data_test.go
put test/race_test.go '//go:build race' test_test TestRace ''
put test/default_test.go '//go:build !integration' test_test TestDefault ''
expect pass "all 1 integration-tagged tests"

# Each flag would hide the skipping subtest if the runner let it through.
for flag in '-run=^TestParent$/one' '-skip=TestParent/two'; do
  fixture "GOFLAGS $flag"
  rm test/a_test.go
  put test/b_test.go '//go:build integration' test_test TestParent \
    't.Run("one", func(t *testing.T) {}); t.Run("two", func(t *testing.T) { t.Skip() })'
  GOFLAGS=$flag expect fail "was skipped"
  echo "GOFLAGS=$flag" > goenv
  GOFLAGS= GOENV=$PWD/goenv expect fail "was skipped"
done

fixture "compile error in a tagged test"
put test/b_test.go '//go:build integration' test_test TestBroken 'missing()'
expect fail "undefined: missing"

fixture "no tagged tests"
rm test/a_test.go
put test/a_test.go '' test_test TestPlain ''
expect fail "adds no tests"

[ "$failed" -eq 0 ] || exit 1
echo "OK: run-integration-tests.sh self-test passed"
