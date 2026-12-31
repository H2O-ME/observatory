"""Application assembly (spec §4.1). Deliberately thin: lifespan, middleware,
router mounting, health/version and the SPA fallback. Feature logic lives in
``link``, ``presence``, ``console`` and ``media``.
"""

from __future__ import annotations

import asyncio
import contextlib
import logging
import os
import time
from collections.abc import AsyncIterator
from pathlib import Path
from typing import Any

from fastapi import FastAPI
from fastapi.responses import FileResponse, JSONResponse
from starlette.staticfiles import StaticFiles

import sqlalchemy

from . import presence
from .adapters.hostsplit import HostSplit
from .core import clock, errors
from .core.config import PRODUCT, Settings, get_settings, parse_version, resolve_version
from .core.crypto import RateLimiter
from .core.db import Database
from .core.log import configure_logging, log_event
from .core.models import Package
from .core.settings_spec import SPECS
from .link.carrier_http import router as link_http_router
from .link.carrier_ws import router as link_ws_router
from .link.journal import CommandJournal
from .link.registry import DatabaseDeviceDirectory, registry

log = logging.getLogger(__name__)

#: 强引用在途的后台 fire-and-forget 任务（见 frame-event 推送处注释）。
_BACKGROUND_TASKS: set[asyncio.Task] = set()

#: Media has no HTTP router (its API lives in console); it is wired via
#: ``media.configure/start/stop`` below. Retention is expensive (unlink per frame),
#: so it runs on its own low-frequency schedule, not on every housekeeping tick.
MEDIA_RETENTION_KEY = "media_retention_interval_s"

#: WebUI resolution: the data volume wins, then the copy baked into the image
#: (``/srv/webui-dist`` in the Dockerfile), then — only for local development —
#: the repository build output. ``OBS_WEBUI_DIR`` is the explicit override.
BUNDLED_WEBUI = Path(__file__).resolve().parent.parent / "webui-dist"
REPO_WEBUI_DIST = Path(__file__).resolve().parents[2] / "webui" / "dist"
WEBUI_DEV_ENVS = frozenset({"dev", "development", "local"})


def _bundled_webui() -> Path | None:
    """The frontend baked into the image (or the repo build during development)."""

    if (BUNDLED_WEBUI / "index.html").is_file():
        return BUNDLED_WEBUI
    env = os.environ.get("OBS_ENV", "").strip().lower()
    if env in WEBUI_DEV_ENVS and (REPO_WEBUI_DIST / "index.html").is_file():
        return REPO_WEBUI_DIST
    return None


def _resolve_webui_dir(settings: Settings) -> tuple[Path, str]:
    """Return ``(directory, source)`` for the console assets (startup log uses it).

    镜像内置前端永远优先；数据卷副本仅作显式覆盖（OBS_WEBUI_DIR）之外的开发
    兜底。前后端一体镜像下不再存在"旧 SPA 配新 API"的可能。
    """

    override = os.environ.get("OBS_WEBUI_DIR", "").strip()
    if override:
        return Path(override).expanduser(), "OBS_WEBUI_DIR"
    # 前后端一体镜像（0.3.7 末重构）：镜像内的前端与本次 API 绑定同源，
    # 永远优先——数据卷副本不再参与生产路径（/data/webui/.version 机制废除）。
    bundled = _bundled_webui()
    if bundled is not None:
        return bundled, "bundled"
    configured = Path(settings.webui_dir)
    if (configured / "index.html").is_file():
        return configured, "data"
    return configured, "missing"



def _load_media() -> Any | None:
    try:
        from . import media
    except ImportError as exc:
        log.warning("media package unavailable (%s): frame ingestion/retention disabled", exc)
        return None
    return media


async def _start_media(app: FastAPI, database: Database) -> None:
    media = _load_media()
    app.state.media = media
    if media is None:
        return
    try:
        media.configure(static=app.state.settings, session_scope=database.session)
        media.ensure_dirs(media.resolve(app.state.settings))
        await media.start()
        log.info("media layer started (archive worker running)")
    except Exception as exc:  # noqa: BLE001 - media must not prevent the API from serving
        log.exception("media layer failed to start (%s); continuing without frame storage", exc)
        app.state.media = None


async def _stop_media(app: FastAPI) -> None:
    media = getattr(app.state, "media", None)
    if media is None:
        return
    try:
        await media.stop()
    except Exception as exc:  # noqa: BLE001 - shutdown continues for the other layers
        log.exception("media layer failed to stop cleanly (%s)", exc)


async def _media_retention_interval_s(app: FastAPI) -> int:
    """Effective retention cadence from runtime settings, clamped by its Spec."""

    spec = SPECS[MEDIA_RETENTION_KEY]
    value: Any = spec.default
    provider = getattr(app.state, "runtime_settings_provider", None)
    database = getattr(app.state, "db", None)
    if provider is not None and database is not None:
        try:
            async with database.sessionmaker() as session:
                runtime = await provider(session)
            value = runtime.get(MEDIA_RETENTION_KEY, value)
        except Exception as exc:  # noqa: BLE001 - fall back to the default cadence
            log_event(log, logging.WARNING, "housekeeping.runtime_settings_failed", error=str(exc))
    try:
        interval = int(value)
    except (TypeError, ValueError):
        interval = int(spec.default)
    minimum = int(spec.minimum if spec.minimum is not None else interval)
    maximum = int(spec.maximum if spec.maximum is not None else interval)
    return max(minimum, min(interval, maximum))


async def _run_media_retention(app: FastAPI) -> None:
    """One retention pass in a background task; logs stats + wall time."""

    media = getattr(app.state, "media", None)
    database = getattr(app.state, "db", None)
    if media is None or database is None:
        return
    started = time.monotonic()
    try:
        async with database.sessionmaker() as session:
            stats = await media.run_retention(session) or {}
        duration_ms = int((time.monotonic() - started) * 1000)
        removed = sum(
            int(stats.get(key, 0) or 0)
            for key in ("frames", "dangling", "quota_reclaimed", "archives", "audit", "commands")
        )
        log_event(
            log,
            logging.INFO,
            "housekeeping.media_retention",
            frames=int(stats.get("frames", 0) or 0),
            frames_bytes=int(stats.get("frames_bytes", 0) or 0),
            removed=removed,
            orphans=int(stats.get("orphans", 0) or 0),
            duration_ms=duration_ms,
            dangling=int(stats.get("dangling", 0) or 0),
            quota_reclaimed=int(stats.get("quota_reclaimed", 0) or 0),
            audit=int(stats.get("audit", 0) or 0),
            commands=int(stats.get("commands", 0) or 0),
            archives=int(stats.get("archives", 0) or 0),
            archive_enqueued=int(stats.get("archive_enqueued", 0) or 0),
        )
    except asyncio.CancelledError:
        raise
    except Exception as exc:  # noqa: BLE001 - maintenance must never kill the loop
        duration_ms = int((time.monotonic() - started) * 1000)
        log_event(
            log,
            logging.ERROR,
            "housekeeping.media_retention_failed",
            duration_ms=duration_ms,
            error=str(exc),
        )
    finally:
        app.state.retention_task = None


async def _retry_pending_purges(app: FastAPI) -> int:
    """P3: retry device cleansups flagged ``purge_pending_at_ms``.

    A failed media cleanup keeps the device row (so nothing is claimed that did not
    happen); this pass finishes the job once the media layer recovers.
    """

    database = getattr(app.state, "db", None)
    if database is None:
        return 0
    try:
        from .console.device_purge import retry_pending_purges
    except ImportError:  # pragma: no cover - console always present in the assembly
        return 0
    async with database.sessionmaker() as session:
        return await retry_pending_purges(app, session)


async def _expire_file_transfers(app: FastAPI) -> int:
    """Housekeeping: drop file transfers past their fixed 24 h retention."""

    database = getattr(app.state, "db", None)
    if database is None:
        return 0
    try:
        from .console.transfers import expire_transfers
    except ImportError:  # pragma: no cover - console always present in the assembly
        return 0
    return await expire_transfers(app)


async def _housekeeping(app: FastAPI) -> None:
    interval = app.state.settings.housekeeping_interval_s
    app.state.retention_task = None
    app.state.last_retention_at = 0.0
    while True:
        await asyncio.sleep(interval)
        try:
            expired = await app.state.journal.expire_stale()
            if expired:
                log_event(log, logging.INFO, "housekeeping.commands_expired", count=expired)
            # 0.3.22：下行投递停滞看门狗——会话 outbox 里最老的未确认下行超过
            # downlink_stall_close_s 就断开该会话，逼设备重连、新会话
            # replay_pending 重投。僵尸 WS 会话（0.3.20 事故形态：TCP 靠
            # ping/pong 保活、应用层永不读）和设备消费停滞（0.3.21 后仍可能）
            # 的共同特征都是"在线但下行投不动"，在服务端可见的表现就是这里。
            stalled = await _close_stalled_downlinks(app)
            if stalled:
                log_event(log, logging.WARNING, "housekeeping.downlink_stall_closed", count=stalled)
            # P2: a `running` uninstall whose ACK never arrives becomes
            # `unconfirmed` — "we do not know", never "failed" and never "done".
            # The device record stays until an operator resolves it.
            unconfirmed = await app.state.journal.expire_uninstall_acks()
            if unconfirmed:
                log_event(log, logging.WARNING, "housekeeping.uninstall_unconfirmed", count=unconfirmed)
            # P3: retry device records whose media cleanup failed after a
            # confirmed uninstall (bounded per tick: single SQLite writer).
            retried = await _retry_pending_purges(app)
            if retried:
                log_event(log, logging.INFO, "housekeeping.purge_retried", count=retried)
            # v11: 服务端暂存取回文件固定保留 24h。独立 try/except：这一步失败
            # 不能连带跳过后面的媒体保留（清理步骤必须各管各的事务）。
            try:
                expired_transfers = await _expire_file_transfers(app)
                if expired_transfers:
                    log_event(
                        log,
                        logging.INFO,
                        "housekeeping.file_transfers_expired",
                        count=expired_transfers,
                    )
            except Exception as exc:  # noqa: BLE001 - one cleanup step must not stall the rest
                log_event(log, logging.WARNING, "housekeeping.file_transfers_failed", error=str(exc))
            media = getattr(app.state, "media", None)
            if media is not None:
                task = app.state.retention_task
                if task is not None and task.done():
                    app.state.retention_task = None
                    task = None
                # Only refresh the cadence while retention is idle: a long pass
                # holds the DB, and a settings read here must not wait behind it.
                if task is None:
                    app.state.media_retention_interval_s = await _media_retention_interval_s(app)
                retention_interval_s = app.state.media_retention_interval_s
                now = time.monotonic()
                if task is None and now - app.state.last_retention_at >= retention_interval_s:
                    app.state.last_retention_at = now
                    app.state.retention_task = asyncio.create_task(
                        _run_media_retention(app),
                        name="observatory-media-retention",
                    )
        except asyncio.CancelledError:
            raise
        except Exception as exc:  # noqa: BLE001 - maintenance must never kill the loop
            log_event(log, logging.ERROR, "housekeeping.failed", error=str(exc))


async def _close_stalled_downlinks(app: FastAPI) -> int:
    """断开下行投递停滞的会话，返回断开的会话数（0.3.22 看门狗）。

    判据：会话 outbox 里最老的未确认下行的服务端 ``ts_ms`` 距今超过
    ``downlink_stall_close_s``（默认 900s，高于 exec 最长 600s 预算 + 回执
    transit，避免把正在执行的长命令误断；0 = 关闭）。断开 = ``close(4000)``：
    设备下一轮 link 请求会建立新会话并 ``replay_pending`` 重投，僵尸会话被
    丢弃——这是 0.3.20 事故复盘里"服务端对 in-flight 命令烂掉无感知"的兜底。
    """

    threshold_ms = int(app.state.settings.downlink_stall_close_s) * 1000
    if threshold_ms <= 0:
        return 0
    now_ms = clock.now_ms()
    closed = 0
    for session in list(app.state.links.sessions()):
        outbox = getattr(session, "outbox", None)
        if outbox is None or getattr(outbox, "closed", False):
            continue
        oldest = outbox.oldest_pending_ts_ms()
        if oldest is None or now_ms - oldest < threshold_ms:
            continue
        log_event(
            log,
            logging.WARNING,
            "link.downlink_stall",
            device_id=getattr(session, "device_id", None),
            uid=getattr(session, "uid", None),
            stalled_ms=now_ms - oldest,
            pending=outbox.pending_count(),
            carrier=getattr(session, "carrier", None),
        )
        try:
            await session.close(code=4000, reason="downlink delivery stall")
        except Exception as exc:  # noqa: BLE001 - 关闭失败下轮再试
            log_event(log, logging.WARNING, "link.downlink_stall_close_failed", error=str(exc))
            continue
        closed += 1
    return closed


def _load_agent_config_provider() -> Any | None:
    """Console-backed provider for ``welcome.config`` (same function as its DTO).

    ``console/dto.device_safe_config`` delegates to ``core.settings_spec.agent_view``;
    link never imports console, so the finished dict is produced here and injected.
    """

    try:
        from .console.deps import store
        from .console.dto import device_safe_config
        from .console.go_runtime import runtime_agent_config
        from .core.models import Device
    except ImportError as exc:
        log.warning("console agent-config provider unavailable (%s); welcome.config uses safe defaults", exc)
        return None

    async def provider(
        session: Any, device_id: Any, device_settings: dict[str, Any]
    ) -> dict[str, Any]:
        effective = await store().effective(session, device_settings)
        if device_id is not None:
            device = await session.get(Device, int(device_id))
            if device is not None:
                return await runtime_agent_config(session, device, effective)
        return device_safe_config(effective)

    return provider


def _load_runtime_settings_provider() -> Any | None:
    """Console-backed reader for runtime settings scheduling (e.g. retention)."""

    try:
        from .console.deps import store
    except ImportError as exc:
        log.warning("console runtime-settings provider unavailable (%s); using spec defaults", exc)
        return None

    async def provider(session: Any) -> dict[str, Any]:
        return await store().load(session)

    return provider


def _make_update_offer_provider(app: FastAPI) -> Any | None:
    """v3 update loop (F1): turn ``agent_version`` into a package offer.

    Reads the package table per call (throttled to 1/min/device by the session)
    and keeps presence's ``update`` capability in step with CLI-registered
    packages, which cannot notify the running process themselves.
    """

    def provider(device_id: int, agent_version: str) -> Any:
        return _update_offer(app, int(device_id), str(agent_version or ""))

    return provider


#: update_failed 熔断时长（毫秒）：失败版本在冷却期内不再向该设备 offer。
#: 2026-11-03 事故：offer 无失败记忆，坏包被反复下发（每分钟 + 每次重连），
#: 设备在"更新失败 → 重启丢令牌 → 重注册 → 再收同一坏包"里打转。
UPDATE_FAILURE_COOLDOWN_MS = 6 * 60 * 60 * 1000


def _record_update_failure(app: FastAPI, device_id: int, version: str) -> None:
    """agent 上报 update_failed 后，把该版本拉黑一段时间（进程内，重启即清）。"""

    cooldowns = getattr(app.state, "update_failure_cooldowns", None)
    if cooldowns is None:
        return
    if version:
        cooldowns[int(device_id)] = (str(version)[:32], time.time() * 1000.0 + UPDATE_FAILURE_COOLDOWN_MS)
        log_event(
            log,
            logging.WARNING,
            "update.offer_cooldown",
            device_id=int(device_id),
            version=str(version)[:32],
        )


def _update_in_cooldown(app: FastAPI, device_id: int, version: str = "") -> bool:
    cooldowns = getattr(app.state, "update_failure_cooldowns", None)
    if not cooldowns:
        return False
    entry = cooldowns.get(int(device_id))
    if entry is None:
        return False
    failed_version, until_ms = entry
    if time.time() * 1000.0 >= until_ms:
        cooldowns.pop(int(device_id), None)
        return False
    if version and str(failed_version) != str(version)[:32]:
        # 冷却只针对失败的那个版本；上传修复版后应允许新版本继续推送。
        return False
    return True


async def _relay_offer(app: FastAPI, device_id: int) -> dict[str, Any] | None:
    """Build the ``relay_offer`` body for an in-school Go agent (None for others).

    Python agents are frozen for this feature and never receive ``relay_offer``
    (their envelope whitelist would log it as unknown). Non-designated Go devices
    get ``None`` so normal classroom agents stay completely untouched.
    """
    from .console.deps import store
    from .console.dss import _parse_accounts_config
    from .console.updates import RELAY_AGENT_KIND, PackageService
    from .core.models import Device
    from .core.settings_spec import rollout_uids

    if getattr(app.state, "db", None) is None:
        return None
    settings = app.state.settings
    try:
        async with app.state.db.sessionmaker() as session:
            device = await session.get(Device, int(device_id))
            if device is None or not presence.is_go_agent(device):
                return None
            if getattr(device, "uninstalled_at_ms", None):
                return None
            effective = await store().effective(session, device.settings or {})
            allowed = rollout_uids(effective.get("dss_relay_uids", ""))
            if str(device.uid or "").upper() not in allowed:
                return None
            svc = PackageService(settings)
            package = await svc.latest(session, RELAY_AGENT_KIND)
    except Exception:
        return None
    if package is None or not package.sha256:
        return {"enabled": False}
    if not _parse_accounts_config(settings):
        return {"enabled": False}
    from observatory.core.config import DEFAULT_CONSOLE_HOST  # noqa: PLC0415

    host = settings.console_hosts[0] if settings.console_hosts else DEFAULT_CONSOLE_HOST
    return {
        "enabled": True,
        "version": package.version,
        "url": svc.url_for(package),
        "sha256": package.sha256,
        "size_bytes": package.size_bytes,
        # DSS accounts and ffmpeg are NEVER sent or stored on the agent:
        # relay-agent pulls accounts live from cloud_url and only forwards raw RTP.
        "config": {
            "relay_url": f"wss://{host}/api/v1/dss-relay/ingest",
            "cloud_url": f"https://{host}/api/v1/dss-relay/config",
            "relay_token": str(settings.secret_key),
            "base_url": "https://172.16.3.2",
            "lanes": 4,
        },
    }


def _make_relay_offer_provider(app: FastAPI) -> Any:
    async def provider(device_id: int) -> dict[str, Any] | None:
        return await _relay_offer(app, int(device_id))

    return provider


async def _update_offer(app: FastAPI, device_id: int, agent_version: str) -> dict[str, Any] | None:
    from .console.updates import PackageService
    from .core.config import can_self_update, is_newer
    from .core.models import Device

    if not can_self_update(agent_version):
        return None
    database = getattr(app.state, "db", None)
    if database is None:
        return None
    go_agent = False
    async with database.sessionmaker() as session:
        device = await session.get(Device, device_id)
        if device is None:
            return None
        go_agent = presence.is_go_agent(device)
        offer = await PackageService(app.state.settings).update_offer(session, device)
    if offer and _update_in_cooldown(app, device_id, str(offer.get("version") or "")):
        return None
    if offer and is_newer(str(offer.get("version") or ""), agent_version or "0.0.0"):
        with contextlib.suppress(Exception):
            if go_agent:
                presence.set_latest_go_agent_version(str(offer.get("version") or ""))
            else:
                presence.set_latest_agent_version(str(offer.get("version") or ""))
    return offer


def _make_agent_event_sink(app: FastAPI) -> Any:
    """Route uplink events the link cannot persist itself (F2/F4)."""

    async def sink(kind: str, device_id: int, uid: str, body: dict[str, Any]) -> None:
        database = getattr(app.state, "db", None)
        if kind == "uninstall_ack":
            await _handle_uninstall_ack(app, int(device_id), uid, body)
        elif kind == "command_updated":
            from .console.events import EVENT_COMMAND_UPDATED, emit

            await emit(EVENT_COMMAND_UPDATED, device_uid=uid, data=body)
        elif kind == "agent_event":
            if database is None:
                return
            from .console import audit as console_audit

            name = str(body.get("event") or "agent_event")[:64]
            data = body.get("data") if isinstance(body.get("data"), dict) else {}
            if name == "update_failed":
                _record_update_failure(app, int(device_id), str(data.get("version") or ""))
            if name in _CONTROL_END_EVENTS:
                await _end_reported_control(app, int(device_id), name, data)
            async with database.sessionmaker() as session:
                await console_audit.record(
                    session,
                    action=f"agent.{name}"[:64],
                    actor="agent",
                    device_uid=uid,
                    detail=console_audit.redact(data) if hasattr(console_audit, "redact") else data,
                )

    return sink


#: 受控端自己上报"控制已结束"的事件；租约/退出原因 → 观看端可读的说明。
_CONTROL_END_EVENTS = frozenset({"control_ended", "control_failed"})
_CONTROL_END_LABELS = {
    "helper_exited": "受控端控制进程已退出",
    "lease_expired": "控制租约已到期",
}


async def _end_reported_control(app: FastAPI, device_id: int, name: str, data: dict[str, Any]) -> None:
    """The agent ended a control session itself: close the viewer now (0.3.33).

    A Go helper that exits (user logoff, crash) or an agent-side lease expiry
    used to leave the browser on a frozen picture until the grant TTL.
    """

    from .console.control import revoke_grant_session

    reason = str(data.get("reason") or "").strip()
    if name == "control_failed":
        label = reason or "受控端无法启动实时控制"
    else:
        label = _CONTROL_END_LABELS.get(reason, reason or "受控端已结束控制")
    await revoke_grant_session(app, device_id, str(data.get("session") or ""), reason=label[:60])


async def _handle_uninstall_ack(app: FastAPI, device_id: int, uid: str, body: dict[str, Any] | None = None) -> None:
    """Legacy uplink path: delegate to the one confirmation implementation (P2).

    0.3.7 agents report completion as an ``uninstall_ack`` envelope carried by the
    outbox. New agents POST to ``/api/v1/agent/uninstall/ack`` instead, because
    the purge helper is about to delete the outbox file. Both paths converge in
    ``console.uninstall_ack.confirm_uninstall`` so "confirm" means one thing.
    """

    from .console.uninstall_ack import confirm_uninstall
    from .core.models import Device

    database = getattr(app.state, "db", None)
    if database is None:
        return
    command_id = ""
    credential_current = True
    if isinstance(body, dict):
        command_id = str(body.get("command_id") or "")
        credential_current = bool(body.get("__credential_current", True))
    async with database.sessionmaker() as session:
        device = await session.get(Device, device_id)
        if device is None:
            log_event(log, logging.WARNING, "uninstall.ack_unknown_device", device_id=device_id)
            return
        await confirm_uninstall(
            app,
            session,
            device,
            command_id=command_id or None,
            source="legacy_uplink",
            stage="acked",
            credential_current=credential_current,
        )
    del uid


def _wire_frame_events(app: FastAPI) -> None:
    """Frame listener → console event hub (F4): make ``frame_added`` real."""

    media = getattr(app.state, "media", None)
    if media is None:
        return

    def on_frame(device: Any, frame: Any) -> None:
        async def push() -> None:
            try:
                from .console.events import EVENT_FRAME_ADDED, emit

                await emit(
                    EVENT_FRAME_ADDED,
                    device_uid=str(getattr(device, "uid", "") or ""),
                    data={
                        "frame_id": str(getattr(frame, "id", "") or ""),
                        "ts_ms": int(getattr(frame, "ts_ms", 0) or 0),
                    },
                )
            except Exception as exc:  # noqa: BLE001 - events are best-effort
                log.debug("frame event emit failed: %s", exc)

        try:
            loop = asyncio.get_running_loop()
        except RuntimeError:
            return
        # P1（2026-10 审查）：事件循环对运行中任务只持弱引用——裸 create_task
        # 的返回值被 GC 时未开始的 frame_added 推送会凭空消失。存入模块级
        # 集合，done 回调里移除（asyncio 文档的标准写法）。
        task = loop.create_task(push(), name="frame-event")
        _BACKGROUND_TASKS.add(task)
        task.add_done_callback(_BACKGROUND_TASKS.discard)

    try:
        # add_frame_listener lives on media.ingest (the package module does not
        # re-export it) — the 0.3.1 CI run surfaced this as a warning, which
        # silently disabled frame_added events.
        media.ingest.add_frame_listener(on_frame)
    except Exception as exc:  # noqa: BLE001 - event wiring must not break media start
        log.warning("frame event listener not registered (%s)", exc)


def _make_late_result_listener(app: FastAPI) -> Any:
    """F6: audit when a real result arrives after the console already saw timeout."""

    async def listener(record: Any, status: str, result: Any, error: Any) -> None:
        database = getattr(app.state, "db", None)
        if database is None:
            return
        from .console import audit as console_audit

        async with database.sessionmaker() as session:
            await console_audit.record(
                session,
                action="command.late_result",
                actor="agent",
                device_uid="",
                detail={
                    "command_id": str(getattr(record, "id", "") or ""),
                    "type": str(getattr(record, "kind", "") or ""),
                    "row_status": "timeout",
                    "late_status": status,
                    "error": str(error or "")[:200] or None,
                },
            )

    return listener


def _uptime_s(app: FastAPI) -> int:
    started = getattr(app.state, "started_at_ms", 0)
    return max(0, (clock.now_ms() - started) // 1000) if started else 0


async def _latest_agent_version(database: Database) -> str | None:
    """Newest uploaded agent package, feeding presence's `update` capability (A13)."""

    async with database.sessionmaker() as session:
        rows = (
            await session.execute(sqlalchemy.select(Package.version).where(Package.kind == "agent"))
        ).scalars().all()
    versions = [str(value) for value in rows if value]
    return max(versions, key=parse_version) if versions else None


async def _latest_go_agent_version(database: Database) -> str | None:
    """Newest uploaded Go companion package, feeding its update capability."""

    from .console.updates import GO_AGENT_KIND, latest_version

    async with database.sessionmaker() as session:
        return await latest_version(session, GO_AGENT_KIND)


def _ensure_production_credentials(settings: Settings) -> None:
    """F14: refuse to boot with the documented default credentials (fail-closed).

    Only a non-dev environment is rejected: ``OBS_ENV=dev`` keeps the README
    quick-start working, everything else must set real values in ``server/.env``.
    """

    env = os.environ.get("OBS_ENV", "").strip().lower()
    if env in WEBUI_DEV_ENVS:
        return
    defaults = []
    secret_key = str(getattr(settings, "secret_key", "") or "")
    admin_password = str(getattr(settings, "admin_password", "") or "")
    if not secret_key.strip() or secret_key == "change-me-in-production":
        defaults.append("OBS_SECRET_KEY")
    if not admin_password.strip() or admin_password == "change-me-in-production":
        defaults.append("OBS_ADMIN_PASSWORD")
    if defaults:
        raise RuntimeError(
            "拒绝启动：以下凭据为空或仍是文档默认值 "
            f"{', '.join(defaults)}。请在 server/.env 设置随机密钥后重启"
            "（开发环境可设 OBS_ENV=dev 跳过此检查）。"
        )


async def lifespan(app: FastAPI) -> AsyncIterator[None]:
    settings: Settings = app.state.settings
    _ensure_production_credentials(settings)
    database = Database(settings)
    report = await database.migrate()
    app.state.db = database
    app.state.journal = CommandJournal(
        database.sessionmaker,
        settings=settings,
        clock=clock.SYSTEM_CLOCK,
        late_result_listener=_make_late_result_listener(app),
    )
    app.state.links = registry
    app.state.clock = clock.SYSTEM_CLOCK
    app.state.device_directory = DatabaseDeviceDirectory(database.sessionmaker, settings)
    app.state.started_at_ms = clock.now_ms()
    app.state.agent_config_provider = _load_agent_config_provider()
    app.state.runtime_settings_provider = _load_runtime_settings_provider()
    app.state.update_offer_provider = _make_update_offer_provider(app)
    app.state.relay_offer_provider = _make_relay_offer_provider(app)
    app.state.agent_event_sink = _make_agent_event_sink(app)
    app.state.update_failure_cooldowns = {}
    async with database.sessionmaker() as session:
        from .console.auth import load_credential_version

        app.state.credential_version = await load_credential_version(session)
    app.state.retention_task = None
    # v11: server-side file retrieval. The tasks themselves live in memory, so a
    # restart must first fail whatever was mid-flight (their .part is unusable).
    app.state.file_transfer_tasks = {}
    try:
        from .console.transfers import recover_interrupted_transfers

        interrupted = await recover_interrupted_transfers(app)
        if interrupted:
            log_event(
                log,
                logging.WARNING,
                "file_transfers.interrupted",
                count=interrupted,
            )
    except Exception as exc:  # noqa: BLE001 - recovery must not block startup
        log.warning("could not recover interrupted file transfers (%s)", exc)
    app.state.media_retention_interval_s = int(SPECS[MEDIA_RETENTION_KEY].default)
    directory_name = type(app.state.device_directory).__name__
    latest_agent_version = None
    latest_go_agent_version = None
    try:
        latest_agent_version = await _latest_agent_version(database)
        latest_go_agent_version = await _latest_go_agent_version(database)
    except Exception as exc:  # noqa: BLE001 - a package read failure must not block serving
        log.warning("could not read latest agent package (%s); update capability disabled", exc)
    presence.configure(
        settings,
        registry,
        latest_agent_version=latest_agent_version,
        latest_go_agent_version=latest_go_agent_version,
        clock=clock.SYSTEM_CLOCK,
    )
    log_event(
        log,
        logging.INFO,
        "device_directory.ready",
        directory=directory_name,
        agent_config_provider="console" if app.state.agent_config_provider else "defaults",
    )
    with contextlib.suppress(Exception):
        from .console.dss_relay import manager as relay_mgr

        await relay_mgr.load_mode(database)
    await _start_media(app, database)
    _wire_frame_events(app)
    with contextlib.suppress(Exception):
        from .console.dss import start_background_recorder

        start_background_recorder(settings)
    with contextlib.suppress(Exception):
        from .console.dss_captions import prewarm_model

        await prewarm_model(app)
    task = asyncio.create_task(_housekeeping(app), name="observatory-housekeeping")
    log_event(
        log,
        logging.INFO,
        "app.started",
        version=resolve_version(),
        schema_version=report.to_version,
        device_directory=directory_name,
        agent_config="console" if app.state.agent_config_provider else "defaults",
    )
    try:
        yield
    finally:
        task.cancel()
        with contextlib.suppress(asyncio.CancelledError):
            # Reason: cancellation is the normal way to stop housekeeping.
            await task
        retention_task = getattr(app.state, "retention_task", None)
        if retention_task is not None and not retention_task.done():
            retention_task.cancel()
            with contextlib.suppress(asyncio.CancelledError):
                # Reason: a retention pass may be mid-unlink; cancel before DB close.
                await retention_task
        app.state.retention_task = None
        try:
            from .console.transfers import cancel_all_transfers

            await cancel_all_transfers(app)
        except Exception as exc:  # noqa: BLE001 - shutdown must still close the DB
            log.warning("could not cancel file transfers (%s)", exc)
        with contextlib.suppress(Exception):
            from .console.dss import close_dss

            await close_dss(app)
        await _stop_media(app)
        closed = await registry.close_all()
        presence.reset()
        await database.close()
        log_event(log, logging.INFO, "app.stopped", closed_sessions=closed)


def create_app(settings: Settings | None = None) -> FastAPI:
    settings = settings or get_settings()
    settings.ensure_dirs()
    configure_logging(settings.log_level)

    app = FastAPI(
        title=PRODUCT,
        version=resolve_version(),
        docs_url=None,
        redoc_url=None,
        openapi_url=None,
        lifespan=lifespan,
    )
    app.state.settings = settings
    app.state.db = None
    app.state.journal = None
    app.state.links = registry
    app.state.device_directory = None
    app.state.agent_config_provider = None
    app.state.runtime_settings_provider = None
    app.state.retention_task = None
    app.state.file_transfer_tasks = {}
    app.state.media_retention_interval_s = int(SPECS[MEDIA_RETENTION_KEY].default)
    app.state.link_limiter = RateLimiter(settings.link_rate_limit, settings.link_rate_window_s)
    app.state.link_ip_limiter = RateLimiter(settings.link_ip_rate_limit, settings.link_rate_window_s)
    app.state.enroll_limiter = RateLimiter(settings.enroll_rate_limit, settings.enroll_rate_window_s)
    app.state.install_limiter = RateLimiter(settings.enroll_rate_limit, settings.enroll_rate_window_s)
    # P1: enrolment rates are per-IP / per-UID / global sliding windows. They are
    # temporary throttles only — nothing here writes a lasting refusal, so a
    # bucket that expires can never turn into a ban.
    app.state.enroll_ip_limiter = RateLimiter(
        settings.enroll_ip_rate_limit, settings.enroll_rate_window_s
    )
    app.state.enroll_uid_limiter = RateLimiter(
        settings.enroll_uid_rate_limit, settings.enroll_rate_window_s
    )
    app.state.enroll_global_limiter = RateLimiter(
        settings.enroll_global_rate_limit, settings.enroll_rate_window_s
    )

    # P1（2026-10 审查）：网络层请求体上限——在 FastAPI 解析 body 之前拒绝
    # 超限请求（限流此前发生在 body 完整读入内存之后）。
    # Starlette 的 add_middleware 是 insert(0)：后注册的在外层。要让 HostSplit
    # 先于 BodyLimit 执行（外域统一 404，不向扫描器暴露 413 差异），必须先注册
    # BodyLimit、再注册 HostSplit。
    from .adapters.bodylimit import BodyLimit  # noqa: PLC0415 - 就地导入保持启动顺序清晰

    app.add_middleware(
        BodyLimit,
        frame_limit=int(settings.max_frame_bytes),
    )
    app.add_middleware(
        HostSplit,
        console_hosts=settings.console_hosts,
        agent_hosts=settings.agent_host_list,
        trust_forwarded_for=settings.trust_forwarded_for,
        allow_loopback_console=settings.allow_loopback_console,
        # 与 uvicorn --forwarded-allow-ips 同源：受信反代（宿主 nginx 走 docker
        # 网桥）转发的 loopback Host 视同本机流量（2026-10-26 生产事故复盘）。
        trusted_proxy_ips=os.environ.get(
            "OBS_FORWARDED_ALLOW_IPS", "127.0.0.1,172.16.0.0/12"
        ),
    )
    errors.install_error_handlers(app)

    app.include_router(link_http_router)
    app.include_router(link_ws_router)
    from .console import console_router  # noqa: PLC0415 - hard dependency since W3

    app.include_router(console_router, prefix="/api/v1")

    @app.get("/api/v1/health")
    async def health() -> dict:
        return {
            "ok": True,
            "product": PRODUCT,
            "version": resolve_version(),
            "server_time_ms": clock.now_ms(),
            "uptime_s": _uptime_s(app),
            "carriers": registry.counts(),
        }

    @app.get("/api/v1/version")
    async def version() -> dict:
        return {
            "product": PRODUCT,
            "version": resolve_version(),
            "base_urls": list(settings.base_urls),
            "server_time_ms": clock.now_ms(),
        }

    webui_dir, webui_source = _resolve_webui_dir(settings)
    if webui_source == "missing":
        log.warning(
            "webui.index missing path=%s bundled=%s: set OBS_ENV=dev (repo webui/dist) "
            "or OBS_WEBUI_DIR, otherwise / returns 404",
            webui_dir,
            BUNDLED_WEBUI,
        )
    else:
        log.info("webui.serving dir=%s source=%s", webui_dir, webui_source)
    assets_dir = webui_dir / "assets"
    if assets_dir.is_dir():
        app.mount("/assets", StaticFiles(directory=str(assets_dir)), name="assets")

    @app.get("/{full_path:path}")
    async def spa_fallback(full_path: str):
        index_file = webui_dir / "index.html"
        if full_path.startswith("api"):
            return JSONResponse(
                {"code": "BAD_REQUEST", "message": "接口不存在", "retryable": False, "server_time_ms": clock.now_ms()},
                status_code=404,
            )
        if not index_file.exists():
            return JSONResponse(
                {
                    "code": "BAD_REQUEST",
                    "message": "控制台前端尚未构建",
                    "retryable": False,
                    "server_time_ms": clock.now_ms(),
                },
                status_code=404,
            )
        candidate = (webui_dir / full_path).resolve()
        try:
            candidate.relative_to(webui_dir.resolve())
        except ValueError as exc:
            raise errors.AppError.bad_request("路径非法") from exc
        if candidate.is_file():
            response = FileResponse(candidate)
            if full_path.startswith("assets/"):
                response.headers["cache-control"] = "public, max-age=31536000, immutable"
            return response
        return FileResponse(index_file, headers={"cache-control": "no-cache"})

    return app


app = create_app()


__all__ = ["app", "create_app", "lifespan"]