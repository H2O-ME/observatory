"""On-demand, media-timed subtitles for local and WebDAV recording playback."""

from __future__ import annotations

import asyncio
import contextlib
import logging
import math
import shutil
import threading
import time
from collections import OrderedDict
from pathlib import Path
from typing import Any

from fastapi import Request

from ..core.errors import AppError
from . import dss_captions as asr
from .dss_record import SAFE_FILE_RE
from .dss_record_range import remote_recording_input

log = logging.getLogger(__name__)
WINDOW_S = 16
_PCM_LIMIT = WINDOW_S * asr.SAMPLE_RATE * 2
_CACHE_SIZE = 128
_CACHE_TTL = 3600.0


def _source(manager: Any, name: str) -> tuple[Path | None, tuple[Any, ...]]:
    # Resolve and authorize on every request, including cache hits after deletion.
    if not SAFE_FILE_RE.fullmatch(name):
        raise AppError.gone("录像文件不存在")
    path = manager.resolve_file(name)
    if path is not None:
        try:
            stat = path.stat()
            return path, (path, stat.st_size, stat.st_mtime_ns)
        except FileNotFoundError:
            # Upload verification can remove the local copy between resolve and stat.
            log.debug("recording moved to remote storage")
    storage = manager.webdav
    if storage is not None and storage.has_remote(name):
        meta = storage.uploaded[name]
        return None, (storage.cfg.get("url"), storage.cfg.get("remote_dir"), name,
                      meta.get("size_bytes"), meta.get("uploaded_at_ms"), meta.get("started_at_ms"))
    raise AppError.gone("录像文件不存在")


async def _read_pcm(source: str, start: int, *, remote: bool) -> bytes | None:
    cmd = [
        shutil.which("ffmpeg") or "ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error", "-xerror",
        "-threads", "1", "-filter_threads", "1", "-protocol_whitelist", "http,tcp" if remote else "file",
        "-f", "mov", "-ss", str(start), "-i", source, "-t", str(WINDOW_S), "-vn", "-map", "0:a:0",
        "-af", "aresample=async=1:first_pts=0", "-ar", str(asr.SAMPLE_RATE), "-ac", "1",
        "-f", "s16le", "-fs", str(_PCM_LIMIT), "pipe:1",
    ]
    proc = await asyncio.create_subprocess_exec(*cmd, stdout=asyncio.subprocess.PIPE, stderr=asyncio.subprocess.PIPE)
    try:
        pcm, err = await asyncio.wait_for(proc.communicate(), timeout=25.0)
        if proc.returncode:
            if b"matches no streams" in err or b"does not contain any stream" in err:
                return None
            raise AppError.internal("无法读取录像音频，请稍后重试")
        return pcm[:_PCM_LIMIT]
    finally:
        if proc.returncode is None:
            with contextlib.suppress(ProcessLookupError):
                proc.kill()
            with contextlib.suppress(TimeoutError):
                await asyncio.wait_for(proc.wait(), 3.0)


def _timed_cues(result: asr.DecodedSpeech, start: float, end: float) -> list[dict[str, Any]]:
    """Prefer token times, but keep normalized text intact if tokenization differs."""
    if not any(ch.isalnum() for ch in result.text):
        return []
    tokens, times = result.tokens, result.timestamps

    def phrase(first: int, last: int) -> str:
        return asr.clean_caption_text("".join(tokens[first:last]).replace("▁", " "))

    if (not times or len(times) != len(tokens) or phrase(0, len(tokens)) != result.text
            or not all(0 <= t < end - start for t in times) or any(a > b for a, b in zip(times, times[1:]))):
        return [{"start_s": round(start, 3), "end_s": round(end, 3), "text": result.text}]

    cues = []
    first = 0
    for i, token in enumerate(tokens):
        last = i + 1 == len(tokens)
        until = end if last else start + times[i + 1]
        begin = start + times[first]
        if not last:
            pause = times[i + 1] - times[i] >= 0.8
            punctuation = token.endswith(("，", "。", "！", "？", "；", ",", ".", "!", "?"))
            if until - begin < 1.2 or not (pause or punctuation or until - begin >= 4 or i - first >= 19):
                continue
        text = phrase(first, i + 1)
        if any(ch.isalnum() for ch in text) and round(until, 3) > round(begin, 3):
            cues.append({"start_s": round(begin, 3), "end_s": round(until, 3), "text": text})
        first = i + 1
    return cues


def _transcribe(settings: Any, pcm: bytes, start: int, stop: threading.Event) -> list[dict[str, Any]] | None:
    """Return only final cues. A busy decoder must not cache an incomplete window."""
    import numpy as np

    if not pcm:
        return []
    recognizer = asr.get_shared_recognizer(settings)
    if stop.is_set():
        return None
    vad = asr.build_vad(settings)
    samples = np.frombuffer(pcm, dtype="<i2").astype(np.float32) / 32768.0
    # Silero's segment.start counts source samples including pauses. Summing only
    # recognized speech durations would move later captions ahead of the video.
    for i in range(0, samples.size, asr.VAD_WINDOW_SAMPLES):
        if stop.is_set():
            return None
        vad.accept_waveform(samples[i : i + asr.VAD_WINDOW_SAMPLES])
    vad.flush()
    cues: list[dict[str, Any]] = []
    while not vad.empty():
        if stop.is_set():
            return None
        segment = vad.front
        first = max(0, int(segment.start))
        speech = np.asarray(segment.samples, dtype=np.float32)
        vad.pop()
        last = min(first + speech.size, samples.size)
        if last - first < asr.SAMPLE_RATE // 10:
            continue
        result = asr.decode_samples(
            recognizer, speech, channel="recording", stop=stop, deadline=time.monotonic() + 3.0, timed=True
        )
        if result is None:
            return None
        cues.extend(_timed_cues(result, start + first / asr.SAMPLE_RATE, start + last / asr.SAMPLE_RATE))
    return cues


class RecordingCaptions:
    """One playback job per server. Share equal requests; never queue seeks behind older ones."""

    def __init__(self) -> None:
        self._cache: OrderedDict[tuple[Any, ...], tuple[float, dict[str, Any]]] = OrderedDict()
        self._active: asyncio.Task[dict[str, Any]] | None = None
        self._key: tuple[Any, ...] | None = None
        self._waiters = 0

    async def _generate(self, manager: Any, name: str, path: Path | None, start: int) -> dict[str, Any]:
        window = {"start_s": start, "end_s": start + WINDOW_S, "cues": []}
        stop = threading.Event()
        try:
            if path is not None:
                pcm = await _read_pcm(str(path), start, remote=False)
            else:
                async with remote_recording_input(manager.webdav, name) as url:
                    pcm = await _read_pcm(url, start, remote=True)
            if pcm is None:
                return {**window, "state": "no_audio"}
            cues = await asyncio.to_thread(_transcribe, manager.settings, pcm, start, stop)
            if cues is None:
                return {**window, "state": "busy"}
            return {**window, "state": "ready", "cues": cues}
        except AppError:
            raise
        except TimeoutError:
            raise AppError.timeout("读取录像音频超时") from None
        except Exception as exc:
            log.warning("recording captions failed: %s", type(exc).__name__)
            raise AppError.internal("录像字幕暂不可用，请稍后重试") from None
        finally:
            stop.set()

    async def window(self, manager: Any, name: str, start_s: float, request: Request | None = None) -> dict[str, Any]:
        if isinstance(start_s, bool) or not isinstance(start_s, (int, float)) or not 0 <= start_s <= 86400:
            raise AppError.bad_request("播放时间不合法")
        start = math.floor(start_s / WINDOW_S) * WINDOW_S
        path, version = _source(manager, name)
        key = (version, start)
        cached = self._cache.get(key)
        if cached and cached[0] > time.monotonic():
            self._cache.move_to_end(key)
            return cached[1]

        # All admission/cache mutations happen on the event loop, without an await.
        task = self._active
        if task is None or task.done():
            task = asyncio.create_task(self._generate(manager, name, path, start), name="dss-record-captions")
            self._active, self._key, self._waiters = task, key, 0
        elif self._key != key or self._waiters >= 6:
            return {"state": "busy", "start_s": start, "end_s": start + WINDOW_S, "cues": []}
        self._waiters += 1
        try:
            while request is not None and not task.done():
                await asyncio.wait({task}, timeout=0.5)
                if not task.done() and await request.is_disconnected():
                    raise AppError.gone("回放已关闭")
            result = await asyncio.shield(task)
            if result["state"] != "busy":
                self._cache[key] = (time.monotonic() + _CACHE_TTL, result)
                self._cache.move_to_end(key)
                while len(self._cache) > _CACHE_SIZE:
                    self._cache.popitem(last=False)
            return result
        finally:
            if task is self._active:
                self._waiters -= 1
                if not self._waiters and not task.done():
                    task.cancel()
                    await asyncio.gather(task, return_exceptions=True)

    async def close(self) -> None:
        task = self._active
        self._active = self._key = None
        self._cache.clear()
        if task is not None:
            task.cancel()
            await asyncio.gather(task, return_exceptions=True)


recording_captions = RecordingCaptions()
