#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

mkdir -p dist internal/certs

echo "[1/3] Refreshing embedded Mozilla CA certificates from golang:1.24-alpine..."
docker run --rm golang:1.24-alpine cat /etc/ssl/certs/ca-certificates.crt > internal/certs/ca-certificates.crt

echo "[2/3] Running go mod tidy & unit tests inside Docker..."
docker run --rm \
  -v "$ROOT_DIR:/src" \
  -w /src \
  -e CGO_ENABLED=0 \
  golang:1.24-alpine \
  sh -c "go mod tidy && go test -v ./..."

echo "[3/3] Cross-compiling static aarch64 binary -> dist/xiaoya-ai..."
docker run --rm \
  -v "$ROOT_DIR:/src" \
  -w /src \
  -e CGO_ENABLED=0 \
  -e GOOS=linux \
  -e GOARCH=arm64 \
  golang:1.24-alpine \
  go build -trimpath -ldflags="-s -w" -o dist/xiaoya-ai ./cmd/xiaoya-ai

file dist/xiaoya-ai
ls -lh dist/xiaoya-ai
