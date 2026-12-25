#!/usr/bin/env python3
"""Summary gate for the `ci` job: reads the `needs` context from NEEDS_JSON.

A failed or cancelled job always fails the gate. Skipped jobs are fine, which is
also how a docs-only change passes, so there is no separate shortcut for it.
"""
import json
import os
import sys

needs = json.loads(os.environ["NEEDS_JSON"])
if not needs:
    sys.exit("FAIL: the gate received no jobs")

failed = sorted(f"{name} ({job['result']})" for name, job in needs.items()
                if job["result"] not in ("success", "skipped"))
if failed:
    sys.exit("Failed or cancelled jobs: " + ", ".join(failed))
print("All jobs passed or were skipped.")
