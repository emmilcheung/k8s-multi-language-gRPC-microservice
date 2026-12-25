#!/usr/bin/env bash
# Regression test for typecheck-with-specs.sh. Run from a TypeScript service root
# with dependencies installed; the fixtures borrow that service's `tsc`.
set -euo pipefail

service=$(pwd -P)
check="$(cd "$(dirname "$0")" && pwd -P)/typecheck-with-specs.sh"
work=$(mktemp -d "$(pwd -P)/.typecheck-selftest.XXXXXX")
trap 'rm -rf "$work"' EXIT
failed=0

# fixture <name> [extra compilerOptions] [exclude]
fixture() {
  cd "$work" && rm -rf case && mkdir -p case/src && cd case
  echo '{}' > package.json
  ln -s "$service/node_modules" node_modules
  cat > tsconfig.json <<JSON
{ "compilerOptions": { "strict": true, "types": []${2:+, $2} }, "include": ["src"], "exclude": [${3:-}] }
JSON
  echo 'export const ok: number = 1;' > src/ok.spec.ts
  name=$1
}

# expect <pass|fail> [text the output must contain]
expect() {
  local outcome=pass out
  out=$(bash "$check" 2>&1) || outcome=fail
  if [ "$outcome" != "$1" ] || ! grep -qF -- "${2:-}" <<<"$out"; then
    echo "FAIL: $name: expected $1 ${2:-}, got $outcome:"
    echo "$out"
    failed=1
  fi
}

bad='export const broken: number = "x";'

fixture "clean project"
expect pass

fixture "type error in a spec"
echo "$bad" > src/bad.spec.ts
expect fail TS2322

fixture "noCheck in tsconfig" '"noCheck": true'
echo "$bad" > src/bad.spec.ts
expect fail TS2322

for spec in src/qa/dist/qa.spec.ts src/qa/qa.spec.mts src/qa/qa.test.ts src/qa/qa.e2e-spec.ts; do
  fixture "excluded $spec" '' '"src/qa"'
  mkdir -p "$(dirname "$spec")" && echo "$bad" > "$spec"
  expect fail "$spec"
done

fixture "build output is ignored"
mkdir dist && echo "$bad" > dist/old.spec.ts
expect pass

fixture "no spec files"
mv src/ok.spec.ts src/ok.ts
expect fail "no spec files"

[ "$failed" -eq 0 ] || exit 1
echo "OK: typecheck-with-specs.sh self-test passed"
