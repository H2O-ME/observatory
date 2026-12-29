import { useCallback, useEffect, useRef, useState } from "react";
import { Check, ChevronDown, Circle, Square } from "lucide-react";

import { ErrorBlock, LoadingBlock } from "@/components/async-state";
import { Panel } from "@/components/panel";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible";
import { Field, FieldGroup, FieldLabel } from "@/components/ui/field";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectGroup, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { ToggleGroup, ToggleGroupItem } from "@/components/ui/toggle-group";
import { camBranch, shortCamName, type DssCamLike } from "@/lib/dss-campus";
import { cn } from "@/lib/utils";
import { useAuth } from "@/store/auth";

type ChannelView = "campus2d" | "campus3d" | "groups";

export function DssChannelToolbar({ isWatch, view, onViewChange }: {
  isWatch: boolean;
  view: ChannelView;
  onViewChange: (view: ChannelView) => void;
}) {
  return (
    <Tabs className="min-w-0 w-full lg:w-fit" value={view} onValueChange={(next) => {
      if (next === "campus2d" || next === "campus3d" || next === "groups") onViewChange(next);
    }}>
      <TabsList aria-label="通道视图" className="w-full">
        <TabsTrigger value="campus2d">楼层</TabsTrigger>
        {!isWatch ? <TabsTrigger value="campus3d">3D 导览</TabsTrigger> : null}
        <TabsTrigger value="groups">分组</TabsTrigger>
      </TabsList>
    </Tabs>
  );
}

export function DssChannelGrid({
  cameras, onChoose, selected, running, lastViewedId, showGroup,
}: {
  cameras: DssCamLike[];
  onChoose: (id: string) => void;
  selected?: ReadonlySet<string>;
  running?: ReadonlyMap<string, { scheduled: boolean }>;
  lastViewedId?: string | null;
  showGroup?: boolean;
}) {
  return (
    <div className="grid min-w-0 grid-cols-1 gap-2 sm:grid-cols-2 lg:grid-cols-3 xl:grid-cols-4">
      {cameras.map((cam) => {
        const picked = selected?.has(cam.id);
        const task = running?.get(cam.id);
        const name = shortCamName(cam);
        const detail = showGroup ? camBranch(cam) : cam.id.split("$")[0];
        return (
          <Button
            key={cam.id}
            variant="outline"
            aria-pressed={picked}
            title={`${camBranch(cam)} · ${name} · ${cam.id}`}
            onClick={() => onChoose(cam.id)}
            className={cn(
              "h-auto min-h-11 min-w-0 justify-start gap-2 py-2 text-left whitespace-normal",
              picked && "border-primary bg-selected",
            )}
          >
            <span className="min-w-0 flex-1 [overflow-wrap:anywhere]">
              {name}
              {showGroup && detail && detail !== name ? <span className="block text-sm font-normal text-muted-foreground">{detail}</span> : null}
            </span>
            {task ? <span className="text-sm text-muted-foreground">{task.scheduled ? "已预约" : "录制中"}</span> : null}
            {lastViewedId === cam.id ? <span className="text-sm text-muted-foreground">上次查看</span> : null}
            {selected ? (
              picked ? <Check data-icon="inline-end" aria-label="已选" /> : <Square data-icon="inline-end" className="text-muted-foreground" aria-hidden />
            ) : null}
          </Button>
        );
      })}
    </div>
  );
}

interface RecordTask {
  cid: string;
  running: boolean;
  scheduled?: boolean;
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


const DURATION_PRESETS = [
  { value: "unlimited", label: "不限时长" },
  { value: "60", label: "1 分钟" },
  { value: "300", label: "5 分钟" },
  { value: "600", label: "10 分钟" },
  { value: "1800", label: "30 分钟" },
  { value: "3600", label: "1 小时" },
  { value: "custom", label: "自定义" },
] as const;

const REC_QUALITY_OPTIONS = [
  { value: "720p", label: "720p 省空间" },
  { value: "1080p", label: "1080p 高清" },
] as const;

function clientWallNowMs(): number {
  return performance.timeOrigin + performance.now();
}

function datetimeLocalNow(): string {
  const d = new Date(clientWallNowMs() + 5 * 60_000);
  d.setSeconds(0, 0);
  const pad = (n: number) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

/**
 * Live recording control with collapsible parameters.
 * Recording parameters (resolution, audio, duration, schedule) are independent of
 * the live viewer's quality setting and never force "unlimited duration".
 */
export function DssQuickRecordButton({ cid, isWatch }: { cid: string; isWatch: boolean }) {
  const [task, setTask] = useState<RecordTask | null | undefined>(undefined);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [checkFailed, setCheckFailed] = useState(false);
  const [open, setOpen] = useState(false);

  // Independent recording parameters (persisted per browser, never tied to live quality).
  const [recQuality, setRecQuality] = useState<"720p" | "1080p">("720p");
  const [withAudio, setWithAudio] = useState(() => !isWatch);
  const [durationPreset, setDurationPreset] = useState<string>("unlimited");
  const [customMinutes, setCustomMinutes] = useState("15");
  const [schedule, setSchedule] = useState(false);
  const [startAtLocal, setStartAtLocal] = useState(datetimeLocalNow);
  const request = useRef<AbortController | null>(null);

  useEffect(() => {
    setWithAudio(!isWatch);
  }, [isWatch]);

  const refresh = useCallback(async () => {
    if (request.current) return;
    const ctrl = new AbortController();
    request.current = ctrl;
    const timer = window.setTimeout(() => ctrl.abort(), 12000);
    try {
      const r = await fetch("/api/v1/dss/record/tasks", { credentials: "include", signal: ctrl.signal });
      const j = await r.json();
      if (!r.ok || !Array.isArray(j?.data?.tasks)) throw new Error();
      if (request.current !== ctrl) return;
      const list: RecordTask[] = j.data.tasks;
      setTask(list.find((t) => t.cid === cid && t.running) ?? null);
      setCheckFailed(false);
    } catch {
      if (request.current === ctrl) setCheckFailed(true);
    } finally {
      window.clearTimeout(timer);
      if (request.current === ctrl) request.current = null;
    }
  }, [cid]);

  useEffect(() => {
    if (busy) return;
    void refresh();
    const t = window.setInterval(() => void refresh(), 8000);
    return () => {
      window.clearInterval(t);
      request.current?.abort();
      request.current = null;
    };
  }, [busy, refresh]);

  const durationLabel =
    DURATION_PRESETS.find((p) => p.value === durationPreset)?.label ?? "不限时长";
  const effectiveDurationS = (() => {
    if (durationPreset === "unlimited") return null;
    if (durationPreset === "custom") {
      const mins = Number(customMinutes);
      return Number.isFinite(mins) && mins > 0 ? Math.round(mins * 60) : null;
    }
    return Number(durationPreset);
  })();

  const buildStartBody = (): Record<string, unknown> | null => {
    if (durationPreset !== "unlimited" && effectiveDurationS === null) {
      setError("请填写有效的录制时长（分钟）");
      return null;
    }
    if (effectiveDurationS !== null && (effectiveDurationS < 10 || effectiveDurationS > 7 * 86400)) {
      setError("录制时长需在 10 秒到 7 天之间");
      return null;
    }
    let startAtMs: number | undefined;
    if (schedule) {
      const ts = new Date(startAtLocal).getTime();
      if (!Number.isFinite(ts)) {
        setError("请选择有效的预约开始时间");
        return null;
      }
      if (ts < clientWallNowMs() + 15_000) {
        setError("预约开始时间至少比当前时间晚 15 秒");
        return null;
      }
      startAtMs = ts;
    }
    return {
      cid,
      quality: recQuality,
      with_audio: isWatch ? false : withAudio,
      duration_s: effectiveDurationS,
      start_at_ms: startAtMs ?? null,
    };
  };

  const submit = async (mode: "primary" | "start") => {
    if (busy || task === undefined || checkFailed) return;
    if (mode === "start" && task) return;
    const body = mode === "start" ? buildStartBody() : null;
    if (mode === "start" && body === null) return;
    setBusy(true);
    setError("");
    try {
      const stopping = mode === "primary" && Boolean(task);
      const url = stopping ? `/api/v1/dss/record/stop?cid=${encodeURIComponent(cid)}` : "/api/v1/dss/record/start";
      const r = await fetch(url, {
        method: "POST",
        credentials: "include",
        headers: { "Content-Type": "application/json" },
        body: stopping ? undefined : JSON.stringify(body ?? { cid, quality: "720p", with_audio: !isWatch }),
      });
      const result = await r.json().catch(() => null);
      if (!r.ok || result?.data?.errors?.length) {
        setError(result?.data?.errors?.[0]?.message || result?.message || "录制操作失败，请重试");
      } else if (mode === "start") {
        setOpen(false);
      }
    } catch {
      setError("提交结果未知，请核对录制状态");
    } finally {
      setTask(undefined);
      setBusy(false);
    }
  };

  if (checkFailed) {
    return <Button variant="outline" size="sm" onClick={() => void refresh()}>重试读取录制状态</Button>;
  }

  const primaryLabel = busy
    ? "提交中…"
    : task === undefined
      ? "读取中…"
      : task?.scheduled
        ? "取消预约"
        : task
          ? "停止录制"
          : "录制";

  return (
    <Collapsible open={open} onOpenChange={setOpen} className="contents">
      <div className="flex min-w-0 flex-wrap items-center gap-0.5">
        <Button
          size="sm"
          variant={task ? "secondary" : "outline"}
          onClick={() => void submit("primary")}
          disabled={busy || task === undefined}
          title={
            task
              ? task.scheduled ? "取消此通道的预约" : "停止服务器后台录制"
              : isWatch
                ? "按默认参数开始录制（可展开右侧设置调整）"
                : "按默认参数开始服务器后台录制（不影响看直播，可展开右侧设置调整）"
          }
        >
          {task ? <Square data-icon="inline-start" className="fill-current text-destructive" /> : <Circle data-icon="inline-start" className="fill-current text-destructive" />}
          {primaryLabel}
        </Button>
        <CollapsibleTrigger
          render={
            <Button
              size="icon-sm"
              variant={open ? "secondary" : "ghost"}
              aria-label={open ? "收起录制参数" : "展开录制参数设置"}
              title="设置本次录制参数（画质、音频、时长、预约）"
            />
          }
        >
          <ChevronDown
            className={cn("transition-transform", open && "[transform:rotate(180deg)]")}
            aria-hidden
          />
        </CollapsibleTrigger>
      </div>

      <CollapsibleContent className="w-full min-w-0 basis-full">
        <div className="w-full max-w-md rounded-lg border border-border bg-card p-3 text-card-foreground">
          <FieldGroup className="gap-3">
            <Field>
              <FieldLabel className="text-xs">录制画质（独立于直播清晰度）</FieldLabel>
              <ToggleGroup
                value={[recQuality]}
                onValueChange={([v]) => {
                  if (v === "720p" || v === "1080p") setRecQuality(v);
                }}
                className="w-full"
              >
                {REC_QUALITY_OPTIONS.map((opt) => (
                  <ToggleGroupItem key={opt.value} value={opt.value} className="flex-1">
                    {opt.label}
                  </ToggleGroupItem>
                ))}
              </ToggleGroup>
            </Field>

            <Field className="flex-row items-center justify-between gap-3">
              <FieldLabel htmlFor={`rec-audio-${cid}`} className="text-xs">
                录制音频{isWatch ? "（手表默认关闭）" : ""}
              </FieldLabel>
              <Switch
                id={`rec-audio-${cid}`}
                checked={isWatch ? false : withAudio}
                disabled={isWatch}
                onCheckedChange={(v) => setWithAudio(Boolean(v))}
              />
            </Field>

            <Field>
              <FieldLabel className="text-xs">录制时长</FieldLabel>
              <Select
                items={DURATION_PRESETS}
                value={durationPreset}
                onValueChange={(v) => v && setDurationPreset(String(v))}
              >
                <SelectTrigger className="w-full">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectGroup>
                    {DURATION_PRESETS.map((opt) => (
                      <SelectItem key={opt.value} value={opt.value}>{opt.label}</SelectItem>
                    ))}
                  </SelectGroup>
                </SelectContent>
              </Select>
            </Field>

            {durationPreset === "custom" ? (
              <Field>
                <FieldLabel htmlFor={`rec-custom-min-${cid}`} className="text-xs">自定义时长（分钟，至少 1 分钟）</FieldLabel>
                <Input
                  id={`rec-custom-min-${cid}`}
                  type="number"
                  min={1}
                  max={10080}
                  value={customMinutes}
                  onChange={(e) => setCustomMinutes(e.target.value)}
                />
              </Field>
            ) : null}

            <Field className="flex-row items-center justify-between gap-3">
              <FieldLabel htmlFor={`rec-schedule-${cid}`} className="text-xs">预约开始时间</FieldLabel>
              <Switch
                id={`rec-schedule-${cid}`}
                checked={schedule}
                onCheckedChange={(v) => {
                  const next = Boolean(v);
                  setSchedule(next);
                  if (next) setStartAtLocal(datetimeLocalNow());
                }}
              />
            </Field>

            {schedule ? (
              <Field>
                <FieldLabel htmlFor={`rec-start-at-${cid}`} className="text-xs">开始时间（设备后台定时开录）</FieldLabel>
                <Input
                  id={`rec-start-at-${cid}`}
                  type="datetime-local"
                  value={startAtLocal}
                  onChange={(e) => setStartAtLocal(e.target.value)}
                />
              </Field>
            ) : null}
          </FieldGroup>

          <div className="mt-3 flex flex-wrap items-center justify-between gap-2 border-t border-border pt-3">
            <span className="min-w-0 text-xs text-muted-foreground">
              {recQuality} · {!isWatch && withAudio ? "含音频" : "无音频"} · {durationLabel}
            </span>
            {task ? (
              <Button size="sm" variant="outline" disabled={busy} onClick={() => void submit("primary")}>
                停止当前任务
              </Button>
            ) : (
              <Button size="sm" disabled={busy || task === undefined} onClick={() => void submit("start")}>
                {schedule ? "提交预约" : "开始录制"}
              </Button>
            )}
          </div>
          <p className="mt-2 text-xs text-muted-foreground">
            录制在服务端后台进行，与当前观看画面互不影响；断流期间会自动重连续录。
          </p>
        </div>
        {error ? <p role="alert" className="mt-2 max-w-[22rem] text-xs text-destructive [overflow-wrap:anywhere]">{error}</p> : null}
      </CollapsibleContent>
      {!open && error ? <p role="alert" className="mt-1 max-w-full text-xs text-destructive [overflow-wrap:anywhere]">{error}</p> : null}
    </Collapsible>
  );
}


/**
 * WebDAV 云存储配置（仅管理员）。自监控页去重后搬入录制中心页尾统一维护；
 * 上传成功且远程大小校验一致后服务器本地副本自动删除，不再保留（磁盘只留
 * 尚未上传成功的段，下次续传补齐）。
 */
export function WebDavSettings() {
  const isAdmin = useAuth((s) => s.role === "admin");
  const [saved, setSaved] = useState<WebDavConfig | null>(null);
  const [draft, setDraft] = useState<WebDavConfig | null>(null);
  const [password, setPassword] = useState("");
  const [msg, setMsg] = useState<string | null>(null);
  const [failed, setFailed] = useState(false);
  const [loadError, setLoadError] = useState("");
  const [busy, setBusy] = useState(false);
  const pending = useRef<AbortController | null>(null);

  const load = useCallback(async () => {
    if (pending.current) return;
    const ctrl = new AbortController();
    pending.current = ctrl;
    const timer = window.setTimeout(() => ctrl.abort(), 15000);
    try {
      const r = await fetch("/api/v1/dss/record/webdav/config", { credentials: "include", signal: ctrl.signal });
      const j = await r.json().catch(() => null);
      if (pending.current !== ctrl) return;
      if (!r.ok || !j?.data?.config) {
        setLoadError(j?.message || `读取 WebDAV 配置失败（${r.status}）`);
        return;
      }
      setSaved(j.data.config);
      setLoadError("");
    } catch {
      if (pending.current === ctrl) setLoadError("读取 WebDAV 配置失败，请检查网络。");
    } finally {
      window.clearTimeout(timer);
      if (pending.current === ctrl) pending.current = null;
    }
  }, []);

  useEffect(() => {
    if (!isAdmin || busy) return;
    void load();
    const t = window.setInterval(() => void load(), 8000);
    return () => {
      window.clearInterval(t);
      pending.current?.abort();
      pending.current = null;
    };
  }, [isAdmin, busy, load]);

  if (!isAdmin) return null;
  if (!saved) return loadError
    ? <ErrorBlock message={loadError} retryable onRetry={() => void load()} />
    : <LoadingBlock rows={1} label="正在读取 WebDAV 配置…" />;

  // The eight-second status refresh must never replace unsaved form fields.
  const cfg = draft ?? saved;
  const dirty = Boolean(draft || password);
  const update = (patch: Partial<WebDavConfig>) => {
    setDraft({ ...cfg, ...patch });
    setMsg(null);
  };
  const save = async (test: boolean) => {
    if (busy) return;
    setBusy(true);
    setFailed(false);
    setMsg(test ? "正在保存并测试 WebDAV 连接…" : "正在保存配置…");
    let savedBeforeTest = false;
    try {
      const r = await fetch("/api/v1/dss/record/webdav/config", {
        method: "POST",
        credentials: "include",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          enabled: cfg.enabled,
          url: cfg.url,
          username: cfg.username,
          password: password || undefined,
          remote_dir: cfg.remote_dir,
          keep_local: false,
          allow_private: cfg.allow_private,
          upload_mbps: cfg.upload_mbps,
        }),
      });
      const j = await r.json().catch(() => null);
      if (!r.ok || !j?.data?.config) {
        setFailed(true);
        setMsg(j?.message || "保存失败，请检查 WebDAV 地址");
        return;
      }
      setSaved(j.data.config);
      setDraft(null);
      setPassword("");
      if (!test) {
        setMsg("已保存 WebDAV 配置。");
        return;
      }
      savedBeforeTest = true;
      const result = await fetch("/api/v1/dss/record/webdav/test", { method: "POST", credentials: "include" });
      const body = await result.json();
      const ok = result.ok && body?.data?.ok !== false;
      setFailed(!ok);
      setMsg(`配置已保存。${body?.data?.message || body?.message || (ok ? "测试完成" : "连接测试失败")}`);
    } catch {
      setFailed(true);
      setMsg(savedBeforeTest ? "配置已保存，连接测试失败，请检查网络。" : "未收到保存结果，请核对配置后重试。");
    } finally {
      setBusy(false);
    }
  };

  return (
    <Panel bodyClassName="grid min-w-0 grid-cols-1 gap-4 p-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h2 className="text-base font-semibold">WebDAV 云存储（NAS / 网盘）</h2>
        {dirty ? <Badge variant="warning">有未保存的修改</Badge> : null}
      </div>
      <p className="text-xs leading-relaxed text-muted-foreground">
        启用后，每段录像合成 MP4 后自动限速上传。校验成功后删除服务器本地副本，回放与下载从 WebDAV 读取。
      </p>
      {loadError ? <ErrorBlock message={loadError} retryable={!busy} onRetry={() => void load()} /> : null}
      <fieldset disabled={busy} className="grid min-w-0 grid-cols-1 gap-4">
        <label className="flex items-center gap-2 text-sm">
          <input type="checkbox" className="size-4 shrink-0" checked={cfg.enabled} onChange={(e) => update({ enabled: e.target.checked })} />
          启用 WebDAV 上传
        </label>
        <FieldGroup className="grid grid-cols-1 items-start gap-4 sm:grid-cols-2 xl:grid-cols-3">
          <Field>
            <FieldLabel htmlFor="dav-url">WebDAV 地址</FieldLabel>
            <Input id="dav-url" value={cfg.url} onChange={(e) => update({ url: e.target.value })} placeholder="https://nas.example.com:5006/dav" />
          </Field>
          <Field>
            <FieldLabel htmlFor="dav-dir">远端目录</FieldLabel>
            <Input id="dav-dir" value={cfg.remote_dir} onChange={(e) => update({ remote_dir: e.target.value })} placeholder="dss-recordings" />
          </Field>
          <Field>
            <FieldLabel htmlFor="dav-rate">上传限速（Mbps）</FieldLabel>
            <Input id="dav-rate" type="number" min={1} max={200} value={cfg.upload_mbps} onChange={(e) => update({ upload_mbps: Number(e.target.value) || 8 })} />
          </Field>
          <Field>
            <FieldLabel htmlFor="dav-username">账号</FieldLabel>
            <Input id="dav-username" value={cfg.username} onChange={(e) => update({ username: e.target.value })} autoComplete="off" />
          </Field>
          <Field className="sm:col-span-2">
            <FieldLabel htmlFor="dav-password">密码（留空不修改）</FieldLabel>
            <Input id="dav-password" type="password" value={password} autoComplete="new-password"
              onChange={(e) => { setPassword(e.target.value); setMsg(null); }} placeholder={cfg.has_password ? "已保存密码" : "输入密码"} />
          </Field>
        </FieldGroup>
        <label className="flex items-center gap-2 text-sm">
          <input type="checkbox" className="size-4 shrink-0" checked={cfg.allow_private} onChange={(e) => update({ allow_private: e.target.checked })} />
          允许内网私有 IP（NAS 在内网时勾选）
        </label>
      </fieldset>
      <div className="flex flex-wrap items-center gap-2">
        <Button size="sm" className="min-h-11 lg:min-h-8" disabled={busy} onClick={() => void save(false)}>保存配置</Button>
        <Button size="sm" variant="outline" className="min-h-11 lg:min-h-8" disabled={busy || !cfg.url} onClick={() => void save(true)}>保存并测试连接</Button>
        {dirty ? (
          <Button size="sm" variant="ghost" className="min-h-11 lg:min-h-8" disabled={busy} onClick={() => {
            setDraft(null);
            setPassword("");
            setMsg(null);
          }}>放弃修改</Button>
        ) : null}
        {saved.status ? (
          <span className="tnum text-xs text-muted-foreground">
            {saved.status.running ? `上传中（排队 ${saved.status.pending}）` : `空闲 · 已上传 ${saved.status.uploaded_count} 个`}
          </span>
        ) : null}
      </div>
      {saved.status?.last_error ? <p className="text-xs text-destructive [overflow-wrap:anywhere]">上传告警：{saved.status.last_error}</p> : null}
      {msg ? <p className={cn("text-xs [overflow-wrap:anywhere]", failed ? "text-destructive" : "text-muted-foreground")} role={failed ? "alert" : "status"}>{msg}</p> : null}
    </Panel>
  );
}
