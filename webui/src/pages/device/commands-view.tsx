import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { ChevronDown, RefreshCw } from "lucide-react";

import { Banner, EmptyBlock, ErrorBlock, LoadingBlock } from "@/components/async-state";
import { Panel } from "@/components/panel";
import { FeatureRouteBadge } from "@/components/route-badges";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { useViewport } from "@/hooks/use-viewport";
import { api, isApiError } from "@/lib/api";
import { formatDateTime, formatDuration } from "@/lib/format";
import type { Command, CommandStatus, Device } from "@/lib/types";
import { cn } from "@/lib/utils";

const PAGE = 25;

const TYPE_LABEL: Record<string, string> = {
  screenshot: "立即截图",
  collect_now: "立即采集",
  sysinfo: "系统信息",
  files: "文件操作",
  log_tail: "读取日志",
  update: "升级受控端",
  reload_config: "重载配置",
  restart_agent: "重启受控端",
  uninstall: "远程卸载",
  reboot: "重启机器",
  poweroff: "关机",
  exec: "执行命令",
};

const STATUS_LABEL: Record<CommandStatus, string> = {
  pending: "排队中",
  dispatched: "已下发",
  running: "执行中",
  ok: "成功",
  error: "失败",
  timeout: "超时",
  unconfirmed: "未确认",
  cancelled: "已取消",
};

const STATUS_VARIANT: Record<
  CommandStatus,
  "neutral" | "default" | "success" | "destructive" | "warning"
> = {
  pending: "neutral",
  dispatched: "default",
  running: "default",
  ok: "success",
  error: "destructive",
  timeout: "warning",
  unconfirmed: "warning",
  cancelled: "neutral",
};

/** Rail marker colour per status. */
const STATUS_DOT: Record<CommandStatus, string> = {
  pending: "bg-faint animate-sm-pulse",
  dispatched: "bg-primary",
  running: "bg-primary animate-sm-pulse",
  ok: "bg-success",
  error: "bg-destructive",
  timeout: "bg-warning",
  unconfirmed: "bg-warning",
  cancelled: "bg-faint",
};

/** `error_code` is the machine-readable reason from the unified error contract. */
const ERROR_CODE_TEXT: Record<string, string> = {
  GONE: "设备/链路已不存在（设备离线或会话被关闭）",
  UNSUPPORTED: "受控端不支持该操作，或当前状态不允许",
  TIMEOUT: "受控端在预算内没有响应",
  RATE: "被限流，稍后重试",
  AUTH: "认证失败",
  BAD_REQUEST: "请求被受控端拒绝",
  INTERNAL: "受控端内部错误",
};

function elapsedOf(command: Command): string {
  if (!command.dispatched_at_ms) return "—";
  const end = command.finished_at_ms ?? 0;
  if (!end) return "进行中";
  return formatDuration(Math.max(0, (end - command.dispatched_at_ms) / 1000));
}

/**
 * Command journal for one device.
 *
 * The list is server-paginated (`limit`/`offset`; the server does not return a
 * total, so "next page" is enabled by a full page). While anything is still in
 * flight the page polls, and the console socket additionally invalidates this
 * query on `command_created` / `command_updated`.
 */
export function CommandsView({ device }: { device: Device }) {
  const viewport = useViewport();
  const watch = viewport === "watch";
  const [offset, setOffset] = useState(0);
  const [expanded, setExpanded] = useState<string | null>(null);

  const query = useQuery({
    queryKey: ["commands", device.uid, PAGE, offset],
    queryFn: () => api.listCommands(device.uid, PAGE, offset),
    // Fast poll only while something is in flight (the socket invalidates on
    // command_created/updated anyway); a settled journal drops to 30s repair
    // polling instead of a permanent 5s loop.
    refetchInterval: (query) => {
      const commands = query.state.data?.commands;
      const active = commands?.some(
        (command) =>
          command.status === "pending" ||
          command.status === "dispatched" ||
          // `running`: the agent is still working (uninstall) — keep polling fast
          // so the confirmation (or the unconfirmed deadline) shows up promptly.
          command.status === "running",
      );
      return active ? 5_000 : 30_000;
    },
  });

  const commands = query.data?.commands ?? [];
  const busy = query.isFetching;
  const page = Math.floor(offset / PAGE) + 1;

  const activeCount = commands.filter(({ status }) => status === "pending" || status === "dispatched" || status === "running").length;
  const attentionCount = commands.filter(({ status }) => status === "error" || status === "timeout" || status === "unconfirmed").length;

  return (
    <div className="grid min-w-0 grid-cols-1 gap-4">
      <div className="grid min-w-0 grid-cols-[minmax(0,1fr)_auto] items-center gap-4">
        <div className="min-w-0">
          <h2 className="text-base font-semibold">
            命令记录
            <span className="ml-2 text-xs font-normal text-muted-foreground">链路</span>
            <FeatureRouteBadge device={device} feature="commands" className="font-normal" />
          </h2>
          <p className="tnum mt-1 flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-muted-foreground">
            <span>第 {page} 页 · 本页 {commands.length} 条</span>
            {activeCount > 0 && <span>进行中 {activeCount}</span>}
            {attentionCount > 0 && <span className="text-warning">失败、超时或未确认 {attentionCount}</span>}
          </p>
        </div>
        <Button size="sm" variant="outline" className="h-11 lg:h-9" onClick={() => void query.refetch()} disabled={busy}>
          <RefreshCw className={cn(busy && "animate-spin")} aria-hidden />
          刷新
        </Button>
      </div>

      {query.isError ? (
        <ErrorBlock
          message={isApiError(query.error) ? query.error.message : "无法读取命令记录"}
          retryable
          onRetry={() => void query.refetch()}
        />
      ) : query.isLoading ? (
        <LoadingBlock label="正在读取命令记录…" rows={4} />
      ) : commands.length === 0 ? (
        <EmptyBlock
          title={offset > 0 ? "这一页没有更多记录" : "还没有命令记录"}
          description="这里按时间记录操作类型、用时及执行结果。"
          action={
            offset > 0 ? (
              <Button
                size="sm"
                variant="outline"
                onClick={() => setOffset(Math.max(0, offset - PAGE))}
              >
                返回上一页
              </Button>
            ) : undefined
          }
        />
      ) : (
        <Panel flush>
          <div className="tnum flex flex-wrap justify-between gap-2 border-b border-border-soft px-4 py-3 text-xs text-muted-foreground sm:px-6">
            <span>展开查看参数与结果</span>
            <span>服务端时间 · {activeCount > 0 ? "每 5 秒刷新" : "每 30 秒刷新"}</span>
          </div>
          <ol className="divide-y divide-border-soft">
            {commands.map((command) => {
              const open = expanded === command.id;
              const status = (command.status ?? "pending") as CommandStatus;
              const errorText = command.error
                ? `${command.error_code ? `${ERROR_CODE_TEXT[command.error_code] ?? command.error_code}：` : ""}${command.error}`
                : null;
              return (
                <li key={command.id} className="min-w-0">
                  <button
                    type="button"
                    onClick={() => setExpanded(open ? null : command.id)}
                    aria-expanded={open}
                    className="tap-row grid w-full min-w-0 grid-cols-[auto_minmax(0,1fr)_auto] items-start gap-2 px-4 py-4 text-left hover:bg-muted sm:gap-3 sm:px-6"
                  >
                    <span className="mt-1.5 flex w-2 shrink-0 justify-center">
                      <span className={cn("size-2 rounded-full", STATUS_DOT[status])} aria-hidden />
                    </span>
                    <span className="grid min-w-0 grid-cols-1 gap-1.5 sm:grid-cols-[minmax(0,1fr)_auto] sm:items-center">
                      <span className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1">
                        <span className="min-w-0 text-sm font-semibold text-foreground">
                          {TYPE_LABEL[command.type] ?? command.type}
                        </span>
                        <Badge variant={STATUS_VARIANT[status]}>{STATUS_LABEL[status] ?? status}</Badge>
                        {command.attempts > 1 && (
                          <span className="tnum text-xs text-warning">已投递 {command.attempts} 次</span>
                        )}
                      </span>
                      <span className="tnum text-xs text-muted-foreground">
                        创建于 {formatDateTime(command.created_at_ms)}
                      </span>
                      <span className="tnum flex min-w-0 flex-wrap gap-x-4 gap-y-1 text-xs text-muted-foreground sm:col-span-2">
                        <span>耗时 {elapsedOf(command)}</span>
                        <span>预算 {command.deadline_ms / 1000} 秒</span>
                        <span className="font-mono text-faint">#{command.id.slice(0, 8)}</span>
                      </span>
                      {!open && (errorText || command.error_code) ? (
                        <span className="line-clamp-2 min-w-0 text-xs leading-relaxed text-destructive sm:col-span-2">
                          {errorText || command.error_code}
                        </span>
                      ) : null}
                    </span>
                    <ChevronDown
                      className="mt-1 size-4 shrink-0 text-faint transition-transform"
                      style={{ transform: open ? "rotate(0deg)" : "rotate(-90deg)" }}
                      aria-hidden
                    />
                  </button>

                  {open ? (
                    <div className="animate-sm-fade mx-3 mb-4 grid min-w-0 grid-cols-1 gap-4 rounded-lg bg-muted p-3 sm:mx-6 sm:p-4">
                      <dl
                        className={cn(
                          "tnum grid min-w-0 gap-x-4 gap-y-2 text-xs leading-relaxed",
                          watch ? "grid-cols-1" : "grid-cols-[4rem_minmax(0,1fr)]",
                        )}
                      >
                        <dt className="text-muted-foreground">命令 ID</dt>
                        <dd className="break-all font-mono text-muted-foreground">{command.id}</dd>
                        <dt className="text-faint">下发时间</dt>
                        <dd className="text-muted-foreground">
                          {formatDateTime(command.dispatched_at_ms ?? 0)}
                        </dd>
                        <dt className="text-faint">结束时间</dt>
                        <dd className="text-muted-foreground">
                          {formatDateTime(command.finished_at_ms ?? 0)}
                        </dd>
                        <dt className="text-faint">错误码</dt>
                        <dd className="break-words text-muted-foreground">
                          {command.error_code
                            ? `${command.error_code} · ${ERROR_CODE_TEXT[command.error_code] ?? "未知"}`
                            : "—"}
                        </dd>
                      </dl>
                      {command.error ? <Banner tone="error">{command.error}</Banner> : null}
                      <JsonBlock label="请求参数" value={command.payload} />
                      {command.result !== null && command.result !== undefined ? (
                        <JsonBlock label="执行结果" value={command.result} />
                      ) : null}
                    </div>
                  ) : null}
                </li>
              );
            })}
          </ol>
        </Panel>
      )}

      <div className="grid min-w-0 grid-cols-[auto_minmax(0,1fr)_auto] items-center gap-2 [&_button]:min-h-11 lg:[&_button]:min-h-9">
        <Button
          size="sm"
          variant="outline"
          disabled={busy || offset <= 0}
          onClick={() => setOffset(Math.max(0, offset - PAGE))}
        >
          上一页
        </Button>
        <span className="tnum min-w-0 text-center text-xs text-muted-foreground">
          第 {page} 页{!watch && ` · 本页 ${commands.length} 条`}
        </span>
        <Button
          size="sm"
          variant="outline"
          disabled={busy || commands.length < PAGE}
          onClick={() => setOffset(offset + PAGE)}
        >
          下一页
        </Button>
      </div>
    </div>
  );
}

function JsonBlock({ label, value }: { label: string; value: unknown }) {
  let text: string;
  try {
    text = JSON.stringify(value, null, 2);
  } catch {
    text = String(value);
  }
  if (text.length > 4000) text = `${text.slice(0, 4000)}\n…（已截断）`;
  return (
    <div className="min-w-0">
      <p className="mb-2 text-xs font-medium text-muted-foreground">{label}</p>
      <pre className="max-w-full rounded-md bg-card p-3 font-mono text-xs leading-relaxed whitespace-pre-wrap [overflow-wrap:anywhere] sm:max-h-64 sm:overflow-auto">
        {text}
      </pre>
    </div>
  );
}
