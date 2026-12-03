#!/bin/sh
set -eu
root=$(cd "$(dirname "$0")/.." && pwd)
upstream_version=$(cat "$root/UPSTREAM_VERSION")
src=$(mktemp -d)
trap 'rm -rf "$src"' EXIT
git clone --quiet --depth=1 --branch "v$upstream_version" https://github.com/pingdotgg/t3code.git "$src"
test "$(git -C "$src" rev-parse HEAD)" = bc0f04da94f64b5e487c598761a43b4cf06b2ac9
(cd "$src" && pnpm --filter @t3tools/web... --filter t3... install --frozen-lockfile)
(cd "$src/apps/web" && APP_VERSION="$upstream_version" VITE_RELAY_OTLP_TRACES_URL='' VITE_RELAY_OTLP_TRACES_TOKEN='' VITE_RELAY_OTLP_TRACES_DATASET='' pnpm run build)
node "$root/scripts/build-workflow-sdk.mjs" "$src"
node "$root/scripts/preview-aria.mjs" "$src"
git -C "$src" diff --exit-code
(cd "$src/apps/web/dist" && zip -q -9 -X -r "$src/client.zip" . -x '*.map')
mv "$src/client.zip" "$root/internal/web/client.zip"
date +%s > "$root/internal/web/build-time"
