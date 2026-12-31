#!/usr/bin/env python3
"""What can stop a release, checked first: minutes, and nothing is built.

Run it before moving any pin, so that a Go update or a known vulnerability is
found before the image and DMG builds rather than after them. It changes
nothing.

Each step ends as one of:
  OK       nothing to do
  REVIEW   a newer version exists, or something needs a person's look: read it and decide
  FAIL     fix before building
  NOT RUN  could not be checked, which is not a pass

Exits 1 on FAIL or NOT RUN. Usage: python3 -I scripts/release-check/check.py
"""

import datetime
import hashlib
import json
import os
import pathlib
import re
import subprocess
import sys
import tarfile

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
    out = run(["curl", "-sSfL", "--retry", "5", "--retry-all-errors", "-m", "60", "https://go.dev/dl/?mode=json"])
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


def ffmpeg_version():
    return found(r"^FFMPEG_VERSION=(\S+)", "packaging/ffmpeg/ffmpeg.conf")


def shared_pins():
    """Tools that more than one build pins, each in its own file."""
    dmg = {c["name"]: c["version"] for c in json.loads(read("packaging/macos/pins.json"))["components"]}

    def image(name):
        return found(rf"^ARG {name}_VERSION=(\S+)", "Dockerfile")

    def windows(name):
        return found(rf"^{name}_VER=(\S+)", "packaging/windows/fetch-tools.sh")

    lines, state = [], "OK"
    for tool, versions in (
            ("ExifTool", {"DMG": dmg["exiftool"], "image": image("EXIFTOOL"), "Windows": windows("EXIFTOOL")}),
            ("kid3", {"DMG": dmg["kid3"], "image": image("KID3"), "Windows": windows("KID3")}),
            ("FFmpeg", {"DMG": dmg["ffmpeg"], "image and Windows": ffmpeg_version()}),
            ("libvmaf", {"DMG": dmg["libvmaf"], "image": image("VMAF")}),
            ("czkawka", {"DMG": dmg["czkawka"], "image": image("CZKAWKA")})):
        if len(set(versions.values())) != 1:
            state = "FAIL"
        lines.append(f"{tool}: " + ", ".join(f"{k} {v}" for k, v in versions.items()))
    return state, "\n".join(lines)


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


def fetched(url):
    out = run(["curl", "-sSfL", "--retry", "5", "--retry-all-errors", "-m", "60", url])
    if out.returncode:
        raise OSError(f"{url}: {out.stderr.strip()}")
    return out.stdout


def image_ffmpeg():
    """Built from source, in the image and for Windows, so no package update reaches it."""
    pinned = ffmpeg_version()
    released = re.findall(r"ffmpeg-(\d+(?:\.\d+)+)\.tar\.xz", fetched("https://ffmpeg.org/releases/"))
    newest = max(released, key=numbers)
    if numbers(newest) <= numbers(pinned):
        return "OK", f"{pinned}, current"
    return "REVIEW", f"{pinned}; {newest} is out (https://ffmpeg.org/security.html)"


def image_libvmaf():
    pinned = found(r"^ARG VMAF_VERSION=(\S+)", "Dockerfile")
    latest = json.loads(fetched("https://api.github.com/repos/Netflix/vmaf/releases/latest"))
    newest = latest["tag_name"].lstrip("v")
    if numbers(newest) <= numbers(pinned):
        return "OK", f"{pinned}, current"
    return "REVIEW", f"{pinned}; {newest} is out ({latest['published_at'][:10]})"


def image_node():
    """Builds the dashboard only. The tag names a line, so patches arrive by themselves."""
    pinned = "v" + found(r"^FROM node:(\d+)", "Dockerfile")
    lines = json.loads(fetched("https://raw.githubusercontent.com/nodejs/Release/main/schedule.json"))
    today = datetime.date.today().isoformat()
    end = lines.get(pinned, {}).get("end", "")
    if end <= today:
        return "FAIL", f"Node {pinned[1:]} no longer gets fixes (ended {end or 'unknown'})"
    newer = [k for k, v in lines.items()
             if v.get("lts") and v["lts"] <= today < v["end"] and numbers(k) > numbers(pinned)]
    text = f"Node {pinned[1:]}, supported until {end}"
    if not newer:
        return "OK", text
    return "REVIEW", f"{text}; newer LTS: {', '.join(k[1:] for k in sorted(newer, key=numbers))}"


def image_ubuntu():
    pinned = found(r"^FROM ubuntu:([\d.]+) AS runtime", "Dockerfile")
    releases = {}
    for block in fetched("https://changelogs.ubuntu.com/meta-release-lts").split("\n\n"):
        fields = dict(x.split(": ", 1) for x in block.splitlines() if ": " in x)
        if "Version" in fields:
            releases[re.match(r"\d+\.\d+", fields["Version"]).group(0)] = fields.get("Supported") == "1"
    if not releases.get(pinned):
        return "FAIL", f"Ubuntu {pinned} is not a supported LTS"
    newer = [v for v, supported in releases.items() if supported and numbers(v) > numbers(pinned)]
    if newer:
        return "REVIEW", f"{pinned} is supported; newer LTS: {', '.join(newer)}"
    return "OK", f"{pinned}, the newest LTS"


def crate_notices():
    """The notices the image carries for czkawka's Rust crates (TC-0207). Nothing in the
    build fails on a gap, so this is where a stale folder or a crate with no notice shows:
    the lock is read from the source archive the Dockerfile pins by digest."""
    version = found(r"^ARG CZKAWKA_VERSION=(\S+)", "Dockerfile")
    digest = found(r"^ARG CZKAWKA_SOURCE_SHA256=(\S+)", "Dockerfile")
    cache = ROOT / ".cache" / "image-crates" / version
    cache.mkdir(parents=True, exist_ok=True)
    archive, lock = cache / "source.tar.gz", cache / "Cargo.lock"
    if not archive.exists() or hashlib.sha256(archive.read_bytes()).hexdigest() != digest:
        url = f"https://github.com/qarmin/czkawka/archive/refs/tags/{version}.tar.gz"
        out = run(["curl", "-sSfL", "--retry", "5", "--retry-all-errors", "-o", str(archive), url])
        if out.returncode:
            raise OSError(f"{url}: {out.stderr.strip()}")
        if hashlib.sha256(archive.read_bytes()).hexdigest() != digest:
            raise OSError(f"{url} does not match the Dockerfile's CZKAWKA_SOURCE_SHA256")
    with tarfile.open(archive) as tar:
        lock.write_bytes(tar.extractfile(f"czkawka-{version}/Cargo.lock").read())
    out = run([sys.executable, "-I", "scripts/image-sources/czkawka_crates.py", "check", str(lock), str(cache / "crates")])
    lines = out.stdout.strip().splitlines()
    if not lines or "to look at" not in lines[-1]:
        return "NOT RUN", (out.stdout + out.stderr)[-1500:]
    summary = f"czkawka {version}: {lines[-1]}"
    notes = lines[:-1] + [summary, "fix in scripts/image-sources/crate-licenses/ (see the docs for TC-0207)"] if out.returncode else [summary]
    vulnerable, vulnerabilities = crate_vulnerabilities(cache, version)
    states = ["REVIEW" if out.returncode else "OK", vulnerable]
    state = "NOT RUN" if "NOT RUN" in states else "REVIEW" if "REVIEW" in states else "OK"
    return state, "\n".join(notes + vulnerabilities)


def crate_vulnerabilities(cache, version):
    """Known vulnerabilities in the crates of czkawka_cli's own lock. They are in an upstream
    binary we ship but cannot rebuild, so they are a decision to read, not a failure to fix: the
    same crates were in the previous release. The repo-wide scan skips this folder for that reason."""
    if run(["docker", "info"]).returncode:
        return "NOT RUN", ["crate vulnerabilities: Trivy needs Docker"]
    image = found(r"^  TRIVY_IMAGE: (\S+)", "Taskfile.yml")
    volume = found(r"^  TRIVY_CACHE: (\S+)", "Taskfile.yml")
    out = run(["docker", "run", "--rm", "-v", f"{cache}:/src:ro", "-v", f"{volume}:/root/.cache/trivy", image,
               "fs", "--scanners", "vuln", "--quiet", "--format", "json", "/src/Cargo.lock"])
    try:
        results = json.loads(out.stdout)["Results"]
    except (ValueError, KeyError):
        return "NOT RUN", ["crate vulnerabilities: " + (out.stdout + out.stderr)[-600:]]
    found_ = sorted({(v["PkgName"], v["InstalledVersion"], v.get("FixedVersion", "-"), v["Severity"], v["VulnerabilityID"])
                     for r in results for v in r.get("Vulnerabilities") or []})
    if not found_:
        return "OK", [f"czkawka {version}'s crates: no known vulnerabilities"]
    lines = [f"czkawka {version}'s crates have {len(found_)} known vulnerabilities (upstream's binary: decide, do not fix):"]
    lines += [f"  {n} {have} (fixed in {fix}): {sev} {cve}" for n, have, fix, sev, cve in found_]
    return "REVIEW", lines


def main():
    results = []
    for name, step in (("Go versions", go_versions), ("Shared pins agree", shared_pins),
                       ("Go vulnerabilities", vulnerabilities), ("Dependencies and secrets", dependencies),
                       ("DMG pins", dmg_pins), ("Image FFmpeg", image_ffmpeg), ("Image libvmaf", image_libvmaf),
                       ("Image Node", image_node), ("Image Ubuntu", image_ubuntu), ("Scanner pins", scanner_pins),
                       ("Crate notices", crate_notices)):
        try:
            state, detail = step()
        except (OSError, ValueError, KeyError, AttributeError, subprocess.CalledProcessError) as err:
            state, detail = "NOT RUN", str(err)
        results.append((state, name))
        print(f"\n== {name}: {state}")
        print("\n".join("   " + x for x in detail.splitlines()), flush=True)
    print("\n" + "\n".join(f"{state:8} {name}" for state, name in results))
    print("Not checked here: CVEs in the image's Ubuntu packages (task security:image, on a built image).")
    sys.exit(1 if any(state in ("FAIL", "NOT RUN") for state, _ in results) else 0)


if __name__ == "__main__":
    main()
