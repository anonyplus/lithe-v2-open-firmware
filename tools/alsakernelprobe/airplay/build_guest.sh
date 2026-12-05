#!/bin/sh
set -eu
sh /inputs/build_nqptp.sh
sed 's/--with-avahi/--with-avahi --with-tinysvcmdns/' /inputs/build_shairport.sh > /tmp/build_shairport_guest.sh
sh /tmp/build_shairport_guest.sh
sh /inputs/build_alsa_pcm.sh
sysroot=/tmp/nqptp-abi/sysroot
cross="$sysroot/usr/arm-linux-gnueabihf"
libs="$sysroot/usr/lib/arm-linux-gnueabihf"
arm-linux-gnueabihf-gcc --sysroot="$sysroot" -B"$cross/lib/" \
    -isystem "$cross/include" -isystem "$sysroot/usr/include" \
    -L"$cross/lib" -L"$libs" -Wl,-rpath-link,"$cross/lib:$libs" \
    -march=armv7-a -mfpu=vfpv3-d16 -mfloat-abi=hard \
    -std=c11 -Wall -Wextra -Werror -O2 /inputs/capture.c -lasound -o /adapters/alsa-capture
guest=/adapters/guest
mkdir -p "$guest/bin" "$guest/lib"
cp /adapters/alsa-capture /adapters/pcm-alsa-hw /tmp/nqptp-abi/nqptp /tmp/shairport-abi/shairport-sync "$guest/bin/"
shroot=/tmp/shairport-abi/sysroot
shlib="$shroot/usr/arm-linux-gnueabihf/lib"
loader="$shlib/ld-linux-armhf.so.3"
cp -L "$loader" "$guest/lib/ld-linux-armhf.so.3"
list=$(qemu-arm -cpu cortex-a9 "$loader" --inhibit-cache --library-path "$shlib:$shroot/lib/arm-linux-gnueabihf:$shroot/usr/lib/arm-linux-gnueabihf:$shroot/opt/receiver-ffmpeg/lib" --list "$guest/bin/shairport-sync")
printf '%s\n' "$list" | awk '$1 !~ /\// && $2=="=>" && $3 ~ /^\// {print $1, $3}' | while read -r soname library; do
    case "$library" in "$shroot"/*) cp -L "$library" "$guest/lib/$soname";; *) exit 1;; esac
done
for lib in libc.so.6 libm.so.6 libdl.so.2 libpthread.so.0 librt.so.1 libnss_files.so.2; do
    cp -L "$shlib/$lib" "$guest/lib/$lib"
done
cp -L "$libs/libasound.so.2" "$guest/lib/libasound.so.2"
cd "$guest"
tar -cf /adapters/guest.tar bin lib
