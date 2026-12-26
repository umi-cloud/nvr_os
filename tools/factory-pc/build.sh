#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"
mkdir -p dist
rm -f dist/factory-agent

VERSION="$(tr -d '[:space:]' < VERSION)"
COMMIT="$(git rev-parse --short HEAD 2>/dev/null || echo unknown)"
BUILD_TIME="$(date '+%Y-%m-%d %H:%M:%S')"
PKG="factory-pc/internal/buildinfo"
VER_FLAGS="-X '${PKG}.Version=${VERSION}' -X '${PKG}.Commit=${COMMIT}' -X '${PKG}.BuildTime=${BUILD_TIME}'"

# 同步 Windows PE 资源中的图标与版本号（FileVersion / ProductVersion）
go generate ./cmd/factory-pc

GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath \
  -ldflags="-s -w -H=windowsgui ${VER_FLAGS}" \
  -o dist/factory-pc.exe ./cmd/factory-pc

GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath \
  -ldflags="-s -w ${VER_FLAGS}" \
  -o dist/factory-ctl ./cmd/factory-ctl

echo "Built factory-pc v${VERSION} (${COMMIT}, ${BUILD_TIME})"
ls -lh dist/factory-pc.exe dist/factory-ctl
sha256sum dist/factory-pc.exe dist/factory-ctl
