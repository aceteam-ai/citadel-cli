"""Offline proofs for the Windows Authenticode signing helper.

No credential, network, Java runtime or signing service is used. Real OpenSSL is
used only where present, to prove the certificate-text parser against its
actual output format.
"""

import contextlib
import hashlib
import importlib.util
import io
import os
import pathlib
import shutil
import stat
import struct
import subprocess
import tempfile
import unittest
import zipfile
from unittest import mock

spec = importlib.util.spec_from_file_location(
    'windows_sign', pathlib.Path(__file__).with_name('windows_sign.py')
)
windows = importlib.util.module_from_spec(spec)
spec.loader.exec_module(windows)

SENTINEL_SECRET = 'SENTINEL-client-secret~value.1234'
SENTINEL_TOKEN = 'eyJSENTINELtoken.' + 'A' * 40
ENDPOINT = 'https://region.codesigning.azure.net'


def pe(payload=b'', signed=False, bits64=True):
    """A minimal synthetic PE. Signed ones carry a certificate table at EOF."""
    optional_size = 240 if bits64 else 224
    optional = bytearray(optional_size)
    struct.pack_into('<H', optional, 0, 0x20b if bits64 else 0x10b)
    struct.pack_into('<I', optional, 108 if bits64 else 92, 16)
    dos = bytearray(64)
    dos[0:2] = b'MZ'
    struct.pack_into('<I', dos, 0x3c, 64)
    coff = b'PE\0\0' + struct.pack('<HHIIIHH', 0x8664, 0, 0, 0, 0, optional_size, 0x22)
    body = bytearray(payload)
    while len(body) % 8:
        body.append(0)
    offset = len(dos) + len(coff) + optional_size + len(body)
    if signed:
        certificate = struct.pack('<IHH', 24, 0x200, 2) + b'\x30\x82' + bytes(14)
        directories = 112 if bits64 else 96
        struct.pack_into('<2I', optional, directories + 32, offset, len(certificate))
        return bytes(dos) + coff + bytes(optional) + bytes(body) + certificate
    return bytes(dos) + coff + bytes(optional) + bytes(body)


def unsigned_members(seed=''):
    return {m: pe(f'{seed}{m}'.encode()) for m in windows.ZIP_MEMBERS}


def signed_members(seed=''):
    return {m: pe(f'{seed}{m}'.encode(), signed=True) for m in windows.ZIP_MEMBERS}


def windows_zip(members):
    output = io.BytesIO()
    with zipfile.ZipFile(output, 'w', compression=zipfile.ZIP_DEFLATED) as archive:
        for name, data in members.items():
            archive.writestr(name, data)
    return output.getvalue()


TESTDATA = pathlib.Path(__file__).with_name('testdata')
# Real tool output from a live, timestamped signing run. Public certificate data
# only; local file paths in the verify output were replaced by a placeholder.
REAL_VERIFY = (TESTDATA / 'windows-osslsigncode-verify.txt').read_text()
REAL_PKCS7 = (TESTDATA / 'windows-openssl-pkcs7.txt').read_text()
REAL_SIGNATURE = (TESTDATA / 'windows-signature.der').read_bytes()


class CredentialFile:
    def __init__(self, test, text, mode=0o600, base=None):
        directory = tempfile.mkdtemp(prefix='cred-proof-', dir=base)
        test.addCleanup(shutil.rmtree, directory, True)
        self.path = os.path.join(directory, 'signing.env')
        with open(self.path, 'w') as handle:
            handle.write(text)
        os.chmod(self.path, mode)
        self.environ = {windows.CREDENTIAL_ENV: self.path}


GOOD = ('AZURE_TENANT_ID=11111111-2222-3333-4444-555555555555\n'
        'AZURE_CLIENT_ID=66666666-7777-8888-9999-000000000000\n'
        f'AZURE_CLIENT_SECRET={SENTINEL_SECRET}\n'
        'AZURE_CLIENT_SECRET_EXPIRES=2027-06-01\n')
TODAY = __import__('datetime').date(2026, 12, 8)


class OptionTests(unittest.TestCase):
    def test_valid_options(self):
        options = windows.valid_options(ENDPOINT + '/', 'acct-1', 'profile_2')
        self.assertEqual((options.host, options.account, options.profile),
                         ('region.codesigning.azure.net', 'acct-1', 'profile_2'))

    def test_endpoint_shape_is_refused(self):
        for endpoint in ('', 'http://region.codesigning.azure.net', 'https://codesigning.azure.net',
                         'https://region.codesigning.azure.net:8443', 'https://region.codesigning.azure.net/x',
                         'https://region.codesigning.azure.net?q=1', 'https://region.codesigning.azure.net#f',
                         'https://user@region.codesigning.azure.net', 'https://u:p@region.codesigning.azure.net',
                         'https://region.codesigning.azure.net.example.com',
                         'https://evilcodesigning.azure.net', 'https://region.codesigning.azure.net:99999',
                         'https://-.codesigning.azure.net', 'region.codesigning.azure.net', 'ftp://x',
                         'https://region.codesigning.azure.net\\@evil.example', 'x' * 300):
            with self.subTest(endpoint=endpoint), self.assertRaises(windows.Refused):
                windows.valid_options(endpoint, 'acct', 'prof')

    def test_names_are_simple(self):
        for bad in ('', '-a', 'a b', 'a/b', 'a;b', 'a' * 64, 'a\n'):
            with self.subTest(name=bad):
                with self.assertRaises(windows.Refused):
                    windows.valid_options(ENDPOINT, bad, 'ok')
                with self.assertRaises(windows.Refused):
                    windows.valid_options(ENDPOINT, 'ok', bad)


class CredentialTests(unittest.TestCase):
    def load(self, text=GOOD, mode=0o600, **kw):
        cred = CredentialFile(self, text, mode)
        return windows.load_credentials(cred.environ, today=TODAY, **kw)

    def test_valid_file_parses_without_a_shell(self):
        credentials, warnings = self.load()
        self.assertEqual(credentials.secret, SENTINEL_SECRET)
        self.assertEqual(warnings, [])
        self.assertNotIn(SENTINEL_SECRET, repr(credentials) + str(credentials))
        # Shell syntax is data, not code: this value is refused by shape, never run.
        marker = pathlib.Path(tempfile.gettempdir()) / 'cred-proof-must-not-exist'
        marker.unlink(missing_ok=True)
        text = GOOD.replace(SENTINEL_SECRET, f'$(touch {marker})')
        with self.assertRaises(windows.Refused):
            self.load(text)
        self.assertFalse(marker.exists())

    def test_comments_export_and_quotes(self):
        text = '# comment\n\nexport AZURE_TENANT_ID="tenant.example"\nAZURE_CLIENT_ID=\'abc-1\'\n' \
               'AZURE_CLIENT_SECRET=s3cret~x\nOTHER=ignored value\n'
        credentials, warnings = self.load(text)
        self.assertEqual((credentials.tenant, credentials.client, credentials.secret),
                         ('tenant.example', 'abc-1', 's3cret~x'))
        self.assertTrue(any('not set' in w for w in warnings))

    def test_environment_and_file_refusals(self):
        with self.assertRaisesRegex(windows.Refused, 'is not set'):
            windows.load_credentials({}, today=TODAY)
        with self.assertRaisesRegex(windows.Refused, 'missing or unreadable'):
            windows.load_credentials({windows.CREDENTIAL_ENV: '/nonexistent/credential'}, today=TODAY)
        for mode in (0o640, 0o604, 0o660, 0o644, 0o666):
            with self.subTest(mode=oct(mode)), self.assertRaisesRegex(windows.Refused, 'group or other'):
                self.load(mode=mode)
        cred = CredentialFile(self, GOOD)
        with mock.patch.object(windows.os, 'getuid', return_value=os.getuid() + 1):
            with self.assertRaisesRegex(windows.Refused, 'owned by the current user'):
                windows.load_credentials(cred.environ, today=TODAY)
        link = cred.path + '.link'
        os.symlink(cred.path, link)
        with self.assertRaisesRegex(windows.Refused, 'missing or unreadable'):
            windows.load_credentials({windows.CREDENTIAL_ENV: link}, today=TODAY)
        directory = os.path.dirname(cred.path)
        with self.assertRaises(windows.Refused):
            windows.load_credentials({windows.CREDENTIAL_ENV: directory}, today=TODAY)

    def test_required_variables_and_shapes(self):
        for name in ('AZURE_TENANT_ID', 'AZURE_CLIENT_ID', 'AZURE_CLIENT_SECRET'):
            lines = [line for line in GOOD.splitlines() if not line.startswith(name)]
            with self.subTest(missing=name), self.assertRaisesRegex(windows.Refused, 'required variable'):
                self.load('\n'.join(lines))
            with self.subTest(empty=name), self.assertRaisesRegex(windows.Refused, 'required variable'):
                self.load('\n'.join(lines) + f'\n{name}=\n')
        for text in (GOOD + 'AZURE_CLIENT_ID=other\n', GOOD + 'not a pair\n',
                     GOOD.replace('AZURE_TENANT_ID=1', 'AZURE_TENANT_ID=/1'),
                     GOOD.replace(SENTINEL_SECRET, 'has space')):
            with self.subTest(text=text[-30:]), self.assertRaises(windows.Refused):
                self.load(text)

    def test_expiry_policy(self):
        def expires(value):
            return GOOD.replace('2027-06-01', value)
        with self.assertRaisesRegex(windows.Refused, 'expired'):
            self.load(expires('2026-12-07'))
        for value, days in (('2026-12-08', 0), ('2027-01-07', 30)):
            _, warnings = self.load(expires(value))
            self.assertEqual(len(warnings), 1)
            self.assertIn(f'{days} day', warnings[0])
        _, warnings = self.load(expires('2027-01-08'))
        self.assertEqual(warnings, [])
        _, warnings = self.load(GOOD.replace('AZURE_CLIENT_SECRET_EXPIRES=2027-06-01\n', ''))
        self.assertTrue(any('not set' in w for w in warnings))
        for bad in ('tomorrow', '2027-13-01', '20270601', '2027-6-1'):
            with self.subTest(bad=bad), self.assertRaisesRegex(windows.Refused, 'expiry'):
                self.load(expires(bad))

    def test_refusals_never_contain_the_secret(self):
        for kwargs in ({'text': GOOD.replace('2027-06-01', '2020-01-01')}, {'mode': 0o644},
                       {'text': GOOD + 'AZURE_CLIENT_ID=x\n'}):
            with self.assertRaises(windows.Refused) as caught:
                self.load(**kwargs)
            self.assertNotIn(SENTINEL_SECRET, str(caught.exception))


class TokenTests(unittest.TestCase):
    credentials = windows.Credentials('tenant-1', 'client-1', SENTINEL_SECRET)

    def test_client_credentials_request(self):
        seen = {}

        def transport(url, body):
            seen['url'], seen['body'] = url, body
            return 200, ('{"token_type":"Bearer","access_token":"%s"}' % SENTINEL_TOKEN).encode()
        self.assertEqual(windows.request_token(self.credentials, transport), SENTINEL_TOKEN)
        self.assertEqual(seen['url'], 'https://login.microsoftonline.com/tenant-1/oauth2/v2.0/token')
        form = dict(item.split('=') for item in seen['body'].decode().split('&'))
        self.assertEqual(form['grant_type'], 'client_credentials')
        self.assertEqual(form['client_id'], 'client-1')
        self.assertIn('codesigning.azure.net', form['scope'])
        self.assertIn('.default', form['scope'].replace('%2F', '/').replace('%3A', ':'))

    def test_failures_are_fixed_and_leak_nothing(self):
        def boom(url, body):
            raise OSError(body.decode())

        def server_error(url, body):
            return 401, ('{"error":"%s %s"}' % (SENTINEL_SECRET, 'tenant-1')).encode()
        bodies = (b'not json', b'[]', b'{"token_type":"Basic","access_token":"%s"}' % SENTINEL_TOKEN.encode(),
                  b'{"token_type":"Bearer","access_token":"short"}',
                  b'{"token_type":"Bearer","access_token":"bad token with spaces ....."}',
                  b'{"token_type":"Bearer"}', b'x' * 70000)
        transports = [boom, server_error] + [
            (lambda url, body, data=data: (200, data)) for data in bodies]
        for transport in transports:
            with self.assertRaisesRegex(windows.Refused, 'token request failed') as caught:
                windows.request_token(self.credentials, transport)
            self.assertNotIn(SENTINEL_SECRET, str(caught.exception))
            self.assertIsNone(caught.exception.__cause__)

    def test_redirects_are_not_followed(self):
        handler = windows._NoRedirect()
        self.assertIsNone(handler.redirect_request(None, None, 302, 'Found', {}, 'https://evil.example'))

    def test_child_environment_is_an_allowlist(self):
        operator = {
            'PATH': '/bin', 'HOME': '/nonexistent-home', 'LANG': 'C', 'LC_ALL': 'C', 'LC_CTYPE': 'C',
            'TMPDIR': '/t', 'http_proxy': 'a', 'https_proxy': 'b', 'no_proxy': 'c',
            'HTTP_PROXY': 'a', 'HTTPS_PROXY': 'b', 'NO_PROXY': 'c',
            'AZURE_CLIENT_SECRET': 'x', 'AZURE_X': 'y', 'CITADEL_AZURE_SIGNING_ENV': '/p',
            'CITADEL_SIGNING_ACCESS_TOKEN': 'old', 'CITADEL_JSIGN_JAR': '/j',
            'JAVA_TOOL_OPTIONS': '-javaagent:x', '_JAVA_OPTIONS': 'x', 'JDK_JAVA_OPTIONS': 'x',
            'GH_TOKEN': 'g', 'GITHUB_TOKEN': 'g', 'SSH_AUTH_SOCK': '/s', 'LD_PRELOAD': '/x', 'CLASSPATH': '/c',
        }
        kept = {k for k in operator if k in windows.ENV_ALLOWED or k.startswith('LC_')}
        self.assertEqual(set(windows._child_environment(operator)), kept)
        self.assertEqual(set(windows._child_environment(operator, token='new')), kept | {windows.TOKEN_ENV})
        self.assertEqual(windows._child_environment(operator, token='new')[windows.TOKEN_ENV], 'new')
        for name in ('JAVA_TOOL_OPTIONS', '_JAVA_OPTIONS', 'JDK_JAVA_OPTIONS', 'GH_TOKEN', 'GITHUB_TOKEN',
                     'LD_PRELOAD', 'CLASSPATH', 'AZURE_CLIENT_SECRET', 'CITADEL_SIGNING_ACCESS_TOKEN'):
            self.assertNotIn(name, windows._child_environment(operator))


class JarAndToolTests(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp(prefix='jar-proof-')
        self.addCleanup(shutil.rmtree, self.dir, True)

    def jar(self, data=b'synthetic jar'):
        path = os.path.join(self.dir, 'jsign.jar')
        with open(path, 'wb') as handle:
            handle.write(data)
        return path

    def test_pin_is_a_specific_release_with_a_install_hint(self):
        self.assertRegex(windows.JSIGN_SHA256, '^[0-9a-f]{64}$')
        self.assertIn(f'/jsign/{windows.JSIGN_VERSION}/jsign-{windows.JSIGN_VERSION}.jar', windows.JSIGN_URL)
        with self.assertRaises(windows.Refused) as caught:
            windows.read_pinned_jar({})
        self.assertIn(windows.JSIGN_URL, str(caught.exception))
        self.assertIn(windows.JAR_ENV, str(caught.exception))

    def test_jar_must_match_the_pin_exactly(self):
        path = self.jar()
        with mock.patch.object(windows, 'JSIGN_SHA256', hashlib.sha256(b'synthetic jar').hexdigest()):
            self.assertEqual(windows.read_pinned_jar({windows.JAR_ENV: path}), b'synthetic jar')
        with self.assertRaisesRegex(windows.Refused, 'pinned release'):
            windows.read_pinned_jar({windows.JAR_ENV: path})
        with mock.patch.object(windows, 'JSIGN_SHA256', hashlib.sha256(b'synthetic jar').hexdigest()):
            for value in ('relative.jar', os.path.join(self.dir, 'missing.jar'), self.dir, ''):
                with self.subTest(value=value), self.assertRaises(windows.Refused):
                    windows.read_pinned_jar({windows.JAR_ENV: value})
            link = os.path.join(self.dir, 'link.jar')
            os.symlink(path, link)
            with self.assertRaises(windows.Refused):
                windows.read_pinned_jar({windows.JAR_ENV: link})

    def test_tools_fail_closed_with_a_hint(self):
        found = {'java': '/usr/bin/java', 'osslsigncode': '/usr/bin/osslsigncode',
                 'openssl': '/usr/bin/openssl', 'makensis': '/usr/bin/makensis', '7z': '/usr/bin/7z'}
        self.assertEqual(windows.resolve_tools(lambda name: found[name]), found)
        for missing in found:
            with self.subTest(missing=missing), self.assertRaisesRegex(windows.Refused, f'{missing} was not found'):
                windows.resolve_tools(lambda name: None if name == missing else found[name])
        with self.assertRaises(windows.Refused):
            windows.resolve_tools(lambda name: name)

    def test_trust_roots_are_required(self):
        with self.assertRaisesRegex(windows.Refused, windows.TRUST_ENV):
            windows.trust_file({})
        path = os.path.join(self.dir, 'roots.pem')
        with self.assertRaises(windows.Refused):
            windows.trust_file({windows.TRUST_ENV: path})
        pathlib.Path(path).write_text('x')
        self.assertEqual(windows.trust_file({windows.TRUST_ENV: path}), path)


class PETests(unittest.TestCase):
    def table(self, data):
        return windows.pe_certificate_table(io.BytesIO(data), len(data))

    def test_unsigned_and_signed(self):
        for bits64 in (True, False):
            self.assertIsNone(self.table(pe(b'x' * 40, bits64=bits64)))
            signed = pe(b'x' * 40, signed=True, bits64=bits64)
            offset, length = self.table(signed)
            self.assertEqual(offset + length, len(signed))

    def test_malformed_files_are_refused(self):
        good = pe(b'payload', signed=True)
        mutated = []
        for index, value in ((0, b'ZM'), (64, b'XX')):
            data = bytearray(good)
            data[index:index + len(value)] = value
            mutated.append(bytes(data))
        data = bytearray(good)
        struct.pack_into('<2I', data, 64 + 24 + 112 + 32, len(good) - 4, 24)  # extent past the file
        mutated.append(bytes(data))
        data = bytearray(good)
        struct.pack_into('<I', data, 64 + 24 + 108, 99)  # directory count
        mutated.append(bytes(data))
        data = bytearray(good)
        struct.pack_into('<H', data, 64 + 24, 0x1234)  # optional-header magic
        mutated.append(bytes(data))
        data = bytearray(good)
        struct.pack_into('<H', data, len(good) - 24 + 6, 0x999)  # certificate type
        mutated.append(bytes(data))
        mutated += [good[:70], b'MZ' + bytes(10), b'']
        for value in mutated:
            with self.subTest(size=len(value)), self.assertRaises(windows.Refused):
                self.table(value)


def both(old, new):
    """Apply one edit to the real verify output and the real certificate text."""
    return REAL_VERIFY.replace(old, new), REAL_PKCS7.replace(old, new)


class VerifyOutputTests(unittest.TestCase):
    def test_real_success_output_is_accepted(self):
        signer = windows.check_verify_output(REAL_VERIFY)
        self.assertEqual(signer['serial'], '33000EAD30CF6262C338E9EE440000000EAD30')
        self.assertIn(('CN', 'AceTeam'), signer['subject'])
        self.assertEqual(signer['issuer'][-1], ('CN', 'Microsoft ID Verified CS AOC CA 04'))

    def test_failed_or_missing_lines_refuse(self):
        v = REAL_VERIFY
        timestamp_ok = 'Timestamp Server Signature verification: ok'
        self.assertIn(timestamp_ok, v)
        cases = {
            'timestamp failed': v.replace(timestamp_ok, 'Timestamp Server Signature verification: failed'),
            'timestamp line missing': v.replace(timestamp_ok + '\n', ''),
            'timestamp unavailable': v.replace(timestamp_ok, 'Timestamp is not available'),
            'signature failed': v.replace('\nSignature verification: ok', '\nSignature verification: failed'),
            'signature line missing': v.replace('\nSignature verification: ok\n', '\n'),
            'succeeded missing': v.replace('\nSucceeded', ''),
            'not whole line': v.replace(timestamp_ok, 'x ' + timestamp_ok),
            'trailing text': v.replace('\nSucceeded', '\nSucceeded, with warnings'),
            'crl failed': v.replace('Signature CRL verification: ok', 'Signature CRL verification: failed'),
            'two signatures': v.replace('Number of verified signatures: 1', 'Number of verified signatures: 2'),
            'repeated success line': v + '\nSignature verification: ok\n',
            'second signer block': v + "\nSigner's certificate:\n",
            'no signer block': v.replace("Signer's certificate:", 'Signer certificate:'),
            'empty': '',
        }
        for name, text in cases.items():
            self.assertNotEqual(text, v, name)
            with self.subTest(case=name), self.assertRaises(windows.Refused):
                windows.check_verify_output(text)

    def test_timestamp_failure_cannot_hide_behind_a_later_success(self):
        # osslsigncode 2.8 can print a failed timestamp check, then report success.
        text = REAL_VERIFY.replace('Timestamp Server Signature verification: ok',
                                   'Timestamp Server Signature verification: failed')
        self.assertIn('\nSignature verification: ok\n', text)
        self.assertTrue(text.rstrip().endswith('Succeeded'))
        with self.assertRaisesRegex(windows.Refused, 'verification failed'):
            windows.check_verify_output(text)

    def test_trailing_whitespace_on_a_success_line_is_tolerated(self):
        windows.check_verify_output(REAL_VERIFY.replace('\nSucceeded', '\nSucceeded \r'))


class CertificateTextTests(unittest.TestCase):
    def signer(self, verify=REAL_VERIFY):
        return windows.check_verify_output(verify)

    def test_real_certificate_text_selects_the_verified_signer(self):
        self.assertEqual(windows.signer_from_certificates(REAL_PKCS7, self.signer()),
                         'C=CA, ST=Ontario, L=Hamilton, O=AceTeam, CN=AceTeam')

    def test_only_the_verified_signer_may_satisfy_the_rules(self):
        # The bag also holds the issuing CAs. If the verified signer is one of
        # them, the AceTeam leaf attached beside it must not stand in.
        leaf_signer = (
            'Signer #0:\n\t\tSubject: /C=CA/ST=Ontario/L=Hamilton/O=AceTeam/CN=AceTeam\n'
            '\t\tIssuer : /C=US/O=Microsoft Corporation/CN=Microsoft ID Verified CS AOC CA 04\n'
            '\t\tSerial : 33000EAD30CF6262C338E9EE440000000EAD30')
        self.assertIn(leaf_signer, REAL_VERIFY)
        intermediate = REAL_VERIFY.replace(
            leaf_signer,
            'Signer #0:\n\t\tSubject: /C=US/O=Microsoft Corporation/CN=Microsoft ID Verified CS AOC CA 04\n'
            '\t\tIssuer : /C=US/O=Microsoft Corporation/CN=Microsoft ID Verified Code Signing PCA 2021\n'
            '\t\tSerial : 330000001631928D9202657B9A000000000016', 1)
        with self.assertRaisesRegex(windows.Refused, 'profile key usage|expected signer'):
            windows.signer_from_certificates(REAL_PKCS7, self.signer(intermediate))
        # A different certificate entirely, with an AceTeam certificate still in the bag.
        other = REAL_VERIFY.replace('Serial : 33000EAD30CF6262C338E9EE440000000EAD30',
                                    'Serial : 33000EAD30CF6262C338E9EE440000000EAD31', 1)
        self.assertNotEqual(other, REAL_VERIFY)
        with self.assertRaisesRegex(windows.Refused, 'not exactly one'):
            windows.signer_from_certificates(REAL_PKCS7, self.signer(other))
        wrong_issuer = REAL_VERIFY.replace(
            'CN=Microsoft ID Verified CS AOC CA 04\n\t\tSerial : 33000EAD',
            'CN=Someone Else\n\t\tSerial : 33000EAD', 1)
        self.assertNotEqual(wrong_issuer, REAL_VERIFY)
        with self.assertRaisesRegex(windows.Refused, 'not exactly one'):
            windows.signer_from_certificates(REAL_PKCS7, self.signer(wrong_issuer))
        # An extra attached certificate that claims the AceTeam name does not
        # change the answer while the verified signer is someone else.
        first = REAL_PKCS7.index('Certificate:')
        second = REAL_PKCS7.index('Certificate:', first + 1)
        leaf = REAL_PKCS7[first:second]
        decoy = leaf.replace('0e:ad:30:cf', '0e:ad:30:ce', 1)
        self.assertNotEqual(decoy, leaf)
        with self.assertRaisesRegex(windows.Refused, 'not exactly one'):
            windows.signer_from_certificates(REAL_PKCS7 + decoy, self.signer(other))
        # The same certificate attached twice is ambiguous.
        with self.assertRaisesRegex(windows.Refused, 'not exactly one'):
            windows.signer_from_certificates(REAL_PKCS7 + leaf, self.signer())

    def test_subject_must_agree_between_tools(self):
        verify = REAL_VERIFY.replace('/O=AceTeam/CN=AceTeam', '/O=Other/CN=AceTeam', 1)
        self.assertNotEqual(verify, REAL_VERIFY)
        with self.assertRaisesRegex(windows.Refused, 'differs between tools'):
            windows.signer_from_certificates(REAL_PKCS7, self.signer(verify))

    def test_name_and_key_usage_rules(self):
        profile = windows.PROFILE_EKU
        cases = {
            'substring cn': both('CN=AceTeam', 'CN=AceTeamX'),
            'prefix cn': both('CN=AceTeam', 'CN=NotAceTeam'),
            'two cn': (REAL_VERIFY.replace('/CN=AceTeam', '/CN=Other/CN=AceTeam', 1),
                       REAL_PKCS7.replace('CN=AceTeam', 'CN=Other, CN=AceTeam', 1)),
            'profile oid changed': (REAL_VERIFY, REAL_PKCS7.replace('311.97.29725282', '311.97.99999999')),
            'no profile oid': (REAL_VERIFY, REAL_PKCS7.replace(', ' + profile, '')),
            'no code signing': (REAL_VERIFY, REAL_PKCS7.replace('Code Signing, ', '')),
            'no eku extension': (REAL_VERIFY, REAL_PKCS7.replace('X509v3 Extended Key Usage:', 'X509v3 Key Usage:')),
        }
        for name, (verify, pkcs7) in cases.items():
            self.assertTrue(verify != REAL_VERIFY or pkcs7 != REAL_PKCS7, name)
            with self.subTest(case=name), self.assertRaises(windows.Refused):
                windows.signer_from_certificates(pkcs7, self.signer(verify))

    def test_serial_forms_and_empty_input(self):
        self.assertEqual(windows._serial('00:AB:cd'), 'ABCD')
        self.assertEqual(windows._serial('0001'), '1')
        with self.assertRaises(windows.Refused):
            windows.signer_from_certificates('subject=x\n', self.signer())
        with self.assertRaises(windows.Refused):
            windows.signer_from_certificates(REAL_PKCS7, {'subject': [], 'issuer': [], 'serial': ''})

    @unittest.skipUnless(shutil.which('openssl'), 'openssl is not installed')
    def test_parser_matches_real_openssl_output(self):
        with tempfile.TemporaryDirectory(prefix='openssl-proof-') as root:
            root = pathlib.Path(root)
            (root / 'req.cnf').write_text(
                '[req]\ndistinguished_name=dn\nprompt=no\n[dn]\nO=Example\nCN=AceTeam\n[v3]\n'
                f'extendedKeyUsage=codeSigning,{windows.PROFILE_EKU}\n')
            def openssl(*args):
                return subprocess.run(['openssl', *args], check=True, cwd=root, capture_output=True, text=True)
            openssl('req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-keyout', 'k.pem', '-out', 'c.pem',
                    '-days', '3', '-config', 'req.cnf', '-extensions', 'v3')
            openssl('crl2pkcs7', '-nocrl', '-certfile', 'c.pem', '-outform', 'DER', '-out', 's.der')
            text = openssl('pkcs7', '-inform', 'DER', '-in', 's.der', '-print_certs', '-text', '-noout').stdout
            serial = openssl('x509', '-in', 'c.pem', '-noout', '-serial').stdout.strip().split('=')[1]
            signer = {'subject': [('O', 'Example'), ('CN', 'AceTeam')],
                      'issuer': [('O', 'Example'), ('CN', 'AceTeam')], 'serial': windows._serial(serial)}
            self.assertEqual(windows.signer_from_certificates(text, signer), 'O=Example, CN=AceTeam')


class TimestampAndRepackTests(unittest.TestCase):
    def test_timestamp_attribute_detection(self):
        self.assertFalse(windows.has_timestamp(b'\x30\x82' + bytes(200)))
        self.assertTrue(windows.has_timestamp(REAL_SIGNATURE))
        self.assertEqual(windows.TIMESTAMP_OIDS[0].hex(), '060a2b0601040182370303' + '01')
        for oid in windows.TIMESTAMP_OIDS:
            self.assertTrue(windows.has_timestamp(b'\x30' + oid + b'\x31'))
        # An unrelated Authenticode attribute is not a timestamp.
        self.assertFalse(windows.has_timestamp(bytes.fromhex('060a2b06010401823702010a')))

    def test_repack_is_deterministic_and_classic(self):
        with tempfile.TemporaryDirectory(prefix='repack-proof-') as root:
            root = pathlib.Path(root)
            folder = root / 'in'
            folder.mkdir()
            for name, data in signed_members().items():
                (folder / name).write_bytes(data)
            outputs = []
            for index in range(2):
                destination = root / f'out{index}.zip'
                windows.repack(destination, folder)
                outputs.append(destination.read_bytes())
            self.assertEqual(outputs[0], outputs[1])
            with zipfile.ZipFile(io.BytesIO(outputs[0])) as archive:
                self.assertEqual([i.filename for i in archive.infolist()], list(windows.ZIP_MEMBERS))
                for info in archive.infolist():
                    self.assertEqual(info.date_time, (1980, 1, 1, 0, 0, 0))
                    self.assertTrue(stat.S_ISREG(info.external_attr >> 16))
                    self.assertEqual(archive.read(info), signed_members()[info.filename])
            # The classic end-of-central-directory record: two entries, no comment.
            end = outputs[0].rindex(b'PK\x05\x06')
            self.assertEqual(struct.unpack_from('<HHHH', outputs[0], end + 4), (0, 0, 2, 2))
            self.assertEqual(len(outputs[0]) - end, 22)


if __name__ == '__main__':
    unittest.main()
