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
