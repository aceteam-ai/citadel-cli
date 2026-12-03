"""Hermetic tests for the bootstrap installer's signed-manifest gate."""
import base64
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile
import unittest

SCRIPT = Path(__file__).with_name("install.sh")
ARCHIVE = "citadel_v1.2.3_linux_amd64.tar.gz"


def run(*args, **kwargs):
    return subprocess.run(args, check=True, capture_output=True, **kwargs)


class InstallSignatureTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        key = self.root / "signing.pem"
        run("openssl", "genpkey", "-algorithm", "Ed25519", "-out", str(key))
        public = run("openssl", "pkey", "-in", str(key), "-pubout", "-outform", "DER").stdout
        key_id = hashlib.sha256(public[-32:]).hexdigest()[:16]
        pem_b64 = base64.b64encode(public).decode()
        source = SCRIPT.read_text().rsplit("\nmain\n", 1)[0]
        source = source.replace(
            "MCowBQYDK2VwAyEArTLR1+BJtYKtxOJJan2OUod9xZNl9F3nbPyAf0np0n8=",
            pem_b64,
        ).replace("acc280898c1b8791", key_id)
        self.helper = self.root / "helper.sh"
        self.helper.write_text(source)
        self.key = key
        self.key_id = key_id
        self.public = public[-32:]
        self.checksums = self.root / "checksums.txt"
        self.sig = self.root / "checksums.txt.sig"
        self.write_signed_manifest()

    def write_signed_manifest(self, name=ARCHIVE):
        self.checksums.write_text(hashlib.sha256(b"archive").hexdigest() + "  " + name + "\n")
        sig = self.root / "signature"
        run("openssl", "pkeyutl", "-sign", "-inkey", str(self.key), "-rawin",
            "-in", str(self.checksums), "-out", str(sig))
        public = run("openssl", "pkey", "-in", str(self.key), "-pubout", "-outform", "DER").stdout
        envelope = {"v": 1, "key_id": hashlib.sha256(public[-32:]).hexdigest()[:16],
                    "sig": base64.b64encode(sig.read_bytes()).decode()}
        self.sig.write_text(json.dumps(envelope, separators=(",", ":")) + "\n")

    def verify(self):
        return subprocess.run(
            ["bash", "-c", 'source "$1"; verify_release_manifest "$2" v1.2.3 "$3"',
             "bash", str(self.helper), str(self.root), ARCHIVE],
            capture_output=True, text=True,
        )

    def test_installer_keys_match_compiled_key(self):
        compiled = (SCRIPT.parent.parent / "internal/releasesig/releasesig.go").read_text()
        keys = re.findall(r'mustKey\("([0-9a-f]{16})", "([A-Za-z0-9+/=]+)"\)', compiled)
        self.assertEqual(len(keys), 1, "installers must be updated before release key rotation")
        key_id, raw_b64 = keys[0]
        spki_b64 = base64.b64encode(bytes.fromhex("302a300506032b6570032100") + base64.b64decode(raw_b64)).decode()
        shell = SCRIPT.read_text()
        root_ps = (SCRIPT.parent.parent / "install.ps1").read_text()
        script_ps = (SCRIPT.parent / "citadel.ps1").read_text()
        self.assertEqual(shell.count(spki_b64), 1)
        self.assertEqual(shell.count(key_id), 1)
        for source in (root_ps, script_ps):
            self.assertEqual(source.count(raw_b64), 1)
            self.assertEqual(source.count(key_id), 1)
        start = '# Ed25519 verification for Windows PowerShell 5.1.'
        end = '# Colors for output'
        self.assertEqual(root_ps[root_ps.index(start):root_ps.index(end)],
                         script_ps[script_ps.index(start):script_ps.index(end)])

    def test_valid_signature_returns_exact_hash(self):
        result = self.verify()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout, hashlib.sha256(b"archive").hexdigest())

    def test_openssl_capability_probe_accepts_rfc_vector(self):
        result = subprocess.run(
            ["bash", "-c", 'source "$1"; openssl_ed25519_capable "$2"',
             "bash", str(self.helper), str(self.root)], capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_macos_identity_and_notarization_gate(self):
        binary = self.root / "citadel"
        binary.write_bytes(b"synthetic")
        script = '''
source "$1"
RELEASE_DEVELOPER_TEAM_ID=TESTTEAM01
codesign() {
  if [ "$1" = '-dv' ]; then
    printf 'TeamIdentifier=%s\\n' "${MOCK_TEAM:-TESTTEAM01}" >&2
  elif [ "$3" = '-R=notarized' ] && [ "${MOCK_NOTARY_FAIL:-}" = 1 ]; then
    return 1
  fi
}
verify_darwin_binary "$2"
'''
        args = ["bash", "-c", script, "bash", str(self.helper), str(binary)]
        valid = subprocess.run(args, capture_output=True, text=True)
        self.assertEqual(valid.returncode, 0, valid.stderr)
        for env_change in ({"MOCK_TEAM": "OTHERTEAM1"}, {"MOCK_NOTARY_FAIL": "1"}):
            env = os.environ.copy()
            env.update(env_change)
            refused = subprocess.run(args, capture_output=True, text=True, env=env)
            self.assertNotEqual(refused.returncode, 0)

    def test_missing_or_changed_signature_fails_closed(self):
        self.sig.unlink()
        self.assertNotEqual(self.verify().returncode, 0)
        self.write_signed_manifest()
        self.checksums.write_text(hashlib.sha256(b"other").hexdigest() + "  " + ARCHIVE + "\n")
        self.assertNotEqual(self.verify().returncode, 0)

    def test_signed_manifest_is_bound_to_release_and_archive(self):
        self.write_signed_manifest("citadel_v9.9.9_linux_amd64.tar.gz")
        self.assertNotEqual(self.verify().returncode, 0)
        self.write_signed_manifest(ARCHIVE)
        self.checksums.write_text(self.checksums.read_text() * 2)
        self.assertNotEqual(self.verify().returncode, 0)

    def test_wrong_key_unknown_id_and_malformed_envelope_refuse(self):
        other = self.root / "other.pem"
        run("openssl", "genpkey", "-algorithm", "Ed25519", "-out", str(other))
        other_sig = self.root / "other.sig"
        run("openssl", "pkeyutl", "-sign", "-inkey", str(other), "-rawin",
            "-in", str(self.checksums), "-out", str(other_sig))
        envelope = {"v": 1, "key_id": self.key_id,
                    "sig": base64.b64encode(other_sig.read_bytes()).decode()}
        self.sig.write_text(json.dumps(envelope, separators=(",", ":")) + "\n")
        self.assertNotEqual(self.verify().returncode, 0)
        self.write_signed_manifest()
        self.sig.write_text(self.sig.read_text().replace(self.key_id, "0000000000000000"))
        self.assertNotEqual(self.verify().returncode, 0)
        self.write_signed_manifest()
        self.sig.write_text(self.sig.read_text().rstrip()[:-1] + ',"extra":1}\n')
        self.assertNotEqual(self.verify().returncode, 0)

    def verify_powershell(self, entry="install.ps1"):
        shell = shutil.which("powershell") or shutil.which("pwsh")
        if shell is None:
            self.skipTest("PowerShell is not installed on this test host")
        source = (SCRIPT.parent.parent / entry).read_text()
        source = source[source.index('# Ed25519 verification for Windows PowerShell 5.1.'):
                        source.index('# Colors for output')]
        source = source.replace("rTLR1+BJtYKtxOJJan2OUod9xZNl9F3nbPyAf0np0n8=",
                                base64.b64encode(self.public).decode()).replace("acc280898c1b8791", self.key_id)
        work = self.root / "work"
        work.mkdir(exist_ok=True)
        helper = self.root / "helper.ps1"
        helper.write_text(source + '''
function Invoke-WebRequest {
    param([string]$Uri, [string]$OutFile, [switch]$UseBasicParsing)
    $name = [IO.Path]::GetFileName(([Uri]$Uri).AbsolutePath)
    Copy-Item (Join-Path $env:CITADEL_TEST_FIXTURE $name) $OutFile -Force
}
try {
    Get-SignedArchiveHash 'https://example.invalid/releases' 'v1.2.3' 'citadel_v1.2.3_linux_amd64.tar.gz' $env:CITADEL_TEST_WORK
    exit 0
} catch {
    Write-Host $_.Exception.Message
    exit 1
}
''')
        env = os.environ.copy()
        env["CITADEL_TEST_FIXTURE"] = str(self.root)
        env["CITADEL_TEST_WORK"] = str(work)
        return subprocess.run([shell, "-NoProfile", "-NonInteractive", "-File", str(helper)],
                              capture_output=True, text=True, env=env)

    def test_powershell_valid_and_refusals(self):
        valid = self.verify_powershell()
        self.assertEqual(valid.returncode, 0, valid.stdout + valid.stderr)
        self.assertIn(hashlib.sha256(b"archive").hexdigest(), valid.stdout)
        self.sig.write_text(self.sig.read_text().replace(self.key_id, "0000000000000000"))
        self.assertNotEqual(self.verify_powershell().returncode, 0)
        self.write_signed_manifest()
        self.sig.write_text(self.sig.read_text().rstrip()[:-1] + ',"extra":1}\n')
        self.assertNotEqual(self.verify_powershell().returncode, 0)
        self.write_signed_manifest()
        self.checksums.write_text(hashlib.sha256(b"other").hexdigest() + "  " + ARCHIVE + "\n")
        self.assertNotEqual(self.verify_powershell().returncode, 0)
        self.write_signed_manifest()
        other = self.root / "other-powershell.pem"
        run("openssl", "genpkey", "-algorithm", "Ed25519", "-out", str(other))
        other_sig = self.root / "other-powershell.sig"
        run("openssl", "pkeyutl", "-sign", "-inkey", str(other), "-rawin",
            "-in", str(self.checksums), "-out", str(other_sig))
        envelope = {"v": 1, "key_id": self.key_id,
                    "sig": base64.b64encode(other_sig.read_bytes()).decode()}
        self.sig.write_text(json.dumps(envelope, separators=(",", ":")) + "\n")
        self.assertNotEqual(self.verify_powershell().returncode, 0)


if __name__ == "__main__":
    unittest.main()
