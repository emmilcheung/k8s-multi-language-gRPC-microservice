#!/usr/bin/env bash
# Fails when libs/grpc-stubs/go is not exactly what `buf generate` produces from
# proto/ and buf.gen.yaml: a changed, missing or left-over stub. Generates into a
# temporary directory, so the working tree is not touched.
set -euo pipefail

cd "$(dirname "$0")/../.."
out="$(mktemp -d)"
trap 'rm -rf "$out"' EXIT

buf generate -o "$out"

# go.mod and go.sum are the only hand-written files in the stub module.
if ! diff -ru -x go.mod -x go.sum -x .DS_Store libs/grpc-stubs/go "$out/libs/grpc-stubs/go"; then
  echo "::error::Committed gRPC stubs do not match proto/. Run 'buf generate', delete stubs with no proto source, and commit the result."
  exit 1
fi
echo "gRPC stubs match proto/."
