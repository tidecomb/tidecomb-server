#!/usr/bin/env python3
"""Puts the pinned media tools into Tidecomb Server.app.

    bundle.py <unpacked pins dir> <app Contents dir>

A bottle as downloaded names its libraries with @@HOMEBREW_...@@ placeholders
or @rpath, and czkawka_cli names /opt/homebrew. Every such reference is
rewritten to @executable_path/lib/<file>, following the references until the
set is closed, and all LC_RPATH entries are removed. A reference that no pinned
download satisfies stops the build.

Rewriting invalidates code signatures, so everything must be signed afterwards.
"""

import os
import pathlib
import re
import shutil
import subprocess
import sys

sys.dont_write_bytecode = True
sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent))
import pins  # noqa: E402

# Copied into Helpers/: destination name -> (component, path in its keg).
PROGRAMS = {
    "ffmpeg": ("ffmpeg", "bin/ffmpeg"),
    "ffprobe": ("ffmpeg", "bin/ffprobe"),
    # Upstream renamed heif-convert to heif-dec; the server looks for either.
    "heif-convert": ("libheif", "bin/heif-dec"),
    "heif-thumbnailer": ("libheif", "bin/heif-thumbnailer"),
    "whisper-cli": ("whisper.cpp", "bin/whisper-cli"),
}
# ggml's compute backends are opened by name at run time, so no reference leads
# to them. A CPU backend and Metal are both required, and there are three CPU
# variants because ggml picks the one matching the chip it runs on. No BLAS:
# unmeasured on macOS.
GGML_BACKENDS = ["libggml-metal.so", "libggml-cpu-apple_m1.so",
                 "libggml-cpu-apple_m2_m3.so", "libggml-cpu-apple_m4.so"]
KID3_FRAMEWORKS = ["libkid3-core.dylib", "QtCore.framework", "QtNetwork.framework", "QtXml.framework"]


def die(message):
    sys.exit(f"bundle: {message}")


def run(*command):
    result = subprocess.run(command, capture_output=True, text=True)
    if result.returncode != 0:
        die(f"{' '.join(command)}: {result.stderr.strip()}")
    return result.stdout


def references(path):
    """The library install names a Mach-O file loads, without its own id."""
    own = run("otool", "-D", str(path)).splitlines()[1:]
    lines = run("otool", "-L", str(path)).splitlines()[1:]
    names = [line.strip().split(" (compatibility")[0] for line in lines]
    return [n for n in names if n not in own]


def rpaths(path):
    return re.findall(r"cmd LC_RPATH\n\s*cmdsize \d+\n\s*path (.+?) \(offset", run("otool", "-l", str(path)))


def library_index(extracted, components):
    """Maps a library file name (symlinks included) to the real file."""
    index = {}
    for component in components:
        if component["kind"] != "bottle":
            continue
        for path in sorted(pins.keg(extracted, component).glob("lib/*.dylib")):
            real = path.resolve()
            if index.setdefault(path.name, real) != real:
                die(f"two pinned components provide {path.name}")
    return index


def install(source, target):
    target.parent.mkdir(parents=True, exist_ok=True)
    shutil.copyfile(source, target)
    target.chmod(0o755)


def bundle_macho(extracted, contents, components):
    by_name = {c["name"]: c for c in components}
    helpers = contents / "Helpers"
    index = library_index(extracted, components)

    todo = []
    for name, (component, relative) in PROGRAMS.items():
        install(pins.keg(extracted, by_name[component]) / relative, helpers / name)
        todo.append(helpers / name)
    ggml = pins.keg(extracted, by_name["ggml"])
    for name in GGML_BACKENDS:
        install(ggml / "libexec" / name, helpers / name)
        todo.append(helpers / name)
    czkawka = by_name["czkawka"]
    install(extracted / "czkawka" / czkawka["file"], helpers / "czkawka_cli")
    todo.append(helpers / "czkawka_cli")

    while todo:
        target = todo.pop()
        changes = []
        for reference in references(target):
            if reference.startswith(("/usr/lib/", "/System/Library/")):
                continue
            source = index.get(os.path.basename(reference))
            if source is None:
                die(f"{target.name} needs {reference}, which no pinned component provides")
            library = helpers / "lib" / source.name
            if not library.exists():
                install(source, library)
                todo.append(library)
            changes += ["-change", reference, f"@executable_path/lib/{source.name}"]
        if target.parent.name == "lib":
            changes += ["-id", f"@executable_path/lib/{target.name}"]
        for path in rpaths(target):
            changes += ["-delete_rpath", path]
        if changes:
            run("install_name_tool", *changes, str(target))


def patch_ggml(contents, components):
    """ggml scans a backend directory compiled into libggml at Homebrew's build
    time, which does not exist on a user's Mac. Replacing it with "." restores
    the scan: it resolves relative to whisper-cli's own folder (measured
    2026-09-03). The string is NUL-padded, so the file keeps its length. This
    fails loudly because a ggml update could move or change the string, which
    would ship a whisper-cli that finds no backend at all."""
    version = next(c["version"] for c in components if c["name"] == "ggml")
    needle = f"/opt/homebrew/Cellar/ggml/{version}/libexec".encode()
    libraries = [p for p in (contents / "Helpers" / "lib").glob("libggml.*.dylib")]
    if len(libraries) != 1:
        die("expected exactly one libggml.*.dylib")
    data = libraries[0].read_bytes()
    if data.count(needle) != 1:
        die(f"{libraries[0].name}: expected the backend path {needle.decode()} exactly once")
    libraries[0].write_bytes(data.replace(needle, b".".ljust(len(needle), b"\0")))


def bundle_exiftool(extracted, contents, components):
    """exiftool is a Perl script, so it lives under Resources: codesign treats
    anything else under Contents/ as code and will not seal loose .pm files. The
    upstream script under libexec/bin finds its modules relative to itself, also
    through the Helpers symlink; Homebrew's bin/exiftool has an absolute path.
    Only Image/ and File/ are needed. The rest of Homebrew's set includes a
    nested Mach-O that breaks signing. File/ also holds File::chdir,
    File::Slurper and File::Which; pins.json lists them."""
    component = next(c for c in components if c["name"] == "exiftool")
    libexec = pins.keg(extracted, component) / "libexec"
    target = contents / "Resources" / "exiftool"
    (target / "lib").mkdir(parents=True)
    script = (libexec / "bin" / "exiftool").read_bytes()
    fixed = pins.relocated(script)
    # Stop, rather than ship a script with no interpreter, if a newer bottle
    # starts differently.
    if fixed == script or b"@@HOMEBREW" in fixed:
        die("exiftool: the script does not start with the expected Perl placeholder line")
    (target / "exiftool").write_bytes(fixed)
    for folder in ("Image", "File"):
        shutil.copytree(libexec / "lib" / "perl5" / folder, target / "lib" / folder)
    for path in target.rglob("*"):
        path.chmod(0o755 if path.is_dir() else 0o644)
    (target / "exiftool").chmod(0o755)
    (contents / "Helpers" / "exiftool").symlink_to("../Resources/exiftool/exiftool")


def bundle_kid3(extracted, contents):
    """Mirrors the part of kid3.app that kid3-cli needs. Its references are
    already relative (@executable_path/../Frameworks).

    PlugIns is not optional: kid3 reads and writes no format itself. Without the
    TagLib plugin kid3-cli opens a file, writes nothing, prints nothing and exits
    0, so ratings and tags on video and audio silently are not saved.
    verify-bundle.sh round-trips a real tag for that reason. Only the metadata
    plugin is taken: the import plugins need Qt frameworks left out here."""
    app = extracted / "kid3" / "kid3.app" / "Contents"
    target = contents / "Helpers" / "kid3"
    install(app / "MacOS" / "kid3-cli", target / "MacOS" / "kid3-cli")
    for name in KID3_FRAMEWORKS:
        source, destination = app / "Frameworks" / name, target / "Frameworks" / name
        if source.is_dir():
            shutil.copytree(source, destination, symlinks=True)
        else:
            install(source, destination)
    install(app / "PlugIns" / "libtaglibmetadata.dylib", target / "PlugIns" / "libtaglibmetadata.dylib")
    (contents / "Helpers" / "kid3-cli").symlink_to("kid3/MacOS/kid3-cli")


def main(argv):
    if len(argv) != 2:
        sys.exit(__doc__)
    extracted, contents = (pathlib.Path(a).resolve() for a in argv)
    components = pins.load()
    bundle_macho(extracted, contents, components)
    patch_ggml(contents, components)
    bundle_exiftool(extracted, contents, components)
    bundle_kid3(extracted, contents)


if __name__ == "__main__":
    main(sys.argv[1:])
