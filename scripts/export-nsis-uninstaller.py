"""Copy NSIS's generated uninstaller into the private Windows stage directory.

NSIS passes its temporary executable as an argument to !uninstfinalize. The
destination comes from the stage environment, not from a shell command line.
"""

import os
import pathlib
import shutil
import sys


MAX_PE = 512 << 20


def main():
    if len(sys.argv) != 2:
        return 2
    destination = pathlib.Path(os.environ.get('CITADEL_NSIS_EXPORT', ''))
    if not destination.is_absolute():
        return 2
    try:
        source = pathlib.Path(sys.argv[1])
        if not source.is_file() or not 0 < source.stat().st_size <= MAX_PE:
            return 2
        with source.open('rb') as handle, destination.open('xb') as output:
            shutil.copyfileobj(handle, output, 65536)
        return 0
    except OSError:
        return 2


if __name__ == '__main__':
    sys.exit(main())
