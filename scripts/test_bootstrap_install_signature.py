"""Run the real bootstrap download and install sections with local signed assets."""
import base64
import hashlib
import io
import json
import os
from pathlib import Path
import platform
import subprocess
import tarfile
import tempfile
import unittest


ROOT = Path(__file__).resolve().parent.parent
PUBLIC_SPKI = "MCowBQYDK2VwAyEArTLR1+BJtYKtxOJJan2OUod9xZNl9F3nbPyAf0np0n8="
KEY_ID = "acc280898c1b8791"
VERSION = "v1.2.3"


def command(*args):
    return subprocess.run(args, check=True, capture_output=True)


class BootstrapInstallSignatureTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.dir = Path(self.tmp.name)
        self.assets = self.dir / "assets"
        self.assets.mkdir()
        self.install = self.dir / "bin"
        self.install.mkdir()
        self.key = self.dir / "test-key.pem"
        command("openssl", "genpkey", "-algorithm", "Ed25519", "-out", str(self.key))
        public = command("openssl", "pkey", "-in", str(self.key), "-pubout", "-outform", "DER").stdout
        self.key_id = hashlib.sha256(public[-32:]).hexdigest()[:16]
        self.spki = base64.b64encode(public).decode()
        self.arch = "darwin_amd64" if platform.system() == "Darwin" else "linux_amd64"
        self.archive = f"citadel_{VERSION}_{self.arch}.tar.gz"
        self.archive_path = self.assets / self.archive
        payload = b"#!/bin/sh\necho Citadel CLI version 1.2.3\n"
        with tarfile.open(self.archive_path, "w:gz") as tar:
            member = tarfile.TarInfo("citadel")
            member.size = len(payload)
            member.mode = 0o755
            tar.addfile(member, io.BytesIO(payload))
        self.good_archive = self.archive_path.read_bytes()
        self.sign_manifest()

    def sign_manifest(self):
        manifest = self.assets / "checksums.txt"
        manifest.write_text(hashlib.sha256(self.archive_path.read_bytes()).hexdigest() +
                            f"  {self.archive}\n")
        raw = self.assets / "signature.raw"
        command("openssl", "pkeyutl", "-sign", "-inkey", str(self.key), "-rawin",
                "-in", str(manifest), "-out", str(raw))
        (self.assets / "checksums.txt.sig").write_text(json.dumps({
            "v": 1, "key_id": self.key_id,
            "sig": base64.b64encode(raw.read_bytes()).decode(),
        }, separators=(",", ":")) + "\n")

    def tamper_signature(self):
        path = self.assets / "checksums.txt.sig"
        envelope = json.loads(path.read_text())
        raw = bytearray(base64.b64decode(envelope["sig"]))
        raw[0] ^= 1
        envelope["sig"] = base64.b64encode(raw).decode()
        path.write_text(json.dumps(envelope, separators=(",", ":")) + "\n")

    def tamper(self, kind):
        if kind == "manifest":
            (self.assets / "checksums.txt").write_text("0" * 64 + f"  {self.archive}\n")
        elif kind == "signature":
            self.tamper_signature()
        elif kind == "missing signature":
            (self.assets / "checksums.txt.sig").unlink()
        elif kind == "unknown key":
            path = self.assets / "checksums.txt.sig"
            path.write_text(path.read_text().replace(self.key_id, "0" * 16))
        elif kind == "archive":
            self.archive_path.write_bytes(b"tampered")

    def source(self, path, marker):
        text = path.read_text().split(marker, 1)[0]
        text = text.replace(PUBLIC_SPKI, self.spki).replace(KEY_ID, self.key_id)
        text = text.replace('INSTALL_DIR="/usr/local/bin"',
                            f'INSTALL_DIR="{self.install}"')
        source = self.dir / (path.name + "-fixture.sh")
        source.write_text(text)
        return source

    def run_install(self, kind):
        if kind == "cli":
            source = self.source(ROOT / "scripts/install.sh", "\nmain\n")
            call = 'install_citadel "$CITADEL_TEST_ARCH" v1.2.3'
            prelude = 'codesign() { return 0; }'
            overrides = 'INSTALL_MODE=user\nINSTALL_DIR="$CITADEL_TEST_INSTALL"'
        elif kind == "node":
            source = self.source(ROOT / "install.sh", '\nmain "$@"')
            call = "ARCH=amd64\ninstall_citadel_binary"
            prelude = ""
            overrides = f'LOG_FILE="{self.dir / "install.log"}"'
        else:
            source = self.source(ROOT / "packer/scripts/04-citadel.sh",
                                 "# Add citadel user to log-reading groups")
            call = ""
            prelude = ""
            overrides = ""
        script = self.dir / "run.sh"
        script.write_text('''#!/bin/bash
set -euo pipefail
curl() {
  local output="" url="${*: -1}" previous="" arg
  for arg in "$@"; do
    if [ "$previous" = "-o" ]; then output="$arg"; fi
    previous="$arg"
  done
  if [[ "$url" == */releases/latest ]]; then
    printf '{"tag_name": "v1.2.3"}\\n'
  else
    cp "$CITADEL_TEST_ASSETS/${url##*/}" "$output"
  fi
}
''' + prelude + '\nsource "$CITADEL_TEST_SOURCE"\n' + overrides + '\n' + call + '\n')
        env = os.environ.copy()
        env.update(CITADEL_TEST_ASSETS=str(self.assets), CITADEL_TEST_SOURCE=str(source),
                   CITADEL_TEST_ARCH=self.arch, CITADEL_TEST_INSTALL=str(self.install))
        return subprocess.run(["bash", str(script)], env=env, capture_output=True, text=True)

    def test_cli_full_install_accepts_signed_assets(self):
        result = self.run_install("cli")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue((self.install / "citadel").is_file())

    def test_cli_full_install_refuses_tampering(self):
        for tamper in ("manifest", "signature", "missing signature", "unknown key", "archive"):
            with self.subTest(tamper=tamper):
                self.archive_path.write_bytes(self.good_archive)
                self.sign_manifest()
                self.tamper(tamper)
                result = self.run_install("cli")
                self.assertNotEqual(result.returncode, 0, result.stderr)
                self.assertFalse((self.install / "citadel").exists())

    @unittest.skipUnless(platform.system() == "Linux", "node and packer bootstrap run on Linux")
    def test_node_and_packer_full_install_refuse_tampering(self):
        for kind in ("node", "packer"):
            for tamper in ("none", "manifest", "signature", "missing signature", "unknown key", "archive"):
                with self.subTest(kind=kind, tamper=tamper):
                    self.archive_path.write_bytes(self.good_archive)
                    self.sign_manifest()
                    self.tamper(tamper)
                    result = self.run_install(kind)
                    self.assertEqual(result.returncode == 0, tamper == "none", result.stderr)
                    self.assertEqual((self.install / "citadel").exists(), tamper == "none")
                    (self.install / "citadel").unlink(missing_ok=True)
