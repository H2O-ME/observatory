"""Live Chinese ASR captions for DSS streams (SenseVoice + Silero VAD, shared per channel).

Design constraints:
- Zero extra DSS pulls: consumes PCM from ``acquire_audio_hub`` (shared with audio
  listeners), so watching + captions never multiplies load on the school DSS.
- One shared sherpa-onnx SenseVoice int8 recognizer (Alibaba FunAudioLLM, commercial
  use permitted under the FunASR Model License v1.1; see
  https://modelscope.cn/models/iic/SenseVoiceSmall). It is an offline model, so each
  active channel runs a Silero-VAD segmenter in one worker thread: partial decodes
  after ~0.6s of speech, with later updates throttled as active channels increase;
  final decode when the VAD closes the sentence (or at 8s max speech). FIFO model
  admission and bounded PCM queues limit backlog; expired work is dropped, which
  can include finals under overload. ASR always consumes the raw PCM branch
  (never the server-side listening enhancement).
- Model archive + silero_vad.onnx are downloaded once from the fixed upstream GitHub
  release into ``/data/models`` (never ``/tmp``, which is mounted ``noexec`` in the
  container).
- Recognition stops automatically 8s after the last caption subscriber leaves.
"""

from __future__ import annotations

import asyncio
import contextlib
import ipaddress
import json
import logging
import queue
import re
import shutil
import socket
import tarfile
import threading
import time
import urllib.parse
import urllib.request
from collections import deque
from dataclasses import dataclass
from pathlib import Path
from typing import Any

from fastapi import WebSocket, WebSocketDisconnect

log = logging.getLogger(__name__)

MODEL_NAME = "sherpa-onnx-sense-voice-zh-en-ja-ko-yue-int8-2024-07-17"
# Fixed, hard-coded upstream host: never derived from request/user input.
_MODEL_HOST = "github.com"
_ASR_MODELS_URL = f"https://{_MODEL_HOST}/k2-fsa/sherpa-onnx/releases/download/asr-models"
MODEL_URL = f"{_ASR_MODELS_URL}/{MODEL_NAME}.tar.bz2"
VAD_MODEL_FILE = "silero_vad.onnx"
VAD_MODEL_URL = f"{_ASR_MODELS_URL}/{VAD_MODEL_FILE}"
MODEL_READY_MARK = ".complete"
_MODEL_REDIRECT_SUFFIXES = (".githubusercontent.com",)
_MAX_ARCHIVE_BYTES = 300 * 1024 * 1024
_MAX_MEMBER_BYTES = 512 * 1024 * 1024
_MAX_VAD_BYTES = 8 * 1024 * 1024

SAMPLE_RATE = 16000
# AudioHub emits ~100ms PCM chunks (3200 bytes). Retain up to the 2s freshness
# window so fair multi-channel admission does not itself discard sentence pauses.
# Decode deadlines still cover work already removed from this bounded queue.
_IN_QUEUE_MAX = 20
# Shared audio queue: if the caption pump fell behind, skip to the newest chunks.
_AUDIO_QUEUE_MAX_LAG = 2
_MAX_CAPTION_AGE_S = 2.0
_DECODE_WAIT_S = _MAX_CAPTION_AGE_S
_FINAL_DECODE_WAIT_S = _MAX_CAPTION_AGE_S
_PCM_GAP_TOLERANCE_S = 0.5
# Silero VAD settings: natural pauses finalize a sentence; continuous speech is
# force-split at MAX_SPEECH_S to bound decode cost.
VAD_THRESHOLD = 0.5
VAD_MIN_SILENCE_S = 0.4
VAD_MIN_SPEECH_S = 0.25
VAD_WINDOW_SAMPLES = 512
MAX_SPEECH_S = 8.0
# Partial decodes while speech continues (first after 0.6s, then every 0.8s).
FIRST_PARTIAL_MS = 600
PARTIAL_INTERVAL_MS = 800
_FIRST_PARTIAL_SAMPLES = SAMPLE_RATE * FIRST_PARTIAL_MS // 1000
_PARTIAL_SAMPLES = SAMPLE_RATE * PARTIAL_INTERVAL_MS // 1000

_MODEL_LOCK = threading.RLock()
_MODEL_CACHE: Any = None
_MODEL_ERR: str = ""
_DECODE_LOCK = threading.Lock()


class _DecodeAdmission:
    """FIFO admission ahead of the native lock; at most one request per channel.

    Finals do not jump other channels' tickets: they take precedence over a
    redundant partial in the same worker, without starving another channel.
    """

    def __init__(self) -> None:
        self._condition = threading.Condition()
        self._pending: deque[tuple[object, str]] = deque()
        self._owner: str | None = None
        self._channels: dict[threading.Event, str] = {}

    def register(self, channel: str, stop: threading.Event) -> None:
        with self._condition:
            self._channels[stop] = channel

    def unregister(self, stop: threading.Event) -> None:
        with self._condition:
            self._channels.pop(stop, None)
            self._condition.notify_all()

    def active_channels(self) -> int:
        with self._condition:
            return max(1, len({cid for stop, cid in self._channels.items() if not stop.is_set()}))

    def acquire(self, channel: str, deadline: float, stop: threading.Event) -> bool:
        ticket = (object(), channel)
        with self._condition:
            if self._owner == channel or any(cid == channel for _, cid in self._pending):
                return False
            self._pending.append(ticket)
            self._condition.notify_all()
            try:
                while True:
                    remaining = deadline - time.monotonic()
                    if stop.is_set() or remaining <= 0:
                        return False
                    if self._owner is None and self._pending[0] is ticket:
                        self._pending.popleft()
                        self._owner = channel
                        return True
                    self._condition.wait(timeout=min(remaining, 0.05))
            finally:
                if ticket in self._pending:
                    self._pending.remove(ticket)
                    self._condition.notify_all()

    def release(self) -> None:
        with self._condition:
            self._owner = None
            self._condition.notify_all()


_DECODE_ADMISSION = _DecodeAdmission()

_CJK = r"\u3400-\u9fff\uf900-\ufaff"
_CJK_SPACE_RE = re.compile(rf"(?<=[{_CJK}])\s+(?=[{_CJK}])")
_TAG_RE = re.compile(r"<\|[^|]*\|>")
_SPACE_RE = re.compile(r"\s+")
_MEANINGFUL_RE = re.compile(rf"[0-9A-Za-z{_CJK}]")


class _FixedHostRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):  # noqa: N802
        parsed = urllib.parse.urlparse(newurl)
        host = (parsed.hostname or "").lower()
        if parsed.scheme != "https" or not (
            host == _MODEL_HOST or host.endswith(_MODEL_REDIRECT_SUFFIXES)
        ):
            raise RuntimeError("model download redirect to unexpected host blocked")
        return super().redirect_request(req, fp, code, msg, headers, newurl)


def _verify_model_endpoint() -> None:
    parsed = urllib.parse.urlparse(MODEL_URL)
    if parsed.scheme != "https" or (parsed.hostname or "").lower() != _MODEL_HOST:
        raise RuntimeError("invalid model URL")
    for info in socket.getaddrinfo(parsed.hostname, 443, proto=socket.IPPROTO_TCP):
        ip = ipaddress.ip_address(info[4][0])
        if ip.is_private or ip.is_loopback or ip.is_link_local or ip.is_multicast or ip.is_reserved:
            raise RuntimeError(f"model host resolved to non-public address {ip}")


def model_dir(settings: Any) -> Path:
    base = Path(getattr(settings, "data_dir", None) or "/data")
    return base.resolve() / "models" / MODEL_NAME


def _model_files_ready(mdir: Path) -> bool:
    return mdir.joinpath(MODEL_READY_MARK).is_file() and mdir.joinpath(VAD_MODEL_FILE).is_file()


def model_status(settings: Any) -> str:
    if _MODEL_CACHE is not None:
        return "ready"
    if _MODEL_ERR:
        return "error"
    if _model_files_ready(model_dir(settings)):
        return "ready"
    return "downloading"


def _safe_extract(archive_path: Path, target_dir: Path) -> Path:
    """Extract the model tarball under a fresh sibling staging folder with strict checks."""
    base = target_dir.resolve().parent
    tmp_dir = (base / f".{MODEL_NAME}.extracting").resolve()
    if not tmp_dir.is_relative_to(base):
        raise RuntimeError("invalid staging directory")
    if tmp_dir.exists():
        shutil.rmtree(tmp_dir, ignore_errors=True)
    tmp_dir.mkdir(parents=True, exist_ok=False)
    with tarfile.open(archive_path, "r:bz2") as tf:
        for member in tf.getmembers():
            rel = Path(member.name)
            if rel.is_absolute() or ".." in rel.parts:
                raise RuntimeError(f"unsafe archive member name: {member.name!r}")
            dest = (tmp_dir / rel).resolve()
            if not dest.is_relative_to(tmp_dir):
                raise RuntimeError("archive member escapes staging directory")
            if member.isdir():
                dest.mkdir(parents=True, exist_ok=True)
                continue
            if not member.isfile():
                raise RuntimeError(f"unsupported archive member type: {member.name!r}")
            if member.size > _MAX_MEMBER_BYTES:
                raise RuntimeError("model archive member too large")
            dest.parent.mkdir(parents=True, exist_ok=True)
            src = tf.extractfile(member)
            if src is None:
                raise RuntimeError("unreadable model archive member")
            with src, open(dest, "wb") as out:
                shutil.copyfileobj(src, out, length=1024 * 256)
    model_root = tmp_dir / MODEL_NAME
    if not (model_root / "tokens.txt").is_file():
        model_root = tmp_dir
    if not ((model_root / "model.int8.onnx").is_file() and (model_root / "tokens.txt").is_file()):
        raise RuntimeError("model archive missing model.int8.onnx/tokens.txt")
    model_root.joinpath(MODEL_READY_MARK).write_text("ok", encoding="utf-8")
    if target_dir.exists():
        shutil.rmtree(target_dir, ignore_errors=True)
    model_root.replace(target_dir)
    shutil.rmtree(tmp_dir, ignore_errors=True)
    archive_path.unlink(missing_ok=True)
    return target_dir


def ensure_model_files(settings: Any) -> Path:
    mdir = model_dir(settings).resolve()
    if mdir.joinpath(MODEL_READY_MARK).is_file():
        return mdir
    mdir.parent.mkdir(parents=True, exist_ok=True)
    archive_path = (mdir.parent / f"{MODEL_NAME}.tar.bz2").resolve()
    t0 = time.monotonic()
    with _MODEL_LOCK:
        if mdir.joinpath(MODEL_READY_MARK).is_file():
            return mdir
        _verify_model_endpoint()
        log.info("downloading sherpa-onnx model %s from official release", MODEL_NAME)
        req = urllib.request.Request(MODEL_URL, headers={"User-Agent": "ObservatoryASR/1.0"})
        opener = urllib.request.build_opener(_FixedHostRedirect())
        total = 0
        tmp_archive = archive_path.with_suffix(".part")
        try:
            with opener.open(req, timeout=60) as resp, open(tmp_archive, "wb") as out:
                while True:
                    chunk = resp.read(256 * 1024)
                    if not chunk:
                        break
                    total += len(chunk)
                    if total > _MAX_ARCHIVE_BYTES:
                        raise RuntimeError("model download exceeded size limit")
                    out.write(chunk)
            tmp_archive.replace(archive_path)
            result = _safe_extract(archive_path, mdir)
            log.info("sherpa-onnx model ready at %s in %.1fs", result, time.monotonic() - t0)
            return result
        finally:
            tmp_archive.unlink(missing_ok=True)


def _download_vad_model(mdir: Path) -> Path:
    allowed_dir = mdir.resolve()
    target = (allowed_dir / "silero_vad.onnx").resolve()
    if target.parent != allowed_dir:
        raise RuntimeError("invalid target directory")
    tmp_vad = (allowed_dir / "silero_vad.onnx.part").resolve()
    if tmp_vad.parent != allowed_dir:
        raise RuntimeError("invalid target directory")
    _verify_model_endpoint()
    req = urllib.request.Request(VAD_MODEL_URL, headers={"User-Agent": "ObservatoryASR/1.0"})
    opener = urllib.request.build_opener(_FixedHostRedirect())
    buf = bytearray()
    try:
        with opener.open(req, timeout=60) as resp:
            while True:
                chunk = resp.read(256 * 1024)
                if not chunk:
                    break
                buf.extend(chunk)
                if len(buf) > _MAX_VAD_BYTES:
                    raise RuntimeError("vad model download exceeded size limit")
        tmp_vad.write_bytes(bytes(buf))
        tmp_vad.replace(target)
    finally:
        tmp_vad.unlink(missing_ok=True)
    return target


def ensure_vad_file(settings: Any) -> Path:
    mdir = ensure_model_files(settings)
    if mdir.joinpath(VAD_MODEL_FILE).is_file():
        return mdir
    with _MODEL_LOCK:
        if not mdir.joinpath(VAD_MODEL_FILE).is_file():
            log.info("downloading silero vad model from official release")
            _download_vad_model(mdir)
    return mdir


def get_shared_recognizer(settings: Any) -> Any:
    global _MODEL_CACHE, _MODEL_ERR
    with _MODEL_LOCK:
        if _MODEL_CACHE is not None:
            return _MODEL_CACHE
        try:
            import numpy as np  # noqa: PLC0415
            import sherpa_onnx  # noqa: PLC0415

            mdir = ensure_vad_file(settings)
            recognizer = sherpa_onnx.OfflineRecognizer.from_sense_voice(
                model=str(mdir / "model.int8.onnx"),
                tokens=str(mdir / "tokens.txt"),
                num_threads=2,
                language="zh",
                use_itn=True,
                debug=False,
            )
            # Warm up ONNX graph init so the first caption chunk is not delayed.
            warm = recognizer.create_stream()
            warm.accept_waveform(SAMPLE_RATE, np.zeros(SAMPLE_RATE // 2, dtype=np.float32))
            recognizer.decode_stream(warm)
            _MODEL_CACHE = recognizer
            _MODEL_ERR = ""
            return recognizer
        except Exception as exc:  # noqa: BLE001
            _MODEL_ERR = str(exc)[:200]
            log.warning("sherpa-onnx model load failed: %s", exc)
            raise


def build_vad(settings: Any) -> Any:
    """Create a per-channel Silero VAD instance (stateful, ~0.6MB model)."""
    import sherpa_onnx  # noqa: PLC0415

    mdir = ensure_vad_file(settings)
    config = sherpa_onnx.VadModelConfig(
        silero_vad=sherpa_onnx.SileroVadModelConfig(
            model=str(mdir.joinpath(VAD_MODEL_FILE)),
            threshold=VAD_THRESHOLD,
            min_silence_duration=VAD_MIN_SILENCE_S,
            min_speech_duration=VAD_MIN_SPEECH_S,
            window_size=VAD_WINDOW_SAMPLES,
            max_speech_duration=MAX_SPEECH_S,
        ),
        sample_rate=SAMPLE_RATE,
        num_threads=1,
        provider="cpu",
        debug=False,
    )
    return sherpa_onnx.VoiceActivityDetector(config, buffer_size_in_seconds=60)


async def prewarm_model(app: Any) -> None:
    """Load the recognizer at startup only when the model is already on disk.

    The first deploy downloads the model archive on demand when captions are
    opened; skipping that in startup keeps tests/CI and cold boots offline.
    """
    settings = app.state.settings
    if not _model_files_ready(model_dir(settings)):
        return

    async def _job() -> None:
        try:
            await asyncio.to_thread(get_shared_recognizer, settings)
        except Exception as exc:  # noqa: BLE001
            log.info("caption model prewarm deferred until caption opened: %s", exc)

    asyncio.create_task(_job(), name="dss-caption-prewarm")


def clean_caption_text(text: str) -> str:
    """Normalize ASR output for display: drop model tags, collapse token spaces."""
    out = _TAG_RE.sub("", text or "")
    out = out.replace("[unk]", "").replace("<unk>", "")
    out = _SPACE_RE.sub(" ", out).strip()
    return _CJK_SPACE_RE.sub("", out)


@dataclass(frozen=True)
class DecodedSpeech:
    text: str
    tokens: tuple[str, ...] = ()
    timestamps: tuple[float, ...] = ()


def decode_samples(
    recognizer: Any, samples: Any, *, channel: str, stop: threading.Event, deadline: float, timed: bool = False
) -> DecodedSpeech | None:
    """Serialize native inference for live and recorded audio. None means not admitted."""
    if not _DECODE_ADMISSION.acquire(channel, deadline, stop):
        return None
    try:
        if not _DECODE_LOCK.acquire(timeout=max(0.0, deadline - time.monotonic())):
            return None
        try:
            if stop.is_set() or time.monotonic() >= deadline:
                return None
            stream = recognizer.create_stream()
            stream.accept_waveform(SAMPLE_RATE, samples)
            recognizer.decode_stream(stream)
            result = stream.result
            text = clean_caption_text(str(result.text or ""))
            if timed:
                return DecodedSpeech(text, tuple(getattr(result, "tokens", ())), tuple(getattr(result, "timestamps", ())))
            return DecodedSpeech(text)
        finally:
            _DECODE_LOCK.release()
    finally:
        _DECODE_ADMISSION.release()


class StreamingSegmenter:
    """Silero-VAD segmenter that turns continuous PCM into decode jobs.

    ``feed`` returns ``("partial", samples)`` after ~0.6s of speech and every
    ~0.8s while speech continues, and ``("final", samples)`` when the VAD ends
    a sentence (or at MAX_SPEECH_S). ``flush`` explicitly drains the tail;
    hub shutdown instead discards it to avoid decoding retired work.
    """

    def __init__(self, vad: Any) -> None:
        self._vad = vad
        self._last_partial_len = 0
        self.partial_interval_samples = _PARTIAL_SAMPLES

    @staticmethod
    def _to_samples(seg: Any) -> Any:
        import numpy as np  # noqa: PLC0415

        return np.array(seg.samples, dtype=np.float32)

    def feed(self, pcm: bytes) -> list[tuple[str, Any]]:
        import numpy as np  # noqa: PLC0415

        if len(pcm) < 2:
            return []
        samples = np.frombuffer(pcm[: len(pcm) - (len(pcm) % 2)], dtype=np.int16).astype(np.float32) / 32768.0
        if samples.size == 0:
            return []
        self._vad.accept_waveform(samples)
        events: list[tuple[str, Any]] = []
        while not self._vad.empty():
            audio = self._to_samples(self._vad.front)
            self._vad.pop()
            self._last_partial_len = 0
            if audio.size:
                events.append(("final", audio))
        if not events and self._vad.is_speech_detected():
            current = self._vad.current_segment
            seg_len = len(current.samples)
            # Prefer the imminent forced final over another full-prefix decode.
            before_final = seg_len < int((MAX_SPEECH_S - VAD_MIN_SILENCE_S) * SAMPLE_RATE)
            if before_final and seg_len >= _FIRST_PARTIAL_SAMPLES and (
                self._last_partial_len == 0 or seg_len - self._last_partial_len >= self.partial_interval_samples
            ):
                audio = self._to_samples(current)
                self._last_partial_len = seg_len
                if audio.size:
                    events.append(("partial", audio))
        else:
            self._last_partial_len = 0
        return events

    def reset(self) -> None:
        """Discard a disconnected/expired utterance without decoding its tail."""
        self._vad.reset()
        self._last_partial_len = 0

    def flush(self) -> list[tuple[str, Any]]:
        self._vad.flush()
        events: list[tuple[str, Any]] = []
        while not self._vad.empty():
            audio = self._to_samples(self._vad.front)
            self._vad.pop()
            if audio.size:
                events.append(("final", audio))
        self._last_partial_len = 0
        return events


@dataclass(frozen=True)
class _PcmFrame:
    pcm: bytes
    received_at: float
    sequence: int
    discontinuity: bool = False


class CaptionHub:
    """Per-channel streaming transcription shared by all caption subscribers."""

    def __init__(self, cid: str, settings: Any) -> None:
        self.cid = cid
        self.settings = settings
        self.subs: set[asyncio.Queue[str]] = set()
        self._loop: asyncio.AbstractEventLoop | None = None
        self._in_q: queue.Queue[_PcmFrame | None] = queue.Queue(maxsize=_IN_QUEUE_MAX)
        self._worker: threading.Thread | None = None
        self._stop_evt = threading.Event()
        self._pump_task: asyncio.Task[None] | None = None
        self._start_task: asyncio.Task[None] | None = None
        self._detach_task: asyncio.Task[None] | None = None
        self._ah: Any = None
        self._aq: asyncio.Queue[bytes] | None = None
        self._idle_handle: asyncio.TimerHandle | None = None

    def _is_current(self, received_at: float | None = None) -> bool:
        return not self._stop_evt.is_set() and (
            received_at is None or time.monotonic() - received_at <= _MAX_CAPTION_AGE_S
        )

    def _emit_threadsafe(self, text: str, received_at: float | None = None) -> None:
        loop = self._loop
        if loop is None or loop.is_closed() or not self._is_current(received_at):
            return
        with contextlib.suppress(RuntimeError):
            loop.call_soon_threadsafe(self._emit, text, received_at)

    def _emit(self, text: str, received_at: float | None = None) -> None:
        # The event loop may have stalled after call_soon_threadsafe was queued.
        if not self._is_current(received_at):
            return
        for q in list(self.subs):
            if q.full():
                with contextlib.suppress(asyncio.QueueEmpty):
                    q.get_nowait()
            with contextlib.suppress(asyncio.QueueFull):
                q.put_nowait(text)

    def _send_status(self, state: str) -> None:
        self._emit(json.dumps({"type": "status", "state": state}, ensure_ascii=False))

    def _decode(
        self, recognizer: Any, samples: Any, *, received_at: float | None = None, is_final: bool = False
    ) -> str:
        if samples.size < SAMPLE_RATE // 10:  # <100ms: too short to decode reliably
            return ""
        if received_at is None:
            received_at = time.monotonic()
        if not self._is_current(received_at):
            return ""
        # FIFO prevents the just-finished channel from reacquiring ahead of
        # existing waiters. Admission AND native lock share one tail deadline.
        budget = _FINAL_DECODE_WAIT_S if is_final else _DECODE_WAIT_S
        deadline = min(time.monotonic() + budget, received_at + _MAX_CAPTION_AGE_S)
        result = decode_samples(recognizer, samples, channel=self.cid, stop=self._stop_evt, deadline=deadline)
        # Native inference cannot be cancelled; never publish a late result.
        return result.text if result is not None and self._is_current(received_at) else ""

    def _recognize_loop(self) -> None:
        _DECODE_ADMISSION.register(self.cid, self._stop_evt)
        try:
            self._recognize_stream()
        finally:
            _DECODE_ADMISSION.unregister(self._stop_evt)

    def _recognize_stream(self) -> None:
        if self._stop_evt.is_set():
            return
        try:
            recognizer = get_shared_recognizer(self.settings)
            if self._stop_evt.is_set():
                return
            vad = build_vad(self.settings)
        except Exception:  # noqa: BLE001
            self._emit_threadsafe(json.dumps({"type": "status", "state": "model_error"}, ensure_ascii=False))
            return
        seg = StreamingSegmenter(vad)
        last_partial = ""
        last_frame: _PcmFrame | None = None

        def handle(events: list[tuple[str, Any]], received_at: float) -> None:
            nonlocal last_partial
            finals = [event for event in events if event[0] == "final"]
            for kind, samples in finals or events:
                if not self._is_current(received_at):
                    return
                text = self._decode(recognizer, samples, received_at=received_at, is_final=kind == "final")
                if not text or not self._is_current(received_at):
                    continue
                if kind == "final":
                    last_partial = text
                    self._emit_threadsafe(json.dumps({"type": "final", "text": text}, ensure_ascii=False), received_at)
                elif text != last_partial and len(_MEANINGFUL_RE.findall(text)) >= 2:
                    # Skip one-character/punctuation-only partials that flicker
                    # at the very start of an utterance.
                    last_partial = text
                    self._emit_threadsafe(json.dumps({"type": "partial", "text": text}, ensure_ascii=False), received_at)

        while not self._stop_evt.is_set():
            try:
                data = self._in_q.get(timeout=0.5)
            except queue.Empty:
                continue
            if data is None or self._stop_evt.is_set():
                break
            try:
                gap = data.discontinuity or (
                    last_frame is not None
                    and (
                        data.sequence != last_frame.sequence + 1
                        or data.received_at - last_frame.received_at
                        > len(data.pcm) / (2 * SAMPLE_RATE) + _PCM_GAP_TOLERANCE_S
                    )
                )
                if gap or not self._is_current(data.received_at):
                    seg.reset()
                    last_partial = ""
                last_frame = data
                if self._is_current(data.received_at):
                    seg.partial_interval_samples = max(
                        _PARTIAL_SAMPLES, _FIRST_PARTIAL_SAMPLES * _DECODE_ADMISSION.active_channels()
                    )
                    handle(seg.feed(data.pcm), data.received_at)
            except Exception as exc:  # noqa: BLE001
                log.debug("caption recognize chunk error cid=%s: %s", self.cid, exc)
        # Stop/idle close deliberately discards the tail: no subscribers need it,
        # and flushing here would make retired hubs compete with live channels.

    async def _pump_pcm_loop(self) -> None:
        from .dss import _hub_task_dead, acquire_audio_hub  # noqa: PLC0415

        retry_delay = 2.0
        sequence = 0
        discontinuity = True
        while not self._stop_evt.is_set():
            try:
                if self._ah is None or self._aq is None:
                    self._ah, self._aq = await acquire_audio_hub(self.cid, self.settings)
                    retry_delay = 2.0
                    discontinuity = True
                try:
                    chunk = await asyncio.wait_for(self._aq.get(), timeout=15.0)
                except asyncio.TimeoutError:
                    if _hub_task_dead(self._ah):
                        raise RuntimeError("caption audio source ended") from None
                    continue  # A live but silent source is not a failed connection.
                if _hub_task_dead(self._ah):
                    raise RuntimeError("caption audio source ended")
                sequence += 1
                if self._aq.qsize() > _AUDIO_QUEUE_MAX_LAG:
                    # Replace the already-dequeued OLD candidate as well. Drain to
                    # the newest frame; never label an old candidate as current.
                    discontinuity = True
                    while not self._aq.empty():
                        chunk = self._aq.get_nowait()
                        sequence += 1
                if not chunk:
                    discontinuity = True
                    continue  # Live AudioHub silence heartbeat.
                # This is local PCM receipt time, not a camera capture timestamp.
                frame = _PcmFrame(chunk, time.monotonic(), sequence, discontinuity)
                while self._in_q.full():
                    with contextlib.suppress(queue.Empty):
                        self._in_q.get_nowait()
                    frame = _PcmFrame(frame.pcm, frame.received_at, frame.sequence, True)
                self._in_q.put_nowait(frame)
                discontinuity = False
            except asyncio.CancelledError:
                raise
            except Exception as exc:  # noqa: BLE001
                log.debug("caption audio reconnect cid=%s: %s", self.cid, exc)
                if self._ah is not None and self._aq is not None:
                    with contextlib.suppress(Exception):
                        await self._ah.remove_subscriber(self._aq)
                self._ah = self._aq = None
                if not self._stop_evt.is_set():
                    await asyncio.sleep(retry_delay)
                    retry_delay = min(15.0, retry_delay * 1.5)

    async def _boot(self) -> None:
        self._loop = asyncio.get_running_loop()
        try:
            await asyncio.to_thread(get_shared_recognizer, self.settings)
        except Exception:
            if self.subs:
                self._send_status("model_error")
            return
        if self._stop_evt.is_set() or not self.subs:
            return
        self._worker = threading.Thread(
            target=self._recognize_loop, name=f"dss-asr-{abs(hash(self.cid)) % 100000}", daemon=True
        )
        self._worker.start()
        self._send_status("ready")
        self._pump_task = asyncio.create_task(self._pump_pcm_loop(), name=f"dss-cap-pump-{abs(hash(self.cid)) % 100000}")

    async def add_subscriber(self) -> asyncio.Queue[str]:
        if self._idle_handle is not None:
            self._idle_handle.cancel()
            self._idle_handle = None
        q: asyncio.Queue[str] = asyncio.Queue(maxsize=32)
        self.subs.add(q)
        if self._worker is not None and not self._stop_evt.is_set():
            q.put_nowait(json.dumps({"type": "status", "state": "ready"}, ensure_ascii=False))
        elif self._start_task is None or self._start_task.done():
            self._send_status("starting")
            self._start_task = asyncio.create_task(self._boot(), name=f"dss-cap-boot-{abs(hash(self.cid)) % 100000}")
        return q

    async def remove_subscriber(self, q: asyncio.Queue[str]) -> None:
        self.subs.discard(q)
        if not self.subs and self._idle_handle is None:
            self._idle_handle = asyncio.get_running_loop().call_later(8.0, self._idle_stop)

    def _idle_stop(self) -> None:
        self._idle_handle = None
        if not self.subs:
            self.stop()

    def stop(self) -> None:
        self._stop_evt.set()
        if self._idle_handle is not None:
            self._idle_handle.cancel()
            self._idle_handle = None
        while not self._in_q.empty():
            with contextlib.suppress(queue.Empty):
                self._in_q.get_nowait()
        self._in_q.put_nowait(None)
        if self._start_task is not None:
            self._start_task.cancel()
        if self._pump_task is not None:
            self._pump_task.cancel()
        if self._ah is not None and self._aq is not None:
            with contextlib.suppress(Exception):
                self._detach_task = asyncio.get_running_loop().create_task(self._ah.remove_subscriber(self._aq))
        self._ah = self._aq = None
        if _CAPTION_HUBS.get(self.cid) is self:
            _CAPTION_HUBS.pop(self.cid, None)


_CAPTION_HUBS: dict[str, CaptionHub] = {}


def get_caption_hub(cid: str, settings: Any) -> CaptionHub:
    hub = _CAPTION_HUBS.get(cid)
    if hub is None:
        hub = CaptionHub(cid, settings)
        _CAPTION_HUBS[cid] = hub
    return hub


async def caption_ws_handler(websocket: WebSocket, cid: str) -> None:
    from .dss import _authorize_dss_ws  # noqa: PLC0415

    if not await _authorize_dss_ws(websocket):
        return
    await websocket.accept()
    hub = get_caption_hub(cid, websocket.app.state.settings)
    q = await hub.add_subscriber()

    async def sender() -> None:
        while True:
            msg = await q.get()
            await websocket.send_text(msg)

    task = asyncio.create_task(sender())
    try:
        while not task.done():
            try:
                await asyncio.wait_for(websocket.receive_text(), timeout=20.0)
            except TimeoutError:
                # Client is silent (normal for caption viewing): verify socket alive.
                await websocket.send_text(json.dumps({"type": "ping"}))
            except (WebSocketDisconnect, RuntimeError):
                break
    except (WebSocketDisconnect, RuntimeError, TimeoutError):
        with contextlib.suppress(RuntimeError):
            log.debug("dss captions websocket closed for cid=%s", cid)
    finally:
        task.cancel()
        try:
            with contextlib.suppress(asyncio.CancelledError):
                await task
        finally:
            await hub.remove_subscriber(q)


async def close_captions() -> None:
    hubs = list(_CAPTION_HUBS.values())
    for hub in hubs:
        hub.stop()
    tasks = [task for hub in hubs for task in (hub._start_task, hub._pump_task, hub._detach_task) if task is not None]
    if tasks:
        await asyncio.gather(*tasks, return_exceptions=True)
    # Do not block the event loop or wait indefinitely for native inference.
    workers = [hub._worker for hub in hubs if hub._worker is not None]
    if workers:
        await asyncio.gather(*(asyncio.to_thread(worker.join, 1.0) for worker in workers))
    _CAPTION_HUBS.clear()
