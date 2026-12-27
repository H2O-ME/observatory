"""Server-side staged file retrieval ("取回") — v11.

Why this exists: the browser used to pull a device file itself, chunk by chunk
(``/devices/{uid}/files/raw`` → Blob → ``<a download>``).  That made the browser
tab the only copy of the transfer state: closing the console, leaving the page
or switching devices killed it.  Retrieval is now a **server-side background
task**: the server reads the file from the agent into ``transfers_dir`` and any
browser may download it from the server for a fixed 24 h.

The device read reuses the existing ``files`` command ``op:"read"`` (1 MiB
chunks, base64) — no agent change, no version bump.

Lifecycle::

    pending ──► running ──► ready   (expires_at_ms = completed + 24h)
        └────────┴───────► failed  (error explains why; retry = new transfer)
                        └─► cancelled (operator deleted it)

Only ``ready`` rows have a retention clock.  ``failed``/``cancelled`` rows are
kept so the page can show what happened, then swept after the same 24 h.
"""

from __future__ import annotations

import asyncio
import base64
import contextlib
import hashlib
import logging
import os
import shutil
import uuid
from pathlib import Path
from typing import Any

from fastapi import APIRouter, Depends, Query, Request
from fastapi.responses import FileResponse
from sqlalchemy import and_, func, or_, select
from sqlalchemy.ext.asyncio import AsyncSession

from ..core.clock import now_ms
from ..core.db import get_session
from ..core.errors import AppError
from ..core.models import Device, FileTransfer
from . import audit
from .deps import client_ip, get_links, require_console_access, store
from .devices import load_device, resolve_feature_target
from .dto import stamp
from .envelope import ConsoleRoute
from .files import MAX_CHUNK_BYTES, _unwrap_agent_payload, ensure_reachable

log = logging.getLogger(__name__)

router = APIRouter(tags=["transfers"], dependencies=[Depends(require_console_access)], route_class=ConsoleRoute)

#: Fixed retention: the operator asked for exactly 24 h, no settings key.
RETENTION_MS = 24 * 60 * 60 * 1000
#: Hard ceiling for one staged file when the device setting is missing/absurd.
DEFAULT_SIZE_LIMIT_BYTES = 512 * 1024 * 1024
#: Whole-spool ceiling (pending + running + ready).  Keeps N × 512 MiB from
#: filling the server disk; the per-file limit alone cannot do that.
TOTAL_QUOTA_BYTES = 2 * 1024 * 1024 * 1024
#: Never start a retrieval that would leave the data disk this close to full.
DISK_RESERVE_BYTES = 512 * 1024 * 1024
#: How many expired rows one housekeeping tick removes (single SQLite writer).
EXPIRE_BATCH = 200

STATUS_PENDING = "pending"
STATUS_RUNNING = "running"
STATUS_READY = "ready"
STATUS_FAILED = "failed"
STATUS_CANCELLED = "cancelled"
ACTIVE_STATUSES = (STATUS_PENDING, STATUS_RUNNING)
#: Rows whose bytes still count against :data:`TOTAL_QUOTA_BYTES`.
QUOTA_STATUSES = (STATUS_PENDING, STATUS_RUNNING, STATUS_READY)


class TransferFailed(Exception):
    """A retrieval failure with a message meant for the operator."""


#: 0.3.52：大文件单片读取预算 120s（默认 files 预算 25s 在并发预览时容易被挤爆，
#: 且 950KB base64 回执在慢上行下排队超 25s 就会整单失败）。重试 4 次 + 保留 .part 支持断点续传。
TRANSFER_CHUNK_DEADLINE_MS = 120_000
TRANSFER_CHUNK_MAX_ATTEMPTS = 4
#: 同一设备同时只允许一个后台取回任务在拉片，避免多个取回互相把对方挤超时。
_DEVICE_TRANSFER_LOCKS: dict[int, asyncio.Lock] = {}


def _device_transfer_lock(device_id: int) -> asyncio.Lock:
    lock = _DEVICE_TRANSFER_LOCKS.get(device_id)
    if lock is None:
        lock = asyncio.Lock()
        _DEVICE_TRANSFER_LOCKS[device_id] = lock
    return lock


def _tasks(app: Any) -> dict[int, asyncio.Task[Any]]:
    """Strong references to running retrievals (event loop holds only weak refs)."""

    tasks = getattr(app.state, "file_transfer_tasks", None)
    if tasks is None:
        tasks = {}
        app.state.file_transfer_tasks = tasks
    return tasks


def _size_limit_bytes(effective: dict[str, Any]) -> int:
    raw = int(effective.get("file_upload_max_mb", 512) or 512)
    return max(1, raw) * 1024 * 1024


def _basename(path: str) -> str:
    name = path.replace("\\", "/").rstrip("/").rsplit("/", 1)[-1].strip()
    return name[:255] or "download.bin"


def _storage_name(filename: str) -> str:
    """A uuid filename — the device path must never address our filesystem."""

    suffix = Path(filename).suffix.lower()
    if len(suffix) > 16 or not suffix[1:].isalnum():
        suffix = ""
    return f"{uuid.uuid4().hex}{suffix}"


def _final_path(settings: Any, storage_name: str) -> Path:
    return settings.transfers_dir / storage_name


def _part_path(settings: Any, storage_name: str) -> Path:
    return settings.transfers_dir / f"{storage_name}.part"


def _unlink(path: Path) -> None:
    with contextlib.suppress(FileNotFoundError, NotADirectoryError, PermissionError, OSError):
        path.unlink()


def _download_name(row: FileTransfer) -> str:
    name = (row.filename or "").replace("\r", "").replace("\n", "").strip()
    return name or f"transfer-{row.id}.bin"


def transfer_out(row: FileTransfer) -> dict[str, Any]:
    return {
        "id": int(row.id),
        "device_uid": row.device_uid,
        "device_name": row.device_name,
        "path": row.remote_path,
        "name": row.filename,
        "expected_bytes": int(row.expected_bytes or 0),
        "received_bytes": int(row.received_bytes or 0),
        "status": row.status,
        "error": row.error,
        "sha256": row.sha256 or "",
        "created_at_ms": int(row.created_at_ms or 0),
        "completed_at_ms": row.completed_at_ms,
        "expires_at_ms": row.expires_at_ms,
        "content_url": (
            f"/api/v1/file-transfers/{int(row.id)}/content" if row.status == STATUS_READY else None
        ),
    }


# -- background retrieval ---------------------------------------------------


async def _patch(database: Any, transfer_id: int, **fields: Any) -> bool:
    """Update one row in its own short transaction; False when it vanished."""

    async with database.sessionmaker() as session:
        row = await session.get(FileTransfer, transfer_id)
        if row is None:
            return False
        for key, value in fields.items():
            setattr(row, key, value)
        await session.commit()
        return True


def _result_error_message(result: Any) -> str:
    message = str(getattr(result, "error", "") or "受控端读取失败")
    code = str(getattr(result, "error_code", "") or "")
    return f"{message}（{code}）" if code else message


def _decode_chunk_bytes(data: dict[str, Any]) -> bytes:
    try:
        return base64.b64decode(str(data.get("data") or ""))
    except (ValueError, TypeError) as exc:
        raise TransferFailed("受控端返回的数据无法解码") from exc


def _is_retryable_read(result: Any) -> bool:
    code = str(getattr(result, "error_code", "") or "").upper()
    status = str(getattr(result, "status", "") or "").lower()
    return bool(getattr(result, "retryable", False)) or status == "timeout" or code in {
        "TIMEOUT",
        "INTERNAL",
        "LINK_UNAVAILABLE",
        "UNAVAILABLE",
    }


async def _read_chunk_with_retry(agent_session: Any, remote_path: str, offset: int) -> dict[str, Any]:
    """读取一个分片；超时/链路抖动自动重试，不把已下载的进度整单作废。

    非重试类业务错误（如文件被删/无权限/目录）立即失败并如实返回原因；
    超时类错误指数退避（1s/2s/4s）重试，最后一次失败仍抛 ``TransferFailed``。
    """

    last_message = "受控端读取失败"
    for attempt in range(1, TRANSFER_CHUNK_MAX_ATTEMPTS + 1):
        result = await agent_session.request(
            "files",
            {
                "op": "read",
                "path": remote_path,
                "offset": offset,
                "length": MAX_CHUNK_BYTES,
            },
            timeout_s=TRANSFER_CHUNK_DEADLINE_MS / 1000.0,
            deadline_ms=TRANSFER_CHUNK_DEADLINE_MS,
        )
        if getattr(result, "ok", False):
            data = _unwrap_agent_payload(getattr(result, "result", None))
            if not isinstance(data, dict):
                raise TransferFailed("受控端返回的数据结构异常")
            _decode_chunk_bytes(data)  # 提前校验 base64，解码失败不进入写盘阶段
            return data

        last_message = _result_error_message(result)
        if not _is_retryable_read(result) or attempt >= TRANSFER_CHUNK_MAX_ATTEMPTS:
            break
        delay_s = 2 ** (attempt - 1)
        log.warning(
            "文件取回分片读取失败将重试 offset=%s attempt=%s/%s delay=%ss error=%s",
            offset,
            attempt,
            TRANSFER_CHUNK_MAX_ATTEMPTS,
            delay_s,
            last_message,
        )
        await asyncio.sleep(delay_s)
    raise TransferFailed(f"{last_message}（offset={offset} 重试 {TRANSFER_CHUNK_MAX_ATTEMPTS} 次仍失败）")


async def _record_audit(app: Any, transfer_id: int, action: str, detail: dict[str, Any]) -> None:
    database = app.state.db
    if database is None:
        return
    try:
        async with database.sessionmaker() as session:
            row = await session.get(FileTransfer, transfer_id)
            if row is None:
                return
            await audit.record(
                session,
                action=action,
                actor="console",
                device_uid=row.device_uid,
                device_name=row.device_name,
                detail={"transfer_id": transfer_id, **detail},
            )
    except Exception as exc:  # noqa: BLE001 - audit must never change the outcome
        log.warning("file transfer audit failed (%s): %s", action, exc)


async def _fail(database: Any, transfer_id: int, message: str, part: Path | None = None) -> None:
    """Mark failed. Only unlink ``.part`` when *part* is explicitly passed.

    0.3.52 起拉片失败保留 ``.part`` 供断点续传（由 24h 保留期清理与孤儿清扫兜底回收，
    不会永久残留）；仅在设备已删除/分片文件损坏等不可续传场景才传 ``part`` 删除。
    """

    if part is not None:
        _unlink(part)
    await _patch(
        database,
        transfer_id,
        status=STATUS_FAILED,
        error=message[:1000],
        completed_at_ms=now_ms(),
        expires_at_ms=None,
    )


def _seed_digest_from_part(part: Path, count: int) -> Any:
    """把已下载的 ``.part`` 前 ``count`` 字节喂进 sha256（断点续传时哈希不重算前半段）。"""

    digest = hashlib.sha256()
    remaining = max(0, int(count))
    if remaining <= 0:
        return digest
    with part.open("rb") as handle:
        while remaining > 0:
            block = handle.read(min(4 * 1024 * 1024, remaining))
            if not block:
                break
            digest.update(block)
            remaining -= len(block)
    return digest


async def _run_transfer_inner(
    app: Any,
    database: Any,
    transfer_id: int,
    *,
    settings: Any,
    device_id: int,
    remote_path: str,
    storage_name: str,
    expected_hint: int,
    limit_bytes: int,
    start_offset: int,
    agent_session: Any,
) -> None:
    part = _part_path(settings, storage_name)
    final = _final_path(settings, storage_name)
    part.parent.mkdir(parents=True, exist_ok=True)

    if start_offset > 0:
        if not part.exists() or part.stat().st_size != start_offset:
            await _fail(database, transfer_id, "暂存分片文件已丢失或与进度不一致，请重新发起取回", part)
            return
        handle_cm = part.open("ab")
    else:
        handle_cm = part.open("wb")

    digest = _seed_digest_from_part(part, start_offset)
    offset = start_offset
    expected = expected_hint
    await _patch(database, transfer_id, status=STATUS_RUNNING, error=None, received_bytes=offset)
    try:
        with handle_cm as handle:
            # 同一设备的多个取回任务串行拉片，不互相挤占同一条 WS 上行。
            async with _device_transfer_lock(int(device_id or 0)):
                while True:
                    data = await _read_chunk_with_retry(agent_session, remote_path, offset)
                    reported = int(data.get("size") or 0)
                    if reported > 0 and expected_hint > 0 and reported != expected_hint:
                        raise TransferFailed(
                            f"远端文件在取回过程中被修改（大小 {expected_hint} → {reported}），请重新发起取回"
                        )
                    if reported > 0 and reported != expected:
                        if reported > limit_bytes:
                            raise TransferFailed("文件超过该设备允许的取回上限")
                        expected = reported
                    raw_chunk = _decode_chunk_bytes(data)
                    if raw_chunk:
                        if offset + len(raw_chunk) > limit_bytes:
                            raise TransferFailed("文件超过该设备允许的取回上限")
                        handle.write(raw_chunk)
                        digest.update(raw_chunk)
                        offset += len(raw_chunk)
                        await _patch(database, transfer_id, received_bytes=offset, expected_bytes=expected)

                    if data.get("eof") or not raw_chunk:
                        break
            handle.flush()
            os.fsync(handle.fileno())

        os.replace(part, final)
        completed = now_ms()
        await _patch(
            database,
            transfer_id,
            status=STATUS_READY,
            received_bytes=offset,
            expected_bytes=expected or offset,
            sha256=digest.hexdigest(),
            completed_at_ms=completed,
            expires_at_ms=completed + RETENTION_MS,
            error=None,
        )
        await _record_audit(
            app,
            transfer_id,
            audit.ACTION_FILE_TRANSFER_READY,
            {"path": remote_path, "bytes": offset, "sha256": digest.hexdigest()},
        )
    except asyncio.CancelledError:
        raise
    except TransferFailed as exc:
        # 0.3.52：**保留 .part**——重试耗尽失败时不再删掉已下载的几百 MB，
        # 用户点「继续取回」（或一键重试）即可从当前 offset 断点续传。
        await _fail(database, transfer_id, str(exc), None)
        await _record_audit(app, transfer_id, audit.ACTION_FILE_TRANSFER_FAILED, {"error": str(exc)})
    except Exception as exc:  # noqa: BLE001 - record the failure, never crash the loop
        log.warning("file transfer %s failed: %s", transfer_id, exc)
        await _fail(database, transfer_id, f"取回失败：{exc}", None)
        await _record_audit(app, transfer_id, audit.ACTION_FILE_TRANSFER_FAILED, {"error": str(exc)})


async def run_transfer(app: Any, transfer_id: int, start_offset: int = 0) -> None:
    """Pull one file from its device into the spool, then mark it ready.

    ``start_offset > 0`` 表示从已有 ``.part`` 断点续传；失败保留 ``.part`` 供后续续传。
    """

    settings = app.state.settings
    database = app.state.db
    if database is None:
        return
    missing_device = False
    async with database.sessionmaker() as session:
        row = await session.get(FileTransfer, transfer_id)
        if row is None or row.status not in (STATUS_PENDING, STATUS_RUNNING):
            return
        uid = row.device_uid
        storage_name = row.storage_name
        remote_path = row.remote_path
        expected_hint = int(row.expected_bytes or 0)
        device = (
            (await session.execute(select(Device).where(Device.uid == uid))).scalars().first()
        )
        if device is None:
            missing_device = True
            limit_bytes = DEFAULT_SIZE_LIMIT_BYTES
        else:
            # 文件取回走 files 功能归属：go_features 显式切换且 Go 伴生有活
            # 链路时才用 Go 会话，否则留在 Python（仅路由一次，不重放）。
            links_state = getattr(app.state, "links", None)
            target, _snapshot = await resolve_feature_target(session, device, "files")
            if target.id != device.id and (links_state is None or links_state.get(target.id) is None):
                target = device
            device_id = target.id
            limit_bytes = _size_limit_bytes(await store().effective(session, device.settings or {}))

    part = _part_path(settings, storage_name)
    if missing_device:
        await _fail(database, transfer_id, "设备记录已不存在", part)
        return
    if expected_hint > limit_bytes:
        await _fail(database, transfer_id, "文件超过该设备允许的取回上限", part)
        return

    links = getattr(app.state, "links", None)
    agent_session = links.get(device_id) if links is not None and device_id is not None else None
    if agent_session is None:
        await _fail(database, transfer_id, "设备当前没有活动链路", None)
        return

    await _run_transfer_inner(
        app,
        database,
        transfer_id,
        settings=settings,
        device_id=int(device_id or 0),
        remote_path=remote_path,
        storage_name=storage_name,
        expected_hint=expected_hint,
        limit_bytes=limit_bytes,
        start_offset=max(0, int(start_offset)),
        agent_session=agent_session,
    )


# -- API --------------------------------------------------------------------


@router.post("/devices/{uid}/files/transfers")
async def create_transfer(
    uid: str,
    payload: dict[str, Any],
    request: Request,
    session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    device = await load_device(session, uid)
    remote_path = str(payload.get("path") or "").strip()
    if not remote_path:
        raise AppError.bad_request("缺少文件路径")
    try:
        size = int(payload.get("size") or 0)
    except (TypeError, ValueError) as exc:
        raise AppError.bad_request("文件大小不合法") from exc
    if size < 0:
        raise AppError.bad_request("文件大小不合法")

    # Only the *start* needs a live device; check the feature owner (Go or Python).
    target, _tsnap = await resolve_feature_target(session, device, "files")
    if target.id != device.id and get_links(request).get(target.id) is None:
        target = device
    await ensure_reachable(request, session, target)
    effective = await store().effective(session, device.settings or {})
    limit_bytes = _size_limit_bytes(effective)
    if size > limit_bytes:
        raise AppError.bad_request("文件超过该设备允许的取回上限")

    settings = request.app.state.settings
    now = now_ms()
    active_total = await session.scalar(
        select(func.coalesce(func.sum(FileTransfer.expected_bytes), 0)).where(
            FileTransfer.status.in_(QUOTA_STATUSES),
            or_(
                FileTransfer.expires_at_ms.is_(None),
                FileTransfer.expires_at_ms > now,
            ),
        )
    )
    if int(active_total or 0) + size > TOTAL_QUOTA_BYTES:
        raise AppError.bad_request("服务器取回暂存空间已满，请先清理过期的取回文件")
    free = shutil.disk_usage(settings.transfers_dir).free
    if free - size < DISK_RESERVE_BYTES:
        raise AppError.internal("服务器暂存磁盘空间不足，请稍后重试")

    filename = _basename(remote_path)
    row = FileTransfer(
        device_uid=device.uid,
        device_name=device.display_name,
        remote_path=remote_path,
        filename=filename,
        expected_bytes=size,
        received_bytes=0,
        status=STATUS_PENDING,
        storage_name=_storage_name(filename),
        actor="console",
        created_at_ms=now,
    )
    session.add(row)
    await session.commit()
    await session.refresh(row)
    await audit.record(
        session,
        action=audit.ACTION_FILE_TRANSFER_START,
        device=device,
        ip=client_ip(request),
        detail={"transfer_id": row.id, "path": remote_path, "size": size},
    )

    app = request.app
    task = asyncio.create_task(run_transfer(app, row.id), name=f"file-transfer-{row.id}")
    _tasks(app)[row.id] = task
    task.add_done_callback(lambda _t, tid=row.id: _tasks(app).pop(tid, None))
    return stamp(transfer_out(row))


@router.get("/file-transfers")
async def list_transfers(
    limit: int = Query(default=100, ge=1, le=500),
    status: str = Query(default=""),
    session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    statement = select(FileTransfer).order_by(FileTransfer.id.desc()).limit(limit)
    if status:
        statement = statement.where(FileTransfer.status == status)
    rows = (await session.execute(statement)).scalars().all()
    return stamp({"items": [transfer_out(row) for row in rows]})


async def _load_transfer(session: AsyncSession, transfer_id: int) -> FileTransfer:
    row = await session.get(FileTransfer, transfer_id)
    if row is None:
        raise AppError.gone("取回任务不存在")
    return row


@router.get("/file-transfers/{transfer_id}/content")
async def transfer_content(
    transfer_id: int,
    request: Request,
    session: AsyncSession = Depends(get_session),
) -> FileResponse:
    row = await _load_transfer(session, transfer_id)
    if row.status != STATUS_READY:
        raise AppError.bad_request("文件尚未取回完成")
    if row.expires_at_ms is not None and now_ms() >= int(row.expires_at_ms):
        raise AppError.gone("暂存已过期，请重新取回")
    settings = request.app.state.settings
    path = _final_path(settings, row.storage_name)
    if not path.is_file():
        raise AppError.gone("暂存文件已丢失，请重新取回")
    await audit.record(
        session,
        action=audit.ACTION_FILE_TRANSFER_RETRIEVE,
        actor="console",
        device_uid=row.device_uid,
        device_name=row.device_name,
        ip=client_ip(request),
        detail={"transfer_id": transfer_id, "path": row.remote_path, "bytes": row.received_bytes},
    )
    return FileResponse(
        path,
        media_type="application/octet-stream",
        filename=_download_name(row),
        headers={"Cache-Control": "no-store", "X-Sha256": row.sha256 or ""},
    )


@router.post("/file-transfers/{transfer_id}/resume")
async def resume_transfer(
    transfer_id: int,
    request: Request,
    session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    """断点续传失败/取消的取回任务：有 .part 就从已下字节继续，没有则从头开始。"""

    row = await _load_transfer(session, transfer_id)
    if row.status in ACTIVE_STATUSES:
        raise AppError.bad_request("取回任务正在进行中，无需重复续传")
    if row.status == STATUS_READY:
        return stamp(transfer_out(row))

    app = request.app
    settings = app.state.settings
    part = _part_path(settings, row.storage_name)
    resume_offset = 0
    if part.exists():
        size_on_disk = part.stat().st_size
        if size_on_disk > 0 and size_on_disk == int(row.received_bytes or 0):
            resume_offset = size_on_disk
        else:
            # 文件大小不一致（例如旧记录），从头干净重下，避免错位拼接。
            _unlink(part)

    device = (
        (await session.execute(select(Device).where(Device.uid == row.device_uid))).scalars().first()
    )
    if device is not None:
        target, _tsnap = await resolve_feature_target(session, device, "files")
        links_state = getattr(request.app.state, "links", None)
        if target.id != device.id and (links_state is None or links_state.get(target.id) is None):
            target = device
        await ensure_reachable(request, session, target)

    await _patch(
        app.state.db,
        transfer_id,
        status=STATUS_PENDING,
        error=None,
        received_bytes=resume_offset,
        completed_at_ms=None,
    )
    task = asyncio.create_task(
        run_transfer(app, transfer_id, start_offset=resume_offset),
        name=f"file-transfer-{transfer_id}",
    )
    _tasks(app)[transfer_id] = task
    task.add_done_callback(lambda _t, tid=transfer_id: _tasks(app).pop(tid, None))
    return stamp(
        {
            "ok": True,
            "id": transfer_id,
            "resume_offset": resume_offset,
        }
    )


@router.delete("/file-transfers/{transfer_id}")
async def delete_transfer(
    transfer_id: int,
    request: Request,
    session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    row = await _load_transfer(session, transfer_id)
    settings = request.app.state.settings
    storage_name = row.storage_name
    snapshot = {
        "transfer_id": transfer_id,
        "path": row.remote_path,
        "status": row.status,
        "device_uid": row.device_uid,
        "name": row.filename,
    }

    app = request.app
    task = _tasks(app).pop(transfer_id, None)
    if task is not None and not task.done():
        task.cancel()
        with contextlib.suppress(asyncio.CancelledError, Exception):
            # Bounded: a task stuck in an agent await must not hang the request.
            await asyncio.wait_for(task, timeout=5)

    # Memory rule: commit the row deletion first, unlink the bytes second.
    await session.delete(row)
    await session.commit()
    _unlink(_final_path(settings, storage_name))
    _unlink(_part_path(settings, storage_name))
    await audit.record(
        session,
        action=audit.ACTION_FILE_TRANSFER_DELETE,
        actor="console",
        device_uid=str(snapshot.get("device_uid") or ""),
        device_name="",
        ip=client_ip(request),
        detail=snapshot,
    )
    return stamp({"ok": True, "id": transfer_id})


# -- lifecycle --------------------------------------------------------------


async def expire_transfers(app: Any) -> int:
    """Housekeeping step: drop expired rows, then their bytes, then orphans."""

    database = getattr(app.state, "db", None)
    if database is None:
        return 0
    settings = app.state.settings
    now = now_ms()
    removed: list[str] = []
    async with database.sessionmaker() as session:
        rows = (
            (
                await session.execute(
                    select(FileTransfer)
                    .where(
                        or_(
                            and_(
                                FileTransfer.expires_at_ms.is_not(None),
                                FileTransfer.expires_at_ms <= now,
                            ),
                            and_(
                                FileTransfer.status.in_((STATUS_FAILED, STATUS_CANCELLED)),
                                FileTransfer.created_at_ms <= now - RETENTION_MS,
                            ),
                            and_(
                                FileTransfer.status == STATUS_READY,
                                FileTransfer.expires_at_ms.is_(None),
                                FileTransfer.created_at_ms <= now - RETENTION_MS,
                            ),
                        )
                    )
                    .order_by(FileTransfer.id)
                    .limit(EXPIRE_BATCH)
                )
            )
            .scalars()
            .all()
        )
        removed = [row.storage_name for row in rows if row.storage_name]
        for row in rows:
            await session.delete(row)
        await session.commit()

    for storage_name in removed:
        _unlink(_final_path(settings, storage_name))
        _unlink(_part_path(settings, storage_name))

    await _sweep_orphans(database, settings, now)
    return len(rows)


async def _sweep_orphans(database: Any, settings: Any, now: int) -> None:
    """Delete spool files no row claims and that are older than the retention.

    Only ``transfers_dir`` is touched.  Age is the second fence: a file being
    written by a just-started task has a fresh mtime and is never a candidate.
    """

    directory: Path = settings.transfers_dir
    try:
        candidates = [
            entry
            for entry in directory.iterdir()
            if entry.is_file() and (now - int(entry.stat().st_mtime * 1000)) > RETENTION_MS
        ]
    except (FileNotFoundError, PermissionError, OSError):
        return
    if not candidates:
        return
    try:
        async with database.sessionmaker() as session:
            owned = {
                str(name)
                for name in (await session.execute(select(FileTransfer.storage_name))).scalars()
                if name
            }
    except Exception as exc:  # noqa: BLE001 - sweep is opportunistic
        log.warning("file transfer owner lookup failed: %s", exc)
        return
    for entry in candidates:
        name = entry.name
        storage = name[:-5] if name.endswith(".part") else name
        if storage and storage not in owned:
            _unlink(entry)


async def recover_interrupted_transfers(app: Any) -> int:
    """Startup: tasks died with the process -> marked failed, **保留 .part 供断点续传**。"""

    database = getattr(app.state, "db", None)
    if database is None:
        return 0
    now = now_ms()
    async with database.sessionmaker() as session:
        rows = (
            (
                await session.execute(
                    select(FileTransfer).where(FileTransfer.status.in_(ACTIVE_STATUSES))
                )
            )
            .scalars()
            .all()
        )
        for row in rows:
            row.status = STATUS_FAILED
            row.error = "服务重启，取回中断，点击「继续取回」可从已下载位置断点续传"
            row.completed_at_ms = now
            row.expires_at_ms = None
        await session.commit()
    return len(rows)


async def cancel_all_transfers(app: Any) -> None:
    """Shutdown: cancel every running task before the DB pool closes."""

    tasks = _tasks(app)
    pending = list(tasks.values())
    tasks.clear()
    for task in pending:
        task.cancel()
    for task in pending:
        with contextlib.suppress(asyncio.CancelledError, Exception):
            await task


__all__ = [
    "RETENTION_MS",
    "cancel_all_transfers",
    "expire_transfers",
    "recover_interrupted_transfers",
    "router",
    "run_transfer",
]
