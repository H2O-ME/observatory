"""Server-side converters for raw frames pushed by the school relay-agent.

The school-side ``relay-agent`` runs pure Go (no local ffmpeg, no local encoding):
it sends H.264 Annex-B (kind=10) and raw G.711/s16le/AAC audio (kind=11). This
module converts those payloads on the server into fMP4 fragments (for RemoteHub /
MSE / recording) and 16kHz s16le PCM audio.

Pure helpers only — no router registration and no imports of sibling modules.
"""

from __future__ import annotations

import asyncio
import contextlib
import inspect
import struct
from collections.abc import Callable
from typing import Any

# Audio codec tags carried in byte 0 of kind=11 payloads.
AUDIO_TAG_S16LE = 0  # already 16kHz mono s16le PCM (passthrough)
AUDIO_TAG_ALAW = 1  # G.711 A-law 8kHz
AUDIO_TAG_ULAW = 2  # G.711 mu-law 8kHz
AUDIO_TAG_AAC = 3  # AAC raw AU (not handled here)

_MP4_WRITE_TIMEOUT_S = 5.0
_MP4_CLOSE_TIMEOUT_S = 5.0
_MAX_MP4_BOX_SIZE = 64 * 1024 * 1024


# ---------------------------------------------------------------------------
# G.711 A-law / mu-law decode tables (verified sample-exact against ffmpeg swresample)
# ---------------------------------------------------------------------------


def _build_alaw_table() -> tuple[int, ...]:
    out = []
    for byte in range(256):
        v = byte ^ 0x55
        t = (v & 0x0F) << 4
        seg = (v & 0x70) >> 4
        if seg == 0:
            t += 8
        else:
            t = (t + 0x108) << (seg - 1)
        out.append(t if (v & 0x80) else -t)
    return tuple(out)


def _build_ulaw_table() -> tuple[int, ...]:
    out = []
    for byte in range(256):
        v = (~byte) & 0xFF
        t = ((v & 0x0F) << 3) + 0x84
        t <<= (v & 0x70) >> 4
        out.append((0x84 - t) if (v & 0x80) else (t - 0x84))
    return tuple(out)


ALAW_TO_S16: tuple[int, ...] = _build_alaw_table()
ULAW_TO_S16: tuple[int, ...] = _build_ulaw_table()

def _struct_pack_h(vals: list[int]) -> bytes:
    return struct.pack(f"<{len(vals)}h", *vals)


def alaw_to_s16le_16k(payload: bytes) -> bytes:
    """Pure stateless A-law 8kHz -> s16le 16kHz conversion (2x sample doubling)."""
    return AudioPcmConverter.convert_alaw_chunk(payload)


def ulaw_to_s16le_16k(payload: bytes) -> bytes:
    """Pure stateless mu-law 8kHz -> s16le 16kHz conversion (2x sample doubling)."""
    return AudioPcmConverter.convert_ulaw_chunk(payload)


class AudioPcmConverter:
    """Converts kind=11 payloads (codecTag + bytes) into 16kHz mono s16le PCM.

    Uses pure-Python G.711 lookup tables + 2x linear interpolation: zero
    subprocesses, zero external modules (works on Python 3.12/3.13+ alike).
    Callers use the return value of ``write(tag, payload)`` directly (or call
    ``drain_pcm()`` to collect buffered PCM).
    """

    def __init__(self) -> None:
        self._buf = bytearray()
        self._prev_alaw: int | None = None
        self._prev_ulaw: int | None = None

    @staticmethod
    def convert_alaw_chunk(payload: bytes) -> bytes:
        if not payload:
            return b""
        samples = [ALAW_TO_S16[b] for b in payload]
        out: list[int] = []
        for i, s in enumerate(samples):
            out.append(s)
            nxt = samples[i + 1] if i + 1 < len(samples) else s
            out.append((s + nxt) // 2)
        return _struct_pack_h(out)

    @staticmethod
    def convert_ulaw_chunk(payload: bytes) -> bytes:
        if not payload:
            return b""
        samples = [ULAW_TO_S16[b] for b in payload]
        out: list[int] = []
        for i, s in enumerate(samples):
            out.append(s)
            nxt = samples[i + 1] if i + 1 < len(samples) else s
            out.append((s + nxt) // 2)
        return _struct_pack_h(out)

    def _convert_continuous(self, table: tuple[int, ...], prev_attr: str, payload: bytes) -> bytes:
        """Stateful 2x (8kHz->16kHz) interpolation, continuous across chunk boundaries.

        Each input byte produces 2 int16 samples so output size is exactly 4*len(payload)
        bytes regardless of chunking. Adjacent samples are averaged across chunk seams.
        """
        if not payload:
            return b""
        samples = [table[b] for b in payload]
        prev = getattr(self, prev_attr)
        out: list[int] = []
        if prev is not None:
            last = prev
            for s in samples:
                out.append((last + s) // 2)
                out.append(s)
                last = s
        else:
            for i, s in enumerate(samples):
                out.append(s)
                nxt = samples[i + 1] if i + 1 < len(samples) else s
                out.append((s + nxt) // 2)
        setattr(self, prev_attr, samples[-1])
        return _struct_pack_h(out)

    def convert_sync(self, tag: int, payload: bytes) -> bytes | None:
        """Pure synchronous conversion without touching ``_buf`` (for feed loops)."""
        if tag == AUDIO_TAG_S16LE:
            return bytes(payload) if payload else b""
        if tag == AUDIO_TAG_ALAW:
            return self._convert_continuous(ALAW_TO_S16, "_prev_alaw", payload)
        if tag == AUDIO_TAG_ULAW:
            return self._convert_continuous(ULAW_TO_S16, "_prev_ulaw", payload)
        return None

    async def write(self, tag: int, payload: bytes) -> bytes | None:
        pcm = self.convert_sync(tag, payload)
        # Keep a small bounded buffer for drain_pcm() callers without leaking RAM
        # when callers consume write()'s return value directly.
        if pcm:
            self._buf.extend(pcm)
            if len(self._buf) > 256 * 1024:
                del self._buf[: len(self._buf) - 256 * 1024]
        return pcm

    def drain_pcm(self) -> bytes:
        if not self._buf:
            return b""
        out = bytes(self._buf)
        self._buf.clear()
        return out


# ---------------------------------------------------------------------------
# Server-side ffmpeg H.264 Annex-B -> fMP4 remuxer
# ---------------------------------------------------------------------------


class RawMp4Converter:
    """Converts Annex-B H.264 (kind=10) into fMP4 init + moof/mdat fragments on the server.

    Runs on the server machine (which has ffmpeg). Default mode is pure remux
    (``-c:v copy`` — zero video encoding cost on the server). Only when
    ``fps > 0`` or ``scale_width > 0`` does it scale/resample via ultrafast x264.
    """

    def __init__(self, ffmpeg_bin: str, fps: int = 0, scale_width: int = 0, crf: int = 25) -> None:
        self.ffmpeg_bin = ffmpeg_bin or "ffmpeg"
        self.fps = int(fps or 0)
        self.scale_width = int(scale_width or 0)
        self.crf = int(crf or 25)
        self.proc: asyncio.subprocess.Process | None = None
        self._reader_task: asyncio.Task[None] | None = None
        self.bytes_written = 0
        self._closed = False

    def build_args(self) -> list[str]:
        base = [
            self.ffmpeg_bin, "-nostdin", "-hide_banner", "-loglevel", "error",
            "-fflags", "+genpts+discardcorrupt", "-f", "h264", "-r", "25", "-i", "pipe:0",
            "-an",
        ]
        if self.fps <= 0 and self.scale_width <= 0:
            tail = ["-c:v", "copy"]
        else:
            filters: list[str] = []
            if self.fps > 0:
                filters.append(f"fps={self.fps}")
            if self.scale_width > 0:
                filters.append(f"scale={self.scale_width}:-2:flags=fast_bilinear")
            gop = max(2, (self.fps if self.fps > 0 else 25) * 2)
            tail = [
                "-vf", ",".join(filters),
                "-c:v", "libx264", "-preset", "ultrafast", "-threads", "1",
                "-tune", "zerolatency", "-pix_fmt", "yuv420p", "-crf", str(self.crf),
                "-g", str(gop), "-bf", "0",
            ]
        return base + tail + [
            "-f", "mp4", "-movflags", "+empty_moov+default_base_moof",
            "-frag_duration", "500000", "pipe:1",
        ]

    async def start(
        self,
        on_init: Callable[[bytes], None],
        on_frag: Callable[[bytes], None],
    ) -> None:
        if self.proc is not None and self.proc.returncode is None:
            return  # already running
        self._closed = False
        self.proc = await asyncio.create_subprocess_exec(
            *self.build_args(),
            stdin=asyncio.subprocess.PIPE,
            stdout=asyncio.subprocess.PIPE,
            stderr=asyncio.subprocess.DEVNULL,
        )
        self._reader_task = asyncio.create_task(
            self._read_boxes(on_init, on_frag), name=f"raw-mp4-boxes-{id(self):x}"
        )

    async def _read_boxes(
        self,
        on_init: Callable[[bytes], None],
        on_frag: Callable[[bytes], None],
    ) -> None:
        assert self.proc is not None and self.proc.stdout is not None
        stdout = self.proc.stdout
        buf = bytearray()
        init_boxes = bytearray()
        init_sent = False
        pending_moofs: list[bytes] = []

        async def emit(cb: Callable[[bytes], None], data: bytes) -> None:
            res: Any = cb(data)
            if inspect.isawaitable(res):
                await res

        while True:
            # Drain all complete boxes currently in buf.
            while len(buf) >= 8:
                size32 = struct.unpack(">I", buf[0:4])[0]
                box_type = bytes(buf[4:8])
                header_len = 8
                size = int(size32)
                if size32 == 1:
                    if len(buf) < 16:
                        break  # need full 16-byte extended header
                    size = int(struct.unpack(">Q", buf[8:16])[0])
                    header_len = 16
                elif size32 == 0:
                    # Box extends to EOF — not expected for fragmented MP4 output.
                    size = len(buf)
                if size < header_len or size > _MAX_MP4_BOX_SIZE:
                    # Malformed size: drop one byte to resync on the next box header.
                    del buf[0]
                    continue
                if len(buf) < size:
                    break  # wait for remaining bytes of this box
                box = bytes(buf[:size])
                del buf[:size]

                if box_type in (b"ftyp", b"moov"):
                    if not init_sent:
                        init_boxes.extend(box)
                    elif box_type == b"moov":
                        # New moov mid-stream (rare): emit a fresh init segment.
                        init_boxes = bytearray(box)
                        await emit(on_init, bytes(init_boxes))
                    if box_type == b"moov" and not init_sent:
                        init_sent = True
                        await emit(on_init, bytes(init_boxes))
                elif box_type == b"moof":
                    if init_sent:
                        pending_moofs.append(box)
                elif box_type == b"mdat":
                    if init_sent and pending_moofs:
                        pair = b"".join(pending_moofs) + box
                        pending_moofs.clear()
                        await emit(on_frag, pair)

            chunk = await stdout.read(65536)
            if not chunk:
                break
            buf.extend(chunk)

    async def write(self, data: bytes) -> None:
        if not data:
            return
        if self.proc is None or self.proc.stdin is None:
            raise BrokenPipeError("mp4 converter stdin is not open")
        if self.proc.returncode is not None or self._closed:
            raise BrokenPipeError("mp4 converter process has exited")
        stdin = self.proc.stdin
        try:
            stdin.write(data)
            await asyncio.wait_for(stdin.drain(), timeout=_MP4_WRITE_TIMEOUT_S)
        except (BrokenPipeError, ConnectionResetError):
            raise
        except ProcessLookupError as exc:
            raise BrokenPipeError("mp4 converter process exited") from exc
        self.bytes_written += len(data)

    async def close(self) -> None:
        """Kill ffmpeg and reap it; never leave orphan ffmpeg processes."""
        self._closed = True
        task, self._reader_task = self._reader_task, None
        if task is not None and not task.done():
            task.cancel()
            with contextlib.suppress(asyncio.CancelledError, Exception):
                await task

        proc, self.proc = self.proc, None
        if proc is None:
            return
        if proc.stdin is not None:
            with contextlib.suppress(Exception):
                proc.stdin.close()
        if proc.returncode is None:
            with contextlib.suppress(ProcessLookupError, OSError):
                proc.kill()
        with contextlib.suppress(asyncio.TimeoutError, Exception):
            await asyncio.wait_for(proc.wait(), timeout=_MP4_CLOSE_TIMEOUT_S)
