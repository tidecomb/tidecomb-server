#!/usr/bin/env python3
"""Shows the signing, notary and publish checks refusing bad input.

    test_release.py <app>                         (task macos:test:release)

Nothing is uploaded, no tag or release is made and Apple is not contacted: the
publish cases replace every command that could do so, and fail if one would run.

The cases on real signatures need an app signed with Developer ID (build one
with `task release:macos:build`). On any other app they are reported as
SKIPPED, apart from the check that an ad-hoc app is refused.
"""

import contextlib
import io
import json
import pathlib
import shutil
import subprocess
import sys
import tempfile

HERE = pathlib.Path(__file__).resolve().parent
sys.dont_write_bytecode = True
sys.path.insert(0, str(HERE))
import pins  # noqa: E402
import release  # noqa: E402
import signing  # noqa: E402

TEAM = "ABCDE12345"
GOOD = f"""CodeDirectory v=20500 size=300 flags=0x10000(runtime) hashes=1+2 location=embedded
Authority=Developer ID Application: Example Person ({TEAM})
Authority=Developer ID Certification Authority
Authority=Apple Root CA
Timestamp=Jan 1, 2027 at 1:00:00 PM
TeamIdentifier={TEAM}
"""

failed = []


def report(name, ok, detail=""):
    print(f"  {'ok  ' if ok else 'FAIL'} {name}")
    if not ok:
        failed.append(name)
        print(f"       {detail}")


def refuses(name, function, expected):
    """function must stop with a message holding expected."""
    try:
        with contextlib.redirect_stdout(io.StringIO()):
            function()
    except SystemExit as error:
        report(name, expected in str(error), str(error))
    else:
        report(name, False, "it did not refuse")


def signature_cases():
    print("== reading a signature")
    report("a release signature passes", signing.problems_in(GOOD, "", TEAM) == [],
           str(signing.problems_in(GOOD, "", TEAM)))
    cases = [
        ("an unsigned or ad-hoc binary", GOOD.replace("Authority=", "Nothing="), "", "unsigned or ad-hoc"),
        ("an Apple Development certificate",
         GOOD.replace("Developer ID Application:", "Apple Development:"), "", "not signed with a Developer ID"),
        ("another team", GOOD.replace(f"TeamIdentifier={TEAM}", "TeamIdentifier=ZZZZZ99999"), "", "expected team"),
        ("no secure timestamp", GOOD.replace("Timestamp=", "Signed Time="), "", "no secure timestamp"),
        ("no hardened runtime", GOOD.replace("0x10000(runtime)", "0x0(none)"), "", "no hardened runtime"),
        ("get-task-allow", GOOD, "<key>com.apple.security.get-task-allow</key><true/>", "get-task-allow"),
        ("disabled library validation", GOOD,
         "<key>com.apple.security.cs.disable-library-validation</key><true/>", "disable-library-validation"),
    ]
    for name, details, entitlements, expected in cases:
        found = "; ".join(signing.problems_in(details, entitlements, TEAM))
        report(f"refuses {name}", expected in found, found or "no problem found")

    print("== choosing the identity")
    one = f'  1) 00 "Developer ID Application: Example Person ({TEAM})"\n'
    report("one identity is picked", signing.pick_identity(one)[1] == TEAM)
    refuses("refuses a keychain with only a development certificate",
            lambda: signing.pick_identity('  1) 00 "Apple Development: x (A1B2C3D4E5)"\n'),
            "no valid Developer ID")
    two = one + '  2) 01 "Developer ID Application: Other (ZZZZZ99999)"\n'
    refuses("refuses two identities with none chosen", lambda: signing.pick_identity(two), "several")
    refuses("refuses an unknown DEVELOPER_ID", lambda: signing.pick_identity(one, "Developer ID Application: No"),
            "names no valid")


def notary_cases():
    print("== reading the notary service's answer")
    report("Accepted passes", release.notary_result('{"status":"Accepted","id":"1"}') == (True, "1"))
    for name, output in [("Invalid", '{"status":"Invalid","id":"2"}'),
                         ("In Progress after a timeout", '{"status":"In Progress","id":"3"}'),
                         ("an answer with no status", '{"id":"4"}'), ("output that is not JSON", "Error: x")]:
        report(f"refuses {name}", release.notary_result(output)[0] is False)
    for name, code, text in [("a rejected image", 3, "dmg: rejected"),
                             ("an accepted but unnotarized image", 0, "dmg: accepted\nsource=Developer ID")]:
        refuses(f"refuses {name}",
                lambda: release.gatekeeper(["sh", "-c", f'printf "%s" "$0" >&2; exit {code}', text], "x"),
                "Gatekeeper does not accept")


def wait_cases():
    print("== waiting for the notary credentials (a locked screen)")

    def fake(results):
        """A checker that answers from `results`, and a clock that only the sleeps advance."""
        state = {"calls": 0, "now": 0.0, "slept": 0}

        def check():
            answer = results[min(state["calls"], len(results) - 1)]
            state["calls"] += 1
            return answer

        def sleep(seconds):
            state["now"] += seconds
            state["slept"] += 1

        return state, dict(check=check, sleep=sleep, clock=lambda: state["now"])

    locked = (False, "Error: No Keychain password item found for profile: x")
    state, use = fake([(True, "")])
    release.wait_for_profile(**use)
    report("readable at once: no waiting", state["slept"] == 0, state)
    state, use = fake([locked, locked, (True, "")])
    try:
        with contextlib.redirect_stdout(io.StringIO()):
            release.wait_for_profile(limit=600, interval=30, **use)
    except SystemExit as error:
        report("unreadable twice, then readable: waits and goes on", False, f"it gave up: {error}")
    else:
        report("unreadable twice, then readable: waits and goes on", state["slept"] == 2 and state["calls"] == 3, state)
    state, use = fake([locked])
    refuses("never readable: stops at the limit and says why",
            lambda: release.wait_for_profile(limit=120, interval=30, **use), "could not be read for 2 minutes")
    report("it tried every interval and not more", state["slept"] == 4 and state["calls"] == 5, state)
    process = release.keep_awake()
    try:
        report("keep awake runs caffeinate for this process",
               process is not None and process.poll() is None and "-d" in process.args and "-w" in process.args,
               process and process.args)
    finally:
        if process:
            process.terminate()
            process.wait()


def version_cases():
    for bad in ["", "1.2", "v1.2.3", "1.2.3-rc1", "01.2.3", "1.2.3;x"]:
        refuses(f"refuses the version '{bad}'", lambda: release.check_version(bad), "VERSION must be")


def notes_cases():
    notes = release.release_notes("1.2.3")
    report("the notes name the image by this release's version",
           f"{release.IMAGE}:1.2.3\n" in notes and f"{release.IMAGE}:1.2.3-source" in notes, notes)
    report("the notes never point at `latest`", "latest" not in notes, notes)
    report("the notes list the mature builds first: macOS, the image, then the experimental Windows zip",
           notes.index("## macOS") < notes.index("## Container image") < notes.index("## Windows"), notes)
    report("the notes list the Windows zip and its sources, and call it experimental",
           "tidecomb-1.2.3-windows-amd64.zip" in notes and "tidecomb-1.2.3-windows-sources.tar.gz" in notes
           and "experimental" in notes, notes)


def guidance_cases():
    built = release.after_build("1.2.3", False)
    report("a finished build names the next command, with its version",
           "task macos:test:isolated VERSION=1.2.3" in built, built)
    candidate = release.after_build("1.2.3", True)
    report("a candidate build offers no next command and says it cannot be published",
           "macos:test:isolated" not in candidate and "never be published" in candidate, candidate)
    steps = release.next_steps("1.2.3")
    wanted = ("-f version=1.2.3", "task release:macos:publish VERSION=1.2.3", "v1.2.3",
              "gh release view v1.2.3", "Publish release")
    report("the steps that remain name the image run, the draft, the tag and the check",
           all(w in steps for w in wanted), steps)
    draft = release.after_draft("1.2.3", "https://example.invalid/draft")
    report("the draft's message gives its link and says what to do on GitHub",
           "https://example.invalid/draft" in draft and "Publish release" in draft and "v1.2.3" in draft, draft)


class Repo:
    """What git and gh would answer. Any command that changes GitHub is a fault."""

    def __init__(self):
        self.status, self.head, self.on_main = "", "a" * 40, True
        self.release, self.tag, self.gate = "release not found", "", None
        self.changed = []

    def capture(self, *command):
        if command[:2] == ("git", "status"):
            return True, self.status
        if command[:2] == ("git", "rev-parse"):
            return True, self.head
        if command[:3] == ("git", "merge-base", "--is-ancestor"):
            return self.on_main, ""
        if command[:3] == ("gh", "auth", "status"):
            return True, ""
        if command[:3] == ("gh", "release", "view"):
            return (True, "{}") if self.release is None else (False, self.release)
        if command[:2] == ("git", "ls-remote"):
            return True, self.tag
        raise AssertionError(f"unexpected command: {command}")

    def must(self, *command, env=None):
        if command[:2] == ("git", "fetch"):
            return
        if "verify" in command:  # sources.py verify
            if self.gate == "sources":
                sys.exit("sources: not every source is available")
            return
        self.changed.append(command)
        raise SystemExit("reached the release")

    def image(self, dmg, team):
        if self.gate == "image":
            sys.exit("release: Gatekeeper does not accept the image")


def publish_cases(work):
    print("== publish refuses")
    version = "9.9.9"
    out = work / "release" / version
    out.mkdir(parents=True)
    dmg, archive = release.asset_names(version)
    (out / dmg).write_bytes(b"image")
    (out / archive).write_bytes(b"sources")
    good = {"version": version, "commit": "a" * 40, "candidate": False,
            "assets": {name: pins.sha256(out / name) for name in (dmg, archive)}}

    saved = (release.BUILD, release.capture, release.must, release.check_image, signing.identity)
    release.BUILD = work
    signing.identity = lambda: ("Developer ID Application: Example", TEAM)

    def attempt(record=good, **state):
        repo = Repo()
        for key, value in state.items():
            setattr(repo, key, value)
        release.capture, release.must, release.check_image = repo.capture, repo.must, repo.image
        if record is None:
            (out / "record.json").unlink(missing_ok=True)
        else:
            (out / "record.json").write_text(json.dumps(record))
        return repo

    def case(name, expected, **arguments):
        repo = attempt(**arguments)
        refuses(f"refuses {name}", lambda: release.publish(version), expected)
        report(f"  and makes no release ({name})", not repo.changed, str(repo.changed))

    try:
        # The good case: every check passes and the next step is the draft.
        repo = attempt()
        refuses("a good record gets as far as creating the release", lambda: release.publish(version),
                "reached the release")
        command = repo.changed[0] if repo.changed else ()
        report("  as a draft pinned to the built commit",
               "--draft" in command and command[command.index("--target") + 1] == "a" * 40, str(command))

        notes = (out / "release-notes.md").read_text()
        report("  its notes name both files, the image to pull at this version and its package page",
               dmg in notes and archive in notes and f"docker pull {release.IMAGE}:9.9.9\n" in notes
               and release.PACKAGE_PAGE in notes, notes)

        case("with no record", "no record", record=None)
        case("a candidate build", "candidate", record={**good, "candidate": True})
        case("a record of another version", "another version", record={**good, "version": "9.9.8"})
        case("a record without the sources archive", "does not name exactly",
             record={**good, "assets": {dmg: good["assets"][dmg]}})
        case("changes in the tree", "has changes", status=" M file")
        case("another commit checked out", "not the commit", head="b" * 40)
        case("a commit that is not on main", "not on origin/main", on_main=False)
        case("an existing release", "already exists", release=None)
        case("an existing tag", "already exists on origin", tag="abc refs/tags/v9.9.9")
        case("when GitHub cannot be asked", "could not tell", release="HTTP 500")
        case("an image that fails its checks", "Gatekeeper", gate="image")
        case("a dead source link", "not every source", gate="sources")
        (out / dmg).write_bytes(b"image, rebuilt")
        case("an image changed since the build", "has changed since")
        (out / dmg).unlink()
        case("a missing image", "missing or has changed")

        downloads = work / "downloads"
        downloads.mkdir()
        (downloads / dmg).write_bytes(b"image")
        (downloads / archive).write_bytes(b"sources")
        release.compare_downloads(downloads, good)
        report("matching downloads pass", True)
        (downloads / dmg).write_bytes(b"other")
        refuses("refuses a download that differs", lambda: release.compare_downloads(downloads, good),
                "DO NOT publish")
    finally:
        release.BUILD, release.capture, release.must, release.check_image, signing.identity = saved


def codesign(*arguments):
    subprocess.run(["codesign", *arguments], capture_output=True, check=True)


def real_signature_cases(app, work):
    print("== signatures of the built app")
    signer = signing.run("codesign", "-dv", "--verbose=4", str(app)).stderr
    developer_id = f"Authority={signing.PREFIX}" in signer
    if not developer_id:
        found = signing.check_app(app, TEAM)
        report("refuses an app that is not signed with Developer ID",
               any("unsigned or ad-hoc" in f or "not signed with a Developer ID" in f for f in found),
               str(found[:3]))
        print("  SKIPPED: removed, replaced and weakened signatures on a Developer ID build "
              "(this app is not one)")
        return
    identity, team = signing.identity()
    report("the untouched app passes", signing.check_app(app, team) == [], str(signing.check_app(app, team)[:5]))
    # Entitlements can only be attached to a program, not to a library.
    victim = pathlib.Path("Contents/Helpers/lib/libopus.0.dylib")
    program = pathlib.Path("Contents/Helpers/ffprobe")
    entitlements = work / "get-task-allow.plist"
    entitlements.write_text('<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict>'
                            '<key>com.apple.security.get-task-allow</key><true/></dict></plist>')
    base = ["--force", "--sign", identity]
    cases = [
        ("a removed signature", victim, ["--remove-signature"], "signature does not verify"),
        ("an ad-hoc signature", victim, ["--force", "--sign", "-"], "unsigned or ad-hoc"),
        ("a signature without a secure timestamp", victim,
         base + ["--options", "runtime", "--timestamp=none"], "no secure timestamp"),
        ("a signature without hardened runtime", victim, base + ["--timestamp"], "no hardened runtime"),
        ("a program with get-task-allow", program,
         base + ["--timestamp", "--options", "runtime", "--entitlements", str(entitlements)], "get-task-allow"),
    ]
    for name, path, arguments, expected in cases:
        target = work / "App.app"
        shutil.rmtree(target, ignore_errors=True)
        subprocess.run(["cp", "-Rc", str(app), str(target)], check=True)
        codesign(*arguments, str(target / path))
        found = [f for f in signing.check_app(target, team) if f.startswith(str(path))]
        report(f"refuses {name}", any(expected in f for f in found), str(found or "not reported"))
    found = signing.check_app(app, "ZZZZZ99999")
    report("refuses an app signed by another team", any("expected team" in f for f in found))


def main(argv):
    if len(argv) != 1:
        sys.exit(__doc__)
    app = pathlib.Path(argv[0]).resolve()
    signature_cases()
    notary_cases()
    wait_cases()
    print("== versions")
    version_cases()
    print("== release notes")
    notes_cases()
    guidance_cases()
    with tempfile.TemporaryDirectory() as work:
        publish_cases(pathlib.Path(work))
    with tempfile.TemporaryDirectory(dir=app.parent) as work:
        real_signature_cases(app, pathlib.Path(work))
    if failed:
        sys.exit(f"test_release: {len(failed)} case(s) FAILED")
    print("test_release: every case that ran behaved as expected")


if __name__ == "__main__":
    main(sys.argv[1:])
