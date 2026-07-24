#!/usr/bin/env bash
set -euo pipefail

repo_dir=$(cd "$(dirname "$0")/../.." && pwd)
go_bin=${GO_BIN:-/home/wille/robot/toolchains/go1.25.12/bin/go}
output_dir="$repo_dir/build"
output="$output_dir/picoclaw-p1f-linux-armv7"

mkdir -p "$output_dir"
cd "$repo_dir"

deps=$(CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 \
  "$go_bin" list -tags p1f_minimal -deps ./cmd/picoclaw-p1f)
for forbidden in \
  github.com/larksuite/oapi-sdk-go/v3 \
  modernc.org/sqlite \
  github.com/sipeed/picoclaw/pkg/gateway \
  github.com/sipeed/picoclaw/pkg/providers \
  github.com/sipeed/picoclaw/pkg/channels \
  github.com/spf13/cobra
do
  if printf '%s\n' "$deps" | grep -Fqx "$forbidden"; then
    echo "forbidden dependency in P1F minimal build: $forbidden" >&2
    exit 1
  fi
done

CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 \
  "$go_bin" build -buildvcs=false -tags p1f_minimal -trimpath \
  -ldflags='-s -w -buildid=' \
  -o "$output" ./cmd/picoclaw-p1f

size=$(stat -c %s "$output")
gzip_size=$(gzip -9 -c "$output" | wc -c)
limit=$((10 * 1024 * 1024))
file "$output"
sha256sum "$output"
printf 'size_bytes=%s\n' "$size"
printf 'gzip_size_bytes=%s\n' "$gzip_size"

if (( size > limit )); then
  echo "P1F minimal binary exceeds 10 MiB" >&2
  exit 1
fi
