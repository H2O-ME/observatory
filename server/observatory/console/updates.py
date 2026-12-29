"""Agent packages and the update offer.

Package storage moved from the old domain service into the console because the
only writer is an authenticated console upload.  Two guarantees live here:

* **A3** -- an ``update`` command is rejected server-side unless the payload
  carries a non-empty ``sha256``; the offer built by :func:`update_payload`
  always includes the digest of the exact bytes that were stored;
* **C6** -- uploads/deletes are observable: failures raise or are logged with
  the version, never swallowed.
"""

from __future__ import annotations

import asyncio
import hashlib
import logging
import os
import re
import uuid
from pathlib import Path
from typing import Any

from fastapi import APIRouter, Depends, File, Form, Request, UploadFile
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from .. import presence
from ..core.clock import now_ms
from ..core.config import (
    MIN_SELF_UPDATE_VERSION,
    can_self_update,
    is_newer,
    parse_version,
    resolve_version,
)
from ..core.db import get_session
from ..core.errors import AppError
from ..core.models import Device, Package
from ..core.settings_spec import go_features, rollout_uids, update_rollout_allows
from . import audit
from .companions import go_host_uid, host_of_go
from .deps import client_ip, get_settings, require_console_access, store
from .dto import stamp
from .envelope import ConsoleRoute

log = logging.getLogger(__name__)

router = APIRouter(tags=["updates"], dependencies=[Depends(require_console_access)], route_class=ConsoleRoute)

SEMVER_RE = re.compile(r"\d+\.\d+\.\d+")
FILENAME_RE = re.compile(
    r"^(?:(?P<product>[a-z]+)-)?(?P<kind>[a-z]+)-(?P<version>\d+\.\d+\.\d+)\.zip$"
)
MAX_PACKAGE_BYTES = 256 * 1024 * 1024
DEFAULT_UPDATE_URL = "/api/v1/public/agent/{version}/package"
#: Go 受控端并存包：独立 kind / 独立下载路径，**绝不**参与 Python 自动更新 offer。
GO_AGENT_KIND = "goagent"
GO_UPDATE_URL = "/api/v1/public/go-agent/{version}/package"
#: 校内推流器 sidecar 独立组件线：只下发给 dss_relay_uids 名单内的 Go 受控端托管，
#: 与 Python agent / Go 主程序更新完全解耦（更新推流器绝不重启主受控端服务）。
RELAY_AGENT_KIND = "relayagent"
RELAY_UPDATE_URL = "/api/v1/public/relay-agent/{version}/package"
SUPPORTED_KINDS = frozenset({"agent", GO_AGENT_KIND, RELAY_AGENT_KIND})


class PackageError(ValueError):
    pass


def parse_filename(filename: str) -> tuple[str, str]:
    name = Path(filename).name
    # Go 受控端包：observatory-goagent-0.3.29.zip / observatory-agent-go-0.3.29.zip
    # 等文件名变体统一归入 goagent，绝不落进 Python agent 包通道。
    lowered = name.lower()
    if "goagent" in lowered or re.search(r"(?:^|[-_.])agent[-_.]?go(?:[-_.]|$)", lowered):
        version = SEMVER_RE.search(name)
        if not version:
            raise PackageError(f"Go 受控端包文件名里没有版本号: {name}（示例 observatory-goagent-0.3.29.zip）")
        return GO_AGENT_KIND, version.group(0)
    if re.search(r"(?:^|[-_.])(?:relay-agent|relayagent|obs-relay)(?:[-_.]|$)", lowered):
        version = SEMVER_RE.search(name)
        if not version:
            raise PackageError(f"推流器包文件名里没有版本号: {name}（示例 obs-relay-0.3.60.zip）")
        return RELAY_AGENT_KIND, version.group(0)
    match = FILENAME_RE.match(name)
    if match:
        return match.group("kind"), match.group("version")
    fallback = SEMVER_RE.search(name)
    if not fallback:
        raise PackageError(f"文件名里没有版本号: {name}（示例 observatory-agent-0.2.1.zip）")
    return "agent", fallback.group(0)


def require_sha256(payload: dict[str, Any]) -> str:
    """A3: a forced update without a digest is rejected before it reaches a device."""

    digest = str(payload.get("sha256") or "").strip().lower()
    if not digest or not re.fullmatch(r"[0-9a-f]{64}", digest):
        raise AppError.bad_request("update 命令必须携带 64 位 sha256 摘要")
    payload["sha256"] = digest
    return digest


class PackageService:
    """Disk + database package store."""

    def __init__(self, settings: Any) -> None:
        self.settings = settings

    @property
    def root(self) -> Path:
        return Path(self.settings.packages_dir)

    def file_for(self, package: Package) -> Path:
        return self.root / package.filename

    def url_for(self, package: Package) -> str:
        if package.kind == GO_AGENT_KIND:
            return GO_UPDATE_URL.format(version=package.version)
        if package.kind == RELAY_AGENT_KIND:
            return RELAY_UPDATE_URL.format(version=package.version)
        return DEFAULT_UPDATE_URL.format(version=package.version)

    def update_payload(self, package: Package) -> dict[str, Any]:
        return {
            "version": package.version,
            "url": self.url_for(package),
            "sha256": package.sha256,
            "size_bytes": package.size_bytes,
        }

    async def save(self, session: AsyncSession, *, filename: str, data: bytes, notes: str = "") -> Package:
        if not data:
            raise PackageError("上传内容为空")
        if len(data) > MAX_PACKAGE_BYTES:
            raise PackageError("安装包超过 256MB 上限")
        if not data.startswith(b"PK"):
            raise PackageError("不是有效的 zip 文件")

        kind, version = parse_filename(filename)
        if kind not in SUPPORTED_KINDS:
            raise PackageError(f"暂不支持的包类型: {kind}")
        parse_version(version)

        stored_name = f"observatory-{kind}-{version}.zip"
        target = self.root / stored_name
        self.root.mkdir(parents=True, exist_ok=True)
        # 临时名带 pid+uuid（与 agent 侧 config.save 同款约束）：固定名 ".zip.part"
        # 在同版本并发上传时会互相覆盖——A 的半截内容经 B 的 replace 提交成 target，
        # 落盘字节与 DB 记录的 sha256 不一致（agent 下载后校验必失败且无法定位）。
        tmp = target.with_name(f"{target.name}.{os.getpid()}.{uuid.uuid4().hex[:8]}.part")
        await asyncio.to_thread(tmp.write_bytes, data)
        await asyncio.to_thread(tmp.replace, target)

        digest = hashlib.sha256(data).hexdigest()
        existing = await session.execute(
            select(Package).where(Package.kind == kind, Package.version == version)
        )
        package = existing.scalars().first()
        if package is None:
            package = Package(kind=kind, version=version, filename=stored_name)
            session.add(package)
        package.filename = stored_name
        package.size_bytes = len(data)
        package.sha256 = digest
        package.notes = notes[:255]
        package.created_at_ms = now_ms()
        await session.commit()
        await session.refresh(package)
        log.info("stored %s package %s (%d bytes)", kind, version, len(data))
        return package

    async def discover(self, session: AsyncSession) -> int:
        """Register zips that exist on disk but not in the database."""

        self.root.mkdir(parents=True, exist_ok=True)
        added = 0
        for path in sorted(self.root.glob("*.zip")):
            try:
                kind, version = parse_filename(path.name)
                parse_version(version)
            except (PackageError, ValueError):
                log.warning("ignoring package file with invalid name: %s", path.name)
                continue
            existing = await session.execute(
                select(Package).where(Package.kind == kind, Package.version == version)
            )
            if existing.scalars().first() is not None:
                continue
            data = await asyncio.to_thread(path.read_bytes)
            session.add(
                Package(
                    kind=kind,
                    version=version,
                    filename=path.name,
                    size_bytes=len(data),
                    sha256=hashlib.sha256(data).hexdigest(),
                    notes="discovered on disk",
                )
            )
            added += 1
        if added:
            await session.commit()
        return added

    async def list(self, session: AsyncSession, kind: str = "agent") -> list[Package]:
        result = await session.execute(select(Package).where(Package.kind == kind))
        packages = list(result.scalars().all())
        packages.sort(key=lambda item: parse_version(item.version), reverse=True)
        return packages

    async def latest(self, session: AsyncSession, kind: str = "agent") -> Package | None:
        packages = await self.list(session, kind)
        return packages[0] if packages else None

    async def delete(self, session: AsyncSession, version: str, kind: str = "agent") -> bool:
        result = await session.execute(
            select(Package).where(Package.kind == kind, Package.version == version)
        )
        package = result.scalars().first()
        if package is None:
            return False
        path = self.file_for(package)
        await session.delete(package)
        await session.commit()
        try:
            await asyncio.to_thread(path.unlink)
        except FileNotFoundError:
            log.warning("package file already missing: %s", path)
        except OSError as exc:
            log.warning("could not remove package file %s: %s", path, exc)
        return True

    async def update_offer(self, session: AsyncSession, device: Device) -> dict[str, Any] | None:
        """The offer an agent may receive, gated by version floor and ownership.

        * Python host: never offered when ``go_features`` hands ``update`` to the
          Go companion (avoids both implementations updating at once).
        * Go companion: offered the Go package line only when the host (if any)
          owns ``update`` for Go, the rollout allowlist admits it, its version
          supports the Go updater (>= GO_UPDATE_SINCE) and a newer Go package
          exists. Go-only devices self-update without an ownership flag.
        """

        values = await store().effective(session, device.settings or {})
        if presence.is_go_agent(device):
            if not presence._version_at_least(device.agent_version, presence.GO_UPDATE_SINCE):
                return None
            if not can_self_update(device.agent_version):
                return None
            host = await host_of_go(session, device, include_uninstalled=True)
            if host is not None:
                host_values = await store().effective(session, host.settings or {})
                # Python 已软卸载（纯 Go 接管）时不再要求 go_features=update；
                # 仅临时离线时仍归 Python 所有，避免并存期两端同时自动更新。
                if not host.uninstalled_at_ms and "update" not in go_features(host_values.get("go_features", "")):
                    return None
                host_uid = str(host.uid or go_host_uid(device) or "")
                if not (
                    update_rollout_allows(host_values, host_uid)
                    or update_rollout_allows(host_values, str(device.uid or ""))
                ):
                    return None
                if not bool(host_values.get("auto_update", True)):
                    return None
            else:
                # Go-only（主机行已删除/从未存在）：灰度名单可能仍写主机 uid
                # （OBS-xxxx），与 presence._go_rollout_allows 同口径一并放行。
                host_uid = go_host_uid(device)
                uid_allowed = update_rollout_allows(values, str(device.uid or "")) or (
                    bool(host_uid) and update_rollout_allows(values, host_uid)
                )
                if not uid_allowed:
                    return None
                if not bool(values.get("auto_update", True)):
                    return None
            package = await self.latest(session, GO_AGENT_KIND)
            if package is None:
                return None
            if not package.sha256:
                log.error("refusing to offer go package %s without sha256", package.version)
                return None
            if not is_newer(package.version, device.agent_version or "0.0.0"):
                return None
            return self.update_payload(package)
        if await _go_update_owns(session, device, values):
            return None
        if not update_rollout_allows(values, str(device.uid or "")):
            return None
        if not can_self_update(device.agent_version):
            return None
        package = await self.latest(session, "agent")
        if package is None:
            return None
        if not package.sha256:
            log.error("refusing to offer package %s without sha256", package.version)
            return None
        if not is_newer(package.version, device.agent_version or "0.0.0"):
            return None
        return self.update_payload(package)


async def _go_update_owns(session: AsyncSession, device: Device, effective: dict[str, Any]) -> bool:
    """True only when go_features=update is backed by a ready Go companion.

    The flag alone is not ownership: if the companion is offline/old/missing we
    must keep the Python host updateable (same pre-dispatch fallback rule as
    command routing), otherwise such hosts silently stop receiving updates.
    """

    if "update" not in go_features(effective.get("go_features", "")):
        return False
    from . import devices as devices_module  # noqa: PLC0415

    found = await devices_module._go_companion_device(session, device)
    if found is None:
        return False
    companion = found[0]
    floor = devices_module._GO_FEATURE_MIN_VERSION.get("update", "0.3.37")
    # 只要同机 Go 伴生存在且版本支持 update 就属于 Go（离线期间等它回来，
    # 不会双端同时更新）；伴生被卸载/删除或版本过旧则回退 Python 自动更新。
    return devices_module._go_version_at_least(str(companion.agent_version or ""), floor)


def service(request: Request) -> PackageService:
    return PackageService(get_settings(request))


async def latest_package(session: AsyncSession, kind: str = "agent") -> Package | None:
    """Highest semantic version, not the most recently uploaded row (G2)."""

    result = await session.execute(select(Package).where(Package.kind == kind))
    packages = list(result.scalars().all())
    valid: list[Package] = []
    for package in packages:
        try:
            parse_version(package.version)
        except (PackageError, ValueError):
            log.warning("ignoring package with invalid version: %s", package.version)
            continue
        valid.append(package)
    if not valid:
        return None
    return max(valid, key=lambda item: parse_version(item.version))


async def latest_version(session: AsyncSession, kind: str = "agent") -> str | None:
    package = await latest_package(session, kind)
    return package.version if package else None


def _go_install_command(settings: Any) -> str:
    """One-liner for the console exec channel (manual gray deploy of Go agent)."""

    console_host = settings.console_hosts[0] if settings.console_hosts else ""
    if console_host:
        script_url = f"https://{console_host}/api/v1/public/go-agent/install.ps1"
    elif settings.base_urls:
        script_url = f"{settings.base_urls[0].rstrip('/')}/api/v1/public/go-agent/install.ps1"
    else:
        return ""
    return f'powershell -NoProfile -ExecutionPolicy Bypass -Command "irm {script_url} | iex"'


def _package_out(package: Package, *, url: str, latest: str | None) -> dict[str, Any]:
    return {
        "kind": package.kind,
        "version": package.version,
        "filename": package.filename,
        "size_bytes": package.size_bytes,
        "sha256": package.sha256,
        "notes": package.notes,
        "created_at_ms": package.created_at_ms,
        "download_url": url,
        # G2: "latest" is the highest semantic version, not the most recently
        # uploaded file. There is deliberately no manual "set latest" endpoint;
        # this field is the UI's source of truth.
        "latest": latest is not None and package.version == latest,
    }


@router.get("/updates")
async def update_status(
    request: Request,
    session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    packages = await service(request).list(session, "agent")
    go_packages = await service(request).list(session, GO_AGENT_KIND)
    latest = packages[0].version if packages else None
    latest_go = go_packages[0].version if go_packages else None
    devices = list((await session.execute(select(Device))).scalars().all())
    values = await store().load(session)
    rollout_list = sorted(rollout_uids(values.get("update_rollout_uids", "")))
    outdated: list[dict[str, str]] = []
    if latest:
        latest_tuple = parse_version(latest)
        for device in devices:
            # Go 受控端不走上游安装包更新；灰度期间未入名单的设备也不在推送范围。
            if presence.is_go_agent(device):
                continue
            effective = await store().effective(session, device.settings or {})
            if not update_rollout_allows(effective, str(device.uid or "")):
                continue
            if await _go_update_owns(session, device, effective):
                # update 当前确实由就绪的同机 Go 伴生执行：Python 主机不再收
                # offer，也不能继续拿 Python 最新包把它标成 outdated。
                continue
            try:
                if parse_version(device.agent_version or "0.0.0") < latest_tuple:
                    outdated.append(
                        {
                            "uid": device.uid,
                            "name": device.display_name,
                            "version": device.agent_version or "未知",
                        }
                    )
            except ValueError:
                # A malformed version is reported, not compared: it needs a
                # reinstall, not a firmware-style sort.
                outdated.append(
                    {"uid": device.uid, "name": device.display_name, "version": device.agent_version or "未知"}
                )
    return stamp(
        {
            "server_version": resolve_version(),
            "latest_agent_version": latest,
            "outdated": outdated,
            # 灰度发布状态：名单非空时自动更新只推给名单内设备。
            "rollout_uids": rollout_list,
            "rollout_active": bool(rollout_list),
            "packages": [
                _package_out(package, url=service(request).url_for(package), latest=latest)
                for package in packages
            ],
            # Go 受控端并存包：只供手动灰度部署（设备 exec 通道拉取），从不自动推送。
            "go_agent": {
                "latest_version": latest_go,
                "install_script_url": "/api/v1/public/go-agent/install.ps1",
                "install_command": _go_install_command(get_settings(request)),
                "packages": [
                    _package_out(package, url=service(request).url_for(package), latest=latest_go)
                    for package in go_packages
                ],
            },
        }
    )


@router.post("/updates/agent")
async def upload_package(
    request: Request,
    file: UploadFile = File(...),
    notes: str = Form(default=""),
    session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    data = await file.read()
    packages = service(request)
    try:
        package = await packages.save(
            session,
            filename=file.filename or "observatory-agent.zip",
            data=data,
            notes=notes,
        )
    except (PackageError, ValueError) as exc:
        raise AppError.bad_request(str(exc)) from exc

    await audit.record(
        session,
        action=audit.ACTION_PACKAGE_UPLOAD,
        ip=client_ip(request),
        detail={"kind": package.kind, "version": package.version, "bytes": package.size_bytes, "sha256": package.sha256},
    )
    if package.kind == GO_AGENT_KIND:
        # Go 包独立版本线：不更新 presence 的 Python 最新版本，也不触发任何 offer。
        current_latest = await latest_version(session, GO_AGENT_KIND)
        presence.set_latest_go_agent_version(current_latest)
    else:
        current_latest = await latest_version(session)
        if current_latest is not None:
            presence.set_latest_agent_version(current_latest)
    return stamp(
        {
            "kind": package.kind,
            "version": package.version,
            "filename": package.filename,
            "size_bytes": package.size_bytes,
            "sha256": package.sha256,
            "notes": package.notes,
            "created_at_ms": package.created_at_ms,
            "download_url": packages.url_for(package),
            "latest": current_latest is not None and package.version == current_latest,
        }
    )


@router.delete("/updates/agent/{version}")
async def delete_package(
    version: str,
    request: Request,
    session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    packages = service(request)
    deleted = await packages.delete(session, version, "agent")
    if not deleted:
        raise AppError.gone(f"没有 {version} 版本的安装包")
    await audit.record(
        session,
        action=audit.ACTION_PACKAGE_DELETE,
        ip=client_ip(request),
        detail={"version": version},
    )
    latest = await packages.latest(session, "agent")
    presence.set_latest_agent_version(latest.version if latest else None)
    return stamp({"ok": True, "message": f"已删除 {version}"})


@router.delete("/updates/go-agent/{version}")
async def delete_go_package(
    version: str,
    request: Request,
    session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    packages = service(request)
    deleted = await packages.delete(session, version, GO_AGENT_KIND)
    if not deleted:
        raise AppError.gone(f"没有 {version} 版本的 Go 受控端包")
    await audit.record(
        session,
        action=audit.ACTION_PACKAGE_DELETE,
        ip=client_ip(request),
        detail={"kind": GO_AGENT_KIND, "version": version},
    )
    latest_go = await packages.latest(session, GO_AGENT_KIND)
    presence.set_latest_go_agent_version(latest_go.version if latest_go else None)
    return stamp({"ok": True, "message": f"已删除 Go 受控端包 {version}"})


__all__ = [
    "DEFAULT_UPDATE_URL",
    "GO_AGENT_KIND",
    "GO_UPDATE_URL",
    "MIN_SELF_UPDATE_VERSION",
    "MAX_PACKAGE_BYTES",
    "PackageError",
    "PackageService",
    "can_self_update",
    "latest_package",
    "latest_version",
    "parse_filename",
    "require_sha256",
    "router",
    "service",
]