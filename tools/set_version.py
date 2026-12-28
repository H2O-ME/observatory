"""Manage the independent component versions (server / Python agent / Go agent).

The repository has three independent version lines:

* ``VERSION``                -> server + bundled WebUI + docs/README release version
* ``agent/VERSION``          -> Python agent package line (observatory-agent-*.zip)
* ``agent-go/VERSION``       -> Go agent package line (observatory-goagent-*.zip)

Usage::

    python tools/set_version.py --component server 0.3.58
    python tools/set_version.py --component python --bump
    python tools/set_version.py --component go --bump
    python tools/set_version.py --check              # check all components
    python tools/set_version.py --component go --check

``--check`` verifies every version file, its in-code ``FALLBACK_VERSION``
constant(s), the WebUI package version and (for the server component) the
README/docs/README artwork version statements. Changing one component never
touches another component's version.
"""

from __future__ import annotations

import argparse
import json
import re
import sys
from dataclasses import dataclass, field
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent

PY_PATTERN = re.compile(r'^FALLBACK_VERSION\s*=\s*"[^"]*"$', re.MULTILINE)
GO_PATTERN = re.compile(r'^const FALLBACK_VERSION\s*=\s*"[^"]*"$', re.MULTILINE)

SEMVER = re.compile(r"^\d+\.\d+\.\d+$")

# ---------------------------------------------------------------------------
# 文档（A19）：--check 不只覆盖代码副本，也要覆盖 README 与 docs/*.md 的
# 版本声明 / 未渲染占位符，否则发版后文档会静默漂移。
# ---------------------------------------------------------------------------
README_PATH = ROOT / "README.md"
DOCS_DIR = ROOT / "docs"

#: README 的权威声明：`当前版本：**0.3.0**`
README_VERSION = re.compile(r"当前版本：\*\*([0-9]+\.[0-9]+\.[0-9]+)\*\*")
#: README 顶部的静态版本徽章：`version-0.3.0-111111`
README_BADGE_VERSION = re.compile(r"version-([0-9]+\.[0-9]+\.[0-9]+)-[0-9a-fA-F]{6}")
#: README 主图里直接展示的版本号（hero 的 chip 与 architecture 页脚）。
README_ASSETS = (
    ROOT / "docs" / "assets" / "readme" / "hero.svg",
    ROOT / "docs" / "assets" / "readme" / "architecture.svg",
)
README_ASSET_VERSION = re.compile(r"(?<=>)([0-9]+\.[0-9]+\.[0-9]+)(?=</text>)")
README_ASSET_FOOTER = re.compile(r"OBSERVATORY ([0-9]+\.[0-9]+\.[0-9]+)")
#: 文档标题里的版本：`# 部署（Observatory 0.3.0）`
DOC_HEADING_VERSION = re.compile(r"^#\s+.*（Observatory\s+([0-9]+\.[0-9]+\.[0-9]+)）", re.MULTILINE)
#: 文档顶部的版本块：`> 版本：0.3.0（...）`
DOC_HEADER_VERSION = re.compile(r"^>\s*版本：([0-9]+\.[0-9]+\.[0-9]+)", re.MULTILINE)
#: 未渲染的版本占位符：`{{VERSION}}`（发布前必须替换成字面版本）
DOC_PLACEHOLDER = re.compile(r"\{\{\s*VERSION\s*\}\}")
#: 历史快照文档永久保留审计时的版本号（0.2.10 通读报告、0.3.0 契约规格），
#: 不随 VERSION 漂移——它们是“当时约定”的证据，不是当前版本声明。
HISTORICAL_DOCS = frozenset({"项目通读报告.md", "0.3.0-重构规格.md"})


@dataclass(frozen=True)
class Target:
    path: Path
    pattern: re.Pattern[str]
    replacement: str


@dataclass(frozen=True)
class Component:
    name: str
    label: str
    version_file: Path
    targets: tuple[Target, ...] = ()
    package_jsons: tuple[Path, ...] = ()
    docs: bool = False
    extra: dict[str, str] = field(default_factory=dict)


SERVER = Component(
    name="server",
    label="服务端/WebUI",
    version_file=ROOT / "VERSION",
    targets=(
        Target(
            ROOT / "server" / "observatory" / "core" / "config.py",
            PY_PATTERN,
            'FALLBACK_VERSION = "{version}"',
        ),
    ),
    package_jsons=(ROOT / "webui" / "package.json",),
    docs=True,
)
PYTHON = Component(
    name="python",
    label="Python 受控端",
    version_file=ROOT / "agent" / "VERSION",
    targets=(
        Target(
            ROOT / "agent" / "observatory_agent" / "version.py",
            PY_PATTERN,
            'FALLBACK_VERSION = "{version}"',
        ),
    ),
)
GO = Component(
    name="go",
    label="Go 受控端",
    version_file=ROOT / "agent-go" / "VERSION",
    targets=(
        Target(
            ROOT / "agent-go" / "internal" / "app" / "app.go",
            GO_PATTERN,
            'const FALLBACK_VERSION = "{version}"',
        ),
    ),
)
COMPONENTS: dict[str, Component] = {c.name: c for c in (SERVER, PYTHON, GO)}


def _doc_targets() -> list[Path]:
    targets = [README_PATH, *sorted(DOCS_DIR.glob("*.md")), *README_ASSETS]
    return [path for path in targets if path.exists()]


def _version_patterns(path: Path) -> list[re.Pattern[str]]:
    if path == README_PATH:
        return [README_VERSION, README_BADGE_VERSION]
    if path in README_ASSETS:
        return [README_ASSET_VERSION, README_ASSET_FOOTER]
    if path.name in HISTORICAL_DOCS:
        return []
    return [DOC_HEADING_VERSION, DOC_HEADER_VERSION]


def _check_docs(version: str) -> list[str]:
    problems: list[str] = []
    readme = README_PATH.read_text(encoding="utf-8")
    readme_matches = README_VERSION.findall(readme)
    if not readme_matches:
        problems.append("README.md: 缺少“当前版本：**X.Y.Z**”声明")
    for found in readme_matches:
        if found != version:
            problems.append(f"README.md: 当前版本 {found} != {version}")

    for path in _doc_targets():
        text = path.read_text(encoding="utf-8")
        relative = path.relative_to(ROOT)
        for pattern in _version_patterns(path):
            for found in pattern.findall(text):
                if found != version:
                    problems.append(f"{relative}: 文档版本 {found} != {version}")
        if DOC_PLACEHOLDER.search(text):
            problems.append(f"{relative}: 仍有未渲染的 {{{{VERSION}}}} 占位符")
    return problems


def _sync_docs(version: str) -> list[str]:
    changed: list[str] = []
    for path in _doc_targets():
        original = path.read_text(encoding="utf-8")
        updated = original
        for pattern in _version_patterns(path):
            updated = pattern.sub(lambda match: match.group(0).replace(match.group(1), version, 1), updated)
        updated = DOC_PLACEHOLDER.sub(version, updated)
        if updated != original:
            path.write_text(updated, encoding="utf-8", newline="\n")
            changed.append(str(path.relative_to(ROOT)))
    return changed


def read_version(component: Component) -> str:
    text = component.version_file.read_text(encoding="utf-8-sig").strip()
    if not SEMVER.match(text):
        raise SystemExit(f"{component.version_file.relative_to(ROOT)} does not hold a semantic version: {text!r}")
    return text


def write_version(component: Component, version: str) -> bool:
    if not SEMVER.match(version):
        raise SystemExit(f"not a semantic version: {version!r}")
    # newline="\n" is essential: Path.write_text opens in text mode, so on Windows
    # the default translation would turn "\n" into "\r\n" and commit
    # "0.2.8\r\n". Shell scripts then read "0.2.8\r" via $(cat VERSION), which
    # silently breaks every string comparison (see .gitattributes).
    original = component.version_file.read_text(encoding="utf-8-sig").strip() if component.version_file.exists() else ""
    component.version_file.write_text(version + "\n", encoding="utf-8", newline="\n")
    return original != version


def bump_patch(version: str) -> str:
    major, minor, patch = (int(part) for part in version.split("."))
    return f"{major}.{minor}.{patch + 1}"


def sync(component: Component, version: str) -> list[str]:
    changed: list[str] = []
    for target in component.targets:
        if not target.path.exists():
            continue
        original = target.path.read_text(encoding="utf-8")
        replacement = target.replacement.format(version=version)
        updated, count = target.pattern.subn(replacement, original)
        if count != 1:
            raise SystemExit(f"{target.path}: expected exactly one FALLBACK_VERSION assignment, found {count}")
        if updated != original:
            target.path.write_text(updated, encoding="utf-8", newline="\n")
            changed.append(str(target.path.relative_to(ROOT)))

    for pkg_path in component.package_jsons:
        if not pkg_path.exists():
            continue
        data = json.loads(pkg_path.read_text(encoding="utf-8"))
        if data.get("version") != version:
            data["version"] = version
            pkg_path.write_text(json.dumps(data, indent=2) + "\n", encoding="utf-8", newline="\n")
            changed.append(str(pkg_path.relative_to(ROOT)))

    if component.docs:
        changed.extend(_sync_docs(version))
    return changed


def check_component(component: Component) -> list[str]:
    version = read_version(component)
    problems: list[str] = []
    for target in component.targets:
        if not target.path.exists():
            continue
        text = target.path.read_text(encoding="utf-8")
        match = re.search(r'^(?:const )?FALLBACK_VERSION\s*=\s*"([^"]*)"$', text, re.MULTILINE)
        if not match:
            problems.append(f"{target.path.relative_to(ROOT)}: missing FALLBACK_VERSION")
        elif match.group(1) != version:
            problems.append(
                f"{target.path.relative_to(ROOT)}: {match.group(1)} != {version} ({component.name})"
            )
    for pkg_path in component.package_jsons:
        if not pkg_path.exists():
            continue
        data = json.loads(pkg_path.read_text(encoding="utf-8"))
        if data.get("version") != version:
            problems.append(f"{pkg_path.relative_to(ROOT)}: {data.get('version')} != {version} ({component.name})")
    if component.docs:
        problems.extend(_check_docs(version))
    return problems


def check(component_names: list[str]) -> int:
    problems: list[str] = []
    versions: dict[str, str] = {}
    for name in component_names:
        component = COMPONENTS[name]
        versions[name] = read_version(component)
        problems.extend(check_component(component))
    for problem in problems:
        print(f"DRIFT {problem}")
    if problems:
        summary = ", ".join(f"{name}={versions[name]}" for name in component_names)
        print(f"\n{len(problems)} place(s) out of sync ({summary}).")
        return 1
    for name in component_names:
        component = COMPONENTS[name]
        print(f"{component.label}: {component.version_file.relative_to(ROOT)}={versions[name]}")
    print(
        "consistent: "
        + ", ".join(f"{name}={versions[name]}" for name in component_names)
    )
    print(
        "checked: VERSION, agent/VERSION, agent-go/VERSION, FALLBACK_VERSION x3, "
        "webui/package.json, README.md, docs/*.md, README artwork"
    )
    return 0


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Manage the independent component versions")
    parser.add_argument("version", nargs="?", help="explicit version, e.g. 0.2.1")
    parser.add_argument(
        "--component",
        choices=["server", "python", "go", "all"],
        default=None,
        help="component version line (default: server for set, all for --check)",
    )
    parser.add_argument("--bump", action="store_true", help="increment the patch component")
    parser.add_argument("--check", action="store_true", help="only verify that copies agree")
    parser.add_argument("--dry-run", action="store_true")
    args = parser.parse_args(argv)

    if args.check:
        names = list(COMPONENTS) if args.component in (None, "all") else [args.component]
        return check(names)

    component_name = args.component or "server"
    if component_name == "all":
        raise SystemExit("setting all components together is disabled; update server/python/go separately")
    component = COMPONENTS[component_name]

    current = read_version(component)
    if args.bump:
        target_version = bump_patch(current)
    elif args.version:
        target_version = args.version.strip()
        if not SEMVER.match(target_version):
            raise SystemExit(f"not a semantic version: {target_version!r}")
    else:
        print(f"{component.name} ({component.version_file.relative_to(ROOT)}): {current}")
        return 0

    if args.dry_run:
        print(f"would set {component.name} {current} -> {target_version}")
        return 0

    write_version(component, target_version)
    changed = sync(component, target_version)
    print(f"{component.name} ({component.version_file.relative_to(ROOT)}) {current} -> {target_version}")
    for path in changed:
        print(f"  updated {path}")
    print("\nNext steps:")
    print("  python tools/set_version.py --check")
    print(
        f"  git add {component.version_file.relative_to(ROOT)} ... && "
        f"git commit -m 'chore({component.name}): bump to {target_version}'"
    )
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
