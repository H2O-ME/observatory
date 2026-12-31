"""锁屏/登录界面采集、后端元数据透传与服务端能力位契约（0.3.56）。"""

from __future__ import annotations

from types import SimpleNamespace
from typing import Any

import pytest

from observatory import presence as presence_mod
from observatory.console.enroll import _clean_capture
from observatory.console.go_runtime import _apply_capture_runtime_knobs
from observatory.core.capture_health import clean_capture_extra
from observatory.core.settings_spec import AGENT_VISIBLE_KEYS, SettingsError, agent_view, normalize
from observatory.link.agent_state import _merge_sysinfo_report
from observatory.presence import DeviceState, PresenceContext

pytestmark = pytest.mark.unit

NOW = 1_000_000_000_000


class FixedClock:
    def now_ms(self) -> int:
        return NOW


class FakeSession:
    def __init__(self, carrier: str, last_seen_ms: int) -> None:
        self.carrier = carrier
        self.last_seen_ms = last_seen_ms
        self.connected_at_ms = last_seen_ms
        self.protocol = 3


class FakeRegistry:
    def __init__(self, sessions: dict[int, FakeSession]) -> None:
        self._sessions = sessions

    def get(self, device_id: int) -> FakeSession | None:
        return self._sessions.get(int(device_id))


def _go_device(capture: dict[str, Any] | None, settings: dict[str, Any] | None = None) -> DeviceState:
    return DeviceState(
        device_id=1,
        uid="OBS-LOCKTEST",
        last_seen_ms=NOW - 1_000,
        agent_version="0.3.56",
        agent_impl="go",
        settings=settings or {},
        capture=capture,
    )


def _ctx() -> PresenceContext:
    settings = presence_mod.Settings()
    return PresenceContext(settings=settings, registry=FakeRegistry({1: FakeSession("ws", NOW - 500)}), clock=FixedClock())


def test_capture_extra_sanitizes_untrusted_fields() -> None:
    out = clean_capture_extra(
        {
            "session_state": "locked",
            "desktop": "Winlogon",
            "backend": "DXGI",
            "session_id": "3",
            "error_kind": "secure_desktop",
        }
    )
    assert out == {
        "session_state": "LOCKED",
        "desktop": "Winlogon",
        "backend": "dxgi",
        "session_id": 3,
        "error_kind": "secure_desktop",
    }
    bad = clean_capture_extra(
        {"session_state": "<script>", "backend": "cuda", "session_id": -5, "desktop": "x" * 100}
    )
    assert bad["session_state"] == ""
    assert bad["backend"] == ""
    assert bad["session_id"] == 0
    assert len(bad["desktop"]) == 60


def test_ingest_paths_keep_session_metadata() -> None:
    raw = {
        "state": "ok",
        "reason": "",
        "sessions": 1,
        "workers": ["1"],
        "at_ms": NOW,
        "session_state": "LOCKED",
        "desktop": "Winlogon",
        "backend": "gdi",
        "session_id": 4,
        "error_kind": "",
    }
    cleaned = _clean_capture(raw)
    assert cleaned is not None
    assert cleaned["session_state"] == "LOCKED"
    assert cleaned["desktop"] == "Winlogon"
    assert cleaned["backend"] == "gdi"
    assert cleaned["session_id"] == 4

    dev = SimpleNamespace(uid="OBS-X", sysinfo={}, settings={}, device_id=1)
    _merge_sysinfo_report(dev, {"state": {"capture": raw}})
    stored = dev.sysinfo["capture"]
    assert stored["session_state"] == "LOCKED"
    assert stored["desktop"] == "Winlogon"
    assert stored["backend"] == "gdi"
    assert stored["session_id"] == 4


def test_locked_screen_with_capture_ok_keeps_full_capabilities() -> None:
    snap = _ctx().snapshot(
        _go_device(
            {
                "state": "ok",
                "reason": "",
                "at_ms": NOW,
                "session_state": "LOCKED",
                "desktop": "Winlogon",
                "backend": "gdi",
                "session_id": 2,
                "error_kind": "",
            }
        )
    )
    caps = snap["capabilities"]
    assert snap["capture"]["session_state"] == "LOCKED"
    assert snap["capture"]["desktop"] == "Winlogon"
    assert snap["capture"]["backend"] == "gdi"
    assert caps["screenshot"] is True
    assert caps["control"] is True
    assert caps["control_input"] is True
    assert "锁屏" not in snap["reason"] or snap["reason"] == "实时链路已连接"


def test_logon_ui_screen_keeps_full_capabilities_for_go() -> None:
    snap = _ctx().snapshot(
        _go_device(
            {
                "state": "ok",
                "at_ms": NOW,
                "session_state": "LOGON_UI",
                "desktop": "Winlogon",
                "backend": "gdi",
                "session_id": 1,
            }
        )
    )
    assert snap["capabilities"]["screenshot"] is True
    assert snap["capabilities"]["control"] is True


def test_locked_state_policy_off_keeps_input_only_unlock() -> None:
    snap = _ctx().snapshot(
        _go_device(
            {
                "state": "locked",
                "reason": "锁屏/安全桌面采集已被策略关闭",
                "at_ms": NOW,
                "session_state": "LOCKED",
                "desktop": "Winlogon",
                "backend": "gdi",
                "session_id": 2,
                "error_kind": "disabled_by_policy",
            }
        )
    )
    caps = snap["capabilities"]
    assert caps["screenshot"] is False
    assert caps["control"] is False
    assert caps["control_input"] is True, "策略关闭锁屏采屏时仍应允许仅输入远程解锁"
    assert "采屏进程未运行" not in snap["reason"]
    assert "锁屏" in snap["reason"]


def test_lockscreen_setting_off_blocks_even_stale_ok_report() -> None:
    snap = _ctx().snapshot(
        _go_device(
            {"state": "ok", "at_ms": NOW, "session_state": "LOCKED", "desktop": "Winlogon"},
            settings={"lockscreen_capture_enabled": False},
        )
    )
    assert snap["capabilities"]["screenshot"] is False
    assert snap["capabilities"]["control"] is False
    assert snap["capabilities"]["control_input"] is True


def test_lockscreen_setting_off_blocks_secure_desktop_video_but_keeps_input() -> None:
    """安全桌面同样受「锁屏画面采集」开关约束：关闭时只保留仅输入触控板。"""

    snap = _ctx().snapshot(
        _go_device(
            {"state": "ok", "at_ms": NOW, "session_state": "SECURE_DESKTOP", "desktop": "Winlogon"},
            settings={"lockscreen_capture_enabled": False},
        )
    )
    assert snap["capabilities"]["screenshot"] is False
    assert snap["capabilities"]["control"] is False
    assert snap["capabilities"]["control_input"] is True


def test_blocked_reason_is_not_fake_process_down_message() -> None:
    snap = _ctx().snapshot(
        _go_device(
            {
                "state": "blocked",
                "reason": "抓屏失败: BitBlt 失败",
                "at_ms": NOW,
                "session_state": "ACTIVE",
                "desktop": "Default",
                "backend": "gdi",
                "error_kind": "bitblt",
            }
        )
    )
    assert snap["capabilities"]["screenshot"] is False
    assert snap["capabilities"]["control_input"] is True
    assert "采屏进程未运行" not in snap["reason"]
    assert "BitBlt" in snap["reason"]

    # reason 为空时也不能再说「采屏进程未运行」。
    snap2 = _ctx().snapshot(
        _go_device({"state": "blocked", "reason": "", "at_ms": NOW})
    )
    assert "采屏进程未运行" not in snap2["reason"]


def test_settings_specs_for_capture_backend_and_lockscreen() -> None:
    from observatory.core.settings_spec import normalize as norm

    assert "lockscreen_capture_enabled" in AGENT_VISIBLE_KEYS
    assert "capture_backend" in AGENT_VISIBLE_KEYS
    assert "auto_unlock_enabled" in AGENT_VISIBLE_KEYS
    view = agent_view(
        {
            "lockscreen_capture_enabled": True,
            "capture_backend": "auto",
            "auto_unlock_enabled": True,
            "api_key": "secret",
        }
    )
    assert view == {"lockscreen_capture_enabled": True, "capture_backend": "auto", "auto_unlock_enabled": True}

    assert norm("lockscreen_capture_enabled", True) is True
    assert norm("auto_unlock_enabled", False) is False
    assert norm("capture_backend", "dxgi") == "dxgi"
    assert norm("capture_backend", "gdi") == "gdi"
    with pytest.raises(SettingsError):
        normalize("capture_backend", "vnc")

    safe: dict[str, Any] = {"capture_backend": "bogus", "lockscreen_capture_enabled": False}
    _apply_capture_runtime_knobs(safe)
    assert safe == {"capture_backend": "auto", "lockscreen_capture_enabled": False, "auto_unlock_enabled": True}
