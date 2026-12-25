#!/usr/bin/env python3
"""Fail unless a fresh failsafe report shows the expected suite really executed tests.

Maven exits 0 when failsafe matches no tests or skips them all (for example a class-level
@Disabled still reports tests="N"), so the CI step cannot trust the exit code alone.

usage: check-failsafe-report.py REPORT.xml EXPECTED_SUITE_NAME MARKER_FILE
  MARKER_FILE is touched before Maven runs; a report not newer than it is stale.
"""
import os
import sys
import xml.etree.ElementTree as ET


def fail(message):
    print(f"::error::{message}")
    sys.exit(1)


def main():
    if len(sys.argv) != 4:
        fail("usage: check-failsafe-report.py REPORT.xml EXPECTED_SUITE_NAME MARKER_FILE")
    report, expected, marker = sys.argv[1:]

    if not os.path.isfile(report):
        fail(f"{expected} did not run: no failsafe report at {report}")
    if os.stat(report).st_mtime_ns <= os.stat(marker).st_mtime_ns:
        fail(f"stale failsafe report {report}: not written by this run")

    try:
        root = ET.parse(report).getroot()
    except ET.ParseError as e:
        fail(f"malformed failsafe report {report}: {e}")

    if root.tag != "testsuite":
        fail(f"unexpected root element <{root.tag}> in {report}")
    if root.get("name") != expected:
        fail(f"report belongs to suite {root.get('name')!r}, expected {expected!r}")

    cases = root.findall("testcase")
    skipped = [c for c in cases if c.find("skipped") is not None]
    broken = [c for c in cases if c.find("failure") is not None or c.find("error") is not None]
    executed = len(cases) - len(skipped)
    print(f"{expected}: executed {executed}, skipped {len(skipped)}, failed {len(broken)}")

    if broken:
        fail(f"{expected}: {len(broken)} test(s) failed")
    if executed < 1:
        fail(f"{expected} executed no tests ({len(skipped)} skipped)")


main()
