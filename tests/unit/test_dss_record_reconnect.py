"""Recorder reconnect segmentation, remux verification and audio retention tests."""

from __future__ import annotations

import asyncio
import shutil
import struct
import subprocess
from pathlib import Path
from types import SimpleNamespace

import pytest

from observatory.console import dss_record as rec

CID = "1000043$1$0$0"


def _box(typ: bytes, payload: bytes) -> bytes:
    return struct.pack(">I", 8 + len(payload)) + typ + payload


def _init(tag: bytes) -> bytes:
    return _box(b"ftyp", b"isom0000") + _box(b"moov", tag * 32)


def _frag(payload: bytes, keyframe: bool = True) -> bytes:
    first_flags = 0x02000000 if keyframe else 0x01010000
    trun = (
        (12 + 4 + 4).to_bytes(4, "big")
        + b"trun"
        + b"\x00\x00\x00\x04"
        + (1).to_bytes(4, "big")
        + first_flags.to_bytes(4, "big")
    )
    return _box(b"moof", b"\x00" * 8 + trun) + _box(b"mdat", payload)


class _QueueHub:
    def __init__(self, header: bytes) -> None:
        self.header = header
        self.subs: list[asyncio.Queue[bytes]] = []

    async def add_subscriber(self, *, for_recording: bool = False):
        q: asyncio.Queue[bytes] = asyncio.Queue()
        self.subs.append(q)
        return q

    async def remove_subscriber(self, q: asyncio.Queue[bytes]) -> None:
        if q in self.subs:
            self.subs.remove(q)


def _install_recorder(monkeypatch, tmp_path: Path, hubs: list[_QueueHub], enqueued: list):
    calls = {"n": 0}

    async def fake_acquire(cid, mode, q, settings, for_recording=False):
        idx = min(calls["n"], len(hubs) - 1)
        calls["n"] += 1
        hub = hubs[idx]
        return hub, await hub.add_subscriber(for_recording=for_recording)

    monkeypatch.setattr(rec, "acquire_hub", fake_acquire)
    mgr = rec.DssRecorderManager()

    async def _noop_worker() -> None:
        await asyncio.Event().wait()

    mgr._run_remux_worker = _noop_worker  # type: ignore[method-assign]
    mgr.init(SimpleNamespace(data_dir=tmp_path))

    def fake_enqueue(vp, ap, out_name, label, has_real_audio=None):
        enqueued.append((vp, ap, out_name))

    mgr._enqueue_remux = fake_enqueue  # type: ignore[method-assign]
    return mgr, calls


def test_disconnect_cuts_segment_and_reconnect_with_same_moov_rolls_fresh_file(tmp_path: Path, monkeypatch) -> None:
    init = _init(b"A")  # identical moov bytes across encoder generations
    monkeypatch.setattr(rec, "SEGMENT_SECONDS", 30.0)
    monkeypatch.setattr(rec, "VIDEO_STALL_RECONNECT_S", 30.0)
    monkeypatch.setattr(rec, "RECONNECT_SPLIT_MIN_BYTES", 512)
    monkeypatch.setattr(rec, "RECONNECT_SPLIT_MIN_AGE_S", 0.1)

    hubs = [_QueueHub(init), _QueueHub(init)]
    enqueued: list = []

    async def run() -> None:
        mgr, calls = _install_recorder(monkeypatch, tmp_path, hubs, enqueued)
        mgr.start(CID, "1-301", with_audio=False)
        for _ in range(40):
            if hubs[0].subs:
                break
            await asyncio.sleep(0.02)
        q0 = hubs[0].subs[-1]
        q0.put_nowait(init)
        for i in range(6):
            q0.put_nowait(_frag(b"OLD-FRAME-" + bytes([65 + i]) * 300))
        await asyncio.sleep(0.35)
        q0.put_nowait(b"")  # encoder generation 1 ends
        for _ in range(100):
            if enqueued:
                break
            await asyncio.sleep(0.02)
        assert len(enqueued) == 1, "big pre-disconnect segment must be cut immediately"
        old_out_name = enqueued[0][2]
        assert mgr._segment_verify_full.get(old_out_name) is True

        # Wait for reacquire (1s retry backoff).
        for _ in range(150):
            if calls["n"] >= 2 and hubs[1].subs:
                break
            await asyncio.sleep(0.02)
        assert calls["n"] >= 2 and hubs[1].subs
        q1 = hubs[1].subs[-1]
        q1.put_nowait(init)  # same moov bytes, new encoder generation
        for i in range(4):
            q1.put_nowait(_frag(b"NEW-FRAME-" + bytes([97 + i]) * 300))
        await asyncio.sleep(0.35)
        await mgr.stop(CID)
        await mgr.close()

    asyncio.run(run())
    assert len(enqueued) >= 2, f"expected separate generation segments, got {enqueued}"
    old_vp = enqueued[0][0]
    new_vp = enqueued[-1][0]
    old_data = old_vp.read_bytes()
    new_data = new_vp.read_bytes()
    assert old_data.startswith(init) and new_data.startswith(init)
    assert old_data.count(b"moov") == 1 and new_data.count(b"moov") == 1
    assert b"OLD-FRAME" in old_data and b"NEW-FRAME" not in old_data
    assert b"NEW-FRAME" in new_data and b"OLD-FRAME" not in new_data


def test_small_segment_is_discarded_and_reconnect_starts_fresh_moov_file(tmp_path: Path, monkeypatch) -> None:
    init = _init(b"B")
    monkeypatch.setattr(rec, "SEGMENT_SECONDS", 30.0)
    monkeypatch.setattr(rec, "VIDEO_STALL_RECONNECT_S", 30.0)
    # Keep default split threshold (2048) so the tiny initial segment is not cut at disconnect.
    hubs = [_QueueHub(init), _QueueHub(init)]
    enqueued: list = []

    async def run() -> None:
        mgr, calls = _install_recorder(monkeypatch, tmp_path, hubs, enqueued)
        mgr.start(CID, "1-301", with_audio=False)
        for _ in range(40):
            if hubs[0].subs:
                break
            await asyncio.sleep(0.02)
        q0 = hubs[0].subs[-1]
        q0.put_nowait(init)
        q0.put_nowait(_frag(b"TINY-OLD"))
        await asyncio.sleep(0.2)
        q0.put_nowait(b"")
        for _ in range(150):
            if calls["n"] >= 2 and hubs[1].subs:
                break
            await asyncio.sleep(0.02)
        assert calls["n"] >= 2 and hubs[1].subs
        q1 = hubs[1].subs[-1]
        q1.put_nowait(init)
        for i in range(5):
            q1.put_nowait(_frag(b"NEW-FRAME-" + bytes([97 + i]) * 300))
        await asyncio.sleep(0.35)
        await mgr.stop(CID)
        await mgr.close()

    asyncio.run(run())
    assert len(enqueued) == 1, f"tiny old segment should be dropped, not mixed: {enqueued}"
    data = enqueued[0][0].read_bytes()
    assert data.startswith(init) and data.count(b"moov") == 1
    assert b"NEW-FRAME" in data and b"TINY-OLD" not in data


def test_remux_verification_failure_falls_back_to_rebuild(tmp_path: Path, monkeypatch) -> None:
    mgr = rec.DssRecorderManager()
    mgr.rec_dir = tmp_path
    mgr._remux_queue = asyncio.Queue()
    vp = tmp_path / "rec_1700000000000_1-301.video.part"
    vp.write_bytes(b"v" * 4096)
    out_name = "2026-12-29_10-00-00_1-301.mp4"
    mgr._segment_quality[out_name] = "720p"
    mgr._segment_verify_full[out_name] = True
    cmds: list[list[str]] = []
    verify_calls = {"n": 0}

    async def fake_encode(ffmpeg, cmd, tmp_out, **_kw):
        cmds.append(list(cmd))
        tmp_out.write_bytes(b"copy" * 500)
        return True, b""

    async def fake_verify(ffmpeg, path, **_kw):
        verify_calls["n"] += 1
        assert Path(path).exists()
        return False  # copy output cannot be decoded -> must fall back

    monkeypatch.setattr(mgr, "_encode_segment_once", fake_encode)
    monkeypatch.setattr(mgr, "_verify_remux_output", fake_verify)

    ok = asyncio.run(mgr._remux_item("ffmpeg", vp, None, out_name, False))
    assert ok is True
    assert verify_calls["n"] == 1
    assert len(cmds) == 2
    assert "-c:v" in cmds[0] and cmds[0][cmds[0].index("-c:v") + 1] == "copy"
    assert "-c:v" in cmds[1] and cmds[1][cmds[1].index("-c:v") + 1] == "libx264"
    assert any("setpts=N/" in arg for arg in cmds[1])
    assert (tmp_path / out_name).exists()
    assert not vp.exists()
    assert out_name not in mgr._segment_verify_full


def test_unmarked_segment_skips_full_decode_verification(tmp_path: Path, monkeypatch) -> None:
    mgr = rec.DssRecorderManager()
    mgr.rec_dir = tmp_path
    vp = tmp_path / "rec_1700000000001_1-301.video.part"
    vp.write_bytes(b"v" * 4096)
    out_name = "2026-12-29_10-00-01_1-301.mp4"
    cmds: list[list[str]] = []

    async def fake_encode(_ffmpeg, cmd, tmp_out, **_kw):
        cmds.append(list(cmd))
        tmp_out.write_bytes(b"valid" * 500)
        return True, b""

    async def should_not_verify(*_a, **_k):
        raise AssertionError("fast path must not run full decode verification")

    monkeypatch.setattr(mgr, "_encode_segment_once", fake_encode)
    monkeypatch.setattr(mgr, "_verify_remux_output", should_not_verify)
    assert asyncio.run(mgr._remux_item("ffmpeg", vp, None, out_name, False)) is True
    assert len(cmds) == 1


@pytest.mark.skipif(shutil.which("ffmpeg") is None, reason="ffmpeg not installed")
def test_verify_remux_output_detects_garbage_and_accepts_decodable_mp4(tmp_path: Path) -> None:
    mgr = rec.DssRecorderManager()
    bad = tmp_path / "bad.mp4"
    bad.write_bytes(b"not-a-video" * 300)
    assert asyncio.run(mgr._verify_remux_output("ffmpeg", bad, timeout=20.0)) is False

    good = tmp_path / "good.mp4"
    subprocess.run(
        [
            "ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error", "-y",
            "-f", "lavfi", "-i", "testsrc=size=64x64:rate=10", "-t", "1.5",
            "-c:v", "libx264", "-pix_fmt", "yuv420p", str(good),
        ],
        capture_output=True,
        timeout=30,
        check=False,
    )
    if good.exists() and good.stat().st_size > 1024:
        assert asyncio.run(mgr._verify_remux_output("ffmpeg", good, timeout=20.0)) is True


def test_keep_recent_audio_keeps_newest_chunks() -> None:
    q: asyncio.Queue[bytes] = asyncio.Queue()
    for i in range(60):
        q.put_nowait(bytes([i % 256]) * 3200)
    kept = rec.keep_recent_audio(q)
    assert kept == rec.AUDIO_RECONNECT_KEEP_CHUNKS == 20
    remaining: list[bytes] = []
    while not q.empty():
        remaining.append(q.get_nowait())
    assert len(remaining) == 20
    assert remaining[0] == bytes([40]) * 3200
    assert remaining[-1] == bytes([59]) * 3200

    # Oversized chunks: keep only the newest one (~100KB <= 128KB budget).
    q2: asyncio.Queue[bytes] = asyncio.Queue()
    for i in range(3):
        q2.put_nowait(bytes([i + 1]) * 100_000)
    kept2 = rec.keep_recent_audio(q2)
    assert kept2 == 1
    assert q2.get_nowait() == b"\x03" * 100_000
    assert q2.empty()
