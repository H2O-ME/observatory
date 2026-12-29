import { useQuery } from "@tanstack/react-query";
import type { ReactNode } from "react";

import { ErrorBlock, LoadingBlock } from "@/components/async-state";
import { PageHeader } from "@/components/page-header";
import { Panel } from "@/components/panel";
import { Button } from "@/components/ui/button";
import { api, isApiError } from "@/lib/api";
import { formatBytes, formatDateTime, formatDuration } from "@/lib/format";
import { useServerNow } from "@/store/clock";

const CARRIER_LABEL: Record<string, string> = {
  ws: "WebSocket",
  poll: "HTTP 轮询",
  http: "HTTP（旧链路）",
  none: "无载波",
};

export function SystemPage() {
  const systemQuery = useQuery({ queryKey: ["system"], queryFn: api.getSystem, refetchInterval: 15_000 });
  const healthQuery = useQuery({ queryKey: ["health"], queryFn: api.getHealth, refetchInterval: 15_000 });
  const settingsQuery = useQuery({ queryKey: ["settings"], queryFn: api.getSettings, staleTime: 60_000 });

  const system = systemQuery.data;
  const values = settingsQuery.data?.values ?? {};
  const carriers = healthQuery.data?.carriers ?? system?.channels ?? {};
  const carrierEntries = Object.entries(carriers).sort(([a], [b]) => a.localeCompare(b));
  const carrierTotal = carrierEntries.reduce((sum, [, count]) => sum + (typeof count === "number" ? count : 0), 0);
  const storage = system?.storage;
  const diskUsed = storage ? Math.max(0, storage.disk_total - storage.disk_free) : null;
  const diskPercent = storage && storage.disk_total > 0 && diskUsed !== null
    ? Math.round(diskUsed / storage.disk_total * 100) : null;

  const numberSetting = (key: string): number | null => {
    const value = values[key];
    return typeof value === "number" && Number.isFinite(value) ? value : null;
  };
  const textSetting = (key: string) => {
    const value = values[key];
    return typeof value === "string" && value ? value : "—";
  };
  const durationSetting = (key: string, unit: string) => {
    const value = numberSetting(key);
    return value === null ? "—" : `${value} ${unit}`;
  };
  const quotaMb = numberSetting("storage_quota_mb");
  const quotaTarget = numberSetting("quota_target");
  const archiveEnabled = values.archive_enabled;
  const refreshing = systemQuery.isFetching || healthQuery.isFetching || settingsQuery.isFetching;
  const refreshAll = () => {
    void systemQuery.refetch();
    void healthQuery.refetch();
    void settingsQuery.refetch();
  };

  return (
    <div className="grid min-w-0 grid-cols-1 gap-4">
      <Panel bodyClassName="grid min-w-0 grid-cols-1 gap-4">
        <PageHeader
          title="系统"
          inlineAction
          actions={
            <>
              {system ? (
                <span className="tnum hidden text-sm text-muted-foreground sm:inline" title="每 15 秒自动刷新">
                  上次更新 {formatDateTime(system.server_time_ms)}
                </span>
              ) : null}
              <Button variant="outline" onClick={refreshAll} disabled={refreshing} title="每 15 秒自动刷新">刷新</Button>
            </>
          }
        />
        {systemQuery.isError ? (
          <ErrorBlock
            message={isApiError(systemQuery.error) ? systemQuery.error.message : "无法读取系统状态"}
            retryable onRetry={() => void systemQuery.refetch()}
          />
        ) : systemQuery.isLoading ? <LoadingBlock label="正在读取系统状态…" rows={2} /> : null}
        {system ? (
          <dl className="grid min-w-0 grid-cols-2 gap-4 border-t border-border pt-4 sm:grid-cols-4">
            <Metric label="服务端版本" value={`v${system.version || "—"}`} />
            <Metric label="运行时长" value={formatDuration(system.uptime_s)} />
            <Metric label="设备" value={`${system.devices} 台`} />
            <Metric label="画面" value={`${system.frames} 帧`} />
          </dl>
        ) : null}
      </Panel>

      {healthQuery.isError && system ? (
        <ErrorBlock message="健康检查暂不可用，链路数量以最近一次可用数据为准。" retryable onRetry={() => void healthQuery.refetch()} />
      ) : null}
      {settingsQuery.isError ? (
        <ErrorBlock message="配置读取失败，配额、保留策略和归档状态可能未更新。" retryable onRetry={() => void settingsQuery.refetch()} />
      ) : null}

      {system ? (
        <div className="grid min-w-0 grid-cols-1 items-start gap-4 lg:grid-cols-2">
          <div className="grid min-w-0 grid-cols-1 gap-4">
            <Panel title="存储" actions={diskPercent !== null ? <span className="tnum text-sm">已用 {diskPercent}%</span> : null}>
              <dl>
                <Kv label="已用 / 总容量">{formatBytes(diskUsed)} / {formatBytes(storage?.disk_total)}</Kv>
                <Kv label="可用空间">{formatBytes(storage?.disk_free)}</Kv>
                <Kv label="画面文件">{formatBytes(storage?.frames_bytes)}</Kv>
                <Kv label="缩略图">{formatBytes(storage?.thumbs_bytes)}</Kv>
                <Kv label="数据库">{formatBytes(storage?.db_bytes)}</Kv>
                <Kv label="数据卷配额">{quotaMb === null ? "—" : formatBytes(quotaMb * 1024 * 1024)}</Kv>
                <Kv label="回收目标">{quotaTarget === null ? "—" : `${quotaTarget}%`}</Kv>
              </dl>
            </Panel>
            <Panel title="数据保留">
              <dl>
                <Kv label="画面">{durationSetting("frame_retention_days", "天")}</Kv>
                <Kv label="审计日志">{durationSetting("audit_retention_days", "天")}</Kv>
                <Kv label="命令记录">{durationSetting("command_retention_days", "天")}</Kv>
                <Kv label="清理间隔">{durationSetting("media_retention_interval_s", "秒")}</Kv>
              </dl>
            </Panel>
            <Panel title="归档" actions={typeof archiveEnabled === "boolean" ? (archiveEnabled ? "已开启" : "已关闭") : "未获取"}>
              <dl>
                <Kv label="仓库">{textSetting("archive_repo")}</Kv>
                <Kv label="分支">{textSetting("archive_branch")}</Kv>
                <Kv label="路径前缀">{textSetting("archive_path_prefix")}</Kv>
              </dl>
            </Panel>
          </div>
          <div className="grid min-w-0 grid-cols-1 gap-4">
            <Panel title="运行状态">
              <dl>
                <Kv label="服务端时间"><ServerClock fallback={system.server_time_ms} /></Kv>
                <Kv label="控制会话">{system.control_sessions}</Kv>
                <Kv label="命令记录">{system.commands}</Kv>
                <Kv label="待处理命令">{system.pending_commands}</Kv>
              </dl>
            </Panel>
            <Panel title="设备连接" actions={carrierEntries.length ? <span className="tnum">共 {carrierTotal} 条</span> : null}>
              {carrierEntries.length ? (
                <dl>
                  {carrierEntries.map(([carrier, count]) => (
                    <Kv key={carrier} label={CARRIER_LABEL[carrier] ?? carrier}>{count}</Kv>
                  ))}
                </dl>
              ) : <p className="text-sm text-muted-foreground">暂无连接</p>}
            </Panel>
            <Panel title="安装与访问">
              <dl>
                <Kv label="安装">{system.install.enabled ? "可用 · 开放注册（无需令牌）" : "未启用"}</Kv>
                <Kv label="安装版本">v{system.install.version || "—"}</Kv>
                <Kv label="控制台域名">{system.console_host || "—"}</Kv>
                <Kv label="备用域名">{system.base_urls.join(" · ") || "—"}</Kv>
                <Kv label="安装脚本">{system.install.script_url || "—"}<br />{system.install.cmd_url || "—"}</Kv>
              </dl>
            </Panel>
          </div>
        </div>
      ) : null}
    </div>
  );
}

function ServerClock({ fallback }: { fallback: number }) {
  return <>{formatDateTime(useServerNow() ?? fallback)}</>;
}

function Metric({ label, value }: { label: string; value: ReactNode }) {
  return (
    <div className="min-w-0">
      <dt className="text-sm text-muted-foreground">{label}</dt>
      <dd className="tnum mt-1 break-words text-base font-semibold [overflow-wrap:anywhere]">{value}</dd>
    </div>
  );
}

function Kv({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="flex min-w-0 items-baseline justify-between gap-4 py-2 text-sm first:pt-0 last:pb-0">
      <dt className="shrink-0 text-muted-foreground">{label}</dt>
      <dd className="tnum min-w-0 text-right [overflow-wrap:anywhere]">{children}</dd>
    </div>
  );
}
