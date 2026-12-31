"""Console settings: the only HTTP surface that writes ``settings`` rows.

Outbound configuration is always ``device_safe_config(effective)`` (A4).  The
server-internal effective view (which may contain ``SECRET_KEYS``) never leaves
this module except through that filter.
"""

from __future__ import annotations

import logging
from typing import Any

from fastapi import APIRouter, Depends, Request
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from ..core.config import resolve_version
from ..core.settings_spec import SettingsError, describe, public_view
from ..core.db import get_session
from ..core.errors import AppError
from ..core.models import Device
from . import audit
from .deps import client_ip, get_links, get_settings, require_admin, store
from .dto import device_safe_config, stamp
from .envelope import ConsoleRoute
from .go_runtime import runtime_agent_config

log = logging.getLogger(__name__)

router = APIRouter(tags=["settings"], dependencies=[Depends(require_admin)], route_class=ConsoleRoute)

#: A config push is small and local; it does not need a command-type budget.
CONFIG_PUSH_DEADLINE_MS = 5_000


async def push_config(
    session: AsyncSession,
    *,
    links: Any,
    device: Device | None = None,
) -> int:
    """Push the device-safe effective config to one or all connected agents.

    Returns the number of sessions the push was attempted on.  A broken carrier
    only produces a warning: the next heartbeat/welcome carries the same config
    anyway, and failing the settings write because one device is half-connected
    would be worse.
    """

    targets = []
    if device is not None:
        targets.append((device.id, device))
    else:
        rows = (await session.execute(select(Device))).scalars().all()
        targets = [(row.id, row) for row in rows]

    settings_values = store()
    sent = 0
    for device_id, row in targets:
        agent_session = links.get(device_id)
        if agent_session is None:
            continue
        effective = await settings_values.effective(session, row.settings or {})
        safe = await runtime_agent_config(session, row, effective)
        try:
            await agent_session.send(
                "config",
                {"config": safe},
                deadline_ms=CONFIG_PUSH_DEADLINE_MS,
            )
            # P1（2026-10 业务审查）：同步会话快照。WS 长连会话的
            # agent_config 原本永不刷新（HTTP 载体也只在 stale>80s 时刷新），
            # 导致"关闭自动更新"后 update_offer 仍按旧快照继续下发——设置对
            # 长连设备失效。推送成功即更新快照，offer 门控(session.py:519)
            # 立即读到新值。
            agent_session.agent_config = dict(safe)
            sent += 1
        except Exception as exc:  # noqa: BLE001 - carrier failure must not fail the write
            log.warning("config push failed device=%s: %s", row.uid, exc)
    return sent


@router.get("/settings")
async def get_settings_payload(
    request: Request,
    session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    settings = get_settings(request)
    values = await store().load(session)
    return stamp(
        {
            "values": public_view(values),
            "specs": describe(),
            "server_version": resolve_version(),
            "console_host": settings.console_hosts[0] if settings.console_hosts else "",
            "base_urls": list(settings.base_urls),
        }
    )


@router.patch("/settings")
async def patch_settings(
    payload: dict[str, Any],
    request: Request,
    session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    raw = payload.get("values")
    if not isinstance(raw, dict) or not raw:
        raise AppError.bad_request("values 必须是非空对象")
    before_values = await store().load(session)
    try:
        changed = await store().patch(session, raw)
    except SettingsError as exc:
        raise AppError.bad_request(str(exc)) from exc

    if "dss_relay_mode" in changed:
        from .dss import apply_link_mode  # noqa: PLC0415

        apply_link_mode(str(changed["dss_relay_mode"]))

    if {"control_enabled", "go_features"} & set(changed):
        # 全局设置修改实时控制开关/归属：与设备级 PATCH 同一语义，立即撤销
        # 受影响的活跃控制授权（按主机族去重）。
        from .. import presence  # noqa: PLC0415
        from ..core.settings_spec import go_features  # noqa: PLC0415
        from .control import revoke_device_grants  # noqa: PLC0415
        from .devices import host_family_ids  # noqa: PLC0415

        rows = list((await session.execute(select(Device))).scalars().all())
        revoked: set[int] = set()
        for device in rows:
            if device.uninstalled_at_ms:
                continue
            before_eff = store().merge_overrides(before_values, device.settings or {})
            after_eff = await store().effective(session, device.settings or {})
            owner_flipped = not presence.is_go_agent(device) and (
                ("control" in go_features(before_eff.get("go_features", "")))
                != ("control" in go_features(after_eff.get("go_features", "")))
            )
            disabled = bool(before_eff.get("control_enabled", True)) and not bool(
                after_eff.get("control_enabled", True)
            )
            if not (owner_flipped or disabled):
                continue
            reason = "control ownership changed" if owner_flipped else "control disabled"
            for lock_id in sorted(await host_family_ids(session, device)):
                if lock_id in revoked:
                    continue
                revoked.add(lock_id)
                await revoke_device_grants(request.app, lock_id, reason=reason)

    await audit.record(
        session,
        action=audit.ACTION_SETTINGS_UPDATE,
        ip=client_ip(request),
        detail={"keys": sorted(changed.keys())},
    )
    values = await store().load(session)
    sent = await push_config(session, links=get_links(request))
    log.info("settings updated keys=%s pushed=%d", sorted(changed), sent)
    return stamp(
        {
            "values": public_view(values),
            "specs": describe(),
            "server_version": resolve_version(),
            "pushed_to": sent,
        }
    )


@router.get("/settings/effective/{uid}")
async def get_effective_settings(
    uid: str,
    session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    """Server-internal effective view is not exposed; this is the safe view."""

    device = (await session.execute(select(Device).where(Device.uid == uid))).scalars().first()
    if device is None:
        raise AppError.gone("设备不存在")
    effective = await store().effective(session, device.settings or {})
    return stamp({"uid": uid, "settings": device_safe_config(effective)})


__all__ = ["CONFIG_PUSH_DEADLINE_MS", "push_config", "router"]