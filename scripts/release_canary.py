#!/usr/bin/env python3
"""Canary a draft release's linux binary on one test node over plain ssh.

    release_canary.py vX.Y.Z <ssh-target> [--status-port N] [--wait S]
    release_canary.py --rollback <ssh-target>

Downloads the draft's linux archive for the target's architecture, verifies it
against the draft checksums.txt, installs it with a timestamped backup of the
binary the worker unit runs, restarts that unit and prints PASS or FAIL per
check. --rollback restores the recorded backup and restarts the unit.

Remote output is read only from lines carrying a per-run marker, so a login
shell that prints to stdout cannot be mistaken for a result. Nothing remote is
echoed: the report carries fixed words and counts, never log text, peer names
or addresses.
"""

import argparse
import hashlib
import importlib.util
import ipaddress
import json
import pathlib
import re
import secrets
import shlex
import subprocess
import sys
import tarfile
import tempfile
import time

TAG = re.compile(r'v\d+\.\d+\.\d+')
SSH_TARGET = re.compile(r'[A-Za-z0-9_.@-]{1,255}')
PQ_PROTOCOL = 'wg-v1-ts-pqh-v1'
# The units a citadel install writes (service.candidateManagedUnits).
UNIT_NAMES = ('citadel-worker.service', 'citadel.service')
ARCHES = {'x86_64': 'amd64', 'amd64': 'amd64', 'aarch64': 'arm64', 'arm64': 'arm64'}
MAX_BINARY = 512 << 20
SSH = ('ssh', '-o', 'BatchMode=yes', '-o', 'ConnectTimeout=15')
ERROR_LINE = re.compile(r'(?i)\b(error|panic|fatal)\b|^goroutine \d+ \[')
MESH_NETS = (ipaddress.ip_network('100.64.0.0/10'), ipaddress.ip_network('fd7a:115c:a1e0::/48'))


class Refused(Exception):
    """Fixed, non-sensitive operator error."""


def require(condition, message):
    if not condition:
        raise Refused(message)


# Remote side. One POSIX sh program, sent on stdin; its first argument is the
# action and its second the marker. Every result line is "<marker> key value".
REMOTE = r'''
set -u
umask 077
act="$1"; mk="$2"; shift 2
emit() { printf '%s %s %s\n' "$mk" "$1" "$2"; }
sctl() { if [ "$1" = user ]; then shift; systemctl --user "$@"; else shift; systemctl "$@"; fi; }
priv() { if [ "$(id -u)" = 0 ]; then "$@"; else sudo -n "$@"; fi; }
record="$HOME/.citadel-canary/last"
restart() {
  if [ "$1" = user ]; then systemctl --user restart "$2"; else priv systemctl restart "$2"; fi
}
case "$act" in
detect)
  emit arch "$(uname -m)"
  for scope in system user; do
    for unit in citadel-worker.service citadel.service; do
      state=$(sctl "$scope" is-active "$unit" 2>/dev/null) || true
      emit unit "$scope $unit ${state:-unknown}"
      if [ "$state" = active ]; then
        emit exec "$scope $unit $(sctl "$scope" show -p ExecStart --value "$unit" 2>/dev/null | tr '\n' ' ')"
      fi
    done
  done
  ;;
install)
  scope="$1"; unit="$2"; bin="$3"; sum="$4"; stamp="$5"
  up="$HOME/.citadel-canary/upload"
  trap 'rm -f "$up"' EXIT
  got=$(sha256sum "$up" 2>/dev/null | cut -d' ' -f1)
  [ "$got" = "$sum" ] || { emit result upload_mismatch; exit 0; }
  [ -f "$bin" ] || { emit result no_binary; exit 0; }
  run=""
  if [ "$scope" = system ] || ! [ -w "$bin" ] || ! [ -w "$(dirname "$bin")" ]; then run=priv; fi
  backup="$bin.canary-backup-$stamp"
  $run cp -p "$bin" "$backup" || { emit result backup_failed; exit 0; }
  $run cp "$up" "$bin.canary-new" && $run chmod 0755 "$bin.canary-new" \
    && $run mv -f "$bin.canary-new" "$bin" || { emit result install_failed; exit 0; }
  printf '%s\n%s\n%s\n%s\n' "$scope" "$unit" "$bin" "$backup" > "$record"
  emit swap_epoch "$(date +%s)"
  restart "$scope" "$unit" || { emit result restart_failed; exit 0; }
  emit result installed
  ;;
rollback)
  [ -f "$record" ] || { emit result no_record; exit 0; }
  { read -r scope; read -r unit; read -r bin; read -r backup; } < "$record"
  [ -f "$backup" ] || { emit result no_backup; exit 0; }
  run=""
  if [ "$scope" = system ] || ! [ -w "$bin" ] || ! [ -w "$(dirname "$bin")" ]; then run=priv; fi
  $run cp -p "$backup" "$bin.canary-new" && $run mv -f "$bin.canary-new" "$bin" \
    || { emit result rollback_failed; exit 0; }
  restart "$scope" "$unit" || { emit result restart_failed; exit 0; }
  emit result rolled_back
  ;;
check)
  scope="$1"; unit="$2"; bin="$3"; since="$4"; port="$5"; wait="$6"
  "$bin" version 2>/dev/null | while IFS= read -r l; do emit version "$l"; done
  end=$(( $(date +%s) + wait ))
  body=""
  while :; do
    body=$(curl -s -m 3 "http://127.0.0.1:$port/worker" 2>/dev/null | tr -d '\n') || body=""
    case "$body" in *'"consuming":true'*) break ;; esac
    [ "$(date +%s)" -ge "$end" ] && break
    sleep 3
  done
  emit worker "${body:-none}"
  pid=$(sctl "$scope" show -p MainPID --value "$unit" 2>/dev/null)
  emit mainpid "${pid:-0}"
  if command -v ss >/dev/null 2>&1; then
    emit ss present
    if [ "$scope" = user ]; then ss -Hltnp 2>/dev/null; else priv ss -Hltnp 2>/dev/null; fi | while IFS= read -r l; do emit listen "$l"; done
  fi
  timeout 60 "$bin" mesh models --json >/dev/null 2>&1 || true
  peers=$(curl -s -m 5 "http://127.0.0.1:$port/mesh/peers" 2>/dev/null | tr -d '\n') || peers=""
  emit peers "${peers:-none}"
  if [ "$scope" = user ]; then
    journalctl --user -u "$unit" --since "@$since" -o cat --no-pager 2>/dev/null
  else
    priv journalctl -u "$unit" --since "@$since" -o cat --no-pager 2>/dev/null
  fi | { n=0; while IFS= read -r l; do emit log "$l"; n=$((n+1)); done; emit logread "$n"; }
  ;;
esac
'''


def records(output, marker):
    """Group the marked lines by key; every other line is login-shell noise."""
    out = {}
    prefix = marker + ' '
    for line in output.splitlines():
        if not line.startswith(prefix):
            continue
        key, _, value = line[len(prefix):].partition(' ')
        out.setdefault(key, []).append(value)
    return out


def first(recs, key):
    values = recs.get(key) or ()
    return values[0] if values else ''


def target_arch(recs):
    arch = ARCHES.get(first(recs, 'arch').strip())
    require(arch is not None, 'target architecture is not a released linux arch')
    return arch


def exec_path(value):
    """The binary path from systemctl's ExecStart value, or ''."""
    match = re.search(r'path=(\S+)', value)
    return match.group(1) if match else ''


def status_port_from_exec(value):
    """The worker's --status-port from its ExecStart, 8080 for --gateway, else None."""
    match = re.search(r'--status-port[= ](\d{1,5})\b', value)
    if match and 0 < int(match.group(1)) < 65536:
        return int(match.group(1))
    return 8080 if re.search(r'(^|\s)--gateway(\s|=|$)', value) else None


def choose_unit(recs):
    """(scope, unit, binary, status port) of the one active worker unit, else refuse."""
    active = []
    for line in recs.get('unit', ()):
        parts = line.split()
        if len(parts) == 3 and parts[1] in UNIT_NAMES and parts[2] == 'active':
            active.append((parts[0], parts[1]))
    require(len(active) == 1,
            'cannot tell which unit runs the worker: '
            + ('none is active' if not active else f'{len(active)} are active'))
    scope, unit = active[0]
    require(scope in ('system', 'user'), 'unknown service manager scope')
    binary, port = '', None
    for line in recs.get('exec', ()):
        parts = line.split(' ', 2)
        if len(parts) == 3 and (parts[0], parts[1]) == (scope, unit):
            binary = exec_path(parts[2])
            port = status_port_from_exec(parts[2])
    require(binary.startswith('/') and ' ' not in binary and binary.endswith('/citadel'),
            'the active unit does not run a citadel binary by absolute path')
    return scope, unit, binary, port


def checksum_for(text, name):
    for line in text.splitlines():
        parts = line.split()
        if len(parts) == 2 and parts[1] == name and re.fullmatch(r'[0-9a-f]{64}', parts[0]):
            return parts[0]
    raise Refused('archive is missing from the draft checksums.txt')


def check_version(recs, tag):
    lines = recs.get('version', ())
    # Release builds stamp the version without its leading v.
    wanted = {f'Citadel CLI version {tag}', f'Citadel CLI version {tag[1:]}'}
    ok = any(line.strip() in wanted for line in lines)
    return ok, f'reports {tag}' if ok else f'does not report {tag}'


def check_consuming(recs):
    body = first(recs, 'worker')
    try:
        worker = (json.loads(body) or {}).get('worker') or {}
    except (ValueError, AttributeError):
        return False, 'no /worker reply from the status server'
    if not isinstance(worker, dict):
        return False, 'no worker block in /worker'
    if worker.get('consuming') is True:
        return True, 'worker is consuming'
    return False, 'worker is not consuming within the bound'


def listener_address(line):
    """The local address of one `ss -Hltnp` line, without port or scope."""
    fields = line.split()
    if len(fields) < 4:
        return None
    host = fields[3].rsplit(':', 1)[0]
    if host.startswith('[') and host.endswith(']'):
        host = host[1:-1]
    return host.split('%', 1)[0]


def address_allowed(host):
    if host in ('*', '0.0.0.0', '::'):
        return False
    try:
        ip = ipaddress.ip_address(host)
    except ValueError:
        return False
    if getattr(ip, 'ipv4_mapped', None):
        ip = ip.ipv4_mapped
    return ip.is_loopback or any(ip in net for net in MESH_NETS)


def check_listeners(recs):
    if first(recs, 'ss') != 'present':
        return False, 'ss is not available on the target'
    pid = first(recs, 'mainpid').strip()
    if not pid.isdigit() or pid == '0':
        return False, 'worker main PID unknown'
    owned = [line for line in recs.get('listen', ()) if f'pid={pid},' in line]
    bad = sum(1 for line in owned if not address_allowed(listener_address(line) or ''))
    if bad:
        return False, f'{bad} of {len(owned)} TCP listeners are not loopback or mesh'
    return True, f'{len(owned)} TCP listeners, all loopback or mesh'


def check_pq(recs):
    body = first(recs, 'peers')
    try:
        envelope = json.loads(body)
    except ValueError:
        return False, 'no /mesh/peers reply from the worker'
    if not isinstance(envelope, dict) or envelope.get('source') != 'worker':
        return False, 'no /mesh/peers reply from the worker'
    peers = [p for p in envelope.get('peers') or () if isinstance(p, dict)]
    pq = sum(1 for p in peers if p.get('protocol') == PQ_PROTOCOL)
    if pq:
        return True, f'{pq} of {len(peers)} peers use {PQ_PROTOCOL}'
    return False, f'no peer uses {PQ_PROTOCOL} ({len(peers)} peers)'


def check_log(recs):
    count = first(recs, 'logread').strip()
    if not count.isdigit():
        return False, 'worker log not readable'
    errors = sum(1 for line in recs.get('log', ()) if ERROR_LINE.search(line))
    if errors:
        return False, f'{errors} error lines since the swap'
    return True, f'no error lines in {count} lines since the swap'


def evaluate(recs, tag):
    return [
        ('version', *check_version(recs, tag)),
        ('consuming', *check_consuming(recs)),
        ('listeners', *check_listeners(recs)),
        ('pq-handshake', *check_pq(recs)),
        ('worker-log', *check_log(recs)),
    ]


def report(results, out=sys.stdout):
    for name, ok, detail in results:
        print(f'{"PASS" if ok else "FAIL"} {name}: {detail}', file=out)
    passed = all(ok for _, ok, _ in results)
    print(f'canary: {"PASS" if passed else "FAIL"}', file=out)
    return passed


class Remote:
    def __init__(self, target):
        require(SSH_TARGET.fullmatch(target) is not None and not target.startswith('-'),
                'invalid ssh target')
        self.target = target

    def ssh(self, command, data, timeout):
        try:
            result = subprocess.run([*SSH, self.target, command], input=data,
                                    capture_output=True, timeout=timeout)
        except (OSError, subprocess.SubprocessError):
            raise Refused('ssh to the target failed') from None
        if result.returncode == 255:
            raise Refused('ssh to the target failed')
        return result.stdout.decode('utf-8', 'replace')

    def act(self, action, *args, timeout=120):
        marker = 'CANARY' + secrets.token_hex(8)
        command = 'sh -s -- ' + ' '.join(shlex.quote(a) for a in (action, marker, *args))
        return records(self.ssh(command, REMOTE.encode(), timeout), marker)

    def upload(self, data):
        self.ssh('umask 077 && mkdir -p "$HOME/.citadel-canary" && '
                 'cat > "$HOME/.citadel-canary/upload"', data, 600)


def fetch_binary(tag, arch, directory):
    spec = importlib.util.spec_from_file_location(
        'release_draft', pathlib.Path(__file__).with_name('release_draft.py'))
    draft = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(draft)
    runner = draft.Runner(pathlib.Path(__file__).resolve().parent.parent)
    name = f'citadel_{tag}_linux_{arch}.tar.gz'
    try:
        releases = [r for r in runner.pages('releases')
                    if isinstance(r, dict) and r.get('tag_name') == tag and r.get('draft') is True]
        require(len(releases) == 1, f'no single draft release for {tag}')
        assets = {a.get('name'): a for a in releases[0].get('assets') or () if isinstance(a, dict)}
        for wanted in (name, 'checksums.txt'):
            asset = assets.get(wanted)
            require(asset is not None and isinstance(asset.get('size'), int)
                    and 0 < asset['size'] <= MAX_BINARY, f'draft is missing {wanted}')
            runner.download(asset['id'], directory / wanted, asset['size'])
    except draft.Refused as error:
        raise Refused(str(error)) from None
    expected = checksum_for((directory / 'checksums.txt').read_text('ascii'), name)
    archive = directory / name
    require(hashlib.sha256(archive.read_bytes()).hexdigest() == expected,
            'archive does not match the draft checksums.txt')
    return extract_citadel(archive)


def extract_citadel(archive):
    with tarfile.open(archive, 'r:gz') as tar:
        members = tar.getmembers()
        require(len(members) == 1 and members[0].name == 'citadel' and members[0].isreg()
                and members[0].size <= MAX_BINARY, 'unexpected archive layout')
        return tar.extractfile(members[0]).read()


def canary(tag, target, status_port, wait):
    remote = Remote(target)
    recs = remote.act('detect')
    arch = target_arch(recs)
    scope, unit, binary, port = choose_unit(recs)
    status_port = status_port or port or 8080
    print(f'target: linux/{arch}, {scope} unit {unit}')
    with tempfile.TemporaryDirectory(prefix='citadel-canary-') as directory:
        data = fetch_binary(tag, arch, pathlib.Path(directory))
    print('draft archive verified against checksums.txt')
    remote.upload(data)
    stamp = time.strftime('%Y%m%dT%H%M%SZ', time.gmtime())
    recs = remote.act('install', scope, unit, binary,
                      hashlib.sha256(data).hexdigest(), stamp)
    result = first(recs, 'result')
    require(result == 'installed', f'install did not complete: {result or "no result"}')
    since = first(recs, 'swap_epoch').strip()
    require(since.isdigit(), 'install did not report its swap time')
    print(f'installed with backup suffix canary-backup-{stamp}; restarted {unit}')
    recs = remote.act('check', scope, unit, binary, since, str(status_port), str(wait),
                      timeout=wait + 180)
    return report(evaluate(recs, tag))


def rollback(target):
    result = first(Remote(target).act('rollback'), 'result')
    require(result == 'rolled_back', f'rollback did not complete: {result or "no result"}')
    print('rolled back to the recorded backup and restarted the unit')
    return True


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__,
                                     formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument('version', nargs='?')
    parser.add_argument('target')
    parser.add_argument('--rollback', action='store_true')
    parser.add_argument('--status-port', type=int,
                        help='worker status port (default: from the unit, else 8080)')
    parser.add_argument('--wait', type=int, default=120,
                        help='seconds to wait for the worker to report consuming')
    args = parser.parse_args(argv)
    try:
        if args.rollback:
            require(args.version is None, '--rollback takes only the ssh target')
            return 0 if rollback(args.target) else 1
        require(args.version is not None and TAG.fullmatch(args.version) is not None,
                'version must look like vX.Y.Z')
        require((args.status_port is None or 0 < args.status_port < 65536)
                and 0 < args.wait <= 1800,
                'invalid --status-port or --wait')
        return 0 if canary(args.version, args.target, args.status_port, args.wait) else 1
    except Refused as error:
        print(f'refused: {error}', file=sys.stderr)
        return 2


if __name__ == '__main__':
    sys.exit(main())
