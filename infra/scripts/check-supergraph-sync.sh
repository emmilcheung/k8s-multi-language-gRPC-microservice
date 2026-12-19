#!/usr/bin/env bash
# Offline drift check: the supergraph packaged in the apollo-router chart must be
# byte-identical to the canonical, tracked services/apollo-router/supergraph.graphql
# (the chart remaps subgraph URLs at render time via subgraphUrlOverrides, so the
# file itself is never edited by hand). Refresh with:
#   cp services/apollo-router/supergraph.graphql infra/helm/charts/apollo-router/files/supergraph.graphql
set -euo pipefail
root="$(cd "$(dirname "$0")/../.." && pwd)"
canonical="$root/services/apollo-router/supergraph.graphql"
packaged="$root/infra/helm/charts/apollo-router/files/supergraph.graphql"
if ! cmp -s "$canonical" "$packaged"; then
  echo "DRIFT: $packaged differs from $canonical" >&2
  echo "Run: cp services/apollo-router/supergraph.graphql infra/helm/charts/apollo-router/files/supergraph.graphql" >&2
  exit 1
fi
echo "OK: packaged supergraph matches canonical"
