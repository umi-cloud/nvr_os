#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"
mkdir -p dist

GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -H=windowsgui" \
  -o dist/factory-pc.exe ./cmd/factory-pc

GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" \
  -o dist/factory-agent ./cmd/factory-agent

ls -lh dist/factory-pc.exe dist/factory-agent
sha256sum dist/factory-pc.exe dist/factory-agent
