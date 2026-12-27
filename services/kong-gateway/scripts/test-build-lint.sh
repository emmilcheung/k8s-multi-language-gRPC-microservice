#!/usr/bin/env bash
# services/kong-gateway/scripts/test-build-lint.sh
#
# Negative tests for build.sh. Works on a temp copy of the gateway dir, so the
# real config is never touched.
#   1. OAuth-guard lint: a jwt route whose guard is the SECOND post-function
#      access entry must fail the build.
#   2. Queue secret: an armed gate outside local must refuse the committed dev
#      QUEUE_HMAC_SECRET (without printing it) and accept an injected one.
#   3. MCP routes: the /mcp and protected-resource routes carry no jwt
#      plugin, so the guard lint cannot see them; assert them here. Also the
#      second jwt_secret and the REST audience rule, and that a missing issuer
#      fails the build instead of rendering a gateway that rejects every OAuth token.
#
# Usage: ./scripts/test-build-lint.sh

set -euo pipefail

GATEWAY_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT
cp -R "${GATEWAY_DIR}/config" "${GATEWAY_DIR}/plugins" "${GATEWAY_DIR}/values" "${GATEWAY_DIR}/scripts" "${WORK}/"

# Swap the two access entries of the first scope-guarded route so the guard is second.
python3 - "${WORK}/config/kong.base.yml" <<'PYEOF'
import re, sys
p = sys.argv[1]
s = open(p).read()
pat = re.compile(r'(\n( *)- \|\n *\{\{SCOPE_CHECK_LUA:[^}]+\}\})(\n *- \|\n *\{\{JWT_SUB_LUA\}\})')
m = pat.search(s)
if not m:
    sys.exit('fixture setup failed: no scope-guard-then-jwt-sub route found')
s = s[:m.start()] + m.group(3) + m.group(1) + s[m.end():]
open(p, 'w').write(s)
PYEOF

# A throwaway placeholder is enough: the lint runs before the key is used.
export KONG_RSA_PUBLIC_KEY="lint-test-placeholder"
# Every env renders the MCP routes, so every build needs the OAuth issuer origin.
export KONG_OAUTH_ISSUER="https://ticketing.example.com"
if out="$("${WORK}/scripts/build.sh" local "${WORK}/out.yml" 2>&1)"; then
  echo "FAIL: build.sh accepted a route with the OAuth guard as the second entry" >&2
  exit 1
fi
if ! grep -q "FIRST entry" <<<"${out}"; then
  echo "FAIL: build.sh failed, but not with the guard-first lint error:" >&2
  echo "${out}" >&2
  exit 1
fi
echo "PASS: build.sh rejects a route whose OAuth guard is not the first entry"

# ── Queue secret: the committed dev default must not arm a non-local gate ────
# Restore the real template (the fixture above swapped route entries), arm the
# gate in the temp staging values, and use a runtime-generated secret so no
# secret literal lives in this script.
cp "${GATEWAY_DIR}/config/kong.base.yml" "${WORK}/config/kong.base.yml"
printf '\nQUEUE_GATE_ARMED: "true"\nQUEUE_EVENT_ID: "evt-1"\nQUEUE_TICKET_ID: "aaaaaaaa-0000-4000-8000-000000000001"\nQUEUE_PLAN_IDS: "none"\n' >> "${WORK}/values/staging.yml"
printf '\nQUEUE_GATE_ARMED: "true"\nQUEUE_EVENT_ID: "evt-1"\nQUEUE_TICKET_ID: "aaaaaaaa-0000-4000-8000-000000000001"\nQUEUE_PLAN_IDS: "none"\n' >> "${WORK}/values/local.yml"
DEFAULT_SECRET="$(sed -n 's/^QUEUE_HMAC_SECRET:[[:space:]]*"\(.*\)"[[:space:]]*$/\1/p' "${WORK}/values/_defaults.yml")"
if [[ -z "${DEFAULT_SECRET}" ]]; then
  echo "FAIL: fixture setup: could not read the QUEUE_HMAC_SECRET default" >&2
  exit 1
fi
INJECTED_SECRET="$(python3 -c 'import secrets; print(secrets.token_hex(24))')"
export KONG_RATE_LIMIT_REDIS_HOST="redis.example.internal"
unset QUEUE_HMAC_SECRET
# An armed gate needs the user-id signing key (checked below); generated, never a literal.
export KONG_SIGNING_KEY="$(python3 -c 'import secrets; print(secrets.token_hex(24))')"

# staging + armed + default secret -> fail, naming the variable, never the value
if out="$("${WORK}/scripts/build.sh" staging "${WORK}/out.yml" 2>&1)"; then
  echo "FAIL: build.sh accepted an armed staging gate with the committed dev secret" >&2
  exit 1
fi
if ! grep -q "committed dev default" <<<"${out}"; then
  echo "FAIL: build.sh failed, but not with the queue secret error:" >&2
  echo "${out}" >&2
  exit 1
fi
if grep -qF -e "${DEFAULT_SECRET}" <<<"${out}"; then
  echo "FAIL: build.sh output leaked the queue secret" >&2
  exit 1
fi
echo "PASS: build.sh refuses the committed dev queue secret on an armed staging gate"

# staging + armed + injected secret -> pass, and the injected value is rendered
if ! out="$(QUEUE_HMAC_SECRET="${INJECTED_SECRET}" "${WORK}/scripts/build.sh" staging "${WORK}/out.yml" 2>&1)"; then
  echo "FAIL: build.sh rejected an armed staging gate with an injected secret:" >&2
  echo "${out}" >&2
  exit 1
fi
if ! grep -qF -e "${INJECTED_SECRET}" "${WORK}/out.yml" || grep -qF -e "${DEFAULT_SECRET}" "${WORK}/out.yml"; then
  echo "FAIL: injected QUEUE_HMAC_SECRET did not override the values default" >&2
  exit 1
fi
echo "PASS: build.sh accepts an injected QUEUE_HMAC_SECRET on an armed staging gate"

# local + armed + default secret -> pass (dev default is fine for compose)
if ! out="$("${WORK}/scripts/build.sh" local "${WORK}/out.yml" 2>&1)"; then
  echo "FAIL: build.sh rejected an armed local gate with the dev secret:" >&2
  echo "${out}" >&2
  exit 1
fi
echo "PASS: build.sh allows the dev queue secret on an armed local gate"

# ── Armed gate placement ─────────────────────────────────────────────────────
# The gate compares the pass's Sub with the JWT sub, so on /graphql it must run
# in the post-function (after jwt), not the pre-function. The REST seat hold is a
# purchase write and is gated; releasing seats must work after a pass expires.
python3 - "${WORK}/out.yml" <<'PYEOF' || exit 1
import re, sys
text = open(sys.argv[1]).read()
routes = {}
for block in re.split(r'\n(?=      - name: )', text):
    m = re.match(r'\s*- name: (\S+)\n', block)
    if m:
        routes[m.group(1)] = block
GATE = 'waiting room: pass required'
def plugin(block, name):
    m = re.search(r'^( *)- name: ' + name + r'\n(.*?)(?=^\1- name: |\Z)', block, re.M | re.S)
    return m.group(2) if m else ''
checks = [
    ('graphql gate runs after jwt', GATE in plugin(routes.get('graphql', ''), 'post-function')),
    ('graphql gate is not in the pre-function', GATE not in plugin(routes.get('graphql', ''), 'pre-function')),
    ('graphql gate is in purchase mode', 'local mode = "graphql-purchase"' in routes.get('graphql', '')),
    ('REST seat hold is gated', GATE in routes.get('venue-seats-buyer-hold', '')),
    ('REST seat release is not gated', 'venue-seats-buyer-release' in routes and GATE not in routes['venue-seats-buyer-release']),
    ('REST order creation is gated', GATE in routes.get('orders-collection-write', '')),
    ('armed event id is rendered', '~= "evt-1" then' in text),
    # Buyers get their pass here; gating it would make the pass unobtainable.
    ('pass redeem route exists and is not gated', 'queue-redeem' in routes and GATE not in routes['queue-redeem']),
    ('pass redeem route signs the user id', 'X-User-Id-Sig' in routes.get('queue-redeem', '')),
]
bad = [label for label, ok in checks if not ok]
for label in bad:
    print('FAIL: armed render: ' + label, file=sys.stderr)
sys.exit(1 if bad else 0)
PYEOF
echo "PASS: armed gate sits after jwt on /graphql and covers REST hold and order creation, not release"

# armed without an event id -> fail: the gate would refuse every buyer's pass
sed -i.bak '/^QUEUE_EVENT_ID:/d' "${WORK}/values/local.yml" && rm -f "${WORK}/values/local.yml.bak"
if out="$("${WORK}/scripts/build.sh" local "${WORK}/out.yml" 2>&1)"; then
  echo "FAIL: build.sh accepted an armed gate with no QUEUE_EVENT_ID" >&2
  exit 1
fi
if ! grep -q "QUEUE_EVENT_ID is empty" <<<"${out}"; then
  echo "FAIL: build.sh failed, but not with the event id error:" >&2
  echo "${out}" >&2
  exit 1
fi
printf '\nQUEUE_EVENT_ID: "evt-1\\"; x"\n' >> "${WORK}/values/local.yml"
if "${WORK}/scripts/build.sh" local "${WORK}/out.yml" >/dev/null 2>&1; then
  echo "FAIL: build.sh accepted a QUEUE_EVENT_ID that breaks out of the Lua string" >&2
  exit 1
fi
sed -i.bak '/^QUEUE_EVENT_ID:/d' "${WORK}/values/local.yml" && rm -f "${WORK}/values/local.yml.bak"
echo "PASS: build.sh refuses an armed gate without a plain QUEUE_EVENT_ID"

# armed without saying what is queued -> fail: the queued event would be open
printf '\nQUEUE_EVENT_ID: "evt-1"\n' >> "${WORK}/values/local.yml"
for bad in 'QUEUE_TICKET_ID: ""' 'QUEUE_TICKET_ID: "t-1"' 'QUEUE_PLAN_IDS: ""' 'QUEUE_PLAN_IDS: "p-1"'; do
  cp "${WORK}/values/local.yml" "${WORK}/local.keep"
  printf '%s\n' "${bad}" >> "${WORK}/values/local.yml"
  if out="$("${WORK}/scripts/build.sh" local "${WORK}/out.yml" 2>&1)"; then
    echo "FAIL: build.sh accepted an armed gate with ${bad}" >&2
    exit 1
  fi
  if ! grep -q "${bad%%:*} is" <<<"${out}"; then
    echo "FAIL: build.sh failed, but not with the ${bad%%:*} error:" >&2
    echo "${out}" >&2
    exit 1
  fi
  cp "${WORK}/local.keep" "${WORK}/values/local.yml"
done
sed -i.bak '/^QUEUE_EVENT_ID:/d' "${WORK}/values/local.yml" && rm -f "${WORK}/values/local.yml.bak"
echo "PASS: build.sh refuses an armed gate that does not say what is queued"

# armed without the user-id signing key -> fail: queue-service would refuse every redeem
printf '\nQUEUE_EVENT_ID: "evt-1"\n' >> "${WORK}/values/local.yml"
if out="$(KONG_SIGNING_KEY="" "${WORK}/scripts/build.sh" local "${WORK}/out.yml" 2>&1)"; then
  echo "FAIL: build.sh accepted an armed gate with no KONG_SIGNING_KEY" >&2
  exit 1
fi
if ! grep -q "KONG_SIGNING_KEY is empty" <<<"${out}"; then
  echo "FAIL: build.sh failed, but not with the signing key error:" >&2
  echo "${out}" >&2
  exit 1
fi
sed -i.bak '/^QUEUE_EVENT_ID:/d' "${WORK}/values/local.yml" && rm -f "${WORK}/values/local.yml.bak"
echo "PASS: build.sh refuses an armed gate without KONG_SIGNING_KEY"

# ── Gated GraphQL fields exist ───────────────────────────────────────────────
# The gate matches purchase mutations by name. If one is renamed in a subgraph,
# the gate would silently stop covering it, so every name must still be a field
# of the composed supergraph's Mutation type.
python3 - "${GATEWAY_DIR}/plugins/queue-gate.lua" "${GATEWAY_DIR}/../apollo-router/supergraph.graphql" <<'PYEOF' || exit 1
import re, sys
lua, sdl = open(sys.argv[1]).read(), open(sys.argv[2]).read()
m = re.search(r'GATED_FIELDS = \{([^}]*)\}', lua)
names = re.findall(r'"([A-Za-z_][A-Za-z0-9_]*)"', m.group(1)) if m else []
mut = re.search(r'^type Mutation\b[^{]*\{(.*?)^\}', sdl, re.M | re.S)
fields = set(re.findall(r'^\s+([A-Za-z_][A-Za-z0-9_]*)\s*[(:]', mut.group(1), re.M)) if mut else set()
missing = [n for n in names if n not in fields]
if not names or not fields or missing:
    print(f'FAIL: queue gate fields not in the supergraph Mutation type: {missing or "(could not parse)"}', file=sys.stderr)
    sys.exit(1)
PYEOF
echo "PASS: every queue-gated GraphQL field is a supergraph mutation"

# ── Unsafe secrets are rejected whatever the source, armed or not ────────────
# Values are built at runtime and never echoed; only the output is checked for a leak.
expect_unsafe_rejected() {  # <label> <secret> <marker-substring-to-check-for-leak>
  local label="$1" secret="$2" leak="$3"
  if out="$(QUEUE_HMAC_SECRET="${secret}" "${WORK}/scripts/build.sh" staging "${WORK}/out.yml" 2>&1)"; then
    echo "FAIL: build.sh accepted a QUEUE_HMAC_SECRET containing ${label}" >&2
    exit 1
  fi
  if ! grep -q "cannot be embedded safely" <<<"${out}" || ! grep -q "QUEUE_HMAC_SECRET" <<<"${out}"; then
    echo "FAIL: ${label}: build.sh failed, but not with the embeddable-secret error" >&2
    exit 1
  fi
  if grep -qF -e "${leak}" <<<"${out}"; then
    echo "FAIL: ${label}: build.sh output leaked the secret" >&2
    exit 1
  fi
  echo "PASS: build.sh rejects a QUEUE_HMAC_SECRET containing ${label}"
}
RAND="$(python3 -c 'import secrets; print(secrets.token_hex(12))')"
NL=$'\n'
# Disarmed staging on purpose: the check must not depend on the gate being armed.
sed -i.bak '/^QUEUE_GATE_ARMED:/d' "${WORK}/values/staging.yml" && rm -f "${WORK}/values/staging.yml.bak"
expect_unsafe_rejected 'a double quote' "${RAND}\"; error(\"x\") --" "${RAND}"
expect_unsafe_rejected 'a backslash' "${RAND}\\n${RAND}" "${RAND}"
expect_unsafe_rejected 'a newline' "${RAND}${NL}${RAND}" "${RAND}"
expect_unsafe_rejected 'a placeholder brace pair' "${RAND}{{${RAND}" "${RAND}"

# disarmed staging + committed default -> builds (nothing to forge without the gate)
if ! out="$("${WORK}/scripts/build.sh" staging "${WORK}/out.yml" 2>&1)"; then
  echo "FAIL: build.sh rejected disarmed staging with the default secret:" >&2
  echo "${out}" >&2
  exit 1
fi
echo "PASS: build.sh builds disarmed staging with the default queue secret"

# An empty env var must not clobber a values-file secret
printf '\nQUEUE_HMAC_SECRET: "%s"\n' "${INJECTED_SECRET}" >> "${WORK}/values/staging.yml"
if ! out="$(QUEUE_HMAC_SECRET="" "${WORK}/scripts/build.sh" staging "${WORK}/out.yml" 2>&1)"; then
  echo "FAIL: build.sh failed with an empty env secret and a values-file secret:" >&2
  echo "${out}" >&2
  exit 1
fi
if ! grep -qF -e "${INJECTED_SECRET}" "${WORK}/out.yml" || grep -qF -e "${DEFAULT_SECRET}" "${WORK}/out.yml"; then
  echo "FAIL: an empty QUEUE_HMAC_SECRET env var clobbered the values-file secret" >&2
  exit 1
fi
echo "PASS: an empty QUEUE_HMAC_SECRET env var does not clobber a values-file secret"

# MCP routes, second jwt_secret, REST audience rule ──────────────────
# These routes have no jwt plugin, so the guard lint above ignores them by
# construction. Without these checks a refactor could silently put a jwt plugin
# (and its guard obligations) on /mcp, or drop the X-User-* clearing that stops
# a client spoofing identity to mcp-service.
unset QUEUE_HMAC_SECRET
sed -i.bak '/^QUEUE_GATE_ARMED:/d' "${WORK}/values/local.yml" && rm -f "${WORK}/values/local.yml.bak"
ISSUER="https://ticketing.example.com"
export KONG_OAUTH_ISSUER="${ISSUER}"
if ! out="$("${WORK}/scripts/build.sh" local "${WORK}/mcp.yml" 2>&1)"; then
  echo "FAIL: build.sh rejected local with an OAuth issuer:" >&2
  echo "${out}" >&2
  exit 1
fi

# route_block <rendered-file> <route-name>: print that route's YAML block
route_block() {
  python3 - "$1" "$2" <<'PYEOF'
import re, sys
text = open(sys.argv[1]).read()
for block in re.split(r'\n(?=      - name: )', text):
    if block.lstrip().startswith('- name: ' + sys.argv[2] + '\n'):
        print(block)
        break
PYEOF
}

MCP_BLOCK="$(route_block "${WORK}/mcp.yml" mcp)"
if [[ -z "${MCP_BLOCK}" ]]; then
  echo "FAIL: no 'mcp' route rendered" >&2
  exit 1
fi
if grep -q -- '- name: jwt$' <<<"${MCP_BLOCK}"; then
  echo "FAIL: the /mcp route has a jwt plugin; mcp-service verifies its own audience-bound token" >&2
  exit 1
fi
# The identity headers must be whole list items of the request-transformer's
# remove.headers on this route. A substring match is not enough: "X-User-Id" is
# a prefix of "X-User-Id-Sig", and a comment could mention any of them.
RT_BLOCK="$(python3 - <<'PYEOF' "${MCP_BLOCK}"
import re, sys
block = sys.argv[1]
m = re.search(r'^( *)- name: request-transformer\n(.*?)(?=^\1- name: |\Z)', block, re.M | re.S)
if m:
    print('\n'.join(l for l in m.group(2).split('\n') if not l.lstrip().startswith('#')))
PYEOF
)"
if [[ -z "${RT_BLOCK}" ]]; then
  echo "FAIL: the /mcp route has no request-transformer plugin" >&2
  exit 1
fi
for h in X-User-Id X-User-Roles X-User-Roles-Sig X-User-Id-Sig; do
  if ! grep -qE -- "^ +- ${h}\$" <<<"${RT_BLOCK}"; then
    echo "FAIL: the /mcp request-transformer does not remove inbound ${h}" >&2
    exit 1
  fi
done
if ! grep -q 'limit_by: ip' <<<"${MCP_BLOCK}"; then
  echo "FAIL: the /mcp route is not rate-limited by IP" >&2
  exit 1
fi
echo "PASS: /mcp has no jwt plugin, clears X-User-* and is IP rate-limited"

PRM_BLOCK="$(route_block "${WORK}/mcp.yml" mcp-protected-resource-metadata)"
if [[ -z "${PRM_BLOCK}" ]] || grep -q -- '- name: jwt$' <<<"${PRM_BLOCK}" \
   || ! grep -q 'oauth-protected-resource' <<<"${PRM_BLOCK}"; then
  echo "FAIL: protected-resource metadata route missing, or has a jwt plugin" >&2
  exit 1
fi
echo "PASS: protected-resource metadata is a public route without a jwt plugin"

# Second jwt_secret: same RSA key, keyed on the issuer so tokens whose iss is the
# OAuth issuer verify. Without it every exchanged/MCP token would be 401 once
# auth-service flips OAUTH_ISSUER_ENABLED.
if ! grep -q -- "- key: ${ISSUER}\$" "${WORK}/mcp.yml" \
   || [[ "$(grep -c 'rsa_public_key:' "${WORK}/mcp.yml")" != "2" ]]; then
  echo "FAIL: expected a second RS256 jwt_secret keyed on the OAuth issuer" >&2
  exit 1
fi
echo "PASS: a second jwt_secret keyed on the OAuth issuer is rendered"

# REST audience rule: the scope guard must name the API audience derived from the issuer.
if [[ "$(grep -c "${ISSUER}/api\"" "${WORK}/mcp.yml")" -lt 1 ]]; then
  echo "FAIL: the REST audience (${ISSUER}/api) is not rendered into the scope guard" >&2
  exit 1
fi
if grep -q 'API_AUDIENCE_PLACEHOLDER' "${WORK}/mcp.yml"; then
  echo "FAIL: an audience placeholder was left unresolved" >&2
  exit 1
fi
echo "PASS: the scope guard embeds the API audience derived from the OAuth issuer"

# Guard counts unchanged by the new routes (they carry no jwt plugin).
SCOPE_N="$(grep -c '{{SCOPE_CHECK_LUA:' "${GATEWAY_DIR}/config/kong.base.yml")"
DENY_N="$(grep -c '{{OAUTH_DENY_LUA}}' "${GATEWAY_DIR}/config/kong.base.yml")"
if [[ "${SCOPE_N}" != "11" || "${DENY_N}" != "20" ]]; then
  echo "FAIL: guard counts changed (scope=${SCOPE_N} deny=${DENY_N}, expected 11/20); a new jwt route needs a deliberate guard" >&2
  exit 1
fi
echo "PASS: guard counts are SCOPE 11 / DENY 20"

# The platform role route refuses OAuth tokens (guard first) and still sets the
# identity headers; it is POST-only.
ROLES_BLOCK="$(route_block "${WORK}/mcp.yml" auth-admin-roles)"
if [[ -z "${ROLES_BLOCK}" ]] || ! grep -q -- '- name: jwt$' <<<"${ROLES_BLOCK}" \
   || ! grep -q 'methods: \[POST\]' <<<"${ROLES_BLOCK}" \
   || ! grep -q 'This route is not available to OAuth clients' <<<"${ROLES_BLOCK}" \
   || ! grep -q 'X-User-Id' <<<"${ROLES_BLOCK}"; then
  echo "FAIL: auth-admin-roles must be a POST jwt route with the OAuth deny guard and identity headers" >&2
  exit 1
fi
echo "PASS: the platform role route is JWT-protected and refuses OAuth tokens"

# The issuer is a build input: missing or malformed must fail loud, never fall
# back to a hard-coded origin. dev/staging/prod have no values-file default.
for e in dev staging prod; do
  if out="$(env -u KONG_OAUTH_ISSUER "${WORK}/scripts/build.sh" "${e}" "${WORK}/x.yml" 2>&1)"; then
    echo "FAIL: ${e} rendered the MCP routes without KONG_OAUTH_ISSUER" >&2
    exit 1
  fi
  if ! grep -q 'KONG_OAUTH_ISSUER' <<<"${out}"; then
    echo "FAIL: ${e}: build failed, but not naming KONG_OAUTH_ISSUER:" >&2
    echo "${out}" >&2
    exit 1
  fi
done
echo "PASS: dev/staging/prod refuse to render without KONG_OAUTH_ISSUER"

# A trailing newline must not slip past the origin check: it would render a raw
# newline inside the Lua string literal for the audience.
for bad in "https://ticketing.example.com/api" "ticketing.example.com" "https://ticketing.example.com?x=1" \
           $'https://ticketing.example.com\n' $'https://ticketing.example.com\nx'; do
  if out="$(KONG_OAUTH_ISSUER="${bad}" "${WORK}/scripts/build.sh" prod "${WORK}/x.yml" 2>&1)"; then
    echo "FAIL: prod accepted a non-origin issuer" >&2
    exit 1
  fi
  if ! grep -q 'KONG_OAUTH_ISSUER' <<<"${out}"; then
    echo "FAIL: non-origin issuer rejected, but not naming KONG_OAUTH_ISSUER" >&2
    exit 1
  fi
done
if KONG_OAUTH_ISSUER="http://ticketing.example.com" "${WORK}/scripts/build.sh" prod "${WORK}/x.yml" >/dev/null 2>&1; then
  echo "FAIL: prod accepted a plain-http issuer (auth-service refuses it in production)" >&2
  exit 1
fi
echo "PASS: a non-origin or non-https (outside local/minikube) issuer is rejected"

# local keeps working with no env input (compose passes none): dev origin from the values file.
if ! out="$(env -u KONG_OAUTH_ISSUER "${WORK}/scripts/build.sh" local "${WORK}/x.yml" 2>&1)" \
   || ! grep -q -- '- key: http://localhost:8000$' "${WORK}/x.yml"; then
  echo "FAIL: local did not fall back to the dev origin http://localhost:8000" >&2
  echo "${out}" >&2
  exit 1
fi
echo "PASS: local falls back to the dev origin from its values file"
