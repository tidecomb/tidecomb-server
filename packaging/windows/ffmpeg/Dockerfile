# Cross-compiles ffmpeg.exe and ffprobe.exe for the Windows zip. Run it through
# packaging/windows/build-ffmpeg.sh, which supplies src/: one pinned source
# archive per library, taken from packaging/windows/sources.json, and ffmpeg.conf
# from packaging/ffmpeg.
#
# The compiler and MinGW-w64 are Ubuntu's. Their versions end up in the program,
# so the build records them and sources.py holds sources.json to the record.
# git is there only because x265 will not read its version file without it.
FROM ubuntu:26.04 AS build
RUN set -eux; \
    apt-get update; \
    apt-get install -y --no-install-recommends ca-certificates \
        gcc-mingw-w64-x86-64-posix g++-mingw-w64-x86-64-posix \
        make cmake meson ninja-build nasm pkg-config xxd patch xz-utils bzip2 git gcc libc6-dev
COPY src/ /src/
COPY build.sh ffmpeg.conf /
RUN bash /build.sh

FROM scratch
COPY --from=build /out/ /
