#!/usr/bin/env bash
# The digest of the Go sources, as `toidx source-digest` computes it (hook.go,
# sourceDigest): SHA-256 over every *.go, go.mod and go.sum of native/toidx,
# sorted by name, each as name, NUL, content with LF line ends, NUL.
# It lets a Linux job hash the sources without building a binary.
# Only built-ins run per file (there are hundreds); every source ends with a
# newline, which gofmt and the go tool guarantee.
set -euo pipefail
cd "$(dirname "$0")/toidx"
printf '%s\n' *.go go.mod go.sum | LC_ALL=C sort | while IFS= read -r f; do
  mapfile -t lines < "$f"
  printf '%s\0' "$f"
  printf '%s\n' "${lines[@]%$'\r'}"
  printf '\0'
done | sha256sum | cut -d' ' -f1
