"""Sanitizers for the session/desktop/backend fields of reported capture health.

0.3.56 起 Go 受控端在 ``state.capture`` 额外上报会话/输入桌面/采集后端信息。
本模块是唯一的白名单与类型清洗处，供两条写入路径（``link/agent_state.py`` 心跳合并、
``console/enroll.py`` 注册清洗）与读取投影（``presence.py``）共用，防止三处白名单漂移。
"""

from __future__ import annotations

from collections.abc import Mapping
from typing import Any

#: 会话/输入桌面细分状态（与 agent-go internal/session/state.go 对齐）。
CAPTURE_SESSION_STATES: frozenset[str] = frozenset(
    {"ACTIVE", "LOCKED", "LOGON_UI", "SECURE_DESKTOP", "DISCONNECTED", "NO_SESSION"}
)

#: 已知的实际采屏后端标识（``auto`` 只是配置偏好，不会作为实际后端上报）。
CAPTURE_BACKEND_NAMES: frozenset[str] = frozenset({"dxgi", "gdi"})


def clean_capture_extra(raw: Mapping[str, Any]) -> dict[str, Any]:
    """Return sanitized optional capture metadata fields (all keys always present)."""

    session_state = str(raw.get("session_state") or "").strip().upper()[:30]
    if session_state not in CAPTURE_SESSION_STATES:
        session_state = ""

    backend = str(raw.get("backend") or "").strip().lower()[:20]
    if backend not in CAPTURE_BACKEND_NAMES:
        backend = ""

    try:
        session_id = int(raw.get("session_id") or 0)
    except (TypeError, ValueError):
        session_id = 0
    if session_id < 0 or session_id > 0xFFFFFFFF:
        session_id = 0

    return {
        "session_state": session_state,
        "desktop": str(raw.get("desktop") or "").strip()[:60],
        "backend": backend,
        "session_id": session_id,
        "error_kind": str(raw.get("error_kind") or "").strip()[:40],
    }


__all__ = ["CAPTURE_BACKEND_NAMES", "CAPTURE_SESSION_STATES", "clean_capture_extra"]
