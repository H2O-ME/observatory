"""Files manager proxy (12 operations + 1 MiB chunked read/write).

The console never speaks to an agent directly: every operation is one journal
command awaited through ``session.request`` with the §5.4 budget (A8).  Device
timestamps are renamed to ``device_time_ms`` by ``dto.file_entry_out`` (A12) and
the top-level ``server_time_ms`` always comes from the server clock.
"""

from __future__ import annotations

import asyncio
import base64
import logging
from pathlib import Path
from typing import Any

from fastapi import APIRouter, Depends, Query, Request, Response
from sqlalchemy.ext.asyncio import AsyncSession

from ..core.clock import now_ms
from ..core.db import get_session
from ..core.errors import AppError
from . import audit
from .deps import client_ip, get_links, require_console_access, store
from .devices import device_state_for, load_device, resolve_feature_target
from .dto import budget_ms, file_entry_out, stamp
from .envelope import ConsoleRoute

log = logging.getLogger(__name__)

router = APIRouter(
    prefix="/devices",
    tags=["files"],
    dependencies=[Depends(require_console_access)],
    route_class=ConsoleRoute,
)

MAX_CHUNK_BYTES = 1024 * 1024
#: 0.3.52：每台设备同时最多 4 个并发文件读取，超出排队。浏览器预览/批量读取若
#: 瞬间发出十几个 700KiB 请求，会把 950KB base64 回执全挤进 WS 上行导致成片 25s 超时。
_FILE_READ_SEMAPHORES: dict[int, asyncio.Semaphore] = {}


def _file_read_semaphore(device_id: int) -> asyncio.Semaphore:
    sem = _FILE_READ_SEMAPHORES.get(device_id)
    if sem is None:
        sem = asyncio.Semaphore(4)
        _FILE_READ_SEMAPHORES[device_id] = sem
    return sem


MUTATING_OPS = frozenset({"mkdir", "delete", "rename", "copy", "move", "write"})
ALLOWED_OPS = frozenset(
    {"list", "stat", "mkdir", "delete", "rename", "copy", "move", "search", "drives", "read", "write", "hash"}
)


def _result_to_error(result: Any) -> AppError:
    code = str(getattr(result, "error_code", "") or "")
    message = str(getattr(result, "error", "") or "受控端操作失败")
    if code == "GONE":
        return AppError.gone(message)
    if code == "UNSUPPORTED":
        return AppError.unsupported(message)
    if code == "TIMEOUT" or getattr(result, "status", "") == "timeout":
        return AppError.timeout(message)
    if code == "RATE":
        return AppError.rate(message)
    if code == "AUTH":
        return AppError.auth(message)
    return AppError.bad_request(message)


async def ensure_reachable(request: Request, session: AsyncSession, device: Any) -> None:
    """A13: availability is whatever ``presence.snapshot`` says, never inferred."""

    _effective, snapshot = await device_state_for(session, device)
    capabilities = snapshot.get("capabilities") or {}
    if not capabilities.get("files"):
        raise AppError.unsupported(str(snapshot.get("reason") or "设备当前不可操作"))


def _unwrap_agent_payload(data: Any) -> Any:
    """剥掉受控端 files 结果的 ``{ok, op, data{...}}`` 包装（1-2 层）。

    perform() 包一层，管道转发 CommandResult 可能再包一层。真正的文件载荷
    （drives/list/read/write/hash）顶层不会出现 "ok"+"data" 组合，不会误剥。
    2026-10-25 生产：漏剥让驱动器/目录列表恒为空、读文件恒报“无法解码”。
    """

    for _ in range(3):
        if isinstance(data, dict) and isinstance(data.get("data"), dict) and "ok" in data:
            data = data["data"]
        else:
            break
    return data


async def run_file_op(
    request: Request,
    session: AsyncSession,
    device: Any,
    body: dict[str, Any],
) -> dict[str, Any]:
    target, _snapshot = await resolve_feature_target(session, device, "files")
    if target.id != device.id and get_links(request).get(target.id) is None:
        # 预下发回退：Go 侧此刻没有活链路，本次请求仍由 Python 执行。
        target = device
    await ensure_reachable(request, session, target)
    deadline = budget_ms("files")
    agent_session = get_links(request).get(target.id)
    if agent_session is None:
        raise AppError.unsupported("设备当前没有活动链路")
    if body.get("op") == "read":
        async with _file_read_semaphore(int(getattr(target, "id", 0) or 0)):
            result = await agent_session.request(
                "files", body, timeout_s=deadline / 1000, deadline_ms=deadline
            )
    else:
        result = await agent_session.request("files", body, timeout_s=deadline / 1000)
    if not getattr(result, "ok", False):
        if getattr(result, "status", "") == "cancelled":
            raise AppError.internal(str(getattr(result, "error", "") or "命令已取消"))
        raise _result_to_error(result)
    data = _unwrap_agent_payload(getattr(result, "result", None))
    return {
        "ok": True,
        "op": str(body.get("op") or ""),
        "data": data if isinstance(data, dict) else {},
        "error": None,
        "elapsed_ms": int(getattr(result, "latency_ms", 0) or 0),
        "deadline_ms": deadline,
    }


def _entries(raw: Any) -> list[dict[str, Any]]:
    entries: list[dict[str, Any]] = []
    for item in raw or []:
        if not isinstance(item, dict):
            continue
        entries.append(file_entry_out(item))
    return entries


def _list_payload(body: dict[str, Any], data: dict[str, Any]) -> dict[str, Any]:
    path = str(data.get("path") or body.get("path") or "")
    return stamp(
        {
            "path": path,
            "parent": data.get("parent"),
            "entries": _entries(data.get("entries")),
            "drives": _entries(data.get("drives")),
            "truncated": bool(data.get("truncated")),
        },
        deadline=budget_ms("files"),
    )


@router.get("/{uid}/files")
async def list_files(
    uid: str,
    request: Request,
    path: str = Query(default=""),
    session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    device = await load_device(session, uid)
    body = {"op": "drives"} if not path else {"op": "list", "path": path}
    result = await run_file_op(request, session, device, body)
    return _list_payload(body, result["data"])


def _normalise_op_data(op: str, data: dict[str, Any]) -> dict[str, Any]:
    """G3: search/stat must use the same C-6 DTO as list/drives.

    The agent still sends ``mtime_ms``; letting that leak through the generic
    ``/files/op`` response would force the frontend to understand two names for
    the same device-reported clock.
    """

    if op == "search" and isinstance(data.get("entries"), list):
        return {**data, "entries": _entries(data.get("entries"))}
    if op == "stat" and data:
        return file_entry_out(data)
    return data


@router.post("/{uid}/files/op")
async def file_op(
    uid: str,
    payload: dict[str, Any],
    request: Request,
    session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    device = await load_device(session, uid)
    op = str(payload.get("op") or "")
    if op in {"read", "write"}:
        raise AppError.bad_request("读写请使用 /files/raw 分片接口")
    if op not in ALLOWED_OPS:
        raise AppError.bad_request(f"不允许的文件操作: {op}")
    if op in MUTATING_OPS:
        # 写入闸门服务端也要把关：只靠 agent 自觉，旧版/异常 agent 即绕过
        # 设备设置里的 file_write_enabled（服务端声明了却从未读）。
        effective = await store().effective(session, device.settings or {})
        if not effective.get("file_write_enabled", True):
            raise AppError.bad_request("该设备已关闭「允许写入文件」（file_write_enabled=false）")
    result = await run_file_op(request, session, device, payload)
    result["data"] = _normalise_op_data(op, result["data"])
    if op in MUTATING_OPS:
        await audit.record(
            session,
            action=audit.ACTION_FILE_OP,
            device=device,
            ip=client_ip(request),
            detail={
                "op": op,
                "path": payload.get("path"),
                "target": payload.get("target"),
                "ok": result["ok"],
            },
        )
    return stamp(
        {
            "ok": result["ok"],
            "op": op,
            "data": result["data"],
            "error": result["error"],
            "elapsed_ms": result["elapsed_ms"],
        },
        deadline=result["deadline_ms"],
    )


@router.get("/{uid}/files/raw")
async def read_raw(
    uid: str,
    request: Request,
    path: str,
    offset: int = Query(default=0, ge=0),
    length: int = Query(default=MAX_CHUNK_BYTES, ge=1, le=MAX_CHUNK_BYTES),
    session: AsyncSession = Depends(get_session),
) -> Response:
    device = await load_device(session, uid)
    result = await run_file_op(
        request,
        session,
        device,
        {"op": "read", "path": path, "offset": offset, "length": length},
    )
    data = result["data"]
    try:
        payload = base64.b64decode(str(data.get("data") or ""))
    except (ValueError, TypeError) as exc:
        raise AppError.internal("受控端返回的数据无法解码") from exc
    media = _media_type(path)
    headers = {
        "X-File-Size": str(int(data.get("size") or 0)),
        "X-Chunk-Offset": str(int(data.get("offset") or offset)),
        "X-Chunk-Length": str(len(payload)),
        "X-Eof": "1" if data.get("eof") else "0",
        "X-Server-Time-Ms": str(now_ms()),
        "X-Deadline-Ms": str(budget_ms("files")),
        "Cache-Control": "no-store",
    }
    return Response(content=payload, media_type=media, headers=headers)


@router.put("/{uid}/files/raw")
async def write_raw(
    uid: str,
    request: Request,
    path: str,
    offset: int = Query(default=0, ge=0),
    truncate: bool = Query(default=False),
    session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    device = await load_device(session, uid)
    body = await request.body()
    # 写入闸门同 /files/op：file_write_enabled 服务端必须把关
    effective_w = await store().effective(session, device.settings or {})
    if not effective_w.get("file_write_enabled", True):
        raise AppError.bad_request("该设备已关闭「允许写入文件」（file_write_enabled=false）")
    if not body and not truncate:
        # A 0-byte first chunk cannot create anything meaningful. Clearing or
        # creating an empty file is expressed explicitly with truncate=true.
        raise AppError.bad_request("空数据；清空或创建空文件请带 truncate=true")
    if len(body) > MAX_CHUNK_BYTES:
        raise AppError.bad_request("分片超过 1MiB")
    effective = effective_w
    max_bytes = int(effective.get("file_upload_max_mb", 512)) * 1024 * 1024
    if offset + len(body) > max_bytes:
        raise AppError.bad_request("文件超过该设备允许的上传上限")

    result = await run_file_op(
        request,
        session,
        device,
        {
            "op": "write",
            "path": path,
            "offset": offset,
            "truncate": truncate,
            "data": base64.b64encode(body).decode("ascii"),
        },
    )
    await audit.record(
        session,
        action=audit.ACTION_FILE_OP,
        device=device,
        ip=client_ip(request),
        detail={"op": "write", "path": path, "offset": offset, "bytes": len(body), "ok": result["ok"]},
    )
    return stamp(
        {
            "ok": result["ok"],
            "op": "write",
            "data": result["data"],
            "error": result["error"],
            "elapsed_ms": result["elapsed_ms"],
        },
        deadline=result["deadline_ms"],
    )


_MEDIA_TYPES = {
    ".webp": "image/webp",
    ".jpg": "image/jpeg",
    ".jpeg": "image/jpeg",
    ".png": "image/png",
}


def _media_type(path: str) -> str:
    return _MEDIA_TYPES.get(Path(path).suffix.lower(), "application/octet-stream")


__all__ = ["MAX_CHUNK_BYTES", "ensure_reachable", "router", "run_file_op"]