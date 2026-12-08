#!/usr/bin/env bash
# Reached from hooks/hooks.json only when native/bin/tokopt.exe is missing (a
# fresh install or a new plugin version). Starts hooks/tokopt-bootstrap.ps1 in
# the background, at most once per ten minutes, and exits.
#
#   bash tokopt-launch.sh <plugin root>
#
# HOOK-SAFETY: always exit 0. A non-zero hook can block the user's tool call.
# stdin, stdout and stderr stay untouched: the host reads them.
set +e

root=${1:-}
[ -n "$root" ] || exit 0
case "${OSTYPE:-}" in
    msys*|cygwin*) ;;
    *) exit 0 ;;
esac
script="$root/hooks/tokopt-bootstrap.ps1"
[ -r "$script" ] || exit 0

# The fixed system path, never a PATH lookup.
system_root=${SYSTEMROOT:-${SystemRoot:-}}
[ -n "$system_root" ] || exit 0
shell="$system_root/System32/WindowsPowerShell/v1.0/powershell.exe"
[ -x "$shell" ] || exit 0

marker="$root/native/bin/.bootstrap-attempt"
mkdir -p "$root/native/bin" 2>/dev/null || exit 0
printf -v now '%(%s)T' -1
last=0
[ -r "$marker" ] && read -r last < "$marker" 2>/dev/null
case "$last" in ''|*[!0-9]*) last=0 ;; esac
[ $((now - last)) -ge 600 ] || exit 0
printf '%s\n' "$now" > "$marker" 2>/dev/null || exit 0

win_root=$(cygpath -w "$root" 2>/dev/null) || win_root=$root
"$shell" -NoProfile -NonInteractive -ExecutionPolicy Bypass -WindowStyle Hidden \
    -File "$win_root\\hooks\\tokopt-bootstrap.ps1" -Root "$win_root" </dev/null >/dev/null 2>&1 &
exit 0
