import { useCallback, useEffect, useState } from "react";
import { Circle, Download, RefreshCw, Square, Trash2 } from "lucide-react";

import { Button } from "@/components/ui/button";
import { cn } from "@/lib/utils";
import { useAuth } from "@/store/auth";

interface CamLike {
  id: string;
  org?: string;
  group?: string;
  name?: string;
}

interface RecordTask {
  cid: string;
  started_at_ms: number;
  quality: string;
  running: boolean;
}

interface RecordFile {
  name: string;
  cid: string;
  label: string;
  started_at_ms: number;
  size_bytes: number;
  has_audio: boolean;
  complete: boolean;
  webdav?: boolean;
}

interface WebDavConfig {
  enabled: boolean;
  url: string;
  username: string;
  has_password: boolean;
  remote_dir: string;
  keep_local: boolean;
  allow_private: boolean;
  upload_mbps: number;
  status?: { running: boolean; pending: number; last_error: string; last_upload_at_ms: number; last_file: string; uploaded_count: number };
}

function shortLabel(cam: CamLike): string {
  return (cam.name || cam.org || cam.id.split("$")[0] || cam.id).trim();
}

function fmtSize(n: number): string {
  if (n >= 1024 * 1024 * 1024) return `${(n / (1024 * 1024 * 1024)).toFixed(2)} GB`;
  if (n >= 1024 * 1024) return `${(n / (1024 * 1024)).toFixed(1)} MB`;
  return `${Math.max(1, Math.round(n / 1024))} KB`;
}

function fmtTime(ms: number): string {
  if (!ms) return "";
  const d = new Date(ms);
  const pad = (v: number) => String(v).padStart(2, "0");
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

function withCredentials(url: string): string {
  return url;
}

export function DssQuickRecordButton({ cid }: { cid: string }) {
  const [recording, setRecording] = useState(false);
  const [busy, setBusy] = useState(false);

  const refresh = useCallback(async () => {
    try {
      const r = await fetch("/api/v1/dss/record/tasks", { credentials: "include" });
      const j = await r.json();
      const list: RecordTask[] = j?.data?.tasks || [];
      setRecording(list.some((t) => t.cid === cid && t.running));
    } catch {
      /* keep state */
    }
  }, [cid]);

  useEffect(() => {
    void refresh();
    const t = window.setInterval(() => void refresh(), 8000);
    return () => window.clearInterval(t);
  }, [refresh]);

  const toggle = async () => {
    setBusy(true);
    try {
      const url = recording ? `/api/v1/dss/record/stop?cid=${encodeURIComponent(cid)}` : "/api/v1/dss/record/start";
      const r = await fetch(url, {
        method: "POST",
        credentials: "include",
        headers: { "Content-Type": "application/json" },
        body: recording ? undefined : JSON.stringify({ cid, quality: "720p" }),
      });
      if (r.ok) {
        setRecording(!recording);
      }
    } finally {
      setBusy(false);
    }
  };

  return (
    <button
      type="button"
      onClick={() => void toggle()}
      disabled={busy}
      title={recording ? "停止服务器后台录制（含音频）" : "开启服务器后台录制（含音频，不影响看直播）"}
      style={
        recording
          ? { borderColor: "rgba(239,68,68,0.6)", backgroundColor: "rgba(239,68,68,0.15)", color: "#dc2626" }
          : undefined
      }
      className={cn(
        "inline-flex h-8 items-center gap-1.5 rounded-md border px-2.5 text-xs font-medium transition-colors",
        recording ? "" : "border-border bg-card text-muted-foreground hover:bg-accent",
      )}
    >
      {recording ? (
        <Square className="size-3 fill-current" />
      ) : (
        <Circle className="size-3" style={{ fill: "#ef4444", color: "#ef4444" }} />
      )}
      {recording ? "录制中" : "录制"}
    </button>
  );
}

function WebDavSettings() {
  const [cfg, setCfg] = useState<WebDavConfig | null>(null);
  const [password, setPassword] = useState("");
  const [msg, setMsg] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  const load = useCallback(async () => {
    try {
      const r = await fetch("/api/v1/dss/record/webdav/config", { credentials: "include" });
      const j = await r.json();
      if (j?.data?.config) setCfg(j.data.config);
    } catch {
      setMsg("读取 WebDAV 配置失败");
    }
  }, []);

  useEffect(() => {
    void load();
    const t = window.setInterval(() => void load(), 8000);
    return () => window.clearInterval(t);
  }, [load]);

  if (!cfg) return null;

  const payload = () => ({
    enabled: cfg.enabled,
    url: cfg.url,
    username: cfg.username,
    password: password || undefined,
    remote_dir: cfg.remote_dir,
    keep_local: cfg.keep_local,
    allow_private: cfg.allow_private,
    upload_mbps: cfg.upload_mbps,
  });

  const save = async (silent = false) => {
    setBusy(true);
    if (!silent) setMsg(null);
    try {
      const r = await fetch("/api/v1/dss/record/webdav/config", {
        method: "POST",
        credentials: "include",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload()),
      });
      const j = await r.json();
      if (r.ok && j?.data?.config) {
        setCfg(j.data.config);
        setPassword("");
        if (!silent) setMsg("已保存 WebDAV 配置。之后每段录像合成完成会自动上传。");
        return true;
      }
      setMsg(j?.message || "保存失败，请检查 WebDAV 地址");
      return false;
    } finally {
      setBusy(false);
    }
  };

  const test = async () => {
    setBusy(true);
    setMsg("正在保存并测试 WebDAV 连接…");
    try {
      const r0 = await fetch("/api/v1/dss/record/webdav/config", {
        method: "POST",
        credentials: "include",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload()),
      });
      const j0 = await r0.json();
      if (!r0.ok || !j0?.data?.config) {
        setMsg(j0?.message || "保存失败，无法测试");
        return;
      }
      setCfg(j0.data.config);
      setPassword("");
      const r = await fetch("/api/v1/dss/record/webdav/test", { method: "POST", credentials: "include" });
      const j = await r.json();
      setMsg(j?.data?.message || j?.message || "测试完成");
      void load();
    } finally {
      setBusy(false);
    }
  };

  return (
    <section className="rounded-xl border border-border bg-card p-3 sm:p-4 space-y-3">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div>
          <h3 className="text-sm font-semibold">WebDAV 云存储（NAS / 网盘）</h3>
          <p className="text-xs text-muted-foreground">
            每段录像合成 MP4 后自动后台限速上传到 WebDAV；上传成功后可自动释放服务器本地磁盘，回放与下载会从 WebDAV 流式读取。
          </p>
        </div>
        <label className="flex items-center gap-2 text-xs font-medium">
          <input type="checkbox" checked={cfg.enabled} onChange={(e) => setCfg({ ...cfg, enabled: e.target.checked })} />
          启用 WebDAV 上传
        </label>
      </div>
      <div className="grid gap-2 text-xs sm:grid-cols-2 lg:grid-cols-3">
        <label className="space-y-1">
          <span className="text-muted-foreground">WebDAV 地址（如 https://nas.example.com:5006/dav）</span>
          <input
            value={cfg.url}
            onChange={(e) => setCfg({ ...cfg, url: e.target.value })}
            placeholder="https://…/dav"
            className="h-9 w-full rounded-md border border-border bg-background px-2"
          />
        </label>
        <label className="space-y-1">
          <span className="text-muted-foreground">远端目录</span>
          <input
            value={cfg.remote_dir}
            onChange={(e) => setCfg({ ...cfg, remote_dir: e.target.value })}
            placeholder="dss-recordings"
            className="h-9 w-full rounded-md border border-border bg-background px-2"
          />
        </label>
        <label className="space-y-1">
          <span className="text-muted-foreground">上传限速（Mbps）</span>
          <input
            type="number"
            min={1}
            max={200}
            value={cfg.upload_mbps}
            onChange={(e) => setCfg({ ...cfg, upload_mbps: Number(e.target.value) || 8 })}
            className="h-9 w-full rounded-md border border-border bg-background px-2"
          />
        </label>
        <label className="space-y-1">
          <span className="text-muted-foreground">账号</span>
          <input
            value={cfg.username}
            onChange={(e) => setCfg({ ...cfg, username: e.target.value })}
            autoComplete="off"
            className="h-9 w-full rounded-md border border-border bg-background px-2"
          />
        </label>
        <label className="space-y-1 sm:col-span-1 lg:col-span-2">
          <span className="text-muted-foreground">密码（留空表示不修改已保存密码）</span>
          <input
            type="password"
            value={password}
            onChange={(e) => setPassword(e.target.value)}
            placeholder={cfg.has_password ? "已保存密码（未修改请留空）" : "输入密码"}
            autoComplete="new-password"
            className="h-9 w-full rounded-md border border-border bg-background px-2"
          />
        </label>
      </div>
      <div className="flex flex-wrap items-center gap-4 text-xs">
        <label className="flex items-center gap-2">
          <input type="checkbox" checked={cfg.keep_local} onChange={(e) => setCfg({ ...cfg, keep_local: e.target.checked })} />
          上传后仍保留服务器本地副本
        </label>
        <label className="flex items-center gap-2">
          <input type="checkbox" checked={cfg.allow_private} onChange={(e) => setCfg({ ...cfg, allow_private: e.target.checked })} />
          允许内网私有 IP（NAS 在内网时勾选）
        </label>
      </div>
      <div className="flex flex-wrap items-center gap-2">
        <Button size="sm" disabled={busy} onClick={() => void save()}>保存配置</Button>
        <Button size="sm" variant="outline" disabled={busy || !cfg.url} onClick={() => void test()}>保存并测试连接</Button>
        {cfg.status ? (
          <span className="text-xs text-muted-foreground">
            {cfg.status.running ? `上传中（排队 ${cfg.status.pending}）` : `空闲 · 已上传 ${cfg.status.uploaded_count} 个`} · 限速上传不影响前台直播
          </span>
        ) : null}
      </div>
      {cfg.status?.last_error ? <p className="text-xs" style={{ color: "#dc2626" }}>上传告警：{cfg.status.last_error}</p> : null}
      {msg ? <p className="text-xs text-muted-foreground" role="status">{msg}</p> : null}
    </section>
  );
}

export function DssRecordPanel({ cameras }: { cameras: CamLike[] }) {
  const isAdmin = useAuth((s) => s.role === "admin");
  const [tasks, setTasks] = useState<RecordTask[]>([]);
  const [files, setFiles] = useState<RecordFile[]>([]);
  const [selected, setSelected] = useState<string>("");
  const [msg, setMsg] = useState<string | null>(null);
  const [playSrc, setPlaySrc] = useState<string | null>(null);

  const refresh = useCallback(async () => {
    try {
      const [rt, rf] = await Promise.all([
        fetch("/api/v1/dss/record/tasks", { credentials: "include" }),
        fetch("/api/v1/dss/record/files", { credentials: "include" }),
      ]);
      const jt = await rt.json();
      const jf = await rf.json();
      setTasks(jt?.data?.tasks || []);
      setFiles(jf?.data?.files || []);
    } catch {
      setMsg("读取录制状态失败");
    }
  }, []);

  useEffect(() => {
    void refresh();
    const t = window.setInterval(() => void refresh(), 5000);
    return () => window.clearInterval(t);
  }, [refresh]);

  useEffect(() => {
    if (!selected && cameras.length) {
      const seg1 = cameras.find((c) => c.id.startsWith("1000043")) || cameras[0];
      setSelected(seg1.id);
    }
  }, [cameras, selected]);

  const start = async () => {
    if (!selected) return;
    setMsg(null);
    const r = await fetch("/api/v1/dss/record/start", {
      method: "POST",
      credentials: "include",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ cid: selected, quality: "720p" }),
    });
    const j = await r.json().catch(() => null);
    setMsg(r.ok ? "已在服务器后台开始录制（含音频），关闭网页也会继续。" : (j?.message || "启动录制失败"));
    void refresh();
  };

  const stop = async (cid: string) => {
    await fetch(`/api/v1/dss/record/stop?cid=${encodeURIComponent(cid)}`, { method: "POST", credentials: "include" });
    void refresh();
  };

  const remove = async (name: string) => {
    await fetch(`/api/v1/dss/record/files/${encodeURIComponent(name)}`, { method: "DELETE", credentials: "include" });
    if (playSrc && playSrc.includes(name)) setPlaySrc(null);
    void refresh();
  };

  const runningMap = new Map(tasks.filter((t) => t.running).map((t) => [t.cid, t]));

  return (
    <div className="space-y-4">
      <section className="rounded-xl border border-border bg-card p-3 sm:p-4 space-y-3">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div>
            <h2 className="text-sm font-semibold">服务器后台录制（含现场音频）</h2>
            <p className="text-xs text-muted-foreground">录制在服务器独立运行，关闭网页或切后台均不中断；720p 高清高压缩存储（每 10 分钟一段约 25~45MB），音频中断自动重连补静音。需要多选通道、画质/时长/预约与预估大小时，去「录制中心」。</p>
          </div>
          <Button variant="outline" size="sm" onClick={() => void refresh()}>
            <RefreshCw className="size-3.5" /> 刷新
          </Button>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <select
            value={selected}
            onChange={(e) => setSelected(e.target.value)}
            className="h-9 min-w-0 flex-1 rounded-md border border-border bg-background px-2 text-sm"
            aria-label="选择要录制的监控"
          >
            {cameras.map((c) => (
              <option key={c.id} value={c.id}>
                {(c.group || c.org || "")} · {shortLabel(c)} {runningMap.has(c.id) ? "（录制中）" : ""}
              </option>
            ))}
          </select>
          {selected && runningMap.has(selected) ? (
            <Button
              variant="outline"
              size="sm"
              style={{ borderColor: "#ef4444", color: "#dc2626" }}
              onClick={() => void stop(selected)}
            >
              <Square className="size-3.5" /> 停止录制
            </Button>
          ) : (
            <Button size="sm" onClick={() => void start()} disabled={!selected}>
              <Circle className="size-3 fill-current" /> 开始录制
            </Button>
          )}
        </div>
        {msg ? <p className="text-xs text-muted-foreground" role="status">{msg}</p> : null}
        {tasks.filter((t) => t.running).length > 0 ? (
          <div className="flex flex-wrap gap-2">
            {tasks.filter((t) => t.running).map((t) => {
              const cam = cameras.find((c) => c.id === t.cid);
              return (
                <div
                  key={t.cid}
                  style={{ borderColor: "rgba(239,68,68,0.4)", backgroundColor: "rgba(239,68,68,0.1)" }}
                  className="flex items-center gap-2 rounded-md border px-2.5 py-1 text-xs"
                >
                  <span className="size-2 rounded-full animate-pulse" style={{ backgroundColor: "#ef4444" }} />
                  <span>{cam ? shortLabel(cam) : t.cid}</span>
                  <button type="button" style={{ color: "#dc2626" }} className="underline" onClick={() => void stop(t.cid)}>停止</button>
                </div>
              );
            })}
          </div>
        ) : null}
      </section>

      {isAdmin ? <WebDavSettings /> : null}

      {playSrc ? (
        <section className="rounded-xl border border-border bg-card p-3 space-y-2">
          <div className="flex items-center justify-between">
            <span className="text-xs font-medium">回放录像（含音频）</span>
            <Button variant="ghost" size="sm" onClick={() => setPlaySrc(null)}>关闭回放</Button>
          </div>
          <video key={playSrc} src={playSrc} controls autoPlay playsInline className="w-full max-h-[420px] rounded bg-black" />
        </section>
      ) : null}

      <section className="rounded-xl border border-border bg-card p-3 sm:p-4 space-y-2">
        <h3 className="text-sm font-semibold">录像文件（{files.length}）</h3>
        {files.length === 0 ? <p className="text-xs text-muted-foreground">暂无录像文件。</p> : null}
        <div className="divide-y divide-border">
          {files.map((f) => (
            <div key={f.name} className="flex flex-wrap items-center justify-between gap-2 py-2 text-xs">
              <div className="min-w-0">
                <div className="font-medium text-sm">
                  {f.label || f.cid} <span className="text-muted-foreground font-normal">{fmtTime(f.started_at_ms)}</span>
                  {!f.complete ? <span className="ml-1.5" style={{ color: "#d97706" }}>[录制中]</span> : null}
                  {f.has_audio ? (
                    <span className="ml-1.5" style={{ color: "#059669" }}>[含声音]</span>
                  ) : (
                    <span className="ml-1.5" style={{ color: "#dc2626" }}>[无声音]</span>
                  )}
                  {f.webdav ? <span className="ml-1.5" style={{ color: "#2563eb" }}>[WebDAV]</span> : null}
                </div>
                <div className="text-muted-foreground">{fmtSize(f.size_bytes)} · {f.name}</div>
              </div>
              <div className="flex items-center gap-1.5">
                <Button
                  variant="outline"
                  size="sm"
                  disabled={!f.complete}
                  onClick={() => setPlaySrc(withCredentials(`/api/v1/dss/record/files/${encodeURIComponent(f.name)}/play`))}
                >
                  回放
                </Button>
                <a
                  href={`/api/v1/dss/record/files/${encodeURIComponent(f.name)}?download=1`}
                  download={f.name}
                  className="inline-flex h-8 items-center gap-1 rounded-md border border-border px-2.5 hover:bg-accent"
                >
                  <Download className="size-3.5" /> 下载
                </a>
                <Button variant="ghost" size="icon-sm" aria-label="删除录像" onClick={() => void remove(f.name)}>
                  <Trash2 className="size-3.5 text-muted-foreground" />
                </Button>
              </div>
            </div>
          ))}
        </div>
      </section>
    </div>
  );
}
