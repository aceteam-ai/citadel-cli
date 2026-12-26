#!/usr/bin/env bash
# Scripted canary of a draft release's linux binary on one test node.
#
#   scripts/release-canary.sh vX.Y.Z <ssh-target> [--status-port N] [--wait S]
#   scripts/release-canary.sh --rollback <ssh-target>
#
# Needs gh (signed in, to read the draft) and ssh with key login. The target
# needs systemd, curl, sha256sum and ss; a system unit also needs root or
# passwordless sudo. Paste the PASS/FAIL lines into the release bump PR.
set -euo pipefail
script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
exec python3 -I -B "$script_dir/release_canary.py" "$@"
