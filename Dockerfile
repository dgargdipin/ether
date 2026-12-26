# syntax=docker/dockerfile:1
# Ether — multi-stage build.
#   docker build -t ether .
#   docker run --network host -v ether-config:/config -v ether-cache:/cache ether
# Host networking is recommended: Plex clients discover the server via GDM
# (UDP 32410-32414) and remote access uses UPnP, neither of which survive
# port-mapped bridge networking. Bridge mode works for Plex Web if you map
# -p 32400:32400. See docs/install.md.
#
# Bundled ffmpeg: the pinned jellyfin-ffmpeg portable build (GPL) staged by
# scripts/fetch-ffmpeg.sh into dist/ffmpeg/<os>-<arch>. Build with
#   scripts/fetch-ffmpeg.sh linux-$(go env GOARCH) && docker build .
# docker buildx per-arch builds pass TARGETARCH automatically.

# ---- build the web console (embedded by go:embed) --------------------------
FROM --platform=$BUILDPLATFORM node:26-alpine AS web
ENV NODE_OPTIONS="--max-old-space-size=4096"
# Node 25 no longer bundles Corepack. Keep pnpm on the same major as CI.
RUN npm install --global pnpm@10
WORKDIR /src/web
COPY web/package.json web/pnpm-lock.yaml web/pnpm-workspace.yaml web/.pnpmfile.cjs ./
COPY web/patches/ ./patches/
RUN pnpm install --frozen-lockfile
# Style Studio/On Air, schema and ViewSpec typechecks import shared data from internal/.
COPY internal/onair/ /src/internal/onair/
COPY internal/config/schema/testdata/ /src/internal/config/schema/testdata/
COPY internal/viewspec/testdata/conformance/plugin.json /src/internal/viewspec/testdata/conformance/plugin.json
COPY testdata/config/ /src/testdata/config/
COPY web/ ./
RUN pnpm build && test -f /src/internal/admin/dist/index.html && test -s /src/internal/admin/dist/plugins/reference/llms-full.txt

# ---- build the server (pure Go) -------------------------------------------
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
# go.mod replaces qjs with the vendored sandbox fork; it must exist before download.
COPY third_party/ third_party/
RUN go mod download
COPY . .
COPY --from=web /src/internal/admin/dist/ internal/admin/dist/
ARG TARGETOS TARGETARCH
ARG VERSION=dev
ARG COMMIT=
ARG ETHER_UPDATE_PUBLIC_KEY=
# Optional private-build fallback: docker build --secret id=ETHER_TMDB_BUNDLED_KEY,env=ETHER_TMDB_BUNDLED_KEY \
#   --secret id=ETHER_TVDB_BUNDLED_KEY,env=ETHER_TVDB_BUNDLED_KEY .
# BuildKit keeps the inputs out of image metadata; the resulting binary embeds them.
RUN --mount=type=secret,id=ETHER_TMDB_BUNDLED_KEY \
    --mount=type=secret,id=ETHER_TVDB_BUNDLED_KEY \
    ETHER_TMDB_BUNDLED_KEY="$(cat /run/secrets/ETHER_TMDB_BUNDLED_KEY 2>/dev/null || true)" && \
    ETHER_TVDB_BUNDLED_KEY="$(cat /run/secrets/ETHER_TVDB_BUNDLED_KEY 2>/dev/null || true)" && \
    CGO_ENABLED=0 GOEXPERIMENT=simd GOOS=$TARGETOS GOARCH=$TARGETARCH go build \
      -trimpath \
      -ldflags "-s -w \
        -X github.com/braedonsaunders/ether/internal/updater.Version=${VERSION} \
        -X github.com/braedonsaunders/ether/internal/updater.Commit=${COMMIT} \
        -X github.com/braedonsaunders/ether/internal/updater.PublicKeyB64=${ETHER_UPDATE_PUBLIC_KEY} \
        -X github.com/braedonsaunders/ether/internal/tmdb.BundledKey=${ETHER_TMDB_BUNDLED_KEY} \
        -X github.com/braedonsaunders/ether/internal/tvdb.BundledKey=${ETHER_TVDB_BUNDLED_KEY}" \
      -o /out/ether ./cmd/ether

# ---- build the sandboxed BD-J runtime on the target architecture -----------
# The recipe downloads only inputs pinned by tools/bdj-sidecar/build-inputs.sha256
# and verifies every digest before compiling. Running this stage on
# TARGETPLATFORM also gives jlink and the native libbluray host the right arch.
FROM --platform=$TARGETPLATFORM eclipse-temurin:17-jdk-noble@sha256:8d221db369c64062a041ae21724057fcd59ddfecb74acf0d15302521816412cb AS bdj
ARG TARGETARCH
RUN apt-get update \
 && apt-get install -y --no-install-recommends build-essential curl python3 pkg-config xz-utils bzip2 \
 && rm -rf /var/lib/apt/lists/*
WORKDIR /src
COPY LICENSE /src/LICENSE
COPY tools/bdj-sidecar/ /src/tools/bdj-sidecar/
RUN BDJ_SCRATCH=/tmp /src/tools/bdj-sidecar/build.sh /out \
 && mkdir -p /bundle \
 && tar -xzf "/out/ether-bdj-linux-${TARGETARCH}.tar.gz" -C /bundle

# ---- runtime ----------------------------------------------------------------
# Debian (not Alpine): the jellyfin-ffmpeg portable build and VAAPI/QSV
# userspace drivers are glibc-based. Trixie ships libva 2.22, which
# provides vaMapBuffer2. Bookworm's libva 2.17 does not, and the pinned
# Jellyfin FFmpeg 8.1.3 fails to load VAAPI against it.
FROM debian:trixie-slim AS runtime
ARG TARGETARCH

# Hardware-transcode userspace, loaded by the bundled ffmpeg at runtime:
# libva + libva-drm (VAAPI on /dev/dri), Mesa VA drivers (AMD), and on amd64
# Intel's non-free iHD (Gen8+: full EU kernel shaders for VBR/CBR/QVBR,
# VAEntrypointEncSlice and VAEntrypointVideoProc) and i965 (older Gen) VA
# drivers plus the oneVPL QuickSync runtime (Debian ships those for amd64
# only). Note: Debian's free `intel-media-va-driver` strips EU shader kernels,
# leaving Gen9/Gen10 with only low-power CQP and no video processing;
# `intel-media-va-driver-non-free` and `i965-va-driver-shaders` live in
# non-free-firmware / non-free. fontconfig and DejaVu give libass a font
# to burn text subtitles with (Plex Web's ASS tracks): with no fontconfig
# configuration and no fonts, it draws nothing. Keep in sync with
# packaging/docker/Dockerfile.goreleaser.*.
RUN sed -i 's/^Components: main$/Components: main contrib non-free non-free-firmware/' /etc/apt/sources.list.d/debian.sources \
 && apt-get update \
 && apt-get install -y --no-install-recommends \
      tini ca-certificates tzdata fontconfig fonts-dejavu-core \
      libx11-6 libxext6 libxi6 libxrender1 libxtst6 \
      libva2 libva-drm2 vainfo mesa-va-drivers \
      ocl-icd-libopencl1 \
 && if [ "$TARGETARCH" = amd64 ]; then \
      apt-get install -y --no-install-recommends intel-media-va-driver-non-free i965-va-driver-shaders libmfx-gen1.2; \
    fi \
 && rm -rf /var/lib/apt/lists/*

# Fixed UID/GID 999: what --system allocation gave every earlier image on
# this base (the highest free system id), pinned so a future image can
# still read an existing 0700 /config volume. Keep in sync with
# packaging/docker/Dockerfile.goreleaser.*.
RUN groupadd --system --gid 999 ether \
 && useradd --system --uid 999 --gid ether --home-dir /config --shell /usr/sbin/nologin ether \
 && mkdir -p /config /cache /usr/lib/ether \
 && chown -R ether:ether /config /cache

COPY --from=build /out/ether /usr/lib/ether/ether
COPY --from=bdj /bundle/ /usr/lib/ether/bdj/
# ffmpeg/ffprobe next to the binary, where internal/transcode looks first.
# Requires scripts/fetch-ffmpeg.sh to have staged dist/ffmpeg/ (build fails
# loudly otherwise — never ship an image that cannot transcode silently).
COPY dist/ffmpeg/linux-${TARGETARCH}/ /usr/lib/ether/
COPY LICENSE THIRD_PARTY_NOTICES.md /usr/share/doc/ether/
COPY packaging/docker/entrypoint.sh /usr/lib/ether/entrypoint

ENV ETHER_DATA_DIR=/config \
    XDG_CACHE_HOME=/cache \
    ETHER_BDJ_BUNDLE=/usr/lib/ether/bdj

# Plex API + web UI (32400/tcp), optional dedicated Vela port (8098/tcp),
# optional dedicated owner console port (e.g. 8099/tcp). GDM discovery
# (32410-32414/udp) only works with host networking; EXPOSE is documentation here.
EXPOSE 32400/tcp 8098/tcp 8099/tcp 32410-32414/udp
VOLUME ["/config", "/cache"]

HEALTHCHECK --interval=30s --timeout=5s --start-period=10m --retries=3 \
  CMD ["/usr/lib/ether/ether", "healthcheck"]

# Starts as root only to hand the volumes to PUID:PGID (default 999, the
# ether account) and drop privileges; see packaging/docker/entrypoint.sh.
WORKDIR /config
ENTRYPOINT ["/usr/lib/ether/entrypoint"]
