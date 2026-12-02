#!/usr/bin/env python3
"""Checks what a built Tidecomb Server.app holds. Fails on anything it cannot
account for.

    check_bundle.py <app> <unpacked pins> <cache> [--pins <pins.json>]

It reads the app, not the build script's account of it:
  - every file is ours, a binary of a pinned download (matched by Mach-O UUID),
    a file identical to one in a pinned download, or a license text
  - no file holds an unreplaced Homebrew placeholder (@@HOMEBREW_...@@), and every
    script's interpreter is a system program that exists
  - every pinned component is in the app
  - no binary needs a newer macOS than MIN_MACOS, which Info.plist also states
  - libraries load only from macOS or from inside the app
  - no DVD or Blu-ray library, by file name or by name inside a binary. This is
    a name search: renamed and stripped static code would pass it
  - every component has its license texts, also every Go module in the server
    binary and every Rust crate whose path czkawka_cli carries
  - every copyleft component and crate is in SOURCES.txt with its checksum

verify-bundle.sh checks that the tools run; test_gates.py shows these checks
failing on broken copies. Whether the source links work is sources.py's job.
"""

import hashlib
import json
import os
import pathlib
import plistlib
import re
import subprocess
import sys
import tempfile

HERE = pathlib.Path(__file__).resolve().parent
ROOT = HERE.parent.parent
sys.dont_write_bytecode = True
sys.path.insert(0, str(HERE))
import pins  # noqa: E402
import sources  # noqa: E402

MIN_MACOS = "26.0"
DISC_LIBRARIES = re.compile(rb"libdvd|dvdcss|dvdread|dvdnav|libbluray|libaacs|libbdplus|dvdcpxm", re.I)
DISC_FILE_NAMES = re.compile(r"dvd|bluray|bdnav|libaacs|bdplus", re.I)
OUR_BINARIES = {"MacOS/TidecombServer", "MacOS/tidecomb-server"}
OUR_FILES = {"Info.plist", "Resources/AppIcon.icns", "Resources/StatusIconTemplate.png",
             "Resources/StatusIconTemplate@2x.png"}
MACHO_MAGIC = (b"\xcf\xfa\xed\xfe", b"\xca\xfe\xba\xbe")
CRATE_PATH = re.compile(rb"cargo/registry/src/[^/\0]+/([A-Za-z0-9_-]+-\d+\.\d+\.\d+(?:-[a-z]+\.\d+)?)")


def output(*command):
    return subprocess.run(command, capture_output=True, text=True, check=True).stdout


def is_macho(path):
    with open(path, "rb") as f:
        return f.read(4) in MACHO_MAGIC


def load_commands(path):
    return output("otool", "-l", str(path))


def uuid_of(commands):
    found = re.search(r"cmd LC_UUID\n\s*cmdsize \d+\n\s*uuid (\S+)", commands)
    return found.group(1) if found else None


def version_tuple(text):
    return tuple(int(part) for part in text.split("."))


def pinned_files(extracted, components):
    """({uuid: component}, {sha256: component}) for the unpacked downloads."""
    uuids, hashes = {}, {}
    for c in components:
        if c["kind"] == "inside":
            continue
        for path in (pathlib.Path(extracted) / c["name"]).rglob("*"):
            if path.is_symlink() or not path.is_file():
                continue
            if is_macho(path):
                found = uuid_of(load_commands(path))
                if found:
                    uuids[found] = c["name"]
            else:
                data = path.read_bytes()
                hashes[hashlib.sha256(data).hexdigest()] = c["name"]
                # The one change the build makes to a script (see pins.relocated).
                hashes[hashlib.sha256(pins.relocated(data)).hexdigest()] = c["name"]
    return uuids, hashes


class Check:
    def __init__(self, app):
        self.contents = pathlib.Path(app).resolve() / "Contents"
        self.failures = []

    def fail(self, message):
        self.failures.append(message)

    def relative(self, path):
        return str(path.relative_to(self.contents))

    def files(self):
        for path in sorted(self.contents.rglob("*")):
            if "_CodeSignature" in path.parts or path.name == "CodeResources":
                continue
            if path.is_symlink():
                target = path.resolve()
                if not target.exists() or not target.is_relative_to(self.contents):
                    self.fail(f"{self.relative(path)}: link leads outside the app or nowhere")
            elif path.is_file():
                yield path

    def inventory(self, uuids, hashes, components):
        """Accounts for every file; returns the Mach-O files."""
        present, binaries = set(), []
        for path in self.files():
            name = self.relative(path)
            macho = is_macho(path)
            if macho:
                binaries.append(path)
            if name in OUR_BINARIES or name in OUR_FILES or name.startswith("Resources/licenses/"):
                if macho and name not in OUR_BINARIES:
                    self.fail(f"{name}: a binary where only text belongs")
                continue
            if macho:
                found = uuids.get(uuid_of(load_commands(path)))
                if not found:
                    self.fail(f"{name}: a binary that no pinned download holds")
            else:
                found = hashes.get(pins.sha256(path))
                if not found:
                    self.fail(f"{name}: not identical to any file in a pinned download")
            if found:
                present.add(found)
        for c in components:
            if c["kind"] != "inside" and c["name"] not in present:
                self.fail(f"pins.json has {c['name']}, but nothing from it is in the app")
        return binaries

    def placeholders_and_interpreters(self):
        """A bottle's files can hold @@HOMEBREW_...@@ where Homebrew fills in a
        path at install time. In a script it left no interpreter, and exiftool
        did not run while every other check passed."""
        for path in self.files():
            name = self.relative(path)
            data = path.read_bytes()
            if b"@@HOMEBREW" in data:
                self.fail(f"{name}: holds an unreplaced Homebrew placeholder")
            if data.startswith(b"#!") and not name.startswith("Resources/licenses/"):
                words = data.split(b"\n", 1)[0][2:].decode(errors="replace").split()
                interpreter = words[0] if words else ""
                system = interpreter.startswith(("/usr/bin/", "/bin/", "/usr/libexec/"))
                if not (system and pathlib.Path(interpreter).is_file()):
                    self.fail(f"{name}: its interpreter {interpreter or '(none)'} is not a program in macOS")

    def minimum_macos(self, binaries):
        with open(self.contents / "Info.plist", "rb") as f:
            stated = plistlib.load(f).get("LSMinimumSystemVersion")
        if stated != MIN_MACOS:
            self.fail(f"Info.plist states macOS {stated}, not {MIN_MACOS}")
        for path in binaries:
            found = re.findall(r"^\s*minos (\S+)$", load_commands(path), re.M)
            if not found:
                self.fail(f"{self.relative(path)}: states no minimum macOS")
            elif max(map(version_tuple, found)) > version_tuple(MIN_MACOS):
                self.fail(f"{self.relative(path)}: needs macOS {found[0]}, newer than {MIN_MACOS}")

    def references(self, binaries):
        helpers = self.contents / "Helpers"
        for path in binaries:
            name = self.relative(path)
            executable_dir = helpers / "kid3" / "MacOS" if path.is_relative_to(helpers / "kid3") else helpers
            own = output("otool", "-D", str(path)).splitlines()[1:]
            for line in output("otool", "-L", str(path)).splitlines()[1:]:
                reference = line.strip().split(" (compatibility")[0]
                if reference in own or reference.startswith(("/usr/lib/", "/System/Library/")):
                    continue
                if reference.startswith("@executable_path/") and path.is_relative_to(helpers):
                    target = (executable_dir / reference.removeprefix("@executable_path/")).resolve()
                    if target.is_file() and target.is_relative_to(self.contents):
                        continue
                self.fail(f"{name}: loads {reference}, which is not part of macOS or the app")
            if path.is_relative_to(helpers / "kid3"):
                continue  # kid3's own build, left as it is
            if "cmd LC_RPATH" in load_commands(path) and name not in OUR_BINARIES:
                self.fail(f"{name}: still has an LC_RPATH")

    def disc_libraries(self, binaries):
        for path in sorted(self.contents.rglob("*")):
            relative = self.relative(path)
            if not relative.startswith("Resources/") and DISC_FILE_NAMES.search(path.name):
                self.fail(f"{relative}: DVD or Blu-ray file name")
        for path in binaries:
            found = DISC_LIBRARIES.search(path.read_bytes())
            if found:
                self.fail(f"{self.relative(path)}: names a DVD or Blu-ray library ({found.group().decode()})")

    def text(self, relative):
        """A license file's bytes; records a failure and returns b'' if absent."""
        path = self.contents / "Resources" / "licenses" / relative
        data = path.read_bytes() if path.is_file() else b""
        if not data.strip():
            self.fail(f"license text missing or empty: {relative}")
            return b""
        return data

    def licenses(self, extracted, components):
        for c in components:
            name = c["name"]
            expected = c.get("license_files", []) + c.get("source_license_files", [])
            expected += [b["name"] for b in c.get("source_license_blocks", [])]
            if not expected and name not in ("exiftool", "qtbase"):
                self.fail(f"pins.json names no license text for {name}")
            for relative in expected:
                data = self.text(f"{name}/{relative.replace('/', '_')}")
                if data and c["kind"] == "bottle" and relative in c.get("license_files", []):
                    if data != (pins.keg(extracted, c) / relative).read_bytes():
                        self.fail(f"license text differs from the bundled package's: {name}/{relative}")
        for name in ("README.txt", "SOURCES.txt", "exiftool/Artistic-LICENSE.txt", "qtbase/third-party.txt",
                     "third-party-web.txt"):
            self.text(name)
        for name in ("LICENSE", "NOTICE"):
            if self.text(f"Tidecomb/{name}") != (ROOT / name).read_bytes():
                self.fail(f"Tidecomb/{name} is not the repository's")
        web = self.text("third-party-web.txt").decode(errors="replace")
        for package in json.loads((ROOT / "web" / "package.json").read_text())["dependencies"]:
            if not re.search(rf"^{re.escape(package.replace('/', '_'))}-\d", web, re.M):
                self.fail(f"no notice for the web package {package}")
        go = self.text("third-party-go.txt").decode(errors="replace")
        server = self.contents / "MacOS" / "tidecomb-server"
        for line in output("go", "version", "-m", str(server)).splitlines():
            fields = line.split()
            if fields[:1] == ["dep"] and f"{fields[1]}@{fields[2]}: " not in go:
                self.fail(f"no notice for the Go module {fields[1]} {fields[2]}")

    def source_list(self, components, rows):
        """Every copyleft part is listed, and czkawka's embedded crates are known."""
        listing = self.text("SOURCES.txt").decode(errors="replace")
        for c in components:
            offers_only_copyleft = sources.copyleft_only(c["license"].split(" (")[0])
            if not c["copyleft"] and offers_only_copyleft:
                self.fail(f"{c['name']} is {c['license']} but not marked copyleft")
        try:
            wanted = sources.entries(components, rows)
        except SystemExit as error:
            self.fail(str(error))
            return
        for entry in wanted:
            checksum = entry.get("sha256") or entry["git_commit"]
            if entry["url"] not in listing or checksum not in listing:
                self.fail(f"SOURCES.txt lacks the source of {entry['name']} {entry['version']}")
        table = self.text("third-party-rust.txt").decode(errors="replace")
        # A path may carry a version's "+build" suffix, which CRATE_PATH cuts off:
        # both sides are compared without it.
        known = {f"{r['name']}-{r['version'].split('+')[0]}": f"{r['name']}-{r['version']}" for r in rows}
        embedded = {m.decode() for m in CRATE_PATH.findall((self.contents / "Helpers" / "czkawka_cli").read_bytes())}
        if len(embedded) < 100:
            self.fail(f"found only {len(embedded)} crate paths in czkawka_cli: has the format changed?")
        for stem in sorted(embedded):
            if stem not in known:
                self.fail(f"czkawka_cli carries the crate {stem}, which its Cargo.lock does not reach")
            elif not re.search(rf"^{re.escape(known[stem])}  ", table, re.M):
                self.fail(f"no notice entry for the crate {stem}")


def main(argv):
    if sys.version_info < (3, 12):
        sys.exit("check_bundle: needs Python 3.12 or newer")
    pins_path = pins.PINS
    if "--pins" in argv:
        index = argv.index("--pins")
        pins_path = argv[index + 1]
        del argv[index:index + 2]
    if len(argv) != 3:
        sys.exit(__doc__)
    app, extracted, cache = argv
    components = pins.load(pins_path)
    check = Check(app)
    if not (check.contents / "Info.plist").is_file():
        sys.exit(f"check_bundle: no app at {app}")
    with tempfile.TemporaryDirectory() as work:
        rows, _ = sources.crate_table(cache, components, work)
        binaries = check.inventory(*pinned_files(extracted, components), components)
        if len(binaries) < len(OUR_BINARIES) + 1:
            check.fail("the app holds hardly any binaries")
        check.placeholders_and_interpreters()
        check.minimum_macos(binaries)
        check.references(binaries)
        check.disc_libraries(binaries)
        check.licenses(extracted, components)
        check.source_list(components, rows)
    if check.failures:
        print(f"check_bundle: FAIL, {len(check.failures)} problem(s)", file=sys.stderr)
        for failure in check.failures:
            print(f"  {failure}", file=sys.stderr)
        sys.exit(1)
    print(f"check_bundle: PASS ({len(binaries)} binaries, {len(components)} components, "
          f"macOS {MIN_MACOS} or later)")


if __name__ == "__main__":
    main(sys.argv[1:])
