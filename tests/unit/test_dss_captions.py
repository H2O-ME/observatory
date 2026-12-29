from __future__ import annotations

import asyncio
import zipfile
from pathlib import Path
from types import SimpleNamespace

import pytest

import observatory.console.dss_captions as cap


def test_safe_extract_rejects_traversal(tmp_path: Path) -> None:
    zp = tmp_path / "bad.zip"
    with zipfile.ZipFile(zp, "w") as z:
        z.writestr("../evil.txt", "x")
    target = tmp_path / "models" / cap.MODEL_NAME
    target.parent.mkdir()
    with pytest.raises(RuntimeError):
        cap._safe_extract(zp, target)
    assert not (tmp_path / "evil.txt").exists()


def test_safe_extract_valid_model(tmp_path: Path) -> None:
    zp = tmp_path / "ok.zip"
    with zipfile.ZipFile(zp, "w") as z:
        z.writestr(f"{cap.MODEL_NAME}/conf/model.conf", "cfg")
        z.writestr(f"{cap.MODEL_NAME}/am/final.mdl", "m")
    target = tmp_path / "models" / cap.MODEL_NAME
    target.parent.mkdir()
    res = cap._safe_extract(zp, target)
    assert res.joinpath(cap.MODEL_READY_MARK).is_file()
    assert res.joinpath("conf", "model.conf").read_text() == "cfg"
    assert cap.model_status(SimpleNamespace(data_dir=tmp_path)) in ("ready", "downloading")


def test_caption_hub_idle_cleanup_and_fanout(monkeypatch, tmp_path: Path) -> None:
    settings = SimpleNamespace(data_dir=tmp_path)
    hub = cap.CaptionHub("cid-a", settings)
    cap._CAPTION_HUBS["cid-a"] = hub
    async def fake_boot():
        return None

    monkeypatch.setattr(hub, "_boot", fake_boot)

    async def run():
        q1 = await hub.add_subscriber()
        while not q1.empty():
            q1.get_nowait()
        q2 = await hub.add_subscriber()
        while not q2.empty():
            q2.get_nowait()
        hub._emit("hello")
        assert q1.get_nowait() == "hello"
        assert q2.get_nowait() == "hello"
        await hub.remove_subscriber(q1)
        await hub.remove_subscriber(q2)
        assert "cid-a" in cap._CAPTION_HUBS  # still inside 8s grace window
        hub._idle_stop()
        assert "cid-a" not in cap._CAPTION_HUBS
        assert hub._stop_evt.is_set()

    asyncio.run(run())
