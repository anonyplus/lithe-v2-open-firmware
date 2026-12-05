# Native Shairport backend (media lab only)

`audio_native.c` is an independently authored `audio_output` backend for the pinned
Shairport Sync tree. It replaces the sound-card write with a private IPC frame so the
platform can own the session, not just the bytes.

It is **not** a drop-in binary and not a speaker component. It exists to make the audio
path testable with a null output, on loopback, without an audio device.

## What it implements

The Shairport vtable members that decide audio delivery and lifecycle:

| Member | Behaviour |
| --- | --- |
| `init` | requires `SPEAKER_NATIVE_NONCE` (32 hex chars) and `native.socket`; connects, then `Hello` |
| `get_configuration` / `configure` | accepts 1–8 channels, 8–192 kHz, S16LE / packed S24LE / S32LE only |
| `play` | batches frames (max 4096 or 16 KiB), preserves RTP and play time for timed audio |
| `flush` | reports the flush to the platform; it does not claim a hardware flush |
| `stop` | releases only the owning connection |
| `deinit` | stops and joins the polling thread, closes the socket |

Two members are deliberately `NULL`: `delay` and `stats`. There is no output device, so
there is no device latency to report, and inventing one would corrupt timing evidence.

## Why the patch is needed

The adapter is registered as `&audio_native` in upstream `audio.c`, added to
`Makefile.am`, and — the part that matters — `player.c` is patched so each of the 15
output callbacks is called with the **upstream connection number** of the session that
owns it:

```c
(speaker_native_connection((unsigned int)conn->connection_number), config.output->play(...))
```

Without that, a late cleanup from an old connection can stop a newer session's audio.
`patch_upstream.py` asserts the pinned commit, asserts each needle appears exactly once,
asserts exactly 15 substitutions, and writes pre/post SHA-256 for every patched file.

## Configuration

```toml
general = { output_backend = "native"; ... };
native  = { socket = "/tmp/sps-native/control.sock"; output_format = "S16_LE"; ... };
```

`init` also fails closed when the native handshake is rejected: `shairport.c` is patched
to `die()` rather than continue with a backend that cannot deliver audio.

## Build

The lab image does it:

```text
COPY audio_native.c /src/shairport-sync/audio_native.c
RUN python3 /opt/lab/patch_upstream.py && cd /src/shairport-sync && \
    autoreconf -fi && ./configure --host=arm-linux-gnueabihf ... --with-airplay-2 ...
```

The pinned tree is Shairport Sync commit `0a34fbda83724cc06266aadcf7c88acc8fef4e7d`.

## Verify without building

`../tools/receivers/media/check_contract.py` re-derives the header layout from the Go
codec and asserts the C backend, the patch script and the lab config agree on every
field, opcode, effect, callback name and format. It needs no compiler, receiver or audio
device, and it fails closed on drift.

## Limits

- No audio device is ever opened; the consumer is a null sink.
- Nothing here proves AirPlay 2 interoperability, scheduling, drift or audible timing.
- The adapter is not built for, or run on, a speaker. A target-compatible glibc 2.27
  build remains an open gate.
