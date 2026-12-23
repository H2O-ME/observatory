"""Uninstall confirmation: the only place a device is marked uninstalled (P2).

Why this module exists
----------------------
Before P2 the confirmation arrived as an ``uninstall_ack`` *uplink envelope* and
``main.py`` handled it inline. That works, but it cannot be used as a
synchronous, retryable confirmation, and the envelope path is the one the agent's
outbox would have to carry — while the purge helper is about to delete the
outbox file. ``POST /api/v1/agent/uninstall/ack`` therefore exists: the agent
sends it as a plain authenticated request and gets an answer, so "the server has
persisted the result" is a fact the agent can act on before deleting data.

The outbox envelope stays supported for 0.3.7 agents (legacy path), and both
paths land here so there is exactly one implementation of "confirm uninstall".

What a confirmation does
------------------------
1. settle the command to ``ok`` (only real evidence may do this; ``unconfirmed``
   is upgraded and logged),
2. stamp ``devices.uninstalled_at_ms``,
3. audit ``device.uninstall`` with the stage and the source,
4. drop the live session and revoke any control grant.

Deleting the device *record* is **not** done here (P3): the row must survive
long enough for the operator to see what happened, and command history has to be
preserved before that delete becomes safe.
"""

from __future__ import annotations

import logging
from typing import Any

from fastapi import APIRouter, Body, Depends, Request
from sqlalchemy.ext.asyncio import AsyncSession

from ..core.clock import now_ms
from ..core.crypto import DEVICE_TOKEN_HEADER
from ..core.db import get_session
from ..core.errors import AppError, ErrorCode
from ..core.log import log_event
from ..core.models import Device
from . import audit
from .deps import client_ip
from .dto import stamp

log = logging.getLogger(__name__)

router = APIRouter(prefix="/agent", tags=["agent-uninstall"])


async def confirm_uninstall(
    app: Any,
    session: AsyncSession,
    device: Device,
    *,
    command_id: str | None = None,
    source: str,
    stage: str = "confirmed",
    helper_pid: int | None = None,
    ip: str = "",
    credential_current: bool = True,
) -> dict[str, Any]:
    """Settle the uninstall command and record the lifecycle fact.

    ``command_id`` is the exact command (new agents). Legacy agents cannot supply
    one, so the single outstanding uninstall is used — and if there is more than
    one, nothing is settled (the ambiguity is audited instead of guessed).

    两条入口（v3 链路信封、``POST /agent/uninstall/ack``）都走这里，所以设备绑定
    只写一遍：任何被接受的确认都必须属于 ``device`` 自己（S1）。不属于时返回
    ``refused=True`` 且**不改任何行**——调用方据此拒绝请求。
    """

    journal = getattr(app.state, "journal", None)
    resolved_id = command_id
    ambiguous = False
    settled = False
    refused = False
    outcome: Any = None

    if journal is not None and not credential_current:
        # 旧令牌仅在轮转宽限期内可认证；重装/轮转后旧令牌的 ACK 不能结算任何
        # 命令（尤其不能用无 command_id 的 legacy 路径命中新卸载任务）。
        log_event(
            log,
            logging.WARNING,
            "uninstall.ack_stale_credential",
            device_id=int(device.id),
            uid=str(device.uid or ""),
            command_id=resolved_id or "",
            source=source,
            ip=ip,
        )
    elif journal is not None:
        if resolved_id:
            # S1：结算绑定认证设备。command_id 来自设备自报的载荷，只有 commands
            # 行的 device_id 同时等于这台设备时才算数；``refused`` 说明该命令属于
            # 别的设备（或已失去归属），那不是本机的卸载证据。
            outcome = await journal.settle_ack(
                resolved_id, device_id=int(device.id), result={"acked": True, "source": source}
            )
            settled = outcome.changed
            refused = outcome.refused
        else:
            open_command = await journal.open_uninstall(int(device.id))
            if open_command is not None:
                outcome = await journal.settle_ack(
                    open_command.id, device_id=int(device.id), result={"acked": True, "source": source}
                )
                settled = outcome.changed
                refused = outcome.refused
                resolved_id = open_command.id
            else:
                ambiguous = True

    if refused:
        # 一行都不改：不标 uninstalled、不删记录、不撤授权。JSON 日志之外还要一条
        # 审计（journal 已写 command.foreign_result），HTTP 入口据此回 403。
        log_event(
            log,
            logging.WARNING,
            "uninstall.ack_foreign_command",
            device_id=int(device.id),
            device_uid=str(device.uid or ""),
            command_id=resolved_id or "",
            source=source,
            ip=ip,
        )
        return {
            "command_id": resolved_id or "",
            "settled": False,
            "uninstalled": False,
            "ambiguous": False,
            "refused": True,
            "record_removed": False,
            "purge_pending": False,
        }

    if not settled and not ambiguous and resolved_id:
        # The row exists but was already terminal in a way settle_ack refuses
        # (e.g. cancelled). Record what we saw instead of pretending success.
        log_event(
            log,
            logging.WARNING,
            "uninstall.ack_not_settled",
            device_id=int(device.id),
            command_id=resolved_id,
        )

    previous_uninstalled = device.uninstalled_at_ms
    already_uninstalled = bool(previous_uninstalled)
    record = getattr(outcome, "record", None)
    record_status = str(getattr(record, "status", "") or "")
    record_kind = str(getattr(record, "kind", "") or "")
    # 只有真实卸载证据才推进设备生命周期：
    # - settled：本次把 open 命令结算成 ok；
    # - already_uninstalled：已确认过的幂等重试（如响应丢失后重发）；
    # - 认证设备显式确认（无 command_id 且服务端没有可结算的卸载命令）：设备本身
    #   就是卸载完成的证据（旧 helper / 手工卸载场景）；
    # - 崩溃恢复：命令此前已由 ACK 结算为 ok，且本次用**当前**令牌认证。
    # 关键：重装会把 uninstalled_at_ms 清空、旧令牌进入轮转宽限期；旧 ACK 重放
    # 或 uninstall_failed 之后迟到的 ACK（命令为 error）绝不能再次把活跃设备
    # 标成已卸载并踢下线。崩溃恢复分支还必须确认记录本身是一条卸载命令。
    direct_ack = outcome is None and not resolved_id
    apply_lifecycle = settled or already_uninstalled or (
        not refused
        and credential_current
        and (
            direct_ack
            or (record_kind == "uninstall" and record_status == "ok")
        )
    )
    if not apply_lifecycle:
        log_event(
            log,
            logging.WARNING,
            "uninstall.ack_ignored",
            device_id=int(device.id),
            uid=str(device.uid or ""),
            command_id=resolved_id or "",
            command_status=record_status,
            credential_current=bool(credential_current),
            source=source,
            ip=ip,
        )
        return {
            "command_id": resolved_id or "",
            "settled": False,
            "uninstalled": False,
            "ambiguous": ambiguous,
            "refused": False,
            "record_removed": False,
            "purge_pending": bool(device.purge_pending_at_ms),
        }

    if not previous_uninstalled:
        device.uninstalled_at_ms = now_ms()
        await session.commit()

    detail: dict[str, Any] = {
        "stage": stage,
        "source": source,
        "command_id": resolved_id or "",
        "protocol": 3,
    }
    if helper_pid:
        detail["helper_pid"] = int(helper_pid)
    if previous_uninstalled:
        detail["already_uninstalled_at_ms"] = int(previous_uninstalled)
    if ambiguous:
        detail["ambiguous"] = "no open uninstall command for this device"
    await audit.record(
        session,
        action=audit.ACTION_DEVICE_UNINSTALL,
        device=device,
        device_uid=str(device.uid or ""),
        ip=ip,
        detail=detail,
    )

    links = getattr(app.state, "links", None)
    if links is not None:
        try:
            await links.unregister(int(device.id))
        except Exception as exc:  # noqa: BLE001 - confirmation must not fail on teardown
            log_event(log, logging.WARNING, "uninstall.unregister_failed", device_id=int(device.id), error=str(exc))

    from .control import revoke_device_grants

    try:
        await revoke_device_grants(app, int(device.id), reason="device uninstalled")
    except Exception as exc:  # noqa: BLE001 - grants are a separate concern
        log_event(log, logging.WARNING, "uninstall.revoke_failed", device_id=int(device.id), error=str(exc))

    # P3: a *confirmed* uninstall removes the activity record, so the console list
    # matches reality and a later reinstall registers cleanly. Command history and
    # the audit above survive (v8: commands.device_id is SET NULL, not CASCADE).
    # Only a settled ACK reaches here — a timeout never deletes anything.
    #
    # The purge is *marked*, not executed inline: an agent whose response was lost
    # retries this endpoint, and deleting the row here would make that retry a 401
    # (the credential is gone with the row) — i.e. idempotency would be broken by
    # our own success. Marking it lets housekeeping remove the record one tick
    # later, which is prompt enough (the device already shows as uninstalled) and
    # keeps "retry the ACK" answerable while the row still exists.
    marked = False
    if settled and _auto_purge_enabled(app) and not device.purge_pending_at_ms:
        # S5: 盖章时连"意图"一起写（v10），重试通道才知道这是一次卸载后的自动
        # 清理、远端归档仍然要删；只写时间戳会让重试只能猜。
        from .device_purge import PURGE_REASON_AFTER_UNINSTALL

        device.purge_pending_at_ms = now_ms()
        device.purge_reason = PURGE_REASON_AFTER_UNINSTALL
        device.purge_remote = 1
        await session.commit()
        marked = True
        log_event(
            log,
            logging.INFO,
            "uninstall.purge_marked",
            device_id=int(device.id),
            uid=str(device.uid or ""),
        )

    log_event(
        log,
        logging.INFO,
        "uninstall.confirmed",
        device_id=int(device.id),
        uid=str(device.uid or ""),
        command_id=resolved_id or "",
        settled=settled,
        source=source,
        purge_marked=marked,
    )
    return {
        "command_id": resolved_id or "",
        "settled": settled,
        "uninstalled": bool(device.uninstalled_at_ms),
        "ambiguous": ambiguous,
        "refused": False,
        # The record is removed by the cleanup pass, not by this call.
        "record_removed": False,
        "purge_pending": marked or bool(device.purge_pending_at_ms),
    }


def _auto_purge_enabled(app: Any) -> bool:
    """Kill switch for the automatic record removal (default on, P3)."""

    return bool(getattr(app.state.settings, "uninstall_auto_purge_device", True))


@router.post("/uninstall/ack")
async def uninstall_ack(
    request: Request,
    payload: dict[str, Any] = Body(default_factory=dict),
    session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    """Synchronous, idempotent uninstall confirmation (new agents).

    Idempotent on purpose: the agent retries this request when the network drops,
    and a repeat must not create a second fact or fail. The device token is the
    credential (never the UID), so only the device itself can confirm its own
    uninstall.
    """

    token = request.headers.get(DEVICE_TOKEN_HEADER, "").strip()
    if not token:
        raise AppError.auth("缺少设备令牌")
    from ..core import device_auth

    # allow_uninstalled: this endpoint must stay idempotent *after* it marked the
    # device uninstalled, otherwise its own retry (response lost) would answer 410
    # and the agent would treat a successful purge as a terminal dead link.
    device = await device_auth.load_device(
        session, token, settings=request.app.state.settings, allow_uninstalled=True
    )
    if device is None:
        raise AppError.auth("设备令牌无效")
    command_id = str(payload.get("command_id") or "").strip() or None
    stage = str(payload.get("stage") or "confirmed")[:32]
    raw_pid = payload.get("helper_pid")
    helper_pid = int(raw_pid) if isinstance(raw_pid, int) and raw_pid > 0 else None
    matched_credential = await device_auth.match_credential(
        session, device, token, settings=request.app.state.settings
    )

    result = await confirm_uninstall(
        request.app,
        session,
        device,
        command_id=command_id,
        source="ack_endpoint",
        stage=stage,
        helper_pid=helper_pid,
        ip=client_ip(request),
        credential_current=matched_credential == device_auth.MATCH_CURRENT,
    )
    if result.get("refused"):
        # 认证通过但命令不属于本机：这是跨设备伪造（S1），必须明确拒绝且零副作用。
        raise AppError(
            ErrorCode.AUTH,
            "命令不属于此设备（uninstall.command_foreign）",
            http_status=403,
        )
    return stamp(result)


def install_router() -> APIRouter:
    return router


__all__ = ["confirm_uninstall", "router"]
