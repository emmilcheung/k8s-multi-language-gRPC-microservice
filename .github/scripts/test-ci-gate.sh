#!/usr/bin/env bash
# Regression test for the `ci` summary gate and the changed-paths filter.
set -euo pipefail
cd "$(dirname "$0")/../.."

python3 - <<'PY'
import json, os, subprocess, sys, yaml

failures = []
def check(ok, message):
    if not ok:
        failures.append(message)

def gate(needs):
    env = dict(os.environ, NEEDS_JSON=json.dumps(needs))
    return subprocess.run([sys.executable, ".github/scripts/ci-gate.py"], env=env,
                          capture_output=True).returncode

def needs(result, skip_ci):
    return {"changes": {"result": "success", "outputs": {"skip-ci": skip_ci}},
            "auth": {"result": result}}

for skip_ci in ("true", "false"):
    for result, passes in (("success", True), ("skipped", True),
                           ("failure", False), ("cancelled", False)):
        check((gate(needs(result, skip_ci)) == 0) == passes,
              f"gate: a {result} job with skip-ci={skip_ci} should {'pass' if passes else 'fail'}")
check(gate({}) != 0, "gate: an empty needs context should fail")

with open(".github/workflows/ci.yml") as f:
    jobs = yaml.safe_load(f)["jobs"]

ci = jobs["ci"]
check(ci.get("if") == "always()", "ci job must run with `if: always()`")
check(set(ci["needs"]) == set(jobs) - {"ci", "ci-expected"},
      f"ci job does not need: {sorted(set(jobs) - set(ci['needs']) - {'ci', 'ci-expected'})}")
steps = [s for s in ci["steps"] if "run" in s]
check(len(steps) == 1 and steps[0]["run"].strip() == "python3 .github/scripts/ci-gate.py"
      and steps[0].get("env", {}).get("NEEDS_JSON") == "${{ toJSON(needs) }}"
      and not {"if", "continue-on-error"} & set(steps[0]),
      "ci job must do nothing but run ci-gate.py on toJSON(needs), unconditionally")
check(jobs["ci-expected"].get("if") == "always()" and jobs["ci-expected"]["needs"] == ["ci"],
      "ci-expected must always run and follow ci")

# A path that selects a job must also count as CI-relevant.
step = next(s for s in jobs["changes"]["steps"] if s.get("id") == "filter")
filters = yaml.safe_load(step["with"]["filters"])
required = filters.pop("ci-required")

def covered(pattern):
    return any(pattern == r or (r.endswith("/**") and pattern.startswith(r[:-2]))
               for r in required)

for name, patterns in filters.items():
    for pattern in patterns:
        check(covered(pattern), f"filter `{name}`: {pattern} is missing from ci-required")

if failures:
    print("\n".join("FAIL: " + f for f in failures))
    sys.exit(1)
print("OK: gate and path filter checks passed")
PY
