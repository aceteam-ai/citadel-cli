#!/usr/bin/env bash
# Moved to scripts/unlimited-ocr-smoke.sh (citadel-cli#2840). This forwarder
# keeps the old path working; it is not materialized onto nodes (only the
# Dockerfile in this directory is embedded).
set -euo pipefail
exec "$(cd "$(dirname "$0")/../../.." && pwd)/scripts/unlimited-ocr-smoke.sh" "$@"
