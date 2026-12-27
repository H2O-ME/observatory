"""Server-side background DSS recording (video + audio) independent of viewers.

Recordings run inside the server container, subscribing to the shared hubs
(RemoteHub when the in-school relay is online, local StreamHub/AudioHub fallback).
Adding a recording subscriber never creates an extra upstream camera pull per
viewer and keeps recording after the user closes the page or switches tabs.

Each task records 10-minute segments and remuxes to browser-playable MP4 (AAC
audio, H.264 stream copy — no video re-encode) via ffmpeg in the background.
"""

from __future__ import annotations

import asyncio
import contextlib
import logging
import os
import re
import shutil
import time
from pathlib import Path
from typing import Any, IO

from .dss import acquire_audio_hub, acquire_hub

log = logging.getLogger(__name__)

SEGMENT_SECONDS = 600.0  # 10 minutes per MP4
MAX_ACTIVE_RECORDERS = 8
MIN_FREE_BYTES = 3 * 1024 * 1024 * 1024  # stop new segments if <3 GB free
RETENTION_MS = 7 * 24 * 3600 * 1000  # auto-purge segments older than 7 days

SAFE_CID_RE = re.compile(r"^\d{4,12}(\$\d{1,3}){1,4}$")
SAFE_FILE_RE = re.compile(r"^\d{13}_\d+-\d+-\d+-\d+\.mp4$")
PART_V_RE = re.compile(r"^rec_\d{13}_[\d-]+\.video\.part$")
PART_A_RE = re.compile(r"^rec_\d{13}_[\d-]+\.audio\.part$")
BUILDING_RE = re.compile(r"^\d{13}_[\d-]+\.building\.mp4$")
MARKER_RE = re.compile(r"^\d{13}_[\d-]+\.audio$")


def _cid_dash(cid: str) -> str:
    return cid.replace("$", "-")


def _dash_cid(tag: str) -> str:
    parts = tag.split("-")
    if len(parts) == 4 and all(p.isdigit() for p in parts):
        return f"{parts[0]}${parts[1]}${parts[2]}${parts[3]}"
    return tag


def _safe_child(root: Path, filename: str, pattern: re.Pattern[str]) -> Path:
    """Resolve filename strictly inside root with whitelist validation."""
    if not filename or not pattern.fullmatch(filename):
        raise ValueError("invalid file name")
    resolved_root = root.resolve(strict=True)
    candidate = (resolved_root / filename).resolve(strict=False)
    if not candidate.is_relative_to(resolved_root) or candidate == resolved_root:
        raise ValueError("path escapes recording directory")
    return candidate


def _open_part_file(root: Path, filename: str, pattern: re.Pattern[str]) -> IO[bytes]:
    safe = _safe_child(root, filename, pattern)
    return safe.open("wb", buffering=64 * 1024)


def _unlink_inside(root: Path, filename: str, pattern: re.Pattern[str]) -> None:
    try:
        safe = _safe_child(root, filename, pattern)
    except ValueError:
        return
    safe.unlink(missing_ok=True)


class RecorderTask:
    def __init__(self, mgr: "DssRecorderManager", cid: str, label: str, quality: str = "mid") -> None:
        if not SAFE_CID_RE.fullmatch(cid):
            raise ValueError("invalid channel id")
        self.mgr = mgr
        self.cid = cid
        self.label = label
        self.quality = quality
        self.started_at_ms = int(time.time() * 1000)
        self.stopping = False
        self.task: asyncio.Task[None] | None = None
        self.state = "starting"
        self.last_error = ""
        self.segments_done = 0
        self.last_segment_at_ms = 0

    def to_dict(self) -> dict[str, Any]:
        return {
            "cid": self.cid,
            "label": self.label,
            "quality": self.quality,
            "started_at_ms": self.started_at_ms,
            "running": self.task is not None and not self.task.done(),
            "state": self.state,
            "last_error": self.last_error,
            "segments_done": self.segments_done,
            "last_segment_at_ms": self.last_segment_at_ms,
        }

    def _names(self, start_ms: int) -> tuple[str, str, str]:
        dash = _cid_dash(self.cid)
        return f"rec_{start_ms}_{dash}.video.part", f"rec_{start_ms}_{dash}.audio.part", f"{start_ms}_{dash}.mp4"

    async def run(self) -> None:
        settings = self.mgr.settings
        vhub = None
        vq = None
        ah = None
        aq = None
        v_file: IO[bytes] | None = None
        a_file: IO[bytes] | None = None
        seg_start_ms = 0
        seg_vbytes = 0
        seg_started_mono = 0.0
        header = b""
        root = self.mgr.rec_dir

        async def close_segment(remux: bool = True) -> None:
            nonlocal v_file, a_file, seg_vbytes
            for f in (v_file, a_file):
                if f is not None:
                    with contextlib.suppress(Exception):
                        f.close()
            v_file = None
            a_file = None
            if seg_start_ms:
                vn, an, out_name = self._names(seg_start_ms)
                vp = _safe_child(root, vn, PART_V_RE)
                ap = _safe_child(root, an, PART_A_RE)
                if vp.exists() and seg_vbytes > 1024 and remux:
                    self.mgr._enqueue_remux(vp, ap if ap.exists() else None, out_name, self.cid)
                else:
                    _unlink_inside(root, vn, PART_V_RE)
                    _unlink_inside(root, an, PART_A_RE)
                    if remux:
                        self.mgr.segments_note(self.cid)
            seg_vbytes = 0

        try:
            vhub, vq = await acquire_hub(self.cid, "mp4", self.quality, settings)
            ah, aq = await acquire_audio_hub(self.cid, settings)
            self.state = "recording"
            while not self.stopping:
                now_m = time.monotonic()
                if seg_start_ms == 0 or (now_m - seg_started_mono >= SEGMENT_SECONDS and seg_vbytes > 1024):
                    await close_segment(remux=True)
                    if not self.mgr.check_disk_ok():
                        self.state = "error"
                        self.last_error = "磁盘剩余空间不足，暂停录制"
                        await asyncio.sleep(30)
                        self.state = "recording"
                        continue
                    seg_start_ms = int(time.time() * 1000)
                    seg_started_mono = now_m
                    vn, an, _ = self._names(seg_start_ms)
                    v_file = _open_part_file(root, vn, PART_V_RE)
                    a_file = _open_part_file(root, an, PART_A_RE)
                    header = b""
                    seg_vbytes = 0

                try:
                    data = await asyncio.wait_for(vq.get(), timeout=0.5)
                except TimeoutError:
                    data = None

                if data is not None:
                    if not data:
                        await close_segment(remux=True)
                        seg_start_ms = 0
                        with contextlib.suppress(Exception):
                            if vhub is not None and vq is not None:
                                await vhub.remove_subscriber(vq)
                        vhub, vq = None, None
                        if ah is not None and aq is not None:
                            with contextlib.suppress(Exception):
                                await ah.remove_subscriber(aq)
                        ah, aq = None, None
                        await asyncio.sleep(2.0)
                        if self.stopping:
                            break
                        vhub, vq = await acquire_hub(self.cid, "mp4", self.quality, settings)
                        ah, aq = await acquire_audio_hub(self.cid, settings)
                        continue
                    if v_file is not None:
                        if not (header and data == header):
                            if vhub.header and not header:
                                header = vhub.header
                            v_file.write(data)
                            seg_vbytes += len(data)

                if a_file is not None and aq is not None:
                    written_a = 0

                    def drain_audio() -> None:
                        nonlocal written_a
                        for _ in range(64):
                            pcm = aq.get_nowait()  # raises QueueEmpty when drained
                            if pcm:
                                a_file.write(pcm)
                                written_a += 1

                    with contextlib.suppress(asyncio.QueueEmpty):
                        drain_audio()
        except asyncio.CancelledError:
            raise
        except Exception as exc:  # noqa: BLE001
            self.state = "error"
            self.last_error = str(exc)[:200]
            log.warning("dss recorder task %s stopped with error: %s", self.cid, exc)
        finally:
            await close_segment(remux=True)
            if vhub is not None and vq is not None:
                with contextlib.suppress(Exception):
                    await vhub.remove_subscriber(vq)
            if ah is not None and aq is not None:
                with contextlib.suppress(Exception):
                    await ah.remove_subscriber(aq)
            self.mgr.segments_note(self.cid)


class DssRecorderManager:
    def __init__(self) -> None:
        self.settings: Any = None
        self.rec_dir = Path("/data/dss-recordings")
        self._tasks: dict[str, RecorderTask] = {}
        self._remux_queue: asyncio.Queue[tuple[Path, Path | None, str, str]] | None = None
        self._remux_worker: asyncio.Task[None] | None = None
        self._janitor: asyncio.Task[None] | None = None
        self._labels: dict[str, str] = {}
        self._init_done = False
        self.webdav: Any = None

    def init(self, settings: Any, labels: dict[str, str] | None = None) -> None:
        self.settings = settings
        data_dir = getattr(settings, "data_dir", None)
        base = Path(data_dir) if data_dir else Path("/data")
        rec_dir = base / "dss-recordings"
        rec_dir.mkdir(parents=True, exist_ok=True)
        self.rec_dir = rec_dir.resolve()
        if self.webdav is None:
            from .dss_webdav import WebDavStorage

            self.webdav = WebDavStorage(self.rec_dir)
            self.webdav.start()
        if labels:
            self._labels.update(labels)
        if not self._init_done:
            self._init_done = True
            self._remux_queue = asyncio.Queue()
            self._remux_worker = asyncio.create_task(self._run_remux_worker(), name="dss-rec-remux")
            self._janitor = asyncio.create_task(self._run_janitor(), name="dss-rec-janitor")
            for p in list(self.rec_dir.iterdir()):
                if p.is_file() and PART_V_RE.fullmatch(p.name):
                    m = re.match(r"^rec_(\d{13})_([\d-]+)\.video\.part$", p.name)
                    if m:
                        ap_name = p.name.replace(".video.part", ".audio.part")
                        out_name = f"{m.group(1)}_{m.group(2)}.mp4"
                        ap_safe = _safe_child(self.rec_dir, ap_name, PART_A_RE)
                        self._enqueue_remux(p, ap_safe if ap_safe.exists() else None, out_name, "")

    def segments_note(self, cid: str) -> None:
        task = self._tasks.get(cid)
        if task is not None:
            task.segments_done += 1
            task.last_segment_at_ms = int(time.time() * 1000)

    @property
    def online_count(self) -> int:
        return sum(1 for t in self._tasks.values() if t.task and not t.task.done())

    def check_disk_ok(self) -> bool:
        try:
            return shutil.disk_usage(self.rec_dir).free >= MIN_FREE_BYTES
        except Exception:  # noqa: BLE001
            return True

    def start(self, cid: str, label: str, quality: str = "mid") -> RecorderTask:
        if not SAFE_CID_RE.fullmatch(cid):
            raise ValueError("通道 ID 不合法")
        existing = self._tasks.get(cid)
        if existing and existing.task and not existing.task.done():
            return existing
        if self.online_count >= MAX_ACTIVE_RECORDERS:
            raise RuntimeError(f"同时录制数已达上限（{MAX_ACTIVE_RECORDERS} 路）")
        if not self.check_disk_ok():
            raise RuntimeError("服务器磁盘空间不足，无法开始录制")
        if quality not in ("low", "mid", "hd"):
            quality = "mid"
        task = RecorderTask(self, cid, label, quality)
        self._tasks[cid] = task
        task.task = asyncio.create_task(task.run(), name=f"dss-rec-{cid}")
        return task

    async def stop(self, cid: str) -> bool:
        task = self._tasks.get(cid)
        if task is None:
            return False
        task.stopping = True
        if task.task is not None:
            task.task.cancel()
            with contextlib.suppress(asyncio.CancelledError, Exception):
                await asyncio.wait_for(task.task, timeout=10.0)
        self._tasks.pop(cid, None)
        return True

    def list_tasks(self) -> list[dict[str, Any]]:
        out = []
        for t in list(self._tasks.values()):
            d = t.to_dict()
            if d["running"]:
                out.append(d)
        return out

    def list_files(self, labels_map: dict[str, str] | None = None) -> list[dict[str, Any]]:
        lm = dict(self._labels)
        if labels_map:
            lm.update(labels_map)
        files: list[dict[str, Any]] = []
        for p in self.rec_dir.iterdir():
            if not p.is_file() or not SAFE_FILE_RE.fullmatch(p.name):
                continue
            with contextlib.suppress(Exception):
                st = p.stat()
                dash = p.name.split("_", 1)[1][:-4]
                cid = _dash_cid(dash)
                label = lm.get(cid) or cid
                has_a = False
                with contextlib.suppress(ValueError):
                    has_a = _safe_child(self.rec_dir, Path(p.name).stem + ".audio", MARKER_RE).exists()
                files.append({
                    "name": p.name,
                    "cid": cid,
                    "label": label,
                    "started_at_ms": int(st.st_mtime * 1000),
                    "size_bytes": st.st_size,
                    "has_audio": has_a,
                    "complete": True,
                })
        if self.webdav is not None:
            for w in self.webdav.remote_files():
                name = str(w.get("name") or "")
                if not SAFE_FILE_RE.fullmatch(name):
                    continue
                cid = name.split("_", 1)[1][:-4]
                cid = _dash_cid(cid)
                existing = next((f for f in files if f["name"] == name), None)
                if existing is not None:
                    existing["webdav"] = True
                    continue
                files.append(
                    {
                        "name": name,
                        "cid": cid,
                        "label": lm.get(cid) or cid,
                        "started_at_ms": int(w.get("started_at_ms") or 0),
                        "size_bytes": int(w.get("size_bytes") or 0),
                        "has_audio": True,
                        "complete": True,
                        "webdav": True,
                    }
                )
        files.sort(key=lambda x: x["started_at_ms"], reverse=True)
        return files[:500]

    def resolve_file(self, name: str) -> Path | None:
        try:
            p = _safe_child(self.rec_dir, name, SAFE_FILE_RE)
        except ValueError:
            return None
        return p if p.is_file() else None

    def delete_file(self, name: str) -> bool:
        removed = False
        p = self.resolve_file(name)
        if p is not None:
            _unlink_inside(self.rec_dir, p.name, SAFE_FILE_RE)
            _unlink_inside(self.rec_dir, Path(name).stem + ".audio", MARKER_RE)
            removed = True
        if self.webdav is not None and self.webdav.has_remote(name):
            with contextlib.suppress(Exception):
                asyncio.get_running_loop().create_task(self.webdav.delete_remote(name))
            removed = True
        return removed

    def _enqueue_remux(self, vp: Path, ap: Path | None, out_name: str, label: str) -> None:
        if self._remux_queue is None:
            return
        self._remux_queue.put_nowait((vp, ap, out_name, label))

    async def _run_remux_worker(self) -> None:
        assert self._remux_queue is not None
        ffmpeg = shutil.which("ffmpeg") or "ffmpeg"
        root = self.rec_dir
        while True:
            vp, ap, out_name, _label = await self._remux_queue.get()
            stem = Path(out_name).stem
            tmp_name = stem + ".building.mp4"
            try:
                tmp_out = _safe_child(root, tmp_name, BUILDING_RE)
                final_out = _safe_child(root, out_name, SAFE_FILE_RE)
            except ValueError:
                continue
            audio_usable = False
            try:
                if ap is not None and ap.exists() and ap.stat().st_size >= 32000:
                    audio_usable = True
                cmd = [ffmpeg, "-hide_banner", "-loglevel", "error", "-y", "-i", str(vp)]
                if audio_usable:
                    cmd += ["-f", "s16le", "-ar", "16000", "-ac", "1", "-i", str(ap)]
                cmd += ["-map", "0:v:0"]
                if audio_usable:
                    cmd += ["-map", "1:a:0", "-c:a", "aac", "-b:a", "48k", "-shortest"]
                cmd += ["-c:v", "copy", "-movflags", "+faststart", str(tmp_out)]
                proc = await asyncio.create_subprocess_exec(
                    *cmd, stdout=asyncio.subprocess.DEVNULL, stderr=asyncio.subprocess.PIPE
                )
                _, err = await asyncio.wait_for(proc.communicate(), timeout=90)
                if proc.returncode == 0 and tmp_out.exists() and tmp_out.stat().st_size > 1024:
                    os.replace(tmp_out, final_out)
                    if audio_usable:
                        with contextlib.suppress(ValueError):
                            marker = _safe_child(root, Path(out_name).stem + ".audio", MARKER_RE)
                            marker.write_text("1")
                    _unlink_inside(root, vp.name, PART_V_RE)
                    if ap is not None:
                        _unlink_inside(root, ap.name, PART_A_RE)
                    log.info("dss recording segment saved %s (audio=%s)", out_name, audio_usable)
                    if self.webdav is not None and self.webdav.enabled:
                        self.webdav.enqueue(final_out)
                    if self.webdav is not None and self.webdav.enabled:
                        self.webdav.enqueue(final_out)
                else:
                    log.warning("dss recording remux failed %s rc=%s: %s", out_name, proc.returncode, (err or b"")[:200])
                    _unlink_inside(root, tmp_name, BUILDING_RE)
                    _unlink_inside(root, vp.name, PART_V_RE)
                    if ap is not None:
                        _unlink_inside(root, ap.name, PART_A_RE)
            except Exception as exc:  # noqa: BLE001
                log.warning("dss recording remux error %s: %s", out_name, exc)
                with contextlib.suppress(Exception):
                    _unlink_inside(root, tmp_name, BUILDING_RE)

    async def _run_janitor(self) -> None:
        while True:
            await asyncio.sleep(1800)
            with contextlib.suppress(Exception):
                cutoff = time.time() - RETENTION_MS / 1000
                files = sorted(
                    [p for p in self.rec_dir.iterdir() if p.is_file() and SAFE_FILE_RE.fullmatch(p.name)],
                    key=lambda p: p.stat().st_mtime,
                )
                for p in files:
                    if self.webdav is not None and self.webdav.enabled and p.name not in self.webdav.uploaded:
                        self.webdav.enqueue(p)
                        continue
                    too_old = p.stat().st_mtime < cutoff
                    low_disk = shutil.disk_usage(self.rec_dir).free < MIN_FREE_BYTES
                    if too_old or low_disk:
                        self.delete_file(p.name)
                        log.info("dss recording janitor removed %s (too_old=%s)", p.name, too_old)

    async def close(self) -> None:
        if self.webdav is not None:
            await self.webdav.close()
        for cid in list(self._tasks.keys()):
            with contextlib.suppress(Exception):
                await self.stop(cid)
        if self._remux_worker:
            self._remux_worker.cancel()
        if self._janitor:
            self._janitor.cancel()


manager = DssRecorderManager()
