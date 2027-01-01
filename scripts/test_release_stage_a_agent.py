"""Fake-host proof of the unattended stage A agent's gates and selection."""

import contextlib
import importlib.util
import io
import json
import os
import pathlib
import tempfile
import unittest
import unittest.mock

spec = importlib.util.spec_from_file_location(
    'stage_a_agent', pathlib.Path(__file__).with_name('stage_a_agent.py')
)
agent = importlib.util.module_from_spec(spec)
spec.loader.exec_module(agent)
release_draft = agent.release_draft

COMMIT = 'c' * 40
DIGEST = 'd' * 64


def draft(tag='v2.300.0', release_id=300, **changes):
    names = release_draft.release_asset_names(tag) + ['checksums.txt']
    receipt = {'tag': tag, 'commit': COMMIT, 'run_id': 1, 'ci_run': 2, 'pr': 3,
               'checksums_sha256': 'e' * 64, 'desktop_app_sha256': 'd' * 64}
    release = {
        'id': release_id,
        'tag_name': tag,
        'draft': True,
        'prerelease': False,
        'target_commitish': COMMIT,
        'body': 'Unsigned CI draft.\n' + release_draft.MARKER + json.dumps(receipt) + '\n',
        'assets': [{'name': n, 'id': i + 1, 'size': 10, 'state': 'uploaded',
                    'digest': 'sha256:' + 'a' * 64} for i, n in enumerate(names)],
    }
    release.update(changes)
    return release


def published(tag, release_id):
    return {'id': release_id, 'tag_name': tag, 'draft': False, 'prerelease': False,
            'assets': [], 'body': ''}


def with_assets(release, *extra):
    release['assets'] = release['assets'] + [
        {'name': n, 'id': 900 + i, 'size': 10, 'state': 'uploaded', 'digest': None}
        for i, n in enumerate(extra)]
    return release


class FakeHost:
    def __init__(self, releases, *, hold=(), stage_exit=0, stage_last=None,
                 preflight_exit=0, clone_exit=0, tree=None):
        self.releases = releases
        self.hold = list(hold)
        self.stage_exit = stage_exit
        self.stage_last = f'STAGE_A_SHA256={DIGEST}' if stage_last is None else stage_last
        self.preflight_exit = preflight_exit
        self.clone_exit = clone_exit
        self.tree = tree
        self.api_calls = []
        self.executed = []

    def api(self, path):
        self.api_calls.append(path)
        if path == agent.HOLD_QUERY:
            return self.hold
        if path == 'releases?per_page=100&page=1':
            return self.releases
        raise AssertionError(path)

    def execute(self, argv, *, cwd, log, timeout):
        self.executed.append(tuple(argv))
        log.write('child output\n')
        if argv[:2] == ['git', 'clone']:
            if self.clone_exit == 0:
                write_tree(pathlib.Path(argv[-1]), self.tree)
            return self.clone_exit, ''
        if argv[1] == 'scripts/stage-a-preflight.sh':
            return self.preflight_exit, ''
        if argv[1] == 'scripts/stage-a-agent.sh':
            return 0, ''
        if argv[1] == 'scripts/notarize-draft.sh':
            return self.stage_exit, self.stage_last
        raise AssertionError(argv)

    def stage_ran(self):
        return any(a[1:2] == ('scripts/notarize-draft.sh',) for a in self.executed)


def write_tree(root, overrides=None):
    files = {path: f'# {path}\n' for path in agent.PINNED_FILES}
    files['scripts/releasesign/main.go'] = 'package main\n'
    files['internal/releasesig/keys.go'] = 'package releasesig\n'
    files.update(overrides or {})
    for relative, text in files.items():
        path = root / relative
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(text)
    return root


class AgentTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.state = pathlib.Path(self.temporary.name) / 'state'
        self.state.mkdir(mode=0o700)
        (self.state / agent.ENABLE_FLAG).write_text('')
        reference = write_tree(pathlib.Path(self.temporary.name) / 'reference')
        self.reference = reference
        (self.state / agent.PIN_FILE).write_text(agent.pin_digest(reference) + '\n')

    def tearDown(self):
        self.temporary.cleanup()

    def run_agent(self, host):
        with contextlib.redirect_stdout(io.StringIO()):
            return agent.run_once(self.state, host, self.reference)

    def ledger(self):
        path = self.state / agent.LEDGER_FILE
        return json.loads(path.read_text()) if path.exists() else {}

    def refused(self, host, message):
        with self.assertRaisesRegex(agent.Refused, message):
            self.run_agent(host)
        self.assertFalse(host.stage_ran())

    def test_runs_stage_a_on_the_one_valid_draft(self):
        host = FakeHost([draft(), published('v2.299.0', 299)])
        self.assertEqual(self.run_agent(host), 'succeeded')
        self.assertEqual(host.executed[0][:2], ('git', 'clone'))
        self.assertIn('release/v2.300.0', host.executed[0])
        self.assertEqual(host.executed[1], ('bash', 'scripts/stage-a-agent.sh', 'unlock'))
        self.assertEqual(host.executed[2], ('bash', 'scripts/stage-a-preflight.sh'))
        self.assertEqual(host.executed[3],
                         ('bash', 'scripts/notarize-draft.sh', 'v2.300.0', '--apple-only'))
        entry = self.ledger()['300']
        self.assertEqual((entry['outcome'], entry['stage_a_sha256']), ('succeeded', DIGEST))
        logs = list((self.state / agent.LOG_DIR).iterdir())
        self.assertEqual(len(logs), 1)
        self.assertEqual(logs[0].stat().st_mode & 0o777, 0o600)

    def test_only_documented_endpoints_are_read(self):
        host = FakeHost([draft()])
        self.run_agent(host)
        self.assertEqual(set(host.api_calls),
                         {agent.HOLD_QUERY, 'releases?per_page=100&page=1'})

    def test_idle_without_a_candidate(self):
        done = with_assets(draft(), release_draft.APPLE_RECEIPT,
                           release_draft.APPLE_ATTESTATION)
        for releases in ([], [published('v2.300.0', 300)], [done]):
            host = FakeHost(releases)
            self.assertEqual(self.run_agent(host), 'idle')
            self.assertEqual(host.executed, [])
        self.assertFalse((self.state / agent.LOG_DIR).exists())

    def test_disabled_flag_and_missing_state_do_nothing(self):
        (self.state / agent.ENABLE_FLAG).unlink()
        host = FakeHost([draft()])
        self.assertEqual(self.run_agent(host), 'disabled')
        self.assertEqual(host.api_calls, [])
        missing = FakeHost([draft()])
        self.assertEqual(agent.run_once(self.state / 'absent', missing), 'disabled')
        self.assertEqual(missing.api_calls, [])

    def test_shared_state_directory_refuses(self):
        self.state.chmod(0o750)
        self.refused(FakeHost([draft()]), 'not private')

    def test_hold_label_stops_before_selection(self):
        host = FakeHost([draft()], hold=[{'number': 1}])
        self.assertEqual(self.run_agent(host), 'held')
        self.assertEqual(host.api_calls, [agent.HOLD_QUERY])

    def test_busy_when_another_agent_run_holds_the_lock(self):
        host = FakeHost([draft()])
        with agent.agent_lock(self.state) as first:
            self.assertTrue(first)
            self.assertEqual(self.run_agent(host), 'busy')
        self.assertFalse(host.stage_ran())

    def test_two_drafts_refuse(self):
        self.refused(FakeHost([draft(), draft('v2.301.0', 301)]), 'more than one')

    def test_signed_or_partial_drafts_refuse(self):
        self.refused(FakeHost([with_assets(draft(), 'checksums.txt.sig')]),
                     'stage B output')
        signed = with_assets(draft(), release_draft.APPLE_RECEIPT,
                             release_draft.APPLE_ATTESTATION, 'checksums.txt.sig')
        self.refused(FakeHost([signed]), 'stage B output')
        self.refused(FakeHost([with_assets(draft(), release_draft.APPLE_RECEIPT)]),
                     'partial stage A')
        missing = draft()
        missing['assets'] = missing['assets'][1:]
        self.refused(FakeHost([missing]), 'well-formed')

    def test_classify_windows_first_draft(self):
        windows_first = with_assets(draft(), release_draft.WINDOWS_RECEIPT)
        self.assertEqual(agent.classify(windows_first), ('candidate', ''))
        self.assertEqual(agent.classify(with_assets(windows_first, 'checksums.txt.sig')),
                         ('invalid', 'draft already has stage B output'))
        partial = with_assets(draft(), release_draft.WINDOWS_RECEIPT,
                              release_draft.APPLE_RECEIPT)
        self.assertEqual(agent.classify(partial),
                         ('invalid', 'draft has partial stage A assets'))

    def test_stage_a_requires_both_ci_dmgs_even_when_receipted(self):
        complete = with_assets(draft(), release_draft.APPLE_RECEIPT,
                               release_draft.APPLE_ATTESTATION)
        self.assertEqual(self.run_agent(FakeHost([complete])), 'idle')
        for name in release_draft.dmg_names('v2.300.0'):
            unsigned = draft()
            unsigned['assets'] = [asset for asset in unsigned['assets']
                                  if asset['name'] != name]
            self.refused(FakeHost([unsigned]), 'well-formed')
            partial = with_assets(draft(), release_draft.APPLE_RECEIPT,
                                  release_draft.APPLE_ATTESTATION)
            partial['assets'] = [asset for asset in partial['assets']
                                 if asset['name'] != name]
            self.refused(FakeHost([partial]), 'well-formed')
        self.refused(FakeHost([with_assets(draft(body='no receipt'),
                                           release_draft.APPLE_RECEIPT,
                                           release_draft.APPLE_ATTESTATION)]),
                     'exactly one valid CI receipt')

    def test_non_release_tags_and_prereleases_refuse(self):
        self.refused(FakeHost([draft(tag_name='nightly')]), 'well-formed')
        self.refused(FakeHost([draft(prerelease=True)]), 'well-formed')

    def test_missing_duplicate_or_mismatched_receipt_refuses(self):
        self.refused(FakeHost([draft(body='no receipt')]), 'exactly one valid CI receipt')
        doubled = draft()
        doubled['body'] += doubled['body']
        self.refused(FakeHost([doubled]), 'exactly one valid CI receipt')
        self.refused(FakeHost([draft(target_commitish='main')]), 'does not match')

    def test_draft_at_or_below_published_version_refuses(self):
        self.refused(FakeHost([draft(), published('v2.300.0', 1)]), 'version floor')
        self.refused(FakeHost([draft(), published('v2.301.0', 1)]), 'version floor')

    def test_ledgered_release_is_never_tried_again(self):
        agent.write_ledger(self.state, {'300': {'tag': 'v2.300.0', 'outcome': 'refused'}})
        host = FakeHost([draft()])
        self.assertEqual(self.run_agent(host), 'idle')
        self.assertEqual(host.executed, [])

    def test_corrupt_ledger_refuses(self):
        (self.state / agent.LEDGER_FILE).write_text('{not json')
        self.refused(FakeHost([draft()]), 'ledger')

    def test_pin_mismatch_refuses_before_any_script_runs(self):
        host = FakeHost([draft()], tree={'scripts/release_draft.py': '# changed\n'})
        self.refused(host, 'pinned set')
        self.assertEqual(len(host.executed), 1)  # only the clone
        self.assertEqual(self.ledger()['300']['outcome'], 'refused')

    def test_missing_pin_refuses(self):
        (self.state / agent.PIN_FILE).unlink()
        self.refused(FakeHost([draft()]), 'pin is missing')

    def test_local_pin_mismatch_stops_before_agent_lock_and_selection(self):
        (self.reference / 'scripts/stage_a_agent.py').write_text('changed\n')
        host = FakeHost([draft()])
        self.refused(host, 'pinned set')
        self.assertEqual(host.api_calls, [agent.HOLD_QUERY])
        self.assertEqual(host.executed, [])
        self.assertFalse((self.state / agent.LOCK_FILE).exists())

    def test_preflight_failure_refuses_and_ledgers(self):
        self.refused(FakeHost([draft()], preflight_exit=1), 'preflight')
        self.assertEqual(self.ledger()['300']['outcome'], 'refused')
        again = FakeHost([draft()])
        self.assertEqual(self.run_agent(again), 'idle')

    def test_stage_needs_exit_zero_and_a_digest_line(self):
        for host in (FakeHost([draft()], stage_exit=1),
                     FakeHost([draft()], stage_last='done'),
                     FakeHost([draft()], stage_last='STAGE_A_SHA256=' + 'D' * 64)):
            with self.assertRaisesRegex(agent.Refused, 'did not complete'):
                self.run_agent(host)
            self.assertEqual(self.ledger()['300']['outcome'], 'refused')
            (self.state / agent.LEDGER_FILE).unlink()

    def test_workspace_is_removed(self):
        host = FakeHost([draft()])
        self.run_agent(host)
        clone = pathlib.Path(host.executed[0][-1])
        self.assertFalse(clone.parent.exists())

    def test_logs_are_capped_and_rotated(self):
        logs = self.state / agent.LOG_DIR
        logs.mkdir(mode=0o700)
        for index in range(agent.KEEP_LOGS + 5):
            (logs / f'run-00000000T0000{index:02d}Z-1.log').write_text('old')
        log = agent.open_run_log(self.state)
        log.write(b'x' * (agent.MAX_LOG_BYTES + 10))
        log.write(b'y')
        log.close()
        runs = sorted(logs.iterdir())
        self.assertEqual(len(runs), agent.KEEP_LOGS)
        self.assertLessEqual(runs[-1].stat().st_size, agent.MAX_LOG_BYTES + 32)

    def test_run_logs_opened_together_do_not_collide(self):
        for _ in range(5):
            agent.open_run_log(self.state).close()
        self.assertEqual(len(list((self.state / agent.LOG_DIR).iterdir())), 5)

    def test_run_logs_in_one_clock_tick_do_not_collide(self):
        fixed = agent.datetime.datetime(2026, 1, 2, tzinfo=agent.datetime.timezone.utc)
        with unittest.mock.patch.object(agent.datetime, 'datetime') as clock:
            clock.now.return_value = fixed
            for _ in range(5):
                agent.open_run_log(self.state).close()
        self.assertEqual(len(list((self.state / agent.LOG_DIR).iterdir())), 5)

    def test_pin_digest_refuses_a_linked_directory(self):
        root = write_tree(pathlib.Path(self.temporary.name) / 'tree')
        (root / 'scripts/releasesign/linked').symlink_to(root / 'internal/releasesig')
        with self.assertRaisesRegex(agent.Refused, 'symlink'):
            agent.pin_digest(root)

    def test_pin_digest_covers_pinned_directories(self):
        root = write_tree(pathlib.Path(self.temporary.name) / 'tree')
        before = agent.pin_digest(root)
        (root / 'scripts/releasesign/extra.go').write_text('package main\n')
        self.assertNotEqual(agent.pin_digest(root), before)
        (root / 'scripts/release.sh').unlink()
        with self.assertRaisesRegex(agent.Refused, 'missing'):
            agent.pin_digest(root)

    def test_child_environment_is_scrubbed(self):
        os.environ['CITADEL_SENTINEL_SECRET'] = 'x'
        os.environ['GITHUB_ACTIONS'] = 'true'
        try:
            env = agent.scrubbed_env()
        finally:
            del os.environ['CITADEL_SENTINEL_SECRET']
            del os.environ['GITHUB_ACTIONS']
        self.assertNotIn('CITADEL_SENTINEL_SECRET', env)
        self.assertNotIn('GITHUB_ACTIONS', env)
        self.assertEqual(env['GOTOOLCHAIN'], 'local')

    def test_main_refuses_off_macos(self):
        with contextlib.redirect_stderr(io.StringIO()) as error:
            if agent.sys.platform != 'darwin':
                self.assertEqual(agent.main(['run', '--state-dir', str(self.state)]), 1)
                self.assertIn('requires macOS', error.getvalue())


if __name__ == '__main__':
    unittest.main()
