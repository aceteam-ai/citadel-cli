# services/compose/basalt/Dockerfile
#
# Basalt (https://github.com/jesdga95/basalt, MIT) on an NVIDIA CUDA 13 runtime
# (citadel-cli#2613). The project publishes release archives and a Dockerfile
# but no container image, so there is no upstream image digest to pin. This file
# assembles the same tree its Dockerfile does from the prebuilt release archive
# instead of compiling the engine on the node. Every input is pinned: both base
# images by index digest, the archive by sha256, the Python packages by the
# hashes in the archive's own uv.lock.
#
# The x64 archive is built for compute capability 12.0 and the arm64 one for
# 12.1; neither runs on any other GPU (services/compute_cap.go).
#
# citadel materializes this file to <config>/services/basalt/Dockerfile via
# services.WriteAuxFiles. Bump: change BASALT_VERSION and both sums, then the
# image tag in basalt.yml, so a node builds the new version.

# The uv release upstream's own build pins.
FROM ghcr.io/astral-sh/uv:0.12.19@sha256:04d046b13e60d6bcec73cbc5e1cad25d680dea90c8573340950a0ac2d1aef424 AS uv

FROM nvcr.io/nvidia/cuda:13.4.3-runtime-ubuntu24.04@sha256:f58bd7a0701fae3a2160f22e1d451b77b349bd9ef83dad76f5529aa413c149a8

ARG BASALT_VERSION=v0.11.0
ARG BASALT_SHA256_AMD64=393250d0c20e77e64867fb1edc11b9703d5d31d4ea129343b500070515854fdc
ARG BASALT_SHA256_ARM64=bb0a8b880d118b54238ae6a092bdcb74f05839545360c92849776731c3321bdb

# cuBLAS comes with the base image; the FFmpeg libraries are for video input.
RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        ca-certificates curl python3 \
        libavcodec60 libavformat60 libavutil58 libswscale7 \
    && rm -rf /var/lib/apt/lists/*

COPY --from=uv /uv /usr/local/bin/uv

WORKDIR /opt/basalt
RUN set -eu; \
    case "$(dpkg --print-architecture)" in \
      amd64) platform=linux-x64; sum="$BASALT_SHA256_AMD64" ;; \
      arm64) platform=linux-arm64; sum="$BASALT_SHA256_ARM64" ;; \
      *) echo "basalt has no release archive for this architecture" >&2; exit 1 ;; \
    esac; \
    curl -fsSL --retry 3 -o /tmp/basalt.tar.gz \
      "https://github.com/jesdga95/basalt/releases/download/${BASALT_VERSION}/basalt-${BASALT_VERSION}-${platform}.tar.gz"; \
    echo "${sum}  /tmp/basalt.tar.gz" | sha256sum -c -; \
    tar -xzf /tmp/basalt.tar.gz --strip-components=1 --no-same-owner -C /opt/basalt; \
    rm /tmp/basalt.tar.gz; \
    UV_PYTHON=/usr/bin/python3 UV_PYTHON_DOWNLOADS=never \
      uv sync --locked --no-dev --no-cache

# An unprivileged user, as in the upstream image. HOME holds the engine log.
RUN useradd --system --uid 10001 --home-dir /data --create-home --shell /usr/sbin/nologin basalt
ENV HOME=/data \
    PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    PATH=/opt/basalt/bin:$PATH
USER basalt

EXPOSE 8080
ENTRYPOINT ["basalt", "serve"]
