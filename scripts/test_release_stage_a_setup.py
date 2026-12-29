"""Linux fake-command checks for the Mac-only stage A setup helper."""

import importlib.util
import json
import os
import pathlib
import plistlib
import tempfile
import unittest
from types import SimpleNamespace
from unittest import mock

spec = importlib.util.spec_from_file_location(
    'stage_a_setup', pathlib.Path(__file__).with_name('stage_a_setup.py')
)
setup = importlib.util.module_from_spec(spec)
spec.loader.exec_module(setup)
REAL_HOME = setup.home

FAKE = '''#!/usr/bin/env python3
import json, os, pathlib, shlex, sys
name = pathlib.Path(sys.argv[0]).name
args = sys.argv[1:]
record = pathlib.Path(os.environ['FAKE_RECORD'])
with record.open('a') as file:
    file.write(json.dumps([name, *args]) + '\\n')
state_path = pathlib.Path(os.environ['FAKE_STATE'])
state = json.loads(state_path.read_text()) if state_path.exists() else {}
def save(): state_path.write_text(json.dumps(state))
if name == 'security':
    if args == ['-i']:
        for line in sys.stdin:
            bits = shlex.split(line)
            if not bits: continue
            if bits[0] == 'create-keychain':
                pathlib.Path(bits[-1]).parent.mkdir(parents=True, exist_ok=True)
                pathlib.Path(bits[-1]).touch()
                pathlib.Path(bits[-1]).chmod(0o644)
                state['password'] = bits[bits.index('-p') + 1]
            elif bits[0] == 'add-generic-password':
                state['password'] = bits[bits.index('-w') + 1]
            elif bits[0] == 'import': state['identity'] = True
            elif bits[0] == 'unlock-keychain':
                if bits[bits.index('-p') + 1] != state.get('password'):
                    sys.exit(1)
            elif bits[0] != 'set-key-partition-list': sys.exit(1)
        save()
    elif args[:2] == ['list-keychains', '-d']:
        if '-s' in args:
            state['search'] = args[args.index('-s') + 1:]
            save()
        else:
            for path in state.get('search', [os.environ['FAKE_LOGIN']]):
                print('    "' + path + '"')
    elif args[0] == 'find-identity':
        if state.get('identity'):
            print('  1) ABCDEF "Developer ID Application: Example (TEAM)"')
    elif args[0] == 'find-generic-password': print(state['password'])
    elif args[0] == 'delete-generic-password': state.pop('password', None); save()
    elif args[0] == 'delete-keychain': pathlib.Path(args[-1]).unlink(); save()
elif name == 'xcrun':
    if args[1] == 'history' and not state.get('notary'): sys.exit(1)
    if args[1] == 'store-credentials': state['notary'] = True; save()
elif name == 'gh':
    if args[0:2] == ['auth', 'status']:
        if os.environ.get('GH_TOKEN') or os.environ.get('GITHUB_TOKEN'): sys.exit(0)
        if not state.get('gh'): sys.exit(1)
    if args[0:2] == ['auth', 'login']:
        token = sys.stdin.read().strip()
        state['gh_accounts'] = {'stage-a-user': token}
        state['active'] = 'stage-a-user'
        state['gh'] = bool(token); save()
    if args[0:2] == ['api', 'user']: print(state['active'])
    if args[0:2] == ['auth', 'token']:
        account = args[args.index('--user') + 1]
        token = state.get('gh_accounts', {}).get(account)
        if not token: sys.exit(1)
        print(token)
    if args[0:2] == ['auth', 'logout']:
        account = args[args.index('--user') + 1]
        state['gh_accounts'].pop(account, None)
        state['gh'] = bool(state['gh_accounts']); save()
elif name == 'openssl':
    if args[0] == 'genpkey': pathlib.Path(args[args.index('-out') + 1]).write_text('private')
    elif args[0] == 'pkey': print('public')
'''


class SetupTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.base = pathlib.Path(self.temporary.name)
        self.bin = self.base / 'bin'
        self.bin.mkdir()
        for name in ('security', 'xcrun', 'gh', 'openssl', 'launchctl'):
            path = self.bin / name
            path.write_text(FAKE)
            path.chmod(0o755)
        login = self.base / 'Library/Keychains/login.keychain-db'
        login.parent.mkdir(parents=True)
        login.touch()
        self.record = self.base / 'calls.jsonl'
        self.state = self.base / 'fake.json'
        self.p12 = self.base / 'identity.p12'
        self.p12.write_text('identity secret bytes')
        self.p8 = self.base / 'notary.p8'
        self.p8.write_text('notary secret bytes')
        patchers = [
            mock.patch.object(setup, 'home', return_value=self.base),
            mock.patch.object(setup.sys, 'platform', 'darwin'),
            mock.patch.dict(os.environ, {
                'PATH': str(self.bin) + os.pathsep + os.environ['PATH'],
                'FAKE_RECORD': str(self.record),
                'FAKE_STATE': str(self.state),
                'FAKE_LOGIN': str(login),
            }),
        ]
        for patcher in patchers:
            patcher.start()
            self.addCleanup(patcher.stop)
        real_agent_environment = setup.agent_environment

        def fake_agent_environment():
            env = real_agent_environment()
            env.update({
                'PATH': str(self.bin) + os.pathsep + env['PATH'],
                'HOME': str(self.base),
                'FAKE_RECORD': str(self.record),
                'FAKE_STATE': str(self.state),
                'FAKE_LOGIN': str(login),
            })
            return env

        patcher = mock.patch.object(setup, 'agent_environment',
                                    side_effect=fake_agent_environment)
        patcher.start()
        self.addCleanup(patcher.stop)

    def calls(self):
        return [json.loads(line) for line in self.record.read_text().splitlines()]

    def test_security_input_ends_on_eof_and_rejects_control_characters(self):
        setup.security_input('create-keychain -p safe '
                             + setup.quoted(self.base / 'test.keychain-db'))
        for character in ('\n', '\r', '\0'):
            with self.subTest(character=repr(character)):
                with self.assertRaisesRegex(setup.SetupError, 'control character'):
                    setup.security_input('unlock-keychain ' + character + 'quit')
        self.assertEqual(self.calls(), [['security', '-i']])

    def test_home_and_username_ignore_environment_overrides(self):
        record = SimpleNamespace(pw_dir=str(self.base), pw_name='fixture-user')
        with mock.patch.object(setup, 'home', side_effect=REAL_HOME), \
             mock.patch.object(setup.pwd, 'getpwuid', return_value=record), \
             mock.patch.dict(os.environ, {'HOME': '/wrong', 'USER': 'wrong',
                                          'LOGNAME': 'wrong'}):
            self.assertEqual(setup.home(), self.base)
            self.assertEqual(setup.username(), 'fixture-user')

    def test_existing_writable_keychain_is_refused(self):
        keychain = setup.paths()['keychain']
        keychain.touch()
        keychain.chmod(0o666)
        with self.assertRaisesRegex(setup.SetupError, 'owner-controlled'):
            setup.check_keychain(keychain)

    def test_plist_has_gui_interval_and_no_secret_fields(self):
        p = setup.paths()
        plist = plistlib.loads(setup.render_plist(p))
        self.assertEqual(plist['StartInterval'], 300)
        self.assertTrue(plist['RunAtLoad'])
        self.assertEqual(plist['LimitLoadToSessionType'], 'Aqua')
        self.assertEqual(plist['ProcessType'], 'Background')
        self.assertNotIn('EnvironmentVariables', plist)
        self.assertEqual(plist['ProgramArguments'],
                         [str(setup.root() / 'scripts/stage-a-agent.sh'), 'run'])
        self.assertTrue(plist['StandardOutPath'].startswith(str(p['logs'])))
        self.assertTrue(plist['StandardErrorPath'].startswith(str(p['logs'])))

    def test_install_keeps_all_secret_values_out_of_child_arguments(self):
        prompts = iter([str(self.p12), str(self.p8), 'ABCD123456',
                        '12345678-1234-1234-1234-123456789abc'])
        secrets = iter(['EXPORTPASS123', 'TOKENSECRET123'])
        with mock.patch('builtins.input', side_effect=lambda _: next(prompts)), \
             mock.patch.object(setup.getpass, 'getpass', side_effect=lambda _: next(secrets)):
            setup.install()
        calls = self.calls()
        argv = json.dumps(calls)
        self.assertNotIn('EXPORTPASS123', argv)
        self.assertNotIn('TOKENSECRET123', argv)
        self.assertNotIn(json.loads(self.state.read_text())['password'], argv)
        self.assertTrue(any(c[:2] == ['security', '-i'] for c in calls))
        self.assertTrue(any(c[:3] == ['xcrun', 'notarytool', 'store-credentials']
                            for c in calls))
        self.assertTrue(any(c[:3] == ['gh', 'auth', 'login'] for c in calls))
        self.assertEqual(setup.load_manifest(setup.paths())['steps'], [
            'keychain', 'password_item', 'search_list', 'identity', 'partition',
            'notary', 'gh_token', 'attestation', 'pin', 'plist'])
        p = setup.paths()
        self.assertEqual(p['keychain'].stat().st_mode & 0o777, 0o600)
        self.assertEqual(p['attest'].stat().st_mode & 0o777, 0o600)
        pin = p['state'] / 'release-scripts.pin'
        self.assertEqual(pin.stat().st_mode & 0o777, 0o600)
        old_inode = pin.stat().st_ino
        setup.pin()
        self.assertNotEqual(pin.stat().st_ino, old_inode)
        self.assertEqual(pin.stat().st_mode & 0o777, 0o600)

    def test_uninstall_reverses_install_without_touching_other_login_items(self):
        self.test_install_keeps_all_secret_values_out_of_child_arguments()
        with mock.patch.object(setup, 'run', return_value=b''), \
             mock.patch.object(setup, 'unlock'):
            setup.enable()
        before = len(self.calls())
        setup.uninstall()
        calls = self.calls()[before:]
        expected = [
            ['launchctl', 'bootout'], ['gh', 'auth', 'logout'],
            ['security', 'list-keychains'], ['security', 'list-keychains'],
            ['security', 'delete-generic-password'],
            ['security', 'delete-keychain'],
        ]
        selected = []
        for call in calls:
            prefix = call[:3] if call[:2] == ['gh', 'auth'] else call[:2]
            if prefix in expected:
                selected.append(prefix)
        self.assertEqual(selected, expected)
        self.assertFalse((setup.paths()['state'] / 'enabled').exists())
        self.assertFalse(setup.paths()['plist'].exists())
        self.assertFalse(setup.paths()['attest'].exists())
        self.assertFalse(setup.paths()['keychain'].exists())
        self.assertTrue(setup.paths()['logs'].is_dir())

    def test_uninstall_preserves_preexisting_signing_keychain_and_gh_login(self):
        p = setup.paths()
        p['keychain'].touch(mode=0o644)
        p['keychain'].chmod(0o644)
        self.state.write_text(json.dumps({'identity': True, 'notary': True,
                                          'gh': True,
                                          'search': [str(p['login']), str(p['keychain'])]}))
        with mock.patch.object(setup.getpass, 'getpass', return_value='EXISTINGPW123'):
            setup.install()
        before = len(self.calls())
        setup.uninstall()
        calls = self.calls()[before:]
        self.assertTrue(p['keychain'].exists())
        self.assertEqual(p['keychain'].stat().st_mode & 0o777, 0o644)
        self.assertFalse(any(c[:2] == ['security', 'delete-keychain'] for c in calls))
        self.assertFalse(any(c[:3] == ['gh', 'auth', 'logout'] for c in calls))
        self.assertEqual(json.loads(self.state.read_text())['gh'], True)
        self.assertEqual(json.loads(self.state.read_text())['search'],
                         [str(p['login']), str(p['keychain'])])

    def test_install_ignores_shell_only_github_token(self):
        with mock.patch.dict(os.environ, {'GH_TOKEN': 'SHELL_ONLY_TOKEN',
                                          'GITHUB_TOKEN': 'SHELL_ONLY_TOKEN'}):
            self.test_install_keeps_all_secret_values_out_of_child_arguments()
        self.assertIn('gh_token', setup.load_manifest(setup.paths())['steps'])
        self.assertTrue(any(c[:3] == ['gh', 'auth', 'login'] for c in self.calls()))

    def test_uninstall_preserves_later_github_account_and_keychain(self):
        self.test_install_keeps_all_secret_values_out_of_child_arguments()
        p = setup.paths()
        other_keychain = str(self.base / 'Library/Keychains/other.keychain-db')
        state = json.loads(self.state.read_text())
        state['gh_accounts']['later-user'] = 'LATER_TOKEN'
        state['active'] = 'later-user'
        state['search'].append(other_keychain)
        self.state.write_text(json.dumps(state))
        before = len(self.calls())
        setup.uninstall()
        calls = self.calls()[before:]
        self.assertIn(['gh', 'auth', 'logout', '--hostname', 'github.com',
                       '--user', 'stage-a-user'], calls)
        state = json.loads(self.state.read_text())
        self.assertEqual(state['gh_accounts'], {'later-user': 'LATER_TOKEN'})
        self.assertEqual(state['search'], [str(p['login']), other_keychain])

    def test_uninstall_refuses_replaced_github_credential(self):
        self.test_install_keeps_all_secret_values_out_of_child_arguments()
        state = json.loads(self.state.read_text())
        state['gh_accounts']['stage-a-user'] = 'REPLACED_TOKEN'
        self.state.write_text(json.dumps(state))
        with self.assertRaisesRegex(setup.SetupError, 'credential changed'):
            setup.uninstall()
        self.assertEqual(json.loads(self.state.read_text())['gh_accounts'],
                         {'stage-a-user': 'REPLACED_TOKEN'})
        self.assertFalse(any(c[:3] == ['gh', 'auth', 'logout'] for c in self.calls()))


if __name__ == '__main__':
    unittest.main()
