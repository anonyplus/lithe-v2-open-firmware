
# ARM glibc 2.27 receiver lab

## Timing daemon on its own

The NQPTP timing daemon is built from the pinned source already present in the
receiver lab image. This recipe uses the Ubuntu ARMhf cross headers, startup
objects and libraries for glibc 2.27. It extracts packages into a private
temporary sysroot, leaving the container's system runtime untouched.

Prepare a clean input directory with these files:

- The three exact Ubuntu cross packages from the [official archive](https://archive.ubuntu.com/ubuntu/pool/main/c/cross-toolchain-base/).
  Use the filenames and SHA-256 digests in [build_nqptp.sh](build_nqptp.sh).
- [build_nqptp.sh](build_nqptp.sh) and [probe_nqptp.py](probe_nqptp.py).
- [probe_media.py](../media/probe_media.py) and [fixture.c](../../../adapters/pcm/fixture.c).
- The ARMv7 airplayprobe binary. Build it from the repository root with
  GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0 go build -trimpath -o /path/to/inputs/airplayprobe ./tools/airplayprobe.
  Preserve its execute bit when copying it into the input directory.

Run inside the existing pinned [media lab image](../../../docs/airplay-media-runtime-validation-2026-11-04.json).
The example assumes inputs points to the absolute path of the input directory
on the Docker host. Treat the last command's raw receiver logs as private.

```sh
docker run --rm --network none --read-only --cap-drop ALL \
  --security-opt no-new-privileges --user 101:102 \
  --pids-limit 128 --memory 768m --cpus 1 \
  --tmpfs /tmp:rw,exec,nosuid,size=96m,uid=101,gid=102 \
  --tmpfs /run:rw,noexec,nosuid,size=8m,uid=101,gid=102 \
  --tmpfs /adapters:rw,exec,nosuid,size=4m,uid=101,gid=102 \
  --mount "type=bind,src=$inputs,dst=/inputs,readonly" \
  -e NATIVE_NQPTP_GLIBC227=1 --entrypoint /bin/sh \
  sha256:1308d1f3f90bb996e3d6c1506b1b84b58ecc97e29110e3574a639a7a375710ea \
  -ec '
    sh /inputs/build_nqptp.sh
    python3 /inputs/probe_nqptp.py
    arm-linux-gnueabihf-gcc -std=c11 -Wall -Wextra -Werror -O2 \
      -o /adapters/pcm-fixture /inputs/fixture.c
    /opt/sender/bin/python /inputs/probe_media.py
    test ! -e /dev/shm/nqptp-native-media
  '
```

The audit checks the ARM hard-float ELF, dynamic imports, and resolution by the
2.27 loader. It also runs the modern NQPTP build under that loader and requires
a GLIBC_2.34 version error. The media probe starts the candidate with its
isolated loader, checks the Shairport-requested SMI version, and exercises the
previously verified Classic sender and null output in the same container.

This is a mixed-ABI lab. Shairport and the C null fixture still use the modern
runtime. QEMU user mode forwards syscalls to the host kernel. Speaker kernel
compatibility, physical clock accuracy and AirPlay 2 interoperability need
their own checks.

## Both receiver processes on glibc 2.27

Use the same pinned media image and input directory. Add build_shairport.sh,
probe_shairport.py and shairport-inputs.tsv. Download each URL in
[shairport-inputs.tsv](shairport-inputs.tsv) to the filename in its second column.
The build checks each file against the SHA-256 in the first column before use.
Use the current ARMv7 airplayprobe, which accepts the private receiver selection
flag. Keep all downloaded packages and upstream archives outside Git.

Increase the private /tmp limit to 384 MiB and add
-e NATIVE_SHAIRPORT_GLIBC227=1 to the container command. Run
sh /inputs/build_shairport.sh after building NQPTP and run
python3 /inputs/probe_shairport.py before starting the media probe.
Both builds and their installed dependencies live on tmpfs. The loader and
library search path are explicit, and the audit rejects resolutions outside the
private sysroot or imports newer than GLIBC 2.27.

The FFmpeg 7.1.5 build keeps AAC, ALAC, signed 16-bit big-endian PCM and
resampling. The other libraries come from the archived Ubuntu ARMhf packages.
These archived libraries are compatibility fixtures. Deployment requires a
maintained, security-reviewed dependency set, measured resources on the speaker
kernel and the supported access and rollback gates.
