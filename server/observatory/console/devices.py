"""Console device endpoints.

Everything that describes a device is built from ``presence.snapshot`` (C4/A13)
and from ``device_safe_config`` (A4).  Commands are created exactly once, in
``link.journal`` (C3); this module only validates the HTTP payload and dispatches
the resulting record through the session that currently owns the device.
"""

from __future__ import annotations

import asyncio
import contextlib
import logging
from typing import Any

from fastapi import APIRouter, Depends, Query, Request
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from .. import presence
from ..core.config import can_self_update, parse_version
from ..core.settings_spec import PER_DEVICE_KEYS, SettingsError, go_features, normalize
from ..core.db import get_session
from ..core.errors import AppError, ErrorCode
from ..core.models import Command, Device, Frame
from . import audit
from .companions import companions_of, host_family_ids, host_of_go
from .deps import client_ip, get_journal, get_links, get_settings, require_console_access, store
from ..link.journal import TERMINAL_COMMAND_STATUSES
from .dto import budget_ms, command_out, device_out, device_state, stamp
from .go_runtime import owns_periodic_capture
from .envelope import ConsoleRoute
from .settings import push_config
from .updates import GO_AGENT_KIND, require_sha256

log = logging.getLogger(__name__)

router = APIRouter(
    prefix="/devices",
    tags=["devices"],
    dependencies=[Depends(require_console_access)],
    route_class=ConsoleRoute,
)

ALLOWED_COMMAND_TYPES = frozenset(
    {
        "screenshot",
        "collect_now",
        "sysinfo",
        "files",
        "log_tail",
        "update",
        "reload_config",
        "restart_agent",
        "uninstall",
        "reboot",
        "poweroff",
        "exec",
    }
)
CONFIRM_REQUIRED = frozenset({"uninstall", "restart_agent", "reboot", "poweroff", "exec"})
_FILE_OPS = frozenset(
    {"list", "stat", "mkdir", "delete", "rename", "copy", "move", "search", "drives", "read", "write", "hash"}
)
#: Statuses that mean "an uninstall is under way". ``running`` (P2) covers the
#: window between the agent accepting the command and its final ACK; without it
#: presence flipped back to "online" the moment the handler returned
#: ``{started: true}``, i.e. while the purge helper was still at work.
_PENDING_STATUSES = ("pending", "dispatched", "running")


def _uninstall_create_lock(request: Request) -> asyncio.Lock:
    """Serialize uninstall creation across host family rows (check-then-act).

    The DB partial unique index only covers one ``device_id`` row; the host
    family invariant spans the Python host row and its Go companion row. The
    server runs a single uvicorn process, so an app-scoped asyncio lock is the
    shortest correct serialization for the rare uninstall-creation path.
    """

    lock = getattr(request.app.state, "uninstall_create_lock", None)
    if lock is None:
        lock = asyncio.Lock()
        request.app.state.uninstall_create_lock = lock
    return lock


async def load_device(session: AsyncSession, uid: str) -> Device:
    device = (await session.execute(select(Device).where(Device.uid == uid))).scalars().first()
    if device is None:
        raise AppError.gone("设备不存在")
    return device


async def uninstall_pending(session: AsyncSession, device_id: int) -> bool:
    kind_column = getattr(Command, "kind", None) or getattr(Command, "type", None)
    if kind_column is None:
        raise RuntimeError("Command model has neither kind nor type")
    result = await session.execute(
        select(Command.id).where(
            Command.device_id == device_id,
            kind_column == "uninstall",
            Command.status.in_(_PENDING_STATUSES),
        )
    )
    return result.first() is not None


async def uninstall_pending_many(session: AsyncSession, device_ids: list[int]) -> set[int]:
    """W7: one GROUP BY for the whole wall instead of one query per device."""

    if not device_ids:
        return set()
    kind_column = getattr(Command, "kind", None) or getattr(Command, "type", None)
    result = await session.execute(
        select(Command.device_id)
        .where(
            Command.device_id.in_(device_ids),
            kind_column == "uninstall",
            Command.status.in_(_PENDING_STATUSES),
        )
        .group_by(Command.device_id)
    )
    return {int(row[0]) for row in result.fetchall()}


async def latest_frame_ids(session: AsyncSession, device_ids: list[int]) -> dict[int, int | None]:
    """Latest frame per card: host cards include their Go companion's frames."""
    if not device_ids:
        return {}
    rows = list((await session.execute(select(Device).where(Device.id.in_(device_ids)))).scalars().all())
    go_rows = list(
        (await session.execute(select(Device).where(Device.agent_impl == "go"))).scalars().all()
    )
    groups: dict[int, list[int]] = {int(row.id): [int(row.id)] for row in rows}
    for row in rows:
        if presence.is_go_agent(row.agent_impl):
            continue
        host_uid = str(row.uid or "").strip().upper()
        if not host_uid:
            continue
        for go in go_rows:
            if go.uninstalled_at_ms or int(go.id) == int(row.id):
                continue
            if _go_host_uid(go) == host_uid:
                groups[int(row.id)].append(int(go.id))
    all_ids = sorted({item for ids in groups.values() for item in ids})
    if not all_ids:
        return {}
    # 按业务时间 ts_ms（同刻按自增 id 兜底）选最新帧，与 frames.latest 口径一致；
    # 不能按 max(Frame.id)，否则时钟回拨/补录会让缩略图与时间线最新帧不一致。
    result = await session.execute(
        select(Frame.device_id, Frame.id)
        .where(Frame.device_id.in_(all_ids))
        .order_by(Frame.ts_ms.desc(), Frame.id.desc())
    )
    latest_by: dict[int, int] = {}
    for dev_id, frame_id in result.fetchall():
        latest_by.setdefault(int(dev_id), int(frame_id))
    out: dict[int, int | None] = {}
    for row in rows:
        candidates = [latest_by[item] for item in groups[int(row.id)] if item in latest_by]
        out[int(row.id)] = max(candidates) if candidates else None
    return out


async def device_state_for(session: AsyncSession, device: Device) -> tuple[dict[str, Any], dict[str, Any]]:
    """Return ``(effective_settings, presence_state)`` for one device."""

    effective = await store().effective(session, device.settings or {})
    if presence.is_go_agent(device):
        # Go 伴生继承同机主机的 per-device 覆盖（exec/control/file 开关等），
        # 与 runtime_agent_config 推送的配置同源；否则主机关闭 exec_enabled
        # 后归属面板仍显示就绪且路由仍发往 Go。
        host = await host_of_go(session, device, include_uninstalled=True)
        if host is not None:
            effective = await store().effective(session, host.settings or {})
    pending = await uninstall_pending(session, device.id)
    state = device_state(device, effective_settings=effective, uninstall_pending=pending)
    return effective, presence.snapshot(state)


GO_UID_SUFFIX = "-G"


def _go_host_uid(device: Device) -> str:
    """The host device uid a Go companion row belongs to (host_uid or -G suffix)."""

    host = str(getattr(device, "host_uid", "") or "").strip().upper()
    if host:
        return host
    uid = str(device.uid or "")
    if uid.upper().endswith(GO_UID_SUFFIX) and len(uid) > len(GO_UID_SUFFIX):
        return uid[: -len(GO_UID_SUFFIX)].upper()
    return ""


def _go_companion_out(
    device: Device, snapshot: dict[str, Any], features: dict[str, bool] | None = None
) -> dict[str, Any]:
    """Compact summary of a Go companion row attached to the host device card."""

    return {
        "uid": str(device.uid or ""),
        "state": str(snapshot.get("state") or ""),
        "agent_version": str(device.agent_version or ""),
        "last_seen_ms": int(snapshot.get("last_seen_ms") or 0),
        "age_ms": snapshot.get("age_ms"),
        "protocol": int(snapshot.get("protocol") or 0),
        "transport": str(snapshot.get("transport") or ""),
        "capture": snapshot.get("capture"),
        "capabilities": snapshot.get("capabilities"),
        "sysinfo": dict(device.sysinfo or {}),
        # 每个功能此刻能否交给 Go 执行（与下发时的 resolve_feature_target 同一判定）；
        # 设备设置页的归属面板据此渲染，前端不重复推导版本底线/能力位。
        "features": features,
    }


def _host_row_active(snapshot: dict[str, Any]) -> bool:
    # Only a Python row with a live transport (ws or fresh poll) counts as active.
    # "degraded" in presence.snapshot means no active transport and last_seen still
    # recent; uninstalling stays Python-owned so the uninstall lifecycle finishes.
    return str(snapshot.get("state") or "") in {"online", "uninstalling"}


def _fold_owner_snapshot(
    snapshot: dict[str, Any],
    effective: dict[str, Any],
    companion: dict[str, Any] | None,
    *,
    companion_agent_version: str = "",
) -> dict[str, Any]:
    """Fold Go companion state/capabilities into the host card.

    Mirrors :func:`resolve_feature_target` exactly: for each feature whose
    ``go_features`` owner is Go AND the companion supports it right now, the
    host card reports the Go capability. Additionally, when the Python host
    itself is offline/uninstalled, every feature the online Go companion can
    execute is promoted so the UI and A6 capability gates (files, transfers,
    control, uninstall) remain usable from the single host card.
    """

    if not companion:
        return snapshot
    out = snapshot
    features = go_features(effective.get("go_features", ""))
    host_active = _host_row_active(snapshot)
    if (owns_periodic_capture(effective) or not host_active) and companion.get("capture"):
        out = {**out, "capture": companion["capture"]}
    go_caps = companion.get("capabilities") or {}
    if go_caps and companion.get("state") == "online":
        caps = dict(out.get("capabilities") or {})

        def wants(feat: str) -> bool:
            if not host_active and feature_can_failover(feat):
                return True
            return feat in features

        if wants("control") and effective.get("control_enabled", True):
            # 画面控制与仅输入（触控板/远程解锁）是两条独立能力：锁屏/安全桌面
            # 采屏受阻时 control=false，但 control_input 仍可用，不能互相绑定。
            if go_caps.get("control"):
                caps["control"] = True
            if go_caps.get("control_input"):
                caps["control_input"] = True
        if wants("files") and go_caps.get("files"):
            caps["files"] = True
        if wants("screenshot") and go_caps.get("screenshot"):
            caps["screenshot"] = True
        if wants("timeline") and go_caps.get("timeline"):
            caps["timeline"] = True
        if wants("update") and companion_supports_update(companion_agent_version):
            caps["update"] = True
        if wants("uninstall") and go_caps.get("uninstall"):
            caps["uninstall"] = True
        out = {**out, "capabilities": caps}
        if wants("control") and effective.get("control_enabled", True) and (
            go_caps.get("control") or go_caps.get("control_input")
        ) and companion.get("transport"):
            out = {**out, "control_transport": companion["transport"]}
        # Whole-machine state follows the Go executor when Python is no longer
        # running (offline/uninstalled), so cards/badges don't show "离线" on a live machine.
        if not host_active:
            for key in ("state", "transport", "reason", "last_seen_ms", "age_ms", "channel_since_ms", "self_update_blocked"):
                if key in companion:
                    out[key] = companion[key]
            out["agent_impl"] = "go"
            if companion_agent_version:
                out["agent_version"] = companion_agent_version
            out["python_offline"] = True
        else:
            out["python_offline"] = False
    else:
        out["python_offline"] = not host_active
    return out


def _go_companion_rank(companion: dict[str, Any]) -> tuple[int, int]:
    state = str(companion.get("state") or "")
    rank = 2 if state == "online" else 1 if state == "degraded" else 0
    return rank, int(companion.get("last_seen_ms") or 0)


async def _go_companion_for(session: AsyncSession, host_uid: str) -> dict[str, Any] | None:
    """The best (online > degraded > offline) Go companion for one host device."""

    wanted = str(host_uid or "").strip().upper()
    if not wanted:
        return None
    rows = list(
        (await session.execute(select(Device).where(Device.agent_impl == "go"))).scalars().all()
    )
    best: dict[str, Any] | None = None
    for row in rows:
        if row.uninstalled_at_ms or _go_host_uid(row) != wanted:
            continue
        if str(row.uid or "").strip().upper() != wanted + GO_UID_SUFFIX:
            continue
        effective, snapshot = await device_state_for(session, row)
        summary = _go_companion_out(
            row, snapshot, _go_feature_readiness(effective, snapshot, str(row.agent_version or ""))
        )
        if best is None or _go_companion_rank(summary) > _go_companion_rank(best):
            best = summary
    return best


# ---------------------------------------------------------------------------
# Go 伴生功能归属（防打架的唯一执行者判定）
#
# 每台主机的每个功能在任一时刻只能由一端执行（Python 主机行 或 Go 伴生行）。
# 三条硬规则：
# 1. 默认归属 Python（go_features 为空）——切换是显式灰度动作；
# 2. 仅当同机 Go 伴生在线且能力位确实声明支持该功能时才路由到 Go，否则
#    预下发回退到 Python（不会出现两端都收不到的空洞）；
# 3. 路由只发生在下发之前：已交给 Go 的请求失败绝不自动重放到 Python（避免
#    write/exec 等副作用被执行两次）；救回靠清空/移除 go_features 后，后续
#    请求立即回到 Python。
# ---------------------------------------------------------------------------

#: 可切换功能 → Go presence capabilities 里必须为 true 的能力位。
#: exec 无独立能力位：在线 + exec_enabled 即视为可用（受控端本地也会再门控）。
_FEATURE_CAPABILITY = {
    "files": "files",
    "control": "control",
    "screenshot": "screenshot",
    "timeline": "timeline",
    "update": "update",
    "uninstall": "uninstall",
}
#: 设备命令类型 → 功能归属。
#: sysinfo/log_tail/reload_config/restart_agent/reboot/poweroff 在 Go 0.3.38+
#: 已实现完整处理器（internal/lifecycle + internal/command/sysinfo.go），
#: 归入 lifecycle 功能组：显式列 lifecycle 可切给 Go；Python 离线时自动接管。
_COMMAND_FEATURES = {
    "exec": "exec",
    "files": "files",
    "screenshot": "screenshot",
    "collect_now": "screenshot",
    "uninstall": "uninstall",
    "update": "update",
    "sysinfo": "lifecycle",
    "log_tail": "lifecycle",
    "reload_config": "lifecycle",
    "restart_agent": "lifecycle",
    "reboot": "lifecycle",
    "poweroff": "lifecycle",
}


def companion_supports_update(agent_version: str) -> bool:
    return _go_version_at_least(agent_version, _GO_FEATURE_MIN_VERSION["update"]) and can_self_update(agent_version)


def feature_can_failover(feature: str) -> bool:
    """Features Go can take over automatically when the Python host is offline/uninstalled."""

    return feature in {
        "exec",
        "files",
        "screenshot",
        "timeline",
        "control",
        "uninstall",
        "lifecycle",
        "update",
    }


def _feature_enabled(effective: dict[str, Any], feature: str) -> bool:
    return str(feature or "").strip().lower() in go_features(effective.get("go_features", ""))


async def _go_companion_device(
    session: AsyncSession, host_device: Device
) -> tuple[Device, dict[str, Any], dict[str, Any]] | None:
    """Best (online > degraded > offline) Go companion row + effective + snapshot."""

    if presence.is_go_agent(host_device):
        return None
    wanted = str(host_device.uid or "").strip().upper()
    if not wanted:
        return None
    rows = list(
        (await session.execute(select(Device).where(Device.agent_impl == "go"))).scalars().all()
    )
    best: tuple[tuple[int, int], Device, dict[str, Any], dict[str, Any]] | None = None
    for row in rows:
        if row.uninstalled_at_ms or _go_host_uid(row) != wanted:
            continue
        if str(row.uid or "").strip().upper() != wanted + GO_UID_SUFFIX:
            continue
        effective, snapshot = await device_state_for(session, row)
        state = str(snapshot.get("state") or "")
        rank = (
            2 if state == "online" else 1 if state == "degraded" else 0,
            int(snapshot.get("last_seen_ms") or 0),
        )
        if best is None or rank > best[0]:
            best = (rank, row, effective, snapshot)
    if best is None:
        return None
    _, row, effective, snapshot = best
    return row, effective, snapshot


#: Go 端各功能的最低受控端版本：低于底线即使能力位/配置看似可用也不路由
#: （exec 0.3.30 才消费服务端 exec_enabled；files 0.3.31 才实现；screenshot/
#: timeline 0.3.32 才实现；control 0.3.33；update/uninstall 0.3.37）。
_GO_FEATURE_MIN_VERSION = {
    "exec": "0.3.30",
    "files": "0.3.31",
    "screenshot": "0.3.32",
    "timeline": "0.3.32",
    "control": "0.3.33",
    "update": "0.3.37",
    "uninstall": "0.3.37",
    "lifecycle": "0.3.38",
}


def _go_version_at_least(agent_version: str, floor: str) -> bool:
    try:
        return parse_version(agent_version or "0.0.0") >= parse_version(floor)
    except ValueError:
        return False


def _go_supports(
    feature: str,
    effective: dict[str, Any],
    snapshot: dict[str, Any],
    agent_version: str,
    *,
    capability: str | None = None,
) -> bool:
    floor = _GO_FEATURE_MIN_VERSION.get(feature)
    if floor and not _go_version_at_least(agent_version, floor):
        return False
    if str(snapshot.get("state") or "") != "online":
        return False
    if feature == "exec":
        return bool(effective.get("exec_enabled", True))
    if feature == "update":
        # Readiness to EXECUTE an update command is independent of whether a
        # newer package is currently published (otherwise manual updates and
        # ownership panel wrongly show "not ready" on an up-to-date device).
        return companion_supports_update(agent_version)
    if feature == "lifecycle":
        return True
    capability = capability or _FEATURE_CAPABILITY.get(feature)
    return bool(capability and (snapshot.get("capabilities") or {}).get(capability))


#: 可逐个切到 Go 伴生执行的功能（归属面板的渲染顺序）。
GO_HANDOVER_FEATURES = (
    "exec",
    "files",
    "screenshot",
    "timeline",
    "control",
    "lifecycle",
    "update",
    "uninstall",
)


def _go_feature_readiness(
    effective: dict[str, Any], snapshot: dict[str, Any], agent_version: str
) -> dict[str, bool]:
    """Whether each handover feature can be routed to this Go companion right now."""

    return {
        feature: _go_supports(feature, effective, snapshot, agent_version) for feature in GO_HANDOVER_FEATURES
    }


def _with_go_owner(companion: dict[str, Any] | None, effective: dict[str, Any]) -> dict[str, Any] | None:
    """Record on the host card which features are currently handed to Go.

    ``go_features`` is console-only (never sent to agents), so it is absent from
    every settings view the browser receives; without this the console could
    only *write* the ownership and never show the current one.
    """

    if not companion:
        return companion
    return {**companion, "owned": sorted(go_features(effective.get("go_features", "")))}


def _feature_owners_for(
    device: Device,
    effective: dict[str, Any],
    host_snapshot: dict[str, Any],
    companion: dict[str, Any] | None,
) -> dict[str, str]:
    """与 resolve_feature_target 同口径给出每个功能当前真正执行端：``go`` / ``host``。

    前端各功能页据此精确读取该执行端自己的 sysinfo.route 真实证据，不再靠前端猜能力位。
    """

    if presence.is_go_agent(device):
        return {f: "go" for f in ("files", "timeline", "control", "exec")}
    comp_snap = {
        "state": str((companion or {}).get("state") or ""),
        "capabilities": (companion or {}).get("capabilities") or {},
    }
    comp_ver = str((companion or {}).get("agent_version") or "")
    py_gone = not _host_row_active(host_snapshot)
    out: dict[str, str] = {}
    for feature, cap in (
        ("files", "files"),
        ("timeline", "timeline"),
        ("screenshot", "screenshot"),
        ("control", "control"),
        ("control_input", "control_input"),
        ("exec", None),
    ):
        explicit_go = _feature_enabled(effective, feature)
        can_auto = py_gone and feature_can_failover(feature)
        owner = "host"
        if (explicit_go or can_auto) and companion and _go_supports(feature, effective, comp_snap, comp_ver, capability=cap):
            owner = "go"
        out[feature] = owner
    return out


async def resolve_feature_target(
    session: AsyncSession,
    device: Device,
    feature: str,
    *,
    capability: str | None = None,
) -> tuple[Device, dict[str, Any]]:
    """Decide which device row executes *feature* for *device* (single owner).

    Returns ``(target_device, target_snapshot)``. Default is the Python host
    row; it moves to the Go companion when ``go_features`` explicitly lists
    the feature (or when Python host is offline/uninstalled and ``feature``
    is a safe automatic-failover feature) AND the companion is online and
    capable. Never returns both (no fan-out), and never replays after dispatch.
    ``capability`` overrides the feature→capability lookup (e.g. control grant
    with ``video=false`` requires ``control_input`` only).
    """

    effective, snapshot = await device_state_for(session, device)
    if presence.is_go_agent(device):
        return device, snapshot
    explicit_go = _feature_enabled(effective, feature)
    python_gone = not _host_row_active(snapshot)
    if not explicit_go and not (python_gone and feature_can_failover(feature)):
        return device, snapshot
    found = await _go_companion_device(session, device)
    if found is None:
        return device, snapshot
    companion, comp_effective, comp_snapshot = found
    if not _go_supports(
        feature,
        comp_effective,
        comp_snapshot,
        str(companion.agent_version or ""),
        capability=capability,
    ):
        return device, snapshot
    return companion, comp_snapshot


async def resolve_command_target(
    request: Request, session: AsyncSession, device: Device, command_type: str
) -> Device:
    """Feature owner for a device command; falls back before dispatch if no session."""

    feature = _COMMAND_FEATURES.get(command_type)
    if not feature:
        return device
    target, _snapshot = await resolve_feature_target(session, device, feature)
    if target.id != device.id and get_links(request).get(target.id) is None:
        # 预下发回退：目标当前没有活会话（尚未下发任何内容），本次留在 Python。
        return device
    return target


async def _command_device_ids(session: AsyncSession, device: Device) -> set[int]:
    """Host row + its Go companion row (both write into the host command history)."""

    ids = {int(device.id)}
    found = await _go_companion_device(session, device)
    if found is not None:
        ids.add(int(found[0].id))
    return ids


def _merged_sysinfo_for_host(
    device: Device, snapshot: dict[str, Any], companion: dict[str, Any] | None
) -> dict[str, Any]:
    host_sys = dict(device.sysinfo or {})
    if not companion or snapshot.get("python_offline") is not True:
        return host_sys
    go_sys = dict(companion.get("sysinfo") or {})
    merged = dict(host_sys)
    merged.update(go_sys)
    return merged


async def device_payload(session: AsyncSession, device: Device, *, latest_frame_id: int | None = None) -> dict[str, Any]:
    effective, snapshot = await device_state_for(session, device)
    companion = None
    comp_ver = ""
    if not presence.is_go_agent(device):
        companion = await _go_companion_for(session, str(device.uid or ""))
        comp_ver = str((companion or {}).get("agent_version") or "")
        snapshot = _fold_owner_snapshot(snapshot, effective, companion, companion_agent_version=comp_ver)
    python_state_before_fold = str(snapshot.get("state") or "")
    if not presence.is_go_agent(device):
        frame_ids = await latest_frame_ids(session, [int(device.id)])
        latest_frame_id = frame_ids.get(int(device.id), latest_frame_id)
    merged_sys = _merged_sysinfo_for_host(device, snapshot, companion)
    version_override = str(snapshot["agent_version"]) if snapshot.get("agent_version") else ""
    go_summary = _with_go_owner(companion, effective)
    if go_summary is not None:
        go_summary = {
            **go_summary,
            "python_state": python_state_before_fold,
            "python_agent_version": str(device.agent_version or ""),
        }
    return device_out(
        device,
        state=snapshot,
        effective_settings=effective,
        latest_frame_id=latest_frame_id,
        go_companion=go_summary,
        feature_owners=_feature_owners_for(device, effective, snapshot, companion),
        sysinfo_override=merged_sys,
        agent_version_override=version_override,
        last_seen_override=int(snapshot.get("last_seen_ms") or 0) if snapshot.get("python_offline") else 0,
        live_uninstalled_override=(
            ((not device.uninstalled_at_ms) or bool(companion and companion.get("state") in {"online", "degraded"}))
            if not presence.is_go_agent(device)
            else None
        ),
    )


def validate_command_payload(command_type: str, payload: dict[str, Any] | None) -> dict[str, Any]:
    if command_type not in ALLOWED_COMMAND_TYPES:
        raise AppError.bad_request(f"不允许的命令类型: {command_type}")
    body = dict(payload or {})
    if command_type == "files":
        op = body.get("op")
        if op not in _FILE_OPS:
            raise AppError.bad_request(f"不允许的文件操作: {op}")
        if op != "drives" and not body.get("path") and not body.get("handle"):
            raise AppError.bad_request("缺少路径")
        if op == "write":
            raw_offset = body.get("offset", 0)
            try:
                parsed_offset = int(raw_offset if raw_offset is not None else 0)
            except (TypeError, ValueError) as exc:
                raise AppError.bad_request("offset 必须是整数") from exc
            if parsed_offset < 0:
                raise AppError.bad_request("offset 不能为负数")
            if bool(body.get("truncate")) and parsed_offset > 64 * 1024 * 1024:
                raise AppError.bad_request("truncate 写入 offset 超过 64MiB 上限")
            body["offset"] = parsed_offset
    elif command_type == "update":
        require_sha256(body)
        version = body.get("version")
        if version is not None and not isinstance(version, str):
            raise AppError.bad_request("version 必须是字符串")
    elif command_type == "log_tail":
        try:
            body["lines"] = max(1, min(5000, int(body.get("lines", 200))))
        except (TypeError, ValueError) as exc:
            raise AppError.bad_request("lines 必须是整数") from exc
    elif command_type == "exec":
        # exec 必须排在 CONFIRM_REQUIRED 清空分支之前：它既要显式确认，
        # 又要保留 command/timeout_s payload（0.3.18）。
        text = str(body.get("command") or "").strip()
        if not text:
            raise AppError.bad_request("exec 命令缺少 command 字段")
        body["command"] = text
        try:
            body["timeout_s"] = max(5, min(600, int(body.get("timeout_s", 60))))
        except (TypeError, ValueError) as exc:
            raise AppError.bad_request("timeout_s 必须是整数") from exc
    elif command_type in CONFIRM_REQUIRED:
        body = {}
    return body


async def create_command(
    request: Request,
    session: AsyncSession,
    device: Device,
    *,
    command_type: str,
    payload: dict[str, Any] | None,
    actor: str,
    target_device: Device | None = None,
) -> Any:
    """Create exactly one journal record, then try to dispatch it.

    The record is persisted even when the device is unreachable: the legacy poll
    path and the new outbox both claim from the same journal, so "device offline"
    is a delivery detail, not a lost command.

    0.3.31：命令按 ``go_features`` 归属解析到唯一执行者（通常为 Python 主机
    行；显式切换且 Go 伴生在线/有活链路时为目标 Go 行）。记录只落在执行者
    名下，另一实现收不到任何副本 —— 从源头杜绝双执行。
    """

    body = validate_command_payload(command_type, payload)
    deadline_ms = budget_ms(command_type)
    if command_type == "exec":
        # 0.3.18：exec 的预算按 payload 派生。journal 的行过期 = 预算×3，长
        # 命令（如 timeout_s=600）的结果不能被判 TIMEOUT 丢回执；envelope 的
        # deadline_ms 对 exec 只约束"何时开始执行"，执行时长由 payload 决定。
        deadline_ms = max(deadline_ms, int(body.get("timeout_s", 60)) * 1000)
    target = target_device
    if target is None:
        target = await resolve_command_target(request, session, device, command_type)
    if target.uninstalled_at_ms:
        raise AppError.gone("该执行端已卸载，无可用受控端接收命令")
    record = await get_journal(request).create(
        target.id,
        command_type,
        body,
        actor=actor,
        timeout_ms=deadline_ms,
        device_uid=str(target.uid or ""),
    )
    links = get_links(request)
    agent_session = links.get(target.id)
    if agent_session is not None:
        # Hand exactly this record to the live carrier. The carrier owns delivery:
        # the outbox/replay re-reads the journal, so the console must not claim
        # *other* pending rows here (that would hide offline commands from the
        # replay path). Status becomes ``ok``/``error`` when the agent reports the
        # result; until then ``pending`` is the honest state.
        try:
            await agent_session.send(
                "command",
                record.to_envelope_body(deadline_ms=deadline_ms),
                deadline_ms=deadline_ms,
            )
        except AppError as exc:
            log.warning("live dispatch failed uid=%s command=%s: %s", device.uid, record.id, exc.message)
    return record


@router.get("")
async def list_devices(
    request: Request,
    session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    devices = list((await session.execute(select(Device).order_by(Device.enrolled_at_ms.asc()))).scalars().all())
    device_ids = [device.id for device in devices]
    frame_ids = await latest_frame_ids(session, device_ids)
    # W7: 批量取 uninstall_pending——此前每台设备一条 SQL，设备墙每几秒轮询一次。
    pending_set = await uninstall_pending_many(session, device_ids)
    rendered: dict[int, tuple[dict[str, Any], dict[str, Any]]] = {}
    for device in devices:
        effective = await store().effective(session, device.settings or {})
        state = device_state(device, effective_settings=effective, uninstall_pending=device.id in pending_set)
        rendered[int(device.id)] = (effective, presence.snapshot(state))

    # Go 伴生折叠：只要同机主机行还在数据库里（无论在线、离线还是已卸载），
    # 同机未卸载的 Go 行都折叠到这一张主机卡片下——保证 Python 停用/卸载后
    # 设备卡片不分裂、不跳变 uid，且自动展示 Go 的在线状态和能力。
    primary_uids = {
        str(device.uid or "").strip().upper()
        for device in devices
        if not presence.is_go_agent(device)
    }
    host_by_uid = {
        str(device.uid or "").strip().upper(): device
        for device in devices
        if not presence.is_go_agent(device)
    }
    companions: dict[str, dict[str, Any]] = {}
    for device in devices:
        if not presence.is_go_agent(device) or device.uninstalled_at_ms:
            continue
        host = _go_host_uid(device)
        if host not in primary_uids:
            continue
        host_row = host_by_uid[host]
        # 与 device_state_for 同源：Go 摘要按继承主机后的生效设置计算能力位。
        _heff, hsnap = await device_state_for(session, device)
        summary = _go_companion_out(
            device, hsnap, _go_feature_readiness(_heff, hsnap, str(device.agent_version or ""))
        )
        summary["inherited_settings"] = True
        summary["python_state"] = rendered[int(host_row.id)][1].get("state")
        summary["python_agent_version"] = str(host_row.agent_version or "")
        current = companions.get(host)
        if current is None or _go_companion_rank(summary) > _go_companion_rank(current):
            companions[host] = summary
    hidden_ids = {
        int(device.id)
        for device in devices
        if presence.is_go_agent(device)
        and not device.uninstalled_at_ms
        and _go_host_uid(device) in companions
    }

    host_companion_rows: dict[str, Device] = {}
    for device in devices:
        if presence.is_go_agent(device) and not device.uninstalled_at_ms:
            h = _go_host_uid(device)
            if h in companions and h not in host_companion_rows:
                host_companion_rows[h] = device

    payloads = []
    for device in devices:
        if int(device.id) in hidden_ids:
            continue
        effective, snapshot = rendered[int(device.id)]
        picked = None if presence.is_go_agent(device) else companions.get(str(device.uid or "").strip().upper())
        sys_override = None
        ver_override = ""
        live_uninstalled = None
        last_seen_ov = 0
        if picked is not None:
            comp_row = host_companion_rows.get(str(device.uid or "").strip().upper())
            snapshot = _fold_owner_snapshot(
                snapshot, effective, picked, companion_agent_version=str(picked.get("agent_version") or "")
            )
            if comp_row is not None:
                sys_override = _merged_sysinfo_for_host(device, snapshot, {**picked, "sysinfo": comp_row.sysinfo or {}})
            live_uninstalled = (not device.uninstalled_at_ms) or bool(picked.get("state") in {"online", "degraded"})
            if snapshot.get("agent_version"):
                ver_override = str(snapshot["agent_version"])
            if snapshot.get("python_offline"):
                last_seen_ov = int(snapshot.get("last_seen_ms") or 0)
        out = device_out(
            device,
            state=snapshot,
            effective_settings=effective,
            latest_frame_id=frame_ids.get(device.id),
            go_companion=_with_go_owner(picked, effective),
            sysinfo_override=sys_override,
            agent_version_override=ver_override,
            last_seen_override=last_seen_ov,
            live_uninstalled_override=live_uninstalled,
        )
        payloads.append(out)
    from ..core.config import resolve_version

    return stamp(
        {
            "devices": payloads,
            "server_version": resolve_version(),
            "channels": get_links(request).counts(),
        }
    )


@router.get("/history/records")
async def device_history(
    request: Request,
    uid: str = Query(default="", description="只查某台设备；留空返回全部历史"),
    limit: int = Query(default=50, ge=1, le=200),
    offset: int = Query(default=0, ge=0),
    session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    """P3: command history of devices whose record no longer exists.

    Declared **before** ``/{uid}`` on purpose: FastAPI matches in declaration
    order, and ``/history/records`` would otherwise be read as a device uid.

    This is where "the uninstall really happened" is still answerable after the
    activity record is gone — the command keeps its ``device_uid`` and its audit
    entry stays put (v8 migration made ``commands.device_id`` nullable).
    """

    commands = await get_journal(request).list_by_uid(uid or None, limit=limit, offset=offset)
    return stamp(
        {
            "commands": [command_out(command) for command in commands],
            "uid": uid,
        }
    )


@router.get("/{uid}")
async def get_device(
    uid: str,
    request: Request,
    session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    device = await load_device(session, uid)
    payload = await device_payload(session, device)
    return stamp({"device": payload})


@router.patch("/{uid}")
async def patch_device(
    uid: str,
    payload: dict[str, Any],
    request: Request,
    session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    device = await load_device(session, uid)
    changes: dict[str, Any] = {}
    if payload.get("settings") is not None:
        # 改动前的生效设置（全局默认 + 设备覆盖）：控制归属/开关是否翻转要按
        # 生效值比较，只看设备覆盖会漏掉经全局默认生效的 go_features。
        before = await store().effective(session, dict(device.settings or {}))

    if payload.get("name") is not None:
        name = str(payload["name"]).strip()
        if len(name) > 120:
            raise AppError.bad_request("名称过长")
        device.name = name
        changes["name"] = name
    if payload.get("note") is not None:
        device.note = str(payload["note"]).strip()[:250]
        changes["note"] = device.note
    if payload.get("settings") is not None:
        submitted = payload["settings"]
        if not isinstance(submitted, dict):
            raise AppError.bad_request("settings 必须是对象")
        overrides = dict(device.settings or {})

        for key, value in submitted.items():
            if key not in PER_DEVICE_KEYS:
                raise AppError.bad_request(f"该设置不能按设备覆盖: {key}")
            try:
                overrides[key] = normalize(key, value)
            except SettingsError as exc:
                raise AppError.bad_request(str(exc)) from exc
        device.settings = overrides
        changes["settings"] = overrides

    await session.commit()
    await audit.record(
        session,
        action=audit.ACTION_DEVICE_UPDATE,
        device=device,
        ip=client_ip(request),
        detail=changes,
    )
    from .events import EVENT_DEVICE_UPDATED, emit

    await emit(EVENT_DEVICE_UPDATED, device_uid=device.uid, data={"changes": list(changes)})
    if payload.get("settings") is not None:
        after = await store().effective(session, dict(device.settings or {}))
        # 控制归属在 Python/Go 两行之间切换，或管理员关闭实时控制：立刻结束这台
        # 主机的活跃控制会话（按主机族撤销，经哪一行设置都能命中），防止旧执行
        # 端在归属切换/被禁用后仍接收输入、上行画面。此前 control_enabled 关闭
        # 只拦新 grant，进行中的会话会一直跑到 TTL。
        owned_before = "control" in go_features(before.get("go_features", ""))
        owned_after = "control" in go_features(after.get("go_features", ""))
        owner_flipped = not presence.is_go_agent(device) and owned_after != owned_before
        disabled = bool(before.get("control_enabled", True)) and not after.get("control_enabled", True)
        if owner_flipped or disabled:
            from .control import revoke_device_grants

            reason = "control ownership changed" if owner_flipped else "control disabled"
            for lock_id in sorted(await host_family_ids(session, device)):
                await revoke_device_grants(request.app, lock_id, reason=reason)
    links = get_links(request)
    await push_config(session, links=links, device=device)
    # 主机设置变更（尤其 go_features 采集归属）必须同步推给同机 Go 伴生：
    # 只推主机行会让 Go 继续按旧 capture_enabled 采屏，出现两版同时采集。
    if not presence.is_go_agent(device):
        for companion in await companions_of(session, device):
            await push_config(session, links=links, device=companion)

    out = await device_payload(session, device)
    return stamp({"device": out})


@router.delete("/{uid}")
async def delete_device(
    uid: str,
    request: Request,
    purge_remote: bool = Query(default=True),
    session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    device = await load_device(session, uid)
    _effective, snapshot = await device_state_for(session, device)
    if snapshot.get("state") in {"online", "degraded", "uninstalling"}:
        raise AppError.bad_request("设备仍在线，请先远程卸载再删除记录")

    # P1/P3: one implementation for both delete paths (manual delete here, and the
    # automatic purge after a confirmed uninstall). Deletion forgets the record;
    # it is not a ban — no tombstone is written, so a reinstall registers again.
    from .device_purge import purge_device_record

    # Clean up stale/uninstalled sibling rows of the same machine as well so a
    # dead Python host row does not immediately resurface after deleting Go.
    sibling_ids = [
        fam_id
        for fam_id in sorted(await host_family_ids(session, device))
        if fam_id != int(device.id)
    ]
    siblings: list[Device] = []
    for sib_id in sibling_ids:
        row = await session.get(Device, int(sib_id))
        if row is None or int(row.id) == int(device.id):
            continue
        _se, ssnap = await device_state_for(session, row)
        if ssnap.get("state") not in {"online", "degraded", "uninstalling"}:
            siblings.append(row)

    result = await purge_device_record(
        request.app,
        session,
        device,
        reason="manual",
        purge_remote=bool(purge_remote),
        ip=client_ip(request),
    )
    for sibling in siblings:
        with contextlib.suppress(Exception):
            await purge_device_record(
                request.app,
                session,
                sibling,
                reason="manual_sibling",
                purge_remote=bool(purge_remote),
                ip=client_ip(request),
            )
    if not result.get("ok"):
        if result.get("stale"):
            # S5 的竞态：清理期间这台机器重新注册了。记录被刻意保留，任务作废；
            # 告诉操作者真相（重新删一次即可），而不是声称"将在后台重试"。
            raise AppError(
                ErrorCode.BAD_REQUEST,
                "设备记录在清理期间被重新注册，本次删除已作废，请刷新后重试",
                http_status=409,
            )
        # The row is kept and flagged; say so instead of claiming a clean delete.
        raise AppError.internal(
            f"设备记录保留：画面数据清理失败，将在后台重试（{result.get('error') or '未知原因'}）"
        )
    media_result = dict(result.get("media") or {})
    archive_error = str(media_result.get("archive_error") or "")
    if archive_error:
        # The local tree and frame rows are gone, but the remote copy is not;
        # report it instead of claiming a clean delete (A14/C6).
        log.warning("device %s deleted with remote archive leftovers: %s", uid, archive_error)
    return stamp(
        {
            "ok": True,
            "message": "设备记录已删除",
            "media": media_result,
            "archive_error": archive_error or None,
        }
    )


async def _prepare_uninstall(request: Request, session: AsyncSession, device: Device) -> Device:
    """Shared uninstall preflight for ``/uninstall`` and generic ``/commands``.

    Validates the lifecycle invariants (not already uninstalled, at most one open
    uninstall per machine = host family) against the actual executor resolved for
    ``uninstall``, revokes live control grants (F23) and returns that executor so
    the caller can pass it as ``target_device`` (no second routing decision).
    """

    family = await host_family_ids(session, device)
    if await uninstall_pending_many(session, sorted(family)):
        raise AppError(
            ErrorCode.BAD_REQUEST,
            "该设备已有进行中的卸载任务（uninstall.in_progress）",
            http_status=409,
            retryable=True,
        )
    target = await resolve_command_target(request, session, device, "uninstall")
    # 纯 Go 接管时 Python 主机行可能早已卸载：只要解析出的执行目标 Go 行仍存活，
    # 卸载仍应对它开放（Go 只卸载它自己所在的安装目录与服务）。
    if target.uninstalled_at_ms:
        raise AppError.bad_request("该设备已经卸载过")
    _effective, target_snapshot = await device_state_for(session, target)
    if not target_snapshot.get("capabilities", {}).get("uninstall"):
        raise AppError.bad_request(target_snapshot.get("reason") or "设备当前不在线，无法下发卸载指令")

    # F23: uninstall and an open control session must not coexist — the agent is
    # about to tear itself down while the viewer keeps injecting.
    from .control import revoke_device_grants

    for lock_id in sorted(await host_family_ids(session, device)):
        await revoke_device_grants(request.app, lock_id, reason="device uninstalling")
    return target


@router.post("/{uid}/uninstall")
async def uninstall_device(
    uid: str,
    payload: dict[str, Any],
    request: Request,
    session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    if not payload.get("confirm"):
        raise AppError.bad_request("需要确认才能真正卸载")
    lock = _uninstall_create_lock(request)
    # 先拿锁再开读事务：等待锁期间不能让 SQLite 读快照挡住前一个请求提交，
    # 拿到锁后也必须重新加载设备行才能看到前一个请求刚创建的 open 卸载任务。
    await lock.acquire()
    try:
        device = await load_device(session, uid)
        target = await _prepare_uninstall(request, session, device)

        await audit.record(
            session,
            action=audit.ACTION_DEVICE_UNINSTALL,
            device=device,
            ip=client_ip(request),
            detail={"reason": "console request"},
        )
        record = await create_command(
            request,
            session,
            device,
            command_type="uninstall",
            payload={},
            actor="console",
            target_device=target,
        )
    finally:
        lock.release()
    from .events import EVENT_COMMAND_CREATED, emit

    await emit(EVENT_COMMAND_CREATED, device_uid=device.uid, data={"command_id": record.id, "type": "uninstall"})
    return stamp(
        {
            "command_id": record.id,
            "status": record.status,
            "message": "卸载指令已下发，受控端将以 SYSTEM 权限自行清理，不会弹 UAC",
        },
        deadline=budget_ms("uninstall"),
    )


#: 服务端同步等待命令终态的最长秒数（备用域名 nginx proxy_read_timeout 为 300s，留 60s 余量）。
MAX_COMMAND_WAIT_S = 240.0


def _validate_wait_s(raw: Any) -> float:
    if raw is None:
        return 0.0
    if isinstance(raw, bool) or not isinstance(raw, (int, float)):
        raise AppError.bad_request("wait_s 必须是 0..240 的数字")
    value = float(raw)
    if value != value or value < 0 or value > MAX_COMMAND_WAIT_S:
        raise AppError.bad_request(f"wait_s 必须在 0..{int(MAX_COMMAND_WAIT_S)} 之间")
    return value


async def _wait_command_terminal(request: Request, command_id: str, wait_s: float) -> Any:
    """在服务端轮询 journal 到终态或 wait_s 到期，避免调用方手写 2s 轮询循环。

    不用 ``journal.expect`` 是因为它只收一次 settle，而离线重投/迟到回执仍要查库
    看最终持久化状态；这里 1s 轻量查一次，与 ``GET commands/{id}`` 的读路径完全一致。
    """
    journal = get_journal(request)
    record = await journal.get(command_id)
    if record is None or wait_s <= 0 or str(record.status) in TERMINAL_COMMAND_STATUSES:
        return record
    loop = asyncio.get_running_loop()
    deadline = loop.time() + wait_s
    while True:
        remaining = deadline - loop.time()
        if remaining <= 0:
            break
        await asyncio.sleep(min(1.0, remaining))
        record = await journal.get(command_id)
        if record is None or str(record.status) in TERMINAL_COMMAND_STATUSES:
            break
    return record


@router.post("/{uid}/commands")
async def create_device_command(
    uid: str,
    payload: dict[str, Any],
    request: Request,
    session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    command_type = str(payload.get("type") or "")
    wait_s = _validate_wait_s(payload.get("wait_s"))
    if command_type in CONFIRM_REQUIRED and not payload.get("confirm"):
        raise AppError.bad_request(f"{command_type} 需要显式确认")
    command_payload = payload.get("payload")
    if command_payload is not None and not isinstance(command_payload, dict):
        raise AppError.bad_request("payload 必须是对象")
    command_payload = validate_command_payload(command_type, command_payload)
    lock = _uninstall_create_lock(request) if command_type == "uninstall" else None
    if lock is not None:
        # 同上：锁内再读设备，确保看到前一个卸载请求提交后的 family 状态。
        await lock.acquire()
    try:
        device = await load_device(session, uid)
        target_override = None
        if command_type == "files" and command_payload.get("op") in {
            "mkdir",
            "delete",
            "rename",
            "copy",
            "move",
            "write",
        }:
            # 通用 /commands 入口同样必须执行 file_write_enabled 门控，不能
            # 绕过 /files/op 与 /files/raw 的服务端检查。
            file_effective = await store().effective(session, device.settings or {})
            if not file_effective.get("file_write_enabled", True):
                raise AppError.bad_request("该设备已关闭「允许写入文件」（file_write_enabled=false）")
        if command_type == "uninstall":
            # 通用命令入口同样必须走卸载前置校验（状态/单任务/执行者能力/撤销控制授权），
            # 不能绕过 /uninstall 端点的不变量。
            target_override = await _prepare_uninstall(request, session, device)
        elif command_type == "update":
            # 归属判定先于校验：update 由 Go 伴生执行时必须匹配 Go 包线（goagent），
            # 不能拿 Python 安装包的 sha256 去升级 Go。
            target_override = await resolve_command_target(request, session, device, "update")
            package_kind = GO_AGENT_KIND if presence.is_go_agent(target_override) else "agent"
            # F5: never dispatch an update that references a missing/mismatched
            # package or a version below the self-update floor.
            await _validate_update_target(request, session, command_payload, kind=package_kind)
        record = await create_command(
            request,
            session,
            device,
            command_type=command_type,
            payload=command_payload or {},
            actor="console",
            target_device=target_override,
        )
    finally:
        if lock is not None:
            lock.release()
    await audit.record(
        session,
        action=audit.ACTION_COMMAND_CREATE,
        device=device,
        ip=client_ip(request),
        detail={"type": command_type, "command_id": record.id},
    )
    if command_type == "uninstall":
        await audit.record(
            session,
            action=audit.ACTION_DEVICE_UNINSTALL,
            device=device,
            ip=client_ip(request),
            detail={"reason": "console commands api", "command_id": record.id},
        )
    from .events import EVENT_COMMAND_CREATED, emit

    await emit(EVENT_COMMAND_CREATED, device_uid=device.uid, data={"command_id": record.id, "type": command_type})
    # F7: return the row's actual budget (exec can be derived from timeout_s up to
    # 600s); budget_ms(command_type) would under-report long exec as 25s.
    record = await _wait_command_terminal(request, str(record.id), wait_s)
    return {**command_out(record), "deadline_ms": int(record.deadline_ms or budget_ms(command_type))}


async def _validate_update_target(
    request: Request, session: AsyncSession, body: dict[str, Any], *, kind: str = "agent"
) -> None:
    """F5: a manual update must reference a real, hash-matched, updatable package."""

    from ..core.config import MIN_SELF_UPDATE_VERSION, parse_version
    from .updates import PackageService

    version = str(body.get("version") or "")
    sha256 = str(body.get("sha256") or "").strip().lower()
    if not version:
        raise AppError.bad_request("update 命令缺少 version")
    try:
        parse_version(version)
    except ValueError as exc:
        raise AppError.bad_request("version 格式错误") from exc
    if parse_version(version) < parse_version(MIN_SELF_UPDATE_VERSION):
        raise AppError.bad_request(f"目标版本低于最低可自更新版本 {MIN_SELF_UPDATE_VERSION}")
    package = next(
        (item for item in await PackageService(get_settings(request)).list(session, kind) if item.version == version),
        None,
    )
    if package is None:
        label = "Go 受控端包" if kind == GO_AGENT_KIND else "安装包"
        raise AppError.bad_request(f"没有 {version} 版本的{label}，请先在「更新」页上传")
    if not package.sha256 or sha256 != str(package.sha256).lower():
        raise AppError.bad_request("sha256 与该安装包不一致")


@router.get("/{uid}/commands")
async def list_commands(
    uid: str,
    request: Request,
    limit: int = Query(default=50, ge=1, le=200),
    offset: int = Query(default=0, ge=0),
    session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    device = await load_device(session, uid)
    device_ids = sorted(await _command_device_ids(session, device))
    if len(device_ids) == 1:
        commands = await get_journal(request).list(device.id, limit=limit, offset=offset)
    else:
        # 同机双实现的命令历史统一展示在主机名下（按时间倒序后分页）。
        window = int(offset) + int(limit)
        merged = []
        for device_id in device_ids:
            merged.extend(await get_journal(request).list(device_id, limit=window, offset=0))
        merged.sort(key=lambda item: (item.created_at_ms, item.id), reverse=True)
        commands = merged[int(offset) : int(offset) + int(limit)]
    return stamp({"commands": [command_out(command) for command in commands]})


@router.get("/{uid}/commands/{command_id}")
async def get_command(
    uid: str,
    command_id: str,
    request: Request,
    wait_s: float = Query(default=0.0, ge=0.0, le=MAX_COMMAND_WAIT_S),
    session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    device = await load_device(session, uid)
    command = await get_journal(request).get(command_id)
    if command is None or command.device_id is None:
        raise AppError.gone("命令不存在")
    allowed = await _command_device_ids(session, device)
    if int(command.device_id) not in allowed:
        raise AppError.gone("命令不存在")
    command = await _wait_command_terminal(request, command_id, wait_s)
    return command_out(command)


__all__ = [
    "ALLOWED_COMMAND_TYPES",
    "CONFIRM_REQUIRED",
    "create_command",
    "device_payload",
    "device_state_for",
    "latest_frame_ids",
    "load_device",
    "resolve_command_target",
    "resolve_feature_target",
    "router",
    "uninstall_pending",
    "validate_command_payload",
]