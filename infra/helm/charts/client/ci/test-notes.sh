#!/usr/bin/env bash
# Checks that the health checks printed in NOTES.txt match the probes in values.
# `helm template` skips NOTES.txt, and `helm install --dry-run` needs a cluster
# on Helm 3, so this renders the notes text as a ConfigMap in a copy of the chart.
set -euo pipefail

chart="$(cd "$(dirname "$0")/.." && pwd)"
failures=0

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
cp -R "$chart" "$work/client"
{
  echo '{{- define "notes-under-test" -}}'
  cat "$chart/templates/NOTES.txt"
  echo '{{- end }}'
  echo 'apiVersion: v1'
  echo 'kind: ConfigMap'
  echo 'data:'
  echo '  notes: |'
  echo '{{ include "notes-under-test" . | indent 4 }}'
} >"$work/client/templates/notes-under-test.yaml"

# check <case> <expected lines under "Health checks:"> [helm args...]
check() {
  local name="$1" expected="$2" output actual
  shift 2
  if ! output="$(helm template notes-test "$work/client" \
    --show-only templates/notes-under-test.yaml "$@" 2>&1)"; then
    printf 'FAIL: %s: chart did not render\n%s\n' "$name" "$output"
    failures=$((failures + 1))
    return
  fi
  if ! grep -q '^    Health checks:' <<<"$output"; then
    printf 'FAIL: %s: no "Health checks:" section in the notes\n' "$name"
    failures=$((failures + 1))
    return
  fi
  actual="$(sed -n '/^    Health checks:/,$p' <<<"$output" | sed '1d;s/^    //;/^ *$/d')"
  if [ "$actual" != "$expected" ]; then
    printf 'FAIL: %s\n--- expected\n%s\n--- actual\n%s\n' "$name" "$expected" "$actual"
    failures=$((failures + 1))
    return
  fi
  echo "OK: $name"
}

live='  Liveness:  GET /api/health'
ready='  Readiness: GET /api/health'
startup='  Startup:   GET /api/health'
nl=$'\n'

check 'default values' "$live$nl$ready$nl$startup"

check 'overridden paths' \
  "  Liveness:  GET /live${nl}  Readiness: GET /ready${nl}  Startup:   GET /start" \
  --set livenessProbe.httpGet.path=/live \
  --set readinessProbe.httpGet.path=/ready \
  --set startupProbe.httpGet.path=/start

# Kubernetes probes "/" when httpGet has no path.
check 'httpGet without a path' "  Liveness:  GET /$nl$ready$nl$startup" \
  --set livenessProbe.httpGet.path=null

check 'liveness removed' "$ready$nl$startup" --set livenessProbe=null
check 'readiness removed' "$live$nl$startup" --set readinessProbe=null
check 'startup removed' "$live$nl$ready" --set startupProbe=null
check 'startup disabled with false' "$live$nl$ready" --set startupProbe=false
check 'all probes removed' '' \
  --set livenessProbe=null --set readinessProbe=null --set startupProbe=null

check 'liveness uses exec' "$ready$nl$startup" \
  --set livenessProbe.httpGet=null --set 'livenessProbe.exec.command={true}'
check 'readiness uses tcpSocket' "$live$nl$startup" \
  --set readinessProbe.httpGet=null --set readinessProbe.tcpSocket.port=4000
check 'startup uses grpc' "$live$nl$ready" \
  --set startupProbe.httpGet=null --set startupProbe.grpc.port=4000

if [ "$failures" -ne 0 ]; then
  echo "$failures case(s) failed"
  exit 1
fi
