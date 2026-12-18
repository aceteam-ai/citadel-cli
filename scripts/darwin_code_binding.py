"""Bound a signed Darwin executable to the original CI executable.

This structural check complements Apple's native signature assessment on the
Mac. It never treats a CMS blob or a receipt field as proof of code identity.
"""

import hashlib
import struct


class Refused(Exception):
    """A fixed refusal for an untrusted Mach-O input."""


def require(condition, reason):
    if not condition:
        raise Refused(reason)

MAX_BINARY = 512 << 20
MAX_SIGNATURE = 16 << 20


def _read(file, size, offset, count):
    require(0 <= offset <= size and 0 <= count <= size - offset,
            'Mach-O extent is invalid')
    file.seek(offset)
    data = file.read(count)
    require(len(data) == count, 'Mach-O data is truncated')
    return data


def _layout(file, size, arch, *, signed):
    require(32 <= size <= MAX_BINARY, 'unsupported Mach-O input')
    header = _read(file, size, 0, 32)
    magic, cpu, _, kind, count, extent, _, _ = struct.unpack('<8I', header)
    require(magic == 0xfeedfacf and cpu == {'amd64': 0x1000007,
            'arm64': 0x100000c}[arch] and kind == 2,
            'unsupported Mach-O executable')
    require(0 < count <= 4096 and count * 8 <= extent <= 1 << 20,
            'Mach-O load-command bound exceeded')
    commands = _read(file, size, 32, extent)
    rows = []
    signature = None
    cursor = 0
    for _ in range(count):
        require(cursor + 8 <= extent, 'Mach-O command is truncated')
        command, length = struct.unpack_from('<II', commands, cursor)
        require(length >= 8 and length % 8 == 0 and length <= extent - cursor,
                'Mach-O command length is invalid')
        position = 32 + cursor
        rows.append((command, length, position))
        if command == 0x1d:
            require(signature is None and length == 16,
                    'ambiguous Mach-O signature command')
            signature = struct.unpack_from('<II', commands, cursor + 8)
        cursor += length
    require(cursor == extent, 'Mach-O load commands are inconsistent')
    if signed:
        require(signature is not None, 'Mach-O signature is missing')
    if signature is not None:
        offset, length = signature
        require(offset >= 32 + extent and 0 < length <= MAX_SIGNATURE
                and offset + length == size,
                'Mach-O signature bound exceeded')
    return rows, signature, extent


def _verify_page_hashes(file, size, signature):
    offset, length = signature
    blob = _read(file, size, offset, length)
    require(len(blob) >= 12, 'Mach-O signature is truncated')
    magic, used, slots = struct.unpack_from('>3I', blob)
    require(magic == 0xfade0cc0 and 0 < slots <= 64
            and 12 + slots * 8 <= used <= len(blob),
            'invalid Mach-O signature container')
    directories = 0
    for index in range(slots):
        kind, start = struct.unpack_from('>II', blob, 12 + index * 8)
        if kind != 0 and not 0x1000 <= kind < 0x1005:
            continue
        directories += 1
        require(start <= used - 52, 'invalid Mach-O code directory')
        magic, total, version, _, hashes, _, _, pages, limit = struct.unpack_from(
            '>9I', blob, start)
        require(magic == 0xfade0c02 and 52 <= total <= used - start,
                'invalid Mach-O code directory')
        hash_size, hash_type, _, page_shift = struct.unpack_from('>4B', blob, start + 36)
        algorithms = {1: (hashlib.sha1, 20), 2: (hashlib.sha256, 32),
                      3: (hashlib.sha256, 20), 4: (hashlib.sha384, 48)}
        require(hash_type in algorithms and hash_size == algorithms[hash_type][1]
                and page_shift <= 20,
                'unsupported Mach-O hash layout')
        if version >= 0x20300:
            require(total >= 64, 'invalid Mach-O code directory')
            limit = struct.unpack_from('>Q', blob, start + 56)[0] or limit
        page_size = 1 << page_shift if page_shift else limit
        require(32 <= limit <= offset and page_size > 0
                and pages == (limit + page_size - 1) // page_size
                and hashes >= 52 and hashes + pages * hash_size <= total,
                'Mach-O code hash bounds are invalid')
        for slot in range(pages):
            start_byte = slot * page_size
            remaining = min(page_size, limit - start_byte)
            digest = algorithms[hash_type][0]()
            file.seek(start_byte)
            while remaining:
                block = file.read(min(65536, remaining))
                require(block, 'Mach-O code page is truncated')
                digest.update(block)
                remaining -= len(block)
            expected = blob[start + hashes + slot * hash_size:
                            start + hashes + (slot + 1) * hash_size]
            require(digest.digest()[:hash_size] == expected,
                    'Mach-O code page differs from its CodeDirectory')
    require(directories > 0, 'Mach-O code directory is missing')


def _compare_code(original, original_size, signed, signed_size, old, new):
    old_rows, old_sig, old_extent = old
    new_rows, new_sig, new_extent = new
    old_prefix = [row for row in old_rows if row[0] != 0x1d]
    new_prefix = [row for row in new_rows if row[0] != 0x1d]
    require(old_prefix == new_prefix, 'signed Mach-O load commands changed')
    if old_sig is None:
        require(new_rows[-1][0] == 0x1d and new_extent == old_extent + 16
                and original_size <= new_sig[0],
                'signed Mach-O layout changed')
    else:
        require(len(old_rows) == len(new_rows) and old_extent == new_extent
                and old_sig[0] == new_sig[0],
                'signed Mach-O layout changed')
    limit = old_sig[0] if old_sig else original_size
    require(limit <= new_sig[0], 'signed Mach-O layout changed')
    mutable = [(16, 24)]
    linkedit = 0
    for kind, _, position in new_rows:
        if kind == 0x1d:
            mutable.append((position, position + 16) if old_sig is None
                           else (position + 8, position + 16))
        elif kind == 0x19 and _read(signed, signed_size, position + 8, 16).split(b'\0', 1)[0] == b'__LINKEDIT':
            linkedit += 1
            old_vmsize, old_fileoff, old_filesize = struct.unpack(
                '<QQQ', _read(original, original_size, position + 32, 24))
            new_vmsize, new_fileoff, new_filesize = struct.unpack(
                '<QQQ', _read(signed, signed_size, position + 32, 24))
            require(old_fileoff == new_fileoff
                    and old_fileoff + old_filesize == original_size
                    and new_fileoff + new_filesize == signed_size
                    and old_vmsize >= old_filesize and new_vmsize >= new_filesize,
                    'signed Mach-O linkedit layout changed')
            mutable.extend(((position + 32, position + 40),
                            (position + 48, position + 56)))
    require(linkedit == 1, 'Mach-O linkedit segment is missing or ambiguous')
    mutable.sort()
    for begin, end in mutable:
        require(end <= new_sig[0], 'signed Mach-O layout changed')
        if old_sig is None and begin >= 32 + old_extent:
            require(_read(original, original_size, begin, end - begin) == bytes(end - begin),
                    'CI Mach-O has nonzero command slack')
    cursor = 0
    for begin, end in mutable + [(limit, limit)]:
        if cursor < begin:
            remaining = min(begin, limit) - cursor
            original.seek(cursor)
            signed.seek(cursor)
            while remaining > 0:
                count = min(65536, remaining)
                require(original.read(count) == signed.read(count),
                        'signed Darwin code differs from CI')
                remaining -= count
        cursor = max(cursor, end)
    if limit < new_sig[0]:
        signed.seek(limit)
        remaining = new_sig[0] - limit
        while remaining:
            block = signed.read(min(65536, remaining))
            require(block and not any(block), 'signed Darwin code differs from CI')
            remaining -= len(block)


def verify(original, original_size, signed, signed_size, arch, expected_team, notary):
    """Refuse changed code, changed layout, unpinned team or invalid page hashes."""
    try:
        team = notary.macho_signature(signed, signed_size, arch)
    except notary.Refused:
        raise Refused('Darwin Mach-O signature metadata refused') from None
    require(team == expected_team, 'Darwin signing team differs from local pin')
    old = _layout(original, original_size, arch, signed=False)
    new = _layout(signed, signed_size, arch, signed=True)
    _verify_page_hashes(signed, signed_size, new[1])
    _compare_code(original, original_size, signed, signed_size, old, new)
