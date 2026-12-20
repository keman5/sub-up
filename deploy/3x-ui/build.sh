#!/usr/bin/env bash
set -euo pipefail
root=$(cd "$(dirname "$0")" && pwd)
task=${XUI_TASK_DIR:-/tmp/3x-ui-update-20261130}
export GOTOOLCHAIN=go1.27.4 GOMAXPROCS=4
export GOCACHE="$task/cache/go"
mkdir -p "$task/out" "$task/tools" "$GOCACHE"
cd "$task/source"
version=$(tr -d '\r\n' < internal/config/version)
[[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]
case ${1:-all} in
  deps)
    go clean -cache
    cd frontend
    npx --yes --package=node@26 --package=npm@11 --call 'npm ci --ignore-scripts --no-audit --no-fund'
    ;;
  frontend)
    cd frontend
    npx --yes --package=node@26 --package=npm@11 --call '
      set -eu
      npm run gen
      cp public/openapi.json ../docs/public/openapi.json
      npm run typecheck
      npm run lint
      ./node_modules/.bin/vitest run --project unit --project components
      npm run build
    '
    ;;
  assets|backend)
    zig="$task/tools/zig-aarch64-macos-0.15.2/zig"
    if [[ ! -x $zig ]]; then
      curl -fL --retry 3 --connect-timeout 15 https://ziglang.org/download/0.15.2/zig-aarch64-macos-0.15.2.tar.xz -o "$task/tools/zig.tar.xz"
      printf '%s  %s\n' 3cc2bab367e185cdfb27501c4b30b1b0653c28d9f73df8dc91488e66ece5fa6b "$task/tools/zig.tar.xz" | shasum -a 256 -c -
      tar -xf "$task/tools/zig.tar.xz" -C "$task/tools"
    fi
    if [[ ${1:-all} == assets ]]; then
      curl -fL --retry 3 --connect-timeout 15 https://github.com/XTLS/Xray-core/releases/download/v26.11.9/Xray-linux-64.zip -o "$task/out/xray.zip"
      printf '%s  %s\n' b651f7e1d9966ee2c1b1ee1bf8b52c72771824d3065dce96bbc8bcc19ed95f82 "$task/out/xray.zip" | shasum -a 256 -c -
      unzip -p "$task/out/xray.zip" xray > "$task/out/xray-linux-amd64"
      chmod 755 "$task/out/xray-linux-amd64"
      exit 0
    fi
    CGO_ENABLED=1 go test -p 4 -tags netgo,osusergo ./... -count=1
    CGO_ENABLED=1 GOOS=linux GOARCH=amd64 CC="$zig cc -target x86_64-linux-musl" \
      go build -p 4 -tags netgo,osusergo -trimpath \
      -ldflags "-s -w -X github.com/mhsanaei/3x-ui/v3/internal/config.version=$version -linkmode external -extldflags -static" \
      -o "$task/out/x-ui" .
    printf '%s\n' "$version" > "$task/out/version.txt"
    file "$task/out/x-ui"
    shasum -a 256 "$task/out/x-ui" > "$task/out/SHA256SUMS"
    gzip -c "$task/out/x-ui" > "$task/out/x-ui.gz"
    go clean -cache
    ;;
  preflight)
    cp "$task/private/source.db" "$task/private/migrated.db"
    CGO_ENABLED=1 go run ./.upgrade-preflight "$task/private/migrated.db" "$task/private/xray-config.json"
    ;;
  records)
    # Preserve the historical, root-only source and verification records on the new VPS.
    ssh 51tokens 'tar -C /opt -czf - 3x-ui-customizations' | \
      ssh tyvi 'set -e; sudo -n tar --no-same-owner -xzf - -C /opt; sudo -n chmod 700 /opt/3x-ui-customizations'
    ;;
  all)
    bash "$root/build.sh" deps
    bash "$root/build.sh" assets
    bash "$root/build.sh" frontend
    bash "$root/build.sh" backend
    bash "$root/build.sh" preflight
    ;;
  *) echo 'Usage: build.sh deps|assets|frontend|backend|preflight|records|all' >&2; exit 2 ;;
esac
