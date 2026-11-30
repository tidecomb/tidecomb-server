# Self-contained image: tidecomb + media tooling. The database is an embedded
# SQLite file on the /data volume — there is no separate database
# service to run (see docker-compose.yml).

# Stage 1: build the dashboard frontend
FROM node:22-alpine AS web
WORKDIR /src/web
COPY web/package.json web/package-lock.json ./
RUN npm ci
COPY web/ ./
RUN npm run build

# Stage 2: build the static tidecomb binary with the frontend embedded
# The exact Go release go.mod names as its toolchain: this image does not fetch
# another one, so a floating tag could build with an older, vulnerable Go. Bump
# both together; CI's govulncheck reads go.mod's.
FROM golang:1.26.11-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=web /src/web/dist ./web/dist
RUN CGO_ENABLED=0 go build -ldflags="-s -w" -o /tidecomb ./cmd/tidecomb

# Stage 2b: the FFmpeg step that was here has been removed from history.
# Build a current version of the repository instead.
FROM ubuntu:26.04 AS ffmpeg
RUN echo 'This old revision cannot be built.' >&2; exit 1

# Stage 2c: build kid3-cli from source. Ubuntu 26.04 packages kid3 3.9.7, and
# MKV/WebM tag writing arrived in 3.10.0: 3.9.7 exits 0, prints nothing and
# writes nothing (TC-0205). Built on the runtime's release, so it links the
# same Qt and TagLib the runtime stage installs.
#
# Command-line app only. Both tag plugins are built (TagLib and Ogg/FLAC);
# without a plugin kid3-cli runs and silently writes nothing. 3.10.2 removed
# kid3's id3lib plugin, so TagLib writes MP3 tags too.
#
# Bumping means replacing the version and the digest (download.kde.org lists it
# at <file URL>.mirrorlist). KDE moves old releases from stable/ to Attic/, so
# both are tried. The image ships the license and says where this source is
# (GPL), so keep that note true: ship no patch that is not also published.
FROM ubuntu:26.04 AS kid3
ARG KID3_VERSION=3.10.2
ARG KID3_SHA256=ce776b87de4f7f35cc5223bc85c16c76c2afb9298b1a73fa795738be165037bb
RUN set -eux; \
    apt-get update; \
    apt-get install -y --no-install-recommends ca-certificates curl xz-utils \
        g++ cmake ninja-build pkg-config python3 gettext \
        qt6-base-dev qt6-tools-dev qt6-l10n-tools \
        libtag-dev libvorbis-dev libogg-dev libflac++-dev libflac-dev \
        libreadline-dev zlib1g-dev \
        xsltproc docbook-xsl
# kid3's CMake demands those last two even with WITH_DOC=OFF.
COPY Dockerfile /tmp/Dockerfile
RUN set -eux; \
    file="kid3-${KID3_VERSION}.tar.xz"; \
    stable="https://download.kde.org/stable/kid3/${KID3_VERSION}/${file}"; \
    attic="https://download.kde.org/Attic/kid3/${KID3_VERSION}/${file}"; \
    curl -fsSL -o "/tmp/${file}" "$stable" || curl -fsSL -o "/tmp/${file}" "$attic"; \
    echo "${KID3_SHA256}  /tmp/${file}" | sha256sum -c -; \
    tar -xJf "/tmp/${file}" -C /tmp; \
    cmake -S "/tmp/kid3-${KID3_VERSION}" -B /tmp/build -G Ninja \
        -DCMAKE_BUILD_TYPE=Release -DCMAKE_INSTALL_PREFIX=/opt/kid3 \
        -DWITH_APPS=CLI -DBUILD_TESTING=OFF -DWITH_TAGLIB=ON \
        -DWITH_VORBIS=ON -DWITH_FLAC=ON -DWITH_CHROMAPRINT=OFF \
        -DWITH_MULTIMEDIA=OFF -DWITH_QML=OFF -DWITH_DBUS=OFF -DWITH_DOC=OFF; \
    cmake --build /tmp/build; \
    cmake --install /tmp/build --strip; \
    notice=/opt/kid3/share/doc/kid3-source; \
    mkdir -p "$notice"; \
    cp "/tmp/kid3-${KID3_VERSION}/LICENSE" "/tmp/kid3-${KID3_VERSION}/COPYING" "$notice/"; \
    cp /tmp/Dockerfile "$notice/Dockerfile"; \
    printf '%s\n' \
        "kid3 ${KID3_VERSION}, built unmodified from its upstream source for this image." \
        "License: GNU GPL version 2 or later (LICENSE and COPYING beside this file)." \
        "" \
        "Source:  ${stable}" \
        "or, once KDE has archived this release:" \
        "         ${attic}" \
        "SHA256:  ${KID3_SHA256}" \
        "" \
        "Build steps: the kid3 stage of the Dockerfile beside this file." \
        > "$notice/SOURCE.txt"

# Stage 3: runtime. Pin to Ubuntu 26.04 LTS so the media tooling matches
# the maintainer's host: libheif 1.21 (older 1.17 on 24.04 fatally rejects
# recent iPhone HEICs that carry a dangling depth-image reference — see
# TC-0002) and ffmpeg 8. The libde265 plugin provides the HEVC decoder
# those HEICs use; heif-thumbnailer is the fast one-step path renderHeif
# prefers (its own package, distinct from libheif-examples/heif-convert).
FROM ubuntu:26.04 AS runtime
# Without a UTF-8 locale, kid3-cli's Qt runtime detects the default "C"
# locale and prints a startup warning on stderr — which internal/tagwrite
# treats as a write failure (kid3-cli is otherwise silent on success, so any
# output is the only reliable failure signal). C.utf8 ships in the base
# image already; no locales package/locale-gen needed.
ENV LANG=C.utf8 LC_ALL=C.utf8
# WHISPER_VULKAN=1 adds the Vulkan compute backend for speech-to-text.
#
# Off by default and deliberately so. It costs ~6 MB compressed and pays
# off only when a GPU is actually reachable from inside the container,
# which needs the device passed through (/dev/dri for Intel and AMD; the
# NVIDIA container runtime for NVIDIA) — and note there is no CUDA backend
# in the archive at all, so NVIDIA acceleration here means Vulkan.
#
# ⚠️ Without it, `tidecomb whisper-check` reports CPU-only on every machine,
# including one with a perfectly good GPU: the probe reports the backends
# that actually loaded, and a backend that is not installed cannot load.
# Build with --build-arg WHISPER_VULKAN=1 before concluding a card is
# unusable.
#
# ⚠️ mesa-vulkan-drivers is installed EXPLICITLY and that is load-bearing.
# libvulkan1 is only the loader; the ICD driver that actually enumerates a
# device is a separate package, and libggml0-backend-vulkan lists it as
# `Suggests` — so apt installs it under no circumstances, with or without
# --no-install-recommends. The first attempt shipped the loader alone, and
# the backend sat on disk and never loaded because it could see zero
# devices. vulkan-tools comes too, for `vulkaninfo`, which is the only
# direct answer to "does this container see a GPU at all".
#
# ⚠️ Packages are not enough on their own: the container also needs the
# device. Add to the compose service:
#
#     devices:
#       - /dev/dri:/dev/dri
#
# That covers Intel and AMD (Mesa). NVIDIA needs its own ICD, which is not
# in the Ubuntu archive — that means the proprietary driver plus the NVIDIA
# container runtime, and NVK (nouveau) officially supports only Turing and
# newer, so a Maxwell-era card is not a candidate.
ARG WHISPER_VULKAN=0

# WHISPER_BLAS=1 adds the BLAS compute backend for speech-to-text.
#
# ⚠️ Off by default, and this reverses an earlier decision that was an
# assumption rather than a measurement. libggml0-backend-blas depends on
# the virtual libblas.so.3, whose *default* provider on Ubuntu is
# libblas3 — the reference netlib implementation, which is single
# threaded. ggml will happily route its matmuls through it, and on the
# first CPU-only server this was tried on the encoder took 24.6 s per
# 30 s window at about 1.09 cores of parallelism: the shape of a
# serialised BLAS, not of a slow machine.
#
# ggml's own CPU backend uses the AVX2/FMA kernels it was compiled with
# and threads properly, so no BLAS at all is the better default. When
# this is turned on, libopenblas0-pthread comes with it so the
# alternative resolves to a threaded implementation rather than the
# reference one.
ARG WHISPER_BLAS=0

RUN apt-get update && apt-get install -y --no-install-recommends \
        libimage-exiftool-perl libdav1d7 \
        libheif-examples libheif-plugin-libde265 libheif-plugin-x265 \
        heif-thumbnailer \
        libqt6core6t64 libqt6network6 libqt6xml6 libqt6gui6 libqt6widgets6 \
        libtag2 libvorbis0a libvorbisfile3 libogg0 libflac++11 libflac14 \
        libreadline8t64 zlib1g \
        ca-certificates curl \
        libvips-tools libraw-bin \
        whisper.cpp \
    && if [ "$WHISPER_VULKAN" = "1" ]; then \
        apt-get install -y --no-install-recommends \
            libggml0-backend-vulkan libvulkan1 mesa-vulkan-drivers vulkan-tools; \
    fi \
    && if [ "$WHISPER_BLAS" = "1" ]; then \
        apt-get install -y --no-install-recommends libggml0-backend-blas libopenblas0-pthread; \
    fi \
    && rm -rf /var/lib/apt/lists/*

# whisper.cpp is speech-to-text (internal/whisper). The binary is a
# build-time component and the model is not: weights are ~141 MiB, arrive at
# runtime through Settings > Setup, and are never baked into the image — an
# image is pulled far more often than that feature is used.
#
# The default compute path is ggml's own CPU backend, which comes with
# libggml0 and uses the AVX2/FMA kernels the build was compiled with.
# Efficient CPU inference is the reason whisper.cpp exists; GPU is an
# optimisation rather than a requirement. See WHISPER_BLAS above for why
# the BLAS backend is not installed by default.
#
# whisper-bench ships in the same package and is what `tidecomb whisper-check`
# runs, so the diagnostic works in any image that can transcribe.

# The photo convert action (internal/photoconvert) is three tools, each
# doing the part it is best at:
#   libvips     encodes JPEG (libjpeg) and HEIC (libheif)
#   libraw-bin  develops RAW — dcraw_emu, which is also where the
#               auto-brightness comes from. Mandatory, not a fallback: CR2
#               *is* a TIFF container, so libvips sniffs it as TIFF and
#               never reaches a RAW decoder regardless of its delegates.
#   exiftool    carries EXIF/XMP onto the result (dcraw writes a bare TIFF)
#
# libheif's plugins are separate packages and split by direction:
# libde265 *decodes* HEVC, x265 *encodes* it. Without the x265 one, libvips
# still registers heifsave and then fails every single save with
# "heifsave: Unsupported compression" — which is why this smoke test writes
# a real HEIC instead of grepping `vips -l`. A registry check passes on a
# build that cannot encode one byte; that is exactly how this shipped
# broken once.
RUN set -eux; \
    command -v whisper-cli; \
    command -v whisper-bench; \
    command -v dcraw_emu; \
    vips black /tmp/probe.v 8 8 --bands 3; \
    vips copy /tmp/probe.v '/tmp/probe.jpg[Q=50]'; \
    vips copy /tmp/probe.v '/tmp/probe.heic[Q=50,compression=hevc]'; \
    test -s /tmp/probe.jpg; \
    test -s /tmp/probe.heic; \
    rm -f /tmp/probe.v /tmp/probe.jpg /tmp/probe.heic

# czkawka_cli — perceptual similarity (internal/similar), the complement to
# the csig duplicate finder: resized, re-encoded or re-formatted copies share
# no bytes and no size, so only perceptual hashing relates them.
#
# Not from apt: the distros lag badly (Debian trixie ships 8.0.0, sid 11.0.1),
# so take the upstream release binary. Three choices in that URL are
# deliberate — the GNU build, not musl, because this runtime is glibc Ubuntu;
# the heif_raw_avif variant, because the plain build silently skips every HEIC
# and CR2 we index; and czkawka_cli specifically, which is MIT (its Slint GUI
# siblings Krokiet and Cedinia are GPL and are not used).
#
# Bumping CZKAWKA_VERSION means replacing both digests — upstream publishes no
# checksum file, so these were computed from the downloaded assets.
#
# The trailing `czkawka_cli --version` is a smoke test, deliberately in this
# layer so it runs after the apt install above: the binary links libheif.so.1
# and libdav1d.so.7 (libraw is static, so RAW support needs no package):
# libheif1 arrives with libheif-examples, and libdav1d7 is listed explicitly —
# it used to arrive with apt's ffmpeg, which the image no longer installs
# (see the ffmpeg layer below). Running it at
# build time turns a missing shared library into a loud build failure instead
# of a scan that mysteriously finds nothing months later.
ARG CZKAWKA_VERSION=12.0.1
RUN set -eux; \
    case "$(dpkg --print-architecture)" in \
      amd64) czarch=x86_64; \
             czsha=54cc3c1a5fbddfee1a35217cebf5967b6d6f50fa0b7677bb4d2c867759f81ac4 ;; \
      arm64) czarch=arm64; \
             czsha=0bfc3a58abebf736ff75c936bd968848c7e3d0e0f13da21ed9addf42c3cf53ed ;; \
      *) echo "czkawka_cli: no upstream build for $(dpkg --print-architecture)" >&2; exit 1 ;; \
    esac; \
    curl -fsSL -o /usr/local/bin/czkawka_cli \
      "https://github.com/qarmin/czkawka/releases/download/${CZKAWKA_VERSION}/linux_czkawka_cli_heif_raw_avif_${czarch}"; \
    echo "${czsha}  /usr/local/bin/czkawka_cli" | sha256sum -c -; \
    chmod +x /usr/local/bin/czkawka_cli; \
    czkawka_cli --version

# The pinned ffmpeg from stage 2b is the image's only ffmpeg/ffprobe. tidecomb runs
# both by bare name, so it serves every feature, not just the quality check.
#
# apt's `ffmpeg` package is deliberately not installed. Any Ubuntu FFmpeg
# libraries another package brings in do not collide with /opt/ffmpeg's
# libraries of the same soname: ffmpeg/ffprobe load their own through RUNPATH.
#
# The smoke test runs a real libvmaf pass with vidqc's own options, for the
# same reason the photo-convert test writes a real HEIC: `-filters` listing
# libvmaf says nothing about whether the shared libraries resolve through
# the symlinks or whether this libvmaf accepts vidqc's feature= syntax.
COPY --from=ffmpeg /opt/ffmpeg /opt/ffmpeg
RUN set -eux; \
    ln -s /opt/ffmpeg/bin/ffmpeg /opt/ffmpeg/bin/ffprobe /usr/local/bin/; \
    test "$(command -v ffmpeg)" = /usr/local/bin/ffmpeg; \
    test "$(command -v ffprobe)" = /usr/local/bin/ffprobe; \
    ffmpeg -hide_banner -version | head -1; \
    ffmpeg -hide_banner -filters | grep -q ' libvmaf '; \
    ffmpeg -v error -f lavfi -i testsrc2=size=64x64:rate=10:duration=1 \
        -f lavfi -i testsrc2=size=64x64:rate=10:duration=1 \
        -lavfi '[0:v][1:v]libvmaf=log_fmt=json:log_path=/tmp/vmaf.json:feature=name=psnr|name=float_ssim:n_threads=1:n_subsample=1:shortest=1' \
        -f null -; \
    grep -q '"pooled_metrics"' /tmp/vmaf.json; \
    rm -f /tmp/vmaf.json
# kid3 from stage 2c, the image's only one. The ldd pass is there because a
# plugin with a missing library is skipped at run time, not reported. The smoke
# test writes and reads back an MKV and a WebM title and rating: a kid3 that
# cannot write them still exits 0 and prints nothing.
COPY --from=kid3 /opt/kid3 /opt/kid3
RUN set -eux; \
    ln -s /opt/kid3/bin/kid3-cli /usr/local/bin/kid3-cli; \
    elves="$(find /opt/kid3/bin /opt/kid3/lib -type f \( -name kid3-cli -o -name '*.so*' \))"; \
    if ldd $elves | grep 'not found'; then exit 1; fi; \
    mkdir /tmp/kid3-probe; cd /tmp/kid3-probe; \
    ffmpeg -v error -f lavfi -i testsrc=size=64x64:rate=10:duration=1 -c:v libx264 -pix_fmt yuv420p c.mkv; \
    ffmpeg -v error -f lavfi -i testsrc=size=64x64:rate=10:duration=1 -c:v libvpx-vp9 c.webm; \
    for f in c.mkv c.webm; do \
        out="$(HOME=/tmp/kid3-probe kid3-cli -c 'set title Probe' -c 'set rating 80' "$f" 2>&1)"; \
        test -z "$out"; \
        test "$(HOME=/tmp/kid3-probe kid3-cli -c 'get title' "$f")" = Probe; \
        test "$(HOME=/tmp/kid3-probe kid3-cli -c 'get rating' "$f")" = 80; \
        test "$(ffprobe -v error -show_entries format_tags=title -of default=nw=1:nk=1 "$f")" = Probe; \
    done; \
    cd /; rm -rf /tmp/kid3-probe
COPY --from=build /tidecomb /usr/local/bin/tidecomb
# Short alias for the same binary.
RUN ln -s tidecomb /usr/local/bin/mm

# Run as an unprivileged user that owns the config/data volumes. Set
# PUID/PGID at build time to match the owner of bind-mounted host media
# — required for metadata editing (write-back), where tidecomb must create
# files in the library directories. Defaults keep the unprivileged
# 10001 identity for read-only deployments. The uid/gid may already
# exist in the base image (Ubuntu ships a default 'ubuntu' user at
# 1000/1000), so reuse it rather than failing, and run by numeric id.
ARG PUID=10001
ARG PGID=10001
RUN set -eux; \
    if ! getent group ${PGID} >/dev/null; then groupadd --gid ${PGID} tidecomb; fi; \
    if ! getent passwd ${PUID} >/dev/null; then \
        useradd --uid ${PUID} --gid ${PGID} --no-create-home --home-dir /home/tidecomb tidecomb; \
    fi; \
    mkdir -p /data /home/tidecomb; \
    chown -R ${PUID}:${PGID} /data /home/tidecomb
USER ${PUID}:${PGID}
ENV HOME=/home/tidecomb

# The SQLite database holds both the derived index and the library
# definitions (there is no config file); it lives on the writable /data
# volume alongside the thumbnail cache.
ENV TIDECOMB_DATA_DIR=/data \
    TIDECOMB_DB_PATH=/data/index.db
# czkawka's perceptual-hash cache, on the same volume so it survives a
# restart: an unchanged file keeps its hash, which is the difference between
# a similarity scan re-decoding a whole library and skipping nearly all of
# it. tidecomb sets these per-invocation too (internal/similar), so they are here
# mainly to keep a hand-run `czkawka_cli` in the container off $HOME and on
# the one writable path.
ENV CZKAWKA_CACHE_PATH=/data/czkawka \
    CZKAWKA_CONFIG_PATH=/data/czkawka/config
VOLUME ["/data"]
EXPOSE 8080
# /healthz is served without auth and returns "ok".
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD curl -fsS http://127.0.0.1:8080/healthz || exit 1
ENTRYPOINT ["tidecomb"]
# --announce=false: 0.0.0.0 would otherwise turn mDNS on automatically, but the
# default bridge network gives multicast nowhere to go and would advertise the
# container's unroutable internal address. Override the command (and use host
# networking) to make the server discoverable — see docker-compose.yml.
CMD ["serve", "--addr", "0.0.0.0:8080", "--announce=false"]

# The test suite, run against the runtime stage's own media tools: the tests
# exec them by name, and another release's FFmpeg or kid3 behaves differently
# (TC-0205). CI runs this on each architecture before it builds the image:
#
#     docker build --target test .
#
# Not as root, which makes the tests that rely on file permissions skip. The
# image's TIDECOMB_* and CZKAWKA_* settings are unset so tests see the defaults.
# /tmp is in memory: the database tests sync constantly, and on a build host's
# own disk they ran ten times slower, past go test's time limit. The limit is
# raised too, so a slow runner is not a failure.
# -v only to list what was skipped: a test that cannot make its fixture with
# these tools skips rather than fails, so read that list when tools change.
FROM runtime AS test
USER root
COPY --from=build /usr/local/go /usr/local/go
COPY --from=build --chown=10001:10001 /go/pkg/mod /go/pkg/mod
COPY --from=build --chown=10001:10001 /src /src
WORKDIR /src
USER 10001:10001
RUN --mount=type=tmpfs,target=/tmp set -eu; \
    export HOME=/tmp/home PATH="/usr/local/go/bin:$PATH" GOMODCACHE=/go/pkg/mod \
        GOTOOLCHAIN=local CGO_ENABLED=0; \
    mkdir -p "$HOME"; \
    if ! env -u TIDECOMB_DATA_DIR -u TIDECOMB_DB_PATH -u CZKAWKA_CACHE_PATH -u CZKAWKA_CONFIG_PATH \
        go test -v -timeout 20m ./... > /tmp/test.log 2>&1; then \
        grep -vE '^ *(=== (RUN|PAUSE|CONT|NAME)|--- PASS)' /tmp/test.log; \
        exit 1; \
    fi; \
    echo "--- skipped tests"; \
    grep -E -B1 '^ *--- SKIP' /tmp/test.log || echo none; \
    echo "--- packages"; \
    grep -E '^(ok|\?)' /tmp/test.log

# The server image, and the default target: it has to stay the last stage, or a
# plain build produces the test stage instead.
FROM runtime
