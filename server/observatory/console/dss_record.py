"""Server-side background DSS recording (video + audio) independent of viewers.

Recordings run inside the server container, subscribing to the shared hubs
(RemoteHub when the in-school relay is online, local StreamHub/AudioHub fallback).
Adding a recording subscriber never creates an extra upstream camera pull per
viewer and keeps recording after the user closes the page or switches tabs.

Each task records 10-minute segments and remuxes to browser-playable MP4 via
ffmpeg in the background: 720p H.264 re-encoded with offline-friendly settings
(CRF 26 + hard maxrate 850k + AAC 32k) so archived video keeps 720p sharpness at
roughly 40-60 MB per 10-minute segment (~0.8 MB per 10 s) instead of live-stream
low-latency bitrates.
"""

from __future__ import annotations

import asyncio
import contextlib
import json
import logging
import os
import re
import shutil
import struct
import time
import urllib.parse
from pathlib import Path
from typing import Any, IO

from .dss import acquire_audio_hub, acquire_hub

log = logging.getLogger(__name__)

SEGMENT_SECONDS = 600.0  # 10 minutes per MP4
MAX_ACTIVE_RECORDERS = 8
MIN_FREE_BYTES = 3 * 1024 * 1024 * 1024  # stop new segments if <3 GB free
RETENTION_MS = 7 * 24 * 3600 * 1000  # auto-purge segments older than 7 days

VIDEO_STALL_RECONNECT_S = 12.0  # reconnect video when no media fragment arrives for 12 s
OUTAGE_ROLL_AFTER_S = 90.0  # close the current segment after a long outage so recorded media is saved
MAX_VIDEO_RECONNECT_BACKOFF_S = 8.0
# Reconnect split heuristic: cut a clean sub-segment only when it holds enough
# footage to be useful; tiny fragments are discarded when reacquiring.
RECONNECT_SPLIT_MIN_BYTES = 2048
RECONNECT_SPLIT_MIN_AGE_S = 3.0

PCM_BYTES_PER_SEC = 16000 * 2  # s16le mono 16kHz = 32,000 B/s
AUDIO_STALL_RECONNECT_S = 10.0  # reconnect audio independently after 10 s without PCM
AUDIO_GAP_FILL_AFTER_S = 3.0  # fill silence after 3 s audio outage to keep A/V in sync
# After an audio reconnect keep the freshest ~2 s of already-buffered PCM (bounded
# chunk count too) so reconnects do not punch a hole in the recording.
AUDIO_RECONNECT_KEEP_BYTES = 128_000
AUDIO_RECONNECT_KEEP_CHUNKS = 20
MIN_AUDIO_BYTES_FOR_TRACK = 16000  # >= 0.5 s of real PCM (excluding silence padding)
# Recorded audio is denoised on by default (highpass speech band + FFT denoise);
# captions do not read the archive track, so this never degrades live ASR.
RECORD_AUDIO_DENOISE_FILTER = "highpass=f=120,afftdn=nr=12:nf=-30,lowpass=f=7600"

SAFE_CID_RE = re.compile(r"^\d{4,12}(\$\d{1,3}){1,4}$")
# New human-friendly: 2026-12-27_20-05-30_1-301.mp4 (label percent-encoded; never contains raw '_')
SAFE_FILE_NEW_RE = re.compile(r"^(\d{4})-(\d{2})-(\d{2})_(\d{2})-(\d{2})-(\d{2})_([A-Za-z0-9%.-]+?)(?:_r(\d{1,2}))?\.mp4$")
# Legacy: 1798372271135_1000043-1-0-0.mp4
SAFE_FILE_OLD_RE = re.compile(r"^(\d{13})_(\d+-\d+-\d+-\d+)\.mp4$")
SAFE_FILE_RE = re.compile(
    r"^(?:\d{4}-\d{2}-\d{2}_\d{2}-\d{2}-\d{2}_[A-Za-z0-9%.-]+(?:_r\d{1,2})?|\d{13}_\d+-\d+-\d+-\d+)\.mp4$"
)
PART_V_RE = re.compile(r"^rec_\d{13}_[\d-]+\.video\.part$")
PART_A_RE = re.compile(r"^rec_\d{13}_[\d-]+\.audio\.part$")
BUILDING_RE = re.compile(r"^build_[\w%.\-]+\.building\.mp4$")
MARKER_RE = re.compile(r"^[\w%.\-]+\.audio$")

# Recording quality profiles: source quality pulled from DSS + archive encoding parameters.
# size_bps values are conservative real-world estimates for live UI previews.
QUALITY_PROFILES: dict[str, dict[str, Any]] = {
    "720p": {
        "label": "720p 省空间",
        "source_q": "mid",
        "scale": "scale=1280:-2:flags=lanczos,fps=12",
        "crf": "27",
        "maxrate": "700k",
        "video_bps": 620_000,
    },
    "1080p": {
        "label": "1080p 高清",
        "source_q": "hd",
        "scale": "scale=1920:-2:flags=lanczos,fps=15",
        "crf": "25",
        "maxrate": "1800k",
        "video_bps": 1_350_000,
    },
}
AUDIO_EST_BPS = 32_000
MIN_DURATION_S = 10
MAX_DURATION_S = 7 * 24 * 3600
MAX_SCHEDULE_AHEAD_S = 30 * 24 * 3600


def estimate_recording_bytes(quality: str, duration_s: float | None, with_audio: bool) -> int | None:
    """Estimate archived file size in bytes; None when duration is open-ended."""
    prof = QUALITY_PROFILES.get(quality) or QUALITY_PROFILES["720p"]
    if duration_s is None or duration_s <= 0:
        return None
    bps = prof["video_bps"] + (AUDIO_EST_BPS if with_audio else 0)
    return int(bps * duration_s / 8.0)


def _safe_label(label: str, cid: str) -> str:
    s = (label or "").strip()
    if not s or s == cid or re.search(r"\d{7}\$\d", s):
        s = "cam-" + cid.split("$", 1)[0]
    enc = urllib.parse.quote(s, safe="-")
    return enc[:80] or "camera"


def _pretty_name(start_ms: int, label: str, cid: str) -> str:
    t = time.localtime(start_ms / 1000.0)
    stamp = time.strftime("%Y-%m-%d_%H-%M-%S", t)
    return f"{stamp}_{_safe_label(label, cid)}.mp4"


def _cid_dash(cid: str) -> str:
    return cid.replace("$", "-")


def _dash_cid(tag: str) -> str:
    parts = tag.split("-")
    if len(parts) == 4 and all(p.isdigit() for p in parts):
        return f"{parts[0]}${parts[1]}${parts[2]}${parts[3]}"
    return tag


def _file_meta(name: str, lm: dict[str, str]) -> tuple[str, str, int]:
    """Return (cid, label, started_at_ms) for legacy or human-friendly MP4 names."""
    old = SAFE_FILE_OLD_RE.fullmatch(name)
    if old:
        ms = int(old.group(1))
        cid = _dash_cid(old.group(2))
        return cid, lm.get(cid) or cid, ms
    m = SAFE_FILE_NEW_RE.fullmatch(name)
    if m:
        y, mo, d, hh, mm, ss, raw_label, _suffix = m.groups()
        try:
            ts = round(time.mktime((int(y), int(mo), int(d), int(hh), int(mm), int(ss), 0, 0, -1)) * 1000)
        except (OverflowError, ValueError):
            ts = 0
        label = urllib.parse.unquote(raw_label)
        cid = next((c for c, v in lm.items() if v == label), "") or label
        return cid, label, ts
    return "", name, 0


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


def keep_recent_audio(
    q: asyncio.Queue[bytes],
    *,
    keep_bytes: int = AUDIO_RECONNECT_KEEP_BYTES,
    keep_chunks: int = AUDIO_RECONNECT_KEEP_CHUNKS,
) -> int:
    """Drop only the oldest PCM chunks on reconnect, keeping the freshest ~2s.

    Returns the number of chunks retained (0 when the queue was empty).
    """
    items: list[bytes] = []
    while True:
        try:
            item = q.get_nowait()
        except asyncio.QueueEmpty:
            break
        if item:
            items.append(item)
    kept: list[bytes] = []
    total = 0
    for chunk in reversed(items):
        if len(kept) >= keep_chunks:
            break
        if kept and total + len(chunk) > keep_bytes:
            break
        kept.append(chunk)
        total += len(chunk)
    for chunk in reversed(kept):
        with contextlib.suppress(asyncio.QueueFull):
            q.put_nowait(chunk)
    return len(kept)


def _strip_extra_init(chunk: bytes, has_header: bool) -> bytes:
    """Drop ftyp/moov boxes when an init header was already written this segment.

    An encoder restart pushes a fresh ftyp+moov mid-file; appending it verbatim
    corrupts non-fragmented MP4 remuxing and bloats the file. Keep mdat/moof only.
    """
    if not has_header:
        return chunk
    out = bytearray()
    pos = 0
    n = len(chunk)
    while pos + 8 <= n:
        size = struct.unpack_from(">I", chunk, pos)[0]
        typ = chunk[pos + 4 : pos + 8]
        hdr_len = 8
        if size == 1:
            if pos + 16 > n:
                break
            size = struct.unpack_from(">Q", chunk, pos + 8)[0]
            hdr_len = 16
        elif size == 0:
            size = n - pos
        if size < hdr_len or pos + size > n:
            # Partial or non-box tail: pass through unchanged so we never eat media data.
            return bytes(out) + chunk[pos:]
        if typ not in (b"ftyp", b"moov"):
            out += chunk[pos : pos + size]
        pos += size
    if pos < n:
        out += chunk[pos:]
    return bytes(out)


def _is_sync_fragment(chunk: bytes) -> bool:
    """True unless the first trun sample explicitly lacks the sync-sample flag (0x10000).

    Unknown/unparseable layouts return True so non-standard or synthetic fragments
    are never dropped.
    """
    moof = chunk.find(b"moof")
    if moof < 0:
        return True
    idx = chunk.find(b"trun", moof, min(len(chunk), moof + 8192))
    if idx < 8 or idx + 16 > len(chunk):
        return True
    flags = int.from_bytes(chunk[idx + 5 : idx + 8], "big")
    q = idx + 12  # skip 'trun' + version/flags + sample_count
    if flags & 0x000001:
        q += 4  # data_offset present
    if flags & 0x000004 and q + 4 <= len(chunk):  # first_sample_flags
        return not (struct.unpack_from(">I", chunk, q)[0] & 0x00010000)
    if flags & 0x000100 and q + 4 <= len(chunk):  # sample_flags per sample
        return not (struct.unpack_from(">I", chunk, q)[0] & 0x00010000)
    return True


def _extract_init(chunk: bytes) -> bytes:
    """Return the leading ftyp+moov boxes from an init packet (drop any trailing media)."""
    out = bytearray()
    pos = 0
    n = len(chunk)
    while pos + 8 <= n:
        size = struct.unpack_from(">I", chunk, pos)[0]
        typ = chunk[pos + 4 : pos + 8]
        hdr_len = 8
        if size == 1:
            if pos + 16 > n:
                break
            size = struct.unpack_from(">Q", chunk, pos + 8)[0]
            hdr_len = 16
        elif size == 0:
            size = n - pos
        if size < hdr_len or pos + size > n:
            break
        if typ in (b"ftyp", b"moov"):
            out += chunk[pos : pos + size]
        pos += size
        if typ == b"moov":
            break
    return bytes(out) if b"moov" in out else b""


class RecorderTask:
    def __init__(
        self,
        mgr: "DssRecorderManager",
        cid: str,
        label: str,
        quality: str = "720p",
        *,
        with_audio: bool = True,
        duration_s: int | None = None,
        start_at_ms: int | None = None,
        auto_started: bool = True,
    ) -> None:
        if not SAFE_CID_RE.fullmatch(cid):
            raise ValueError("invalid channel id")
        self.mgr = mgr
        self.cid = cid
        self.label = label
        if quality in ("mid", "720p"):
            quality = "720p"
        elif quality == "hd":
            quality = "1080p"
        self.quality = quality if quality in QUALITY_PROFILES else "720p"
        self.with_audio = bool(with_audio)
        self.duration_s = int(duration_s) if duration_s else None
        now_ms = int(time.time() * 1000)
        self.start_at_ms = int(start_at_ms) if start_at_ms else now_ms
        self.auto_started = auto_started
        self.record_started_at_ms = 0 if self.start_at_ms > now_ms + 1000 else now_ms
        self.deadline_at_ms = (
            self.record_started_at_ms + self.duration_s * 1000 if self.duration_s and self.record_started_at_ms else 0
        )
        self.started_at_ms = self.record_started_at_ms or self.start_at_ms
        self.stopping = False
        self.task: asyncio.Task[None] | None = None
        self.state = "scheduled" if self.start_at_ms > now_ms + 1000 else "starting"
        self.last_error = ""
        self.segments_done = 0
        self.last_segment_at_ms = 0
        # Output mp4 names this task produced (oldest first); lets the UI
        # link a finished card straight to its playable file(s) and show
        # "synthesizing" while a segment is still in the remux queue.
        self.output_files: list[str] = []
        self.pending_segments = 0

    def spec_dict(self) -> dict[str, Any]:
        """Persistent schedule descriptor (survives server/container restarts)."""
        return {
            "cid": self.cid,
            "label": self.label,
            "quality": self.quality,
            "with_audio": self.with_audio,
            "duration_s": self.duration_s,
            "start_at_ms": self.start_at_ms,
            "record_started_at_ms": self.record_started_at_ms,
            "auto_started": self.auto_started,
            "state": self.state,
            "started_at_ms": self.started_at_ms,
            "segments_done": self.segments_done,
            "last_error": self.last_error,
            "output_files": list(self.output_files[-20:]),
            "pending_segments": self.pending_segments,
        }

    def to_dict(self) -> dict[str, Any]:
        now_ms = int(time.time() * 1000)
        running = self.task is not None and not self.task.done()
        effective_dur: int | None = self.duration_s
        if self.duration_s and self.record_started_at_ms and self.deadline_at_ms:
            effective_dur = max(0, round((self.deadline_at_ms - self.record_started_at_ms) / 1000))
        return {
            "cid": self.cid,
            "label": self.label,
            "quality": self.quality,
            "quality_label": QUALITY_PROFILES[self.quality]["label"],
            "with_audio": self.with_audio,
            "duration_s": self.duration_s,
            "start_at_ms": self.start_at_ms,
            "record_started_at_ms": self.record_started_at_ms,
            "deadline_at_ms": self.deadline_at_ms,
            "scheduled": bool(running and self.state == "scheduled" and self.start_at_ms > now_ms + 1000),
            "remaining_s": max(0, round((self.deadline_at_ms - now_ms) / 1000)) if self.deadline_at_ms else None,
            "elapsed_s": max(0, round((now_ms - self.record_started_at_ms) / 1000)) if self.record_started_at_ms else 0,
            "estimated_bytes": estimate_recording_bytes(self.quality, effective_dur, self.with_audio),
            "started_at_ms": self.started_at_ms,
            "running": running,
            "state": self.state,
            "last_error": self.last_error,
            "segments_done": self.segments_done,
            "last_segment_at_ms": self.last_segment_at_ms,
            "output_files": list(self.output_files[-20:]),
            "pending_segments": self.pending_segments,
        }

    def _begin_actual_recording(self) -> None:
        now_ms = int(time.time() * 1000)
        self.record_started_at_ms = now_ms
        self.started_at_ms = now_ms
        self.deadline_at_ms = now_ms + self.duration_s * 1000 if self.duration_s else 0
        self.state = "starting"
        self.mgr._persist_schedule()

    def _names(self, start_ms: int) -> tuple[str, str, str]:
        dash = _cid_dash(self.cid)
        vn, an = f"rec_{start_ms}_{dash}.video.part", f"rec_{start_ms}_{dash}.audio.part"
        base = _pretty_name(start_ms, self.label, self.cid)[:-4]
        out_name = base + ".mp4"
        idx = 2
        while self.mgr._output_name_taken(out_name) and idx <= 20:
            out_name = f"{base}_r{idx}.mp4"
            idx += 1
        self.mgr._reserved_names.add(out_name)
        return vn, an, out_name

    async def run(self) -> None:
        settings = self.mgr.settings
        prof = QUALITY_PROFILES[self.quality]
        source_q = prof["source_q"]
        if self.state == "scheduled":
            try:
                while not self.stopping and int(time.time() * 1000) < self.start_at_ms:
                    self.state = "scheduled"
                    await asyncio.sleep(min(2.0, max(0.05, (self.start_at_ms - time.time() * 1000) / 1000.0)))
                if self.stopping:
                    return
                self._begin_actual_recording()
            except asyncio.CancelledError:
                raise
        vhub: Any = None
        vq: asyncio.Queue[bytes] | None = None
        ah: Any = None
        aq: asyncio.Queue[bytes] | None = None
        v_file: IO[bytes] | None = None
        a_file: IO[bytes] | None = None
        seg_start_ms = 0
        seg_vbytes = 0
        seg_pcm_real = 0  # real (non-silence) PCM bytes in this segment
        seg_started_mono = 0.0
        seg_vn = seg_an = seg_out_name = ""
        last_pcm_mono = time.monotonic()
        last_media_mono = time.monotonic()
        last_audio_retry_mono = 0.0
        next_v_retry_mono = 0.0
        header = b""
        pending_init = b""  # fresh moov received while still mid-segment (applied on next roll)
        awaiting_sync = True  # after any reconnect/encoder change, only resume on a keyframe
        seg_had_disconnect = False  # current segment saw an interruption -> verify on remux
        need_fresh_segment = False  # an open segment belongs to a previous encoder generation
        root = self.mgr.rec_dir

        async def _acquire_video() -> tuple[Any, asyncio.Queue[bytes]]:
            try:
                return await acquire_hub(self.cid, "mp4", source_q, settings, for_recording=True)
            except TypeError:
                return await acquire_hub(self.cid, "mp4", source_q, settings)

        async def drop_video() -> None:
            nonlocal vhub, vq
            if vhub is not None and vq is not None:
                with contextlib.suppress(Exception):
                    await vhub.remove_subscriber(vq)
            vhub, vq = None, None

        async def drop_audio() -> None:
            nonlocal ah, aq
            if ah is not None and aq is not None:
                with contextlib.suppress(Exception):
                    await ah.remove_subscriber(aq)
            ah, aq = None, None

        async def open_segment(now_m: float, init_override: bytes = b"") -> bool:
            nonlocal v_file, a_file, seg_start_ms, seg_vbytes, seg_pcm_real, seg_started_mono, header
            nonlocal seg_vn, seg_an, seg_out_name, seg_had_disconnect, need_fresh_segment
            if not self.mgr.check_disk_ok():
                self.state = "error"
                self.last_error = "磁盘剩余空间不足，暂停录制"
                return False
            init = init_override or header or (vhub.header if vhub is not None else b"") or b""
            if not init or v_file is not None:
                return False
            self.state = "recording"
            seg_start_ms = int(time.time() * 1000)
            seg_started_mono = now_m
            header = init
            seg_vn, seg_an, seg_out_name = self._names(seg_start_ms)
            v_file = _open_part_file(root, seg_vn, PART_V_RE)
            self.mgr._active_parts.add(seg_vn)
            a_file = _open_part_file(root, seg_an, PART_A_RE)
            v_file.write(init)
            seg_vbytes = len(init)
            seg_pcm_real = 0
            seg_had_disconnect = False
            need_fresh_segment = False
            return True

        async def close_segment(remux: bool = True, verify: bool = False) -> None:
            nonlocal v_file, a_file, seg_start_ms, seg_vbytes, seg_pcm_real
            nonlocal seg_vn, seg_an, seg_out_name, header, seg_had_disconnect
            for f in (v_file, a_file):
                if f is not None:
                    with contextlib.suppress(Exception):
                        f.close()
            if seg_vn:
                self.mgr._active_parts.discard(seg_vn)
            v_file = a_file = None
            if seg_start_ms:
                vp = _safe_child(root, seg_vn, PART_V_RE)
                ap = _safe_child(root, seg_an, PART_A_RE)
                if vp.exists() and seg_vbytes > 1024 and remux:
                    self.mgr._segment_quality[seg_out_name] = self.quality
                    if verify or seg_had_disconnect:
                        self.mgr._segment_verify_full[seg_out_name] = True
                    self.pending_segments += 1
                    if seg_out_name not in self.output_files:
                        self.output_files.append(seg_out_name)
                    self.mgr._persist_schedule()
                    self.mgr._enqueue_remux(
                        vp, ap if ap.exists() else None, seg_out_name, self.cid, seg_pcm_real >= MIN_AUDIO_BYTES_FOR_TRACK
                    )
                else:
                    _unlink_inside(root, seg_vn, PART_V_RE)
                    _unlink_inside(root, seg_an, PART_A_RE)
                    if remux:
                        self.mgr.segments_note(self.cid)
            seg_vbytes = 0
            seg_pcm_real = 0
            seg_start_ms = 0
            seg_vn = seg_an = seg_out_name = ""
            seg_had_disconnect = False
            # Keep `header` only if we are continuing on the same live init; callers
            # that roll due to a new encoder supply init_override on the next open.
            if remux:
                header = ""

        async def disconnect_video(reason: str) -> None:
            nonlocal next_v_retry_mono, last_media_mono, seg_had_disconnect, need_fresh_segment
            now_m = time.monotonic()
            # Never let fragments from the next encoder generation get appended to
            # the previous generation's moov: cut a clean sub-segment if it already
            # holds meaningful footage; tiny ones are discarded when reacquiring.
            if v_file is not None:
                seg_had_disconnect = True
                if seg_vbytes > RECONNECT_SPLIT_MIN_BYTES and (now_m - seg_started_mono) >= RECONNECT_SPLIT_MIN_AGE_S:
                    await close_segment(remux=True)
            need_fresh_segment = True
            log.info("dss recorder video interrupted cid=%s (%s); reconnecting", self.cid, reason)
            await drop_video()
            next_v_retry_mono = now_m + 1.0
            last_media_mono = now_m

        try:
            try:
                vhub, vq = await _acquire_video()
            except Exception as exc:  # noqa: BLE001
                log.warning("dss recorder initial video acquire failed cid=%s: %s", self.cid, exc)
                next_v_retry_mono = time.monotonic() + 4.0
            if self.with_audio:
                try:
                    ah, aq = await acquire_audio_hub(self.cid, settings)
                    last_pcm_mono = time.monotonic()
                except Exception as exc:  # noqa: BLE001
                    log.warning("dss recorder initial audio acquire failed cid=%s: %s", self.cid, exc)

            while not self.stopping:
                now_wall_ms = int(time.time() * 1000)
                if self.deadline_at_ms and now_wall_ms >= self.deadline_at_ms:
                    log.info("dss recorder reached duration limit cid=%s duration_s=%s", self.cid, self.duration_s)
                    self.state = "done"
                    break
                now_m = time.monotonic()

                data: bytes | None = None
                disconnected = False
                if vq is None:
                    if now_m >= next_v_retry_mono:
                        try:
                            vhub, vq = await _acquire_video()
                            if v_file is not None:
                                # Reconnected: close the old generation segment so the
                                # fresh encoder always writes into a new moov/file.
                                await close_segment(remux=True, verify=True)
                            need_fresh_segment = False
                            awaiting_sync = True
                            last_media_mono = time.monotonic()
                            next_v_retry_mono = time.monotonic() + MAX_VIDEO_RECONNECT_BACKOFF_S
                            if self.last_error.startswith("视频流暂不可用"):
                                self.last_error = ""
                        except Exception as exc:  # noqa: BLE001
                            next_v_retry_mono = time.monotonic() + MAX_VIDEO_RECONNECT_BACKOFF_S
                            self.last_error = f"视频流暂不可用，持续重连中：{exc}"[:200]
                            log.debug("dss recorder video acquire retry failed cid=%s: %s", self.cid, exc)
                    if vq is None:
                        await asyncio.sleep(0.25)
                elif seg_start_ms and now_m - seg_started_mono >= SEGMENT_SECONDS and seg_vbytes > 1024:
                    # Scheduled 10-minute rotation. Fresh encoder init (if one arrived
                    # mid-segment) applies cleanly to the new segment.
                    next_init = pending_init
                    pending_init = b""
                    carry_init = next_init or header
                    await close_segment(remux=True)
                    header = carry_init
                    awaiting_sync = True
                    with contextlib.suppress(TimeoutError):
                        data = await asyncio.wait_for(vq.get(), timeout=0.2)
                else:
                    try:
                        data = await asyncio.wait_for(vq.get(), timeout=0.25)
                    except TimeoutError:
                        data = None

                now_m = time.monotonic()
                if data == b"":
                    disconnected = True
                elif data:
                    is_init = b"moov" in data[:512]
                    if is_init:
                        init_bytes = _extract_init(data) or data
                        if v_file is None:
                            header = init_bytes
                            open_ok = await open_segment(now_m, init_override=init_bytes)
                            awaiting_sync = True
                            if not open_ok:
                                disconnected = True
                        elif init_bytes != header or need_fresh_segment:
                            # Encoder restarted/reconfigured or we reconnected: close
                            # the current segment cleanly and roll a new one with the
                            # new moov (never append new generation into old moov).
                            await close_segment(remux=True, verify=True)
                            header = init_bytes
                            awaiting_sync = True
                            open_ok = await open_segment(now_m, init_override=init_bytes)
                            if not open_ok:
                                disconnected = True
                        # Identical init pushed to a fresh recording subscriber is already
                        # written into its segment header — never re-append it.
                    elif v_file is None:
                        # Late fragment before any init was observed: open from hub header.
                        if await open_segment(now_m):
                            awaiting_sync = True
                    if v_file is not None and not disconnected:
                        if awaiting_sync and not is_init and not _is_sync_fragment(data):
                            # Skip non-keyframe fragments after a reconnect so decoding
                            # never starts mid-GOP (avoids corrupt macroblocks / remux errors).
                            pass
                        elif not is_init and data != header:
                            body = _strip_extra_init(data, has_header=True)
                            if body:
                                v_file.write(body)
                                seg_vbytes += len(body)
                                last_media_mono = now_m
                                awaiting_sync = False
                elif vq is not None and (now_m - last_media_mono) >= VIDEO_STALL_RECONNECT_S:
                    disconnected = True

                # Long outage: after 90s without video, flush the segment so recorded
                # footage is synthesized promptly instead of held hostage by an offline camera.
                if v_file is not None and vq is None and (now_m - last_media_mono) >= OUTAGE_ROLL_AFTER_S:
                    await close_segment(remux=True)

                if disconnected and vq is not None:
                    await disconnect_video("end marker or media stall")

                # Drain audio into the current segment and keep audio wall-clock aligned.
                # Note: b"" on the audio queue is an AudioHub "silent right now" heartbeat
                # (NOT a disconnect), so never reconnect on it — only on real PCM stall.
                now_m = time.monotonic()
                if aq is not None:
                    pcm_batch: list[bytes] = []
                    for _ in range(512):
                        try:
                            pcm = aq.get_nowait()
                        except asyncio.QueueEmpty:
                            break
                        if pcm:
                            pcm_batch.append(pcm)
                            last_pcm_mono = now_m
                    if a_file is not None and seg_start_ms:
                        for pcm in pcm_batch:
                            a_file.write(pcm)
                            seg_pcm_real += len(pcm)
                        # Fill silence for audio outages so later speech never shifts earlier.
                        target_a_bytes = int(max(0.0, now_m - seg_started_mono) * PCM_BYTES_PER_SEC)
                        if (now_m - last_pcm_mono) >= AUDIO_GAP_FILL_AFTER_S and a_file.tell() < target_a_bytes:
                            pad = min(target_a_bytes - a_file.tell(), int(5 * PCM_BYTES_PER_SEC))
                            a_file.write(b"\x00" * pad)

                # Audio independent watchdog: real PCM has not arrived for 10s.
                audio_stalled = self.with_audio and (now_m - last_pcm_mono) >= AUDIO_STALL_RECONNECT_S
                if audio_stalled and now_m - last_audio_retry_mono >= 5.0:
                    last_audio_retry_mono = now_m
                    log.info("dss recorder reconnecting audio cid=%s (PCM stalled >=%.0fs)", self.cid, AUDIO_STALL_RECONNECT_S)
                    await drop_audio()
                    try:
                        ah, aq = await acquire_audio_hub(self.cid, settings)
                        if aq is not None:
                            keep_recent_audio(aq)
                    except Exception as exc:  # noqa: BLE001
                        log.debug("dss recorder audio acquire retry failed cid=%s: %s", self.cid, exc)
        except asyncio.CancelledError:
            raise
        except Exception as exc:  # noqa: BLE001
            self.state = "error"
            self.last_error = str(exc)[:200]
            log.warning("dss recorder task %s stopped with error: %s", self.cid, exc)
        finally:
            await close_segment(remux=True)
            await drop_video()
            await drop_audio()
            self.mgr.segments_note(self.cid)


class DssRecorderManager:
    def __init__(self) -> None:
        self.settings: Any = None
        self.rec_dir = Path("/data/dss-recordings")
        self._tasks: dict[str, RecorderTask] = {}
        self._remux_queue: asyncio.Queue[tuple[Path, Path | None, str, str, bool | None]] | None = None
        self._remux_worker: asyncio.Task[None] | None = None
        self._janitor: asyncio.Task[None] | None = None
        self._auto_recover_task: asyncio.Task[None] | None = None
        self._active_parts: set[str] = set()
        self._remux_pending: set[str] = set()
        self._part_out_names: dict[str, str] = {}
        self._recover_attempts: dict[str, tuple[int, float]] = {}
        self._labels: dict[str, str] = {}
        self._reserved_names: set[str] = set()
        self._segment_quality: dict[str, str] = {}
        # Segments cut due to a disconnect/reconnect get strict decode verification.
        self._segment_verify_full: dict[str, bool] = {}
        self._init_done = False
        self.webdav: Any = None

    def _schedule_path(self) -> Path:
        return self.rec_dir / "schedule.json"

    def _persist_schedule(self) -> None:
        # Persist live tasks so restarts resume them, plus finished
        # done/error records so completed recordings stay listed after a
        # deploy/restart until dismissed.
        specs = [t.spec_dict() for t in self._tasks.values() if (t.task is not None and not t.task.done()) or t.state in ("done", "error")]
        tmp = self.rec_dir / "schedule.json.tmp"
        try:
            tmp.write_text(json.dumps({"tasks": specs}, ensure_ascii=False, indent=2), encoding="utf-8")
            os.replace(tmp, self._schedule_path())
        except Exception as exc:  # noqa: BLE001
            log.warning("dss recorder schedule persist failed: %s", exc)

    def _restore_schedules(self) -> None:
        path = self._schedule_path()
        if not path.is_file():
            return
        try:
            data = json.loads(path.read_text(encoding="utf-8"))
        except Exception as exc:  # noqa: BLE001
            log.warning("dss recorder schedule read failed: %s", exc)
            return
        now_ms = int(time.time() * 1000)
        for spec in (data or {}).get("tasks") or []:
            with contextlib.suppress(Exception):
                if not isinstance(spec, dict):
                    continue
                cid = str(spec.get("cid") or "")
                dur = int(spec["duration_s"]) if spec.get("duration_s") else None
                rec_start = int(spec.get("record_started_at_ms") or 0)
                orig_deadline = rec_start + dur * 1000 if (rec_start and dur) else 0
                if not SAFE_CID_RE.fullmatch(cid):
                    continue
                if spec.get("state") in ("done", "error"):
                    # Restore a finished record as history (no runner) so it
                    # stays visible in the 已完成 list until dismissed.
                    task = RecorderTask(
                        self,
                        cid,
                        str(spec.get("label") or cid),
                        str(spec.get("quality") or "720p"),
                        with_audio=bool(spec.get("with_audio", True)),
                        duration_s=dur,
                        start_at_ms=int(spec.get("start_at_ms") or now_ms),
                        auto_started=True,
                    )
                    task.record_started_at_ms = rec_start
                    task.deadline_at_ms = orig_deadline
                    task.started_at_ms = int(spec.get("started_at_ms") or rec_start or task.start_at_ms)
                    task.state = str(spec["state"])
                    task.segments_done = int(spec.get("segments_done") or 0)
                    task.last_error = str(spec.get("last_error") or "")
                    _ofs = spec.get("output_files") or []
                    task.output_files = [str(x) for x in _ofs if isinstance(x, str)][-20:]
                    task.pending_segments = int(spec.get("pending_segments") or 0)
                    self._tasks[cid] = task
                    continue
                if orig_deadline and orig_deadline <= now_ms + 2000:
                    # Legacy specs (written before finished records were
                    # persisted) whose deadline passed while the server was
                    # down: restore as a done record instead of dropping, so
                    # naturally-finished recordings stay listed after restart.
                    task = RecorderTask(
                        self,
                        cid,
                        str(spec.get("label") or cid),
                        str(spec.get("quality") or "720p"),
                        with_audio=bool(spec.get("with_audio", True)),
                        duration_s=dur,
                        start_at_ms=int(spec.get("start_at_ms") or now_ms),
                        auto_started=True,
                    )
                    task.record_started_at_ms = rec_start
                    task.deadline_at_ms = orig_deadline
                    task.started_at_ms = rec_start or task.start_at_ms
                    task.state = "done"
                    task.segments_done = int(spec.get("segments_done") or 0)
                    task.last_error = str(spec.get("last_error") or "")
                    _ofs = spec.get("output_files") or []
                    task.output_files = [str(x) for x in _ofs if isinstance(x, str)][-20:]
                    task.pending_segments = int(spec.get("pending_segments") or 0)
                    self._tasks[cid] = task
                    continue
                task = RecorderTask(
                    self,
                    cid,
                    str(spec.get("label") or cid),
                    str(spec.get("quality") or "720p"),
                    with_audio=bool(spec.get("with_audio", True)),
                    duration_s=dur,
                    start_at_ms=int(spec.get("start_at_ms") or now_ms),
                    auto_started=True,
                )
                if rec_start and (task.start_at_ms <= now_ms):
                    # Resume a previously running task without extending its deadline.
                    task.record_started_at_ms = rec_start
                    task.deadline_at_ms = orig_deadline
                    task.started_at_ms = now_ms
                    task.state = "starting"
                self._tasks[cid] = task
                task.task = asyncio.create_task(task.run(), name=f"dss-rec-{cid}")
        self._persist_schedule()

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
            self._auto_recover_task = asyncio.create_task(self._auto_recover_loop(), name="dss-rec-autorecover")
            self._restore_schedules()
            self.recover_unfinished_segments(min_age_s=0.0)

    def _output_name_taken(self, name: str) -> bool:
        return name in self._reserved_names or (self.rec_dir / name).exists()

    def segments_note(self, cid: str) -> None:
        task = self._tasks.get(cid)
        if task is not None:
            task.segments_done += 1
            task.last_segment_at_ms = int(time.time() * 1000)
            # Persist immediately so a restart/deploy mid-recording (or a
            # crash before the task's done-callback runs) doesn't lose the
            # finished record — the segment count/labels survive too.
            if task.state in ("done", "error") or task.record_started_at_ms:
                self._persist_schedule()

    def segment_finished(self, out_name: str, ok: bool) -> None:
        """Remux worker outcome for one segment produced by a still-known task."""
        stem = Path(out_name).stem
        for task in self._tasks.values():
            if out_name in task.output_files:
                if task.pending_segments > 0:
                    task.pending_segments -= 1
                if not ok:
                    task.last_error = f"合成失败：{out_name}"
                task.last_segment_at_ms = int(time.time() * 1000)
                if task.state in ("done", "error") or task.record_started_at_ms:
                    self._persist_schedule()
                return
        # Fallback for legacy restores whose output list is unknown: match
        # by the cid encoded in the pretty filename so pending still drains.
        cid, _label, _ms = _file_meta(out_name, {})
        for task in self._tasks.values():
            if task.pending_segments > 0 and task.cid == cid:
                task.pending_segments -= 1
                if not ok:
                    task.last_error = f"合成失败：{stem}"
                break

    @property
    def online_count(self) -> int:
        return sum(1 for t in self._tasks.values() if t.task and not t.task.done())

    def check_disk_ok(self) -> bool:
        try:
            return shutil.disk_usage(self.rec_dir).free >= MIN_FREE_BYTES
        except Exception:  # noqa: BLE001
            return True

    def start(
        self,
        cid: str,
        label: str,
        quality: str = "720p",
        *,
        with_audio: bool = True,
        duration_s: int | None = None,
        start_at_ms: int | None = None,
    ) -> RecorderTask:
        if not SAFE_CID_RE.fullmatch(cid):
            raise ValueError("通道 ID 不合法")
        existing = self._tasks.get(cid)
        if existing and existing.task and not existing.task.done():
            raise RuntimeError("该通道已在录制或预约中，请先停止再重新设置")
        # A lingering finished record for this channel is replaced by the
        # new recording instead of blocking it.
        if existing is not None:
            self._tasks.pop(cid, None)
        if self.online_count >= MAX_ACTIVE_RECORDERS:
            raise RuntimeError(f"同时录制数已达上限（{MAX_ACTIVE_RECORDERS} 路）")
        if not self.check_disk_ok():
            raise RuntimeError("服务器磁盘空间不足，无法开始录制")
        now_ms = int(time.time() * 1000)
        if start_at_ms is not None and start_at_ms < now_ms - 60_000:
            raise ValueError("预约开始时间不能早于当前时间")
        if start_at_ms is not None and start_at_ms > now_ms + int(MAX_SCHEDULE_AHEAD_S * 1000):
            raise ValueError("预约开始时间最多提前 30 天")
        if duration_s is not None:
            if duration_s < MIN_DURATION_S or duration_s > MAX_DURATION_S:
                raise ValueError("录制时长需在 10 秒到 7 天之间，或选择不限时长")
        task = RecorderTask(
            self,
            cid,
            label,
            quality,
            with_audio=with_audio,
            duration_s=duration_s,
            start_at_ms=start_at_ms,
        )
        self._tasks[cid] = task
        task.task = asyncio.create_task(task.run(), name=f"dss-rec-{cid}")
        task.task.add_done_callback(lambda _t, c=cid, ref=task: self._on_task_done(c, ref))
        self._persist_schedule()
        return task

    def _on_task_done(self, cid: str, task: RecorderTask) -> None:
        # Every finished task (natural duration reached, manual stop, or
        # error) stays in the registry as a visible "done"/"error" record
        # until the user dismisses it, instead of vanishing silently.
        # Cancelled scheduled waits that never recorded are the exception.
        if self._tasks.get(cid) is not task:
            return
        if task.state == "scheduled" and not task.record_started_at_ms:
            self._tasks.pop(cid, None)
        elif task.state not in ("done", "error"):
            task.state = "done"
        self._persist_schedule()

    async def stop(self, cid: str) -> bool:
        task = self._tasks.get(cid)
        if task is None:
            return False
        task.stopping = True
        if task.task is not None:
            task.task.cancel()
            with contextlib.suppress(asyncio.CancelledError, Exception):
                await asyncio.wait_for(task.task, timeout=10.0)
        # Keep the finished record visible (see _on_task_done); only a
        # not-yet-started scheduled wait is dropped entirely.
        if task.state == "scheduled" and not task.record_started_at_ms:
            self._tasks.pop(cid, None)
        elif task.state not in ("done", "error"):
            task.state = "done"
        self._persist_schedule()
        return True

    def list_tasks(self) -> list[dict[str, Any]]:
        out = []
        for t in list(self._tasks.values()):
            d = t.to_dict()
            # Include naturally finished tasks (done/error) so completed
            # recordings stay visible until dismissed; stop() removes its
            # own task, dismissed ones are dropped from the registry.
            if d["running"] or d["state"] in ("done", "error"):
                out.append(d)
        out.sort(key=lambda x: (0 if x["running"] and not x["scheduled"] else 1 if x["running"] else 2, x["start_at_ms"]))
        return out

    def dismiss(self, cid: str) -> bool:
        """Remove a finished/error task record from the list (no-op if running)."""
        task = self._tasks.get(cid)
        if task is None:
            return False
        if task.task is not None and not task.task.done():
            return False
        self._tasks.pop(cid, None)
        self._persist_schedule()
        return True

    def storage_info(self) -> dict[str, Any]:
        try:
            du = shutil.disk_usage(self.rec_dir)
            free, total = int(du.free), int(du.total)
        except Exception:  # noqa: BLE001
            free, total = 0, 0
        local_bytes = sum(int(f["size_bytes"]) for f in self.list_files() if not f.get("webdav") or self.resolve_file(f["name"]))
        wd_status: dict[str, Any] = {}
        if self.webdav is not None:
            _st = getattr(self.webdav, "status", {}) or {}
            wd_status = {
                "running": bool(_st.get("running")),
                "pending": int(_st.get("pending") or 0),
                "upload_file": str(_st.get("upload_file") or ""),
                "upload_percent": int(_st.get("upload_percent") or 0),
                "upload_sent_bytes": int(_st.get("upload_sent_bytes") or 0),
                "upload_total_bytes": int(_st.get("upload_total_bytes") or 0),
                "queued_files": [str(x) for x in (_st.get("queued_files") or [])],
                "last_error": str(_st.get("last_error") or ""),
                "uploaded_count": len(getattr(self.webdav, "uploaded", {}) or {}),
            }
        return {
            "free_bytes": free,
            "total_bytes": total,
            "local_recordings_bytes": local_bytes,
            "webdav_enabled": bool(self.webdav is not None and self.webdav.enabled),
            "webdav_status": wd_status,
            "profiles": {
                k: {"label": v["label"], "video_bps": v["video_bps"]} for k, v in QUALITY_PROFILES.items()
            },
        }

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
                cid, label, start_ms = _file_meta(p.name, lm)
                if not label or label == p.name:
                    label = lm.get(cid) or cid
                has_a = False
                with contextlib.suppress(ValueError):
                    has_a = _safe_child(self.rec_dir, Path(p.name).stem + ".audio", MARKER_RE).exists()
                files.append({
                    "name": p.name,
                    "cid": cid,
                    "label": label,
                    "started_at_ms": start_ms or int(st.st_mtime * 1000),
                    "size_bytes": st.st_size,
                    "has_audio": has_a,
                    "complete": True,
                })
        local_by_name = {f["name"]: f for f in files}
        # Overlay live upload state so the UI can show a progress bar on the
        # exact file card being uploaded / waiting in queue.
        if self.webdav is not None:
            st = getattr(self.webdav, "status", {}) or {}
            up_file = str(st.get("upload_file") or "")
            queued = {str(x) for x in (st.get("queued_files") or [])}
            for f in files:
                if f["name"] == up_file and up_file:
                    f["upload_state"] = "uploading"
                    f["upload_percent"] = int(st.get("upload_percent") or 0)
                    f["upload_sent_bytes"] = int(st.get("upload_sent_bytes") or 0)
                elif f["name"] in queued:
                    f["upload_state"] = "queued"
                    f["upload_percent"] = 0
        if self.webdav is not None:
            for w in self.webdav.remote_files():
                name = str(w.get("name") or "")
                if not SAFE_FILE_RE.fullmatch(name):
                    continue
                cid, label, start_ms = _file_meta(name, lm)
                existing = local_by_name.get(name)
                if existing is not None:
                    existing["webdav"] = True
                    if "has_audio" in w:
                        existing["has_audio"] = bool(w["has_audio"])
                    continue
                has_a_remote = False
                with contextlib.suppress(ValueError):
                    has_a_remote = _safe_child(self.rec_dir, Path(name).stem + ".audio", MARKER_RE).exists()
                files.append(
                    {
                        "name": name,
                        "cid": cid,
                        "label": lm.get(cid) or label,
                        "started_at_ms": start_ms or int(w.get("started_at_ms") or 0),
                        "size_bytes": int(w.get("size_bytes") or 0),
                        "has_audio": bool(w.get("has_audio", has_a_remote)),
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

    def _enqueue_remux(
        self, vp: Path, ap: Path | None, out_name: str, label: str, has_real_audio: bool | None = None
    ) -> None:
        if self._remux_queue is None:
            return
        self._remux_pending.add(vp.name)
        self._remux_queue.put_nowait((vp, ap, out_name, label, has_real_audio))

    def _archive_cmd(
        self,
        ffmpeg: str,
        vp: Path,
        ap: Path | None,
        audio_usable: bool,
        tmp_out: Path,
        quality: str = "720p",
        *,
        copy_video: bool = True,
        rebuild_timestamps: bool = False,
        fast: bool = True,
    ) -> list[str]:
        """Archive a segment. Default is lossless stream copy (seconds, ~0% CPU).

        Only the fallback path re-encodes with libx264 ultrafast (never medium,
        which once saturated all container cores and starved live streaming).
        """
        prof = QUALITY_PROFILES.get(quality) or QUALITY_PROFILES["720p"]
        fps = "15" if quality == "1080p" else "12"
        scale = prof["scale"]
        crf = prof["crf"]
        maxrate = prof["maxrate"]
        gop = "30" if quality == "1080p" else "24"
        cmd = [
            ffmpeg, "-nostdin", "-hide_banner", "-loglevel", "error", "-y",
            "-fflags", "+genpts+discardcorrupt", "-err_detect", "ignore_err",
            "-i", str(vp),
        ]
        if audio_usable and ap is not None:
            cmd += ["-f", "s16le", "-ar", "16000", "-ac", "1", "-i", str(ap)]
        cmd += ["-map", "0:v:0"]
        if copy_video:
            cmd += ["-c:v", "copy"]
        else:
            preset = "ultrafast"
            if rebuild_timestamps:
                # Rebuild timestamps purely from decoded frame count: immune to moof
                # sequence/time jumps from an interrupted RTSP stream.
                w = 1920 if quality == "1080p" else 1280
                scale = f"setpts=N/({fps}*TB),scale={w}:-2:flags=fast_bilinear,fps={fps}"
            cmd += [
                "-vf", scale,
                "-fps_mode", "cfr",
                "-r", fps,
                "-c:v", "libx264", "-preset", preset, "-profile:v", "high",
                "-crf", crf, "-maxrate", maxrate, "-bufsize", maxrate,
                "-g", gop, "-keyint_min", "12", "-sc_threshold", "0",
                "-threads", "1", "-pix_fmt", "yuv420p",
            ]
        if audio_usable and ap is not None:
            # Denoise recorded audio by default (speech band highpass + spectral denoise),
            # with apad+shortest keeping audio/video duration aligned.
            cmd += [
                "-map", "1:a:0", "-af", f"{RECORD_AUDIO_DENOISE_FILTER},apad",
                "-c:a", "aac", "-b:a", "32k", "-ar", "16000", "-shortest",
            ]
        cmd += ["-movflags", "+faststart", str(tmp_out)]
        return [str(a) for a in cmd]

    async def _encode_segment_once(
        self,
        ffmpeg: str,
        cmd: list[str],
        tmp_out: Path,
        timeout: float = 180.0,
    ) -> tuple[bool, bytes]:
        proc: asyncio.subprocess.Process | None = None
        try:
            with contextlib.suppress(FileNotFoundError):
                tmp_out.unlink()
            proc = await asyncio.create_subprocess_exec(
                *cmd, stdout=asyncio.subprocess.DEVNULL, stderr=asyncio.subprocess.PIPE
            )
            _, err = await asyncio.wait_for(proc.communicate(), timeout=timeout)
            ok = proc.returncode == 0 and tmp_out.exists() and tmp_out.stat().st_size > 1024
            return ok, (err or b"")[:240]
        except Exception as exc:  # noqa: BLE001
            msg = str(exc) or type(exc).__name__
            return False, msg[:240].encode()
        finally:
            # Never leave an orphan ffmpeg running after timeout or cancellation.
            if proc is not None and proc.returncode is None:
                with contextlib.suppress(Exception):
                    proc.kill()
                with contextlib.suppress(Exception):
                    await asyncio.wait_for(proc.wait(), timeout=10)

    async def _verify_remux_output(
        self,
        ffmpeg: str,
        path: Path,
        *,
        min_frames: int = 10,
        timeout: float = 60.0,
    ) -> bool:
        """Decode the produced MP4 to null with ffmpeg and require valid frames.

        The container has ffmpeg but no ffprobe; ``-progress pipe:1`` reports the
        decoded frame count and ``-loglevel error`` surfaces corrupt streams.
        """
        if not path.exists() or path.stat().st_size <= 1024:
            return False
        cmd = [
            ffmpeg, "-nostdin", "-hide_banner", "-loglevel", "error",
            "-progress", "pipe:1", "-nostats",
            "-i", str(path), "-map", "0:v:0", "-an", "-f", "null", "-",
        ]
        proc: asyncio.subprocess.Process | None = None
        try:
            proc = await asyncio.create_subprocess_exec(
                *cmd, stdout=asyncio.subprocess.PIPE, stderr=asyncio.subprocess.PIPE
            )
            out, err = await asyncio.wait_for(proc.communicate(), timeout=timeout)
            if proc.returncode != 0:
                return False
            if (err or b"").strip():
                return False
            frames = 0
            for line in (out or b"").splitlines():
                if line.startswith(b"frame="):
                    with contextlib.suppress(ValueError):
                        frames = int(line.split(b"=", 1)[1].strip())
            return frames >= min_frames
        except Exception:  # noqa: BLE001
            return False
        finally:
            if proc is not None and proc.returncode is None:
                with contextlib.suppress(Exception):
                    proc.kill()
                with contextlib.suppress(Exception):
                    await asyncio.wait_for(proc.wait(), timeout=10)

    async def _run_remux_worker(self) -> None:
        assert self._remux_queue is not None
        ffmpeg = shutil.which("ffmpeg") or "ffmpeg"
        while True:
            vp, ap, out_name, _label, has_real_audio = await self._remux_queue.get()
            try:
                ok = await self._remux_item(ffmpeg, vp, ap, out_name, has_real_audio)
                if ok:
                    self._recover_attempts.pop(vp.name, None)
                else:
                    count, _ = self._recover_attempts.get(vp.name, (0, 0.0))
                    backoff = min(1800.0, 60.0 * (2 ** min(count, 5)))
                    self._recover_attempts[vp.name] = (count + 1, time.time() + backoff)
            finally:
                self._remux_pending.discard(vp.name)
                self._remux_queue.task_done()

    async def _remux_item(
        self,
        ffmpeg: str,
        vp: Path,
        ap: Path | None,
        out_name: str,
        has_real_audio: bool | None,
        *,
        clear_error: bool = True,
    ) -> bool:
        stem = Path(out_name).stem
        tmp_name = "build_" + stem + ".building.mp4"
        try:
            tmp_out = _safe_child(self.rec_dir, tmp_name, BUILDING_RE)
            final_out = _safe_child(self.rec_dir, out_name, SAFE_FILE_RE)
        except ValueError:
            return False
        if not vp.exists():
            return False
        audio_usable = False
        if has_real_audio is not False and ap is not None and ap.exists() and ap.stat().st_size >= MIN_AUDIO_BYTES_FOR_TRACK:
            audio_usable = True
        quality = self._segment_quality.get(out_name, "720p")
        # (with_audio, copy_video, rebuild_ts):
        # 1) stream copy + audio, 2) stream copy video-only (audio corrupt must never block video),
        # 3) low-cost ultrafast single-thread re-encode with rebuilt timestamps (fallback only).
        attempts: list[tuple[bool, bool, bool]] = []
        if audio_usable:
            attempts.append((True, True, False))
            # Rebuilding video timestamps (corrupt moof/DTS) must still keep audio
            # before dropping the track; audio-only failure then uses video-only.
            attempts.append((True, False, True))
            attempts.append((False, True, False))
        else:
            attempts.append((False, True, False))
        attempts.append((False, False, True))

        last_err = b""
        for with_audio, copy_video, rebuild_ts in attempts:
            if not with_audio:
                log.info("dss recording remux attempt without audio for %s", out_name)
            cmd = self._archive_cmd(
                ffmpeg, vp, ap, with_audio, tmp_out,
                quality=quality, copy_video=copy_video, rebuild_timestamps=rebuild_ts,
            )
            ok, err = await self._encode_segment_once(ffmpeg, cmd, tmp_out, timeout=60.0 if copy_video else 180.0)
            last_err = err or last_err
            if ok and copy_video and self._segment_verify_full.get(out_name):
                verified = await self._verify_remux_output(ffmpeg, tmp_out)
                if not verified:
                    ok = False
                    last_err = b"remux verification failed"
                    log.warning("dss recording remux verification failed for %s; trying fallback", out_name)
            if ok:
                audio_usable = with_audio
                os.replace(tmp_out, final_out)
                self._segment_verify_full.pop(out_name, None)
                with contextlib.suppress(ValueError):
                    marker = _safe_child(self.rec_dir, Path(out_name).stem + ".audio", MARKER_RE)
                    if audio_usable:
                        marker.write_text("1")
                    else:
                        marker.unlink(missing_ok=True)
                _unlink_inside(self.rec_dir, vp.name, PART_V_RE)
                if ap is not None:
                    _unlink_inside(self.rec_dir, ap.name, PART_A_RE)
                log.info(
                    "dss recording segment saved %s (audio=%s size_mb=%.1f)",
                    out_name, audio_usable, final_out.stat().st_size / 1048576,
                )
                self.segment_finished(out_name, True)
                if clear_error:
                    for t in self._tasks.values():
                        if out_name in t.output_files and t.last_error.startswith("合成失败"):
                            t.last_error = ""
                if self.webdav is not None and self.webdav.enabled:
                    self.webdav.enqueue(final_out)
                return True

        log.warning("dss recording remux failed all attempts %s: %s", out_name, last_err)
        self.segment_finished(out_name, False)
        with contextlib.suppress(Exception):
            _unlink_inside(self.rec_dir, tmp_name, BUILDING_RE)
        # CRITICAL: never delete vp/ap on failure — keep the .part source for retry.
        return False

    def _recovery_out_name(self, vp: Path, ms: int, cid: str, label: str) -> str:
        """Deterministic per-.part output name: retries never mint new _r2 files."""
        key = vp.name
        cached = self._part_out_names.get(key)
        if cached:
            return cached
        base = _pretty_name(ms, label, cid)
        out_name = base
        if (self.rec_dir / out_name).exists() or out_name in self._reserved_names:
            # Another segment already claimed this timestamp's name; pick a free
            # suffix once and remember it for every future retry of this .part.
            stem = base[:-4]
            idx = 2
            while ((self.rec_dir / out_name).exists() or out_name in self._reserved_names) and idx <= 50:
                out_name = f"{stem}_r{idx}.mp4"
                idx += 1
        self._part_out_names[key] = out_name
        self._reserved_names.add(out_name)
        return out_name

    def recover_unfinished_segments(self, *, min_age_s: float = 30.0) -> dict[str, Any]:
        """Re-enqueue interrupted recordings (.part files not currently being written).

        Skips active RecorderTask segments and files modified within ``min_age_s``
        seconds so an in-progress recording is never touched.
        """
        requeued: list[str] = []
        now = time.time()
        if self._remux_queue is None or not self.rec_dir.is_dir():
            return {"ok": True, "requeued": 0}
        try:
            entries = list(self.rec_dir.iterdir())
        except OSError:
            return {"ok": False, "requeued": 0}
        for p in sorted(entries):
            try:
                if not (p.is_file() and PART_V_RE.fullmatch(p.name)):
                    continue
                if p.name in self._active_parts or p.name in self._remux_pending:
                    continue
                m = re.match(r"^rec_(\d{13})_([\d-]+)\.video\.part$", p.name)
                if not m:
                    continue
                if now - p.stat().st_mtime < min_age_s:
                    continue
                _attempt, retry_after = self._recover_attempts.get(p.name, (0, 0.0))
                if now < retry_after:
                    continue
                ap_name = p.name.replace(".video.part", ".audio.part")
                ms = int(m.group(1))
                cid = _dash_cid(m.group(2))
                label = self._labels.get(cid) or cid
                out_name = self._recovery_out_name(p, ms, cid, label)
                ap_safe = _safe_child(self.rec_dir, ap_name, PART_A_RE)
                self._segment_quality.setdefault(out_name, "720p")
                self._enqueue_remux(p, ap_safe if ap_safe.exists() else None, out_name, cid, None)
                requeued.append(out_name)
            except OSError:
                continue
        return {"ok": True, "requeued": len(requeued)}

    def retry_unfinished_segments(self) -> dict[str, Any]:
        """Kept for callers/tests; unattended recovery calls recover_unfinished_segments."""
        return self.recover_unfinished_segments(min_age_s=10.0)

    async def _auto_recover_loop(self) -> None:
        """Unattended background recovery: orphan .part files are synthesized automatically."""
        while True:
            await asyncio.sleep(30.0)
            with contextlib.suppress(Exception):
                self.recover_unfinished_segments(min_age_s=30.0)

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
        if self._auto_recover_task:
            self._auto_recover_task.cancel()


manager = DssRecorderManager()
