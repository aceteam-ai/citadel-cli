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
from unittest import mock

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
        self.helper.write_bytes(source.encode())
        self.key = key
        self.key_id = key_id
        self.public = public[-32:]
        self.checksums = self.root / "checksums.txt"
        self.sig = self.root / "checksums.txt.sig"
        self.write_signed_manifest()

    def write_signed_manifest(self, name=ARCHIVE):
        self.checksums.write_bytes((hashlib.sha256(b"archive").hexdigest() + "  " + name + "\n").encode())
        sig = self.root / "signature"
        run("openssl", "pkeyutl", "-sign", "-inkey", str(self.key), "-rawin",
            "-in", str(self.checksums), "-out", str(sig))
        public = run("openssl", "pkey", "-in", str(self.key), "-pubout", "-outform", "DER").stdout
        envelope = {"v": 1, "key_id": hashlib.sha256(public[-32:]).hexdigest()[:16],
                    "sig": base64.b64encode(sig.read_bytes()).decode()}
        self.sig.write_text(json.dumps(envelope, separators=(",", ":")) + "\n")

    def verify(self):
        if os.name == "nt":
            self.skipTest("Bash installer verification runs on POSIX CI")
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
        node_shell = (SCRIPT.parent.parent / "install.sh").read_text()
        packer_shell = (SCRIPT.parent.parent / "packer/scripts/04-citadel.sh").read_text()
        self.assertEqual(shell.count(spki_b64), 1)
        self.assertEqual(shell.count(key_id), 1)
        for source in (node_shell, packer_shell):
            self.assertEqual(source.count(spki_b64), 1)
            self.assertEqual(source.count(key_id), 1)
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
        if os.name == "nt":
            self.skipTest("Bash installer verification runs on POSIX CI")
        result = subprocess.run(
            ["bash", "-c", 'source "$1"; openssl_ed25519_capable "$2"',
             "bash", str(self.helper), str(self.root)], capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_macos_identity_and_notarization_gate(self):
        if os.name == "nt":
            self.skipTest("macOS identity stub runs on POSIX CI")
        binary = self.root / "citadel"
        binary.write_bytes(b"synthetic")
        script = '''
source "$1"
codesign() {
  [ "$1" = '--verify' ] && [ "$2" = '--strict' ] &&
    [ "$3" = '--check-notarization' ] &&
    [ "$4" = '-R=notarized and anchor apple generic and certificate leaf[subject.OU] = "JYMBZRY94J" and identifier "citadel"' ] &&
    [ "$5" = "$_EXPECTED_BINARY" ] &&
    [ "${MOCK_NOTARY_FAIL:-}" != 1 ]
}
_EXPECTED_BINARY="$2"
verify_darwin_binary "$2"
'''
        args = ["bash", "-c", script, "bash", str(self.helper), str(binary)]
        valid = subprocess.run(args, capture_output=True, text=True)
        self.assertEqual(valid.returncode, 0, valid.stderr)
        for env_change in ({"MOCK_NOTARY_FAIL": "1"},):
            env = os.environ.copy()
            env.update(env_change)
            refused = subprocess.run(args, capture_output=True, text=True, env=env)
            self.assertNotEqual(refused.returncode, 0)

    def test_macos_team_id_matches_release_receipt_format(self):
        source = SCRIPT.read_text()
        match = re.search(r"^RELEASE_DEVELOPER_TEAM_ID='([^']+)'$", source, re.M)
        self.assertIsNotNone(match)
        # scripts/release_draft.py validates each stage-A receipt row with this format.
        self.assertRegex(match.group(1), r"^[A-Z0-9]{10}$")
        self.assertIn("re.fullmatch('[A-Z0-9]{10}', row['team_id'])",
                      (SCRIPT.parent / "release_draft.py").read_text())

    def test_missing_or_changed_signature_fails_closed(self):
        self.sig.unlink()
        self.assertNotEqual(self.verify().returncode, 0)
        self.write_signed_manifest()
        self.checksums.write_bytes((hashlib.sha256(b"other").hexdigest() + "  " + ARCHIVE + "\n").encode())
        self.assertNotEqual(self.verify().returncode, 0)

    def test_signed_manifest_is_bound_to_release_and_archive(self):
        self.write_signed_manifest("citadel_v9.9.9_linux_amd64.tar.gz")
        self.assertNotEqual(self.verify().returncode, 0)
        self.write_signed_manifest(ARCHIVE)
        self.checksums.write_bytes(self.checksums.read_bytes() * 2)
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

    @staticmethod
    def required_powershell(environ, os_name):
        """Which PowerShell editions must run: "both", "pwsh" or "" (optional).

        GitHub Actions sets GITHUB_ACTIONS itself, so an unset selector there
        still requires the runner's interpreters instead of skipping.
        """
        required = environ.get("CITADEL_REQUIRE_POWERSHELL", "")
        if required not in ("", "both", "pwsh"):
            raise AssertionError("invalid CITADEL_REQUIRE_POWERSHELL setting")
        if not required and environ.get("GITHUB_ACTIONS") == "true":
            required = "both" if os_name == "nt" else "pwsh"
        return required

    @staticmethod
    def powershell_edition(shell):
        """Ask the interpreter for its edition; None when it cannot say."""
        try:
            result = subprocess.run(
                [shell, "-NoProfile", "-NonInteractive", "-Command", "$PSVersionTable.PSEdition"],
                capture_output=True, text=True, timeout=120)
        except (OSError, subprocess.TimeoutExpired):
            return None
        edition = result.stdout.strip()
        if result.returncode != 0 or edition not in ("Desktop", "Core"):
            return None
        return edition

    def powershell_interpreters(self, environ=None, os_name=None):
        environ = os.environ if environ is None else environ
        required = self.required_powershell(environ, os.name if os_name is None else os_name)
        # The edition comes from the interpreter, not its name: a local
        # "powershell" may be an alias for PowerShell 7.
        by_edition = {}
        for name in ("powershell", "pwsh"):
            shell = shutil.which(name)
            if shell is None:
                continue
            edition = self.powershell_edition(shell)
            if edition is None:
                if required:
                    self.fail(f"cannot read the edition of required PowerShell interpreter: {shell}")
                continue
            by_edition.setdefault(edition, shell)
        needed = {"both": ("Desktop", "Core"), "pwsh": ("Core",)}.get(required, ())
        missing = [edition for edition in needed if edition not in by_edition]
        if missing:
            self.fail("required PowerShell edition is missing: " + ", ".join(missing))
        interpreters = [(by_edition[edition], edition)
                        for edition in ("Desktop", "Core") if edition in by_edition]
        if not interpreters:
            self.skipTest("PowerShell is not installed on this test host")
        return interpreters

    def test_required_powershell_interpreters_fail_when_missing(self):
        for required in ("both", "pwsh"):
            with self.subTest(required=required), mock.patch(
                "shutil.which", return_value=None
            ):
                with self.assertRaisesRegex(AssertionError, "required PowerShell edition is missing"):
                    self.powershell_interpreters({"CITADEL_REQUIRE_POWERSHELL": required}, "nt")

    def test_unset_selector_in_github_actions_still_requires_powershell(self):
        actions = {"GITHUB_ACTIONS": "true"}
        self.assertEqual(self.required_powershell(actions, "nt"), "both")
        self.assertEqual(self.required_powershell(actions, "posix"), "pwsh")
        self.assertEqual(self.required_powershell({}, "nt"), "")
        self.assertEqual(self.required_powershell(
            {"GITHUB_ACTIONS": "true", "CITADEL_REQUIRE_POWERSHELL": "pwsh"}, "nt"), "pwsh")
        with self.assertRaisesRegex(AssertionError, "invalid CITADEL_REQUIRE_POWERSHELL"):
            self.required_powershell({"CITADEL_REQUIRE_POWERSHELL": "Both"}, "nt")
        for os_name, missing in (("nt", "Desktop, Core"), ("posix", "Core")):
            with self.subTest(os_name=os_name), mock.patch("shutil.which", return_value=None):
                with self.assertRaisesRegex(AssertionError, "edition is missing: " + missing):
                    self.powershell_interpreters(actions, os_name)
        with mock.patch("shutil.which", return_value=None):
            with self.assertRaises(unittest.SkipTest):
                self.powershell_interpreters({}, "posix")

    def test_local_powershell_alias_is_identified_by_edition(self):
        def which(name):
            return f"/opt/bin/{name}"

        # Both names resolve to PowerShell 7: one Core run, never a Desktop claim.
        with mock.patch("shutil.which", side_effect=which), mock.patch.object(
            self, "powershell_edition", return_value="Core"
        ):
            self.assertEqual(self.powershell_interpreters({}, "posix"),
                             [("/opt/bin/powershell", "Core")])
            with self.assertRaisesRegex(AssertionError, "edition is missing: Desktop"):
                self.powershell_interpreters({"CITADEL_REQUIRE_POWERSHELL": "both"}, "nt")
        with mock.patch("shutil.which", side_effect=which), mock.patch.object(
            self, "powershell_edition",
            side_effect=lambda shell: "Core" if shell.endswith("pwsh") else "Desktop",
        ):
            self.assertEqual(self.powershell_interpreters({"CITADEL_REQUIRE_POWERSHELL": "both"}, "nt"),
                             [("/opt/bin/powershell", "Desktop"), ("/opt/bin/pwsh", "Core")])
        with mock.patch("shutil.which", side_effect=which), mock.patch.object(
            self, "powershell_edition", return_value=None
        ):
            with self.assertRaisesRegex(AssertionError, "cannot read the edition"):
                self.powershell_interpreters({"CITADEL_REQUIRE_POWERSHELL": "pwsh"}, "posix")
            with self.assertRaises(unittest.SkipTest):
                self.powershell_interpreters({}, "posix")

    @staticmethod
    def powershell_edition_check(edition):
        return (f"if ($PSVersionTable.PSEdition -cne '{edition}') "
                f"{{ throw 'expected PowerShell {edition}' }}\n")

    def verify_powershell(self, shell, edition, entry="install.ps1"):
        source = (SCRIPT.parent.parent / entry).read_text()
        source = source[source.index('# Ed25519 verification for Windows PowerShell 5.1.'):
                        source.index('# Colors for output')]
        source = source.replace("rTLR1+BJtYKtxOJJan2OUod9xZNl9F3nbPyAf0np0n8=",
                                base64.b64encode(self.public).decode()).replace("acc280898c1b8791", self.key_id)
        work = self.root / "work"
        work.mkdir(exist_ok=True)
        helper = self.root / "helper.ps1"
        helper.write_text(self.powershell_edition_check(edition) + source + '''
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
        for shell, edition in self.powershell_interpreters():
            with self.subTest(edition=edition):
                self.write_signed_manifest()
                valid = self.verify_powershell(shell, edition)
                self.assertEqual(valid.returncode, 0, valid.stdout + valid.stderr)
                self.assertIn(hashlib.sha256(b"archive").hexdigest(), valid.stdout)
                self.sig.write_text(self.sig.read_text().replace(self.key_id, "0000000000000000"))
                self.assertNotEqual(self.verify_powershell(shell, edition).returncode, 0)
                self.write_signed_manifest()
                self.sig.write_text(self.sig.read_text().rstrip()[:-1] + ',"extra":1}\n')
                self.assertNotEqual(self.verify_powershell(shell, edition).returncode, 0)
                self.write_signed_manifest()
                self.checksums.write_bytes((hashlib.sha256(b"other").hexdigest() + "  " + ARCHIVE + "\n").encode())
                self.assertNotEqual(self.verify_powershell(shell, edition).returncode, 0)
                self.write_signed_manifest()
                other = self.root / "other-powershell.pem"
                run("openssl", "genpkey", "-algorithm", "Ed25519", "-out", str(other))
                other_sig = self.root / "other-powershell.sig"
                run("openssl", "pkeyutl", "-sign", "-inkey", str(other), "-rawin",
                    "-in", str(self.checksums), "-out", str(other_sig))
                envelope = {"v": 1, "key_id": self.key_id,
                            "sig": base64.b64encode(other_sig.read_bytes()).decode()}
                self.sig.write_text(json.dumps(envelope, separators=(",", ":")) + "\n")
                self.assertNotEqual(self.verify_powershell(shell, edition).returncode, 0)

    def test_powershell_rfc8032_vectors_and_published_manifest(self):
        interpreters = self.powershell_interpreters()
        source = (SCRIPT.parent.parent / "install.ps1").read_text()
        source = source[source.index('# Ed25519 verification for Windows PowerShell 5.1.'):source.index('# Colors for output')]
        vectors = [
            ("d75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a", "",
             "e5564300c360ac729086e2cc806e828a84877f1eb8e5d974d873e065224901555fb8821590a33bacc61e39701cf9b46bd25bf5f0595bbe24655141438e7a100b"),
            ("3d4017c3e843895a92b70aa74d1b7ebc9c982ccf2ec4968cc0cd55f12af4660c", "72",
             "92a009a9f0d4cab8720e820b5f642540a2b27b5416503f8fb3762223ebdb69da085ac1e43e15996e458f3613d0f11d8c387b2eaeb4302aeeb00d291612bb0c00"),
            ("fc51cd8e6218a1a38da47ed00230f0580816ed13ba3303ac5deb911548908025", "af82",
             "6291d657deec24024827e69c3abe01a30ce548a284743a445e3680d7db5ac3ac18ff9b538d16f290ae67f760984dc6594a7c15e9716ed28dc027beceea1ec40a"),
        ]
        order = 2**252 + 27742317777372353535851937790883648493
        prime = 2**255 - 19
        cases = [(bytes.fromhex(pub), bytes.fromhex(msg), bytes.fromhex(sig), True)
                 for pub, msg, sig in vectors]
        pub, msg, sig = cases[0][:3]
        cases.extend([
            (pub, msg, sig[:32] + (int.from_bytes(sig[32:], "little") + order).to_bytes(32, "little"), False),
            (pub, msg, prime.to_bytes(32, "little") + sig[32:], False),
        ])
        identity = b"\x01" + b"\x00" * 31
        zero = b"\x00" * 32
        noncanonical_identity = (prime + 1).to_bytes(32, "little")
        invalid_identity_sign = identity[:31] + b"\x80"
        cases.extend([
            (identity, b"", noncanonical_identity + zero, False),
            (noncanonical_identity, b"", identity + zero, False),
            (identity, b"", invalid_identity_sign + zero, False),
        ])
        fixture = SCRIPT.parent / "testdata" / "release_v2.260.0"
        envelope = json.loads((fixture / "checksums.txt.sig").read_text())
        published_key = base64.b64decode("rTLR1+BJtYKtxOJJan2OUod9xZNl9F3nbPyAf0np0n8=")
        cases.append((published_key, (fixture / "checksums.txt").read_bytes(),
                      base64.b64decode(envelope["sig"]), True))
        lines = [source]
        for index, (public, message, signature, expected) in enumerate(cases):
            encoded = [base64.b64encode(value).decode() for value in (message, signature, public)]
            lines.append(
                f"if ((Test-Ed25519Signature ([Convert]::FromBase64String('{encoded[0]}')) "
                f"([Convert]::FromBase64String('{encoded[1]}')) "
                f"([Convert]::FromBase64String('{encoded[2]}'))) -ne ${str(expected).lower()}) "
                f"{{ throw 'signature case {index} failed' }}\n"
            )
        helper = self.root / "vectors.ps1"
        for shell, edition in interpreters:
            with self.subTest(edition=edition):
                helper.write_text(self.powershell_edition_check(edition) + "\n".join(lines))
                result = subprocess.run([shell, "-NoProfile", "-NonInteractive", "-File", str(helper)],
                                        capture_output=True, text=True)
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)


if __name__ == "__main__":
    unittest.main()
