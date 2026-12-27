"""Local macOS Developer ID signing for a verified unsigned draft.

Called only by the maintainer Apple-only path, after the CI asset and receipt
checks. This module never reads a credential or creates a notary profile.
"""

import json
import hashlib
import os
import pathlib
import re
import shutil
import stat
import struct
import sys
import tarfile
import tempfile
import zipfile


class Refused(Exception):
    """A fixed operator-facing refusal without command output."""


def require(condition, message):
    if not condition:
        raise Refused(message)


def macho_signature(binary, size, arch):
    """Read bounded thin Mach-O signing structure and return its team ID.

    This does NOT authenticate CMS, certificates, code-page hashes, timestamps
    or notarization. Native Apple verification and the pinned receipt remain
    required. Layout references: Apple's xnu EXTERNAL_HEADERS/mach-o/loader.h
    and osfmk/kern/cs_blobs.h. No input bytes are executed or echoed.
    """
    require(arch in ('amd64', 'arm64') and 32 <= size <= 512 << 20,
            'unsupported Mach-O input')
    def read_at(offset, count):
        require(0 <= offset <= size and 0 <= count <= size - offset,
                'Mach-O extent is invalid')
        binary.seek(offset)
        data = binary.read(count)
        require(len(data) == count, 'Mach-O data is truncated')
        return data
    header = struct.unpack('<8I', read_at(0, 32))
    require(header[0] == 0xfeedfacf and header[1] == {'amd64': 0x1000007, 'arm64': 0x100000c}[arch]
            and header[3] == 2, 'unsupported Mach-O executable')
    count, extent = header[4:6]
    require(0 < count <= 4096 and count * 8 <= extent <= 1 << 20,
            'Mach-O load-command bound exceeded')
    commands = read_at(32, extent)
    cursor, signature = 0, None
    for _ in range(count):
        require(cursor + 8 <= len(commands), 'Mach-O command is truncated')
        kind, length = struct.unpack_from('<2I', commands, cursor)
        require(length >= 8 and length % 8 == 0 and length <= len(commands) - cursor,
                'Mach-O command length is invalid')
        if kind == 0x1d:
            require(signature is None and length == 16, 'ambiguous Mach-O signature command')
            signature = struct.unpack_from('<2I', commands, cursor + 8)
        cursor += length
    require(cursor == len(commands) and signature is not None, 'Mach-O signature is missing')
    offset, length = signature
    require(offset >= 32 + extent and 12 <= length <= 16 << 20,
            'Mach-O signature bound exceeded')
    blob = read_at(offset, length)
    magic, used, slots = struct.unpack_from('>3I', blob)
    require(magic == 0xfade0cc0 and 0 < slots <= 64 and 12 + slots * 8 <= used <= len(blob),
            'invalid Mach-O signature container')
    indexes, spans = {}, []
    for index in range(slots):
        kind, start = struct.unpack_from('>2I', blob, 12 + index * 8)
        require(kind not in indexes and 12 + slots * 8 <= start <= used - 8,
                'invalid Mach-O signature index')
        child_magic, child_length = struct.unpack_from('>2I', blob, start)
        require(8 <= child_length <= used - start, 'invalid Mach-O signature blob')
        indexes[kind] = (child_magic, start, child_length)
        spans.append((start, start + child_length))
    spans.sort()
    require(all(spans[i - 1][1] <= spans[i][0] for i in range(1, len(spans))),
            'overlapping Mach-O signature blobs')
    require(0 in indexes and 0x10000 in indexes, 'Mach-O certificate signature is missing')
    cms_magic, _, cms_length = indexes[0x10000]
    require(cms_magic == 0xfade0b01 and cms_length > 8, 'Mach-O CMS signature slot is empty')
    teams = []
    for kind, (child_magic, start, length) in indexes.items():
        if kind != 0 and not 0x1000 <= kind < 0x1005:
            continue
        require(child_magic == 0xfade0c02 and length >= 52, 'invalid Mach-O code directory')
        directory = memoryview(blob)[start:start + length]
        version, flags, hashes, identity, special, pages, code_limit = struct.unpack_from('>7I', directory, 8)
        minimum = {0x20200: 52, 0x20300: 64, 0x20400: 88, 0x20500: 96, 0x20600: 108}.get(version)
        require(minimum is not None and length >= minimum and not flags & 2 and flags & 0x10000,
                'unsupported or ad-hoc Mach-O code directory')
        hash_size, hash_type, _, page_size = struct.unpack_from('>4B', directory, 36)
        require(hash_size == {1: 20, 2: 32, 3: 20, 4: 48}.get(hash_type) and page_size <= 31,
                'unsupported Mach-O hash layout')
        require(struct.unpack_from('>I', directory, 44)[0] == 0, 'unsupported Mach-O scatter layout')
        if version >= 0x20300:
            wide_limit = struct.unpack_from('>Q', directory, 56)[0]
            code_limit = wide_limit or code_limit
        require(32 + extent <= code_limit <= offset, 'Mach-O code range is inconsistent')
        page_bytes = (1 << page_size) if page_size else code_limit
        require(pages == (code_limit + page_bytes - 1) // page_bytes,
                'Mach-O code range is inconsistent')
        strings_end = hashes - special * hash_size
        require(minimum <= strings_end <= hashes and hashes + pages * hash_size <= length,
                'Mach-O code hashes exceed their directory')
        team_offset = struct.unpack_from('>I', directory, 48)[0]
        require(minimum <= identity < strings_end and minimum <= team_offset < strings_end,
                'Mach-O identifier offset is invalid')
        identifier = bytes(directory[identity:min(identity + 257, strings_end)])
        require(0 < identifier.find(b'\0') <= 256, 'Mach-O identifier is invalid')
        team = bytes(directory[team_offset:min(team_offset + 11, strings_end)])
        require(re.fullmatch(rb'[A-Z0-9]{10}\x00', team) is not None, 'Mach-O team ID is invalid')
        teams.append(team[:-1].decode('ascii'))
    require(teams and len(set(teams)) == 1, 'Mach-O signing team is ambiguous')
    return teams[0]


def valid_profile(profile):
    require(re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9._-]{0,63}', profile), 'invalid notary profile')
    return profile


def login_keychain(runner):
    """Find the current user's regular login keychain without unlocking it."""
    keychain = ''
    # Some macOS versions refuse a domain on login-keychain. These are two
    # bounded read-only discovery queries, not retries of a signing effect.
    for command in (['security', 'login-keychain'],
                    ['security', 'default-keychain', '-d', 'user']):
        try:
            keychain = runner.run(command).strip().strip('"')
        except Exception:
            # The injected runner owns its exception type. Never surface its
            # raw diagnostic; failed discovery ends in the fixed refusal below.
            keychain = ''
        if keychain:
            break
    path = pathlib.Path(keychain)
    require(keychain and path.is_absolute() and path.name == 'login.keychain-db',
            'login keychain is unavailable')
    try:
        info = path.lstat()
    except OSError:
        raise Refused('login keychain is unavailable') from None
    require(stat.S_ISREG(info.st_mode) and info.st_uid == os.getuid(),
            'login keychain is unavailable')
    return keychain


def signing_keychain_path():
    """Use one per-user path independent of checkout and shell HOME."""
    import pwd
    return (pathlib.Path(pwd.getpwuid(os.getuid()).pw_dir)
            / 'Library/Keychains/citadel-signing.keychain-db')


def selected_keychain(runner):
    """Prefer the dedicated signing keychain; missing alone permits login."""
    path = signing_keychain_path()
    try:
        info = path.lstat()
    except FileNotFoundError:
        print('Signing keychain absent; using login keychain for this release.',
              file=sys.stderr)
        return login_keychain(runner)
    except OSError:
        raise Refused('signing keychain is unavailable') from None
    require(stat.S_ISREG(info.st_mode) and info.st_uid == os.getuid(),
            'signing keychain is unavailable')
    return str(path)


def notary_keychain_args(keychain):
    """Choose where notarytool looks up the stored profile.

    Always the default credential search: the user's keychain search list,
    which holds the login keychain and, once set up, the dedicated signing
    keychain (scripts/setup-macos-signing-keychain.sh appends it). The
    profile is found wherever `notarytool store-credentials` saved it, so
    moving the signing identity to the dedicated keychain does not force the
    notary credentials to be entered again. `keychain` is the signing
    keychain and is accepted only so callers keep one call shape.
    """
    del keychain
    return []


def login_identity(runner, keychain=None):
    """Select exactly one valid Developer ID Application identity in a keychain."""
    if keychain is None:
        keychain = login_keychain(runner)
    listing = runner.run(['security', 'find-identity', '-v', '-p', 'codesigning', keychain])
    matches = re.findall(
        r'^\s*\d+\)\s+([0-9A-Fa-f]{40})\s+"Developer ID Application: [^"\n]+"',
        listing,
        re.MULTILINE,
    )
    reason = ('expected one Developer ID Application identity in login keychain'
              if pathlib.Path(keychain).name == 'login.keychain-db' else
              'expected one Developer ID Application identity in selected keychain')
    require(len(matches) == 1, reason)
    return keychain, matches[0]


def notarize_archive(runner, archive_path, profile, keychain, identity):
    """Replace one single-binary tarball with its signed, accepted Mach-O."""
    require(archive_path.is_file() and not archive_path.is_symlink(), 'macOS archive is unavailable')
    arch = next((value for value in ('amd64', 'arm64')
                 if archive_path.name.endswith(f'_darwin_{value}.tar.gz')), None)
    require(arch is not None, 'unsupported macOS archive name')
    with tempfile.TemporaryDirectory(prefix='citadel-notary-') as temporary:
        temporary = pathlib.Path(temporary)
        binary = temporary / 'citadel'
        with tarfile.open(archive_path, 'r:gz') as archive:
            members = archive.getmembers()
            require(
                len(members) == 1
                and members[0].name == 'citadel'
                and members[0].isfile()
                and 0 < members[0].size <= (512 << 20),
                'macOS archive has an unexpected member',
            )
            source = archive.extractfile(members[0])
            require(source is not None, 'macOS archive could not be read')
            with binary.open('xb') as output:
                remaining = members[0].size
                while remaining:
                    block = source.read(min(65536, remaining))
                    require(block, 'macOS archive is truncated')
                    output.write(block)
                    remaining -= len(block)
        binary.chmod(0o755)
        runner.run(
            ['codesign', '--force', '--sign', identity, '--keychain', keychain,
             '--identifier', 'citadel',
             '--options', 'runtime', '--timestamp', str(binary)],
            timeout=300,
        )
        runner.run(['codesign', '--verify', '--strict', '--verbose=2', str(binary)], timeout=120)
        submission = temporary / 'notary.zip'
        with zipfile.ZipFile(submission, 'w', compression=zipfile.ZIP_DEFLATED) as bundle:
            bundle.write(binary, 'citadel')
        raw = runner.run(
            ['xcrun', 'notarytool', 'submit', str(submission), '--keychain-profile', profile,
             *notary_keychain_args(keychain), '--wait', '--output-format', 'json'],
            timeout=3600,
        )
        def unique(pairs):
            result = {}
            for key, value in pairs:
                if key in result:
                    raise ValueError
                result[key] = value
            return result
        try:
            outcome = json.loads(raw, object_pairs_hook=unique)
        except (ValueError, TypeError):
            raise Refused('notary response was invalid') from None
        require(isinstance(outcome, dict) and outcome.get('status') == 'Accepted',
                'notary submission was not accepted')
        submission_id = outcome.get('id')
        require(isinstance(submission_id, str) and re.fullmatch(
            r'[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}', submission_id),
            'notary submission id is invalid')
        runner.run(['codesign', '--verify', '--strict', '--verbose=2', str(binary)], timeout=120)
        # Bare Mach-O files cannot be stapled or assessed as app bundles.
        # Require the online notarization ticket, not merely a valid signature.
        try:
            runner.run(['codesign', '--verify', '--strict', '-R=notarized',
                        '--check-notarization', str(binary)], timeout=120)
        except Exception:
            raise Refused('CLI notarization assessment failed') from None
        with binary.open('rb') as signed:
            team_id = macho_signature(signed, binary.stat().st_size, arch)
            signed.seek(0)
            binary_digest = hashlib.file_digest(signed, 'sha256').hexdigest()
        replacement = archive_path.with_name(archive_path.name + '.notarized')
        with tarfile.open(replacement, 'w:gz') as archive:
            member = tarfile.TarInfo('citadel')
            member.size = binary.stat().st_size
            member.mode = 0o755
            # Never export the operator's account name, uid or file times.
            with binary.open('rb') as source:
                archive.addfile(member, source)
        replacement.replace(archive_path)
        return {
            'notary_submission_id': submission_id,
            'notary_status': 'Accepted',
            'codesign_verified': True,
            'hardened_runtime': True,
            'timestamp_requested': True,
            'codesign_notarization_verified': True,
            'binary_sha256': binary_digest,
            'team_id': team_id,
        }


def notarize_archives(runner, directory, tag, profile='citadel-notary'):
    valid_profile(profile)
    keychain, identity = login_identity(runner, selected_keychain(runner))
    results = {}
    for arch in ('amd64', 'arm64'):
        results[arch] = notarize_archive(
            runner, directory / f'citadel_{tag}_darwin_{arch}.tar.gz',
            profile, keychain, identity,
        )
    return results


def archive_binary(archive_path):
    """Read the sole bounded CLI member from a Darwin release archive."""
    require(archive_path.is_file() and not archive_path.is_symlink(),
            'macOS archive is unavailable')
    with tarfile.open(archive_path, 'r:gz') as archive:
        members = archive.getmembers()
        require(len(members) == 1 and members[0].name == 'citadel'
                and members[0].isfile() and 32 <= members[0].size <= 512 << 20,
                'macOS archive has an unexpected member')
        with archive.extractfile(members[0]) as source:
            data = source.read((512 << 20) + 1)
        require(len(data) == members[0].size, 'macOS archive is truncated')
        return data


def accepted_submission(runner, path, profile, keychain):
    raw = runner.run(
        ['xcrun', 'notarytool', 'submit', str(path), '--keychain-profile', profile,
         *notary_keychain_args(keychain), '--wait', '--output-format', 'json'],
        timeout=3600,
    )
    def unique(pairs):
        result = {}
        for key, value in pairs:
            require(key not in result, 'notary response was invalid')
            result[key] = value
        return result
    try:
        outcome = json.loads(raw, object_pairs_hook=unique)
    except (ValueError, TypeError):
        raise Refused('notary response was invalid') from None
    require(isinstance(outcome, dict) and outcome.get('status') == 'Accepted',
            'notary submission was not accepted')
    submission_id = outcome.get('id')
    require(isinstance(submission_id, str) and re.fullmatch(
        r'[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}', submission_id),
        'notary submission id is invalid')
    return submission_id


def app_executable(app, name):
    """Refuse links at every bundle component before reading or replacing code."""
    path = app
    for component in ('Contents', 'MacOS', name):
        path = path / component
        require(not path.is_symlink(), 'macOS app executable path contains a symlink')
    require(path.is_file(), 'macOS app executables are unavailable')
    try:
        path.resolve(strict=True).relative_to(app.resolve(strict=True))
    except (OSError, ValueError, RuntimeError):
        raise Refused('macOS app executable escapes the bundle') from None
    return path


def notarize_dmg(runner, dmg_path, unsigned_binary_sha256, signed_binary, profile,
                 keychain, identity, team_id):
    """Sign and staple the app, then sign, notarize and staple its disk image."""
    require(dmg_path.is_file() and not dmg_path.is_symlink() and dmg_path.stat().st_size > 0,
            'macOS disk image is unavailable')
    with tempfile.TemporaryDirectory(prefix='citadel-dmg-notary-') as temporary:
        temporary = pathlib.Path(temporary)
        mount = temporary / 'mount'
        mount.mkdir()
        contents = temporary / 'contents'
        contents.mkdir()
        runner.run(['hdiutil', 'attach', '-readonly', '-nobrowse', '-noautoopen',
                    '-mountpoint', str(mount), str(dmg_path)], timeout=300)
        try:
            source_app = mount / 'Citadel.app'
            require(source_app.is_dir() and not source_app.is_symlink(),
                    'macOS disk image has no regular app bundle')
            shutil.copytree(source_app, contents / 'Citadel.app', symlinks=True)
        finally:
            runner.run(['hdiutil', 'detach', str(mount)], timeout=300)
        app = contents / 'Citadel.app'
        helper = app_executable(app, 'citadel')
        desktop = app_executable(app, 'citadel-desktop')
        with helper.open('rb') as file:
            require(hashlib.file_digest(file, 'sha256').hexdigest() == unsigned_binary_sha256,
                    'bundled helper differs from the CI Darwin archive')
        helper.write_bytes(signed_binary)
        helper.chmod(0o755)
        sign = ['codesign', '--force', '--sign', identity, '--keychain', keychain,
                '--options', 'runtime', '--timestamp']
        runner.run([*sign, str(desktop)], timeout=300)
        runner.run([*sign, str(app)], timeout=300)
        runner.run(['codesign', '--verify', '--deep', '--strict', '--verbose=2', str(app)],
                   timeout=120)
        app_zip = temporary / 'app.zip'
        runner.run(['ditto', '-c', '-k', '--sequesterRsrc', '--keepParent',
                    str(app), str(app_zip)], timeout=300)
        app_submission = accepted_submission(runner, app_zip, profile, keychain)
        runner.run(['xcrun', 'stapler', 'staple', str(app)], timeout=300)
        runner.run(['xcrun', 'stapler', 'validate', str(app)], timeout=120)
        runner.run(['codesign', '--verify', '--deep', '--strict', '--verbose=2', str(app)],
                   timeout=120)
        runner.run(['spctl', '--assess', '--type', 'execute', str(app)], timeout=120)
        os.symlink('/Applications', contents / 'Applications')
        replacement = temporary / 'signed.dmg'
        runner.run(['hdiutil', 'create', '-volname', 'Citadel', '-srcfolder', str(contents),
                    '-format', 'UDZO', '-ov', '-o', str(replacement)], timeout=600)
        require(replacement.is_file() and replacement.stat().st_size > 0,
                'signed macOS disk image was not created')
        runner.run(['codesign', '--force', '--sign', identity, '--keychain', keychain,
                    '--timestamp', str(replacement)], timeout=300)
        runner.run(['codesign', '--verify', '--strict', '--verbose=2', str(replacement)],
                   timeout=120)
        dmg_submission = accepted_submission(runner, replacement, profile, keychain)
        runner.run(['xcrun', 'stapler', 'staple', str(replacement)], timeout=300)
        runner.run(['xcrun', 'stapler', 'validate', str(replacement)], timeout=120)
        runner.run(['codesign', '--verify', '--strict', '--verbose=2', str(replacement)],
                   timeout=120)
        replacement.replace(dmg_path)
        return {
            'bundled_binary_sha256': hashlib.sha256(signed_binary).hexdigest(),
            'app_notary_submission_id': app_submission,
            'dmg_notary_submission_id': dmg_submission,
            'app_notary_status': 'Accepted', 'dmg_notary_status': 'Accepted',
            'app_codesign_verified': True, 'dmg_codesign_verified': True,
            'app_stapled': True, 'dmg_stapled': True, 'app_assessed': True,
            'hardened_runtime': True, 'timestamp_requested': True, 'team_id': team_id,
        }


def notarize_release_assets(runner, directory, tag, profile='citadel-notary'):
    valid_profile(profile)
    keychain, identity = login_identity(runner, selected_keychain(runner))
    archives, dmgs = {}, {}
    for arch in ('amd64', 'arm64'):
        archive_path = directory / f'citadel_{tag}_darwin_{arch}.tar.gz'
        unsigned_digest = hashlib.sha256(archive_binary(archive_path)).hexdigest()
        archives[arch] = notarize_archive(runner, archive_path, profile, keychain, identity)
        signed_binary = archive_binary(archive_path)
        require(hashlib.sha256(signed_binary).hexdigest() == archives[arch]['binary_sha256'],
                'signed macOS archive changed before disk image signing')
        dmgs[arch] = notarize_dmg(
            runner, directory / f'citadel_{tag}_darwin_{arch}.dmg', unsigned_digest,
            signed_binary, profile, keychain, identity, archives[arch]['team_id'])
    return {'darwin': archives, 'dmg': dmgs}
