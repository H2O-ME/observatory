"""控制授权：审计脱敏 + 安全桌面/采集受阻时 video=true 快速失败。

真机回归：SECURE_DESKTOP 下 snapshot.capabilities.control 仍为 True（Go 上报
capture.state=ok + session_state=SECURE_DESKTOP），授权返回 200 + WS ready，
但 Go 伴生截不到帧，观看端永远 0 画面。这里锁定：

* video=true 且 snapshot.capture 表明采不了帧 → 422 UNSUPPORTED（带 reason）；
* video=false 触控板模式完全不受影响；
* 正常桌面/可采集的锁屏画面 video=true 仍正常授权；
* 撤销授权的 audit detail 只记 token 前 8 位指纹，不落完整 token。
"""

from __future__ import annotations

import asyncio
from types import SimpleNamespace

import pytest

from observatory.console import control
from observatory.console import devices as devices_mod
from observatory.core.errors import AppError

pytestmark = pytest.mark.unit


class _Store:
    async def effective(self, session, device_settings):  # noqa: ARG002
        return {
            "control_enabled": True,
            "control_fps": 8,
            "control_quality": 40,
            "control_max_width": 1024,
        }


def _request(links=None):
    settings = SimpleNamespace(base_urls=["https://a.example.test"], trust_forwarded_for=False)
    state = SimpleNamespace(settings=settings, links=links if links is not None else {})
    return SimpleNamespace(
        app=SimpleNamespace(state=state),
        headers={},
        client=SimpleNamespace(host="127.0.0.1"),
    )


def _device(uid="OBS-HOST"):
    return SimpleNamespace(id=1, uid=uid, settings={}, agent_impl="python")


def _snapshot(*, state="online", capture=None, reason="实时链路已连接", control_cap=True, input_cap=True):
    return {
        "state": state,
        "transport": "ws",
        "reason": reason,
        "previous": "none",
        "video": None,
        "capabilities": {
            "control": control_cap,
            "control_input": input_cap,
            "files": True,
            "screenshot": True,
            "timeline": True,
            "update": False,
            "uninstall": True,
        },
        "capture": capture,
    }


def _prepare(monkeypatch, snapshot, *, target=None):
    device = _device()
    target = target or SimpleNamespace(id=2, uid="OBS-HOST-G")

    async def _fake_load_device(session, uid):  # noqa: ARG001
        return device

    async def _fake_resolve(session, dev, feature, *, capability=None):  # noqa: ARG001
        return target, snapshot

    async def _fake_host_family(session, dev):  # noqa: ARG001
        return {device.id, target.id}

    async def _fake_revoke(app, device_id, **kwargs):  # noqa: ARG001
        return 0

    async def _fake_watchdog(app, grant):  # noqa: ARG001
        return None

    async def _fake_audit(*args, **kwargs):
        return None

    async def _fake_no_companion(session, host):  # noqa: ARG001
        return None

    monkeypatch.setattr(devices_mod, "_go_companion_device", _fake_no_companion)
    monkeypatch.setattr(control, "_load_device", _fake_load_device)
    monkeypatch.setattr(devices_mod, "resolve_feature_target", _fake_resolve)
    monkeypatch.setattr(control, "store", lambda: _Store())
    monkeypatch.setattr(control, "host_family_ids", _fake_host_family)
    monkeypatch.setattr(control, "revoke_device_grants", _fake_revoke)
    monkeypatch.setattr(control, "_grant_ttl_watchdog", _fake_watchdog)
    monkeypatch.setattr(control.audit, "record", _fake_audit)
    return device, target


def _grant(payload):
    return asyncio.run(
        control.create_control_grant(
            "OBS-HOST",
            payload,
            _request(links={2: SimpleNamespace()}),
            session=object(),
            _admin={},
        )
    )


def test_secure_desktop_video_grant_fails_fast_with_422(monkeypatch) -> None:
    snapshot = _snapshot(
        capture={
            "state": "ok",
            "reason": "",
            "session_state": "SECURE_DESKTOP",
            "desktop": "Winlogon",
            "backend": "gdi",
            "session_id": 2,
            "error_kind": "secure_desktop",
            "at_ms": 1,
        }
    )
    _prepare(monkeypatch, snapshot)
    with pytest.raises(AppError) as excinfo:
        _grant({"confirm": True, "ttl_s": 60, "video": True})
    assert excinfo.value.code.value == "UNSUPPORTED"
    assert excinfo.value.http_status == 422
    assert "安全桌面" in excinfo.value.message


def test_secure_desktop_video_grant_keeps_snapshot_reason(monkeypatch) -> None:
    snapshot = _snapshot(
        reason="安全桌面阻止屏幕采集",
        capture={"state": "ok", "reason": "", "session_state": "SECURE_DESKTOP", "at_ms": 1},
    )
    _prepare(monkeypatch, snapshot)
    with pytest.raises(AppError) as excinfo:
        _grant({"confirm": True, "ttl_s": 60, "video": True})
    assert excinfo.value.http_status == 422
    assert excinfo.value.message == "安全桌面阻止屏幕采集"


def test_blocked_capture_video_grant_fails_even_if_capability_true(monkeypatch) -> None:
    """能力位即使因折叠/自定义 snapshot 为 true，capture.state=blocked 也必须 422。"""

    snapshot = _snapshot(
        reason="抓屏失败：BitBlt 失败",
        capture={"state": "blocked", "reason": "抓屏失败：BitBlt 失败", "at_ms": 1},
    )
    _prepare(monkeypatch, snapshot)
    with pytest.raises(AppError) as excinfo:
        _grant({"confirm": True, "ttl_s": 60, "video": True})
    assert excinfo.value.http_status == 422
    assert "BitBlt" in excinfo.value.message


def test_disabled_capture_reported_as_starting_fails_video_grant(monkeypatch) -> None:
    """Python worker 上报 disabled(采集已关闭) 被汇总成 starting 时不得放行 video=true。"""

    snapshot = _snapshot(
        capture={"state": "starting", "reason": "采集已关闭", "at_ms": 1}
    )
    _prepare(monkeypatch, snapshot)
    with pytest.raises(AppError) as excinfo:
        _grant({"confirm": True, "ttl_s": 60, "video": True})
    assert excinfo.value.http_status == 422
    assert "采集已关闭" in excinfo.value.message


def test_companion_secure_desktop_blocks_host_fallback_video_grant(monkeypatch) -> None:
    """真机回归：Go 伴生报 SECURE_DESKTOP 时 resolve 回退到 host(starting/采集已关闭)，video=true 仍须 422。"""

    host_snap = _snapshot(
        capture={"state": "starting", "reason": "采屏启动中", "at_ms": 1},
        control_cap=True,
    )
    _prepare(monkeypatch, host_snap)
    comp_snap = _snapshot(
        state="online",
        capture={
            "state": "blocked",
            "reason": "采屏失败：GDI BitBlt 失败",
            "session_state": "SECURE_DESKTOP",
            "error_kind": "secure_desktop",
            "at_ms": 1,
        },
        control_cap=False,
    )

    async def _fake_companion(session, host):  # noqa: ARG001
        return SimpleNamespace(id=2, uid="OBS-HOST-G"), {}, comp_snap

    monkeypatch.setattr(devices_mod, "_go_companion_device", _fake_companion)
    with pytest.raises(AppError) as excinfo:
        _grant({"confirm": True, "ttl_s": 60, "video": True})
    assert excinfo.value.http_status == 422


def test_secure_desktop_touchpad_mode_still_allowed(monkeypatch) -> None:
    """video=false 只注入输入，不受采屏受阻影响。"""

    snapshot = _snapshot(
        capture={"state": "ok", "reason": "", "session_state": "SECURE_DESKTOP", "at_ms": 1}
    )
    _, target = _prepare(monkeypatch, snapshot)
    result = _grant({"confirm": True, "ttl_s": 60, "video": False})
    try:
        assert result["video"] is False
        grant = control.SESSIONS.get(result["token"])
        assert grant is not None
        assert grant.video is False
        assert grant.agent_device_id == target.id
    finally:
        control.SESSIONS.remove(result["token"])


def test_normal_desktop_video_grant_still_succeeds(monkeypatch) -> None:
    snapshot = _snapshot(
        capture={
            "state": "ok",
            "reason": "",
            "session_state": "ACTIVE",
            "desktop": "Default",
            "error_kind": "",
            "at_ms": 1,
        }
    )
    _, target = _prepare(monkeypatch, snapshot)
    result = _grant({"confirm": True, "ttl_s": 60, "video": True})
    try:
        assert result["video"] is True
        assert result["ws_path"] == "/api/v1/devices/OBS-HOST/control"
        grant = control.SESSIONS.get(result["token"])
        assert grant is not None and grant.agent_device_id == target.id
    finally:
        control.SESSIONS.remove(result["token"])


def test_locked_screen_with_capture_ok_video_grant_still_succeeds(monkeypatch) -> None:
    """锁屏画面可采集（state=ok + session_state=LOCKED）不应被误杀。"""

    snapshot = _snapshot(
        capture={
            "state": "ok",
            "reason": "",
            "session_state": "LOCKED",
            "desktop": "Winlogon",
            "error_kind": "",
            "at_ms": 1,
        }
    )
    _prepare(monkeypatch, snapshot)
    result = _grant({"confirm": True, "ttl_s": 60, "video": True})
    try:
        assert result["video"] is True
    finally:
        control.SESSIONS.remove(result["token"])


def test_revoke_control_grant_audit_detail_has_only_token_hint(monkeypatch) -> None:
    token = "grant-" + "a" * 32 + "-tail"
    recorded: dict = {}

    async def _fake_load_device(session, uid):  # noqa: ARG001
        return _device(uid)

    async def _fake_stop(request, grant, **kwargs):  # noqa: ARG001
        return None

    async def _fake_record(session, **kwargs):  # noqa: ARG001
        recorded.update(kwargs)

    monkeypatch.setattr(control, "_load_device", _fake_load_device)
    monkeypatch.setattr(control.SESSIONS, "get", lambda *args, **kwargs: SimpleNamespace())
    monkeypatch.setattr(control, "stop_grant", _fake_stop)
    monkeypatch.setattr(control.audit, "record", _fake_record)

    result = asyncio.run(
        control.revoke_control_grant("OBS-HOST", token, _request(), session=object(), _admin={})
    )
    assert result["ok"] is True
    detail = recorded["detail"]
    assert detail == {"stage": "revoked", "token_hint": token[:8]}
    assert token not in repr(recorded)
    assert "token" not in detail
