import { useEffect, useRef, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "react-router-dom";
import { Check, ChevronRight, Copy, Download, PackagePlus, RefreshCw, Rocket, Trash2, Upload, X } from "lucide-react";

import { Banner, EmptyBlock, ErrorBlock, LoadingBlock } from "@/components/async-state";
import { ConfirmDialog } from "@/components/confirm-dialog";
import { MetaChip, PageHeader } from "@/components/page-header";
import { Panel } from "@/components/panel";
import { Button, buttonVariants } from "@/components/ui/button";
import { Spinner } from "@/components/ui/spinner";
import { Progress } from "@/components/ui/progress";
import { Switch } from "@/components/ui/switch";
import { useViewport } from "@/hooks/use-viewport";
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

/**
 * Agent packages.
 *
 * "Latest" is the highest semver among uploaded packages (`PackageService.latest`
 * sorts by version), not "the last file uploaded": uploading 0.2.9 while 0.3.0
 * exists does not downgrade the offer. The hero states that rule instead of
 * inventing a "set as latest" button the server does not have.
 */
export function UpdatesPage() {
  const viewport = useViewport();
  const watch = viewport === "watch";
  const touch = viewport !== "desktop";
  const queryClient = useQueryClient();
  const inputRef = useRef<HTMLInputElement | null>(null);
  const abortRef = useRef<AbortController | null>(null);

  const [progress, setProgress] = useState<{ loaded: number; total: number; name: string } | null>(null);
  const [message, setMessage] = useState("");
  const [error, setError] = useState("");
  const [copiedCommand, setCopiedCommand] = useState(false);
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
    try {
      await navigator.clipboard.writeText(value);
      setCopiedCommand(true);
      window.setTimeout(() => setCopiedCommand(false), 1500);
    } catch {
      setError("复制失败，请手动选择文本");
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
      setMessage(`已上传 v${pkg.version} · sha256 ${pkg.sha256.slice(0, 16)}…${hint}`);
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
  const outdatedCount = outdated.length;
  const rolloutUids = data?.rollout_uids ?? [];
  const rolloutActive = data?.rollout_active ?? rolloutUids.length > 0;
  const rolloutSet = new Set(rolloutUids.map((uid) => uid.toUpperCase()));
  const rolloutDevices = (devicesQuery.data?.devices ?? []).filter(
    (device) => device.presence.state !== "uninstalled",
  );
  const rolloutMutation = useMutation({
    mutationFn: (uids: string[]) => api.patchSettings({ update_rollout_uids: uids.join(",") }),
    onSuccess: () => {
      setMessage("灰度名单已保存");
      setError("");
      void queryClient.invalidateQueries({ queryKey: ["updates"] });
      void queryClient.invalidateQueries({ queryKey: ["devices"] });
    },
    onError: (failure) => setError(isApiError(failure) ? failure.message : "保存灰度名单失败"),
  });
  const toggleRollout = (uid: string, checked: boolean) => {
    const next = new Set(rolloutSet);
    if (checked) next.add(uid.toUpperCase());
    else next.delete(uid.toUpperCase());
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
    setGoDeployConfirmOpen(false);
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
    })();
  };
  const busy = query.isFetching;
  const uploading = progress !== null;
  const uploadPercent = progress && progress.total > 0 ? Math.round((progress.loaded / progress.total) * 100) : 0;
  const tapClass = touch ? "min-h-11 min-w-11" : undefined;

  return (
    <div className={cn("w-full max-w-full min-w-0 space-y-5", watch && "space-y-3")}>
      <PageHeader
        title="版本与更新"
        description={data ? `服务端 v${data.server_version} · 每 30 秒刷新` : "正在读取更新状态…"}
        actions={
          <Button
            size="sm"
            variant="outline"
            className={cn("w-full sm:w-auto", touch && "min-h-11")}
            onClick={() => void query.refetch()}
            disabled={busy}
          >
            <RefreshCw className={cn("size-3.5", busy && "animate-spin")} aria-hidden />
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

      {message ? <Banner tone="ok">{message}</Banner> : null}
      {error ? <Banner tone="error">{error}</Banner> : null}

      {query.isError ? (
        <ErrorBlock
          message={isApiError(query.error) ? query.error.message : "无法读取更新状态"}
          retryable
          onRetry={() => void query.refetch()}
        />
      ) : null}

      {/* The upload target lives in one panel, without a second card. */}
      <div
        onDragOver={(event) => event.preventDefault()}
        onDrop={(event) => {
          event.preventDefault();
          if (uploading) return;
          const file = event.dataTransfer.files?.[0];
          if (file) void upload(file);
        }}
      >
        <Panel title="版本分发" hint="拖入 .zip 安装包，或使用右侧按钮选择文件。">
          <div className="grid min-w-0 grid-cols-1 gap-4 sm:grid-cols-[minmax(0,1fr)_auto] sm:items-end">
            <div className="min-w-0">
              <p className="text-xs font-medium tracking-[0.08em] text-muted-foreground uppercase">
                当前最新版本
              </p>
              <p className="tnum mt-1.5 break-all text-3xl leading-none font-bold tracking-[-0.03em] text-foreground">
                {latest ? `v${latest}` : "—"}
              </p>
              <p className="mt-2 max-w-md text-xs leading-relaxed text-muted-foreground">
                “最新”取已上传安装包里
                <b className="mx-0.5 font-medium text-foreground">语义版本最高</b>
                的一个；上传旧版本不会降低推送目标。
              </p>
            </div>

            <div className="flex min-w-0 flex-wrap items-center sm:pb-0.5">
              <Button
                className="w-full sm:w-auto"
                disabled={uploading}
                onClick={() => inputRef.current?.click()}
                title="选择 .zip 安装包"
              >
                {uploading ? <Spinner className="size-4" /> : <Upload className="size-4" aria-hidden />}
                选择安装包
              </Button>
              {uploading ? (
                <Button
                  size="sm"
                  variant="ghost"
                  className={cn("mt-2 w-full sm:ml-2 sm:mt-0 sm:w-auto", touch && "min-h-11")}
                  onClick={() => abortRef.current?.abort()}
                >
                  <X className="size-4" aria-hidden />
                  取消
                </Button>
              ) : null}
            </div>
          </div>

          {progress ? (
            <div className="mt-3 min-w-0 border-t border-border pt-3">
              <div className="flex min-w-0 flex-wrap items-center justify-between gap-2">
                <span className="min-w-0 truncate font-mono text-xs text-muted-foreground">
                  {progress.name} · {formatBytes(progress.loaded)} / {formatBytes(progress.total)}
                </span>
                <span className="tnum shrink-0 text-xs font-medium text-foreground">{uploadPercent}%</span>
              </div>
              <Progress className="mt-2" value={uploadPercent} />
            </div>
          ) : null}
        </Panel>
      </div>

      <Panel
        title="灰度发布"
        hint="名单非空时，新版本只会自动推送给名单内的设备；验证通过后清空名单再全量。"
        actions={
          rolloutActive ? (
            <MetaChip tone="warn" className="shrink-0">
              灰度中 · {rolloutUids.length} 台
            </MetaChip>
          ) : (
            <MetaChip tone="ok" className="shrink-0">
              全量
            </MetaChip>
          )
        }
        flush
      >
        {devicesQuery.isLoading ? (
          <div className="px-6 py-4">
            <LoadingBlock label="正在读取设备列表…" rows={3} />
          </div>
        ) : rolloutDevices.length === 0 ? (
          <p className="px-6 py-4 text-xs text-muted-foreground">设备墙暂无可用设备。</p>
        ) : (
          <ul className="min-w-0 divide-y divide-border">
            {rolloutDevices.map((device) => {
              const checked = rolloutSet.has(device.uid.toUpperCase());
              const label = device.name || device.uid;
              return (
                <li
                  key={device.uid}
                  className="grid min-w-0 grid-cols-[minmax(0,1fr)_auto] items-center gap-3 px-6 py-3"
                >
                  <div className="min-w-0">
                    <p className="min-w-0 truncate text-sm font-medium text-foreground">{label}</p>
                    <p className="min-w-0 truncate font-mono text-xs text-faint">
                      {device.uid} · v{device.agent_version || "?"}
                    </p>
                  </div>
                  <Switch
                    checked={checked}
                    disabled={rolloutMutation.isPending}
                    onCheckedChange={(value) => toggleRollout(device.uid, Boolean(value))}
                    aria-label={`将 ${label} 加入灰度名单`}
                  />
                </li>
              );
            })}
          </ul>
        )}
        {rolloutActive ? (
          <div className="border-t border-border px-6 py-3">
            <Button
              size="sm"
              variant="outline"
              disabled={rolloutMutation.isPending}
              onClick={() => rolloutMutation.mutate([])}
            >
              清空灰度名单（全量推送）
            </Button>
          </div>
        ) : null}
      </Panel>

      <Panel
        title="安装包"
        hint={
          rolloutActive
            ? "当前为灰度发布：只有名单内设备会自动收到最新版本"
            : "最新版本会自动推送给低于它的受控端"
        }
        flush
        actions={<span className="tnum text-xs text-faint">{packages.length} 个</span>}
      >
        {query.isLoading ? (
          <div className="px-6 py-4">
            <LoadingBlock label="正在读取更新状态…" rows={4} />
          </div>
        ) : packages.length === 0 ? (
          <div className="px-6 py-4">
            <EmptyBlock
              title="还没有上传安装包"
              description="上传 observatory-agent-<版本>.zip 后，版本更高的受控端会自动收到升级指令。"
              action={
                <Button size="sm" onClick={() => inputRef.current?.click()}>
                  <PackagePlus className="size-3.5" aria-hidden />
                  上传第一个安装包
                </Button>
              }
            />
          </div>
        ) : (
          <ul className="min-w-0 divide-y divide-border">
            {packages.map((pkg) => {
              const isLatest = pkg.version === latest;
              return (
                <li
                  key={pkg.version}
                  className="grid min-w-0 grid-cols-1 gap-2.5 px-6 py-3 sm:grid-cols-[minmax(0,1fr)_auto] sm:items-center sm:gap-3"
                >
                  <div className="grid min-w-0 gap-1.5">
                    <div className="flex min-w-0 flex-wrap items-center">
                      <span className="tnum mr-2 text-sm font-semibold text-foreground">v{pkg.version}</span>
                      {isLatest ? (
                        <MetaChip tone="ok" className="shrink-0">
                          当前最新
                        </MetaChip>
                      ) : (
                        <MetaChip className="shrink-0">历史版本</MetaChip>
                      )}
                    </div>
                    {pkg.notes ? (
                      <p className="min-w-0 break-words text-xs leading-relaxed text-muted-foreground">{pkg.notes}</p>
                    ) : null}
                    <p
                      className="min-w-0 truncate font-mono text-xs text-faint"
                      title={`${pkg.filename}\n大小 ${formatBytes(pkg.size_bytes)}\nsha256 ${pkg.sha256}`}
                    >
                      {pkg.filename} · {formatBytes(pkg.size_bytes)} · sha256 {pkg.sha256.slice(0, 16)}…
                    </p>
                    <p className="min-w-0 truncate text-xs text-faint">
                      上传于 {formatDateTime(pkg.created_at_ms)}
                    </p>
                  </div>

                  <div className="flex min-w-0 flex-wrap items-center justify-start sm:justify-end">
                    <a
                      href={pkg.download_url}
                      className={cn(buttonVariants({ variant: "ghost", size: "sm" }), "no-underline", tapClass)}
                      title="下载该版本安装包"
                      aria-label={`下载 v${pkg.version} 安装包`}
                    >
                      <Download className="size-4" aria-hidden />
                      <span className="ml-1.5 hidden sm:inline">下载</span>
                    </a>
                    <Button
                      size="sm"
                      variant="ghost"
                      className={cn("hover:text-destructive", tapClass)}
                      disabled={remove.isPending}
                      onClick={() => setPendingDelete({ pkg, go: false })}
                      title={isLatest ? "删除当前最新版本会回退到次高版本" : "删除该安装包"}
                      aria-label={`删除 v${pkg.version} 安装包`}
                    >
                      <Trash2 className="size-4" aria-hidden />
                      <span className="ml-1.5 hidden sm:inline">删除</span>
                    </Button>
                  </div>
                </li>
              );
            })}
          </ul>
        )}
      </Panel>

      <Panel
        title="Go 受控端（并存灰度）"
        hint="独立版本线：上传 observatory-goagent-<版本>.zip 后不会自动推送；只通过设备 exec 命令通道对选中的灰度设备手动部署。"
        flush
        actions={
          goLatest ? (
            <MetaChip tone="ok" className="shrink-0">
              最新 v{goLatest}
            </MetaChip>
          ) : (
            <MetaChip className="shrink-0">
              未上传
            </MetaChip>
          )
        }
      >
        <div className="min-w-0 space-y-3 px-6 py-4">
          <p className="text-xs leading-relaxed text-muted-foreground">
            灰度部署：在下方勾选设备后一键下发 exec 命令（SYSTEM 身份）。脚本只安装 Go 伴生受控端（服务
            ObservatoryAgentGo / 数据目录 ObservatoryGo / 设备标识 -G），不改动现有 Python
            受控端与安装程序，也不会一次性推送到所有设备。也可以复制命令到设备「命令」页手工执行。
          </p>
          {goAgent?.install_command ? (
            <div className="min-w-0 space-y-2">
              <div className="flex min-w-0 items-center justify-between gap-2">
                <span className="text-xs font-medium tracking-[0.08em] text-muted-foreground uppercase">部署命令</span>
                <Button
                  size="sm"
                  variant="ghost"
                  className={tapClass}
                  disabled={!goLatest}
                  onClick={() => void copyCommand(goAgent.install_command)}
                  title={goLatest ? "复制部署命令" : "先上传 Go 受控端包"}
                >
                  {copiedCommand ? <Check className="size-4" aria-hidden /> : <Copy className="size-4" aria-hidden />}
                  {copiedCommand ? "已复制" : "复制"}
                </Button>
              </div>
              <pre className="min-w-0 overflow-x-auto rounded-md border border-border bg-muted px-3 py-2 font-mono text-xs leading-relaxed break-all whitespace-pre-wrap text-foreground">
                {goLatest ? goAgent.install_command : "（先上传 Go 受控端包，脚本接口才有内容）"}
              </pre>
            </div>
          ) : null}
        </div>

        <div className="min-w-0 space-y-3 border-t border-border px-6 py-4">
          <div className="flex min-w-0 flex-wrap items-center justify-between gap-2">
            <span className="text-xs font-medium tracking-[0.08em] text-muted-foreground uppercase">
              灰度设备（手动下发 exec）
            </span>
            <Button
              size="sm"
              disabled={!goLatest || !goAgent?.install_command || goDeploySelected.size === 0}
              onClick={() => setGoDeployConfirmOpen(true)}
              title={
                !goLatest
                  ? "先上传 Go 受控端包"
                  : goDeploySelected.size === 0
                    ? "先勾选要部署的设备"
                    : "向所选设备下发 exec 部署命令"
              }
            >
              <Rocket className="size-4" aria-hidden />
              部署 Go 到所选设备（{goDeploySelected.size}）
            </Button>
          </div>
          {devicesQuery.isLoading ? (
            <LoadingBlock label="正在读取设备列表…" rows={2} />
          ) : rolloutDevices.length === 0 ? (
            <p className="text-xs text-muted-foreground">设备墙暂无可用设备。</p>
          ) : (
            <ul className="min-w-0 divide-y divide-border rounded-md border border-border">
              {rolloutDevices.map((device) => {
                const selected = goDeploySelected.has(device.uid);
                const companion = device.go ?? null;
                const goOnly = (device.agent_impl || "").toLowerCase() === "go";
                const entry = goDeploy[device.uid];
                const failed =
                  entry?.status === "error" || entry?.status === "timeout" || entry?.status === "unconfirmed";
                return (
                  <li
                    key={device.uid}
                    className="grid min-w-0 grid-cols-[auto_minmax(0,1fr)] items-start gap-3 px-3 py-2.5"
                  >
                    <Switch
                      checked={selected}
                      onCheckedChange={(value) => toggleGoDeployDevice(device.uid, Boolean(value))}
                      aria-label={`选择 ${device.name || device.uid} 部署 Go 受控端`}
                    />
                    <div className="min-w-0">
                      <div className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1">
                        <span className="min-w-0 truncate text-sm font-medium text-foreground">
                          {device.name || device.uid}
                        </span>
                        <span className="tnum shrink-0 font-mono text-xs text-faint">
                          v{device.agent_version || "?"}
                        </span>
                        {companion ? (
                          <MetaChip tone={companion.state === "online" ? "ok" : undefined} className="shrink-0">
                            go v{companion.agent_version || "?"} · {GO_COMPANION_LABEL[companion.state] ?? companion.state}
                          </MetaChip>
                        ) : goOnly ? (
                          <MetaChip tone="ok" className="shrink-0">
                            go
                          </MetaChip>
                        ) : (
                          <MetaChip className="shrink-0">未部署</MetaChip>
                        )}
                        {entry ? (
                          <MetaChip
                            tone={entry.status === "ok" ? "ok" : failed ? "warn" : undefined}
                            className="shrink-0"
                          >
                            {DEPLOY_STATUS_LABEL[entry.status] ?? entry.status}
                          </MetaChip>
                        ) : null}
                      </div>
                      <p className="mt-0.5 min-w-0 truncate font-mono text-xs text-faint">{device.uid}</p>
                      {entry?.detail ? (
                        <p
                          className={cn(
                            "mt-1 min-w-0 break-words text-xs",
                            failed ? "text-destructive" : "text-muted-foreground",
                          )}
                        >
                          {entry.detail}
                        </p>
                      ) : null}
                    </div>
                  </li>
                );
              })}
            </ul>
          )}
        </div>
        {goPackages.length > 0 ? (
          <ul className="min-w-0 divide-y divide-border border-t border-border">
            {goPackages.map((pkg) => {
              const isLatest = pkg.version === goLatest;
              return (
                <li
                  key={pkg.version}
                  className="grid min-w-0 grid-cols-1 gap-2.5 px-6 py-3 sm:grid-cols-[minmax(0,1fr)_auto] sm:items-center sm:gap-3"
                >
                  <div className="grid min-w-0 gap-1.5">
                    <div className="flex min-w-0 flex-wrap items-center">
                      <span className="tnum mr-2 text-sm font-semibold text-foreground">v{pkg.version}</span>
                      {isLatest ? (
                        <MetaChip tone="ok" className="shrink-0">
                          当前最新
                        </MetaChip>
                      ) : (
                        <MetaChip className="shrink-0">历史版本</MetaChip>
                      )}
                    </div>
                    {pkg.notes ? (
                      <p className="min-w-0 break-words text-xs leading-relaxed text-muted-foreground">{pkg.notes}</p>
                    ) : null}
                    <p
                      className="min-w-0 truncate font-mono text-xs text-faint"
                      title={`${pkg.filename}\n大小 ${formatBytes(pkg.size_bytes)}\nsha256 ${pkg.sha256}`}
                    >
                      {pkg.filename} · {formatBytes(pkg.size_bytes)} · sha256 {pkg.sha256.slice(0, 16)}…
                    </p>
                    <p className="min-w-0 truncate text-xs text-faint">
                      上传于 {formatDateTime(pkg.created_at_ms)}
                    </p>
                  </div>
                  <div className="flex min-w-0 flex-wrap items-center justify-start sm:justify-end">
                    <a
                      href={pkg.download_url}
                      className={cn(buttonVariants({ variant: "ghost", size: "sm" }), "no-underline", tapClass)}
                      title="下载该版本 Go 受控端包"
                      aria-label={`下载 Go 受控端包 v${pkg.version}`}
                    >
                      <Download className="size-4" aria-hidden />
                      <span className="ml-1.5 hidden sm:inline">下载</span>
                    </a>
                    <Button
                      size="sm"
                      variant="ghost"
                      className={cn("hover:text-destructive", tapClass)}
                      disabled={removeGo.isPending}
                      onClick={() => setPendingDelete({ pkg, go: true })}
                      title={isLatest ? "删除当前最新 Go 包会回退到次高版本" : "删除该 Go 包"}
                      aria-label={`删除 Go 受控端包 v${pkg.version}`}
                    >
                      <Trash2 className="size-4" aria-hidden />
                      <span className="ml-1.5 hidden sm:inline">删除</span>
                    </Button>
                  </div>
                </li>
              );
            })}
          </ul>
        ) : (
          <p className="border-t border-border px-6 py-3 text-xs text-muted-foreground">
            还没有 Go 受控端包。用上方「选择安装包」上传 observatory-goagent-&lt;版本&gt;.zip（按文件名自动识别为 Go
            包，不会进入 Python 更新通道）。
          </p>
        )}
      </Panel>

      {data && latest ? (
        <Panel
          title={`仍低于最新版本的设备（${outdatedCount}）`}
          hint={
            rolloutActive
              ? "灰度发布中：这里只列出灰度名单内低于最新版本的受控端。"
              : "低于 0.3.0 的受控端不在自动升级路径上，需要重新运行安装脚本覆盖安装。"
          }
          flush
        >
          {outdatedCount === 0 ? (
            <p className="px-6 py-4 text-xs text-muted-foreground">
              {rolloutActive
                ? `灰度名单内的受控端都不低于当前最新版本 v${latest}。`
                : `所有受控端的版本都不低于当前最新版本 v${latest}。`}
            </p>
          ) : (
            <ul className="min-w-0 divide-y divide-border">
              {outdated.map((device) => (
                <li
                  key={device.uid}
                  className="grid min-w-0 grid-cols-[minmax(0,1fr)_auto] items-center gap-2 px-6 py-3"
                >
                  <Link
                    to={`/device/${device.uid}/overview`}
                    className="tap-row flex min-w-0 items-center text-sm font-medium text-foreground no-underline hover:underline"
                  >
                    <span className="min-w-0 truncate">{device.name || device.uid}</span>
                    <ChevronRight className="ml-1 size-3.5 shrink-0 text-faint" aria-hidden />
                  </Link>
                  <span className="tnum shrink-0 font-mono text-xs text-faint">
                    v{device.version} → v{latest}
                  </span>
                </li>
              ))}
            </ul>
          )}
        </Panel>
      ) : null}

      <ConfirmDialog
        open={goDeployConfirmOpen}
        onOpenChange={setGoDeployConfirmOpen}
        title="部署 Go 受控端（并存灰度）"
        description={`将在 ${goDeploySelected.size} 台所选设备上以 SYSTEM 身份执行 Go 伴生受控端安装脚本（服务 ObservatoryAgentGo，不改动现有 Python 受控端与安装程序）。仅对所选设备生效。确认开始部署？`}
        confirmLabel="开始部署"
        onConfirm={deployGoToSelected}
      />

      <ConfirmDialog
        open={pendingDelete !== null}
        onOpenChange={(open) => {
          if (!open) setPendingDelete(null);
        }}
        title={pendingDelete?.go ? "删除 Go 受控端包" : "删除安装包"}
        description={
          pendingDelete
            ? `确定删除 ${pendingDelete.go ? "Go 受控端包" : "安装包"} v${pendingDelete.pkg.version} 的文件？删除后无法再向设备提供该版本下载。`
            : ""
        }
        confirmLabel="删除"
        busy={remove.isPending || removeGo.isPending}
        onConfirm={() => {
          if (!pendingDelete) return;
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
 * 0.3.7 审计 O06：上传后的提示原先用"是否等于 latest"来判断，于是上传更高版本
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