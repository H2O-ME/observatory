"""User management API (administrator only).

CRUD for secondary console accounts and their per-feature grants. Creating,
editing, disabling or deleting a user only requires the admin's session; it
never touches the primary admin password stored in ``settings``.
"""

from __future__ import annotations

import asyncio
import re
from typing import Any

from fastapi import APIRouter, Depends, Request
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from ..core.clock import now_ms
from ..core.crypto import hash_password
from ..core.db import get_session
from ..core.errors import AppError
from ..core.models import ConsoleUser
from . import audit
from .deps import client_ip, require_admin
from .dto import stamp
from .envelope import ConsoleRoute
from .permissions import FEATURE_LABELS, sanitize_permissions, touch_user

router = APIRouter(
    prefix="/users",
    tags=["users"],
    dependencies=[Depends(require_admin)],
    route_class=ConsoleRoute,
)

USERNAME_RE = re.compile(r"^[a-zA-Z0-9_.-]{2,64}$")
MIN_PASSWORD_LEN = 10


def _user_out(user: ConsoleUser) -> dict[str, Any]:
    return {
        "id": int(user.id),
        "username": user.username,
        "display_name": user.display_name or user.username,
        "enabled": bool(int(user.enabled or 0)),
        "permissions": sanitize_permissions(user.permissions),
        "created_at_ms": int(user.created_at_ms or 0),
        "updated_at_ms": int(user.updated_at_ms or 0),
    }


def _validate_username(raw: Any) -> str:
    username = str(raw or "").strip()
    if not USERNAME_RE.match(username):
        raise AppError.bad_request("用户名需为 2~64 位字母、数字、下划线、点或短横线")
    if username.lower() == "admin":
        raise AppError.bad_request("admin 为管理员保留账号，请换一个用户名")
    return username


@router.get("")
async def list_users(db: AsyncSession = Depends(get_session)) -> dict[str, Any]:
    found = await db.scalars(select(ConsoleUser))
    rows = sorted(found.all(), key=lambda item: int(item.id))
    return stamp(
        {
            "users": [_user_out(u) for u in rows],
            "features": [{"key": k, "label": v} for k, v in FEATURE_LABELS.items()],
        }
    )


@router.post("")
async def create_user(
    payload: dict[str, Any],
    request: Request,
    db: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    username = _validate_username(payload.get("username"))
    password = str(payload.get("password") or "")
    if len(password) < MIN_PASSWORD_LEN:
        raise AppError.bad_request(f"初始密码至少 {MIN_PASSWORD_LEN} 位")
    found = await db.scalars(select(ConsoleUser).filter_by(username=username))
    if found.first() is not None:
        raise AppError.bad_request("该用户名已存在")

    now = now_ms()
    user = ConsoleUser(
        username=username,
        password_hash=await asyncio.to_thread(hash_password, password),
        display_name=str(payload.get("display_name") or username).strip()[:64] or username,
        enabled=1 if payload.get("enabled", True) else 0,
        permissions=sanitize_permissions(payload.get("permissions", ["dss"])),
        token_version=1,
        created_at_ms=now,
        updated_at_ms=now,
    )
    db.add(user)
    await db.flush()
    await audit.record(
        db,
        action="user.create",
        ip=client_ip(request),
        detail={"username": username, "permissions": list(user.permissions), "enabled": bool(user.enabled)},
        commit=False,
    )
    await db.commit()
    return stamp({"user": _user_out(user), "ok": True})


@router.patch("/{user_id}")
async def update_user(
    user_id: int,
    payload: dict[str, Any],
    request: Request,
    db: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    user = await db.get(ConsoleUser, int(user_id))
    if user is None:
        raise AppError.bad_request("用户不存在")

    if "display_name" in payload:
        user.display_name = str(payload.get("display_name") or "").strip()[:64] or user.username
    if "permissions" in payload:
        user.permissions = sanitize_permissions(payload.get("permissions"))
    if "enabled" in payload:
        new_enabled = 1 if payload.get("enabled") else 0
        if int(user.enabled or 0) != new_enabled:
            user.enabled = new_enabled
            # Toggling enabled bumps token_version so old JWTs immediately fail.
            user.token_version = int(user.token_version or 1) + 1
    new_password = payload.get("password")
    reset_pw = False
    if new_password is not None and str(new_password) != "":
        new_password = str(new_password)
        if len(new_password) < MIN_PASSWORD_LEN:
            raise AppError.bad_request(f"密码至少 {MIN_PASSWORD_LEN} 位")
        user.password_hash = await asyncio.to_thread(hash_password, new_password)
        user.token_version = int(user.token_version or 1) + 1
        reset_pw = True

    touch_user(user)
    await db.flush()
    await audit.record(
        db,
        action="user.update",
        ip=client_ip(request),
        detail={
            "username": user.username,
            "permissions": sanitize_permissions(user.permissions),
            "enabled": bool(user.enabled),
            "password_reset": reset_pw,
        },
        commit=False,
    )
    await db.commit()
    return stamp({"user": _user_out(user), "ok": True})


@router.delete("/{user_id}")
async def delete_user(
    user_id: int,
    request: Request,
    db: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    user = await db.get(ConsoleUser, int(user_id))
    if user is None:
        raise AppError.bad_request("用户不存在")
    uname = user.username
    await db.delete(user)
    await audit.record(
        db,
        action="user.delete",
        ip=client_ip(request),
        detail={"username": uname},
        commit=False,
    )
    await db.commit()
    return stamp({"ok": True, "message": f"已删除用户 {uname}"})


__all__ = ["router"]
