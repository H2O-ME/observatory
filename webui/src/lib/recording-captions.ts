// Custom-rendered recording captions: we drive cues ourselves instead of native
// WebVTT tracks so the overlay style/position is consistent on desktop & watch.
const WINDOW_S = 16;

type CaptionCue = { start_s: number; end_s: number; text: string };
type CaptionWindow = {
  state: "ready" | "busy" | "no_audio";
  start_s: number;
  end_s: number;
  cues: CaptionCue[];
};

export function attachRecordingCaptions(
  video: HTMLVideoElement,
  name: string,
  report: (enabled: boolean, status: string, text: string) => void,
) {
  const windows = new Map<number, CaptionCue[]>();
  const url = `/api/v1/dss/record/files/${encodeURIComponent(name)}/captions`;
  let active = false;
  let stopped = false;
  let disposed = false;
  let currentText = "";
  let request: { start: number; timer: number } | undefined;
  let retry: { start: number; timer: number; message: string } | undefined;
  let failures = 0;
  let seekTimer: number | undefined;

  function setText(text: string) {
    if (text !== currentText) {
      currentText = text;
      report(true, lastStatus, text);
    }
  }

  let lastStatus = "";

  function publishStatus(message: string) {
    lastStatus = message;
    report(true, message, currentText);
  }

  function clearRetry() {
    window.clearTimeout(retry?.timer);
    retry = undefined;
    window.clearTimeout(seekTimer);
    seekTimer = undefined;
  }

  function cancelAll() {
    window.clearTimeout(request?.timer);
    request = undefined;
    clearRetry();
  }

  function clearWindows() {
    windows.clear();
    currentText = "";
  }

  function textAt(now: number): string {
    for (const cues of windows.values()) {
      for (const cue of cues) {
        if (now >= cue.start_s && now < cue.end_s && cue.text) return cue.text;
      }
    }
    return "";
  }

  function store(data: CaptionWindow) {
    const clean: CaptionCue[] = [];
    for (const item of data.cues) {
      if (!item.text || !(data.start_s <= item.start_s && item.start_s < item.end_s && item.end_s <= data.end_s)) continue;
      clean.push({ start_s: item.start_s, end_s: item.end_s, text: item.text });
    }
    windows.set(data.start_s, clean);
    if (windows.size > 8) {
      const distance = (t: number) => Math.abs(t + WINDOW_S / 2 - video.currentTime);
      const oldest = [...windows.keys()].reduce((a, b) => distance(a) > distance(b) ? a : b);
      windows.delete(oldest);
    }
  }

  function retryLater(start: number, message: string, delay: number) {
    window.clearTimeout(retry?.timer);
    const timer = window.setTimeout(() => {
      retry = undefined;
      sync();
    }, delay);
    retry = { start, timer, message };
  }

  async function load(start: number) {
    // Do not abort previous HTTP requests on window changes: backend keeps one
    // job slot and cancels work when its last waiter disconnects. Let them finish.
    const controller = new AbortController();
    request = { start, timer: window.setTimeout(() => controller.abort(), 45000) };
    const localReq = request;
    try {
      const response = await fetch(`${url}?start_s=${start}`, {
        credentials: "include", cache: "no-store", signal: controller.signal,
      });
      const body = await response.json().catch(() => null);
      if (disposed) return;
      const data: CaptionWindow | undefined = body?.data;
      if (!response.ok || !data || data.start_s !== start || data.end_s !== start + WINDOW_S) {
        throw new Error(body?.message || "字幕读取失败");
      }
      if (data.state === "no_audio") {
        stopped = true;
        publishStatus("此录像无音轨");
      } else if (data.state === "busy") {
        failures = Math.min(failures + 1, 5);
        retryLater(start, "字幕排队中…", 1200 * failures);
      } else if (data.state === "ready" && Array.isArray(data.cues)) {
        store(data);
        failures = 0;
      } else {
        throw new Error("字幕读取失败");
      }
    } catch {
      if (disposed) return;
      failures++;
      if (failures <= 4) retryLater(start, "字幕加载中…", 1500 * failures);
      else {
        stopped = true;
        publishStatus("字幕暂时不可用");
      }
    } finally {
      window.clearTimeout(localReq.timer);
      if (request === localReq) {
        request = undefined;
        sync();
      }
    }
  }

  function sync() {
    if (!active || disposed) return;
    setText(textAt(video.currentTime));
    if (stopped || video.ended) {
      if (stopped) publishStatus(lastStatus);
      return;
    }
    const now = video.currentTime;
    const current = Math.floor(now / WINDOW_S) * WINDOW_S;
    const ready = windows.has(current);
    publishStatus(ready ? "" : retry?.message ?? "字幕加载中…");
    if (request || retry) return;
    if (!ready) {
      void load(current);
    } else {
      // Sequential prefetch only after current window is cached.
      const next = current + WINDOW_S;
      const prefetch = !video.paused && next < video.duration && next - now <= 6 * video.playbackRate;
      if (prefetch && !windows.has(next)) void load(next);
    }
  }

  function seeking() {
    if (!active) return;
    clearRetry();
    failures = 0;
    setText("");
  }

  function seeked() {
    if (!active) return;
    window.clearTimeout(seekTimer);
    seekTimer = window.setTimeout(() => {
      seekTimer = undefined;
      sync();
    }, 120);
  }

  const events = ["loadedmetadata", "timeupdate", "play", "pause", "ratechange", "ended"];
  for (const event of events) video.addEventListener(event, sync);
  video.addEventListener("seeking", seeking);
  video.addEventListener("seeked", seeked);
  const ticker = window.setInterval(() => {
    if (active && !disposed) setText(textAt(video.currentTime));
  }, 250);

  return {
    toggle() {
      active = !active;
      stopped = false;
      failures = 0;
      if (active) {
        publishStatus("字幕加载中…");
        sync();
      } else {
        cancelAll();
        clearWindows();
        currentText = "";
        lastStatus = "";
        report(false, "", "");
      }
    },
    dispose() {
      disposed = true;
      window.clearInterval(ticker);
      for (const event of events) video.removeEventListener(event, sync);
      video.removeEventListener("seeking", seeking);
      video.removeEventListener("seeked", seeked);
      cancelAll();
      clearWindows();
    },
  };
}
