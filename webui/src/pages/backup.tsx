import { useEffect, useRef, useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "react-router-dom";
import { ArrowDownToLine, ChevronRight, Download, RefreshCw, Trash2 } from "lucide-react";

import { Banner, EmptyBlock, ErrorBlock, LoadingBlock, Pager } from "@/components/async-state";
import { ConfirmDialog } from "@/components/confirm-dialog";
import { MetaChip, PageHeader } from "@/components/page-header";
import { Panel } from "@/components/panel";
import { Button, buttonVariants } from "@/components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Select, SelectContent, SelectGroup, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Spinner } from "@/components/ui/spinner";
import { api, isApiError } from "@/lib/api";
import { formatBytes, formatDateTime } from "@/lib/format";
import type { BackupEntry } from "@/lib/types";
import { cn } from "@/lib/utils";

const PAGE = 25;
const tapClass = "min-h-11 lg:min-h-8";

/** Archive state → MetaChip tone. Only expresses state, never decoration. */
const STATUS_TONE: Record<string, "warn" | "ok" | "danger" | "default"> = {
  待上传: "warn",
  已上传: "ok",
  失败: "danger",
  已删除: "default",
};

function ArchiveSelect({
  label, options, value, onChange, disabled,
}: {
  label: string;
  options: { value: string; label: string }[];
  value: string;
  onChange: (value: string) => void;
  disabled?: boolean;
}) {
  return (
    <Select<string> items={options} value={value} onValueChange={(next) => onChange(next ?? "")} disabled={disabled}>
      <SelectTrigger className="min-h-11 w-full lg:min-h-9" aria-label={label}>
        <SelectValue className="min-w-0 truncate" />
      </SelectTrigger>
      <SelectContent align="start" alignItemWithTrigger={false} className="max-w-[calc(100vw-2rem)]">
        <SelectGroup>
          {options.map((option) => (
            <SelectItem key={option.value} value={option.value} className={cn(tapClass, "[&>span]:min-w-0")}>
              <span className="min-w-0 whitespace-normal [overflow-wrap:anywhere]">{option.label}</span>
            </SelectItem>
          ))}
        </SelectGroup>
      </SelectContent>
    </Select>
  );
}

/**
 * States come from the media archive state machine; the page never derives
 * "backed up" from anything local. Deleting an entry removes the remote copy
 * first — the server only flips the status to 已删除 after the remote delete is
 * confirmed, and surfaces the failure otherwise.
 */
export function BackupPage() {
  const queryClient = useQueryClient();
  const [status, setStatus] = useState("");
  const [deviceUid, setDeviceUid] = useState("");
  const [offset, setOffset] = useState(0);
  const [pendingDelete, setPendingDelete] = useState<BackupEntry | null>(null);
  const [detailId, setDetailId] = useState<number | null>(null);
  const [feedback, setFeedback] = useState<{ id: number; tone: "ok" | "error"; text: string } | null>(null);
  const resultsRef = useRef<HTMLDivElement>(null);
  const paging = useRef(false);

  const overview = useQuery({
    queryKey: ["backup-overview"],
    queryFn: api.backupOverview,
    refetchInterval: 20_000,
  });

  const entries = useQuery({
    queryKey: ["backup-entries", status, deviceUid, PAGE, offset],
    queryFn: () => api.listBackup({ status, deviceUid, limit: PAGE, offset }),
    refetchInterval: 15_000,
  });

  const devices = useQuery({ queryKey: ["devices"], queryFn: api.listDevices, staleTime: 60_000 });

  const detail = useQuery({
    queryKey: ["backup-detail", detailId ?? 0],
    queryFn: () => api.backupDetail(detailId!),
    enabled: detailId !== null,
  });

  const retrieve = useMutation({
    mutationFn: (entryId: number) => api.retrieveBackup(entryId),
    onSuccess: (result, id) => {
      setFeedback({ id, tone: "ok", text: `已取回归档 #${id}（帧 ${result.frame_id}），可下载本地副本` });
      void queryClient.invalidateQueries({ queryKey: ["backup-entries"] });
      void queryClient.invalidateQueries({ queryKey: ["backup-overview"] });
      void queryClient.invalidateQueries({ queryKey: ["backup-detail"] });
    },
    onError: (failure, id) => {
      setFeedback({ id, tone: "error", text: `归档 #${id}：${isApiError(failure) ? failure.message : "取回失败"}` });
    },
  });

  const remove = useMutation({
    mutationFn: (entryId: number) => api.deleteBackup(entryId),
    onSuccess: (result, id) => {
      setFeedback({ id, tone: "ok", text: `归档 #${id}：${result.message}` });
      void queryClient.invalidateQueries({ queryKey: ["backup-entries"] });
      void queryClient.invalidateQueries({ queryKey: ["backup-overview"] });
    },
    onError: (failure, id) => {
      setFeedback({ id, tone: "error", text: `归档 #${id}：${isApiError(failure) ? failure.message : "删除失败"}` });
    },
    onSettled: () => setPendingDelete(null),
  });

  const summary = overview.data?.summary;
  const data = entries.data;
  const configured = overview.data?.configured ?? false;
  const busy = overview.isFetching || entries.isFetching;
  const failures = overview.data?.recent_failures ?? [];
  const statuses = data?.statuses ?? overview.data?.statuses ?? [];
  const statusOptions = [
    { value: "", label: "全部状态" },
    ...statuses.map((value) => ({ value, label: value })),
  ];
  const deviceOptions = [
    { value: "", label: "全部设备" },
    ...(devices.data?.devices ?? []).map((device) => ({
      value: device.uid, label: device.name || device.uid,
    })),
  ];
  if (deviceUid && !deviceOptions.some((option) => option.value === deviceUid)) {
    deviceOptions.push({ value: deviceUid, label: deviceUid });
  }

  const hasServerFilter = Boolean(status || deviceUid);
  const changeScope = (nextStatus: string, nextDevice: string) => {
    paging.current = false;
    setStatus(nextStatus);
    setDeviceUid(nextDevice);
    setOffset(0);
  };
  const clearAll = () => changeScope("", "");
  const rows = data?.entries ?? [];
  const showReset = hasServerFilter && (rows.length > 0 || !data || offset > 0);
  const changePage = (next: number) => {
    paging.current = true;
    setOffset(next);
  };
  useEffect(() => {
    if (!paging.current || entries.isLoading) return;
    paging.current = false;
    resultsRef.current?.focus({ preventScroll: true });
    resultsRef.current?.scrollIntoView({ block: "start" });
  }, [offset, entries.isLoading]);

  const settingsLink = (
    <Link to="/settings" className={cn(buttonVariants({ variant: "outline", size: "sm" }), "no-underline", tapClass)}>
      去设置归档
    </Link>
  );
  const firstPage = (
    <Button size="sm" variant="outline" className={tapClass} onClick={() => changePage(0)}>返回第一页</Button>
  );

  return (
    <div className="grid w-full min-w-0 grid-cols-1 gap-4 [overflow-wrap:anywhere]">
      <PageHeader
        title="归档备份"
        inlineAction
        actions={
          <Button
            size="sm"
            variant="outline"
            onClick={() => {
              void overview.refetch();
              void entries.refetch();
            }}
            disabled={busy}
            className={tapClass}
          >
            <RefreshCw data-icon="inline-start" className={cn(busy && "animate-spin")} aria-hidden />
            刷新
          </Button>
        }
      />

      {overview.isError ? (
        <ErrorBlock
          message={`${overview.data ? "刷新失败，显示上次读取的概览。" : ""}${isApiError(overview.error) ? overview.error.message : "无法读取归档状态"}`}
          retryable
          onRetry={() => void overview.refetch()}
        />
      ) : null}

      {overview.data && !configured && !overview.isError ? (
        <EmptyBlock
          title="远端归档仓库尚未配置"
          description="请在设置中启用归档并填写仓库与分支。"
          action={settingsLink}
        />
      ) : null}

      {summary && configured ? (
        <div className="grid min-w-0 grid-cols-1 gap-2">
          <details className="tnum min-w-0 text-sm text-muted-foreground">
            <summary className="cursor-pointer py-2">
              {summary.worker_running ? "归档服务运行中" : "归档服务未运行"} · 待上传 {summary.statuses["待上传"] ?? summary.pending ?? 0} · 已上传 {summary.statuses["已上传"] ?? summary.uploaded ?? 0} · 失败 {summary.statuses["失败"] ?? summary.failed ?? 0}
            </summary>
            <p className="break-all">{overview.data?.repo} · {overview.data?.branch} · 已删除 {summary.statuses["已删除"] ?? summary.deleted ?? 0}</p>
            <p>队列 {summary.queue_size ?? 0} · 本次入队 {summary.enqueued ?? 0} · 已上传 {summary.uploaded ?? 0} · 失败 {summary.failed ?? 0}</p>
          </details>
          {summary.verify_failed > 0 ? <Banner tone="error">校验失败 {summary.verify_failed}</Banner> : null}
          {summary.last_error ? <Banner tone="error" title="最近错误">{summary.last_error}</Banner> : null}
        </div>
      ) : null}

      {failures.length > 0 ? (
        <Panel flush>
          <details className="min-w-0">
            <summary className="tnum cursor-pointer px-6 py-4 text-sm font-medium">
              最近未成功的归档（{failures.length}）
            </summary>
            <p className="px-6 pb-3 text-xs text-muted-foreground">服务端会自动重试；超过上限后需排查仓库权限或网络。</p>
            <ul className="min-w-0 divide-y divide-border border-t border-border">
              {failures.map((failure) => (
                <li key={failure.id} className="grid min-w-0 grid-cols-1 gap-2 px-6 py-3 sm:grid-cols-2 sm:gap-4">
                  <span className="min-w-0 break-all font-mono text-xs text-foreground">{failure.remote_path}</span>
                  <span className="tnum min-w-0 text-xs text-destructive">
                    {failure.status} · 尝试 {failure.attempts} 次
                    {failure.error ? ` · ${failure.error}` : ""}
                  </span>
                </li>
              ))}
            </ul>
          </details>
        </Panel>
      ) : null}

      <div ref={resultsRef} role="region" aria-label="归档记录" tabIndex={-1} className="grid min-w-0 scroll-mt-16 grid-cols-1 gap-4 lg:scroll-mt-4">
        <Panel
          flush
          title="归档记录"
          actions={data ? <span className="tnum text-sm text-muted-foreground">共 {data.total} 条</span> : null}
        >
          <div className="content-inset grid min-w-0 grid-cols-1 gap-3 pb-4">
            <div className="grid min-w-0 grid-cols-1 items-center gap-2 sm:grid-cols-[9rem_minmax(0,16rem)_auto]">
              <ArchiveSelect
                label="按归档状态筛选"
                options={statusOptions}
                value={status}
                onChange={(value) => changeScope(value, deviceUid)}
                disabled={!statuses.length && !status}
              />
              <ArchiveSelect
                label="按设备筛选归档"
                options={deviceOptions}
                value={deviceUid}
                onChange={(value) => changeScope(status, value)}
                disabled={!devices.data && !deviceUid}
              />
              {showReset ? (
                <Button size="sm" variant="ghost" className="justify-self-start" onClick={clearAll}>清除筛选</Button>
              ) : null}
            </div>
            {devices.isError ? (
              <ErrorBlock
                message={isApiError(devices.error) ? `设备筛选：${devices.error.message}` : "设备筛选列表加载失败"}
                retryable
                onRetry={() => void devices.refetch()}
              />
            ) : null}
            {entries.isError ? (
              <ErrorBlock
                message={`${data ? "刷新失败，以下为上次读取的记录。" : ""}${isApiError(entries.error) ? entries.error.message : "无法读取归档列表"}`}
                retryable
                onRetry={() => void entries.refetch()}
              />
            ) : null}
            {entries.isError && !data && offset > 0 ? firstPage : null}
            {feedback && !rows.some((entry) => entry.id === feedback.id) ? (
              <Banner tone={feedback.tone}>{feedback.text}</Banner>
            ) : null}
          </div>

          {entries.isLoading ? (
            <div className="px-6 pb-4"><LoadingBlock label="正在读取归档列表…" rows={5} /></div>
          ) : !data ? null : !rows.length ? (
            offset > 0 ? (
              <EmptyBlock title="当前页已无记录" description="归档数量可能已变动，请返回第一页。" action={firstPage} />
            ) : hasServerFilter ? (
              <EmptyBlock
                title="没有符合条件的归档"
                description="请调整归档状态或设备。"
                action={<Button size="sm" variant="outline" className={tapClass} onClick={clearAll}>清除全部筛选</Button>}
              />
            ) : configured ? (
              <EmptyBlock
                title="暂无归档记录"
                description="画面采集后会异步上传。如果刚开启归档，请稍候或检查队列状态。"
                action={settingsLink}
              />
            ) : null
          ) : (
            <ul className="min-w-0 divide-y divide-border border-t border-border">
              {rows.map((entry) => {
                const retrieving = retrieve.isPending && retrieve.variables === entry.id;
                const label = entry.device_name || entry.device_uid || `设备 ${entry.device_id}`;
                return (
                  <li key={entry.id} className="grid min-w-0 grid-cols-1 gap-2 px-6 py-4 sm:grid-cols-[minmax(0,1fr)_auto] sm:items-center sm:gap-4">
                    <button
                      type="button"
                      onClick={() => setDetailId(entry.id)}
                      className="tap-row grid min-w-0 grid-cols-[minmax(0,1fr)_auto] items-center gap-2 rounded-sm text-left hover:bg-muted"
                      title="查看归档详情"
                    >
                      <span className="grid min-w-0 gap-1.5">
                        <span className="flex min-w-0 flex-wrap items-center gap-2">
                          <MetaChip tone={STATUS_TONE[entry.status] ?? "default"}>{entry.status}</MetaChip>
                          <span className="min-w-0 text-sm font-medium">{label}</span>
                        </span>
                        <span className="tnum flex min-w-0 flex-wrap gap-x-3 gap-y-1 text-xs text-muted-foreground">
                          <span>{entry.day}</span>
                          <span>{formatBytes(entry.size_bytes)}</span>
                          <span>{entry.local_available ? "本地可用" : "无本地副本"}</span>
                          <span>尝试 {entry.attempts} 次</span>
                        </span>
                        <span className="tnum min-w-0 break-all font-mono text-xs text-faint">
                          #{entry.id}{entry.frame_id ? ` · 帧 ${entry.frame_id}` : ""}
                        </span>
                        {entry.error ? <span className="text-xs leading-relaxed text-destructive">{entry.error}</span> : null}
                      </span>
                      <ChevronRight className="size-4 text-faint" aria-hidden />
                    </button>
                    <div className="flex min-w-0 flex-wrap items-center gap-2">
                      {entry.local_available ? (
                        <a
                          href={api.backupFileUrl(entry.id)}
                          className={cn(buttonVariants({ variant: "outline", size: "sm" }), "no-underline", tapClass)}
                          title="下载本地副本"
                          aria-label={`下载归档 #${entry.id} 的本地副本`}
                        >
                          <Download data-icon="inline-start" aria-hidden />下载
                        </a>
                      ) : (
                        <Button
                          size="sm"
                          variant="outline"
                          className={tapClass}
                          title="从远端取回到本地"
                          aria-label={`取回归档 #${entry.id} 到本地`}
                          disabled={retrieve.isPending || !configured}
                          onClick={() => {
                            setFeedback(null);
                            retrieve.mutate(entry.id);
                          }}
                        >
                          {retrieving ? <Spinner /> : <ArrowDownToLine data-icon="inline-start" aria-hidden />}
                          {retrieving ? "取回中" : "取回"}
                        </Button>
                      )}
                      <Button
                        size="sm"
                        variant="ghost"
                        className={tapClass}
                        title="删除远端归档（先删远端，成功后才标记已删除）"
                        aria-label={`删除远端归档 #${entry.id}`}
                        disabled={remove.isPending || retrieving || entry.status === "已删除"}
                        onClick={() => setPendingDelete(entry)}
                      >
                        <Trash2 data-icon="inline-start" aria-hidden />删除
                      </Button>
                    </div>
                    {feedback?.id === entry.id ? (
                      <Banner tone={feedback.tone} className="sm:col-span-2">{feedback.text}</Banner>
                    ) : null}
                  </li>
                );
              })}
            </ul>
          )}
        </Panel>

        {data && data.total > PAGE && rows.length > 0 ? (
          <Pager total={data.total} limit={PAGE} offset={offset} onChange={changePage} busy={entries.isFetching} />
        ) : null}
      </div>

      <Dialog
        open={detailId !== null}
        onOpenChange={(open) => {
          if (!open) setDetailId(null);
        }}
      >
        <DialogContent size="lg" className="[overflow-wrap:anywhere]">
          <DialogHeader>
            <DialogTitle>归档详情 #{detailId ?? ""}</DialogTitle>
            <DialogDescription>远端路径、校验值与本地副本状态</DialogDescription>
          </DialogHeader>
          {detail.isLoading ? (
            <LoadingBlock label="正在读取归档详情…" />
          ) : detail.isError ? (
            <ErrorBlock
              message={isApiError(detail.error) ? detail.error.message : "无法读取归档详情"}
              retryable
              onRetry={() => void detail.refetch()}
            />
          ) : detail.data ? (
            <div className="grid min-w-0 grid-cols-1 gap-4">
              {detail.data.entry.local_available && detail.data.entry.frame ? (
                <div className="ratio-16-10 w-full overflow-hidden rounded-xl border border-border bg-muted">
                  <img
                    src={api.frameUrl(detail.data.entry.device_uid, detail.data.entry.frame.id, "full")}
                    alt="归档画面"
                    className="absolute-fill h-full w-full object-contain"
                  />
                </div>
              ) : null}

              <dl className="tnum grid min-w-0 grid-cols-[auto_minmax(0,1fr)] gap-x-3 gap-y-2 text-sm">
                <dt className="text-muted-foreground">设备</dt>
                <dd>{detail.data.entry.device_name || detail.data.entry.device_uid || detail.data.entry.device_id}</dd>
                <dt className="text-muted-foreground">日期</dt>
                <dd>{detail.data.entry.day}</dd>
                <dt className="text-muted-foreground">状态</dt>
                <dd>{detail.data.entry.status} · 尝试 {detail.data.entry.attempts} 次</dd>
                <dt className="text-muted-foreground">本地副本</dt>
                <dd>{detail.data.entry.local_available ? "可用" : "不可用"}</dd>
                <dt className="text-muted-foreground">大小</dt>
                <dd>{formatBytes(detail.data.entry.size_bytes)}</dd>
                <dt className="text-muted-foreground">创建</dt>
                <dd>{formatDateTime(detail.data.entry.created_at_ms)}</dd>
                <dt className="text-muted-foreground">上传</dt>
                <dd>{formatDateTime(detail.data.entry.uploaded_at_ms ?? 0)}</dd>
                <dt className="text-muted-foreground">远端路径</dt>
                <dd className="break-all font-mono text-xs leading-relaxed select-all">{detail.data.entry.remote_path}</dd>
                <dt className="text-muted-foreground">SHA-256</dt>
                <dd className="break-all font-mono text-xs leading-relaxed select-all">{detail.data.entry.sha256 || "—"}</dd>
              </dl>
              {detail.data.entry.error ? <Banner tone="error">{detail.data.entry.error}</Banner> : null}
            </div>
          ) : null}
        </DialogContent>
      </Dialog>

      <ConfirmDialog
        open={pendingDelete !== null}
        onOpenChange={(open) => {
          if (!open && !remove.isPending) setPendingDelete(null);
        }}
        title="删除远端归档"
        description={
          pendingDelete
            ? `将从远端仓库删除归档 #${pendingDelete.id}：${pendingDelete.remote_path}。本地画面不受影响；远端删除成功前状态不会变成“已删除”。`
            : ""
        }
        confirmLabel="删除远端副本"
        busy={remove.isPending}
        onConfirm={() => {
          if (!pendingDelete) return;
          setFeedback(null);
          remove.mutate(pendingDelete.id);
        }}
      />
    </div>
  );
}
