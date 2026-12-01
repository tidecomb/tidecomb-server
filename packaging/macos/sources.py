#!/usr/bin/env python3
"""Where the source of what the DMG bundles is.

The arrangement is links and build recipes (the maintainer's choice,
2026-12-01), not our own copy of the source. So the links are the delivery:
`verify --fresh` downloads each one from where the manifest points, and checks
it against the pinned checksum or commit. A release stops if any link fails.
Whether links meet the GPL 2 and LGPL 2.1 terms has had no legal review.

    sources.py verify <cache> [--fresh] [--keep <dir>]
    sources.py pack   <unpacked pins> <cache> <version> <out.tar.gz>

--fresh ignores the cache, so a link that has gone away is noticed. --keep saves
the verified files, as a private copy to fall back on if a link dies later;
nothing publishes them.

Source is listed for every pinned component marked "copyleft" in pins.json, and
for every Rust crate of czkawka_cli whose license offers no permissive choice.
"""

import io
import pathlib
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile

HERE = pathlib.Path(__file__).resolve().parent
ROOT = HERE.parent.parent
sys.dont_write_bytecode = True
sys.path[:0] = [str(HERE), str(ROOT / "scripts" / "image-sources")]
import czkawka_crates  # noqa: E402
import pins  # noqa: E402

# czkawka_cli here is a macOS build, so Apple-only crates are part of it.
OTHER_PLATFORMS = re.compile(r"^(windows|winapi|wasm-bindgen|js-sys$|web-sys$)")
COPYLEFT = re.compile(r"GPL|MPL|CDDL|EPL")
RELEASES = "https://github.com/tidecomb/tidecomb-server/releases/tag/v{version}"


def die(message):
    sys.exit(f"sources: {message}")


def component(components, name):
    found = [c for c in components if c["name"] == name]
    if len(found) != 1:
        die(f"pins.json has no single component {name}")
    return found[0]


def source_archive(entry, cache):
    """The verified, cached download of a pinned source with a checksum."""
    for url in filter(None, [entry["url"], entry.get("fallback_url")]):
        try:
            return pins.download(url, entry["sha256"], cache)
        except SystemExit as error:
            failure = error
    raise failure


def copyleft_only(expression):
    """True when every alternative a license expression offers is copyleft."""
    alternatives = re.split(r"\s+OR\s+|/", expression)
    return all(COPYLEFT.search(a) for a in alternatives)


def crate_table(cache, components, work):
    """czkawka's crates: (rows, notices dir). A row is a dict."""
    czkawka = component(components, "czkawka")
    archive = source_archive(czkawka["sources"][0], cache)
    lock = pathlib.Path(work) / "Cargo.lock"
    with tarfile.open(archive) as tar:
        member = f"czkawka-{czkawka['version']}/Cargo.lock"
        lock.write_bytes(tar.extractfile(member).read())
    crates, notices = pathlib.Path(cache) / "crates", pathlib.Path(work) / "crate-notices"
    czkawka_crates.fetch(lock, crates, OTHER_PLATFORMS)
    czkawka_crates.notices(lock, crates, notices, OTHER_PLATFORMS)
    checksums = {(n, v): s for n, v, s in czkawka_crates.closure(lock, OTHER_PLATFORMS)}
    rows = []
    for line in (notices / "CRATES.tsv").read_text().splitlines():
        fields = line.split("\t")
        if len(fields) == 5 and (fields[0], fields[1]) in checksums:
            name, version, license_expr = fields[:3]
            rows.append({"name": name, "version": version, "license": license_expr,
                         "sha256": checksums[(name, version)]})
    if len(rows) != len(checksums):
        die("CRATES.tsv does not list every crate in the lock")
    return rows, notices


def entries(components, crates):
    """Every source that must be offered."""
    listed = []
    for c in components:
        if not c["copyleft"]:
            continue
        if not c.get("sources"):
            die(f"{c['name']} is copyleft and pins.json gives no source for it")
        for source in c["sources"]:
            listed.append({"name": c["name"], "version": c["version"], "license": c["license"],
                           "note": c.get("note"), **source})
    for row in crates:
        if copyleft_only(row["license"]):
            stem = f"{row['name']}-{row['version']}"
            listed.append({"name": f"czkawka_cli crate {row['name']}", "version": row["version"],
                           "license": row["license"], "sha256": row["sha256"],
                           "url": f"https://static.crates.io/crates/{row['name']}/{stem}.crate"})
    return listed


def manifest(components, listed, version):
    lines = [
        f"Source for the third-party software in Tidecomb Server {version} for macOS", "",
        "Below is where to get the source of each bundled component under the GPL, the",
        "LGPL or the MPL, with the SHA-256 of the file, or the Git commit it holds.",
        "These are the upstream projects' own downloads.", "",
        "The build recipes of the Homebrew packages, the list of pinned downloads and",
        f"Tidecomb's own packaging scripts are in tidecomb-server-{version}-macos-sources.tar.gz",
        f"on the release page: {RELEASES.format(version=version)}",
        "Tidecomb's own source (AGPL-3.0-or-later) is the repository at that release:",
        "https://github.com/tidecomb/tidecomb-server", "",
        "How these binaries differ from the downloads they came from: their library",
        "references are rewritten to load from inside the app, one path compiled into",
        "libggml is replaced, and every file is signed again. Nothing else is changed.",
        "ExifTool is a Perl script and ships as source in Contents/Resources/exiftool.", "",
    ]
    for e in listed:
        lines.append(f"{e['name']} {e['version']}  ({e['license']})")
        lines.append(f"  {e['url']}")
        if e.get("fallback_url"):
            lines.append(f"  or, once archived: {e['fallback_url']}")
        lines.append(f"  SHA-256 {e['sha256']}" if "sha256" in e else f"  Git commit {e['git_commit']}")
        if e.get("note"):
            lines.append(f"  {e['note']}")
        lines.append("")
    return "\n".join(lines)


def check_link(entry, directory):
    """Downloads one source from its own link and checks it. Raises on failure."""
    name = re.sub(r"[^A-Za-z0-9.-]+", "_", f"{entry['name']}-{entry['version']}")
    path = pathlib.Path(directory) / f"{name}__{entry['url'].rsplit('/', 1)[-1]}"
    path.unlink(missing_ok=True)
    errors = []
    for url in filter(None, [entry["url"], entry.get("fallback_url")]):
        command = ["curl", "-fsSL", "--retry", "5", "--retry-all-errors", "--connect-timeout", "30",
                   "--speed-limit", "20000", "--speed-time", "30", "-o", str(path), url]
        if subprocess.run(command).returncode == 0:
            break
        errors.append(url)
        path.unlink(missing_ok=True)
    else:
        raise ValueError(f"{entry['name']}: no link works: {', '.join(errors)}")
    if "sha256" in entry:
        if pins.sha256(path) != entry["sha256"]:
            raise ValueError(f"{entry['name']}: {entry['url']} does not match its SHA-256")
    else:
        # A host's snapshot of a commit has no stable checksum, but a git archive
        # records which commit it was made from.
        unpacked = subprocess.run(["bunzip2", "-c", str(path)], capture_output=True)
        commit = subprocess.run(["git", "get-tar-commit-id"], input=unpacked.stdout, capture_output=True)
        if commit.stdout.decode().strip() != entry["git_commit"]:
            raise ValueError(f"{entry['name']}: {entry['url']} does not hold commit {entry['git_commit']}")
    return path


def verify(listed, cache, fresh, keep):
    if keep:
        pathlib.Path(keep).mkdir(parents=True, exist_ok=True)
    failures = []
    with tempfile.TemporaryDirectory() as scratch:
        directory = keep or (scratch if fresh else pathlib.Path(cache) / "source-check")
        pathlib.Path(directory).mkdir(parents=True, exist_ok=True)
        for entry in listed:
            try:
                if not fresh and "sha256" in entry:
                    source_archive(entry, cache)
                else:
                    check_link(entry, directory)
            except (ValueError, SystemExit) as error:
                failures.append(str(error))
    if failures:
        die("not every source is available:\n  " + "\n  ".join(failures))
    print(f"sources: {len(listed)} verified{' from their links' if fresh else ''}")


def pack(extracted, listed, components, version, out):
    """The release asset: the manifest, the recipes and how the app is built."""
    files = {"SOURCES.txt": manifest(components, listed, version).encode()}
    for c in components:
        if c["kind"] != "bottle":
            continue
        keg = pins.keg(extracted, c)
        recipes = list(keg.glob(".brew/*.rb"))
        if len(recipes) != 1:
            die(f"{c['name']}: no build recipe in its bottle")
        files[f"recipes/{c['name']}/{recipes[0].name}"] = recipes[0].read_bytes()
        for extra in ("INSTALL_RECEIPT.json", "sbom.spdx.json"):
            if (keg / extra).is_file():
                files[f"recipes/{c['name']}/{extra}"] = (keg / extra).read_bytes()
    for name in ("pins.json", "pins.py", "bundle.py", "build-dmg.sh", "entitlements.plist"):
        if (HERE / name).is_file():
            files[f"packaging/{name}"] = (HERE / name).read_bytes()
    with tarfile.open(out, "w:gz") as tar:
        for name, data in sorted(files.items()):
            info = tarfile.TarInfo(f"tidecomb-server-{version}-macos-sources/{name}")
            info.size, info.mode = len(data), 0o644
            tar.addfile(info, io.BytesIO(data))
    print(f"sources: wrote {out}")


def main(argv):
    if sys.version_info < (3, 12):
        die("needs Python 3.12 or newer (brew install python)")
    components = pins.load()
    with tempfile.TemporaryDirectory() as work:
        if argv[:1] == ["verify"] and len(argv) >= 2:
            cache, rest = argv[1], argv[2:]
            keep = None
            if "--keep" in rest:
                index = rest.index("--keep")
                keep = rest[index + 1]
                del rest[index:index + 2]
            if rest not in ([], ["--fresh"]):
                sys.exit(__doc__)
            rows, _ = crate_table(cache, components, work)
            verify(entries(components, rows), cache, bool(rest) or bool(keep), keep)
        elif argv[:1] == ["pack"] and len(argv) == 5:
            extracted, cache, version, out = argv[1:]
            rows, _ = crate_table(cache, components, work)
            pack(extracted, entries(components, rows), components, version, out)
        else:
            sys.exit(__doc__)


if __name__ == "__main__":
    main(sys.argv[1:])
