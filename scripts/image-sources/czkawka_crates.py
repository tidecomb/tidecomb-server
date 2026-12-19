#!/usr/bin/env python3
"""The Rust crates compiled into the image's czkawka_cli: their sources and notices.

czkawka_cli is upstream's prebuilt binary, so what went into it is read from the
Cargo.lock of the same release. The list is every crate the lock lets
czkawka_cli reach, which is more than any one build compiles (a lock does not
record features). Too many is the safe direction. Only crates for other
operating systems are left out. LibRaw is covered too: its source is inside the
libraw-rs-sys crate.

Each download is checked against the lock's own SHA-256.

Not every package carries its license. crate-licenses/<name>-<version>/ beside
this script holds what was added for such a crate, with an ORIGIN.txt saying
where each file came from and why it applies. Folders are matched by exact
version, and nothing fails when a crate has no notice or a folder matches no
crate: `check` reports both (it is part of `task release:check`), and after a
czkawka bump the rest is read from CRATES.tsv by hand (TC-0207).

    czkawka_crates.py fetch   <Cargo.lock> <crates dir>
    czkawka_crates.py notices <Cargo.lock> <crates dir> <output dir>
    czkawka_crates.py check   <Cargo.lock> <crates dir>     exit 1 when it finds something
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
# Crates that only build for Windows, Apple or WebAssembly targets: left out for
# the Linux image. packaging/macos passes its own pattern, which keeps Apple's.
OTHER_PLATFORMS = re.compile(r"^(windows|winapi|objc2|block2$|core-foundation|wasm-bindgen|js-sys$|web-sys$)")
# Names that start like a notice, or end like MIT-LICENSE; and below, anything
# in a LICENSES folder.
NOTICE_FILE = re.compile(
    r"^(licen[cs]e|copying|copyright|notice|unlicense|authors|patents|third.?party.?notices)"
    r"|[-_]licen[cs]e(\.(md|txt))?$", re.I)
LICENSE_DIR = re.compile(r"^licen[cs]es$", re.I)
SOURCE_CODE = (".rs", ".c", ".h", ".cpp", ".py", ".sh")
ADDED = pathlib.Path(__file__).resolve().with_name("crate-licenses")


def closure(lock_path, skip=OTHER_PLATFORMS):
    packages = tomllib.loads(pathlib.Path(lock_path).read_text())["package"]
    by_name = collections.defaultdict(list)
    for p in packages:
        by_name[p["name"]].append(p)
    seen, todo = {}, [by_name[ROOT][0]]
    while todo:
        p = todo.pop()
        key = (p["name"], p["version"])
        if key in seen or skip.match(p["name"]):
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


def fetch(lock, directory, skip=OTHER_PLATFORMS):
    directory = pathlib.Path(directory)
    directory.mkdir(parents=True, exist_ok=True)
    crates = closure(lock, skip)
    with concurrent.futures.ThreadPoolExecutor(max_workers=8) as pool:
        list(pool.map(lambda c: fetch_one(c, directory), crates))
    print(f"{len(crates)} crates in {directory}")


def is_notice(path):
    """Whether a file at this path inside a crate is one of its notices."""
    if len(path) > 3 or path[-1].lower().endswith(SOURCE_CODE):
        return False
    return bool(NOTICE_FILE.search(path[-1]) or any(map(LICENSE_DIR.match, path[:-1])))


def notices(lock, directory, out, skip=OTHER_PLATFORMS):
    directory, out = pathlib.Path(directory), pathlib.Path(out)
    out.mkdir(parents=True, exist_ok=True)
    index = ["Rust crates that czkawka_cli's Cargo.lock reaches, a superset of those compiled in.",
             "A crate's folder here holds the license and notice files it ships. Where this",
             "image added files, they are in the folder's added/, and added/ORIGIN.txt says",
             "where each came from. Each crate's source is at",
             "https://crates.io/crates/<name>/<version> and in this image's source image.",
             "", "name\tversion\tlicense\tlicense files shipped by the crate\tfiles added by this image"]
    without = supplemented = 0
    libraw = False
    for name, version, _ in closure(lock, skip):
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
                if is_notice(relative):
                    target = out / stem / "_".join(relative)
                    target.parent.mkdir(exist_ok=True)
                    target.write_bytes(archive.extractfile(member).read())
                    copied.append("/".join(relative))
        if name == "libraw-rs-sys":
            libraw = any("LICENSE.CDDL" in c for c in copied)
        added = sorted((ADDED / stem).iterdir()) if (ADDED / stem).is_dir() else []
        if added:
            target = out / stem / "added"
            target.mkdir(parents=True)
            for path in added:
                (target / path.name).write_bytes(path.read_bytes())
        without += not copied
        supplemented += bool(added)
        index.append("\t".join([name, version, license_expr, ", ".join(sorted(copied)) or "none",
                                ", ".join(p.name for p in added if p.name != "ORIGIN.txt") or "-"]))
    if not libraw:
        sys.exit("LibRaw's license was not found in libraw-rs-sys")
    (out / "CRATES.tsv").write_text("\n".join(index) + "\n")
    print(f"notices in {out}; {without} crates ship no license file; files added for {supplemented} crates")


def shipped_notices(crate_file):
    """The notice files a downloaded .crate carries, as `notices` would copy them."""
    found = []
    with tarfile.open(crate_file) as archive:
        for member in archive.getmembers():
            parts = pathlib.PurePosixPath(member.name).parts
            if member.isfile() and len(parts) >= 2 and ".." not in parts and is_notice(parts[1:]):
                found.append("/".join(parts[1:]))
    return found


FOLDER = re.compile(r"^(?P<name>.+?)-(?P<version>\d+\.\d+\.\d+.*)$")


def findings(crates, shipped, folders):
    """What needs a person's look after a czkawka bump, as sentences; none when clean.

    crates   [(name, version, checksum)] from closure()
    shipped  {"name-version": [notice files the crate itself carries]}
    folders  names of the crate-licenses/ folders

    A folder that matches no crate in the lock is silently unused, so it is reported
    (with the version the lock has now, which is usually why). A crate that ships no
    notice and has no folder of ours is a gap in the notices the image carries."""
    stems = {f"{name}-{version}" for name, version, _ in crates}
    versions = collections.defaultdict(list)
    for name, version, _ in crates:
        versions[name].append(version)
    out = []
    for folder in sorted(folders):
        if folder in stems:
            continue
        match = FOLDER.match(folder)
        now = versions.get(match["name"]) if match else None
        if now:
            out.append(f"stale folder {folder}: the lock has {match['name']} {', '.join(sorted(now))} now; "
                       "see whether its added files still apply, then rename or replace it")
        else:
            out.append(f"stale folder {folder}: no crate by that name is reached any more; delete it")
    for name, version, _ in crates:
        stem = f"{name}-{version}"
        if not shipped.get(stem) and stem not in folders:
            out.append(f"no notice for {stem}: the crate ships no license file and nothing is added for it")
    return out


def check(lock, directory, skip=OTHER_PLATFORMS):
    crates = closure(lock, skip)
    fetch(lock, directory, skip)
    directory = pathlib.Path(directory)
    shipped = {f"{n}-{v}": shipped_notices(directory / f"{n}-{v}.crate") for n, v, _ in crates}
    folders = [p.name for p in ADDED.iterdir() if p.is_dir()] if ADDED.is_dir() else []
    problems = findings(crates, shipped, folders)
    for line in problems:
        print(line)
    print(f"{len(crates)} crates, {len(folders)} folders of added notices, {len(problems)} to look at")
    sys.exit(1 if problems else 0)


if __name__ == "__main__":
    if len(sys.argv) == 4 and sys.argv[1] == "fetch":
        fetch(sys.argv[2], sys.argv[3])
    elif len(sys.argv) == 5 and sys.argv[1] == "notices":
        notices(*sys.argv[2:])
    elif len(sys.argv) == 4 and sys.argv[1] == "check":
        check(sys.argv[2], sys.argv[3])
    else:
        sys.exit(__doc__)
