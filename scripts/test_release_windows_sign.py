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
ENDPOINT = 'https://eus.codesigning.azure.net'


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


CERT_TEXT = """subject=C=US, O=Example Org, CN=AceTeam
issuer=CN=Example CA

Certificate:
    Data:
        Version: 3 (0x2)
        Issuer: CN=Example CA
        Subject: C=US, O=Example Org, CN=AceTeam
        X509v3 extensions:
            X509v3 Extended Key Usage:
                Code Signing, 1.3.6.1.4.1.311.97.29725282.143281162.512505229.659973010
            X509v3 Subject Key Identifier:
                AA:BB
subject=CN=Example CA
issuer=CN=Example Root

Certificate:
    Data:
        Subject: CN=Example CA
        X509v3 extensions:
            X509v3 Basic Constraints: critical
                CA:TRUE
"""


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
                         ('eus.codesigning.azure.net', 'acct-1', 'profile_2'))

    def test_endpoint_shape_is_refused(self):
        for endpoint in ('', 'http://eus.codesigning.azure.net', 'https://codesigning.azure.net',
                         'https://eus.codesigning.azure.net:8443', 'https://eus.codesigning.azure.net/x',
                         'https://eus.codesigning.azure.net?q=1', 'https://eus.codesigning.azure.net#f',
                         'https://user@eus.codesigning.azure.net', 'https://u:p@eus.codesigning.azure.net',
                         'https://eus.codesigning.azure.net.example.com',
                         'https://evilcodesigning.azure.net', 'https://eus.codesigning.azure.net:99999',
                         'https://-.codesigning.azure.net', 'eus.codesigning.azure.net', 'ftp://x',
                         'https://eus.codesigning.azure.net\\@evil.example', 'x' * 300):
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

    def test_child_environment_drops_credentials(self):
        env = windows._child_environment({'PATH': '/bin', 'AZURE_CLIENT_SECRET': 'x', 'AZURE_X': 'y',
                                          'CITADEL_AZURE_SIGNING_ENV': '/p', 'CITADEL_SIGNING_ACCESS_TOKEN': 'old',
                                          'CITADEL_JSIGN_JAR': '/j'}, token='new')
        self.assertEqual(env, {'PATH': '/bin', 'CITADEL_JSIGN_JAR': '/j', windows.TOKEN_ENV: 'new'})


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
        found = {'java': '/usr/bin/java', 'osslsigncode': '/usr/bin/osslsigncode', 'openssl': '/usr/bin/openssl'}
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


class CertificateTextTests(unittest.TestCase):
    def test_leaf_is_selected(self):
        self.assertEqual(windows.signer_from_certificates(CERT_TEXT), 'C=US, O=Example Org, CN=AceTeam')

    def test_exact_cn_and_single_leaf_are_enforced(self):
        def swap(old, new):
            return CERT_TEXT.replace(old, new)
        cases = {
            'substring': swap('Subject: C=US, O=Example Org, CN=AceTeam', 'Subject: C=US, CN=AceTeamX'),
            'prefix': swap('Subject: C=US, O=Example Org, CN=AceTeam', 'Subject: C=US, CN=NotAceTeam'),
            'cn in organization': swap('Subject: C=US, O=Example Org, CN=AceTeam',
                                       'Subject: C=US, O=CN=AceTeam, CN=Other'),
            'two cn': swap('Subject: C=US, O=Example Org, CN=AceTeam', 'Subject: CN=AceTeam, CN=Other'),
            'other profile': swap('311.97.29725282', '311.97.99999999'),
            'no code signing': swap('Code Signing, ', ''),
            'no eku': swap('X509v3 Extended Key Usage:', 'X509v3 Key Usage:'),
            'no certificates': 'subject=x\n',
            'two profile leaves': CERT_TEXT + CERT_TEXT,
        }
        for name, text in cases.items():
            with self.subTest(case=name), self.assertRaises(windows.Refused):
                windows.signer_from_certificates(text)
        spaced = CERT_TEXT.replace('CN=AceTeam\n        X509v3', 'CN = AceTeam\n        X509v3')
        self.assertIn('CN = AceTeam', windows.signer_from_certificates(spaced))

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
            self.assertIn('CN=AceTeam', windows.signer_from_certificates(text).replace(' ', ''))


class TimestampAndRepackTests(unittest.TestCase):
    def test_timestamp_attribute_detection(self):
        self.assertFalse(windows.has_timestamp(b'\x30\x82' + bytes(200)))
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
