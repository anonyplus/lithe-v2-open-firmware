#!/bin/sh
# Run inside the pinned, disposable receiver lab container with a private /tmp.
set -eu

cd /inputs
build=/tmp/nqptp-abi
sysroot="$build/sysroot"
target="$sysroot/usr/arm-linux-gnueabihf"
mkdir "$build"
while read -r digest package; do
    printf '%s  %s\n' "$digest" "$package" | sha256sum -c -
    dpkg-deb -x "$package" "$sysroot"
done <<'SUMS'
0e4c3671086e6d5756eb5d1287d7bfaf1346a296a91ab3296c79b7a63b91ad4d  libc6-armhf-cross_2.27-3ubuntu1cross1.1_all.deb
bdcb09d13c29db432df10c7c5188ff57961dffdc71ca9fc9c93ff9317ae8cb96  libc6-dev-armhf-cross_2.27-3ubuntu1cross1.1_all.deb
9fa986ff0dd3bc7f58fe96402b2f63ff8169a9cba71a3b4ec860a1ab798db2e7  linux-libc-dev-armhf-cross_4.15.0-18.19cross1_all.deb
SUMS

test "$(git -c safe.directory=/src/nqptp -C /src/nqptp rev-parse HEAD)" = ab8fb67483411640fd7f1e193889482f2421c37c
git -c safe.directory=/src/nqptp -C /src/nqptp diff --quiet HEAD
cp -a /src/nqptp "$build/source"
cd "$build/source"
make distclean
autoreconf -fi
CC=arm-linux-gnueabihf-gcc \
    CPPFLAGS="--sysroot=$sysroot -isystem $target/include" \
    CFLAGS="-O2 -g0 -march=armv7-a -mfpu=vfpv3-d16 -mfloat-abi=hard" \
    LDFLAGS="--sysroot=$sysroot -B$target/lib/ -L$target/lib" \
    ./configure --host=arm-linux-gnueabihf --build=x86_64-linux-gnu --prefix=/opt/native-227
make -j2 V=1
install -m 0755 nqptp "$build/nqptp"
