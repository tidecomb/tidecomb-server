#!/usr/bin/env bash
# Runs inside the Dockerfile. The libraries are those of the container image's
# ffmpeg stage (see the root Dockerfile for why each is here), built here because
# none is packaged for Windows. --disable-autodetect keeps anything else out, so
# there is no DVD or Blu-ray code: none is ever present to link (TC-0207).
set -euo pipefail

HOST=x86_64-w64-mingw32
PREFIX=/opt/ff
OUT=/out
JOBS=$(nproc)
export PKG_CONFIG_LIBDIR="$PREFIX/lib/pkgconfig"
mkdir -p "$PREFIX/lib/pkgconfig" "$PREFIX/include" "$OUT/licenses" /build

# unpack <name>: into /build/<name>, whatever the archive calls its top folder
unpack() {
  mkdir -p "/build/$1"
  tar -xf /src/"$1".tar.* -C "/build/$1" --strip-components=1
  cd "/build/$1"
}
# license <name> <file>: kept beside the programs
license() { cp "$2" "$OUT/licenses/$1.txt"; }
autotools() {
  ./configure --host=$HOST --prefix="$PREFIX" --disable-shared --enable-static "$@"
  make -j"$JOBS"
  make install
}

cat > /build/cross.meson <<MESON
[binaries]
c = '$HOST-gcc'
cpp = '$HOST-g++'
ar = '$HOST-ar'
strip = '$HOST-strip'
windres = '$HOST-windres'
nasm = 'nasm'
pkg-config = 'pkg-config'
[host_machine]
system = 'windows'
cpu_family = 'x86_64'
cpu = 'x86_64'
endian = 'little'
MESON

unpack zlib
make -f win32/Makefile.gcc -j"$JOBS" PREFIX=$HOST- libz.a
make -f win32/Makefile.gcc install PREFIX=$HOST- SHARED_MODE=0 \
  BINARY_PATH="$PREFIX/bin" INCLUDE_PATH="$PREFIX/include" LIBRARY_PATH="$PREFIX/lib"
license zlib LICENSE

unpack bzip2
make -j"$JOBS" libbz2.a CC=$HOST-gcc AR=$HOST-ar RANLIB=$HOST-ranlib
cp bzlib.h "$PREFIX/include/"
cp libbz2.a "$PREFIX/lib/"
license bzip2 LICENSE

unpack xz
autotools --disable-xz --disable-xzdec --disable-lzmadec --disable-lzmainfo \
  --disable-scripts --disable-doc --disable-nls
license xz COPYING.0BSD

unpack libiconv
autotools --disable-nls
license libiconv COPYING.LIB

unpack x264
./configure --host=$HOST --cross-prefix=$HOST- --prefix="$PREFIX" --enable-static --disable-cli
make -j"$JOBS"
make install
license x264 COPYING

# One library holding all three bit depths, as Linux distributions ship it: the
# 10 and 12 bit builds are linked into the 8 bit one.
unpack x265
x265() {  # x265 <build dir> [cmake args]
  local dir=$1
  shift
  cmake -S /build/x265/source -B "$dir" -G Ninja -DCMAKE_BUILD_TYPE=Release \
    -DCMAKE_POLICY_VERSION_MINIMUM=3.5 -DCMAKE_SYSTEM_NAME=Windows -DCMAKE_SYSTEM_PROCESSOR=x86_64 \
    -DCMAKE_C_COMPILER=$HOST-gcc -DCMAKE_CXX_COMPILER=$HOST-g++ -DCMAKE_RC_COMPILER=$HOST-windres \
    -DCMAKE_AR=/usr/bin/$HOST-ar -DCMAKE_RANLIB=/usr/bin/$HOST-ranlib \
    -DCMAKE_ASM_NASM_COMPILER=nasm -DCMAKE_INSTALL_PREFIX="$PREFIX" \
    -DENABLE_SHARED=OFF -DENABLE_CLI=OFF "$@"
  cmake --build "$dir" -j"$JOBS"
}
x265 /build/x265-12 -DHIGH_BIT_DEPTH=ON -DMAIN12=ON -DEXPORT_C_API=OFF
x265 /build/x265-10 -DHIGH_BIT_DEPTH=ON -DEXPORT_C_API=OFF
mkdir -p /build/x265-8
cp /build/x265-10/libx265.a /build/x265-8/libx265_main10.a
cp /build/x265-12/libx265.a /build/x265-8/libx265_main12.a
x265 /build/x265-8 -DEXTRA_LIB="x265_main10.a;x265_main12.a" -DEXTRA_LINK_FLAGS=-L. \
  -DLINKED_10BIT=ON -DLINKED_12BIT=ON
cmake --install /build/x265-8
(
  cd /build/x265-8
  mv libx265.a libx265_main.a
  printf 'CREATE libx265.a\nADDLIB libx265_main.a\nADDLIB libx265_main10.a\nADDLIB libx265_main12.a\nSAVE\nEND\n' |
    $HOST-ar -M
  cp libx265.a "$PREFIX/lib/libx265.a"
)
# libgcc_s is the DLL form of the runtime; this link is static.
sed -i 's/-lgcc_s/-lgcc_eh/g' "$PREFIX/lib/pkgconfig/x265.pc"
license x265 /build/x265/COPYING

unpack dav1d
meson setup build --cross-file /build/cross.meson --buildtype=release --prefix="$PREFIX" \
  --libdir=lib --default-library=static -Denable_tools=false -Denable_tests=false
ninja -C build install
license dav1d COPYING

unpack libvmaf
meson setup build libvmaf --cross-file /build/cross.meson --buildtype=release --prefix="$PREFIX" \
  --libdir=lib --default-library=static -Denable_tests=false -Denable_docs=false \
  -Denable_tools=false -Dbuilt_in_models=true
ninja -C build install
# libvmaf has C++ in it, which its .pc file leaves out.
sed -i 's/^Libs.private:.*/& -lstdc++/' "$PREFIX/lib/pkgconfig/libvmaf.pc"
grep -q '^Libs.private:.*-lstdc++' "$PREFIX/lib/pkgconfig/libvmaf.pc" ||
  echo 'Libs.private: -lstdc++' >> "$PREFIX/lib/pkgconfig/libvmaf.pc"
license libvmaf LICENSE
# libvmaf compiles in other people's code, some of whose notices are only in the
# files' own headers: each is everything above the file's first directive.
for f in svm.h feature/integer_ssim.c feature/third_party/xiph/psnr_hvs.c \
         feature/ciede.c feature/iqa/convolve.c ext/x86/x86inc.asm; do
  out="$OUT/licenses/libvmaf-$(echo "$f" | tr / _).txt"
  awk '/^(#|%)/ { exit } { print }' "libvmaf/src/$f" > "$out"
  grep -qi copyright "$out"
done

unpack libvpx
CROSS=$HOST- ./configure --target=x86_64-win64-gcc --prefix="$PREFIX" --as=nasm --enable-static \
  --disable-shared --disable-examples --disable-tools --disable-docs --disable-unit-tests \
  --enable-vp9-highbitdepth
make -j"$JOBS"
make install
license libvpx LICENSE

unpack lame
# ffmpeg only encodes with LAME; its decoder would need libmpg123.
autotools --disable-frontend --disable-decoder
license lame COPYING

unpack libogg
autotools
license libogg COPYING

unpack libvorbis
autotools --with-ogg="$PREFIX" --disable-oggtest
license libvorbis COPYING

unpack opus
autotools --disable-doc --disable-extra-programs
license opus COPYING

unpack ffmpeg
configure="--prefix=$PREFIX --arch=x86_64 --target-os=mingw32 --cross-prefix=$HOST- \
  --enable-cross-compile --pkg-config=pkg-config --pkg-config-flags=--static \
  --extra-cflags=-I$PREFIX/include --extra-ldflags=-L$PREFIX/lib --extra-ldexeflags=-static --extra-libs=-liconv \
  --enable-static --disable-shared --disable-debug --disable-doc --disable-ffplay \
  --disable-autodetect --enable-w32threads \
  --enable-zlib --enable-bzlib --enable-lzma --enable-iconv \
  --enable-gpl --enable-version3 \
  --enable-libvmaf --enable-libx264 --enable-libx265 --enable-libdav1d \
  --enable-libvpx --enable-libmp3lame --enable-libvorbis --enable-libopus"
# shellcheck disable=SC2086
./configure $configure || { tail -60 ffbuild/config.log >&2; exit 1; }
make -j"$JOBS"
$HOST-strip ffmpeg.exe ffprobe.exe
cp ffmpeg.exe ffprobe.exe "$OUT/"
license ffmpeg-LICENSE LICENSE.md
# The runtime linked into both programs.
license mingw-w64 /usr/share/doc/mingw-w64-common/copyright

# What sources.py checks: the toolchain as installed (gcc's runtime is built from
# the gcc source package named in Built-Using) and what was asked of configure.
{
  dpkg-query -W -f='package ${Package} ${Version}\n' \
    gcc-mingw-w64-x86-64-posix gcc-mingw-w64-x86-64-posix-runtime mingw-w64-x86-64-dev
  apt-cache show gcc-mingw-w64-x86-64-posix-runtime |
    sed -n 's/^Built-Using: \(.*\)$/built-using \1/p' | head -1
  # shellcheck disable=SC2086
  echo configure $configure
} > "$OUT/BUILDINFO.txt"
