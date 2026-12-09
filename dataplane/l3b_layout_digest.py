import hashlib
import struct
import sys
from pathlib import Path

from elftools.elf.elffile import ELFFile


def main():
    object_path, header_path = map(Path, sys.argv[1:])
    with object_path.open("rb") as stream:
        elf = ELFFile(stream)
        section = elf.get_section_by_name(".l3b_layout")
        if section is None or not section.data() or section.data_size % 8:
            raise ValueError("invalid l3b layout word section")
        words = struct.iter_unpack("<Q" if elf.little_endian else ">Q", section.data())
        digest = hashlib.sha256(b"".join(struct.pack(">Q", word) for (word,) in words))
    octets = ", ".join(f"0x{byte:02x}" for byte in digest.digest())
    header_path.write_text(f"#define L3B_DATAPLANE_LAYOUT_DIGEST {{{octets}}}\n", encoding="ascii")


if __name__ == "__main__":
    main()
