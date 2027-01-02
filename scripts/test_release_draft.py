"""Offline release orchestration proofs. All forge/build/sign transports are fake."""

import contextlib
import copy
import hashlib
import importlib.util
import io
import json
import os
import pathlib
import shlex
import tempfile
import tarfile
import unittest
from types import SimpleNamespace
from unittest import mock

spec = importlib.util.spec_from_file_location(
    'release_draft', pathlib.Path(__file__).with_name('release_draft.py')
)
release = importlib.util.module_from_spec(spec)
spec.loader.exec_module(release)
fixture_spec = importlib.util.spec_from_file_location('macho_fixtures', pathlib.Path(__file__).with_name('test_release_macho_signature.py'))
macho_fixtures = importlib.util.module_from_spec(fixture_spec)
fixture_spec.loader.exec_module(macho_fixtures)
signed_macho = macho_fixtures.signed_macho
binding_fixture_spec = importlib.util.spec_from_file_location('binding_fixtures', pathlib.Path(__file__).with_name('test_release_darwin_code_binding.py'))
binding_fixtures = importlib.util.module_from_spec(binding_fixture_spec)
binding_fixture_spec.loader.exec_module(binding_fixtures)
darwin_pair = binding_fixtures.pair
windows_fixture_spec = importlib.util.spec_from_file_location('windows_fixtures', pathlib.Path(__file__).with_name('test_release_windows_sign.py'))
windows_fixtures = importlib.util.module_from_spec(windows_fixture_spec)
windows_fixture_spec.loader.exec_module(windows_fixtures)

SHA = 'a' * 40
TAG = 'v2.242.0'
BRANCH = 'release/' + TAG
# Real GitHub semantics: a workflow_run-triggered run belongs to the default
# branch at the commit whose workflow file ran, not to the triggering branch.
MAIN_SHA = 'd' * 40
MAIN_ANCESTOR = 'c' * 40


def darwin_archive(data):
    output = io.BytesIO()
    with tarfile.open(fileobj=output, mode='w:gz') as archive:
        info = tarfile.TarInfo('citadel')
        info.size = len(data)
        archive.addfile(info, io.BytesIO(data))
    return output.getvalue()


def fake_attestation(receipt, *, tag=TAG, release_id=8, commit=SHA):
    return ('synthetic-attestation:' + tag + ':' + str(release_id) + ':' + commit + ':'
            + hashlib.sha256(receipt).hexdigest()).encode()


def stage_a(fake):
    """Synthetic maintainer attestation, never Apple or signing commands."""
    old = {name: hashlib.sha256(fake.original_bytes[name]).hexdigest()
           for name in release.release_asset_names(TAG)}
    rows, dmgs = {}, {}
    for arch in ('amd64', 'arm64'):
        name = f'citadel_{TAG}_darwin_{arch}.tar.gz'
        binary = darwin_pair(arch)[1]
        fake.bytes[name] = darwin_archive(binary)
        rows[arch] = dict(old_sha256=old[name], new_sha256=hashlib.sha256(fake.bytes[name]).hexdigest(),
                         binary_sha256=hashlib.sha256(binary).hexdigest(),
                         notary_submission_id='11111111-2222-3333-4444-555555555555',
                         notary_status='Accepted', codesign_verified=True, hardened_runtime=True,
                         timestamp_requested=True, codesign_notarization_verified=True, team_id='TESTTEAM01')
        dmg = f'citadel_{TAG}_darwin_{arch}.dmg'
        fake.bytes[dmg] = ('signed ' + dmg).encode()
        dmgs[arch] = dict(
            old_sha256=old[dmg], new_sha256=hashlib.sha256(fake.bytes[dmg]).hexdigest(),
            bundled_binary_sha256=hashlib.sha256(binary).hexdigest(),
            app_notary_submission_id='11111111-2222-3333-4444-555555555555',
            dmg_notary_submission_id='11111111-2222-3333-4444-555555555555',
            app_notary_status='Accepted', dmg_notary_status='Accepted',
            app_codesign_verified=True, dmg_codesign_verified=True,
            app_stapled=True, dmg_stapled=True, app_assessed=True,
            hardened_runtime=True, timestamp_requested=True, team_id='TESTTEAM01')
    record = dict(version=release.APPLE_RECEIPT_VERSION, tag=TAG, commit=SHA,
                  release_id=8, original_digests=old, darwin=rows, dmg=dmgs)
    fake.bytes[release.APPLE_RECEIPT] = json.dumps(record).encode()
    fake.bytes[release.APPLE_ATTESTATION] = fake_attestation(fake.bytes[release.APPLE_RECEIPT])
    os.environ['CITADEL_APPLE_STAGE_A_SHA256'] = hashlib.sha256(fake.bytes[release.APPLE_RECEIPT]).hexdigest()
    fake.sync_assets()
    return record


DESKTOP_APP = windows_fixtures.pe(b'desktop app')


def desktop_bundle(members=None):
    return windows_fixtures.windows_zip(members or {'citadel-desktop.exe': DESKTOP_APP})


def windows_assets(fake, signed):
    """Synthetic Windows assets: real zips of synthetic PEs, signed or not."""
    result = {}
    for name in release.windows_asset_names(TAG):
        if name.endswith('.zip'):
            members = (windows_fixtures.signed_members if signed else windows_fixtures.unsigned_members)(name)
            result[name] = windows_fixtures.windows_zip(members)
        else:
            result[name] = windows_fixtures.pe(name.encode(), signed=signed)
    return result


def stage_w(fake):
    """Synthetic Windows-stage attestation. No signing, verifier or network is used."""
    old = {name: hashlib.sha256(fake.original_bytes[name]).hexdigest()
           for name in release.release_asset_names(TAG)}
    rows = {}
    for name, data in windows_assets(fake, True).items():
        fake.bytes[name] = data
        files = {}
        if name.endswith('.zip'):
            members = windows_fixtures.signed_members(name)
            unsigned = windows_fixtures.unsigned_members(name)
            for member, blob in members.items():
                files[member] = windows_row(hashlib.sha256(unsigned[member]).hexdigest(), blob)
        else:
            files[name] = windows_row(old[name], data)
            arch = 'amd64' if '_windows_amd64_' in name else 'arm64'
            zip_name = f'citadel_{TAG}_windows_{arch}.zip'
            files['citadel.exe'] = rows[zip_name]['files']['citadel.exe']
            unsigned_uninstaller = windows_fixtures.pe(b'uninstaller')
            signed_uninstaller = windows_fixtures.pe(b'uninstaller', signed=True)
            files['Uninstall.exe'] = windows_row(
                hashlib.sha256(unsigned_uninstaller).hexdigest(), signed_uninstaller)
            if arch == 'amd64':
                files['citadel-desktop.exe'] = windows_row(
                    hashlib.sha256(DESKTOP_APP).hexdigest(),
                    windows_fixtures.pe(b'desktop app', signed=True))
        rows[name] = dict(old_sha256=old[name], new_sha256=hashlib.sha256(data).hexdigest(), files=files)
    record = dict(version=release.WINDOWS_RECEIPT_VERSION, tag=TAG, commit=SHA, release_id=8,
                  original_digests=old, windows=rows)
    fake.bytes[release.WINDOWS_RECEIPT] = json.dumps(record).encode()
    os.environ['CITADEL_WINDOWS_STAGE_SHA256'] = hashlib.sha256(fake.bytes[release.WINDOWS_RECEIPT]).hexdigest()
    fake.sync_assets()
    return record


def windows_row(unsigned, signed_bytes):
    return dict(unsigned_sha256=unsigned, signed_sha256=hashlib.sha256(signed_bytes).hexdigest(),
                signer_subject='C=US, O=Example Org, CN=AceTeam', signature_verified=True,
                eku_verified=True, timestamped=True)


def run_row(path, event, branch=BRANCH, sha=SHA):
    return {
        'id': 12,
        'path': path,
        'event': event,
        'head_branch': branch,
        'head_sha': sha,
        'status': 'completed',
        'conclusion': 'success',
        'repository': {'full_name': release.REPO},
        'head_repository': {'full_name': release.REPO},
        'check_suite_id': 4,
    }


def pr_row():
    return {
        'number': 5,
        'merged_at': '2026-11-19T00:00:00Z',
        'merge_commit_sha': SHA,
        'base': {'ref': BRANCH, 'repo': {'full_name': release.REPO}},
        'head': {'repo': {'full_name': release.REPO}},
    }


def full_rules():
    return [
        {'type': 'creation'},
        {'type': 'deletion'},
        {'type': 'non_fast_forward'},
        {'type': 'pull_request', 'parameters': {'required_approving_review_count': 1}},
        {
            'type': 'required_status_checks',
            'parameters': {'required_status_checks': [{'context': 'Build + Test'}]},
        },
    ]


def check_row():
    return {
        'id': 1,
        'name': 'Build + Test',
        'status': 'completed',
        'conclusion': 'success',
        'app': {'slug': 'github-actions'},
        'check_suite': {'id': 3},
    }


class Fake(release.Runner):
    """No actual commands, credentials, sockets or key reads."""

    def __init__(self, root):
        super().__init__(root)
        self.calls = []
        self.packaged = {}
        self.dirty = False
        self.main = SHA
        self.changed = False
        self.receipt = {
            'tag': TAG,
            'commit': SHA,
            'run_id': 12,
            'ci_run': 11,
            'pr': 5,
            'checksums_sha256': '',
            'desktop_app_sha256': hashlib.sha256(DESKTOP_APP).hexdigest(),
        }
        self.desktop_zip = desktop_bundle()
        self.desktop_edit = lambda row: None
        self.bytes = {
            name: ('synthetic ' + name).encode() for name in release.release_asset_names(TAG)
        }
        self.bytes.update(windows_assets(self, False))
        for arch in ('amd64', 'arm64'):
            self.bytes[f'citadel_{TAG}_darwin_{arch}.tar.gz'] = darwin_archive(darwin_pair(arch)[0])
        self.bytes['checksums.txt'] = ''.join(
            f'{hashlib.sha256(data).hexdigest()}  {name}\n'
            for name, data in self.bytes.items()
        ).encode()
        self.receipt['checksums_sha256'] = hashlib.sha256(
            self.bytes['checksums.txt']
        ).hexdigest()
        self.logs = release.MARKER + json.dumps(self.receipt)
        self.original_bytes = dict(self.bytes)
        self.asset_ids = {}
        self.next_asset_id = 20
        self.release = {
            'id': 8,
            'tag_name': TAG,
            'target_commitish': SHA,
            'draft': True,
            'prerelease': False,
            'body': release.UNSIGNED_STATUS + '\n\n' + self.logs + '\n',
        }
        self.sync_assets()
        self.runs = {
            '11': run_row('.github/workflows/ci.yml', 'push'),
            # The drafting run itself: on main at main's tip, as GitHub reports it.
            '12': run_row(release.WORKFLOW, 'workflow_run', 'main', MAIN_SHA),
        }
        self.checks = [check_row()]
        self.pr = pr_row()
        self.listed = True
        self.head = SHA
        self.origin_main = MAIN_SHA  # distinct, so a main/branch mix-up shows
        self.on_main = {MAIN_SHA, MAIN_ANCESTOR}
        self.changed_files = 'VERSION'
        self.rules = full_rules()
        self.fault = None
        self.release_reads = 0
        self.remote_tags = ''
        # Tag state: absent until the admin publish creates it.
        self.tag_sha = None
        self.created_tag_sha = SHA
        self.packaging_source_matches = True

    def sync_assets(self):
        for name in self.bytes:
            if name not in self.asset_ids:
                self.asset_ids[name] = self.next_asset_id
                self.next_asset_id += 1
        self.release['assets'] = [
            {
                'id': self.asset_ids[name],
                'name': name,
                'size': len(data),
                'state': 'uploaded',
                'digest': 'sha256:' + hashlib.sha256(data).hexdigest(),
                'updated_at': 'fixed',
            }
            for i, (name, data) in enumerate(self.bytes.items())
        ]

    def api(self, path):
        self.calls.append(('api', path))
        if path == f'actions/runs/{self.receipt["run_id"]}/artifacts?per_page=100':
            return {'total_count': 1, 'artifacts': [{
                'name': release.CI_DARWIN_ARTIFACT, 'expired': False,
                'size_in_bytes': sum(len(self.original_bytes[
                    f'citadel_{TAG}_darwin_{arch}.tar.gz']) for arch in ('amd64', 'arm64')),
            }]}
        if path == f'actions/runs/{self.receipt["ci_run"]}/artifacts?per_page=100':
            row = {
                'id': 77, 'name': release.DESKTOP_ARTIFACT, 'expired': False,
                'size_in_bytes': len(self.desktop_zip),
                'digest': 'sha256:' + hashlib.sha256(self.desktop_zip).hexdigest(),
                'workflow_run': {'id': 11, 'head_sha': SHA, 'head_branch': BRANCH},
            }
            self.desktop_edit(row)
            return {'total_count': 1, 'artifacts': [row]}
        if path.startswith('actions/runs/'):
            return copy.deepcopy(self.runs[path.rsplit('/', 1)[1]])
        if path == 'pulls/5':
            return copy.deepcopy(self.pr)
        if path == 'git/ref/tags/' + TAG:
            if self.tag_sha is None:
                raise release.Refused('release command failed: gh api (exit 1)')
            return {'object': {'type': 'commit', 'sha': self.tag_sha}}
        if path == 'releases/8':
            self.release_reads += 1
            result = copy.deepcopy(self.release)
            if self.changed and self.release_reads == 2:
                result['assets'][0]['id'] += 100
            return result
        raise AssertionError(path)

    def pages(self, path, key=None):
        self.calls.append(('pages', path))
        if 'check-runs' in path:
            return copy.deepcopy(self.checks)
        if '/pulls?' in path:
            return [copy.deepcopy(self.pr)]
        if path.startswith('rules/branches/'):
            self.calls.append(('rules', path))
            return copy.deepcopy(self.rules)
        if path == 'releases':
            return [copy.deepcopy(self.release)] if self.listed else []
        raise AssertionError(path)

    def git(self, *args):
        self.calls.append(('git', args))
        if args[0] == 'diff' and '--name-only' in args:
            return self.changed_files
        if args[:2] == ('merge-base', '--is-ancestor'):
            if args[2] not in self.on_main:
                raise release.Refused('release command failed: git merge-base (exit 1)')
            return ''
        if args[0] == 'diff':
            if not self.packaging_source_matches:
                raise release.Refused('release command failed: git diff (exit 1)')
            return ''
        if args[0] == 'status':
            return '?? stray.go' if self.dirty else ''
        if args[:2] == ('rev-parse', 'refs/remotes/origin/' + BRANCH):
            return self.main
        if args[:2] == ('rev-parse', 'refs/remotes/origin/main'):
            return self.origin_main
        if args == ('rev-parse', 'HEAD'):
            return self.head
        if args[0] == 'rev-parse':
            return SHA
        if args[0] == 'ls-remote':
            if '--tags' in args:
                return self.remote_tags
            if self.tag_sha:
                return f'{self.tag_sha}\trefs/tags/{TAG}'
            return ''
        return ''

    def download_artifact(self, artifact_id, path, size):
        self.calls.append(('artifact', artifact_id))
        path.write_bytes(self.desktop_zip)

    def download(self, asset_id, path, size):
        self.calls.append(('download', path.name))
        path.write_bytes(self.bytes[path.name])
        if self.fault == 'tampered-archive' and path.name.endswith(
            'linux_amd64.tar.gz'
        ):
            path.write_bytes(b'changed after CI')
        if self.fault == 'tampered-manifest' and path.name == 'checksums.txt':
            path.write_bytes(b'replaced manifest')

    def run(self, argv, *, env=None, timeout=60):
        self.calls.append(('run', argv))
        if self.fault == 'upload' and argv[:3] == ['gh', 'release', 'upload']:
            raise release.Refused('synthetic uncertain upload')
        if argv[:2] == ['go', 'build']:
            assert env['GOMAXPROCS'] == '4' and env['GOFLAGS'] == '-p=4'
            assert env['CGO_ENABLED'] == '0'
            pathlib.Path(argv[argv.index('-o') + 1]).write_bytes(b'synthetic binary')
        elif argv[0] == 'makensis':
            output = next(item.split('=', 1)[1] for item in argv if item.startswith('-DOUTPUT_FILE='))
            pathlib.Path(output).write_bytes(b'synthetic Windows setup')
        elif argv[:4] == ['go', 'run', './scripts/releasesign', 'verify-assets']:
            directory = pathlib.Path(argv[argv.index('--dir') + 1])
            for line in (directory / 'checksums.txt').read_text().splitlines():
                digest, name = line.split()
                release.require(
                    hashlib.sha256((directory / name).read_bytes()).hexdigest()
                    == digest,
                    'synthetic archive digest mismatch',
                )
        elif argv[:4] == ['go', 'run', './scripts/releasesign', 'sign']:
            pathlib.Path(argv[argv.index('--out') + 1]).write_bytes(
                b'synthetic signature'
            )
        elif argv[:4] == ['go', 'run', './scripts/releasesign', 'check-attest-key']:
            assert env['GOTOOLCHAIN'] == 'local'
            if self.fault == 'attest-key':
                raise release.Refused('SENTINEL PRIVATE DIAGNOSTIC')
            return 'stage A attestation key ok: key_id=synthetic\n'
        elif argv[:4] == ['go', 'run', './scripts/releasesign', 'attest']:
            assert env['GOTOOLCHAIN'] == 'local'
            receipt = pathlib.Path(argv[argv.index('--receipt') + 1]).read_bytes()
            pathlib.Path(argv[argv.index('--out') + 1]).write_bytes(fake_attestation(
                receipt, tag=argv[argv.index('--tag') + 1],
                release_id=int(argv[argv.index('--release-id') + 1]),
                commit=argv[argv.index('--commit') + 1]))
        elif argv[:4] == ['go', 'run', './scripts/releasesign', 'verify-attest']:
            receipt = pathlib.Path(argv[argv.index('--receipt') + 1]).read_bytes()
            signature = pathlib.Path(argv[argv.index('--sig') + 1]).read_bytes()
            expected = fake_attestation(
                receipt, tag=argv[argv.index('--tag') + 1],
                release_id=int(argv[argv.index('--release-id') + 1]),
                commit=argv[argv.index('--commit') + 1])
            release.require(signature == expected, 'synthetic attestation mismatch')
        elif argv[:3] == ['gh', 'run', 'view']:
            return self.logs
        elif argv[:3] == ['gh', 'run', 'download']:
            release.require(argv[3] == str(self.receipt['run_id'])
                            and argv[argv.index('--name') + 1] == release.CI_DARWIN_ARTIFACT,
                            'wrong CI Darwin artifact requested')
            target = pathlib.Path(argv[argv.index('--dir') + 1])
            for arch in ('amd64', 'arm64'):
                name = f'citadel_{TAG}_darwin_{arch}.tar.gz'
                if self.fault == 'missing-ci-original' and arch == 'arm64':
                    continue
                data = self.original_bytes[name]
                if self.fault == 'tampered-ci-original' and arch == 'arm64':
                    data += b'changed'
                (target / name).write_bytes(data)
            if self.fault == 'extra-ci-original':
                (target / 'unexpected.txt').write_text('synthetic')
        elif argv[:3] == ['gh', 'release', 'upload']:
            for item in argv[4:argv.index('--repo')]:
                path = pathlib.Path(item)
                self.bytes[path.name] = path.read_bytes()
            self.sync_assets()
        elif argv[:3] == ['gh', 'release', 'create']:
            for item in argv:
                if item.endswith('.zip'):
                    with release.zipfile.ZipFile(item) as archive:
                        self.packaged[pathlib.Path(item).name] = archive.namelist()
                elif item.endswith('.tar.gz'):
                    with release.tarfile.open(item) as archive:
                        self.packaged[pathlib.Path(item).name] = archive.getnames()
        elif argv[:3] == ['gh', 'api', '--method']:
            if argv[3] == 'DELETE':
                asset_id = int(argv[4].rsplit('/', 1)[1])
                name = next(name for name, ident in self.asset_ids.items() if ident == asset_id)
                del self.bytes[name]
                del self.asset_ids[name]
                self.sync_assets()
                return ''
            fields = dict(item.split('=', 1) for item in argv[5:] if '=' in item)
            if 'body' in fields:
                # GitHub renames a draft whose tag does not exist yet when an
                # update omits tag_name.
                self.release['tag_name'] = fields.get('tag_name', 'untagged-0123456789abcdef')
                self.release['target_commitish'] = fields.get(
                    'target_commitish', self.release['target_commitish'])
                self.release['body'] = fields['body']
                return ''
            self.release['draft'] = False
            self.tag_sha = self.created_tag_sha
        return ''

    def has_command(self, prefix):
        return any(
            kind == 'run' and args[: len(prefix)] == prefix for kind, args in self.calls
        )


class NotaryFake(Fake):
    """Model stable GitHub asset IDs and editable draft body for M4."""

    def __init__(self, root):
        super().__init__(root)
        self.asset_ids = {row['name']: row['id'] for row in self.release['assets']}
        self.next_asset_id = 100

    def sync_assets(self):
        if not getattr(self, 'asset_ids', None):
            return super().sync_assets()
        for name in self.bytes:
            if name not in self.asset_ids:
                self.asset_ids[name] = self.next_asset_id
                self.next_asset_id += 1
        self.release['assets'] = [
            {
                'id': self.asset_ids[name],
                'name': name,
                'size': len(data),
                'state': 'uploaded',
                'digest': 'sha256:' + hashlib.sha256(data).hexdigest(),
                'updated_at': 'fixed',
            }
            for name, data in self.bytes.items()
        ]

    def run(self, argv, *, env=None, timeout=60):
        if argv[:4] == ['gh', 'api', '--method', 'DELETE']:
            self.calls.append(('run', argv))
            asset_id = int(argv[4].rsplit('/', 1)[1])
            name = next(name for name, ident in self.asset_ids.items() if ident == asset_id)
            del self.asset_ids[name]
            del self.bytes[name]
            self.sync_assets()
            return ''
        if argv[:3] == ['gh', 'release', 'upload'] and len(argv) > 7:
            self.calls.append(('run', argv))
            for item in argv[4:argv.index('--repo')]:
                path = pathlib.Path(item)
                self.bytes[path.name] = path.read_bytes()
                self.asset_ids[path.name] = self.next_asset_id
                self.next_asset_id += 1
            self.sync_assets()
            return ''
        return super().run(argv, env=env, timeout=timeout)


def stage_macos_inputs(fake, root):
    source = root / 'macos-inputs'
    source.mkdir(exist_ok=True)
    for name in release.darwin_asset_names(TAG):
        (source / name).write_bytes(fake.bytes[name])
    return str(source)


class ReleaseDraftTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix='draft-proof-')
        self.addCleanup(self.tmp.cleanup)
        self.fake = Fake(pathlib.Path(self.tmp.name))
        macos_inputs = stage_macos_inputs(self.fake, pathlib.Path(self.tmp.name))
        protocol = pathlib.Path(self.tmp.name) / 'internal/protocol'
        protocol.mkdir(parents=True)
        (protocol / 'protocol.go').write_text('const FabricProtocolVersion = 1\n')
        self.env = mock.patch.dict(
            os.environ,
            {'CITADEL_RELEASE_SIGNING_KEY': '/synthetic/key.pem',
             'CITADEL_CI_MACOS_INPUT_DIR': macos_inputs},
            clear=True,
        )
        self.env.start()
        self.addCleanup(self.env.stop)
        team_pin = mock.patch.object(release, 'pinned_apple_team_id', return_value='TESTTEAM01')
        team_pin.start()
        self.addCleanup(team_pin.stop)

    def sign(self):
        if self.fake.release['draft'] and 'checksums.txt.sig' not in self.fake.bytes:
            if release.APPLE_RECEIPT not in self.fake.bytes:
                stage_a(self.fake)
            if release.WINDOWS_RECEIPT not in self.fake.bytes:
                stage_w(self.fake)
        with contextlib.redirect_stdout(io.StringIO()):
            release.sign_draft(self.fake, TAG)
            if self.fake.release['draft']:
                release.sign_draft(self.fake, TAG, publish=True)

    def test_dmg_stage_uses_fake_signing_notarization_and_stapling(self):
        unsigned = b'unsigned helper'
        signed = b'signed helper'
        image = pathlib.Path(self.tmp.name) / 'unsigned.dmg'
        image.write_bytes(b'unsigned disk image')

        class DmgRunner:
            def __init__(self):
                self.calls = []

            def run(self, argv, *, timeout=60):
                self.calls.append(argv)
                if argv[:2] == ['hdiutil', 'attach']:
                    mount = pathlib.Path(argv[argv.index('-mountpoint') + 1])
                    executables = mount / 'Citadel.app/Contents/MacOS'
                    executables.mkdir(parents=True)
                    (executables / 'citadel').write_bytes(unsigned)
                    (executables / 'citadel-desktop').write_bytes(b'desktop')
                elif argv[:2] == ['hdiutil', 'create']:
                    pathlib.Path(argv[argv.index('-o') + 1]).write_bytes(b'signed image')
                elif argv[0] == 'ditto':
                    pathlib.Path(argv[-1]).write_bytes(b'app archive')
                elif argv[:2] == ['xcrun', 'notarytool']:
                    return json.dumps({'id': '11111111-2222-3333-4444-555555555555',
                                       'status': 'Accepted'})
                return ''

        fake = DmgRunner()
        row = release.notary.notarize_dmg(
            fake, image, hashlib.sha256(unsigned).hexdigest(), signed,
            'test-profile', 'test-keychain', 'test-identity', 'TESTTEAM01')
        self.assertEqual(image.read_bytes(), b'signed image')
        self.assertEqual(row['bundled_binary_sha256'], hashlib.sha256(signed).hexdigest())
        self.assertTrue(row['app_stapled'] and row['dmg_stapled'])
        self.assertEqual(sum(argv[:2] == ['xcrun', 'notarytool'] for argv in fake.calls), 2)
        self.assertEqual(sum(argv[:2] == ['xcrun', 'stapler'] and argv[2] == 'staple'
                             for argv in fake.calls), 2)
        self.assertEqual(sum(argv[0] == 'codesign' and '--sign' in argv
                             for argv in fake.calls), 3)

        image.write_bytes(b'unsigned disk image')
        refused = DmgRunner()
        with self.assertRaisesRegex(release.notary.Refused, 'bundled helper differs'):
            release.notary.notarize_dmg(
                refused, image, hashlib.sha256(b'other').hexdigest(), signed,
                'test-profile', 'test-keychain', 'test-identity', 'TESTTEAM01')
        self.assertFalse(any(argv[0] == 'codesign' for argv in refused.calls))

    def test_dmg_stage_refuses_symlinked_executable_directories(self):
        unsigned = b'unsigned helper'
        signed = b'signed helper'
        image = pathlib.Path(self.tmp.name) / 'unsigned.dmg'
        image.write_bytes(b'unsigned disk image')

        for linked_dir in ('Contents', 'MacOS'):
            with self.subTest(linked_dir=linked_dir):
                outside = pathlib.Path(self.tmp.name) / f'outside-{linked_dir}'
                executables = outside / 'MacOS' if linked_dir == 'Contents' else outside
                executables.mkdir(parents=True)
                helper = executables / 'citadel'
                helper.write_bytes(unsigned)
                (executables / 'citadel-desktop').write_bytes(b'desktop')

                class DmgRunner:
                    def __init__(self):
                        self.calls = []

                    def run(self, argv, *, timeout=60):
                        self.calls.append(argv)
                        if argv[:2] == ['hdiutil', 'attach']:
                            mount = pathlib.Path(argv[argv.index('-mountpoint') + 1])
                            app = mount / 'Citadel.app'
                            if linked_dir == 'Contents':
                                app.mkdir()
                                (app / 'Contents').symlink_to(outside, target_is_directory=True)
                            else:
                                contents = app / 'Contents'
                                contents.mkdir(parents=True)
                                (contents / 'MacOS').symlink_to(outside, target_is_directory=True)
                        return ''

                runner = DmgRunner()
                with self.assertRaisesRegex(release.notary.Refused, 'symlink'):
                    release.notary.notarize_dmg(
                        runner, image, hashlib.sha256(unsigned).hexdigest(), signed,
                        'test-profile', 'test-keychain', 'test-identity', 'TESTTEAM01')
                self.assertEqual(helper.read_bytes(), unsigned)
                self.assertFalse(any(argv[0] == 'codesign' for argv in runner.calls))

    def test_platform_contract_is_exact(self):
        names = release.archive_names('v2.242.0')
        self.assertEqual(len(names), 6)
        self.assertIn('citadel_v2.242.0_windows_arm64.zip', names)
        self.assertIn('citadel_v2.242.0_linux_amd64.tar.gz', names)

    def test_sign_upload_publish_and_tap_are_ordered(self):
        self.sign()
        commands = [args for kind, args in self.fake.calls if kind == 'run']
        steps = [
            command[3]
            if command[:3] == ['go', 'run', './scripts/releasesign']
            else command[2]
            if command[:2] == ['gh', 'release']
            else command[0]
            for command in commands
        ]
        self.assertLess(steps.index('verify-assets'), steps.index('sign'))
        self.assertLess(steps.index('sign'), steps.index('verify'))
        self.assertLess(steps.index('verify'), steps.index('upload'))
        self.assertLess(steps.index('upload'), steps.index('bash'))
        self.assertFalse(self.fake.release['draft'])
        publish = next(
            command for command in commands if 'draft=false' in command
        )
        self.assertIn('repos/aceteam-ai/citadel-cli/releases/8', publish)
        self.assertIn('make_latest=legacy', publish)
        self.assertFalse(any('--clobber' in command for command in commands))

    def test_notarized_draft_keeps_ci_receipt_and_supports_signed_retry(self):
        self.fake = NotaryFake(pathlib.Path(self.tmp.name))
        original = dict(self.fake.bytes)

        def transform(_runner, directory, tag, profile):
            self.assertEqual((tag, profile), (TAG, 'citadel-notary'))
            metadata, dmgs = {}, {}
            for arch in ('amd64', 'arm64'):
                archive = directory / f'citadel_{tag}_darwin_{arch}.tar.gz'
                binary = darwin_pair(arch)[1]
                archive.write_bytes(darwin_archive(binary))
                metadata[arch] = dict(binary_sha256=hashlib.sha256(binary).hexdigest(),
                    notary_submission_id='11111111-2222-3333-4444-555555555555',
                    notary_status='Accepted', codesign_verified=True, hardened_runtime=True,
                    timestamp_requested=True, codesign_notarization_verified=True, team_id='TESTTEAM01')
                dmg = directory / f'citadel_{tag}_darwin_{arch}.dmg'
                dmg.write_bytes(b'signed disk image')
                dmgs[arch] = dict(
                    bundled_binary_sha256=hashlib.sha256(binary).hexdigest(),
                    app_notary_submission_id='11111111-2222-3333-4444-555555555555',
                    dmg_notary_submission_id='11111111-2222-3333-4444-555555555555',
                    app_notary_status='Accepted', dmg_notary_status='Accepted',
                    app_codesign_verified=True, dmg_codesign_verified=True,
                    app_stapled=True, dmg_stapled=True, app_assessed=True,
                    hardened_runtime=True, timestamp_requested=True, team_id='TESTTEAM01')
            return {'darwin': metadata, 'dmg': dmgs}

        class AppleEnvironment(dict):
            def get(self, key, default=None):
                if key == 'CITADEL_RELEASE_SIGNING_KEY':
                    raise AssertionError('Apple-only stage read manifest-key configuration')
                return super().get(key, default)
        apple_output = io.StringIO()
        with mock.patch.object(release.notary, 'notarize_release_assets', side_effect=transform), \
             mock.patch.object(release.sys, 'platform', 'darwin'), \
             mock.patch.object(release.os, 'environ', AppleEnvironment(os.environ)), \
             mock.patch.object(pathlib.Path, 'home', side_effect=AssertionError('Apple stage resolved key home')):
            with contextlib.redirect_stdout(apple_output):
                release.sign_draft(self.fake, TAG, notarize=True)
        self.assertTrue(self.fake.release['draft'])
        self.assertFalse(self.fake.has_command(['bash', 'scripts/update-homebrew-tap.sh']))
        self.assertFalse(self.fake.has_command(['gh', 'api', '--method', 'PATCH']))
        self.assertEqual(release.receipt_from(self.fake.release['body']), self.fake.receipt)
        self.assertIsNone(release.notarized_manifest_digest(self.fake.release['body']))
        self.assertEqual(self.fake.bytes['checksums.txt'], original['checksums.txt'])
        self.assertNotIn('checksums.txt.sig', self.fake.bytes)
        self.assertEqual(apple_output.getvalue().splitlines()[-1],
                         'STAGE_A_SHA256=' + hashlib.sha256(self.fake.bytes[release.APPLE_RECEIPT]).hexdigest())
        self.assertEqual(sum(line.startswith('STAGE_A_SHA256=') for line in apple_output.getvalue().splitlines()), 1)
        self.assertFalse(self.fake.has_command(['go', 'run', './scripts/releasesign', 'sign']))
        uploads = [a for k, a in self.fake.calls if k == 'run' and a[:3] == ['gh', 'release', 'upload']]
        self.assertEqual(len(uploads), 1)
        self.assertEqual({pathlib.Path(p).name for p in uploads[0][4:uploads[0].index('--repo')]},
                         {release.APPLE_RECEIPT, release.APPLE_ATTESTATION,
                          *release.darwin_asset_names(TAG)})
        self.assertEqual(self.fake.bytes['citadel_' + TAG + '_linux_amd64.tar.gz'],
                         original['citadel_' + TAG + '_linux_amd64.tar.gz'])
        os.environ['CITADEL_APPLE_STAGE_A_SHA256'] = hashlib.sha256(self.fake.bytes[release.APPLE_RECEIPT]).hexdigest()
        stage_w(self.fake)
        with contextlib.redirect_stdout(io.StringIO()):
            release.sign_draft(self.fake, TAG)
        self.assertTrue(self.fake.release['draft'])
        self.assertNotEqual(self.fake.bytes['checksums.txt'], original['checksums.txt'])
        self.assertIn('checksums.txt.sig', self.fake.bytes)
        with contextlib.redirect_stdout(io.StringIO()):
            release.sign_draft(self.fake, TAG, publish=True)
        self.assertFalse(self.fake.release['draft'])
        self.assertTrue(self.fake.has_command(['bash', 'scripts/update-homebrew-tap.sh']))
        self.assertFalse(self.fake.has_command(['gh', 'release', 'upload', TAG, '--clobber']))

    def test_stage_b_refuses_missing_or_changed_ci_original_before_release_key(self):
        for fault in ('missing-ci-original', 'tampered-ci-original', 'extra-ci-original'):
            with self.subTest(fault=fault):
                self.fake = Fake(pathlib.Path(self.tmp.name))
                stage_a(self.fake)
                stage_w(self.fake)
                self.fake.fault = fault
                with self.assertRaises(release.Refused):
                    release.sign_draft(self.fake, TAG)
                self.assertTrue(self.fake.has_command(['gh', 'run', 'download']))
                self.assertFalse(self.fake.has_command(
                    ['go', 'run', './scripts/releasesign', 'sign']))

    def test_stage_b_refuses_wrong_local_team_before_release_key(self):
        stage_a(self.fake)
        stage_w(self.fake)
        with mock.patch.object(release, 'pinned_apple_team_id', return_value='OTHERTEAM1'):
            with self.assertRaisesRegex(release.Refused, 'local pin'):
                release.sign_draft(self.fake, TAG)
        self.assertFalse(self.fake.has_command(
            ['go', 'run', './scripts/releasesign', 'sign']))

    def staged_and_signed(self):
        stage_a(self.fake)
        stage_w(self.fake)
        with contextlib.redirect_stdout(io.StringIO()):
            release.sign_draft(self.fake, TAG)

    def test_status_line_is_unsigned_in_draft_and_signed_before_publication(self):
        draft = self.fake.release['body']
        self.assertEqual(draft.splitlines()[0], release.UNSIGNED_STATUS)
        self.staged_and_signed()
        body = self.fake.release['body']
        self.assertTrue(self.fake.release['draft'])
        self.assertEqual(body.splitlines()[0], release.SIGNED_STATUS)
        self.assertNotIn('Unsigned', body)
        self.assertNotIn('Operator signing is required', body)
        # Publication writes no body: the signed body is the last body write.
        self.fake.calls.clear()
        with contextlib.redirect_stdout(io.StringIO()):
            release.sign_draft(self.fake, TAG, publish=True)
        self.assertFalse(self.fake.release['draft'])
        self.assertEqual(self.fake.release['body'], body)
        self.assertFalse(any(kind == 'run' and any(i.startswith('body=') for i in argv)
                             for kind, argv in self.fake.calls))

    def test_every_draft_patch_restates_tag_and_target(self):
        self.staged_and_signed()
        self.assertEqual(self.fake.release['tag_name'], TAG)
        self.assertEqual(self.fake.release['target_commitish'], SHA)
        with contextlib.redirect_stdout(io.StringIO()):
            release.sign_draft(self.fake, TAG, publish=True)
        patches = [argv for kind, argv in self.fake.calls
                   if kind == 'run' and argv[:4] == ['gh', 'api', '--method', 'PATCH']]
        self.assertEqual(len(patches), 2)
        self.assertTrue(any(item.startswith('body=') for item in patches[0]))
        self.assertIn('draft=false', patches[1])
        for argv in patches:
            self.assertIn('tag_name=' + TAG, argv)
            self.assertIn('target_commitish=' + SHA, argv)

    def test_body_patch_without_tag_name_never_reaches_success(self):
        stage_a(self.fake)
        stage_w(self.fake)
        original = self.fake.run

        def drop_tag(argv, **kwargs):
            if argv[:4] == ['gh', 'api', '--method', 'PATCH']:
                at = argv.index('tag_name=' + TAG)
                argv = argv[:at - 1] + argv[at + 1:]
            return original(argv, **kwargs)

        output = io.StringIO()
        with mock.patch.object(self.fake, 'run', side_effect=drop_tag):
            with self.assertRaisesRegex(release.Refused, 'metadata mismatch: tag_name'):
                with contextlib.redirect_stdout(output):
                    release.sign_draft(self.fake, TAG)
        self.assertNotIn('Signed draft verified', output.getvalue())

    def test_signed_body_keeps_receipt_and_manifest_lines_byte_identical(self):
        draft = self.fake.release['body']
        self.staged_and_signed()
        body = self.fake.release['body']
        receipt_lines = [line for line in draft.splitlines() if release.MARKER in line]
        self.assertEqual(len(receipt_lines), 1)
        self.assertEqual([line for line in body.splitlines() if release.MARKER in line], receipt_lines)
        self.assertEqual(release.receipt_from(body), self.fake.receipt)
        manifest = hashlib.sha256(self.fake.bytes['checksums.txt']).hexdigest()
        self.assertEqual(release.notarized_manifest_digest(body), manifest)
        self.assertIn('\n' + release.NOTARIZED_MARKER + manifest + '\n', body)
        # Only the status line differs from the draft body besides the manifest line.
        self.assertEqual(
            body.splitlines()[1:-1], draft.splitlines()[1:])
        # The published retry still parses both markers from the rewritten body.
        with contextlib.redirect_stdout(io.StringIO()):
            release.sign_draft(self.fake, TAG, publish=True)

    def test_status_rewrite_refuses_edited_status_before_any_remote_write(self):
        stage_a(self.fake)
        stage_w(self.fake)
        for edited in ('Signed release. Trust me.\n' + self.fake.logs + '\n',
                       self.fake.logs + '\n',
                       release.UNSIGNED_STATUS + ' \n' + self.fake.logs + '\n',):
            with self.subTest(edited=edited[:24]):
                self.fake.release['body'] = edited
                self.fake.calls.clear()
                with self.assertRaisesRegex(release.Refused, 'status line'):
                    with contextlib.redirect_stdout(io.StringIO()):
                        release.sign_draft(self.fake, TAG)
                self.assertFalse(self.fake.has_command(['gh', 'release', 'upload']))
                self.assertFalse(self.fake.has_command(['gh', 'api', '--method']))

    def test_body_changed_after_the_signed_write_is_not_accepted(self):
        stage_a(self.fake)
        stage_w(self.fake)
        original = self.fake.api

        def tampered(path):
            result = original(path)
            wrote = any(kind == 'run' and any(i.startswith('body=') for i in argv)
                        for kind, argv in self.fake.calls)
            if path == 'releases/8' and wrote:
                result['body'] += 'Injected by someone else\n'
            return result

        with mock.patch.object(self.fake, 'api', side_effect=tampered):
            with self.assertRaisesRegex(release.Refused, 'receipt update is uncertain'):
                with contextlib.redirect_stdout(io.StringIO()):
                    release.sign_draft(self.fake, TAG)

    def test_body_changed_before_publication_never_publishes(self):
        self.staged_and_signed()
        original = self.fake.api
        self.fake.release_reads = 0
        self.fake.calls.clear()

        def tampered(path):
            result = original(path)
            if path == 'releases/8' and self.fake.release_reads == 3:
                result['body'] = result['body'].replace(
                    release.SIGNED_STATUS, release.SIGNED_STATUS + ' Edited.')
            return result

        with mock.patch.object(self.fake, 'api', side_effect=tampered):
            with self.assertRaisesRegex(release.Refused, 'changed immediately before publication'):
                with contextlib.redirect_stdout(io.StringIO()):
                    release.sign_draft(self.fake, TAG, publish=True)
        self.assertTrue(self.fake.release['draft'])
        self.assertFalse(any(kind == 'run' and 'draft=false' in argv for kind, argv in self.fake.calls))
        self.assertFalse(self.fake.has_command(['bash']))

    def test_archive_and_manifest_tampering_stop_before_key_use(self):
        for fault in ('tampered-archive', 'tampered-manifest'):
            with self.subTest(fault=fault):
                self.fake = Fake(pathlib.Path(self.tmp.name))
                self.fake.fault = fault
                with self.assertRaises(release.Refused):
                    self.sign()
                self.assertFalse(
                    self.fake.has_command(
                        ['go', 'run', './scripts/releasesign', 'sign']
                    )
                )
                self.assertTrue(self.fake.release['draft'])

    def test_stage_b_requires_stage_a_before_key_or_remote_write(self):
        with self.assertRaisesRegex(release.Refused, 'stage A receipt is missing'):
            release.sign_draft(self.fake, TAG)
        self.assertFalse(self.fake.has_command(['go', 'run', './scripts/releasesign', 'sign']))
        self.assertFalse(self.fake.has_command(['gh', 'release', 'upload']))
        self.assertFalse(self.fake.has_command(['gh', 'api', '--method']))

    def test_stage_b_requires_explicit_digest_to_match_attestation_before_key(self):
        for expected in ('a' * 64, 'invalid'):
            with self.subTest(expected=expected):
                self.fake = Fake(pathlib.Path(self.tmp.name))
                stage_a(self.fake)
                os.environ['CITADEL_APPLE_STAGE_A_SHA256'] = expected
                with self.assertRaisesRegex(release.Refused, 'disagrees with attestation'):
                    release.sign_draft(self.fake, TAG)
                self.assertFalse(self.fake.has_command(['go', 'run', './scripts/releasesign', 'sign']))
                self.assertFalse(self.fake.has_command(['gh', 'release', 'upload']))

    def test_stage_b_accepts_attestation_without_manual_digest(self):
        stage_a(self.fake)
        stage_w(self.fake)
        os.environ.pop('CITADEL_APPLE_STAGE_A_SHA256', None)
        with contextlib.redirect_stdout(io.StringIO()):
            release.sign_draft(self.fake, TAG)
        self.assertTrue(self.fake.has_command(
            ['go', 'run', './scripts/releasesign', 'verify-attest']))
        self.assertTrue(self.fake.has_command(
            ['go', 'run', './scripts/releasesign', 'sign']))

    def test_stage_b_refuses_missing_or_forged_attestation_before_key(self):
        for fault in ('missing', 'forged'):
            with self.subTest(fault=fault):
                self.fake = Fake(pathlib.Path(self.tmp.name))
                stage_a(self.fake)
                if fault == 'missing':
                    self.fake.bytes.pop(release.APPLE_ATTESTATION)
                else:
                    self.fake.bytes[release.APPLE_ATTESTATION] = b'forged signature'
                self.fake.sync_assets()
                with self.assertRaises(release.Refused):
                    release.sign_draft(self.fake, TAG)
                self.assertFalse(self.fake.has_command(
                    ['go', 'run', './scripts/releasesign', 'sign']))
                self.assertFalse(self.fake.has_command(['gh', 'release', 'upload']))

    def test_stage_b_refuses_invalid_authenticated_stage_a_metadata(self):
        edits = [
            lambda row: row.update(version=True),
            lambda row: row.update(version=1),
            lambda row: row.update(release_id=9),
            lambda row: row.update(commit='b' * 40),
            lambda row: row.update(extra='unsupported'),
            lambda row: row['darwin'].pop('arm64'),
            lambda row: row['darwin']['amd64'].update(codesign_notarization_verified=False),
            lambda row: row['darwin']['amd64'].update(codesign_notarization_verified=1),
            lambda row: row['darwin']['amd64'].pop('codesign_notarization_verified'),
            lambda row: row['darwin']['amd64'].update(spctl_accepted=True),
            lambda row: row['darwin']['amd64'].update(codesign_verified=1),
            lambda row: row['darwin']['amd64'].update(hardened_runtime=False),
            lambda row: row['darwin']['amd64'].update(timestamp_requested=False),
            lambda row: row['darwin']['amd64'].update(notary_status='Invalid'),
            lambda row: row['darwin']['amd64'].update(notary_submission_id='not-a-submission'),
            lambda row: row['darwin']['amd64'].update(old_sha256='a' * 64),
            lambda row: row['darwin']['amd64'].update(new_sha256='a' * 64),
            lambda row: row['darwin']['amd64'].update(binary_sha256='a' * 64),
            lambda row: row['darwin']['amd64'].update(team_id='OTHERTEAM1'),
            lambda row: row['darwin']['amd64'].update(team_id='short'),
            lambda row: row.pop('dmg'),
            lambda row: row['dmg'].pop('arm64'),
            lambda row: row['dmg']['amd64'].update(app_stapled=False),
            lambda row: row['dmg']['amd64'].update(dmg_stapled=False),
            lambda row: row['dmg']['amd64'].update(dmg_notary_status='Invalid'),
            lambda row: row['dmg']['amd64'].update(new_sha256='a' * 64),
            lambda row: row['dmg']['amd64'].update(bundled_binary_sha256='a' * 64),
            lambda row: row['original_digests'].update({release.archive_names(TAG)[0]: 'a' * 64}),
        ]
        for index, edit in enumerate(edits):
            with self.subTest(case=index):
                self.fake = Fake(pathlib.Path(self.tmp.name))
                record = stage_a(self.fake)
                edit(record)
                raw = json.dumps(record).encode()
                self.fake.bytes[release.APPLE_RECEIPT] = raw
                self.fake.bytes[release.APPLE_ATTESTATION] = fake_attestation(raw)
                self.fake.sync_assets()
                os.environ['CITADEL_APPLE_STAGE_A_SHA256'] = hashlib.sha256(raw).hexdigest()
                with self.assertRaises(release.Refused):
                    release.sign_draft(self.fake, TAG)
                self.assertFalse(self.fake.has_command(['go', 'run', './scripts/releasesign', 'sign']))

    def test_stage_b_checks_signature_structure_independently_of_pinned_hashes(self):
        for variant, binary in (
            ('ad-hoc', signed_macho('amd64', flags=0x10002)),
            ('no-cms', signed_macho('amd64', cms=False)),
            ('wrong-arch', signed_macho('arm64')),
            ('wrong-team', signed_macho('amd64', team='OTHERTEAM1')),
        ):
            with self.subTest(variant=variant):
                self.fake = Fake(pathlib.Path(self.tmp.name))
                record = stage_a(self.fake)
                name = f'citadel_{TAG}_darwin_amd64.tar.gz'
                self.fake.bytes[name] = darwin_archive(binary)
                row = record['darwin']['amd64']
                row['new_sha256'] = hashlib.sha256(self.fake.bytes[name]).hexdigest()
                row['binary_sha256'] = hashlib.sha256(binary).hexdigest()
                raw = json.dumps(record).encode()
                self.fake.bytes[release.APPLE_RECEIPT] = raw
                self.fake.bytes[release.APPLE_ATTESTATION] = fake_attestation(raw)
                self.fake.sync_assets()
                os.environ['CITADEL_APPLE_STAGE_A_SHA256'] = hashlib.sha256(raw).hexdigest()
                with self.assertRaisesRegex(release.Refused, 'Mach-O'):
                    release.sign_draft(self.fake, TAG)
                self.assertFalse(self.fake.has_command(['go', 'run', './scripts/releasesign', 'sign']))
                self.assertFalse(self.fake.has_command(['gh', 'release', 'upload']))

    def test_stage_b_signs_without_apple_commands_or_publication_and_retry_is_read_only(self):
        stage_a(self.fake)
        stage_w(self.fake)
        with contextlib.redirect_stdout(io.StringIO()):
            release.sign_draft(self.fake, TAG)
        self.assertTrue(self.fake.release['draft'])
        self.assertTrue(self.fake.has_command(['go', 'run', './scripts/releasesign', 'sign']))
        uploads = [a for k, a in self.fake.calls if k == 'run' and a[:3] == ['gh', 'release', 'upload']]
        self.assertEqual(len(uploads), 1)
        self.assertEqual({pathlib.Path(p).name for p in uploads[0][4:uploads[0].index('--repo')]},
                         {'checksums.txt', 'checksums.txt.sig'})
        self.assertFalse(any(k == 'run' and a[0] in ('codesign', 'spctl', 'xcrun', 'security')
                             for k, a in self.fake.calls))
        self.assertFalse(any(k == 'run' and 'draft=false' in a for k, a in self.fake.calls))
        self.fake.calls.clear()
        with contextlib.redirect_stdout(io.StringIO()):
            release.sign_draft(self.fake, TAG)
        self.assertFalse(self.fake.has_command(['go', 'run', './scripts/releasesign', 'sign']))
        self.assertFalse(self.fake.has_command(['gh', 'release', 'upload']))
        self.assertFalse(self.fake.has_command(['gh', 'api', '--method']))

    def test_receipt_changed_after_signing_refuses_publication(self):
        stage_a(self.fake)
        stage_w(self.fake)
        with contextlib.redirect_stdout(io.StringIO()):
            release.sign_draft(self.fake, TAG)
        record = json.loads(self.fake.bytes[release.APPLE_RECEIPT])
        record['darwin']['amd64']['notary_submission_id'] = '66666666-2222-3333-4444-555555555555'
        self.fake.bytes[release.APPLE_RECEIPT] = json.dumps(record).encode()
        self.fake.sync_assets()
        self.fake.calls.clear()
        with self.assertRaisesRegex(release.Refused, 'disagrees with attestation'):
            release.sign_draft(self.fake, TAG, publish=True)
        self.assertFalse(self.fake.has_command(['gh', 'api', '--method']))
        self.assertFalse(self.fake.has_command(['go', 'run', './scripts/releasesign', 'sign']))

    def test_publish_draft_cannot_sign_or_publish_an_unsigned_stage_b(self):
        stage_a(self.fake)
        stage_w(self.fake)
        with self.assertRaisesRegex(release.Refused, 'sign the staged manifest'):
            release.sign_draft(self.fake, TAG, publish=True)
        self.assertFalse(self.fake.has_command(['go', 'run', './scripts/releasesign', 'sign']))
        self.assertFalse(self.fake.has_command(['gh', 'api', '--method']))

    def test_duplicate_stage_a_fields_are_refused_before_key(self):
        stage_a(self.fake)
        raw = self.fake.bytes[release.APPLE_RECEIPT]
        raw = b'{"version":1,' + raw[1:]
        self.fake.bytes[release.APPLE_RECEIPT] = raw
        self.fake.bytes[release.APPLE_ATTESTATION] = fake_attestation(raw)
        self.fake.sync_assets()
        os.environ['CITADEL_APPLE_STAGE_A_SHA256'] = hashlib.sha256(raw).hexdigest()
        with self.assertRaisesRegex(release.Refused, 'duplicate stage A'):
            release.sign_draft(self.fake, TAG)
        self.assertFalse(self.fake.has_command(['go', 'run', './scripts/releasesign', 'sign']))

    def test_stage_a_refuses_non_macos_and_existing_stage_a_without_key(self):
        with mock.patch.object(release.sys, 'platform', 'linux'):
            with self.assertRaisesRegex(release.Refused, 'requires macOS'):
                release.sign_draft(self.fake, TAG, notarize=True)
        self.assertEqual(self.fake.calls, [])
        stage_a(self.fake)
        with mock.patch.object(release.sys, 'platform', 'darwin'):
            with self.assertRaisesRegex(release.Refused, 'unsigned draft'):
                release.sign_draft(self.fake, TAG, notarize=True)
        self.assertFalse(self.fake.has_command(['go', 'run', './scripts/releasesign', 'sign']))

    def test_stage_a_unusable_attestation_key_refuses_before_notary_submission(self):
        self.fake.fault = 'attest-key'
        notarize = mock.Mock(side_effect=AssertionError('notary submission made'))
        with mock.patch.object(release.sys, 'platform', 'darwin'), \
             mock.patch.object(release.notary, 'notarize_archives', notarize):
            with self.assertRaises(release.Refused) as caught:
                release.sign_draft(self.fake, TAG, notarize=True)
        self.assertEqual(str(caught.exception),
                         'stage A attestation private key is unavailable or invalid')
        notarize.assert_not_called()
        self.assertFalse(self.fake.has_command(['gh', 'api', '--method']))
        self.assertFalse(self.fake.has_command(['go', 'run', './scripts/releasesign', 'attest']))

    def test_stage_a_changed_draft_refuses_before_replacement(self):
        self.fake.changed = True
        def transform(_runner, directory, _tag, _profile):
            record = stage_a(self.fake)
            self.fake.bytes.pop(release.APPLE_RECEIPT)
            self.fake.bytes.pop(release.APPLE_ATTESTATION)
            self.fake.sync_assets()
            for name in release.darwin_asset_names(TAG):
                (directory / name).write_bytes(self.fake.bytes[name])
            return {kind: {arch: {k: v for k, v in row.items()
                                  if k not in ('old_sha256', 'new_sha256')}
                           for arch, row in record[kind].items()}
                    for kind in ('darwin', 'dmg')}
        with mock.patch.object(release.sys, 'platform', 'darwin'), \
             mock.patch.object(release.notary, 'notarize_release_assets', side_effect=transform):
            with self.assertRaisesRegex(release.Refused, 'changed before'):
                release.sign_draft(self.fake, TAG, notarize=True)
        self.assertFalse(self.fake.has_command(['gh', 'api', '--method']))
        self.assertFalse(self.fake.has_command(['go', 'run', './scripts/releasesign', 'sign']))

    def test_matching_forged_archives_and_manifest_cannot_replace_ci_receipt(self):
        self.fake.bytes[next(iter(self.fake.bytes))] = b'forged archive'
        self.fake.bytes['checksums.txt'] = ''.join(
            f'{hashlib.sha256(self.fake.bytes[name]).hexdigest()}  {name}\n'
            for name in release.release_asset_names(TAG)
        ).encode()
        self.fake.sync_assets()
        with self.assertRaisesRegex(release.Refused, 'successful CI build|after CI'):
            self.sign()
        self.assertFalse(
            self.fake.has_command(['go', 'run', './scripts/releasesign', 'sign'])
        )

    def test_stage_a_installer_changed_after_ci_is_refused_before_signing(self):
        stage_a(self.fake)
        stage_w(self.fake)
        name = release.installer_names(TAG)[0]
        self.fake.bytes[name] = b'changed Windows installer'
        self.fake.sync_assets()
        with self.assertRaisesRegex(release.Refused, 'Windows installer changed after CI'):
            self.sign()
        self.assertFalse(self.fake.has_command(['go', 'run', './scripts/releasesign', 'sign']))

    def test_wrong_ci_identity_or_edited_receipt_stops_before_download(self):
        for field, value in [
            ('head_sha', 'b' * 40),
            ('event', 'pull_request'),
            ('path', '.github/workflows/other.yml'),
            ('conclusion', 'failure'),
            ('head_repository', {'full_name': 'foreign/repo'}),
        ]:
            with self.subTest(field=field):
                self.fake = Fake(pathlib.Path(self.tmp.name))
                self.fake.runs['12'][field] = value
                with self.assertRaises(release.Refused):
                    self.sign()
                self.assertFalse(any(k == 'download' for k, _ in self.fake.calls))
        self.fake = Fake(pathlib.Path(self.tmp.name))
        self.fake.logs = self.fake.logs.replace('a' * 40, 'b' * 40)
        with self.assertRaisesRegex(release.Refused, 'CI log receipt'):
            self.sign()

    def test_changed_draft_and_uncertain_upload_never_publish(self):
        for kind in ('changed', 'upload'):
            self.fake = Fake(pathlib.Path(self.tmp.name))
            self.fake.changed = kind == 'changed'
            self.fake.fault = 'upload' if kind == 'upload' else None
            with self.assertRaises(release.Refused):
                self.sign()
            self.assertFalse(any(kind == 'run' and 'draft=false' in argv for kind, argv in self.fake.calls))
            self.assertFalse(self.fake.has_command(['bash']))

    def test_asset_changed_after_signature_upload_never_publishes(self):
        original = self.fake.api

        def late_change(path):
            result = original(path)
            if path == 'releases/8' and self.fake.release_reads == 4:
                result['assets'][0]['id'] += 100
            return result

        with mock.patch.object(self.fake, 'api', side_effect=late_change):
            with self.assertRaises(release.Refused):
                self.sign()
        self.assertTrue(self.fake.has_command(['gh', 'release', 'upload']))
        self.assertFalse(any(kind == 'run' and 'draft=false' in argv for kind, argv in self.fake.calls))
        self.assertFalse(self.fake.has_command(['bash']))

    def test_remote_floor_blocks_legacy_jumps_and_old_published_retries(self):
        for signed in (False, True):
            self.fake = Fake(pathlib.Path(self.tmp.name))
            self.fake.remote_tags = SHA + '\trefs/tags/v2.999.0\n'
            if signed:
                self.fake.bytes['checksums.txt.sig'] = b'synthetic signature'
                self.fake.sync_assets()
                self.fake.release['draft'] = False
                self.fake.tag_sha = SHA
            with self.assertRaisesRegex(release.Refused, 'remote version floor'):
                self.sign()
            self.assertFalse(any(k == 'download' for k, _ in self.fake.calls))
            self.assertFalse(self.fake.has_command(['go']))
            self.assertFalse(self.fake.has_command(['bash']))

        for remote in ('v2.242.0', 'v2.242.0-rc.9', 'v2.241.0'):
            self.fake.remote_tags = SHA + '\trefs/tags/' + remote
            release.require_version_floor(self.fake, TAG)
        self.fake.remote_tags = SHA + '\trefs/tags/v2.243.0-rc.1'
        with self.assertRaises(release.Refused):
            release.require_version_floor(self.fake, TAG)

    def test_ci_remote_floor_refuses_before_build_or_tag_push(self):
        self.fake.remote_tags = SHA + '\trefs/tags/v2.999.0\n'
        self.fake.listed = False
        with mock.patch.object(
            release.version, 'plan', return_value={'candidate': True, 'tag': TAG}
        ):
            with self.assertRaisesRegex(release.Refused, 'remote version floor'):
                release.ci_draft(self.fake, SHA, '11', '12')
        self.assertFalse(self.fake.has_command(['go', 'build']))
        self.assertFalse(any(k == 'git' and v[0] == 'push' for k, v in self.fake.calls))

    def test_published_signed_retry_only_verifies_and_finishes_tap(self):
        self.fake.bytes['checksums.txt.sig'] = b'synthetic signature'
        self.fake.sync_assets()
        self.fake.release['draft'] = False
        self.fake.tag_sha = SHA
        self.sign()
        self.assertFalse(
            self.fake.has_command(['go', 'run', './scripts/releasesign', 'sign'])
        )
        self.assertFalse(self.fake.has_command(['gh', 'release', 'upload']))
        self.assertFalse(self.fake.has_command(['gh', 'api', '--method']))
        self.assertTrue(
            self.fake.has_command(['bash', 'scripts/update-homebrew-tap.sh'])
        )

    def test_published_signed_retry_does_not_need_ci_darwin_artifact(self):
        self.sign()
        self.assertFalse(self.fake.release['draft'])
        self.fake.calls.clear()
        self.fake.fault = 'missing-ci-original'

        self.sign()

        self.assertFalse(self.fake.has_command(['gh', 'run', 'download']))
        self.assertFalse(any(
            kind == 'api' and '/artifacts?' in path
            for kind, path in self.fake.calls if kind == 'api'
        ))
        self.assertFalse(self.fake.has_command(['go', 'run', './scripts/releasesign', 'sign']))
        self.assertTrue(self.fake.has_command(['bash', 'scripts/update-homebrew-tap.sh']))

    def test_sign_refuses_target_commitish_mismatch(self):
        for value in ('main', 'b' * 40):
            self.fake = Fake(pathlib.Path(self.tmp.name))
            self.fake.release['target_commitish'] = value
            with self.assertRaisesRegex(release.Refused, 'draft target'):
                self.sign()
            self.assertFalse(any(k == 'download' for k, _ in self.fake.calls))
            self.assertFalse(self.fake.has_command(['gh', 'api', '--method']))

    def test_sign_refuses_when_tag_exists_at_another_commit_or_exact(self):
        for sha in ('b' * 40, SHA):
            self.fake = Fake(pathlib.Path(self.tmp.name))
            self.fake.tag_sha = sha
            with self.assertRaisesRegex(release.Refused, 'already exists'):
                self.sign()
            self.assertFalse(any(k == 'download' for k, _ in self.fake.calls))
            self.assertFalse(self.fake.has_command(['gh', 'api', '--method']))

    def test_tag_at_wrong_commit_after_publish_refuses_before_tap(self):
        self.fake.created_tag_sha = 'b' * 40
        with self.assertRaisesRegex(release.Refused, 'differs from the CI commit'):
            self.sign()
        self.assertTrue(self.fake.has_command(['gh', 'api', '--method']))
        self.assertFalse(self.fake.has_command(['bash']))

    def test_publish_creates_tag_at_receipt_commit_then_taps(self):
        self.sign()
        self.assertEqual(self.fake.tag_sha, SHA)
        self.assertTrue(
            self.fake.has_command(['bash', 'scripts/update-homebrew-tap.sh'])
        )

    def test_published_retry_with_tag_at_another_commit_refuses(self):
        self.fake.bytes['checksums.txt.sig'] = b'synthetic signature'
        self.fake.sync_assets()
        self.fake.release['draft'] = False
        self.fake.tag_sha = 'b' * 40
        with self.assertRaisesRegex(release.Refused, 'differs from the CI commit'):
            self.sign()
        self.assertFalse(self.fake.has_command(['bash']))

    def test_ci_never_pushes_and_drafts_with_target_commit(self):
        self.fake.listed = False
        with (
            mock.patch.object(
                release.version, 'plan', return_value={'candidate': True, 'tag': TAG}
            ),
            contextlib.redirect_stdout(io.StringIO()),
        ):
            release.ci_draft(self.fake, SHA, '11', '12')
        self.assertFalse(any(k == 'git' and v[0] == 'push' for k, v in self.fake.calls))
        create = next(
            v
            for k, v in self.fake.calls
            if k == 'run' and v[:3] == ['gh', 'release', 'create']
        )
        self.assertEqual(create[create.index('--target') + 1], SHA)
        self.assertNotIn('--verify-tag', create)

    def test_ci_refuses_existing_remote_tag_at_any_commit(self):
        self.fake.listed = False
        for sha in ('b' * 40, SHA):
            self.fake.tag_sha = sha
            with mock.patch.object(
                release.version, 'plan', return_value={'candidate': True, 'tag': TAG}
            ):
                with self.assertRaisesRegex(release.Refused, 'already exists'):
                    release.ci_draft(self.fake, SHA, '11', '12')
            self.assertFalse(self.fake.has_command(['go', 'build']))
            self.assertFalse(self.fake.has_command(['gh', 'release', 'create']))

    def test_ci_cannot_sign_and_dirty_or_stale_checkout_refused(self):
        os.environ['GITHUB_ACTIONS'] = 'true'
        with self.assertRaisesRegex(release.Refused, 'forbidden in CI'):
            self.sign()
        del os.environ['GITHUB_ACTIONS']
        for dirty, main in ((True, SHA), (False, 'b' * 40)):
            self.fake.dirty, self.fake.main = dirty, main
            with self.assertRaises(release.Refused):
                self.sign()
            self.assertFalse(self.fake.has_command(['go']))

    def test_red_pending_and_latest_attempt_gates(self):
        for conclusion, status in [
            ('failure', 'completed'),
            ('success', 'in_progress'),
            ('skipped', 'completed'),
        ]:
            check = check_row()
            check.update(conclusion=conclusion, status=status)
            with self.assertRaises(release.Refused):
                release.green_checks([check])
        older = check_row()
        older.update(conclusion='failure', id=0)
        release.green_checks([older, check_row()])
        pending = check_row()
        pending.update(id=2, status='in_progress', conclusion=None)
        with self.assertRaises(release.Refused):
            release.green_checks([check_row(), pending])

    def test_ci_no_bump_has_no_build_or_remote_write(self):
        with (
            mock.patch.object(
                release.version, 'plan', return_value={'candidate': False}
            ),
            contextlib.redirect_stdout(io.StringIO()),
        ):
            release.ci_draft(self.fake, SHA, '11', '12')
        self.assertFalse(self.fake.has_command(['go']))
        self.assertFalse(any(k == 'git' and v[0] == 'push' for k, v in self.fake.calls))

    def test_ci_builds_six_unsigned_archives_and_only_creates_draft(self):
        self.fake.listed = False
        with (
            mock.patch.object(
                release.version, 'plan', return_value={'candidate': True, 'tag': TAG}
            ),
            contextlib.redirect_stdout(io.StringIO()) as output,
        ):
            release.ci_draft(self.fake, SHA, '11', '12')
        receipt = release.receipt_from(output.getvalue())
        self.assertEqual(receipt['commit'], SHA)
        self.assertTrue(self.fake.has_command(['gh', 'release', 'create']))
        create = next(
            v
            for k, v in self.fake.calls
            if k == 'run' and v[:3] == ['gh', 'release', 'create']
        )
        self.assertIn('--draft', create)
        self.assertEqual(len([x for x in create if x.endswith(('.zip', '.tar.gz'))]), 6)
        self.assertEqual(len([x for x in create if x.endswith('_setup.exe')]), 2)
        self.assertEqual(len([x for x in create if x.endswith('.dmg')]), 2)
        self.assertEqual(
            sum(1 for kind, args in self.fake.calls if kind == 'run' and args[0] == 'makensis'),
            2,
        )
        # Only the amd64 setup carries the app, and the receipt names its bytes.
        self.assertEqual(receipt['desktop_app_sha256'], hashlib.sha256(DESKTOP_APP).hexdigest())
        for args in (v for k, v in self.fake.calls if k == 'run' and v[0] == 'makensis'):
            self.assertEqual(any(x.startswith('-DDESKTOP_EXE=') for x in args),
                             any(x.endswith('_windows_amd64_setup.exe') for x in args))
        self.assertFalse(any('citadel-desktop' in item for item in create))
        self.assertFalse(
            self.fake.has_command(['go', 'run', './scripts/releasesign', 'sign'])
        )
        self.assertFalse(self.fake.has_command(['bash']))

        for name in release.archive_names(TAG):
            expected = (
                ['citadel.exe', 'citadel-start.exe']
                if name.endswith('.zip')
                else ['citadel']
            )
            self.assertEqual(self.fake.packaged[name], expected)

        builds = [
            v for k, v in self.fake.calls
            if k == 'run' and v[:2] == ['go', 'build']
        ]
        self.assertEqual(len(builds), 6)
        for command in builds:
            self.assertEqual(command.count('-tags=ts_omit_peerapiserver'), 1)

    def test_ci_macos_inputs_require_exact_archives_and_dmgs(self):
        source = pathlib.Path(os.environ['CITADEL_CI_MACOS_INPUT_DIR'])
        destination = pathlib.Path(self.tmp.name) / 'copied'
        destination.mkdir()
        release.copy_macos_inputs(str(source), destination, TAG)
        self.assertEqual({item.name for item in destination.iterdir()},
                         set(release.darwin_asset_names(TAG)))
        for name in release.darwin_asset_names(TAG):
            self.assertEqual((destination / name).read_bytes(), self.fake.bytes[name])

        missing = source / release.dmg_names(TAG)[0]
        missing.unlink()
        with self.assertRaisesRegex(release.Refused, 'incomplete'):
            release.copy_macos_inputs(str(source), destination, TAG)
        missing.symlink_to(destination / missing.name)
        with self.assertRaisesRegex(release.Refused, 'regular file'):
            release.copy_macos_inputs(str(source), destination, TAG)

    def test_ci_refuses_a_desktop_app_not_bound_to_the_approved_run(self):
        app = {'citadel-desktop.exe': DESKTOP_APP}
        arm = bytearray(DESKTOP_APP)
        arm[68:70] = (0xaa64).to_bytes(2, 'little')
        run = {'id': 11, 'head_sha': SHA, 'head_branch': BRANCH}
        for label, change, members in (
            ('other run', {'workflow_run': dict(run, id=12)}, app),
            ('other commit', {'workflow_run': dict(run, head_sha='b' * 40)}, app),
            ('other branch', {'workflow_run': dict(run, head_branch='main')}, app),
            ('no origin', {'workflow_run': None}, app),
            ('expired', {'expired': True}, app),
            ('oversized', {'size_in_bytes': release.MAX_DESKTOP + 1}, app),
            ('other name', {'name': 'other'}, app),
            ('digest', {'digest': 'sha256:' + 'a' * 64}, app),
            ('no digest', {'digest': None}, app),
            ('extra file', {}, dict(app, extra=b'x')),
            ('wrong file', {}, {'citadel.exe': DESKTOP_APP}),
            ('not a program', {}, {'citadel-desktop.exe': b'x' * 512}),
            ('arm64', {}, {'citadel-desktop.exe': bytes(arm)}),
            ('signed', {}, {'citadel-desktop.exe': windows_fixtures.pe(b'app', signed=True)}),
        ):
            with self.subTest(case=label):
                self.fake.listed = False
                self.fake.calls.clear()
                self.fake.desktop_zip = desktop_bundle(members)
                self.fake.desktop_edit = lambda row, change=change: row.update(change)
                with (mock.patch.object(release.version, 'plan',
                                        return_value={'candidate': True, 'tag': TAG}),
                      contextlib.redirect_stdout(io.StringIO()),
                      self.assertRaisesRegex(release.Refused, 'CI desktop app')):
                    release.ci_draft(self.fake, SHA, '11', '12')
                self.assertFalse(self.fake.has_command(['go', 'build']))
                self.assertFalse(self.fake.has_command(['gh', 'release', 'create']))

    def test_ci_builds_and_uploads_the_app_on_every_push(self):
        ci = (pathlib.Path(__file__).resolve().parent.parent / '.github/workflows/ci.yml').read_text()
        job = ci[ci.index('\n  windows-desktop:'):]
        self.assertIn('name: ' + release.DESKTOP_ARTIFACT, job)
        self.assertIn('path: desktop/src-tauri/target/release/' + release.windows.DESKTOP_MEMBER, job)
        # A version bump changes nothing under desktop/, so a push never filters.
        for step in job.split('\n      - ')[1:]:
            for line in step.splitlines():
                if line.strip().startswith('if:') and 'Detect desktop changes' not in step:
                    self.assertIn("github.event_name == 'push' ||", line)

    def test_ci_retains_exact_darwin_archives_for_stage_b(self):
        self.fake.listed = False
        target = self.fake.root / 'ci-darwin-originals'
        host_target = self.fake.root / 'host-workspace' / 'ci-darwin-originals'
        step_output = pathlib.Path(self.tmp.name) / 'step-output'
        original_run = self.fake.run

        def check_create(argv, **kwargs):
            if argv[:3] == ['gh', 'release', 'create']:
                self.assertEqual({path.name for path in target.iterdir()},
                                 {f'citadel_{TAG}_darwin_{arch}.tar.gz'
                                  for arch in ('amd64', 'arm64')})
                self.assertEqual(step_output.read_text(), 'darwin_originals=ready\n')
            return original_run(argv, **kwargs)

        with (mock.patch.object(release.version, 'plan',
                                return_value={'candidate': True, 'tag': TAG}),
              mock.patch.object(self.fake, 'run', side_effect=check_create),
              mock.patch.dict(os.environ, {'GITHUB_ACTIONS': 'true',
                                           'GITHUB_WORKSPACE': str(self.fake.root),
                                           'GITHUB_OUTPUT': str(step_output),
                                           'CITADEL_CI_DARWIN_COPY_DIR': str(host_target)}),
              contextlib.redirect_stdout(io.StringIO())):
            release.ci_draft(self.fake, SHA, '11', '12')
        self.assertFalse(host_target.exists())
        self.assertEqual({path.name for path in target.iterdir()},
                         {f'citadel_{TAG}_darwin_{arch}.tar.gz'
                          for arch in ('amd64', 'arm64')})
        # The upload step's gate is set only after both copies exist.
        self.assertEqual(step_output.read_text(), 'darwin_originals=ready\n')
        for arch in ('amd64', 'arm64'):
            name = f'citadel_{TAG}_darwin_{arch}.tar.gz'
            with tarfile.open(target / name, 'r:gz') as archive:
                self.assertEqual(archive.getnames(), ['citadel'])
                with tarfile.open(fileobj=io.BytesIO(self.fake.original_bytes[name]), mode='r:gz') as original:
                    self.assertEqual(archive.extractfile('citadel').read(),
                                     original.extractfile('citadel').read())

    def test_ci_no_candidate_never_gates_the_darwin_upload_on(self):
        target = self.fake.root / 'ci-darwin-originals'
        step_output = pathlib.Path(self.tmp.name) / 'step-output'
        for plan in ({'candidate': False, 'reason': 'unchanged'},
                     {'candidate': False, 'reason': 'baseline-created'},
                     {'candidate': False, 'reason': 'not-configured'}):
            with (mock.patch.object(release.version, 'plan', return_value=plan),
                  mock.patch.dict(os.environ, {'GITHUB_ACTIONS': 'true',
                                               'GITHUB_WORKSPACE': str(self.fake.root),
                                               'GITHUB_OUTPUT': str(step_output),
                                               'CITADEL_CI_DARWIN_COPY_DIR': '/host/workspace/ci-darwin-originals'}),
                  contextlib.redirect_stdout(io.StringIO())):
                release.ci_draft(self.fake, SHA, '11', '12')
        self.assertFalse(target.exists())
        self.assertFalse(step_output.exists())

    def test_ci_candidate_refuses_without_a_step_output(self):
        self.fake.listed = False
        target = self.fake.root / 'ci-darwin-originals'
        with (mock.patch.object(release.version, 'plan',
                                return_value={'candidate': True, 'tag': TAG}),
              mock.patch.dict(os.environ, {'GITHUB_ACTIONS': 'true',
                                           'GITHUB_WORKSPACE': str(self.fake.root)}),
              contextlib.redirect_stdout(io.StringIO())):
            os.environ.pop('GITHUB_OUTPUT', None)
            with self.assertRaises(release.Refused):
                release.ci_draft(self.fake, SHA, '11', '12')
        self.assertTrue(target.exists())
        self.assertFalse(self.fake.has_command(['gh', 'release', 'create']))

    def test_ci_copy_failure_precedes_draft_creation(self):
        self.fake.listed = False
        step_output = pathlib.Path(self.tmp.name) / 'step-output'
        with (mock.patch.object(release.version, 'plan',
                                return_value={'candidate': True, 'tag': TAG}),
              mock.patch.object(release.shutil, 'copyfile', side_effect=OSError('copy failed')),
              mock.patch.dict(os.environ, {'GITHUB_ACTIONS': 'true',
                                           'GITHUB_WORKSPACE': str(self.fake.root),
                                           'GITHUB_OUTPUT': str(step_output)}),
              contextlib.redirect_stdout(io.StringIO())):
            with self.assertRaises(OSError):
                release.ci_draft(self.fake, SHA, '11', '12')
        self.assertFalse(step_output.exists())
        self.assertFalse(self.fake.has_command(['gh', 'release', 'create']))

    def test_ci_workspace_mismatch_precedes_draft_creation(self):
        self.fake.listed = False
        step_output = pathlib.Path(self.tmp.name) / 'step-output'
        with (mock.patch.object(release.version, 'plan',
                                return_value={'candidate': True, 'tag': TAG}),
              mock.patch.dict(os.environ, {'GITHUB_ACTIONS': 'true',
                                           'GITHUB_WORKSPACE': str(self.fake.root / 'host-workspace'),
                                           'GITHUB_OUTPUT': str(step_output)}),
              contextlib.redirect_stdout(io.StringIO())):
            with self.assertRaises(release.Refused):
                release.ci_draft(self.fake, SHA, '11', '12')
        self.assertFalse(step_output.exists())
        self.assertFalse(self.fake.has_command(['gh', 'release', 'create']))

    def test_workflow_uploads_darwin_originals_only_for_a_candidate(self):
        root = pathlib.Path(__file__).resolve().parent.parent
        workflow = (root / '.github/workflows/release-draft.yml').read_text()
        steps = workflow.split('\n      - ')
        draft = next(step for step in steps if step.startswith('name: Gate, build and draft'))
        upload = next(step for step in steps
                      if 'name: Retain original Darwin archives' in step)
        self.assertIn('\n        id: draft\n', draft)
        self.assertIn('scripts/release_draft.py ci', draft)
        key, value = release.DARWIN_ORIGINALS_OUTPUT.split('=')
        self.assertIn(
            f"\n        if: steps.draft.outputs.{key} == '{value}'\n", upload
        )
        self.assertIn('if-no-files-found: error', upload)

    def test_all_packaged_cli_build_paths_select_the_same_mesh_features(self):
        root = pathlib.Path(__file__).resolve().parent.parent
        for filename in (
            'build.sh', 'build.ps1', 'scripts/release.sh',
            'desktop/scripts/stage-sidecar.sh',
        ):
            text = (root / filename).read_text().replace('\\\n', ' ')
            commands = []
            for line in text.splitlines():
                if 'go build' not in line:
                    continue
                tokens = shlex.split(line, comments=True)
                if tokens[-1:] == ['./cmd/citadel'] and any(
                    tokens[i:i + 2] == ['go', 'build'] for i in range(len(tokens) - 1)
                ):
                    commands.append(tokens)
            self.assertEqual(len(commands), 1, filename)
            self.assertEqual(
                commands[0].count('-tags=ts_omit_peerapiserver'), 1, filename
            )

    def test_nix_package_selects_the_packaged_mesh_tag(self):
        root = pathlib.Path(__file__).resolve().parent.parent
        package = (root / 'flake.nix').read_text().split(
            'packages.default = pkgs.buildGoModule {', 1
        )[1]
        self.assertIn('tags = [ "ts_omit_peerapiserver" ];', package)

    def test_ci_refuses_existing_release_red_checks_or_main_movement(self):
        candidate = {'candidate': True, 'tag': TAG}
        with mock.patch.object(release.version, 'plan', return_value=candidate):
            with self.assertRaisesRegex(release.Refused, 'already exists'):
                release.ci_draft(self.fake, SHA, '11', '12')
        self.assertFalse(self.fake.has_command(['go', 'build']))
        self.fake = Fake(pathlib.Path(self.tmp.name))
        self.fake.listed = False
        self.fake.checks[0]['conclusion'] = 'failure'
        with mock.patch.object(release.version, 'plan', return_value=candidate):
            with self.assertRaises(release.Refused):
                release.ci_draft(self.fake, SHA, '11', '12')
        self.assertFalse(self.fake.has_command(['go', 'build']))
        self.fake = Fake(pathlib.Path(self.tmp.name))
        self.fake.listed = False
        with (
            mock.patch.object(release.version, 'plan', return_value=candidate),
            mock.patch.object(release, 'clean_release_branch', side_effect=[SHA, 'b' * 40]),
        ):
            with self.assertRaisesRegex(release.Refused, 'moved during the build'):
                release.ci_draft(self.fake, SHA, '11', '12')
        self.assertFalse(any(k == 'git' and v[0] == 'push' for k, v in self.fake.calls))

    def test_foreign_unmerged_or_wrong_snapshot_pr_refused(self):
        for mutate in (
            lambda p: p.update(merged_at=None),
            lambda p: p.update(merge_commit_sha='b' * 40),
            lambda p: p['head']['repo'].update(full_name='foreign/repo'),
        ):
            pr = pr_row()
            mutate(pr)
            with self.assertRaises(release.Refused):
                release.bumped_pr([pr], SHA, BRANCH)

    def test_asset_shape_bounds_and_receipt_ambiguity(self):
        installer = release.installer_names(TAG)[0]
        for change in (
            lambda r: r['assets'].append(copy.deepcopy(r['assets'][0])),
            lambda r: r['assets'][0].update(size=release.MAX_ARCHIVE + 1),
            lambda r: r['assets'][0].update(name='../escape'),
            lambda r: r['assets'].__setitem__(slice(None), [a for a in r['assets'] if a['name'] != installer]),
            lambda r: r['assets'].append({'name': 'unexpected.exe', 'state': 'uploaded', 'size': 1, 'id': 99}),
            lambda r: r.update(prerelease=True),
        ):
            value = copy.deepcopy(self.fake.release)
            change(value)
            with self.assertRaises(release.Refused):
                release.asset_snapshot(value, TAG)
        with self.assertRaises(release.Refused):
            release.receipt_from(self.fake.logs + '\n' + self.fake.logs)

    def test_real_download_adapter_refuses_overlong_truncated_and_failed_streams(self):
        for data, status, accepted in [
            (b'ab', 0, True),
            (b'abc', 0, False),
            (b'a', 0, False),
            (b'ab', 1, False),
        ]:
            with self.subTest(data=data, status=status):
                path = pathlib.Path(self.tmp.name) / 'download'
                path.unlink(missing_ok=True)
                process = SimpleNamespace(
                    stdout=io.BytesIO(data),
                    kill=mock.Mock(),
                    poll=lambda: status,
                    wait=mock.Mock(return_value=status),
                )
                with mock.patch.object(
                    release.subprocess, 'Popen', return_value=process
                ) as popen:
                    if accepted:
                        release.Runner(self.tmp.name).download(20, path, 2)
                        self.assertEqual(path.read_bytes(), data)
                    else:
                        with self.assertRaises(release.Refused):
                            release.Runner(self.tmp.name).download(20, path, 2)
                    self.assertIn('/releases/assets/20', popen.call_args.args[0][2])
                    self.assertNotIn('--pattern', popen.call_args.args[0])
                    if accepted:
                        path.unlink()
                        process.stdout = io.BytesIO(data)
                        release.Runner(self.tmp.name).download_artifact(77, path, 2)
                        self.assertEqual(popen.call_args.args[0], [
                            'gh', 'api', f'repos/{release.REPO}/actions/artifacts/77/zip'])

    def test_pagination_bound_refuses_incomplete_gate_inventory(self):
        runner = release.Runner(self.tmp.name)
        with mock.patch.object(runner, 'api', return_value=[{}] * 100) as api:
            with self.assertRaisesRegex(release.Refused, 'pagination bound'):
                runner.pages('releases')
            self.assertEqual(api.call_count, 20)

    def test_git_trust_is_scoped_to_exact_checkout_root(self):
        runner = release.Runner(self.tmp.name)
        with mock.patch.object(runner, 'run', return_value='') as run:
            runner.git('status', '--porcelain')
        argv = run.call_args.args[0]
        root = str(pathlib.Path(self.tmp.name).resolve())
        self.assertEqual(argv[:3], ['git', '-c', f'safe.directory={root}'])
        self.assertNotIn('safe.directory=*', argv)
        self.assertEqual(argv[3:], ['status', '--porcelain'])

    def test_failure_names_step_and_exit_code_without_leaks(self):
        error = release.subprocess.CalledProcessError(
            128, ['x'], stderr=b'synthetic-stderr-sentinel'
        )
        runner = release.Runner(self.tmp.name)
        with mock.patch.object(release.subprocess, 'run', side_effect=error):
            with self.assertRaises(release.Refused) as result:
                runner.git('fetch', 'synthetic-private-ref')
        message = str(result.exception)
        self.assertIn('git fetch', message)
        self.assertIn('exit 128', message)
        self.assertIn('no automatic retries', message)
        for leaked in ('synthetic', self.tmp.name, 'safe.directory'):
            self.assertNotIn(leaked, message)

    def test_step_labels_are_a_closed_set(self):
        cases = {
            ('git', '-c', 'safe.directory=/p', 'rev-parse', 'HEAD'): 'git rev-parse',
            ('git', '-C', '/w', 'commit', '-q'): 'git commit',
            ('git', '-c', 'safe.directory=/p', '-C', '/w', 'add', 'VERSION'): 'git add',
            ('git', '-C', '/w', 'secret-subcommand'): 'release command',
            ('git', '-C'): 'release command',
            ('gh', 'api', 'repos/x'): 'gh api',
            ('gh', 'release', 'create'): 'gh release',
            ('go', 'build', '-o', 'x'): 'go build',
            ('go', 'run', './scripts/releasesign'): 'go run',
            ('xcrun', 'notarytool', 'submit', 'synthetic-secret'): 'notary submit',
            ('xcrun', 'notarytool', 'history', 'synthetic-secret'): 'notary history',
            ('xcrun', 'stapler', 'staple', 'synthetic-secret'): 'stapler staple',
            ('xcrun', 'stapler', 'validate', 'synthetic-secret'): 'stapler validate',
            ('codesign', '--force', '--sign', 'synthetic-secret'): 'codesign sign',
            ('codesign', '--verify', 'synthetic-secret'): 'codesign verify',
            ('spctl', '--assess', 'synthetic-secret'): 'gatekeeper assess',
            ('hdiutil', 'create', 'synthetic-secret'): 'disk image create',
            ('hdiutil', 'attach', 'synthetic-secret'): 'disk image attach',
            ('hdiutil', 'detach', 'synthetic-secret'): 'disk image detach',
            ('ditto', '-c', '-k', 'synthetic-secret'): 'archive',
            ('xcrun', 'notarytool', 'secret-subcommand'): 'release command',
            ('xcrun', 'stapler', 'secret-subcommand'): 'release command',
            ('hdiutil', 'secret-subcommand'): 'release command',
            ('weird-tool', 'secret-arg'): 'release command',
            ('git', 'secret-subcommand'): 'release command',
        }
        for argv, label in cases.items():
            with self.subTest(argv=argv):
                self.assertEqual(release.step_label(list(argv)), label)
                if 'synthetic-secret' in argv:
                    error = release.subprocess.CalledProcessError(
                        1, list(argv), stderr=b'synthetic-secret-stderr'
                    )
                    with mock.patch.object(release.subprocess, 'run', side_effect=error):
                        with self.assertRaises(release.Refused) as result:
                            release.Runner(self.tmp.name).run(list(argv))
                    self.assertIn(label + ' (exit 1)', str(result.exception))
                    self.assertNotIn('synthetic-secret', str(result.exception))

    def test_timeout_error_names_step_and_duration(self):
        error = release.subprocess.TimeoutExpired(
            ['xcrun', 'notarytool', 'submit', 'synthetic-secret'], 45,
            output=b'synthetic-secret-output',
        )
        with mock.patch.object(release.subprocess, 'run', side_effect=error):
            with self.assertRaises(release.Refused) as result:
                release.Runner(self.tmp.name).run(
                    ['xcrun', 'notarytool', 'submit', 'synthetic-secret'], timeout=45
                )
        self.assertIn('notary submit (timed out after 45 s)', str(result.exception))
        self.assertNotIn('synthetic-secret', str(result.exception))

    def test_start_error_names_step_without_exposing_path(self):
        error = FileNotFoundError(2, 'synthetic-secret-error', 'synthetic-secret-path')
        with mock.patch.object(release.subprocess, 'run', side_effect=error):
            with self.assertRaises(release.Refused) as result:
                release.Runner(self.tmp.name).run(
                    ['spctl', '--assess', 'synthetic-secret-path']
                )
        self.assertIn('gatekeeper assess (could not start)', str(result.exception))
        self.assertNotIn('synthetic-secret', str(result.exception))

    def test_non_utf8_output_names_step_without_exposing_bytes(self):
        def fake_run(argv, **kwargs):
            kwargs['stdout'].write(b'\xffsynthetic-secret-output')

        with mock.patch.object(release.subprocess, 'run', side_effect=fake_run):
            with self.assertRaises(release.Refused) as result:
                release.Runner(self.tmp.name).run(
                    ['xcrun', 'stapler', 'validate', 'synthetic-secret-path']
                )
        self.assertIn('stapler validate (output was not UTF-8)', str(result.exception))
        self.assertNotIn('synthetic-secret', str(result.exception))

    def test_output_bound_names_step_without_exposing_output(self):
        def fake_run(argv, **kwargs):
            kwargs['stdout'].write(b'x' * ((16 << 20) + 1))

        with mock.patch.object(release.subprocess, 'run', side_effect=fake_run):
            with self.assertRaises(release.Refused) as result:
                release.Runner(self.tmp.name).run(
                    ['hdiutil', 'create', 'synthetic-secret-path']
                )
        self.assertIn('disk image create (output exceeded bound)', str(result.exception))
        self.assertNotIn('synthetic-secret', str(result.exception))

    def test_command_errors_do_not_reveal_raw_output_or_arguments(self):
        error = release.subprocess.CalledProcessError(
            1, ['synthetic-private-argument'], stderr=b'synthetic-secret-value'
        )
        with mock.patch.object(release.subprocess, 'run', side_effect=error):
            with self.assertRaises(release.Refused) as result:
                release.Runner(self.tmp.name).run(['synthetic-private-argument'])
        self.assertNotIn('synthetic-', str(result.exception))

    def test_ci_runs_packaged_mesh_feature_contract(self):
        root = pathlib.Path(__file__).resolve().parent.parent
        workflow = (root / '.github/workflows/ci.yml').read_text()
        check_job = workflow.split('\n  check:\n', 1)[1].split('\n  test:\n', 1)[0]
        self.assertIn(
            '      - name: Packaged mesh feature contract\n'
            '        run: go test -race -tags=ts_omit_peerapiserver '
            './internal/network/ -count=1\n',
            check_job,
        )

    def test_workflow_boundary_and_cpu_cap_are_pinned(self):
        root = pathlib.Path(__file__).resolve().parent.parent
        workflow = (root / '.github/workflows/release-draft.yml').read_text()
        for required in (
            'workflow_run:',
            'workflows: [CI]',
            'types: [completed]',
            "branches: ['release/**']",
            "startsWith(github.event.workflow_run.head_branch, 'release/')",
            "conclusion == 'success'",
            "event == 'push'",
            'head_repository.full_name == github.repository',
            'cancel-in-progress: false',
            'options: --cpus 4',
            "GOMAXPROCS: '4'",
            "GOFLAGS: '-p=4'",
            'ref: ${{ github.event.workflow_run.head_sha }}',
            'actions/checkout@11bd71901bbe5b1630ceea73d27597364c9af683',
            'actions/setup-go@d35c59abb061a4a6fb18e82ac0862c26744d6ab5',
            'cache: false',
        ):
            self.assertIn(required, workflow)
        self.assertNotIn('branches: [main]', workflow)
        ci = (root / '.github/workflows/ci.yml').read_text()
        self.assertIn("branches: [main, 'release/**']", ci)
        self.assertIn("branches: [main, 'release/**', 'feat/**'", ci)
        # Protection is verified by main-side workflow code before any branch
        # code is checked out, with the branch passed through env only.
        draft_job = workflow.split('\n  draft:\n', 1)[1]
        guard = draft_job.index('Require release branch protection')
        self.assertLess(guard, draft_job.index('actions/checkout@'))
        self.assertLess(draft_job.index('Install release tools'), guard)
        guard_step = draft_job[guard : draft_job.index('actions/checkout@')]
        for required in (
            'HEAD_BRANCH: ${{ github.event.workflow_run.head_branch }}',
            'rules/branches/${HEAD_BRANCH}',
            'creation',
            'deletion',
            'non_fast_forward',
            'pull_request',
            'required_status_checks',
            "'Build + Test'",
            # set -o pipefail needs bash; the container's default sh rejects it.
            'shell: bash',
        ):
            self.assertIn(required, guard_step)
        self.assertEqual(draft_job.count('github.event.workflow_run.head_branch }}'), 1)
        self.assertNotIn('secrets.', workflow)
        self.assertIn('actions/upload-artifact@ea165f8d65b6e75b540449e92b4886f43607fa02', workflow)
        self.assertIn('name: darwin-ci-originals', workflow)
        self.assertIn('path: ci-darwin-originals/*.tar.gz', workflow)
        self.assertNotIn('release.sh', workflow)
        self.assertNotIn('cache: true', workflow)
        self.assertNotIn(
            '-trimpath', release.go_build_args(TAG, 'out', './cmd/citadel')
        )
        self.assertIn(
            'test_release_*.py', (root / '.github/workflows/ci.yml').read_text()
        )
        entry = (root / 'scripts/release.sh').read_text()
        self.assertLess(
            entry.index('release_draft.py'),
            entry.index('source "$SCRIPT_DIR/release-engine.sh"'),
        )
        self.assertIn('"${1:-}" != "--legacy"', entry)


class CutFake(Fake):
    """Remote branch state and write recording for the cut step."""

    def __init__(self, root):
        super().__init__(root)
        self.remote_heads = set()
        self.origin_main = SHA
        self.listed = False
        self.pushes = []
        self.created = []

    def git(self, *args):
        if args[0] == 'ls-remote' and '--heads' in args:
            self.calls.append(('git', args))
            name = args[-1]
            return f'{SHA}\t{name}' if name in self.remote_heads else ''
        if args[0] == 'push':
            self.calls.append(('git', args))
            self.pushes.append(args)
            return ''
        return super().git(*args)

    def run(self, argv, *, env=None, timeout=60):
        if argv[:2] == ['git', '-C']:
            self.calls.append(('run', argv))
            verb = argv[3]
            if verb == 'diff':
                return 'VERSION\n'
            if verb == 'rev-parse':
                return 'c' * 40 + '\n'
            return ''
        if argv[:3] == ['gh', 'pr', 'create']:
            self.calls.append(('run', argv))
            self.created.append(argv)
            return 'https://example.invalid/pull/9\n'
        return super().run(argv, env=env, timeout=timeout)


class ReleaseBranchTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix='branch-proof-')
        self.addCleanup(self.tmp.cleanup)
        self.fake = Fake(pathlib.Path(self.tmp.name))
        env = mock.patch.dict(os.environ, {
            'CITADEL_CI_MACOS_INPUT_DIR': stage_macos_inputs(
                self.fake, pathlib.Path(self.tmp.name))}, clear=True)
        env.start()
        self.addCleanup(env.stop)

    def candidate(self):
        return mock.patch.object(
            release.version, 'plan', return_value={'candidate': True, 'tag': TAG}
        )

    def test_branch_is_derived_from_the_tag_only(self):
        self.assertEqual(release.release_branch(TAG), 'release/v2.242.0')
        for bad in ('main', 'v2.242', 'v2.242.0-rc.1', 'v02.242.0', '../v2.242.0', ''):
            with self.assertRaises((release.Refused, release.version.VersionError)):
                release.release_branch(bad)

    def test_checkout_must_equal_the_fresh_release_branch(self):
        self.assertEqual(release.clean_release_branch(self.fake, TAG), SHA)
        fetch = next(a for k, a in self.fake.calls if k == 'git' and a[0] == 'fetch')
        self.assertIn(f'+refs/heads/{BRANCH}:refs/remotes/origin/{BRANCH}', fetch)
        self.assertFalse(any('refs/heads/main' in ' '.join(a)
                             for k, a in self.fake.calls if k == 'git'))
        self.fake.main = 'b' * 40
        with self.assertRaisesRegex(release.Refused, 'must equal fresh origin/release/'):
            release.clean_release_branch(self.fake, TAG)
        self.fake.main, self.fake.dirty = SHA, True
        with self.assertRaisesRegex(release.Refused, 'clean checkout'):
            release.clean_release_branch(self.fake, TAG)

    def test_ci_identity_refuses_main_and_other_release_branches(self):
        run = run_row('.github/workflows/ci.yml', 'push')
        release.ci_identity(run, SHA, '.github/workflows/ci.yml', 'push', BRANCH)
        for head in ('main', 'release/v2.243.0', 'feat/x'):
            run['head_branch'] = head
            with self.assertRaisesRegex(release.Refused, 'provenance'):
                release.ci_identity(run, SHA, '.github/workflows/ci.yml', 'push', BRANCH)

    def test_bump_pr_must_target_the_release_branch(self):
        self.assertEqual(release.bumped_pr([pr_row()], SHA, BRANCH), 5)
        for base in ('main', 'release/v2.243.0'):
            pr = pr_row()
            pr['base']['ref'] = base
            with self.assertRaises(release.Refused):
                release.bumped_pr([pr], SHA, BRANCH)

    def test_ci_draft_refuses_a_main_ci_run_or_bump_into_main(self):
        for mutate in (
            lambda f: f.runs['11'].update(head_branch='main'),
            lambda f: f.runs['12'].update(head_branch=BRANCH),
            lambda f: f.pr['base'].update(ref='main'),
        ):
            self.fake = Fake(pathlib.Path(self.tmp.name))
            self.fake.listed = False
            mutate(self.fake)
            with self.candidate(), self.assertRaises(release.Refused):
                release.ci_draft(self.fake, SHA, '11', '12')
            self.assertFalse(self.fake.has_command(['go', 'build']))
            self.assertFalse(self.fake.has_command(['gh', 'release', 'create']))

    def test_ci_draft_refuses_a_checkout_that_is_not_the_release_branch(self):
        self.fake.listed = False
        self.fake.main = 'b' * 40  # fresh origin/release/<tag> moved on
        with self.candidate(), self.assertRaisesRegex(release.Refused, 'must equal fresh origin/release/'):
            release.ci_draft(self.fake, SHA, '11', '12')
        self.assertFalse(self.fake.has_command(['go', 'build']))
        self.assertFalse(self.fake.has_command(['gh', 'release', 'create']))

    def test_sign_refuses_provenance_from_main(self):
        for mutate in (
            lambda f: f.runs['11'].update(head_branch='main'),
            lambda f: f.runs['12'].update(head_branch=BRANCH),
            lambda f: f.pr['base'].update(ref='main'),
        ):
            self.fake = Fake(pathlib.Path(self.tmp.name))
            mutate(self.fake)
            stage_a(self.fake)
            stage_w(self.fake)
            with self.assertRaises(release.Refused):
                release.sign_draft(self.fake, TAG)
            self.assertFalse(self.fake.has_command(['go', 'run', './scripts/releasesign', 'sign']))
            self.assertFalse(any(k == 'download' for k, _ in self.fake.calls))

    def draft(self, fake):
        protocol = pathlib.Path(self.tmp.name) / 'internal/protocol'
        protocol.mkdir(parents=True, exist_ok=True)
        (protocol / 'protocol.go').write_text('const FabricProtocolVersion = 1\n')
        fake.listed = False
        with self.candidate(), contextlib.redirect_stdout(io.StringIO()):
            release.ci_draft(fake, SHA, '11', '12')

    def test_ci_draft_accepts_the_real_workflow_run_shape(self):
        # The drafting run is on main at main's tip; the triggering CI run is
        # on the release branch at the release commit.
        self.assertEqual(self.fake.runs['12']['head_branch'], 'main')
        self.assertEqual(self.fake.runs['12']['head_sha'], MAIN_SHA)
        self.assertEqual(self.fake.runs['11']['head_branch'], BRANCH)
        self.assertEqual(self.fake.runs['11']['head_sha'], SHA)
        self.draft(self.fake)
        self.assertTrue(self.fake.has_command(['gh', 'release', 'create']))

    def test_ci_draft_accepts_an_own_run_on_an_ancestor_of_main(self):
        self.fake.runs['12']['head_sha'] = MAIN_ANCESTOR
        self.draft(self.fake)

    def test_ci_draft_refuses_a_bad_own_run_identity(self):
        for name, mutate in (
            ('release branch', lambda f: f.runs['12'].update(head_branch=BRANCH)),
            ('other branch', lambda f: f.runs['12'].update(head_branch='feat/x')),
            ('push event', lambda f: f.runs['12'].update(event='push')),
            ('wrong path', lambda f: f.runs['12'].update(path='.github/workflows/other.yml')),
            ('foreign repository', lambda f: f.runs['12'].update(repository={'full_name': 'foreign/repo'})),
            ('non-integer suite', lambda f: f.runs['12'].update(check_suite_id='4')),
            ('boolean suite', lambda f: f.runs['12'].update(check_suite_id=True)),
            ('sha off main', lambda f: f.runs['12'].update(head_sha='e' * 40)),
            ('release commit as own sha', lambda f: f.runs['12'].update(head_sha=SHA)),
            # Refused on shape alone, even if the ancestry probe would accept it.
            ('malformed sha', lambda f: (f.on_main.add('--all'), f.runs['12'].update(head_sha='--all'))),
        ):
            with self.subTest(name):
                self.fake = Fake(pathlib.Path(self.tmp.name))
                self.fake.listed = False
                mutate(self.fake)
                with self.candidate(), self.assertRaisesRegex(
                    release.Refused, 'drafting workflow identity'
                ):
                    release.ci_draft(self.fake, SHA, '11', '12')
                self.assertFalse(self.fake.has_command(['go', 'build']))
                self.assertFalse(self.fake.has_command(['gh', 'release', 'create']))

    def test_ci_draft_refuses_a_ci_run_on_the_wrong_branch_or_commit(self):
        for field, value in (
            ('head_branch', 'release/v2.243.0'),
            ('head_branch', 'main'),
            ('head_sha', MAIN_SHA),
            ('event', 'workflow_run'),
        ):
            with self.subTest(field=field, value=value):
                self.fake = Fake(pathlib.Path(self.tmp.name))
                self.fake.listed = False
                self.fake.runs['11'][field] = value
                with self.candidate(), self.assertRaisesRegex(release.Refused, 'provenance'):
                    release.ci_draft(self.fake, SHA, '11', '12')
                self.assertFalse(self.fake.has_command(['go', 'build']))

    def test_sign_refuses_a_bad_own_run_identity(self):
        for name, mutate in (
            ('release branch', lambda f: f.runs['12'].update(head_branch=BRANCH)),
            ('push event', lambda f: f.runs['12'].update(event='push')),
            ('wrong path', lambda f: f.runs['12'].update(path='.github/workflows/other.yml')),
            ('sha off main', lambda f: f.runs['12'].update(head_sha='e' * 40)),
            ('not completed', lambda f: f.runs['12'].update(status='in_progress')),
            ('failed', lambda f: f.runs['12'].update(conclusion='failure')),
        ):
            with self.subTest(name):
                self.fake = Fake(pathlib.Path(self.tmp.name))
                mutate(self.fake)
                stage_a(self.fake)
                stage_w(self.fake)
                with self.assertRaisesRegex(release.Refused, 'drafting workflow identity'):
                    release.sign_draft(self.fake, TAG)
                self.assertFalse(any(k == 'download' for k, _ in self.fake.calls))

    def test_sign_refuses_checkout_not_equal_to_release_branch(self):
        for dirty, head in ((False, 'b' * 40), (True, SHA)):
            self.fake = Fake(pathlib.Path(self.tmp.name))
            self.fake.main, self.fake.dirty = head, dirty
            with self.assertRaises(release.Refused):
                release.sign_draft(self.fake, TAG)
            self.assertFalse(any(k == 'download' for k, _ in self.fake.calls))


def fetch_refspecs(fake):
    return [
        [a for a in args if a.startswith('+refs/')]
        for kind, args in fake.calls
        if kind == 'git' and args[0] == 'fetch'
    ]


class ReleaseProtectionTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix='protect-proof-')
        self.addCleanup(self.tmp.cleanup)
        env = mock.patch.dict(os.environ, {}, clear=True)
        env.start()
        self.addCleanup(env.stop)

    def test_full_rule_set_passes_and_each_missing_rule_is_refused(self):
        release.check_release_rules(full_rules())
        for missing in release.REQUIRED_RULES:
            rules = [r for r in full_rules() if r['type'] != missing]
            with self.assertRaisesRegex(release.Refused, 'not protected'):
                release.check_release_rules(rules)

    def test_empty_or_malformed_rules_and_missing_build_test_are_refused(self):
        for rules in ([], None, {}, ['x']):
            with self.assertRaises(release.Refused):
                release.check_release_rules(rules)
        for parameters in (
            {},
            None,
            {'required_status_checks': []},
            {'required_status_checks': [{'context': 'lint'}]},
        ):
            rules = [r for r in full_rules() if r['type'] != 'required_status_checks']
            rules.append({'type': 'required_status_checks', 'parameters': parameters})
            with self.assertRaisesRegex(release.Refused, 'Build \\+ Test'):
                release.check_release_rules(rules)

    def test_pull_request_rule_without_an_approving_review_is_refused(self):
        for parameters in (
            {},
            None,
            {'required_approving_review_count': 0},
            {'required_approving_review_count': True},
            {'required_approving_review_count': '1'},
            {'required_approving_review_count': -1},
        ):
            rules = [r for r in full_rules() if r['type'] != 'pull_request']
            rules.append({'type': 'pull_request', 'parameters': parameters})
            with self.assertRaisesRegex(release.Refused, 'no approving review'):
                release.check_release_rules(rules)
        # Several rulesets may apply; one rule that requires a review suffices.
        release.check_release_rules(full_rules() + [{'type': 'pull_request', 'parameters': {}}])
        rules = [r for r in full_rules() if r['type'] != 'pull_request']
        rules.append({'type': 'pull_request', 'parameters': {'required_approving_review_count': 2}})
        release.check_release_rules(rules)

    def test_rules_are_read_for_the_exact_release_branch(self):
        fake = Fake(pathlib.Path(self.tmp.name))
        release.require_release_ruleset(fake, BRANCH)
        self.assertIn(('rules', f'rules/branches/{BRANCH}'), fake.calls)

    def test_ci_draft_refuses_an_unprotected_branch_before_any_work(self):
        for rules in ([], [r for r in full_rules() if r['type'] != 'deletion']):
            fake = Fake(pathlib.Path(self.tmp.name))
            fake.listed = False
            fake.rules = rules
            with mock.patch.object(
                release.version, 'plan', return_value={'candidate': True, 'tag': TAG}
            ):
                with self.assertRaisesRegex(release.Refused, 'not protected'):
                    release.ci_draft(fake, SHA, '11', '12')
            self.assertFalse(fake.has_command(['go']))
            self.assertFalse(fake.has_command(['gh', 'release', 'create']))

    def test_sign_refuses_an_unprotected_branch_before_any_download(self):
        for rules in ([], [r for r in full_rules() if r['type'] != 'pull_request']):
            fake = Fake(pathlib.Path(self.tmp.name))
            fake.rules = rules
            with self.assertRaisesRegex(release.Refused, 'not protected'):
                release.sign_draft(fake, TAG)
            self.assertFalse(any(k == 'download' for k, _ in fake.calls))
            self.assertFalse(fake.has_command(['gh', 'api', '--method']))

    def test_cut_refuses_an_unprotected_branch_before_any_push(self):
        for rules in ([], [r for r in full_rules() if r['type'] != 'creation']):
            fake = CutFake(pathlib.Path(self.tmp.name))
            fake.rules = rules
            with mock.patch.object(release.version, 'bump') as bump:
                with self.assertRaisesRegex(release.Refused, 'not protected'):
                    release.cut(fake, '2.242.0')
                bump.assert_not_called()
            self.assertEqual(fake.pushes, [])
            self.assertEqual(fake.created, [])


class SignSourceBindingTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix='source-proof-')
        self.addCleanup(self.tmp.cleanup)
        env = mock.patch.dict(os.environ, {}, clear=True)
        env.start()
        self.addCleanup(env.stop)

    def stages(self):
        yield 'sign', lambda f: release.sign_draft(f, TAG)
        yield 'publish', lambda f: release.sign_draft(f, TAG, publish=True)
        yield 'windows', lambda f: release.sign_draft(f, TAG, windows_stage=object())

        def apple(f):
            with mock.patch.object(release.sys, 'platform', 'darwin'):
                release.sign_draft(f, TAG, notarize=True)

        yield 'apple', apple

    def test_checkout_one_commit_past_the_draft_source_is_refused_by_every_stage(self):
        past = 'e' * 40  # a descendant that is also the fresh release branch head
        for name, stage in self.stages():
            fake = Fake(pathlib.Path(self.tmp.name))
            fake.head = fake.main = past
            with self.subTest(stage=name):
                with self.assertRaisesRegex(release.Refused, 'moved after the draft'):
                    stage(fake)
                self.assertFalse(any(k == 'download' for k, _ in fake.calls))
                self.assertFalse(fake.has_command(['gh', 'api', '--method']))
                self.assertFalse(fake.has_command(['go']))
                # A merge-base descent check must not be what admits it.
                self.assertFalse(any(k == 'git' and a[0] == 'merge-base' for k, a in fake.calls))

    def test_checkout_equal_to_source_but_not_the_fresh_branch_is_refused(self):
        for name, stage in self.stages():
            fake = Fake(pathlib.Path(self.tmp.name))
            fake.main = 'e' * 40  # the branch moved on; HEAD is still the source
            with self.subTest(stage=name):
                with self.assertRaisesRegex(release.Refused, 'must equal fresh origin/release/'):
                    stage(fake)
                self.assertFalse(any(k == 'download' for k, _ in fake.calls))

    def test_only_the_release_branch_ref_is_ever_fetched(self):
        fake = Fake(pathlib.Path(self.tmp.name))
        fake.origin_main = 'f' * 40
        with self.assertRaises(release.Refused):
            fake.head = 'e' * 40
            release.sign_draft(fake, TAG)
        self.assertEqual(
            fetch_refspecs(fake), [[f'+refs/heads/{BRANCH}:refs/remotes/origin/{BRANCH}']]
        )
        fake = Fake(pathlib.Path(self.tmp.name))
        fake.listed = False
        protocol = pathlib.Path(self.tmp.name) / 'internal/protocol'
        protocol.mkdir(parents=True)
        (protocol / 'protocol.go').write_text('const FabricProtocolVersion = 1\n')
        os.environ['CITADEL_CI_MACOS_INPUT_DIR'] = stage_macos_inputs(
            fake, pathlib.Path(self.tmp.name))
        with mock.patch.object(
            release.version, 'plan', return_value={'candidate': True, 'tag': TAG}
        ), contextlib.redirect_stdout(io.StringIO()):
            release.ci_draft(fake, SHA, '11', '12')
        refspecs = fetch_refspecs(fake)
        self.assertTrue(refspecs)
        # Main is fetched only to prove the drafting run's own commit is on it.
        main_spec = ['+refs/heads/main:refs/remotes/origin/main']
        self.assertEqual(refspecs.count(main_spec), 1)
        self.assertTrue(all(
            r in ([f'+refs/heads/{BRANCH}:refs/remotes/origin/{BRANCH}'], main_spec)
            for r in refspecs))

    def test_a_release_commit_that_changes_more_than_version_is_refused(self):
        fake = Fake(pathlib.Path(self.tmp.name))
        fake.changed_files = 'VERSION\nscripts/release_draft.py'
        with self.assertRaisesRegex(release.Refused, 'only VERSION'):
            release.sign_draft(fake, TAG)
        self.assertFalse(any(k == 'download' for k, _ in fake.calls))
        fake = Fake(pathlib.Path(self.tmp.name))
        fake.listed = False
        fake.changed_files = 'VERSION\ngo.mod'
        with mock.patch.object(
            release.version, 'plan', return_value={'candidate': True, 'tag': TAG}
        ):
            with self.assertRaisesRegex(release.Refused, 'only VERSION'):
                release.ci_draft(fake, SHA, '11', '12')
        self.assertFalse(fake.has_command(['go', 'build']))
        self.assertFalse(fake.has_command(['gh', 'release', 'create']))

    def test_no_candidate_still_requires_the_checkout_to_be_the_ci_source(self):
        fake = Fake(pathlib.Path(self.tmp.name))
        fake.head = 'e' * 40
        with mock.patch.object(
            release.version, 'plan', return_value={'candidate': False}
        ):
            with self.assertRaisesRegex(release.Refused, 'not the checkout'):
                release.ci_draft(fake, SHA, '11', '12')


class CutTests(unittest.TestCase):
    TARGET = '2.242.0'

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory(prefix='cut-proof-')
        self.addCleanup(self.tmp.cleanup)
        self.fake = CutFake(pathlib.Path(self.tmp.name))
        env = mock.patch.dict(os.environ, {}, clear=True)
        env.start()
        self.addCleanup(env.stop)
        bump = mock.patch.object(release.version, 'bump', return_value=self.TARGET)
        self.bump = bump.start()
        self.addCleanup(bump.stop)

    def cut(self, target=None):
        with contextlib.redirect_stdout(io.StringIO()):
            release.cut(self.fake, target if target is not None else self.TARGET)

    def assertNothingWritten(self):
        self.assertEqual(self.fake.pushes, [])
        self.assertEqual(self.fake.created, [])

    def test_cut_pushes_branch_at_checked_main_commit_and_opens_bump_pr_into_it(self):
        self.cut()
        self.assertEqual(len(self.fake.pushes), 2)
        branch_push, bump_push = self.fake.pushes
        self.assertEqual(branch_push[1:3], ('origin', f'{SHA}:refs/heads/{BRANCH}'))
        # Create-only: the lease says the ref must not exist yet.
        self.assertIn(f'--force-with-lease=refs/heads/{BRANCH}:', branch_push)
        self.assertEqual(bump_push[1:3],
                         ('origin', 'c' * 40 + f':refs/heads/release-bump/{TAG}'))
        create = self.fake.created[0]
        self.assertEqual(create[create.index('--base') + 1], BRANCH)
        self.assertEqual(create[create.index('--head') + 1], f'release-bump/{TAG}')
        # The exact main commit that is branched has its checks read.
        self.assertIn(('pages', f'commits/{SHA}/check-runs?filter=all'), self.fake.calls)
        self.bump.assert_called_once()
        self.assertEqual(self.bump.call_args.args[1], self.TARGET)
        # A cut creates no tag and no release.
        self.assertFalse(self.fake.has_command(['gh', 'release']))

    def test_cut_refuses_red_or_missing_checks_on_main(self):
        for mutate in (
            lambda c: c[0].update(conclusion='failure'),
            lambda c: c.clear(),
        ):
            self.fake = CutFake(pathlib.Path(self.tmp.name))
            mutate(self.fake.checks)
            with self.assertRaises(release.Refused):
                self.cut()
            self.assertNothingWritten()

    def test_cut_refuses_existing_branch_tag_or_release(self):
        cases = (
            lambda f: f.remote_heads.add(f'refs/heads/{BRANCH}'),
            lambda f: f.remote_heads.add(f'refs/heads/release-bump/{TAG}'),
            lambda f: setattr(f, 'tag_sha', 'b' * 40),
            lambda f: setattr(f, 'listed', True),
        )
        for mutate in cases:
            self.fake = CutFake(pathlib.Path(self.tmp.name))
            mutate(self.fake)
            with self.assertRaises(release.Refused):
                self.cut()
            self.assertNothingWritten()

    def test_cut_refuses_version_below_the_remote_floor(self):
        self.fake.remote_tags = SHA + '\trefs/tags/v2.999.0\n'
        with self.assertRaisesRegex(release.Refused, 'remote version floor'):
            self.cut()
        self.assertNothingWritten()

    def test_cut_requires_an_explicit_stable_version_and_refuses_ci(self):
        for bad in ('minor', 'v2.242.0', '2.242', '2.242.0-rc.1', '02.242.0', ''):
            with self.assertRaises((release.Refused, release.version.VersionError)):
                self.cut(bad)
            self.assertNothingWritten()
        os.environ['GITHUB_ACTIONS'] = 'true'
        with self.assertRaisesRegex(release.Refused, 'forbidden in CI'):
            self.cut()
        self.assertNothingWritten()

    def test_cut_refuses_a_bump_that_changes_more_than_version(self):
        original = self.fake.run

        def run(argv, *, env=None, timeout=60):
            if argv[:2] == ['git', '-C'] and argv[3] == 'diff':
                return 'VERSION\ngo.mod\n'
            return original(argv, env=env, timeout=timeout)

        self.fake.run = run
        with self.assertRaisesRegex(release.Refused, 'only VERSION'):
            self.cut()
        self.assertNothingWritten()

    def test_cut_cleanup_failure_does_not_hide_the_original_error(self):
        original = self.fake.run

        def run(argv, *, env=None, timeout=60):
            if argv[:2] == ['git', '-C'] and argv[3] == 'diff':
                return 'VERSION\ngo.mod\n'
            if argv[:2] == ['git', '-C'] and argv[3] in ('worktree', 'branch'):
                raise release.Refused('cleanup failed')
            return original(argv, env=env, timeout=timeout)

        self.fake.run = run
        with self.assertRaisesRegex(release.Refused, 'only VERSION'):
            self.cut()
        self.assertNothingWritten()

    def test_cut_reports_a_cleanup_failure_when_nothing_else_failed(self):
        original = self.fake.run

        def run(argv, *, env=None, timeout=60):
            if argv[:2] == ['git', '-C'] and argv[3] == 'worktree':
                raise release.Refused('cleanup failed')
            return original(argv, env=env, timeout=timeout)

        self.fake.run = run
        with self.assertRaisesRegex(release.Refused, 'cleanup failed'):
            self.cut()

    def test_release_entrypoint_dispatches_cut_before_the_legacy_engine(self):
        entry = (pathlib.Path(__file__).resolve().parent / 'release.sh').read_text()
        self.assertIn('release_draft.py" cut "$2"', entry)
        self.assertLess(entry.index('"--cut"'), entry.index('"${1:-}" != "--legacy"'))


if __name__ == '__main__':
    unittest.main()
