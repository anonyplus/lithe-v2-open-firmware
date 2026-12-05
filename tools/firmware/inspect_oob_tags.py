#!/usr/bin/env python3
"""Offline page/OOB inventory; marker layout and YAFFS validity are not inferred.

Only counts and page/block indexes are reported. No raw data, OOB bytes or
device identity is printed. This tool never contacts a speaker or writes images.
"""

import sys
import json
from pathlib import Path

PAGE_DATA = 4096
PAGE_OOB = 128
PAGE_TOTAL = PAGE_DATA + PAGE_OOB
PAGES_PER_BLOCK = 64


def inspect_raw_image(path: Path):
    size = path.stat().st_size
    if size == 0 or size % PAGE_TOTAL:
        raise ValueError("image must contain complete 4224-byte data/OOB pages")
    total_pages = size // PAGE_TOTAL
    marker_candidates = []
    non_ff_oob_pages = 0
    empty_pages = 0
    programmed_data_pages = 0
    all_ff_data = b"\xff" * PAGE_DATA
    all_ff_oob = b"\xff" * PAGE_OOB

    with open(path, "rb") as f:
        for p in range(total_pages):
            chunk = f.read(PAGE_TOTAL)
            if len(chunk) < PAGE_TOTAL:
                raise ValueError("image changed or was truncated while reading")
            data = chunk[:PAGE_DATA]
            oob = chunk[PAGE_DATA:]

            programmed_data_pages += data != all_ff_data
            non_ff_oob_pages += oob != all_ff_oob
            empty_pages += data == all_ff_data and oob == all_ff_oob
            # Retain the old heuristic explicitly as unverified. Actual BBM
            # positions/pages need the NAND/controller layout and an independent
            # MEMGETBADBLOCK map; tag/ECC data is not a bad-block marker.
            if p % PAGES_PER_BLOCK == 0 and oob[:2] != b"\xff\xff":
                marker_candidates.append(p // PAGES_PER_BLOCK)
        if f.read(1):
            raise ValueError("image grew while reading")
    return {
        "bytes": size,
        "pages": total_pages,
        "complete_blocks": total_pages // PAGES_PER_BLOCK,
        "partial_block_pages": total_pages % PAGES_PER_BLOCK,
        "all_ff_data_and_oob_pages": empty_pages,
        "non_ff_main_data_pages": programmed_data_pages,
        "non_ff_oob_pages": non_ff_oob_pages,
        "first_page_oob_prefix_non_ff_blocks": marker_candidates,
        "bad_block_layout_verified": False,
        "verified_bad_blocks": None,
        "yaffs_tags_decoded": False,
        "raw_ecc_disabled_proven": False,
        "bad_block_padding_excluded": False,
    }


if __name__ == "__main__":
    if len(sys.argv) != 2:
        sys.exit("Usage: inspect_oob_tags.py <RAW_IMAGE_FILE>")
    try:
        print(json.dumps(inspect_raw_image(Path(sys.argv[1])), indent=2))
    except (OSError, ValueError) as error:
        sys.exit(str(error))
