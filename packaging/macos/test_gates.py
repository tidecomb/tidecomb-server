#!/usr/bin/env python3
"""Shows each packaging check failing on a bad input, and passing on a good one.

    test_gates.py <app> <unpacked pins> <cache>       (task macos:test:gates)

Every case works on its own copy; the app given is not changed. A case passes
only when the check fails AND its output holds the expected words, so a check
that fails for some other reason does not count.
"""

import json
import os
import pathlib
import shutil
import subprocess
import sys
import tempfile

HERE = pathlib.Path(__file__).resolve().parent
sys.dont_write_bytecode = True
sys.path.insert(0, str(HERE))
import pins  # noqa: E402
import sources  # noqa: E402


def run(*command):
    return subprocess.run(command, capture_output=True, text=True)


def edit(path, old, new):
    data = path.read_bytes()
    assert old in data, f"{path.name}: nothing to replace"
    path.write_bytes(data.replace(old, new, 1))


# --- ways to break an app (contents = <copy>/Contents) ------------------------
LIC = "Resources/licenses"


def remove_license(contents):
    (contents / LIC / "lame" / "COPYING").unlink()


def empty_license(contents):
    (contents / LIC / "qtbase" / "third-party.txt").write_text("")


def change_license(contents):
    (contents / LIC / "x265" / "COPYING").write_text("not the license\n")


def drop_go_notices(contents):
    path = contents / LIC / "third-party-go.txt"
    path.write_text(path.read_text(errors="replace").replace("github.com/spf13/cobra@", "removed@"))


def drop_crate_notice(contents):
    path = contents / LIC / "third-party-rust.txt"
    edit(path, b"\nrawler-0.7.2  ", b"\nremoved-0.0.0  ")


def drop_source(contents):
    # x265's own link, read from the pins so a move of that pin cannot make this edit miss.
    link = next(c for c in pins.load() if c["name"] == "x265")["sources"][0]["url"]
    edit(contents / LIC / "SOURCES.txt", link.encode(), b"https://example.invalid")


def disc_file_name(contents):
    shutil.copyfile(contents / "Helpers" / "lib" / "libopus.0.dylib",
                    contents / "Helpers" / "lib" / "libdvdcss.2.dylib")


def disc_string(contents):
    with open(contents / "Helpers" / "ffmpeg", "ab") as f:
        f.write(b"\0dvdcss_open\0")


def unknown_binary(contents):
    shutil.copyfile("/bin/ls", contents / "Helpers" / "extra-tool")


def stray_file(contents):
    (contents / "Helpers" / "notes.sh").write_text("echo hello\n")


def changed_script(contents):
    with open(contents / "Resources" / "exiftool" / "exiftool", "a") as f:
        f.write("\n# changed\n")


def placeholder_left(contents):
    with open(contents / "Resources" / "exiftool" / "lib" / "File" / "Which.pm", "ab") as f:
        f.write(b"\n# @@HOMEBREW_PREFIX@@/opt/x\n")


def script_without_interpreter(contents):
    path = contents / "Resources" / "exiftool" / "exiftool"
    data = path.read_bytes().split(b"\n", 1)
    path.write_bytes(b"#!/nonexistent/perl\n" + data[1])


def placeholder_shebang(contents):
    path = contents / "Resources" / "exiftool" / "exiftool"
    data = path.read_bytes().split(b"\n", 1)
    path.write_bytes(b"#!@@HOMEBREW_PERL@@\n" + data[1])


def missing_component(contents):
    shutil.rmtree(contents / "Helpers" / "kid3")
    (contents / "Helpers" / "kid3-cli").unlink()


def newer_binary(contents):
    target = contents / "Helpers" / "lib" / "libopus.0.dylib"
    result = run("vtool", "-set-build-version", "macos", "27.0", "27.0", "-replace",
                 "-output", str(target), str(target))
    assert result.returncode == 0, result.stderr


def old_plist(contents):
    edit(contents / "Info.plist", b"<string>26.0</string>", b"<string>13.0</string>")


def homebrew_reference(contents):
    result = run("install_name_tool", "-change", "@executable_path/lib/libvmaf.3.dylib",
                 "/opt/homebrew/opt/libvmaf/lib/libvmaf.3.dylib", str(contents / "Helpers" / "ffmpeg"))
    assert result.returncode == 0, result.stderr


def leftover_rpath(contents):
    result = run("install_name_tool", "-add_rpath", "@loader_path/../lib", str(contents / "Helpers" / "ffprobe"))
    assert result.returncode == 0, result.stderr


def outside_link(contents):
    (contents / "Helpers" / "outside").symlink_to("/usr/bin/true")


APP_CASES = [
    ("a license file removed", remove_license, "license text missing or empty: lame/COPYING"),
    ("a license file emptied", empty_license, "missing or empty: qtbase/third-party.txt"),
    ("a license text replaced", change_license, "differs from the bundled package's: x265/COPYING"),
    ("a Go notice removed", drop_go_notices, "no notice for the Go module github.com/spf13/cobra"),
    ("a crate notice removed", drop_crate_notice, "no notice entry for the crate rawler-0.7.2"),
    ("a source entry removed", drop_source, "SOURCES.txt lacks the source of x265"),
    ("a DVD library file", disc_file_name, "libdvdcss.2.dylib: DVD or Blu-ray file name"),
    ("a DVD name inside a binary", disc_string, "names a DVD or Blu-ray library (dvdcss)"),
    ("an unknown binary", unknown_binary, "extra-tool: a binary that no pinned download holds"),
    ("a stray file", stray_file, "notes.sh: not identical to any file"),
    ("a changed Perl script", changed_script, "exiftool/exiftool: not identical to any file"),
    ("a Homebrew placeholder left in a file", placeholder_left, "holds an unreplaced Homebrew placeholder"),
    ("a script with an interpreter that is not in macOS", script_without_interpreter, "is not a program in macOS"),
    ("the exiftool script as the bottle ships it", placeholder_shebang, "holds an unreplaced Homebrew placeholder"),
    ("a component left out", missing_component, "pins.json has kid3, but nothing from it"),
    ("a binary for a newer macOS", newer_binary, "needs macOS 27.0"),
    ("Info.plist claiming an older macOS", old_plist, "Info.plist states macOS 13.0"),
    ("a Homebrew library reference", homebrew_reference, "which is not part of macOS or the app"),
    ("a leftover LC_RPATH", leftover_rpath, "still has an LC_RPATH"),
    ("a link out of the app", outside_link, "link leads outside the app"),
]


# --- ways to break pins.json ---------------------------------------------------
def named(components, name):
    return next(c for c in components if c["name"] == name)


def no_source_for_copyleft(components):
    del named(components, "x264")["sources"]


def copyleft_unmarked(components):
    named(components, "lame")["copyleft"] = False


def new_license_entry(components):
    named(components, "dav1d")["license_files"].append("LICENSE.missing")


PIN_CASES = [
    ("a copyleft component with no source", no_source_for_copyleft, "x264 is copyleft and pins.json gives no source"),
    ("a copyleft component not marked so", copyleft_unmarked, "lame is LGPL-2.0-or-later but not marked copyleft"),
    ("a pinned license text that is absent", new_license_entry, "missing or empty: dav1d/LICENSE.missing"),
]


class Results:
    def __init__(self):
        self.failed = 0

    def report(self, name, ok, detail=""):
        print(f"  {'ok  ' if ok else 'FAIL'} {name}")
        if not ok:
            self.failed += 1
            print("       " + detail.strip().replace("\n", "\n       ")[-1500:])


def check(app, extracted, cache, pins_file=None):
    command = [sys.executable, "-I", str(HERE / "check_bundle.py"), str(app), str(extracted), str(cache)]
    if pins_file:
        command += ["--pins", str(pins_file)]
    return run(*command)


def raises(function, expected):
    """(ok, detail): function must fail with a message holding expected."""
    try:
        function()
    except (SystemExit, ValueError) as error:
        return expected in str(error), str(error)
    return False, "it did not fail"


def download_cases(results, work):
    good = work / "good.txt"
    good.write_text("the source\n")
    checksum = pins.sha256(good)
    cache = work / "cache"
    cache.mkdir()
    url = good.as_uri()
    results.report("a download with the wrong checksum is refused",
                   *raises(lambda: pins.download(url, "0" * 64, cache), "does not match the pin"))
    pins.download(url, checksum, cache)
    (cache / checksum).write_text("tampered\n")
    results.report("a changed cached download is refused",
                   *raises(lambda: pins.download(url, checksum, cache), "cached file does not match"))

    entry = {"name": "example", "version": "1", "url": url, "sha256": checksum}
    sources.check_link(entry, work)
    results.report("a working source link passes", True)
    results.report("a source link that changed is refused",
                   *raises(lambda: sources.check_link({**entry, "sha256": "0" * 64}, work), "does not match"))
    gone = {**entry, "url": (work / "gone.txt").as_uri()}
    results.report("a source link that is gone is refused",
                   *raises(lambda: sources.check_link(gone, work), "no link works"))
    results.report("a gone link with a working fallback passes",
                   bool(sources.check_link({**gone, "fallback_url": url}, work)))
    results.report("verify reports every failing link",
                   *raises(lambda: sources.verify([gone], cache, True, None), "not every source is available"))

    repo = work / "repo"
    git = ["git", "-C", str(repo), "-c", "user.name=t", "-c", "user.email=t@example.invalid",
           "-c", "commit.gpgsign=false"]
    repo.mkdir()
    run("git", "init", "-q", str(repo))
    (repo / "a").write_text("a\n")
    run(*git, "add", "a")
    run(*git, "commit", "-q", "--no-verify", "-m", "one")
    commit = run(*git, "rev-parse", "HEAD").stdout.strip()
    tar = work / "snapshot.tar"
    run(*git, "archive", "-o", str(tar), "HEAD")
    run("bzip2", "-f", str(tar))
    snapshot = {"name": "example", "version": "2", "url": (work / "snapshot.tar.bz2").as_uri(), "git_commit": commit}
    sources.check_link(snapshot, work)
    results.report("a snapshot of the pinned commit passes", True)
    results.report("a snapshot of another commit is refused",
                   *raises(lambda: sources.check_link({**snapshot, "git_commit": "1" * 40}, work),
                           "does not hold commit"))


def main(argv):
    if len(argv) != 3:
        sys.exit(__doc__)
    app, extracted, cache = (pathlib.Path(a).resolve() for a in argv)
    results = Results()
    with tempfile.TemporaryDirectory(dir=app.parent) as scratch:
        work = pathlib.Path(scratch)

        def copy():
            target = work / "App.app"
            shutil.rmtree(target, ignore_errors=True)
            # -c clones on APFS, so a copy costs neither time nor space.
            subprocess.run(["cp", "-Rc", str(app), str(target)], check=True)
            return target

        print("== content check")
        good = check(copy(), extracted, cache)
        results.report("the untouched app passes", good.returncode == 0, good.stderr)
        for name, mutate, expected in APP_CASES:
            target = copy()
            mutate(target / "Contents")
            got = check(target, extracted, cache)
            results.report(f"fails on {name}", got.returncode != 0 and expected in got.stderr, got.stderr or "passed")
        for name, mutate, expected in PIN_CASES:
            components = pins.load()
            mutate(components)
            pins_file = work / "pins.json"
            pins_file.write_text(json.dumps({"components": components}))
            got = check(copy(), extracted, cache, pins_file)
            results.report(f"fails on {name}", got.returncode != 0 and expected in got.stderr, got.stderr or "passed")

        print("== ffmpeg compatibility check")
        # A bundled ffmpeg that starts but does nothing must fail the build. The first
        # test to run an ffmpeg command fails, so this takes seconds, not a minute.
        broken = copy()
        stub = broken / "Contents/Helpers/ffmpeg"
        stub.unlink()
        stub.write_text('#!/bin/sh\n[ "$1" = "-version" ] && echo "ffmpeg version 0.0 stub" && exit 0\nexit 1\n')
        stub.chmod(0o755)
        out = run(str(HERE / "compat-check.sh"), str(broken))
        results.report("compat-check fails on an ffmpeg that does nothing",
                       out.returncode != 0 and "FAIL" in out.stderr, out.stderr or "passed")

        print("== downloads and source links")
        (work / "links").mkdir()
        download_cases(results, work / "links")

    if results.failed:
        sys.exit(f"test_gates: {results.failed} case(s) FAILED")
    print("test_gates: every case behaved as expected")


if __name__ == "__main__":
    main(sys.argv[1:])
