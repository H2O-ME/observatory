"""Live Chinese ASR captions for DSS streams (Vosk streaming, shared per channel).

Design constraints:
- Zero extra DSS pulls: consumes PCM from ``acquire_audio_hub`` (shared with audio
  listeners), so watching + captions never multiplies load on the school DSS.
- One global ``vosk.Model`` instance (~150MB RSS, 0% CPU idle); recognizers run in
  one dedicated worker thread per active channel with bounded queues (audio is
  dropped rather than letting transcription lag drift minutes behind live).
- Native libraries live in site-packages (image pip install); model files live on
  ``/data/models`` (never ``/tmp``, which is mounted ``noexec`` in the container).
- Recognition stops automatically 8s after the last caption subscriber leaves.
"""

from __future__ import annotations

import asyncio
import contextlib
import ipaddress
import json
import logging
import queue
import shutil
import socket
import threading
import time
import urllib.parse
import urllib.request
import zipfile
from pathlib import Path
from typing import Any

from fastapi import WebSocket, WebSocketDisconnect

log = logging.getLogger(__name__)

MODEL_NAME = "vosk-model-small-cn-0.22"
# Fixed, hard-coded upstream host: never derived from request/user input.
_MODEL_HOST = "alphacephei.com"
MODEL_URL = f"https://{_MODEL_HOST}/vosk/models/{MODEL_NAME}.zip"
MODEL_READY_MARK = ".complete"
_MAX_ZIP_BYTES = 80 * 1024 * 1024
_MAX_MEMBER_BYTES = 256 * 1024 * 1024

_MODEL_LOCK = threading.RLock()
_MODEL_CACHE: Any = None
_MODEL_ERR: str = ""


class _FixedHostRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):  # noqa: N802
        parsed = urllib.parse.urlparse(newurl)
        if parsed.scheme != "https" or (parsed.hostname or "").lower() != _MODEL_HOST:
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


def model_status(settings: Any) -> str:
    if _MODEL_CACHE is not None:
        return "ready"
    if _MODEL_ERR:
        return "error"
    if model_dir(settings).joinpath(MODEL_READY_MARK).is_file():
        return "ready"
    return "downloading"


def _safe_extract(zip_path: Path, target_dir: Path) -> Path:
    """Extract model zip under a fresh sibling staging folder with strict checks."""
    base = target_dir.resolve().parent
    tmp_dir = (base / f".{MODEL_NAME}.extracting").resolve()
    if not tmp_dir.is_relative_to(base):
        raise RuntimeError("invalid staging directory")
    if tmp_dir.exists():
        shutil.rmtree(tmp_dir, ignore_errors=True)
    tmp_dir.mkdir(parents=True, exist_ok=False)
    with zipfile.ZipFile(zip_path) as zf:
        for info in zf.infolist():
            rel = Path(info.filename)
            if rel.is_absolute() or ".." in rel.parts:
                raise RuntimeError(f"unsafe zip member name: {info.filename!r}")
            dest = (tmp_dir / rel).resolve()
            if not dest.is_relative_to(tmp_dir):
                raise RuntimeError("zip member escapes staging directory")
            if info.is_dir():
                dest.mkdir(parents=True, exist_ok=True)
                continue
            if info.file_size > _MAX_MEMBER_BYTES:
                raise RuntimeError("model zip member too large")
            dest.parent.mkdir(parents=True, exist_ok=True)
            with zf.open(info, "r") as src, open(dest, "wb") as out:
                shutil.copyfileobj(src, out, length=1024 * 256)
    model_root = tmp_dir / MODEL_NAME
    if not (model_root / "conf").is_dir():
        model_root = tmp_dir
    if not (model_root / "conf").is_dir():
        raise RuntimeError("model archive missing conf directory")
    model_root.joinpath(MODEL_READY_MARK).write_text("ok", encoding="utf-8")
    if target_dir.exists():
        shutil.rmtree(target_dir, ignore_errors=True)
    model_root.replace(target_dir)
    shutil.rmtree(tmp_dir, ignore_errors=True)
    zip_path.unlink(missing_ok=True)
    return target_dir


def ensure_model_files(settings: Any) -> Path:
    mdir = model_dir(settings).resolve()
    if mdir.joinpath(MODEL_READY_MARK).is_file():
        return mdir
    mdir.parent.mkdir(parents=True, exist_ok=True)
    zip_path = (mdir.parent / f"{MODEL_NAME}.zip").resolve()
    t0 = time.monotonic()
    with _MODEL_LOCK:
        if mdir.joinpath(MODEL_READY_MARK).is_file():
            return mdir
        _verify_model_endpoint()
        log.info("downloading vosk model %s from official host", MODEL_NAME)
        req = urllib.request.Request(MODEL_URL, headers={"User-Agent": "ObservatoryASR/1.0"})
        opener = urllib.request.build_opener(_FixedHostRedirect())
        total = 0
        tmp_zip = zip_path.with_suffix(".zip.part")
        try:
            with opener.open(req, timeout=60) as resp, open(tmp_zip, "wb") as out:
                while True:
                    chunk = resp.read(256 * 1024)
                    if not chunk:
                        break
                    total += len(chunk)
                    if total > _MAX_ZIP_BYTES:
                        raise RuntimeError("model download exceeded size limit")
                    out.write(chunk)
            tmp_zip.replace(zip_path)
            result = _safe_extract(zip_path, mdir)
            log.info("vosk model ready at %s in %.1fs", result, time.monotonic() - t0)
            return result
        finally:
            tmp_zip.unlink(missing_ok=True)


def get_shared_model(settings: Any) -> Any:
    global _MODEL_CACHE, _MODEL_ERR
    with _MODEL_LOCK:
        if _MODEL_CACHE is not None:
            return _MODEL_CACHE
        try:
            from vosk import Model  # noqa: PLC0415

            m = Model(str(ensure_model_files(settings)))
            _MODEL_CACHE = m
            _MODEL_ERR = ""
            return m
        except Exception as exc:  # noqa: BLE001
            _MODEL_ERR = str(exc)[:200]
            log.warning("vosk model load failed: %s", exc)
            raise


async def prewarm_model(app: Any) -> None:
    async def _job() -> None:
        try:
            await asyncio.to_thread(get_shared_model, app.state.settings)
        except Exception as exc:  # noqa: BLE001
            log.info("vosk model prewarm deferred until caption opened: %s", exc)

    asyncio.create_task(_job(), name="dss-caption-prewarm")


class CaptionHub:
    """Per-channel streaming transcription shared by all caption subscribers."""

    def __init__(self, cid: str, settings: Any) -> None:
        self.cid = cid
        self.settings = settings
        self.subs: set[asyncio.Queue[str]] = set()
        self._loop: asyncio.AbstractEventLoop | None = None
        self._in_q: queue.Queue[bytes | None] = queue.Queue(maxsize=40)
        self._worker: threading.Thread | None = None
        self._stop_evt = threading.Event()
        self._pump_task: asyncio.Task[None] | None = None
        self._start_task: asyncio.Task[None] | None = None
        self._ah: Any = None
        self._aq: asyncio.Queue[bytes] | None = None
        self._idle_handle: asyncio.TimerHandle | None = None

    def _emit_threadsafe(self, text: str) -> None:
        loop = self._loop
        if loop is None or loop.is_closed():
            return
        with contextlib.suppress(RuntimeError):
            loop.call_soon_threadsafe(self._emit, text)

    def _emit(self, text: str) -> None:
        for q in list(self.subs):
            if q.full():
                with contextlib.suppress(asyncio.QueueEmpty):
                    q.get_nowait()
            with contextlib.suppress(asyncio.QueueFull):
                q.put_nowait(text)

    def _send_status(self, state: str) -> None:
        self._emit(json.dumps({"type": "status", "state": state}, ensure_ascii=False))

    def _recognize_loop(self) -> None:
        from vosk import KaldiRecognizer  # noqa: PLC0415

        model = get_shared_model(self.settings)
        rec = KaldiRecognizer(model, 16000.0)
        with contextlib.suppress(Exception):
            rec.SetWords(False)
        while not self._stop_evt.is_set():
            try:
                data = self._in_q.get(timeout=0.5)
            except queue.Empty:
                continue
            if data is None:
                break
            try:
                if rec.AcceptWaveform(data):
                    obj = json.loads(rec.Result() or "{}")
                    txt = str(obj.get("text") or "").strip()
                    if txt:
                        self._emit_threadsafe(json.dumps({"type": "final", "text": txt}, ensure_ascii=False))
                else:
                    obj = json.loads(rec.PartialResult() or "{}")
                    txt = str(obj.get("partial") or "").strip()
                    if txt:
                        self._emit_threadsafe(json.dumps({"type": "partial", "text": txt}, ensure_ascii=False))
            except Exception as exc:  # noqa: BLE001
                log.debug("caption recognize chunk error cid=%s: %s", self.cid, exc)

    async def _pump_pcm_loop(self) -> None:
        from .dss import acquire_audio_hub  # noqa: PLC0415

        retry_delay = 2.0
        while not self._stop_evt.is_set():
            try:
                if self._ah is None or self._aq is None:
                    self._ah, self._aq = await acquire_audio_hub(self.cid, self.settings)
                    retry_delay = 2.0
                chunk = await asyncio.wait_for(self._aq.get(), timeout=15.0)
                if not chunk:
                    continue  # AudioHub silence heartbeat — do not reconnect.
                while self._in_q.full():
                    with contextlib.suppress(queue.Empty):
                        self._in_q.get_nowait()
                with contextlib.suppress(queue.Full):
                    self._in_q.put_nowait(chunk)
            except asyncio.TimeoutError:
                continue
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
            await asyncio.to_thread(get_shared_model, self.settings)
        except Exception:
            if self.subs:
                self._send_status("model_error")
            return
        if self._stop_evt.is_set() or not self.subs:
            return
        self._worker = threading.Thread(target=self._recognize_loop, name=f"dss-asr-{abs(hash(self.cid)) % 100000}", daemon=True)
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
        with contextlib.suppress(queue.Full):
            self._in_q.put_nowait(None)
        if self._pump_task is not None:
            self._pump_task.cancel()
            self._pump_task = None
        if self._ah is not None and self._aq is not None:
            with contextlib.suppress(Exception):
                asyncio.get_running_loop().create_task(self._ah.remove_subscriber(self._aq))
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
        with contextlib.suppress(asyncio.CancelledError):
            await task
        await hub.remove_subscriber(q)


async def close_captions() -> None:
    for hub in list(_CAPTION_HUBS.values()):
        hub.stop()
    _CAPTION_HUBS.clear()
