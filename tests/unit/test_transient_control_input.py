"""实时控制输入不得占用可靠下行队列（2026-10-27 生产反馈回归）。

现象：开一会儿实时控制后，文件操作（`drives`）报
“受控端内部错误：下行队列已满，请稍后重试”，且命令从未下发。

根因：每个输入事件都走 ``AgentSession.send`` 进 256 条的有界 outbox，而 WS
载体上受控端只在 hello 里报一次下行游标——非命令信封永远不会被 ack。30 Hz
的鼠标移动几秒就把队列灌满，之后任何命令都在入队时报错。

这里锁死两条契约：
1. ``send_transient`` 走载体的直发口，一条都不进 outbox；
2. 任意上行信封（WS 用 heartbeat/pong 回带 ``last_ack_id``）都能推进下行游标。
"""

from __future__ import annotations

import asyncio

import pytest

pytestmark = pytest.mark.unit


def _session(maxsize: int = 256, sender=None):
    from observatory.core.config import Settings
    from observatory.link.session import AgentSession

    session = AgentSession(
        device_id=1,
        uid="OBS-TRANSIENT",
        journal=None,  # type: ignore[arg-type] - 本用例不触 journal
        settings=Settings(outbox_max_messages=maxsize),
    )
    if sender is not None:
        session.set_direct_sender(sender)
    return session


def _input_body() -> dict[str, object]:
    return {"session": "tok", "action": "input", "ev": {"kind": "mouse", "action": "move", "x": 1, "y": 2}}


def test_transient_input_bypasses_the_bounded_outbox() -> None:
    """输入洪峰不占 outbox：队列上限 16 也塞 200 条不会满。"""

    from observatory.link.envelope import Envelope

    delivered: list[Envelope] = []

    async def sender(envelope: Envelope) -> bool:
        delivered.append(envelope)
        return True

    session = _session(maxsize=16, sender=sender)

    async def scenario() -> None:
        for _ in range(200):
            assert await session.send_transient("control", _input_body()) is True
        assert session.outbox.pending_count() == 0, "输入事件不得进入可靠队列"
        # 可靠通道仍然可用：修复前这里会抛“下行队列已满，请稍后重试”。
        await session.send(
            "command",
            {"command_id": "cmd-after-flood", "type": "files", "payload": {"op": "drives"}},
            deadline_ms=25_000,
        )
        assert session.outbox.pending_count() == 1

    asyncio.run(scenario())
    assert len(delivered) == 200


def test_transient_without_carrier_is_dropped_not_queued() -> None:
    """没有直发口（例如 HTTP 载体）时直接丢，绝不回落到 outbox。"""

    session = _session(maxsize=16)

    async def scenario() -> tuple[bool, int]:
        ok = await session.send_transient("control", _input_body())
        return ok, session.outbox.pending_count()

    ok, pending = asyncio.run(scenario())
    assert ok is False
    assert pending == 0


def test_uplink_cursor_acks_downlink_over_ws() -> None:
    """heartbeat / pong 里的 last_ack_id 必须清掉服务端 outbox。"""

    from observatory.link.envelope import new_envelope

    session = _session()

    async def scenario() -> tuple[int, int]:
        await session.send(
            "control",
            {"session": "tok", "action": "start", "fps": 8, "quality": 60},
            deadline_ms=10_000,
        )
        assert session.outbox.pending_count() == 1
        heartbeat = new_envelope(
            "heartbeat",
            {
                "agent_version": "0.3.1",
                "boot_id": "boot",
                "last_ack_id": session.outbox.pending()[0].id,
                "device_time_ms": 1_730_000_000_000,
            },
            msg_id="hb-ack",
        )
        await session.handle_uplink(heartbeat)
        after_heartbeat = session.outbox.pending_count()

        await session.send(
            "control",
            {"session": "tok", "action": "stop"},
            deadline_ms=10_000,
        )
        pong = new_envelope(
            "pong",
            {
                "device_time_ms": 1_730_000_000_000,
                "last_ack_id": session.outbox.pending()[0].id,
            },
            msg_id="pong-ack",
        )
        await session.handle_uplink(pong)
        return after_heartbeat, session.outbox.pending_count()

    after_heartbeat, after_pong = asyncio.run(scenario())
    assert after_heartbeat == 0, "heartbeat 的 last_ack_id 必须推进下行游标"
    assert after_pong == 0, "pong 的 last_ack_id 必须推进下行游标"


def test_orphan_control_frame_requests_agent_stop() -> None:
    """0.3.43：无观看者的迟到控制帧触发一次 control stop，止住旧控制租约泄漏。"""

    session = _session()

    async def scenario() -> tuple[int, list[dict[str, object]], int]:
        await session.on_binary({"t": "ctrl", "session": "leaked-token"}, b"frame1")
        await session.on_binary({"t": "ctrl", "session": "leaked-token"}, b"frame2")
        pending = [env.body for env in session.outbox.pending()]
        return session.stats()["control_dropped"], pending, len(pending)

    dropped, pending, count = asyncio.run(scenario())
    assert dropped == 2
    assert count == 1, "同一 token 5 秒内只回一条 stop，避免刷屏"
    assert pending[0]["action"] == "stop"
    assert pending[0]["session"] == "leaked-token"


def test_transfer_chunk_retries_timeout_and_preserves_offset() -> None:
    """0.3.52：分片前两次超时重试、第三次成功；每次请求都用 60s deadline 且 offset 不变。"""

    from types import SimpleNamespace  # noqa: PLC0415

    from observatory.console.transfers import (  # noqa: PLC0415
        TRANSFER_CHUNK_DEADLINE_MS,
        _read_chunk_with_retry,
    )

    calls: list[tuple[int, int]] = []

    class _FakeSession:
        async def request(self, kind, body, *, timeout_s=None, deadline_ms=None):
            assert kind == "files"
            calls.append((int(body["offset"]), int(deadline_ms or 0)))
            n = len(calls)
            if n < 3:
                return SimpleNamespace(ok=False, status="timeout", error_code="TIMEOUT", error="25 秒内没有响应", retryable=True)
            import base64  # noqa: PLC0415

            return SimpleNamespace(
                ok=True,
                status="ok",
                result={"data": base64.b64encode(b"abc").decode(), "eof": True, "size": 3},
            )

    async def scenario():
        # 把重试退避压到零加速测试
        import asyncio as _asyncio  # noqa: PLC0415

        orig_sleep = _asyncio.sleep

        async def fast_sleep(_s):
            await orig_sleep(0)

        import observatory.console.transfers as mod  # noqa: PLC0415

        orig_mod_sleep = mod.asyncio.sleep
        mod.asyncio.sleep = fast_sleep
        try:
            return await _read_chunk_with_retry(_FakeSession(), "C:/a.bin", 27238400)
        finally:
            mod.asyncio.sleep = orig_mod_sleep

    data = asyncio.run(scenario())
    assert data["eof"] is True
    assert len(calls) == 3
    assert all(off == 27238400 for off, _ in calls), "重试必须保持原 offset 不丢已下进度"
    assert all(dl == TRANSFER_CHUNK_DEADLINE_MS == 120000 for _, dl in calls)


def test_transfer_chunk_non_retryable_error_fails_immediately() -> None:
    """0.3.52：文件不存在/无权限等非重试错误不重试，立即抛出带原始原因的失败。"""

    from types import SimpleNamespace  # noqa: PLC0415

    import pytest as _pytest  # noqa: PLC0415

    from observatory.console.transfers import TransferFailed, _read_chunk_with_retry  # noqa: PLC0415

    calls = 0

    class _FakeSession:
        async def request(self, kind, body, *, timeout_s=None, deadline_ms=None):
            nonlocal calls
            calls += 1
            return SimpleNamespace(
                ok=False, status="error", error_code="BAD_REQUEST", error="找不到文件", retryable=False
            )

    with _pytest.raises(TransferFailed, match="找不到文件"):
        asyncio.run(_read_chunk_with_retry(_FakeSession(), "C:/missing", 0))
    assert calls == 1


def test_transfer_resume_from_part_matches_full_sha256(tmp_path) -> None:
    """0.3.52：断点续传后最终 sha256 与整文件一致，且不会重复拼接前半段。"""

    import base64  # noqa: PLC0415
    import hashlib  # noqa: PLC0415
    from types import SimpleNamespace  # noqa: PLC0415

    import observatory.console.transfers as mod  # noqa: PLC0415
    from observatory.console.transfers import _run_transfer_inner  # noqa: PLC0415

    full = b"0123456789abcdef" * 100
    part_dir = tmp_path
    part = part_dir / "abc.part"
    part.write_bytes(full[:800])
    final = part_dir / "abc"

    settings = SimpleNamespace()
    settings_path = {"part": str(part), "final": str(final)}

    orig_part_fn = mod._part_path
    orig_final_fn = mod._final_path
    mod._part_path = lambda _s, _n: __import__("pathlib").Path(settings_path["part"])
    mod._final_path = lambda _s, _n: __import__("pathlib").Path(settings_path["final"])

    patches: dict[str, object] = {}
    chunk = 256

    class _FakeSession:
        async def request(self, kind, body, *, timeout_s=None, deadline_ms=None):
            off = int(body["offset"])
            seg = full[off : off + chunk]
            return SimpleNamespace(
                ok=True,
                status="ok",
                result={
                    "data": base64.b64encode(seg).decode(),
                    "eof": off + len(seg) >= len(full),
                    "size": len(full),
                },
            )

    class _FakeDB:
        class sessionmaker:
            def __init__(self):
                pass

            async def __aenter__(self):
                return self

            async def __aexit__(self, *_a):
                pass

    orig_patch = mod._patch

    async def fake_patch(_db, _tid, **fields):
        patches.update(fields)
        return True

    mod._patch = fake_patch

    async def fake_audit(*_a, **_kw):
        return None

    orig_audit = mod._record_audit
    mod._record_audit = fake_audit
    try:
        asyncio.run(
            _run_transfer_inner(
                None,
                _FakeDB(),
                1,
                settings=settings,
                device_id=1,
                remote_path="C:/f.bin",
                storage_name="abc",
                expected_hint=len(full),
                limit_bytes=len(full),
                start_offset=800,
                agent_session=_FakeSession(),
            )
        )
    finally:
        mod._part_path = orig_part_fn
        mod._final_path = orig_final_fn
        mod._patch = orig_patch
        mod._record_audit = orig_audit

    assert final.read_bytes() == full
    assert patches["status"] == "ready"
    assert patches["sha256"] == hashlib.sha256(full).hexdigest()
