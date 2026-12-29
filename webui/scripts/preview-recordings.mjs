import { readFileSync } from "node:fs";
import { recordingFixtures } from "./preview-data.mjs";

// Local only. There is one silent timecode clip, never a camera or a user file.
const sample = readFileSync(new URL("./recording-sample.mp4", import.meta.url));

function serveClip(req, res, download) {
  const headers = { "Content-Type": "video/mp4", "Accept-Ranges": "bytes", "Cache-Control": "no-store" };
  if (download) headers["Content-Disposition"] = 'attachment; filename="recording-sample.mp4"';
  const range = /^bytes=(\d+)-(\d*)$/.exec(req.headers.range || "");
  const start = range ? Number(range[1]) : 0;
  const end = range?.[2] ? Math.min(Number(range[2]), sample.length - 1) : sample.length - 1;
  if (start > end) {
    res.writeHead(416, { "Content-Range": `bytes */${sample.length}` });
    res.end();
    return;
  }
  if (range) headers["Content-Range"] = `bytes ${start}-${end}/${sample.length}`;
  res.writeHead(range ? 206 : 200, { ...headers, "Content-Length": end - start + 1 });
  res.end(sample.subarray(start, end + 1));
}

export function createPreviewRecordings(now) {
  const { cameras, tasks, files } = recordingFixtures(now());
  const byId = new Map(cameras.map((camera) => [camera.id, camera.name]));
  const active = new Map(tasks.map((task) => [task.cid, task]));

  function finish(task, time) {
    task.running = false;
    task.state = "done";
    task.remaining_s = 0;
    const date = new Date(task.record_started_at_ms);
    const stamp = new Date(date.getTime() - date.getTimezoneOffset() * 60000).toISOString().slice(0, 19).replace("T", "_").replaceAll(":", "-");
    const name = `${stamp}_demo-${byId.get(task.cid)}.mp4`;
    if (files.some((file) => file.name === name)) return;
    files.unshift({ name, cid: task.cid, label: task.label, started_at_ms: task.record_started_at_ms,
      size_bytes: sample.length, has_audio: false, complete: true });
    task.output_files.push(name);
    task.segments_done = task.output_files.length;
    task.elapsed_s = Math.max(0, Math.floor((time - task.record_started_at_ms) / 1000));
  }

  function tick(time) {
    for (const task of active.values()) {
      if (!task.running || time < task.start_at_ms) continue;
      task.scheduled = false;
      task.state = "recording";
      task.record_started_at_ms ||= task.start_at_ms;
      task.elapsed_s = Math.floor((time - task.record_started_at_ms) / 1000);
      task.remaining_s = task.duration_s == null ? null : Math.max(0, task.duration_s - task.elapsed_s);
      if (task.remaining_s === 0) finish(task, task.record_started_at_ms + 1000 * task.duration_s);
    }
  }

  function snapshot(data) {
    tick(now());
    if (data.tasks) data.tasks = [...active.values()];
    if (data.files) data.files = files;
    if (data.storage) {
      data.storage.local_recordings_bytes = files.reduce((sum, file) => sum + (file.webdav ? 0 : file.size_bytes), 0);
      const status = data.storage.webdav_status;
      status.queued_files = files.filter((file) => file.upload_state === "queued").map((file) => file.name);
      status.pending = status.queued_files.length;
      if (!files.some((file) => file.name === status.upload_file)) status.upload_file = "";
    }
  }

  function handle(req, res, url, json, env) {
    const route = url.pathname.slice("/api/v1/dss/record/".length);
    const time = now();
    tick(time);
    const reply = (data) => { json(res, 200, env({ ...data, mock: true })); return true; };
    const fail = (message) => { json(res, 400, { code: "BAD_REQUEST", message }); return true; };
    if (req.method === "POST" && route === "start") {
      const body = req.body ?? {};
      const cids = Array.isArray(body.cids) ? body.cids : [body.cid];
      const start = body.start_at_ms ?? time;
      if (!Number.isFinite(start) || start < time - 60000 || start > time + 30 * 86400000) return fail("预约时间无效");
      const started = [], errors = [];
      for (const cid of new Set(cids)) {
        const label = byId.get(cid);
        if (!label || active.get(cid)?.running) {
          errors.push({ cid, label: label || "未知机位", message: label ? "已录制或预约" : "找不到机位" });
          continue;
        }
        const task = { cid, label, quality: body.quality || "720p", with_audio: body.with_audio ?? true,
          duration_s: body.duration_s ?? null, start_at_ms: start, record_started_at_ms: start > time ? 0 : time,
          scheduled: start > time, state: start > time ? "scheduled" : "recording", running: true,
          elapsed_s: 0, remaining_s: body.duration_s ?? null, last_error: "", segments_done: 0, output_files: [] };
        active.set(cid, task);
        started.push(task);
      }
      if (!started.length) return fail(errors[0]?.message || "请选择机位");
      return reply({ ok: !errors.length, tasks: started, task: started[0], errors });
    }
    if (req.method === "POST" && (route === "stop" || route === "dismiss")) {
      const task = active.get(url.searchParams.get("cid"));
      if (!task || task.running !== (route === "stop")) return fail("任务状态已变化，请刷新");
      if (task.running && !task.scheduled) finish(task, time);
      else active.delete(task.cid);
      return reply({ ok: true });
    }
    const file = /^files\/([^/]+)(\/play)?$/.exec(route);
    if (!file) return false;
    const index = files.findIndex((item) => item.name === decodeURIComponent(file[1]));
    if (index < 0) return fail("演示录像不存在");
    if (req.method === "DELETE" && !file[2]) {
      files.splice(index, 1);
      return reply({ ok: true });
    }
    if (req.method !== "GET") return false;
    serveClip(req, res, !file[2]);
    return true;
  }
  return { handle, snapshot };
}
