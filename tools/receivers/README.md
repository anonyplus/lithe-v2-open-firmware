# Isolated upstream ARM receiver lab

Build official Shairport Sync/NQPTP in a separate Docker image. No host services,
vendor code, speaker contact or audio devices. Read ../../docs/RECEIVER-SUPERVISION.md.

Dockerfile pins the base digest and fetches/checks out exact source commits.
Debian package repositories still move: this is not a hermetic/byte-identical
rebuild claim. Retain image ID, package manifest and binary hashes per run.
Fetched source/notices remain in the private lab image; nothing is vendored here.

From the repository root, with Docker and the validated Go toolchain available:

```sh
docker build --progress=plain -t speaker-native-receivers:armhf-lab tools/receivers
mkdir -p build/receiver-lab-inputs
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 go build -trimpath \
  -o build/receiver-lab-inputs/receiverprobe ./tools/receiverprobe
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 go test -c -trimpath \
  -o build/receiver-lab-inputs/arm-receiver.test ./internal/receiver
cp tools/receivers/probe_upstream.py build/receiver-lab-inputs/
```

The checked image uses Avahi UID101/GID102. Confirm with `docker run --rm
--network none --read-only --cap-drop ALL --entrypoint getent IMAGE_ID passwd
avahi` if rebuilding. Resolve the tag to an immutable IMAGE_ID before the run.
Create PRIVATE_LOG_DIRECTORY outside Git. Raw diagnostics can contain newly
generated pairing material; never publish raw JSON or include it in a report.

```sh
docker run --rm --name speaker-native-receivers-probe \
  --user 101:102 --network none --read-only --cap-drop ALL \
  --security-opt no-new-privileges --pids-limit 96 --memory 512m --cpus 1 \
  --tmpfs /tmp:rw,noexec,nosuid,size=16m \
  --tmpfs /run:rw,noexec,nosuid,size=8m,uid=101,gid=102 \
  --mount "type=bind,src=$PWD/build/receiver-lab-inputs,dst=/inputs,readonly" \
  --entrypoint python3 IMAGE_ID /inputs/probe_upstream.py \
  > PRIVATE_LOG_DIRECTORY/upstream-runtime.json
```

Use an external bounded timeout; remove only this named container after an
interrupted client. `--rm` removes a normally completed container. Verified
orchestration independently checks container/temp-file absence. Publish parsed
statuses, known build metadata and log hashes/counts only. The private session
bus uses the system socket path to avoid privilege-changing capabilities;
this is a lab fixture, not a production D-Bus security configuration.

For ARM tests use the same limits/mount, add
`-e RECEIVER_TEST_EMULATOR=/usr/bin/qemu-arm`, replace entrypoint with
`/usr/bin/qemu-arm` and supply
`IMAGE_ID -cpu cortex-a9 /inputs/arm-receiver.test -test.v -test.timeout=45s`.
Explicit emulation includes fixture children; no host binfmt registration.

ELF header, dynamic dependencies and package inventory are in the image at
`/opt/lab/shairport-elf.txt`, `/opt/lab/shairport-needed.txt` and
`/opt/lab/packages.txt`. Check loader/symbol requirements against the actual
target before selecting a deployment userspace. Dummy audio, OPTIONS and SMI
version do not verify media playback, clock quality or speaker compatibility.
