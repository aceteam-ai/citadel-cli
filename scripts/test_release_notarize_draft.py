"""Offline argument, archive, and checksum checks for macOS draft signing."""

import hashlib
import importlib.util
import io
import json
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
    def __init__(self, status='Accepted', arch='arm64', keychain='/login.keychain-db'):
        self.calls = []
        self.status = status
        self.arch = arch
        self.keychain = keychain

    def run(self, argv, *, timeout=60):
        self.calls.append(argv)
        if argv in (['security', 'login-keychain'],
                    ['security', 'default-keychain', '-d', 'user']):
            return f'"{self.keychain}"\n'
        if argv[:2] == ['security', 'find-identity']:
            return '  1) ' + 'A' * 40 + ' "Developer ID Application: Example"\n'
        if argv[0] == 'security':
            raise AssertionError('unexpected security command')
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
            for index, name in enumerate(release.release_asset_names(TAG) + ['checksums.txt'])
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
        for failure in ('notarization', 'missing-tool', 'offline', 'id'):
            with self.subTest(failure=failure), tempfile.TemporaryDirectory() as root:
                path = pathlib.Path(root) / f'citadel_{TAG}_darwin_arm64.tar.gz'
                self._archive(path, 'citadel', b'UNSIGNED')
                original = path.read_bytes()
                runner = AppleCommands()
                base = runner.run
                def run(argv, *, timeout=60):
                    if failure == 'id' and argv[:3] == ['xcrun', 'notarytool', 'submit']:
                        return '{"status":"Accepted"}'
                    if failure != 'id' and '--check-notarization' in argv:
                        if failure == 'missing-tool':
                            raise FileNotFoundError('synthetic private path')
                        if failure == 'offline':
                            raise TimeoutError('synthetic private diagnostic')
                        raise release.Refused('synthetic private diagnostic')
                    return base(argv, timeout=timeout)
                expected = 'notary submission id is invalid' if failure == 'id' else 'CLI notarization assessment failed'
                with mock.patch.object(runner, 'run', side_effect=run), self.assertRaisesRegex(
                    notary.Refused, '^' + expected + '$'
                ):
                    notary.notarize_archive(runner, path, 'citadel-notary', '/login.keychain-db', 'A' * 40)
                self.assertEqual(path.read_bytes(), original)

    def test_profile_argument_rejects_empty_and_shell_syntax(self):
        self.assertEqual(notary.valid_profile('citadel-notary'), 'citadel-notary')
        for value in ('', '../other', 'two words', 'x;whoami', 'x' * 65):
            with self.subTest(value=value), self.assertRaises(notary.Refused):
                notary.valid_profile(value)

    def test_login_identity_must_be_unique_in_login_keychain(self):
        with tempfile.TemporaryDirectory() as root:
            keychain = pathlib.Path(root) / 'login.keychain-db'
            keychain.write_bytes(b'synthetic fixture, not a keychain')
            runner = AppleCommands(keychain=str(keychain))
            self.assertEqual(notary.login_identity(runner), (str(keychain), 'A' * 40))
            self.assertEqual(runner.calls, [
                ['security', 'login-keychain'],
                ['security', 'find-identity', '-v', '-p', 'codesigning', str(keychain)],
            ])
            identity = '  1) ' + 'A' * 40 + ' "Developer ID Application: Example"\n'
            for listing in ('0 valid identities found', identity + identity):
                with self.subTest(listing=listing), mock.patch.object(
                    runner, 'run', side_effect=[f'"{keychain}"\n', listing]
                ), self.assertRaisesRegex(notary.Refused, 'expected one Developer ID'):
                    notary.login_identity(runner)

    def test_login_identity_falls_back_after_query_failure_or_empty_result(self):
        with tempfile.TemporaryDirectory() as root:
            keychain = pathlib.Path(root) / 'login.keychain-db'
            keychain.write_bytes(b'synthetic fixture, not a keychain')
            for first in (release.Refused('synthetic command failure'), ''):
                runner = mock.Mock()
                runner.run.side_effect = [first, f'"{keychain}"\n',
                    '  1) ' + 'A' * 40 + ' "Developer ID Application: Example"\n']
                with self.subTest(first=type(first).__name__):
                    self.assertEqual(notary.login_identity(runner), (str(keychain), 'A' * 40))
                    self.assertEqual(runner.run.call_args_list, [
                        mock.call(['security', 'login-keychain']),
                        mock.call(['security', 'default-keychain', '-d', 'user']),
                        mock.call(['security', 'find-identity', '-v', '-p', 'codesigning', str(keychain)]),
                    ])

    def test_login_identity_refuses_failed_discovery_without_identity_lookup(self):
        for outcomes in ([release.Refused('private diagnostic'), release.Refused('private diagnostic')],
                         ['', ''], [release.Refused('private diagnostic'), '']):
            runner = mock.Mock()
            runner.run.side_effect = outcomes
            with self.subTest(outcomes=outcomes), self.assertRaisesRegex(
                notary.Refused, '^login keychain is unavailable$'
            ):
                notary.login_identity(runner)
            self.assertEqual(runner.run.call_args_list, [
                mock.call(['security', 'login-keychain']),
                mock.call(['security', 'default-keychain', '-d', 'user']),
            ])

    def test_login_identity_refuses_invalid_paths_before_identity_lookup(self):
        with tempfile.TemporaryDirectory() as root:
            root = pathlib.Path(root)
            regular = root / 'login.keychain-db'
            regular.write_bytes(b'synthetic fixture, not a keychain')
            wrong_name = root / 'other.keychain-db'
            wrong_name.write_bytes(b'synthetic fixture')
            directory = root / 'directory' / 'login.keychain-db'
            directory.mkdir(parents=True)
            link = root / 'link' / 'login.keychain-db'
            link.parent.mkdir()
            link.symlink_to(regular)
            for path in ('login.keychain-db', str(root / 'missing' / 'login.keychain-db'),
                         str(wrong_name), str(directory), str(link)):
                for fallback in (False, True):
                    runner = mock.Mock()
                    runner.run.side_effect = ([release.Refused('synthetic query failure')]
                                              if fallback else []) + [f'"{path}"\n']
                    with self.subTest(path=path, fallback=fallback), self.assertRaisesRegex(
                        notary.Refused, '^login keychain is unavailable$'
                    ):
                        notary.login_identity(runner)
                    expected = [mock.call(['security', 'login-keychain'])]
                    if fallback:
                        expected.append(mock.call(['security', 'default-keychain', '-d', 'user']))
                    self.assertEqual(runner.run.call_args_list, expected)

    def test_login_identity_refuses_other_owner_or_unreadable_metadata(self):
        with tempfile.TemporaryDirectory() as root:
            keychain = pathlib.Path(root) / 'login.keychain-db'
            keychain.write_bytes(b'synthetic fixture, not a keychain')
            for unavailable in ('owner', 'stat'):
                runner = AppleCommands(keychain=str(keychain))
                patch = (mock.patch.object(notary.os, 'getuid', return_value=keychain.stat().st_uid + 1)
                         if unavailable == 'owner' else
                         mock.patch.object(notary.pathlib.Path, 'lstat', side_effect=PermissionError))
                with self.subTest(unavailable=unavailable), patch, self.assertRaisesRegex(
                    notary.Refused, '^login keychain is unavailable$'
                ):
                    notary.login_identity(runner)
                self.assertEqual(runner.calls, [['security', 'login-keychain']])

    def test_accepted_submission_repackages_signed_binary(self):
        with tempfile.TemporaryDirectory() as root:
            path = pathlib.Path(root) / f'citadel_{TAG}_darwin_arm64.tar.gz'
            self._archive(path, 'citadel', b'UNSIGNED')
            keychain_path = pathlib.Path(root) / 'login.keychain-db'
            keychain_path.write_bytes(b'synthetic fixture, not a keychain')
            runner = AppleCommands(keychain=str(keychain_path))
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
            submit = next(call for call in runner.calls
                          if call[:3] == ['xcrun', 'notarytool', 'submit'])
            # The login keychain is searched by default; passing it explicitly
            # would hide a profile kept in the default credential store.
            self.assertNotIn('--keychain', submit)
            self.assertEqual(submit[submit.index('--keychain-profile') + 1],
                             'citadel-notary')
            sign = next(call for call in runner.calls if call[:2] == ['codesign', '--force'])
            identifier = sign[sign.index('--identifier') + 1]
            requirement = pathlib.Path(__file__).with_name('install.sh').read_text()
            self.assertIn(f'and identifier \\"{identifier}\\"', requirement)
            self.assertFalse(any(call[0] in ('spctl', 'syspolicy_check') or 'stapler' in call
                                 for call in runner.calls))
            checks = [call for call in runner.calls if call[:2] == ['codesign', '--verify']]
            self.assertEqual([call[:-1] for call in checks], [
                ['codesign', '--verify', '--strict', '--verbose=2'],
                ['codesign', '--verify', '--strict', '--verbose=2'],
                ['codesign', '--verify', '--strict', '-R=notarized', '--check-notarization'],
            ])
            self.assertTrue(record['codesign_notarization_verified'])
            self.assertNotIn('spctl_accepted', record)

    def test_dedicated_keychain_signs_and_notary_uses_default_search(self):
        with tempfile.TemporaryDirectory() as root:
            path = pathlib.Path(root) / f'citadel_{TAG}_darwin_arm64.tar.gz'
            self._archive(path, 'citadel', b'UNSIGNED')
            dedicated = str(pathlib.Path(root) / 'citadel-signing.keychain-db')
            runner = AppleCommands(keychain=dedicated)
            notary.notarize_archive(runner, path, 'citadel-notary', dedicated, 'A' * 40)
            sign = next(call for call in runner.calls
                        if call[:2] == ['codesign', '--force'])
            self.assertEqual(sign[sign.index('--keychain') + 1], dedicated)
            submit = next(call for call in runner.calls
                          if call[:3] == ['xcrun', 'notarytool', 'submit'])
            self.assertNotIn('--keychain', submit)

    def test_notary_keychain_args_always_use_default_search(self):
        self.assertEqual(notary.notary_keychain_args('/u/Library/Keychains/login.keychain-db'), [])
        dedicated = '/u/Library/Keychains/citadel-signing.keychain-db'
        self.assertEqual(notary.notary_keychain_args(dedicated), [])

    def test_cli_never_uses_app_assessment_even_when_it_would_reject(self):
        with tempfile.TemporaryDirectory() as root:
            path = pathlib.Path(root) / f'citadel_{TAG}_darwin_arm64.tar.gz'
            self._archive(path, 'citadel', b'UNSIGNED')
            runner = AppleCommands()
            base = runner.run
            def run(argv, *, timeout=60):
                if argv[0] in ('spctl', 'syspolicy_check'):
                    raise notary.Refused('valid code is not an app')
                return base(argv, timeout=timeout)
            with mock.patch.object(runner, 'run', side_effect=run):
                record = notary.notarize_archive(
                    runner, path, 'citadel-notary', '/login.keychain-db', 'A' * 40
                )
            self.assertTrue(record['codesign_notarization_verified'])

    def test_post_submission_signature_failure_keeps_original_archive(self):
        with tempfile.TemporaryDirectory() as root:
            path = pathlib.Path(root) / f'citadel_{TAG}_darwin_arm64.tar.gz'
            self._archive(path, 'citadel', b'UNSIGNED')
            original = path.read_bytes()
            runner = AppleCommands()
            base = runner.run
            verified = 0
            def run(argv, *, timeout=60):
                nonlocal verified
                if argv[:2] == ['codesign', '--verify']:
                    verified += 1
                    if verified == 2:
                        raise release.Refused('release command failed')
                return base(argv, timeout=timeout)
            with mock.patch.object(runner, 'run', side_effect=run), self.assertRaises(release.Refused):
                notary.notarize_archive(runner, path, 'citadel-notary', '/login.keychain-db', 'A' * 40)
            self.assertEqual(path.read_bytes(), original)
            self.assertFalse(any('--check-notarization' in call for call in runner.calls))

    def test_rejected_submission_keeps_original_archive(self):
        for status in ('Invalid', 'Rejected', 'In Progress', None, 1, True, [], {}):
            with self.subTest(status=status):
                outcome = {'id': '11111111-2222-3333-4444-555555555555'}
                outcome['status'] = status
                self._assert_notary_response_refused(
                    json.dumps(outcome), 'notary submission was not accepted'
                )
        with self.subTest(status='missing'):
            self._assert_notary_response_refused(
                '{"id":"11111111-2222-3333-4444-555555555555"}',
                'notary submission was not accepted',
            )

    def test_malformed_notary_json_keeps_original_archive(self):
        for raw in ('not JSON', '{"status":', ''):
            with self.subTest(raw=raw):
                self._assert_notary_response_refused(raw, 'notary response was invalid')
        for raw in ('null', '[]', '"Accepted"'):
            with self.subTest(raw=raw):
                self._assert_notary_response_refused(raw, 'notary submission was not accepted')

    def test_duplicate_notary_fields_are_invalid_before_archive_replacement(self):
        submission_id = '11111111-2222-3333-4444-555555555555'
        for raw in (
            '{"status":"Invalid","status":"Accepted","id":"' + submission_id + '"}',
            '{"status":"Accepted","status":"Invalid","id":"' + submission_id + '"}',
            '{"status":"Accepted","id":"' + submission_id + '","id":"' + submission_id + '"}',
            '{"status":"Accepted","id":"' + submission_id + '","extra":{"key":1,"key":2}}',
        ):
            with self.subTest(raw=raw):
                self._assert_notary_response_refused(raw, 'notary response was invalid')

    def _assert_notary_response_refused(self, raw, message):
        with tempfile.TemporaryDirectory() as root:
            path = pathlib.Path(root) / f'citadel_{TAG}_darwin_amd64.tar.gz'
            self._archive(path, 'citadel', b'UNSIGNED')
            original = path.read_bytes()
            runner = AppleCommands(arch='amd64')
            base = runner.run
            def run(argv, *, timeout=60):
                if argv[:3] == ['xcrun', 'notarytool', 'submit']:
                    runner.calls.append(argv)
                    return raw
                return base(argv, timeout=timeout)
            with mock.patch.object(runner, 'run', side_effect=run), self.assertRaisesRegex(
                notary.Refused, '^' + message + '$'
            ):
                notary.notarize_archive(
                    runner, path, 'citadel-notary', '/login.keychain-db', 'A' * 40
                )
            self.assertTrue(any(call[:3] == ['xcrun', 'notarytool', 'submit']
                                for call in runner.calls))
            self.assertEqual(path.read_bytes(), original)
            self.assertFalse(any('--check-notarization' in call for call in runner.calls))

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

    def test_rebuilt_manifest_binds_archives_and_installers(self):
        with tempfile.TemporaryDirectory() as root:
            directory = pathlib.Path(root)
            names = release.release_asset_names(TAG)
            for index, name in enumerate(names):
                (directory / name).write_bytes(f'asset-{index}'.encode())
            release.rebuild_manifest(directory, TAG)
            lines = (directory / 'checksums.txt').read_text().splitlines()
            self.assertEqual(len(lines), len(names))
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
            for index, name in enumerate(release.release_asset_names(TAG)):
                (directory / name).write_bytes(f'archive-{index}'.encode())
            release.rebuild_manifest(directory, TAG)
            runner = DraftAssets(directory)
            original = runner.api('releases/8')
            initial = release.asset_snapshot(original, TAG)
            for arch in ('amd64', 'arm64'):
                (directory / f'citadel_{TAG}_darwin_{arch}.tar.gz').write_bytes(
                    f'notarized-{arch}'.encode()
                )
                (directory / f'citadel_{TAG}_darwin_{arch}.dmg').write_bytes(
                    f'notarized-{arch}-dmg'.encode()
                )
            release.rebuild_manifest(directory, TAG)
            (directory / release.APPLE_RECEIPT).write_bytes(b'stage A attestation')
            (directory / release.APPLE_ATTESTATION).write_bytes(b'synthetic signature')
            result = release.replace_notarized_assets(runner, original, initial, directory, TAG)
            deleted = [argv[4] for kind, argv in runner.calls if kind == 'run'
                       and argv[:4] == ['gh', 'api', '--method', 'DELETE']]
            expected = release.darwin_asset_names(TAG)
            self.assertEqual(
                deleted,
                [f'repos/{release.REPO}/releases/assets/{initial[name][0]}' for name in expected],
            )
            self.assertEqual(result['citadel_' + TAG + '_linux_amd64.tar.gz'],
                             initial['citadel_' + TAG + '_linux_amd64.tar.gz'])
            for name in release.dmg_names(TAG):
                self.assertEqual(result[name][2], 'sha256:' + hashlib.sha256(
                    (directory / name).read_bytes()).hexdigest())
            self.assertEqual(result[release.APPLE_RECEIPT][2],
                             'sha256:' + hashlib.sha256(b'stage A attestation').hexdigest())

    def test_changed_draft_refuses_before_asset_deletion(self):
        with tempfile.TemporaryDirectory() as root:
            directory = pathlib.Path(root)
            for name in release.release_asset_names(TAG):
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
