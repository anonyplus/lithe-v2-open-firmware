#!/bin/sh
# Compile the separately enabled hardware and lab-file variants in the ABI lab.
set -eu
cd /inputs
sysroot=/tmp/nqptp-abi/sysroot
cross="$sysroot/usr/arm-linux-gnueabihf"
libs="$sysroot/usr/lib/arm-linux-gnueabihf"
while read -r digest package; do
    printf '%s  %s\n' "$digest" "$package" | sha256sum -c -
    dpkg-deb -x "$package" "$sysroot"
done <<'SUMS'
a46430de9a36337d6f53c739f53029e287b1658aa45ea36a5b1b47a10f870cec  libasound2_1.1.3-5ubuntu0.6_armhf.deb
04907e29584768d1854ceb35670068e159398b08172783eb36fea83e6e572bc9  libasound2-dev_1.1.3-5ubuntu0.6_armhf.deb
SUMS

if [ -f rate_control_test.c ]; then
    gcc -std=c11 -Wall -Wextra -Werror -O2 rate_control_test.c -o /tmp/rate_control_test
    /tmp/rate_control_test
fi

for mode in hw file; do
    definitions=-DPCM_DEVICE_ALSA
    if [ "$mode" = file ]; then definitions="$definitions -DPCM_ALSA_LAB"; fi
    arm-linux-gnueabihf-gcc --sysroot="$sysroot" -B"$cross/lib/" \
        -isystem "$cross/include" -isystem "$sysroot/usr/include" \
        -L"$cross/lib" -L"$libs" -Wl,-rpath-link,"$cross/lib:$libs" \
        -march=armv7-a -mfpu=vfpv3-d16 -mfloat-abi=hard \
        -std=c11 -Wall -Wextra -Werror -O2 $definitions \
        fixture.c device_alsa.c -lasound -o "/adapters/pcm-alsa-$mode"
done
