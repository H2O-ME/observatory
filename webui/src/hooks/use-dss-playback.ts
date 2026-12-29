import { useEffect, useState, type RefObject } from "react";

export type DssQuality = "low" | "mid" | "hd";
export type DssMode = "hd-low" | "mjpeg";

const AVC_MIME = 'video/mp4; codecs="avc1.42E01F"';

export function supportsDssMse(): boolean {
  return (
    typeof MediaSource !== "undefined" &&
    (MediaSource.isTypeSupported(AVC_MIME) || MediaSource.isTypeSupported('video/mp4; codecs="avc1.640028"'))
  );
}

/** Playback stays live in background tabs — callers must not pause on blur/visibility. */
export function useDssForeground(): boolean {
  return true;
}

function boxType(buf: Uint8Array, offset: number): string {
  if (offset + 8 > buf.length) return "";
  return String.fromCharCode(buf[offset + 4], buf[offset + 5], buf[offset + 6], buf[offset + 7]);
}

/** Find first video box type in a relay fragment (moof+mdat). */
function firstBoxType(data: ArrayBuffer): string {
  return boxType(new Uint8Array(data), 0);
}

/** True if the fragment's trun sample-flags contain a keyframe (sync sample).
 * Fallback: return true when we cannot parse flags so normal flow is unaffected. */
function isLikelyKeyFragment(data: ArrayBuffer): boolean {
  const u = new Uint8Array(data);
  // Walk top-level boxes to find trun inside moof->traf->trun
  let off = 0;
  while (off + 8 <= u.length) {
    let sz = (u[off] << 24 | u[off + 1] << 16 | u[off + 2] << 8 | u[off + 3]) >>> 0;
    let hdr = 8;
    if (sz === 1 && off + 16 <= u.length) {
      sz = (u[off + 8] * 4294967296 + (u[off + 9] << 24 | u[off + 10] << 16 | u[off + 11] << 8 | u[off + 12])) >>> 0;
      hdr = 16;
    }
    if (sz < hdr || off + sz > u.length) break;
    const t = boxType(u, off);
    if (t === "moof") {
      const inner = findTrunKey(u, off + hdr, off + sz, 0);
      if (inner !== null) return inner;
    }
    off += sz;
  }
  return true;
}

function findTrunKey(u: Uint8Array, start: number, end: number, depth: number): boolean | null {
  if (depth > 4) return null;
  let off = start;
  while (off + 8 <= end) {
    const sz = (u[off] << 24 | u[off + 1] << 16 | u[off + 2] << 8 | u[off + 3]) >>> 0;
    if (sz < 8 || off + sz > end) break;
    const t = boxType(u, off);
    if (t === "traf" || t === "moof") {
      const r = findTrunKey(u, off + 8, off + sz, depth + 1);
      if (r !== null) return r;
    } else if (t === "trun") {
      const verFlags = (u[off + 8] << 16) | (u[off + 9] << 8) | u[off + 10];
      let p = off + 12;
      const sampleCount = (u[p] << 24 | u[p + 1] << 16 | u[p + 2] << 8 | u[p + 3]) >>> 0;
      p += 4;
      if (verFlags & 0x01) p += 4; // data_offset
      if (verFlags & 0x04) p += 4; // first_sample_flags
      if (sampleCount > 0 && (verFlags & 0x100)) {
        const flags = (u[p] << 24 | u[p + 1] << 16 | u[p + 2] << 8 | u[p + 3]) >>> 0;
        // sample_depends_on bits (24..25): 2 = non-key, 1 = key
        const dep = (flags >>> 24) & 0x03;
        return dep !== 2;
      }
      return null;
    }
    off += sz;
  }
  return null;
}

export function useDssVideo({ videoRef, url, onUnsupported }: {
  videoRef: RefObject<HTMLVideoElement>;
  url: string | undefined;
  onUnsupported: () => void;
}): string | null {
  const [notice, setNotice] = useState<string | null>(null);
  useEffect(() => {
    const video = videoRef.current;
    if (!url || !video) return;

    let disposed = false;
    let disposeAttempt: (() => void) | undefined;
    let retryTimer: number | undefined;
    let delay = 600;
    let failuresWithoutPlayback = 0;
    // Keep the last painted frame on <video> during reconnect: assigning a new
    // MediaSource object URL directly swaps frames only after the new first frame
    // is decoded, avoiding the black flash caused by removeAttribute + load().
    let hasEverPlayed = false;

    const reconnect = (message: string) => {
      if (disposed || retryTimer !== undefined) return;
      disposeAttempt?.();
      setNotice(message);
      // +/-25% jitter prevents many viewers from reconnecting in lockstep after a
      // server or relay restart (thundering herd against DSS / ingest).
      const jittered = Math.max(300, Math.round(delay * (0.75 + Math.random() * 0.5)));
      retryTimer = window.setTimeout(() => {
        retryTimer = undefined;
        connect();
      }, jittered);
      delay = Math.min(delay * 1.5, 6000);
    };

    function connect() {
      if (disposed || !video || !url) return;
      setNotice("正在连接低延迟直播…");
      const media = new MediaSource();
      const objectUrl = URL.createObjectURL(media);
      const socket = new WebSocket(url);
      socket.binaryType = "arraybuffer";
      let buffer: SourceBuffer | undefined;
      let mime: string | undefined;
      let initAppended = false;
      let ended = false;
      let playing = false;
      let lastProgress = performance.now();
      let lastSeekAt = 0;
      let playRequested = false;
      const pending: ArrayBuffer[] = [];

      const unsupported = () => {
        disposeAttempt?.();
        onUnsupported();
      };
      const onDecodeError = () => {
        if (ended) return;
        if (!playing && ++failuresWithoutPlayback >= 2) unsupported();
        else reconnect("画面解码中断，正在重连…");
      };
      const pump = () => {
        if (ended || !buffer || buffer.updating || media.readyState !== "open") return;
        const ranges = buffer.buffered;
        if (ranges.length > 0) {
          const end = ranges.end(ranges.length - 1);
          const current = video.currentTime;
          const lag = end - current;
          const nowPerf = performance.now();
          if (lag > 4.0 && nowPerf - lastSeekAt > 4000) {
            lastSeekAt = nowPerf;
            // Seek to live edge (keyframe-aligned by MSE when seeking near segment start).
            video.currentTime = Math.max(current, end - 0.8);
          } else if (!video.paused && !video.seeking) {
            if (lag > 1.8) {
              if (video.playbackRate !== 1.25) video.playbackRate = 1.25;
            } else if (video.playbackRate !== 1.0) {
              video.playbackRate = 1.0;
            }
          }
          if (!playRequested && video.paused) {
            playRequested = true;
            void video.play().catch(() => {
              if (!ended) setNotice("点按画面开始播放");
            });
          }
          // Trim very old history once per update to bound SourceBuffer memory.
          if (end - 6 > ranges.start(0) && current - ranges.start(0) > 4 && !pending.length) {
            try {
              buffer.remove(0, ranges.start(0) + 1);
              return;
            } catch {
              // Non-fatal: next append will retry.
            }
          }
        }
        const next = pending.shift();
        if (!next) return;
        try {
          buffer.appendBuffer(next);
        } catch {
          reconnect("视频缓冲异常，正在重连…");
        }
      };
      const createBuffer = () => {
        if (ended || !mime || buffer || media.readyState !== "open") return;
        try {
          buffer = media.addSourceBuffer(mime);
          buffer.addEventListener("updateend", pump);
          buffer.addEventListener("error", onDecodeError);
          pump();
        } catch {
          unsupported();
        }
      };
      socket.onmessage = (ev) => {
        if (ended) return;
        if (typeof ev.data === "string") {
          try {
            const msg = JSON.parse(ev.data) as { type?: string; mime?: string };
            if (msg.type !== "init" || mime) return;
            const offered = msg.mime || AVC_MIME;
            if (!MediaSource.isTypeSupported(offered)) {
              unsupported();
              return;
            }
            mime = offered;
            createBuffer();
          } catch {
            reconnect("视频格式读取失败，正在重连…");
          }
          return;
        }
        const chunk = ev.data as ArrayBuffer;
        if (chunk.byteLength === 0) return;
        if (firstBoxType(chunk) === "ftyp") {
          // The FIRST ftyp+moov init segment MUST be appended so MSE gets avcC (SPS/PPS)
          // decoder config; dropping it leaves SourceBuffer with moof-only data that
          // never decodes a frame. Only drop repeat headers after init was appended.
          if (initAppended) return;
          initAppended = true;
        }
        pending.push(chunk);
        // Backpressure: NEVER slice arbitrary mid-GOP fragments (breaks reference
        // chain -> frozen frame / green macroblocks). If queue is heavily backed
        // up, reconnect cleanly for a fresh init segment instead.
        if (pending.length > 60) {
          reconnect("网络抖动缓冲积压，正在追平直播…");
          return;
        }
        if (pending.length > 20 && isLikelyKeyFragment(chunk)) {
          // At a keyframe boundary we can safely drop stale unappended frames.
          while (pending.length > 3) pending.shift();
        }
        pump();
      };
      socket.onerror = () => {
        try { socket.close(); } catch { /* ignore */ }
      };
      socket.onclose = () => reconnect("连接中断，正在自动重连…");
      let prevCurrentTime = -1;
      const onTimeUpdate = () => {
        if (video.paused || video.seeking || video.readyState < 2) return;
        if (prevCurrentTime >= 0 && video.currentTime <= prevCurrentTime + 0.001) return;
        prevCurrentTime = video.currentTime;
        lastProgress = performance.now();
        if (!playing) {
          playing = true;
          hasEverPlayed = true;
          failuresWithoutPlayback = 0;
          delay = 600;
          setNotice(null);
        }
      };
      const watchdog = window.setInterval(() => {
        const nowPerf = performance.now();
        if (!playing) {
          if (nowPerf - lastProgress > 12000) {
            reconnect("首帧等待超时，正在重连…");
          }
          return;
        }
        // Real liveness = currentTime advancing (or seeking through buffered data).
        // Merely appending bytes to SourceBuffer does NOT prove frames are decoding.
        const limit = document.hidden ? 30000 : 7000;
        if (nowPerf - lastProgress > limit) {
          reconnect("画面停滞，正在自动重连…");
          return;
        }
        if (video.paused && !video.seeking) {
          void video.play().catch(() => {});
        }
      }, 1000);
      const ping = window.setInterval(() => {
        if (socket.readyState === WebSocket.OPEN) socket.send("ping");
      }, 15000);
      disposeAttempt = () => {
        ended = true;
        window.clearInterval(ping);
        window.clearInterval(watchdog);
        socket.onmessage = socket.onerror = socket.onclose = null;
        try { socket.close(); } catch { /* ignore */ }
        media.removeEventListener("sourceopen", createBuffer);
        buffer?.removeEventListener("updateend", pump);
        buffer?.removeEventListener("error", onDecodeError);
        video.removeEventListener("timeupdate", onTimeUpdate);
        video.removeEventListener("error", onDecodeError);
        video.pause();
        video.playbackRate = 1.0;
        if (!hasEverPlayed) {
          video.removeAttribute("src");
        }
        if (media.readyState === "open") {
          try { media.endOfStream(); } catch { /* ignore */ }
        }
        URL.revokeObjectURL(objectUrl);
        pending.length = 0;
        disposeAttempt = undefined;
      };
      media.addEventListener("sourceopen", createBuffer);
      video.addEventListener("timeupdate", onTimeUpdate);
      video.addEventListener("error", onDecodeError);
      video.src = objectUrl;
    }

    const onOnline = () => {
      if (retryTimer === undefined) return;
      window.clearTimeout(retryTimer);
      retryTimer = undefined;
      delay = 600;
      connect();
    };
    window.addEventListener("online", onOnline);
    connect();
    return () => {
      disposed = true;
      window.removeEventListener("online", onOnline);
      window.clearTimeout(retryTimer);
      disposeAttempt?.();
      try { video.load(); } catch { /* ignore */ }
    };
  }, [videoRef, url, onUnsupported]);
  return notice;
}
