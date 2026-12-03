#!/bin/sh
set -eu
root=$(cd "$(dirname "$0")/.." && pwd)
upstream_version=$(cat "$root/UPSTREAM_VERSION")
src=$(mktemp -d)
trap 'rm -rf "$src"' EXIT
git clone --quiet --depth=1 --branch "v$upstream_version" https://github.com/pingdotgg/t3code.git "$src"
test "$(git -C "$src" rev-parse HEAD)" = bc0f04da94f64b5e487c598761a43b4cf06b2ac9
(cd "$src" && pnpm --filter @t3tools/web... --filter t3... install --frozen-lockfile)
node "$root/scripts/build-workflow-sdk.mjs" "$src"
node "$root/scripts/preview-aria.mjs" "$src"
git -C "$src" diff --exit-code
