#!/usr/bin/env python3
"""The Developer ID identity, and checks of what was signed with it.

    signing.py identity                    the identity a release would use
    signing.py check <app> <team id>       every binary in the app
    signing.py check-app <app>             the same, for the team of the keychain's identity

No identity name or team id is stored in the repository: both are read from the
keychain when needed. DEVELOPER_ID picks one if the keychain holds several.
"""

import os
import pathlib
import re
import subprocess
import sys

sys.dont_write_bytecode = True
MACHO_MAGIC = (b"\xcf\xfa\xed\xfe", b"\xca\xfe\xba\xbe")
PREFIX = "Developer ID Application: "


def run(*command):
    return subprocess.run(command, capture_output=True, text=True)


def die(message):
    sys.exit(f"signing: {message}")


def pick_identity(listing, wanted=None):
    """(identity name, team id) from `security find-identity` output."""
    names = sorted(set(re.findall(rf'"({PREFIX}[^"]+)"', listing)))
    if wanted:
        if wanted not in names:
            die("DEVELOPER_ID names no valid Developer ID Application identity in the keychain")
        names = [wanted]
    if not names:
        die("the keychain has no valid Developer ID Application identity")
    if len(names) > 1:
        die("the keychain has several Developer ID Application identities: set DEVELOPER_ID to one")
    team = re.search(r"\(([A-Z0-9]{10})\)$", names[0])
    if not team:
        die("the identity's name does not end in a team id")
    return names[0], team.group(1)


def identity():
    listing = run("security", "find-identity", "-v", "-p", "codesigning").stdout
    return pick_identity(listing, os.environ.get("DEVELOPER_ID"))


def problems_in(details, entitlements, team, binary=True):
    """What is wrong with one signature, from `codesign -dv --verbose=4` output
    and the entitlements it carries. binary is False for a disk image, which
    has no hardened runtime."""
    found = []
    authority = re.search(r"^Authority=(.*)$", details, re.M)
    if not authority:
        found.append("not signed with a certificate (unsigned or ad-hoc)")
    elif not authority.group(1).startswith(PREFIX):
        found.append("not signed with a Developer ID Application certificate")
    signer = re.search(r"^TeamIdentifier=(.*)$", details, re.M)
    if not signer or signer.group(1) != team:
        found.append("not signed by the expected team")
    # A secure timestamp prints as "Timestamp="; without one codesign prints
    # "Signed Time=", the signing Mac's own clock.
    if not re.search(r"^Timestamp=", details, re.M):
        found.append("no secure timestamp")
    if binary and not re.search(r"^CodeDirectory .*flags=0x[0-9a-f]+\([^)]*\bruntime\b", details, re.M):
        found.append("no hardened runtime")
    # The app needs none. In particular not get-task-allow, which notarization
    # refuses, or disable-library-validation (removed 2026-12-01: everything is
    # signed by one team, and it would let helpers load other signers' code).
    keys = re.findall(r"<key>([^<]+)</key>|\[Key\] (\S+)", entitlements)
    if keys:
        found.append("carries entitlements: " + ", ".join(a or b for a, b in keys))
    return found


def signature_of(path):
    details = run("codesign", "-dv", "--verbose=4", str(path))
    entitlements = run("codesign", "-d", "--entitlements", "-", "--xml", str(path))
    return details.stderr, entitlements.stdout


def is_macho(path):
    with open(path, "rb") as f:
        return f.read(4) in MACHO_MAGIC


def check_app(app, team):
    """A list of problems; empty when the whole app is signed as a release is."""
    app = pathlib.Path(app)
    failures = []
    targets = [p for p in sorted(app.rglob("*")) if p.is_file() and not p.is_symlink() and is_macho(p)]
    if not targets:
        return [f"no binaries found in {app}"]
    for path in targets:
        verify = run("codesign", "--verify", "--strict", str(path))
        name = str(path.relative_to(app))
        if verify.returncode != 0:
            failures.append(f"{name}: signature does not verify: {verify.stderr.strip().splitlines()[-1]}")
        failures += [f"{name}: {p}" for p in problems_in(*signature_of(path), team)]
    whole = run("codesign", "--verify", "--deep", "--strict", str(app))
    if whole.returncode != 0:
        failures.append(f"{app.name}: codesign --verify --deep --strict: {whole.stderr.strip()}")
    failures += [f"{app.name}: {p}" for p in problems_in(*signature_of(app), team)]
    return failures


def require_signed(app, team):
    failures = check_app(app, team)
    if failures:
        die(f"{len(failures)} problem(s):\n  " + "\n  ".join(failures[:40]))


def require_signed_image(dmg, team):
    verify = run("codesign", "--verify", "--strict", str(dmg))
    if verify.returncode != 0:
        die(f"{pathlib.Path(dmg).name}: signature does not verify: {verify.stderr.strip()}")
    found = problems_in(signature_of(dmg)[0], "", team, binary=False)
    if found:
        die(f"{pathlib.Path(dmg).name}: " + "; ".join(found))


def main(argv):
    if argv == ["identity"]:
        print(identity()[0])
    elif len(argv) == 3 and argv[0] == "check":
        require_signed(argv[1], argv[2])
        print("signing: every binary is signed for release")
    elif len(argv) == 2 and argv[0] == "check-app":
        require_signed(argv[1], identity()[1])
        print("signing: every binary is signed for release")
    else:
        sys.exit(__doc__)


if __name__ == "__main__":
    main(sys.argv[1:])
