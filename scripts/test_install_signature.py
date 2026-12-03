"""Hermetic tests for the bootstrap installer's signed-manifest gate."""
import base64
import hashlib
import json
from pathlib import Path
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
        for name in ("install.sh", "citadel.ps1"):
            source = (SCRIPT.parent / name).read_text()
            self.assertIn("MCowBQYDK2VwAyEArTLR1+BJtYKtxOJJan2OUod9xZNl9F3nbPyAf0np0n8=", source)
            self.assertIn("acc280898c1b8791", source)
        root_ps = (SCRIPT.parent.parent / "install.ps1").read_text()
        self.assertIn("MCowBQYDK2VwAyEArTLR1+BJtYKtxOJJan2OUod9xZNl9F3nbPyAf0np0n8=", root_ps)
        self.assertIn('mustKey("acc280898c1b8791", "rTLR1+BJtYKtxOJJan2OUod9xZNl9F3nbPyAf0np0n8=")', compiled)

    def test_valid_signature_returns_exact_hash(self):
        result = self.verify()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout, hashlib.sha256(b"archive").hexdigest())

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


if __name__ == "__main__":
    unittest.main()
