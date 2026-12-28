"""Proof that the browser-runtime canary validator fails loudly (citadel-cli#1768)."""

import importlib.util
import io
import json
import pathlib
import re
import unittest
from contextlib import redirect_stderr, redirect_stdout

HERE = pathlib.Path(__file__).resolve().parent
ROOT = HERE.parent
spec = importlib.util.spec_from_file_location('browser_runtime_canary', HERE / 'browser_runtime_canary.py')
brc = importlib.util.module_from_spec(spec)
spec.loader.exec_module(brc)

HEALTHY = {'status': 'healthy', 'canary': {'ok': True, 'rms_dbfs': -21.4, 'floor_dbfs': -50.0}}


def inspect(arch='arm64', variant='v8', major='120', contract='1'):
    return {
        'Os': 'linux',
        'Architecture': arch,
        'Variant': variant,
        'Config': {'Labels': {brc.LABEL_CONTRACT: contract, brc.LABEL_CHROMIUM_MAJOR: major}},
    }


class FakeEngine:
    """Stands in for the docker CLI; images maps reference to inspect object."""

    def __init__(self, images, health=None, recorded='120\n', fail_run=False,
                 fail_network_create=False):
        self.images = images
        self.answers = list(health or [(200, HEALTHY)])
        self.recorded = recorded
        self.calls = []
        self.running = set()
        self.networks = set()
        self.next_id = 0
        self.fail_run = fail_run
        self.fail_network_create = fail_network_create

    def new_id(self):
        self.next_id += 1
        return f'{self.next_id:064x}'

    def run(self, *args):
        self.calls.append(args)
        if args[:2] == ('image', 'inspect'):
            if args[2] not in self.images:
                raise brc.Failed('docker image failed')
            return json.dumps([self.images[args[2]]])
        if args[:2] == ('network', 'create'):
            if self.fail_network_create:
                raise brc.Failed('docker network failed')
            network = self.new_id()
            self.networks.add(network)
            return network + '\n'
        if args[:2] == ('network', 'rm'):
            self.networks.discard(args[2])
            return ''
        if args[0] == 'run':
            if self.fail_run:
                raise brc.Failed('docker run failed')
            assert args[args.index('--network') + 1] in self.networks
            container = self.new_id()
            self.running.add(container)
            return container + '\n'
        if args[0] == 'port':
            assert args[1] in self.running
            return '127.0.0.1:49153\n'
        if args[0] == 'exec':
            assert args[1] in self.running
            return self.recorded
        if args[0] == 'rm':
            self.running.discard(args[2])
            return ''
        raise AssertionError(args)

    def health(self, port):
        assert port == 49153
        return self.answers.pop(0) if len(self.answers) > 1 else self.answers[0]


class Clock:
    def __init__(self):
        self.now = 0.0

    def __call__(self):
        return self.now

    def sleep(self, seconds):
        self.now += seconds


def run_main(argv, engine):
    out, err = io.StringIO(), io.StringIO()
    with redirect_stdout(out), redirect_stderr(err):
        code = brc.main(argv, engine=engine)
    return code, out.getvalue(), err.getvalue()


class JudgeTests(unittest.TestCase):
    def test_platform_must_match(self):
        brc.judge_platform(inspect(), 'linux/arm64')
        brc.judge_platform(inspect(arch='amd64', variant=''), 'linux/amd64')
        brc.judge_platform(inspect(variant=''), 'linux/arm64')
        for bad, platform in [
            (inspect(arch='amd64', variant=''), 'linux/arm64'),
            (inspect(), 'linux/amd64'),
            (inspect(variant='v7'), 'linux/arm64'),
            (inspect(contract=''), 'linux/arm64'),
            ([], 'linux/arm64'),
        ]:
            with self.assertRaises(brc.Failed):
                brc.judge_platform(bad, platform)
        with self.assertRaises(brc.Failed):
            brc.judge_platform(inspect(), 'linux/arm/v7')

    def test_health_requires_a_loud_canary(self):
        self.assertEqual(brc.judge_health(200, HEALTHY, 'p'), -21.4)
        silent = {'status': 'unhealthy', 'canary': {'ok': False, 'rms_dbfs': -91.0}}
        with self.assertRaisesRegex(brc.Failed, 'captured silence'):
            brc.judge_health(503, silent, 'p')
        for status, body in [
            (503, {'status': 'unhealthy', 'problems': ['pulse server not ready']}),
            (200, {'status': 'healthy'}),
            (200, {'status': 'healthy', 'canary': {'ok': True, 'rms_dbfs': -60.0}}),
            (200, {'status': 'healthy', 'canary': {'ok': True, 'rms_dbfs': True}}),
            (200, {'status': 'healthy', 'canary': {'ok': True, 'rms_dbfs': '-20'}}),
            (200, {'status': 'healthy', 'canary': {'ok': 'yes', 'rms_dbfs': -20.0}}),
            (200, None),
        ]:
            with self.assertRaises(brc.Failed, msg=body):
                brc.judge_health(status, body, 'p')

    def test_chromium_major(self):
        self.assertEqual(brc.judge_major('120', '120\n', 'p'), '120')
        for label, recorded in [('120', ''), ('121', '120'), ('', '120'), ('x', 'x')]:
            with self.assertRaises(brc.Failed):
                brc.judge_major(label, recorded, 'p')
        brc.judge_majors({'linux/amd64': '120', 'linux/arm64': '120'})
        with self.assertRaises(brc.Failed):
            brc.judge_majors({'linux/amd64': '120', 'linux/arm64': '119'})

    def test_parse_port_is_loopback_only(self):
        self.assertEqual(brc.parse_port('0.0.0.0:1\n127.0.0.1:49153\n'), 49153)
        for bad in ['', '0.0.0.0:49153', '[::]:49153', '127.0.0.1:0', '127.0.0.1:x']:
            with self.assertRaises(brc.Failed):
                brc.parse_port(bad)

    def test_run_args_follow_the_session_contract(self):
        args = brc.run_args('img@sha256:' + 'a' * 64, 'linux/arm64', 'n', 'network-id',
                            '/abs/seccomp.json')
        joined = ' '.join(args)
        for want in [
            '--platform linux/arm64', '--pull never', '--user 10001:10001', '--cap-drop ALL',
            '--security-opt no-new-privileges', '--security-opt seccomp=/abs/seccomp.json',
            '--read-only', '--network network-id', f'-p 127.0.0.1::{brc.CONTROL_PORT}',
            '-e MEETING_REQUIRE_SANDBOX=1',
        ]:
            self.assertIn(want, joined)
        self.assertEqual(args[-1], 'img@sha256:' + 'a' * 64)
        self.assertNotIn('--privileged', args)


class WaitTests(unittest.TestCase):
    def test_waits_through_startup_then_passes(self):
        engine = FakeEngine({}, health=[(None, None), (503, {'status': 'unhealthy'}), (200, HEALTHY)])
        clock = Clock()
        self.assertEqual(brc.wait_health(engine, 49153, 'p', clock=clock, sleep=clock.sleep), -21.4)

    def test_reports_the_last_failure_at_the_deadline(self):
        silent = {'status': 'unhealthy', 'canary': {'ok': False, 'rms_dbfs': -91.0}}
        engine = FakeEngine({}, health=[(503, silent)])
        clock = Clock()
        with self.assertRaisesRegex(brc.Failed, 'captured silence'):
            brc.wait_health(engine, 49153, 'p', timeout=10, interval=2, clock=clock, sleep=clock.sleep)


class MainTests(unittest.TestCase):
    def setUp(self):
        self.orig = brc.HEALTH_TIMEOUT

    def images(self, arm_major='120'):
        return {'a': inspect(arch='amd64', variant=''), 'b': inspect(major=arm_major)}

    def test_both_platforms_pass(self):
        engine = FakeEngine(self.images())
        code, out, err = run_main(['linux/amd64=a', 'linux/arm64=b'], engine)
        self.assertEqual(code, 0, err)
        self.assertIn('linux/arm64: ok (chromium 120', out)
        self.assertEqual(engine.running, set(), 'every canary container is removed')
        self.assertEqual(engine.networks, set(), 'every canary network is removed')
        runs = [c for c in engine.calls if c[0] == 'run']
        self.assertEqual([c[c.index('--platform') + 1] for c in runs], ['linux/amd64', 'linux/arm64'])
        self.assertEqual(len({c[c.index('--network') + 1] for c in runs}), 2)
        self.assertEqual(len([c for c in engine.calls if c[:2] == ('network', 'create')]), 2)

    def test_swapped_images_fail(self):
        code, _, err = run_main(['linux/amd64=b', 'linux/arm64=a'], FakeEngine(self.images()))
        self.assertEqual(code, 1)
        self.assertIn('linux/amd64: local image is not built for linux/amd64', err)
        self.assertIn('linux/arm64: local image is not built for linux/arm64', err)

    def test_major_disagreement_fails(self):
        engine = FakeEngine(self.images(arm_major='119'), recorded='120')
        code, _, err = run_main(['linux/amd64=a', 'linux/arm64=b'], engine)
        self.assertEqual(code, 1)
        self.assertIn('linux/arm64: Chromium major label does not match', err)

    def test_silent_canary_fails_and_cleans_up(self):
        silent = {'status': 'unhealthy', 'canary': {'ok': False, 'rms_dbfs': -91.0}}
        engine = FakeEngine(self.images(), health=[(503, silent)])
        brc.HEALTH_TIMEOUT = 0.0
        try:
            code, _, err = run_main(['linux/arm64=b'], engine)
        finally:
            brc.HEALTH_TIMEOUT = self.orig
        self.assertEqual(code, 1)
        self.assertIn('linux/arm64: audio canary captured silence', err)
        self.assertEqual(engine.running, set())
        self.assertEqual(engine.networks, set())

    def test_run_name_collision_does_not_remove_another_container(self):
        engine = FakeEngine(self.images(), fail_run=True)
        other = 'f' * 64
        engine.running.add(other)
        code, _, err = run_main(['linux/arm64=b'], engine)
        self.assertEqual(code, 1)
        self.assertIn('docker run failed', err)
        self.assertEqual(engine.running, {other})
        self.assertEqual(engine.networks, set())
        self.assertFalse(any(c[0] == 'rm' for c in engine.calls))

    def test_network_creation_failure_does_not_remove_another_network(self):
        engine = FakeEngine(self.images(), fail_network_create=True)
        other = 'f' * 64
        engine.networks.add(other)
        code, _, err = run_main(['linux/arm64=b'], engine)
        self.assertEqual(code, 1)
        self.assertIn('docker network failed', err)
        self.assertEqual(engine.networks, {other})
        self.assertFalse(any(c[:2] == ('network', 'rm') for c in engine.calls))

    def test_bad_targets_fail(self):
        for argv, want in [
            (['linux/arm64='], 'no image given'),
            (['linux/arm64=b', 'linux/arm64=b'], 'given more than once'),
            (['linux/s390x=b'], 'unsupported platform'),
            (['linux/arm64=missing'], 'docker image failed'),
        ]:
            code, _, err = run_main(argv, FakeEngine(self.images()))
            self.assertEqual(code, 1, argv)
            self.assertIn(want, err, argv)


class DriftTests(unittest.TestCase):
    """The validator copies a few values; keep them equal to their owners."""

    def test_matches_contract_and_meetingd(self):
        contract = (ROOT / 'internal' / 'browserruntime' / 'contract.go').read_text()
        self.assertRegex(contract, rf'ControlContainerPort\s*=\s*{brc.CONTROL_PORT}\b')
        self.assertIn(f'"{brc.LABEL_CHROMIUM_MAJOR}"', contract)
        self.assertIn(f'"{brc.LABEL_CONTRACT}"', contract)
        meetingd = (ROOT / 'services' / 'meeting-service' / 'meetingd.py').read_text()
        floor = re.search(r'^CANARY_FLOOR_DBFS = (-?[0-9.]+)$', meetingd, re.M)
        self.assertIsNotNone(floor)
        self.assertEqual(float(floor.group(1)), brc.CANARY_FLOOR_DBFS)
        dockerfile = (ROOT / 'services' / 'meeting-service' / 'Dockerfile').read_text()
        self.assertIn(brc.CHROMIUM_MAJOR_FILE, dockerfile)
        self.assertIn(f'--uid {brc.DEFAULT_UID} ', dockerfile)

    def test_default_seccomp_profile_exists(self):
        self.assertTrue((ROOT / 'internal' / 'browserruntime' / 'seccomp.json').is_file())


if __name__ == '__main__':
    unittest.main()
