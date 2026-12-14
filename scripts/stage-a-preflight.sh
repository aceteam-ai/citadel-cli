#!/usr/bin/env bash
# Read-only local prerequisites for the maintainer's Apple stage A.
set -euo pipefail

if [[ "$#" -ne 0 && ( "$#" -ne 2 || "${1:-}" != "--profile" ) ]]; then
  echo 'Usage: scripts/stage-a-preflight.sh [--profile citadel-notary]' >&2
  exit 2
fi
script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
if [[ "$#" -eq 2 ]]; then
  exec python3 -I -B "$script_dir/release_draft.py" preflight --notary-profile "$2"
fi
exec python3 -I -B "$script_dir/release_draft.py" preflight
