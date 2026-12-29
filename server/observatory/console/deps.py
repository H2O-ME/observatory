"""Shared FastAPI dependencies for the console and the legacy compatibility layer.

Everything here reads from ``request.app.state`` -- the assembly in ``main.py``
owns the singletons (``settings``, ``db``, ``journal``, ``links``).  The console
does not build its own database or registry, so there is exactly one instance of
each fact in the process.
"""

from __future__ import annotations

from typing import Any

from fastapi import Request

from ..core.clock import now_ms
from ..core.crypto import SESSION_COOKIE, constant_time_compare, decode_session
from ..core.errors import AppError

__all__ = [
    "check_console_session",
    "client_ip",
    "evaluate_session",
    "extract_session_token",
    "get_journal",
    "get_links",
    "get_settings",
    "require_admin",
    "store",
]


def get_settings(request: Request) -> Any:
    settings = getattr(request.app.state, "settings", None)
    if settings is None:
        raise RuntimeError("app.state.settings is not initialised")
    return settings


def get_journal(request: Request) -> Any:
    journal = getattr(request.app.state, "journal", None)
    if journal is None:
        raise RuntimeError("app.state.journal is not initialised")
    return journal


def get_links(request: Request) -> Any:
    links = getattr(request.app.state, "links", None)
    if links is None:
        # ``link.registry.registry`` is the same object main stores on app.state.
        from ..link.registry import registry as links

    return links


def store() -> Any:
    """Process-wide settings store (DB-backed with an in-memory cache)."""

    from .settings_store import get_store

    return get_store()


def client_ip(request: Request) -> str:
    """Client IP, honouring ``trust_forwarded_for`` (default false, A11).

    Uses the **rightmost** X-Forwarded-For entry (0.3.1 F16): that value was
    appended by the proxy we trust, so a client cannot forge it by sending its
    own leftmost entries — the leftmost pick made per-IP rate limiting pointless.
    """

    settings = get_settings(request)
    if getattr(settings, "trust_forwarded_for", False):
        forwarded = request.headers.get("x-forwarded-for")
        if forwarded:
            return forwarded.split(",")[-1].strip()
    return request.client.host if request.client else ""


def extract_session_token(request: Request) -> str:
    header = request.headers.get("authorization", "")
    if header.lower().startswith("bearer "):
        token = header[7:].strip()
        if token:
            return token
    return request.cookies.get(SESSION_COOKIE, "")


def evaluate_session(token: str, *, secret_key: str, current_pwv: int) -> tuple[dict | None, str]:
    """唯一的"这个会话现在还算不算登录"判定（S6，2026-10 独立审计）。

    JWT 签名与过期只是必要条件：密码/TOTP 变更会 bump 凭据版本（F15），
    旧令牌的 ``pwv`` 与进程内当前值不一致时必须视为已撤销。此前只有
    ``require_admin`` 做这一步，``/auth/session`` 只 decode，于是改密后
    session 接口说"已登录"、普通 API 却回 401，前端在两个状态之间反复
    跳转刷新。现在 decode + 版本校验只在这里实现一次。

    返回 ``(payload, 失败原因)``：payload 非空表示会话当前有效。
    """

    payload = decode_session(token, secret_key=secret_key)
    if payload is None:
        return None, "未登录或会话已过期"
    if int(payload.get("pwv", 0) or 0) != int(current_pwv or 0):
        return None, "凭据已变更，请重新登录"
    return payload, ""


def check_console_session(request: Request) -> tuple[dict | None, str]:
    """:func:`evaluate_session` 的 HTTP 入口：从 cookie/bearer 取令牌。"""

    settings = get_settings(request)
    return evaluate_session(
        extract_session_token(request),
        secret_key=settings.secret_key,
        current_pwv=int(getattr(request.app.state, "credential_version", 0) or 0),
    )


async def _api_key_payload(request: Request) -> dict[str, Any] | None:
    """0.3.18：Bearer 静态密钥（settings ``api_key``）的第二条认证路径。

    只认 ``Authorization: Bearer`` 头（cookie 值即使等于密钥也不认证）；密钥
    为空 = 禁用。设置值经 :func:`store` 的进程内缓存读取，热路径零额外查询；
    DB 读失败时此路径不生效（JWT 路径不受影响，fail-closed）。
    """

    header = request.headers.get("authorization", "")
    if not header.lower().startswith("bearer "):
        return None
    bearer = header[7:].strip()
    if not bearer:
        return None
    database = getattr(request.app.state, "db", None)
    if database is None:
        return None
    try:
        async with database.sessionmaker() as session:
            values = await store().load(session)
    except Exception:  # noqa: BLE001 - 设置读失败时密钥路径不生效，不放大故障
        return None
    api_key = str(values.get("api_key") or "")
    if not api_key or not constant_time_compare(bearer, api_key):
        return None
    now = now_ms()
    return {
        "sub": "api_key",
        "scope": "console",
        "iat": now,
        "exp": now,
        "ver": 0,
        "pwv": int(getattr(request.app.state, "credential_version", 0) or 0),
    }


async def require_admin(request: Request) -> dict:
    payload, reason = check_console_session(request)
    if payload is None:
        # F15: 密码/TOTP 变更后签名仍有效的旧令牌也必须当作未登录。
        key_payload = await _api_key_payload(request)
        if key_payload is not None:
            return key_payload
        raise AppError.auth(reason)
    if str(payload.get("role") or "admin") != "admin":
        # 子用户令牌即便持有 role/user 声明也不能调用仅管理员的写接口。
        from .permissions import forbidden  # noqa: PLC0415

        raise forbidden("该操作仅限管理员")
    return payload


def _feature_for_request(request: Request) -> str | None:
    """Map an authenticated console request to its required feature key (read ops only)."""

    path = request.url.path or ""
    method = (request.method or "GET").upper()
    parts = [p for p in path.split("/") if p]
    # Expected shape: /api/v1/...
    rel = parts[2:] if len(parts) >= 2 and parts[0] == "api" else parts
    if not rel:
        return None
    head = rel[0]

    if head == "dss":
        return "dss"
    if head == "devices":
        # /devices list & detail & frames are under wall; /files are under files or wall
        if len(rel) >= 2 and rel[1] == "history":
            return "wall"
        if len(rel) >= 3 and rel[2] == "files":
            # File browsing/download allowed for either files-capable grant or wall;
            # raw binary downloads also serve archive/transfer retrieval.
            return "__files__"
        if len(rel) >= 3 and rel[2] in ("commands", "control"):
            # Only viewing command history is a read; creating commands / control is admin-only.
            return "wall" if method == "GET" else None
        if len(rel) >= 3 and rel[2] in ("frames", "timeline"):
            return "wall"
        if len(rel) >= 2 and rel[1] == "file-transfers":
            return "wall"
        return "wall"
    if head == "file-transfers":
        return "transfers" if method in ("GET", "HEAD") else None
    if head == "backup":
        return "backup" if method in ("GET", "HEAD") else None
    if head == "updates":
        return "updates" if method in ("GET", "HEAD") else None
    if head == "audit":
        return "audit"
    if head == "system":
        return "__admin_only__"
    return None


async def _db_validate_user(request: Request, payload: dict) -> dict | None:
    """Return enriched payload for a still-valid secondary user, else None."""

    database = getattr(request.app.state, "db", None)
    if database is None:
        return None
    from ..core.models import ConsoleUser  # noqa: PLC0415
    from .permissions import user_features, user_id_from_payload  # noqa: PLC0415

    uid = user_id_from_payload(payload)
    if uid is None:
        return None
    async with database.sessionmaker() as session:
        user = await session.get(ConsoleUser, uid)
        if user is None or int(user.enabled or 0) != 1:
            return None
        if int(payload.get("pv", 0) or 0) != int(user.token_version or 1):
            return None
        perms = user_features(user)
    enriched = dict(payload)
    enriched["permissions"] = perms
    return enriched


async def require_console_access(request: Request) -> dict:
    """Accept either an administrator session or a secondary user with the right grant."""

    payload, reason = check_console_session(request)
    if payload is None:
        key_payload = await _api_key_payload(request)
        if key_payload is not None:
            return key_payload
        raise AppError.auth(reason)

    if str(payload.get("role") or "admin") == "admin":
        return payload

    from .permissions import forbidden  # noqa: PLC0415

    user_payload = await _db_validate_user(request, payload)
    if user_payload is None:
        raise AppError.auth("账号已被停用或密码已重置，请重新登录")

    method = (request.method or "GET").upper()
    feature = _feature_for_request(request)
    perms = set(user_payload.get("permissions") or [])
    parts = [p for p in (request.url.path or "").split("/") if p]
    rel = parts[2:] if len(parts) >= 2 and parts[0] == "api" else parts

    # WebDAV storage credentials/settings stay admin-only even though their read is GET.
    is_dss_webdav_cfg = len(rel) >= 3 and rel[:3] == ["dss", "record", "webdav"]
    if is_dss_webdav_cfg:
        raise forbidden("WebDAV 存储配置仅限管理员操作")

    if method not in ("GET", "HEAD", "OPTIONS"):
        # Self-service password change re-verifies the current password inside auth.py.
        if (request.url.path or "").endswith("/auth/password"):
            return user_payload
        # DSS recording control & file cleanup are open to accounts granted the dss feature.
        if "dss" in perms and feature == "dss":
            if method == "POST" and rel in (
                ["dss", "record", "start"],
                ["dss", "record", "stop"],
                ["dss", "record", "dismiss"],
            ):
                return user_payload
            if (
                method == "DELETE"
                and len(rel) == 4
                and rel[:3] == ["dss", "record", "files"]
                and bool(rel[3])
            ):
                return user_payload
        # Read-only file listing / search / stat uses POST /devices/{uid}/files/op.
        is_files_op = len(rel) == 4 and rel[0] == "devices" and rel[2] == "files" and rel[3] == "op"
        if is_files_op and ("wall" in perms or "transfers" in perms):
            try:
                body = await request.json()
            except Exception:  # noqa: BLE001 - malformed body rejected downstream
                body = {}
            op = str(body.get("op") or "") if isinstance(body, dict) else ""
            if op in ("list", "drives", "search", "stat", "info"):
                return user_payload
        raise forbidden("当前账号为只读权限，不能执行该操作")

    if feature == "__admin_only__" or feature is None:
        raise forbidden("当前账号没有该功能权限")
    if feature == "__files__":
        # Allow file browsing when either device-wall or file-retrieval was granted.
        if not ("wall" in perms or "transfers" in perms):
            raise forbidden("当前账号没有文件查看权限")
    elif feature not in perms:
        raise forbidden(f"当前账号未开通「{feature}」权限")
    return user_payload
