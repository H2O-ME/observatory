import { useCallback, useEffect, useRef, useState } from "react";
import { Loader2, Sparkles, Volume2, VolumeX } from "lucide-react";

import { Button } from "@/components/ui/button";
import { readToken } from "@/lib/api";
import { cn } from "@/lib/utils";

/** Listening audio is raw PCM s16le 16kHz mono from /api/v1/dss/ws-audio/{cid}.
 * "降噪增强" switches to the server-side ffmpeg branch (?enhance=1: highpass +
 * afftdn spectral denoise + lowpass) instead of filtering in the browser; ASR
 * captions always consume the raw branch. Measured on real classroom audio:
 * browser-side compressor/AGC crushed speech and raised the noise floor, while
 * afftdn lowered the floor ~9dB without touching speech. */

type AudioState = "off" | "connecting" | "live" | "quiet" | "unavailable";

const BARS = 10;
const SOURCE_PCM_RATE = 16000;
const RING_SECONDS = 12;
const BAR_ACTIVE = "#10b981";
const BAR_LOUD = "#f59e0b";
const BAR_IDLE_BG = "rgba(113, 113, 122, 0.25)";

/** Level thresholds for the live/quiet indicator (normalized RMS 0..1). */
const SIGNAL_THRESHOLD = 0.0055;
/** Keep the "现场有声" state briefly across short pauses so the label does not
 * flicker back and forth during normal speech. */
const SIGNAL_HOLD_MS = 2500;

export function DssAudioControl({
  camId,
  active,
  overlay = false,
  initialEnabled = false,
  onEnabledChange,
}: {
  camId: string;
  active: boolean;
  overlay?: boolean;
  initialEnabled?: boolean;
  onEnabledChange?: (on: boolean) => void;
}) {
  const [enabled, setEnabled] = useState(initialEnabled);
  const [enhance, setEnhance] = useState(true);
  const onEnabledChangeRef = useRef(onEnabledChange);
  onEnabledChangeRef.current = onEnabledChange;
  const reportEnabled = useCallback((on: boolean) => {
    setEnabled(on);
    onEnabledChangeRef.current?.(on);
  }, []);
  const [state, setState] = useState<AudioState>("off");
  const [levels, setLevels] = useState<number[]>(() => new Array(BARS).fill(8));
  const [peakDb, setPeakDb] = useState<number | null>(null);

  const wsRef = useRef<WebSocket | null>(null);
  const ctxRef = useRef<AudioContext | null>(null);
  const gainRef = useRef<GainNode | null>(null);
  const analyserRef = useRef<AnalyserNode | null>(null);
  const enhRef = useRef(true);
  enhRef.current = enhance;
  const ringNodeRef = useRef<AudioBufferSourceNode | null>(null);
  const ringBufRef = useRef<AudioBuffer | null>(null);
  const ringLenRef = useRef(0);
  const t0Ref = useRef(0); // ctx.currentTime origin of ring playback position 0
  const writtenTotalRef = useRef(0); // absolute ring-device-rate samples written
  const activePlaybackRef = useRef(false);
  const reconnectTimerRef = useRef<number | undefined>(undefined);
  const retryRef = useRef(0);
  const userWantsSoundRef = useRef(false);
  const gotAudioFrameRef = useRef(false);
  const lastSignalTimeRef = useRef<number>(0);
  const emaRmsRef = useRef(0);
  const tokenFallbackRef = useRef(false);

  const stopAudio = useCallback(() => {
    activePlaybackRef.current = false;
    if (reconnectTimerRef.current !== undefined) {
      window.clearTimeout(reconnectTimerRef.current);
      reconnectTimerRef.current = undefined;
    }
    const ws = wsRef.current;
    wsRef.current = null;
    if (ws) {
      ws.onopen = null;
      ws.onmessage = null;
      ws.onclose = null;
      ws.onerror = null;
      try {
        ws.close();
      } catch {
        /* ignore */
      }
    }
    const node = ringNodeRef.current;
    ringNodeRef.current = null;
    if (node) {
      try {
        node.onended = null;
        node.stop();
      } catch {
        /* ignore */
      }
      try {
        node.disconnect();
      } catch {
        /* ignore */
      }
    }
    ringBufRef.current = null;
    ringLenRef.current = 0;
    for (const ref of [gainRef, analyserRef]) {
      if (ref.current) {
        try {
          ref.current.disconnect();
        } catch {
          /* ignore */
        }
        ref.current = null;
      }
    }
    if (ctxRef.current) {
      try {
        void ctxRef.current.close();
      } catch {
        /* ignore */
      }
      ctxRef.current = null;
    }
    gotAudioFrameRef.current = false;
    lastSignalTimeRef.current = 0;
    writtenTotalRef.current = 0;
    emaRmsRef.current = 0;
  }, []);

  // Reset only when switching camera or mode (NOT on window blur/visibility change).
  const resumeOnMountRef = useRef(initialEnabled);
  useEffect(() => {
    stopAudio();
    userWantsSoundRef.current = false;
    reportEnabled(false);
    setState("off");
    setPeakDb(null);
    setLevels(new Array(BARS).fill(8));
    return () => stopAudio();
  }, [camId, active, stopAudio, reportEnabled]);

  // Keep AudioContext running when tab becomes visible again (some mobile browsers suspend it).
  useEffect(() => {
    if (!enabled) return;
    const onVis = () => {
      if (!document.hidden && ctxRef.current && ctxRef.current.state === "suspended") {
        void ctxRef.current.resume().catch(() => {});
      }
    };
    document.addEventListener("visibilitychange", onVis);
    return () => document.removeEventListener("visibilitychange", onVis);
  }, [enabled]);

  // Spectrum visualizer (~12 fps, paused in background tabs to save CPU).
  useEffect(() => {
    if (!enabled) return;
    let raf = 0;
    let last = 0;
    const freq = new Uint8Array(128);
    const timeBuf = new Float32Array(512);
    const bins = [2, 4, 7, 11, 16, 23, 32, 45, 64, 95];
    const tick = (now: number) => {
      if (now - last >= 83) {
        last = now;
        const an = analyserRef.current;
        if (an && !document.hidden) {
          an.getByteFrequencyData(freq);
          an.getFloatTimeDomainData(timeBuf);
          const next: number[] = [];
          let prev = 1;
          for (let i = 0; i < BARS; i++) {
            const hi = bins[i];
            let acc = 0;
            for (let b = prev; b < hi; b++) acc += freq[b];
            const avg = acc / Math.max(1, hi - prev);
            prev = hi;
            next.push(Math.max(12, Math.min(100, Math.round(Math.sqrt(avg / 255) * 100))));
          }
          let sq = 0;
          for (let i = 0; i < timeBuf.length; i++) sq += timeBuf[i] * timeBuf[i];
          const rms = Math.sqrt(sq / timeBuf.length);
          // Smooth RMS: fast attack, slow release. Prevents the live/quiet label
          // from flapping while background noise hovers around the threshold.
          const prevEma = emaRmsRef.current;
          const ema = rms > prevEma ? prevEma * 0.35 + rms * 0.65 : prevEma * 0.82 + rms * 0.18;
          emaRmsRef.current = ema;
          const isPlaying = activePlaybackRef.current && ctxRef.current?.state === "running";
          const hasSignal = Boolean(isPlaying && ema > SIGNAL_THRESHOLD);
          if (hasSignal) lastSignalTimeRef.current = now;
          const sinceSignal = lastSignalTimeRef.current > 0 ? now - lastSignalTimeRef.current : Infinity;
          const live = hasSignal || Boolean(isPlaying && sinceSignal < SIGNAL_HOLD_MS);
          setLevels(next);
          if (hasSignal) {
            setPeakDb(Math.max(-60, Math.min(0, Math.round(20 * Math.log10(Math.max(rms, 0.001))))));
          } else if (!live) {
            setPeakDb(null);
          }
          setState((s) => {
            if (s === "unavailable") return s;
            if (live) return "live";
            if (gotAudioFrameRef.current || lastSignalTimeRef.current > 0) return "quiet";
            return s;
          });
        }
      }
      raf = requestAnimationFrame(tick);
    };
    raf = requestAnimationFrame(tick);
    return () => cancelAnimationFrame(raf);
  }, [enabled]);

  const writePcmIntoRing = useCallback((buf: ArrayBuffer) => {
    const ctx = ctxRef.current;
    const ring = ringBufRef.current;
    const ringLen = ringLenRef.current;
    if (!ctx || !ring || ringLen === 0 || ctx.state !== "running") return;

    const byteLen = buf.byteLength - (buf.byteLength % 2);
    if (byteLen < 4) return;
    const src = new Int16Array(buf, 0, byteLen / 2);
    const outSr = ctx.sampleRate;
    // Exact integer ratio (e.g. 48000/16000 = 3) via linear interpolation.
    const ratio = outSr / SOURCE_PCM_RATE;

    const t = ctx.currentTime;
    // Current read position inside ring (0..ringLen)
    const elapsed = Math.max(0, t - t0Ref.current);
    const playPosTotal = Math.floor(elapsed * outSr);
    let writePosTotal = writtenTotalRef.current;
    // Unplayed audio currently queued in ring.
    let lagSamples = writePosTotal - playPosTotal;
    const jitterSamples = Math.floor(0.14 * outSr);
    const maxLagSamples = Math.floor(1.0 * outSr);

    if (lagSamples < 0 || lagSamples > maxLagSamples) {
      // On any underrun (network stall / reconnect gap) or burst backlog, wipe the ENTIRE
      // ring buffer so the read head can NEVER hit stale audio written one ring-wrap ago
      // (which caused repeating audio segments and jumping dB bars).
      ring.copyToChannel(new Float32Array(ringLen), 0);
      const ahead = lagSamples > maxLagSamples ? Math.floor(0.06 * outSr) : jitterSamples;
      writePosTotal = playPosTotal + ahead;
      lagSamples = ahead;
    }

    // Cap single write to stay safely inside unplayed ring space (< ringLen/2).
    const maxOut = Math.min(src.length * 4, Math.floor(ringLen / 3));
    const ch = ring.getChannelData(0);
    const startIdx = writePosTotal % ringLen;
    let written = 0;
    const n = src.length;
    const step = ratio;
    let pos = 0;
    while (written < maxOut && pos < n - 1) {
      const i = Math.floor(pos);
      const frac = pos - i;
      const s0 = src[i] / 32768;
      const s1 = src[i + 1] / 32768;
      const val = s0 + (s1 - s0) * frac;
      ch[(startIdx + written) % ringLen] = val;
      written++;
      pos += 1 / step;
    }
    // Soft 96-sample ramp on fresh anchoring to avoid clicks.
    if (lagSamples <= jitterSamples + 2) {
      const ramp = Math.min(96, written);
      for (let k = 0; k < ramp; k++) {
        ch[(startIdx + k) % ringLen] *= k / ramp;
      }
    }
    writtenTotalRef.current = writePosTotal + written;
  }, []);

  const startSound = useCallback(() => {
    stopAudio();
    userWantsSoundRef.current = true;
    reportEnabled(true);
    setState("connecting");
    setPeakDb(null);

    try {
      const Ctor =
        window.AudioContext ||
        (window as unknown as { webkitAudioContext?: typeof AudioContext }).webkitAudioContext;
      if (!Ctor) {
        setState("unavailable");
        reportEnabled(false);
        return;
      }
      const ctx = new Ctor();
      ctxRef.current = ctx;
      void ctx.resume().catch(() => {});

      const sr = ctx.sampleRate;
      const ringLen = Math.floor(RING_SECONDS * sr);
      const ring = ctx.createBuffer(1, ringLen, sr);
      ringBufRef.current = ring;
      ringLenRef.current = ringLen;

      // Start the single looping source slightly in the future; read cursor then equals
      // floor((ctx.currentTime - t0) * sr) % ringLen exactly.
      const startDelay = 0.3;
      t0Ref.current = ctx.currentTime + startDelay;
      writtenTotalRef.current = Math.floor(startDelay * sr);

      const node = ctx.createBufferSource();
      node.buffer = ring;
      node.loop = true;
      node.loopStart = 0;
      node.loopEnd = ringLen / sr;
      ringNodeRef.current = node;

      const gain = ctx.createGain();
      gain.gain.value = 1.0;
      const analyser = ctx.createAnalyser();
      analyser.fftSize = 512;
      analyser.smoothingTimeConstant = 0.6;
      gainRef.current = gain;
      analyserRef.current = analyser;

      node.connect(gain);
      gain.connect(analyser);
      analyser.connect(ctx.destination);
      node.start(t0Ref.current);
      activePlaybackRef.current = true;

      const proto = window.location.protocol === "https:" ? "wss:" : "ws:";
      const params: string[] = [];
      if (enhRef.current) params.push("enhance=1");
      if (tokenFallbackRef.current) {
        const tk = readToken();
        if (tk) params.push(`token=${encodeURIComponent(tk)}`);
      }
      const qs = params.length ? `?${params.join("&")}` : "";
      const wsUrl = `${proto}//${window.location.host}/api/v1/dss/ws-audio/${encodeURIComponent(camId)}${qs}`;
      const ws = new WebSocket(wsUrl);
      ws.binaryType = "arraybuffer";
      wsRef.current = ws;

      ws.onopen = () => {
        retryRef.current = 0;
        if (ctx.state !== "running") void ctx.resume().catch(() => {});
      };
      ws.onmessage = (ev) => {
        if (typeof ev.data === "string") {
          try {
            const msg = JSON.parse(ev.data) as { type?: string; state?: string };
            if (msg.type === "status" && msg.state === "silent") {
              setState((s) => (s === "live" ? s : "quiet"));
            }
          } catch {
            /* ignore */
          }
          return;
        }
        const ab = ev.data as ArrayBuffer;
        if (ab.byteLength < 2) return;
        gotAudioFrameRef.current = true;
        writePcmIntoRing(ab);
      };
      ws.onclose = (ev) => {
        if (!userWantsSoundRef.current || wsRef.current !== ws) return;
        wsRef.current = null;
        // Session cookie missing on WS handshake: retry once with bearer token query.
        if (ev.code === 4401 && !tokenFallbackRef.current && readToken()) {
          tokenFallbackRef.current = true;
          reconnectTimerRef.current = window.setTimeout(() => {
            reconnectTimerRef.current = undefined;
            if (userWantsSoundRef.current) startSound();
          }, 200);
          return;
        }
        setState("unavailable");
        retryRef.current += 1;
        if (retryRef.current <= 5) {
          const delay = Math.min(1200 * retryRef.current, 5000);
          reconnectTimerRef.current = window.setTimeout(() => {
            reconnectTimerRef.current = undefined;
            if (userWantsSoundRef.current) startSound();
          }, delay);
        }
      };
      ws.onerror = () => {
        try {
          ws.close();
        } catch {
          /* ignore */
        }
      };
    } catch {
      setState("unavailable");
    }
  }, [camId, stopAudio, writePcmIntoRing, reportEnabled]);

  // Re-mount from the fullscreen Portal swap resumes sound when it was already on.
  useEffect(() => {
    if (resumeOnMountRef.current) {
      resumeOnMountRef.current = false;
      startSound();
    }
  }, [startSound]);

  const toggle = useCallback(() => {
    if (enabled) {
      userWantsSoundRef.current = false;
      tokenFallbackRef.current = false;
      stopAudio();
      reportEnabled(false);
      setState("off");
      setPeakDb(null);
      setLevels(new Array(BARS).fill(8));
    } else {
      tokenFallbackRef.current = false;
      startSound();
    }
  }, [enabled, startSound, stopAudio]);

  const toggleEnhance = useCallback(
    (next: boolean) => {
      setEnhance(next);
      enhRef.current = next;
      if (enabled) {
        // The enhanced/raw choice selects a different server stream: reopen it.
        startSound();
      }
    },
    [enabled, startSound],
  );

  const label =
    !enabled
      ? "开声音"
      : state === "connecting"
        ? "接入中"
        : state === "unavailable"
          ? "无音频"
          : state === "quiet"
            ? "环境安静"
            : "现场有声";

  const isLive = enabled && state === "live";

  return (
    <div className="inline-flex shrink-0 items-center gap-1">
      <Button
        type="button"
        variant={enabled ? "default" : "outline"}
        size="sm"
        data-testid="dss-audio-control"
        data-audio-state={!enabled ? "muted" : state}
        aria-pressed={enabled}
        aria-label={!enabled ? "开启现场声音" : "关闭现场声音"}
        title={
          !enabled
            ? "开启现场声音（独立音频通道，不影响画面流畅度）"
            : isLive
              ? "正在播放现场声音，点击静音"
              : label + "，点击关闭"
        }
        onClick={toggle}
        className={cn(
          "gap-1.5",
          enabled && !overlay && "bg-primary text-primary-foreground",
          overlay && !enabled && "border-white/25 bg-[#27272a] text-white hover:bg-[#3f3f46] hover:text-white",
          overlay && enabled && "border-[#10b981] bg-[#064e3b] text-white hover:bg-[#065f46] hover:text-white",
        )}
      >
        {!enabled ? (
          <VolumeX className="size-3.5 shrink-0" />
        ) : state === "connecting" ? (
          <Loader2 className="size-3.5 shrink-0 animate-spin" />
        ) : (
          <Volume2 className="size-3.5 shrink-0" style={isLive ? { color: BAR_ACTIVE } : undefined} />
        )}
        {/* Fixed-width label keeps the button from resizing between 3/4-char states. */}
        <span className="w-14 shrink-0 whitespace-nowrap text-left">{label}</span>
        <span className="flex h-4 shrink-0 items-end gap-[2px]" aria-hidden="true">
          {levels.map((v, i) => {
            const h = isLive ? v : enabled && state === "quiet" ? 15 : 12;
            return (
              <span
                key={i}
                data-bar={i}
                className="block w-[3px] rounded-sm transition-all duration-75"
                style={{
                  height: `${h}%`,
                  minHeight: "2px",
                  backgroundColor: !enabled
                    ? BAR_IDLE_BG
                    : state === "quiet"
                      ? "rgba(113, 113, 122, 0.5)"
                      : v > 78
                        ? BAR_LOUD
                        : BAR_ACTIVE,
                }}
              />
            );
          })}
        </span>
        {/* Reserve the dB slot at all times while enabled so live/quiet flips never resize. */}
        {enabled ? (
          <span
            className={cn(
              "hidden w-9 shrink-0 text-right text-[10px] tabular-nums opacity-75 md:inline-block",
              (!isLive || peakDb === null) && "invisible",
            )}
            aria-hidden="true"
          >
            {peakDb === null ? "-00dB" : `${peakDb}dB`}
          </span>
        ) : null}
      </Button>
      {enabled ? (
        <Button
          type="button"
          size="sm"
          variant={enhance ? "default" : "outline"}
          aria-pressed={enhance}
          aria-label={enhance ? "降噪增强已开启，点击关闭" : "降噪增强已关闭，点击开启"}
          data-enhance={enhance ? "on" : "off"}
          title={
            enhance
              ? "服务端降噪增强已开启（高通+频谱降噪+低通，仅影响试听；字幕始终使用原始音频），点击切回原声"
              : "降噪增强已关闭：当前为原声，点击开启服务端降噪增强"
          }
          onClick={() => toggleEnhance(!enhance)}
          className={cn(
            "gap-1 px-2",
            overlay && enhance && "border-[#10b981] bg-[#064e3b] text-white hover:bg-[#065f46] hover:text-white",
            overlay && !enhance && "border-white/25 bg-[#27272a] text-white hover:bg-[#3f3f46] hover:text-white",
          )}
        >
          <Sparkles className="size-3 shrink-0" />
          <span className="whitespace-nowrap">{enhance ? "降噪开" : "降噪关"}</span>
        </Button>
      ) : null}
    </div>
  );
}
