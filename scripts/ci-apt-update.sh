#!/usr/bin/env bash
# Refresh runner APT indexes for CI. Plain `apt-get update` exits 0 when every
# mirror fetch fails, leaving empty lists that only surface later as
# "Unable to locate package". Fail on any fetch error and retry with backoff.
set -euo pipefail

attempts="${PORTO_CI_APT_ATTEMPTS:-5}"
for ((attempt = 1; ; attempt++)); do
  if sudo apt-get update -qq --error-on=any; then
    exit 0
  fi
  if ((attempt >= attempts)); then
    echo "::error title=APT update failed::Runner APT indexes could not be refreshed after $attempts attempts." >&2
    exit 1
  fi
  delay=$((attempt * 15))
  echo "::warning title=APT update retry::Runner APT index refresh failed (attempt $attempt/$attempts); retrying in ${delay}s." >&2
  sleep "$delay"
done
