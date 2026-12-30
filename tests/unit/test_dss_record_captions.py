from __future__ import annotations

import asyncio
import threading
from pathlib import Path
from types import SimpleNamespace
from urllib.parse import urlsplit

import pytest
from starlette.responses import StreamingResponse

from observatory.console import dss_record_captions as rc
from observatory.console.dss_record import DssRecorderManager
from observatory.core.errors import AppError

NAME = "2026-12-29_20-40-00_1-301.mp4"


def _manager(tmp_path: Path) -> DssRecorderManager:
    mgr = DssRecorderManager()
    mgr.rec_dir = tmp_path
    (tmp_path / NAME).write_bytes(b"video")
    return mgr


@pytest.mark.parametrize("value", [-1, True, "15", float("nan"), float("inf"), 86401])
def test_bad_time_rejected_before_open(value) -> None:
    with pytest.raises(AppError) as exc:
        asyncio.run(rc.RecordingCaptions().window(None, NAME, value))
    assert exc.value.http_status == 422


def test_unsafe_or_unfinished_names_never_reach_storage() -> None:
    for name in ("../" + NAME, "build_123.building.mp4", "rec_123.audio.part", "not-a-recording.mp4"):
        with pytest.raises(AppError) as exc:
            rc._source(None, name)
        assert exc.value.http_status == 410


def test_media_timing_preserves_silence_and_flushes_last_utterance(monkeypatch) -> None:
    class Vad:
        frames = []

        def accept_waveform(self, samples):
            assert 0 < len(samples) <= 512

        def flush(self):
            self.frames.extend([
                SimpleNamespace(start=8000, samples=[0.1] * 16000),
                SimpleNamespace(start=64000, samples=[0.2] * 20000),
            ])

        def empty(self):
            return not self.frames

        @property
        def front(self):
            return self.frames[0]

        def pop(self):
            self.frames.pop(0)

    def decode(recognizer, samples, **kw):
        assert kw["channel"] == "recording" and kw["timed"]
        return rc.asr.DecodedSpeech("早自习")

    monkeypatch.setattr(rc.asr, "get_shared_recognizer", lambda settings: object())
    monkeypatch.setattr(rc.asr, "build_vad", lambda settings: Vad())
    monkeypatch.setattr(rc.asr, "decode_samples", decode)
    cues = rc._transcribe(None, bytes(5 * 32000), 528, threading.Event())
    assert cues == [
        {"start_s": 528.5, "end_s": 529.5, "text": "早自习"},
        {"start_s": 532.0, "end_s": 533.0, "text": "早自习"},
    ]


def test_timed_phrases_do_not_show_next_sentence_early() -> None:
    phrase = rc.asr.DecodedSpeech("你好，明天。", tuple("你好，明天。"), (0.1, 0.6, 1.1, 1.75, 2.22, 2.4))
    assert rc._timed_cues(phrase, 520, 523) == [
        {"start_s": 520.1, "end_s": 521.75, "text": "你好，"},
        {"start_s": 521.75, "end_s": 523, "text": "明天。"},
    ]
    assert rc._timed_cues(rc.asr.DecodedSpeech("。"), 0, 1) == []
    itn = rc.asr.DecodedSpeech("10点", ("十", "点"), (0.1, 0.5))
    assert rc._timed_cues(itn, 5, 6) == [{"start_s": 5, "end_s": 6, "text": "10点"}]


def test_window_dedup_busy_cache_invalidation_and_delete(monkeypatch, tmp_path: Path) -> None:
    mgr = _manager(tmp_path)
    service = rc.RecordingCaptions()
    calls = []

    async def run():
        started, resume = asyncio.Event(), asyncio.Event()

        async def read(source, start, *, remote):
            assert not remote and Path(source).name == NAME
            calls.append(start)
            started.set()
            await resume.wait()
            return None

        monkeypatch.setattr(rc, "_read_pcm", read)
        task = asyncio.create_task(service.window(mgr, NAME, 520.25))
        await asyncio.wait_for(started.wait(), timeout=1)
        assert (await service.window(mgr, NAME, 530))["state"] == "busy"
        peer = asyncio.create_task(service.window(mgr, NAME, 522))
        await asyncio.sleep(0)
        task.cancel()
        with pytest.raises(asyncio.CancelledError):
            await task
        resume.set()
        assert await peer == {"start_s": 512, "end_s": 528, "state": "no_audio", "cues": []}
        await service.window(mgr, NAME, 527)
        assert calls == [512]
        (tmp_path / NAME).write_bytes(b"different video")
        await service.window(mgr, NAME, 527)
        assert calls == [512, 512]
        (tmp_path / NAME).unlink()
        with pytest.raises(AppError) as exc:
            await service.window(mgr, NAME, 522)
        assert exc.value.http_status == 410
        await service.close()
        assert not service._cache

    asyncio.run(run())


def test_overload_not_cached_as_silence_and_lru_bounded(monkeypatch, tmp_path: Path) -> None:
    mgr = _manager(tmp_path)
    service = rc.RecordingCaptions()
    attempts = [None, [], [], []]

    async def read(*args, **kwargs):
        return b"\0\0"

    monkeypatch.setattr(rc, "_CACHE_SIZE", 2)
    monkeypatch.setattr(rc, "_read_pcm", read)
    monkeypatch.setattr(rc, "_transcribe", lambda *args: attempts.pop(0))

    async def run():
        for pos, state in [(0, "busy"), (1, "ready"), (16, "ready"), (32, "ready")]:
            result = await service.window(mgr, NAME, pos)
            assert result["state"] == state
        assert len(service._cache) == 2 and not attempts
        await service.close()

    asyncio.run(run())


def test_cancel_last_viewer_reaps_ffmpeg(monkeypatch, tmp_path: Path) -> None:
    async def run():
        started = asyncio.Event()

        class Proc:
            returncode = None
            waited = False

            async def communicate(self):
                started.set()
                await asyncio.Future()

            def kill(self):
                self.returncode = -9

            async def wait(self):
                self.waited = True
                return self.returncode

        proc = Proc()

        async def spawn(*cmd, **kw):
            assert cmd[cmd.index("-ss") + 1] == "512"
            assert cmd[cmd.index("-t") + 1] == "16"
            assert cmd[cmd.index("-protocol_whitelist") + 1] == "file"
            assert str(tmp_path / NAME) in cmd
            return proc

        monkeypatch.setattr(asyncio, "create_subprocess_exec", spawn)
        service = rc.RecordingCaptions()
        task = asyncio.create_task(service.window(_manager(tmp_path), NAME, 520))
        await asyncio.wait_for(started.wait(), timeout=2)
        task.cancel()
        with pytest.raises(asyncio.CancelledError):
            await task
        assert proc.returncode == -9 and proc.waited
        assert not service._cache

    asyncio.run(run())


def test_webdav_seek_is_bound_to_one_file_and_validated_range(tmp_path: Path) -> None:
    seen, closed = [], []

    async def remote(name, requested, download):
        seen.append((name, requested, download))

        async def body():
            try:
                yield b"test"
            finally:
                closed.append(True)

        return StreamingResponse(body(), status_code=206, headers={"Content-Range": "bytes 10-13/14", "Content-Length": "4"})

    storage = SimpleNamespace(open_remote_stream=remote, uploaded={NAME: {}}, cfg={}, has_remote=lambda name: name == NAME)
    mgr = DssRecorderManager()
    mgr.rec_dir = tmp_path
    mgr.webdav = storage
    assert rc._source(mgr, NAME)[0] is None

    async def run():
        async with rc.remote_recording_input(storage, NAME) as url:
            parsed = urlsplit(url)
            assert parsed.hostname == "127.0.0.1" and NAME not in url

            async def get(path, rng):
                reader, writer = await asyncio.open_connection(parsed.hostname, parsed.port)
                try:
                    writer.write(f"GET {path} HTTP/1.1\r\nRange: {rng}\r\n\r\n".encode())
                    await writer.drain()
                    return await asyncio.wait_for(reader.read(), timeout=2)
                finally:
                    writer.close()
                    await writer.wait_closed()

            assert b"404" in await get("/wrong.mp4", "bytes=10-")
            assert b"416" in await get(parsed.path, "bytes=10-11,12-13")
            data = await get(parsed.path, "bytes=10-")
            assert b"206" in data and data.endswith(b"test")
        assert seen == [(NAME, "bytes=10-", False)] and closed == [True]

    asyncio.run(run())
