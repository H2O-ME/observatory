import { useCallback, useEffect, useRef, useState } from "react";
import { Loader2, Volume2, VolumeX } from "lucide-react";

import { cn } from "@/lib/utils";

type AudioState = "off" | "connecting" | "live" | "quiet" | "unavailable";

const BARS = 10;
// Hex colors only (never Tailwind palette classes that emit oklch on Chromium 81).
const BAR_ACTIVE = "#10b981";
const BAR_LOUD = "#f59e0b";
const BAR_IDLE_BG = "rgba(113, 113, 122, 0.25)";

export function DssAudioControl({
  camId,
  active,
  overlay = false,
}: {
  camId: string;
  active: boolean;
  overlay?: boolean;
}) {
  const [enabled, setEnabled] = useState(false);
  const [state, setState] = useState<AudioState>("off");
  const [levels, setLevels] = useState<number[]>(() => new Array(BARS).fill(8));
  const [peakDb, setPeakDb] = useState<number | null>(null);

  const wsRef = useRef<WebSocket | null>(null);
  const ctxRef = useRef<AudioContext | null>(null);
  const nodeRef = useRef<ScriptProcessorNode | null>(null);
  const gainRef = useRef<GainNode | null>(null);
  const analyserRef = useRef<AnalyserNode | null>(null);
  const pcmQueueRef = useRef<Float32Array[]>([]);
  const queuedSamplesRef = useRef(0);
  const reconnectTimerRef = useRef<number | undefined>(undefined);
  const retryRef = useRef(0);
  const userWantsSoundRef = useRef(false);
  const gotAudioFrameRef = useRef(false);

  const stopAudio = useCallback(() => {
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
    for (const ref of [nodeRef, gainRef]) {
      if (ref.current) {
        try {
          ref.current.disconnect();
        } catch {
          /* ignore */
        }
        ref.current = null;
      }
    }
    analyserRef.current = null;
    if (ctxRef.current) {
      try {
        void ctxRef.current.close();
      } catch {
        /* ignore */
      }
      ctxRef.current = null;
    }
    pcmQueueRef.current = [];
    queuedSamplesRef.current = 0;
    gotAudioFrameRef.current = false;
  }, []);

  // Reset when switching camera or leaving low-latency mode.
  useEffect(() => {
    stopAudio();
    userWantsSoundRef.current = false;
    setEnabled(false);
    setState("off");
    setPeakDb(null);
    setLevels(new Array(BARS).fill(8));
    return () => stopAudio();
  }, [camId, active, stopAudio]);

  // Real-time audio visualizer loop (~15 fps): spectrum bars + RMS dB meter.
  useEffect(() => {
    if (!enabled) return;
    let raf = 0;
    let last = 0;
    const freq = new Uint8Array(128);
    const timeBuf = new Float32Array(256);
    const bins = [2, 4, 7, 11, 16, 23, 32, 45, 64, 95];
    const tick = (now: number) => {
      if (now - last >= 66) {
        last = now;
        const an = analyserRef.current;
        if (an) {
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
            // Mild perceptual boost so classroom speech is clearly visible.
            next.push(Math.max(12, Math.min(100, Math.round(Math.sqrt(avg / 255) * 100))));
          }
          let sq = 0;
          for (let i = 0; i < timeBuf.length; i++) sq += timeBuf[i] * timeBuf[i];
          const rms = Math.sqrt(sq / timeBuf.length);
          const hasSignal = rms > 0.004 || next.some((v) => v > 30);
          setLevels(next);
          setPeakDb(hasSignal ? Math.max(-60, Math.min(0, Math.round(20 * Math.log10(Math.max(rms, 0.001))))) : null);
          if (hasSignal) {
            setState((s) => (s === "unavailable" ? s : "live"));
          } else {
            setState((s) => (s === "unavailable" ? s : gotAudioFrameRef.current ? "quiet" : "connecting"));
          }
        }
      }
      raf = requestAnimationFrame(tick);
    };
    raf = requestAnimationFrame(tick);
    return () => cancelAnimationFrame(raf);
  }, [enabled]);

  const startSound = useCallback(() => {
    stopAudio();
    userWantsSoundRef.current = true;
    setEnabled(true);
    setState("connecting");
    setPeakDb(null);

    try {
      const Ctor =
        window.AudioContext ||
        (window as unknown as { webkitAudioContext?: typeof AudioContext }).webkitAudioContext;
      if (!Ctor) {
        setState("unavailable");
        setEnabled(false);
        return;
      }
      const ctx = new Ctor();
      ctxRef.current = ctx;
      void ctx.resume().catch(() => {});
      const analyser = ctx.createAnalyser();
      analyser.fftSize = 256;
      analyser.smoothingTimeConstant = 0.7;
      const gain = ctx.createGain();
      gain.gain.value = 1.0;
      const node = ctx.createScriptProcessor(1024, 1, 1);
      gainRef.current = gain;
      analyserRef.current = analyser;
      nodeRef.current = node;

      node.onaudioprocess = (ev) => {
        const out = ev.outputBuffer.getChannelData(0);
        const q = pcmQueueRef.current;
        let written = 0;
        while (written < out.length && q.length > 0) {
          const head = q[0];
          const n = Math.min(head.length, out.length - written);
          out.set(head.subarray(0, n), written);
          written += n;
          queuedSamplesRef.current -= n;
          if (n === head.length) q.shift();
          else q[0] = head.subarray(n);
        }
        if (written < out.length) out.fill(0, written);
      };
      node.connect(analyser);
      analyser.connect(gain);
      gain.connect(ctx.destination);

      const proto = window.location.protocol === "https:" ? "wss:" : "ws:";
      const wsUrl = `${proto}//${window.location.host}/api/v1/dss/ws-audio/${encodeURIComponent(camId)}`;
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
        const buf = ev.data as ArrayBuffer;
        if (buf.byteLength < 2) return;
        gotAudioFrameRef.current = true;
        const int16 = new Int16Array(buf);
        const f32 = new Float32Array(int16.length);
        for (let i = 0; i < int16.length; i++) f32[i] = int16[i] / 32768;
        pcmQueueRef.current.push(f32);
        queuedSamplesRef.current += f32.length;
        // Bound latency: drop audio older than ~0.6s if network jitters.
        while (queuedSamplesRef.current > 9600 && pcmQueueRef.current.length > 1) {
          const dropped = pcmQueueRef.current.shift();
          if (dropped) queuedSamplesRef.current -= dropped.length;
        }
      };
      ws.onclose = () => {
        if (!userWantsSoundRef.current || wsRef.current !== ws) return;
        wsRef.current = null;
        setState("unavailable");
        retryRef.current += 1;
        if (retryRef.current <= 3) {
          const delay = Math.min(1500 * retryRef.current, 5000);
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
  }, [camId, stopAudio]);

  const toggle = useCallback(() => {
    if (enabled) {
      userWantsSoundRef.current = false;
      stopAudio();
      setEnabled(false);
      setState("off");
      setPeakDb(null);
      setLevels(new Array(BARS).fill(8));
    } else {
      startSound();
    }
  }, [enabled, startSound, stopAudio]);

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
  const isActiveBg = enabled && !overlay;

  return (
    <button
      type="button"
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
      style={
        isActiveBg
          ? { backgroundColor: "#18181b", color: "#fafafa", borderColor: "#18181b" }
          : enabled && overlay
            ? { backgroundColor: "rgba(6, 78, 59, 0.85)", color: "#d1fae5", borderColor: "rgba(16, 185, 129, 0.6)" }
            : undefined
      }
      className={cn(
        "inline-flex h-8 shrink-0 items-center gap-2 rounded-md border px-2.5 text-xs font-medium transition-colors select-none",
        !enabled ? "border-border bg-card text-muted-foreground hover:bg-accent" : "border-border",
      )}
    >
      {!enabled ? (
        <VolumeX className="size-3.5 shrink-0" />
      ) : state === "connecting" ? (
        <Loader2 className="size-3.5 shrink-0 animate-spin" />
      ) : (
        <Volume2 className="size-3.5 shrink-0" style={isLive ? { color: BAR_ACTIVE } : undefined} />
      )}
      <span className="whitespace-nowrap">{label}</span>
      {/* Real-time spectrum bars */}
      <span className="flex h-4 items-end gap-[2px]" aria-hidden="true">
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
      {isLive && peakDb !== null ? (
        <span className="hidden w-9 text-right text-[10px] tabular-nums opacity-75 md:inline">{peakDb}dB</span>
      ) : null}
    </button>
  );
}
