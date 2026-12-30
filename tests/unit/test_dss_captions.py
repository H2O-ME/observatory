from __future__ import annotations

import asyncio
import io
import json
import queue
import tarfile
import threading
from pathlib import Path
from types import SimpleNamespace

import numpy as np
import pytest

import observatory.console.dss_captions as cap


def _tar_bz2(path: Path, members: dict[str, bytes]) -> None:
    with tarfile.open(path, "w:bz2") as tf:
        for name, data in members.items():
            info = tarfile.TarInfo(name)
            info.size = len(data)
            tf.addfile(info, io.BytesIO(data))


def _pcm(seconds: float, amp: float, freq: float = 440.0) -> bytes:
    n = int(cap.SAMPLE_RATE * seconds)
    t = np.arange(n, dtype=np.float32) / cap.SAMPLE_RATE
    samples = (np.sin(2 * np.pi * freq * t) * amp * 32767).astype(np.int16)
    return samples.tobytes()


class _FakeSeg:
    def __init__(self, samples: list[float], start: int = 0) -> None:
        self.samples = samples
        self.start = start


class FakeVad:
    """Duck-typed stand-in for sherpa-onnx VoiceActivityDetector."""

    def __init__(self, min_silence_chunks: int = 3, open_rms: float = 0.01) -> None:
        self._queue: list[_FakeSeg] = []
        self._current: list[float] = []
        self._in_speech = False
        self._silence_chunks = 0
        self._min_silence_chunks = min_silence_chunks
        self._open_rms = open_rms

    def accept_waveform(self, samples) -> None:
        arr = np.asarray(samples, dtype=np.float32)
        rms = float(np.sqrt(np.mean(arr * arr))) if arr.size else 0.0
        if rms > self._open_rms:
            self._in_speech = True
            self._silence_chunks = 0
            self._current.extend(float(x) for x in arr)
        elif self._in_speech:
            self._silence_chunks += 1
            self._current.extend(float(x) for x in arr)
            if self._silence_chunks >= self._min_silence_chunks:
                self._queue.append(_FakeSeg(self._current))
                self._current = []
                self._in_speech = False
                self._silence_chunks = 0

    def empty(self) -> bool:
        return not self._queue

    @property
    def front(self) -> _FakeSeg:
        return self._queue[0]

    def pop(self) -> None:
        self._queue.pop(0)

    def is_speech_detected(self) -> bool:
        return self._in_speech

    @property
    def current_segment(self) -> _FakeSeg:
        return _FakeSeg(self._current)

    def reset(self) -> None:
        self._queue.clear()
        self._current.clear()
        self._in_speech = False
        self._silence_chunks = 0

    def flush(self) -> None:
        if self._current:
            self._queue.append(_FakeSeg(self._current))
            self._current = []
        self._in_speech = False


def test_safe_extract_rejects_traversal(tmp_path: Path) -> None:
    archive = tmp_path / "bad.tar.bz2"
    _tar_bz2(archive, {"../evil.txt": b"x"})
    target = tmp_path / "models" / cap.MODEL_NAME
    target.parent.mkdir()
    with pytest.raises(RuntimeError):
        cap._safe_extract(archive, target)
    assert not (tmp_path / "evil.txt").exists()


def test_safe_extract_valid_model(tmp_path: Path, monkeypatch) -> None:
    monkeypatch.setattr(cap, "_MODEL_CACHE", None)
    monkeypatch.setattr(cap, "_MODEL_ERR", "")
    archive = tmp_path / "ok.tar.bz2"
    _tar_bz2(
        archive,
        {
            f"{cap.MODEL_NAME}/model.int8.onnx": b"m",
            f"{cap.MODEL_NAME}/tokens.txt": b"a 1\n",
        },
    )
    target = tmp_path / "models" / cap.MODEL_NAME
    target.parent.mkdir()
    res = cap._safe_extract(archive, target)
    assert res.joinpath(cap.MODEL_READY_MARK).is_file()
    assert res.joinpath("model.int8.onnx").read_bytes() == b"m"
    assert cap.model_status(SimpleNamespace(data_dir=tmp_path)) in ("ready", "downloading")
    # VAD file is required for the full model to be considered ready.
    assert not cap._model_files_ready(res)
    res.joinpath(cap.VAD_MODEL_FILE).write_bytes(b"vad")
    assert cap._model_files_ready(res)


def test_safe_extract_requires_model_files(tmp_path: Path) -> None:
    archive = tmp_path / "incomplete.tar.bz2"
    _tar_bz2(archive, {f"{cap.MODEL_NAME}/tokens.txt": b"a 1\n"})
    target = tmp_path / "models" / cap.MODEL_NAME
    target.parent.mkdir()
    with pytest.raises(RuntimeError):
        cap._safe_extract(archive, target)


def test_clean_caption_text() -> None:
    assert cap.clean_caption_text("<|zh|> 今天 天气 真不错，Hello World  ") == "今天天气真不错，Hello World"
    assert cap.clean_caption_text(" [unk] 你好 <unk> ") == "你好"
    assert cap.clean_caption_text("") == ""


def test_streaming_segmenter_partial_and_final() -> None:
    vad = FakeVad(min_silence_chunks=3)
    seg = cap.StreamingSegmenter(vad)
    events: list[tuple[str, int]] = []
    # 0.5s quiet room noise: must not open a segment.
    for _ in range(5):
        for kind, samples in seg.feed(_pcm(0.1, 0.0005, 100.0)):
            events.append((kind, int(samples.size)))
    assert events == []
    # 1.0s speech in 100ms AudioHub-style chunks: first partial after ~0.6s.
    for _ in range(10):
        for kind, samples in seg.feed(_pcm(0.1, 0.2, 440.0)):
            events.append((kind, int(samples.size)))
    assert [k for k, _ in events].count("partial") >= 1
    assert not any(k == "final" for k, _ in events)
    # 0.5s silence: the VAD finalizes the sentence exactly once.
    for _ in range(5):
        for kind, samples in seg.feed(_pcm(0.1, 0.0005, 100.0)):
            events.append((kind, int(samples.size)))
    finals = [n for k, n in events if k == "final"]
    assert len(finals) == 1
    assert finals[0] >= int(cap.SAMPLE_RATE * 0.9)


def test_streaming_segmenter_partial_cadence() -> None:
    seg = cap.StreamingSegmenter(FakeVad(min_silence_chunks=10))
    events: list[tuple[str, int]] = []
    for _ in range(25):  # 2.5s continuous speech
        for kind, samples in seg.feed(_pcm(0.1, 0.2, 440.0)):
            events.append((kind, int(samples.size)))
    partials = [n for k, n in events if k == "partial"]
    # 0.6s first partial, then every 0.8s: 0.6s, 1.4s, 2.2s -> 3 updates.
    assert len(partials) == 3
    assert partials[0] >= int(cap.SAMPLE_RATE * 0.6)


def test_streaming_segmenter_flush_emits_tail() -> None:
    seg = cap.StreamingSegmenter(FakeVad(min_silence_chunks=10))
    for _ in range(5):
        seg.feed(_pcm(0.1, 0.2, 440.0))
    events = seg.flush()
    assert [k for k, _ in events] == ["final"]
    assert int(events[0][1].size) >= int(cap.SAMPLE_RATE * 0.5)


def test_caption_hub_queue_is_bounded() -> None:
    hub = cap.CaptionHub("cid-q", SimpleNamespace(data_dir="/tmp"))
    assert 0 < hub._in_q.maxsize <= int(cap._MAX_CAPTION_AGE_S * 10)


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


class _Recognizer:
    def __init__(self, on_decode=lambda: None) -> None:
        self.calls = 0
        self.on_decode = on_decode

    def create_stream(self):
        return SimpleNamespace(accept_waveform=lambda *args: None, result=SimpleNamespace(text="测试字幕"))

    def decode_stream(self, stream) -> None:
        self.calls += 1
        self.on_decode()


@pytest.mark.parametrize("kind", ["partial", "final"])
def test_decode_lock_wait_is_bounded(monkeypatch, kind) -> None:
    waits = []

    class BusyLock:
        def acquire(self, *, timeout):
            waits.append(timeout)
            return False

    monkeypatch.setattr(cap, "_DECODE_LOCK", BusyLock())
    rec = _Recognizer()
    hub = cap.CaptionHub("busy", None)
    assert hub._decode(rec, np.ones(1600), is_final=kind == "final") == ""
    assert len(waits) == 1
    assert 0 < waits[0] <= (cap._FINAL_DECODE_WAIT_S if kind == "final" else cap._DECODE_WAIT_S)
    assert rec.calls == 0


@pytest.mark.parametrize("stage", ["before", "locked", "decoded"])
@pytest.mark.parametrize("reason", ["stale", "stopped"])
def test_decode_checks_age_and_stop_at_each_stage(monkeypatch, stage, reason) -> None:
    now = [100.0]
    monkeypatch.setattr(cap.time, "monotonic", lambda: now[0])
    hub = cap.CaptionHub("deadline", None)

    def invalidate():
        if reason == "stopped":
            hub._stop_evt.set()
        else:
            now[0] += cap._MAX_CAPTION_AGE_S + 1

    class Lock:
        released = False

        def acquire(self, *, timeout):
            if stage == "locked":
                invalidate()
            return True

        def release(self):
            self.released = True

    lock = Lock()
    monkeypatch.setattr(cap, "_DECODE_LOCK", lock)
    rec = _Recognizer(invalidate if stage == "decoded" else lambda: None)
    if stage == "before":
        invalidate()
    assert hub._decode(rec, np.ones(1600), received_at=100.0) == ""
    assert rec.calls == (1 if stage == "decoded" else 0)
    assert lock.released == (stage != "before")


def test_emit_rechecks_deadline_on_event_loop(monkeypatch) -> None:
    now = [100.0]
    monkeypatch.setattr(cap.time, "monotonic", lambda: now[0])
    hub = cap.CaptionHub("emit", None)
    q = asyncio.Queue()
    hub.subs.add(q)
    callbacks = []
    hub._loop = SimpleNamespace(is_closed=lambda: False, call_soon_threadsafe=lambda *args: callbacks.append(args))
    hub._emit_threadsafe("late", 100.0)
    now[0] += cap._MAX_CAPTION_AGE_S + 1
    callback, *args = callbacks.pop()
    callback(*args)
    assert q.empty()
    hub._stop_evt.set()
    hub._emit("stopped")
    assert q.empty()


def test_segmenter_reset_discards_disconnected_utterance() -> None:
    seg = cap.StreamingSegmenter(FakeVad())
    for _ in range(10):
        seg.feed(_pcm(0.1, 0.2, 440))
    seg.reset()
    events = []
    for _ in range(10):
        events.extend(seg.feed(_pcm(0.1, 0.2, 880)))
    for _ in range(3):
        events.extend(seg.feed(_pcm(0.1, 0)))
    assert [kind for kind, _ in events].count("partial") == 1
    finals = [samples for kind, samples in events if kind == "final"]
    assert len(finals) == 1
    assert finals[0].size == int(1.3 * cap.SAMPLE_RATE)


@pytest.mark.parametrize("reason", ["sequence", "marked", "time", "expired"])
def test_worker_resets_on_discontinuity_without_flushing(monkeypatch, reason) -> None:
    monkeypatch.setattr(cap.time, "monotonic", lambda: 100.0)
    hub = cap.CaptionHub("gap", None)
    fed, resets = [], []

    class Segmenter:
        def __init__(self, vad):
            pass

        def feed(self, pcm):
            fed.append(pcm)
            return []

        def reset(self):
            resets.append(True)

        def flush(self):
            pytest.fail("worker must not flush on exit")

    monkeypatch.setattr(cap, "get_shared_recognizer", lambda settings: _Recognizer())
    monkeypatch.setattr(cap, "build_vad", lambda settings: None)
    monkeypatch.setattr(cap, "StreamingSegmenter", Segmenter)
    hub._in_q.put(cap._PcmFrame(b"first", 99.0, 1))
    hub._in_q.put(cap._PcmFrame(
        b"second", 97.0 if reason == "expired" else (100.0 if reason == "time" else 99.1),
        3 if reason == "sequence" else 2, reason == "marked",
    ))
    hub._in_q.put(None)
    hub._recognize_loop()
    assert len(resets) == 1
    assert fed == ([b"first"] if reason == "expired" else [b"first", b"second"])


def test_stop_during_inference_discards_results_and_tail(monkeypatch) -> None:
    hub = cap.CaptionHub("stop", None)
    rec = _Recognizer(hub.stop)
    emitted = []

    class Segmenter:
        def __init__(self, vad):
            pass

        def feed(self, pcm):
            return [("partial", np.ones(1600)), ("final", np.ones(1600))]

        def flush(self):
            pytest.fail("stopped worker must not flush")

    monkeypatch.setattr(cap, "get_shared_recognizer", lambda settings: rec)
    monkeypatch.setattr(cap, "build_vad", lambda settings: None)
    monkeypatch.setattr(cap, "StreamingSegmenter", Segmenter)
    monkeypatch.setattr(hub, "_emit_threadsafe", lambda *args: emitted.append(args))
    hub._in_q.put(cap._PcmFrame(b"pcm", cap.time.monotonic(), 1))
    hub._recognize_loop()
    assert rec.calls == 1
    assert emitted == []
    assert hub._stop_evt.is_set()


def test_pump_keeps_newest_candidate_and_marks_queue_drops(monkeypatch) -> None:
    import observatory.console.dss as dss

    async def run():
        hub = cap.CaptionHub("pump", None)
        aq = asyncio.Queue()
        for n in range(1, 21):
            aq.put_nowait(bytes([n, 0]))
        for n in range(cap._IN_QUEUE_MAX):
            hub._in_q.put(cap._PcmFrame(b"old", 0.0, n))

        async def acquire(*args):
            return SimpleNamespace(task=None), aq

        monkeypatch.setattr(dss, "acquire_audio_hub", acquire)
        task = asyncio.create_task(hub._pump_pcm_loop())
        try:
            for _ in range(100):
                await asyncio.sleep(0)
                if aq.empty() and hub._in_q.queue[-1].pcm == bytes([20, 0]):
                    break
            frames = []
            while not hub._in_q.empty():
                frames.append(hub._in_q.get_nowait())
            assert len(frames) == cap._IN_QUEUE_MAX
            latest = frames[-1]
            assert latest.pcm == bytes([20, 0])
            assert latest.sequence == 20
            assert latest.discontinuity
            assert cap.time.monotonic() - latest.received_at < 1
        finally:
            task.cancel()
            with pytest.raises(asyncio.CancelledError):
                await task

    asyncio.run(run())


@pytest.mark.parametrize("end_signal", ["empty", "timeout"])
def test_pump_reacquires_dead_source(monkeypatch, end_signal) -> None:
    import observatory.console.dss as dss

    async def run():
        hub = cap.CaptionHub("reconnect", None)
        aq = asyncio.Queue()
        if end_signal == "empty":
            aq.put_nowait(b"")
        acquired, removed = [], []
        reconnected = asyncio.Event()

        async def remove(q):
            removed.append(q)

        dead = SimpleNamespace(_stopping=True, remove_subscriber=remove)

        async def acquire(*args):
            acquired.append(True)
            if len(acquired) == 1:
                return dead, aq
            reconnected.set()
            await asyncio.Event().wait()

        async def no_delay(delay):
            return None

        real_wait_for = asyncio.wait_for

        async def wait_for(awaitable, timeout):
            if end_signal == "timeout" and timeout == 15.0:
                awaitable.close()
                raise asyncio.TimeoutError
            return await real_wait_for(awaitable, timeout)

        monkeypatch.setattr(dss, "acquire_audio_hub", acquire)
        monkeypatch.setattr(cap.asyncio, "sleep", no_delay)
        monkeypatch.setattr(cap.asyncio, "wait_for", wait_for)
        task = asyncio.create_task(hub._pump_pcm_loop())
        try:
            await real_wait_for(reconnected.wait(), timeout=1)
            assert len(acquired) == 2
            assert removed == [aq]
        finally:
            task.cancel()
            with pytest.raises(asyncio.CancelledError):
                await task

    asyncio.run(run())


def test_sender_failure_always_unsubscribes(monkeypatch) -> None:
    import observatory.console.dss as dss

    async def run():
        q = asyncio.Queue()
        q.put_nowait(json.dumps({"type": "partial", "text": "测试"}))
        removed = []
        failed = asyncio.Event()

        async def add():
            return q

        async def remove(sub):
            removed.append(sub)

        async def authorize(ws):
            return True

        class WS:
            app = SimpleNamespace(state=SimpleNamespace(settings=None))

            async def accept(self):
                pass

            async def send_text(self, text):
                failed.set()
                raise RuntimeError("send failed")

            async def receive_text(self):
                await failed.wait()
                raise cap.WebSocketDisconnect()

        monkeypatch.setattr(dss, "_authorize_dss_ws", authorize)
        monkeypatch.setattr(cap, "get_caption_hub", lambda *args: SimpleNamespace(
            add_subscriber=add, remove_subscriber=remove,
        ))
        with pytest.raises(RuntimeError, match="send failed"):
            await cap.caption_ws_handler(WS(), "sender")
        assert removed == [q]

    asyncio.run(run())


def test_stop_cancels_start_and_close_waits_for_cleanup(monkeypatch) -> None:
    async def run():
        hub = cap.CaptionHub("close", None)
        detached = []

        async def remove(q):
            detached.append(q)

        hub._ah = SimpleNamespace(remove_subscriber=remove)
        hub._aq = asyncio.Queue()
        aq = hub._aq
        hub._start_task = asyncio.create_task(asyncio.Event().wait())
        hub._pump_task = asyncio.create_task(asyncio.Event().wait())
        hub._worker = threading.Thread(target=hub._stop_evt.wait)
        hub._worker.start()
        monkeypatch.setattr(cap, "_CAPTION_HUBS", {hub.cid: hub})
        for _ in range(cap._IN_QUEUE_MAX):
            hub._in_q.put(cap._PcmFrame(b"pcm", 0, 1))
        await cap.close_captions()
        assert hub._start_task.cancelled()
        assert hub._pump_task.cancelled()
        assert detached == [aq]
        assert not hub._worker.is_alive()
        assert hub._in_q.get_nowait() is None
        with pytest.raises(queue.Empty):
            hub._in_q.get_nowait()
        assert not cap._CAPTION_HUBS

    asyncio.run(run())


def test_decode_admission_fifo_prevents_reacquisition_barging() -> None:
    gate = cap._DecodeAdmission()
    stop = threading.Event()
    deadline = cap.time.monotonic() + 3
    assert gate.acquire("owner", deadline, stop)
    order, failures = [], []

    def request(channel, repeat=False):
        for _ in range(2 if repeat else 1):
            if not gate.acquire(channel, deadline, stop):
                failures.append(channel)
                return
            order.append(channel)
            gate.release()

    threads = []
    try:
        for index, channel in enumerate(["b", "c", "d", "e"]):
            thread = threading.Thread(target=request, args=(channel, channel == "b"), daemon=True)
            threads.append(thread)
            thread.start()
            with gate._condition:
                assert gate._condition.wait_for(lambda: len(gate._pending) == index + 1, timeout=1)
        # Neither a second request for a pending channel nor the current owner
        # may create extra tickets to improve that channel's share.
        assert not gate.acquire("b", deadline, stop)
        assert not gate.acquire("owner", deadline, stop)
    finally:
        gate.release()
        for thread in threads:
            thread.join(3)
    assert not any(thread.is_alive() for thread in threads)
    assert failures == []
    assert order == ["b", "c", "d", "e", "b"]
    assert not gate._pending
    assert gate._owner is None


@pytest.mark.parametrize("reason", ["timeout", "stop"])
def test_decode_admission_removes_abandoned_ticket(reason) -> None:
    gate = cap._DecodeAdmission()
    stop = threading.Event()
    deadline = cap.time.monotonic() + 2
    assert gate.acquire("owner", deadline, threading.Event())
    results = []
    expires = cap.time.monotonic() + (0.1 if reason == "timeout" else 2)
    thread = threading.Thread(target=lambda: results.append(gate.acquire("abandoned", expires, stop)), daemon=True)
    thread.start()
    try:
        with gate._condition:
            assert gate._condition.wait_for(lambda: len(gate._pending) == 1, timeout=1)
        if reason == "stop":
            stop.set()
        thread.join(1)
        assert not thread.is_alive()
        assert results == [False]
        assert not gate._pending
    finally:
        gate.release()
        thread.join(2)
    # The removed head cannot obstruct a later channel.
    assert gate.acquire("next", cap.time.monotonic() + 1, threading.Event())
    gate.release()


def test_decode_exception_releases_native_lock_and_admission(monkeypatch) -> None:
    gate = cap._DecodeAdmission()
    native = threading.Lock()
    monkeypatch.setattr(cap, "_DECODE_ADMISSION", gate)
    monkeypatch.setattr(cap, "_DECODE_LOCK", native)

    def fail():
        raise ValueError("inference failed")

    with pytest.raises(ValueError, match="inference failed"):
        cap.CaptionHub("failed", None)._decode(_Recognizer(fail), np.ones(1600))
    assert gate._owner is None
    assert not gate._pending
    assert not native.locked()
    assert cap.CaptionHub("next", None)._decode(_Recognizer(), np.ones(1600)) == "测试字幕"


def test_active_channels_excludes_stopped_and_retired_workers() -> None:
    gate = cap._DecodeAdmission()
    events = [threading.Event() for _ in range(6)]
    for index, event in enumerate(events):
        gate.register(str(min(index, 4)), event)
    assert gate.active_channels() == 5  # Duplicate generation is not another channel.
    events[0].set()
    assert gate.active_channels() == 4
    gate.unregister(events[1])
    assert gate.active_channels() == 3
    for event in events:
        gate.unregister(event)
    assert gate.active_channels() == 1


@pytest.mark.parametrize("channels", [1, 2, 5])
def test_worker_adapts_partial_cadence_and_unregisters(monkeypatch, channels) -> None:
    gate = cap._DecodeAdmission()
    peers = [threading.Event() for _ in range(channels - 1)]
    for index, event in enumerate(peers):
        gate.register(f"peer-{index}", event)
    monkeypatch.setattr(cap, "_DECODE_ADMISSION", gate)
    monkeypatch.setattr(cap, "get_shared_recognizer", lambda settings: _Recognizer())
    monkeypatch.setattr(cap, "build_vad", lambda settings: FakeVad())
    intervals = []

    class Segmenter(cap.StreamingSegmenter):
        def feed(self, pcm):
            intervals.append(self.partial_interval_samples)
            return []

    monkeypatch.setattr(cap, "StreamingSegmenter", Segmenter)
    hub = cap.CaptionHub("cadence", None)
    hub._in_q.put(cap._PcmFrame(b"pcm", cap.time.monotonic(), 1))
    hub._in_q.put(None)
    hub._recognize_loop()
    assert intervals == [max(cap._PARTIAL_SAMPLES, cap._FIRST_PARTIAL_SAMPLES * channels)]
    assert hub._stop_evt not in gate._channels


@pytest.mark.parametrize("channels", [1, 2, 5])
def test_adaptive_cadence_keeps_first_partial_at_600ms(channels) -> None:
    seg = cap.StreamingSegmenter(FakeVad())
    interval = max(cap._PARTIAL_SAMPLES, cap._FIRST_PARTIAL_SAMPLES * channels)
    seg.partial_interval_samples = interval
    partials = []
    for _ in range(70):
        partials.extend(samples.size for kind, samples in seg.feed(_pcm(0.1, 0.2)) if kind == "partial")
    assert partials[0] == cap._FIRST_PARTIAL_SAMPLES
    assert len(partials) >= 3
    assert all(b - a == interval for a, b in zip(partials, partials[1:]))
    if channels == 5:
        assert partials == [int(seconds * cap.SAMPLE_RATE) for seconds in (0.6, 3.6, 6.6)]


def test_segmenter_prefers_final_and_skips_partial_near_forced_end() -> None:
    vad = FakeVad()
    seg = cap.StreamingSegmenter(vad)
    # A new open segment and a completed segment can coexist in a VAD feed.
    vad._queue.append(_FakeSeg([0.1] * cap.SAMPLE_RATE))
    assert [kind for kind, _ in seg.feed(_pcm(0.6, 0.2))] == ["final"]
    seg.reset()
    assert seg.feed(_pcm(7.8, 0.2)) == []


def test_worker_prioritizes_final_without_redundant_partial(monkeypatch) -> None:
    hub = cap.CaptionHub("final-first", None)
    decoded = []

    class Segmenter:
        def __init__(self, vad):
            pass

        def feed(self, pcm):
            return [("partial", np.ones(1600)), ("final", np.ones(3200))]

    monkeypatch.setattr(cap, "get_shared_recognizer", lambda settings: _Recognizer())
    monkeypatch.setattr(cap, "build_vad", lambda settings: None)
    monkeypatch.setattr(cap, "StreamingSegmenter", Segmenter)

    def decode(recognizer, samples, **kwargs):
        decoded.append((samples.size, kwargs["is_final"]))
        return "测试字幕"

    monkeypatch.setattr(hub, "_decode", decode)
    hub._in_q.put(cap._PcmFrame(b"pcm", cap.time.monotonic(), 1))
    hub._in_q.put(None)
    hub._recognize_loop()
    assert decoded == [(3200, True)]
