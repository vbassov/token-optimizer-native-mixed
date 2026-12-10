#!/usr/bin/env bash
# The digest of the Go sources, as `tokopt source-digest` computes it (hook.go,
# sourceDigest): SHA-256 over every *.go, go.mod and go.sum of native/toidx,
# sorted by name, then every file under dbassets/ that //go:embed embeds
# (names starting with . or _ are skipped at any depth), minus OS and editor
# junk (desktop.ini, Thumbs.db in any case, *~), sorted by path. Each file is its path, NUL, content, NUL; line ends are LF
# (CRLF becomes LF), except .woff2 fonts, which are hashed as they are.
# It lets a Linux job hash the sources without building a binary.
# Only built-ins run per Go file (there are hundreds); every source ends with a
# newline, which gofmt and the go tool guarantee.
set -euo pipefail
cd "$(dirname "$0")/toidx"
{
  printf '%s\n' *.go go.mod go.sum | LC_ALL=C sort | while IFS= read -r f; do
    mapfile -t lines < "$f"
    printf '%s\0' "$f"
    printf '%s\n' "${lines[@]%$'\r'}"
    printf '\0'
  done
  if [ -d dbassets ]; then
    find dbassets -mindepth 1 \( -name '.*' -o -name '_*' \) -prune -o \
      -type f ! -iname desktop.ini ! -iname thumbs.db ! -name '*~' -print | LC_ALL=C sort | while IFS= read -r f; do
      printf '%s\0' "$f"
      case "$f" in
        *.woff2) cat "$f" ;;
        *) sed -z 's/\r\n/\n/g' "$f" ;;
      esac
      printf '\0'
    done
  fi
} | sha256sum | cut -d' ' -f1
