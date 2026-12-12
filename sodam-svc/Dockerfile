# sodam-svc: headless Soda Music service for the xiaoya speaker.
# Build stage compiles the vendored sodam-core + service; the
# runtime image only carries the binary and its shared libs.

FROM rust:1.89-bookworm AS build
# libasound2 is a link-time requirement only: vendored sodam-core
# still compiles its upstream rodio/cpal playback engine (the
# service never instantiates it or opens a sound device — the
# speaker decodes m4a locally), and cpal links ALSA on Linux.
RUN apt-get update \
    && apt-get install -y --no-install-recommends libasound2-dev pkg-config \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /src
COPY . .
RUN cargo build --release --locked

FROM debian:bookworm-slim
RUN apt-get update \
    && apt-get install -y --no-install-recommends libasound2 ca-certificates \
    && rm -rf /var/lib/apt/lists/*
COPY --from=build /src/target/release/sodam-svc /usr/local/bin/sodam-svc
ENV SODAM_CONFIG_PATH=/data/config.json \
    SODAM_CACHE_DIR=/data/cache \
    SODAM_SVC_PORT=8377
VOLUME /data
EXPOSE 8377
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s \
    CMD bash -c 'exec 3<>/dev/tcp/127.0.0.1/8377'
CMD ["sodam-svc"]
