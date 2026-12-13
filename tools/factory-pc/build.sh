#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"
mkdir -p dist

GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" \
  -o dist/umi-factory-pc.exe ./cmd/umi-factory-pc

GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" \
  -o dist/factory-agent-linux-arm64 ./cmd/factory-agent

ls -lh dist/umi-factory-pc.exe dist/factory-agent-linux-arm64
sha256sum dist/umi-factory-pc.exe dist/factory-agent-linux-arm64
