#!/usr/bin/env python3
"""Audio canary validation of a browser-runtime image, per platform (citadel-cli#1768).

The browser-runtime image (services/meeting-service) is published for amd64.
Before an arm64 build may be published or advertised, each platform's image has
to prove the same things the amd64 one does:

  * the image really is for the requested platform (OS, architecture, variant),
    so an emulated or mislabeled build is never accepted;
  * started under the per-session run contract (non-root, no capabilities,
    read-only root, tmpfs for /run, /tmp, /home/bot and /profile, the pinned
    seccomp profile), meetingd's /health passes: PulseAudio answers, and the
    canary tone played into a private null sink is captured above the silence
    floor, which is the check that catches a silent-audio image before dispatch;
  * the Chromium major recorded in /etc/browser-runtime/chromium-major is a
    number and equals the image label, and every validated platform records
    the same major, because one release pins one profile format.

Usage:

  browser_runtime_canary.py linux/amd64=IMAGE_A linux/arm64=IMAGE_B

Each image must already be present locally under its own reference (for
example one `docker buildx build --platform P --load -t REF` per platform, so
loading one platform never replaces the other under a shared tag); the
container is started with --pull never, so nothing is fetched. Exit 0 only when every
platform passes; exit 1 lists each failure with fixed text that never echoes
container output.
"""

import argparse
import http.client
import json
import math
import os
import pathlib
import re
import secrets
import subprocess
import sys
import time

# Mirrors internal/browserruntime (ControlContainerPort, the image labels) and
# meetingd.CANARY_FLOOR_DBFS. A drift fails test_browser_runtime_canary.py.
CONTROL_PORT = 8102
LABEL_CHROMIUM_MAJOR = 'aceteam.browser-runtime.chromium-major'
LABEL_CONTRACT = 'aceteam.browser-runtime.contract'
CANARY_FLOOR_DBFS = -50.0
CHROMIUM_MAJOR_FILE = '/etc/browser-runtime/chromium-major'
CANARY_LABEL = 'aceteam.browser-runtime.canary'

# The only platforms the runtime is meant for. A variant, when the engine
# reports one, must be the one listed (arm64 images are v8).
PLATFORMS = {
    'linux/amd64': ('linux', 'amd64', ''),
    'linux/arm64': ('linux', 'arm64', 'v8'),
}

DEFAULT_UID = 10001
HEALTH_TIMEOUT = 90.0
HEALTH_INTERVAL = 2.0


class Failed(Exception):
    """A check failed; the message is fixed text."""


def parse_platform(value):
    if value not in PLATFORMS:
        raise Failed(f'unsupported platform {value}; expected one of {", ".join(sorted(PLATFORMS))}')
    return PLATFORMS[value]


def judge_platform(inspect, platform):
    """inspect is one `docker image inspect` object."""
    want_os, want_arch, want_variant = parse_platform(platform)
    if not isinstance(inspect, dict):
        raise Failed(f'{platform}: image inspect is not an object')
    if inspect.get('Os') != want_os or inspect.get('Architecture') != want_arch:
        raise Failed(f'{platform}: local image is not built for {platform}')
    variant = inspect.get('Variant') or ''
    if variant and variant != want_variant:
        raise Failed(f'{platform}: local image has an unexpected architecture variant')
    labels = (inspect.get('Config') or {}).get('Labels') or {}
    if labels.get(LABEL_CONTRACT) != '1':
        raise Failed(f'{platform}: image does not carry the browser-runtime contract label')
    return labels


def judge_major(label, recorded, platform):
    """The label and the file the image wrote must be the same plain number."""
    recorded = (recorded or '').strip()
    if not recorded.isdigit():
        raise Failed(f'{platform}: image records no Chromium major')
    if label != recorded:
        raise Failed(f'{platform}: Chromium major label does not match the installed Chromium')
    return recorded


def judge_majors(majors):
    """majors maps platform to its Chromium major; all must agree."""
    if len(set(majors.values())) > 1:
        raise Failed('platforms record different Chromium majors; one release must pin one profile format')


def judge_health(status, body, platform):
    """status and body are one /health answer; body is the decoded JSON."""
    if not isinstance(body, dict):
        raise Failed(f'{platform}: /health answered with no JSON object')
    canary = body.get('canary')
    if status != 200 or body.get('status') != 'healthy':
        if isinstance(canary, dict) and canary.get('ok') is False:
            raise Failed(f'{platform}: audio canary captured silence')
        raise Failed(f'{platform}: /health is not healthy')
    if not isinstance(canary, dict) or canary.get('ok') is not True:
        raise Failed(f'{platform}: /health carries no passing audio canary')
    rms = canary.get('rms_dbfs')
    if isinstance(rms, bool) or not isinstance(rms, (int, float)):
        raise Failed(f'{platform}: audio canary level is not above the silence floor')
    try:
        rms = float(rms)
    except (OverflowError, ValueError):
        raise Failed(f'{platform}: audio canary level is not above the silence floor') from None
    if not math.isfinite(rms) or rms <= CANARY_FLOOR_DBFS:
        raise Failed(f'{platform}: audio canary level is not above the silence floor')
    return rms


def validate_image(image):
    if not image or image.startswith('-') or any(c.isspace() or ord(c) < 32 or ord(c) == 127
                                                   for c in image):
        raise Failed('invalid image reference')


def validate_seccomp(seccomp):
    path = pathlib.Path(seccomp)
    if (not seccomp or not path.is_absolute() or os.path.normpath(seccomp) != seccomp
            or any(c in ',=\'"' or ord(c) < 32 or ord(c) == 127 for c in seccomp)
            or not path.is_file() or path.is_symlink()):
        raise Failed('seccomp profile must be an absolute, clean regular file')


def run_args(image, platform, name, network, seccomp, uid=DEFAULT_UID, gid=DEFAULT_UID):
    """The per-session run contract on a fresh network for this canary."""
    owner = f'uid={uid},gid={gid}'
    return [
        'run', '-d',
        '--platform', platform,
        '--pull', 'never',
        '--name', name,
        '--label', f'{CANARY_LABEL}=1',
        '--network', network,
        '--user', f'{uid}:{gid}',
        '--cap-drop', 'ALL',
        '--security-opt', 'no-new-privileges',
        '--security-opt', f'seccomp={seccomp}',
        '--read-only',
        '--tmpfs', f'/run:rw,size=64m,mode=0700,{owner}',
        '--tmpfs', f'/tmp:rw,size=512m,mode=1777,{owner}',
        '--tmpfs', f'/home/bot:rw,size=256m,mode=0700,{owner}',
        '--tmpfs', f'/profile:rw,size=512m,mode=0700,{owner}',
        '--shm-size', '1g', '--cpus', '1.5', '--memory', '1536m', '--pids-limit', '1024',
        '-p', f'127.0.0.1::{CONTROL_PORT}',
        '-e', 'MEETING_BROWSER=chromium',
        '-e', 'MEETING_REQUIRE_SANDBOX=1',
        image,
    ]


def parse_port(output):
    """`docker port NAME 8102/tcp` prints lines like 127.0.0.1:49153."""
    selected = None
    for line in output.splitlines():
        line = line.strip()
        if not line:
            continue
        if re.fullmatch(r'\[::1\]:[0-9]{1,5}', line):
            continue
        match = re.fullmatch(r'127\.0\.0\.1:([0-9]{1,5})', line)
        if match is None or not 0 < int(match.group(1)) < 65536:
            raise Failed('control port is not published on loopback')
        if selected is None:
            selected = int(match.group(1))
    if selected is None:
        raise Failed('control port is not published on loopback')
    return selected


def reject_json_constant(value):
    raise ValueError(f'non-standard JSON constant: {value}')


class Engine:
    """The docker CLI; tests replace it."""

    def __init__(self, binary='docker'):
        self.binary = binary

    def run(self, *args):
        proc = subprocess.run([self.binary, *args], capture_output=True, text=True, timeout=120)
        if proc.returncode != 0:
            raise Failed(f'{self.binary} {args[0]} failed')
        return proc.stdout

    def health(self, port):
        conn = http.client.HTTPConnection('127.0.0.1', port, timeout=20)
        try:
            conn.request('GET', '/health')
            resp = conn.getresponse()
            try:
                return resp.status, json.loads(resp.read(65536), parse_constant=reject_json_constant)
            except ValueError:
                return resp.status, None
        except (OSError, http.client.HTTPException):
            return None, None
        finally:
            conn.close()


def wait_health(engine, port, platform, timeout=None, interval=HEALTH_INTERVAL, clock=time.monotonic, sleep=time.sleep):
    """Poll until /health passes or the deadline; a 503 while PulseAudio starts is
    expected, so only the last answer decides."""
    deadline = clock() + (HEALTH_TIMEOUT if timeout is None else timeout)
    last = Failed(f'{platform}: /health never answered')
    while True:
        status, body = engine.health(port)
        if status is not None:
            try:
                return judge_health(status, body, platform)
            except Failed as err:
                last = err
        if clock() >= deadline:
            raise last
        sleep(interval)


def validate(engine, image, platform, seccomp, name, **wait):
    """Validate one platform; returns (chromium major, canary rms)."""
    validate_image(image)
    validate_seccomp(seccomp)
    inspect = json.loads(engine.run('image', 'inspect', image))
    if not isinstance(inspect, list) or len(inspect) != 1:
        raise Failed(f'{platform}: image is not present locally')
    labels = judge_platform(inspect[0], platform)
    image_id = inspect[0].get('Id')
    if not isinstance(image_id, str) or not re.fullmatch(r'sha256:[0-9a-f]{64}', image_id):
        raise Failed(f'{platform}: image inspect returned no immutable ID')
    network = ''
    container = ''
    try:
        created = engine.run('network', 'create', '--driver', 'bridge',
                             '--label', f'{CANARY_LABEL}=1', f'{name}-net').strip()
        if not re.fullmatch(r'[0-9a-f]{12,64}', created):
            raise Failed(f'{platform}: network create returned no ID')
        network = created
        started = engine.run(*run_args(image_id, platform, name, network, seccomp)).strip()
        if not re.fullmatch(r'[0-9a-f]{12,64}', started):
            raise Failed(f'{platform}: container run returned no ID')
        container = started
        port = parse_port(engine.run('port', container, f'{CONTROL_PORT}/tcp'))
        rms = wait_health(engine, port, platform, **wait)
        recorded = engine.run('exec', container, 'cat', CHROMIUM_MAJOR_FILE)
        major = judge_major(labels.get(LABEL_CHROMIUM_MAJOR, ''), recorded, platform)
    finally:
        if container:
            try:
                engine.run('rm', '-f', container)
            except Failed:
                pass
        if network:
            try:
                engine.run('network', 'rm', network)
            except Failed:
                pass
    return major, rms


def main(argv=None, engine=None):
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument('targets', nargs='+', metavar='PLATFORM=IMAGE')
    parser.add_argument('--seccomp', default=str(
        pathlib.Path(__file__).resolve().parent.parent / 'internal' / 'browserruntime' / 'seccomp.json'))
    args = parser.parse_args(argv)
    engine = engine or Engine()
    failures, majors = [], {}
    seen = set()
    for target in args.targets:
        platform, _, image = target.partition('=')
        name = 'browser-runtime-canary-' + platform.replace('/', '-') + '-' + secrets.token_hex(8)
        try:
            parse_platform(platform)
            if platform in seen:
                raise Failed(f'{platform}: given more than once')
            seen.add(platform)
            if not image:
                raise Failed(f'{platform}: no image given')
            major, rms = validate(engine, image, platform, args.seccomp, name)
        except Failed as err:
            failures.append(str(err))
            continue
        majors[platform] = major
        print(f'{platform}: ok (chromium {major}, canary {rms:.1f} dBFS)')
    try:
        judge_majors(majors)
    except Failed as err:
        failures.append(str(err))
    for failure in failures:
        print(f'FAIL {failure}', file=sys.stderr)
    return 1 if failures else 0


if __name__ == '__main__':
    sys.exit(main())
