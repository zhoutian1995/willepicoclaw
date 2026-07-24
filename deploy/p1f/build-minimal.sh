#!/usr/bin/env bash
set -euo pipefail

repo_dir=$(cd "$(dirname "$0")/../.." && pwd)
go_bin=${GO_BIN:-/home/wille/robot/toolchains/go1.25.12/bin/go}
output_dir="$repo_dir/build"
output="$output_dir/picoclaw-p1f-linux-armv7"

mkdir -p "$output_dir"
cd "$repo_dir"

CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 \
  "$go_bin" build -tags p1f_minimal -trimpath \
  -ldflags='-s -w -buildid=' \
  -o "$output" ./cmd/picoclaw-p1f

size=$(stat -c %s "$output")
limit=$((10 * 1024 * 1024))
file "$output"
sha256sum "$output"
printf 'size_bytes=%s\n' "$size"

if (( size > limit )); then
  echo "P1F minimal binary exceeds 10 MiB" >&2
  exit 1
fi
