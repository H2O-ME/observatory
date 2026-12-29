import { useCallback, useEffect, useRef, useState } from "react";
import { Loader2, Sparkles, Volume2, VolumeX } from "lucide-react";

import { Button } from "@/components/ui/button";
import { cn } from "@/lib/utils";

/** WebAudio speech chain: rumble HPF -> presence EQ -> compressor (AGC) -> gain.
 * Uses only BiquadFilterNode/DynamicsCompressorNode/GainNode (Chromium 81 compatible,
 * no AudioWorklet). */
interface SpeechChain {
  input: GainNode;
  hpf: BiquadFilterNode;
  presence: BiquadFilterNode;
  lpf: BiquadFilterNode;
  comp: DynamicsCompressorNode;
  agc: GainNode;
  output: GainNode;
}

function buildSpeechChain(ctx: AudioContext): SpeechChain {
  const input = ctx.createGain();
  const hpf = ctx.createBiquadFilter();
  hpf.type = "highpass";
  hpf.frequency.value = 110; // cut fan/AC rumble below 110Hz
  hpf.Q.value = 0.7;

  const presence = ctx.createBiquadFilter();
  presence.type = "peaking";
  presence.frequency.value = 2800; // speech intelligibility band
  presence.Q.value = 1.0;
  presence.gain.value = 3.5;

  const lpf = ctx.createBiquadFilter();
  lpf.type = "lowpass";
  lpf.frequency.value = 6500; // suppress hiss above speech band
  lpf.Q.value = 0.7;

  const comp = ctx.createDynamicsCompressor();
  comp.threshold.value = -30;
  comp.knee.value = 18;
  comp.ratio.value = 5;
  comp.attack.value = 0.008;
  comp.release.value = 0.18;

  const agc = ctx.createGain();
  agc.gain.value = 2.2; // make quiet speech clearly audible; compressor caps peaks

  const output = ctx.createGain();
  output.gain.value = 1.0;

  input.connect(hpf);
  hpf.connect(presence);
  presence.connect(lpf);
  lpf.connect(comp);
  comp.connect(agc);
  agc.connect(output);
  return { input, hpf, presence, lpf, comp, agc, output };
}

type AudioState = "off" | "connecting" | "live" | "quiet" | "unavailable";

const BARS = 10;
const SOURCE_PCM_RATE = 16000;
const RING_SECONDS = 12;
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
  const [enhance, setEnhance] = useState(true);
  const [state, setState] = useState<AudioState>("off");
  const [levels, setLevels] = useState<number[]>(() => new Array(BARS).fill(8));
  const [peakDb, setPeakDb] = useState<number | null>(null);

  const wsRef = useRef<WebSocket | null>(null);
  const ctxRef = useRef<AudioContext | null>(null);
  const gainRef = useRef<GainNode | null>(null);
  const analyserRef = useRef<AnalyserNode | null>(null);
  const chainRef = useRef<SpeechChain | null>(null);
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
    chainRef.current = null;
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
  }, []);

  // Reset only when switching camera or mode (NOT on window blur/visibility change).
  useEffect(() => {
    stopAudio();
    userWantsSoundRef.current = false;
    setEnabled(false);
    setState("off");
    setPeakDb(null);
    setLevels(new Array(BARS).fill(8));
    return () => stopAudio();
  }, [camId, active, stopAudio]);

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
          const isPlaying = activePlaybackRef.current && ctxRef.current?.state === "running";
          const hasSignal = Boolean(isPlaying && rms > 0.004);
          if (hasSignal) lastSignalTimeRef.current = now;
          setLevels(next);
          setPeakDb(
            hasSignal ? Math.max(-60, Math.min(0, Math.round(20 * Math.log10(Math.max(rms, 0.001))))) : null,
          );
          setState((s) => {
            if (s === "unavailable") return s;
            if (hasSignal || (isPlaying && now - lastSignalTimeRef.current < 1200)) return "live";
            if (gotAudioFrameRef.current && now - lastSignalTimeRef.current > 900) return "quiet";
            if (lastSignalTimeRef.current > 0) return "quiet";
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

    if (lagSamples < Math.floor(0.03 * outSr) || lagSamples > maxLagSamples || lagSamples < 0) {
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

      const rawGain = ctx.createGain();
      rawGain.gain.value = 1.0;
      const chain = buildSpeechChain(ctx);
      const gain = ctx.createGain();
      gain.gain.value = 1.0;
      const analyser = ctx.createAnalyser();
      analyser.fftSize = 512;
      analyser.smoothingTimeConstant = 0.6;
      gainRef.current = gain;
      analyserRef.current = analyser;
      chainRef.current = chain;

      node.connect(rawGain);
      rawGain.connect(chain.input);
      if (enhRef.current) {
        chain.output.connect(gain);
      } else {
        rawGain.connect(gain);
      }
      gain.connect(analyser);
      analyser.connect(ctx.destination);
      (chain as SpeechChain & { _raw?: GainNode })._raw = rawGain;
      node.start(t0Ref.current);
      activePlaybackRef.current = true;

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
        const ab = ev.data as ArrayBuffer;
        if (ab.byteLength < 2) return;
        gotAudioFrameRef.current = true;
        writePcmIntoRing(ab);
      };
      ws.onclose = () => {
        if (!userWantsSoundRef.current || wsRef.current !== ws) return;
        wsRef.current = null;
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
  }, [camId, stopAudio, writePcmIntoRing]);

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

  const toggleEnhance = useCallback((next: boolean) => {
    setEnhance(next);
    enhRef.current = next;
    const ctx = ctxRef.current;
    const chain = chainRef.current as (SpeechChain & { _raw?: GainNode }) | null;
    const gain = gainRef.current;
    if (!ctx || !chain || !gain || !chain._raw) return;
    try {
      chain.output.disconnect(gain);
    } catch { /* not connected */ }
    try {
      chain._raw.disconnect(gain);
    } catch { /* not connected */ }
    if (next) {
      chain.output.connect(gain);
    } else {
      chain._raw.connect(gain);
    }
  }, []);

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
        className={cn("gap-1.5", enabled && !overlay && "bg-primary text-primary-foreground")}
      >
      {!enabled ? (
        <VolumeX className="size-3.5 shrink-0" />
      ) : state === "connecting" ? (
        <Loader2 className="size-3.5 shrink-0 animate-spin" />
      ) : (
        <Volume2 className="size-3.5 shrink-0" style={isLive ? { color: BAR_ACTIVE } : undefined} />
      )}
      <span className="whitespace-nowrap">{label}</span>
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
      </Button>
      {enabled ? (
        <Button
          type="button"
          size="sm"
          variant={enhance ? "secondary" : "outline"}
          aria-pressed={enhance}
          title="语音增强：去除低频环境噪音、提升人声清晰度并自动均衡音量"
          onClick={() => toggleEnhance(!enhance)}
          className="gap-1 px-2"
        >
          <Sparkles className="size-3" />
          <span className="hidden lg:inline">降噪增强</span>
        </Button>
      ) : null}
    </div>
  );
}
