#!/usr/bin/env bash
# Extract a zip archive, optionally limited to named members. Hosted Windows
# images do not always ship unzip in Git Bash, so fall back to bsdtar, which
# Windows provides as System32\tar.exe and which rejects absolute and parent
# paths by default.
set -euo pipefail

if [ "$#" -lt 2 ]; then
  echo "usage: extract-zip.sh <archive.zip> <directory> [member...]" >&2
  exit 2
fi

archive="$1"
directory="$2"
shift 2

if [ ! -f "$archive" ]; then
  echo "Zip archive not found: $archive" >&2
  exit 1
fi
mkdir -p "$directory"

if command -v unzip >/dev/null 2>&1; then
  exec unzip -q "$archive" "$@" -d "$directory"
fi

bsdtar=""
if command -v bsdtar >/dev/null 2>&1; then
  bsdtar="bsdtar"
elif [ -n "${SYSTEMROOT:-}" ]; then
  windows_tar="$(cygpath -u "$SYSTEMROOT" 2>/dev/null || printf '%s' "$SYSTEMROOT")/System32/tar.exe"
  if [ -x "$windows_tar" ]; then bsdtar="$windows_tar"; fi
elif tar --version 2>/dev/null | grep -q bsdtar; then
  bsdtar="tar"
fi

if [ -z "$bsdtar" ]; then
  echo "Cannot extract $archive: install unzip or bsdtar." >&2
  exit 127
fi
exec "$bsdtar" -xf "$archive" -C "$directory" "$@"
