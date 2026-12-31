#!/usr/bin/env python3
"""Unattended Apple stage A: pick one unsigned CI draft and run stage A once.

One invocation is one poll. The gates run in a fixed order and each one can
only stop work: the local enable flag, the remote hold label, the release-script
pin, the agent lock, draft selection, then the per-release ledger. A fresh
private clone of origin/release/<tag> must match the same pin. Only then does it
run the read-only preflight and `scripts/notarize-draft.sh <tag> --apple-only` from
that clone. Every check that matters for the draft itself stays in
`release_draft.sign_draft`; the selection here is a cheap pre-filter.

A release ID is tried at most once: a ledger entry is written before stage A
starts, so a refusal, a crash or a success all block any further attempt until
the operator removes that entry. The agent never retries, never edits a draft
body, never signs a manifest and never publishes.
"""

import argparse
import contextlib
import datetime
import hashlib
import importlib.util
import json
import os
import pathlib
import re
import secrets
import shutil
import stat
import subprocess
import sys
import tempfile
import threading

spec = importlib.util.spec_from_file_location(
    'release_draft', pathlib.Path(__file__).with_name('release_draft.py')
)
release_draft = importlib.util.module_from_spec(spec)
spec.loader.exec_module(release_draft)

REPO = release_draft.REPO
CLONE_URL = f'https://github.com/{REPO}.git'
HOLD_LABEL = 'release-hold'
HOLD_QUERY = f'issues?labels={HOLD_LABEL}&state=open&per_page=1'
RELEASES_QUERY = 'releases'
ENABLE_FLAG = 'enabled'
PIN_FILE = 'release-scripts.pin'
LEDGER_FILE = 'ledger.json'
LOCK_FILE = 'agent.lock'
LOG_DIR = 'logs'
MAX_LOG_BYTES = 256 << 10
KEEP_LOGS = 20
MAX_LEDGER_BYTES = 1 << 20
STAGE_TIMEOUT = 3 * 3600
PREFLIGHT_TIMEOUT = 600
CLONE_TIMEOUT = 900
SAFE_PATH = '/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin'
DIGEST_LINE = re.compile(r'STAGE_A_SHA256=([0-9a-f]{64})')

# Files whose change must be re-pinned by the operator before the agent runs
# them next to the signing identity. `go run ./scripts/releasesign` also
# compiles other internal packages; those stay covered by branch protection.
PINNED_FILES = (
    'scripts/darwin_code_binding.py',
    'scripts/notarize-draft.sh',
    'scripts/notarize_draft.py',
    'scripts/release.sh',
    'scripts/release_draft.py',
    'scripts/release_version.py',
    'scripts/stage_a_agent.py',
    'scripts/stage-a-preflight.sh',
    'scripts/stage-a-agent.sh',
    'scripts/stage-a-agent.plist.in',
    'scripts/stage_a_setup.py',
    'scripts/windows_sign.py',
)
PINNED_DIRS = ('scripts/releasesign', 'internal/releasesig')


class Refused(Exception):
    """Fixed, non-sensitive refusal; the agent stops and does not retry."""


def require(condition, message):
    if not condition:
        raise Refused(message)


def private_dir(path):
    """True when path is a real directory owned by this user and private."""
    try:
        info = os.lstat(path)
    except FileNotFoundError:
        return False
    require(stat.S_ISDIR(info.st_mode) and info.st_uid == os.getuid()
            and not info.st_mode & 0o077, 'agent state directory is not private')
    return True


def pin_digest(root):
    """Digest of the pinned release-script tree in a checkout."""
    root = pathlib.Path(root)
    paths = list(PINNED_FILES)
    for directory in PINNED_DIRS:
        base = root / directory
        require(base.is_dir() and not base.is_symlink(), 'pinned directory is missing')
        for current, dirs, files in os.walk(base):
            dirs.sort()
            # os.walk does not descend into a linked directory, so its files
            # would be missing from the digest without any refusal.
            require(not any((pathlib.Path(current) / name).is_symlink() for name in dirs),
                    'pinned directory contains a symlink')
            for name in files:
                paths.append(str((pathlib.Path(current) / name).relative_to(root)))
    lines = []
    for relative in sorted(set(paths)):
        path = root / relative
        info = os.lstat(path) if os.path.lexists(path) else None
        require(info is not None and stat.S_ISREG(info.st_mode),
                'pinned release script is missing or not a regular file')
        lines.append(f'{relative}\0{hashlib.sha256(path.read_bytes()).hexdigest()}\n')
    return hashlib.sha256(''.join(lines).encode()).hexdigest()


def read_pin(state):
    path = state / PIN_FILE
    try:
        text = path.read_text(encoding='ascii')
    except (OSError, UnicodeError):
        raise Refused('release-script pin is missing') from None
    require(re.fullmatch(r'[0-9a-f]{64}\n?', text) is not None,
            'release-script pin is malformed')
    return text.strip()


def read_ledger(state):
    path = state / LEDGER_FILE
    if not path.exists():
        return {}
    try:
        data = path.read_bytes()
        require(len(data) <= MAX_LEDGER_BYTES, 'agent ledger exceeds its bound')
        ledger = json.loads(data)
    except (OSError, ValueError):
        raise Refused('agent ledger is unreadable') from None
    require(isinstance(ledger, dict) and all(re.fullmatch('[0-9]+', k) for k in ledger),
            'agent ledger is unreadable')
    return ledger


def write_ledger(state, ledger):
    descriptor, temporary = tempfile.mkstemp(prefix='.ledger-', dir=state)
    try:
        with os.fdopen(descriptor, 'w', encoding='ascii') as output:
            json.dump(ledger, output, sort_keys=True, indent=1)
            output.write('\n')
            output.flush()
            os.fsync(output.fileno())
        os.replace(temporary, state / LEDGER_FILE)
    except BaseException:
        with contextlib.suppress(OSError):
            os.unlink(temporary)
        raise


def record(state, ledger, release, outcome, digest=None):
    entry = {
        'tag': release['tag_name'],
        'outcome': outcome,
        'at': datetime.datetime.now(datetime.timezone.utc).strftime('%Y-%m-%dT%H:%M:%SZ'),
    }
    if digest:
        entry['stage_a_sha256'] = digest
    ledger[str(release['id'])] = entry
    write_ledger(state, ledger)


@contextlib.contextmanager
def agent_lock(state):
    """One agent run at a time; separate from the stage A lock the child takes."""
    import fcntl
    try:
        descriptor = os.open(state / LOCK_FILE, os.O_CREAT | os.O_RDWR | os.O_NOFOLLOW, 0o600)
    except OSError:
        raise Refused('agent lock is unavailable') from None
    try:
        info = os.fstat(descriptor)
        require(info.st_uid == os.getuid() and stat.S_ISREG(info.st_mode)
                and not info.st_mode & 0o077, 'agent lock is unavailable')
        try:
            fcntl.flock(descriptor, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            yield False
            return
        yield True
    finally:
        os.close(descriptor)


def release_version(tag):
    return release_draft.version.parse_version((tag[1:] + '\n').encode('ascii'))


def classify(release):
    """Return (kind, reason): kind is 'skip', 'candidate' or 'invalid'."""
    if release.get('draft') is not True:
        return 'skip', 'published'
    names = {a.get('name') for a in release.get('assets') or [] if isinstance(a, dict)}
    stage_a = {release_draft.APPLE_RECEIPT, release_draft.APPLE_ATTESTATION}
    if names & stage_a and not stage_a <= names:
        return 'invalid', 'draft has partial stage A assets'
    if names & {'checksums.txt.sig', release_draft.WINDOWS_RECEIPT} or \
            release_draft.NOTARIZED_MARKER in (release.get('body') or ''):
        return 'invalid', 'draft already has stage B output'
    tag = release.get('tag_name')
    try:
        require(isinstance(tag, str), 'invalid tag')
        release_draft.archive_names(tag)
        release_draft.asset_snapshot(release, tag)
    except (release_draft.Refused, release_draft.version.VersionError,
            KeyError, TypeError, ValueError, UnicodeError, Refused):
        return 'invalid', 'draft is not a well-formed stable release draft'
    try:
        receipt = release_draft.receipt_from(release.get('body') or '')
    except (release_draft.Refused, release_draft.version.VersionError,
            KeyError, TypeError, ValueError):
        return 'invalid', 'draft does not carry exactly one valid CI receipt'
    if receipt['tag'] != tag or release.get('target_commitish') != receipt['commit']:
        return 'invalid', 'draft receipt does not match the draft'
    if stage_a <= names:
        return 'skip', 'stage A done'
    return 'candidate', ''


def select(releases, ledger):
    """Return the one release stage A should run on, or None when idle."""
    floor = None
    for release in releases:
        tag = release.get('tag_name')
        if release.get('draft') is False and release.get('prerelease') is False \
                and isinstance(tag, str) and re.fullmatch(r'v[0-9]+\.[0-9]+\.[0-9]+', tag):
            try:
                current = release_version(tag)
            except release_draft.version.VersionError:
                continue
            floor = current if floor is None else max(floor, current)
    candidates = []
    for release in releases:
        if str(release.get('id')) in ledger:
            continue
        kind, reason = classify(release)
        if kind == 'invalid':
            raise Refused(reason)
        if kind == 'skip':
            continue
        if floor is not None and release_version(release['tag_name']) <= floor:
            raise Refused('draft is not above the published version floor')
        candidates.append(release)
    require(len(candidates) <= 1, 'more than one unsigned draft; run stage A manually')
    return candidates[0] if candidates else None


def scrubbed_env():
    env = {key: os.environ[key] for key in ('HOME', 'USER', 'LOGNAME', 'TMPDIR')
           if key in os.environ}
    env.update({
        'PATH': SAFE_PATH,
        'LANG': 'C',
        'GOTOOLCHAIN': 'local',
        'GIT_TERMINAL_PROMPT': '0',
        'GH_PROMPT_DISABLED': '1',
        # Git's credential protocol asks gh for the stored token. No token is
        # copied into this environment or into the clone command arguments.
        'GIT_CONFIG_COUNT': '1',
        'GIT_CONFIG_KEY_0': 'credential.https://github.com.helper',
        'GIT_CONFIG_VALUE_0': '!gh auth git-credential',
    })
    return env


class Host:
    """Real forge reads and child processes; tests replace this."""

    def api(self, path):
        output = subprocess.run(
            ['gh', 'api', f'repos/{REPO}/{path}'], env=scrubbed_env(), check=True,
            stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, timeout=60,
        ).stdout
        require(len(output) <= 16 << 20, 'forge response exceeds bound')
        return json.loads(output)

    def execute(self, argv, *, cwd, log, timeout):
        """Run argv, append capped output to log, return (exit code, last line)."""
        process = subprocess.Popen(argv, cwd=cwd, env=scrubbed_env(), stdin=subprocess.DEVNULL,
                                   stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
        timer = threading.Timer(timeout, process.kill)
        timer.start()
        tail = b''
        try:
            while block := process.stdout.read(65536):
                log.write(block)
                tail = (tail + block)[-4096:]
            code = process.wait()
        finally:
            timer.cancel()
            if process.poll() is None:
                process.kill()
                process.wait()
            process.stdout.close()
        lines = [line for line in tail.decode('utf-8', 'replace').splitlines() if line.strip()]
        return code, lines[-1].strip() if lines else ''


class CappedLog:
    """Write at most MAX_LOG_BYTES, then one truncation notice."""

    def __init__(self, path):
        self.output = open(path, 'xb')  # noqa: SIM115 - closed by close()
        os.chmod(path, 0o600)
        self.written = 0
        self.truncated = False

    def write(self, data):
        if isinstance(data, str):
            data = data.encode()
        room = MAX_LOG_BYTES - self.written
        if room > 0:
            self.output.write(data[:room])
            self.written += min(room, len(data))
        if len(data) > room and not self.truncated:
            self.truncated = True
            self.output.write(b'\n[log truncated]\n')
        self.output.flush()

    def close(self):
        self.output.close()


def open_run_log(state):
    logs = state / LOG_DIR
    logs.mkdir(mode=0o700, exist_ok=True)
    private_dir(logs)
    # The timestamp leads so names sort by age for rotation; the random suffix
    # keeps two runs in one clock tick from colliding on exclusive creation.
    stamp = datetime.datetime.now(datetime.timezone.utc).strftime('%Y%m%dT%H%M%S.%fZ')
    log = CappedLog(logs / f'run-{stamp}-{secrets.token_hex(4)}.log')
    runs = sorted(p for p in logs.iterdir() if p.name.startswith('run-'))
    for old in runs[:-KEEP_LOGS]:
        with contextlib.suppress(OSError):
            old.unlink()
    return log


def list_releases(host):
    result = []
    for page in range(1, 21):
        rows = host.api(f'{RELEASES_QUERY}?per_page=100&page={page}')
        require(isinstance(rows, list), 'invalid forge page')
        result.extend(r for r in rows if isinstance(r, dict))
        if len(rows) < 100:
            return result
    raise Refused('forge pagination bound exceeded')


def run_stage(state, host, release, ledger, pin):
    tag = release['tag_name']
    branch = release_draft.release_branch(tag)
    record(state, ledger, release, 'started')
    log = open_run_log(state)
    workspace = pathlib.Path(tempfile.mkdtemp(prefix='citadel-stage-a-'))
    try:
        log.write(f'stage A for {tag} (release {release["id"]})\n')
        checkout = workspace / 'checkout'
        code, _ = host.execute(
            ['git', 'clone', '--quiet', '--branch', branch, '--single-branch', '--',
             CLONE_URL, str(checkout)], cwd=workspace, log=log, timeout=CLONE_TIMEOUT)
        require(code == 0, 'fresh clone of the release branch failed')
        require(pin_digest(checkout) == pin,
                'release scripts differ from the pinned set; review and re-pin')
        code, _ = host.execute(['bash', 'scripts/stage-a-agent.sh', 'unlock'],
                               cwd=checkout, log=log, timeout=PREFLIGHT_TIMEOUT)
        require(code == 0, 'signing keychain unlock failed')
        code, _ = host.execute(['bash', 'scripts/stage-a-preflight.sh'], cwd=checkout,
                               log=log, timeout=PREFLIGHT_TIMEOUT)
        require(code == 0, 'stage A preflight failed')
        code, last = host.execute(['bash', 'scripts/notarize-draft.sh', tag, '--apple-only'],
                                  cwd=checkout, log=log, timeout=STAGE_TIMEOUT)
        match = DIGEST_LINE.fullmatch(last)
        require(code == 0 and match is not None, 'stage A did not complete')
        record(state, ledger, release, 'succeeded', match[1])
        log.write(f'stage A succeeded: STAGE_A_SHA256={match[1]}\n')
        return match[1]
    except Refused as error:
        record(state, ledger, release, 'refused')
        log.write(f'stage A refused: {error}\n')
        raise
    except BaseException:
        record(state, ledger, release, 'failed')
        log.write('stage A failed unexpectedly\n')
        raise
    finally:
        log.close()
        shutil.rmtree(workspace, ignore_errors=True)


def run_once(state, host, pin_root=None):
    """One poll. Returns a fixed status word; raises Refused on a refusal."""
    state = pathlib.Path(state)
    if not private_dir(state) or not (state / ENABLE_FLAG).is_file():
        return 'disabled'
    hold = host.api(HOLD_QUERY)
    require(isinstance(hold, list), 'invalid hold query response')
    if hold:
        return 'held'
    pin = read_pin(state)
    require(pin_digest(pin_root or pathlib.Path(__file__).parent.parent) == pin,
            'release scripts differ from the pinned set; review and re-pin')
    with agent_lock(state) as acquired:
        if not acquired:
            return 'busy'
        ledger = read_ledger(state)
        release = select(list_releases(host), ledger)
        if release is None:
            return 'idle'
        digest = run_stage(state, host, release, ledger, pin)
        print(f'STAGE_A_SHA256={digest}')
        return 'succeeded'


def default_state_dir():
    return pathlib.Path.home() / '.citadel-stage-a'


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest='command', required=True)
    run = commands.add_parser('run')
    run.add_argument('--state-dir', type=pathlib.Path, default=None)
    pin = commands.add_parser('pin-digest')
    pin.add_argument('checkout', type=pathlib.Path)
    args = parser.parse_args(argv)
    try:
        if args.command == 'pin-digest':
            print(pin_digest(args.checkout))
            return 0
        require(sys.platform == 'darwin', 'the stage A agent requires macOS')
        require(os.environ.get('GITHUB_ACTIONS') != 'true', 'the stage A agent is forbidden in CI')
        status = run_once(args.state_dir or default_state_dir(), Host())
        print(f'stage A agent: {status}')
        return 0
    except Refused as error:
        print(f'stage A agent refused: {error}. No automatic retries.', file=sys.stderr)
        return 1
    except (OSError, ValueError, subprocess.SubprocessError):
        print('stage A agent refused. Inspect the draft and the agent ledger. '
              'No automatic retries.', file=sys.stderr)
        return 1


if __name__ == '__main__':
    sys.exit(main())
