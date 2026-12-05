
#!/bin/sh
# Uses the source and build tools in the pinned read-only media lab image.
set -eu

build=/tmp/shairport-abi
sysroot="$build/sysroot"
triplet=arm-linux-gnueabihf
cross="$sysroot/usr/$triplet"
lib="/lib/$triplet"
usrlib="/usr/lib/$triplet"
ff="/opt/receiver-ffmpeg"
mkdir -p "$build/ffmpeg"
cp -a /tmp/nqptp-abi/sysroot "$sysroot"
cd /inputs
tab=$(printf '\t')
while IFS="$tab" read -r digest filename _; do
    printf '%s  %s\n' "$digest" "$filename" | sha256sum -c -
    case "$filename" in
        *.deb) dpkg-deb -x "$filename" "$sysroot" ;;
        ffmpeg-7.1.5.tar.gz) tar -xzf "$filename" -C "$build/ffmpeg" --strip-components=1 ;;
        *) echo "unexpected input: $filename" >&2; exit 1 ;;
    esac
done < shairport-inputs.tsv

# The native Ubuntu development packages contain three absolute linker
# symlinks. Keep those links inside this extracted cross sysroot.
for name in libgcrypt.so libgpg-error.so libuuid.so; do
    link="$sysroot$usrlib/$name"
    destination=$(readlink "$link")
    case "$destination" in
        "$lib"/*) test -e "$sysroot$destination"; ln -sfn "../../..$destination" "$link" ;;
        *) echo "unexpected linker symlink: $name" >&2; exit 1 ;;
    esac
done

targetflags="-march=armv7-a -mfpu=vfpv3-d16 -mfloat-abi=hard"
CPPFLAGS="-isystem $cross/include -isystem $sysroot/usr/include/$triplet -isystem $sysroot/usr/include"
LDFLAGS="-B$cross/lib/ -L$cross/lib -L$sysroot$lib -L$sysroot$usrlib -L$sysroot$ff/lib"
LDFLAGS="$LDFLAGS -Wl,-rpath-link,$cross/lib:$sysroot$lib:$sysroot$usrlib:$sysroot$ff/lib"
export PKG_CONFIG_PATH=
export PKG_CONFIG_SYSROOT_DIR="$sysroot"
export PKG_CONFIG_LIBDIR="$sysroot$usrlib/pkgconfig:$sysroot/usr/lib/pkgconfig:$sysroot/usr/share/pkgconfig:$sysroot$ff/lib/pkgconfig"

cd "$build/ffmpeg"
./configure --prefix="$ff" --arch=arm --target-os=linux --enable-cross-compile \
    --cross-prefix="$triplet-" --sysroot="$sysroot" \
    --extra-cflags="$targetflags $CPPFLAGS" --extra-ldflags="$LDFLAGS" \
    --disable-autodetect --disable-everything --disable-programs --disable-doc \
    --disable-network --disable-avdevice --disable-avfilter --disable-swscale \
    --disable-neon --disable-armv8 --enable-shared --disable-static \
    --enable-decoder=aac,alac,pcm_s16be
make -j2
make DESTDIR="$sysroot" install

upstream=/src/shairport-sync
test "$(git -c safe.directory="$upstream" -C "$upstream" rev-parse HEAD)" = 0a34fbda83724cc06266aadcf7c88acc8fef4e7d
cp -a "$upstream" "$build/source"
cd "$build/source"
if [ -f /inputs/audio_native.c ]; then
    cp /inputs/audio_native.c audio_native.c
fi
make distclean
autoreconf -fi
CC="$triplet-gcc --sysroot=$sysroot" CXX="$triplet-g++ --sysroot=$sysroot" \
    CFLAGS="-O2 -g0 $targetflags" CXXFLAGS="-O2 -g0 $targetflags" \
    CPPFLAGS="$CPPFLAGS" LDFLAGS="$LDFLAGS" \
    ./configure --host="$triplet" --build=x86_64-linux-gnu --prefix=/opt/native \
    --sysconfdir=/opt/lab --with-airplay-2 --with-ssl=openssl --with-avahi \
    --with-dummy --with-stdout --with-pipe --with-soxr --with-metadata-pipe || {
        grep -E 'error:|undefined reference|cannot find' config.log | tail -n 25 >&2
        exit 1
    }
make -j2 V=1
install -m 0755 shairport-sync "$build/shairport-sync"
