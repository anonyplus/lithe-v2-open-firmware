#!/bin/sh
# Run in the pinned media builder with isolated inputs and writable /adapters.
set -eu
sh /inputs/build_nqptp.sh
sh /inputs/build_alsa_pcm.sh
sysroot=/tmp/nqptp-abi/sysroot
cross="$sysroot/usr/arm-linux-gnueabihf"
libs="$sysroot/usr/lib/arm-linux-gnueabihf"
arm-linux-gnueabihf-gcc --sysroot="$sysroot" -B"$cross/lib/" \
    -isystem "$cross/include" -isystem "$sysroot/usr/include" \
    -L"$cross/lib" -L"$libs" -Wl,-rpath-link,"$cross/lib:$libs" \
    -march=armv7-a -mfpu=vfpv3-d16 -mfloat-abi=hard \
    -std=c11 -Wall -Wextra -Werror -O2 /inputs/capture.c -lasound -o /adapters/alsa-capture
mkdir /adapters/guest
cd /adapters/guest
mkdir bin lib
cp /adapters/alsa-capture /adapters/pcm-alsa-hw /inputs/alsakernelprobe bin/
cp -L "$libs/libasound.so.2" lib/
for name in ld-linux-armhf.so.3 libc.so.6 libm.so.6 libdl.so.2 libpthread.so.0 librt.so.1; do
    cp -L "$cross/lib/$name" "lib/$name"
done
tar -cf /adapters/guest.tar bin lib
