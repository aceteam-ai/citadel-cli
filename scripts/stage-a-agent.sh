#!/bin/bash
# Per-user setup and launchd entry point for unattended Apple stage A.
set -euo pipefail
script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
exec /usr/bin/env python3 -I -B "$script_dir/stage_a_setup.py" "$@"
