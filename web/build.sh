#!/bin/sh
set -eu

root=$(cd "$(dirname "$0")/.." && pwd)
version=$(cat "$root/UPSTREAM_VERSION")
revision=4a68c84103da3859d8b363a009216590b1b795ed
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
src=$tmp/t3code
git clone --quiet --depth=1 --branch "v$version" "${T3CODE_SOURCE:-https://github.com/pingdotgg/t3code.git}" "$src"
test "$(git -C "$src" rev-parse HEAD)" = "$revision"
git -C "$src" apply "$root/web/core.patch"
cp "$root"/web/preview/*.tsx "$src/apps/web/src/components/files/"
(cd "$src" && pnpm --filter @t3tools/web... install --frozen-lockfile)
(cd "$src/apps/web" && APP_VERSION=$(cat "$root/VERSION") pnpm exec vp build --config core.config.ts)
python3 "$root/web/pack.py" "$src/apps/web/dist"
