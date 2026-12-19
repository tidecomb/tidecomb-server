#!/usr/bin/env python3
"""The macOS release, in two steps that never overlap.

    release.py build <x.y.z> [--candidate] [--submit-to-apple] [--keep-sources <dir>]
    release.py publish <x.y.z>
    release.py next <x.y.z>

build   makes the file and publishes nothing:
          preflight, build, content check, every source link, Developer ID
          signing, signature check. With --submit-to-apple it then notarizes and
          staples the app, makes the disk image from it, signs, notarizes and
          staples that, checks the result as Gatekeeper would, and writes
          record.json. --submit-to-apple SENDS THE BUILD TO APPLE; without it
          the run ends with a signed, unnotarized app to test.
        --candidate allows a commit that is not origin/main; such a build can be
        tested but never published.
publish uploads what build recorded, never rebuilding: the same file, from the
        same commit on origin/main, passing the checks again. It makes a DRAFT
        release, downloads the assets back and compares them. A person tests the
        download and publishes the draft on GitHub; that creates the tag.

next    checks that a finished build of that version is recorded and unchanged, then
        prints the steps that remain (the image, the draft, GitHub). `task
        macos:test:isolated VERSION=x.y.z` ends with it.

Any failed check stops the run. The notary credentials stay in the keychain
(profile NOTARY_PROFILE, default tidecomb-notary).
"""

import json
import os
import pathlib
import re
import shutil
import subprocess
import sys
import tempfile
import time

HERE = pathlib.Path(__file__).resolve().parent
ROOT = HERE.parent.parent
sys.dont_write_bytecode = True
sys.path.insert(0, str(HERE))
import pins  # noqa: E402
import signing  # noqa: E402

CACHE = ROOT / ".cache" / "macos-pins"
BUILD = ROOT / "dist" / "macos"
EXTRACTED = BUILD / "pins"
APP = BUILD / "Tidecomb Server.app"
NOTARY_PROFILE = os.environ.get("NOTARY_PROFILE", "tidecomb-notary")
REPOSITORY = "tidecomb/tidecomb-server"
IMAGE = "ghcr.io/tidecomb/tidecomb-server"
PACKAGE_PAGE = "https://github.com/tidecomb/tidecomb-server/pkgs/container/tidecomb-server"


def die(message):
    sys.exit(f"release: {message}")


def step(message):
    print(f"\n==> release: {message}", flush=True)


# What a failed `gh` read says when the network, not the answer, failed. A definite
# answer ("release not found", a bad login) is never retried.
TRANSIENT = re.compile(r"timeout|timed out|connection (reset|refused)|EOF|TLS|temporar|"
                       r"\b(429|500|502|503|504)\b|server error|no such host|network is unreachable", re.I)
GH_WAITS = (3, 9, 27)


def capture(*command):
    """Runs a command that is only read from; returns (ok, output).

    A `gh` read that fails for a transient reason is tried again, waiting longer each
    time: these are one-shot API calls, and one dropped connection should not end a
    release. Nothing that writes goes through here."""
    waits = iter(GH_WAITS if command and command[0] == "gh" else ())
    while True:
        result = subprocess.run(command, cwd=ROOT, capture_output=True, text=True)
        if result.returncode == 0:
            return True, result.stdout.strip()
        text = result.stderr.strip()
        wait = next(waits, None)
        if wait is None or not TRANSIENT.search(text):
            return False, text
        print(f"    gh failed ({text.splitlines()[0][:100]}); trying again in {wait}s", flush=True)
        time.sleep(wait)


def must(*command, env=None):
    if subprocess.run(command, cwd=ROOT, env=env).returncode != 0:
        die(f"failed: {' '.join(str(c) for c in command)}")


def read(*command):
    ok, text = capture(*command)
    if not ok:
        die(f"failed: {' '.join(command)}: {text}")
    return text


def release_dir(version):
    return BUILD / "release" / version


def asset_names(version):
    return f"Tidecomb-Server-{version}-arm64.dmg", f"tidecomb-server-{version}-macos-sources.tar.gz"


# --- preflight ----------------------------------------------------------------
def check_version(version):
    if not re.fullmatch(r"(0|[1-9]\d*)(\.(0|[1-9]\d*)){2}", version):
        die(f"VERSION must be x.y.z, not '{version}'")


def check_clean():
    if read("git", "status", "--porcelain"):
        die("the working tree has changes: a release is built from a commit")


def head_commit():
    return read("git", "rev-parse", "HEAD")


def check_on_main(commit, exact):
    """The commit is origin/main (exact), or is part of it."""
    must("git", "fetch", "--quiet", "--no-tags", "origin", "main")
    if exact:
        if commit != read("git", "rev-parse", "FETCH_HEAD"):
            die("HEAD is not origin/main: release from main, or use --candidate to test")
    elif not capture("git", "merge-base", "--is-ancestor", commit, "FETCH_HEAD")[0]:
        die(f"commit {commit[:12]} is not on origin/main")


def check_no_release(version):
    tag = f"v{version}"
    ok, text = capture("gh", "release", "view", tag, "--repo", REPOSITORY, "--json", "isDraft")
    if ok:
        die(f"a release {tag} already exists; this task does not change or delete one")
    if "release not found" not in text:
        die(f"could not tell whether release {tag} exists: {text}")
    if read("git", "ls-remote", "--tags", "origin", f"refs/tags/{tag}"):
        die(f"the tag {tag} already exists on origin")


# --- notarization -------------------------------------------------------------
def notary_result(output):
    """(accepted, submission id) from `notarytool submit --output-format json`.
    notarytool can exit 0 for a submission Apple rejected, so only the status
    counts."""
    try:
        result = json.loads(output)
    except ValueError:
        return False, None
    return result.get("status") == "Accepted", result.get("id")


def profile_works():
    """(ok, output) of asking the notary service for the submission history: it needs the
    stored credentials and sends no build."""
    return capture("xcrun", "notarytool", "history", "--keychain-profile", NOTARY_PROFILE)


def wait_for_profile(limit=3600, interval=30, check=profile_works, sleep=time.sleep, clock=time.monotonic):
    """Returns once the stored notary credentials can be read; stops after `limit` seconds.

    The first submission is made minutes after the build starts and the second about half
    an hour later. While the Mac's screen is locked the credential lookup fails, and
    notarytool reports that as "No Keychain password item found" although the item is
    there (2026-12-02: the image submission failed that way after the app had been
    accepted). Waiting here lets unlocking the Mac fix it, with no build lost."""
    deadline = clock() + limit
    waited = False
    while True:
        ok, text = check()
        if ok:
            if waited:
                print("release: the notary credentials can be read again", flush=True)
            return
        if clock() >= deadline:
            die(f"the notary credentials '{NOTARY_PROFILE}' could not be read for {limit // 60} minutes: {text}")
        if not waited:
            step("cannot read the notary credentials (a locked screen does this): unlock the Mac; "
                 f"trying again every {interval}s for up to {limit // 60} minutes")
            waited = True
        sleep(interval)


def keep_awake():
    """Keeps the display and the Mac awake until this process ends (caffeinate -d -i -w).

    The display sleeping locks the screen, which is what made the credentials unreadable.
    Locking the screen by hand still does it. Returns the process, or None if there is no caffeinate."""
    try:
        return subprocess.Popen(["caffeinate", "-d", "-i", "-w", str(os.getpid())])
    except OSError as problem:
        print(f"release: warning: could not keep the Mac awake ({problem}); do not let the screen lock", flush=True)
        return None


def notarize(path):
    wait_for_profile()
    step(f"sending {path.name} to Apple's notary service (this can take several minutes)")
    result = subprocess.run(
        ["xcrun", "notarytool", "submit", str(path), "--keychain-profile", NOTARY_PROFILE,
         "--wait", "--timeout", "1h", "--output-format", "json"],
        capture_output=True, text=True)
    accepted, submission = notary_result(result.stdout)
    if result.returncode != 0 or not accepted:
        print(result.stdout, result.stderr, sep="\n")
        if submission:
            subprocess.run(["xcrun", "notarytool", "log", submission, "--keychain-profile", NOTARY_PROFILE])
        die(f"Apple did not accept {path.name}")
    print(f"release: accepted (submission {submission})")


def staple(path):
    must("xcrun", "stapler", "staple", str(path))
    must("xcrun", "stapler", "validate", str(path))


# --- checks of the finished image ---------------------------------------------
def gatekeeper(command, what):
    """spctl must accept, and for a notarized reason."""
    result = subprocess.run(command, capture_output=True, text=True)
    if result.returncode != 0 or "source=Notarized Developer ID" not in result.stderr:
        die(f"Gatekeeper does not accept {what} as notarized: {result.stderr.strip()}")


def check_image(dmg, team):
    """Everything that must hold for the file people download."""
    must("hdiutil", "verify", "-quiet", str(dmg))
    signing.require_signed_image(dmg, team)
    must("xcrun", "stapler", "validate", str(dmg))
    gatekeeper(["spctl", "-a", "-t", "open", "--context", "context:primary-signature", "-vv", str(dmg)], dmg.name)
    with tempfile.TemporaryDirectory() as mount:
        read("diskutil", "image", "attach", "--nobrowse", "--readOnly", "--mountPoint", mount, str(dmg))
        try:
            app = pathlib.Path(mount) / APP.name
            signing.require_signed(app, team)
            must("xcrun", "stapler", "validate", str(app))
            gatekeeper(["spctl", "-a", "-t", "exec", "-vv", str(app)], app.name)
            must(str(HERE / "verify-bundle.sh"), str(app))
            must(sys.executable, "-I", str(HERE / "check_bundle.py"), str(app), str(EXTRACTED), str(CACHE))
        finally:
            subprocess.run(["diskutil", "eject", mount], stdout=subprocess.DEVNULL, check=False)


# --- build --------------------------------------------------------------------
def build(version, candidate, submit, keep_sources):
    check_version(version)
    step("preflight")
    check_clean()
    commit = head_commit()
    if not candidate:
        check_on_main(commit, exact=True)
    identity, team = signing.identity()
    if submit:
        # Contacts Apple to try the stored credentials; sends no build.
        ok, text = profile_works()
        if not ok:
            die(f"the notary profile '{NOTARY_PROFILE}' does not work: {text}")
        keep_awake()  # a submission waits half an hour or more; the screen must not lock meanwhile

    out = release_dir(version)
    shutil.rmtree(out, ignore_errors=True)  # an earlier record must not survive a failed run
    out.mkdir(parents=True)
    dmg, archive = (out / name for name in asset_names(version))

    step("building the dashboard from the lock file")
    # web/dist is not in Git and gets compiled into the server: build it afresh.
    must("npm", "ci", "--prefix", "web")
    must("npm", "run", "build", "--prefix", "web")

    step("building and signing the app")
    must(str(HERE / "build-dmg.sh"),
         env={**os.environ, "VERSION": version, "SKIP_DMG": "1", "DEVELOPER_ID": identity})
    check_clean()

    step("checking the app")
    must(str(HERE / "verify-bundle.sh"), str(APP))
    # The bundled ffmpeg does what the server asks of it (about 2 minutes, generated media).
    must(str(HERE / "compat-check.sh"), str(APP))
    must(sys.executable, "-I", str(HERE / "check_bundle.py"), str(APP), str(EXTRACTED), str(CACHE))
    signing.require_signed(APP, team)

    step("checking every source link and packing the sources archive")
    verify = [sys.executable, "-I", str(HERE / "sources.py"), "verify", str(CACHE), "--fresh"]
    if keep_sources:
        verify += ["--keep", str(pathlib.Path(keep_sources).expanduser() / version)]
    must(*verify)
    must(sys.executable, "-I", str(HERE / "sources.py"), "pack", str(EXTRACTED), str(CACHE), version, str(archive))

    if not submit:
        step(f"stopped before Apple: the signed app is at {APP}")
        print("Nothing was sent anywhere. It is not notarized and there is no record to publish.")
        return

    with tempfile.TemporaryDirectory() as work:
        zipped = pathlib.Path(work) / "app.zip"
        must("ditto", "-c", "-k", "--keepParent", str(APP), str(zipped))
        notarize(zipped)
    staple(APP)

    step("making, signing and notarizing the disk image")
    must(str(HERE / "make-dmg.sh"), str(APP), str(dmg))
    must("codesign", "--force", "--timestamp", "--sign", identity, str(dmg))
    signing.require_signed_image(dmg, team)
    notarize(dmg)
    staple(dmg)

    step("checking the finished image")
    check_image(dmg, team)
    check_clean()
    if head_commit() != commit:
        die("HEAD moved during the build")
    record = {"version": version, "commit": commit, "candidate": candidate,
              "assets": {p.name: pins.sha256(p) for p in (dmg, archive)}}
    (out / "record.json").write_text(json.dumps(record, indent=1) + "\n")
    step(f"built and checked: {dmg}")
    print(json.dumps(record, indent=1))
    print(after_build(version, candidate))


# --- publish ------------------------------------------------------------------
def load_record(version):
    """The record of a build, with its files still exactly as recorded."""
    out = release_dir(version)
    path = out / "record.json"
    if not path.is_file():
        die(f"no record of a finished build of {version}: run build with --submit-to-apple first")
    record = json.loads(path.read_text())
    if record.get("version") != version:
        die("the record is for another version")
    if record.get("candidate") is not False:
        die("this is a candidate build, which cannot be published: build again from main")
    if sorted(record.get("assets", {})) != sorted(asset_names(version)):
        die("the record does not name exactly the image and its sources archive")
    for name, checksum in record["assets"].items():
        if not (out / name).is_file() or pins.sha256(out / name) != checksum:
            die(f"{name} is missing or has changed since it was built and checked")
    return record


def release_notes(version):
    dmg, archive = asset_names(version)
    # The image shares this release's number (since 0.2.2), so the notes name it exactly: `latest`
    # moves, and a release's notes must keep pointing at the image it was cut with. The draft is made
    # before the image is published, so the image must be published before the draft is.
    # Order: the tested, mature builds first (macOS, the image), the experimental one (Windows) last.
    return (f"## macOS (Apple Silicon, macOS 26 or later)\n\n"
            f"- `{dmg}`: signed and notarized.\n"
            f"- `{archive}`: where the source of the bundled GPL, LGPL and MPL software is, with the build "
            f"recipes. The same list is in the app under Contents/Resources/licenses/SOURCES.txt.\n\n"
            f"## Container image (`linux/amd64` and `linux/arm64`)\n\n"
            f"```\ndocker pull {IMAGE}:{version}\n```\n\n"
            f"Its source is the image `{IMAGE}:{version}-source`. "
            f"[Package page, with every version]({PACKAGE_PAGE}).\n\n"
            f"## Windows (amd64, experimental)\n\n"
            f"- `tidecomb-{version}-windows-amd64.zip`: a portable build. It is experimental and is not code-signed.\n"
            f"- `tidecomb-{version}-windows-sources.tar.gz`: where the source of the bundled GPL, LGPL and MPL "
            f"software is, with the build recipes.\n")


def after_build(version, candidate):
    if candidate:
        return "\nNothing is published. A candidate build can be tested but its record can never be published."
    return (f"\nNothing is published. Next, test this exact file:\n\n"
            f"    task macos:test:isolated VERSION={version}\n")


def next_steps(version):
    """What is left once the build and its tests have passed."""
    tag = f"v{version}"
    return (f"\nThe macOS build of {version} is recorded and unchanged. What is left:\n\n"
            f"1. The container image, unless {IMAGE}:{version} is already published:\n\n"
            f"    gh workflow run image.yml --repo {REPOSITORY} --ref main -f version={version}\n\n"
            f"   Watch it and approve the `release` gate once check-image has passed on both\n"
            f"   architectures: https://github.com/{REPOSITORY}/actions/workflows/image.yml\n"
            f"   The run ends with a summary that links the package page.\n\n"
            f"2. Make the draft release (not public until you publish it):\n\n"
            f"    task release:macos:publish VERSION={version}\n\n"
            f"3. On GitHub, open the draft, read its notes and click Publish release; that creates\n"
            f"   the tag {tag}. If anything is wrong, do not publish.\n\n"
            f"4. Check the result:\n\n"
            f"    gh release view {tag} --repo {REPOSITORY}\n")


def after_draft(version, url):
    return (f"\nIt is not public. Next, on GitHub:\n\n"
            f"1. Open the draft: {url}\n"
            f"2. Click Publish release; that creates the tag v{version}. If anything is wrong,\n"
            f"   do not publish it.\n\n"
            f"The image should already be published: {PACKAGE_PAGE}\n"
            f"Then check: gh release view v{version} --repo {REPOSITORY}\n")


def publish(version):
    check_version(version)
    step("preflight")
    record = load_record(version)
    check_clean()
    if head_commit() != record["commit"]:
        die(f"HEAD is not the commit this was built from ({record['commit'][:12]})")
    check_on_main(record["commit"], exact=False)
    read("gh", "auth", "status")
    check_no_release(version)
    _, team = signing.identity()
    out = release_dir(version)
    dmg, archive = (out / name for name in asset_names(version))

    step("checking the image and the source links again")
    check_image(dmg, team)
    must(sys.executable, "-I", str(HERE / "sources.py"), "verify", str(CACHE), "--fresh")
    load_record(version)  # the checks above must not have changed the files

    step("creating the draft release")
    tag = f"v{version}"
    notes = out / "release-notes.md"
    notes.write_text(release_notes(version))
    # --target: without it GitHub would put the new tag on the default branch,
    # whatever this image was built from.
    must("gh", "release", "create", tag, str(dmg), str(archive), "--repo", REPOSITORY, "--draft",
         "--target", record["commit"], "--title", tag, "--notes-file", str(notes))

    step("downloading the draft's assets to compare them")
    with tempfile.TemporaryDirectory() as downloaded:
        must("gh", "release", "download", tag, "--repo", REPOSITORY, "--dir", downloaded)
        compare_downloads(pathlib.Path(downloaded), record)
    url = read("gh", "release", "view", tag, "--repo", REPOSITORY, "--json", "url", "--jq", ".url")
    step(f"draft ready, and its assets match what was checked: {url}")
    print(after_draft(version, url))


def compare_downloads(directory, record):
    found = {p.name: pins.sha256(p) for p in directory.iterdir()}
    if found != record["assets"]:
        die("the draft's assets differ from what was built and checked: DO NOT publish the draft")


def main(argv):
    if sys.version_info < (3, 12):
        die("needs Python 3.12 or newer")
    if len(argv) >= 2 and argv[0] == "build":
        version, flags = argv[1], argv[2:]
        keep = None
        if "--keep-sources" in flags:
            index = flags.index("--keep-sources")
            if index + 1 >= len(flags):
                sys.exit(__doc__)
            keep = flags[index + 1]
            del flags[index:index + 2]
        if set(flags) - {"--candidate", "--submit-to-apple"}:
            sys.exit(__doc__)
        build(version, "--candidate" in flags, "--submit-to-apple" in flags, keep)
    elif len(argv) == 2 and argv[0] == "publish":
        publish(argv[1])
    elif len(argv) == 2 and argv[0] == "next":
        load_record(argv[1])
        print(next_steps(argv[1]))
    else:
        sys.exit(__doc__)


if __name__ == "__main__":
    main(sys.argv[1:])
