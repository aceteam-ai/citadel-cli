"""Offline argument, archive, and checksum checks for macOS draft signing."""

import hashlib
import importlib.util
import io
import pathlib
import subprocess
import tarfile
import tempfile
import unittest
from unittest import mock


def load(name):
    spec = importlib.util.spec_from_file_location(name, pathlib.Path(__file__).with_name(name + '.py'))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


notary = load('notarize_draft')
release = load('release_draft')
signed_macho = load('test_release_macho_signature').signed_macho
TAG = 'v2.242.0'


class AppleCommands:
    def __init__(self, status='Accepted', arch='arm64'):
        self.calls = []
        self.status = status
        self.arch = arch

    def run(self, argv, *, timeout=60):
        self.calls.append(argv)
        if argv[:2] == ['security', 'login-keychain']:
            return '"/login.keychain-db"\n'
        if argv[:2] == ['security', 'find-identity']:
            return '  1) ' + 'A' * 40 + ' "Developer ID Application: Example"\n'
        if argv[:2] == ['codesign', '--force']:
            pathlib.Path(argv[-1]).write_bytes(signed_macho(self.arch))
        if argv[:3] == ['xcrun', 'notarytool', 'submit']:
            return '{"status":"' + self.status + '","id":"11111111-2222-3333-4444-555555555555"}'
        return ''


class DraftAssets:
    def __init__(self, directory):
        self.directory = directory
        self.calls = []
        self.assets = {
            name: (index + 1, (directory / name).read_bytes())
            for index, name in enumerate(release.archive_names(TAG) + ['checksums.txt'])
        }
        self.next_id = 100

    def api(self, path):
        self.calls.append(('api', path))
        return {
            'id': 8,
            'tag_name': TAG,
            'prerelease': False,
            'draft': True,
            'body': 'CI receipt',
            'target_commitish': 'a' * 40,
            'assets': [
                {
                    'name': name,
                    'id': asset_id,
                    'size': len(data),
                    'state': 'uploaded',
                    'digest': 'sha256:' + hashlib.sha256(data).hexdigest(),
                    'updated_at': 'fixed',
                }
                for name, (asset_id, data) in self.assets.items()
            ],
        }

    def run(self, argv, *, timeout=60):
        self.calls.append(('run', argv))
        if argv[:4] == ['gh', 'api', '--method', 'DELETE']:
            asset_id = int(argv[4].rsplit('/', 1)[1])
            name = next(name for name, value in self.assets.items() if value[0] == asset_id)
            del self.assets[name]
        elif argv[:3] == ['gh', 'release', 'upload']:
            for item in argv[4:argv.index('--repo')]:
                path = pathlib.Path(item)
                self.assets[path.name] = (self.next_id, path.read_bytes())
                self.next_id += 1
        return ''


class NotaryTests(unittest.TestCase):
    def test_wrapper_requires_apple_only_and_forwards_only_profile_and_tag(self):
        with tempfile.TemporaryDirectory() as root:
            root = pathlib.Path(root)
            wrapper = root / 'notarize-draft.sh'
            wrapper.write_bytes(pathlib.Path(__file__).with_name('notarize-draft.sh').read_bytes())
            stub = root / 'release.sh'
            stub.write_text('#!/bin/bash\nprintf "%s\\n" "$@"\n')
            stub.chmod(0o700)
            for args, expected in [
                ([TAG, '--apple-only'], ['--apple-only', TAG, 'citadel-notary']),
                ([TAG, '--apple-only', '--profile', 'alternate'], ['--apple-only', TAG, 'alternate']),
            ]:
                result = subprocess.run(['bash', str(wrapper), *args], capture_output=True, text=True, timeout=5)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(result.stdout.splitlines(), expected)
            for args in ([TAG], [TAG, '--profile', 'alternate'], [TAG, '--apple-only', '--unexpected', 'x']):
                result = subprocess.run(['bash', str(wrapper), *args], capture_output=True, text=True, timeout=5)
                self.assertNotEqual(result.returncode, 0)

    def test_failed_assessment_or_missing_submission_id_does_not_replace_archive(self):
        for failure in ('spctl', 'id'):
            with self.subTest(failure=failure), tempfile.TemporaryDirectory() as root:
                path = pathlib.Path(root) / f'citadel_{TAG}_darwin_arm64.tar.gz'
                self._archive(path, 'citadel', b'UNSIGNED')
                original = path.read_bytes()
                runner = AppleCommands()
                base = runner.run
                def run(argv, *, timeout=60):
                    if failure == 'id' and argv[:3] == ['xcrun', 'notarytool', 'submit']:
                        return '{"status":"Accepted"}'
                    if failure == 'spctl' and argv[0] == 'spctl':
                        raise notary.Refused('assessment failed')
                    return base(argv, timeout=timeout)
                with mock.patch.object(runner, 'run', side_effect=run), self.assertRaises(notary.Refused):
                    notary.notarize_archive(runner, path, 'citadel-notary', '/login.keychain-db', 'A' * 40)
                self.assertEqual(path.read_bytes(), original)

    def test_profile_argument_rejects_empty_and_shell_syntax(self):
        self.assertEqual(notary.valid_profile('citadel-notary'), 'citadel-notary')
        for value in ('', '../other', 'two words', 'x;whoami', 'x' * 65):
            with self.subTest(value=value), self.assertRaises(notary.Refused):
                notary.valid_profile(value)

    def test_login_identity_must_be_unique_in_login_keychain(self):
        runner = AppleCommands()
        self.assertEqual(notary.login_identity(runner), ('/login.keychain-db', 'A' * 40))
        self.assertEqual(runner.calls[1][-1], '/login.keychain-db')
        with mock.patch.object(runner, 'run', return_value='0 valid identities found'):
            with self.assertRaises(notary.Refused):
                notary.login_identity(runner)

    def test_accepted_submission_repackages_signed_binary(self):
        with tempfile.TemporaryDirectory() as root:
            path = pathlib.Path(root) / f'citadel_{TAG}_darwin_arm64.tar.gz'
            self._archive(path, 'citadel', b'UNSIGNED')
            runner = AppleCommands()
            keychain, identity = notary.login_identity(runner)
            record = notary.notarize_archive(runner, path, 'citadel-notary', keychain, identity)
            self.assertEqual(record['team_id'], 'TESTTEAM01')
            with tarfile.open(path) as archive:
                self.assertEqual(archive.extractfile('citadel').read(), signed_macho())
                member = archive.getmember('citadel')
                self.assertEqual((member.uid, member.gid, member.uname, member.gname, member.mtime),
                                 (0, 0, '', '', 0))
                self.assertEqual(member.mode, 0o755)
            commands = [call[:3] for call in runner.calls]
            self.assertIn(['xcrun', 'notarytool', 'submit'], commands)
            self.assertIn(['spctl', '--assess', '--type'], commands)

    def test_rejected_submission_keeps_original_archive(self):
        with tempfile.TemporaryDirectory() as root:
            path = pathlib.Path(root) / f'citadel_{TAG}_darwin_amd64.tar.gz'
            self._archive(path, 'citadel', b'UNSIGNED')
            original = path.read_bytes()
            runner = AppleCommands(status='Invalid')
            with self.assertRaises(notary.Refused):
                notary.notarize_archive(
                    runner, path, 'citadel-notary', '/login.keychain-db', 'A' * 40
                )
            self.assertEqual(path.read_bytes(), original)

    def test_accepted_amd64_submission_records_parsed_team(self):
        with tempfile.TemporaryDirectory() as root:
            path = pathlib.Path(root) / f'citadel_{TAG}_darwin_amd64.tar.gz'
            self._archive(path, 'citadel', b'UNSIGNED')
            runner = AppleCommands(arch='amd64')
            record = notary.notarize_archive(runner, path, 'citadel-notary', '/login.keychain-db', 'A' * 40)
            self.assertEqual(record['team_id'], 'TESTTEAM01')
            with tarfile.open(path) as archive:
                self.assertEqual(archive.extractfile('citadel').read(), signed_macho('amd64'))

    def test_unexpected_tar_member_is_refused_before_apple_command(self):
        with tempfile.TemporaryDirectory() as root:
            path = pathlib.Path(root) / f'citadel_{TAG}_darwin_arm64.tar.gz'
            self._archive(path, '../outside', b'BAD')
            runner = AppleCommands()
            with self.assertRaises(notary.Refused):
                notary.notarize_archive(
                    runner, path, 'citadel-notary', '/login.keychain-db', 'A' * 40
                )
            self.assertEqual(runner.calls, [])

    def test_rebuilt_manifest_binds_all_six_current_archives(self):
        with tempfile.TemporaryDirectory() as root:
            directory = pathlib.Path(root)
            names = release.archive_names(TAG)
            for index, name in enumerate(names):
                (directory / name).write_bytes(f'asset-{index}'.encode())
            release.rebuild_manifest(directory, TAG)
            lines = (directory / 'checksums.txt').read_text().splitlines()
            self.assertEqual(len(lines), 6)
            for line, name in zip(lines, names):
                self.assertEqual(
                    line, f'{hashlib.sha256((directory / name).read_bytes()).hexdigest()}  {name}'
                )
            (directory / names[0]).unlink()
            with self.assertRaises(release.Refused):
                release.rebuild_manifest(directory, TAG)

    def test_notarized_manifest_marker_is_exact_and_unique(self):
        digest = 'a' * 64
        body = 'CI source receipt\n' + release.NOTARIZED_MARKER + digest + '\n'
        self.assertEqual(release.notarized_manifest_digest(body), digest)
        self.assertIsNone(release.notarized_manifest_digest('CI source receipt'))
        for invalid in (body + release.NOTARIZED_MARKER + digest,
                        release.NOTARIZED_MARKER + '../invalid'):
            with self.subTest(invalid=invalid), self.assertRaises(release.Refused):
                release.notarized_manifest_digest(invalid)

    def test_replacement_uses_exact_old_asset_ids_and_verifies_new_digests(self):
        with tempfile.TemporaryDirectory() as root:
            directory = pathlib.Path(root)
            for index, name in enumerate(release.archive_names(TAG)):
                (directory / name).write_bytes(f'archive-{index}'.encode())
            release.rebuild_manifest(directory, TAG)
            runner = DraftAssets(directory)
            original = runner.api('releases/8')
            initial = release.asset_snapshot(original, TAG)
            for arch in ('amd64', 'arm64'):
                (directory / f'citadel_{TAG}_darwin_{arch}.tar.gz').write_bytes(
                    f'notarized-{arch}'.encode()
                )
            release.rebuild_manifest(directory, TAG)
            (directory / release.APPLE_RECEIPT).write_bytes(b'stage A attestation')
            result = release.replace_notarized_assets(runner, original, initial, directory, TAG)
            deleted = [argv[4] for kind, argv in runner.calls if kind == 'run'
                       and argv[:4] == ['gh', 'api', '--method', 'DELETE']]
            expected = [f'citadel_{TAG}_darwin_{arch}.tar.gz' for arch in ('amd64', 'arm64')]
            self.assertEqual(
                deleted,
                [f'repos/{release.REPO}/releases/assets/{initial[name][0]}' for name in expected],
            )
            self.assertEqual(result['citadel_' + TAG + '_linux_amd64.tar.gz'],
                             initial['citadel_' + TAG + '_linux_amd64.tar.gz'])
            self.assertEqual(result[release.APPLE_RECEIPT][2],
                             'sha256:' + hashlib.sha256(b'stage A attestation').hexdigest())

    def test_changed_draft_refuses_before_asset_deletion(self):
        with tempfile.TemporaryDirectory() as root:
            directory = pathlib.Path(root)
            for name in release.archive_names(TAG):
                (directory / name).write_bytes(b'archive')
            release.rebuild_manifest(directory, TAG)
            runner = DraftAssets(directory)
            original = runner.api('releases/8')
            initial = release.asset_snapshot(original, TAG)
            runner.assets['checksums.txt'] = (99, b'changed')
            with self.assertRaises(release.Refused):
                release.replace_notarized_assets(runner, original, initial, directory, TAG)
            self.assertFalse(any(kind == 'run' for kind, _ in runner.calls))

    @staticmethod
    def _archive(path, member, data):
        with tarfile.open(path, 'w:gz') as archive:
            info = tarfile.TarInfo(member)
            info.size = len(data)
            archive.addfile(info, io.BytesIO(data))


if __name__ == '__main__':
    unittest.main()
