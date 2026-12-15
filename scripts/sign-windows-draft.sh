#!/usr/bin/env bash
# Maintainer-only Authenticode signing of the Windows assets in a verified CI draft.
# Run from a clean checkout of fresh origin/release/<tag>; any other checkout is refused.
set -euo pipefail

usage() {
  echo "Usage: scripts/sign-windows-draft.sh vX.Y.Z --windows-only --endpoint URL --account NAME --profile NAME" >&2
  exit 2
}

if [[ "$#" -ne 8 ]] || [[ "${2:-}" != "--windows-only" ]]; then
  usage
fi
tag="$1"
shift 2
endpoint=""
account=""
profile=""
while [[ "$#" -gt 0 ]]; do
  case "$1" in
    --endpoint) [[ -z "$endpoint" ]] || usage; endpoint="$2" ;;
    --account) [[ -z "$account" ]] || usage; account="$2" ;;
    --profile) [[ -z "$profile" ]] || usage; profile="$2" ;;
    *) usage ;;
  esac
  shift 2
done
if [[ -z "$endpoint" || -z "$account" || -z "$profile" ]]; then
  usage
fi
script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
exec "$script_dir/release.sh" --windows-only "$tag" "$endpoint" "$account" "$profile"
