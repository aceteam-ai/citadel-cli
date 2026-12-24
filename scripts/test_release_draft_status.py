"""Fake-API proof of the read-only draft status mode and stale-draft alert."""

import datetime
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

NOW = datetime.datetime(2026, 12, 1, 12, 0, tzinfo=datetime.timezone.utc)


def stamp(delta):
    return (NOW - delta).strftime('%Y-%m-%dT%H:%M:%SZ')


def draft(tag, age, *extra, is_draft=True, created=None):
    # Classification reads only the stage asset names, so the archive names
    # come from a fixed valid tag even when the test tag is malformed.
    names = release.release_asset_names('v2.300.0') + ['checksums.txt']
    assets = [{'name': name} for name in names]
    assets += [{'name': name} for name in extra]
    return {'tag_name': tag, 'draft': is_draft, 'assets': assets,
            'created_at': created if created is not None else stamp(age)}


class FakeAPI(release.Runner):
    def __init__(self, root, releases):
        super().__init__(root)
        self.releases = releases
        self.paths = []

    def run(self, argv, *, env=None, timeout=60):
        raise AssertionError(f'status must not run commands: {argv}')

    def api(self, path):
        self.paths.append(path)
        assert path.startswith('releases?'), path
        return self.releases if 'page=1&' in path else []

    def download(self, *args):
        raise AssertionError('status must not download assets')


class DraftStatusTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = pathlib.Path(temp.name)

    def status(self, releases):
        runner = FakeAPI(self.root, releases)
        out = io.StringIO()
        stale = release.draft_status(runner, now=NOW, out=out)
        self.assertTrue(runner.paths)
        self.assertTrue(all(p.startswith('releases?') for p in runner.paths))
        return stale, out.getvalue()

    def test_each_stage_is_reported(self):
        hour = datetime.timedelta(hours=1)
        stale, text = self.status([
            draft('v2.300.0', hour),
            draft('v2.301.0', hour * 5, release.APPLE_RECEIPT, release.APPLE_ATTESTATION),
            draft('v2.302.0', hour * 9, release.APPLE_RECEIPT, release.APPLE_ATTESTATION,
                  release.WINDOWS_RECEIPT, 'checksums.txt.sig'),
        ])
        self.assertEqual(stale, [])
        self.assertIn('draft v2.300.0 stage=unsigned age=60m\n', text)
        self.assertIn('draft v2.301.0 stage=stage_a_done age=300m\n', text)
        self.assertIn('draft v2.302.0 stage=signed age=540m\n', text)
        self.assertNotIn('ALERT', text)

    def test_receipt_without_attestation_is_not_stage_a(self):
        stale, text = self.status([
            draft('v2.300.0', datetime.timedelta(hours=3), release.APPLE_RECEIPT)])
        self.assertEqual(stale, ['v2.300.0'])
        self.assertIn('stage=unsigned', text)

    def test_age_threshold(self):
        just_under = datetime.timedelta(hours=2) - datetime.timedelta(seconds=1)
        at = datetime.timedelta(hours=2)
        stale, text = self.status([
            draft('v2.300.0', just_under),
            draft('v2.301.0', at),
            draft('v2.302.0', at * 10, release.APPLE_RECEIPT, release.APPLE_ATTESTATION),
            draft('v2.303.0', at * 10, 'checksums.txt.sig'),
        ])
        self.assertEqual(stale, ['v2.301.0'])
        self.assertIn('draft v2.300.0 stage=unsigned age=119m\n', text)
        self.assertIn('draft v2.301.0 stage=unsigned age=120m STALE_STAGE_A\n', text)
        self.assertIn('ALERT: 1 draft(s) without stage A after 2 hours', text)

    def test_unreadable_or_future_age_alerts(self):
        stale, text = self.status([
            draft('v2.300.0', None, created='not a time'),
            draft('v2.301.0', None, created=stamp(-datetime.timedelta(hours=1))),
            {'tag_name': 'v2.302.0', 'draft': True, 'assets': []},
        ])
        self.assertEqual(stale, ['v2.300.0', 'v2.301.0', 'v2.302.0'])
        self.assertEqual(text.count('age=unknown STALE_STAGE_A'), 3)

    def test_published_releases_are_ignored(self):
        stale, text = self.status([
            draft('v2.299.0', datetime.timedelta(days=30), is_draft=False)])
        self.assertEqual((stale, text), ([], 'no drafts\n'))

    def test_remote_tag_is_not_echoed(self):
        stale, text = self.status([
            draft('v2.300.0\nALERT: forged', datetime.timedelta(hours=1))])
        self.assertNotIn('forged', text)
        self.assertIn('draft <invalid tag> stage=unsigned age=60m\n', text)
        self.assertEqual(stale, [])

    def test_main_exits_two_only_when_stale(self):
        for releases, code in (
            ([draft('v2.300.0', datetime.timedelta(minutes=5))], 0),
            ([draft('v2.300.0', datetime.timedelta(hours=3))], release.STATUS_STALE_EXIT),
        ):
            fake = FakeAPI(self.root, releases)
            with mock.patch.object(release, 'Runner', return_value=fake), \
                 mock.patch.object(release.sys, 'argv', ['release_draft.py', 'status']), \
                 mock.patch.object(release.sys, 'stdout', io.StringIO()):
                self.assertEqual(release.main(), code)

    def test_forge_failure_refuses(self):
        fake = FakeAPI(self.root, {'not': 'a list'})
        err = io.StringIO()
        with mock.patch.object(release, 'Runner', return_value=fake), \
             mock.patch.object(release.sys, 'argv', ['release_draft.py', 'status']), \
             mock.patch.object(release.sys, 'stderr', err):
            self.assertEqual(release.main(), 1)
        self.assertIn('invalid forge page', err.getvalue())


if __name__ == '__main__':
    unittest.main()
