import { useEffect, useMemo, useRef, useState } from "react";
import { keepPreviousData, useInfiniteQuery } from "@tanstack/react-query";
import { useSearchParams } from "react-router-dom";
import { ChevronLeft, ChevronRight, ExternalLink, RefreshCw } from "lucide-react";

import {
  Banner,
  EmptyBlock,
  ErrorBlock,
  LoadingBlock,
} from "@/components/async-state";
import { FrameView } from "@/components/frame-view";
import { Panel } from "@/components/panel";
import { FeatureRouteBadge } from "@/components/route-badges";
import { Badge } from "@/components/ui/badge";
import { Field, FieldLabel } from "@/components/ui/field";
import { Button, buttonVariants } from "@/components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { useViewport } from "@/hooks/use-viewport";
import { api, isApiError } from "@/lib/api";
import { formatBytes, formatDateTime, frameTimeMs } from "@/lib/format";
import { dayWindow, formatWindow, parseDateTimeLocal, toDateTimeLocal } from "@/lib/time-window";
import type { Device, Frame } from "@/lib/types";
import { useServerNow } from "@/store/clock";
import { cn } from "@/lib/utils";

/** 无极滚动：每页拉取的帧数（服务端上限 500，60 张缩略图一批体感最稳）。 */
const FEED_PAGE_SIZE = 60;

const DAY_OPTIONS = [
  { days: 0, label: "今天" },
  { days: 1, label: "昨天" },
  { days: 2, label: "前天" },
] as const;

interface DeviceLike {
  uid: string;
  agent_impl?: string;
  sysinfo?: Record<string, unknown>;
  go?: Device["go"];
}

interface HourGroup {
  key: string;
  /** "MM-DD" of the group, for the rail label. */
  dateLabel: string;
  /** "HH" of the group, for the rail label. */
  hourLabel: string;
  frames: Frame[];
}

/**
 * 按小时分组；入参必须是**最新在前**的降序数组（服务端 frames 接口的统一方向）。
 * 相邻帧的小时号相同即并入当前组。
 */
function groupFramesByHour(frames: Frame[]): HourGroup[] {
  const groups: HourGroup[] = [];
  for (const frame of frames) {
    const stamp = formatDateTime(frame.ts_ms);
    const key = stamp.slice(0, 13);
    const last = groups[groups.length - 1];
    if (last && last.key === key) {
      last.frames.push(frame);
      continue;
    }
    groups.push({
      key,
      dateLabel: stamp.slice(5, 10),
      hourLabel: stamp.slice(11, 13),
      frames: [frame],
    });
  }
  return groups;
}

/**
 * 每台设备的时间线浏览进度（时段选择、滚动位置）。
 *
 * 本视图不在 keepMounted 名单里：切 Tab、路由往返（比如看到一半按了返回
 * 再前进回来）都会重挂载。没有这份记忆时重挂载 = 时段重置成"今天"、滚动
 * 归零——看起来就是整页莫名其妙刷新，进度全丢。
 */
interface TimelineMemo {
  daysAgo: number;
  custom: { fromMs: number; toMs: number } | null;
  scrollTop: number;
}
const viewMemo = new Map<string, TimelineMemo>();

// 组件里的 `window`（查询时间窗）会遮蔽全局 window，历史/滚动从这里走。
const historyBack = (): void => window.history.back();
const pageScrollTop = (): number => window.scrollY;
const pageScrollTo = (top: number): void => window.scrollTo({ top, behavior: "auto" });

/**
 * Timeline（0.3.25 重做）：截图直接平铺在时间线上，按小时分组 + 无极滚动。
 *
 * 之前的「时段卡片 → 弹窗网格 → 单帧」三层钻取被砍掉——看图不该让用户先猜
 * 哪个时段有货再点进去。数据源也从聚合的 timeline 桶换成 frames 接口的
 * offset 分页（`ts_ms DESC` 新帧在前），哨兵进视口就向后拉 60 帧。
 *
 * 结构性规则（沿用）：
 *  - 查询窗口由 `serverNow()` 派生；"今天"的终点向上取整到整小时，queryKey
 *    一小时内稳定——否则每分钟漂移的 key 打不中缓存，观感即"页面重新加载"；
 *  - 时段弹窗走 URL（`?f=<frame_id>`）并推一条历史：系统返回键原地关闭弹窗，
 *    不会跳出页面；弹窗内 上一张/下一张 用 replace 翻页，不灌历史。
 */
export function TimelineView({ device }: { device: DeviceLike }) {
  const uid = device.uid;
  const now = useServerNow();
  const viewport = useViewport();
  const watch = viewport === "watch";
  const anchor = now === null ? null : Math.floor(now / 60_000) * 60_000;

  // 浏览进度从记忆恢复（首挂载与换设备各一次），不再是每次进页面都从零开始。
  const initialMemo = viewMemo.get(uid);
  const [daysAgo, setDaysAgo] = useState(initialMemo?.daysAgo ?? 0);
  const [custom, setCustom] = useState<{ fromMs: number; toMs: number } | null>(
    initialMemo?.custom ?? null,
  );
  const [fromText, setFromText] = useState("");
  const [toText, setToText] = useState("");
  const [rangeError, setRangeError] = useState("");

  const [searchParams, setSearchParams] = useSearchParams();

  const sentinelRef = useRef<HTMLDivElement | null>(null);
  const rootRef = useRef<HTMLDivElement | null>(null);
  /** 滚动位置只恢复一次：等首屏内容渲染后再落位。 */
  const restoredRef = useRef(false);

  // 换设备不重挂载（同一路由组件）：显式换到目标设备的进度档。
  useEffect(() => {
    const saved = viewMemo.get(uid);
    restoredRef.current = false;
    setDaysAgo(saved?.daysAgo ?? 0);
    setCustom(saved?.custom ?? null);
  }, [uid]);

  // 持续记档；scrollTop 单独在卸载时写（见下方 cleanup）。
  useEffect(() => {
    viewMemo.set(uid, { daysAgo, custom, scrollTop: viewMemo.get(uid)?.scrollTop ?? 0 });
  }, [uid, daysAgo, custom]);

  const timeWindow = useMemo(() => {
    if (custom) return custom;
    if (anchor === null) return null;
    const raw = dayWindow(anchor, daysAgo);
    if (daysAgo !== 0) return raw;
    // "今天"的终点取当前整点到下一整点（不能用 raw.toMs —— 它就是 now，
    // 会让 queryKey 每分钟变化、已加载无限滚页与滚动位置全部重置）。
    // hourEnd 始终 >= anchor(now)，最新帧不会缺席，WS frame_added 继续保鲜。
    const hourEnd = Math.ceil(anchor / 3_600_000) * 3_600_000;
    const dayEnd = (() => {
      const next = new Date(raw.fromMs);
      next.setDate(next.getDate() + 1);
      return next.getTime();
    })();
    return { ...raw, toMs: Math.min(dayEnd, Math.max(raw.fromMs + 1000, hourEnd)) };
  }, [anchor, custom, daysAgo]);

  const feedQuery = useInfiniteQuery({
    queryKey: ["frames", uid, timeWindow?.fromMs ?? 0, timeWindow?.toMs ?? 0],
    queryFn: ({ pageParam }) =>
      api.listFrames(uid, {
        fromMs: timeWindow!.fromMs,
        toMs: timeWindow!.toMs,
        limit: FEED_PAGE_SIZE,
        offset: pageParam,
      }),
    initialPageParam: 0,
    getNextPageParam: (lastPage, allPages) => {
      if (lastPage.frames.length < FEED_PAGE_SIZE) return undefined;
      return allPages.reduce((sum, page) => sum + page.frames.length, 0);
    },
    enabled: Boolean(timeWindow),
    // "今天"的窗口每小时换 key；换窗口/重挂载时旧数据先撑住画面。
    placeholderData: keepPreviousData,
  });

  const flatFrames = useMemo(() => feedQuery.data?.pages.flatMap((page) => page.frames) ?? [], [feedQuery.data]);
  const totalFrames = feedQuery.data?.pages[0]?.total ?? 0;
  const newestFrameId = flatFrames[0]?.id ?? null;
  const hourGroups = useMemo(() => groupFramesByHour(flatFrames), [flatFrames]);

  // 弹窗层级走 URL：0=列表 1=单帧。推入的条目数由深度变化统一记账。
  const frameParam = searchParams.get("f");
  const openFrameId =
    frameParam !== null && frameParam !== "" && Number.isFinite(Number(frameParam))
      ? Number(frameParam)
      : null;
  const dialogOpen = openFrameId !== null;

  const oursRef = useRef(0);
  const prevDepthRef = useRef(dialogOpen ? 1 : 0);
  useEffect(() => {
    const depth = dialogOpen ? 1 : 0;
    const prev = prevDepthRef.current;
    if (depth > prev) oursRef.current += depth - prev;
    else if (depth < prev) oursRef.current = Math.max(0, oursRef.current - (prev - depth));
    prevDepthRef.current = depth;
  }, [dialogOpen]);

  const openFrameIndex = dialogOpen ? flatFrames.findIndex((frame) => frame.id === openFrameId) : -1;
  const openFrame = openFrameIndex >= 0 ? flatFrames[openFrameIndex] : null;

  /** 推一条历史并打开单帧（push：系统返回键可原地关闭）。 */
  const openFrameDetail = (frameId: number) => {
    const next = new URLSearchParams(searchParams);
    next.set("f", String(frameId));
    setSearchParams(next);
  };

  /** 弹窗内翻页：replace，不灌历史（返回键仍然一步关闭弹窗）。 */
  const stepFrame = (delta: number) => {
    if (openFrameIndex < 0) return;
    const next = flatFrames[openFrameIndex + delta];
    if (!next) return;
    const params = new URLSearchParams(searchParams);
    params.set("f", String(next.id));
    setSearchParams(params, { replace: true });
  };

  /** 弹窗 → 列表：优先回退本视图推入的那条历史。 */
  const closeDialog = () => {
    if (oursRef.current > 0) {
      historyBack();
      return;
    }
    const next = new URLSearchParams(searchParams);
    next.delete("f");
    setSearchParams(next, { replace: true });
  };

  // 方向键翻图：← = 上一张（更新），→ = 下一张（更早）。监听挂在 document
  // 上（组件内的 `window` 变量遮蔽了全局 window）；弹窗开着才生效，且在输入
  // 框聚焦时不抢按键。
  const stepFrameRef = useRef<(delta: number) => void>(() => undefined);
  stepFrameRef.current = stepFrame;
  useEffect(() => {
    if (!dialogOpen) return;
    const onKey = (event: KeyboardEvent) => {
      if (event.defaultPrevented) return;
      const target = event.target as HTMLElement | null;
      if (target && (target.tagName === "INPUT" || target.tagName === "TEXTAREA")) return;
      if (event.key === "ArrowLeft") {
        event.preventDefault();
        stepFrameRef.current(-1);
      } else if (event.key === "ArrowRight") {
        event.preventDefault();
        stepFrameRef.current(1);
      }
    };
    document.addEventListener("keydown", onKey);
    return () => document.removeEventListener("keydown", onKey);
  }, [dialogOpen]);

  const applyCustom = () => {
    const from = parseDateTimeLocal(fromText);
    const to = parseDateTimeLocal(toText);
    if (from === null || to === null) {
      setRangeError("请选择完整的开始和结束时间");
      return;
    }
    if (to <= from) {
      setRangeError("结束时间必须晚于开始时间");
      return;
    }
    setRangeError("");
    setCustom({ fromMs: from, toMs: to });
  };

  const pickDay = (days: number) => {
    setDaysAgo(days);
    setCustom(null);
    setRangeError("");
  };

  const scrollContainer = () => {
    // 手表端用文档级滚动；桌面/手机滚动发生在 AppShell 的 main 内。
    if (watch) return null;
    return rootRef.current?.closest("main") as HTMLElement | null;
  };

  // 恢复滚动位置：等列表真正渲染出来，且晚一拍——路由往返时 AppShell 的
  // "路由变化归零滚动" effect 挂在父层、后于子 effect 执行，不能跟它赛跑。
  const hasContent = hourGroups.length > 0;
  useEffect(() => {
    if (restoredRef.current || !hasContent) return;
    restoredRef.current = true;
    const saved = viewMemo.get(uid)?.scrollTop ?? 0;
    if (saved <= 0) return;
    const timer = setTimeout(() => {
      const scroller = scrollContainer();
      if (scroller) scroller.scrollTo({ top: saved, behavior: "auto" });
      else pageScrollTo(saved);
    }, 0);
    return () => clearTimeout(timer);
  }, [hasContent, uid, watch]);

  // 持续记录滚动位置：不能依赖卸载时 ref（React 18 cleanup 时 DOM ref 已置
  // null），在滚动事件里随时写回记忆；卸载时再补一次最终位置。
  useEffect(() => {
    const scroller = scrollContainer();
    const target: HTMLElement | Window = scroller ?? window;
    const save = () => {
      const top = scroller ? scroller.scrollTop : pageScrollTop();
      const prev = viewMemo.get(uid);
      if (prev) viewMemo.set(uid, { ...prev, scrollTop: top });
    };
    target.addEventListener("scroll", save, { passive: true });
    return () => {
      save();
      target.removeEventListener("scroll", save);
    };
  }, [uid, watch]);

  // 无极滚动哨兵：进入视口（含 800px 预加载区）就向后拉一页。
  useEffect(() => {
    const node = sentinelRef.current;
    if (!node) return;
    const observer = new IntersectionObserver(
      (entries) => {
        if (
          entries.some((entry) => entry.isIntersecting) &&
          feedQuery.hasNextPage &&
          !feedQuery.isFetchingNextPage
        ) {
          void feedQuery.fetchNextPage();
        }
      },
      { rootMargin: "800px 0px" },
    );
    observer.observe(node);
    return () => observer.disconnect();
  }, [feedQuery.hasNextPage, feedQuery.isFetchingNextPage, feedQuery.fetchNextPage]);

  const frameGridClass = watch
    ? "grid-cols-1"
    : "grid-cols-2 md:grid-cols-3 xl:grid-cols-4";

  return (
    <div ref={rootRef} className="grid min-w-0 grid-cols-1 gap-4">
      <Panel bodyClassName="grid min-w-0 grid-cols-1 gap-4 p-4 sm:px-6">
        <div className="flex min-w-0 flex-col gap-2 sm:flex-row sm:flex-wrap sm:items-center sm:justify-between">
          <div role="group" aria-label="日期" className="grid min-w-0 grid-cols-3 gap-1 rounded-lg bg-muted p-1">
            {DAY_OPTIONS.map((item) => {
              const active = !custom && daysAgo === item.days;
              return (
                <Button
                  key={item.days}
                  type="button"
                  variant={active ? "outline" : "ghost"}
                  onClick={() => pickDay(item.days)}
                  aria-pressed={active}
                  className="h-11 min-w-0 px-2 sm:px-4 lg:h-9"
                >
                  {item.label}
                </Button>
              );
            })}
          </div>
          <div className="flex flex-wrap items-center justify-end gap-2">
            <Button size="sm" variant="ghost" className="h-11 lg:h-9" onClick={() => void feedQuery.refetch()} disabled={feedQuery.isFetching || !timeWindow}>
              <RefreshCw className={cn(feedQuery.isFetching && "animate-spin")} aria-hidden />
              刷新
            </Button>
            {newestFrameId ? (
              <a
                href={api.frameUrl(uid, newestFrameId, "full")}
                className={cn(buttonVariants({ variant: "ghost", size: "sm" }), "tap-target no-underline")}
                title="在新标签页打开最新一张原图"
                target="_blank"
                rel="noreferrer"
              >
                <ExternalLink className="size-4" aria-hidden />
                打开最新原图
              </a>
            ) : null}
            <span className="inline-flex items-center text-xs text-muted-foreground">
              链路<FeatureRouteBadge device={device as Device} feature="timeline" className="ml-1" />
            </span>
          </div>
        </div>
        <details open={Boolean(custom)} className="min-w-0 border-t border-border-soft pt-2">
          <summary className="min-h-11 cursor-pointer py-3 text-sm font-medium lg:min-h-9 lg:py-2">
            自定义时间范围{custom ? " · 已应用" : ""}
          </summary>
          <div className="grid min-w-0 grid-cols-1 items-end gap-3 pt-2 md:grid-cols-[minmax(0,1fr)_minmax(0,1fr)_auto]">
            <Field>
              <FieldLabel htmlFor="timeline-from">开始时间</FieldLabel>
              <Input
                id="timeline-from"
                type="datetime-local"
                className="tnum h-11 w-full min-w-0 lg:h-9"
                value={fromText}
                onChange={(event) => setFromText(event.target.value)}
              />
            </Field>
            <Field>
              <FieldLabel htmlFor="timeline-to">结束时间</FieldLabel>
              <Input
                id="timeline-to"
                type="datetime-local"
                className="tnum h-11 w-full min-w-0 lg:h-9"
                value={toText}
                onChange={(event) => setToText(event.target.value)}
              />
            </Field>
            <div className="flex flex-wrap items-center justify-end gap-2">
              {anchor !== null && timeWindow && !fromText && !toText ? (
                <Button
                  size="sm"
                  variant="ghost"
                  className="h-11 lg:h-9"
                  onClick={() => {
                    setFromText(toDateTimeLocal(timeWindow.fromMs));
                    setToText(toDateTimeLocal(timeWindow.toMs));
                  }}
                >
                  填入当前范围
                </Button>
              ) : null}
              <Button variant="outline" size="sm" className="h-11 lg:h-9" onClick={applyCustom} disabled={!fromText || !toText}>
                应用范围
              </Button>
            </div>
          </div>
        </details>
        {rangeError ? <Banner tone="error">{rangeError}</Banner> : null}
        {timeWindow ? (
          <div className="tnum flex min-w-0 flex-wrap items-center justify-between gap-2 text-xs text-muted-foreground" role="status">
            <span>服务端时间 · {custom ? `${formatDateTime(timeWindow.fromMs)} 至 ${formatDateTime(timeWindow.toMs)}` : formatWindow(timeWindow)}</span>
            <span>
              {feedQuery.isError
                ? "读取失败"
                : feedQuery.isPlaceholderData
                  ? "正在切换范围，暂时显示上次结果"
                  : feedQuery.data
                    ? `已加载 ${flatFrames.length} / ${totalFrames} 帧 · 最新在前`
                    : "读取中…"}
            </span>
          </div>
        ) : null}
      </Panel>

      {!timeWindow ? (
        <LoadingBlock label="等待服务端校时后再查询时间线…" />
      ) : feedQuery.isError ? (
        <ErrorBlock
          message={isApiError(feedQuery.error) ? feedQuery.error.message : "无法读取时间线"}
          retryable
          onRetry={() => void feedQuery.refetch()}
        />
      ) : feedQuery.isLoading ? (
        <LoadingBlock label="正在读取时间线…" rows={4} />
      ) : flatFrames.length === 0 ? (
        <EmptyBlock
          title="这个时间段没有画面"
          description="受控端只在有已登录桌面会话时采集屏幕；如果设备当时离线、没有登录用户，或采集被关闭，这里就是空的。"
        />
      ) : (
        <div className="min-w-0">
          {/* 垂直时间线：左列时间标记 + 轨道 + 截图流；整页只有一条连续的轨。 */}
          <div className="relative min-w-0">
            <span
              aria-hidden
              className="absolute top-2 bottom-2 left-[6rem] hidden w-px bg-border sm:block"
            />
            <div className="flex min-w-0 flex-col gap-4 sm:gap-8">
              {hourGroups.map((group, groupIndex) => (
                <section key={group.key} className="relative min-w-0">
                  <div className="flex min-w-0 flex-col gap-2 sm:flex-row sm:gap-4">
                    <h3 className="tnum flex min-w-0 flex-wrap items-center gap-2 sm:w-[4.25rem] sm:shrink-0 sm:flex-col sm:items-end sm:gap-1">
                      <span className="text-base leading-tight font-semibold sm:text-xl">{group.hourLabel}:00</span>
                      <span className="text-xs text-muted-foreground">{group.dateLabel}</span>
                      <span className="text-xs text-muted-foreground">{group.frames.length} 帧</span>
                      {groupIndex === 0 && <Badge variant="neutral">最新</Badge>}
                    </h3>
                    <div className="relative hidden w-6 shrink-0 self-stretch sm:block" aria-hidden>
                      <span className={cn(
                        "absolute top-2 left-1.5 size-3 rounded-full ring-4 ring-background",
                        groupIndex === 0 ? "bg-primary" : "bg-border-strong",
                      )} />
                    </div>
                    <div className="min-w-0 flex-1">
                      <div className={cn("grid min-w-0 gap-2 sm:gap-4", frameGridClass)}>
                        {group.frames.map((frame) => (
                          <button
                            key={frame.id}
                            type="button"
                            onClick={() => openFrameDetail(frame.id)}
                            className="relative block w-full min-w-0 overflow-hidden rounded-lg border border-border-soft bg-card text-left shadow-sm transition-shadow hover:shadow-md focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring"
                            title={`${formatDateTime(frame.ts_ms)} 的画面`}
                          >
                            <span className="relative block w-full overflow-hidden">
                              <span className="ratio-16-9 relative block w-full bg-muted">
                                <span className="absolute-fill block overflow-hidden">
                                  <FrameView
                                    uid={uid}
                                    frameId={frame.id}
                                    variant="thumb"
                                    alt={`${formatDateTime(frame.ts_ms)} 的画面`}
                                    className="object-cover"
                                  />
                                </span>
                              </span>
                            </span>
                            <span className="tnum flex min-w-0 flex-wrap items-center justify-between gap-x-2 gap-y-1 p-2.5">
                              <span className="text-sm font-medium text-foreground">
                                {formatDateTime(frame.ts_ms).slice(11)}
                              </span>
                              <span className="text-xs text-muted-foreground">{formatBytes(frame.size_bytes)}</span>
                            </span>
                          </button>
                        ))}
                      </div>
                    </div>
                  </div>
                </section>
              ))}
            </div>
          </div>

          {/* 无极滚动哨兵。 */}
          <div ref={sentinelRef} aria-hidden className="h-2" />
          <div className="pt-4 text-center">
            {feedQuery.hasNextPage ? (
              <span className="tnum animate-pulse text-xs text-muted-foreground">
                {feedQuery.isFetchingNextPage
                  ? "正在加载更多…"
                  : `向下滚动加载更多（已显示 ${flatFrames.length}/${totalFrames}）`}
              </span>
            ) : (
              <span className="tnum text-xs text-faint">已全部加载 · 共 {totalFrames} 帧</span>
            )}
          </div>
        </div>
      )}

      <Dialog
        open={dialogOpen}
        onOpenChange={(open) => {
          if (!open) closeDialog();
        }}
      >
        <DialogContent size="xl" className="overflow-y-auto">
          <DialogHeader>
            <DialogTitle className="tnum">
              {openFrame ? formatDateTime(frameTimeMs(openFrame)) : "画面原图"}
            </DialogTitle>
            <DialogDescription>
              {openFrameIndex >= 0
                ? `第 ${openFrameIndex + 1} / ${flatFrames.length} 张 · 已加载范围内`
                : "原图"}
            </DialogDescription>
          </DialogHeader>

          <div className="grid min-w-0 gap-2.5">
            <div className="grid grid-cols-2 gap-2 sm:flex sm:flex-wrap sm:items-center sm:gap-2">
              <Button
                variant="outline"
                className="min-h-9"
                disabled={openFrameIndex <= 0}
                onClick={() => stepFrame(-1)}
                title="更新一点的画面"
              >
                <ChevronLeft className="size-4" aria-hidden />
                上一张
              </Button>
              <Button
                variant="outline"
                className="min-h-9"
                disabled={openFrameIndex < 0 || openFrameIndex >= flatFrames.length - 1}
                onClick={() => stepFrame(1)}
                title="更早一点的画面"
              >
                下一张
                <ChevronRight className="size-4" aria-hidden />
              </Button>
              <a
                href={api.frameUrl(uid, openFrameId ?? 0, "full")}
                className={cn(buttonVariants({ variant: "ghost", size: "sm" }), "tap-target no-underline")}
                title="在新标签页打开这张原图"
                target="_blank"
                rel="noreferrer"
              >
                <ExternalLink className="size-4" aria-hidden />
                打开原图
              </a>
            </div>
            <div className="relative overflow-hidden rounded-md border border-border bg-black">
              <FrameView
                uid={uid}
                frameId={openFrameId}
                variant="full"
                alt={openFrame ? `${formatDateTime(frameTimeMs(openFrame))} 的原图` : "画面原图"}
                className="max-h-[62vh] w-full"
                eager
              />
            </div>
            {openFrame ? (
              <dl className="tnum grid min-w-0 gap-3 text-xs sm:grid-cols-3">
                <div>
                  <dt className="text-muted-foreground">设备时间</dt>
                  <dd className="mt-1">{formatDateTime(openFrame.device_time_ms)}</dd>
                </div>
                <div>
                  <dt className="text-muted-foreground">服务端时间</dt>
                  <dd className="mt-1">{formatDateTime(openFrame.ts_ms)}</dd>
                </div>
                <div>
                  <dt className="text-muted-foreground">分辨率与大小</dt>
                  <dd className="mt-1">{openFrame.width} × {openFrame.height} · {formatBytes(openFrame.size_bytes)}</dd>
                </div>
              </dl>
            ) : null}
          </div>
        </DialogContent>
      </Dialog>
    </div>
  );
}
