#!/usr/bin/env bash
# Maintainer-only Developer ID signing and notarization of a verified CI draft.
# Run from a clean checkout of fresh origin/release/<tag>; any other checkout is refused.
set -euo pipefail

if [[ "$#" -ne 2 && "$#" -ne 4 ]] || [[ "${2:-}" != "--apple-only" ]]; then
  echo "Usage: scripts/notarize-draft.sh vX.Y.Z --apple-only [--profile citadel-notary]" >&2
  exit 2
fi
tag="$1"
profile="citadel-notary"
if [[ "$#" -gt 2 ]]; then
  if [[ "$3" != "--profile" ]]; then
    echo "Usage: scripts/notarize-draft.sh vX.Y.Z --apple-only [--profile citadel-notary]" >&2
    exit 2
  fi
  profile="$4"
fi
script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
exec "$script_dir/release.sh" --apple-only "$tag" "$profile"
