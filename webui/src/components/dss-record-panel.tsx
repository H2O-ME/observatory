import { useCallback, useEffect, useState } from "react";
import { Circle, Square } from "lucide-react";

import { Button } from "@/components/ui/button";
import { cn } from "@/lib/utils";
import { useAuth } from "@/store/auth";

interface RecordTask {
  cid: string;
  started_at_ms: number;
  quality: string;
  running: boolean;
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


/**
 * WebDAV 云存储配置（仅管理员）。自监控页去重后搬入录制中心页尾统一维护；
 * 上传成功且远程大小校验一致后服务器本地副本自动删除，不再保留（磁盘只留
 * 尚未上传成功的段，下次续传补齐）。
 */
export function WebDavSettings() {
  const isAdmin = useAuth((s) => s.role === "admin");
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
    if (!isAdmin) return;
    void load();
    const t = window.setInterval(() => void load(), 8000);
    return () => window.clearInterval(t);
  }, [isAdmin, load]);

  if (!isAdmin || !cfg) return null;

  const payload = () => ({
    enabled: cfg.enabled,
    url: cfg.url,
    username: cfg.username,
    password: password || undefined,
    remote_dir: cfg.remote_dir,
    // 上传成功即删本地，不再保留副本——后端 keep_local 已无意义，固定 false。
    keep_local: false,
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
        if (!silent) setMsg("已保存 WebDAV 配置。之后每段录像合成完成会自动上传，上传成功即删除服务器本地副本。");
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
            每段录像合成 MP4 后自动后台限速上传到 WebDAV；上传校验成功后自动删除服务器本地副本（只留未传成功的段续传），回放与下载会从 WebDAV 流式读取。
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
      <label className="flex items-center gap-2 text-xs">
        <input type="checkbox" checked={cfg.allow_private} onChange={(e) => setCfg({ ...cfg, allow_private: e.target.checked })} />
        允许内网私有 IP（NAS 在内网时勾选）
      </label>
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
