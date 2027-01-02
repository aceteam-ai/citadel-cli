"""Authenticode signing of the Windows assets in a verified CI draft.

Called only by the maintainer Windows-only stage, after the CI asset and receipt
checks. Credentials come from a private file the operator names; nothing here
reads a certificate private key (the signing service holds it). The client
secret and the access token are never placed on a command line, in a log, in an
exception, in a receipt or on disk. Every refusal is a fixed message.
"""

import datetime
import hashlib
import json
import os
import pathlib
import re
import shutil
import stat
import struct
import sys
import tempfile
import urllib.parse
import urllib.request
import zipfile

# jsign is resolved from an operator-supplied path and refused unless its bytes
# match this pin. The hash was computed from the Maven Central artifact below
# (its published SHA-1 matched). To move to another release, review that
# release, replace the version, URL and hash together, and update the test.
JSIGN_VERSION = '7.4'
JSIGN_URL = 'https://repo1.maven.org/maven2/net/jsign/jsign/7.4/jsign-7.4.jar'
JSIGN_SHA256 = '2abf2ade9ea322acc2d60c24794eadc465ff9380938fca4c932d09e0b25f1c28'
MAX_JAR = 16 << 20

TIMESTAMP_URL = 'http://timestamp.acs.microsoft.com'
SIGNER_CN = 'AceTeam'
# The certificate profile's enhanced key usage. Never pin a certificate
# thumbprint: these certificates live about three days and rotate.
PROFILE_EKU = '1.3.6.1.4.1.311.97.29725282.143281162.512505229.659973010'
CODE_SIGNING_EKUS = ('Code Signing', '1.3.6.1.5.5.7.3.3')

CREDENTIAL_ENV = 'CITADEL_AZURE_SIGNING_ENV'
JAR_ENV = 'CITADEL_JSIGN_JAR'
TRUST_ENV = 'CITADEL_AUTHENTICODE_CA_FILE'
TOKEN_ENV = 'CITADEL_SIGNING_ACCESS_TOKEN'
TOKEN_SCOPE = 'https://codesigning.azure.net/.default'
TOKEN_HOST = 'https://login.microsoftonline.com'
EXPIRY_WARNING_DAYS = 30

ZIP_MEMBERS = ('citadel.exe', 'citadel-start.exe')
DESKTOP_MEMBER = 'citadel-desktop.exe'
INSTALLER_CLI_MEMBER = 'citadel-new.exe'
MACHINE_AMD64 = 0x8664
MAX_PE = 512 << 20
MAX_SIGNATURE = 1 << 20

# DER encodings of the OBJECT IDENTIFIERs that mark a timestamp in an
# Authenticode signature: Microsoft's RFC 3161 attribute (1.3.6.1.4.1.311.3.3.1,
# which jsign writes and osslsigncode reads), a CMS RFC 3161 token attribute and
# the legacy counter-signature attribute. Presence only; osslsigncode verifies.
TIMESTAMP_OIDS = (
    bytes.fromhex('060a2b0601040182370303' + '01'),
    bytes.fromhex('060b2a864886f70d010910020e'),
    bytes.fromhex('06092a864886f70d010906'),
)


class Refused(Exception):
    """A fixed operator-facing refusal without command output."""


def require(condition, message):
    if not condition:
        raise Refused(message)


class Credentials:
    """Service principal values. The repr and str never show them."""

    __slots__ = ('tenant', 'client', 'secret')

    def __init__(self, tenant, client, secret):
        self.tenant, self.client, self.secret = tenant, client, secret

    def __repr__(self):
        return 'Credentials(<redacted>)'

    __str__ = __repr__


class Options:
    __slots__ = ('host', 'account', 'profile')

    def __init__(self, host, account, profile):
        self.host, self.account, self.profile = host, account, profile


def valid_options(endpoint, account, profile):
    """Validate the three required options. No defaults live in the repository."""
    require(isinstance(endpoint, str) and 0 < len(endpoint) <= 256, 'invalid signing endpoint')
    try:
        parts = urllib.parse.urlsplit(endpoint)
        port = parts.port
        user, password = parts.username, parts.password
    except ValueError:
        raise Refused('invalid signing endpoint') from None
    host = (parts.hostname or '').lower()
    require(
        parts.scheme == 'https' and port is None and user is None and password is None
        and parts.path in ('', '/') and not parts.query and not parts.fragment
        and re.fullmatch(r'[a-z0-9]([a-z0-9-]*[a-z0-9])?\.codesigning\.azure\.net', host),
        'signing endpoint must be an https codesigning.azure.net host without port or path',
    )
    for value in (account, profile):
        require(isinstance(value, str) and re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9_-]{0,62}', value),
                'invalid signing account or profile name')
    return Options(host, account, profile)


def _unique_pairs(text):
    values = {}
    for raw in text.splitlines():
        line = raw.strip()
        if not line or line.startswith('#'):
            continue
        if line.startswith('export '):
            line = line[7:].lstrip()
        key, separator, value = line.partition('=')
        key, value = key.strip(), value.strip()
        require(separator and re.fullmatch(r'[A-Z][A-Z0-9_]{0,63}', key),
                'credential file has an invalid line')
        if len(value) >= 2 and value[0] == value[-1] and value[0] in '"\'':
            value = value[1:-1]
        require(key not in values, 'credential file repeats a variable')
        values[key] = value
    return values


def load_credentials(environ, today=None):
    """Read the operator's private credential file. Returns (credentials, warnings)."""
    path = environ.get(CREDENTIAL_ENV, '')
    require(path, f'{CREDENTIAL_ENV} is not set; point it at the private credential file')
    try:
        descriptor = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | getattr(os, 'O_CLOEXEC', 0))
    except OSError:
        raise Refused('credential file is missing or unreadable') from None
    try:
        info = os.fstat(descriptor)
        require(stat.S_ISREG(info.st_mode) and info.st_uid == os.getuid(),
                'credential file must be a regular file owned by the current user')
        require(info.st_mode & 0o077 == 0, 'credential file must not be readable by group or other')
        require(0 < info.st_size <= 16384, 'credential file size is invalid')
        with os.fdopen(descriptor, 'rb', closefd=False) as source:
            raw = source.read(16385)
    finally:
        os.close(descriptor)
    try:
        values = _unique_pairs(raw.decode('utf-8'))
    except UnicodeError:
        raise Refused('credential file is not text') from None
    tenant = values.get('AZURE_TENANT_ID', '')
    client = values.get('AZURE_CLIENT_ID', '')
    secret = values.get('AZURE_CLIENT_SECRET', '')
    require(tenant and client and secret, 'credential file lacks a required variable')
    require(re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9.-]{0,127}', tenant), 'invalid tenant identifier')
    require(re.fullmatch(r'[A-Za-z0-9-]{1,64}', client), 'invalid client identifier')
    require(re.fullmatch(r'[\x21-\x7e]{1,512}', secret), 'invalid client secret shape')
    warnings = []
    expires = values.get('AZURE_CLIENT_SECRET_EXPIRES', '')
    if not expires:
        warnings.append('warning: AZURE_CLIENT_SECRET_EXPIRES is not set; '
                        'secret expiry cannot be checked')
    else:
        require(re.fullmatch(r'[0-9]{4}-[0-9]{2}-[0-9]{2}', expires), 'invalid secret expiry date')
        try:
            expiry = datetime.date.fromisoformat(expires)
        except ValueError:
            raise Refused('invalid secret expiry date') from None
        today = today or datetime.datetime.now(datetime.timezone.utc).date()
        days = (expiry - today).days
        require(days >= 0, 'client secret has expired; rotate it')
        if days <= EXPIRY_WARNING_DAYS:
            warnings.append(f'warning: client secret expires in {days} day(s); rotate it soon')
    return Credentials(tenant, client, secret), warnings


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


def _https_post(url, body):
    opener = urllib.request.build_opener(_NoRedirect)
    request = urllib.request.Request(
        url, data=body, method='POST',
        headers={'Content-Type': 'application/x-www-form-urlencoded', 'Accept': 'application/json'},
    )
    with opener.open(request, timeout=30) as response:
        return response.status, response.read(65537)


def request_token(credentials, transport=None):
    """OAuth client-credentials grant. The tenant is validated before it is a URL part."""
    url = f'{TOKEN_HOST}/{credentials.tenant}/oauth2/v2.0/token'
    body = urllib.parse.urlencode({
        'client_id': credentials.client,
        'client_secret': credentials.secret,
        'grant_type': 'client_credentials',
        'scope': TOKEN_SCOPE,
    }).encode('ascii')
    try:
        status, data = (transport or _https_post)(url, body)
        require(status == 200 and len(data) <= 65536, 'x')
        reply = json.loads(data.decode('utf-8'))
        require(isinstance(reply, dict), 'x')
        token = reply.get('access_token')
        require(str(reply.get('token_type', '')).lower() == 'bearer'
                and isinstance(token, str)
                and re.fullmatch(r'[A-Za-z0-9._~+/=-]{20,8192}', token), 'x')
    except Exception:
        # Never surface transport, server or parser detail: it can echo inputs.
        raise Refused('signing token request failed') from None
    return token


ENV_ALLOWED = ('PATH', 'HOME', 'LANG', 'TMPDIR', 'http_proxy', 'https_proxy', 'no_proxy',
               'HTTP_PROXY', 'HTTPS_PROXY', 'NO_PROXY')


def _child_environment(environ, token=None):
    """Allowlisted environment for jsign and the verifiers.

    Nothing else is inherited, so JVM option variables, forge tokens and the
    credential variables never reach a child. Only jsign receives the token.
    """
    clean = {k: v for k, v in environ.items() if k in ENV_ALLOWED or k.startswith('LC_')}
    if token is not None:
        clean[TOKEN_ENV] = token
    return clean


def resolve_tools(which=shutil.which):
    tools = {}
    hints = {
        'java': 'install a Java 11 or newer runtime',
        'osslsigncode': 'install osslsigncode 2.x (for example the distribution package)',
        'openssl': 'install OpenSSL 3.x',
        'makensis': 'install NSIS 3.08 or newer',
        '7z': 'install 7-Zip with NSIS archive support',
    }
    for name, hint in hints.items():
        found = which(name)
        require(found and os.path.isabs(found), f'{name} was not found on PATH; {hint}')
        tools[name] = found
    return tools


def read_pinned_jar(environ):
    """Return the bytes of jsign after checking the pinned hash. Fails closed."""
    hint = f'download {JSIGN_URL} (sha256 {JSIGN_SHA256}) and set {JAR_ENV} to its path'
    raw = environ.get(JAR_ENV, '')
    require(raw and os.path.isabs(raw), f'{JAR_ENV} is not an absolute path; {hint}')
    try:
        descriptor = os.open(raw, os.O_RDONLY | os.O_NOFOLLOW | getattr(os, 'O_CLOEXEC', 0))
    except OSError:
        raise Refused(f'jsign was not found; {hint}') from None
    try:
        info = os.fstat(descriptor)
        require(stat.S_ISREG(info.st_mode) and 0 < info.st_size <= MAX_JAR,
                f'jsign file is invalid; {hint}')
        with os.fdopen(descriptor, 'rb', closefd=False) as source:
            data = source.read(MAX_JAR + 1)
    finally:
        os.close(descriptor)
    require(len(data) <= MAX_JAR and hashlib.sha256(data).hexdigest() == JSIGN_SHA256,
            f'jsign does not match the pinned release {JSIGN_VERSION}; {hint}')
    return data


def trust_file(environ):
    raw = environ.get(TRUST_ENV, '')
    require(raw and os.path.isabs(raw),
            f'{TRUST_ENV} must name a PEM file of the Microsoft code signing and '
            'timestamping roots used to verify signatures')
    path = pathlib.Path(raw)
    require(path.is_file() and 0 < path.stat().st_size <= 1 << 20,
            'the Authenticode trust roots file is missing or oversized')
    return str(path)


def sha256_file(path):
    with open(path, 'rb') as source:
        return hashlib.file_digest(source, 'sha256').hexdigest()


def pe_certificate_table(source, size):
    """Bounded structural read of a PE Authenticode table.

    Returns (offset, length) or None when the file carries no certificate
    table. This does NOT authenticate anything; osslsigncode does that.
    """
    require(64 <= size <= MAX_PE, 'Windows executable size is invalid')

    def read_at(offset, count):
        require(0 <= offset <= size and 0 <= count <= size - offset, 'PE extent is invalid')
        source.seek(offset)
        data = source.read(count)
        require(len(data) == count, 'PE data is truncated')
        return data
    require(read_at(0, 2) == b'MZ', 'not a Windows executable')
    header = struct.unpack('<I', read_at(0x3c, 4))[0]
    require(64 <= header <= size - 24 and read_at(header, 4) == b'PE\0\0', 'invalid PE header')
    optional_size = struct.unpack('<H', read_at(header + 20, 2))[0]
    optional = header + 24
    magic = struct.unpack('<H', read_at(optional, 2))[0]
    if magic == 0x20b:
        count_at, directories = 108, 112
    elif magic == 0x10b:
        count_at, directories = 92, 96
    else:
        raise Refused('unsupported PE format')
    count = struct.unpack('<I', read_at(optional + count_at, 4))[0]
    require(count <= 16 and directories + count * 8 <= optional_size, 'invalid PE directory table')
    if count < 5:
        return None
    offset, length = struct.unpack('<2I', read_at(optional + directories + 4 * 8, 8))
    if offset == 0 and length == 0:
        return None
    require(offset % 8 == 0 and 8 <= length and offset + length <= size and offset >= optional + optional_size,
            'invalid Authenticode table extent')
    total, revision, kind = struct.unpack('<IHH', read_at(offset, 8))
    require(8 < total <= length and revision in (0x100, 0x200) and kind == 2,
            'invalid Authenticode certificate entry')
    return offset, length


def pe_machine(source):
    """COFF machine of a file pe_certificate_table already accepted."""
    source.seek(0x3c)
    source.seek(struct.unpack('<I', source.read(4))[0] + 4)
    return struct.unpack('<H', source.read(2))[0]


def _slash_rdns(value):
    """osslsigncode name form: /C=US/O=Example/CN=Name."""
    return re.findall(r'/([A-Za-z0-9.]+)=([^/]*)', value)


def _comma_rdns(value):
    """OpenSSL name form: C=US, O=Example, CN=Name."""
    return re.findall(r'(?:^|, )([A-Za-z0-9.]+) ?= ?(.*?)(?=, [A-Za-z0-9.]+ ?=|$)', value.strip())


def _serial(value):
    return value.replace(':', '').strip().upper().lstrip('0')


def check_verify_output(text):
    """Judge `osslsigncode verify` output and return its Signer #0 certificate.

    Exit status alone is not enough: 2.8 can print a failed timestamp check and
    still report success. Whole-line matches are required for the lines the
    real success output contains, and any line mentioning a failure refuses.
    """
    require(not re.search(r'failed', text, re.IGNORECASE) and 'Timestamp is not available' not in text,
            'Authenticode verification failed')
    for line in (r'Timestamp Server Signature verification: ok', r'Signature verification: ok',
                 r'Number of verified signatures: 1', r'Succeeded'):
        require(len(re.findall(f'^{line}[ \t\r]*$', text, re.MULTILINE)) == 1,
                'Authenticode verification failed')
    require(len(re.findall(r"^Signer's certificate:[ \t]*$", text, re.MULTILINE)) == 1,
            'Authenticode verification names no single signer')
    match = re.search(
        r"^Signer's certificate:[ \t]*\n[ \t]*-+[ \t]*\n[ \t]*Signer #0:[ \t]*\n"
        r"[ \t]*Subject:[ \t]*(\S[^\n]*)\n[ \t]*Issuer :[ \t]*(\S[^\n]*)\n"
        r"[ \t]*Serial :[ \t]*([0-9A-Fa-f]+)[ \t]*$", text, re.MULTILINE)
    require(match is not None, 'Authenticode verification names no single signer')
    return {'subject': _slash_rdns(match.group(1)), 'issuer': _slash_rdns(match.group(2)),
            'serial': _serial(match.group(3))}


def signer_from_certificates(text, signer):
    """Find the verified signer's certificate in `openssl pkcs7 -print_certs -text`.

    `signer` is the Signer #0 certificate osslsigncode verified, by issuer and
    serial. Only that certificate may satisfy the name and key usage rules, so
    an extra attached certificate cannot stand in for the real signer.
    """
    require(signer['subject'] and signer['issuer'] and signer['serial'], 'signer certificate is unidentified')
    found = []
    for block in re.split(r'^Certificate:[ \t]*$', text, flags=re.MULTILINE)[1:]:
        issuer = re.search(r'^[ \t]+Issuer:[ \t]*(.*)$', block, re.MULTILINE)
        subject = re.search(r'^[ \t]+Subject:[ \t]*(.*)$', block, re.MULTILINE)
        number = re.search(r'^[ \t]+Serial Number:[ \t]*([^\n]*)\n(?:[ \t]+([0-9a-fA-F:]+)[ \t]*\n)?',
                           block, re.MULTILINE)
        if not (issuer and subject and number):
            continue
        inline = re.search(r'\(0x([0-9a-fA-F]+)\)', number.group(1))
        serial = _serial(inline.group(1) if inline else (number.group(2) or ''))
        if serial == signer['serial'] and _comma_rdns(issuer.group(1)) == signer['issuer']:
            found.append((block, subject.group(1).strip()))
    require(len(found) == 1, 'the verified signer certificate is not exactly one attached certificate')
    block, subject = found[0]
    require(_comma_rdns(subject) == signer['subject'], 'verified signer subject differs between tools')
    usage = re.search(r'^[ \t]+X509v3 Extended Key Usage:[^\n]*\n[ \t]*([^\n]*)', block, re.MULTILINE)
    usages = {item.strip() for item in usage.group(1).split(',')} if usage else set()
    require(PROFILE_EKU in usages, 'signer certificate lacks the profile key usage')
    require(any(item in usages for item in CODE_SIGNING_EKUS), 'signer certificate is not a code signing certificate')
    names = [value for key, value in _comma_rdns(subject) if key == 'CN']
    require(names == [SIGNER_CN], 'signer certificate subject is not the expected signer')
    require(re.fullmatch(r'[\x20-\x7e]{1,512}', subject), 'signer certificate subject is not plain text')
    return subject


def has_timestamp(signature):
    return any(oid in signature for oid in TIMESTAMP_OIDS)


class Signer:
    """Prepared, validated signing configuration. Holds secrets only in memory."""

    def __init__(self, options, credentials, tools, jar, trust, environ, transport=None):
        self._options, self._credentials, self._tools = options, credentials, tools
        self._jar, self._trust, self._environ = jar, trust, environ
        self._transport = transport

    def sign_assets(self, runner, directory, tag, archives, installers, desktop_sha256):
        """Sign and verify every PE; rewrite the assets in place.

        `desktop_sha256` is the unsigned desktop app digest from the CI receipt.
        Returns {asset: {'files': {member: row}}}. The caller owns digests,
        receipts and remote replacement.
        """
        token = request_token(self._credentials, self._transport)
        signing_env = _child_environment(self._environ, token)
        plain_env = _child_environment(self._environ)
        results = {}
        with tempfile.TemporaryDirectory(prefix='citadel-winsign-') as work:
            work = pathlib.Path(work)
            os.chmod(work, 0o700)
            jar = work / 'jsign.jar'
            with open(jar, 'xb') as output:
                output.write(self._jar)
            for archive_name, installer_name in zip(archives, installers, strict=True):
                archive_rows = self._archive(
                    runner, directory / archive_name, work, jar, signing_env, plain_env)
                results[archive_name] = {'files': archive_rows}
                results[installer_name] = {'files': self._installer(
                    runner, directory, tag, archive_name, installer_name,
                    archive_rows, desktop_sha256, work, jar, signing_env, plain_env)}
        return results

    def _sign_and_verify(self, runner, path, work, jar, signing_env, plain_env):
        with open(path, 'rb') as source:
            require(pe_certificate_table(source, path.stat().st_size) is None,
                    'a Windows executable is already signed; reconcile manually')
        unsigned = sha256_file(path)
        runner.run(
            [self._tools['java'], '-jar', str(jar),
             '--storetype', 'TRUSTEDSIGNING',
             '--keystore', self._options.host,
             '--alias', f'{self._options.account}/{self._options.profile}',
             '--storepass', f'env:{TOKEN_ENV}',
             '--tsaurl', TIMESTAMP_URL, '--tsmode', 'RFC3161', '--alg', 'SHA-256',
             str(path)],
            env=signing_env, timeout=600,
        )
        subject = self._verify(runner, path, work, plain_env)
        return {
            'unsigned_sha256': unsigned,
            'signed_sha256': sha256_file(path),
            'signer_subject': subject,
            'signature_verified': True,
            'eku_verified': True,
            'timestamped': True,
        }

    def _verify(self, runner, path, work, plain_env):
        tools = self._tools
        output = runner.run(
            [tools['osslsigncode'], 'verify', '-CAfile', self._trust,
             '-TSA-CAfile', self._trust, '-in', str(path)],
            env=plain_env, timeout=300,
        )
        signer = check_verify_output(output)
        extracted = work / 'signature.der'
        if extracted.exists():
            extracted.unlink()
        runner.run([tools['osslsigncode'], 'extract-signature', '-in', str(path), '-out', str(extracted)],
                   env=plain_env, timeout=300)
        require(extracted.is_file() and 0 < extracted.stat().st_size <= MAX_SIGNATURE,
                'signature extraction failed')
        require(has_timestamp(extracted.read_bytes()), 'signature has no timestamp countersignature')
        text = runner.run(
            [tools['openssl'], 'pkcs7', '-inform', 'DER', '-in', str(extracted),
             '-print_certs', '-text', '-noout'],
            env=plain_env, timeout=120,
        )
        extracted.unlink()
        return signer_from_certificates(text, signer)

    def _installer(self, runner, directory, tag, archive_name, installer_name,
                   archive_rows, desktop_sha256, work, jar, signing_env, plain_env):
        original = directory / installer_name
        with original.open('rb') as source:
            require(pe_certificate_table(source, original.stat().st_size) is None,
                    'a Windows executable is already signed; reconcile manually')
        arch = 'amd64' if '_windows_amd64' in archive_name else 'arm64'
        require(f'_windows_{arch}_setup.exe' in installer_name,
                'Windows installer architecture does not match its archive')
        folder = work / arch
        folder.mkdir()
        signed_cli = folder / 'citadel.exe'
        with zipfile.ZipFile(directory / archive_name) as archive:
            info = archive.getinfo('citadel.exe')
            require(0 < info.file_size <= MAX_PE, 'Windows installer source size is invalid')
            with archive.open(info) as source, signed_cli.open('xb') as output:
                shutil.copyfileobj(source, output, 65536)
        require(sha256_file(signed_cli) == archive_rows['citadel.exe']['signed_sha256'],
                'Windows installer source differs from signed archive')

        inputs = [f'-DSOURCE_EXE={signed_cli}', f'-DVERSION={tag[1:]}']
        embedded = {'citadel.exe': archive_rows['citadel.exe']}
        if arch == 'amd64':
            # The draft setup is bound to the CI manifest, so the app inside it
            # is the original even after the CI artifact has expired.
            desktop = self._extract(runner, original, folder / 'unsigned',
                                    [DESKTOP_MEMBER], plain_env) / DESKTOP_MEMBER
            require(desktop.is_file() and 0 < desktop.stat().st_size <= MAX_PE
                    and sha256_file(desktop) == desktop_sha256,
                    'Windows setup app differs from the CI receipt')
            embedded[DESKTOP_MEMBER] = self._sign_and_verify(
                runner, desktop, work, jar, signing_env, plain_env)
            inputs.append(f'-DDESKTOP_EXE={desktop}')

        nsis_temp = folder / 'nsis-temp'
        nsis_temp.mkdir()
        # NSIS inserts its temporary path into the finalize command. Refuse
        # shell metacharacters in that path before NSIS can run the command.
        require(re.fullmatch(r'[A-Za-z0-9_./-]+', str(nsis_temp)) is not None,
                'Windows staging path contains unsupported characters')
        uninstaller = folder / 'Uninstall.exe'
        export_setup = folder / 'export-setup.exe'
        build_env = dict(plain_env, TMPDIR=str(nsis_temp), CITADEL_NSIS_EXPORT=str(uninstaller))
        runner.run([
            self._tools['makensis'], '-V2', f'-DOUTPUT_FILE={export_setup}',
            *inputs, '-DEXPORT_UNINSTALLER', 'windows/installer.nsi',
        ], env=build_env, timeout=300)
        require(uninstaller.is_file(), 'NSIS did not export its uninstaller')
        embedded['Uninstall.exe'] = self._sign_and_verify(
            runner, uninstaller, work, jar, signing_env, plain_env)

        setup = folder / 'setup.exe'
        runner.run([
            self._tools['makensis'], '-V2', f'-DOUTPUT_FILE={setup}',
            *inputs, f'-DSIGNED_UNINSTALLER={uninstaller}', 'windows/installer.nsi',
        ], env=dict(plain_env, TMPDIR=str(nsis_temp)), timeout=300)
        setup_row = self._sign_and_verify(
            runner, setup, work, jar, signing_env, plain_env)

        # The setup stages the CLI under a temporary name before CopyFile.
        # Keep the receipt's citadel.exe key for the installed binary contract.
        setup_members = [INSTALLER_CLI_MEMBER if member == 'citadel.exe' else member
                         for member in embedded]
        extracted = self._extract(runner, setup, folder / 'extracted', setup_members, plain_env)
        for member, row in embedded.items():
            path = extracted / (INSTALLER_CLI_MEMBER if member == 'citadel.exe' else member)
            require(path.is_file() and 0 < path.stat().st_size <= MAX_PE
                    and sha256_file(path) == row['signed_sha256'],
                    'Windows setup does not contain the signed executable')
            require(self._verify(runner, path, work, plain_env) == row['signer_subject'],
                    'Windows setup executable signer differs')
        _install(setup, directory / installer_name)
        return {installer_name: setup_row, **embedded}

    def _extract(self, runner, setup, target, members, plain_env):
        target.mkdir()
        runner.run([self._tools['7z'], 'e', '-r', '-y', f'-o{target}', str(setup), *members],
                   env=plain_env, timeout=300)
        return target

    def _archive(self, runner, path, work, jar, signing_env, plain_env):
        folder = work / 'archive'
        folder.mkdir()
        rows = {}
        try:
            with zipfile.ZipFile(path) as archive:
                infos = archive.infolist()
                require([info.filename for info in infos] == list(ZIP_MEMBERS),
                        'Windows archive has unexpected members')
                total = 0
                for info in infos:
                    total += info.file_size
                    require(not info.is_dir() and 0 < info.file_size <= MAX_PE and total <= MAX_PE,
                            'Windows archive member size is invalid')
                    target = folder / info.filename
                    with archive.open(info) as source, open(target, 'xb') as output:
                        copied = 0
                        while block := source.read(65536):
                            copied += len(block)
                            require(copied <= info.file_size, 'Windows archive member is oversized')
                            output.write(block)
                        require(copied == info.file_size, 'Windows archive member is truncated')
        except zipfile.BadZipFile:
            raise Refused('Windows archive is not a valid zip') from None
        for member in ZIP_MEMBERS:
            rows[member] = self._sign_and_verify(
                runner, folder / member, work, jar, signing_env, plain_env)
        replacement = work / (path.name + '.repacked')
        repack(replacement, folder)
        _install(replacement, path)
        shutil.rmtree(folder)
        return rows


def _install(source, destination):
    """Replace destination atomically; the work directory may be on another filesystem."""
    staged = destination.with_name(destination.name + '.new')
    shutil.copyfile(source, staged)
    os.replace(staged, destination)


def repack(destination, folder):
    """Deterministic classic zip: fixed order, times, attributes and compression."""
    with zipfile.ZipFile(destination, 'x', compression=zipfile.ZIP_DEFLATED, compresslevel=9) as archive:
        for member in ZIP_MEMBERS:
            info = zipfile.ZipInfo(member, date_time=(1980, 1, 1, 0, 0, 0))
            info.compress_type = zipfile.ZIP_DEFLATED
            info.create_system = 3
            info.external_attr = 0o100644 << 16
            with open(folder / member, 'rb') as source, archive.open(info, 'w') as output:
                shutil.copyfileobj(source, output, 65536)


def prepare(endpoint, account, profile, environ, *, which=shutil.which, transport=None, stderr=None):
    """Validate every local input before any download or network use."""
    options = valid_options(endpoint, account, profile)
    credentials, warnings = load_credentials(environ)
    for warning in warnings:
        print(warning, file=stderr or sys.stderr)
    tools = resolve_tools(which)
    jar = read_pinned_jar(environ)
    trust = trust_file(environ)
    return Signer(options, credentials, tools, jar, trust, dict(environ), transport)
