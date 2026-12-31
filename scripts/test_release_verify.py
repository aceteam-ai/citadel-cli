"""Fixture proof that the published-release verifier fails loudly (citadel-cli#2750)."""

import hashlib
import importlib.util
import io
import json
import pathlib
import tempfile
import unittest
from contextlib import redirect_stdout
from unittest import mock

spec = importlib.util.spec_from_file_location(
    'release_verify', pathlib.Path(__file__).with_name('release_verify.py')
)
rv = importlib.util.module_from_spec(spec)
spec.loader.exec_module(rv)
draft = rv.draft

TAG = 'v2.300.0'
RELEASE_ID = 4242


def fake_verify(checksums, signature, tag):
    # Stands in for releasesign: only the sentinel signature "verifies".
    if signature.read_bytes() != b'good':
        raise draft.Refused('signature')


def formula_text(version, sums):
    lines = ['class Citadel < Formula', f'  version "{version}"']
    for platform in rv.FORMULA_PLATFORMS:
        lines.append(f'  url "https://example.invalid/citadel_v#{{version}}_{platform}.tar.gz"')
        lines.append(f'  sha256 "{sums[platform]}"')
    lines.append('end')
    return '\n'.join(lines) + '\n'


def build_fixture(root):
    """A complete, consistent published release under root."""
    assets = root / 'assets'
    assets.mkdir()
    manifest = {}
    for name in draft.release_asset_names(TAG):
        data = f'bytes of {name}'.encode()
        (assets / name).write_bytes(data)
        manifest[name] = hashlib.sha256(data).hexdigest()
    (assets / 'checksums.txt').write_text(
        ''.join(f'{manifest[n]}  {n}\n' for n in draft.release_asset_names(TAG)), encoding='ascii')
    (assets / 'checksums.txt.sig').write_bytes(b'good')
    original = {n: '0' * 64 for n in draft.release_asset_names(TAG)}
    apple = {'version': draft.APPLE_RECEIPT_VERSION, 'tag': TAG, 'commit': 'c',
             'release_id': RELEASE_ID,
             'original_digests': original,
             'darwin': {arch: {'new_sha256': manifest[f'citadel_{TAG}_darwin_{arch}.tar.gz']}
                        for arch in ('amd64', 'arm64')},
             'dmg': {arch: {'new_sha256': manifest[f'citadel_{TAG}_darwin_{arch}.dmg']}
                     for arch in ('amd64', 'arm64')}}
    windows = {'version': 3, 'tag': TAG, 'commit': 'c', 'release_id': RELEASE_ID,
               'original_digests': original,
               'windows': {n: {'new_sha256': manifest[n]} for n in draft.windows_asset_names(TAG)}}
    (assets / draft.APPLE_RECEIPT).write_text(json.dumps(apple), encoding='utf-8')
    (assets / draft.APPLE_ATTESTATION).write_bytes(b'attestation')
    (assets / draft.WINDOWS_RECEIPT).write_text(json.dumps(windows), encoding='utf-8')
    release = {'id': RELEASE_ID, 'tag_name': TAG, 'draft': False, 'prerelease': False,
               'immutable': True}
    (root / 'release.json').write_text(json.dumps(release), encoding='utf-8')
    (root / 'releases.json').write_text(json.dumps([
        release, {'tag_name': 'v2.299.0', 'draft': False, 'prerelease': False},
        {'tag_name': 'v2.301.0', 'draft': True, 'prerelease': False},
    ]), encoding='utf-8')
    (root / 'latest.txt').write_text(TAG, encoding='ascii')
    sums = {p: manifest[f'citadel_{TAG}_{p}.tar.gz'] for p in rv.FORMULA_PLATFORMS}
    (root / 'formula.rb').write_text(formula_text(TAG[1:], sums), encoding='utf-8')
    return manifest, sums


class VerifyTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.root = pathlib.Path(self.tmp.name)
        self.manifest, self.sums = build_fixture(self.root)

    def tearDown(self):
        self.tmp.cleanup()

    def run_checks(self, **kwargs):
        return rv.verify_release(rv.FixtureSource(self.root), TAG, verify=fake_verify, **kwargs)

    def edit_json(self, name, change):
        path = self.root / name
        data = json.loads(path.read_text(encoding='utf-8'))
        change(data)
        path.write_text(json.dumps(data), encoding='utf-8')

    def test_consistent_release_passes(self):
        self.assertEqual(self.run_checks(), [])

    def test_tampered_checksum_fails(self):
        path = self.root / 'assets' / 'checksums.txt'
        name = f'citadel_{TAG}_linux_amd64.tar.gz'
        path.write_text(path.read_text().replace(self.manifest[name], 'f' * 64), encoding='ascii')
        self.assertIn(f'asset digest differs from checksums.txt: {name}', self.run_checks())

    def test_tampered_archive_fails(self):
        name = f'citadel_{TAG}_windows_arm64_setup.exe'
        (self.root / 'assets' / name).write_bytes(b'changed')
        self.assertIn(f'asset digest differs from checksums.txt: {name}', self.run_checks())

    def test_missing_asset_and_extra_manifest_row_fail(self):
        name = f'citadel_{TAG}_darwin_arm64.tar.gz'
        (self.root / 'assets' / name).unlink()
        self.assertIn(f'asset missing: {name}', self.run_checks())
        path = self.root / 'assets' / 'checksums.txt'
        path.write_text(path.read_text() + f'{"a" * 64}  extra.zip\n', encoding='ascii')
        self.assertIn('checksums.txt does not list exactly the release assets', self.run_checks())

    def test_missing_signature_fails(self):
        (self.root / 'assets' / 'checksums.txt.sig').unlink()
        self.assertIn('checksums.txt.sig is missing', self.run_checks())

    def test_unknown_key_signature_fails(self):
        (self.root / 'assets' / 'checksums.txt.sig').write_bytes(b'forged')
        self.assertIn('checksums.txt.sig does not verify against a known release key',
                      self.run_checks())

    def test_stale_formula_fails(self):
        stale = {p: 'e' * 64 for p in rv.FORMULA_PLATFORMS}
        (self.root / 'formula.rb').write_text(formula_text('2.299.0', stale), encoding='utf-8')
        failures = self.run_checks()
        self.assertIn('Homebrew formula does not name the release version', failures)
        self.assertIn('Homebrew formula sha256 differs for darwin_arm64', failures)

    def test_missing_formula_fails(self):
        (self.root / 'formula.rb').unlink()
        self.assertIn('Homebrew formula could not be read', self.run_checks())

    def test_formula_is_polled_until_the_tap_catches_up(self):
        stale = formula_text('2.299.0', {p: 'e' * 64 for p in rv.FORMULA_PLATFORMS})
        fresh = formula_text(TAG[1:], self.sums)
        source = rv.FixtureSource(self.root)
        texts = iter([stale, stale, fresh])
        sleeps = []
        with mock.patch.object(rv.FixtureSource, 'formula', lambda self: next(texts)):
            failures = rv.verify_release(source, TAG, verify=fake_verify, attempts=5,
                                         interval=7, sleep=sleeps.append)
        self.assertEqual(failures, [])
        self.assertEqual(sleeps, [7, 7])

    def test_formula_polling_is_bounded(self):
        (self.root / 'formula.rb').write_text(
            formula_text('2.299.0', self.sums), encoding='utf-8')
        sleeps = []
        failures = self.run_checks(attempts=3, interval=1, sleep=sleeps.append)
        self.assertEqual(sleeps, [1, 1])
        self.assertIn('Homebrew formula does not name the release version', failures)

    def test_release_flags(self):
        self.edit_json('release.json', lambda r: r.update(draft=True, immutable=False))
        failures = self.run_checks()
        self.assertIn('release is still a draft', failures)
        self.assertIn('release is not immutable', failures)

    def test_newest_release_must_be_latest(self):
        (self.root / 'latest.txt').write_text('v2.299.0', encoding='ascii')
        self.assertIn('newest release is not marked Latest', self.run_checks())

    def test_older_release_need_not_be_latest(self):
        (self.root / 'latest.txt').write_text('v2.302.0', encoding='ascii')
        self.edit_json('releases.json', lambda rs: rs.append(
            {'tag_name': 'v2.302.0', 'draft': False, 'prerelease': False}))
        self.assertEqual(self.run_checks(), [])

    def test_missing_receipts_fail(self):
        for name in (draft.APPLE_RECEIPT, draft.APPLE_ATTESTATION, draft.WINDOWS_RECEIPT):
            (self.root / 'assets' / name).unlink()
        failures = self.run_checks()
        for name in (draft.APPLE_RECEIPT, draft.APPLE_ATTESTATION, draft.WINDOWS_RECEIPT):
            self.assertIn(f'stage receipt missing: {name}', failures)

    def test_receipt_digest_must_match_manifest(self):
        name = f'citadel_{TAG}_windows_amd64.zip'
        self.edit_json(f'assets/{draft.WINDOWS_RECEIPT}',
                       lambda r: r['windows'][name].update(new_sha256='1' * 64))
        self.edit_json(f'assets/{draft.APPLE_RECEIPT}',
                       lambda r: r['darwin']['arm64'].update(new_sha256='2' * 64))
        failures = self.run_checks()
        self.assertIn(f'stage receipt digest differs from checksums.txt: {name}', failures)
        self.assertIn(f'stage receipt digest differs from checksums.txt: citadel_{TAG}_darwin_arm64.tar.gz',
                      failures)

    def test_apple_dmg_receipt_digests_must_match_manifest(self):
        for arch in ('amd64', 'arm64'):
            with self.subTest(arch=arch):
                name = f'citadel_{TAG}_darwin_{arch}.dmg'
                self.edit_json(f'assets/{draft.APPLE_RECEIPT}',
                               lambda r: r['dmg'][arch].update(new_sha256='1' * 64))
                self.assertIn(f'stage receipt digest differs from checksums.txt: {name}',
                              self.run_checks())
                self.edit_json(f'assets/{draft.APPLE_RECEIPT}',
                               lambda r: r['dmg'][arch].update(new_sha256=self.manifest[name]))

    def test_apple_dmg_receipt_must_be_complete(self):
        self.edit_json(f'assets/{draft.APPLE_RECEIPT}',
                       lambda r: r['dmg'].pop('arm64'))
        self.assertIn(f'stage receipt is unreadable: {draft.APPLE_RECEIPT}', self.run_checks())

    def test_receipt_for_another_release_fails(self):
        self.edit_json(f'assets/{draft.APPLE_RECEIPT}', lambda r: r.update(release_id=1))
        self.assertIn(f'stage receipt belongs to another release: {draft.APPLE_RECEIPT}',
                      self.run_checks())

    def test_unreadable_receipt_fails(self):
        (self.root / 'assets' / draft.WINDOWS_RECEIPT).write_text('{"a": 1, "a": 2}')
        self.assertIn(f'stage receipt is unreadable: {draft.WINDOWS_RECEIPT}', self.run_checks())

    def test_cli_fixture_mode_writes_report_and_exits_nonzero(self):
        (self.root / 'assets' / 'checksums.txt.sig').unlink()
        report = self.root / 'report.md'
        out = io.StringIO()
        with mock.patch.object(rv, 'releasesign_verifier', lambda runner: fake_verify), \
                redirect_stdout(out):
            code = rv.main(['fixture', str(self.root), TAG, '--report', str(report)])
        self.assertEqual(code, 1)
        self.assertIn('- checksums.txt.sig is missing', report.read_text())
        self.assertIn('failed 1 check(s)', out.getvalue())

    def test_cli_fixture_mode_passes(self):
        out = io.StringIO()
        with mock.patch.object(rv, 'releasesign_verifier', lambda runner: fake_verify), \
                redirect_stdout(out):
            code = rv.main(['fixture', str(self.root), TAG])
        self.assertEqual(code, 0)
        self.assertEqual(out.getvalue(), f'Release {TAG} verified.\n')

    def test_cli_refuses_unbounded_polling(self):
        with self.assertRaises(SystemExit), redirect_stdout(io.StringIO()), \
                mock.patch('sys.stderr', io.StringIO()):
            rv.main(['fixture', str(self.root), TAG, '--formula-attempts', '0'])

    def test_live_source_is_read_only(self):
        runner = mock.Mock()
        runner.api.return_value = {'tag_name': TAG}
        runner.run.return_value = 'formula'
        with tempfile.TemporaryDirectory() as work:
            source = rv.LiveSource(runner, work)
            source.release(TAG)
            source.latest_tag()
            source.formula()
        for call in runner.run.call_args_list:
            argv = call.args[0]
            self.assertNotIn('-X', argv)
            self.assertNotIn('--method', argv)
        for call in runner.api.call_args_list:
            self.assertTrue(call.args[0].startswith('releases/'))


if __name__ == '__main__':
    unittest.main()
