ARG BASE_IMAGE=debian@sha256:f6b08b09a05725f9431502d3b5714f5c4576e82c1a84fa1debe0c24a7e0c3ec4
FROM ${BASE_IMAGE}
LABEL project="speaker-native-receivers" purpose="trusted-open-receiver-arm-lab"
ARG SHAIRPORT_COMMIT=0a34fbda83724cc06266aadcf7c88acc8fef4e7d
ARG NQPTP_COMMIT=ab8fb67483411640fd7f1e193889482f2421c37c
ENV DEBIAN_FRONTEND=noninteractive
RUN dpkg --add-architecture armhf && apt-get update && apt-get install -y --no-install-recommends \
    build-essential gcc-arm-linux-gnueabihf autoconf automake libtool pkg-config \
    git ca-certificates qemu-user python3 file iproute2 procps dbus avahi-daemon \
    libplist-utils xxd \
    libpopt-dev:armhf libconfig-dev:armhf libavahi-client-dev:armhf \
    libssl-dev:armhf libsoxr-dev:armhf libplist-dev:armhf libsodium-dev:armhf \
    uuid-dev:armhf libgcrypt20-dev:armhf libavutil-dev:armhf \
    libavcodec-dev:armhf libavformat-dev:armhf libswresample-dev:armhf \
    && rm -rf /var/lib/apt/lists/*
RUN git init /src/nqptp && \
    git -C /src/nqptp remote add origin https://github.com/mikebrady/nqptp.git && \
    git -C /src/nqptp fetch --depth 1 origin "$NQPTP_COMMIT" && \
    git -C /src/nqptp checkout --detach FETCH_HEAD && \
    test "$(git -C /src/nqptp rev-parse HEAD)" = "$NQPTP_COMMIT" && \
    git init /src/shairport-sync && \
    git -C /src/shairport-sync remote add origin https://github.com/mikebrady/shairport-sync.git && \
    git -C /src/shairport-sync fetch --depth 1 origin "$SHAIRPORT_COMMIT" && \
    git -C /src/shairport-sync checkout --detach FETCH_HEAD && \
    test "$(git -C /src/shairport-sync rev-parse HEAD)" = "$SHAIRPORT_COMMIT"
ENV CC=arm-linux-gnueabihf-gcc
ENV PKG_CONFIG_LIBDIR=/usr/lib/arm-linux-gnueabihf/pkgconfig:/usr/share/pkgconfig
RUN cd /src/nqptp && autoreconf -fi && ./configure --host=arm-linux-gnueabihf \
    --build=x86_64-linux-gnu --prefix=/opt/native && make -j2
# Shairport's final link uses CXX even when the selected sources are C.
RUN apt-get update && apt-get install -y --no-install-recommends g++-arm-linux-gnueabihf \
    && rm -rf /var/lib/apt/lists/*
ENV CXX=arm-linux-gnueabihf-g++
RUN cd /src/shairport-sync && autoreconf -fi && \
    ./configure --host=arm-linux-gnueabihf --build=x86_64-linux-gnu \
    --prefix=/opt/native --sysconfdir=/opt/lab \
    --with-airplay-2 --with-ssl=openssl --with-avahi --with-dummy \
    --with-stdout --with-pipe --with-soxr --with-metadata-pipe && make -j2
RUN mkdir -p /opt/native/bin /opt/lab && \
    cp /src/nqptp/nqptp /src/shairport-sync/shairport-sync /opt/native/bin/ && \
    arm-linux-gnueabihf-readelf -h /opt/native/bin/shairport-sync > /opt/lab/shairport-elf.txt && \
    arm-linux-gnueabihf-readelf -d /opt/native/bin/shairport-sync > /opt/lab/shairport-needed.txt && \
    dpkg-query -W -f='${Package} ${Architecture} ${Version}\n' > /opt/lab/packages.txt
COPY shairport.conf avahi.conf probe_upstream.py /opt/lab/
ENTRYPOINT ["python3", "/opt/lab/probe_upstream.py"]
