"""Offline proofs for the Windows stage of the release draft.

Everything is fake: the forge, the token endpoint, jsign, osslsigncode and
openssl. A sentinel secret and token prove nothing sensitive escapes.
"""

import contextlib
import hashlib
import importlib.util
import io
import json
import os
import pathlib
import shutil
import struct
import subprocess
import tempfile
import unittest
import zipfile
from unittest import mock

spec = importlib.util.spec_from_file_location(
    'release_draft_for_windows', pathlib.Path(__file__).with_name('test_release_draft.py')
)
draft = importlib.util.module_from_spec(spec)
spec.loader.exec_module(draft)
release = draft.release
fixtures = draft.windows_fixtures
TAG = draft.TAG
SHA = draft.SHA
SECRET = fixtures.SENTINEL_SECRET
TOKEN = fixtures.SENTINEL_TOKEN
JAR = b'synthetic jsign archive'
GH_SENTINEL = 'ghp_SENTINELforgetoken'
OPERATOR_ENVIRONMENT = {
    'PATH': '/usr/bin', 'HOME': '/nonexistent-home', 'LANG': 'C', 'LC_ALL': 'C', 'TMPDIR': '/nonexistent-tmp',
    'https_proxy': 'http://proxy.invalid:3128', 'NO_PROXY': 'localhost',
    'JAVA_TOOL_OPTIONS': '-javaagent:/nonexistent.jar', '_JAVA_OPTIONS': '-Dx=1', 'JDK_JAVA_OPTIONS': '-Dy=2',
    'GH_TOKEN': GH_SENTINEL, 'GITHUB_TOKEN': GH_SENTINEL, 'LD_PRELOAD': '/nonexistent.so',
}
FORBIDDEN_ENVIRONMENT = ('JAVA_TOOL_OPTIONS', '_JAVA_OPTIONS', 'JDK_JAVA_OPTIONS', 'GH_TOKEN', 'GITHUB_TOKEN',
                         'LD_PRELOAD')
REFUSALS = (release.Refused, release.windows.Refused)
FUTURE_GOOD = fixtures.GOOD.replace('2027-06-01', '2099-01-01')


def sign_bytes(data):
    """Append a synthetic certificate table, as a signer would (PE32+ only)."""
    assert len(data) % 8 == 0
    certificate = struct.pack('<IHH', 24, 0x200, 2) + b'\x30\x82' + bytes(14)
    patched = bytearray(data)
    struct.pack_into('<2I', patched, 64 + 24 + 112 + 32, len(data), len(certificate))
    return bytes(patched) + certificate


class WindowsFake(draft.NotaryFake):
    """Forge fake plus fake signing and verification tools."""

    def __init__(self, root):
        super().__init__(root)
        self.mode = None
        self.environments = []
        self.leak_scans = 0
        self.scan_root = None
        self.sentinels = (SECRET.encode(), TOKEN.encode())
        self.installer_payloads = {}

    def scan(self):
        self.leak_scans += 1
        for path in pathlib.Path(self.scan_root).rglob('*'):
            if path.is_file():
                data = path.read_bytes()
                for sentinel in self.sentinels:
                    if sentinel in data:
                        raise AssertionError(f'secret material written to disk: {path.name}')

    def run(self, argv, *, env=None, timeout=60):
        tool = os.path.basename(argv[0])
        if tool == 'makensis':
            self.calls.append(('run', argv))
            self.environments.append(dict(env or {}))
            assert env is not None and release.windows.TOKEN_ENV not in env
            output = pathlib.Path(next(x.split('=', 1)[1] for x in argv if x.startswith('-DOUTPUT_FILE=')))
            source = pathlib.Path(next(x.split('=', 1)[1] for x in argv if x.startswith('-DSOURCE_EXE=')))
            signed_cli = source.read_bytes()
            assert release.windows.pe_certificate_table(io.BytesIO(signed_cli), len(signed_cli)) is not None
            output.write_bytes(fixtures.pe(b'installer'))
            if '-DEXPORT_UNINSTALLER' in argv:
                assert env['CITADEL_NSIS_EXPORT']
                if self.mode != 'missing-uninstaller':
                    pathlib.Path(env['CITADEL_NSIS_EXPORT']).write_bytes(fixtures.pe(b'uninstaller'))
            else:
                uninstaller = pathlib.Path(next(
                    x.split('=', 1)[1] for x in argv if x.startswith('-DSIGNED_UNINSTALLER='))).read_bytes()
                assert release.windows.pe_certificate_table(io.BytesIO(uninstaller), len(uninstaller)) is not None
                self.installer_payloads[str(output)] = {
                    'citadel-new.exe': signed_cli, 'Uninstall.exe': uninstaller,
                }
                app = [x.split('=', 1)[1] for x in argv if x.startswith('-DDESKTOP_EXE=')]
                if app:
                    data = pathlib.Path(app[0]).read_bytes()
                    assert release.windows.pe_certificate_table(io.BytesIO(data), len(data)) is not None
                    self.installer_payloads[str(output)]['citadel-desktop.exe'] = data
            self.scan()
            return ''
        if tool == '7z':
            self.calls.append(('run', argv))
            self.environments.append(dict(env or {}))
            assert env is not None and release.windows.TOKEN_ENV not in env
            assert '-r' in argv
            output = pathlib.Path(next(x[2:] for x in argv if x.startswith('-o')))
            setup = next((x for x in argv if x in self.installer_payloads), None)
            if setup is None:
                # The original draft setup: only the unsigned app is taken out.
                assert argv[-2].endswith('_windows_amd64_setup.exe') and argv[-1] == 'citadel-desktop.exe'
                payload = {'citadel-desktop.exe': fixtures.pe(b'other app') if self.mode == 'foreign-app'
                           else draft.DESKTOP_APP}
                if self.mode == 'missing-app':
                    payload = {}
            else:
                payload = self.installer_payloads[setup]
                assert set(argv[argv.index(setup) + 1:]) == set(payload)
            for name, data in payload.items():
                if self.mode == 'tampered-app' and setup and name == 'citadel-desktop.exe':
                    data = fixtures.pe(b'tampered', signed=True)
                if self.mode == 'tampered-embedded' and name == 'Uninstall.exe':
                    data = fixtures.pe(b'tampered', signed=True)
                if self.mode == 'tampered-cli' and name == 'citadel-new.exe':
                    data = fixtures.pe(b'tampered CLI', signed=True)
                (output / name).write_bytes(data)
            self.scan()
            return ''
        if tool == 'java':
            self.calls.append(('run', argv))
            self.environments.append(dict(env or {}))
            assert env and env.get(release.windows.TOKEN_ENV) == TOKEN
            assert argv[argv.index('--storepass') + 1] == 'env:' + release.windows.TOKEN_ENV
            assert argv[argv.index('--storetype') + 1] == 'TRUSTEDSIGNING'
            assert argv[argv.index('--tsmode') + 1] == 'RFC3161'
            assert argv[argv.index('--alias') + 1] == 'acct/prof'
            assert argv[argv.index('--keystore') + 1] == 'region.codesigning.azure.net'
            assert pathlib.Path(argv[argv.index('-jar') + 1]).read_bytes() == JAR
            assert not any(key.startswith('AZURE_') for key in env)
            assert set(env) == (set(OPERATOR_ENVIRONMENT) - set(FORBIDDEN_ENVIRONMENT)) | {release.windows.TOKEN_ENV}
            target = pathlib.Path(argv[-1])
            target.write_bytes(sign_bytes(target.read_bytes()))
            self.scan()
            return ''
        if tool == 'osslsigncode':
            self.calls.append(('run', argv))
            assert env is not None and release.windows.TOKEN_ENV not in env
            assert set(env) == set(OPERATOR_ENVIRONMENT) - set(FORBIDDEN_ENVIRONMENT)
            if argv[1] == 'verify':
                path = pathlib.Path(argv[argv.index('-in') + 1])
                with path.open('rb') as handle:
                    signed = release.windows.pe_certificate_table(handle, path.stat().st_size) is not None
                if self.mode == 'bad-signature' or not signed:
                    raise release.Refused('release command failed: windows verification (exit 1)')
                text = fixtures.REAL_VERIFY
                if self.mode == 'no-timestamp':
                    text = text.replace('Timestamp Server Signature verification: ok', 'Timestamp is not available')
                if self.mode == 'timestamp-failed':
                    text = text.replace('Timestamp Server Signature verification: ok',
                                        'Timestamp Server Signature verification: failed')
                if self.mode == 'other-signer':
                    text = text.replace('Serial : 33000EAD30CF6262C338E9EE440000000EAD30',
                                        'Serial : 33000EAD30CF6262C338E9EE440000000EAD31', 1)
                return text
            assert argv[1] == 'extract-signature'
            out = pathlib.Path(argv[argv.index('-out') + 1])
            out.write_bytes(b'\x30\x82' + bytes(40) if self.mode == 'no-countersignature'
                            else b'\x30' + release.windows.TIMESTAMP_OIDS[0] + bytes(8))
            return ''
        if tool == 'openssl':
            self.calls.append(('run', argv))
            assert env is not None and release.windows.TOKEN_ENV not in env
            text = fixtures.REAL_PKCS7
            if self.mode == 'wrong-signer':
                text = text.replace('CN=AceTeam', 'CN=Someone Else')
            if self.mode == 'no-profile-eku':
                text = text.replace('311.97.29725282', '311.97.1')
            return text
        return super().run(argv, env=env, timeout=timeout)


class WindowsStageTests(unittest.TestCase):
    def setUp(self):
        self.root = tempfile.mkdtemp(prefix='win-stage-proof-')
        self.addCleanup(shutil.rmtree, self.root, True)
        self.scratch = pathlib.Path(self.root) / 'tmp'
        self.scratch.mkdir()
        patcher = mock.patch.object(tempfile, 'tempdir', str(self.scratch))
        patcher.start()
        self.addCleanup(patcher.stop)
        repo = pathlib.Path(self.root) / 'repo'
        (repo / 'internal/protocol').mkdir(parents=True)
        (repo / 'internal/protocol/protocol.go').write_text('const FabricProtocolVersion = 1\n')
        self.fake = WindowsFake(repo)
        self.fake.scan_root = self.scratch
        environment = mock.patch.dict(os.environ, {'CITADEL_RELEASE_SIGNING_KEY': '/synthetic/key.pem'}, clear=True)
        environment.start()
        self.addCleanup(environment.stop)
        pin = mock.patch.object(release.windows, 'JSIGN_SHA256', hashlib.sha256(JAR).hexdigest())
        pin.start()
        self.addCleanup(pin.stop)
        team_pin = mock.patch.object(release, 'pinned_apple_team_id', return_value='TESTTEAM01')
        team_pin.start()
        self.addCleanup(team_pin.stop)
        self.token_requests = []
        self.stdout, self.stderr = io.StringIO(), io.StringIO()

    def transport(self, url, body):
        self.token_requests.append((url, body))
        return 200, json.dumps({'token_type': 'Bearer', 'access_token': TOKEN}).encode()

    def signer(self, credentials=FUTURE_GOOD, mode=0o600):
        credential = fixtures.CredentialFile(self, credentials, mode, base=self.root)
        jar = pathlib.Path(self.root) / 'jsign.jar'
        jar.write_bytes(JAR)
        roots = pathlib.Path(self.root) / 'roots.pem'
        roots.write_text('synthetic roots')
        environ = {**OPERATOR_ENVIRONMENT, release.windows.JAR_ENV: str(jar),
                   release.windows.TRUST_ENV: str(roots), **credential.environ}
        return release.windows.prepare(
            fixtures.ENDPOINT, 'acct', 'prof', environ,
            which=lambda name: '/fake/bin/' + name, transport=self.transport, stderr=self.stderr)

    def windows_stage(self, signer=None, fake=None):
        fake = fake or self.fake
        with contextlib.redirect_stdout(self.stdout), contextlib.redirect_stderr(self.stderr):
            release.sign_draft(fake, TAG, windows_stage=signer or self.signer())
        line = [x for x in self.stdout.getvalue().splitlines() if x.startswith('WINDOWS_STAGE_SHA256=')][-1]
        os.environ['CITADEL_WINDOWS_STAGE_SHA256'] = line.split('=', 1)[1]
        return line.split('=', 1)[1]

    def apple_stage(self, fake=None):
        fake = fake or self.fake

        def transform(_runner, directory, tag, _profile):
            metadata, dmgs = {}, {}
            for arch in ('amd64', 'arm64'):
                binary = draft.darwin_pair(arch)[1]
                (directory / f'citadel_{tag}_darwin_{arch}.tar.gz').write_bytes(draft.darwin_archive(binary))
                metadata[arch] = dict(
                    binary_sha256=hashlib.sha256(binary).hexdigest(),
                    notary_submission_id='11111111-2222-3333-4444-555555555555',
                    notary_status='Accepted', codesign_verified=True, hardened_runtime=True,
                    timestamp_requested=True, codesign_notarization_verified=True, team_id='TESTTEAM01')
                (directory / f'citadel_{tag}_darwin_{arch}.dmg').write_bytes(b'signed disk image')
                dmgs[arch] = dict(
                    bundled_binary_sha256=hashlib.sha256(binary).hexdigest(),
                    app_notary_submission_id='11111111-2222-3333-4444-555555555555',
                    dmg_notary_submission_id='11111111-2222-3333-4444-555555555555',
                    app_notary_status='Accepted', dmg_notary_status='Accepted',
                    app_codesign_verified=True, dmg_codesign_verified=True,
                    app_stapled=True, dmg_stapled=True, app_assessed=True,
                    hardened_runtime=True, timestamp_requested=True, team_id='TESTTEAM01')
            return {'darwin': metadata, 'dmg': dmgs}
        output = io.StringIO()
        with mock.patch.object(release.notary, 'notarize_release_assets', side_effect=transform), \
                mock.patch.object(release.sys, 'platform', 'darwin'), \
                contextlib.redirect_stdout(output):
            release.sign_draft(fake, TAG, notarize=True)
        line = [x for x in output.getvalue().splitlines() if x.startswith('STAGE_A_SHA256=')][-1]
        os.environ['CITADEL_APPLE_STAGE_A_SHA256'] = line.split('=', 1)[1]

    def sign_and_publish(self):
        with contextlib.redirect_stdout(io.StringIO()):
            release.sign_draft(self.fake, TAG)
            self.assertTrue(self.fake.release['draft'])
            self.assertIn('checksums.txt.sig', self.fake.bytes)
            release.sign_draft(self.fake, TAG, publish=True)
        self.assertFalse(self.fake.release['draft'])

    def remote_writes(self):
        return [a for k, a in self.fake.calls if k == 'run' and (
            a[:3] == ['gh', 'release', 'upload'] or a[:3] == ['gh', 'api', '--method'])]

    def uploads(self):
        return [a for k, a in self.fake.calls if k == 'run' and a[:3] == ['gh', 'release', 'upload']]

    # The stage itself.

    def test_stage_replaces_only_windows_assets_and_pins_signed_digests(self):
        original = dict(self.fake.bytes)
        digest = self.windows_stage()
        self.assertIn(
            ('git', ('diff', '--quiet', SHA, 'HEAD', '--',
                     'windows/installer.nsi', 'windows/upgrade.ps1',
                     'scripts/export-nsis-uninstaller.py')),
            self.fake.calls,
        )
        self.assertEqual(digest, hashlib.sha256(self.fake.bytes[release.WINDOWS_RECEIPT]).hexdigest())
        self.assertTrue(self.fake.release['draft'])
        self.assertNotIn('checksums.txt.sig', self.fake.bytes)
        self.assertEqual(self.fake.bytes['checksums.txt'], original['checksums.txt'])
        changed = {n for n in self.fake.bytes if original.get(n) != self.fake.bytes[n]}
        self.assertEqual(changed, {*release.windows_asset_names(TAG), release.WINDOWS_RECEIPT})
        uploads = self.uploads()
        self.assertEqual(len(uploads), 1)
        self.assertEqual({pathlib.Path(p).name for p in uploads[0][4:uploads[0].index('--repo')]}, changed)
        self.assertEqual(len(self.token_requests), 1)
        record = json.loads(self.fake.bytes[release.WINDOWS_RECEIPT])
        for name in release.installer_names(TAG):
            row = record['windows'][name]['files'][name]
            self.assertEqual(row['signed_sha256'], hashlib.sha256(self.fake.bytes[name]).hexdigest())
            self.assertNotEqual(row['unsigned_sha256'], hashlib.sha256(original[name]).hexdigest())
            self.assertEqual(row['signer_subject'], 'C=CA, ST=Ontario, L=Hamilton, O=AceTeam, CN=AceTeam')
            self.assertTrue(row['signature_verified'] and row['eku_verified'] and row['timestamped'])
            arch = 'amd64' if '_windows_amd64_' in name else 'arm64'
            zip_name = f'citadel_{TAG}_windows_{arch}.zip'
            self.assertEqual(record['windows'][name]['files']['citadel.exe'],
                             record['windows'][zip_name]['files']['citadel.exe'])
            uninstaller = record['windows'][name]['files']['Uninstall.exe']
            self.assertTrue(uninstaller['signature_verified'] and uninstaller['eku_verified']
                            and uninstaller['timestamped'])
            self.assertEqual(uninstaller['signer_subject'], row['signer_subject'])
            app = record['windows'][name]['files'].get('citadel-desktop.exe')
            self.assertEqual(app is not None, arch == 'amd64')
            if app:
                self.assertEqual(app['unsigned_sha256'], self.fake.receipt['desktop_app_sha256'])
                self.assertNotEqual(app['signed_sha256'], app['unsigned_sha256'])
        for name in release.windows_asset_names(TAG):
            if not name.endswith('.zip'):
                continue
            with zipfile.ZipFile(io.BytesIO(self.fake.bytes[name])) as archive:
                self.assertEqual(archive.namelist(), list(release.windows.ZIP_MEMBERS))
                for member in release.windows.ZIP_MEMBERS:
                    data = archive.read(member)
                    self.assertIsNotNone(release.windows.pe_certificate_table(io.BytesIO(data), len(data)))
                    self.assertEqual(record['windows'][name]['files'][member]['signed_sha256'],
                                     hashlib.sha256(data).hexdigest())
        # Two archive binaries, an uninstaller and a setup per architecture, and
        # the amd64 desktop app.
        java = [a for k, a in self.fake.calls if k == 'run' and os.path.basename(a[0]) == 'java']
        self.assertEqual(len(java), 9)
        nsis = [a for k, a in self.fake.calls if k == 'run' and os.path.basename(a[0]) == 'makensis']
        self.assertEqual(len(nsis), 4)

    def test_stage_refuses_changed_packaging_source_before_download_or_signing(self):
        self.fake.packaging_source_matches = False
        with self.assertRaisesRegex(release.Refused, 'Windows packaging files differ from the CI source'):
            self.windows_stage()
        self.assertFalse(any(kind == 'download' for kind, _ in self.fake.calls))
        self.assertEqual(self.token_requests, [])
        self.assertEqual(self.remote_writes(), [])

    def test_stages_compose_in_either_order_before_the_manifest_is_signed(self):
        for order in ('apple-first', 'windows-first'):
            with self.subTest(order=order):
                self.tearDown_fake()
                if order == 'apple-first':
                    self.apple_stage()
                    self.windows_stage()
                else:
                    self.windows_stage()
                    self.apple_stage()
                self.assertTrue(self.fake.release['draft'])
                self.assertNotIn('checksums.txt.sig', self.fake.bytes)
                original = json.loads(self.fake.bytes[release.WINDOWS_RECEIPT])['original_digests']
                self.assertEqual(
                    original, json.loads(self.fake.bytes[release.APPLE_RECEIPT])['original_digests'])
                self.sign_and_publish()
                manifest = self.fake.bytes['checksums.txt'].decode()
                for name in release.release_asset_names(TAG):
                    self.assertIn(f'{hashlib.sha256(self.fake.bytes[name]).hexdigest()}  {name}\n', manifest)
                    if '_windows_' in name or '_darwin_' in name:
                        self.assertNotEqual(hashlib.sha256(self.fake.bytes[name]).hexdigest(), original[name])
                    else:
                        self.assertEqual(hashlib.sha256(self.fake.bytes[name]).hexdigest(), original[name])
                self.assertTrue(self.fake.has_command(['bash', 'scripts/update-homebrew-tap.sh']))

    def tearDown_fake(self):
        repo = self.fake.root
        self.fake = WindowsFake(repo)
        self.fake.scan_root = self.scratch
        self.token_requests.clear()
        os.environ.pop('CITADEL_APPLE_STAGE_A_SHA256', None)
        os.environ.pop('CITADEL_WINDOWS_STAGE_SHA256', None)

    # The manifest-signing step.

    def test_sign_refuses_without_a_windows_receipt_before_any_signing(self):
        draft.stage_a(self.fake)
        with self.assertRaisesRegex(release.Refused, 'Windows stage receipt is missing'):
            release.sign_draft(self.fake, TAG)
        self.assertFalse(self.fake.has_command(['go', 'run', './scripts/releasesign', 'sign']))
        self.assertEqual(self.remote_writes(), [])

    def test_sign_refuses_missing_apple_team_pin_before_any_signing(self):
        draft.stage_a(self.fake)
        draft.stage_w(self.fake)
        with mock.patch.object(release, 'pinned_apple_team_id',
                               side_effect=release.Refused('local Apple team pin is unavailable')):
            with self.assertRaisesRegex(release.Refused, 'local Apple team pin is unavailable'):
                release.sign_draft(self.fake, TAG)
        self.assertFalse(self.fake.has_command(['go', 'run', './scripts/releasesign', 'sign']))

    def test_sign_requires_the_operator_digest_and_exact_windows_bytes(self):
        draft.stage_a(self.fake)
        draft.stage_w(self.fake)
        for value in ('', 'a' * 64, 'bad'):
            os.environ['CITADEL_WINDOWS_STAGE_SHA256'] = value
            with self.assertRaisesRegex(release.Refused, 'Windows-stage operator'):
                release.sign_draft(self.fake, TAG)
        draft.stage_w(self.fake)
        zip_name = release.windows_asset_names(TAG)[0]
        installer = release.installer_names(TAG)[0]
        edits = {
            'zip replaced by original': lambda: self.fake.bytes.__setitem__(
                zip_name, self.fake.original_bytes[zip_name]),
            'zip replaced by unsigned members': lambda: self.fake.bytes.__setitem__(
                zip_name, fixtures.windows_zip(fixtures.unsigned_members('other'))),
            'setup unsigned': lambda: self.fake.bytes.__setitem__(installer, fixtures.pe(b'x')),
            'setup changed': lambda: self.fake.bytes.__setitem__(
                installer, fixtures.pe(b'changed', signed=True)),
        }
        for name, edit in edits.items():
            with self.subTest(edit=name):
                draft.stage_w(self.fake)
                edit()
                self.fake.sync_assets()
                with self.assertRaises(release.Refused):
                    release.sign_draft(self.fake, TAG)
                self.assertFalse(self.fake.has_command(['go', 'run', './scripts/releasesign', 'sign']))
        self.assertEqual(self.remote_writes(), [])

    def test_receipt_claiming_a_signature_the_file_lacks_is_refused(self):
        draft.stage_a(self.fake)
        record = draft.stage_w(self.fake)
        installer = release.installer_names(TAG)[0]
        unsigned = fixtures.pe(b'unsigned setup')
        self.fake.bytes[installer] = unsigned
        row = record['windows'][installer]
        row['new_sha256'] = hashlib.sha256(unsigned).hexdigest()
        row['files'][installer]['signed_sha256'] = row['new_sha256']
        raw = json.dumps(record).encode()
        self.fake.bytes[release.WINDOWS_RECEIPT] = raw
        os.environ['CITADEL_WINDOWS_STAGE_SHA256'] = hashlib.sha256(raw).hexdigest()
        self.fake.sync_assets()
        with self.assertRaisesRegex(release.Refused, 'no Authenticode signature'):
            release.sign_draft(self.fake, TAG)
        self.assertFalse(self.fake.has_command(['go', 'run', './scripts/releasesign', 'sign']))

    def test_receipt_schema_edits_are_refused_before_signing(self):
        installer = release.installer_names(TAG)[0]
        zip_name = release.windows_asset_names(TAG)[0]
        edits = [
            lambda r: r.update(version=1), lambda r: r.update(version=True),
            lambda r: r.update(release_id=9), lambda r: r.update(commit='b' * 40),
            lambda r: r.update(extra=1), lambda r: r.update(tag='v9.9.9'),
            lambda r: r['windows'].pop(installer),
            lambda r: r['windows'].update(extra={}),
            lambda r: r['original_digests'].update({release.archive_names(TAG)[0]: 'a' * 64}),
            lambda r: r['windows'][installer].update(old_sha256='a' * 64),
            lambda r: r['windows'][installer].update(new_sha256='a' * 64),
            lambda r: r['windows'][installer].update(extra=1),
            lambda r: r['windows'][installer]['files'][installer].update(signature_verified=False),
            lambda r: r['windows'][installer]['files'][installer].update(eku_verified=1),
            lambda r: r['windows'][installer]['files'][installer].update(timestamped=False),
            lambda r: r['windows'][installer]['files'][installer].update(signer_subject='CN=Mallory'),
            lambda r: r['windows'][installer]['files'][installer].update(signer_subject='O=CN=AceTeamX'),
            lambda r: r['windows'][installer]['files'][installer].update(signer_subject='CN=AceTeam\n'),
            lambda r: r['windows'][installer]['files'][installer].update(signed_sha256='a' * 64),
            lambda r: r['windows'][installer]['files'][installer].pop('timestamped'),
            lambda r: r['windows'][installer]['files'].pop('Uninstall.exe'),
            lambda r: r['windows'][installer]['files']['Uninstall.exe'].update(signature_verified=False),
            lambda r: r['windows'][installer]['files'].pop('citadel-desktop.exe'),
            lambda r: r['windows'][installer]['files']['citadel-desktop.exe'].update(unsigned_sha256='a' * 64),
            lambda r: r['windows'][release.installer_names(TAG)[1]]['files'].update(
                {'citadel-desktop.exe': r['windows'][installer]['files']['citadel-desktop.exe']}),
            lambda r: r['windows'][installer]['files']['citadel.exe'].update(signed_sha256='a' * 64),
            lambda r: r['windows'][zip_name]['files'].pop('citadel-start.exe'),
            lambda r: r['windows'][zip_name]['files']['citadel.exe'].update(signed_sha256='a' * 64),
        ]
        for index, edit in enumerate(edits):
            with self.subTest(case=index):
                self.fake = WindowsFake(self.fake.root)
                self.fake.scan_root = self.scratch
                draft.stage_a(self.fake)
                record = draft.stage_w(self.fake)
                edit(record)
                raw = json.dumps(record).encode()
                self.fake.bytes[release.WINDOWS_RECEIPT] = raw
                os.environ['CITADEL_WINDOWS_STAGE_SHA256'] = hashlib.sha256(raw).hexdigest()
                self.fake.sync_assets()
                with self.assertRaises(release.Refused):
                    release.sign_draft(self.fake, TAG)
                self.assertFalse(self.fake.has_command(['go', 'run', './scripts/releasesign', 'sign']))

    def test_duplicate_receipt_fields_are_refused(self):
        draft.stage_a(self.fake)
        draft.stage_w(self.fake)
        raw = b'{"version":0,' + self.fake.bytes[release.WINDOWS_RECEIPT][1:]
        self.fake.bytes[release.WINDOWS_RECEIPT] = raw
        os.environ['CITADEL_WINDOWS_STAGE_SHA256'] = hashlib.sha256(raw).hexdigest()
        self.fake.sync_assets()
        with self.assertRaisesRegex(release.Refused, 'duplicate Windows stage'):
            release.sign_draft(self.fake, TAG)

    def test_published_release_without_receipts_still_finishes_its_tap_retry(self):
        self.fake.bytes['checksums.txt.sig'] = b'synthetic signature'
        self.fake.sync_assets()
        self.fake.release['draft'] = False
        self.fake.tag_sha = SHA
        with contextlib.redirect_stdout(io.StringIO()):
            release.sign_draft(self.fake, TAG, publish=True)
        self.assertEqual(self.remote_writes(), [])
        self.assertTrue(self.fake.has_command(['bash', 'scripts/update-homebrew-tap.sh']))

    # Stage preconditions and failures: nothing remote changes, and no token is
    # requested for a refusal that needs none.

    def test_stage_refusals_happen_before_any_token_or_remote_write(self):
        def tamper_input():
            self.fake.bytes[release.windows_asset_names(TAG)[0]] = fixtures.windows_zip(
                fixtures.unsigned_members('changed after CI'))

        def already_signed():
            name = release.installer_names(TAG)[0]
            self.fake.bytes[name] = fixtures.pe(b'preexisting', signed=True)

        def own_receipt():
            draft.stage_w(self.fake)

        def manifest_signature():
            self.fake.bytes['checksums.txt.sig'] = b'synthetic'

        def published():
            self.fake.release['draft'] = False

        for name, edit in (('tampered input', tamper_input), ('own receipt', own_receipt),
                           ('manifest signature', manifest_signature), ('published', published)):
            with self.subTest(case=name):
                self.fake = WindowsFake(self.fake.root)
                self.fake.scan_root = self.scratch
                edit()
                self.fake.sync_assets()
                self.token_requests.clear()
                with self.assertRaises(REFUSALS):
                    self.windows_stage()
                self.assertEqual(self.token_requests, [])
                self.assertEqual(self.remote_writes(), [])
        self.fake = WindowsFake(self.fake.root)
        self.fake.scan_root = self.scratch
        already_signed()
        self.fake.original_bytes[release.installer_names(TAG)[0]] = self.fake.bytes[release.installer_names(TAG)[0]]
        self.fake.bytes['checksums.txt'] = ''.join(
            f'{hashlib.sha256(self.fake.bytes[n]).hexdigest()}  {n}\n' for n in release.release_asset_names(TAG)
        ).encode()
        self.fake.receipt['checksums_sha256'] = hashlib.sha256(self.fake.bytes['checksums.txt']).hexdigest()
        self.fake.logs = release.MARKER + json.dumps(self.fake.receipt)
        self.fake.release['body'] = release.UNSIGNED_STATUS + '\n\n' + self.fake.logs + '\n'
        self.fake.sync_assets()
        with self.assertRaisesRegex(REFUSALS, 'already signed'):
            self.windows_stage()
        self.assertEqual(self.remote_writes(), [])

    def test_failed_verification_never_uploads(self):
        for mode in ('bad-signature', 'no-timestamp', 'timestamp-failed', 'no-countersignature',
                     'wrong-signer', 'no-profile-eku', 'other-signer'):
            with self.subTest(mode=mode):
                self.fake = WindowsFake(self.fake.root)
                self.fake.scan_root = self.scratch
                self.fake.mode = mode
                with self.assertRaises(REFUSALS):
                    self.windows_stage()
                self.assertEqual(self.remote_writes(), [])

    def test_missing_or_changed_embedded_executable_never_uploads(self):
        for mode in ('missing-uninstaller', 'tampered-embedded', 'tampered-cli',
                     'missing-app', 'foreign-app', 'tampered-app'):
            with self.subTest(mode=mode):
                self.fake = WindowsFake(self.fake.root)
                self.fake.scan_root = self.scratch
                self.fake.mode = mode
                with self.assertRaises(REFUSALS):
                    self.windows_stage()
                self.assertEqual(self.remote_writes(), [])
                self.assertFalse(self.fake.release['assets'] and release.WINDOWS_RECEIPT in self.fake.bytes)

    def test_failed_signing_or_token_never_uploads(self):
        def refuse(url, body):
            raise OSError('synthetic outage ' + body.decode())
        signer = self.signer()
        signer._transport = refuse
        with self.assertRaisesRegex(REFUSALS, 'token request failed'):
            self.windows_stage(signer)
        self.assertEqual(self.remote_writes(), [])
        original = self.fake.run

        def jsign_fails(argv, *, env=None, timeout=60):
            if os.path.basename(argv[0]) == 'java':
                raise release.Refused('release command failed: windows signing (exit 1)')
            return original(argv, env=env, timeout=timeout)
        with mock.patch.object(self.fake, 'run', side_effect=jsign_fails):
            with self.assertRaisesRegex(REFUSALS, 'windows signing'):
                self.windows_stage(self.signer())
        self.assertEqual(self.remote_writes(), [])

    def test_a_changed_draft_stops_before_replacement(self):
        self.fake.changed = True
        with self.assertRaises(release.Refused):
            self.windows_stage()
        self.assertFalse(any(a[:4] == ['gh', 'api', '--method', 'DELETE'] for _, a in self.fake.calls
                             if isinstance(a, list)))

    # Local configuration is validated before any download or network use.

    def test_local_configuration_failures_precede_everything(self):
        for name, build in (
            ('group readable', lambda: self.signer(mode=0o640)),
            ('missing variable', lambda: self.signer(credentials=FUTURE_GOOD.replace('AZURE_CLIENT_ID', 'AZURE_X'))),
            ('expired', lambda: self.signer(credentials=FUTURE_GOOD.replace('2099-01-01', '2020-01-01'))),
        ):
            with self.subTest(case=name), self.assertRaises(release.windows.Refused) as caught:
                build()
            self.assertNotIn(SECRET, str(caught.exception))
        self.assertEqual(self.token_requests, [])
        self.assertEqual(self.fake.calls, [])
        with self.assertRaisesRegex(release.windows.Refused, 'pinned release'):
            with mock.patch.object(release.windows, 'JSIGN_SHA256', 'a' * 64):
                self.signer()

    def test_expiring_secret_warns_without_leaking(self):
        soon = (release.windows.datetime.datetime.now(release.windows.datetime.timezone.utc).date()
                + release.windows.datetime.timedelta(days=5)).isoformat()
        self.signer(credentials=FUTURE_GOOD.replace('2099-01-01', soon))
        self.assertIn('expires in 5 day', self.stderr.getvalue())
        self.assertNotIn(SECRET, self.stderr.getvalue())

    def test_main_refuses_before_network_without_a_credential_file(self):
        argv = ['release_draft.py', 'windows', TAG, f'--endpoint={fixtures.ENDPOINT}',
                '--account=acct', '--profile=prof']
        stderr = io.StringIO()
        with mock.patch.object(release.sys, 'argv', argv), contextlib.redirect_stderr(stderr), \
                mock.patch.object(release, 'Runner') as runner:
            self.assertEqual(release.main(), 1)
        self.assertIn(release.windows.CREDENTIAL_ENV, stderr.getvalue())
        self.assertNotIn('Traceback', stderr.getvalue())
        self.assertEqual(runner.return_value.mock_calls, [])
        for argv in (['release_draft.py', 'windows', TAG], ['release_draft.py', 'windows', TAG, '--account=a']):
            with mock.patch.object(release.sys, 'argv', argv), contextlib.redirect_stderr(io.StringIO()):
                with self.assertRaises(SystemExit):
                    release.main()

    # Secret hygiene.

    def test_sentinel_secret_and_token_appear_nowhere(self):
        self.windows_stage()
        self.apple_stage()
        with contextlib.redirect_stdout(self.stdout):
            self.sign_and_publish()
        self.assertGreater(self.fake.leak_scans, 5)
        needles = (SECRET, TOKEN, GH_SENTINEL, 'SENTINEL')
        surfaces = {
            'stdout': self.stdout.getvalue(),
            'stderr': self.stderr.getvalue(),
            'argv': json.dumps([a for _, a in self.fake.calls if isinstance(a, list)], default=str),
            'receipt': self.fake.bytes[release.WINDOWS_RECEIPT].decode(),
            'apple receipt': self.fake.bytes[release.APPLE_RECEIPT].decode(),
            'notes': self.fake.release['body'],
            'api paths': json.dumps([a for k, a in self.fake.calls if k in ('api', 'pages')], default=str),
        }
        for name, data in self.fake.bytes.items():
            surfaces['asset ' + name] = data.decode('latin-1')
        for name, text in surfaces.items():
            for needle in needles:
                self.assertNotIn(needle, text, name)
        # Only the jsign child sees the token, and only through its environment.
        self.assertEqual(len(self.fake.environments), 16)
        self.assertEqual(sum(e.get(release.windows.TOKEN_ENV) == TOKEN for e in self.fake.environments), 9)
        self.assertEqual(sum(release.windows.TOKEN_ENV not in e for e in self.fake.environments), 7)
        # The secret went to the token endpoint body only.
        self.assertEqual(len(self.token_requests), 1)
        self.assertIn(SECRET, self.token_requests[0][1].decode())
        self.assertNotIn(SECRET, self.token_requests[0][0])
        self.assertEqual(list(self.scratch.rglob('*')), [])

    def test_real_runner_error_text_hides_arguments_and_output(self):
        runner = release.Runner(self.root)
        error = release.subprocess.CalledProcessError(1, ['java'], stderr=SECRET.encode())
        with mock.patch.object(release.subprocess, 'run', side_effect=error):
            with self.assertRaises(release.Refused) as caught:
                runner.run(['/usr/bin/java', '-jar', 'x', '--storepass', 'env:T'], env={release.windows.TOKEN_ENV: TOKEN})
        text = str(caught.exception)
        self.assertIn('windows signing', text)
        for needle in (SECRET, TOKEN, 'storepass', '/usr/bin'):
            self.assertNotIn(needle, text)
        self.assertEqual(release.step_label(['/usr/bin/osslsigncode', 'verify']), 'windows verification')
        self.assertEqual(release.step_label(['/usr/bin/openssl', 'pkcs7']), 'windows verification')
        self.assertEqual(release.step_label(['/usr/bin/other', 'x']), 'release command')


class ScriptDispatchTests(unittest.TestCase):
    scripts = pathlib.Path(__file__).resolve().parent

    def test_wrapper_requires_windows_only_and_three_options_once(self):
        with tempfile.TemporaryDirectory() as root:
            root = pathlib.Path(root)
            wrapper = root / 'sign-windows-draft.sh'
            wrapper.write_bytes((self.scripts / 'sign-windows-draft.sh').read_bytes())
            stub = root / 'release.sh'
            stub.write_text('#!/bin/bash\nprintf "%s\\n" "$@"\n')
            stub.chmod(0o700)
            good = [TAG, '--windows-only', '--endpoint', 'E', '--account', 'A', '--profile', 'P']
            result = subprocess.run(['bash', str(wrapper), *good], capture_output=True, text=True, timeout=5)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(result.stdout.splitlines(), ['--windows-only', TAG, 'E', 'A', 'P'])
            shuffled = [TAG, '--windows-only', '--profile', 'P', '--endpoint', 'E', '--account', 'A']
            result = subprocess.run(['bash', str(wrapper), *shuffled], capture_output=True, text=True, timeout=5)
            self.assertEqual(result.stdout.splitlines(), ['--windows-only', TAG, 'E', 'A', 'P'])
            for args in ([TAG], [TAG, '--windows-only'], [TAG, '--apple-only', '--endpoint', 'E', '--account', 'A', '--profile', 'P'],
                         [TAG, '--windows-only', '--endpoint', 'E', '--endpoint', 'E', '--account', 'A', '--profile', 'P'],
                         [TAG, '--windows-only', '--endpoint', 'E', '--account', 'A', '--unexpected', 'P'],
                         [TAG, '--windows-only', '--endpoint', 'E', '--account', 'A', '--profile']):
                result = subprocess.run(['bash', str(wrapper), *args], capture_output=True, text=True, timeout=5)
                self.assertEqual(result.returncode, 2, args)
                self.assertEqual(result.stdout, '')

    def test_release_script_dispatches_windows_stage_to_the_draft_module(self):
        with tempfile.TemporaryDirectory() as root:
            root = pathlib.Path(root)
            stub = root / 'python3'
            stub.write_text('#!/bin/bash\nprintf "%s\\n" "$@"\n')
            stub.chmod(0o700)
            environment = dict(os.environ, PATH=f'{root}:{os.environ["PATH"]}', CITADEL_RELEASE_GENTLE='off')
            result = subprocess.run(
                ['bash', str(self.scripts / 'release.sh'), '--windows-only', TAG, 'https://h', 'acct', 'prof'],
                capture_output=True, text=True, timeout=10, env=environment)
            self.assertEqual(result.returncode, 0, result.stderr)
            lines = result.stdout.splitlines()
            self.assertEqual(lines[:2], ['-I', '-B'])
            self.assertTrue(lines[2].endswith('release_draft.py'))
            self.assertEqual(lines[3:], ['windows', TAG, '--endpoint=https://h', '--account=acct', '--profile=prof'])
            result = subprocess.run(['bash', str(self.scripts / 'release.sh'), '--windows-only', TAG],
                                    capture_output=True, text=True, timeout=10, env=environment)
            self.assertNotEqual(result.returncode, 0)
            self.assertNotIn('release_draft.py', result.stdout)


if __name__ == '__main__':
    unittest.main()
