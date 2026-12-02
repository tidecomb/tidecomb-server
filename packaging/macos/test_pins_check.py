#!/usr/bin/env python3
"""Shows pins_check.py judging versions right, on canned data and no network.

    test_pins_check.py                       (task macos:test:pins)

Each case states the state the report must give; a wrong one fails the run.
"""

import datetime
import pathlib
import sys

HERE = pathlib.Path(__file__).resolve().parent
sys.dont_write_bytecode = True
sys.path.insert(0, str(HERE))
import pins_check  # noqa: E402

NOW = datetime.datetime(2026, 12, 2, tzinfo=datetime.timezone.utc)


def days_ago(n):
    return NOW - datetime.timedelta(days=n)


failures = []


def expect(label, got, want):
    ok = got == want
    print(f"  {'ok  ' if ok else 'FAIL'} {label}" + ("" if ok else f": got {got!r}, want {want!r}"))
    if not ok:
        failures.append(label)


judge = pins_check.judge
expect("the same version is current", judge("1.2", "1.2", days_ago(90), NOW, 7)[0], "current")
expect("a newer, old enough release is eligible", judge("1.2", "1.3", days_ago(8), NOW, 7)[0], "eligible")
expect("exactly the minimum age is eligible", judge("1.2", "1.3", days_ago(7), NOW, 7)[0], "eligible")
expect("a newer release under the minimum age waits", judge("1.2", "1.3", days_ago(6), NOW, 7)[0], "waiting")
expect("3.10.2 is newer than 3.9.7 (numbers, not text)", judge("3.9.7", "3.10.2", days_ago(30), NOW, 7)[0], "eligible")
expect("a rebuild of the same version counts as newer", judge("13.55", "13.55_1", days_ago(30), NOW, 7)[0], "eligible")
expect("an older 'newest' never moves a pin back", judge("3.6.5", "3.5.10", days_ago(30), NOW, 7)[0], "current")
expect("no answer is unknown, not current", judge("1.2", None, None, NOW, 7)[0], "unknown")

components = [
    {"name": "a", "version": "1.0", "kind": "bottle", "repo": "a"},
    {"name": "b", "version": "1.0", "kind": "bottle", "repo": "b"},
    {"name": "c", "version": "1.0", "kind": "inside", "inside": "a"},
]


def lookup(component):
    if component["name"] == "b":
        raise OSError("the source is down")
    return "1.1", days_ago(30)


rows = {r["name"]: r for r in pins_check.report(components, 7, NOW, lookup)}
expect("an unreachable source is reported unknown", rows["b"]["state"], "unknown")
expect("the other components are still judged", rows["a"]["state"], "eligible")
expect("an inside component is skipped", "c" in rows, False)

if failures:
    sys.exit(f"test_pins_check: {len(failures)} FAILED")
print("test_pins_check: every case behaved as expected")
