// The server returns absolute MP4 times. The browser's text track handles pause,
// playback rate, seeks and native video fullscreen without a separate subtitle clock.
const WINDOW_S = 16;
const TRACK_LABEL = "中文（自动识别）";

type CaptionWindow = {
  state: "ready" | "busy" | "no_audio";
  start_s: number;
  end_s: number;
  cues: Array<{ start_s: number; end_s: number; text: string }>;
};

export function attachRecordingCaptions(
  video: HTMLVideoElement,
  name: string,
  report: (enabled: boolean, status: string) => void,
) {
  const tracks = video.textTracks;
  const track = Array.from(tracks).find((t) => t.label === TRACK_LABEL)
    ?? video.addTextTrack("captions", TRACK_LABEL, "zh");
  track.mode = "disabled";
  const windows = new Map<number, VTTCue[]>();
  const url = `/api/v1/dss/record/files/${encodeURIComponent(name)}/captions`;
  let active = false;
  let stopped = false;
  let disposed = false;
  let request: { start: number; ctrl: AbortController; timer: number } | undefined;
  let retry: { start: number; timer: number; message: string } | undefined;
  let failures = 0;
  let seekTimer: number | undefined;

  function cancel() {
    window.clearTimeout(request?.timer);
    request?.ctrl.abort();
    request = undefined;
    window.clearTimeout(retry?.timer);
    retry = undefined;
    window.clearTimeout(seekTimer);
    seekTimer = undefined;
  }

  function clear() {
    cancel();
    for (const cues of windows.values()) {
      for (const cue of cues) track.removeCue(cue);
    }
    windows.clear();
  }

  function store(data: CaptionWindow) {
    const cues: VTTCue[] = [];
    for (const item of data.cues) {
      if (!item.text || !(data.start_s <= item.start_s && item.start_s < item.end_s && item.end_s <= data.end_s)) continue;
      // WebVTT interprets markup, even in dynamically added cues.
      const text = item.text.replace(/&/g, "&amp;").replace(/</g, "&lt;");
      const cue = new VTTCue(item.start_s, item.end_s, text);
      track.addCue(cue);
      cues.push(cue);
    }
    windows.set(data.start_s, cues);
    if (windows.size > 6) {
      // Evict the farthest window, never the one being watched after a seek back.
      const distance = (t: number) => Math.abs(t + WINDOW_S / 2 - video.currentTime);
      const oldest = [...windows.keys()].reduce((a, b) => distance(a) > distance(b) ? a : b);
      for (const cue of windows.get(oldest) ?? []) track.removeCue(cue);
      windows.delete(oldest);
    }
  }

  function retryLater(start: number, message: string, delay: number) {
    const timer = window.setTimeout(() => {
      retry = undefined;
      sync();
    }, delay);
    retry = { start, timer, message };
  }

  async function load(start: number) {
    const ctrl = new AbortController();
    const timer = window.setTimeout(() => ctrl.abort(), 45000);
    request = { start, ctrl, timer };
    try {
      const response = await fetch(`${url}?start_s=${start}`, {
        credentials: "include", cache: "no-store", signal: ctrl.signal,
      });
      const body = await response.json().catch(() => null);
      if (request?.ctrl !== ctrl) return;
      const data: CaptionWindow | undefined = body?.data;
      if (!response.ok || !data || data.start_s !== start || data.end_s !== start + WINDOW_S) {
        throw new Error(body?.message || "字幕读取失败");
      }
      if (data.state === "no_audio") {
        stopped = true;
        report(true, "此录像无音轨");
      } else if (data.state === "busy") {
        retryLater(start, "字幕识别繁忙，正在重试…", 1500);
      } else if (data.state === "ready" && Array.isArray(data.cues)) {
        store(data);
        failures = 0;
      } else {
        throw new Error("字幕读取失败");
      }
    } catch (error) {
      if (request?.ctrl !== ctrl) return;
      const message = ctrl.signal.aborted ? "字幕读取超时" : error instanceof Error ? error.message : "字幕读取失败";
      failures++;
      if (failures <= 2) retryLater(start, "字幕加载失败，正在重试…", 1500 * failures);
      else {
        stopped = true;
        report(true, `${message}，请重新开启字幕`);
      }
    } finally {
      window.clearTimeout(timer);
      if (request?.ctrl === ctrl) {
        request = undefined;
        sync();
      }
    }
  }

  function sync() {
    if (!active || stopped || disposed || seekTimer !== undefined || video.seeking) return;
    if (video.ended) {
      cancel();
      report(true, "");
      return;
    }
    const now = video.currentTime;
    const current = Math.floor(now / WINDOW_S) * WINDOW_S;
    const next = current + WINDOW_S;
    const ready = windows.has(current);
    const prefetch = !video.paused && next < video.duration && next - now <= 6 * video.playbackRate;
    const wanted = !ready ? current : prefetch && !windows.has(next) ? next : null;
    if ((request && request.start !== wanted) || (retry && retry.start !== wanted)) cancel();
    report(true, ready ? "" : retry?.message ?? "正在生成字幕…");
    if (wanted !== null && !request && !retry) void load(wanted);
  }

  function seeking() {
    if (!active) return;
    cancel();
    failures = 0;
  }

  function seeked() {
    if (!active) return;
    window.clearTimeout(seekTimer);
    seekTimer = window.setTimeout(() => {
      seekTimer = undefined;
      sync();
    }, 180);
  }

  function modeChanged() {
    const enabled = track.mode === "showing";
    if (disposed || enabled === active) return;
    active = enabled;
    stopped = false;
    failures = 0;
    if (active) {
      report(true, "正在生成字幕…");
      sync();
    } else {
      clear();
      report(false, "");
    }
  }

  const events = ["loadedmetadata", "timeupdate", "play", "pause", "ratechange", "ended"];
  for (const event of events) video.addEventListener(event, sync);
  video.addEventListener("seeking", seeking);
  video.addEventListener("seeked", seeked);
  tracks.addEventListener("change", modeChanged);
  return {
    toggle() {
      track.mode = active ? "disabled" : "showing";
      modeChanged();
    },
    dispose() {
      disposed = true;
      for (const event of events) video.removeEventListener(event, sync);
      video.removeEventListener("seeking", seeking);
      video.removeEventListener("seeked", seeked);
      tracks.removeEventListener("change", modeChanged);
      clear();
      track.mode = "disabled";
    },
  };
}
