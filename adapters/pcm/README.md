# Own C PCM fixture

`fixture.c` is independently authored protocol/test infrastructure, not vendor
code, an audio driver or a Shairport plugin. It connects to one private Unix
socket, consumes bounded sample blocks and releases a null output. No device
opens, shell hooks, TCP listener, background service or hardware timing.

Read ../../docs/PCM-BOUNDARY.md. The same trusted Linux AMD64 receiver-build image
provides ARM GCC, native GCC, qemu-arm and modern ARMhf libraries; use its verified
immutable image ID from receiver-supervision-validation-2026-11-02.json. These
tools/libraries are a lab environment, not the speaker target sysroot.

Build with no additional packages inside a network-none, read-only disposable
container, mounting source read-only and an otherwise empty output directory:

```sh
arm-linux-gnueabihf-gcc -std=c11 -Wall -Wextra -Werror -Wconversion -Wshadow \
  -O2 -fstack-protector-strong -D_FORTIFY_SOURCE=2 \
  -o /adapters/pcm-fixture /inputs/fixture.c
gcc -std=c11 -Wall -Wextra -Werror -Wconversion -Wshadow \
  -O1 -g -fsanitize=address,undefined -fno-omit-frame-pointer \
  -o /adapters/pcm-fixture-asan /inputs/fixture.c
```

From the native repository, build Go tools/tests into ignored build/:

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 go build -trimpath \
  -o build/pcmprobe-linux-armv7 ./tools/pcmprobe
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 go test -c -trimpath \
  -o build/arm-pcm.test ./internal/pcm
```

Runtime mounts must put the Go probe/test at `/inputs/pcmprobe` and
`/inputs/arm-pcm.test`, C binaries at `/adapters/pcm-fixture` and
`/adapters/pcm-fixture-asan`, and fixture_adversarial.py from tools/pcmprobe at
`/inputs/fixture_adversarial.py`. Inputs/adapters are read-only at runtime.
Use `--rm`, a unique owned container name, `--network none --read-only
--cap-drop ALL --security-opt no-new-privileges --user 65534:65534
--pids-limit 96 --memory 512m --cpus 1 --tmpfs /tmp:rw,noexec,nosuid,size=16m`.
Do not mount audio or other devices, host sockets or production files.

Run each separately, using an external bounded timeout and exact named-container
cleanup after an interrupted client:

```sh
/usr/bin/qemu-arm -cpu cortex-a9 /inputs/arm-pcm.test -test.v -test.timeout=45s
/usr/bin/qemu-arm -cpu cortex-a9 /inputs/pcmprobe
python3 /inputs/fixture_adversarial.py
```

No binfmt handler is needed. The Go ARM probe invokes the C ARM fixture through
qemu-arm explicitly and supervises its owned process. Normal, refused-release,
exit-after-write and truncated-reply modes are fixture failure scenarios only.
The native sanitizer run is AMD64 C evidence, separate from ARM execution.
The Go probe also runs four source-controller cases using synthetic registered
producer/session hooks and this real C null output: ordered handover, refused
drain, explicit owned cleanup after loss and early loss before a Start reply.
Build/run the internal/source and internal/playback ARM test executables the same
way as internal/pcm. See ../../docs/PLAYBACK-ADAPTER.md. These hooks are not actual
Shairport/Cast media/session integration or physical output acceptance.
The remote orchestration verified binary upload hashes, compiler warnings as
errors, ELF architecture/symbols, exact runtime outputs, container/temp-file
absence and VM900 remaining stopped. Preserve raw local logs and publish bounded
parsed results/hashes; no proprietary or per-device data belongs in the fixture.
