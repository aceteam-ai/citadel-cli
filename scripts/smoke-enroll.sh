#!/usr/bin/env bash
# Clean-box enrollment smoke test for a citadel release (citadel-cli#1359).
#
# Pushes a citadel binary into a throwaway Proxmox container, runs
# `citadel init --new-device --verbose` under systemd-run, waits for you to
# approve the device code, then checks that the device link completed and the
# worker it installed stays up.
#
# Usage:
#   scripts/smoke-enroll.sh --host <pve-host> --ct <ctid> --binary <path|vX.Y.Z> [options]
#
# Options:
#   --unit NAME          worker unit to check (default: the first active of
#                        citadel-worker, citadel)
#   --settle SECS        how long the worker must stay up (default 60)
#   --approve-timeout S  how long to wait for device approval (default 660)
#   --known-nodes FILE   hostnames that must never be targeted, one per line
#                        (default ~/.config/citadel/smoke-known-nodes; required)
#   --notify-cmd CMD     run CMD "<message>" locally when a device code is
#                        waiting (for example a push notification script)
#   --ssh-opt OPT        extra ssh option, repeatable
#
# Run it before every release that touches enrollment, auth or service units
# (see docs/release-signing.md). It needs root ssh to the Proxmox host and a
# container you created for this run only. It refuses a container whose
# hostname is in the known-nodes file or that already holds citadel state.
# The node it registers is real: delete it from the platform afterwards, and
# destroy the container. Exit status is 0 only when every assertion passes.
set -euo pipefail

REPO_SLUG="aceteam-ai/citadel-cli"
REMOTE_BIN="/usr/local/bin/citadel"
REMOTE_LOG="/var/log/citadel-smoke-init.log"
# Link failure wording across releases. v2.199.0 printed the first form; later
# releases print the "unverified" warning or fail with "device link failed".
LINK_FAILURE_RE='Device link could not be completed|Device link is unverified|device link failed|enrollment is incomplete'
READONLY_RE='read-only file system'

# ---------------------------------------------------------------------------
# Pure checks. Each takes text (or a file) and prints one PASS or FAIL line;
# the return status is the verdict. scripts/test-smoke-enroll.sh drives these
# with fixtures, so keep them free of remote calls.
# ---------------------------------------------------------------------------

strip_ansi() { sed -e 's/\x1b\[[0-9;]*[A-Za-z]//g' -e 's/\x1b\]8;;[^\x1b]*\x1b\\//g'; }

pass() { printf 'PASS  %s\n' "$1"; }
fail() { printf 'FAIL  %s\n' "$1"; }

# check_init_exit RESULT STATUS: systemd's Result and ExecMainStatus for init.
check_init_exit() {
  if [ "$1" = "success" ] && [ "$2" = "0" ]; then
    pass "init exited 0"
  else
    fail "init did not exit cleanly (result=$1, status=$2)"
    return 1
  fi
}

# check_link_log FILE: the init log carries no device link failure.
check_link_log() {
  local hit
  hit="$(strip_ansi <"$1" | grep -E -m1 "$LINK_FAILURE_RE" || true)"
  if [ -n "$hit" ]; then
    fail "device link: $hit"
    return 1
  fi
  pass "device link completed (no link warning in the init log)"
}

# check_unit ACTIVE_STATE NRESTARTS SETTLE
check_unit() {
  if [ "$1" = "active" ] && [ "$2" = "0" ]; then
    pass "worker unit active with NRestarts=0 after ${3}s"
  else
    fail "worker unit ActiveState=$1 NRestarts=$2 after ${3}s"
    return 1
  fi
}

# check_journal FILE: no read-only file system errors from the worker.
check_journal() {
  local hit
  hit="$(grep -i -m1 "$READONLY_RE" "$1" || true)"
  if [ -n "$hit" ]; then
    fail "journal: $hit"
    return 1
  fi
  pass "no read-only file system lines in the worker journal"
}

# check_status FILE: `citadel status` shows a running, publishing worker.
check_status() {
  local text
  text="$(strip_ansi <"$1")"
  if ! printf '%s\n' "$text" | grep -Eq 'Status:[[:space:]]+running'; then
    fail "citadel status: worker not running"
    return 1
  fi
  if ! printf '%s\n' "$text" | grep -Eq 'Backend:[[:space:]]+reachable'; then
    fail "citadel status: worker not publishing ($(printf '%s\n' "$text" | grep -m1 'Backend:' | sed 's/^[[:space:]]*//' || echo 'no Backend line'))"
    return 1
  fi
  pass "citadel status: worker running and publishing"
}

# refuse_known_host HOSTNAME FILE: fail closed when HOSTNAME is listed.
refuse_known_host() {
  local name="$1" file="$2" line
  [ -n "$name" ] || { echo "refusing: could not read the container hostname" >&2; return 1; }
  while IFS= read -r line || [ -n "$line" ]; do
    line="${line%%#*}"
    line="$(printf '%s' "$line" | tr -d '[:space:]')"
    [ -n "$line" ] || continue
    if [ "$(printf '%s' "$line" | tr '[:upper:]' '[:lower:]')" = "$(printf '%s' "$name" | tr '[:upper:]' '[:lower:]')" ]; then
      echo "refusing: container hostname '$name' is a known node (listed in $file)" >&2
      return 1
    fi
  done <"$file"
}

# release_asset TAG GOARCH: the archive name build.sh publishes.
release_asset() { printf 'citadel_%s_linux_%s.tar.gz' "$1" "$2"; }

# go_arch UNAME_M
go_arch() {
  case "$1" in
    x86_64|amd64) echo amd64 ;;
    aarch64|arm64) echo arm64 ;;
    *) return 1 ;;
  esac
}

# extract_device_url FILE: the first verification URL carrying a code.
extract_device_url() { strip_ansi <"$1" | grep -Eo 'https?://[^[:space:]]+\?code=[A-Za-z0-9-]+' | head -n1; }

if [ "${SMOKE_ENROLL_SOURCE_ONLY:-}" = "1" ]; then
  return 0 2>/dev/null || exit 0
fi

# ---------------------------------------------------------------------------
# Remote run.
# ---------------------------------------------------------------------------

HOST="" CT="" BINARY="" UNIT="" SETTLE=60 APPROVE_TIMEOUT=660 NOTIFY_CMD=""
KNOWN_NODES="${HOME}/.config/citadel/smoke-known-nodes"
SSH_OPTS=(-o BatchMode=yes -o ConnectTimeout=10)

usage() {
  sed -n '2,28p' "$0" | sed 's/^# \{0,1\}//'
  exit "${1:-2}"
}

while [ $# -gt 0 ]; do
  case "$1" in
    --host) HOST="${2:-}"; shift 2 ;;
    --ct) CT="${2:-}"; shift 2 ;;
    --binary) BINARY="${2:-}"; shift 2 ;;
    --unit) UNIT="${2:-}"; shift 2 ;;
    --settle) SETTLE="${2:-}"; shift 2 ;;
    --approve-timeout) APPROVE_TIMEOUT="${2:-}"; shift 2 ;;
    --known-nodes) KNOWN_NODES="${2:-}"; shift 2 ;;
    --notify-cmd) NOTIFY_CMD="${2:-}"; shift 2 ;;
    --ssh-opt) SSH_OPTS+=("${2:-}"); shift 2 ;;
    -h|--help) usage 0 ;;
    *) echo "unknown argument: $1" >&2; usage ;;
  esac
done

[ -n "$HOST" ] || { echo "--host is required" >&2; usage; }
[ -n "$BINARY" ] || { echo "--binary is required (a local path or a release tag)" >&2; usage; }
case "$CT" in ''|*[!0-9]*) echo "--ct must be a numeric container id" >&2; usage ;; esac
case "$SETTLE$APPROVE_TIMEOUT" in *[!0-9]*) echo "--settle and --approve-timeout take seconds" >&2; exit 2 ;; esac
[ -f "$KNOWN_NODES" ] || {
  echo "known-nodes file not found: $KNOWN_NODES" >&2
  echo "create it with one production hostname per line (it may be empty only if you have none)" >&2
  exit 2
}

# sq ARG: single-quote ARG for a POSIX shell.
sq() { printf "'%s'" "$(printf '%s' "$1" | sed "s/'/'\\\\''/g")"; }
pve() { ssh "${SSH_OPTS[@]}" "$HOST" "$@"; }
# ct_sh SCRIPT: run SCRIPT inside the container as root.
ct_sh() { pve "pct exec $CT -- sh -c $(sq "$1")"; }

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

pve "pct status $CT" | grep -q 'status: running' || { echo "container $CT is not running on $HOST" >&2; exit 2; }
CT_HOSTNAME="$(ct_sh 'hostname' | tr -d '\r\n')"
refuse_known_host "$CT_HOSTNAME" "$KNOWN_NODES"
if ct_sh 'test -e /etc/citadel/config.yaml || test -d /root/.citadel-node || test -d /root/.citadel-cli || test -e /usr/local/bin/citadel'; then
  echo "refusing: container $CT already holds citadel state; use a fresh container" >&2
  exit 2
fi
ARCH="$(go_arch "$(ct_sh 'uname -m' | tr -d '\r\n')")" || { echo "unsupported container architecture" >&2; exit 2; }

if [ -f "$BINARY" ]; then
  LOCAL_BIN="$BINARY"
else
  case "$BINARY" in v[0-9]*) ;; *) echo "--binary is neither a file nor a release tag: $BINARY" >&2; exit 2 ;; esac
  ASSET="$(release_asset "$BINARY" "$ARCH")"
  BASE="https://github.com/${REPO_SLUG}/releases/download/${BINARY}"
  mkdir "$WORK/dl"
  curl -fsSL -o "$WORK/dl/$ASSET" "$BASE/$ASSET"
  curl -fsSL -o "$WORK/dl/checksums.txt" "$BASE/checksums.txt"
  want="$(awk -v a="$ASSET" '$2 == a || $2 == "*"a {print $1}' "$WORK/dl/checksums.txt")"
  got="$(sha256sum "$WORK/dl/$ASSET" | awk '{print $1}')"
  [ -n "$want" ] && [ "$want" = "$got" ] || { echo "checksum mismatch for $ASSET" >&2; exit 2; }
  mkdir "$WORK/x"
  tar -C "$WORK/x" -xzf "$WORK/dl/$ASSET" citadel
  LOCAL_BIN="$WORK/x/citadel"
fi

echo "host:      $HOST"
echo "container: $CT ($CT_HOSTNAME, $ARCH)"
echo "binary:    $BINARY"

# pct push reads a path on the Proxmox host, so stage the binary there first.
STAGE="/tmp/citadel-smoke-$CT-$$"
scp -q "${SSH_OPTS[@]}" "$LOCAL_BIN" "$HOST:$STAGE"
pve "pct push $CT $(sq "$STAGE") $REMOTE_BIN --perms 0755; rm -f $(sq "$STAGE")"
echo "version:   $(ct_sh "$REMOTE_BIN version" | head -n1)"

INIT_UNIT="citadel-smoke-init-$$"
ct_sh "rm -f $REMOTE_LOG; systemd-run --unit=$INIT_UNIT -p RemainAfterExit=yes \
  -p StandardOutput=file:$REMOTE_LOG -p StandardError=file:$REMOTE_LOG \
  --setenv=NO_COLOR=1 $REMOTE_BIN init --new-device --verbose" >/dev/null
echo "init running as $INIT_UNIT, logging to $REMOTE_LOG"

# Wait for the code, announce it, then wait for init to finish.
announced=""
deadline=$(( $(date +%s) + APPROVE_TIMEOUT ))
while :; do
  ct_sh "cat $REMOTE_LOG 2>/dev/null" >"$WORK/init.log" || true
  if [ -z "$announced" ]; then
    url="$(extract_device_url "$WORK/init.log" || true)"
    if [ -n "$url" ]; then
      announced=1
      printf '\a\n'
      echo "=================================================================="
      echo "  DEVICE CODE WAITING (expires in about 10 minutes). Approve at:"
      echo "  $url"
      echo "=================================================================="
      if [ -n "$NOTIFY_CMD" ]; then
        sh -c "$NOTIFY_CMD \"\$1\"" notify "citadel smoke on CT $CT: approve $url" || echo "notify command failed" >&2
      fi
    fi
  fi
  state="$(ct_sh "systemctl show -p SubState --value $INIT_UNIT" | tr -d '\r\n' || true)"
  case "$state" in exited|failed|dead) break ;; esac
  if [ "$(date +%s)" -ge "$deadline" ]; then
    echo "timed out waiting for init (SubState=$state); last log lines:" >&2
    tail -n 20 "$WORK/init.log" >&2
    ct_sh "systemctl stop $INIT_UNIT" || true
    exit 1
  fi
  sleep 3
done
ct_sh "cat $REMOTE_LOG" >"$WORK/init.log"
init_result="$(ct_sh "systemctl show -p Result --value $INIT_UNIT" | tr -d '\r\n')"
init_status="$(ct_sh "systemctl show -p ExecMainStatus --value $INIT_UNIT" | tr -d '\r\n')"
ct_sh "systemctl stop $INIT_UNIT; systemctl reset-failed $INIT_UNIT" >/dev/null 2>&1 || true

failures=0
echo
echo "Assertions:"
check_init_exit "$init_result" "$init_status" || failures=$((failures + 1))
check_link_log "$WORK/init.log" || failures=$((failures + 1))

if [ -z "$UNIT" ]; then
  for u in citadel-worker citadel; do
    if ct_sh "systemctl is-active --quiet $u"; then UNIT="$u"; break; fi
  done
fi
if [ -z "$UNIT" ]; then
  fail "no active worker unit (looked for citadel-worker, citadel)"
  failures=$((failures + 3))
else
  echo "      waiting ${SETTLE}s on $UNIT"
  sleep "$SETTLE"
  active="$(ct_sh "systemctl show -p ActiveState --value $UNIT" | tr -d '\r\n')"
  restarts="$(ct_sh "systemctl show -p NRestarts --value $UNIT" | tr -d '\r\n')"
  check_unit "$active" "$restarts" "$SETTLE" || failures=$((failures + 1))
  ct_sh "journalctl -u $UNIT -b --no-pager" >"$WORK/journal.log" 2>&1 || true
  check_journal "$WORK/journal.log" || failures=$((failures + 1))
  ct_sh "NO_COLOR=1 $REMOTE_BIN status" >"$WORK/status.log" 2>&1 || true
  check_status "$WORK/status.log" || failures=$((failures + 1))
fi

node_id="$(ct_sh "$REMOTE_BIN whoami --json" 2>/dev/null | sed -n 's/.*"headscale_node_id"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n1 || true)"
echo
echo "Cleanup:"
echo "  network node id: ${node_id:-unknown (run 'citadel whoami' in the container)}"
echo "  delete that node from the platform, then destroy the container:"
echo "    ssh $HOST pct stop $CT && ssh $HOST pct destroy $CT"
echo
if [ "$failures" -eq 0 ]; then
  echo "RESULT: PASS"
else
  echo "RESULT: FAIL ($failures assertion(s)); init log tail:"
  tail -n 20 "$WORK/init.log"
  exit 1
fi
