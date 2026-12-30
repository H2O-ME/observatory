from __future__ import annotations

import asyncio
import contextlib
from types import SimpleNamespace

import pytest

from observatory.console import dss


class FakeSocket:
    def __init__(self) -> None:
        self.app = SimpleNamespace(state=SimpleNamespace(settings=object()))
        self.messages: list[dict] = []
        self.frames: list[bytes] = []
        self.closed: list[int] = []
        self.accepted = False

    async def accept(self) -> None:
        self.accepted = True

    async def send_json(self, data: dict) -> None:
        self.messages.append(data)

    async def send_bytes(self, data: bytes) -> None:
        self.frames.append(data)

    async def receive_text(self) -> str:
        await asyncio.Future()
        return ""

    async def close(self, code: int) -> None:
        self.closed.append(code)


class FakeInput:
    def __init__(self) -> None:
        self.closed = False
        self.written: list[bytes] = []

    def write(self, data: bytes) -> None:
        self.written.append(data)

    async def drain(self) -> None:
        return None

    def close(self) -> None:
        self.closed = True


class FakeProcess:
    def __init__(self) -> None:
        self.stdin = FakeInput()
        self.stdout = asyncio.StreamReader()
        self.returncode: int | None = None

    def kill(self) -> None:
        self.returncode = -9

    async def wait(self) -> int:
        assert self.returncode is not None
        return self.returncode


def test_enhance_filter_stays_below_nyquist_without_agc() -> None:
    filters = dss.AUDIO_ENHANCE_FILTER.split(",")
    lowpass = next(item for item in filters if item.startswith("lowpass=f="))
    assert float(lowpass.removeprefix("lowpass=f=")) < dss.AUDIO_PCM_RATE / 2
    assert any(item.startswith("afftdn=") for item in filters)
    assert all(not item.startswith(("acompressor", "loudnorm", "volume=")) for item in filters)


def test_enhanced_audio_preserves_pcm_alignment_and_cleans_up(monkeypatch) -> None:
    captured: list[str] = []

    async def run() -> None:
        proc = FakeProcess()

        async def spawn(*args, **kwargs):
            captured.extend(args)
            return proc

        monkeypatch.setattr(asyncio, "create_subprocess_exec", spawn)
        socket = FakeSocket()
        queue: asyncio.Queue[bytes] = asyncio.Queue()
        queue.put_nowait(b"\x00\x01" * 1600)
        task = asyncio.create_task(dss._send_audio_enhanced(socket, queue))
        try:
            for chunk in (b"\x01", b"\x02\x03\x04", b"\x05\x06"):
                proc.stdout.feed_data(chunk)
                for _ in range(5):
                    await asyncio.sleep(0)
            proc.stdout.feed_eof()
            await asyncio.wait_for(task, timeout=2)
        finally:
            task.cancel()
            await asyncio.gather(task, return_exceptions=True)
        assert socket.messages[0] == {"type": "init", "format": "pcm_s16le", "sampleRate": 16000}
        assert b"".join(socket.frames) == bytes(range(1, 7))
        assert all(len(frame) % 2 == 0 for frame in socket.frames)
        assert proc.stdin.closed
        assert proc.returncode == -9
        assert captured[captured.index("-af") + 1] == dss.AUDIO_ENHANCE_FILTER
        assert captured[captured.index("-filter_threads") + 1] == "1"

    asyncio.run(run())


def test_enhanced_audio_cancel_during_init_reaps_process(monkeypatch) -> None:
    async def run() -> None:
        proc = FakeProcess()
        initializing = asyncio.Event()

        async def spawn(*args, **kwargs):
            return proc

        class SlowSocket(FakeSocket):
            async def send_json(self, data: dict) -> None:
                initializing.set()
                await asyncio.Future()

        monkeypatch.setattr(asyncio, "create_subprocess_exec", spawn)
        task = asyncio.create_task(dss._send_audio_enhanced(SlowSocket(), asyncio.Queue()))
        await asyncio.wait_for(initializing.wait(), timeout=2)
        task.cancel()
        with contextlib.suppress(asyncio.CancelledError):
            await task
        assert proc.stdin.closed
        assert proc.returncode == -9

    asyncio.run(run())


def test_audio_ws_rejects_invalid_enhancement_before_subscribing(monkeypatch) -> None:
    async def authorized(_socket) -> bool:
        return True

    monkeypatch.setattr(dss, "_authorize_dss_ws", authorized)
    socket = FakeSocket()
    asyncio.run(dss.dss_audio_ws(socket, "1000035$1$0$0", enhance=2))
    assert socket.closed == [4400]
    assert not socket.accepted


@pytest.mark.parametrize("enhance", [0, 1])
def test_audio_ws_selects_branch_and_unsubscribes_on_failure(monkeypatch, enhance) -> None:
    async def run() -> None:
        removed: list[asyncio.Queue] = []
        calls: list[str] = []
        queue: asyncio.Queue[bytes] = asyncio.Queue()

        async def authorized(_socket) -> bool:
            return True

        async def remove(q) -> None:
            removed.append(q)

        async def acquire(cid, settings):
            return SimpleNamespace(remove_subscriber=remove), queue

        async def enhanced(socket, q) -> None:
            calls.append("enhanced")
            assert q is queue
            raise RuntimeError("filter failed")

        class BrokenSocket(FakeSocket):
            async def send_bytes(self, data: bytes) -> None:
                calls.append("raw")
                raise RuntimeError("viewer left")

        monkeypatch.setattr(dss, "_authorize_dss_ws", authorized)
        monkeypatch.setattr(dss, "get_pool", lambda _: SimpleNamespace(start_keepalive=lambda: None))
        monkeypatch.setattr(dss, "acquire_audio_hub", acquire)
        monkeypatch.setattr(dss, "_send_audio_enhanced", enhanced)
        queue.put_nowait(b"\x01\x02")
        socket = BrokenSocket()
        await asyncio.wait_for(dss.dss_audio_ws(socket, "1000035$1$0$0", enhance=enhance), timeout=2)
        assert calls == ["enhanced" if enhance else "raw"]
        assert removed == [queue]
        assert socket.closed == [1000]
        assert socket.messages[-1] == {"type": "status", "state": "unavailable"}

    asyncio.run(run())
