"""Compile the two NSIS passes with synthetic signed PE inputs, without keys."""

import importlib.util
import os
import pathlib
import shutil
import struct
import subprocess
import sys
import tempfile
import unittest


ROOT = pathlib.Path(__file__).resolve().parent.parent
SPEC = importlib.util.spec_from_file_location(
    'windows_sign_fixtures', ROOT / 'scripts/test_release_windows_sign.py'
)
FIXTURES = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(FIXTURES)


def synthetic_sign(data):
    """Attach a test certificate table to either PE32 or PE32+ bytes."""
    patched = bytearray(data)
    header = struct.unpack_from('<I', patched, 0x3c)[0]
    optional = header + 24
    magic = struct.unpack_from('<H', patched, optional)[0]
    directories = 96 if magic == 0x10b else 112 if magic == 0x20b else None
    if directories is None:
        raise AssertionError('NSIS emitted an unsupported PE format')
    while len(patched) % 8:
        patched.append(0)
    certificate = struct.pack('<IHH', 24, 0x200, 2) + b'\x30\x82' + bytes(14)
    struct.pack_into('<2I', patched, optional + directories + 32,
                     len(patched), len(certificate))
    patched.extend(certificate)
    return bytes(patched)


class NSISPackagingTests(unittest.TestCase):
    def run_packaging_command(self, argv, **kwargs):
        result = subprocess.run(argv, cwd=ROOT, capture_output=True, **kwargs)
        if result.returncode:
            output = (result.stdout + result.stderr).decode('utf-8', errors='replace')
            self.fail(f'{pathlib.Path(argv[0]).name} failed: {output[-2000:]}')

    @unittest.skipUnless(shutil.which('pwsh'), 'PowerShell is installed by CI')
    def test_upgrade_preserves_running_state_and_image_scope(self):
        with tempfile.TemporaryDirectory(prefix='citadel-upgrade-test-') as temporary:
            self.run_packaging_command([
                shutil.which('pwsh'), '-NoProfile', '-NonInteractive', '-File',
                str(ROOT / 'windows/test-upgrade.ps1'), '-Work', temporary,
            ])

    def test_export_helper_copies_only_to_a_new_destination(self):
        with tempfile.TemporaryDirectory(prefix='citadel-nsis-export-test-') as temporary:
            work = pathlib.Path(temporary)
            source = work / 'generated.exe'
            destination = work / 'Uninstall.exe'
            source.write_bytes(b'generated uninstaller')
            environment = dict(os.environ, CITADEL_NSIS_EXPORT=str(destination))
            command = [sys.executable, '-I', '-B',
                       str(ROOT / 'scripts/export-nsis-uninstaller.py'), str(source)]
            subprocess.run(command, cwd=ROOT, env=environment, check=True, capture_output=True)
            self.assertEqual(destination.read_bytes(), source.read_bytes())
            repeated = subprocess.run(command, cwd=ROOT, env=environment, capture_output=True)
            self.assertEqual(repeated.returncode, 2)

    @unittest.skipUnless(shutil.which('makensis') and shutil.which('7z'),
                         'NSIS and 7-Zip are installed by CI')
    def test_signed_inputs_survive_setup_packaging(self):
        for desktop in (False, True):
            with self.subTest(desktop=desktop):
                self.check_setup_packaging(desktop)

    def check_setup_packaging(self, desktop):
        makensis = shutil.which('makensis')
        seven_zip = shutil.which('7z')
        with tempfile.TemporaryDirectory(prefix='citadel-nsis-test-') as temporary:
            work = pathlib.Path(temporary)
            signed_cli = work / 'citadel.exe'
            signed_cli.write_bytes(FIXTURES.pe(b'citadel', signed=True))
            uninstaller = work / 'Uninstall.exe'
            environment = dict(os.environ, TMPDIR=str(work), CITADEL_NSIS_EXPORT=str(uninstaller))
            first = work / 'export-setup.exe'
            common = [f'-DSOURCE_EXE={signed_cli}', '-DVERSION=0.0.0']
            app = work / 'app.exe'
            app.write_bytes(FIXTURES.pe(b'desktop', signed=True))
            if desktop:
                common.append(f'-DDESKTOP_EXE={app}')
            self.run_packaging_command(
                [makensis, '-V2', f'-DOUTPUT_FILE={first}', *common,
                 '-DEXPORT_UNINSTALLER', 'windows/installer.nsi'],
                env=environment,
            )
            self.assertTrue(uninstaller.is_file())
            # The fixture adds a synthetic Authenticode certificate table. It
            # does not contact a signer or claim a verified real signature.
            uninstaller.write_bytes(synthetic_sign(uninstaller.read_bytes()))
            with uninstaller.open('rb') as source:
                self.assertIsNotNone(FIXTURES.windows.pe_certificate_table(
                    source, uninstaller.stat().st_size))
            final = work / 'setup.exe'
            self.run_packaging_command(
                [makensis, '-V2', f'-DOUTPUT_FILE={final}', *common,
                 f'-DSIGNED_UNINSTALLER={uninstaller}', 'windows/installer.nsi'],
                env=environment,
            )
            extracted = work / 'extracted'
            extracted.mkdir()
            self.run_packaging_command(
                [seven_zip, 'e', '-r', '-y', f'-o{extracted}', str(final),
                 'citadel-new.exe', 'upgrade.ps1', 'Uninstall.exe', 'citadel-desktop.exe'],
            )
            self.assertEqual((extracted / 'upgrade.ps1').read_bytes(),
                             (ROOT / 'windows/upgrade.ps1').read_bytes())
            packaged = extracted / 'citadel-desktop.exe'
            self.assertEqual(packaged.exists(), desktop)
            if desktop:
                self.assertEqual(packaged.read_bytes(), app.read_bytes())
            self.assertEqual((extracted / 'citadel-new.exe').read_bytes(), signed_cli.read_bytes())
            self.assertEqual((extracted / 'Uninstall.exe').read_bytes(), uninstaller.read_bytes())


if __name__ == '__main__':
    unittest.main()
