"""0.3.16 控制帧拥塞合并：保最新帧、绝不拖住链路循环。

真机事故（SKUSER-AEK5NHEC）：学校 NAT 上行 < 帧率产出时，逐帧 ``await ws.send``
让 keepalive pong 排在帧数据后 >20s，服务端 ``1011 keepalive ping timeout`` 断链。
"""

from __future__ import annotations

import asyncio

from observatory_agent.core import link as link_mod
from observatory_agent.core.control_frame import Tile, decode_container, encode_container
from observatory_agent.core.envelope import decode_binary
from observatory_agent.core.link import Link


class _RecordingWS:
    def __init__(self, delay_s: float = 0.05) -> None:
        self.sent: list[bytes] = []
        self._delay = delay_s

    async def send(self, blob: bytes) -> None:
        await asyncio.sleep(self._delay)
        self.sent.append(blob)


def _make_link() -> Link:
    return Link(token="tok", base_urls=["https://example.invalid"], device_uid="OBS-T")


def test_burst_coalesces_to_latest_frame() -> None:
    """连发 10 帧不等待：写任务只发得出最新一帧（旧帧被替换丢弃）。"""

    async def scenario() -> None:
        link = _make_link()
        ws = _RecordingWS()
        link._ws = ws
        link._carrier = "ws"
        for i in range(10):
            ok = await link.send_control_frame("s1", f"frame-{i}".encode(), ts_ms=1000 + i)
            assert ok
        await asyncio.wait_for(link._ctrl_tasks["s1"], 2.0)
        assert len(ws.sent) == 1
        assert b"frame-9" in ws.sent[0]
        assert link._ctrl_dropped == 9
        # 写任务自清，槽位不留残留
        assert "s1" not in link._ctrl_tasks
        assert "s1" not in link._ctrl_pending

    asyncio.run(scenario())


def test_slow_sender_drops_stale_frames_keeps_streaming() -> None:
    """慢速发送下持续入队：只丢陈旧帧，链路调用点立即返回不被阻塞。"""

    async def scenario() -> None:
        link = _make_link()
        ws = _RecordingWS(delay_s=0.05)
        link._ws = ws
        link._carrier = "ws"
        loop = asyncio.get_running_loop()
        t0 = loop.time()
        # 生产者以 2ms 间隔发 20 帧，但每帧发送要 50ms：中途让出给写任务
        for i in range(20):
            await link.send_control_frame("s1", f"f{i:02d}".encode(), ts_ms=i)
            if i % 3 == 0:
                await asyncio.sleep(0.005)  # 给写任务发送机会
        elapsed = loop.time() - t0
        assert elapsed < 1.5  # 20 帧若逐帧串行要 >1s；合并后调用点几乎零等待
        task = link._ctrl_tasks.get("s1")
        if task is not None:
            await asyncio.wait_for(task, 2.0)
        assert 1 <= len(ws.sent) < 20
        assert link._ctrl_dropped > 0
        # 最后一帧一定送达（画面新鲜度优先）
        assert b"f19" in ws.sent[-1]

    asyncio.run(scenario())


def test_send_timeout_drops_frame_not_link(monkeypatch) -> None:
    """发送挂起超过上限：放弃等待并退出写任务，但**绝不取消**底层 ws.send。

    0.3.27 真机事故：取消写缓冲已满的 ws.send 会让 websockets 把整条连接判死，
    表现为控制结束后 WS code=0 断开、设备降级到 HTTP 轮询。这里断言底层发送
    任务没有被取消，链路清理交给载体循环。
    """

    monkeypatch.setattr(link_mod, "CTRL_SEND_TIMEOUT_S", 0.05)

    class _StuckWS:
        def __init__(self) -> None:
            self.sent: list[bytes] = []
            self.send_cancelled = False

        async def send(self, blob: bytes) -> None:
            self.sent.append(blob)
            try:
                await asyncio.sleep(10)  # 永远发不完
            except asyncio.CancelledError:
                self.send_cancelled = True
                raise

    async def scenario() -> None:
        link = _make_link()
        ws = _StuckWS()
        link._ws = ws
        link._carrier = "ws"
        ok = await link.send_control_frame("s1", b"stuck", ts_ms=1)
        assert ok
        task = link._ctrl_tasks["s1"]
        await asyncio.wait_for(task, 2.0)  # 超时后写任务自己结束，不悬挂
        assert link._ctrl_dropped == 1
        assert "s1" not in link._ctrl_tasks
        # 关键：底层发送仍在进行，没有被 wait_for 取消。
        assert ws.send_cancelled is False

    asyncio.run(scenario())


def test_delta_containers_merge_in_pending_slot() -> None:
    """0.3.43：拥塞单槽里两个未发增量必须合并成等价容器（base 仍接得上）。"""

    async def scenario() -> None:
        link = _make_link()
        ws = _RecordingWS(delay_s=0.05)
        link._ws = ws
        link._carrier = "ws"
        full = encode_container(seq=1, base=0, width=128, height=64, ts_ms=1, full=b"FULL")
        d2 = encode_container(
            seq=2, base=1, width=128, height=64, ts_ms=2, tiles=[Tile(0, 0, 64, 64, b"T2")]
        )
        d3 = encode_container(
            seq=3,
            base=2,
            width=128,
            height=64,
            ts_ms=3,
            tiles=[Tile(0, 0, 64, 64, b"T3"), Tile(64, 0, 64, 64, b"X3")],
        )
        assert await link.send_control_frame("s1", full, ts_ms=1)
        await asyncio.sleep(0.02)  # 写任务取走 full 并开始慢发送
        assert await link.send_control_frame("s1", d2, ts_ms=2)
        assert await link.send_control_frame("s1", d3, ts_ms=3)
        await asyncio.wait_for(link._ctrl_tasks["s1"], 2.0)
        assert len(ws.sent) == 2
        _, payload = decode_binary(ws.sent[1])
        merged = decode_container(payload)
        assert merged.seq == 3 and merged.base == 1 and not merged.is_full
        data_by_pos = {(tile.x, tile.y): tile.data for tile in merged.tiles}
        assert data_by_pos == {(0, 0): b"T3", (64, 0): b"X3"}

    asyncio.run(scenario())


def test_ws_fast_retry_budget_resets() -> None:
    """一次瞬时断链先给 1/3/5s 原地重试，用尽才降级；稳定后额度重置。"""

    policy = link_mod.CarrierPolicy()
    assert [policy.next_ws_retry_delay() for _ in range(4)] == [1, 3, 5, None]
    policy.reset_ws_retry()
    assert policy.next_ws_retry_delay() == 1


def test_inflight_bound_prevents_socket_backlog() -> None:
    """0.3.28：上一帧没排空前不得写下一帧，否则 socket 缓冲无界堆积。

    真机事故：控制结束十几秒后 WS code=0。根因是每次 8s 超时后继续写新帧，
    帧在发送缓冲里越积越多，keepalive ping 被挤在队头，20s pong 超时判死。
    """

    class _SlowWS:
        def __init__(self) -> None:
            self.active = 0
            self.max_active = 0
            self.sent: list[bytes] = []
            self.release = asyncio.Event()

        async def send(self, blob: bytes) -> None:
            self.active += 1
            self.max_active = max(self.max_active, self.active)
            try:
                await self.release.wait()
                self.sent.append(blob)
            finally:
                self.active -= 1

    async def scenario() -> None:
        link = _make_link()
        ws = _SlowWS()
        link._ws = ws
        link._carrier = "ws"
        assert await link.send_control_frame("s1", b"f0", ts_ms=0)
        await asyncio.sleep(0.01)  # 让写任务先取走 f0 并开始发送
        for i in range(1, 5):
            assert await link.send_control_frame("s1", f"f{i}".encode(), ts_ms=i)
        await asyncio.sleep(0.05)
        assert ws.max_active == 1, "同一会话只能有一帧在途"
        assert ws.sent == []

        ws.release.set()
        task = link._ctrl_tasks.get("s1")
        if task is not None:
            await asyncio.wait_for(task, 2.0)
        # 第一帧 + 排空后补发的最新一帧；中间帧全部被合并丢弃。
        assert len(ws.sent) == 2
        assert b"f0" in ws.sent[0]
        assert b"f4" in ws.sent[1]
        assert ws.max_active == 1
        assert link._ctrl_dropped == 3

    asyncio.run(scenario())


def test_drop_control_frames_clears_pending_after_stop() -> None:
    """租约结束后，排队中的控制帧不得再写出（在途一帧无法撤回）。"""

    class _BlockedWS:
        def __init__(self) -> None:
            self.sent: list[bytes] = []
            self.release = asyncio.Event()

        async def send(self, blob: bytes) -> None:
            await self.release.wait()
            self.sent.append(blob)

    async def scenario() -> None:
        link = _make_link()
        ws = _BlockedWS()
        link._ws = ws
        link._carrier = "ws"
        await link.send_control_frame("s1", b"inflight", ts_ms=1)
        await asyncio.sleep(0.01)  # 让写任务先把 inflight 写进发送
        await link.send_control_frame("s1", b"pending", ts_ms=2)
        link.drop_control_frames("s1")
        ws.release.set()
        task = link._ctrl_tasks.get("s1")
        if task is not None:
            await asyncio.wait_for(task, 2.0)
        assert len(ws.sent) == 1 and b"inflight" in ws.sent[0], "只允许在途那一帧流出"

    asyncio.run(scenario())


def test_no_carrier_returns_false_without_task() -> None:
    async def scenario() -> None:
        link = _make_link()
        ok = await link.send_control_frame("s1", b"x")
        assert ok is False
        assert not link._ctrl_tasks

    asyncio.run(scenario())


def test_carrier_switch_resets_senders() -> None:
    """WS 断开清理：在途帧与写任务全部作废，不留跨载体残帧。"""

    async def scenario() -> None:
        link = _make_link()
        ws = _RecordingWS(delay_s=0.05)
        link._ws = ws
        link._carrier = "ws"
        await link.send_control_frame("s1", b"a")
        await link.send_control_frame("s1", b"b")
        link._reset_control_senders()
        assert not link._ctrl_pending
        assert not link._ctrl_tasks
        await asyncio.sleep(0.2)
        # 槽位清空后写任务最多发出已进入发送的旧帧，不会复活
        assert all(blob in (b"a", b"b") or b"ctrl" in str(blob) for blob in ws.sent)

    asyncio.run(scenario())


def test_open_ws_races_bases_and_returns_first_success() -> None:
    """0.3.43：多域名并发连接，慢/坏域名不拖住可用域名。"""

    async def scenario() -> None:
        link = Link(
            token="tok",
            base_urls=["https://slow.invalid", "https://ok.invalid"],
            device_uid="OBS-T",
        )

        async def connector(url: str, **kwargs: object) -> str:
            if "slow.invalid" in url:
                await asyncio.sleep(5)
                return "ws-slow"
            return "ws-ok"

        link._ws_connector = connector
        result = await asyncio.wait_for(link._open_ws(), 1.0)
        assert result == "ws-ok"
        assert link._base_index == 1

    asyncio.run(scenario())


def test_open_ws_all_bases_retryable_failures_raise_unavailable() -> None:
    """可重试失败必须抛 LinkUnavailable，不能被当成连接对象返回。"""

    async def scenario() -> None:
        link = Link(
            token="tok",
            base_urls=["https://a.invalid", "https://b.invalid"],
            device_uid="OBS-T",
        )
        attempts: list[str] = []

        async def connector(url: str, **kwargs: object) -> str:
            attempts.append(url)
            raise OSError("getaddrinfo failed")

        link._ws_connector = connector
        try:
            await asyncio.wait_for(link._open_ws(), 1.0)
        except link_mod.LinkUnavailable as exc:
            assert "不可达" in str(exc)
        else:
            raise AssertionError("全部线路失败应抛 LinkUnavailable")
        assert len(attempts) == 2

    asyncio.run(scenario())


def test_control_health_reports_send_avg_and_consumes_drops() -> None:
    """0.3.44：ABR 信号——发送均值可读、丢帧计数读后清零、租约/断链时清空。"""

    link = _make_link()
    assert link.control_health("s1") == (None, 0)

    link._record_ctrl_send("s1", 100.0)
    link._record_ctrl_send("s1", 300.0)
    link._ctrl_drops_since["s1"] = 3

    avg_ms, drops = link.control_health("s1")
    assert avg_ms == 200.0 and drops == 3
    # 再次查询没有新丢帧。
    assert link.control_health("s1")[1] == 0

    link.drop_control_frames("s1")
    assert link.control_health("s1") == (None, 0)

    link._record_ctrl_send("s1", 120.0)
    link._reset_control_senders()
    assert link.control_health("s1") == (None, 0)
