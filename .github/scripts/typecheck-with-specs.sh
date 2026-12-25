#!/usr/bin/env bash
# Usage: typecheck-with-specs.sh   (run from a TypeScript service root)
#
# Type-checks the service's tsconfig.json, which unlike tsconfig.build.json
# includes the tests. `tsc` also passes when an `include`/`exclude` edit drops
# them, so first require every spec file to be part of the program.
set -euo pipefail

specs=$(find . \( -name node_modules -o -name dist \) -prune -o \
  -type f \( -name '*.spec.ts' -o -name '*.test.ts' \) -print | sed 's|^\./||' | LC_ALL=C sort)
if [ -z "$specs" ]; then
  echo "FAIL: no spec files found under $PWD"
  exit 1
fi

# Captured first so that a tsc configuration error fails here with its message.
if ! listed=$(pnpm exec tsc -p tsconfig.json --listFilesOnly); then
  echo "$listed"
  exit 1
fi
program=$(echo "$listed" | sed "s|^$(pwd -P)/||" | LC_ALL=C sort)

missing=$(LC_ALL=C comm -23 <(echo "$specs") <(echo "$program"))
if [ -n "$missing" ]; then
  echo "FAIL: spec files outside the type-checked program:"
  echo "$missing"
  exit 1
fi

pnpm exec tsc -p tsconfig.json --noEmit --incremental false
echo "OK: type check passed, including $(echo "$specs" | wc -l | tr -d ' ') spec files"
