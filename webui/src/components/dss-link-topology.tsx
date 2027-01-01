import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Cloud, HardDrive, Radio, Server, Video } from "lucide-react";

import { Button } from "@/components/ui/button";
import { readToken } from "@/lib/api";
import { cn } from "@/lib/utils";

/** 走统一会话鉴权 + 信封拆包，避免裸 fetch 漏带 Bearer 导致 401。 */
async function fetchLinkApi<T>(path: string, init?: RequestInit): Promise<T> {
  const token = readToken();
  const headers: Record<string, string> = { Accept: "application/json" };
  if (token) headers.Authorization = `Bearer ${token}`;
  if (init?.body) headers["Content-Type"] = "application/json";
  const r = await fetch(path, {
    credentials: "same-origin",
    cache: "no-store",
    ...init,
    headers: { ...headers, ...((init?.headers as Record<string, string>) || {}) },
  });
  if (!r.ok) throw new Error(`HTTP ${r.status}`);
  const body = (await r.json()) as { data?: T } & T;
  if (body && typeof body === "object" && "data" in body && body.data && typeof body.data === "object") {
    return body.data as T;
  }
  return body as T;
}

export interface LinkAgentInfo {
  name: string;
  lanes: number;
  online: boolean;
  connected_recent: number;
  disconnected_recent: number;
  bytes_recent: number;
  media_age_s: number | null;
  active_streams: number;
  selected_for_cid: boolean;
  is_source: boolean;
  status: "healthy" | "degraded" | "idle" | "offline" | string;
}

export interface LinkStreamInfo {
  cid: string;
  source_type: "relay" | "direct" | "none" | string;
  source_agent: string | null;
  quality: string;
  mode: string;
  viewers: number;
  restarts: number;
  fallback_active: boolean;
  last_media_age_s: number | null;
}

export interface LinkTopology {
  mode: "auto" | "direct" | string;
  relay_online: boolean;
  lane_count: number;
  agents: LinkAgentInfo[];
  bridge: { healthy: boolean; host: string };
  stream: LinkStreamInfo | null;
}

/** 已知推流机显示名映射（优先用机器备注名，不裸报机器名）。 */
const AGENT_LABELS: Record<string, string> = {
  "SEEWO-20250522S": "二楼公共教室",
  "DESKTOP-CPDP4H8": "三楼八班",
  "SKUSER-AEK5NHEC": "三楼公共教室",
};

export function agentDisplayName(name: string): string {
  const mapped = AGENT_LABELS[name];
  if (mapped) return mapped;
  if (name === "default") return "校内推流机";
  return name;
}

function fmtBitrate(bytesRecent: number): string {
  const kbps = (bytesRecent * 8) / 60 / 1000;
  if (kbps >= 1000) return `${(kbps / 1000).toFixed(1)}Mbps`;
  if (kbps >= 1) return `${Math.round(kbps)}kbps`;
  return "0";
}

function fmtAge(age: number | null | undefined): string {
  if (age == null || !Number.isFinite(age)) return "—";
  if (age < 1) return `${Math.round(age * 1000)}ms`;
  return `${age.toFixed(1)}s`;
}

/** 由最近一次查询结果判断本路当前展示文案（供直播胶囊与拓扑页共用）。 */
export function linkSummary(topo: LinkTopology | null, cid?: string): { label: string; detail: string; warn: boolean } {
  if (!topo) return { label: "读取链路中…", detail: "", warn: false };
  const st = topo.stream && (!cid || topo.stream.cid === cid) ? topo.stream : null;
  if (topo.mode === "direct") {
    if (st && st.source_type === "direct" && (st.viewers ?? 0) > 0) {
      return {
        label: "云端直连",
        detail: "已选择「仅云端直连」：当前画面由服务器经 CF 隧道直接拉 DSS 流。",
        warn: false,
      };
    }
    return {
      label: "云端直连 · 待画面接入",
      detail: "已选择仅云端直连：画面重连或下次打开后生效，首次出帧可能需要十几秒。",
      warn: false,
    };
  }
  if (st && st.source_type === "relay") {
    const who = agentDisplayName(st.source_agent || "");
    return {
      label: `校内推流 · ${who}`,
      detail: `当前画面由校内推流器「${who}」提供${st.restarts > 0 ? `，本路累计重启 ${st.restarts} 次` : ""}。`,
      warn: Boolean(st.fallback_active) || st.restarts >= 3,
    };
  }
  if (st && st.source_type === "direct") {
    return {
      label: st.fallback_active ? "云端直连 · 已自动兜底" : "云端直连",
      detail: st.fallback_active
        ? "推流器不稳定，本路已自动切换到服务器云端直连。"
        : `服务器经 CF 隧道（${topo.bridge.host}）直连学校 DSS 拉流。`,
      warn: Boolean(st.fallback_active),
    };
  }
  return {
    label: topo.relay_online ? `推流可用 · ${topo.lane_count} 条 lane` : "推流未接入",
    detail: topo.relay_online
      ? "自动模式：有校内推流器在线时优先使用，打开监控后生效。"
      : "当前无在线推流器，画面将使用服务器云端直连。",
    warn: !topo.relay_online,
  };
}

/** 直播画面角标：低调半透明胶囊，仅展示真实来源证据。 */
export function DssLinkBadge({ cid, className }: { cid: string; className?: string }) {
  const [topo, setTopo] = useState<LinkTopology | null>(null);

  useEffect(() => {
    if (!cid) return;
    let alive = true;
    const load = async () => {
      try {
        const d = await fetchLinkApi<LinkTopology>(`/api/v1/dss/link-topology?cid=${encodeURIComponent(cid)}`);
        if (alive) setTopo(d);
      } catch {
        /* 网络瞬断保持上次结果 */
      }
    };
    void load();
    const timer = window.setInterval(() => void load(), 4000);
    return () => {
      alive = false;
      window.clearInterval(timer);
    };
  }, [cid]);

  if (!topo) return null;
  const s = linkSummary(topo, cid);
  return (
    <span
      title={s.detail}
      aria-label={`直播链路：${s.label}`}
      className={cn(
        "pointer-events-none inline-flex items-center gap-1.5 rounded-full px-2 py-0.5 text-[10px] leading-tight text-white select-none sm:text-[11px]",
        className,
      )}
      style={{
        backgroundColor: s.warn ? "rgba(24, 24, 27, 0.88)" : "rgba(12, 12, 14, 0.68)",
        border: "1px solid rgba(255, 255, 255, 0.18)",
      }}
    >
      <span
        className="inline-block size-1.5 rounded-full"
        style={{ backgroundColor: s.warn ? "#facc15" : "#fafafa" }}
      />
      {s.label}
    </span>
  );
}

interface CardNode {
  key: string;
  selected: boolean;
  el: HTMLDivElement;
}

/**
 * 链路拓扑图：参照「左源节点 → 中汇聚节点 → 右侧卡片列表 + 贝塞尔连线」结构。
 * 仅展示服务端真实运行证据（lane 数、断连计数、出流字节、当前 pinned/source agent）。
 */
export function DssLinkTopology({
  cid = "",
  compact = false,
  onModeChanged,
}: {
  cid?: string;
  compact?: boolean;
  /** 用户手动切换链路模式后回调（auto | direct），供播放器立即重连画面。 */
  onModeChanged?: (mode: "auto" | "direct") => void;
}) {
  const [topo, setTopo] = useState<LinkTopology | null>(null);
  const [err, setErr] = useState("");
  const [switching, setSwitching] = useState(false);
  const [tick, setTick] = useState(0);
  const [paths, setPaths] = useState<{ d: string; active: boolean }[]>([]);
  const [svgBox, setSvgBox] = useState<{ w: number; h: number } | null>(null);
  const wrapRef = useRef<HTMLDivElement | null>(null);
  const srcRef = useRef<HTMLDivElement | null>(null);
  const hubRef = useRef<HTMLDivElement | null>(null);
  const cardRefs = useRef<Record<string, HTMLDivElement | null>>({});

  const load = useCallback(async () => {
    try {
      const d = await fetchLinkApi<LinkTopology>(`/api/v1/dss/link-topology${cid ? `?cid=${encodeURIComponent(cid)}` : ""}`);
      setTopo(d);
      setErr("");
    } catch {
      setErr("链路状态读取失败，稍后自动重试");
    }
  }, [cid]);

  useEffect(() => {
    void load();
    const timer = window.setInterval(() => void load(), 3000);
    return () => window.clearInterval(timer);
  }, [load]);

  // 计算左右卡片之间的贝塞尔曲线（仅桌面宽度显示连线，手表纵向列表隐藏）。
  useEffect(() => {
    const measure = () => {
      const box = wrapRef.current?.getBoundingClientRect();
      const hub = hubRef.current?.getBoundingClientRect();
      const src = srcRef.current?.getBoundingClientRect();
      if (!box || !hub || !src || box.width < 760) {
        setPaths([]);
        return;
      }
      const out: { d: string; active: boolean }[] = [];
      const hubRight = hub.right - box.left;
      const hubCy = hub.top - box.top + hub.height / 2;
      const srcRight = src.right - box.left;
      const srcCy = src.top - box.top + src.height / 2;
      out.push({
        d: `M ${srcRight} ${srcCy} C ${srcRight + 36} ${srcCy}, ${hub.left - box.left - 36} ${hubCy}, ${hub.left - box.left} ${hubCy}`,
        active: true,
      });
      const cards: CardNode[] = [];
      for (const key of ["direct", ...(topo?.agents || []).map((a) => `agent:${a.name}`)]) {
        const el = cardRefs.current[key] || null;
        if (el) cards.push({ key, selected: false, el: el as HTMLDivElement });
      }
      for (const c of cards) {
        const r = c.el.getBoundingClientRect();
        const cy = r.top - box.top + r.height / 2;
        const isSel =
          c.key === "direct"
            ? topo?.stream
              ? topo.stream.source_type === "direct"
              : topo?.mode === "direct" || !topo?.relay_online
            : Boolean(topo?.stream && topo.stream.source_type === "relay" && topo.stream.source_agent === c.key.slice(6));
        out.push({
          d: `M ${hubRight} ${hubCy} C ${hubRight + 48} ${hubCy}, ${r.left - box.left - 48} ${cy}, ${r.left - box.left} ${cy}`,
          active: Boolean(isSel),
        });
      }
      setSvgBox({ w: box.width, h: box.height });
      setPaths(out);
    };
    measure();
    const t = window.setTimeout(measure, 150);
    window.addEventListener("resize", measure);
    return () => {
      window.clearTimeout(t);
      window.removeEventListener("resize", measure);
    };
  }, [topo, tick, compact]);

  const switchMode = async (mode: "auto" | "direct") => {
    if (!topo || switching) return;
    setSwitching(true);
    try {
      await fetchLinkApi<{ mode: string }>("/api/v1/dss/link-mode", {
        method: "POST",
        body: JSON.stringify({ mode }),
      });
      // 立即刷新摘要与徽标，并通知播放器重连（新模式对下一次连接生效）。
      await load();
      setTick((n) => n + 1);
      onModeChanged?.(mode);
    } catch {
      setErr("切换链路模式失败，请重试");
    } finally {
      setSwitching(false);
    }
  };

  const summary = linkSummary(topo, cid || undefined);
  const agents = useMemo(() => {
    const list = (topo?.agents || []).slice();
    // 在线的排前面，离线的沉底。
    list.sort((a, b) => (a.online === b.online ? a.name.localeCompare(b.name) : a.online ? -1 : 1));
    return list;
  }, [topo]);

  const directSelected = topo?.stream
    ? topo.stream.source_type === "direct"
    : Boolean(topo && (topo.mode === "direct" || !topo.relay_online));

  return (
    <div className="min-w-0">
      <div className="mb-3 flex min-w-0 flex-wrap items-center gap-x-3 gap-y-2">
        <div className="min-w-0">
          <div className="flex flex-wrap items-center gap-2 text-sm font-medium">
            <span>当前链路：{summary.label}</span>
            {topo ? (
              <span className="rounded-full border border-border px-2 py-0.5 text-[11px] font-normal text-muted-foreground">
                模式：{topo.mode === "direct" ? "仅云端直连" : "自动（推流优先 · 异常回退直连）"}
              </span>
            ) : null}
          </div>
          {summary.detail ? <p className="mt-0.5 text-xs text-muted-foreground">{summary.detail}</p> : null}
        </div>
        <div className="ml-auto flex flex-wrap items-center gap-2">
          <Button
            type="button" size="sm" variant={topo?.mode !== "direct" ? "default" : "outline"}
            disabled={switching || !topo}
            onClick={() => void switchMode("auto")}
          >
            自动（推流优先）
          </Button>
          <Button
            type="button" size="sm" variant={topo?.mode === "direct" ? "default" : "outline"}
            disabled={switching || !topo}
            title="强制所有监控与录像只走服务器云端直连 DSS，不经过校内推流器"
            onClick={() => void switchMode("direct")}
          >
            仅云端直连
          </Button>
        </div>
      </div>

      {err ? <p className="mb-2 text-xs text-muted-foreground">{err}</p> : null}

      <div ref={wrapRef} className="relative min-w-0">
        {paths.length > 0 && svgBox ? (
          <svg
            aria-hidden="true"
            className="pointer-events-none absolute inset-0 z-0"
            width={svgBox.w}
            height={svgBox.h}
            viewBox={`0 0 ${svgBox.w} ${svgBox.h}`}
          >
            {paths.map((p, i) => (
              <path
                key={i}
                d={p.d}
                fill="none"
                stroke={p.active ? "#18181b" : "#e4e4e7"}
                strokeWidth={p.active ? 1.8 : 1.2}
              />
            ))}
          </svg>
        ) : null}

        <div className="relative z-10 grid min-w-0 grid-cols-1 items-center gap-4 md:grid-cols-[190px_36px_200px_40px_minmax(0,1fr)]">
          {/* 左：视频源根节点 */}
          <div
            ref={srcRef}
            className="rounded-xl border border-border bg-background p-3 shadow-xs"
            data-link-node="source"
          >
            <div className="flex items-center gap-2 text-sm font-semibold">
              <Video className="size-4 shrink-0" />
              <span>学校 DSS 平台</span>
            </div>
            <p className="mt-1 text-xs text-muted-foreground">172.16.3.2 · 15 账号</p>
            <span className="mt-2 inline-block rounded-md bg-[#18181b] px-2 py-0.5 text-[11px] font-medium text-white">
              视频源
            </span>
          </div>

          <div className="hidden h-px w-full bg-[#d4d4d8] md:block" aria-hidden="true" />

          {/* 中：香港云端汇聚节点 */}
          <div
            ref={hubRef}
            className="rounded-xl border-2 border-foreground bg-background p-3 shadow-xs"
            data-link-node="hub"
          >
            <div className="flex items-center gap-2 text-sm font-semibold">
              <Server className="size-4 shrink-0" />
              <span>香港云端</span>
            </div>
            <p className="mt-1 text-xs text-muted-foreground">
              {topo?.mode === "direct" ? "当前强制直连" : "按可用性自动选路"}
            </p>
            <span className="mt-2 inline-block rounded-md bg-[#18181b] px-2 py-0.5 text-[11px] font-medium text-white">
              {topo?.lane_count || 0} 条推流 lane
            </span>
          </div>

          <div className="hidden h-px w-full bg-[#d4d4d8] md:block" aria-hidden="true" />

          {/* 右：各上游卡片 */}
          <div className="flex min-w-0 flex-col gap-2.5">
            {/* 云端直连卡片 */}
            <div
              ref={(el) => { cardRefs.current.direct = el; }}
              className={cn(
                "rounded-xl border bg-background p-3 transition-colors",
                directSelected ? "border-foreground border-2 p-[11px]" : "border-border",
              )}
              data-link-node="direct"
            >
              <div className="flex min-w-0 items-center gap-2">
                {directSelected ? (
                  <span className="inline-block size-2 shrink-0 rounded-full bg-[#18181b]" aria-hidden="true" />
                ) : null}
                <Cloud className="size-4 shrink-0 text-muted-foreground" />
                <span className="min-w-0 truncate text-sm font-medium">云端直连 · CF RTSP 隧道</span>
                {directSelected ? (
                  <span className="ml-auto shrink-0 rounded-md bg-[#18181b] px-2 py-0.5 text-[10px] font-medium text-white">
                    当前使用
                  </span>
                ) : null}
              </div>
              <p className="mt-1 truncate font-mono text-[11px] text-muted-foreground">
                {topo?.bridge.host || "CF RTSP 隧道"}
              </p>
              <div className="mt-2 flex items-center gap-2">
                <div className="h-1 flex-1 overflow-hidden rounded-full bg-[#e4e4e7]">
                  <div
                    className="h-full rounded-full bg-[#18181b]"
                    style={{ width: topo?.bridge.healthy ? "100%" : "25%" }}
                  />
                </div>
                <span className="shrink-0 text-[11px] text-muted-foreground">
                  {topo?.bridge.healthy ? "隧道桥接正常" : "隧道异常"}
                </span>
              </div>
            </div>

            {/* 推流机卡片 */}
            {agents.map((a) => {
              const selected = Boolean(topo?.stream && topo.stream.source_type === "relay" && topo.stream.source_agent === a.name);
              // 60s 窗口内断连频率映射的「稳定度」细条（不是假 CPU，只由真实重连次数折算）
              const stability = a.online ? Math.max(8, Math.min(100, 100 - a.disconnected_recent * 14)) : 0;
              return (
                <div
                  key={a.name}
                  ref={(el) => { cardRefs.current[`agent:${a.name}`] = el; }}
                  className={cn(
                    "rounded-xl border bg-background p-3",
                    selected ? "border-2 border-foreground p-[11px]" : "border-border",
                    !a.online && "opacity-70",
                  )}
                  data-link-node={`agent-${a.name}`}
                >
                  <div className="flex min-w-0 items-center gap-2">
                    {selected ? <span className="inline-block size-2 shrink-0 rounded-full bg-[#18181b]" aria-hidden="true" /> : null}
                    <HardDrive className="size-4 shrink-0 text-muted-foreground" />
                    <span className="min-w-0 truncate text-sm font-medium">{agentDisplayName(a.name)}</span>
                    <span className="shrink-0 text-[11px] text-muted-foreground">推流器</span>
                    {selected ? (
                      <span className="ml-auto shrink-0 rounded-md bg-[#18181b] px-2 py-0.5 text-[10px] font-medium text-white">
                        当前出流
                      </span>
                    ) : null}
                  </div>
                  <div className="mt-1 flex flex-wrap items-center gap-x-2 gap-y-0.5 text-[11px] text-muted-foreground">
                    <span className="truncate font-mono">{a.name}</span>
                    <span>· lane {a.lanes}/4</span>
                    <span>· 近1分钟重连 {a.disconnected_recent} 次</span>
                    {a.is_source ? <span className="text-foreground">· 平均 {fmtBitrate(a.bytes_recent)}</span> : null}
                  </div>
                  <div className="mt-2 flex items-center gap-2">
                    <div className="h-1 flex-1 overflow-hidden rounded-full bg-[#e4e4e7]">
                      <div
                        className={cn("h-full rounded-full", a.online ? "bg-[#18181b]" : "bg-[#a1a1aa]")}
                        style={{ width: `${stability}%` }}
                      />
                    </div>
                    <span className="shrink-0 text-[11px] text-muted-foreground">
                      {a.status === "offline"
                        ? "离线未接入"
                        : a.status === "degraded"
                          ? "频繁掉线"
                          : a.status === "idle"
                            ? "在线空闲"
                            : a.media_age_s != null
                              ? `供流中 · ${fmtAge(a.media_age_s)}前`
                              : "在线健康"}
                    </span>
                  </div>
                </div>
              );
            })}

            {topo && agents.length === 0 ? (
              <div className="rounded-xl border border-border bg-background p-3 text-xs text-muted-foreground">
                <div className="flex items-center gap-2">
                  <Radio className="size-4" />
                  <span>近期无校内推流器接入记录，所有画面均走云端直连。</span>
                </div>
              </div>
            ) : null}
          </div>
        </div>
      </div>
    </div>
  );
}
