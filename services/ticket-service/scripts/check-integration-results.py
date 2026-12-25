#!/usr/bin/env python3
"""Prints `go test -json` output from stdin and checks the tag-only tests passed.

Usage: check-integration-results.py <default -list json> <tagged -list json>
"""
import json
import re
import sys

# Benchmarks are listed too, but do not run without -bench.
TEST_NAME = re.compile(r"(Test|Fuzz|Example)\w*$")


def listed(path):
    tests = set()
    with open(path) as f:
        for line in f:
            event = json.loads(line)
            name = event.get("Output", "").strip()
            if event.get("Action") == "output" and TEST_NAME.match(name):
                tests.add((event["Package"], name))
    return tests


expected = listed(sys.argv[2]) - listed(sys.argv[1])
passed, skipped, failed = set(), set(), False
for line in sys.stdin:
    try:
        event = json.loads(line)
    except ValueError:
        print(line, end="", flush=True)
        continue
    print(event.get("Output", ""), end="", flush=True)
    action = event.get("Action")
    failed = failed or action in ("fail", "build-fail")
    if "Test" not in event:
        continue
    test = (event["Package"], event["Test"].split("/")[0])
    if action == "skip":
        skipped.add(test)
    elif action == "pass" and event["Test"] == test[1]:
        passed.add(test)

if not expected:
    sys.exit("FAIL: the integration tag adds no tests")
problems = [f"FAIL: {pkg} {name} (or one of its subtests) was skipped"
            for pkg, name in sorted(expected & skipped)]
problems += [f"FAIL: {pkg} {name} did not run and pass"
             for pkg, name in sorted(expected - passed - skipped)]
if failed:
    problems.append("FAIL: go test reported a failure")
if problems:
    sys.exit("\n".join(problems))
print(f"OK: all {len(expected)} integration-tagged tests ran and passed")
