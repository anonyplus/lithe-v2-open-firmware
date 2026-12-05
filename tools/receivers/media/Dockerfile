# The orchestration must verify this local base tag resolves to the immutable
# receiver image recorded in receiver-supervision-validation-2026-11-02.json.
ARG RECEIVER_IMAGE=speaker-native-receivers:armhf-20261102
FROM ${RECEIVER_IMAGE} AS sender-base
RUN apt-get update && apt-get install -y --no-install-recommends python3-venv \
    && rm -rf /var/lib/apt/lists/*
RUN python3 -m venv /opt/sender && /opt/sender/bin/pip install --no-cache-dir \
    --report /opt/lab/pyatv-install.json \
    'https://files.pythonhosted.org/packages/89/fa/5334e26d22cacd518a5d58836f48f1372126aba2711e93dca239906ed6ce/pyatv-0.18.0-py3-none-any.whl#sha256=3df6af5679eea809ff17954cf9f5d33c7e5ed5a8d1c90fa14090a0425ce5cd8a' && \
    /opt/sender/bin/pip freeze --all > /opt/lab/sender-packages.txt

FROM sender-base AS receiver-media
COPY audio_native.c /src/shairport-sync/audio_native.c
COPY patch_upstream.py /opt/lab/patch_upstream.py
RUN python3 /opt/lab/patch_upstream.py && cd /src/shairport-sync && \
    autoreconf -fi && ./configure --host=arm-linux-gnueabihf --build=x86_64-linux-gnu \
    --prefix=/opt/native --sysconfdir=/opt/lab --with-airplay-2 --with-ssl=openssl \
    --with-avahi --with-dummy --with-stdout --with-pipe --with-soxr --with-metadata-pipe && \
    make -j2 && cp shairport-sync /opt/native/bin/shairport-sync
COPY shairport-native.conf /opt/lab/shairport-native.conf
