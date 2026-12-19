#!/usr/bin/env python3
"""Reports which pinned components have a newer release. It changes nothing.

    pins_check.py [--days N] [--json]        (task macos:pins:check)

For each component in pins.json it asks where that component is published and
prints the pinned version, the newest one, its age and what to do:

  current   the pin is the newest release
  eligible  a newer release at least N days old (default 7) exists: read its
            release notes for security fixes, then move the pin (README.md,
            "Changing a version")
  waiting   a newer release exists but is younger than N days
  unknown   the source could not be read; the pin is neither confirmed nor refuted

The age rule is the one `task security:pins` applies to the scanner images: a
brand-new release has had no time for a regression or a withdrawn build to show.
Nothing here decides whether a release fixes a security problem; that is read
from the release notes, and the report names the page to read.

Sources: Homebrew's formula API and the bottle's registry entry (bottles), KDE's
download listing (kid3) and GitHub's releases API (czkawka). Components of kind
`inside` follow kid3 and are not checked. Only public, unauthenticated reads are
made, and nothing about this project is sent.
"""

import datetime
import json
import pathlib
import re
import subprocess
import sys
import urllib.parse

sys.dont_write_bytecode = True
sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent))
import pins  # noqa: E402

DAYS = 7


def get(url, headers=()):
    command = ["curl", "-fsSL", "--retry", "5", "--retry-all-errors", "--connect-timeout", "20", "--max-time", "60"]
    for header in headers:
        command += ["-H", header]
    result = subprocess.run(command + [url], capture_output=True, text=True)
    if result.returncode != 0:
        raise OSError(f"{url}: curl exit {result.returncode}")
    return result.stdout


def parse_time(text):
    text = text.strip().replace("Z", "+00:00")
    when = datetime.datetime.fromisoformat(text if "T" in text or " " in text else text + "T00:00:00")
    return when if when.tzinfo else when.replace(tzinfo=datetime.timezone.utc)


def version_key(version):
    """Sorts 3.10.2 after 3.9.7: numbers compare as numbers."""
    return [int(p) if p.isdigit() else p for p in re.split(r"[._\-]+", version)]


def judge(pinned, newest, released, now, days):
    """(state, age in days) for a pin against the newest release."""
    if newest is None or released is None:
        return "unknown", None
    age = (now - released).days
    if version_key(newest) <= version_key(pinned):
        return "current", age
    return ("eligible" if age >= days else "waiting"), age


def latest_bottle(component):
    """(version, released) of a Homebrew formula's newest stable bottle.

    The formula's name is the pin's "formula" when it has one. Homebrew renames
    formulas and splits version streams (openssl@3 now follows 3.5, and 3.6 is
    openssl@3.6), so the pinned stream's formula is named, not guessed. The
    registry path comes from the formula's own bottle, not from the pin.
    """
    name = component.get("formula") or component["repo"].replace("/", "@")
    formula = json.loads(get(f"https://formulae.brew.sh/api/formula/{urllib.parse.quote(name)}.json"))
    version = formula["versions"]["stable"] + (f"_{formula['revision']}" if formula.get("revision") else "")
    files = formula["bottle"]["stable"]["files"]
    url = (files.get("arm64_tahoe") or files["all"])["url"]
    repo = re.fullmatch(r"https://ghcr\.io/v2/homebrew/core/(.+)/blobs/sha256:[0-9a-f]{64}", url)
    if not repo:
        raise OSError(f"{name}: unexpected bottle address {url}")
    repo = repo.group(1)
    token = json.loads(get(f"https://ghcr.io/token?service=ghcr.io&scope=repository:homebrew/core/{repo}:pull"))["token"]
    manifest = json.loads(get(
        f"https://ghcr.io/v2/homebrew/core/{repo}/manifests/{urllib.parse.quote(version)}",
        ["Authorization: Bearer " + token, "Accept: application/vnd.oci.image.index.v1+json"]))
    return version, parse_time(manifest["annotations"]["org.opencontainers.image.created"])


def latest_kid3(component):
    listing = get("https://download.kde.org/stable/kid3/")
    rows = re.findall(r'<a href="(\d[^"/]*)/">[^<]*</a>\s*</td><td[^>]*>\s*([\d-]+ [\d:]+)', listing)
    if not rows:
        raise OSError("kid3: the download listing has no versions")
    version, when = max(rows, key=lambda row: version_key(row[0]))
    return version, parse_time(when)


def latest_czkawka(component):
    release = json.loads(get("https://api.github.com/repos/qarmin/czkawka/releases/latest"))
    return release["tag_name"], parse_time(release["published_at"])


def newest_release(component):
    """(version, released) from where the component is published."""
    kind, name = component["kind"], component["name"]
    if kind == "bottle":
        return latest_bottle(component)
    if name == "kid3":
        return latest_kid3(component)
    if name == "czkawka":
        return latest_czkawka(component)
    raise OSError(f"{name}: no source of releases is known for kind {kind}")


def release_page(component):
    if component["kind"] == "bottle":
        name = component.get("formula") or component["repo"].replace("/", "@")
        return f"https://formulae.brew.sh/formula/{name}"
    return {"kid3": "https://kid3.kde.org/", "czkawka": "https://github.com/qarmin/czkawka/releases"}.get(component["name"], "")


def report(components, days, now=None, lookup=newest_release):
    now = now or datetime.datetime.now(datetime.timezone.utc)
    rows = []
    for component in components:
        if component["kind"] == "inside":
            continue
        try:
            newest, released = lookup(component)
            error = ""
        except (OSError, KeyError, ValueError) as problem:
            newest, released, error = None, None, str(problem)
        state, age = judge(component["version"], newest, released, now, days)
        rows.append({"name": component["name"], "pinned": component["version"], "newest": newest,
                     "age_days": age, "state": state, "read": release_page(component), "error": error})
    return rows


def main(argv):
    days, as_json = DAYS, False
    args = list(argv)
    while args:
        arg = args.pop(0)
        if arg == "--json":
            as_json = True
        elif arg == "--days" and args and args[0].isdigit():
            days = int(args.pop(0))
        else:
            sys.exit(__doc__)
    rows = report(pins.load(), days)
    if as_json:
        print(json.dumps(rows, indent=1))
    else:
        print(f"{'component':<12} {'pinned':<10} {'newest':<10} {'age':>5}  state")
        for r in rows:
            age = "" if r["age_days"] is None else f"{r['age_days']}d"
            print(f"{r['name']:<12} {r['pinned']:<10} {str(r['newest'] or '?'):<10} {age:>5}  {r['state']}"
                  + (f"  ({r['error']})" if r["error"] else ""))
        todo = [r for r in rows if r["state"] in ("eligible", "waiting")]
        print(f"\n{len(todo)} of {len(rows)} have a newer release; none is applied here.")
        for r in todo:
            print(f"  read the release notes for security fixes: {r['name']}  {r['read']}")
    # Exit 0 when nothing is pending, 1 when a pin could move, 2 when a source could not be read.
    sys.exit(2 if any(r["state"] == "unknown" for r in rows) else 1 if any(r["state"] == "eligible" for r in rows) else 0)


if __name__ == "__main__":
    main(sys.argv[1:])
