"""A3：控制授权必须有本地 TTL 租约、严格 session 匹配、统一按键释放。

审计结论（交叉确认过的真机现象）：
* 服务端下发 ``ttl_s``，受控端转发时丢弃 → 本地没有到期机制，丢一条 stop 就无限期控制；
* 输入不校验当前 session → 任意 stop 会停掉别人的流；
* ``tasks/input.py`` 没有"已按下键"状态，stop/断链都不释放 → 实测卡键（Ctrl、鼠标左键）。
"""

from __future__ import annotations

import asyncio

import pytest

pytestmark = pytest.mark.unit


# ------------------------------------------------------------- 输入账本 ---
def test_input_state_tracks_pressed_keys() -> None:
    from observatory_agent.tasks.input import InputState  # noqa: PLC0415

    state = InputState()
    state.key_down(0x11)  # CTRL
    state.key_down(0x41)  # A
    assert state.snapshot() == ((0x11, 0x41), ())
    state.key_up(0x41)
    assert state.snapshot() == ((0x11,), ())


def test_input_state_tracks_mouse_buttons() -> None:
    from observatory_agent.tasks.input import InputState  # noqa: PLC0415

    state = InputState()
    state.button_down(1)
    state.button_down(2)
    state.button_up(1)
    assert state.snapshot() == ((), (2,))


def test_release_all_emits_keyup_and_mouseup() -> None:
    """``release_all`` 必须对每个按住的键发 KEYUP、每个按钮发对应 UP 标志。"""

    from observatory_agent.tasks import input as input_module  # noqa: PLC0415

    state = input_module.InputState()
    state.key_down(0x11)
    state.key_down(0x0D)
    state.button_down(1)
    state.button_down(3)

    sent: list[tuple] = []

    def sender(events):
        sent.append(events)
        return True

    released = state.release_all(sender=sender)
    assert released == 4
    assert state.snapshot() == ((), ()), "成功释放后账本必须清空"

    # 两个键 + 两个按钮 = 4 次单事件注入
    assert len(sent) == 4
    key_flags = [events[0].union.ki.dwFlags for events in sent[:2]]
    for flags in key_flags:
        assert flags & input_module.KEYEVENTF_KEYUP
    mouse_flags = [events[0].union.mi.dwFlags for events in sent[2:]]
    assert mouse_flags[0] == input_module.MOUSEEVENTF_LEFTUP
    assert mouse_flags[1] == input_module.MOUSEEVENTF_MIDDLEUP


def test_release_all_keeps_failed_releases_for_retry() -> None:
    """释放失败时**保留**账本：宁可多抬一次，也不能漏掉一个还按着的键。"""

    from observatory_agent.tasks.input import InputState  # noqa: PLC0415

    state = InputState()
    state.key_down(0x11)
    assert state.release_all(sender=lambda events: False) == 0
    assert state.snapshot() == ((0x11,), ()), "失败的释放必须留待下次重试"
    assert state.release_all(sender=lambda events: True) == 1
    assert state.snapshot() == ((), ())


def test_handle_event_records_and_releases() -> None:
    """``handle_event`` 走真实注入路径时也要记账（用 test double 替换注入函数）。"""

    from observatory_agent.tasks import input as input_module  # noqa: PLC0415

    state = input_module.InputState()
    original = input_module.key_event
    try:
        input_module.key_event = lambda vk, down: True  # type: ignore[assignment]
        assert input_module.handle_event({"kind": "key", "code": 0x11, "down": True}, state=state)
        assert state.snapshot() == ((0x11,), ())
        assert input_module.handle_event({"kind": "key", "code": 0x11, "down": False}, state=state)
        assert state.snapshot() == ((), ())
    finally:
        input_module.key_event = original  # type: ignore[assignment]


# ------------------------------------------------------- 服务端控制租约 ---
class _FakePipe:
    def __init__(self) -> None:
        self.sent: list[dict] = []

    def connected(self):  # pragma: no cover - 只是满足 API
        raise AssertionError("not used")

    def send(self, envelope, payload: bytes = b"") -> None:
        self.sent.append(envelope.body_dict)


def _service_runtime_with_pipe(pipe):
    from observatory_agent.core import runtime as runtime_module  # noqa: PLC0415

    runtime = runtime_module.ServiceRuntime(service_mode=False)
    runtime._pipes[3] = pipe  # noqa: SLF001 - 直接构造最小现场
    runtime._pipes[3].connected = type("E", (), {"is_set": lambda self: True})()  # noqa: SLF001
    runtime._select_target = lambda: 3  # type: ignore[method-assign] # noqa: SLF001
    return runtime


def test_control_start_stores_lease_with_ttl() -> None:
    pipe = _FakePipe()
    runtime = _service_runtime_with_pipe(pipe)

    asyncio.run(runtime._forward_control({"session": "tok-1", "action": "start", "fps": 8, "ttl_s": 45}))

    lease = runtime._controls["tok-1"]  # noqa: SLF001
    # 45s 的 TTL 必须真的变成租约（旧实现直接把它丢掉了）。
    remaining = lease.remaining_ms(asyncio.get_event_loop().time() if False else runtime._control_clock())  # noqa: SLF001
    assert 40_000 <= remaining <= 45_000
    assert pipe.sent[-1]["action"] == "start"
    assert pipe.sent[-1]["lease_ms"] > 0, "worker 需要剩余量来执行自己的到期检查"


def test_control_input_from_other_session_is_dropped() -> None:
    """A3：非当前 session 的输入必须丢弃，且不影响现有流。"""

    pipe = _FakePipe()
    runtime = _service_runtime_with_pipe(pipe)
    asyncio.run(runtime._forward_control({"session": "tok-1", "action": "start", "fps": 8, "ttl_s": 60}))
    before = len(pipe.sent)

    asyncio.run(
        runtime._forward_control({"session": "tok-OTHER", "action": "input", "ev": {"kind": "key", "code": 65}})
    )
    assert len(pipe.sent) == before, "外来输入不得转发给 worker"
    assert "tok-1" in runtime._controls  # noqa: SLF001


def test_control_stop_from_other_session_does_not_end_current() -> None:
    """A3：旧实现对**任意** stop 都停流；现在只停匹配的那个会话。"""

    pipe = _FakePipe()
    runtime = _service_runtime_with_pipe(pipe)
    asyncio.run(runtime._forward_control({"session": "tok-1", "action": "start", "fps": 8, "ttl_s": 60}))

    asyncio.run(runtime._forward_control({"session": "tok-OTHER", "action": "stop"}))
    assert "tok-1" in runtime._controls  # noqa: SLF001 - 别人的 stop 不能清我们的租约

    asyncio.run(runtime._forward_control({"session": "tok-1", "action": "stop"}))
    assert "tok-1" not in runtime._controls  # noqa: SLF001


def test_control_lease_expires_locally_without_stop() -> None:
    """本地 TTL：即使一条 stop 都没收到，租约也必须到期被收割。"""

    from observatory_agent.core import runtime as runtime_module  # noqa: PLC0415

    pipe = _FakePipe()
    runtime = _service_runtime_with_pipe(pipe)
    now = runtime._control_clock()  # noqa: SLF001
    runtime._controls["tok-ttl"] = runtime_module.ControlLease(  # noqa: SLF001
        token="tok-ttl", session_id=3, expires_at=now - 0.5
    )
    expired = runtime._expire_control_leases(now)  # noqa: SLF001
    assert expired == ["tok-ttl"]
    assert runtime._controls == {}  # noqa: SLF001


def test_control_lease_uses_monotonic_not_wall_clock() -> None:
    """租约时钟必须是 loop.time()（单调），墙钟跳变不能延长/掐断控制。"""

    import time as time_module  # noqa: PLC0415

    pipe = _FakePipe()
    runtime = _service_runtime_with_pipe(pipe)
    asyncio.run(runtime._forward_control({"session": "tok-mono", "action": "start", "ttl_s": 60}))
    lease = runtime._controls["tok-mono"]  # noqa: SLF001
    assert lease.expires_at < time_module.time() + 10, "不能用墙钟秒数当截止时刻"
    assert lease.expires_at >= time_module.monotonic(), "应当基于单调时钟"


def test_lease_seconds_clamps_extremes() -> None:
    from observatory_agent.core.runtime import (  # noqa: PLC0415
        CONTROL_TTL_DEFAULT_S,
        CONTROL_TTL_MAX_S,
        CONTROL_TTL_MIN_S,
        ServiceRuntime,
    )

    assert ServiceRuntime._lease_seconds(0) == CONTROL_TTL_DEFAULT_S  # noqa: SLF001
    assert ServiceRuntime._lease_seconds("garbage") == CONTROL_TTL_DEFAULT_S  # noqa: SLF001
    assert ServiceRuntime._lease_seconds(1) == CONTROL_TTL_MIN_S  # noqa: SLF001
    assert ServiceRuntime._lease_seconds(10**9) == CONTROL_TTL_MAX_S  # noqa: SLF001
    assert ServiceRuntime._lease_seconds(600) == 600  # noqa: SLF001


def test_control_pins_session_for_lease_lifetime() -> None:
    """租约建立后输入必须钉在同一会话：会话表变化不能把画面与输入拆到两个桌面。"""

    pipe_a = _FakePipe()
    runtime = _service_runtime_with_pipe(pipe_a)
    asyncio.run(runtime._forward_control({"session": "tok-a", "action": "start", "fps": 8, "ttl_s": 60}))
    assert runtime._controls["tok-a"].session_id == 3  # noqa: SLF001

    # 模拟会话表变化：目标会话改成 5，且 5 也有管道。
    pipe_b = _FakePipe()
    runtime._pipes[5] = pipe_b  # noqa: SLF001
    pipe_b.connected = type("E", (), {"is_set": lambda self: True})()
    runtime._select_target = lambda: 5  # type: ignore[method-assign] # noqa: SLF001

    sent_before = len(pipe_a.sent)
    asyncio.run(runtime._forward_control({"session": "tok-a", "action": "input", "ev": {"kind": "key", "code": 65}}))
    assert len(pipe_a.sent) == sent_before + 1, "输入必须继续发往租约钉住的会话 3"
    assert pipe_b.sent == [], "不能漂移到新目标会话"


# ------------------------------------------------------- worker 控制清理 ---
class _FakeEngine:
    def __init__(self) -> None:
        self.control_active = None

    def set_control_active(self, active: bool) -> None:
        self.control_active = active

    def capture_control_frame(self, *, session_id: int, quality: int):  # pragma: no cover
        raise AssertionError("测试里不应真的截图")


def _worker():
    from observatory_agent.core.runtime import WorkerRuntime  # noqa: PLC0415

    worker = WorkerRuntime(session_id=7)
    worker._engine = _FakeEngine()  # noqa: SLF001
    return worker


def test_worker_cleanup_releases_pressed_keys() -> None:
    """stop / TTL / 断链统一走 ``_cleanup_control``，它必须抬起所有按键。"""

    worker = _worker()
    released: list[int] = []

    def fake_release() -> int:
        released.append(1)
        return 3

    worker._input_state.release_all = fake_release  # type: ignore[method-assign] # noqa: SLF001
    worker._control_session = "tok"  # noqa: SLF001
    worker._cleanup_control(reason="stop:stop", notify=False)  # noqa: SLF001
    assert released == [1]
    assert worker._control_session == ""  # noqa: SLF001
    assert worker._engine.control_active is False  # type: ignore[union-attr]


def test_worker_rejects_input_from_stale_session() -> None:
    worker = _worker()
    worker._control_session = "tok-current"  # noqa: SLF001
    calls: list[dict] = []
    original = worker._input_state  # noqa: SLF001

    class _Spy:
        def release_all(self) -> int:
            calls.append({"release": True})
            return 0

    worker._input_state = _Spy()  # type: ignore[assignment] # noqa: SLF001
    try:
        # 过期会话的输入：不应注入、不应影响现有流。
        worker._handle_control({"action": "input", "session": "tok-stale", "ev": {"kind": "key", "code": 65}})
        assert calls == []
        assert worker._control_session == "tok-current"  # noqa: SLF001
    finally:
        worker._input_state = original  # type: ignore[assignment] # noqa: SLF001


def test_worker_stop_from_stale_session_keeps_current_stream() -> None:
    worker = _worker()
    worker._control_session = "tok-current"  # noqa: SLF001
    worker._handle_control({"action": "stop", "session": "tok-stale"})
    assert worker._control_session == "tok-current"  # noqa: SLF001


def test_worker_stop_without_session_keeps_current_stream() -> None:
    """畸形 stop（没有 session）也不能停掉活跃流；租约到期会兜底。"""

    worker = _worker()
    worker._control_session = "tok-current"  # noqa: SLF001
    worker._handle_control({"action": "stop"})
    assert worker._control_session == "tok-current"  # noqa: SLF001


def test_worker_lease_expiry_stops_and_releases() -> None:
    """worker 自己也要执行租约到期（服务端 stop 丢了也能自清）。"""

    import time as time_module  # noqa: PLC0415

    worker = _worker()
    worker._control_session = "tok-expired"  # noqa: SLF001
    worker._control_deadline = time_module.monotonic() - 1  # noqa: SLF001
    released: list[int] = []
    worker._input_state.release_all = lambda: released.append(1) or 2  # type: ignore[method-assign,func-returns-value] # noqa: SLF001
    worker._handle_control({"action": "input", "session": "tok-expired", "ev": {"kind": "key", "code": 65}})
    assert released == [1]
    assert worker._control_session == ""  # noqa: SLF001


def test_worker_shutdown_releases_inputs() -> None:
    worker = _worker()
    worker._control_session = "tok"  # noqa: SLF001
    released: list[int] = []
    worker._input_state.release_all = lambda: released.append(1) or 0  # type: ignore[method-assign,func-returns-value] # noqa: SLF001
    worker._shutdown()  # noqa: SLF001
    assert released == [1], "worker 退出（管道断开/注销）也必须释放按键"


# ------------------------------------------------ 0.3.27 stop 后残余控制帧 ---
def test_stale_worker_control_frames_are_dropped_after_stop() -> None:
    """服务进程只转发仍在租约表里的 session 的控制帧。

    真机事故：stop 处理后 worker 采集线程还会多跑几帧，旧实现继续把它们写进
    WS；慢上行下写缓冲打满，整条 WS 以 code=0 断开、设备降级 HTTP。
    """

    from observatory_agent.core import runtime as runtime_module  # noqa: PLC0415

    class _FakeLink:
        def __init__(self) -> None:
            self.sent: list[tuple[str, bytes, int | None]] = []

        async def send_control_frame(self, session: str, payload: bytes, *, ts_ms: int | None = None) -> bool:
            self.sent.append((session, payload, ts_ms))
            return True

    runtime = runtime_module.ServiceRuntime(service_mode=False)
    link = _FakeLink()
    runtime._link = link  # noqa: SLF001
    runtime._controls.clear()  # noqa: SLF001

    asyncio.run(runtime._on_worker_ctrl({"session": "tok-ended", "ts_ms": 1}, b"stale"))  # noqa: SLF001
    assert link.sent == [], "租约已结束的 worker 控制帧不得进入链路"

    runtime._controls["tok-live"] = object()  # type: ignore[assignment] # noqa: SLF001
    asyncio.run(runtime._on_worker_ctrl({"session": "tok-live", "ts_ms": 2}, b"live"))  # noqa: SLF001
    assert link.sent == [("tok-live", b"live", 2)]


def test_lease_end_drops_queued_control_frames() -> None:
    """stop/TTL 结束租约时必须清掉链路里排队未发的控制帧。"""

    from observatory_agent.core import runtime as runtime_module  # noqa: PLC0415

    class _FakeLink:
        def __init__(self) -> None:
            self.dropped: list[str] = []

        def drop_control_frames(self, token: str) -> None:
            self.dropped.append(token)

    runtime = runtime_module.ServiceRuntime(service_mode=False)
    link = _FakeLink()
    runtime._link = link  # noqa: SLF001
    runtime._controls["tok-live"] = object()  # type: ignore[assignment] # noqa: SLF001

    runtime._drop_control_lease("tok-live", reason="stop")  # noqa: SLF001
    assert link.dropped == ["tok-live"]


def test_worker_does_not_pipe_control_frames_without_session() -> None:
    """worker 清理后 _control_session 已空：残余帧不再写管道。"""

    from types import SimpleNamespace  # noqa: PLC0415

    class _Pipe:
        def __init__(self) -> None:
            self.sent: list[dict] = []

        def send(self, header: dict, payload: bytes = b"") -> None:
            self.sent.append(header)

    worker = _worker()
    pipe = _Pipe()
    worker._pipe = pipe  # noqa: SLF001
    frame = SimpleNamespace(device_ts_ms=1, payload=b"x", width=1, height=1, kind="screen", score=0)

    worker._control_session = ""  # noqa: SLF001
    worker._send_control_frame(frame)  # noqa: SLF001
    assert pipe.sent == []

    worker._control_session = "tok-live"  # noqa: SLF001
    worker._send_control_frame(frame)  # noqa: SLF001
    assert pipe.sent and pipe.sent[0]["session"] == "tok-live"


# ------------------------------------------------ 0.3.29 触控板（仅输入） ---
def test_input_only_control_skips_capture_but_keeps_lease() -> None:
    """video=false：不启动采集，但租约/输入/本地 TTL 看守仍在。"""

    worker = _worker()
    try:
        worker._start_control(  # noqa: SLF001
            session="tok-pad", fps=8, quality=40, lease_ms=60_000, video=False
        )
        assert worker._control_session == "tok-pad"  # noqa: SLF001
        assert worker._engine.control_active is False  # noqa: SLF001, union-attr
        assert worker._control_thread is not None  # noqa: SLF001
        assert worker._control_thread.is_alive(), "TTL 看守线程仍需运行"  # noqa: SLF001
    finally:
        worker._cleanup_control(reason="stop:stop", notify=False)  # noqa: SLF001
    assert worker._engine.control_active is False  # noqa: SLF001, union-attr


def test_relative_mouse_event_uses_delta_move() -> None:
    """relative 事件只走增量移动，绝不按绝对坐标把光标拽到别处。"""

    from observatory_agent.tasks import input as input_module  # noqa: PLC0415

    calls: list[tuple] = []
    original_rel = input_module.mouse_move_relative
    original_abs = input_module.mouse_move
    try:
        input_module.mouse_move_relative = lambda dx, dy: calls.append(("rel", dx, dy)) or True  # type: ignore[assignment]
        input_module.mouse_move = lambda *args, **kwargs: calls.append(("abs",)) or True  # type: ignore[assignment]
        assert input_module.handle_event(
            {"kind": "mouse", "action": "move", "relative": True, "dx": 12.6, "dy": -3.2}
        )
        assert calls == [("rel", 13, -3)]

        calls.clear()
        desktop = input_module.VirtualDesktop.from_bounds(left=0, top=0, width=100, height=100)
        assert input_module.handle_event(
            {"kind": "mouse", "action": "move", "x": 0.5, "y": 0.5, "normalized": True},
            desktop=desktop,
        )
        assert calls == [("abs",)]
    finally:
        input_module.mouse_move_relative = original_rel  # type: ignore[assignment]
        input_module.mouse_move = original_abs  # type: ignore[assignment]


# ------------------------------------------------------- 0.3.44 控制 ABR ---
class _FakeLinkWithHealth:
    def __init__(self, samples: list[tuple[float | None, int]]) -> None:
        self.samples = list(samples)
        self.sent: list[bytes] = []
        self.dropped: list[str] = []

    async def send_control_frame(self, session: str, payload: bytes, *, ts_ms: int | None = None) -> bool:
        self.sent.append(payload)
        return True

    def control_health(self, session: str) -> tuple[float | None, int]:
        return self.samples.pop(0) if self.samples else (None, 0)

    def drop_control_frames(self, session: str) -> None:
        self.dropped.append(session)


def test_control_abr_downshifts_on_slow_link_and_recovers_slowly() -> None:
    """0.3.44：发送均值超帧间隔 1.8 倍或有丢帧 → 快降 8；连续 4 次健康 → 慢升 4（不超 ceiling）。"""

    pipe = _FakePipe()
    runtime = _service_runtime_with_pipe(pipe)
    # fps=4 → 帧间隔 250ms，0.3.48 降档阈值 250*2.2=550ms，步长 6。
    link = _FakeLinkWithHealth(
        [
            (700.0, 0),  # 慢发送 → 48→42
            (50.0, 0),   # 健康 1
            (50.0, 0),   # 健康 2
            (50.0, 0),   # 健康 3
            (50.0, 0),   # 健康 4 → 42→48
            (50.0, 2),   # 有丢帧 → 48→42
        ]
    )
    runtime._link = link  # noqa: SLF001

    async def scenario() -> None:
        clock = [1000.0]
        runtime._control_clock = lambda: clock[0]  # type: ignore[method-assign] # noqa: SLF001
        await runtime._forward_control(  # noqa: SLF001
            {"session": "tok-abr", "action": "start", "fps": 4, "quality": 48, "ttl_s": 60}
        )
        abr = runtime._control_abr["tok-abr"]  # noqa: SLF001
        assert abr.quality == 48

        await runtime._on_worker_ctrl({"session": "tok-abr"}, b"F1")  # noqa: SLF001
        assert abr.quality == 42
        quality_msgs = [m for m in pipe.sent if m["action"] == "quality"]
        assert [m["quality"] for m in quality_msgs] == [42]

        for _ in range(3):
            clock[0] += 2.0
            await runtime._on_worker_ctrl({"session": "tok-abr"}, b"F")  # noqa: SLF001
        assert abr.quality == 42
        clock[0] += 2.0
        await runtime._on_worker_ctrl({"session": "tok-abr"}, b"F")  # noqa: SLF001
        assert abr.quality == 48

        clock[0] += 2.0
        await runtime._on_worker_ctrl({"session": "tok-abr"}, b"F")  # noqa: SLF001
        assert abr.quality == 42

        runtime._drop_control_lease("tok-abr", reason="stop")  # noqa: SLF001
        assert "tok-abr" not in runtime._control_abr  # noqa: SLF001
        assert link.dropped == ["tok-abr"]

    asyncio.run(scenario())


def test_control_abr_disabled_without_start_quality() -> None:
    """旧服务端 start 不带 quality 时不能猜初始画质，ABR 关闭。"""

    pipe = _FakePipe()
    runtime = _service_runtime_with_pipe(pipe)
    link = _FakeLinkWithHealth([(500.0, 5)])
    runtime._link = link  # noqa: SLF001

    async def scenario() -> None:
        await runtime._forward_control({"session": "tok-old", "action": "start", "fps": 4, "ttl_s": 60})  # noqa: SLF001
        assert "tok-old" not in runtime._control_abr  # noqa: SLF001
        await runtime._on_worker_ctrl({"session": "tok-old"}, b"F")  # noqa: SLF001
        assert not [m for m in pipe.sent if m["action"] == "quality"]

    asyncio.run(scenario())


def test_worker_quality_action_applies_next_frame_and_checks_session() -> None:
    """worker 的 quality 动作只认当前会话，帧间覆盖 _control_quality_level。"""

    worker = _worker()
    worker._control_session = "tok-live"  # noqa: SLF001
    worker._control_deadline = 10**9  # noqa: SLF001
    worker._control_quality_level = 48  # noqa: SLF001

    worker._handle_control({"action": "quality", "session": "tok-stale", "quality": 20})  # noqa: SLF001
    assert worker._control_quality_level == 48  # noqa: SLF001

    worker._handle_control({"action": "quality", "session": "tok-live", "quality": 38})  # noqa: SLF001
    assert worker._control_quality_level == 38  # noqa: SLF001

    worker._handle_control({"action": "quality", "session": "tok-live", "quality": 5})  # noqa: SLF001
    assert worker._control_quality_level == 30  # noqa: SLF001


def test_input_event_wakes_control_loop_immediately(monkeypatch) -> None:
    """0.3.45：输入注入后唤醒控制循环立即采屏（不用傻等剩余 250ms 帧间隔）。"""

    import time as time_module  # noqa: PLC0415
    from observatory_agent.tasks import input as input_module  # noqa: PLC0415

    worker = _worker()
    worker._control_session = "tok-wake"  # noqa: SLF001
    worker._control_deadline = time_module.monotonic() + 60  # noqa: SLF001
    worker._control_quality_level = 40  # noqa: SLF001
    monkeypatch.setattr(input_module, "handle_event", lambda event, state=None: True)

    # 注入前从未唤醒。
    assert not worker._control_wake.is_set()  # noqa: SLF001
    worker._handle_control(  # noqa: SLF001
        {"action": "input", "session": "tok-wake", "ev": {"kind": "key", "code": 13, "down": True}}
    )
    assert worker._control_wake.is_set()  # noqa: SLF001

    # 120ms 内的第二次输入被节流（防 30Hz 鼠标把抓屏频率推高）。
    worker._control_wake.clear()  # noqa: SLF001
    worker._handle_control(  # noqa: SLF001
        {"action": "input", "session": "tok-wake", "ev": {"kind": "mouse", "action": "move", "x": 1, "y": 1}}
    )
    assert not worker._control_wake.is_set()  # noqa: SLF001


def test_server_control_stream_queue_merges_deltas_without_breaking_chain() -> None:
    """0.3.45：服务端队列满时合并补丁进队尾，绝不抽掉中间链环导致 base 断裂。"""

    from observatory.link.session import CONTROL_QUEUE_MAX, ControlStream  # noqa: PLC0415

    from observatory_agent.core.control_frame import Tile, decode_container, encode_container

    stream = ControlStream("tok-q")
    full = encode_container(seq=1, base=0, width=128, height=64, ts_ms=1, full=b"FULL")
    assert stream.push(full)
    # 连续推 10 个 delta（seq 2..11），队列容量只有 4，旧逻辑会挤掉 seq=1 整帧！
    for seq in range(2, 12):
        delta = encode_container(
            seq=seq,
            base=seq - 1,
            width=128,
            height=64,
            ts_ms=seq,
            tiles=[Tile(0, 0, 64, 64, f"T{seq}".encode())],
        )
        assert stream.push(delta)

    # 队列里取出的帧依次接上：第一帧仍是 FULL（base=0，seq 被合并推进），
    # 后续每帧 base 都等于上一帧 seq，一环不断。
    drained: list = []
    while not stream.queue.empty():
        raw = stream.queue.get_nowait()
        drained.append(decode_container(raw))
    assert drained, "队列不能为空"
    # 第一个元素若含完整基底，画面必有基底；若纯合并进了队尾，看 seq 链。
    total_tiles = sum(len(d.tiles) for d in drained)
    assert total_tiles >= 1
    for prev, cur in zip(drained, drained[1:]):
        if not cur.is_full:
            assert cur.base == prev.seq, f"链断裂: prev.seq={prev.seq} cur.base={cur.base}"
    _ = CONTROL_QUEUE_MAX


def test_server_merge_queue_frame_preserves_full_base_and_prunes_overlaps() -> None:
    from observatory.link.control_merge import merge_queue_frame  # noqa: PLC0415

    from observatory_agent.core.control_frame import Tile, decode_container, encode_container

    old = encode_container(
        seq=5,
        base=3,
        width=128,
        height=64,
        ts_ms=5,
        tiles=[Tile(0, 0, 128, 64, b"OLD-WIDE")],
    )
    new = encode_container(
        seq=6,
        base=5,
        width=128,
        height=64,
        ts_ms=6,
        tiles=[Tile(64, 0, 64, 64, b"NEW-RIGHT")],
    )
    merged = decode_container(merge_queue_frame(old, new))  # type: ignore[arg-type]
    assert merged.seq == 6 and merged.base == 3 and not merged.is_full
    # NEW-RIGHT 必须排在合并结果的最后面（浏览器按序绘制，后画=生效）。
    assert merged.tiles[-1].data == b"NEW-RIGHT"
    # 有效覆盖区域中 64..128 画的是 NEW-RIGHT（最后一个包含 x=64 的补丁）。
    covering = [t for t in merged.tiles if t.x <= 64 < t.x + t.w]
    assert covering and covering[-1].data == b"NEW-RIGHT"


def test_worker_duplicate_start_renews_lease_without_restarting_stream() -> None:
    """0.3.47：同 token 重复 start 只续租约，绝不重启采集线程/清差分序号。"""

    import time as time_module  # noqa: PLC0415

    worker = _worker()
    worker._control_session = "tok-dup"  # noqa: SLF001
    worker._control_deadline = time_module.monotonic() + 30  # noqa: SLF001
    worker._control_quality_level = 55  # noqa: SLF001

    class _AliveThread:
        def is_alive(self) -> bool:
            return True

    worker._control_thread = _AliveThread()  # type: ignore[assignment] # noqa: SLF001
    before_deadline = worker._control_deadline  # noqa: SLF001

    def _should_not_start(**kwargs):  # pragma: no cover - 走到即失败
        raise AssertionError("重复 start 不应触发 _start_control 重启流")

    worker._start_control = _should_not_start  # type: ignore[method-assign] # noqa: SLF001
    worker._handle_control(  # noqa: SLF001
        {"action": "start", "session": "tok-dup", "fps": 6, "quality": 55, "lease_ms": 120000}
    )
    assert worker._control_deadline > before_deadline + 60  # noqa: SLF001


def test_link_dedups_retransmitted_control_envelopes() -> None:
    """0.3.47：受控端 Link 对近 120s 内重复出现的 control 信封只认第一次。"""

    from observatory_agent.core.envelope import new_envelope  # noqa: PLC0415
    from observatory_agent.core.link import Link  # noqa: PLC0415

    link = Link(token="tok", base_urls=["https://example.invalid"], device_uid="OBS-T")
    env = new_envelope("control", {"session": "s", "action": "start"}, ts_ms=1, msg_id="ctrl-001")

    async def scenario() -> None:
        delivered: list = []
        orig_deliver = link._deliver  # noqa: SLF001

        async def spy(e):
            delivered.append(e.id)
            return True

        link._deliver = spy  # type: ignore[method-assign] # noqa: SLF001
        try:
            await link._on_downlink(env)  # noqa: SLF001
            await link._on_downlink(env)  # noqa: SLF001  # 重传
            assert delivered == ["ctrl-001"], f"重复 control 被重复投递: {delivered}"
            assert link._last_downlink_id == "ctrl-001"  # noqa: SLF001
            assert orig_deliver is not None
        finally:
            link._deliver = orig_deliver  # type: ignore[method-assign] # noqa: SLF001

    asyncio.run(scenario())


def test_link_pong_receipt_does_not_trigger_instant_pong_storm() -> None:
    """0.3.49：服务端的 pong 上行确认回执绝不再触发 agent 立即回 pong。

    回归保护：0.3.47 的"游标推进即回 pong"打在服务端 pong 回执上会形成自激
    循环（每 7ms 一条 pong，outbox 溢出数百万条、WS 堵死控制帧发不出去）。
    """

    from observatory_agent.core.envelope import new_envelope  # noqa: PLC0415
    from observatory_agent.core.link import Link  # noqa: PLC0415

    link = Link(token="tok", base_urls=["https://example.invalid"], device_uid="OBS-T")

    class _FakeWS:
        def __init__(self) -> None:
            self.inbox: asyncio.Queue[str] = asyncio.Queue()
            self.sent: list[str] = []

        async def recv(self) -> str:
            return await self.inbox.get()

        async def send(self, msg: str) -> None:
            self.sent.append(msg)

    async def scenario() -> None:
        ws = _FakeWS()
        orig_flush = link._flush_ws  # noqa: SLF001

        async def flush_and_drain(w) -> None:
            await orig_flush(w)
            while w.inbox.qsize() and len(w.sent) < 20:
                await link._ws_receive_once(w)  # noqa: SLF001

        link._flush_ws = flush_and_drain  # type: ignore[method-assign] # noqa: SLF001
        # 1) 服务端 pong 回执：游标推进，但不得入队新的 pong。
        pong_env = new_envelope("pong", {"ack_id": "up-1"}, ts_ms=1, msg_id="srv-pong-1")
        await ws.inbox.put(pong_env.to_json())
        await link._ws_receive_once(ws)  # noqa: SLF001
        assert link._last_downlink_id == "srv-pong-1"  # noqa: SLF001
        assert link._outbox.pending_count == 0, "pong 回执不应产生新的上行 pong"  # noqa: SLF001

        # 2) 服务端 control 下行：游标推进且立即产生一条确认 pong（且只一条）。
        ctrl_env = new_envelope(
            "control", {"session": "s", "action": "start"}, ts_ms=2, msg_id="srv-ctrl-1"
        )

        async def noop_deliver(_e):
            return True

        link._deliver = noop_deliver  # type: ignore[method-assign] # noqa: SLF001
        await ws.inbox.put(ctrl_env.to_json())
        await link._ws_receive_once(ws)  # noqa: SLF001
        assert link._last_downlink_id == "srv-ctrl-1"  # noqa: SLF001
        sent_after_ctrl = list(ws.sent)
        assert any('"t":"pong"' in m or '"t": "pong"' in m for m in sent_after_ctrl), sent_after_ctrl
        # 模拟服务端收到 pong 后回发的 pong 回执再进循环：必须终止，不再产生新帧。
        for i in range(20):
            receipt = new_envelope("pong", {"ack_id": "up-x"}, ts_ms=3, msg_id=f"receipt-{i}")
            await ws.inbox.put(receipt.to_json())
            await link._ws_receive_once(ws)  # noqa: SLF001
        assert len(ws.sent) == len(sent_after_ctrl), "pong 回执引发了自激循环"

    asyncio.run(scenario())


def test_real_server_session_and_agent_link_exchange_converges() -> None:
    """0.3.49：用真实服务端 ``AgentSession`` + 真实 agent ``Link`` 跑完整收发闭环。

    复刻 ``carrier_ws.handle_text`` 的真实行为：每收一条上行信封都回
    ``handle_uplink`` 的回复 + ``ack_envelope()``（pong 确认）。任何自激环路
    都会在有限步数内无法静默而失败。
    """

    import json as _json  # noqa: PLC0415

    from observatory.core.config import Settings as ServerSettings  # noqa: PLC0415
    from observatory.link.envelope import decode_envelope  # noqa: PLC0415
    from observatory.link.session import AgentSession  # noqa: PLC0415
    from observatory_agent.core.envelope import new_envelope  # noqa: PLC0415
    from observatory_agent.core.link import Link  # noqa: PLC0415

    session = AgentSession(
        device_id=1,
        uid="OBS-LOOP",
        journal=None,  # type: ignore[arg-type] - 闭环内不触 journal
        settings=ServerSettings(outbox_max_messages=64),
    )
    link = Link(token="tok", base_urls=["https://example.invalid"], device_uid="OBS-LOOP")

    class _WireWS:
        def __init__(self) -> None:
            self.from_server: asyncio.Queue[str] = asyncio.Queue()
            self.to_server: list[str] = []
            self.all_wire: list[str] = []

        async def recv(self) -> str:
            return await self.from_server.get()

        async def send(self, msg: str) -> None:
            self.to_server.append(msg)
            self.all_wire.append(msg)

    ws = _WireWS()

    async def server_handle_one(text: str) -> None:
        raw = _json.loads(text)
        env = decode_envelope(raw)
        assert session.accept_message(env.id)
        for reply in await session.handle_uplink(env):
            raw_out = _json.dumps(reply.to_dict())
            await ws.from_server.put(raw_out)
        # carrier_ws.handle_text 末尾：每条上行都回一个 pong（ack_id）
        ack = session.ack_envelope()
        if ack is not None:
            await ws.from_server.put(_json.dumps(ack.to_dict()))

    async def server_flush_outbox() -> int:
        pending = session.outbox.pending()
        sent = 0
        for env in pending:
            await ws.from_server.put(_json.dumps(env.to_dict()))
            session.outbox.ack(env.id)
            sent += 1
        return sent

    async def noop_deliver(_e) -> bool:
        return True

    link._deliver = noop_deliver  # type: ignore[method-assign] # noqa: SLF001

    async def scenario() -> None:
        # 预置服务端下行：control start 入 outbox（模拟用户开控制），随后开始收发。
        await session.send("control", {"session": "s1", "action": "start"}, deadline_ms=30_000)
        steps = 0
        for step in range(80):
            steps = step + 1
            # 服务端 -> 客户端：把所有未投递的下行送给 agent
            await server_flush_outbox()
            if ws.from_server.empty() and not ws.to_server:
                break
            # 客户端每收到一条文本就按 _ws_receive_once 处理（非 ping/pong 立即回 pong）
            while not ws.from_server.empty():
                await link._ws_receive_once(ws)  # noqa: SLF001
            # 服务端 -> 客户端 本轮新产生的文本回包继续喂给 agent 直到静默
            inner = 0
            while True:
                inner += 1
                assert inner < 50, "agent 单轮内响应不回吐（自激环路未收敛）"
                if ws.from_server.empty():
                    break
                await link._ws_receive_once(ws)  # noqa: SLF001
            # 客户端 -> 服务端：逐条交给服务端 handle_uplink + ack_envelope
            outgoing, ws.to_server = list(ws.to_server), []
            assert len(outgoing) < 20, f"单轮上行突增异常: {len(outgoing)} 条"
            for text in outgoing:
                await server_handle_one(text)
                await link._ws_receive_once(ws)  # noqa: SLF001 消费服务端回的 pong 回执
                # 上面 _ws_receive_once 可能已 flush 新 pong 到 to_server，全部收走
            assert link.outbox_stats()["dropped"] == 0, "闭环中出现 outbox 丢弃"
        else:
            raise AssertionError(f"80 轮后仍未静默，疑似自激环路: steps={steps}")

        # 额外确认：静默后服务端再发一次业务下行（config）只产生一轮确认即停。
        ws.all_wire.clear()
        ctrl2 = new_envelope("control", {"session": "s2", "action": "keyframe"}, ts_ms=1, msg_id="srv-kf-1")
        await ws.from_server.put(ctrl2.to_json())
        for _ in range(10):
            if ws.from_server.empty():
                break
            await link._ws_receive_once(ws)  # noqa: SLF001
        outgoing = list(ws.to_server)
        ws.to_server.clear()
        for text in outgoing:
            await server_handle_one(text)
            while not ws.from_server.empty():
                await link._ws_receive_once(ws)  # noqa: SLF001
        # 链路回到完全静默：双方队列均空
        assert ws.from_server.empty() and not ws.to_server, "最终未回到静默状态"

    asyncio.run(scenario())


def test_control_start_waits_for_pipe_connecting_after_restart() -> None:
    """0.3.52：服务重启后管道尚未 connected 时，start 短暂等待而非立即报错。"""
    import threading  # noqa: PLC0415

    pipe = _FakePipe()
    runtime = _service_runtime_with_pipe(pipe)
    pipe.connected = threading.Event()  # type: ignore[attr-defined]  # 初始未连上

    events: list[tuple[str, dict]] = []

    async def fake_send_event(name: str, data: dict | None = None) -> None:
        events.append((name, data or {}))

    runtime._send_event = fake_send_event  # type: ignore[method-assign] # noqa: SLF001

    async def scenario() -> None:
        task = asyncio.create_task(
            runtime._forward_control({"session": "tok-wait", "action": "start", "fps": 5, "quality": 65})  # noqa: SLF001
        )
        await asyncio.sleep(0.25)
        assert not task.done(), "管道未就绪前不应提前返回失败"
        pipe.connected.set()  # type: ignore[attr-defined]
        await asyncio.wait_for(task, timeout=2.0)

    asyncio.run(scenario())
    assert not [e for e in events if e[0] == "control_failed"], f"不应报 control_failed: {events}"
    assert len(pipe.sent) == 1, f"管道连上后必须下发 start: {pipe.sent}"  # noqa: SLF001
    assert "tok-wait" in runtime._controls  # noqa: SLF001


def test_control_start_pipe_timeout_cleans_lease() -> None:
    """0.3.52：等待超时仍未连接时清掉预登记租约并上报 control_failed。"""
    import threading  # noqa: PLC0415

    from observatory_agent.core import runtime as runtime_module  # noqa: PLC0415

    pipe = _FakePipe()
    runtime = _service_runtime_with_pipe(pipe)
    pipe.connected = threading.Event()  # type: ignore[attr-defined]
    events: list[str] = []

    async def fake_send_event(name: str, data: dict | None = None) -> None:
        events.append(name)

    runtime._send_event = fake_send_event  # type: ignore[method-assign] # noqa: SLF001

    async def scenario() -> None:
        orig_wait = runtime_module.CONTROL_PIPE_READY_WAIT_S  # noqa: SLF001
        runtime_module.CONTROL_PIPE_READY_WAIT_S = 0.3
        try:
            await runtime._forward_control({"session": "tok-late", "action": "start"})  # noqa: SLF001
        finally:
            runtime_module.CONTROL_PIPE_READY_WAIT_S = orig_wait

    asyncio.run(scenario())
    assert "tok-late" not in runtime._controls, "未送达 worker 的租约必须清理"  # noqa: SLF001
    assert events == ["control_failed"]


def test_sysinfo_cpu_failure_returns_none_and_keeps_memory(monkeypatch) -> None:
    """0.3.52：PDH 损坏时 cpu_percent=None 且内存字段仍正常返回。"""
    from types import SimpleNamespace  # noqa: PLC0415

    from observatory_agent.core import sysinfo as sysinfo_mod  # noqa: PLC0415

    fake = SimpleNamespace(
        cpu_percent=lambda interval=None: (_ for _ in ()).throw(RuntimeError("PDH")),
        cpu_count=lambda logical=True: 12 if logical else 6,
        cpu_freq=lambda: SimpleNamespace(current=3600),
        virtual_memory=lambda: SimpleNamespace(total=8_000_000_000, available=1_000_000_000, percent=87.5),
        swap_memory=lambda: SimpleNamespace(total=2_000_000_000, percent=10.0),
    )
    import sys  # noqa: PLC0415

    monkeypatch.setitem(sys.modules, "psutil", fake)
    out = sysinfo_mod._cpu_memory()  # noqa: SLF001
    assert out["cpu_percent"] is None
    assert out["mem_percent"] == 87.5
