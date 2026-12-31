"""Run the real bootstrap download and install sections with local signed assets."""
import base64
import hashlib
import io
import json
import os
from pathlib import Path
import platform
import shutil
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
        self.curl_log = self.dir / "curl.log"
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

    def run_install(self, kind, call=None, env=None):
        if kind == "cli":
            source = self.source(ROOT / "scripts/install.sh", "\nmain\n")
            default_call = 'install_citadel "$CITADEL_TEST_ARCH" v1.2.3'
            prelude = 'codesign() { return 0; }'
            overrides = 'INSTALL_MODE=user\nINSTALL_DIR="$CITADEL_TEST_INSTALL"'
        elif kind == "node":
            source = self.source(ROOT / "install.sh", '\nmain "$@"')
            default_call = "ARCH=amd64\ninstall_citadel_binary"
            prelude = ""
            overrides = f'LOG_FILE="{self.dir / "install.log"}"'
        else:
            source = self.source(ROOT / "packer/scripts/04-citadel.sh",
                                 "# Add citadel user to log-reading groups")
            default_call = ""
            prelude = ""
            overrides = ""
        if call is None:
            call = default_call
        script = self.dir / "run.sh"
        script.write_text('''#!/bin/bash
set -euo pipefail
curl() {
  local output="" url="${*: -1}" previous="" arg fail=""
  printf '%s\\n' "$*" >> "$CITADEL_TEST_CURL_LOG"
  for arg in "$@"; do
    if [ "$previous" = "-o" ]; then output="$arg"; fi
    case "$arg" in -f*) fail=1 ;; esac
    previous="$arg"
  done
  if [[ "$url" == */releases/latest ]]; then
    if [ -n "${CITADEL_TEST_LATEST_ERROR:-}" ]; then
      # An HTTP error page that happens to look like a release. Real curl
      # prints the body unless -f is given, and then exits 22 with no body.
      [ -n "$fail" ] && return 22
      printf '{"tag_name": "v9.9.9", "message": "error"}\\n'
      return 0
    fi
    printf '{"tag_name": "v1.2.3"}\\n'
  else
    cp "$CITADEL_TEST_ASSETS/${url##*/}" "$output"
  fi
}
''' + prelude + '\nsource "$CITADEL_TEST_SOURCE"\n' + overrides + '\n' + call + '\n')
        run_env = os.environ.copy()
        run_env.update(CITADEL_TEST_ASSETS=str(self.assets), CITADEL_TEST_SOURCE=str(source),
                       CITADEL_TEST_ARCH=self.arch, CITADEL_TEST_INSTALL=str(self.install),
                       CITADEL_TEST_CURL_LOG=str(self.curl_log))
        run_env.update(env or {})
        return subprocess.run(["bash", str(script)], env=run_env, capture_output=True, text=True)

    def curl_calls(self):
        if not self.curl_log.exists():
            return []
        return self.curl_log.read_text().splitlines()

    def test_cli_full_install_accepts_signed_assets(self):
        result = self.run_install("cli")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue((self.install / "citadel").is_file())

    def test_cli_manifest_and_signature_downloads_are_bounded(self):
        result = self.run_install("cli")
        self.assertEqual(result.returncode, 0, result.stderr)
        for name, limit in (("checksums.txt", "65536"), ("checksums.txt.sig", "4096")):
            calls = [c for c in self.curl_calls() if c.endswith("/" + name)]
            self.assertEqual(len(calls), 1, self.curl_calls())
            args = calls[0].split()
            self.assertIn("--max-time", args)
            self.assertEqual(args[args.index("--max-filesize") + 1], limit)

    def test_latest_version_lookup_refuses_http_error(self):
        for kind, call in (("cli", "get_latest_version"), ("node", None)):
            with self.subTest(kind=kind):
                self.curl_log.unlink(missing_ok=True)
                result = self.run_install(kind, call=call,
                                          env={"CITADEL_TEST_LATEST_ERROR": "1"})
                self.assertNotEqual(result.returncode, 0, result.stdout)
                self.assertIn("Could not determine", result.stdout + result.stderr)
                self.assertNotIn("v9.9.9", result.stdout + result.stderr)
                self.assertFalse((self.install / "citadel").exists())
                latest = [c for c in self.curl_calls() if c.endswith("/releases/latest")]
                self.assertEqual(len(latest), 1)
                self.assertIn("--max-time", latest[0].split())

    def test_cli_install_refuses_openssl_without_ed25519(self):
        # The fixture models a macOS host whose only openssl is the system
        # LibreSSL, which cannot verify Ed25519. A Homebrew openssl@3 would be
        # found at its fixed probe path, so the case is skipped where one exists.
        brew = ("/opt/homebrew/opt/openssl@3/bin/openssl", "/usr/local/opt/openssl@3/bin/openssl")
        if any(os.access(path, os.X_OK) for path in brew):
            self.skipTest("a Homebrew openssl@3 is installed at a fixed probe path")
        fake_bin = self.dir / "no-ed25519-bin"
        fake_bin.mkdir()
        openssl = fake_bin / "openssl"
        openssl.write_text("#!/bin/sh\necho 'pkeyutl: unsupported algorithm' >&2\nexit 1\n")
        openssl.chmod(0o755)
        result = self.run_install("cli", env={"PATH": f"{fake_bin}:{os.environ['PATH']}"})
        self.assertNotEqual(result.returncode, 0, result.stderr)
        self.assertIn("OpenSSL with Ed25519 support is required", result.stderr)
        self.assertEqual(self.curl_calls(), [], "nothing may be downloaded without a verifier")
        self.assertFalse((self.install / "citadel").exists())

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

    @unittest.skipUnless(platform.system() == "Linux", "tap snapshot regression runs on Linux CI")
    def test_homebrew_tap_uses_verified_manifest_snapshot(self):
        real_go = shutil.which("go")
        self.assertIsNotNone(real_go, "Go is required for the signed release fixture")
        fixture = ROOT / "scripts/testdata/release_v2.260.0"
        manifest = self.dir / "checksums.txt"
        signature = self.dir / "checksums.txt.sig"
        manifest.write_bytes((fixture / manifest.name).read_bytes())
        signature.write_bytes((fixture / signature.name).read_bytes())
        signed_lines = dict(line.split()[::-1] for line in manifest.read_text().splitlines())

        tap = self.dir / "tap"
        formula = tap / "Formula/citadel.rb"
        formula.parent.mkdir(parents=True)
        platforms = ("darwin_arm64", "darwin_amd64", "linux_arm64", "linux_amd64")
        formula.write_text('version "0.0.0"\n' + "".join(
            f'url "https://example.invalid/citadel_v#{{version}}_{plat}.tar.gz"\n'
            'sha256 "placeholder"\n' for plat in platforms
        ))

        fake_bin = self.dir / "fake-bin"
        fake_bin.mkdir()
        for name, source in {
            "go": '''#!/bin/bash
"$CITADEL_REAL_GO" "$@" || exit $?
sed -i "s/^[0-9a-f]\\{64\\}/$CITADEL_BAD_HASH/" "$CITADEL_TEST_MANIFEST"
''',
            "gh": '''#!/bin/bash
[[ "$1" == repo && "$2" == clone ]] || exit 1
ln -s "$CITADEL_TEST_TAP" "$4"
''',
            "git": '''#!/bin/bash
[[ "$1" == diff && "$2" == --quiet ]] || exit 1
''',
        }.items():
            executable = fake_bin / name
            executable.write_text(source)
            executable.chmod(0o755)

        env = os.environ.copy()
        env.update(PATH=f"{fake_bin}:{env['PATH']}", CITADEL_REAL_GO=real_go,
                   CITADEL_TEST_MANIFEST=str(manifest), CITADEL_TEST_TAP=str(tap),
                   CITADEL_BAD_HASH="0" * 64, CHECKSUMS_FILE=str(manifest))
        result = subprocess.run(["bash", str(ROOT / "scripts/update-homebrew-tap.sh"), "2.260.0"],
                                env=env, capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("0" * 64, manifest.read_text(), "fixture did not mutate the source")
        updated = formula.read_text()
        for plat in platforms:
            archive = f"citadel_v2.260.0_{plat}.tar.gz"
            self.assertIn(f'sha256 "{signed_lines[archive]}"', updated)

    @unittest.skipUnless(platform.system() == "Linux", "tap signature regression runs on Linux CI")
    def test_homebrew_tap_refuses_bad_signature(self):
        self.assertIsNotNone(shutil.which("go"), "Go is required for the signed release fixture")
        fixture = ROOT / "scripts/testdata/release_v2.260.0"
        manifest = self.dir / "checksums.txt"
        signature = self.dir / "checksums.txt.sig"
        manifest.write_bytes((fixture / manifest.name).read_bytes())
        envelope = json.loads((fixture / signature.name).read_text())
        raw = bytearray(base64.b64decode(envelope["sig"]))
        raw[0] ^= 1
        envelope["sig"] = base64.b64encode(raw).decode()
        signature.write_text(json.dumps(envelope, separators=(",", ":")) + "\n")

        marker = self.dir / "tap-touched"
        fake_bin = self.dir / "fake-bin"
        fake_bin.mkdir()
        for name in ("gh", "git"):
            executable = fake_bin / name
            executable.write_text('#!/bin/bash\ntouch "$CITADEL_TEST_MARKER"\nexit 1\n')
            executable.chmod(0o755)
        env = os.environ.copy()
        env.update(PATH=f"{fake_bin}:{env['PATH']}", CITADEL_TEST_MARKER=str(marker),
                   CHECKSUMS_FILE=str(manifest))
        result = subprocess.run(["bash", str(ROOT / "scripts/update-homebrew-tap.sh"), "2.260.0"],
                                env=env, capture_output=True, text=True)
        self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("signature verification failed", result.stderr)
        self.assertFalse(marker.exists(), "the tap was touched before the manifest verified")


if __name__ == "__main__":
    unittest.main()
