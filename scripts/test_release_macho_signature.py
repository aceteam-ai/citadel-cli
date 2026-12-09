"""Synthetic structure-only Mach-O fixtures. No real signature or key is used."""

import importlib.util
import io
import pathlib
import struct
import unittest

spec = importlib.util.spec_from_file_location('notary_parser', pathlib.Path(__file__).with_name('notarize_draft.py'))
notary = importlib.util.module_from_spec(spec)
spec.loader.exec_module(notary)


def signed_macho(arch='arm64', team='TESTTEAM01', *, flags=0x10000, cms=True, alternate=None, cd_version=0x20500):
    """Layout fixture only: zero code hashes and a dummy CMS slot are intentional."""
    def directory(team):
        identity = b'citadel\0'
        team = team.encode('ascii') + b'\0'
        header_size = {0x20200: 52, 0x20300: 64, 0x20400: 88, 0x20500: 96, 0x20600: 108}[cd_version]
        head = bytearray(header_size)
        hash_offset = header_size + len(identity) + len(team)
        struct.pack_into('>9I', head, 0, 0xfade0c02, hash_offset + 32, cd_version,
                         flags, hash_offset, header_size, 0, 1, 64)
        struct.pack_into('>4B', head, 36, 32, 2, 0, 12)
        struct.pack_into('>I', head, 48, header_size + len(identity))
        return bytes(head) + identity + team + bytes(32)
    slots = [(0, directory(team))]
    if alternate is not None:
        slots.append((0x1000, directory(alternate)))
    if cms:
        slots.append((0x10000, struct.pack('>II', 0xfade0b01, 13) + b'\x30\x03\x02\x01\x00'))
    start = 12 + 8 * len(slots)
    indexes, blobs = bytearray(), bytearray()
    for kind, blob in slots:
        indexes.extend(struct.pack('>II', kind, start + len(blobs)))
        blobs.extend(blob)
    signature = struct.pack('>III', 0xfade0cc0, start + len(blobs), len(slots)) + indexes + blobs
    cpu = {'amd64': 0x1000007, 'arm64': 0x100000c}[arch]
    header = struct.pack('<8I', 0xfeedfacf, cpu, 0, 2, 1, 16, 0, 0)
    return header + struct.pack('<4I', 0x1d, 16, 64, len(signature)) + bytes(16) + signature


class MachOSignatureTests(unittest.TestCase):
    def parse(self, raw, arch='arm64'):
        return notary.macho_signature(io.BytesIO(raw), len(raw), arch)

    def test_both_thin_architectures_and_matching_alternate(self):
        for arch in ('amd64', 'arm64'):
            self.assertEqual(self.parse(signed_macho(arch), arch), 'TESTTEAM01')
        self.assertEqual(self.parse(signed_macho(alternate='TESTTEAM01')), 'TESTTEAM01')

    def test_supported_header_versions_and_reordered_indexes(self):
        for version in (0x20200, 0x20300, 0x20400, 0x20500, 0x20600):
            self.assertEqual(self.parse(signed_macho(cd_version=version)), 'TESTTEAM01')
        raw = bytearray(signed_macho())
        raw[76:92] = raw[84:92] + raw[76:84]
        self.assertEqual(self.parse(raw), 'TESTTEAM01')
        raw = bytearray(signed_macho())
        struct.pack_into('>I', raw, 92 + 32, 0xffffffff)
        struct.pack_into('>Q', raw, 92 + 56, 64)
        self.assertEqual(self.parse(raw), 'TESTTEAM01')

    def test_nonterminated_team_and_invalid_hash_size_refuse(self):
        for index, value in ((92 + 104 + 10, ord('X')), (92 + 36, 31)):
            raw = bytearray(signed_macho())
            raw[index] = value
            with self.subTest(index=index), self.assertRaises(notary.Refused):
                self.parse(raw)

    def test_binary_size_limit_refuses_before_read(self):
        class NoRead:
            def read(self, *_):
                raise AssertionError('oversized binary was read')
        with self.assertRaises(notary.Refused):
            notary.macho_signature(NoRead(), (512 << 20) + 1, 'arm64')

    def test_ad_hoc_missing_cms_wrong_arch_and_conflicting_teams_refuse(self):
        for raw in (signed_macho(flags=0x10002), signed_macho(cms=False),
                    signed_macho('amd64'), signed_macho(alternate='OTHERTEAM1'),
                    signed_macho(flags=0), signed_macho(team='short')):
            with self.subTest(raw=raw[:16]), self.assertRaises(notary.Refused):
                self.parse(raw)

    def test_truncated_or_non_macho_inputs_refuse(self):
        raw = signed_macho()
        for malformed in (b'', b'not an executable', b'\xca\xfe\xba\xbe' + bytes(64),
                          raw[:31], raw[:47], raw[:-1]):
            with self.subTest(size=len(malformed)), self.assertRaises(notary.Refused):
                self.parse(malformed)

    def test_malformed_load_command_and_signature_bounds_refuse(self):
        for offset, fmt, value in ((16, '<I', 4097), (20, '<I', 1 << 21),
                                   (36, '<I', 0), (36, '<I', 17),
                                   (40, '<I', 32), (44, '<I', 1 << 25),
                                   (64, '>I', 0), (68, '>I', 0xffffffff),
                                   (72, '>I', 65), (80, '>I', 12)):
            raw = bytearray(signed_macho())
            struct.pack_into(fmt, raw, offset, value)
            with self.subTest(offset=offset, value=value), self.assertRaises(notary.Refused):
                self.parse(raw)

    def test_code_directory_bad_offsets_version_and_hash_table_refuse(self):
        # Primary directory starts at file 64 + superblob header/index 28.
        cd = 92
        for offset, value in ((8, 0x20700), (16, 0), (16, 99999), (20, 0), (28, 99999),
                              (32, 31), (44, 1), (48, 0), (48, 99999)):
            raw = bytearray(signed_macho())
            struct.pack_into('>I', raw, cd + offset, value)
            with self.subTest(offset=offset), self.assertRaises(notary.Refused):
                self.parse(raw)

    def test_duplicate_and_overlapping_signature_slots_refuse(self):
        for kind, offset in ((0, 175), (0x10000, 28)):
            raw = bytearray(signed_macho())
            struct.pack_into('>II', raw, 64 + 20, kind, offset)
            with self.subTest(kind=kind), self.assertRaises(notary.Refused):
                self.parse(raw)
        raw = bytearray(signed_macho())
        # A plausible CMS wrapper hidden inside the code-hash bytes must not
        # count as a separate signing blob, even though its own header fits.
        raw[64 + 143:64 + 156] = raw[64 + 175:64 + 188]
        struct.pack_into('>I', raw, 64 + 24, 143)
        with self.assertRaises(notary.Refused):
            self.parse(raw)

    def test_duplicate_signature_command_and_empty_cms_refuse(self):
        original = signed_macho()
        header = bytearray(original[:32])
        struct.pack_into('<2I', header, 16, 2, 32)
        command = struct.pack('<4I', 0x1d, 16, 80, len(original) - 64)
        duplicated = header + command + command + bytes(16) + original[64:]
        empty = bytearray(original)
        struct.pack_into('>I', empty, 64 + 175 + 4, 8)
        for raw in (duplicated, empty):
            with self.assertRaises(notary.Refused):
                self.parse(raw)


if __name__ == '__main__':
    unittest.main()
