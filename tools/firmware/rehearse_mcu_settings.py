"""Exercise interrupted settings saves using synthetic pages in memory."""

import binascii
import json
import struct

PAGE_BYTES = 2048
WORD_BYTES = 4
PAYLOAD_BYTES = 172
STOCK_SAVE_BYTES = 704
MARKER_OFFSET = 0x11
MARKER = 0x53
ERASED_WORD = b"\xff" * WORD_BYTES
COMMIT_WORD = b"CMIT"


def erased_page() -> bytearray:
    return bytearray(b"\xff" * PAGE_BYTES)


def program_word(page: bytearray, offset: int, word: bytes) -> None:
    if offset % WORD_BYTES or not 0 <= offset <= PAGE_BYTES - WORD_BYTES:
        raise ValueError("word offset outside aligned flash page")
    if len(word) != WORD_BYTES or page[offset:offset + WORD_BYTES] != ERASED_WORD:
        raise ValueError("program requires a full word at an erased address")
    page[offset:offset + WORD_BYTES] = word


def apply_words(page: bytearray, data: bytes, count: int) -> None:
    for offset in range(0, count * WORD_BYTES, WORD_BYTES):
        program_word(page, offset, data[offset:offset + WORD_BYTES])


def record(generation: int, payload: bytes) -> bytes:
    if len(payload) != PAYLOAD_BYTES:
        raise ValueError("unexpected settings length")
    body = struct.pack("<I", generation) + payload
    return body + struct.pack("<I", binascii.crc32(body)) + COMMIT_WORD


def recover(page: bytearray) -> tuple[int, bytes] | None:
    body_end = WORD_BYTES + PAYLOAD_BYTES
    body = page[:body_end]
    crc, commit = struct.unpack_from("<I4s", page, body_end)
    if commit != COMMIT_WORD or crc != binascii.crc32(body):
        return None
    return struct.unpack_from("<I", body)[0], bytes(body[WORD_BYTES:])


def boot(pages: tuple[bytearray, bytearray]) -> tuple[int, bytes] | None:
    valid = [entry for page in pages if (entry := recover(page)) is not None]
    return max(valid, key=lambda entry: entry[0], default=None)


def require(condition: bool, message: str) -> None:
    if not condition:
        raise RuntimeError(message)


def rehearse() -> dict:
    old_payload = bytes([0x35]) * PAYLOAD_BYTES
    new_payload = bytearray([0x19] * PAYLOAD_BYTES)
    new_payload[MARKER_OFFSET] = MARKER
    new_payload = bytes(new_payload)
    stock_image = new_payload + bytes([0x26]) * (STOCK_SAVE_BYTES - PAYLOAD_BYTES)
    stock_word_count = len(stock_image) // WORD_BYTES

    partial_accepted = 0
    for words in range(stock_word_count + 1):
        stock = erased_page()
        apply_words(stock, stock_image, words)
        marker_accepted = stock[MARKER_OFFSET] == MARKER
        partial_record = stock[:PAYLOAD_BYTES] != new_payload
        partial_accepted += marker_accepted and partial_record
    require(partial_accepted == 38, "stock marker window differs")

    previous = erased_page()
    old_record = record(9, old_payload)
    apply_words(previous, old_record, len(old_record) // WORD_BYTES)
    reusable = erased_page()
    stale_record = record(8, bytes(PAYLOAD_BYTES))
    apply_words(reusable, stale_record, len(stale_record) // WORD_BYTES)
    erase_boundaries = len(stale_record) // WORD_BYTES + 1
    for words in range(erase_boundaries):
        interrupted_erase = reusable.copy()
        erased_bytes = words * WORD_BYTES
        interrupted_erase[:erased_bytes] = b"\xff" * erased_bytes
        require(boot((previous, interrupted_erase)) == (9, old_payload),
                f"wrong record after erasing {words} stale words")

    candidate = record(10, new_payload)
    candidate_words = len(candidate) // WORD_BYTES
    for words in range(candidate_words + 1):
        replacement = erased_page()
        apply_words(replacement, candidate, words)
        expected = (9, old_payload) if words < candidate_words else (10, new_payload)
        require(boot((previous, replacement)) == expected, f"wrong record after {words} words")

    # Cut the commit write after one, two or three bytes.
    for written_bytes in range(1, WORD_BYTES):
        replacement = erased_page()
        apply_words(replacement, candidate, candidate_words - 1)
        commit_offset = len(candidate) - WORD_BYTES
        replacement[commit_offset:commit_offset + written_bytes] = COMMIT_WORD[:written_bytes]
        require(boot((previous, replacement)) == (9, old_payload), "torn commit selected")

    # Corrupt the committed payload while leaving its commit marker intact.
    replacement[commit_offset:len(candidate)] = COMMIT_WORD
    replacement[WORD_BYTES] ^= 1
    require(boot((previous, replacement)) == (9, old_payload), "CRC failure selected")

    return {
        "scope": "Synthetic flash pages in memory",
        "page_bytes": PAGE_BYTES,
        "program_word_bytes": WORD_BYTES,
        "stock_word_boundary_states_checked": stock_word_count + 1,
        "stock_marker_accepted_incomplete_settings_states": partial_accepted,
        "candidate_word_boundary_states_checked_after_erase": candidate_words + 1,
        "candidate_synthetic_erase_prefix_states_checked": erase_boundaries,
        "candidate_torn_commit_cases_passed": WORD_BYTES - 1,
        "candidate_corrupt_payload_rejected": True,
        "physical_speaker_tested": False,
    }


if __name__ == "__main__":
    print(json.dumps(rehearse(), indent=2))
