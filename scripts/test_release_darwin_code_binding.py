"""Synthetic Mach-O layout tests. No Apple tools or signing key is used."""

import hashlib
import importlib.util
import io
import pathlib
import struct
import unittest


def load(name):
    spec = importlib.util.spec_from_file_location(name, pathlib.Path(__file__).with_name(name + '.py'))
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


binding = load('darwin_code_binding')
notary = load('notarize_draft')


def pair(arch='arm64'):
    """A CI binary with command slack and a structurally signed counterpart."""
    cpu = {'amd64': 0x1000007, 'arm64': 0x100000c}[arch]
    old = bytearray(256)
    struct.pack_into('<8I', old, 0, 0xfeedfacf, cpu, 0, 2, 1, 72, 0, 0)
    struct.pack_into('<II16s', old, 32, 0x19, 72, b'__LINKEDIT')
    struct.pack_into('<Q', old, 72, 256)
    new = bytearray(old)
    struct.pack_into('<II', new, 16, 2, 88)
    struct.pack_into('<4I', new, 104, 0x1d, 16, 256, 0)
    identity, team = b'citadel\0', b'TESTTEAM01\0'
    hashes = 96 + len(identity) + len(team)

    def signature(code_hash):
        directory = bytearray(hashes + 32)
        struct.pack_into('>9I', directory, 0, 0xfade0c02, len(directory),
                         0x20500, 0x10000, hashes, 96, 0, 1, 256)
        struct.pack_into('>4B', directory, 36, 32, 2, 0, 12)
        struct.pack_into('>I', directory, 48, 96 + len(identity))
        directory[96:96 + len(identity)] = identity
        directory[96 + len(identity):hashes] = team
        directory[hashes:] = code_hash
        cms = struct.pack('>II', 0xfade0b01, 13) + b'\x30\x03\x02\x01\x00'
        return (struct.pack('>III', 0xfade0cc0, 28 + len(directory) + len(cms), 2)
                + struct.pack('>II', 0, 28) + struct.pack('>II', 0x10000, 28 + len(directory))
                + directory + cms)

    blank = signature(bytes(32))
    struct.pack_into('<I', new, 116, len(blank))
    struct.pack_into('<Q', new, 64, len(blank))
    struct.pack_into('<Q', new, 80, len(blank))
    return bytes(old), bytes(new) + signature(hashlib.sha256(new).digest())


class DarwinCodeBindingTests(unittest.TestCase):
    def verify(self, original, signed, arch='arm64', team='TESTTEAM01'):
        binding.verify(io.BytesIO(original), len(original), io.BytesIO(signed), len(signed),
                       arch, team, notary)

    def test_ci_code_and_pinned_team_pass(self):
        for arch in ('arm64', 'amd64'):
            with self.subTest(arch=arch):
                self.verify(*pair(arch), arch=arch)

    def test_original_with_replaced_adhoc_signature_passes(self):
        _, signed = pair('arm64')
        original = bytearray(signed[:264])
        struct.pack_into('<I', original, 116, 8)
        struct.pack_into('<Q', original, 64, 8)
        struct.pack_into('<Q', original, 80, 8)
        self.verify(original, signed)

    def test_changed_code_hash_and_team_refuse(self):
        original, signed = pair()
        changed = bytearray(signed)
        changed[200] ^= 1
        with self.assertRaises(binding.Refused):
            self.verify(original, changed)
        changed = bytearray(signed)
        changed[-15] ^= 1
        with self.assertRaises(binding.Refused):
            self.verify(original, changed)
        with self.assertRaises(binding.Refused):
            self.verify(original, signed, team='OTHERTEAM1')

    def test_changed_original_and_command_slack_refuse(self):
        original, signed = pair('amd64')
        changed = bytearray(original)
        changed[200] ^= 1
        with self.assertRaises(binding.Refused):
            self.verify(changed, signed, arch='amd64')
        changed = bytearray(original)
        changed[104] = 1
        with self.assertRaises(binding.Refused):
            self.verify(changed, signed, arch='amd64')


if __name__ == '__main__':
    unittest.main()
