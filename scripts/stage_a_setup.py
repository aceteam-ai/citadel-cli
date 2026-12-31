#!/usr/bin/env python3
"""Install, inspect and remove the per-user stage A LaunchAgent.

This helper never accepts a credential on its command line. The signing
keychain password lives in a login-keychain item and is sent to security's
interactive input, not a child process argument. The keychain is a convenience
for unattended GUI-session runs, not isolation from the same macOS user.
"""

import getpass
import hashlib
import importlib.util
import json
import os
import pathlib
import plistlib
import pwd
import re
import secrets
import shlex
import stat
import subprocess
import sys
import tempfile
from xml.sax.saxutils import escape

LABEL = 'ai.citadel.release-stage-a'
PROFILE = 'citadel-notary'
SERVICE = 'ai.citadel.release-stage-a.keychain-password'
STATE_NAME = '.citadel-stage-a'
ATTEST_NAME = 'stage-a-attestation-ed25519.pem'
PUBLIC_NAME = 'stage-a-attestation-ed25519.pub.pem'
MAX_LOG = 256 << 10


class SetupError(Exception):
    pass


def require(condition, reason):
    if not condition:
        raise SetupError(reason)


def run(argv, *, input_bytes=None, capture=False, env=None):
    result = subprocess.run(argv, input=input_bytes, stdout=subprocess.PIPE,
                            stderr=subprocess.DEVNULL, check=False, env=env)
    require(result.returncode == 0, f'{argv[0]} step failed')
    return result.stdout if capture else b''


def security_input(command):
    """Pass an entire security command on stdin; suppress its echoed output."""
    require(not any(char in command for char in '\n\r\0'),
            'security command contains a control character')
    run(['security', '-i'], input_bytes=(command + '\n').encode())


def quoted(value):
    return shlex.quote(str(value))


def home():
    return pathlib.Path(pwd.getpwuid(os.getuid()).pw_dir)


def username():
    return pwd.getpwuid(os.getuid()).pw_name


def root():
    return pathlib.Path(__file__).resolve().parent.parent


def agent_environment():
    """Use the runner's scrubbed environment when inspecting stored gh auth."""
    spec = importlib.util.spec_from_file_location(
        'stage_a_agent_for_setup', pathlib.Path(__file__).with_name('stage_a_agent.py'))
    agent = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(agent)
    return agent.scrubbed_env()


def paths():
    base = home()
    state = base / STATE_NAME
    return {
        'state': state,
        'logs': state / 'logs',
        'manifest': state / 'setup.json',
        'plist': base / 'Library/LaunchAgents' / (LABEL + '.plist'),
        'keychain': base / 'Library/Keychains/citadel-signing.keychain-db',
        'login': base / 'Library/Keychains/login.keychain-db',
        'attest': base / '.config/citadel-release' / ATTEST_NAME,
        'public': base / '.config/citadel-release' / PUBLIC_NAME,
    }


def private_dir(path):
    path.mkdir(mode=0o700, parents=True, exist_ok=True)
    info = path.lstat()
    require(stat.S_ISDIR(info.st_mode) and info.st_uid == os.getuid()
            and not info.st_mode & 0o077, 'setup directory is not private')


def save_manifest(p, data):
    descriptor, temporary = tempfile.mkstemp(prefix='.setup-', dir=p['state'])
    try:
        with os.fdopen(descriptor, 'w', encoding='utf-8') as file:
            json.dump(data, file, sort_keys=True)
            file.write('\n')
            file.flush()
            os.fsync(file.fileno())
        os.replace(temporary, p['manifest'])
    finally:
        if os.path.exists(temporary):
            os.unlink(temporary)


def write_pin(path, digest):
    descriptor, temporary = tempfile.mkstemp(prefix='.pin-', dir=path.parent)
    try:
        with os.fdopen(descriptor, 'w', encoding='ascii') as file:
            os.fchmod(file.fileno(), 0o600)
            file.write(digest + '\n')
            file.flush()
            os.fsync(file.fileno())
        os.replace(temporary, path)
    finally:
        if os.path.exists(temporary):
            os.unlink(temporary)


def load_manifest(p):
    if not p['manifest'].exists():
        return {'steps': []}
    info = p['manifest'].lstat()
    require(stat.S_ISREG(info.st_mode) and info.st_uid == os.getuid()
            and not info.st_mode & 0o077, 'setup record is not private')
    data = json.loads(p['manifest'].read_text())
    require(isinstance(data, dict) and isinstance(data.get('steps'), list),
            'setup record is invalid')
    return data


def mark(p, data, step):
    data['steps'].append(step)
    save_manifest(p, data)


def search_list():
    lines = run(['security', 'list-keychains', '-d', 'user'], capture=True).decode().splitlines()
    return [line.strip().strip('"') for line in lines if line.strip()]


def identity_count(keychain):
    listing = run(['security', 'find-identity', '-v', '-p', 'codesigning', str(keychain)],
                  capture=True).decode()
    return len(re.findall(r'"Developer ID Application: ', listing))


def check_keychain(path):
    info = path.lstat()
    require(stat.S_ISREG(info.st_mode) and info.st_uid == os.getuid()
            and not info.st_mode & 0o022, 'signing keychain is not owner-controlled')


def stored_password(p):
    return run(['security', 'find-generic-password', '-a', username(),
                '-s', SERVICE, '-w', str(p['login'])], capture=True).decode().rstrip('\n')


def unlock(p):
    password = stored_password(p)
    require(password and re.fullmatch(r'[A-Za-z0-9_-]+', password),
            'stored signing keychain password is invalid')
    security_input(f'unlock-keychain -p {password} {quoted(p["keychain"])}')


def render_plist(p):
    template = (root() / 'scripts/stage-a-agent.plist.in').read_text()
    replacements = {
        '@HELPER@': root() / 'scripts/stage-a-agent.sh',
        '@STDOUT@': p['logs'] / 'launchd.stdout.log',
        '@STDERR@': p['logs'] / 'launchd.stderr.log',
    }
    for token, value in replacements.items():
        template = template.replace(token, escape(str(value)))
    payload = template.encode()
    parsed = plistlib.loads(payload)
    require(parsed['ProgramArguments'] == [str(replacements['@HELPER@']), 'run']
            and parsed['StartInterval'] == 300, 'plist template is invalid')
    return payload


def bootout(p):
    # No process is killed directly; launchd owns only this per-user job.
    result = subprocess.run(['launchctl', 'bootout', f'gui/{os.getuid()}', str(p['plist'])],
                            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    return result.returncode == 0


def install():
    p = paths()
    require(sys.platform == 'darwin' and os.getuid() != 0, 'run as a macOS GUI user')
    private_dir(p['state'])
    private_dir(p['logs'])
    data = load_manifest(p)
    steps = data['steps']
    if 'keychain' not in steps and 'existing_keychain' not in steps:
        if p['keychain'].exists():
            check_keychain(p['keychain'])
            mark(p, data, 'existing_keychain')
        else:
            password = secrets.token_urlsafe(32)
            security_input(f'create-keychain -p {password} {quoted(p["keychain"])}')
            info = p['keychain'].lstat()
            require(stat.S_ISREG(info.st_mode) and info.st_uid == os.getuid(),
                    'signing keychain was not created safely')
            os.chmod(p['keychain'], 0o600)
            check_keychain(p['keychain'])
            run(['security', 'set-keychain-settings', '-l', '-u', '-t', '7200',
                 str(p['keychain'])])
            mark(p, data, 'keychain')
            # The password is generated only once and never saved in a repo file.
            security_input('add-generic-password -a ' + quoted(username())
                           + ' -s ' + SERVICE + ' -w ' + password + ' '
                           + quoted(p['login']))
            mark(p, data, 'password_item')
    if 'password_item' not in steps and 'existing_password_item' not in steps:
        found = subprocess.run(['security', 'find-generic-password', '-a',
                                username(), '-s', SERVICE, '-w',
                                str(p['login'])], stdout=subprocess.PIPE,
                               stderr=subprocess.DEVNULL)
        if found.returncode == 0:
            mark(p, data, 'existing_password_item')
        else:
            password = getpass.getpass('Signing keychain password: ')
            require(password and re.fullmatch(r'[A-Za-z0-9_-]+', password),
                    'use an alphanumeric signing keychain password')
            security_input('add-generic-password -a ' + quoted(username())
                           + ' -s ' + SERVICE + ' -w ' + password + ' '
                           + quoted(p['login']))
            mark(p, data, 'password_item')
    unlock(p)
    if 'existing_keychain' in steps:
        require(identity_count(p['keychain']) == 1,
                'existing signing keychain must hold one identity')
    if 'search_list' not in steps:
        current = search_list()
        data['added_signing_keychain'] = (data.get('added_signing_keychain', False)
                                          or str(p['keychain']) not in current)
        save_manifest(p, data)
        if str(p['keychain']) not in current:
            run(['security', 'list-keychains', '-d', 'user', '-s', *current,
                 str(p['keychain'])])
        mark(p, data, 'search_list')
    if 'identity' not in steps and 'existing_keychain' not in steps:
        identity_file = pathlib.Path(input('Path to Developer ID .p12: ')).expanduser()
        require(identity_file.is_file(), 'identity file is unavailable')
        passphrase = getpass.getpass('Identity export passphrase: ')
        security_input('import ' + quoted(identity_file) + ' -k '
                       + quoted(p['keychain']) + ' -f pkcs12 -P '
                       + quoted(passphrase) + ' -T /usr/bin/codesign')
        require(identity_count(p['keychain']) == 1, 'expected one signing identity')
        mark(p, data, 'identity')
    if 'partition' not in steps and 'existing_keychain' not in steps:
        security_input('set-key-partition-list -S apple-tool:,apple:,codesign: '
                       '-s -k ' + stored_password(p) + ' ' + quoted(p['keychain']))
        mark(p, data, 'partition')
    if 'notary' not in steps:
        status = subprocess.run(['xcrun', 'notarytool', 'history', '--keychain-profile',
                                 PROFILE], stdout=subprocess.DEVNULL,
                                stderr=subprocess.DEVNULL)
        if status.returncode:
            require('keychain' in steps,
                    'existing signing keychain needs a working notary profile')
            key_file = pathlib.Path(input('Path to App Store Connect .p8: ')).expanduser()
            require(key_file.is_file(), 'notary key file is unavailable')
            key_id = input('App Store Connect key ID: ').strip()
            issuer = input('App Store Connect issuer ID: ').strip()
            require(re.fullmatch(r'[A-Z0-9]{10}', key_id) and
                    re.fullmatch(r'[0-9a-fA-F-]{36}', issuer),
                    'notary key identifiers are invalid')
            run(['xcrun', 'notarytool', 'store-credentials', PROFILE, '--key',
                 str(key_file), '--key-id', key_id, '--issuer', issuer,
                 '--keychain', str(p['keychain'])])
            mark(p, data, 'notary')
    if 'gh_token' not in steps and 'existing_gh_auth' not in steps:
        auth_env = agent_environment()
        status = subprocess.run(['gh', 'auth', 'status', '--hostname', 'github.com'],
                                env=auth_env, stdout=subprocess.DEVNULL,
                                stderr=subprocess.DEVNULL)
        if status.returncode:
            token = getpass.getpass('Fine-grained GitHub token: ')
            require(token, 'GitHub token is required')
            run(['gh', 'auth', 'login', '--hostname', 'github.com', '--with-token'],
                input_bytes=(token + '\n').encode(), env=auth_env)
            account = run(['gh', 'api', 'user', '--jq', '.login'],
                          capture=True, env=auth_env).decode().strip()
            require(re.fullmatch(r'[A-Za-z0-9-]{1,39}', account),
                    'stored GitHub account is invalid')
            stored = run(['gh', 'auth', 'token', '--hostname', 'github.com',
                          '--user', account], capture=True, env=auth_env).decode().strip()
            require(stored == token, 'stored GitHub credential differs from the supplied token')
            data['github_account'] = account
            data['github_token_sha256'] = hashlib.sha256(stored.encode()).hexdigest()
            mark(p, data, 'gh_token')
        else:
            mark(p, data, 'existing_gh_auth')
    if 'attestation' not in steps and not p['attest'].exists():
        private_dir(p['attest'].parent)
        old_umask = os.umask(0o077)
        try:
            run(['openssl', 'genpkey', '-algorithm', 'Ed25519', '-out', str(p['attest'])])
        finally:
            os.umask(old_umask)
        public = run(['openssl', 'pkey', '-in', str(p['attest']), '-pubout'], capture=True)
        with open(p['public'], 'xb') as file:
            file.write(public)
        os.chmod(p['public'], 0o600)
        mark(p, data, 'attestation')
    elif p['attest'].exists():
        for key in (p['attest'], p['public']):
            info = key.lstat()
            require(stat.S_ISREG(info.st_mode) and info.st_uid == os.getuid()
                    and not info.st_mode & 0o077, 'attestation key is not private')
    if 'pin' not in steps and 'existing_pin' not in steps:
        digest = run([sys.executable, '-I', '-B', str(root() / 'scripts/stage_a_agent.py'),
                      'pin-digest', str(root())], capture=True).decode().strip()
        require(re.fullmatch(r'[0-9a-f]{64}', digest), 'release-script pin failed')
        pin_file = p['state'] / 'release-scripts.pin'
        if pin_file.exists():
            require(pin_file.read_text().strip() == digest,
                    'existing release-script pin differs; review before install')
            mark(p, data, 'existing_pin')
        else:
            write_pin(pin_file, digest)
            mark(p, data, 'pin')
    if 'plist' not in steps:
        p['plist'].parent.mkdir(mode=0o700, parents=True, exist_ok=True)
        with open(p['plist'], 'xb') as file:
            file.write(render_plist(p))
        try:
            run(['launchctl', 'bootstrap', f'gui/{os.getuid()}', str(p['plist'])])
        except SetupError:
            p['plist'].unlink()
            raise
        mark(p, data, 'plist')
    print('Stage A installed but disabled. Run pin, preflight, then enable.')


def uninstall():
    p = paths()
    require(sys.platform == 'darwin' and os.getuid() != 0, 'run as a macOS GUI user')
    data = load_manifest(p)
    while data['steps']:
        step = data['steps'][-1]
        if step == 'enabled':
            (p['state'] / 'enabled').unlink(missing_ok=True)
        elif step == 'plist':
            if not bootout(p):
                loaded = subprocess.run(['launchctl', 'print',
                                         f'gui/{os.getuid()}/{LABEL}'],
                                        stdout=subprocess.DEVNULL,
                                        stderr=subprocess.DEVNULL)
                require(loaded.returncode != 0,
                        'LaunchAgent is still loaded; stop it before uninstall')
            p['plist'].unlink(missing_ok=True)
        elif step == 'pin':
            (p['state'] / 'release-scripts.pin').unlink(missing_ok=True)
        elif step == 'attestation':
            p['public'].unlink(missing_ok=True)
            p['attest'].unlink(missing_ok=True)
        elif step == 'gh_token':
            account = data.get('github_account')
            fingerprint = data.get('github_token_sha256')
            require(isinstance(account, str) and
                    re.fullmatch(r'[A-Za-z0-9-]{1,39}', account) and
                    isinstance(fingerprint, str) and
                    re.fullmatch(r'[0-9a-f]{64}', fingerprint),
                    'stored GitHub account is missing; reconcile it manually')
            auth_env = agent_environment()
            stored = run(['gh', 'auth', 'token', '--hostname', 'github.com',
                          '--user', account], capture=True, env=auth_env).decode().strip()
            require(hashlib.sha256(stored.encode()).hexdigest() == fingerprint,
                    'stored GitHub credential changed; remove it manually')
            run(['gh', 'auth', 'logout', '--hostname', 'github.com', '--user', account],
                env=auth_env)
        elif step == 'notary':
            # The helper-created profile is inside the helper-created keychain.
            require('keychain' in data['steps'], 'cannot remove profile in existing keychain')
        elif step in ('partition', 'identity'):
            require('keychain' in data['steps'], 'cannot remove identity in existing keychain')
        elif step == 'search_list':
            if data.get('added_signing_keychain'):
                current = search_list()
                remaining = [path for path in current if path != str(p['keychain'])]
                if remaining != current:
                    run(['security', 'list-keychains', '-d', 'user', '-s', *remaining])
        elif step == 'password_item':
            run(['security', 'delete-generic-password', '-a', username(),
                 '-s', SERVICE, str(p['login'])])
        elif step == 'keychain':
            run(['security', 'delete-keychain', str(p['keychain'])])
        elif step in ('existing_keychain', 'existing_gh_auth',
                      'existing_password_item', 'existing_pin'):
            pass
        else:
            raise SetupError('setup record contains an unknown step')
        data['steps'].pop()
        save_manifest(p, data)
    p['manifest'].unlink(missing_ok=True)
    print('Stage A uninstalled. Review the retained ledger and logs before removal.')


def pin():
    p = paths()
    require(p['manifest'].is_file(), 'install first')
    digest = run([sys.executable, '-I', '-B', str(root() / 'scripts/stage_a_agent.py'),
                  'pin-digest', str(root())], capture=True).decode().strip()
    require(re.fullmatch(r'[0-9a-f]{64}', digest), 'release-script pin failed')
    private_dir(p['state'])
    write_pin(p['state'] / 'release-scripts.pin', digest)
    print('Release scripts pinned.')


def enable():
    p = paths()
    data = load_manifest(p)
    require('plist' in data['steps'], 'install first')
    unlock(p)
    run(['bash', str(root() / 'scripts/stage-a-preflight.sh')])
    (p['state'] / 'enabled').touch(mode=0o600)
    if 'enabled' not in data['steps']:
        mark(p, data, 'enabled')
    print('Stage A enabled.')


def disable():
    p = paths()
    (p['state'] / 'enabled').unlink(missing_ok=True)
    print('Stage A disabled.')


def status():
    p = paths()
    data = load_manifest(p)
    print('installed' if 'plist' in data['steps'] and p['plist'].is_file() else 'not installed')
    print('enabled' if (p['state'] / 'enabled').is_file() else 'disabled')


def poll():
    p = paths()
    if not (p['state'] / 'enabled').is_file():
        return 0
    for name in ('launchd.stdout.log', 'launchd.stderr.log'):
        log = p['logs'] / name
        if log.exists() and log.stat().st_size > MAX_LOG:
            with open(log, 'wb'):
                pass
    return subprocess.run([sys.executable, '-I', '-B',
                           str(root() / 'scripts/stage_a_agent.py'), 'run'],
                          stdin=subprocess.DEVNULL).returncode


def main(argv):
    require(len(argv) == 1 and argv[0] in
            ('install', 'uninstall', 'status', 'pin', 'enable', 'disable', 'run', 'unlock'),
            'usage: stage-a-agent.sh install|uninstall|status|pin|enable|disable|run')
    command = argv[0]
    if command == 'run':
        require(sys.platform == 'darwin', 'macOS only')
        return poll()
    if command == 'unlock':
        require(sys.platform == 'darwin', 'macOS only')
        unlock(paths())
        return 0
    globals()[command]()
    return 0


if __name__ == '__main__':
    try:
        sys.exit(main(sys.argv[1:]))
    except (SetupError, OSError, ValueError, json.JSONDecodeError) as error:
        print(f'stage A setup: {error}', file=sys.stderr)
        sys.exit(1)
