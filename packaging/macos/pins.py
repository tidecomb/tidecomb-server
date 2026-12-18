#!/usr/bin/env python3
"""The pinned downloads that go into Tidecomb Server.app.

pins.json beside this script is the record of what the DMG bundles: every
third-party component by version and SHA-256. The build takes binaries from
these downloads only, never from what happens to be installed on the build Mac,
so a `brew upgrade` there changes nothing in the app and cannot raise the oldest
macOS it runs on.

    pins.py fetch   <cache dir>              download what is missing, verify all
    pins.py extract <cache dir> <out dir>    fetch, then unpack into a fresh <out dir>

A cached file is named after its SHA-256 and verified again on every use. A
mismatch stops the run; nothing is ever repinned automatically.

Component kinds:
  bottle   a Homebrew bottle (the macOS 26 build), fetched from ghcr.io by digest
  dmg      a disk image; the paths in "take" are copied out of it
  file     one binary, as downloaded
  inside   compiled into another component; it has no download of its own, only
           source and license entries
"""

import hashlib
import json
import pathlib
import shutil
import subprocess
import sys
import tarfile
import tempfile

HERE = pathlib.Path(__file__).resolve().parent
PINS = HERE / "pins.json"
# The oldest macOS the app supports. A bottle is picked for this release.
BOTTLE_TAGS = ("arm64_tahoe", "all")


# A bottle's Perl scripts start with a placeholder that Homebrew replaces with
# the Perl it was installed with. The app uses the system Perl, a path every Mac
# has; Homebrew's own would not exist on a user's Mac.
PERL_PLACEHOLDER = b"#!@@HOMEBREW_PERL@@\n"
SYSTEM_PERL = b"#!/usr/bin/perl\n"


def relocated(data):
    """A script's bytes as they are in the app: the placeholder line replaced."""
    if data.startswith(PERL_PLACEHOLDER):
        return SYSTEM_PERL + data[len(PERL_PLACEHOLDER):]
    return data


def die(message):
    sys.exit(f"pins: {message}")


def load(path=PINS):
    return json.loads(pathlib.Path(path).read_text())["components"]


def sha256(path):
    digest = hashlib.sha256()
    with open(path, "rb") as f:
        for block in iter(lambda: f.read(1 << 20), b""):
            digest.update(block)
    return digest.hexdigest()


def curl(url, dest, headers=()):
    """Downloads url to dest, resuming a partial file: some hosts are slow."""
    command = ["curl", "-fsSL", "--retry", "10", "--retry-delay", "5", "--retry-all-errors",
               "--connect-timeout", "30",
               # A stalled mirror never errors by itself: below 20 kB/s for 30 s
               # counts as a failure, and the retry may reach another one.
               "--speed-limit", "20000", "--speed-time", "30",
               "-C", "-", "-o", str(dest)]
    for header in headers:
        command += ["-H", header]
    if subprocess.run(command + [url]).returncode != 0:
        die(f"could not download {url}")


def download(url, checksum, cache, headers=()):
    """The path of the verified download with this checksum."""
    path = pathlib.Path(cache) / checksum
    if not path.exists():
        partial = path.with_suffix(".part")
        curl(url, partial, headers)
        if sha256(partial) != checksum:
            partial.unlink()
            die(f"{url}: SHA-256 does not match the pin")
        partial.rename(path)
    elif sha256(path) != checksum:
        die(f"{path}: cached file does not match its SHA-256; delete it and run again")
    return path


def fetch_binary(component, cache):
    if component["kind"] == "bottle":
        url = f"https://ghcr.io/v2/homebrew/core/{component['repo']}/blobs/sha256:{component['sha256']}"
        # The anonymous token Homebrew itself sends; not a credential.
        return download(url, component["sha256"], cache, ["Authorization: Bearer QQ=="])
    return download(component["url"], component["sha256"], cache)


def fetch(cache, components):
    pathlib.Path(cache).mkdir(parents=True, exist_ok=True)
    return {c["name"]: fetch_binary(c, cache) for c in components if c["kind"] != "inside"}


def extract_dmg(image, wanted, dest):
    mount = tempfile.mkdtemp(prefix="pin-mount-")
    attach = ["diskutil", "image", "attach", "--nobrowse", "--readOnly", "--mountPoint", mount, str(image)]
    # A license agreement prompt gets a "y"; no pinned image has one today.
    if subprocess.run(attach, input="y\n", text=True, stdout=subprocess.DEVNULL).returncode != 0:
        die(f"could not mount {image}")
    try:
        for relative in wanted:
            source, target = pathlib.Path(mount) / relative, dest / relative
            target.parent.mkdir(parents=True, exist_ok=True)
            if source.is_dir():
                shutil.copytree(source, target, symlinks=True)
            elif source.is_file():
                shutil.copy2(source, target)
            else:
                die(f"{image.name}: {relative} is not in the disk image")
    finally:
        subprocess.run(["diskutil", "eject", mount], stdout=subprocess.DEVNULL, check=False)


def extract(cache, out, components):
    """Unpacks every download into <out>/<component name>/."""
    paths = fetch(cache, components)
    out = pathlib.Path(out)
    if out.exists():
        shutil.rmtree(out)
    out.mkdir(parents=True)
    for component in components:
        name, kind = component["name"], component["kind"]
        if kind == "inside":
            continue
        dest = out / name
        dest.mkdir()
        if kind == "bottle":
            with tarfile.open(paths[name]) as archive:
                archive.extractall(dest, filter="data")
        elif kind == "dmg":
            extract_dmg(paths[name], component["take"], dest)
        elif kind == "file":
            shutil.copy2(paths[name], dest / component["file"])
        else:
            die(f"{name}: unknown kind {kind}")


def keg(extracted, component):
    """The versioned folder inside an unpacked bottle."""
    found = list((pathlib.Path(extracted) / component["name"]).glob(f"*/{component['version']}"))
    if len(found) != 1:
        die(f"{component['name']}: the bottle does not hold version {component['version']}")
    return found[0]


def main(argv):
    if sys.version_info < (3, 12):
        die("needs Python 3.12 or newer (brew install python)")
    if len(argv) == 2 and argv[0] == "fetch":
        print(f"pins: {len(fetch(argv[1], load()))} downloads verified")
    elif len(argv) == 3 and argv[0] == "extract":
        components = load()
        extract(argv[1], argv[2], components)
        for component in components:
            if component["kind"] == "bottle":
                keg(argv[2], component)
        print(f"pins: unpacked into {argv[2]}")
    else:
        sys.exit(__doc__)


if __name__ == "__main__":
    main(sys.argv[1:])
