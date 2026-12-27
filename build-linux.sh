#!/usr/bin/env bash
# Build the static Linux binary (can be run on any machine with Go installed).
set -euo pipefail
cd "$(dirname "$0")/go"
echo "Building static binary for linux/amd64 ..."
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
  go build -trimpath -ldflags="-s -w" -o ../chatbot-linux-amd64 .
echo "Built: $(dirname "$0")/chatbot-linux-amd64"
file ../chatbot-linux-amd64 2>/dev/null || true
