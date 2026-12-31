#!/bin/bash
# Collects the source for what a published image holds (TC-0207). Everything is
# fetched or the script fails: a source set with a gap must not be published.
#
# Runs as root in a throwaway ubuntu:26.04 container, with:
#   /repo      this repository at the commit the image was built from
#   /packages  the package-list files of every architecture's image
#              (docker build --target package-list --output type=local,dest=...)
#   /out       empty; receives the sources. It is the build context of the
#              source image (Dockerfile.sources beside this script).
#   /input     tidecomb-source.tar.gz, `git archive` of that commit
#
# task image:sources runs it on a Mac or Linux machine; the image workflow runs
# it on every publish.
set -euo pipefail

die() { echo "collect: $*" >&2; exit 1; }

repo=/repo out=/out
[ -f "$repo/Dockerfile" ] || die "no repository at $repo"
[ -s /input/tidecomb-source.tar.gz ] || die "no /input/tidecomb-source.tar.gz"
[ -z "$(ls -A "$out")" ] || die "$out is not empty"
cat /packages/packages-*.txt | sort -u > /tmp/packages.txt
[ "$(wc -l < /tmp/packages.txt)" -gt 100 ] || die "package list is missing or too short"

export DEBIAN_FRONTEND=noninteractive
sed -i 's/^Types: deb$/Types: deb deb-src/' /etc/apt/sources.list.d/ubuntu.sources
apt-get update -qq
apt-get install -y -qq --no-install-recommends ca-certificates curl python3 >/dev/null

fetch() { # url file
    curl -fsSL --retry 5 --retry-delay 5 --retry-all-errors --connect-timeout 30 -o "$2" "$1"
}

# --- Ubuntu source packages. apt checks them against Ubuntu's signed indexes.
# apt offers only the versions currently in the archive, and an image's base
# layer can be older, so anything else comes from Launchpad, which keeps every
# published version. Each file is then checked against the .dsc's own SHA-256.
from_launchpad() { # name version
    local name=$1 version=$2 base dsc url sum size file
    base="https://launchpad.net/ubuntu/+archive/primary/+sourcefiles/$name/${version//:/%3A}"
    dsc="${name}_${version#*:}.dsc"
    fetch "$base/$dsc" "$dsc" || return 1
    awk '/^Checksums-Sha256:/ { on = 1; next } on && /^ / { print $1, $2, $3; next } { on = 0 }' \
        "$dsc" > /tmp/dsc-files
    [ -s /tmp/dsc-files ] || return 1
    while read -r sum size file; do
        case "$file" in */*|.*) return 1 ;; esac
        fetch "$base/$file" "$file" || return 1
        echo "$sum  $file" | sha256sum -c --quiet - || return 1
    done < /tmp/dsc-files
}

total=$(wc -l < /tmp/packages.txt) n=0 launchpad=0
while read -r name version; do
    n=$((n + 1))
    dir="$out/ubuntu/${name}_${version//:/%3a}"
    mkdir -p "$dir"
    cd "$dir"
    # --only-source: otherwise a source name that is also a binary package's
    # name is looked up as that binary (coreutils is one).
    if ! apt-get source --download-only --only-source -qq "$name=$version" >/dev/null 2>/tmp/apt.log; then
        rm -rf "${dir:?}"/* "${dir:?}"/.??* 2>/dev/null || true
        from_launchpad "$name" "$version" ||
            die "no source for $name $version (apt: $(tail -1 /tmp/apt.log); Launchpad failed too)"
        launchpad=$((launchpad + 1))
        echo "from Launchpad: $name $version"
    fi
    ls ./*.dsc >/dev/null || die "$name $version: no .dsc downloaded"
    [ $((n % 25)) -ne 0 ] || echo "ubuntu sources: $n of $total"
done < /tmp/packages.txt
echo "ubuntu sources: $total, $launchpad from Launchpad"

# --- What the Dockerfile builds or downloads itself, at its pinned versions.
arg() {
    local value
    value=$(sed -n "s/^ARG $1=//p" "$repo/Dockerfile")
    [ -n "$value" ] && [ "$(echo "$value" | wc -l)" -eq 1 ] || die "Dockerfile: expected one ARG $1="
    echo "$value"
}
checked() { # sha256 file url [fallback url]
    local sum=$1 file=$2
    shift 2
    local url
    for url in "$@"; do
        if fetch "$url" "$file"; then
            echo "$sum  $file" | sha256sum -c --quiet - || die "$url: SHA-256 does not match the pin"
            return 0
        fi
    done
    die "could not download $file"
}
mkdir -p "$out/upstream"
cd "$out/upstream"
. "$repo/packaging/ffmpeg/ffmpeg.conf"
checked "$FFMPEG_SHA256" "ffmpeg-$FFMPEG_VERSION.tar.xz" "$FFMPEG_URL"
v=$(arg VMAF_VERSION)
checked "$(arg VMAF_SHA256)" "vmaf-$v.tar.gz" "https://github.com/Netflix/vmaf/archive/refs/tags/v$v.tar.gz"
v=$(arg KID3_VERSION)
checked "$(arg KID3_SHA256)" "kid3-$v.tar.xz" \
    "https://download.kde.org/stable/kid3/$v/kid3-$v.tar.xz" \
    "https://download.kde.org/Attic/kid3/$v/kid3-$v.tar.xz"
v=$(arg EXIFTOOL_VERSION)
checked "$(arg EXIFTOOL_SHA256)" "Image-ExifTool-$v.tar.gz" \
    "https://downloads.sourceforge.net/project/exiftool/Image-ExifTool-$v.tar.gz" \
    "https://exiftool.org/Image-ExifTool-$v.tar.gz"
v=$(arg CZKAWKA_VERSION)
checked "$(arg CZKAWKA_SOURCE_SHA256)" "czkawka-$v.tar.gz" \
    "https://github.com/qarmin/czkawka/archive/refs/tags/$v.tar.gz"

mkdir -p /tmp/czkawka
tar -xzf "czkawka-$v.tar.gz" -C /tmp/czkawka --strip-components=1
python3 -I "$repo/scripts/image-sources/czkawka_crates.py" fetch /tmp/czkawka/Cargo.lock "$out/czkawka-crates"

# --- The server itself, and how the image is built.
mkdir -p "$out/tidecomb"
cp /input/tidecomb-source.tar.gz "$out/tidecomb/"
cp "$repo/Dockerfile" "$repo/packaging/ffmpeg/ffmpeg.conf" "$out/"
cp /tmp/packages.txt "$out/ubuntu-packages.txt"
cat > "$out/README.txt" <<'README'
Source for the Tidecomb server image whose tag is this one's without "-source".

  tidecomb/           the server's own source at the commit the image was built from
  Dockerfile          how the image is built (also inside the archive above)
  ffmpeg.conf         FFmpeg's version and build settings, which the Dockerfile reads
  upstream/           FFmpeg, libvmaf, kid3, ExifTool and czkawka, as those two files pin them
  czkawka-crates/     the Rust crates of czkawka_cli, LibRaw among them (a superset
                      of what is compiled in; see the image's czkawka notices)
  ubuntu/             one folder per Ubuntu source package and version, for every
                      package in the image of each architecture, base image included
  ubuntu-packages.txt the list those folders were fetched from
  SHA256SUMS          every file here

czkawka_cli is its project's own release binary. FFmpeg, libvmaf and kid3 are
built from the archives here without changes, and ExifTool is installed from its
archive as it is.
README

cd "$out"
find . -type f ! -name SHA256SUMS -print0 | sort -z | xargs -0 sha256sum > SHA256SUMS
echo "collected $(wc -l < SHA256SUMS) files, $(du -sh "$out" | cut -f1)"
