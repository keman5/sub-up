#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"
out=${1:?usage: bash build.sh OUTPUT_DIR}
mkdir -p "$out"
version=$(date -u +%Y%m%d%H%M%S)-$(git rev-parse --short HEAD)
go clean -cache
go test -race ./...
for app in hostwatch responseguard canaryprobe; do
  CGO_ENABLED=0 GOOS=linux GOARCH="${ARCH:-amd64}" go build -trimpath \
    -ldflags="-s -w -X local/security/internal/events.Version=$version" \
    -o "$out/$app" "./cmd/$app"
done
printf 'Built %s in %s\n' "$version" "$out"
