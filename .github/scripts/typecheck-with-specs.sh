#!/usr/bin/env bash
# Usage: typecheck-with-specs.sh   (run from a TypeScript service root)
#
# Type-checks the service's tsconfig.json, which unlike tsconfig.build.json
# includes the tests. `tsc` also passes when an `include`/`exclude` edit drops
# them, so first require every spec file to be part of the program.
set -euo pipefail

# Only the root build output and installed packages are left out: a `dist`
# directory further down is source, and vitest runs the specs in it.
specs=$(find . \( -path ./dist -o -name node_modules \) -prune -o -type f -print |
  sed -nE 's#^\./(.*[.-](spec|test)\.[cm]?tsx?)$#\1#p' | LC_ALL=C sort)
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

# --noCheck false: tsconfig must not be able to turn the type check off.
pnpm exec tsc -p tsconfig.json --noEmit --noCheck false --incremental false
echo "OK: type check passed, including $(echo "$specs" | wc -l | tr -d ' ') spec files"
