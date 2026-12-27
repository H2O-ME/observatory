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
    for bad in ["../x.mp4", "a/b.mp4", "x.mp4.part", "..\\x.mp4", "", "1700000000000_x.mp4"]:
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

        def fake_enqueue(vp, ap, out_name, label):
            captured.append((vp, ap, out_name, label))

        mgr._enqueue_remux = fake_enqueue  # type: ignore[method-assign]
        await mgr.stop("1000043$1$0$0")
        feeder.cancel()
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
