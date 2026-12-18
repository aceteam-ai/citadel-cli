"""Local team pin checks use a temporary synthetic operator home."""

import importlib.util
import os
import pathlib
import tempfile
import unittest
from types import SimpleNamespace
from unittest import mock

spec = importlib.util.spec_from_file_location(
    'release_draft', pathlib.Path(__file__).with_name('release_draft.py'))
release = importlib.util.module_from_spec(spec)
spec.loader.exec_module(release)


class TeamPinTests(unittest.TestCase):
    def test_pin_is_local_regular_owned_and_not_writable_by_others(self):
        with tempfile.TemporaryDirectory() as root:
            target = pathlib.Path(root) / '.config/citadel-release/expected-apple-team-id'
            target.parent.mkdir(parents=True)
            target.write_text('TESTTEAM01\n')
            target.chmod(0o600)
            with mock.patch.object(release.pwd, 'getpwuid', return_value=SimpleNamespace(pw_dir=root)):
                self.assertEqual(release.pinned_apple_team_id(), 'TESTTEAM01')
                target.chmod(0o666)
                with self.assertRaises(release.Refused):
                    release.pinned_apple_team_id()
                target.chmod(0o600)
                target.write_text('OTHERTEAM1\n')
                self.assertEqual(release.pinned_apple_team_id(), 'OTHERTEAM1')
                target.write_text('invalid team\n')
                with self.assertRaises(release.Refused):
                    release.pinned_apple_team_id()
                target.unlink()
                target.symlink_to(pathlib.Path(root) / 'synthetic')
                with self.assertRaises(release.Refused):
                    release.pinned_apple_team_id()


if __name__ == '__main__':
    unittest.main()
