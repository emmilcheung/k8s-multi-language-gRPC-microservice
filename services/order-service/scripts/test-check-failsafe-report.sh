#!/usr/bin/env bash
# Regression checks for check-failsafe-report.py: each way the integration step could go
# green without really running OrderIntegrationTest must be rejected, and a normal report accepted.
set -uo pipefail
cd "$(dirname "$0")"

SUITE=com.ticketing.orders.integration.OrderIntegrationTest
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
marker="$work/marker"
touch "$marker"
sleep 1

suite() { # name, then testcase xml on stdin
  printf '<?xml version="1.0" encoding="UTF-8"?>\n<testsuite name="%s" tests="2">\n%s\n</testsuite>\n' "$1" "$(cat)"
}
ok_case='<testcase name="a" classname="X" time="0.1"/>'
skip_case='<testcase name="b" classname="X"><skipped message="disabled"/></testcase>'

failures=0
expect() { # description, expected exit (0|1), report path
  local out rc
  out=$(python3 check-failsafe-report.py "$3" "$SUITE" "$marker" 2>&1); rc=$?
  [ "$rc" -ne 0 ] && rc=1
  # A rejection must be a deliberate error message, not a crash of the checker.
  if [ "$2" -eq 1 ] && { [[ "$out" != *"::error::"* ]] || [[ "$out" == *Traceback* ]]; }; then rc=2; fi
  if [ "$rc" -ne "$2" ]; then
    echo "FAIL: $1 (exit $rc, wanted $2): $out"; failures=$((failures + 1))
  else
    echo "ok:   $1"
  fi
}

printf '%s\n%s' "$ok_case" "$ok_case" | suite $SUITE > "$work/pass.xml"
expect "normal run" 0 "$work/pass.xml"

printf '%s\n%s' "$ok_case" "$skip_case" | suite $SUITE > "$work/some-skipped.xml"
expect "some skipped, some executed" 0 "$work/some-skipped.xml"

printf '%s\n%s' "$skip_case" "$skip_case" | suite $SUITE > "$work/all-skipped.xml"
expect "all tests skipped (class-level @Disabled)" 1 "$work/all-skipped.xml"

printf '<?xml version="1.0"?>\n<testsuite name="%s" tests="21"' $SUITE > "$work/truncated.xml"
expect "truncated report" 1 "$work/truncated.xml"

printf '%s' "$ok_case" | suite com.ticketing.orders.Other > "$work/wrong-suite.xml"
expect "report of another suite" 1 "$work/wrong-suite.xml"

printf '' | suite $SUITE > "$work/zero.xml"
expect "zero test cases" 1 "$work/zero.xml"

printf '%s\n%s' "$ok_case" '<testcase name="f" classname="X"><failure message="boom"/></testcase>' | suite $SUITE > "$work/failure.xml"
expect "failing test" 1 "$work/failure.xml"

printf '%s\n%s' "$ok_case" '<testcase name="e" classname="X"><error message="boom"/></testcase>' | suite $SUITE > "$work/error.xml"
expect "erroring test" 1 "$work/error.xml"

echo 'not xml at all' > "$work/garbage.xml"
expect "not XML" 1 "$work/garbage.xml"

expect "missing report" 1 "$work/does-not-exist.xml"

cp "$work/pass.xml" "$work/stale.xml"
touch -t 200001010000 "$work/stale.xml"
expect "stale report from an earlier run" 1 "$work/stale.xml"

cp "$work/pass.xml" "$work/same-time.xml"
touch -r "$marker" "$work/same-time.xml"
expect "report with the same timestamp as the marker" 1 "$work/same-time.xml"

[ "$failures" -eq 0 ] || { echo "$failures check(s) failed"; exit 1; }
echo "all report checks behave"
