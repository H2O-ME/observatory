import { useEffect, useRef, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "react-router-dom";
import { Check, ChevronRight, Copy, Download, RefreshCw, Rocket, Trash2, Upload, X } from "lucide-react";

import { Banner, EmptyBlock, ErrorBlock, LoadingBlock } from "@/components/async-state";
import { ConfirmDialog } from "@/components/confirm-dialog";
import { MetaChip, PageHeader } from "@/components/page-header";
import { Panel } from "@/components/panel";
import { Button, buttonVariants } from "@/components/ui/button";
import { Progress } from "@/components/ui/progress";
import { Spinner } from "@/components/ui/spinner";
import { Switch } from "@/components/ui/switch";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { api, isApiError } from "@/lib/api";
import { formatBytes, formatDateTime } from "@/lib/format";
import type { Command, Package as PackageDto } from "@/lib/types";
import { cn } from "@/lib/utils";

interface GoDeployEntry {
  commandId: string | null;
  status: string;
  detail?: string;
}

const COMMAND_TERMINAL = new Set(["ok", "error", "timeout", "unconfirmed", "cancelled"]);
const DEPLOY_STATUS_LABEL: Record<string, string> = {
  pending: "排队中",
  dispatched: "已下发",
  running: "执行中",
  ok: "已完成",
  error: "失败",
  timeout: "超时",
  unconfirmed: "无回执",
  cancelled: "已取消",
};
const GO_COMPANION_LABEL: Record<string, string> = {
  online: "在线",
  degraded: "受限",
  offline: "离线",
  uninstalling: "卸载中",
  uninstalled: "已卸载",
};

/** 把 exec 命令回执压成一行摘要（exit + 输出最后两行）。 */
function commandDetail(command: Command): string {
  if (command.error) return command.error;
  const result = command.result;
  if (!result || typeof result !== "object") return "";
  const payload = result as Record<string, unknown>;
  const exitCode = typeof payload.exit_code === "number" ? payload.exit_code : null;
  const stdout = typeof payload.stdout === "string" ? payload.stdout.trim() : "";
  const stderr = typeof payload.stderr === "string" ? payload.stderr.trim() : "";
  const lines = `${stdout}\n${stderr}`
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter(Boolean);
  const tail = lines.slice(-2).join(" · ");
  return [exitCode !== null ? `exit ${exitCode}` : "", tail].filter(Boolean).join(" · ");
}

const tapClass = "min-h-11 lg:min-h-8";

function PackagePanel({
  go, packages, latest, deleting, onDelete,
}: {
  go: boolean;
  packages: PackageDto[];
  latest: string | null;
  deleting: boolean;
  onDelete: (pkg: PackageDto) => void;
}) {
  const channel = go ? "Go" : "Python";

  return (
    <Panel
      title={`${channel} 安装包`}
      hint={go ? "独立版本线，仅手动部署。" : "自动更新只使用最高语义版本，上传旧包不会降级。"}
      actions={<span className="tnum text-sm text-muted-foreground">{packages.length} 个</span>}
      flush
    >
      {!packages.length ? (
        <EmptyBlock
          title={`暂无 ${channel} 安装包`}
          description={
            <span className="break-all">
              在上方选择 {go ? "observatory-goagent-<版本>.zip" : "observatory-agent-<版本>.zip"}。
            </span>
          }
        />
      ) : (
        <ul className="min-w-0 divide-y divide-border">
          {packages.map((pkg) => {
            const isLatest = pkg.version === latest;
            const label = `${channel} 安装包 v${pkg.version}`;
            return (
              <li
                key={pkg.version}
                className="grid min-w-0 grid-cols-1 gap-2 px-6 py-4 sm:grid-cols-[minmax(0,1fr)_auto] sm:items-center sm:gap-4"
              >
                <div className="grid min-w-0 gap-1">
                  <div className="flex min-w-0 flex-wrap items-center gap-2">
                    <span className="tnum min-w-0 break-all text-sm font-semibold">v{pkg.version}</span>
                    {isLatest ? <MetaChip>最新</MetaChip> : null}
                  </div>
                  <div className="tnum flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1 text-xs text-muted-foreground">
                    <span>{formatDateTime(pkg.created_at_ms)}</span>
                    <span>{formatBytes(pkg.size_bytes)}</span>
                  </div>
                  <details className="min-w-0 text-sm">
                    <summary className="cursor-pointer py-1 text-muted-foreground">文件详情</summary>
                    {pkg.notes ? <p className="mb-2 whitespace-pre-wrap [overflow-wrap:anywhere]">{pkg.notes}</p> : null}
                    <p className="break-all">{pkg.filename}</p>
                    {pkg.sha256 ? <code className="mt-1 block break-all text-xs text-muted-foreground select-all">SHA-256: {pkg.sha256}</code> : null}
                  </details>
                </div>
                <div className="flex min-w-0 flex-wrap items-center gap-2">
                  <a
                    href={pkg.download_url}
                    className={cn(buttonVariants({ variant: "outline", size: "sm" }), "no-underline", tapClass)}
                    aria-label={`下载 ${label}`}
                  >
                    <Download data-icon="inline-start" aria-hidden />下载
                  </a>
                  <Button
                    size="sm"
                    variant="ghost"
                    className={tapClass}
                    disabled={deleting}
                    onClick={() => onDelete(pkg)}
                    title={isLatest ? "删除后将以剩余安装包中的最高版本为最新版本" : `删除 ${label}`}
                    aria-label={`删除 ${label}`}
                  >
                    <Trash2 data-icon="inline-start" aria-hidden />删除
                  </Button>
                </div>
              </li>
            );
          })}
        </ul>
      )}
    </Panel>
  );
}

export function UpdatesPage() {
  const queryClient = useQueryClient();
  const inputRef = useRef<HTMLInputElement | null>(null);
  const abortRef = useRef<AbortController | null>(null);

  const [progress, setProgress] = useState<{ loaded: number; total: number; name: string } | null>(null);
  const [message, setMessage] = useState("");
  const [error, setError] = useState("");
  const [copiedCommand, setCopiedCommand] = useState(false);
  const [copyError, setCopyError] = useState("");
  const [fullRolloutOpen, setFullRolloutOpen] = useState(false);
  const [pendingDelete, setPendingDelete] = useState<{ pkg: PackageDto; go: boolean } | null>(null);
  const [goDeploySelected, setGoDeploySelected] = useState<Set<string>>(new Set());
  const [goDeploy, setGoDeploy] = useState<Record<string, GoDeployEntry>>({});
  const [goDeployConfirmOpen, setGoDeployConfirmOpen] = useState(false);
  const goDeployRef = useRef(goDeploy);
  goDeployRef.current = goDeploy;

  const query = useQuery({ queryKey: ["updates"], queryFn: api.getUpdates, refetchInterval: 30_000 });
  const devicesQuery = useQuery({ queryKey: ["devices"], queryFn: api.listDevices, refetchInterval: 30_000 });

  const remove = useMutation({
    mutationFn: (version: string) => api.deletePackage(version),
    onSuccess: (result) => {
      setMessage(result.message);
      setError("");
      void queryClient.invalidateQueries({ queryKey: ["updates"] });
      void queryClient.invalidateQueries({ queryKey: ["devices"] });
    },
    onError: (failure) => setError(isApiError(failure) ? failure.message : "删除失败"),
  });
  const removeGo = useMutation({
    mutationFn: (version: string) => api.deleteGoPackage(version),
    onSuccess: (result) => {
      setMessage(result.message);
      setError("");
      void queryClient.invalidateQueries({ queryKey: ["updates"] });
      void queryClient.invalidateQueries({ queryKey: ["devices"] });
    },
    onError: (failure) => setError(isApiError(failure) ? failure.message : "删除失败"),
  });
  const copyCommand = async (value: string) => {
    setCopyError("");
    try {
      await navigator.clipboard.writeText(value);
      setCopiedCommand(true);
      window.setTimeout(() => setCopiedCommand(false), 1500);
    } catch {
      setCopyError("复制失败，请手动选择下方文本");
    }
  };

  // 可视化灰度部署：轮询每个已下发 exec 命令的状态直到终态。
  const hasActiveDeploy = Object.values(goDeploy).some(
    (entry) => entry.commandId && !COMMAND_TERMINAL.has(entry.status),
  );
  useEffect(() => {
    if (!hasActiveDeploy) return;
    const timer = window.setInterval(() => {
      const targets = Object.entries(goDeployRef.current).filter(
        ([, entry]) => entry.commandId && !COMMAND_TERMINAL.has(entry.status),
      );
      for (const [uid, entry] of targets) {
        void api
          .getCommand(uid, entry.commandId as string)
          .then((command) => {
            setGoDeploy((prev) => {
              const current = prev[uid];
              if (!current || current.commandId !== command.id) return prev;
              const detail = commandDetail(command) || current.detail;
              if (current.status === command.status && current.detail === detail) return prev;
              return { ...prev, [uid]: { ...current, status: command.status, detail } };
            });
            if (command.status === "ok") {
              void queryClient.invalidateQueries({ queryKey: ["devices"] });
            }
          })
          .catch(() => {
            /* 轮询瞬时失败：下一拍再试 */
          });
      }
    }, 1500);
    return () => window.clearInterval(timer);
  }, [hasActiveDeploy, queryClient]);

  const upload = async (file: File) => {
    const controller = new AbortController();
    abortRef.current = controller;
    setError("");
    setMessage("");
    setProgress({ loaded: 0, total: file.size, name: file.name });
    try {
      const pkg = await api.uploadPackage(file, "", {
        signal: controller.signal,
        onProgress: (loaded, total) => setProgress({ loaded, total: total || file.size, name: file.name }),
      });
      if (pkg.kind === "goagent") {
        setMessage(`已上传 Go 受控端包 v${pkg.version} · sha256 ${pkg.sha256.slice(0, 16)}…（仅手动灰度部署，不会自动推送）`);
        void queryClient.invalidateQueries({ queryKey: ["updates"] });
        void queryClient.invalidateQueries({ queryKey: ["devices"] });
        return;
      }
      // 0.3.7 审计 O06：原先用"不等于 latest"判定，把更高版本也说成"低于最新"。
      // 服务端的 latest 是最高 semver，所以这里必须真的比较大小（与 server 侧
      // `is_newer`/`parse_version` 同一套语义，只比较 major.minor.patch）。
      const latest = query.data?.latest_agent_version ?? "";
      const compare = compareSemver(pkg.version, latest);
      const hint =
        !latest || compare === 0
          ? ""
          : compare > 0
            ? "（高于当前最新版本，已成为最新）"
            : "（低于当前最新版本，不会成为最新）";
      setMessage(`已上传 Python 包 v${pkg.version} · sha256 ${pkg.sha256.slice(0, 16)}…${hint}`);
      void queryClient.invalidateQueries({ queryKey: ["updates"] });
      void queryClient.invalidateQueries({ queryKey: ["devices"] });
    } catch (failure) {
      if (isApiError(failure) && failure.message.includes("取消")) setMessage("已取消上传");
      else setError(isApiError(failure) ? failure.message : "上传失败");
    } finally {
      abortRef.current = null;
      setProgress(null);
      if (inputRef.current) inputRef.current.value = "";
    }
  };

  const data = query.data;
  const packages = data?.packages ?? [];
  const latest = data?.latest_agent_version ?? null;
  const goAgent = data?.go_agent;
  const goPackages = goAgent?.packages ?? [];
  const goLatest = goAgent?.latest_version ?? null;
  const outdated = data?.outdated ?? [];
  const rolloutUids = data?.rollout_uids ?? [];
  const rolloutActive = data?.rollout_active ?? rolloutUids.length > 0;
  const rolloutSet = new Set(rolloutUids.map((uid) => uid.toUpperCase()));
  const rolloutDevices = (devicesQuery.data?.devices ?? []).filter(
    (device) => device.presence.state !== "uninstalled",
  );
  const rolloutMutation = useMutation({
    mutationFn: (uids: string[]) => api.patchSettings({ update_rollout_uids: uids.join(",") }),
    onSuccess: async () => {
      void queryClient.invalidateQueries({ queryKey: ["devices"] });
      await queryClient.invalidateQueries({ queryKey: ["updates"] });
    },
    onSettled: () => setFullRolloutOpen(false),
  });
  const toggleRollout = (uid: string, checked: boolean) => {
    const next = new Set(rolloutSet);
    if (checked) next.add(uid.toUpperCase());
    else next.delete(uid.toUpperCase());
    // 关闭最后一个开关等同于清空名单，必须确认扩大发布范围。
    if (!next.size && rolloutActive) {
      setFullRolloutOpen(true);
      return;
    }
    rolloutMutation.mutate(Array.from(next).sort());
  };
  const toggleGoDeployDevice = (uid: string, checked: boolean) => {
    setGoDeploySelected((prev) => {
      const next = new Set(prev);
      if (checked) next.add(uid);
      else next.delete(uid);
      return next;
    });
  };
  const deployGoToSelected = () => {
    const command = goAgent?.install_command ?? "";
    if (!command || !goLatest) return;
    const targets = Array.from(goDeploySelected);
    if (targets.length === 0) return;
    setMessage("");
    setError("");
    for (const uid of targets) {
      setGoDeploy((prev) => ({ ...prev, [uid]: { commandId: null, status: "pending", detail: "下发中…" } }));
    }
    void (async () => {
      for (const uid of targets) {
        try {
          const record = await api.createCommand(uid, "exec", { command, timeout_s: 180 }, true);
          setGoDeploy((prev) => ({
            ...prev,
            [uid]: { commandId: record.id, status: record.status, detail: "" },
          }));
        } catch (failure) {
          setGoDeploy((prev) => ({
            ...prev,
            [uid]: {
              commandId: null,
              status: "error",
              detail: isApiError(failure) ? failure.message : "下发失败",
            },
          }));
        }
      }
      setGoDeployConfirmOpen(false);
    })();
  };
  const busy = query.isFetching || devicesQuery.isFetching;
  const uploading = progress !== null;
  const uploadPercent = progress && progress.total > 0 ? Math.round((progress.loaded / progress.total) * 100) : 0;
  const deletingLatest = pendingDelete && pendingDelete.pkg.version === (pendingDelete.go ? goLatest : latest);
  const deployEntries = Object.values(goDeploy);
  const dispatching = deployEntries.some((entry) => entry.status === "pending" && !entry.commandId);
  const inProgress = deployEntries.filter((entry) => !COMMAND_TERMINAL.has(entry.status)).length;
  const completed = deployEntries.filter((entry) => entry.status === "ok").length;
  const deviceState = devicesQuery.isError ? (
    <ErrorBlock
      message={isApiError(devicesQuery.error) ? devicesQuery.error.message : "无法读取设备列表"}
      retryable
      onRetry={() => void devicesQuery.refetch()}
    />
  ) : devicesQuery.isLoading ? (
    <LoadingBlock label="正在读取设备列表…" rows={2} />
  ) : !rolloutDevices.length ? (
    <EmptyBlock title="暂无可用设备" />
  ) : null;

  return (
    <div className="grid w-full min-w-0 grid-cols-1 gap-4 [overflow-wrap:anywhere]">
      <PageHeader
        title="版本与更新"
        inlineAction
        actions={
          <Button
            variant="outline"
            title="每 30 秒自动刷新"
            onClick={() => {
              void query.refetch();
              void devicesQuery.refetch();
            }}
            disabled={busy}
          >
            <RefreshCw data-icon="inline-start" className={cn(busy && "animate-spin")} aria-hidden />
            刷新
          </Button>
        }
      />

      <input
        ref={inputRef}
        type="file"
        accept=".zip,application/zip"
        className="hidden"
        aria-label="选择受控端安装包"
        onChange={(event) => {
          const file = event.target.files?.[0];
          if (file) void upload(file);
        }}
      />

      {query.isError ? (
        <ErrorBlock
          message={`${data ? "刷新失败，以下为上次读取的数据。" : ""}${isApiError(query.error) ? query.error.message : "无法读取更新状态"}`}
          retryable
          onRetry={() => void query.refetch()}
        />
      ) : null}

      <div
        className="min-w-0"
        onDragOver={(event) => event.preventDefault()}
        onDrop={(event) => {
          event.preventDefault();
          if (uploading) return;
          const file = event.dataTransfer.files?.[0];
          if (file) void upload(file);
        }}
      >
        <Panel
          title={data ? <span className="tnum break-all">服务端 v{data.server_version}</span> : "版本概览"}
          actions={
            <Button className="min-h-11 lg:min-h-9" disabled={uploading} onClick={() => inputRef.current?.click()}>
              {uploading ? <Spinner /> : <Upload data-icon="inline-start" aria-hidden />}
              {uploading ? "上传中" : "选择安装包"}
            </Button>
          }
          bodyClassName="grid grid-cols-1 gap-4 pt-1"
        >
          {data ? (
            <dl className="tnum grid min-w-0 grid-cols-2 gap-4 md:grid-cols-4">
              <div className="min-w-0">
                <dt className="text-sm text-muted-foreground">Python 最新</dt>
                <dd className="mt-1 text-base font-semibold break-all">{latest ? `v${latest}` : "未上传"}</dd>
              </div>
              <div className="min-w-0">
                <dt className="text-sm text-muted-foreground">Go 最新</dt>
                <dd className="mt-1 text-base font-semibold break-all">{goLatest ? `v${goLatest}` : "未上传"}</dd>
              </div>
              <div className="min-w-0">
                <dt className="text-sm text-muted-foreground">自动更新范围</dt>
                <dd className="mt-1 text-base font-semibold">
                  {rolloutActive ? "灰度" : "全量"}
                  {rolloutActive ? <span className="ml-2 text-sm font-normal">{rolloutUids.length} 台</span> : null}
                </dd>
              </div>
              <div className="min-w-0">
                <dt className="text-sm text-muted-foreground">{rolloutActive ? "灰度内待更新" : "待更新设备"}</dt>
                <dd className="mt-1 text-base font-semibold">
                  {latest ? outdated.length : "—"}{latest ? <span className="ml-1 text-sm font-normal">台</span> : null}
                </dd>
              </div>
            </dl>
          ) : query.isLoading ? <LoadingBlock label="正在读取版本信息…" rows={1} /> : null}
          <p className="text-xs leading-relaxed text-muted-foreground">
            选择或拖入 .zip 即上传。Python 新版本按当前范围自动推送给低版本设备；Go 包仅供手动部署。
          </p>
          {progress ? (
            <div className="grid min-w-0 gap-2 border-t border-border pt-4">
              <div className="flex min-w-0 flex-wrap items-center justify-between gap-2">
                <span className="min-w-0 break-all font-mono text-xs">{progress.name}</span>
                <Button size="sm" variant="outline" className={tapClass} onClick={() => abortRef.current?.abort()}>
                  <X data-icon="inline-start" aria-hidden />取消上传
                </Button>
              </div>
              <Progress value={uploadPercent} aria-label="安装包上传进度" />
              <div className="tnum flex flex-wrap justify-between gap-2 text-xs text-muted-foreground">
                <span>{formatBytes(progress.loaded)} / {formatBytes(progress.total)}</span>
                <span>{uploadPercent}%{uploadPercent === 100 ? " · 等待服务器确认" : ""}</span>
              </div>
            </div>
          ) : null}
        </Panel>
      </div>

      {error ? <Banner tone="error">{error}</Banner> : message ? <Banner tone="ok">{message}</Banner> : null}

      {data ? (
        <Tabs defaultValue="packages" className="min-w-0 flex-col gap-4">
          <TabsList variant="line" className="min-h-11 w-full justify-start" aria-label="更新管理">
            <TabsTrigger value="packages" className="min-h-11 sm:flex-none">安装包</TabsTrigger>
            <TabsTrigger value="rollout" className="min-h-11 sm:flex-none">自动更新</TabsTrigger>
            <TabsTrigger value="go" className="min-h-11 sm:flex-none">Go 灰度</TabsTrigger>
          </TabsList>
          <TabsContent value="packages" className="min-w-0">
            <div className="grid min-w-0 grid-cols-1 items-start gap-4 xl:grid-cols-2">
              <PackagePanel
                go={false}
                packages={packages}
                latest={latest}
                deleting={remove.isPending}
                onDelete={(pkg) => setPendingDelete({ pkg, go: false })}
              />
              <PackagePanel
                go
                packages={goPackages}
                latest={goLatest}
                deleting={removeGo.isPending}
                onDelete={(pkg) => setPendingDelete({ pkg, go: true })}
              />
            </div>
          </TabsContent>

          <TabsContent value="rollout" className="min-w-0">
            <div className="grid min-w-0 grid-cols-1 items-start gap-4 xl:grid-cols-2">
              <Panel
                title="灰度名单"
                hint="切换后立即保存。名单非空时，只有名单内设备会自动收到 Python 更新。"
                actions={
                  <MetaChip tone={rolloutActive ? "warn" : "default"} className="tnum">
                    {rolloutActive ? `灰度 · ${rolloutUids.length} 台` : "全量"}
                  </MetaChip>
                }
                flush
              >
                {rolloutMutation.isPending || rolloutMutation.isError || rolloutMutation.isSuccess ? (
                  <div className="px-6 py-2">
                    {rolloutMutation.isError ? (
                      <Banner tone="error">
                        {isApiError(rolloutMutation.error) ? rolloutMutation.error.message : "保存灰度名单失败"}
                      </Banner>
                    ) : rolloutMutation.isPending ? (
                      <Banner>正在保存灰度名单…</Banner>
                    ) : <Banner tone="ok">灰度名单已保存</Banner>}
                  </div>
                ) : null}
                {deviceState ? <div className="px-6 py-4">{deviceState}</div> : (
                  <ul className="min-w-0 divide-y divide-border">
                    {rolloutDevices.map((device) => {
                      const checked = rolloutSet.has(device.uid.toUpperCase());
                      const label = device.name || device.uid;
                      return (
                        <li key={device.uid} className="grid min-w-0 grid-cols-[minmax(0,1fr)_auto] items-center gap-4 px-6 py-3">
                          <div className="min-w-0">
                            <p className="text-sm font-medium">{label}</p>
                            <p className="tnum mt-1 break-all font-mono text-xs text-muted-foreground">
                              {device.name ? `${device.uid} · ` : ""}v{device.agent_version || "?"}
                            </p>
                          </div>
                          <Switch
                            className="after:-top-3.5 after:-bottom-3.5"
                            checked={checked}
                            disabled={rolloutMutation.isPending || query.isError}
                            onCheckedChange={(value) => toggleRollout(device.uid, Boolean(value))}
                            aria-label={`${label} 的灰度更新`}
                          />
                        </li>
                      );
                    })}
                  </ul>
                )}
                {rolloutActive ? (
                  <div className="border-t border-border px-6 py-4">
                    <Button
                      size="sm"
                      variant="outline"
                      className={tapClass}
                      disabled={rolloutMutation.isPending || query.isError}
                      onClick={() => setFullRolloutOpen(true)}
                    >
                      清空名单并恢复全量
                    </Button>
                  </div>
                ) : null}
              </Panel>

              <Panel
                title="待更新设备"
                hint={rolloutActive ? "仅列出灰度名单内低于最新版本的设备。" : "低于 0.3.0 的受控端无法自动升级，需要覆盖安装。"}
                actions={latest ? <MetaChip className="tnum">{outdated.length} 台</MetaChip> : null}
                flush
              >
                {!latest ? (
                  <EmptyBlock title="暂无 Python 安装包" description="上传后可查看当前范围内低于最新版本的设备。" />
                ) : !outdated.length ? (
                  <EmptyBlock title="暂无待更新设备" description={`当前范围内没有低于 v${latest} 的设备。`} />
                ) : (
                  <ul className="min-w-0 divide-y divide-border">
                    {outdated.map((device) => (
                      <li key={device.uid}>
                        <Link
                          to={`/device/${device.uid}/overview`}
                          className="tap-row grid min-w-0 grid-cols-[minmax(0,1fr)_auto] items-center gap-2 px-6 py-3 text-sm text-foreground no-underline hover:bg-muted"
                        >
                          <span className="flex min-w-0 flex-wrap items-center justify-between gap-2">
                            <span className="min-w-0 font-medium">{device.name || device.uid}</span>
                            <span className="tnum min-w-0 break-all font-mono text-xs text-muted-foreground">
                              v{device.version} → v{latest}
                            </span>
                          </span>
                          <ChevronRight className="size-4 text-faint" aria-hidden />
                        </Link>
                      </li>
                    ))}
                  </ul>
                )}
              </Panel>
            </div>
          </TabsContent>

          <TabsContent value="go" className="min-w-0">
            <div className="grid min-w-0 grid-cols-1 gap-4">
              <Panel
                title="Go 并存部署"
                hint={goLatest ? `最新 v${goLatest} · 不参与 Python 自动更新` : "暂无 Go 安装包"}
                bodyClassName="grid grid-cols-1 gap-4 pt-1"
              >
                <p className="text-sm leading-relaxed text-muted-foreground">
                  仅在所选设备上通过 exec 以 SYSTEM 身份安装 Go 伴生受控端，不改动现有 Python 受控端与安装程序。
                  服务 ObservatoryAgentGo，数据目录 ObservatoryGo，设备标识后缀 -G。
                </p>
                {!goLatest ? (
                  <Banner>请先上传 Go 安装包，上传后不会自动部署。</Banner>
                ) : goAgent?.install_command ? (
                  <div className="grid min-w-0 gap-2">
                    <div className="flex min-w-0 flex-wrap items-center justify-between gap-2">
                      <span className="text-sm font-medium">部署命令</span>
                      <Button
                        size="sm"
                        variant="ghost"
                        className={tapClass}
                        onClick={() => void copyCommand(goAgent.install_command)}
                      >
                        {copiedCommand ? <Check data-icon="inline-start" aria-hidden /> : <Copy data-icon="inline-start" aria-hidden />}
                        {copiedCommand ? "已复制" : "复制"}
                      </Button>
                    </div>
                    {copyError ? <Banner tone="error">{copyError}</Banner> : null}
                    <pre className="min-w-0 rounded-md bg-muted px-3 py-2 font-mono text-xs leading-relaxed break-all whitespace-pre-wrap">
                      {goAgent.install_command}
                    </pre>
                  </div>
                ) : <Banner tone="warn">未获取到部署命令，暂时无法下发。</Banner>}
              </Panel>

              <Panel title="灰度设备" hint="手动选择设备，与 Python 灰度名单相互独立。" flush>
                <div className="flex min-w-0 flex-wrap items-center justify-between gap-2 px-6 pb-4">
                  <span className="tnum text-sm text-muted-foreground">已选 {goDeploySelected.size} 台</span>
                  <Button
                    size="sm"
                    className={tapClass}
                    disabled={!goLatest || !goAgent?.install_command || goDeploySelected.size === 0 || dispatching || query.isError || devicesQuery.isError}
                    onClick={() => setGoDeployConfirmOpen(true)}
                  >
                    <Rocket data-icon="inline-start" aria-hidden />部署到所选设备
                  </Button>
                </div>
                {deployEntries.length ? (
                  <p role="status" className="tnum px-6 pb-4 text-xs text-muted-foreground">
                    本页任务 · 进行中 {inProgress} · 已完成 {completed} · 未成功或无回执 {deployEntries.length - inProgress - completed}
                  </p>
                ) : null}
                {deviceState ? <div className="px-6 pb-4">{deviceState}</div> : (
                  <ul className="min-w-0 divide-y divide-border">
                    {rolloutDevices.map((device) => {
                      const selected = goDeploySelected.has(device.uid);
                      const companion = device.go ?? null;
                      const goOnly = (device.agent_impl || "").toLowerCase() === "go";
                      const entry = goDeploy[device.uid];
                      const failed = entry?.status === "error" || entry?.status === "timeout" || entry?.status === "unconfirmed";
                      return (
                        <li key={device.uid} className="grid min-w-0 grid-cols-[minmax(0,1fr)_auto] items-start gap-4 px-6 py-4">
                          <div className="grid min-w-0 gap-1.5">
                            <div className="flex min-w-0 flex-wrap items-center gap-2">
                              <span className="min-w-0 text-sm font-medium">{device.name || device.uid}</span>
                              <span className="tnum min-w-0 break-all font-mono text-xs text-muted-foreground">
                                v{device.agent_version || "?"}
                              </span>
                            </div>
                            {device.name ? <p className="break-all font-mono text-xs text-muted-foreground">{device.uid}</p> : null}
                            <div className="flex min-w-0 flex-wrap items-center gap-2">
                              {companion ? (
                                <MetaChip tone={companion.state === "online" ? "ok" : undefined} className="tnum max-w-full whitespace-normal">
                                  Go v{companion.agent_version || "?"} · {GO_COMPANION_LABEL[companion.state] ?? companion.state}
                                </MetaChip>
                              ) : goOnly ? <MetaChip>Go</MetaChip> : <MetaChip>未部署</MetaChip>}
                              {entry ? (
                                <MetaChip tone={entry.status === "ok" ? "ok" : failed ? "danger" : undefined}>
                                  {DEPLOY_STATUS_LABEL[entry.status] ?? entry.status}
                                </MetaChip>
                              ) : null}
                            </div>
                            {entry?.detail ? (
                              <p className={cn("min-w-0 text-xs", failed ? "text-destructive" : "text-muted-foreground")}>
                                {entry.detail}
                              </p>
                            ) : null}
                          </div>
                          <Switch
                            className="after:-top-3.5 after:-bottom-3.5"
                            checked={selected}
                            onCheckedChange={(value) => toggleGoDeployDevice(device.uid, Boolean(value))}
                            aria-label={`选择 ${device.name || device.uid} 部署 Go 受控端`}
                          />
                        </li>
                      );
                    })}
                  </ul>
                )}
              </Panel>
            </div>
          </TabsContent>
        </Tabs>
      ) : null}

      <ConfirmDialog
        open={fullRolloutOpen}
        onOpenChange={(open) => { if (!rolloutMutation.isPending) setFullRolloutOpen(open); }}
        title="恢复全量自动更新？"
        description={`将清空灰度名单（${rolloutUids.length} 台）。所有符合条件的低版本设备都将收到 Python 自动更新，不再限于名单内设备。`}
        confirmLabel="清空名单并恢复全量"
        busy={rolloutMutation.isPending}
        onConfirm={() => rolloutMutation.mutate([])}
      />

      <ConfirmDialog
        open={goDeployConfirmOpen}
        onOpenChange={(open) => { if (!dispatching) setGoDeployConfirmOpen(open); }}
        title="部署 Go 受控端（并存灰度）"
        description={`将在 ${goDeploySelected.size} 台所选设备上以 SYSTEM 身份执行 Go 伴生受控端 v${goLatest} 安装脚本（服务 ObservatoryAgentGo，不改动现有 Python 受控端与安装程序）。仅对所选设备生效。确认开始部署？`}
        confirmLabel={dispatching ? "正在下发" : "开始部署"}
        busy={dispatching}
        onConfirm={deployGoToSelected}
      />

      <ConfirmDialog
        open={pendingDelete !== null}
        onOpenChange={(open) => {
          if (!open && !remove.isPending && !removeGo.isPending) setPendingDelete(null);
        }}
        title={pendingDelete?.go ? "删除 Go 受控端包" : "删除 Python 安装包"}
        description={
          pendingDelete
            ? `确定删除 ${pendingDelete.go ? "Go" : "Python"} 安装包 v${pendingDelete.pkg.version}？删除后无法再提供该版本下载。${deletingLatest ? "这是当前最新版本，删除后将改用剩余安装包中的最高版本；若无其他包，该通道将没有可用版本。" : ""}`
            : ""
        }
        confirmLabel="删除"
        busy={remove.isPending || removeGo.isPending}
        onConfirm={() => {
          if (!pendingDelete) return;
          setMessage("");
          setError("");
          const target = pendingDelete;
          if (target.go) {
            removeGo.mutate(target.pkg.version, { onSettled: () => setPendingDelete(null) });
          } else {
            remove.mutate(target.pkg.version, { onSettled: () => setPendingDelete(null) });
          }
        }}
      />
    </div>
  );
}

/**
 * 比较两个 `major.minor.patch` 版本号，返回 -1 / 0 / 1。
 *
 * 0.3.7 审计 O06：上传后的提示原先用"是否等于 latest"来判断，把更高版本
 * 也会被说成"低于当前最新版本"。服务端 `PackageService.latest` 取的是最高
 * semver（等价于 server 侧 `parse_version` 的元组比较），前端要给出正确提示就
 * 必须真的比大小。无法解析的版本号按 0.0.0 处理，不抛错（提示文案不值得崩页面）。
 */
function compareSemver(candidate: string, current: string): number {
  const parse = (value: string): [number, number, number] => {
    const matched = /^(\d+)\.(\d+)\.(\d+)$/.exec((value || "").trim());
    if (!matched) return [0, 0, 0];
    return [Number(matched[1]), Number(matched[2]), Number(matched[3])];
  };
  const left = parse(candidate);
  const right = parse(current);
  for (let index = 0; index < 3; index += 1) {
    if (left[index] !== right[index]) return left[index] > right[index] ? 1 : -1;
  }
  return 0;
}
