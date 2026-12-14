#!/usr/bin/env python3
"""Writes the license texts, notices and source list into the app.

    licenses.py <unpacked pins> <app Contents> <cache> <version>

Texts are taken from the downloads actually bundled, or from their pinned
source, so they follow the versions. A missing text stops the build. The notices
for many small packages (Rust crates, Go modules, web packages) are each one
file in which identical texts appear once, to keep the app small.

check_bundle.py checks the result separately.
"""

import hashlib
import json
import os
import pathlib
import shutil
import subprocess
import sys
import tarfile
import tempfile

HERE = pathlib.Path(__file__).resolve().parent
ROOT = HERE.parent.parent
sys.dont_write_bytecode = True
sys.path.insert(0, str(HERE))
import pins  # noqa: E402
import sources  # noqa: E402

# Qt's own record of the third-party code in its tree: these parts of qtbase are
# where QtCore, QtNetwork and QtXml and what they vendor come from. Some entries
# are for other platforms; listing too many is the safe direction.
QT_AREAS = ("src/corelib/", "src/network/", "src/xml/", "src/3rdparty/")


def die(message):
    sys.exit(f"licenses: {message}")


def write(path, data):
    if not data.strip():
        die(f"{path.name} would be empty")
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(data)


def flat(relative):
    """The file name a license file gets, keeping apart same-named ones."""
    return relative.replace("/", "_")


def combine(title, texts):
    """One notices file from [(owner, file name, bytes)], identical texts once."""
    grouped = {}
    for owner, name, data in sorted(texts):
        grouped.setdefault(hashlib.sha256(data.strip()).hexdigest(), (data, []))[1].append(f"{owner}: {name}")
    parts = [title.encode(), b""]
    for data, owners in sorted(grouped.values(), key=lambda g: g[1][0]):
        parts += [b"=" * 78, "\n".join(owners).encode(), b"-" * 78, data.strip(b"\n"), b""]
    return b"\n".join(parts) + b"\n"


def source_files(source, cache, keep):
    """{path: bytes} of the files in a source archive that keep(path) accepts.

    One pass in archive order: going back in a compressed tar decompresses it
    again from the start, which on qtbase costs many times the whole pass.
    """
    found = {}
    with tarfile.open(sources.source_archive(source, cache)) as tar:
        for member in tar:
            path = member.name.partition("/")[2]
            if member.isfile() and keep(path):
                found[path] = tar.extractfile(member).read()
    return found


def from_bottles(extracted, components, target):
    for c in components:
        if c["kind"] != "bottle":
            continue
        for relative in c["license_files"]:
            source = pins.keg(extracted, c) / relative
            if not source.is_file():
                die(f"{c['name']}: the bottle has no {relative}")
            write(target / c["name"] / flat(relative), source.read_bytes())


def from_sources(components, cache, target):
    """License files that only a component's source carries."""
    for c in components:
        wanted, blocks = c.get("source_license_files", []), c.get("source_license_blocks", [])
        if not wanted and not blocks:
            continue
        names = {*wanted, *(block["file"] for block in blocks)}
        files = source_files(c["sources"][0], cache, names.__contains__)

        def read(relative):
            if relative not in files:
                die(f"{c['name']}: its source has no {relative}")
            return files[relative]

        for relative in wanted:
            write(target / c["name"] / flat(relative), read(relative))
        for block in blocks:
            # A library kept in one source file states its license at the end.
            data = read(block["file"])
            start = data.rfind(block["from"].encode())
            if start < 0:
                die(f"{c['name']}: no license block in {block['file']}")
            write(target / c["name"] / block["name"], data[start:])


def qt_notices(components, cache, target):
    qt = sources.component(components, "qtbase")
    texts = []
    # Every file an attribution names is in these parts or in LICENSES/.
    tree = source_files(qt["sources"][0], cache, lambda p: p.startswith((*QT_AREAS, "LICENSES/")))

    def read(relative):
        if relative not in tree:
            die(f"qtbase: its source has no {relative} under {', '.join(QT_AREAS)} or LICENSES/")
        return tree[relative]

    for name in sorted(tree):
        if not (name.endswith("/qt_attribution.json") and name.startswith(QT_AREAS)):
            continue
        found = json.loads(read(name).decode(), strict=False)
        for item in found if isinstance(found, list) else [found]:
            owner = f"{item.get('Name', name)} {item.get('Version', '')}".strip()
            copyright_lines = item.get("Copyright", "")
            if isinstance(copyright_lines, list):
                copyright_lines = "\n".join(copyright_lines)
            header = f"License: {item.get('License', item.get('LicenseId', 'see below'))}\n{copyright_lines}"
            texts.append((owner, "copyright", header.encode()))
            files = item.get("LicenseFiles") or ([item["LicenseFile"]] if item.get("LicenseFile") else [])
            if files:
                for relative in files:
                    path = os.path.normpath(os.path.join(os.path.dirname(name), relative))
                    texts.append((owner, relative, read(path)))
            else:
                for word in item.get("LicenseId", "").replace("(", " ").replace(")", " ").split():
                    if f"LICENSES/{word}.txt" in tree:
                        texts.append((owner, word, read(f"LICENSES/{word}.txt")))
    if len(texts) < 20:
        die("found too few Qt attributions: has qtbase's layout changed?")
    write(target / "qtbase" / "third-party.txt",
          combine("Third-party code in Qt's source for QtCore, QtNetwork and QtXml.", texts))


def rust_notices(rows, notices, target):
    texts = []
    table = ["Rust crates that czkawka_cli's Cargo.lock reaches on macOS, a superset of those",
             "compiled in. Each crate is at https://crates.io/crates/<name>/<version>.",
             "A crate with no text below ships none; its license is the one named here.", ""]
    for row in rows:
        stem = f"{row['name']}-{row['version']}"
        table.append(f"{stem}  {row['license']}")
        for path in sorted((notices / stem).rglob("*")):
            if path.is_file():
                texts.append((stem, str(path.relative_to(notices / stem)), path.read_bytes()))
    write(target / "third-party-rust.txt", combine("\n".join(table), texts))


def go_notices(target):
    env = {**os.environ, "GOOS": "darwin", "GOARCH": "arm64", "CGO_ENABLED": "1"}
    listing = subprocess.run(
        ["go", "list", "-deps", "-f", "{{with .Module}}{{.Path}}@{{.Version}} {{.Dir}}{{end}}", "./cmd/tidecomb"],
        cwd=ROOT, env=env, capture_output=True, text=True, check=True).stdout
    goroot = subprocess.run(["go", "env", "GOROOT"], cwd=ROOT, capture_output=True, text=True,
                            check=True).stdout.strip()
    modules = dict(line.split(" ", 1) for line in set(listing.splitlines()) if line)
    modules = {m: [pathlib.Path(d)] for m, d in modules.items()}
    # Go's own LICENSE sits in GOROOT in a download from go.dev, and one folder
    # above it in Homebrew's package.
    modules["Go standard library"] = [pathlib.Path(goroot), pathlib.Path(goroot).parent]
    texts = []
    for module, directories in modules.items():
        if module.startswith("github.com/tidecomb/tidecomb-server@"):
            continue
        found = [p for d in directories for p in sorted(d.iterdir())
                 if p.is_file() and p.name.lower().startswith(("license", "licence", "copying", "notice", "patents"))]
        if not any(not p.name.lower().startswith(("notice", "patents")) for p in found):
            die(f"Go module {module} ships no license file")
        texts += [(module, p.name, p.read_bytes()) for p in found]
    write(target / "third-party-go.txt", combine("Go code compiled into tidecomb-server.", texts))


def web_notices(target, work):
    out = pathlib.Path(work) / "web"
    subprocess.run(["node", str(ROOT / "scripts" / "image-sources" / "web-notices.mjs"),
                    str(ROOT / "web"), str(out)], check=True)
    texts = [(p.parent.name, p.name, p.read_bytes()) for p in sorted(out.glob("*/*"))]
    write(target / "third-party-web.txt", combine("Web packages built into the dashboard.", texts))


def index(components, version):
    lines = [
        f"Licenses of the software in Tidecomb Server {version}", "",
        "Tidecomb itself is under the GNU AGPL version 3 or later (Tidecomb/).",
        "It runs the tools below as separate programs. It does not link them.", "",
        "Where to get the source of the GPL, LGPL and MPL parts: SOURCES.txt.", "",
        "These tools came from the downloads named in pins.json (published with the",
        "sources). Their library references are rewritten to load from inside the app,",
        "one path compiled into libggml is replaced, and every file is signed again.",
        "The LGPL libraries are separate files and can be replaced; after replacing one,",
        "sign the app again with your own identity, or it will not start.", "",
        "Each folder is named after the component and holds its license texts.", "",
    ]
    for c in components:
        where = f"  (inside {c['inside']})" if c["kind"] == "inside" else ""
        lines.append(f"  {c['name']} {c['version']}: {c['license']}{where}")
    lines += [
        "",
        "Also:",
        "  File::chdir, File::Slurper and File::Which, Perl modules copied with",
        "    ExifTool: the same terms as Perl 5 (Artistic or GPL), as each file states.",
        "    The Artistic text is in exiftool/; the GPL texts are in ffmpeg/.",
        "  czkawka/ and third-party-rust.txt: czkawka_cli and the Rust crates in it.",
        "    Among them rawler is LGPL-2.1 and the symphonia crates and mp4parse are",
        "    MPL-2.0.",
        "  qtbase/third-party.txt: third-party code in Qt.",
        "  third-party-go.txt and third-party-web.txt: code built into Tidecomb.", "",
    ]
    return "\n".join(lines).encode()


def main(argv):
    if len(argv) != 4:
        sys.exit(__doc__)
    extracted, contents, cache = (pathlib.Path(a).resolve() for a in argv[:3])
    version = argv[3]
    components = pins.load()
    target = contents / "Resources" / "licenses"
    if target.exists():
        shutil.rmtree(target)
    with tempfile.TemporaryDirectory() as work:
        from_bottles(extracted, components, target)
        from_sources(components, cache, target)
        write(target / "exiftool" / "Artistic-LICENSE.txt",
              (HERE / "licenses" / "exiftool-Artistic-LICENSE.txt").read_bytes())
        qt_notices(components, cache, target)
        rows, notices = sources.crate_table(cache, components, work)
        rust_notices(rows, notices, target)
        go_notices(target)
        web_notices(target, work)
        write(target / "Tidecomb" / "LICENSE", (ROOT / "LICENSE").read_bytes())
        write(target / "Tidecomb" / "NOTICE", (ROOT / "NOTICE").read_bytes())
        listed = sources.entries(components, rows)
        write(target / "SOURCES.txt", sources.manifest(components, listed, version).encode())
        write(target / "README.txt", index(components, version))


if __name__ == "__main__":
    main(sys.argv[1:])
