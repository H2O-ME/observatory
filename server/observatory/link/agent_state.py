"""Persist agent reports into the ``devices`` row — one write path (C1).

Both protocol families must land the same facts in the same place:

* ``agent_version`` / ``boot_id`` / ``protocol`` / ``last_seen_ms`` are updated
  here, never in console DTOs or presence;
* a changed ``boot_id`` means the agent restarted, which is logged explicitly so
  the console can tell an old row from a live process;
* callers that already hold an ORM session use :func:`apply_agent_report`; the
  v3 link injects :func:`make_agent_report_reporter` so carriers stay thin.

Legacy 0.2.x heartbeat/hello should call the same :func:`apply_agent_report`
inside their existing transaction instead of hand-writing the fields.
"""

from __future__ import annotations

import logging
from collections.abc import Awaitable, Callable
from typing import Any

from ..core.capture_health import clean_capture_extra
from ..core.clock import now_ms
from ..core.log import log_event
from ..core.models import Device

log = logging.getLogger(__name__)

AgentReport = dict[str, Any]
#: ``(device_id, report_body, protocol) -> None`` — injected into AgentSession.
DeviceReporter = Callable[[int, AgentReport, int], Awaitable[None]]

_AGENT_VERSION_LEN = 32
_BOOT_ID_LEN = 64
#: F57: 距上次落库不足该间隔且报告无实质变化时，跳过 last_seen 写事务。
_LAST_SEEN_WRITE_MIN_MS = 5_000


def _clean(value: Any, limit: int) -> str:
    return str(value if value is not None else "").strip()[:limit]


def apply_agent_report(
    device: Device,
    body: AgentReport,
    *,
    protocol: int | None = None,
    now: int | None = None,
) -> dict[str, Any]:
    """Apply one hello/heartbeat report to *device*, returning changed fields."""

    moment = now if now is not None else now_ms()
    changed: dict[str, Any] = {}

    def update(attr: str, value: Any) -> None:
        if getattr(device, attr) != value:
            setattr(device, attr, value)
            changed[attr] = value

    if "agent_version" in body:
        update("agent_version", _clean(body.get("agent_version"), _AGENT_VERSION_LEN))
    if "agent_impl" in body or "host_uid" in body:
        impl_raw = body.get("agent_impl", getattr(device, "agent_impl", "") or "")
        host_raw = body.get("host_uid", getattr(device, "host_uid", "") or "")
        impl = _clean(impl_raw, 16).lower()
        host_uid = _clean(host_raw, 64).upper() if impl == "go" else ""
        if "agent_impl" in body:
            update("agent_impl", impl)
        if "host_uid" in body:
            update("host_uid", host_uid)
    if "boot_id" in body:
        previous = getattr(device, "boot_id", "") or ""
        boot_id = _clean(body.get("boot_id"), _BOOT_ID_LEN)
        update("boot_id", boot_id)
        if previous and boot_id and previous != boot_id:
            log_event(
                log,
                logging.INFO,
                "agent.rebooted",
                device_id=device.id,
                uid=device.uid,
                old_boot_id=previous,
                new_boot_id=boot_id,
            )
    if protocol is not None:
        update("protocol", int(protocol))
    _merge_sysinfo_report(device, body)
    update("last_seen_ms", moment)
    return changed


def _merge_sysinfo_report(device: Device, body: AgentReport) -> None:
    """Merge ``sysinfo`` and ``state.capture`` from hello/heartbeat into the row.

    0.3.0 dropped this for v3 (only the legacy adapter merged), which froze the
    dashboard and made capture-degraded capabilities unreachable for v3 devices
    (F3). Both protocols now land the same facts here.
    """

    sysinfo = body.get("sysinfo")
    if isinstance(sysinfo, dict) and sysinfo:
        device.sysinfo = {**(device.sysinfo or {}), **sysinfo}
    state = body.get("state")
    route = state.get("route") if isinstance(state, dict) else None
    if isinstance(route, dict) and (route.get("main_edge") or route.get("upload_edge")):
        # 只登记本次真实上报的事实：重启后还没成功上传时不携带 upload_edge，
        # 绝不把上一次进程的旧上传徽标残留冒充当前链路。
        device.sysinfo = {
            **(device.sysinfo or {}),
            "route": {
                "main_edge": str(route.get("main_edge") or "")[:16],
                "main_transport": str(route.get("main_transport") or "")[:16],
                "main_doh": bool(route.get("main_doh")),
                "main_ech": bool(route.get("main_ech")),
                "upload_edge": str(route.get("upload_edge") or "")[:16],
                "upload_mode": str(route.get("upload_mode") or "")[:24],
                "upload_doh": bool(route.get("upload_doh")),
                "upload_ech": bool(route.get("upload_ech")),
                "updated_ms": now_ms(),
            },
        }
    capture = state.get("capture") if isinstance(state, dict) else None
    if isinstance(capture, dict):
        try:
            sessions = int(capture.get("sessions") or 0)
        except (TypeError, ValueError):
            sessions = 0
        workers_raw = capture.get("workers")
        workers = [str(item)[:120] for item in workers_raw[:32]] if isinstance(workers_raw, list) else []
        device.sysinfo = {
            **(device.sysinfo or {}),
            "capture": {
                "state": str(capture.get("state") or "")[:30],
                "reason": str(capture.get("reason") or "")[:200],
                "workers": workers,
                "sessions": sessions,
                "at_ms": now_ms(),
                **clean_capture_extra(capture),
            },
        }


async def record_agent_report(
    sessionmaker: Any,
    device_id: int,
    body: AgentReport,
    *,
    protocol: int | None = None,
    now: int | None = None,
) -> dict[str, Any]:
    """Load the device, apply the report and commit in its own transaction.

    W7（F57）：心跳每 5-300s 一次，唯一变化的往往只有 ``last_seen_ms``——
    距上次落库 <5s 时跳过这次纯 last_seen 写事务（presence 取
    ``max(db, session.last_seen)``，session 内存侧已由 touch() 更新，语义不变），
    SQLite 单写者的写锁让给帧上传/命令回执。
    """

    async with sessionmaker() as session:
        device = await session.get(Device, int(device_id))
        if device is None:
            log_event(log, logging.WARNING, "agent.report_unknown_device", device_id=device_id)
            return {}
        previous_seen = int(getattr(device, "last_seen_ms", 0) or 0)
        prev_route = (device.sysinfo or {}).get("route")
        prev_route_cmp = {k: v for k, v in (prev_route or {}).items() if k != "updated_ms"} if isinstance(prev_route, dict) else None
        changed = apply_agent_report(device, body, protocol=protocol, now=now)
        new_route = (device.sysinfo or {}).get("route")
        new_route_cmp = {k: v for k, v in (new_route or {}).items() if k != "updated_ms"} if isinstance(new_route, dict) else None
        route_changed = new_route_cmp != prev_route_cmp and new_route_cmp is not None
        if not changed:
            return {}
        if (
            set(changed) == {"last_seen_ms"}
            and not route_changed
            and now is None  # 只对真实心跳路径生效（测试显式传 now 时保持精确）
            and int(changed["last_seen_ms"]) - previous_seen < _LAST_SEEN_WRITE_MIN_MS
        ):
            await session.rollback()
            return {}
        uid = str(device.uid or "")
        host_uid = str(getattr(device, "host_uid", "") or "")
        await session.commit()
    if route_changed and uid:
        # 链路事实变化立即推给控制台事件 WS，浏览器无需等下一次轮询即可刷新徽标。
        from ..console import events as console_events  # noqa: PLC0415

        await console_events.emit(console_events.EVENT_DEVICE_UPDATED, device_uid=uid, data={"route": True})
        if host_uid and host_uid != uid:
            await console_events.emit(console_events.EVENT_DEVICE_UPDATED, device_uid=host_uid, data={"route": True})
    return changed


def make_agent_report_reporter(app: Any) -> DeviceReporter | None:
    """Build the injected reporter for v3 carriers; ``None`` without a database."""

    database = getattr(app.state, "db", None)
    if database is None:
        return None

    async def reporter(device_id: int, body: AgentReport, protocol: int) -> None:
        await record_agent_report(
            database.sessionmaker,
            device_id,
            body,
            protocol=protocol,
        )

    return reporter


__all__ = [
    "AgentReport",
    "DeviceReporter",
    "apply_agent_report",
    "make_agent_report_reporter",
    "record_agent_report",
]