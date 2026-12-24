#!/usr/bin/env bash
# Fixture tests for the pure checks in smoke-enroll.sh (citadel-cli#1359).
# Run: bash scripts/test-smoke-enroll.sh
set -uo pipefail
dir=$(cd "$(dirname "$0")" && pwd)
SMOKE_ENROLL_SOURCE_ONLY=1
# shellcheck source=smoke-enroll.sh
. "$dir/smoke-enroll.sh"
# The sourced script turns on errexit; these tests expect failing commands.
set +e

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
fails=0

# t NAME EXPECTED_EXIT CMD...
t() {
  local name=$1 want=$2
  shift 2
  "$@" >/dev/null 2>&1
  local got=$?
  if [ "$got" -ne "$want" ]; then echo "FAIL: $name (want $want got $got)"; fails=$((fails + 1)); else echo "ok:   $name"; fi
}
# teq NAME WANT GOT
teq() {
  if [ "$2" != "$3" ]; then echo "FAIL: $1 (want '$2' got '$3')"; fails=$((fails + 1)); else echo "ok:   $1"; fi
}
fx() { printf '%s\n' "$2" >"$tmp/$1"; echo "$tmp/$1"; }

clean_init=$(fx clean.log "Connecting to AceTeam Network...
✅ Device linked
Worker service started")
# The warning v2.199.0 printed when the link step ran after the disconnect.
v2199=$(fx v2199.log $'Connecting...\n\x1b[33m⚠️  Device link could not be completed: no registered node\x1b[0m\nWorker service started')
unverified=$(fx unverified.log "⚠️  Device link is unverified on this older server (category=refused, HTTP 409); continuing")
fatal=$(fx fatal.log "Error: device link failed (category=refused, HTTP 403); enrollment is incomplete")

t "link: clean log passes" 0 check_link_log "$clean_init"
t "link: v2.199.0 warning fails" 1 check_link_log "$v2199"
t "link: unverified warning fails" 1 check_link_log "$unverified"
t "link: fatal refusal fails" 1 check_link_log "$fatal"

t "init: success 0 passes" 0 check_init_exit success 0
t "init: exit-code fails" 1 check_init_exit exit-code 1
t "init: success nonzero fails" 1 check_init_exit success 2

t "unit: active, no restarts" 0 check_unit active 0 60
t "unit: crash loop fails" 1 check_unit active 4 60
t "unit: activating fails" 1 check_unit activating 0 60
t "unit: failed fails" 1 check_unit failed 0 60

j_ok=$(fx j_ok.log "citadel[12]: worker started
citadel[12]: heartbeat published")
j_ro=$(fx j_ro.log "citadel[12]: open /usr/local/etc/citadel/state.json: Read-only file system")
t "journal: clean passes" 0 check_journal "$j_ok"
t "journal: read-only fails" 1 check_journal "$j_ro"

s_ok=$(fx s_ok.log $'Worker\n  \x1b[1mStatus:\x1b[0m\t\x1b[32mrunning\x1b[0m (PID 812, v9.9.9)\n  Backend:\treachable (last ok 4s ago)')
s_down=$(fx s_down.log $'  Status:\trunning (PID 812)\n  Backend:\tDOWN (never reached)')
s_stopped=$(fx s_stopped.log $'  Status:\tnot running\n  Backend:\tunknown (worker not publishing)')
t "status: running and reachable passes" 0 check_status "$s_ok"
t "status: backend down fails" 1 check_status "$s_down"
t "status: not running fails" 1 check_status "$s_stopped"

known=$(fx known "# production nodes
prod-gpu-a
  Prod-GPU-B  # trailing comment
")
empty=$(fx empty "")
t "host: unknown name allowed" 0 refuse_known_host smoke-ct "$known"
t "host: listed name refused" 1 refuse_known_host prod-gpu-a "$known"
t "host: case and spaces ignored" 1 refuse_known_host prod-gpu-b "$known"
t "host: empty hostname refused" 1 refuse_known_host "" "$known"
t "host: empty list allows" 0 refuse_known_host smoke-ct "$empty"

teq "asset name" "citadel_v2.199.0_linux_amd64.tar.gz" "$(release_asset v2.199.0 amd64)"
teq "arch x86_64" amd64 "$(go_arch x86_64)"
teq "arch aarch64" arm64 "$(go_arch aarch64)"
t "arch unknown refused" 1 go_arch riscv64

code_log=$(fx code.log $'  Visit \x1b]8;;https://example.test/device?code=ABCD-1234\x1b\\https://example.test/device?code=ABCD-1234\x1b]8;;\x1b\\\n  Or enter this code manually: ABCD-1234')
teq "device url extracted" "https://example.test/device?code=ABCD-1234" "$(extract_device_url "$code_log")"
teq "no device url yet" "" "$(extract_device_url "$clean_init")"

[ "$fails" -eq 0 ] || { echo "$fails failure(s)"; exit 1; }
echo "all passed"
