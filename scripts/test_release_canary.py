"""Recorded-fixture proof of the release canary's parsing and PASS/FAIL logic."""

import importlib.util
import io
import pathlib
import shutil
import subprocess
import tarfile
import tempfile
import unittest
from unittest import mock

spec = importlib.util.spec_from_file_location(
    'release_canary', pathlib.Path(__file__).with_name('release_canary.py')
)
canary = importlib.util.module_from_spec(spec)
spec.loader.exec_module(canary)

FIXTURES = pathlib.Path(__file__).with_name('testdata') / 'release_canary'
MARKER = 'CANARYfixture'


def fixture(name):
    return canary.records((FIXTURES / name).read_text(), MARKER)


class Parsing(unittest.TestCase):
    def test_records_ignore_login_shell_noise_and_other_markers(self):
        recs = fixture('detect_user.txt')
        self.assertEqual(recs['arch'], ['aarch64'])
        self.assertNotIn('Welcome', ''.join(v for vs in recs.values() for v in vs))

    def test_detect_picks_the_one_active_user_unit(self):
        recs = fixture('detect_user.txt')
        self.assertEqual(canary.target_arch(recs), 'arm64')
        self.assertEqual(canary.choose_unit(recs),
                         ('user', 'citadel.service', '/home/tester/.local/bin/citadel', 8181))

    def test_detect_refuses_when_it_cannot_tell(self):
        with self.assertRaisesRegex(canary.Refused, '2 are active'):
            canary.choose_unit(fixture('detect_two_active.txt'))
        recs = fixture('detect_two_active.txt')
        recs['unit'] = [u.replace(' active', ' inactive') for u in recs['unit']]
        with self.assertRaisesRegex(canary.Refused, 'none is active'):
            canary.choose_unit(recs)

    def test_detect_refuses_a_unit_without_an_absolute_citadel_path(self):
        recs = {'unit': ['system citadel-worker.service active'],
                'exec': ['system citadel-worker.service { argv[]=citadel work }']}
        with self.assertRaisesRegex(canary.Refused, 'absolute path'):
            canary.choose_unit(recs)

    def test_unknown_arch_refused(self):
        with self.assertRaises(canary.Refused):
            canary.target_arch({'arch': ['riscv64']})

    def test_status_port_from_exec(self):
        self.assertEqual(canary.status_port_from_exec('argv[]=/x/citadel work --status-port=9090 ;'), 9090)
        self.assertEqual(canary.status_port_from_exec('argv[]=/x/citadel work --gateway ;'), 8080)
        self.assertIsNone(canary.status_port_from_exec('argv[]=/x/citadel work ;'))
        self.assertIsNone(canary.status_port_from_exec('argv[]=/x/citadel work --gateway-bind x ;'))

    def test_checksum_for(self):
        digest = 'a' * 64
        text = f'{"b" * 64}  citadel_v2.300.0_linux_amd64.tar.gz.bak\n{digest}  citadel_v2.300.0_linux_amd64.tar.gz\n'
        self.assertEqual(canary.checksum_for(text, 'citadel_v2.300.0_linux_amd64.tar.gz'), digest)
        with self.assertRaises(canary.Refused):
            canary.checksum_for(text, 'citadel_v2.300.0_linux_arm64.tar.gz')

    def test_listener_address(self):
        self.assertEqual(canary.listener_address('LISTEN 0 1 [::1]:8443 [::]:* x'), '::1')
        self.assertEqual(canary.listener_address('LISTEN 0 1 127.0.0.53%lo:53 0.0.0.0:* x'), '127.0.0.53')
        self.assertEqual(canary.listener_address('LISTEN 0 1 *:7860 *:* x'), '*')
        for host in ('127.0.0.1', '::1', '100.64.0.7', 'fd7a:115c:a1e0::5', '::ffff:127.0.0.1'):
            self.assertTrue(canary.address_allowed(host), host)
        for host in ('*', '0.0.0.0', '::', '192.168.1.20', '100.128.0.1', 'garbage', ''):
            self.assertFalse(canary.address_allowed(host), host)


class Verdicts(unittest.TestCase):
    def test_recorded_pass(self):
        results = canary.evaluate(fixture('check_pass.txt'), 'v2.300.0')
        self.assertEqual([(n, ok) for n, ok, _ in results], [
            ('version', True), ('consuming', True), ('listeners', True),
            ('pq-handshake', True), ('worker-log', True)])
        self.assertIn('3 TCP listeners', results[2][2])
        self.assertIn('1 of 3 peers', results[3][2])
        out = io.StringIO()
        self.assertTrue(canary.report(results, out))
        self.assertTrue(out.getvalue().endswith('canary: PASS\n'))

    def test_recorded_fail(self):
        results = canary.evaluate(fixture('check_fail.txt'), 'v2.300.0')
        self.assertEqual([ok for _, ok, _ in results], [False] * 5)
        self.assertIn('2 of 3 TCP listeners', results[2][2])
        self.assertIn('2 error lines', results[4][2])
        out = io.StringIO()
        self.assertFalse(canary.report(results, out))
        text = out.getvalue()
        self.assertTrue(text.endswith('canary: FAIL\n'))
        # Log text, peer names and addresses never reach the report.
        for secret in ('secret-sentinel-value', 'peer-a', '100.64.0.8', '192.168.1.20'):
            self.assertNotIn(secret, text)

    def test_missing_evidence_fails_closed(self):
        results = canary.evaluate({}, 'v2.300.0')
        self.assertEqual([ok for _, ok, _ in results], [False] * 5)
        recs = fixture('check_pass.txt')
        recs['peers'] = ['{"source":"cli","peers":[{"protocol":"wg-v1-ts-pqh-v1"}]}']
        recs['worker'] = ['none']
        recs['mainpid'] = ['0']
        self.assertFalse(canary.check_pq(recs)[0])
        self.assertFalse(canary.check_consuming(recs)[0])
        self.assertFalse(canary.check_listeners(recs)[0])


class Plumbing(unittest.TestCase):
    def test_remote_program_parses(self):
        sh = shutil.which('sh')
        if sh is None:
            self.skipTest('no sh')
        subprocess.run([sh, '-n'], input=canary.REMOTE.encode(), check=True)

    def test_remote_quotes_its_arguments(self):
        remote = canary.Remote('tester@test-node')
        with mock.patch.object(remote, 'ssh', return_value='') as ssh:
            remote.act('check', 'user', 'citadel.service', '/x/$(id)/citadel')
        command = ssh.call_args.args[0]
        self.assertTrue(command.startswith('sh -s -- check CANARY'))
        self.assertIn("'/x/$(id)/citadel'", command)

    def test_bad_targets_refused(self):
        for target in ('-oProxyCommand=x', 'a b', 'a;b', ''):
            with self.assertRaises(canary.Refused):
                canary.Remote(target)

    def test_extract_citadel(self):
        with tempfile.TemporaryDirectory() as directory:
            good = pathlib.Path(directory) / 'good.tar.gz'
            with tarfile.open(good, 'w:gz') as tar:
                info = tarfile.TarInfo('citadel')
                info.size = 4
                tar.addfile(info, io.BytesIO(b'ELF!'))
            self.assertEqual(canary.extract_citadel(good), b'ELF!')
            bad = pathlib.Path(directory) / 'bad.tar.gz'
            with tarfile.open(bad, 'w:gz') as tar:
                info = tarfile.TarInfo('../citadel')
                info.size = 1
                tar.addfile(info, io.BytesIO(b'x'))
            with self.assertRaises(canary.Refused):
                canary.extract_citadel(bad)

    def test_main_validates_arguments(self):
        with mock.patch.object(canary, 'canary') as run, \
                mock.patch.object(canary, 'rollback', return_value=True) as back, \
                mock.patch('sys.stderr', io.StringIO()):
            self.assertEqual(canary.main(['2.300.0', 'node']), 2)
            self.assertEqual(canary.main(['v2.300.0', 'node', '--wait', '0']), 2)
            self.assertEqual(canary.main(['v2.300.0', 'node', '--rollback']), 2)
            run.assert_not_called()
            self.assertEqual(canary.main(['--rollback', 'node']), 0)
            back.assert_called_once_with('node')
            run.return_value = False
            self.assertEqual(canary.main(['v2.300.0', 'node']), 1)
            run.assert_called_once_with('v2.300.0', 'node', None, 120)


if __name__ == '__main__':
    unittest.main()
