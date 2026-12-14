# Muse Gadget runtime container (pairing happens on a host with
# Bluetooth; this image only runs the paired service).
# SDK pinned to the revision reviewed in docs/muse-gadget.md.
FROM python:3.13-slim AS build
ARG SDK_REF=ef2a01acd79c244018b2b17497b47b2a56fce3fa
RUN apt-get update && apt-get install -y --no-install-recommends git \
 && pip wheel --no-cache-dir --wheel-dir /wheels \
      "musegadget @ git+https://github.com/facebookincubator/muse-gadget-sdk@${SDK_REF}#subdirectory=linux"

FROM python:3.13-slim
COPY --from=build /wheels /wheels
RUN pip install --no-cache-dir /wheels/*.whl && rm -rf /wheels \
 && useradd --system --create-home --home-dir /home/gadget gadget \
 && mkdir -p /var/lib/musegadget /etc/musegadget/commands.d \
 && chown -R gadget:gadget /var/lib/musegadget /home/gadget

COPY scripts/speaker-say scripts/speaker-music /usr/local/bin/
COPY commands.d/ /etc/musegadget/commands.d/
RUN chmod 755 /usr/local/bin/speaker-say /usr/local/bin/speaker-music \
 && chmod 644 /etc/musegadget/commands.d/*.json

USER gadget
ENV MUSEGADGET_STATE_DIR=/var/lib/musegadget \
    MUSEGADGET_COMMANDS_DIR=/etc/musegadget/commands.d \
    XIAOYA_URL=http://10.0.0.111:8080
VOLUME ["/var/lib/musegadget"]
CMD ["musegadget", "run"]
