#!/usr/bin/env python3
"""What can stop a release, checked first: minutes, and nothing is built.

Run it before moving any pin, so that a Go update or a known vulnerability is
found before the image and DMG builds rather than after them. It changes
nothing.

Each step ends as one of:
  OK       nothing to do
  REVIEW   a newer version exists: read its notes and decide
  FAIL     fix before building
  NOT RUN  could not be checked, which is not a pass

Exits 1 on FAIL or NOT RUN. Usage: python3 -I scripts/release-check/check.py
"""

import json
import os
import pathlib
import re
import subprocess
import sys

ROOT = pathlib.Path(__file__).resolve().parents[2]


def read(path):
    return (ROOT / path).read_text()


def found(pattern, path):
    match = re.search(pattern, read(path), re.M)
    if not match:
        raise OSError(f"{path}: nothing matches {pattern}")
    return match.group(1)


def run(args, **env):
    return subprocess.run(args, cwd=ROOT, capture_output=True, text=True,
                          env=None if not env else {**os.environ, **env})


def numbers(version):
    return tuple(int(n) for n in re.findall(r"\d+", version))


def toolchain():
    return found(r"^toolchain (go[\d.]+)$", "go.mod")


def host_go():
    """This Mac's own Go, which builds the DMG and the Windows zip."""
    out = subprocess.run(["go", "env", "GOVERSION"], cwd="/", capture_output=True, text=True, check=True,
                         env={**os.environ, "GOTOOLCHAIN": "local"})
    return out.stdout.strip()


def go_versions():
    out = run(["curl", "-sSfL", "-m", "60", "https://go.dev/dl/?mode=json"])
    if out.returncode:
        return "NOT RUN", f"go.dev: {out.stderr.strip()}"
    # The supported lines, newest patch of each: "1.27" -> "go1.27.5".
    newest = {numbers(r["version"])[:2]: r["version"] for r in json.loads(out.stdout)}
    image = "go" + found(r"^FROM golang:([\d.]+)-", "Dockerfile")
    lines, state = [], "OK"
    for what, version in (("go.mod toolchain (the image)", toolchain()),
                          ("this machine (DMG, Windows)", host_go())):
        latest = newest.get(numbers(version)[:2])
        note = "current" if latest == version else (
            f"BEHIND: {latest} is out" if latest else "UNSUPPORTED: this line gets no fixes")
        state = state if latest == version else "FAIL"
        lines.append(f"{what}: {version}, {note}")
    if image != toolchain():
        state = "FAIL"
        lines.append(f"Dockerfile builds with {image} but go.mod names {toolchain()}: they must match")
    return state, "\n".join(lines)


def exiftool_pins():
    """Three builds pin ExifTool separately."""
    versions = {
        "DMG": next(c["version"] for c in json.loads(read("packaging/macos/pins.json"))["components"]
                    if c["name"] == "exiftool"),
        "image": found(r"^ARG EXIFTOOL_VERSION=(.+)$", "Dockerfile"),
        "Windows": found(r"^EXIFTOOL_VER=(\S+)", "packaging/windows/fetch-tools.sh"),
    }
    state = "OK" if len(set(versions.values())) == 1 else "FAIL"
    return state, ", ".join(f"{k} {v}" for k, v in versions.items())


def vulnerabilities():
    scanner = found(r"^  GOVULNCHECK: (\S+)", "Taskfile.yml")
    lines, state = [], "OK"
    # The image is built with go.mod's toolchain and the others with this
    # machine's Go: the standard library differs, so scan with each.
    for version in dict.fromkeys((toolchain(), host_go())):
        out = run(["go", "run", scanner, "./..."], GOTOOLCHAIN=version)
        if out.returncode == 0:
            lines.append(f"{version}: none reached")
            continue
        state = "FAIL"
        summary = [x for x in out.stdout.splitlines()
                   if re.match(r"Vulnerability #|\s+(Found|Fixed) in:", x)]
        lines.append(f"{version}:\n" + "\n".join(summary or out.stderr.strip().splitlines()[-5:]))
    return state, "\n".join(lines)


def dependencies():
    if run(["docker", "info"]).returncode:
        return "NOT RUN", "Trivy needs Docker (task colima:start)"
    out = run(["task", "security:deps"])
    if out.returncode == 0:
        return "OK", "Trivy: no dependency or secret findings"
    return "FAIL", "\n".join((out.stdout + out.stderr).splitlines()[-40:])


def dmg_pins():
    out = run(["python3", "-I", "packaging/macos/pins_check.py"])
    rows = [x for x in out.stdout.splitlines() if re.search(r"\b(eligible|waiting)\b", x)]
    if out.returncode not in (0, 1):
        return "NOT RUN", out.stdout[-2000:] + out.stderr[-500:]
    if not rows:
        return "OK", "every DMG pin is current"
    # A "waiting" row can hide an older release that is old enough, and it
    # can be the one with the security fix.
    return "REVIEW", "\n".join(rows + ["for a 'waiting' row, read the releases in between too"])


def scanner_pins():
    out = run(["go", "run", "./scripts/scannerpins", "-taskfile", "Taskfile.yml", "-check"])
    if out.returncode:
        return "NOT RUN", (out.stdout + out.stderr)[-2000:]
    if "->" not in out.stdout:
        return "OK", "every scanner pin is current"
    return "REVIEW", re.sub(r"@sha256:[0-9a-f]+", "", out.stdout).strip()


def main():
    results = []
    for name, step in (("Go versions", go_versions), ("ExifTool pins agree", exiftool_pins),
                       ("Go vulnerabilities", vulnerabilities), ("Dependencies and secrets", dependencies),
                       ("DMG pins", dmg_pins), ("Scanner pins", scanner_pins)):
        try:
            state, detail = step()
        except (OSError, ValueError, subprocess.CalledProcessError, StopIteration) as err:
            state, detail = "NOT RUN", str(err)
        results.append((state, name))
        print(f"\n== {name}: {state}")
        print("\n".join("   " + x for x in detail.splitlines()), flush=True)
    print("\n" + "\n".join(f"{state:8} {name}" for state, name in results))
    print("Not checked here: the image's FFmpeg, libvmaf, czkawka, Node and Ubuntu; kid3 on Windows.")
    sys.exit(1 if any(state in ("FAIL", "NOT RUN") for state, _ in results) else 0)


if __name__ == "__main__":
    main()
