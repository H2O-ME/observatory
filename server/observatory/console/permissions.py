"""Feature permissions and session checks for secondary console accounts.

Feature keys (grantable by the administrator):
  - ``dss``       : 视频监控
  - ``wall``      : 设备墙与设备画面（只读，不含远程控制/执行命令/删改）
  - ``transfers`` : 文件取回（服务器暂存下载与列表）
  - ``backup``    : 归档查看
  - ``updates``   : 受控端版本查看
  - ``audit``     : 审计日志查看

Primary admin sessions (``role`` absent or ``role == 'admin'``) have full access.
Secondary accounts carry ``role='user'``, ``uid=<console_users.id>`` and
``pv=<token_version>`` in their JWT; every request re-validates against the
database so disabling an account or revoking a feature takes effect immediately.
"""

from __future__ import annotations

from typing import Any

from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from ..core.clock import now_ms
from ..core.errors import AppError
from ..core.models import ConsoleUser

FEATURE_LABELS: dict[str, str] = {
    "dss": "视频监控",
    "wall": "设备墙",
    "transfers": "文件取回",
    "backup": "归档",
    "updates": "更新",
    "audit": "审计",
}

VALID_FEATURES = frozenset(FEATURE_LABELS)


def sanitize_permissions(value: Any) -> list[str]:
    if not isinstance(value, list):
        return []
    out: list[str] = []
    for item in value:
        key = str(item or "").strip()
        if key in VALID_FEATURES and key not in out:
            out.append(key)
    # Preserve a stable canonical order for readable API responses.
    return [k for k in FEATURE_LABELS if k in out]


def is_admin_payload(payload: dict[str, Any] | None) -> bool:
    if payload is None:
        return False
    role = str(payload.get("role") or "admin")
    return role == "admin"


def user_id_from_payload(payload: dict[str, Any]) -> int | None:
    try:
        uid = int(payload.get("uid"))
    except (TypeError, ValueError):
        return None
    return uid if uid > 0 else None


async def load_valid_user(session: AsyncSession, payload: dict[str, Any]) -> ConsoleUser | None:
    """Re-validate a secondary user's JWT against current DB state."""

    uid = user_id_from_payload(payload)
    if uid is None:
        return None
    user = await session.get(ConsoleUser, uid)
    if user is None or int(user.enabled or 0) != 1:
        return None
    if int(payload.get("pv", 0) or 0) != int(user.token_version or 1):
        return None
    return user


def forbidden(message: str = "当前账号没有该功能权限") -> AppError:
    return AppError("AUTH", message, http_status=403)


def user_features(user: ConsoleUser) -> list[str]:
    return sanitize_permissions(user.permissions)


def touch_user(user: ConsoleUser) -> None:
    user.updated_at_ms = now_ms()


def username_lookup_stmt(username: str):
    return select(ConsoleUser).where(ConsoleUser.username == username)
