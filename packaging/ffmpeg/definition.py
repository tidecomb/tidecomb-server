"""Reads ffmpeg.conf for the packaging scripts written in Python."""

import pathlib
import re

CONF = pathlib.Path(__file__).resolve().parent / "ffmpeg.conf"


def load():
    """NAME -> value, with ${NAME} replaced."""
    values = {}
    for line in CONF.read_text().splitlines():
        if not line or line.startswith("#"):
            continue
        m = re.fullmatch(r'([A-Z0-9_]+)=("?)([^"]*)\2', line)
        if not m:
            raise ValueError(f"{CONF}: cannot read {line!r}")
        values[m[1]] = re.sub(r"\$\{(\w+)\}", lambda name: values[name[1]], m[3])
    return values
