#!/usr/bin/env python3
"""The Rust crates compiled into the image's czkawka_cli: their sources and notices.

czkawka_cli is upstream's prebuilt binary, so what went into it is read from the
Cargo.lock of the same release. The list is every crate the lock lets
czkawka_cli reach, which is more than any one build compiles (a lock does not
record features). Too many is the safe direction. Only crates for other
operating systems are left out. LibRaw is covered too: its source is inside the
libraw-rs-sys crate.

Each download is checked against the lock's own SHA-256.

    czkawka_crates.py fetch   <Cargo.lock> <crates dir>
    czkawka_crates.py notices <Cargo.lock> <crates dir> <output dir>
"""

import collections
import concurrent.futures
import hashlib
import pathlib
import re
import sys
import tarfile
import time
import tomllib
import urllib.request

ROOT = "czkawka_cli"
# Crates that only build for Windows, Apple or WebAssembly targets.
OTHER_PLATFORMS = re.compile(r"^(windows|winapi|objc2|block2$|core-foundation|wasm-bindgen|js-sys$|web-sys$)")
NOTICE_FILE = re.compile(r"^(licen[cs]e|copying|copyright|notice|unlicense)", re.I)


def closure(lock_path):
    packages = tomllib.loads(pathlib.Path(lock_path).read_text())["package"]
    by_name = collections.defaultdict(list)
    for p in packages:
        by_name[p["name"]].append(p)
    seen, todo = {}, [by_name[ROOT][0]]
    while todo:
        p = todo.pop()
        key = (p["name"], p["version"])
        if key in seen or OTHER_PLATFORMS.match(p["name"]):
            continue
        seen[key] = p
        for dep in p.get("dependencies", []):
            parts = dep.split(" ")
            todo += [c for c in by_name[parts[0]] if len(parts) < 2 or c["version"] == parts[1]]
    crates = []
    for key in sorted(seen):
        p = seen[key]
        source = p.get("source")
        if source is None:  # czkawka's own crates, in its source archive
            continue
        if not source.startswith("registry+https://github.com/rust-lang/crates.io-index"):
            sys.exit(f"{key[0]} {key[1]}: not from crates.io ({source}); its source needs another route")
        crates.append((key[0], key[1], p["checksum"]))
    if len(crates) < 100:
        sys.exit(f"only {len(crates)} crates reached from {ROOT}: is this czkawka's Cargo.lock?")
    return crates


def fetch_one(crate, directory):
    name, version, checksum = crate
    path = directory / f"{name}-{version}.crate"
    if path.exists() and hashlib.sha256(path.read_bytes()).hexdigest() == checksum:
        return
    url = f"https://static.crates.io/crates/{name}/{name}-{version}.crate"
    request = urllib.request.Request(url, headers={"User-Agent": "image-source-collector"})
    for attempt in range(1, 5):
        try:
            with urllib.request.urlopen(request, timeout=60) as response:
                data = response.read()
            break
        except OSError as err:
            if attempt == 4:
                sys.exit(f"{url}: {err}")
            time.sleep(5 * attempt)
    if hashlib.sha256(data).hexdigest() != checksum:
        sys.exit(f"{url}: SHA-256 does not match Cargo.lock")
    path.write_bytes(data)


def fetch(lock, directory):
    directory = pathlib.Path(directory)
    directory.mkdir(parents=True, exist_ok=True)
    crates = closure(lock)
    with concurrent.futures.ThreadPoolExecutor(max_workers=8) as pool:
        list(pool.map(lambda c: fetch_one(c, directory), crates))
    print(f"{len(crates)} crates in {directory}")


def notices(lock, directory, out):
    directory, out = pathlib.Path(directory), pathlib.Path(out)
    out.mkdir(parents=True, exist_ok=True)
    index = ["Rust crates that czkawka_cli's Cargo.lock reaches, a superset of those compiled in.",
             "A crate's folder here holds the license files it ships. Each crate's source is at",
             "https://crates.io/crates/<name>/<version> and in this image's source image.",
             "", "name\tversion\tlicense\tlicense files shipped by the crate"]
    without = 0
    libraw = False
    for name, version, _ in closure(lock):
        stem = f"{name}-{version}"
        copied = []
        with tarfile.open(directory / f"{stem}.crate") as archive:
            license_expr = ""
            for member in archive.getmembers():
                parts = pathlib.PurePosixPath(member.name).parts
                if not member.isfile() or len(parts) < 2 or ".." in parts:
                    continue
                relative = parts[1:]
                if relative == ("Cargo.toml",):
                    package = tomllib.loads(archive.extractfile(member).read().decode())["package"]
                    license_expr = package.get("license") or "see " + str(package.get("license-file"))
                # The crate's own notices, plus those of C and C++ code it carries
                # (LibRaw's sit one folder down).
                if NOTICE_FILE.match(relative[-1]) and len(relative) <= 3 and not relative[-1].endswith(".rs"):
                    target = out / stem / "_".join(relative)
                    target.parent.mkdir(exist_ok=True)
                    target.write_bytes(archive.extractfile(member).read())
                    copied.append("/".join(relative))
        if name == "libraw-rs-sys":
            libraw = any("LICENSE.CDDL" in c for c in copied)
        without += not copied
        index.append(f"{name}\t{version}\t{license_expr}\t{', '.join(sorted(copied)) or 'none'}")
    if not libraw:
        sys.exit("LibRaw's license was not found in libraw-rs-sys")
    (out / "CRATES.tsv").write_text("\n".join(index) + "\n")
    print(f"notices in {out}; {without} crates ship no license file")


if __name__ == "__main__":
    if len(sys.argv) == 4 and sys.argv[1] == "fetch":
        fetch(sys.argv[2], sys.argv[3])
    elif len(sys.argv) == 5 and sys.argv[1] == "notices":
        notices(*sys.argv[2:])
    else:
        sys.exit(__doc__)
