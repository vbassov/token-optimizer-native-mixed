#!/usr/bin/env bash
# The digest of the Go sources, as `tokopt source-digest` computes it (internal/platform/hook.go,
# sourceDigestInputs and SourceDigest), of the module dir given as $1 (default:
# the directory of this script, tokopt/). SHA-256 over two groups, each sorted
# by path in byte order:
#   code    every *.go at any depth, plus go.mod and go.sum, and default.pgo
#           (the PGO profile go build reads) when the root has one, hashed as is;
#   assets  every file under a directory named dbassets (what //go:embed
#           dbassets embeds), minus OS and editor junk (desktop.ini, Thumbs.db
#           in any case, *~).
# The walk skips names starting with . or _ at any depth, and outside dbassets
# also directories named testdata and subdirectories holding their own go.mod
# (nested modules such as pricerefresh). Each file is its path (relative, with
# /), NUL, content, NUL; line ends are LF (CRLF becomes LF), except .woff2
# fonts, which are hashed as they are. On a flat module this is the rule the
# script had before subdirectories existed.
# It lets a Linux job hash the sources without building a binary.
# Only built-ins run per Go file (there are hundreds); every source ends with a
# newline, which gofmt and the go tool guarantee.
set -euo pipefail
cd "${1:-$(dirname "$0")}"
export LC_ALL=C

code_files() {
  find . -mindepth 1 \( -name '.*' -o -name '_*' \) -prune -o \
    -type d \( -name testdata -o -name dbassets -o -exec test -e '{}/go.mod' \; \) -prune -o \
    -type f -name '*.go' -printf '%P\n'
  printf '%s\n' go.mod go.sum
  if [ -f default.pgo ]; then printf '%s\n' default.pgo; fi
}

asset_files() {
  find . -mindepth 1 \( -name '.*' -o -name '_*' \) -prune -o \
    -type d \( -name testdata -o -exec test -e '{}/go.mod' \; \) -prune -o \
    -type d -name dbassets -printf '%P\n' -prune |
    while IFS= read -r d; do
      find "$d" -mindepth 1 \( -name '.*' -o -name '_*' \) -prune -o \
        -type f ! -iname desktop.ini ! -iname thumbs.db ! -name '*~' -print
    done
}

{
  code_files | sort | while IFS= read -r f; do
    printf '%s\0' "$f"
    if [ "$f" = default.pgo ]; then
      cat "$f"
    else
      mapfile -t lines < "$f"
      printf '%s\n' "${lines[@]%$'\r'}"
    fi
    printf '\0'
  done
  asset_files | sort | while IFS= read -r f; do
    printf '%s\0' "$f"
    case "$f" in
      *.woff2) cat "$f" ;;
      *) sed -z 's/\r\n/\n/g' "$f" ;;
    esac
    printf '\0'
  done
} | sha256sum | cut -d' ' -f1
