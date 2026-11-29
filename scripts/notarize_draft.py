"""Local macOS Developer ID signing for a verified unsigned draft.

Called only by the maintainer Apple-only path, after the CI asset and receipt
checks. This module never reads a credential or creates a notary profile.
"""

import json
import hashlib
import pathlib
import re
import tarfile
import tempfile
import zipfile


class Refused(Exception):
    """A fixed operator-facing refusal without command output."""


def require(condition, message):
    if not condition:
        raise Refused(message)


def valid_profile(profile):
    require(re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9._-]{0,63}', profile), 'invalid notary profile')
    return profile


def login_identity(runner):
    """Select exactly one valid Developer ID Application identity in login."""
    keychain = runner.run(['security', 'login-keychain', '-d', 'user']).strip().strip('"')
    require(keychain and pathlib.Path(keychain).is_absolute(), 'login keychain is unavailable')
    listing = runner.run(['security', 'find-identity', '-v', '-p', 'codesigning', keychain])
    matches = re.findall(
        r'^\s*\d+\)\s+([0-9A-Fa-f]{40})\s+"Developer ID Application: [^"\n]+"',
        listing,
        re.MULTILINE,
    )
    require(len(matches) == 1, 'expected one Developer ID Application identity in login keychain')
    return keychain, matches[0]


def notarize_archive(runner, archive_path, profile, keychain, identity):
    """Replace one single-binary tarball with its signed, accepted Mach-O."""
    require(archive_path.is_file() and not archive_path.is_symlink(), 'macOS archive is unavailable')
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
             '--options', 'runtime', '--timestamp', str(binary)],
            timeout=300,
        )
        runner.run(['codesign', '--verify', '--strict', str(binary)], timeout=120)
        submission = temporary / 'notary.zip'
        with zipfile.ZipFile(submission, 'w', compression=zipfile.ZIP_DEFLATED) as bundle:
            bundle.write(binary, 'citadel')
        raw = runner.run(
            ['xcrun', 'notarytool', 'submit', str(submission), '--keychain-profile', profile,
             '--wait', '--output-format', 'json'],
            timeout=3600,
        )
        try:
            outcome = json.loads(raw)
        except (ValueError, TypeError) as error:
            raise Refused('notary response was invalid') from error
        require(isinstance(outcome, dict) and outcome.get('status') == 'Accepted',
                'notary submission was not accepted')
        submission_id = outcome.get('id')
        require(isinstance(submission_id, str) and re.fullmatch(
            r'[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}', submission_id),
            'notary submission id is invalid')
        runner.run(['codesign', '--verify', '--strict', str(binary)], timeout=120)
        # A bare Mach-O in tar.gz cannot be stapled. Gatekeeper finds the
        # accepted ticket online; refuse if that assessment is unavailable.
        runner.run(['spctl', '--assess', '--type', 'execute', str(binary)], timeout=120)
        replacement = archive_path.with_name(archive_path.name + '.notarized')
        with tarfile.open(replacement, 'w:gz') as archive:
            member = tarfile.TarInfo('citadel')
            member.size = binary.stat().st_size
            member.mode = 0o755
            # Never export the operator's account name, uid or file times.
            with binary.open('rb') as source:
                archive.addfile(member, source)
        replacement.replace(archive_path)
        with binary.open('rb') as signed:
            binary_digest = hashlib.file_digest(signed, 'sha256').hexdigest()
        return {
            'notary_submission_id': submission_id,
            'notary_status': 'Accepted',
            'codesign_verified': True,
            'hardened_runtime': True,
            'timestamp_requested': True,
            'spctl_accepted': True,
            'binary_sha256': binary_digest,
        }


def notarize_archives(runner, directory, tag, profile='citadel-notary'):
    valid_profile(profile)
    keychain, identity = login_identity(runner)
    results = {}
    for arch in ('amd64', 'arm64'):
        results[arch] = notarize_archive(
            runner, directory / f'citadel_{tag}_darwin_{arch}.tar.gz',
            profile, keychain, identity,
        )
    return results
