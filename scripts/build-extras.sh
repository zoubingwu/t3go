#!/bin/sh
set -eu
root=$(cd "$(dirname "$0")/.." && pwd)
upstream_version=$(cat "$root/UPSTREAM_VERSION")
src=$(mktemp -d)
trap 'rm -rf "$src"' EXIT
git clone --quiet --depth=1 --branch "v$upstream_version" https://github.com/pingdotgg/t3code.git "$src"
test "$(git -C "$src" rev-parse HEAD)" = 64fe9a63cd58b36bf61ef950796c1a2f7fcfcbff
(cd "$src" && pnpm --filter @t3tools/web... --filter t3... install --frozen-lockfile)
node "$root/scripts/build-workflow-sdk.mjs" "$src"
node "$root/scripts/preview-aria.mjs" "$src"
git -C "$src" diff --exit-code
