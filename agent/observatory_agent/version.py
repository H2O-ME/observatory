"""Version helpers for the Python agent.

The Python agent has its own version line stored in ``agent/VERSION`` and
``FALLBACK_VERSION`` below is kept in sync with that file. The server, WebUI
and Go agent have independent version lines; ``resolve_version`` still reads
the ``VERSION`` file bundled next to the frozen exe or inside ``agent/`` so a
frozen bundle reports its own package version.
"""

from __future__ import annotations

import re
import sys
from pathlib import Path

__all__ = ["FALLBACK_VERSION", "VERSION_RE", "parse_version", "resolve_version", "version_tuple", "is_newer"]

FALLBACK_VERSION = "0.3.56"

VERSION_RE = re.compile(r"^\d+\.\d+\.\d+$")


def _candidate_roots() -> list[Path]:
    roots: list[Path] = []
    if getattr(sys, "frozen", False):
        # onedir bundle: the exe lives next to an optional VERSION file that the
        # updater writes so a freshly applied build reports its own version.
        roots.append(Path(sys.executable).resolve().parent)
    here = Path(__file__).resolve()
    roots.extend([here.parent, here.parent.parent, here.parent.parent.parent])
    roots.append(Path.cwd())
    return roots


def resolve_version() -> str:
    for root in _candidate_roots():
        candidate = root / "VERSION"
        try:
            text = candidate.read_text(encoding="utf-8-sig").strip()
        except OSError:
            continue
        if VERSION_RE.match(text):
            return text
    return FALLBACK_VERSION


def parse_version(value: str) -> tuple[int, int, int]:
    text = value.strip()
    if not VERSION_RE.match(text):
        raise ValueError(f"invalid version: {value!r}")
    major, minor, patch = text.split(".")
    return int(major), int(minor), int(patch)


def version_tuple(value: str | None = None) -> tuple[int, int, int]:
    return parse_version(value or resolve_version())


def is_newer(candidate: str, than: str | None = None) -> bool:
    try:
        other = parse_version(than) if than else version_tuple()
        return parse_version(candidate) > other
    except ValueError:
        return False


if __name__ == "__main__":  # pragma: no cover
    print(resolve_version())