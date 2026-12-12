"""Synthetic signing-keychain and stage A lock contracts; no Apple commands."""

import contextlib
import importlib.util
import io
import pathlib
import tempfile
import unittest
from unittest import mock


def load(name):
    spec = importlib.util.spec_from_file_location(
        name, pathlib.Path(__file__).with_name(name + '.py'))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


notary = load('notarize_draft')
release = load('release_draft')


class FakeCommands:
    def __init__(self, login):
        self.login = login
        self.calls = []
        self.identities = '  1) ' + 'A' * 40 + ' "Developer ID Application: Synthetic"\n'

    def run(self, argv, *, timeout=60):
        self.calls.append(argv)
        if argv[:2] == ['security', 'login-keychain']:
            return str(self.login)
        if argv[:2] == ['security', 'find-identity']:
            return self.identities
        raise AssertionError(argv)


class SigningKeychainTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        root = pathlib.Path(self.temp.name)
        self.login = root / 'login.keychain-db'
        self.signing = root / 'citadel-signing.keychain-db'
        self.login.write_bytes(b'login fixture')
        self.runner = FakeCommands(self.login)
        self.path = mock.patch.object(notary, 'signing_keychain_path',
                                      return_value=self.signing)
        self.path.start()
        self.addCleanup(self.path.stop)

    def test_dedicated_keychain_wins_without_login_lookup(self):
        self.signing.write_bytes(b'signing fixture')
        with contextlib.redirect_stderr(io.StringIO()) as notice:
            keychain = notary.selected_keychain(self.runner)
        self.assertEqual(keychain, str(self.signing))
        self.assertEqual(notice.getvalue(), '')
        self.assertEqual(self.runner.calls, [])
        self.assertEqual(notary.login_identity(self.runner, keychain),
                         (str(self.signing), 'A' * 40))
        self.assertEqual(self.runner.calls,
                         [['security', 'find-identity', '-v', '-p',
                           'codesigning', str(self.signing)]])
        self.runner.calls.clear()
        with mock.patch.object(notary, 'notarize_archive', return_value={}) as archive:
            notary.notarize_archives(self.runner, self.signing.parent, 'v1.0.0')
        self.assertEqual(self.runner.calls,
                         [['security', 'find-identity', '-v', '-p',
                           'codesigning', str(self.signing)]])
        self.assertEqual(archive.call_count, 2)
        for call in archive.call_args_list:
            self.assertEqual(call.args[3:5], (str(self.signing), 'A' * 40))

    def test_ambiguous_dedicated_identity_refuses_without_login_lookup(self):
        self.signing.write_bytes(b'signing fixture')
        self.runner.identities *= 2
        with self.assertRaisesRegex(notary.Refused, 'selected keychain'):
            notary.login_identity(self.runner, notary.selected_keychain(self.runner))
        self.assertFalse(any(call[:2] == ['security', 'login-keychain']
                             for call in self.runner.calls))

    def test_missing_dedicated_keychain_prints_fixed_fallback_notice(self):
        with contextlib.redirect_stderr(io.StringIO()) as notice:
            selected = notary.selected_keychain(self.runner)
        self.assertEqual(selected, str(self.login))
        self.assertEqual(notice.getvalue(),
                         'Signing keychain absent; using login keychain for this release.\n')
        self.assertEqual(self.runner.calls, [['security', 'login-keychain']])

    def test_invalid_present_dedicated_keychain_never_falls_back(self):
        self.signing.symlink_to(self.login)
        with self.assertRaisesRegex(notary.Refused, '^signing keychain is unavailable$'):
            notary.selected_keychain(self.runner)
        self.assertEqual(self.runner.calls, [])


class StageALockTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.path = pathlib.Path(self.temp.name) / 'stage-a.lock'

    def test_contention_refuses_before_apple_mode_runs(self):
        with release.stage_a_lock(self.path):
            with self.assertRaisesRegex(release.Refused,
                                        '^Apple stage A is already running$'):
                with release.stage_a_lock(self.path):
                    self.fail('second owner acquired the lock')
            with (mock.patch.object(release, 'stage_a_lock_path', return_value=self.path),
                  mock.patch.object(release, 'sign_draft') as sign,
                  mock.patch.object(release, 'Runner') as runner,
                  mock.patch.object(release.sys, 'platform', 'darwin'),
                  mock.patch.object(release.sys, 'argv',
                                    ['release_draft.py', 'apple', 'v1.0.0']),
                  contextlib.redirect_stderr(io.StringIO()) as output):
                self.assertEqual(release.main(), 1)
                self.assertIn('Apple stage A is already running', output.getvalue())
                sign.assert_not_called()
                self.assertEqual(runner.return_value.method_calls, [])
        with release.stage_a_lock(self.path):
            pass

    def test_symlink_lock_is_refused(self):
        target = pathlib.Path(self.temp.name) / 'target'
        target.write_bytes(b'synthetic')
        self.path.symlink_to(target)
        with self.assertRaisesRegex(release.Refused, '^Apple stage A lock is unavailable$'):
            with release.stage_a_lock(self.path):
                self.fail('symlink was followed')
        self.assertEqual(target.read_bytes(), b'synthetic')


if __name__ == '__main__':
    unittest.main()
