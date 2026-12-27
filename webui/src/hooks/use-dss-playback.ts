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

    const reconnect = (message: string) => {
      if (disposed || retryTimer !== undefined) return;
      disposeAttempt?.();
      setNotice(message);
      retryTimer = window.setTimeout(() => {
        retryTimer = undefined;
        connect();
      }, delay);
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
      let ended = false;
      let playing = false;
      let lastAppendEnd = 0;
      let lastProgress = performance.now();
      let lastSeekAt = 0;
      let stableSince = 0;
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
        // Keep at most ~1 fragment queued in SourceBuffer so latency stays low
        // without dropping reference frames mid-fragment.
        const ranges = buffer.buffered;
        if (ranges.length > 0) {
          const end = ranges.end(ranges.length - 1);
          const current = video.currentTime;
          const lag = end - current;
          // Only jump FORWARD (never backwards, so frames never replay).
          // After long background throttling catch up to near live edge.
          const nowPerf = performance.now();
          if (lag > 4.0 && nowPerf - lastSeekAt > 4000) {
            lastSeekAt = nowPerf;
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
          lastAppendEnd = performance.now();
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
        pending.push(chunk);
        // Bound memory; drop OLDEST queued fragments only when severely backed up.
        // Never disconnect merely for a brief burst: server already resets slow subs.
        if (pending.length > 45) {
          pending.splice(0, pending.length - 25);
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
          stableSince = lastProgress;
          failuresWithoutPlayback = 0;
          setNotice(null);
        } else if (lastProgress - stableSince > 8000) {
          delay = 600;
        }
      };
      const watchdog = window.setInterval(() => {
        const nowPerf = performance.now();
        // Distinguish: socket alive & fragments arriving (buffered growing) vs truly frozen.
        if (!playing) {
          if (nowPerf - lastProgress > 12000) {
            reconnect("首帧等待超时，正在重连…");
          }
          return;
        }
        // If fragments are still being appended to SourceBuffer, never reconnect even
        // when background tab throttles currentTime advancement.
        const recentAppend = nowPerf - lastAppendEnd < 4000;
        const limit = document.hidden ? 60000 : 8000;
        if (!recentAppend && nowPerf - lastProgress > limit) {
          reconnect("画面停滞，正在自动重连…");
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
        video.removeAttribute("src");
        try { video.load(); } catch { /* ignore */ }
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
    };
  }, [videoRef, url, onUnsupported]);
  return notice;
}
