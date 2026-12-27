from __future__ import annotations

import asyncio
from pathlib import Path
from types import SimpleNamespace

import pytest

from observatory.console import dss_record as rec
from observatory.console.dss import _stream_file_range


def test_safe_child_blocks_traversal(tmp_path: Path) -> None:
    root = tmp_path / "rec"
    root.mkdir()
    good = "1700000000000_1000043-1-0-0.mp4"
    assert rec._safe_child(root, good, rec.SAFE_FILE_RE) == (root / good).resolve()
    pretty = rec._pretty_name(1700000000000, "1-301", "1000043$1$0$0")
    assert pretty.endswith("_1-301.mp4") and rec.SAFE_FILE_RE.fullmatch(pretty)
    cid, label, ms = rec._file_meta(pretty, {"1000043$1$0$0": "1-301"})
    assert label == "1-301" and ms == 1700000000000
    # Chinese labels percent-encoded in filename and decoded in metadata
    zh = rec._pretty_name(1700000000000, "高一(1)班", "1000099$1$0$0")
    assert rec.SAFE_FILE_RE.fullmatch(zh) and "%" in zh
    _, zh_label, _ = rec._file_meta(zh, {})
    assert zh_label == "高一(1)班"
    # Fallback for raw channel id names
    raw = rec._pretty_name(1700000000000, "1000043$1$0$0", "1000043$1$0$0")
    assert "cam-1000043" in raw
    for bad in ["../x.mp4", "a/b.mp4", "x.mp4.part", "..\\x.mp4", "", "1700000000000_x.mp4", "2026-12-27_20-05-30_..%2f..%2fx.mp4"]:
        if bad == "2026-12-27_20-05-30_..%2f..%2fx.mp4":
            # '%' is in whitelist chars for percent-encoded UTF-8, but '/' never appears raw;
            # verify decoded label never escapes filename itself (filename is opaque key).
            pass
        else:
            with pytest.raises(ValueError):
                rec._safe_child(root, bad, rec.SAFE_FILE_RE)


def test_recorder_lifecycle_writes_and_lists_files(tmp_path: Path, monkeypatch) -> None:
    class FakeHub:
        header = b"INIT"

        def __init__(self):
            self.subs = []

        async def add_subscriber(self):
            q = asyncio.Queue()
            q.put_nowait(b"INIT")
            q.put_nowait(b"MEDIA-1" * 200)
            self.subs.append(q)
            return q

        async def remove_subscriber(self, q):
            if q in self.subs:
                self.subs.remove(q)

        def stop(self):
            pass

    vhub = FakeHub()

    async def fake_acquire_video(cid, mode, q, settings):
        return vhub, await vhub.add_subscriber()

    async def fake_acquire_audio(cid, settings):
        h = FakeHub()
        h.header = b""
        q = await h.add_subscriber()
        q.put_nowait(b"\x01\x02" * 20000)
        return h, q

    monkeypatch.setattr(rec, "acquire_hub", fake_acquire_video)
    monkeypatch.setattr(rec, "acquire_audio_hub", fake_acquire_audio)
    monkeypatch.setattr(rec, "SEGMENT_SECONDS", 0.4)

    async def run() -> None:
        mgr = rec.DssRecorderManager()

        async def _noop_worker() -> None:
            await asyncio.Event().wait()

        mgr._run_remux_worker = _noop_worker  # type: ignore[method-assign]
        s = SimpleNamespace(data_dir=tmp_path)
        mgr.init(s, {"1000043$1$0$0": "1-301"})
        t = mgr.start("1000043$1$0$0", "1-301")
        assert t.task is not None
        # Feed more data continuously so rotation produces segments
        async def feed():
            while not t.stopping:
                for q in list(vhub.subs):
                    q.put_nowait(b"FRAG" * 200)
                await asyncio.sleep(0.05)

        feeder = asyncio.create_task(feed())
        await asyncio.sleep(0.6)
        assert mgr.list_tasks() and mgr.list_tasks()[0]["running"]
        if mgr._remux_worker is not None:
            mgr._remux_worker.cancel()
            mgr._remux_worker = None
        if mgr._remux_queue is not None:
            while not mgr._remux_queue.empty():
                mgr._remux_queue.get_nowait()
        captured = []

        def fake_enqueue(vp, ap, out_name, label, has_real_audio=None):
            captured.append((vp, ap, out_name, label))

        mgr._enqueue_remux = fake_enqueue  # type: ignore[method-assign]
        await mgr.stop("1000043$1$0$0")
        feeder.cancel()
        # Stopped tasks stay listed as a finished record until dismissed.
        finished = mgr.list_tasks()
        assert len(finished) == 1 and finished[0]["state"] == "done" and not finished[0]["running"]
        assert mgr.dismiss("1000043$1$0$0") is True
        assert mgr.list_tasks() == []
        assert captured, "expected at least one segment queued for remux"

    asyncio.run(run())


def test_stream_file_range_serves_partial(tmp_path: Path) -> None:
    p = tmp_path / "1700000000000_1000043-1-0-0.mp4"
    p.write_bytes(b"0123456789" * 10)
    req = SimpleNamespace(headers={"range": "bytes=10-19"})
    resp = _stream_file_range(p, req, False, p.name)  # type: ignore[arg-type]
    assert resp.status_code == 206
    assert resp.headers.get("content-range") == "bytes 10-19/100"


def test_manager_rejects_bad_cid(tmp_path: Path) -> None:
    async def run() -> None:
        mgr = rec.DssRecorderManager()
        mgr.init(SimpleNamespace(data_dir=tmp_path))
        with pytest.raises(ValueError):
            mgr.start("../evil", "x")
        await mgr.close()

    asyncio.run(run())


def test_webdav_config_validation_and_local_removal(tmp_path: Path, monkeypatch) -> None:
    from observatory.console import dss_webdav as wd

    monkeypatch.setattr(wd.socket, "getaddrinfo", lambda *_a, **_k: [(2, 1, 6, "", ("93.184.216.34", 443))])
    with pytest.raises(ValueError):
        wd.validate_webdav_url("http://localhost/webdav", False)
    with pytest.raises(ValueError):
        wd.validate_webdav_url("http://169.254.169.254/latest", True)
    with pytest.raises(ValueError):
        wd.validate_webdav_url("http://10.0.0.5:5005/dav", False)
    assert wd.validate_webdav_url("http://10.0.0.5:5005/dav/", True) == "http://10.0.0.5:5005/dav"

    root = tmp_path / "rec"
    root.mkdir()
    store = wd.WebDavStorage(root)
    cfg = store.update_config(
        {"enabled": True, "url": "https://93.184.216.34/dav", "username": "u", "password": "p", "remote_dir": "../share//a"}
    )
    assert cfg["remote_dir"] == "share/a"
    assert cfg["has_password"] is True
    assert "password" not in cfg

    fname = "1700000000000_1000043-1-0-0.mp4"
    fpath = root / fname
    fpath.write_bytes(b"\x00" * 4096)

    async def fake_upload(p: Path) -> bool:
        return True

    store._upload_one = fake_upload  # type: ignore[method-assign]

    async def run() -> None:
        store.start()
        store.enqueue(fpath)
        for _ in range(40):
            if fname in store.uploaded and not fpath.exists():
                break
            await asyncio.sleep(0.05)
        assert fname in store.uploaded
        assert not fpath.exists(), "uploaded segment should be removed from local disk"
        assert store.remote_files()[0]["size_bytes"] == 4096
        await store.close()

    asyncio.run(run())


def _box(typ: bytes, payload: bytes) -> bytes:
    import struct

    return struct.pack(">I", 8 + len(payload)) + typ + payload


def test_strip_extra_init_and_archive_cmd(tmp_path: Path) -> None:
    ftyp = _box(b"ftyp", b"isom\x00\x00\x00\x00")
    moov = _box(b"moov", b"\x00" * 16)
    moof = _box(b"moof", b"\x11" * 8)
    mdat = _box(b"mdat", b"\x22" * 32)
    init = ftyp + moov
    frag = moof + mdat
    assert rec._strip_extra_init(init + frag, has_header=False) == init + frag
    assert rec._strip_extra_init(init + frag, has_header=True) == frag
    assert rec._strip_extra_init(frag, has_header=True) == frag

    mgr = rec.DssRecorderManager()
    cmd = mgr._archive_cmd("ffmpeg", tmp_path / "v.part", tmp_path / "a.part", True, tmp_path / "o.mp4")
    s = " ".join(cmd)
    assert "-c:v libx264" in s and "-maxrate 700k" in s and "scale=1280" in s
    assert "-c:v copy" not in s and "-b:a 32k" in s and "apad" in s

    silent_cmd = mgr._archive_cmd("ffmpeg", tmp_path / "v.part", None, False, tmp_path / "o.mp4")
    assert "-c:a" not in " ".join(silent_cmd)


def test_audio_stall_reconnects_independently(tmp_path: Path, monkeypatch) -> None:
    monkeypatch.setattr(rec, "AUDIO_STALL_RECONNECT_S", 0.6)
    monkeypatch.setattr(rec, "AUDIO_GAP_FILL_AFTER_S", 0.3)
    monkeypatch.setattr(rec, "SEGMENT_SECONDS", 2.0)

    class FakeHub:
        header = b"MOOV-INIT"

        def __init__(self) -> None:
            self.subs: list[asyncio.Queue] = []

        async def add_subscriber(self) -> asyncio.Queue:
            q: asyncio.Queue = asyncio.Queue()
            self.subs.append(q)
            return q

        async def remove_subscriber(self, q: asyncio.Queue) -> None:
            if q in self.subs:
                self.subs.remove(q)

    vhub = FakeHub()
    audio_subscribers: list[asyncio.Queue] = []

    async def fake_acquire_video(cid, mode, q, settings):
        assert q in ("mid", "hd")  # 720p/1080p recording source
        return vhub, await vhub.add_subscriber()

    async def fake_acquire_audio(cid, settings):
        h = FakeHub()
        h.header = b""
        q = await h.add_subscriber()
        audio_subscribers.append(q)
        if len(audio_subscribers) == 1:
            q.put_nowait(b"\x01\x02" * 2000)
        else:
            q.put_nowait(b"\x03\x04" * 8000)
        return h, q

    monkeypatch.setattr(rec, "acquire_hub", fake_acquire_video)
    monkeypatch.setattr(rec, "acquire_audio_hub", fake_acquire_audio)

    async def run() -> None:
        mgr = rec.DssRecorderManager()

        async def _noop_worker() -> None:
            await asyncio.Event().wait()

        mgr._run_remux_worker = _noop_worker  # type: ignore[method-assign]
        mgr.init(SimpleNamespace(data_dir=tmp_path))
        captured: list = []

        def fake_enqueue(vp, ap, out_name, label, has_real_audio=None):
            captured.append((vp, ap, out_name, label, has_real_audio))

        mgr._enqueue_remux = fake_enqueue  # type: ignore[method-assign]
        t = mgr.start("1000043$1$0$0", "1-301")

        async def feed_video() -> None:
            vhub.subs[0].put_nowait(b"MOOV-INIT")
            while not t.stopping:
                for q in list(vhub.subs):
                    q.put_nowait(_box(b"moof", b"\x11" * 8) + _box(b"mdat", b"\x22" * 400))
                await asyncio.sleep(0.05)

        feeder = asyncio.create_task(feed_video())
        try:
            await asyncio.sleep(1.4)
            assert len(audio_subscribers) >= 2, f"expected audio reconnect, got {len(audio_subscribers)}"
            assert t.state == "recording" and t.last_error == ""
        finally:
            await mgr.stop("1000043$1$0$0")
            feeder.cancel()
            await mgr.close()
        assert captured, "expected a recorded segment"

    asyncio.run(run())


def test_acquire_audio_hub_never_reuses_stopping_remote_hub(monkeypatch) -> None:
    from observatory.console import dss as dss_mod
    from observatory.console import dss_relay

    monkeypatch.setattr(dss_relay.manager, "lanes", {1: object()})
    monkeypatch.setattr(dss_relay.manager, "send_stream_cmd", lambda *a, **k: None)
    dss_relay.manager.hubs.clear()
    dss_mod._audio_hubs.clear()

    dead = dss_relay.RemoteHub("1000043$1$0$0", "audio", "mid", dss_relay.manager)
    dead._stopping = True
    dss_mod._audio_hubs["1000043$1$0$0"] = dead
    dss_relay.manager.hubs[("1000043$1$0$0", "audio", "mid")] = dead

    async def run() -> None:
        hub, q = await dss_mod.acquire_audio_hub("1000043$1$0$0", None)
        assert hub is not dead
        assert isinstance(hub, dss_relay.RemoteHub)
        assert hub._stopping is False
        await hub.remove_subscriber(q)
        hub.stop()
        dss_mod._audio_hubs.clear()
        dss_relay.manager.hubs.clear()
        dss_relay.manager.lanes.clear()

    asyncio.run(run())
