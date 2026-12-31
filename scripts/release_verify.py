#!/usr/bin/env python3
"""Read-only checks of a published release (citadel-cli#2750).

After publication this confirms, without writing anything:

  * every archive and setup executable matches the signed checksums.txt;
  * checksums.txt.sig verifies against a compiled release key (releasesign);
  * the release is published, immutable, and Latest when it is the newest;
  * the Homebrew formula names the version with the manifest's sha256s
    (polled with a bound, because the tap update can lag);
  * the stage receipts (Apple stage A, Windows stage) are present and their
    final digests are the ones the manifest lists.

`live TAG` reads the forge through gh; `fixture DIR TAG` reads the same inputs
from a directory (release.json, releases.json, formula.rb, assets/), so a
tampered checksum, a missing signature or a stale formula can be shown to fail
with no network. Exit 1 lists every failed check; messages are fixed text and
never echo remote values.
"""

import argparse
import hashlib
import importlib.util
import json
import pathlib
import re
import sys
import tempfile
import time

_spec = importlib.util.spec_from_file_location(
    'release_draft', pathlib.Path(__file__).with_name('release_draft.py'))
draft = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(draft)

TAP_REPO = 'aceteam-ai/homebrew-tap'
FORMULA_PATH = 'Formula/citadel.rb'
FORMULA_PLATFORMS = ('darwin_arm64', 'darwin_amd64', 'linux_arm64', 'linux_amd64')
TAG = re.compile(r'v([0-9]{1,9})\.([0-9]{1,9})\.([0-9]{1,9})')
SHA = re.compile('[0-9a-f]{64}')
MAX_FORMULA = 65536


def tag_key(tag):
    match = TAG.fullmatch(tag) if isinstance(tag, str) else None
    return tuple(int(x) for x in match.groups()) if match else None


def parse_manifest(data, tag):
    """Map asset name to sha256, requiring exactly the release's archive set."""
    rows = {}
    for line in data.decode('ascii').splitlines():
        fields = line.split('  ')
        if len(fields) != 2 or not SHA.fullmatch(fields[0]) or fields[1] in rows:
            raise draft.Refused('checksums.txt is malformed')
        rows[fields[1]] = fields[0]
    if set(rows) != set(draft.release_asset_names(tag)):
        raise draft.Refused('checksums.txt does not list exactly the release assets')
    return rows


def sha256_file(path):
    with path.open('rb') as handle:
        return hashlib.file_digest(handle, 'sha256').hexdigest()


def check_assets(directory, tag):
    """Return (failures, manifest). Each archive and installer must match."""
    failures = []
    path = directory / 'checksums.txt'
    if not path.is_file():
        return ['checksums.txt is missing'], None
    try:
        manifest = parse_manifest(path.read_bytes(), tag)
    except (draft.Refused, UnicodeError) as error:
        return [str(error) if isinstance(error, draft.Refused) else 'checksums.txt is malformed'], None
    for name in draft.release_asset_names(tag):
        asset = directory / name
        if not asset.is_file() or asset.is_symlink():
            failures.append(f'asset missing: {name}')
        elif sha256_file(asset) != manifest[name]:
            failures.append(f'asset digest differs from checksums.txt: {name}')
    return failures, manifest


def check_signature(directory, tag, verify):
    """verify(checksums, signature, tag) runs releasesign and raises on failure."""
    sig = directory / 'checksums.txt.sig'
    if not (directory / 'checksums.txt').is_file():
        return ['signature not checked: checksums.txt is missing']
    if not sig.is_file():
        return ['checksums.txt.sig is missing']
    try:
        verify(directory / 'checksums.txt', sig, tag)
    except draft.Refused:
        return ['checksums.txt.sig does not verify against a known release key']
    return []


def check_release_state(release, tag, releases, latest_tag):
    """Draft, immutable and Latest flags of the published release."""
    failures = []
    if release.get('tag_name') != tag:
        failures.append('release tag does not match')
    if release.get('draft') is not False:
        failures.append('release is still a draft')
    if release.get('prerelease') is not False:
        failures.append('release is marked prerelease')
    if release.get('immutable') is not True:
        failures.append('release is not immutable')
    published = [tag_key(r.get('tag_name')) for r in releases
                 if isinstance(r, dict) and r.get('draft') is False
                 and r.get('prerelease') is False]
    published = [k for k in published if k is not None]
    own = tag_key(tag)
    if own is not None and published and own >= max(published) and latest_tag != tag:
        failures.append('newest release is not marked Latest')
    return failures


def parse_formula(text):
    """Return (version, {platform: sha256}) keyed off each url line, as the tap script writes them."""
    version, sums, platform = None, {}, None
    for line in text.splitlines():
        match = re.match(r'\s*version "([^"]*)"', line)
        if match:
            version = match.group(1)
            continue
        match = re.search(r'url ".*_(darwin_arm64|darwin_amd64|linux_arm64|linux_amd64)\.', line)
        if match:
            platform = match.group(1)
            continue
        match = re.match(r'\s*sha256 "([^"]*)"', line)
        if match and platform:
            sums[platform] = match.group(1)
            platform = None
    return version, sums


def check_formula(text, tag, manifest):
    if text is None:
        return ['Homebrew formula could not be read']
    if manifest is None:
        return ['Homebrew formula not checked: checksums.txt is unusable']
    version, sums = parse_formula(text)
    failures = []
    if version != tag[1:]:
        failures.append('Homebrew formula does not name the release version')
    for platform in FORMULA_PLATFORMS:
        if sums.get(platform) != manifest.get(f'citadel_{tag}_{platform}.tar.gz'):
            failures.append(f'Homebrew formula sha256 differs for {platform}')
    return failures


def check_receipts(directory, tag, release_id, manifest):
    """Both stage receipts exist, belong to this release and name the final digests."""
    failures = []
    if manifest is None:
        return ['receipts not checked: checksums.txt is unusable']
    for receipt in (draft.APPLE_RECEIPT, draft.APPLE_ATTESTATION, draft.WINDOWS_RECEIPT):
        if not (directory / receipt).is_file():
            failures.append(f'stage receipt missing: {receipt}')
    for name, kind in ((draft.APPLE_RECEIPT, 'apple'), (draft.WINDOWS_RECEIPT, 'windows')):
        path = directory / name
        if not path.is_file():
            continue
        try:
            record = draft.load_receipt(path, kind)
            if not (isinstance(record, dict) and record.get('tag') == tag
                    and type(record.get('release_id')) is int
                    and record['release_id'] == release_id):
                failures.append(f'stage receipt belongs to another release: {name}')
                continue
            old = record.get('original_digests')
            if not (isinstance(old, dict) and set(old) == set(draft.release_asset_names(tag))):
                failures.append(f'stage receipt original digests are invalid: {name}')
            if kind == 'apple':
                rows = record['darwin']
                claims = {f'citadel_{tag}_darwin_{arch}.tar.gz': rows[arch]['new_sha256']
                          for arch in ('amd64', 'arm64')}
                claims.update({f'citadel_{tag}_darwin_{arch}.dmg':
                               record['dmg'][arch]['new_sha256']
                               for arch in ('amd64', 'arm64')})
            else:
                rows = record['windows']
                if set(rows) != set(draft.windows_asset_names(tag)):
                    failures.append(f'stage receipt asset set is invalid: {name}')
                    continue
                claims = {asset: row['new_sha256'] for asset, row in rows.items()}
        except (draft.Refused, ValueError, KeyError, TypeError, AttributeError):
            failures.append(f'stage receipt is unreadable: {name}')
            continue
        for asset, value in claims.items():
            if value != manifest.get(asset):
                failures.append(f'stage receipt digest differs from checksums.txt: {asset}')
    return failures


def verify_release(source, tag, *, verify, attempts=1, interval=0, sleep=time.sleep):
    """Run every check and return the list of failures (empty means verified)."""
    draft.archive_names(tag)
    failures = []
    release = source.release(tag)
    failures += check_release_state(release, tag, source.releases(), source.latest_tag())
    directory = source.assets(release, tag)
    asset_failures, manifest = check_assets(directory, tag)
    failures += asset_failures
    failures += check_signature(directory, tag, verify)
    failures += check_receipts(directory, tag, release.get('id'), manifest)
    for attempt in range(max(1, attempts)):
        formula = check_formula(source.formula(), tag, manifest)
        if not formula or manifest is None:
            break
        if attempt + 1 < attempts:
            sleep(interval)
    failures += formula
    return failures


class FixtureSource:
    """Offline inputs: release.json, releases.json, formula.rb and assets/."""

    def __init__(self, root):
        self.root = pathlib.Path(root)

    def _json(self, name):
        return json.loads((self.root / name).read_text(encoding='utf-8'))

    def release(self, tag):
        return self._json('release.json')

    def releases(self):
        path = self.root / 'releases.json'
        return self._json('releases.json') if path.is_file() else [self.release(None)]

    def latest_tag(self):
        path = self.root / 'latest.txt'
        return path.read_text(encoding='ascii').strip() if path.is_file() else None

    def assets(self, release, tag):
        return self.root / 'assets'

    def formula(self):
        path = self.root / 'formula.rb'
        return path.read_text(encoding='utf-8') if path.is_file() else None


class LiveSource:
    """Reads the forge through gh. Read-only: GET requests and downloads only."""

    def __init__(self, runner, workdir):
        self.runner = runner
        self.workdir = pathlib.Path(workdir)

    def release(self, tag):
        return self.runner.api(f'releases/tags/{tag}')

    def releases(self):
        return self.runner.pages('releases')

    def latest_tag(self):
        try:
            return self.runner.api('releases/latest').get('tag_name')
        except (draft.Refused, ValueError, AttributeError):
            return None

    def assets(self, release, tag):
        directory = self.workdir / 'assets'
        directory.mkdir()
        try:
            snapshot = draft.asset_snapshot(release, tag)
        except (draft.Refused, KeyError, TypeError):
            return directory
        for name, (asset_id, size, _digest, _updated) in snapshot.items():
            self.runner.download(asset_id, directory / name, size)
        return directory

    def formula(self):
        try:
            text = self.runner.run(['gh', 'api', f'repos/{TAP_REPO}/contents/{FORMULA_PATH}',
                                    '-H', 'Accept: application/vnd.github.raw'])
        except draft.Refused:
            return None
        return text if len(text) <= MAX_FORMULA else None


def releasesign_verifier(runner):
    def verify(checksums, signature, tag):
        runner.run(['go', 'run', './scripts/releasesign', 'verify', '--tag', tag,
                    '--in', str(checksums), '--sig', str(signature)], timeout=600)
    return verify


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__,
                                     formatter_class=argparse.RawDescriptionHelpFormatter)
    commands = parser.add_subparsers(dest='command', required=True)
    live = commands.add_parser('live')
    live.add_argument('tag')
    fixture = commands.add_parser('fixture')
    fixture.add_argument('directory')
    fixture.add_argument('tag')
    for sub in (live, fixture):
        sub.add_argument('--formula-attempts', type=int, default=1)
        sub.add_argument('--formula-interval', type=int, default=60)
        sub.add_argument('--report', help='write the failure list here (for an issue body)')
    args = parser.parse_args(argv)
    if args.formula_attempts < 1 or args.formula_attempts > 120 or args.formula_interval < 0:
        parser.error('formula polling bound out of range')
    runner = draft.Runner(pathlib.Path(__file__).resolve().parent.parent)
    try:
        with tempfile.TemporaryDirectory() as work:
            source = (LiveSource(runner, work) if args.command == 'live'
                      else FixtureSource(args.directory))
            failures = verify_release(source, args.tag, verify=releasesign_verifier(runner),
                                      attempts=args.formula_attempts,
                                      interval=args.formula_interval)
    except (draft.Refused, draft.version.VersionError, OSError, ValueError) as error:
        failures = [f'verification could not run: {error}'
                    if isinstance(error, draft.Refused) else 'verification could not run']
    label = args.tag if tag_key(args.tag) else '<invalid tag>'
    lines = [f'- {failure}' for failure in failures]
    text = (f'Release {label} verified.\n' if not failures else
            f'Release {label} failed {len(failures)} check(s):\n' + '\n'.join(lines) + '\n')
    sys.stdout.write(text)
    if args.report:
        pathlib.Path(args.report).write_text(text, encoding='utf-8')
    return 1 if failures else 0


if __name__ == '__main__':
    sys.exit(main())
