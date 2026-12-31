"""Relay cooldown / direct fallback / link-topology / link-mode tests."""

from __future__ import annotations

import asyncio
from types import SimpleNamespace

from observatory.console import dss as dss_mod
from observatory.console import dss_relay as relay_mod
from observatory.console import settings_store
from observatory.console.dss_relay import RelayManager, RemoteHub

CID = "1000043$1$0$0"


class _FakeLocalHub:
    def __init__(self, cid: str, mode: str, quality: str, settings: object) -> None:
        self.cid = cid
        self.mode = mode
        self.quality = quality
        self.settings = settings
        self.header = b""
        self.subs: set[asyncio.Queue[bytes]] = set()
        self._record_qs: set[asyncio.Queue[bytes]] = set()
        self._init_unread: dict[asyncio.Queue[bytes], bool] = {}
        self.task = None
        self._stopping = False
        self._produced_any = False
        self._last_media_mono = 0.0

    @property
    def ref_count(self) -> int:
        return len(self.subs)

    async def add_subscriber(self, *, for_recording: bool = False) -> asyncio.Queue[bytes]:
        q: asyncio.Queue[bytes] = asyncio.Queue()
        self.subs.add(q)
        if for_recording:
            self._record_qs.add(q)
        return q

    async def remove_subscriber(self, q: asyncio.Queue[bytes]) -> None:
        self._record_qs.discard(q)
        self.subs.discard(q)

    def stop(self) -> None:
        self._stopping = True


class _FakeAudioHub(_FakeLocalHub):
    def __init__(self, cid: str, settings: object) -> None:
        super().__init__(cid, "audio", "mid", settings)
        self.ref_count_value = 0

    @property
    def ref_count(self) -> int:  # type: ignore[override]
        return self.ref_count_value

    async def add_subscriber(self, *, for_recording: bool = False) -> asyncio.Queue[bytes]:
        q: asyncio.Queue[bytes] = asyncio.Queue()
        self.subs.add(q)
        self.ref_count_value += 1
        return q

    async def remove_subscriber(self, q: asyncio.Queue[bytes]) -> None:
        if q in self.subs:
            self.subs.discard(q)
            self.ref_count_value = max(0, self.ref_count_value - 1)

    def _kill(self) -> None:
        self._stopping = True


def _req(settings: object | None = None, db: object = None) -> SimpleNamespace:
    return SimpleNamespace(app=SimpleNamespace(state=SimpleNamespace(settings=settings or SimpleNamespace(), db=db)))


def test_single_agent_first_media_timeouts_enter_cooldown_and_fall_back_direct(monkeypatch) -> None:
    mgr = RelayManager()
    mgr.lanes = {1: object()}  # type: ignore[dict-item]
    mgr.lane_agents = {1: "SEEWO-20250522S"}
    cmds: list[tuple[str, dict]] = []
    mgr.send_stream_cmd = lambda cmd, cid, mode, q, **kw: cmds.append((cmd, kw))  # type: ignore[method-assign]
    mgr.pick_agent_for = lambda cid, mode, q, exclude="": "SEEWO-20250522S"  # type: ignore[method-assign]

    clock = {"t": 1000.0}
    monkeypatch.setattr(relay_mod, "_hub_monotonic", lambda: clock["t"])
    orig_sleep = asyncio.sleep

    async def tick(_s: float) -> None:
        clock["t"] += 15.0
        await orig_sleep(0.001)

    monkeypatch.setattr(relay_mod, "_hub_sleep", tick)
    monkeypatch.setattr(relay_mod.RemoteHub, "renew_loop", lambda self: orig_sleep(10))

    monkeypatch.setattr(relay_mod, "manager", mgr)
    monkeypatch.setattr(dss_mod, "StreamHub", _FakeLocalHub)
    dss_mod._hubs.clear()

    async def run() -> None:
        hub = RemoteHub(CID, "mp4", "mid", mgr)
        q = await hub.add_subscriber()
        for _ in range(200):
            await orig_sleep(0.005)
            if hub._stopping:
                break
        assert hub._stopping is True
        # First timeout restarted the only agent; second timeout must NOT self-switch again.
        assert hub.restart_count == 1
        assert [c for c, _ in cmds].count("restart") == 1
        assert CID in mgr.cooldown_until and mgr.in_cooldown(CID)
        assert await asyncio.wait_for(q.get(), timeout=1) == b""

        # Cooldown active: acquire_hub must build a local StreamHub, never a RemoteHub.
        settings = SimpleNamespace(dss_local_bridge_port=19100, dss_rtsp_tunnel_host="dss-rtsp.example.com")
        local, lq = await dss_mod.acquire_hub(CID, "mp4", "mid", settings)
        assert isinstance(local, _FakeLocalHub)
        assert not isinstance(local, RemoteHub)
        assert not mgr.hubs
        await local.remove_subscriber(lq)
        local.stop()
        dss_mod._hubs.clear()

    asyncio.run(run())


def test_direct_mode_retires_remote_hub_and_never_creates_remote(monkeypatch) -> None:
    mgr = RelayManager()
    mgr.lanes = {1: object()}  # type: ignore[dict-item]
    mgr.lane_agents = {1: "SEEWO"}
    mgr.apply_mode("direct")
    mgr.send_stream_cmd = lambda *a, **k: None  # type: ignore[method-assign]
    monkeypatch.setattr(relay_mod, "manager", mgr)
    monkeypatch.setattr(dss_mod, "StreamHub", _FakeLocalHub)
    monkeypatch.setattr(dss_mod, "AudioHub", _FakeAudioHub)
    dss_mod._hubs.clear()
    dss_mod._audio_hubs.clear()

    async def run() -> None:
        old = RemoteHub(CID, "mp4", "mid", mgr)
        old.pinned_agent = "SEEWO"
        mgr.hubs[(CID, "mp4", "mid")] = old
        dss_mod._hubs[(CID, "mp4", "mid")] = old
        settings = SimpleNamespace()
        hub, q = await dss_mod.acquire_hub(CID, "mp4", "mid", settings)
        assert isinstance(hub, _FakeLocalHub)
        assert old._stopping is True
        assert not any(isinstance(h, RemoteHub) for h in mgr.hubs.values())
        await hub.remove_subscriber(q)
        hub.stop()

        audio, aq = await dss_mod.acquire_audio_hub(CID, settings)
        assert isinstance(audio, _FakeAudioHub)
        assert not isinstance(audio, RemoteHub)
        await audio.remove_subscriber(aq)
        dss_mod._hubs.clear()
        dss_mod._audio_hubs.clear()

    asyncio.run(run())


def test_auto_mode_keeps_healthy_local_streamhub_even_when_relay_online(monkeypatch) -> None:
    mgr = RelayManager()
    mgr.lanes = {1: object()}  # type: ignore[dict-item]
    mgr.lane_agents = {1: "SEEWO"}
    mgr.apply_mode("auto")
    monkeypatch.setattr(relay_mod, "manager", mgr)
    dss_mod._hubs.clear()

    async def run() -> None:
        settings = SimpleNamespace()
        local = _FakeLocalHub(CID, "mp4", "mid", settings)
        local.subs.add(asyncio.Queue())  # already serving a viewer
        dss_mod._hubs[(CID, "mp4", "mid")] = local
        hub, q = await dss_mod.acquire_hub(CID, "mp4", "mid", settings)
        assert hub is local, "must keep streaming from healthy local hub instead of switching source"
        assert not mgr.hubs
        await hub.remove_subscriber(q)
        dss_mod._hubs.clear()

    asyncio.run(run())


def test_link_topology_contract_structure(monkeypatch) -> None:
    mgr = RelayManager()
    mgr.lanes = {1: object(), 2: object(), 3: object(), 4: object()}  # type: ignore[dict-item]
    mgr.lane_agents = {1: "SEEWO-20250522S", 2: "SEEWO-20250522S", 3: "SEEWO-20250522S", 4: "SEEWO-20250522S"}
    mgr.apply_mode("auto")
    for _ in range(4):
        mgr.agent_connected("SEEWO-20250522S")
    mgr.agent_disconnected("SEEWO-20250522S")
    mgr.agent_disconnected("SEEWO-20250522S")
    mgr.agent_disconnected("OFFLINE-HOST")
    monkeypatch.setattr(relay_mod, "manager", mgr)

    async def fake_bridge(_settings: object) -> bool:
        return True

    monkeypatch.setattr(dss_mod, "_bridge_healthy", fake_bridge)
    dss_mod._hubs.clear()
    settings = SimpleNamespace(dss_rtsp_tunnel_host="dss-rtsp.123423.xyz", dss_local_bridge_port=19100)

    async def run() -> None:
        hub = RemoteHub(CID, "mp4", "mid", mgr)
        hub.pinned_agent = "SEEWO-20250522S"
        hub.subs.add(asyncio.Queue())
        hub.feed(2, b"INIT-MOOV", agent="SEEWO-20250522S")
        hub.feed(3, b"FRAG-MDTA", agent="SEEWO-20250522S")
        key = (CID, "mp4", "mid")
        mgr.hubs[key] = hub
        dss_mod._hubs[key] = hub

        topo = await dss_mod.dss_link_topology(_req(settings), cid=CID)
        assert set(topo) == {"mode", "relay_online", "lane_count", "agents", "bridge", "stream"}
        assert topo["mode"] == "auto"
        assert topo["relay_online"] is True and topo["lane_count"] == 4
        assert topo["bridge"] == {"healthy": True, "host": "dss-rtsp.123423.xyz"}
        by_name = {a["name"]: a for a in topo["agents"]}
        assert set(by_name) >= {"SEEWO-20250522S", "OFFLINE-HOST"}
        online = by_name["SEEWO-20250522S"]
        assert set(online) == {
            "name", "lanes", "online", "connected_recent", "disconnected_recent",
            "bytes_recent", "media_age_s", "active_streams", "selected_for_cid",
            "is_source", "status",
        }
        assert online["lanes"] == 4 and online["online"] is True
        assert online["connected_recent"] == 4 and online["disconnected_recent"] == 2
        assert online["bytes_recent"] == len(b"INIT-MOOV") + len(b"FRAG-MDTA")
        assert online["active_streams"] == 1
        assert online["selected_for_cid"] is True and online["is_source"] is True
        assert online["status"] == "healthy"
        offline = by_name["OFFLINE-HOST"]
        assert offline["lanes"] == 0 and offline["online"] is False
        assert offline["status"] == "offline" and offline["media_age_s"] is None
        stream = topo["stream"]
        assert set(stream) == {
            "cid", "source_type", "source_agent", "quality", "mode",
            "viewers", "restarts", "fallback_active", "last_media_age_s",
        }
        assert stream["cid"] == CID
        assert stream["source_type"] == "relay"
        assert stream["source_agent"] == "SEEWO-20250522S"
        assert stream["quality"] == "mid" and stream["mode"] == "mp4"
        assert stream["viewers"] == 1 and stream["restarts"] == 0
        assert stream["fallback_active"] is False and stream["last_media_age_s"] is not None

        no_cid = await dss_mod.dss_link_topology(_req(settings), cid=None)
        assert no_cid["stream"] is None
        assert all(a["selected_for_cid"] is False and a["is_source"] is False for a in no_cid["agents"])

        dss_mod._hubs.clear()
        mgr.hubs.clear()

    asyncio.run(run())


def test_link_mode_endpoint_switches_and_persists(monkeypatch) -> None:
    from fastapi import FastAPI
    from fastapi.testclient import TestClient

    from observatory.console.deps import require_console_access
    from observatory.core.errors import install_error_handlers

    mgr = RelayManager()
    mgr.apply_mode("auto")
    monkeypatch.setattr(relay_mod, "manager", mgr)
    persisted: list[dict] = []

    class _FakeStore:
        async def patch(self, _session: object, updates: dict) -> dict:
            persisted.append(dict(updates))
            return dict(updates)

    monkeypatch.setattr(settings_store, "get_store", lambda: _FakeStore())

    class _FakeSessionCtx:
        async def __aenter__(self) -> object:
            return object()

        async def __aexit__(self, *_a: object) -> bool:
            return False

    class _FakeDB:
        def sessionmaker(self) -> _FakeSessionCtx:
            return _FakeSessionCtx()

    app = FastAPI()
    install_error_handlers(app)
    app.include_router(dss_mod.router)
    app.state.settings = SimpleNamespace(dss_rtsp_tunnel_host="", dss_local_bridge_port=19100)
    app.state.db = _FakeDB()
    app.dependency_overrides[require_console_access] = lambda: {"role": "admin"}
    with TestClient(app) as client:
        resp = client.post("/dss/link-mode", json={"mode": "direct"})
        assert resp.status_code == 200
        assert resp.json()["data"] == {"mode": "direct"}
        assert mgr.mode == "direct"
        assert persisted and persisted[-1] == {"dss_relay_mode": "direct"}

        bad = client.post("/dss/link-mode", json={"mode": "weird"})
        assert bad.status_code == 400
        assert mgr.mode == "direct"

        back = client.post("/dss/link-mode", json={"mode": "auto"})
        assert back.status_code == 200 and mgr.mode == "auto"
        assert persisted[-1] == {"dss_relay_mode": "auto"}
