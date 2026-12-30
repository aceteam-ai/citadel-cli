"""Linux-only fake-runner proof of the read-only Apple stage A preflight."""

import contextlib
import importlib.util
import io
import pathlib
import tempfile
import unittest
from unittest import mock

spec = importlib.util.spec_from_file_location(
    'release_draft', pathlib.Path(__file__).with_name('release_draft.py')
)
release = importlib.util.module_from_spec(spec)
spec.loader.exec_module(release)


class FakeRunner(release.Runner):
    def __init__(self, root):
        super().__init__(root)
        self.calls = []
        self.fail = None
        self.identities = '1) ' + 'A' * 40 + ' "Developer ID Application: Synthetic"\n'
        self.go_version = 'go version go1.26.6 darwin/arm64\n'
        self.releases = []

    def run(self, argv, *, env=None, timeout=60):
        self.calls.append((tuple(argv), env))
        if self.fail == tuple(argv[:2]) or (isinstance(self.fail, frozenset)
                                            and tuple(argv[:2]) in self.fail):
            raise release.Refused('SENTINEL PRIVATE DIAGNOSTIC')
        if argv[:2] in (['security', 'login-keychain'],
                        ['security', 'default-keychain']):
            return str(self.root / 'login.keychain-db') + '\n'
        if argv[:2] == ['security', 'find-identity']:
            return self.identities
        if argv[:2] == ['go', 'version']:
            assert env['GOTOOLCHAIN'] == 'local'
            return self.go_version
        if argv[:4] == ['go', 'run', './scripts/releasesign', 'check-attest-key']:
            assert env['GOTOOLCHAIN'] == 'local'
            return 'stage A attestation key ok: key_id=synthetic\n'
        if argv[:2] in (['codesign', '--force'], ['codesign', '--verify'],
                        ['xcrun', 'notarytool']):
            return ''
        raise AssertionError(argv)

    def api(self, path):
        self.calls.append((('api', path), None))
        if self.fail == ('api', path):
            raise release.Refused('SENTINEL PRIVATE DIAGNOSTIC')
        assert path == 'releases?per_page=1'
        return self.releases


class StageAPreflightTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = pathlib.Path(self.temp.name)
        (self.root / 'login.keychain-db').write_bytes(b'synthetic keychain marker')
        (self.root / 'go.mod').write_text('module example.test/fake\n\ngo 1.26.6\n')
        self.system_binary = self.root / 'synthetic-system-binary'
        self.system_binary.write_bytes(b'synthetic binary')
        self.runner = FakeRunner(self.root)
        self.platform = mock.patch.object(release.sys, 'platform', 'darwin')
        self.platform.start()
        self.addCleanup(self.platform.stop)
        self.binary = mock.patch.object(release, 'PREFLIGHT_BINARY', self.system_binary)
        self.binary.start()
        self.addCleanup(self.binary.stop)
        self.keychain_path = mock.patch.object(
            release.notary, 'signing_keychain_path',
            return_value=self.root / 'citadel-signing.keychain-db')
        self.keychain_path.start()
        self.addCleanup(self.keychain_path.stop)
        self.unlock = mock.patch.object(release, 'keychain_unlocked', return_value=True)
        self.unlock_check = self.unlock.start()
        self.addCleanup(self.unlock.stop)
        self.actions = mock.patch.dict(release.os.environ, {'GITHUB_ACTIONS': ''})
        self.actions.start()
        self.addCleanup(self.actions.stop)

    def execute(self):
        with contextlib.redirect_stdout(io.StringIO()):
            release.apple_preflight(self.runner)

    def refusal(self, expected):
        with self.assertRaises(release.Refused) as caught:
            self.execute()
        self.assertEqual(str(caught.exception), expected)
        self.assertNotIn('SENTINEL', str(caught.exception))
        self.assertFalse(any(call[0][:2] == ('gh', 'release') for call in self.runner.calls))

    def test_passes_with_read_only_queries_and_temporary_copy(self):
        self.execute()
        commands = [call[0] for call in self.runner.calls]
        self.unlock_check.assert_called_once_with(str(self.root / 'login.keychain-db'))
        # A login-keychain release looks the profile up in the default
        # credential store, where a plain store-credentials saves it.
        self.assertIn(('xcrun', 'notarytool', 'history', '--keychain-profile',
                       'citadel-notary'), commands)
        self.assertIn(('api', 'releases?per_page=1'), commands)
        self.assertIn(('go', 'run', './scripts/releasesign', 'check-attest-key'), commands)
        sign = next(command for command in commands if command[:2] == ('codesign', '--force'))
        self.assertEqual(sign[sign.index('--keychain') + 1],
                         str(self.root / 'login.keychain-db'))
        self.assertEqual(sign[sign.index('--sign') + 1], 'A' * 40)
        self.assertNotEqual(sign[-1], str(self.system_binary))
        self.assertIn('--timestamp=none', sign)
        self.assertFalse(pathlib.Path(sign[-1]).exists())
        self.assertFalse(any(command[:2] == ('gh', 'release') for command in commands))
        self.assertEqual((self.root / 'login.keychain-db').read_bytes(),
                         b'synthetic keychain marker')

    def test_wrong_platform_and_ci_refuse_before_any_command(self):
        with mock.patch.object(release.sys, 'platform', 'linux'):
            self.refusal('Apple preflight requires macOS')
        with mock.patch.dict(release.os.environ, {'GITHUB_ACTIONS': 'true'}):
            self.refusal('Apple preflight is forbidden in CI')
        self.assertEqual(self.runner.calls, [])

    def test_each_prerequisite_has_fixed_refusal(self):
        cases = (
            (frozenset({('security', 'login-keychain'),
                        ('security', 'default-keychain')}),
             'selected keychain is unavailable or has the wrong owner'),
            (('security', 'find-identity'),
             'expected one Developer ID Application identity in selected keychain'),
            (('codesign', '--force'), 'Developer ID signing probe failed'),
            (('codesign', '--verify'), 'Developer ID signing verification failed'),
            (('xcrun', 'notarytool'),
             'notary profile query failed; run `xcrun notarytool history '
             '--keychain-profile citadel-notary` to see the cause'),
            (('api', 'releases?per_page=1'), 'GitHub release read failed'),
            (('go', 'version'), 'Go toolchain does not satisfy go.mod'),
            (('go', 'run'), 'stage A attestation private key is unavailable or invalid'),
        )
        for failure, expected in cases:
            with self.subTest(failure=failure):
                self.runner.calls.clear()
                self.runner.fail = failure
                self.refusal(expected)
                self.runner.fail = None

    def test_signing_keychain_notary_query_uses_default_search(self):
        signing = self.root / 'citadel-signing.keychain-db'
        signing.write_bytes(b'synthetic keychain marker')
        self.execute()
        commands = [call[0] for call in self.runner.calls]
        self.assertIn(('xcrun', 'notarytool', 'history', '--keychain-profile',
                       'citadel-notary'), commands)
        self.assertFalse(any(command[:2] == ('xcrun', 'notarytool') and '--keychain' in command
                             for command in commands))

    def test_signing_keychain_refusal_omits_home_path(self):
        signing = self.root / 'citadel-signing.keychain-db'
        signing.write_bytes(b'synthetic keychain marker')
        self.runner.fail = ('xcrun', 'notarytool')
        self.refusal('notary profile query failed; run `xcrun notarytool history '
                     '--keychain-profile citadel-notary` to see the cause')

    def test_locked_keychain_refuses_before_identity_lookup(self):
        self.unlock_check.return_value = False
        self.refusal('selected keychain is locked or unavailable')
        self.assertFalse(any(command[:2] == ('security', 'find-identity')
                             for command, _ in self.runner.calls))

    def test_missing_or_ambiguous_identity_and_keychain_refuse(self):
        (self.root / 'login.keychain-db').unlink()
        self.refusal('selected keychain is unavailable or has the wrong owner')
        (self.root / 'login.keychain-db').write_bytes(b'synthetic keychain marker')
        with mock.patch.object(release.notary.os, 'getuid', return_value=-1):
            self.refusal('selected keychain is unavailable or has the wrong owner')
        self.runner.identities *= 2
        self.refusal('expected one Developer ID Application identity in selected keychain')

    def test_missing_system_binary_and_bad_release_shape_refuse(self):
        self.system_binary.unlink()
        self.refusal('system signing probe is unavailable')
        self.system_binary.write_bytes(b'synthetic binary')
        self.runner.releases = {'unexpected': 'shape'}
        self.refusal('GitHub release read failed')

    def test_go_version_floor_and_toolchain_directive(self):
        self.runner.go_version = 'go version go1.26.5 darwin/arm64\n'
        self.refusal('Go toolchain does not satisfy go.mod')
        self.runner.go_version = 'go version go1.26.6 darwin/arm64\n'
        (self.root / 'go.mod').write_text(
            'module example.test/fake\n\ngo 1.26.6\ntoolchain go1.27.0\n')
        self.refusal('Go toolchain does not satisfy go.mod')


if __name__ == '__main__':
    unittest.main()
