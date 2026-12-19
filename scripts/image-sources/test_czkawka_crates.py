#!/usr/bin/env python3
"""Shows czkawka_crates.findings() reporting what a czkawka bump leaves to look at.

    python3 -I scripts/image-sources/test_czkawka_crates.py

Pure: no network and no crates. The real data is exercised by `task release:check`.
"""

import pathlib
import sys

sys.dont_write_bytecode = True
sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent))
import czkawka_crates as c  # noqa: E402

CRATES = [("alpha", "1.2.0", "x"), ("beta", "0.3.1", "x"), ("gamma-ray", "2.0.0-rc.1", "x"),
          ("twice", "1.0.0", "x"), ("twice", "2.0.0", "x")]
NOTICES = {"alpha-1.2.0": ["LICENSE-MIT"], "beta-0.3.1": ["COPYING"], "gamma-ray-2.0.0-rc.1": ["LICENSE"],
           "twice-1.0.0": ["LICENSE"], "twice-2.0.0": ["LICENSE"]}
failures = []


def case(name, got, expect):
    ok = expect(got)
    print(f"  {'ok  ' if ok else 'FAIL'} {name}")
    if not ok:
        failures.append(name)
        print("       got:", got)


print("== findings")
case("a clean tree reports nothing", c.findings(CRATES, NOTICES, []), lambda g: g == [])
case("a folder that matches a crate is fine",
     c.findings(CRATES, {**NOTICES, "alpha-1.2.0": []}, ["alpha-1.2.0"]), lambda g: g == [])
case("a folder for an older version is stale, and names the version the lock has now",
     c.findings(CRATES, NOTICES, ["alpha-1.1.0"]),
     lambda g: len(g) == 1 and "stale folder alpha-1.1.0" in g[0] and "alpha 1.2.0" in g[0])
case("a folder for a crate no longer reached says to delete it",
     c.findings(CRATES, NOTICES, ["gone-1.0.0"]), lambda g: len(g) == 1 and "delete it" in g[0])
case("a hyphenated name and a pre-release version are matched whole",
     c.findings(CRATES, NOTICES, ["gamma-ray-2.0.0-rc.1", "gamma-ray-1.0.0"]),
     lambda g: len(g) == 1 and "gamma-ray-1.0.0" in g[0] and "2.0.0-rc.1" in g[0])
case("two versions of one crate are both named",
     c.findings(CRATES, NOTICES, ["twice-0.9.0"]), lambda g: len(g) == 1 and "1.0.0, 2.0.0" in g[0])
case("a crate with no notice and no folder is a gap",
     c.findings(CRATES, {**NOTICES, "beta-0.3.1": []}, []),
     lambda g: len(g) == 1 and "no notice for beta-0.3.1" in g[0])
case("a folder of ours covers a crate that ships no notice",
     c.findings(CRATES, {**NOTICES, "beta-0.3.1": []}, ["beta-0.3.1"]), lambda g: g == [])
case("a crate missing from the shipped list counts as shipping none",
     c.findings(CRATES, {}, []), lambda g: len(g) == len(CRATES))

print("== is_notice (what counts as a shipped notice)")
case("LICENSE-MIT at the top", c.is_notice(("LICENSE-MIT",)), lambda g: g is True)
case("a license folder", c.is_notice(("LICENSES", "MIT.txt")), lambda g: g is True)
case("source code is not a notice", c.is_notice(("src", "license.rs")), lambda g: g is False)

if failures:
    sys.exit(f"test_czkawka_crates: {len(failures)} failed")
print("test_czkawka_crates: every case behaved as expected")
