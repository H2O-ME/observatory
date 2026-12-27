from __future__ import annotations

import asyncio
from types import SimpleNamespace

from observatory.console.dss_relay import RemoteHub, _auth_relay_ws, _parse_relay_frame


def _frame(kind: int, cid: str, mode: str, q_code: int, payload: bytes) -> bytes:
    c = cid.encode()
    m = mode.encode()
    return bytes([0xD5, 1, kind, q_code, (len(c) >> 8) & 0xFF, len(c) & 0xFF, len(m)]) + m + c + payload


def test_parse_relay_frame_roundtrip() -> None:
    raw = _frame(3, "1000043$1$0$0", "mp4", 1, b"mdat-payload")
    parsed = _parse_relay_frame(raw)
    assert parsed is not None
    kind, cid, key_str, payload = parsed
    assert kind == 3 and cid == "1000043$1$0$0" and key_str == "mp4:mid" and payload == b"mdat-payload"
    assert _parse_relay_frame(b"short") is None


def test_auth_relay_ws_uses_app_state_settings() -> None:
    # Regression: core.config.get_settings() takes no args; must read app.state.settings.
    fake_ws = SimpleNamespace(
        headers={"x-relay-token": "sk-test"},
        app=SimpleNamespace(state=SimpleNamespace(settings=SimpleNamespace(secret_key="sk-test"), db=None)),
    )
    assert asyncio.run(_auth_relay_ws(fake_ws)) is True

    bad_ws = SimpleNamespace(
        headers={"x-relay-token": "wrong"},
        app=SimpleNamespace(state=SimpleNamespace(settings=SimpleNamespace(secret_key="sk-test"), db=None)),
    )
    assert asyncio.run(_auth_relay_ws(bad_ws)) is False


def test_remote_hub_broadcasts_init_then_media_and_orders() -> None:
    class _Mgr:
        online = True

        def __init__(self) -> None:
            self.hubs = {}
            self.sent = []

        def send_json(self, m):
            self.sent.append(m)

        def send_stream_cmd(self, cmd, cid, mode, q, **_kw):
            self.sent.append({"cmd": cmd, "cid": cid, "mode": mode, "q": q})

        def pick_agent_for(self, cid, mode, q, exclude=""):
            return "agent-a"

        def _register(self, h):
            self.hubs[h.key] = h

        def _forget(self, h):
            self.hubs.pop(h.key, None)

        def _register(self, h):
            self.hubs[h.key] = h

        def _forget(self, h):
            self.hubs.pop(h.key, None)

    async def run() -> None:
        mgr = _Mgr()
        hub = RemoteHub("1000043$1$0$0", "mp4", "mid", mgr)  # type: ignore[arg-type]
        q = await hub.add_subscriber()
        hub.feed(2, b"INIT-BOX")
        hub.feed(3, b"MEDIA-1")
        hub.feed(3, b"MEDIA-2")
        got = []
        for _ in range(3):
            got.append(await asyncio.wait_for(q.get(), timeout=1))
        assert got[0] == b"INIT-BOX"
        assert b"MEDIA-1" in got and b"MEDIA-2" in got

        q2 = await hub.add_subscriber()
        first2 = await asyncio.wait_for(q2.get(), timeout=1)
        assert first2 == b"INIT-BOX"

        await hub.remove_subscriber(q)
        await hub.remove_subscriber(q2)
        hub.stop()

    asyncio.run(run())


def test_remote_hub_never_mixes_two_agents_and_resets_on_new_init() -> None:
    sent_cmds: list[dict] = []

    class _Mgr:
        online = True
        lane_agents = {1: "agent-a"}

        def __init__(self) -> None:
            self.hubs: dict = {}

        def send_stream_cmd(self, cmd, cid, mode, q, **kw):
            sent_cmds.append({"cmd": cmd, "kw": kw})

        def pick_agent_for(self, cid, mode, q, exclude=""):
            return "agent-a"

        def _register(self, hub):
            self.hubs[hub.key] = hub

        def _forget(self, hub):
            self.hubs.pop(hub.key, None)

    async def run() -> None:
        mgr = _Mgr()
        hub = RemoteHub("1000043$1$0$0", "mp4", "mid", mgr)  # type: ignore[arg-type]
        hub.source_agent = "agent-a"
        hub.header = b"INIT-A"
        q = await hub.add_subscriber()
        await q.get()  # header

        # Frames from agent-b while agent-a owns hub must be ignored completely.
        hub.feed(3, b"FOREIGN-MEDIA", agent="agent-b")
        assert q.empty()
        assert any(c["cmd"] == "stop" and c["kw"].get("target_agent") == "agent-b" for c in sent_cmds)

        # Owner media flows normally.
        hub.feed(3, b"OWN-MEDIA", agent="agent-a")
        assert await asyncio.wait_for(q.get(), timeout=1) == b"OWN-MEDIA"

        # Encoder restart sends a DIFFERENT moov: hub clears queue and ends subs to reconnect cleanly.
        hub.feed(2, b"INIT-NEW", agent="agent-a")
        assert hub.header == b"INIT-NEW"
        ended = await asyncio.wait_for(q.get(), timeout=1)
        assert ended == b""

    asyncio.run(run())


def test_remote_hub_restarts_dead_stream_and_fails_over_agents(monkeypatch) -> None:
    cmds: list[dict] = []

    class _Mgr:
        online = True
        lane_agents = {1: "SEEWO", 2: "BAN8"}

        def __init__(self) -> None:
            self.hubs: dict = {}

        def send_stream_cmd(self, cmd, cid, mode, q, **kw):
            cmds.append({"cmd": cmd, "kw": kw})

        def pick_agent_for(self, cid, mode, q, exclude=""):
            for a in ("BAN8", "SEEWO"):
                if a != exclude:
                    return a
            return "SEEWO"

        def _register(self, hub):
            self.hubs[hub.key] = hub

        def _forget(self, hub):
            self.hubs.pop(hub.key, None)

    clock = {"t": 1000.0}

    import observatory.console.dss_relay as mod

    monkeypatch.setattr(mod, "_hub_monotonic", lambda: clock["t"])
    orig_sleep = asyncio.sleep

    async def tick(_s: float) -> None:
        clock["t"] += 15.0
        await orig_sleep(0.001)

    monkeypatch.setattr(mod, "_hub_sleep", tick)
    monkeypatch.setattr(mod.RemoteHub, "renew_loop", lambda self: orig_sleep(10))

    async def run() -> None:
        mgr = _Mgr()
        hub = RemoteHub("1000043$1$0$0", "mp4", "mid", mgr)  # type: ignore[arg-type]
        q = await hub.add_subscriber()
        for _ in range(200):
            await orig_sleep(0.01)
            if hub.task is not None and hub.task.done():
                break
        assert hub.task is not None and hub.task.done()
        restarts = [c for c in cmds if c["cmd"] == "restart"]
        assert restarts, "stalled hub must command encoder restart on school agent"
        starts_to_other = [c for c in cmds if c["cmd"] == "start" and c["kw"].get("pinned_agent")]
        assert len({c["kw"]["pinned_agent"] for c in starts_to_other}) == 2
        assert q.get_nowait() == b""

    asyncio.run(run())


def test_stopping_remote_hub_never_revives_or_kills_successor_lease() -> None:
    cmds: list[dict] = []

    class _Mgr:
        online = True
        lane_agents = {1: "SEEWO"}

        def __init__(self) -> None:
            self.hubs: dict = {}

        def send_stream_cmd(self, cmd, cid, mode, q, **kw):
            cmds.append({"cmd": cmd, "kw": kw})

        def pick_agent_for(self, cid, mode, q, exclude=""):
            return "SEEWO"

        def _register(self, hub):
            self.hubs[hub.key] = hub

        def _forget(self, hub):
            if self.hubs.get(hub.key) is hub:
                self.hubs.pop(hub.key, None)

    async def run() -> None:
        import pytest

        mgr = _Mgr()
        old = RemoteHub("1000043$1$0$0", "mp4", "mid", mgr)  # type: ignore[arg-type]
        q1 = await old.add_subscriber()
        old._terminate_subscribers()
        assert old._stopping is True
        assert old.task is not None and not old.task.done()
        # Late joiner arriving while old._run finally block has not run yet MUST fail fast
        # so acquire_hub creates a brand-new RemoteHub generation.
        with pytest.raises(RuntimeError):
            await old.add_subscriber()
        # Fresh successor hub starts on the same channel.
        new_hub = RemoteHub("1000043$1$0$0", "mp4", "mid", mgr)  # type: ignore[arg-type]
        q2 = await new_hub.add_subscriber()
        cmds.clear()
        try:
            await old.task  # wait for old generation to finish its finally block
        except asyncio.CancelledError:
            pass
        assert not any(c["cmd"] == "stop" for c in cmds), "old hub must never send stop that cuts successor's lease"
        assert mgr.hubs.get(new_hub.key) is new_hub
        await new_hub.remove_subscriber(q2)
        await old.remove_subscriber(q1)
        new_hub.stop()

    asyncio.run(run())
