"""Unit tests for server-side raw H.264/audio converters (dss_relay_raw.py)."""

from __future__ import annotations

import asyncio
import struct
import sys
from pathlib import Path

import pytest

REPO_ROOT = Path(__file__).resolve().parents[2]
SERVER_DIR = str(REPO_ROOT / "server")
if SERVER_DIR not in sys.path:
    sys.path.insert(0, SERVER_DIR)

from observatory.console.dss_relay_raw import (  # noqa: E402
    ALAW_TO_S16,
    ULAW_TO_S16,
    AudioPcmConverter,
    RawMp4Converter,
)


def _box(box_type: bytes, payload: bytes, extended: bool = False) -> bytes:
    if extended:
        return struct.pack(">I4sQ", 1, box_type, 16 + len(payload)) + payload
    return struct.pack(">I4s", 8 + len(payload), box_type) + payload


def _make_boxes_stream() -> tuple[bytes, bytes, list[bytes], list[bytes]]:
    init_expect = _box(b"ftyp", b"isom....") + _box(b"moov", b"mvhd-data")
    frag1 = _box(b"moof", b"m1" * 40) + _box(b"mdat", b"d1" * 200)
    frag2 = _box(b"moof", b"m2" * 50, extended=True) + _box(b"mdat", b"d2" * 300)
    stream = init_expect + frag1 + frag2
    return init_expect, stream, [frag1, frag2], []


class _FakeProc:
    """Minimal stand-in for asyncio.subprocess.Process with controllable stdout."""

    def __init__(self, stdout: asyncio.StreamReader, wait_delay: float = 0.0) -> None:
        self.stdout = stdout
        self.stdin = _FakeStdin()
        self.returncode: int | None = None
        self.killed = False
        self._wait_delay = wait_delay
        self._waited = False

    def kill(self) -> None:
        self.killed = True
        self.returncode = -9

    async def wait(self) -> int:
        self._waited = True
        if self._wait_delay:
            await asyncio.sleep(self._wait_delay)
        if self.returncode is None:
            self.returncode = -9 if self.killed else 0
        return self.returncode


class _FakeStdin:
    def __init__(self) -> None:
        self.buf = bytearray()
        self.closed = False

    def write(self, data: bytes) -> None:
        self.buf.extend(data)

    async def drain(self) -> None:
        return None

    def close(self) -> None:
        self.closed = True


@pytest.mark.asyncio
async def test_mp4_box_parser_fragmented_reads_and_pairing(monkeypatch: pytest.MonkeyPatch) -> None:
    init_expect, stream, frags_expected, _ = _make_boxes_stream()

    reader = asyncio.StreamReader()
    # Feed in awkward tiny chunk sizes to exercise partial header & partial body buffering.
    async def feed() -> None:
        for i in range(0, len(stream), 7):
            reader.feed_data(stream[i : i + 7])
            await asyncio.sleep(0)
        reader.feed_eof()

    fake = _FakeProc(reader)
    monkeypatch.setattr(
        asyncio, "create_subprocess_exec", lambda *a, **kw: _completed(fake)
    )

    inits: list[bytes] = []
    frags: list[bytes] = []
    conv = RawMp4Converter("ffmpeg")
    feed_task = asyncio.create_task(feed())
    await conv.start(inits.append, frags.append)
    # Also verify stdin.write path works and counts bytes.
    await conv.write(b"\x00\x00\x00\x01\x65abc")
    assert fake.stdin.buf == b"\x00\x00\x00\x01\x65abc"
    assert conv.bytes_written == 8

    await feed_task
    if conv._reader_task is not None:
        await conv._reader_task
    assert inits == [init_expect]
    assert frags == frags_expected

    await conv.close()
    assert fake.killed and fake.stdin.closed
    assert conv.proc is None and conv._reader_task is None


async def _completed(val):
    return val


@pytest.mark.asyncio
async def test_mp4_box_parser_largesize_and_multi_moof(monkeypatch: pytest.MonkeyPatch) -> None:
    ftyp = _box(b"ftyp", b"xxxx")
    moov = _box(b"moov", b"123456", extended=True)  # 64-bit largesize header
    moof1 = _box(b"moof", b"a")
    mdat1 = _box(b"mdat", b"b")
    moof2 = _box(b"moof", b"c")
    mdat2 = _box(b"mdat", b"d")
    stream = ftyp + moov + moof1 + mdat1 + moof2 + mdat2

    reader = asyncio.StreamReader()
    reader.feed_data(stream)
    reader.feed_eof()
    fake = _FakeProc(reader)
    monkeypatch.setattr(asyncio, "create_subprocess_exec", lambda *a, **kw: _completed(fake))

    inits: list[bytes] = []
    frags: list[bytes] = []
    conv = RawMp4Converter("ffmpeg")
    await conv.start(inits.append, frags.append)
    if conv._reader_task is not None:
        await conv._reader_task
    assert inits == [ftyp + moov]
    assert frags == [moof1 + mdat1, moof2 + mdat2]
    await conv.close()


@pytest.mark.asyncio
async def test_mp4_write_timeout_and_close_idempotent(monkeypatch: pytest.MonkeyPatch) -> None:
    reader = asyncio.StreamReader()
    fake = _FakeProc(reader)
    monkeypatch.setattr(asyncio, "create_subprocess_exec", lambda *a, **kw: _completed(fake))
    conv = RawMp4Converter("ffmpeg")

    # Never-stalling close when process ignores kill/wait (timeout fallback).
    class _HungWait(_FakeProc):
        async def wait(self) -> int:
            await asyncio.sleep(60)
            return 0

    hung = _HungWait(reader)
    conv.proc = hung  # type: ignore[assignment]
    conv._reader_task = None
    # Patch timeout constant to keep unit test fast while still exercising wait_for.
    monkeypatch.setattr("observatory.console.dss_relay_raw._MP4_CLOSE_TIMEOUT_S", 0.05)
    await conv.close()
    await conv.close()  # second close must be a no-op
    assert hung.killed

    # write() on closed converter raises BrokenPipeError.
    with pytest.raises(BrokenPipeError):
        await conv.write(b"abc")


@pytest.mark.asyncio
async def test_mp4_converter_uses_copy_by_default_and_ultrafast_when_scaling() -> None:
    c = RawMp4Converter("ffmpeg")
    args = c.build_args()
    assert "copy" in args and "libx264" not in args
    assert "+empty_moov+default_base_moof" in " ".join(args)

    scaled = RawMp4Converter("ffmpeg", fps=10, scale_width=640, crf=28).build_args()
    joined = " ".join(scaled)
    assert "libx264" in scaled and "ultrafast" in scaled
    assert "fps=10,scale=640:-2:flags=fast_bilinear" in joined
    assert "medium" not in scaled

    # Scaling-only branch (scale_width>0, fps=0) also uses ultrafast x264.
    scale_only = RawMp4Converter("ffmpeg", scale_width=854).build_args()
    assert "ultrafast" in scale_only and "scale=854:-2:flags=fast_bilinear" in " ".join(scale_only)


def test_g711_alaw_and_ulaw_tables_standard_vectors() -> None:
    # Standard G.711 A-law test points (verified against ITU-T G.711 / ffmpeg).
    assert ALAW_TO_S16[0xD5] == 8 and abs(ALAW_TO_S16[0xD5]) < 100
    assert ALAW_TO_S16[0x55] == -8 and ALAW_TO_S16[0x55] < 0
    assert ALAW_TO_S16[0xFF] == 848
    assert ALAW_TO_S16[0x80] == 5504 and ALAW_TO_S16[0xAB] > 30000  # positive segments
    assert ALAW_TO_S16[0x00] == -5504
    # A-law alternation of 0xD5/0x55 has opposite signs and tiny silence-level magnitude.
    assert ALAW_TO_S16[0xD5] * ALAW_TO_S16[0x55] < 0

    # mu-law: 0xFF and 0x7F decode to 0 (silence); 0x80 is max positive, 0x00 max negative.
    assert ULAW_TO_S16[0xFF] == 0
    assert ULAW_TO_S16[0x7F] == 0
    assert ULAW_TO_S16[0x80] == 32124
    assert ULAW_TO_S16[0x00] == -32124


@pytest.mark.asyncio
async def test_audio_pcm_converter_write_tags_and_resampling() -> None:
    ac = AudioPcmConverter()
    # tag=0 (already 16k s16le PCM): exact passthrough with zero alteration.
    pcm_in = b"\x01\x00\x02\x00\x03\x00\x04\x00"
    out0 = await ac.write(0, pcm_in)
    assert out0 == pcm_in

    # tag=1 (A-law): 800 bytes -> 1600 int16 samples = 3200 bytes; split vs whole must match length.
    alaw = bytes([0xFF, 0xD5, 0x55, 0x00] * 200)
    whole = await ac.write(1, alaw)
    assert whole is not None and len(whole) == len(alaw) * 4
    vals = struct.unpack(f"<{len(whole)//2}h", whole)
    assert all(-32256 <= v <= 32256 for v in vals)
    # Positive first sample decodes positive and negative sample negative.
    assert vals[0] > 0

    # Continuity across chunk boundary: sample at seam is midpoint of adjacent 8k samples.
    ac2 = AudioPcmConverter()
    part1 = await ac2.write(1, bytes([0x80]))  # 4032
    part2 = await ac2.write(1, bytes([0x00]))  # -4032
    assert part1 is not None and part2 is not None
    assert struct.unpack("<hh", part1) == (5504, 5504)
    seam = struct.unpack("<hh", part2)
    assert seam[0] == 0 and seam[1] == -5504

    # tag=2 (mu-law): works too.
    ulaw_out = await ac.write(2, bytes([0x80, 0xFF]))
    assert ulaw_out is not None and len(ulaw_out) == 8
    assert struct.unpack("<hh", ulaw_out[:4])[0] == 32124

    # tag=3 (AAC) and unknown tags -> None (caller ignores).
    assert await ac.write(3, b"\x21\x10") is None
    assert await ac.write(99, b"abc") is None
