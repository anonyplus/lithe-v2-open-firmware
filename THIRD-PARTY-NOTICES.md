# Protocol and source provenance

The Go foundation is independently authored for this project. Its standard-library
dependencies are supplied by the verified official Go toolchain; no vendor shared
objects, firmware, Cast credentials or decompiled proprietary code are packaged.

V2 inner-settings field IDs/encodings follow the previously documented project
contracts and the existing `home-assistant/custom_components/lithe_v2/mcu.py`
adapter. That adapter cites Lithe's upstream integration for control definitions.
Do not mistake the field map for validation of physical effects or preset curves.

The test readbacks are sanitized six-byte setting frames from the original MCU
application's prior isolated Renode control run, identified by application SHA256
692e10ef7d228eabef7e0b23c936037e4f54b7522e01a738f9bc39b74d5cb995.
No firmware instructions, serial numbers, pairing records or network credentials
are included. New Go parsing is checked against those native responses and the
already implemented HA contract rather than copied proprietary pseudocode.

The PCM v1 wire format, Go gate/stream/ingress and C null-output fixture are
independently authored. They use explicit byte fields and standard Go/POSIX
interfaces; no vendor headers, HAL implementation or decompiled body is copied.
The fixture digest uses standard FNV-1a for synthetic-data checking only.

The isolated lab fetches/cross-builds official Shairport Sync and NQPTP. Neither
source nor binary is vendored here or linked into the Go service. The private
image retains fetched sources/notices. Shairport Sync revision
`0a34fbda83724cc06266aadcf7c88acc8fef4e7d` (5.6.2) has an MIT core
plus file-specific notices in its
[LICENSES](https://github.com/mikebrady/shairport-sync/blob/0a34fbda83724cc06266aadcf7c88acc8fef4e7d/LICENSES).
NQPTP revision `ab8fb67483411640fd7f1e193889482f2421c37c` (1.2.9)
contains the [GPLv2 licence](https://github.com/mikebrady/nqptp/blob/ab8fb67483411640fd7f1e193889482f2421c37c/LICENSE).
This records provenance, not a completed redistribution review. Debian, FFmpeg,
OpenSSL, Avahi, soxr, plist, sodium, gcrypt, QEMU and transitive dependencies need
a full corresponding-source/licence inventory before release. The lab records
packages and dynamic dependencies; see [receiver supervision](docs/RECEIVER-SUPERVISION.md).

The native media backend (`adapters/shairport/audio_native.c`) and its patch script are
independently authored. They use only public Shairport interfaces (`audio_output`,
`SPS_FORMAT_*` constants, `terminate_conn`) and copy no upstream body. The patch is
applied to a freshly fetched, pinned tree inside the private lab image; neither the
patched tree nor any upstream source is stored in this repository.

The isolated PTP lab uses Music Assistant's upstream cliairplay v0.5.9 release
as a separate sender process. The [upstream licence](https://github.com/music-assistant/airplay-cli/blob/0a58c239d5fb3cf8927b9707a71c6fe897266b6a/LICENSE)
is GPLv3. The release binary and source stay outside this repository.

Open Cast projects remain research candidates. The original private vendor vault
and packaged identity files remain outside this repository and exports.
