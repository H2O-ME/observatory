"""Console authentication: password + optional TOTP, session cookie / bearer.

The credential material lives in the ``settings`` table (``auth.password_hash``
and ``auth.totp_secret``) so a password change survives a container restart.
Everything is validated through ``core.crypto``; this module only owns the HTTP
surface and the audit trail.
"""

from __future__ import annotations

import asyncio
import json
import logging
from typing import Any

from fastapi import APIRouter, Depends, Request, Response
from sqlalchemy.ext.asyncio import AsyncSession

from ..core.clock import now_ms
from ..core.config import resolve_version
from ..core.crypto import (
    SESSION_COOKIE,
    RateLimiter,
    constant_time_compare,
    hash_password,
    issue_session,
    new_totp_secret,
    totp_uri,
    verify_password,
    verify_totp,
)
from ..core.db import get_session
from ..core.errors import AppError
from ..core.models import Setting
from . import audit
from .deps import check_console_session, client_ip, get_settings, require_admin
from .dto import stamp
from .envelope import ConsoleRoute

log = logging.getLogger(__name__)

router = APIRouter(prefix="/auth", tags=["auth"], route_class=ConsoleRoute)

KEY_PASSWORD_HASH = "auth.password_hash"
KEY_TOTP_SECRET = "auth.totp_secret"
#: F15: every password/TOTP change bumps this; sessions with a smaller ``pwv``
#: are rejected by ``require_admin`` (process-local copy in app.state).
KEY_CRED_VERSION = "auth.cred_version"

_LOGIN_LIMITER: RateLimiter | None = None


def _login_limiter(settings: Any) -> RateLimiter:
    global _LOGIN_LIMITER
    if _LOGIN_LIMITER is None:
        _LOGIN_LIMITER = RateLimiter(settings.login_rate_limit, settings.login_rate_window_s)
    return _LOGIN_LIMITER


async def load_credential_version(session: AsyncSession) -> int:
    """Read the persisted credential version (0 when no credential change yet)."""

    raw = await _get_auth_setting(session, KEY_CRED_VERSION)
    try:
        return max(0, int(raw or 0))
    except (TypeError, ValueError):
        return 0


async def bump_credential_version(request: Request, session: AsyncSession) -> int:
    """Persist +1 and refresh the process-local copy used by ``require_admin``."""

    version = await load_credential_version(session) + 1
    await _put_auth_setting(session, KEY_CRED_VERSION, str(version))
    request.app.state.credential_version = version
    return version


async def _get_auth_setting(session: AsyncSession, key: str) -> str | None:
    """Read one auth setting, tolerating the legacy double-encoded form.

    ``settings.value`` is a JSON column; a plain-string write via some legacy
    paths stored ``'"$2b$…"'`` (the JSON-quoted form). bcrypt then sees the
    quotes as part of the salt and ``verify_password`` swallowed the ValueError
    as a plain mismatch — locking out every password. Strip the quoting when
    the payload is a quoted string; anything else is returned verbatim.
    """

    row = await session.get(Setting, key)
    if row is None:
        return None
    raw = row.value
    if isinstance(raw, str) and len(raw) >= 2 and raw.startswith('"') and raw.endswith('"'):
        try:
            decoded = json.loads(raw)
        except ValueError:
            return raw
        return decoded if isinstance(decoded, str) else raw
    return str(raw)


async def _put_auth_setting(session: AsyncSession, key: str, value: str | None) -> None:
    row = await session.get(Setting, key)
    if value is None:
        if row is not None:
            await session.delete(row)
    elif row is None:
        session.add(Setting(key=key, value=value, updated_at_ms=now_ms()))
    else:
        row.value = value
        row.updated_at_ms = now_ms()
    await session.commit()


async def _check_password(settings: Any, session: AsyncSession, password: str) -> bool:
    stored_hash = await _get_auth_setting(session, KEY_PASSWORD_HASH)
    if stored_hash:
        # W7: bcrypt(12) takes ~300ms — off the event loop, or every login
        # stalls every agent long-poll and frame upload for that duration.
        return bool(await asyncio.to_thread(verify_password, password, stored_hash))
    expected = str(getattr(settings, "admin_password", "") or "")
    if not expected.strip():
        return False
    return constant_time_compare(password, expected)


@router.post("/login")
async def login(
    payload: dict[str, Any],
    request: Request,
    response: Response,
    session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    settings = get_settings(request)
    username = str(payload.get("username") or "").strip()
    password = str(payload.get("password") or "")
    totp = payload.get("totp")
    ip = client_ip(request)
    is_primary_admin = not username or username.lower() == "admin"
    key = f"login:{username.lower() if not is_primary_admin else 'admin'}:{ip}"

    limiter = _login_limiter(settings)
    if not limiter.allow(key):
        await audit.record(
            session,
            action=audit.ACTION_LOGIN_FAILED,
            ip=ip,
            detail={"reason": "rate_limited"},
        )
        raise AppError.rate(f"尝试过于频繁，请 {limiter.retry_after(key)} 秒后再试")

    if not is_primary_admin:
        from sqlalchemy import select  # noqa: PLC0415

        from ..core.models import ConsoleUser  # noqa: PLC0415
        from .permissions import user_features  # noqa: PLC0415

        user = (
            await session.execute(
                select(ConsoleUser).where(ConsoleUser.username == username[:64])
            )
        ).scalars().first()
        if (
            user is None
            or int(user.enabled or 0) != 1
            or not user.password_hash
            or not await asyncio.to_thread(verify_password, password, user.password_hash)
        ):
            await audit.record(
                session,
                action=audit.ACTION_LOGIN_FAILED,
                ip=ip,
                detail={"reason": "bad_user_password", "username": username[:64]},
            )
            raise AppError.auth("用户名或密码错误")

        limiter.reset(key)
        token, expires_at_ms = issue_session(
            secret_key=settings.secret_key,
            ttl_minutes=settings.session_ttl_minutes,
            version=resolve_version(),
            actor=f"user:{user.id}",
            pwv=await load_credential_version(session),
            extra_claims={"role": "user", "uid": int(user.id), "pv": int(user.token_version or 1)},
        )
        await audit.record(
            session,
            action=audit.ACTION_LOGIN,
            actor=f"user:{user.username}"[:64],
            ip=ip,
            detail={"role": "user"},
        )
        secure = request.url.scheme == "https" or request.headers.get("x-forwarded-proto", "") == "https"
        response.set_cookie(
            SESSION_COOKIE,
            token,
            max_age=settings.session_ttl_minutes * 60,
            httponly=True,
            secure=secure,
            samesite="strict",
            path="/",
        )
        return stamp(
            {
                "token": token,
                "expires_at_ms": expires_at_ms,
                "version": resolve_version(),
                "role": "user",
                "username": user.username,
                "display_name": user.display_name or user.username,
                "permissions": user_features(user),
            }
        )

    if not await _check_password(settings, session, password):
        await audit.record(
            session,
            action=audit.ACTION_LOGIN_FAILED,
            ip=ip,
            detail={"reason": "bad_password"},
        )
        raise AppError.auth("密码错误")

    secret = await _get_auth_setting(session, KEY_TOTP_SECRET)
    if secret:
        if not totp:
            raise AppError.auth("需要二次验证码")
        if not verify_totp(secret, str(totp)):
            await audit.record(
                session,
                action=audit.ACTION_LOGIN_FAILED,
                ip=ip,
                detail={"reason": "bad_totp"},
            )
            raise AppError.auth("验证码错误")

    limiter.reset(key)
    token, expires_at_ms = issue_session(
        secret_key=settings.secret_key,
        ttl_minutes=settings.session_ttl_minutes,
        version=resolve_version(),
        pwv=await load_credential_version(session),
    )
    await audit.record(session, action=audit.ACTION_LOGIN, ip=ip, detail={"totp": bool(secret)})
    secure = request.url.scheme == "https" or request.headers.get("x-forwarded-proto", "") == "https"
    response.set_cookie(
        SESSION_COOKIE,
        token,
        max_age=settings.session_ttl_minutes * 60,
        httponly=True,
        secure=secure,
        samesite="strict",
        path="/",
    )
    return stamp(
        {
            "token": token,
            "expires_at_ms": expires_at_ms,
            "version": resolve_version(),
            "role": "admin",
            "username": "admin",
            "display_name": "管理员",
            "permissions": ["dss", "wall", "transfers", "backup", "updates", "audit"],
        }
    )


@router.post("/logout")
async def logout(
    request: Request,
    response: Response,
    session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    await audit.record(session, action=audit.ACTION_LOGOUT, ip=client_ip(request))
    response.delete_cookie(SESSION_COOKIE, path="/")
    return stamp({"ok": True, "message": "已退出登录"})


@router.get("/session")
async def session_state(
    request: Request,
    session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    # S6（2026-10 独立审计）：这里此前只 decode JWT，不校验凭据版本——改密或
    # TOTP 变更后本接口仍回答 authenticated=true，而普通 API 已经 401，前端
    # 于是在"已登录/掉登录"之间反复跳转。现在复用与 ``require_admin`` 完全相同
    # 的判定（console.deps.check_console_session），只问结论、不另写一份逻辑。
    payload, _reason = check_console_session(request)
    settings = get_settings(request)
    secret = await _get_auth_setting(session, KEY_TOTP_SECRET)
    role = "admin"
    username = "admin"
    display_name = "管理员"
    permissions: list[str] = ["dss", "wall", "transfers", "backup", "updates", "audit"]
    authenticated = payload is not None
    if payload is not None and str(payload.get("role") or "admin") != "admin":
        from ..core.models import ConsoleUser  # noqa: PLC0415
        from .permissions import user_features, user_id_from_payload  # noqa: PLC0415

        uid = user_id_from_payload(payload)
        user = await session.get(ConsoleUser, uid) if uid is not None else None
        if user is None or int(user.enabled or 0) != 1 or int(payload.get("pv", 0) or 0) != int(user.token_version or 1):
            authenticated = False
        else:
            role = "user"
            username = user.username
            display_name = user.display_name or user.username
            permissions = user_features(user)
    return stamp(
        {
            "authenticated": authenticated,
            "totp_enabled": bool(secret is not None and role == "admin"),
            "role": role,
            "username": username,
            "display_name": display_name,
            "permissions": permissions,
            "version": resolve_version(),
            "console_host": settings.console_hosts[0] if settings.console_hosts else "",
            "base_urls": list(settings.base_urls),
        }
    )


@router.post("/totp/setup")
async def totp_setup(
    request: Request,
    session: AsyncSession = Depends(get_session),
    _admin: dict = Depends(require_admin),
) -> dict[str, Any]:
    secret = new_totp_secret()
    await audit.record(
        session,
        action=audit.ACTION_TOTP_ENABLE,
        ip=client_ip(request),
        detail={"stage": "setup"},
    )
    return stamp({"secret": secret, "uri": totp_uri(secret)})


@router.post("/totp/enable")
async def totp_enable(
    payload: dict[str, Any],
    request: Request,
    settings: Any = Depends(get_settings),
    session: AsyncSession = Depends(get_session),
    _admin: dict = Depends(require_admin),
) -> dict[str, Any]:
    secret = str(payload.get("secret") or "")
    code = str(payload.get("code") or "")
    # P1（2026-10 审查）：M2 注释声称"被盗会话无法单独开启 TOTP"，但原实现
    # 只需要已登录 + 自带 secret/验证码——攻击者用自己的 secret 开启后
    # bump 吊销所有者全部会话，所有者被永久锁死（无恢复码）。现在与
    # change_password 同样要求当前密码重认证。
    password = str(payload.get("password") or "")
    if not await _check_password(settings, session, password):
        await audit.record(
            session,
            action=audit.ACTION_TOTP_ENABLE,
            ip=client_ip(request),
            detail={"ok": False, "stage": "reauth"},
        )
        raise AppError.auth("密码不正确，已拒绝开启二次验证")
    if not verify_totp(secret, code):
        raise AppError.bad_request("验证码不正确，请检查手机时间")
    await bump_credential_version(request, session)
    await _put_auth_setting(session, KEY_TOTP_SECRET, secret)
    await audit.record(
        session,
        action=audit.ACTION_TOTP_ENABLE,
        ip=client_ip(request),
        detail={"stage": "enabled"},
    )
    return stamp({"ok": True, "message": "已开启二次验证"})


@router.post("/totp/disable")
async def totp_disable(
    payload: dict[str, Any],
    request: Request,
    session: AsyncSession = Depends(get_session),
    _admin: dict = Depends(require_admin),
) -> dict[str, Any]:
    secret = await _get_auth_setting(session, KEY_TOTP_SECRET)
    if secret is None:
        return stamp({"ok": True, "message": "二次验证本来就没有开启"})
    code = str(payload.get("code") or "")
    # P1（同 totp/enable）：关闭也要密码重认证——被劫持的会话不该能仅凭
    # 当前 TOTP 码（攻击者刚从屏幕上看到）就拆掉第二因子。
    password = str(payload.get("password") or "")
    if not await _check_password(get_settings(request), session, password):
        await audit.record(
            session,
            action=audit.ACTION_TOTP_DISABLE,
            ip=client_ip(request),
            detail={"ok": False, "stage": "reauth"},
        )
        raise AppError.auth("密码不正确，已拒绝关闭二次验证")
    if not verify_totp(secret, code):
        await audit.record(
            session,
            action=audit.ACTION_TOTP_DISABLE,
            ip=client_ip(request),
            detail={"ok": False},
        )
        raise AppError.bad_request("验证码不正确，已拒绝关闭")
    await bump_credential_version(request, session)
    await _put_auth_setting(session, KEY_TOTP_SECRET, None)
    await audit.record(
        session,
        action=audit.ACTION_TOTP_DISABLE,
        ip=client_ip(request),
        detail={"ok": True},
    )
    return stamp({"ok": True, "message": "已关闭二次验证"})


@router.post("/password")
async def change_password(
    payload: dict[str, Any],
    request: Request,
    response: Response,
    session: AsyncSession = Depends(get_session),
) -> dict[str, Any]:
    from .deps import check_console_session, require_console_access  # noqa: PLC0415

    # Admin keeps full password rotation (bumps global cred_version); a secondary
    # user may change their own password with current-password verification and
    # only revokes their own tokens (token_version bump).
    raw_payload, _ = check_console_session(request)
    if raw_payload is not None and str(raw_payload.get("role") or "admin") != "admin":
        user_payload = await require_console_access(request)
        from ..core.models import ConsoleUser  # noqa: PLC0415
        from .permissions import touch_user, user_id_from_payload  # noqa: PLC0415

        current_u = str(payload.get("current_password") or "")
        new_u = str(payload.get("new_password") or "")
        user = await session.get(ConsoleUser, user_id_from_payload(user_payload))
        if user is None or not await asyncio.to_thread(verify_password, current_u, user.password_hash):
            raise AppError.bad_request("当前密码不正确")
        if len(new_u) < 10:
            raise AppError.bad_request("新密码至少 10 位")
        if new_u == current_u:
            raise AppError.bad_request("新密码不能与当前密码相同")
        user.password_hash = await asyncio.to_thread(hash_password, new_u)
        user.token_version = int(user.token_version or 1) + 1
        touch_user(user)
        await session.commit()
        await audit.record(
            session, action=audit.ACTION_PASSWORD_CHANGE, ip=client_ip(request), detail={"role": "user"}
        )
        # Re-issue a fresh session so the user is not immediately logged out.
        settings_u = get_settings(request)
        token, _exp = issue_session(
            secret_key=settings_u.secret_key,
            ttl_minutes=settings_u.session_ttl_minutes,
            version=resolve_version(),
            actor=f"user:{user.id}",
            pwv=await load_credential_version(session),
            extra_claims={"role": "user", "uid": int(user.id), "pv": int(user.token_version)},
        )
        response.set_cookie(
            SESSION_COOKIE,
            token,
            max_age=settings_u.session_ttl_minutes * 60,
            httponly=True,
            secure=request.url.scheme == "https" or request.headers.get("x-forwarded-proto", "") == "https",
            samesite="strict",
            path="/",
        )
        return stamp({"ok": True, "message": "密码已更新", "token": token})

    await require_admin(request)
    settings = get_settings(request)
    current = str(payload.get("current_password") or "")
    new = str(payload.get("new_password") or "")
    if not await _check_password(settings, session, current):
        raise AppError.bad_request("当前密码不正确")
    if len(new) < 10:
        raise AppError.bad_request("新密码至少 10 位")
    if new == current:
        raise AppError.bad_request("新密码不能与当前密码相同")
    await _put_auth_setting(session, KEY_PASSWORD_HASH, await asyncio.to_thread(hash_password, new))
    # F15: revoke every session issued before this change.
    await bump_credential_version(request, session)
    await audit.record(session, action=audit.ACTION_PASSWORD_CHANGE, ip=client_ip(request))
    return stamp({"ok": True, "message": "密码已更新，所有旧会话已失效"})


# ``require_admin`` is imported from ``deps`` above; keep this module free of a
# second session/token decoder so the console has one auth path.
__all__ = [
    "KEY_CRED_VERSION",
    "KEY_PASSWORD_HASH",
    "KEY_TOTP_SECRET",
    "bump_credential_version",
    "load_credential_version",
    "router",
    "session_state",
]