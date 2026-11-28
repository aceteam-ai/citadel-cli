#!/usr/bin/env bash
# Maintainer-only Developer ID signing and notarization of a verified CI draft.
set -euo pipefail

if [[ "$#" -lt 1 || "$#" -gt 3 ]]; then
  echo "Usage: scripts/notarize-draft.sh vX.Y.Z [--profile citadel-notary]" >&2
  exit 2
fi
tag="$1"
profile="citadel-notary"
if [[ "$#" -gt 1 ]]; then
  if [[ "$#" -ne 3 || "$2" != "--profile" ]]; then
    echo "Usage: scripts/notarize-draft.sh vX.Y.Z [--profile citadel-notary]" >&2
    exit 2
  fi
  profile="$3"
fi
script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
exec "$script_dir/release.sh" --sign-draft --notarize "$profile" "$tag"
