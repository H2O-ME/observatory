import { useEffect, useState } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "react-router-dom";
import {
  Camera,
  CheckCircle2,
  Lock,
  Power,
  RotateCcw,
  ShieldCheck,
  Trash2,
  TriangleAlert,
  Unplug,
} from "lucide-react";

import { captureCardValue } from "@/lib/presence";
import { Panel } from "@/components/panel";
import { Banner } from "@/components/async-state";
import { ConfirmDialog } from "@/components/confirm-dialog";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Field, FieldGroup, FieldLabel } from "@/components/ui/field";
import { Input } from "@/components/ui/input";
import { api, isApiError } from "@/lib/api";
import type { Device } from "@/lib/types";
import { formatBytes, formatDateTime, formatDuration, formatAge } from "@/lib/format";
import { capabilitiesOf, captureStatusBanner, selfUpdateBlockedReason, transportOf } from "@/lib/presence";
import { routeBadgesOf } from "@/lib/route";
import { RouteBadgeRow } from "@/components/route-badges";
import { cn } from "@/lib/utils";

function InfoRow({ label, value }: { label: string; value: React.ReactNode }) {
  return (
    <div className="grid min-w-0 grid-cols-[5rem_minmax(0,1fr)] items-baseline gap-2 text-sm sm:grid-cols-[6rem_minmax(0,1fr)]">
      <dt className="break-words text-muted-foreground">{label}</dt>
      <dd className="tnum min-w-0 [overflow-wrap:anywhere]">{value}</dd>
    </div>
  );
}

function num(source: Record<string, unknown>, key: string): number | null {
  const value = source[key];
  return typeof value === "number" && Number.isFinite(value) ? value : null;
}

function text(source: Record<string, unknown>, key: string): string {
  const value = source[key];
  return typeof value === "string" ? value : "";
}

function errorText(failure: unknown, fallback: string): string {
  return isApiError(failure) ? failure.message : fallback;
}

interface Disk {
  mount?: string;
  total?: number;
  free?: number;
  percent?: number;
}

interface SessionRow {
  session_id?: number;
  username?: string;
  state?: string;
  is_console?: boolean;
}

interface Props {
  device: Device;
  onRefresh: () => void;
}

const rowClass = "flex min-w-0 items-center justify-between gap-3 border-b border-border-soft px-4 py-4 last:border-0 sm:px-6";
const bodyClass = "px-4 pt-1 pb-4 sm:px-6 sm:pb-6";

/**
 * Rename form.
 *
 * Local state is seeded from the server value and only re-synced while the form
 * is clean, so a background refetch cannot overwrite what the operator is
 * typing, and switching to another device never inherits the previous name.
 */
function RenamePanel({ device, onSaved }: { device: Device; onSaved: () => void }) {
  const [name, setName] = useState(device.name);
  const [note, setNote] = useState(device.note);
  const [dirty, setDirty] = useState(false);

  useEffect(() => {
    if (dirty) return;
    setName(device.name);
    setNote(device.note);
  }, [device.uid, device.name, device.note, dirty]);

  const save = useMutation({
    mutationFn: () => api.patchDevice(device.uid, { name, note }),
    onSuccess: () => {
      setDirty(false);
      onSaved();
    },
  });

  return (
    <Panel
      title="名称与备注"
      hint="只在控制台显示，不会更改设备的主机名。"
      actions={dirty ? <Badge variant="warning">未保存</Badge> : null}
      bodyClassName={bodyClass}
    >
      <FieldGroup className="gap-4">
        <Field>
          <FieldLabel htmlFor="device-name">显示名称</FieldLabel>
          <Input
            id="device-name"
            className="h-11 w-full lg:h-9"
            value={name}
            onChange={(event) => {
              setDirty(true);
              setName(event.target.value);
            }}
          />
        </Field>
        <Field>
          <FieldLabel htmlFor="device-note">备注</FieldLabel>
          <Input
            id="device-note"
            className="h-11 w-full lg:h-9"
            value={note}
            onChange={(event) => {
              setDirty(true);
              setNote(event.target.value);
            }}
          />
        </Field>
        <Button
          className="h-11 w-full sm:w-auto sm:self-end lg:h-9"
          onClick={() => save.mutate()}
          disabled={save.isPending}
        >
          {save.isPending ? "保存中…" : "保存名称与备注"}
        </Button>
        {save.isError ? (
          <span role="alert" className="text-xs text-destructive">{errorText(save.error, "保存失败")}</span>
        ) : null}
      </FieldGroup>
    </Panel>
  );
}

/**
 * Overview.
 *
 * Capability gating is literal (A13): every control reads its flag from the
 * server's `capabilities` block. Nothing here derives "can I do this?" from the
 * device state or from a timestamp.
 */
export function OverviewView({ device, onRefresh }: Props) {
  const queryClient = useQueryClient();
  const navigate = useNavigate();
  const [message, setMessage] = useState("");
  const [error, setError] = useState("");
  /** One dialog for all destructive actions; `null` = closed. */
  const [pending, setPending] = useState<null | "restart" | "uninstall" | "purge" | "delete">(null);

  const capabilities = capabilitiesOf(device.presence);
  const transport = transportOf(device.presence);
  const capture = device.presence.capture;
  const captureBanner = captureStatusBanner(capture, device.presence.reason);
  const captureBannerIcon = captureBanner
    ? captureBanner.icon === "lock"
      ? Lock
      : captureBanner.icon === "shield"
        ? ShieldCheck
        : captureBanner.icon === "warn"
          ? TriangleAlert
          : Camera
    : Camera;
  const selfUpdateBlocked = selfUpdateBlockedReason(device.presence);
  // The command bus is reachable exactly while the device has a live carrier;
  // `files` is the capability that encodes that (A13: no live channel → files=false).
  const commandBusAvailable = capabilities.files;

  const act = useMutation({
    mutationFn: (action: { type: string; confirm?: boolean }) =>
      api.createCommand(device.uid, action.type, {}, action.confirm ?? false),
    onSuccess: (command) => {
      setMessage(`已下发命令 ${command.type}（${command.status}）`);
      setError("");
      setPending(null);
      onRefresh();
    },
    onError: (failure) => {
      setError(errorText(failure, "命令下发失败"));
      setMessage("");
      setPending(null);
    },
  });

  const uninstall = useMutation({
    mutationFn: () => api.uninstallDevice(device.uid),
    onSuccess: (result) => {
      setMessage(result.message);
      setError("");
      setPending(null);
      onRefresh();
    },
    onError: (failure) => {
      setError(errorText(failure, "卸载失败"));
      setPending(null);
    },
  });

  const purgeFrames = useMutation({
    mutationFn: () => api.purgeFrames(device.uid),
    onSuccess: (result) => {
      setMessage(result.message);
      setError("");
      setPending(null);
      void queryClient.invalidateQueries({ queryKey: ["device", device.uid] });
      void queryClient.invalidateQueries({ queryKey: ["devices"] });
      void queryClient.invalidateQueries({ queryKey: ["timeline"] });
      void queryClient.invalidateQueries({ queryKey: ["frames"] });
      onRefresh();
    },
    onError: (failure) => {
      setError(errorText(failure, "清理失败"));
      setPending(null);
    },
  });

  const remove = useMutation({
    mutationFn: () => api.deleteDevice(device.uid),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["devices"] });
      navigate("/wall", { replace: true });
    },
    onError: (failure) => {
      setError(errorText(failure, "删除失败"));
      setPending(null);
    },
  });

  const cpu = num(device.sysinfo, "cpu_percent");
  const memory = num(device.sysinfo, "mem_percent");
  const memTotal = num(device.sysinfo, "mem_total");
  const disks = Array.isArray(device.sysinfo.disks) ? (device.sysinfo.disks as Disk[]) : [];
  const sessions = Array.isArray(device.sysinfo.sessions) ? (device.sysinfo.sessions as SessionRow[]) : [];
  const canDeleteRecord = device.presence.state === "offline" || device.presence.state === "uninstalled";

  const pythonOffline = Boolean(device.presence.python_offline) || device.go?.python_state === "offline" || device.go?.python_state === "uninstalled";
  const agent = device.go
    ? pythonOffline ? "Go 独立接管" : "Python + Go 并存"
    : device.agent_impl?.toLowerCase() === "go" ? "Go" : "Python";
  const resources = [
    ["CPU 占用", cpu == null ? "—" : `${cpu.toFixed(0)}%`],
    ["内存占用", memory == null ? "—" : `${memory.toFixed(0)}%`],
    ["内存总量", formatBytes(memTotal)],
    ["处理器", text(device.sysinfo, "cpu_model") || "—"],
    ["运行时长", formatDuration(num(device.sysinfo, "uptime_s"))],
    ["当前用户", text(device.sysinfo, "username") || "—"],
  ];
  const routeBadges = routeBadgesOf(device);
  const identity = [
    ["主机名", device.hostname || "—"],
    ["设备标识", device.uid],
    ["系统", `${device.os_name} ${device.os_version}`.trim() || "—"],
    ["架构", device.arch || "—"],
    ["受控端", `${agent} · v${device.agent_version || "?"}${device.protocol ? ` · 协议 ${device.protocol}` : ""}`],
    ["通道", transport === "ws" ? "WebSocket（实时）" : transport === "poll" ? "HTTP 轮询（无实时控制）" : "无活动通道"],
    ["注册时间", formatDateTime(device.enrolled_at_ms)],
    ["最近上报", `${formatDateTime(device.last_seen_ms)}（${formatAge(device.presence.age_ms)}）`],
  ];

  return (
    <div className="grid min-w-0 grid-cols-1 gap-4">
      {message ? (
        <Banner tone="ok" icon={CheckCircle2}>
          {message}
        </Banner>
      ) : null}
      {error ? (
        <Banner tone="error" icon={TriangleAlert}>
          {error}
        </Banner>
      ) : null}

      {captureBanner ? (
        <Banner tone={captureBanner.tone} icon={captureBannerIcon} title={captureBanner.title}>
          <p className="text-xs leading-relaxed text-muted-foreground">{captureBanner.detail}</p>
        </Banner>
      ) : null}

      <Panel bodyClassName="grid min-w-0 grid-cols-1 items-start gap-4 lg:grid-cols-2">
        <section className="min-w-0">
          <h2 className="mb-3">设备信息</h2>
          <dl className="grid min-w-0 gap-3">
            {identity.map(([label, value]) => (
              <InfoRow key={String(label)} label={String(label)} value={value} />
            ))}
            {routeBadges.mainEdge ? (
              <InfoRow
                label="线路"
                value={
                  <RouteBadgeRow
                    edge={routeBadges.mainEdge}
                    doh={routeBadges.mainDoh}
                    extra={routeBadges.mainTransport === "ws" ? "实时" : routeBadges.mainTransport === "poll" ? "轮询" : undefined}
                  />
                }
              />
            ) : null}
            {routeBadges.uploadEdge ? (
              <InfoRow
                label="截图上传"
                value={<RouteBadgeRow edge={routeBadges.uploadEdge} doh={routeBadges.uploadDoh} ech={routeBadges.uploadEch} />}
              />
            ) : null}
            {device.go ? <InfoRow label="Go 端" value={`v${device.go.agent_version || "?"} · ${device.go.state}`} /> : null}
          </dl>
        </section>
        <section className="min-w-0 border-t border-border pt-4 lg:border-t-0 lg:border-l lg:pt-0 lg:pl-6">
          <h2 className="mb-3">资源与存储</h2>
          <dl className="grid min-w-0 gap-3">
            {resources.map(([label, value]) => (
              <InfoRow key={label} label={label} value={value} />
            ))}
            <InfoRow label="截屏状态" value={captureCardValue(capture)} />
            {disks.map((disk, index) => {
              const total = disk.total ?? 0;
              const used = total > 0 && typeof disk.free === "number" ? Math.max(0, total - disk.free) : null;
              const percent = used === null ? disk.percent : (used / total) * 100;
              const usage = percent == null ? "" : `已用 ${Math.round(percent)}% · `;
              return (
                <InfoRow
                  key={disk.mount ?? index}
                  label={`磁盘 ${disk.mount ?? index + 1}`}
                  value={`${usage}可用 ${formatBytes(disk.free)} / ${formatBytes(disk.total)}`}
                />
              );
            })}
          </dl>
        </section>
        {sessions.length > 0 ? (
          <section className="min-w-0 border-t border-border pt-4 lg:col-span-2">
            <h2 className="mb-3">登录会话</h2>
            <ul className="grid min-w-0 gap-2 sm:grid-cols-2">
              {sessions.map((session) => (
                <li key={session.session_id} className="flex min-w-0 flex-wrap items-baseline gap-x-3 gap-y-1 text-sm">
                  <span className="break-all">{session.username || "未登录"}</span>
                  <span className="tnum text-muted-foreground">
                    会话 {session.session_id ?? "—"}{session.is_console ? " · 控制台" : ""} · {session.state || "—"}
                  </span>
                </li>
              ))}
            </ul>
          </section>
        ) : null}
      </Panel>

      {selfUpdateBlocked ? (
        <Banner tone="warn" icon={TriangleAlert} title="无法自动升级">
          <p>{selfUpdateBlocked}</p>
          <p className="mt-1 text-xs leading-relaxed text-muted-foreground">
            该版本不在自动更新路径上，服务器不会向它推送新版本。请在目标机器上重新运行最新的安装脚本（覆盖安装，设备标识与历史记录都会保留）。
          </p>
        </Banner>
      ) : null}

      <div className="grid min-w-0 grid-cols-1 items-start gap-4 lg:grid-cols-2">
        <div className="grid min-w-0 grid-cols-1 gap-4">
          <RenamePanel device={device} onSaved={onRefresh} />
          <Panel
            title="远程操作"
            hint={commandBusAvailable ? "请先核对设备和操作范围。" : "命令通道不可用，当前无法重载配置或重启服务。"}
            flush
          >
            <ul className="flex flex-col">
              <li className={rowClass}>
                <div className="min-w-0">
                  <p className="text-sm font-medium text-foreground">立即截图</p>
                  <p className={cn("mt-1 text-xs", capabilities.screenshot ? "text-muted-foreground" : "text-warning")}>
                    {capabilities.screenshot ? "仅限经授权的设备与桌面会话" : "设备当前未提供截图能力"}
                  </p>
                </div>
                <Button
                  variant="outline"
                  size="sm"
                  className="h-11 lg:h-9"
                  disabled={!capabilities.screenshot || act.isPending}
                  title={capabilities.screenshot ? "让受控端立即截一张图" : "受控端当前无法截图"}
                  onClick={() => act.mutate({ type: "screenshot" })}
                >
                  <Camera className="size-3.5" aria-hidden />
                  截图
                </Button>
              </li>
              <li className={rowClass}>
                <div className="min-w-0">
                  <p className="text-sm font-medium text-foreground">重新加载配置</p>
                  <p className="mt-1 text-xs text-muted-foreground">不重启服务，重新读取服务端设置</p>
                </div>
                <Button
                  size="sm"
                  variant="outline"
                  className="h-11 lg:h-9"
                  disabled={!commandBusAvailable || act.isPending}
                  title={commandBusAvailable ? "重新加载受控端配置" : "没有可用的命令通道"}
                  onClick={() => act.mutate({ type: "reload_config" })}
                >
                  <RotateCcw className="size-3.5" aria-hidden />
                  重载
                </Button>
              </li>
              <li className={rowClass}>
                <div className="min-w-0">
                  <p className="text-sm font-medium text-foreground">重启受控端</p>
                  <p className="mt-1 text-xs text-muted-foreground">只重启服务，不会重启机器</p>
                </div>
                <Button
                  size="sm"
                  variant="outline"
                  className="h-11 lg:h-9"
                  disabled={!commandBusAvailable || act.isPending}
                  title={commandBusAvailable ? "重启受控端服务（不会重启机器）" : "没有可用的命令通道"}
                  onClick={() => setPending("restart")}
                >
                  <Power className="size-3.5" aria-hidden />
                  重启
                </Button>
              </li>
            </ul>
          </Panel>
        </div>

        <div className="grid min-w-0 grid-cols-1 gap-4">
          <Panel title="卸载受控端" tone="danger" hint="卸载将停止服务并移除程序，设备记录仍会保留。" flush>
            <ul>
              <li className={rowClass}>
                <div className="min-w-0">
                  <p className="text-sm font-medium text-foreground">远程卸载</p>
                  <p className={cn("mt-1 text-xs", capabilities.uninstall ? "text-muted-foreground" : "text-warning")}>
                    {capabilities.uninstall
                      ? "会中断现有连接，设备端不会弹出确认。"
                      : device.presence.reason || "设备当前未提供卸载能力"}
                  </p>
                </div>
                <Button
                  size="sm"
                  variant="outline"
                  className="h-11 text-destructive lg:h-9"
                  disabled={!capabilities.uninstall || uninstall.isPending}
                  title={capabilities.uninstall ? "以 SYSTEM 权限自我清理，不弹 UAC" : "设备当前不可下发卸载指令"}
                  onClick={() => setPending("uninstall")}
                >
                  <Unplug className="size-3.5" aria-hidden />
                  卸载
                </Button>
              </li>
            </ul>
          </Panel>
          <Panel
            title="数据清理"
            tone="danger"
            hint="以下操作无法撤销。清空画面与删除设备记录的影响范围不同。"
            flush
            className="min-w-0"
          >
            <ul className="flex flex-col">
              <li className={rowClass}>
                <div className="min-w-0">
                  <p className="text-sm font-medium text-foreground">清空历史画面</p>
                  <p className="mt-1 text-xs text-muted-foreground">保留设备与归档远端副本</p>
                </div>
                <Button
                  size="sm"
                  variant="outline"
                  className="h-11 text-destructive lg:h-9"
                  disabled={purgeFrames.isPending}
                  onClick={() => setPending("purge")}
                >
                  <Trash2 className="size-3.5" aria-hidden />
                  清空
                </Button>
              </li>
              <li className={rowClass}>
                <div className="min-w-0">
                  <p className="text-sm font-medium text-foreground">删除设备记录</p>
                  <p className="mt-1 text-xs text-muted-foreground">
                    {canDeleteRecord ? "不可撤销；会清除画面与归档文件" : "设备仍有活动通道，需先远程卸载"}
                  </p>
                </div>
                <Button
                  size="sm"
                  variant="outline"
                  className="h-11 text-destructive lg:h-9"
                  disabled={remove.isPending || !canDeleteRecord}
                  title={canDeleteRecord ? "删除这台设备的历史记录" : "设备仍有活动通道，请先远程卸载"}
                  onClick={() => setPending("delete")}
                >
                  <Trash2 className="size-3.5" aria-hidden />
                  删除
                </Button>
              </li>
            </ul>
          </Panel>
        </div>
      </div>

      <ConfirmDialog
        open={pending !== null}
        onOpenChange={(open) => {
          if (!open) setPending(null);
        }}
        title={
          pending === "restart"
            ? "重启受控端服务"
            : pending === "uninstall"
              ? "远程卸载"
              : pending === "purge"
                ? "清空历史画面"
                : "删除设备记录"
        }
        description={`目标设备：${device.name || device.uid}（${device.hostname || device.uid}）。${
          pending === "restart"
            ? "只重启受控端服务，不重启机器。实时控制与文件操作会短暂中断。"
            : pending === "uninstall"
              ? "将以 SYSTEM 权限停止服务、删除程序与自启动，设备端不会弹出 UAC 确认。设备记录随后标记为已卸载。"
              : pending === "purge"
                ? "将删除本地全部历史画面与缩略图，无法恢复。归档仓库中的远端副本不受影响。"
                : "将删除设备记录、本地画面和归档仓库中的文件。此操作不可撤销。"
        }`}
        confirmLabel={pending === "restart" ? "重启服务" : pending === "uninstall" ? "确认卸载" : pending === "purge" ? "清空画面" : "删除记录"}
        busy={act.isPending || uninstall.isPending || purgeFrames.isPending || remove.isPending}
        onConfirm={() => {
          if (pending === "restart") act.mutate({ type: "restart_agent", confirm: true });
          else if (pending === "uninstall") uninstall.mutate();
          else if (pending === "purge") purgeFrames.mutate();
          else if (pending === "delete") remove.mutate();
        }}
      />
    </div>
  );
}
