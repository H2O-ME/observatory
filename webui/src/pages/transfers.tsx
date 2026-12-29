import { useState } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "react-router-dom";
import { Download, RefreshCw, RotateCcw, Trash2 } from "lucide-react";

import { Banner, EmptyBlock, ErrorBlock, LoadingBlock } from "@/components/async-state";
import { ConfirmDialog } from "@/components/confirm-dialog";
import { PageHeader } from "@/components/page-header";
import { Panel } from "@/components/panel";
import { Badge } from "@/components/ui/badge";
import { Button, buttonVariants } from "@/components/ui/button";
import { Progress } from "@/components/ui/progress";
import { Select, SelectContent, SelectGroup, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Spinner } from "@/components/ui/spinner";
import { api, isApiError } from "@/lib/api";
import { serverTimeLeft } from "@/lib/clock";
import { formatBytes, formatDateTime } from "@/lib/format";
import type { FileTransfer } from "@/lib/types";
import { cn } from "@/lib/utils";

/**
 * Server-side staged file retrieval.
 *
 * A click on "下载" in the device's file browser does *not* stream bytes into
 * this tab: the server pulls the file from the agent into its own spool and
 * keeps it for 24 h. That is why this page — not the device page — is where
 * progress lives, and why closing the tab no longer cancels anything.
 */
const STATUS: Record<string, { label: string; variant: "default" | "secondary" | "success" | "neutral" | "destructive" }> = {
  pending: { label: "排队中", variant: "neutral" },
  running: { label: "取回中", variant: "default" },
  ready: { label: "可下载", variant: "success" },
  failed: { label: "失败", variant: "destructive" },
  cancelled: { label: "已取消", variant: "neutral" },
  expired: { label: "已过期", variant: "neutral" },
};

const ACTIVE = new Set(["pending", "running"]);
const tapClass = "min-h-11 lg:min-h-8";

type Feedback = { id: number; tone: "ok" | "error"; text: string };

function percent(item: FileTransfer): number {
  if (item.expected_bytes <= 0) return 0;
  return Math.min(100, Math.round((item.received_bytes / item.expected_bytes) * 100));
}

function remaining(item: FileTransfer): string {
  // 服务端时钟（C5）：浏览器墙上时钟可能差几分钟，不能拿来算保留时间。
  const left = serverTimeLeft(item.expires_at_ms);
  if (left === null) return "";
  if (left <= 0) return "已过期";
  const hours = Math.floor(left / 3_600_000);
  const minutes = Math.floor((left % 3_600_000) / 60_000);
  return hours > 0 ? `${hours} 小时 ${minutes} 分` : `${minutes} 分`;
}

export function TransfersPage() {
  const queryClient = useQueryClient();
  const [pendingDelete, setPendingDelete] = useState<FileTransfer | null>(null);
  const [feedback, setFeedback] = useState<Feedback | null>(null);
  const [statusFilter, setStatusFilter] = useState("");

  const query = useQuery({
    queryKey: ["file-transfers"],
    queryFn: api.listTransfers,
    // 1.5s only while something is moving; idle pages do not need to poll hard.
    refetchInterval: (current) => {
      const rows = current.state.data?.items ?? [];
      return rows.some((row) => ACTIVE.has(row.status)) ? 1500 : 15_000;
    },
  });

  const invalidate = () => {
    void queryClient.invalidateQueries({ queryKey: ["file-transfers"] });
  };

  const remove = useMutation({
    mutationFn: (item: FileTransfer) => api.deleteTransfer(item.id),
    onSuccess: (_, item) => {
      setFeedback({ id: item.id, tone: "ok", text: `已删除「${item.name}」的取回任务与服务器暂存文件` });
      invalidate();
    },
    onError: (failure, item) => {
      setFeedback({ id: item.id, tone: "error", text: `「${item.name}」${isApiError(failure) ? failure.message : "删除失败"}` });
    },
    onSettled: () => setPendingDelete(null),
  });

  const retry = useMutation({
    mutationFn: (item: FileTransfer) => api.resumeTransfer(item.id),
    onSuccess: (res, item) => {
      const offset = Number(res.resume_offset || 0);
      setFeedback({
        id: item.id,
        tone: "ok",
        text: offset > 0
          ? `「${item.name}」已从 ${formatBytes(offset)} 处继续取回`
          : `「${item.name}」已重新加入取回队列`,
      });
      invalidate();
    },
    onError: (failure, item) => {
      setFeedback({ id: item.id, tone: "error", text: `「${item.name}」${isApiError(failure) ? failure.message : "继续取回失败"}` });
    },
  });

  const items = query.data?.items ?? [];
  const counts = new Map<string, number>();
  for (const item of items) counts.set(item.status, (counts.get(item.status) ?? 0) + 1);
  const options = [
    { value: "", label: `全部状态 · ${items.length}` },
    ...Object.entries(STATUS).map(([value, status]) => ({
      value, label: `${status.label} · ${counts.get(value) ?? 0}`,
    })),
  ];
  const visible = statusFilter ? items.filter((item) => item.status === statusFilter) : items;
  // A successful retry can move the row out of the selected status immediately.
  const showAboveList = feedback && !visible.some((item) => item.id === feedback.id);
  const activeDelete = pendingDelete && ACTIVE.has(pendingDelete.status);

  return (
    <div className="grid w-full min-w-0 grid-cols-1 gap-4 [overflow-wrap:anywhere]">
      <PageHeader
        title="文件取回"
        inlineAction
        actions={
          <Button
            variant="outline"
            onClick={() => void query.refetch()}
            disabled={query.isFetching}
          >
            <RefreshCw data-icon="inline-start" className={cn(query.isFetching && "animate-spin")} aria-hidden />
            刷新
          </Button>
        }
      />

      {showAboveList && feedback ? <Banner tone={feedback.tone}>{feedback.text}</Banner> : null}
      {query.isError ? (
        <ErrorBlock
          message={`${query.data ? "刷新失败，以下为上次读取的任务。" : ""}${isApiError(query.error) ? query.error.message : "无法读取取回任务"}`}
          retryable
          onRetry={() => void query.refetch()}
        />
      ) : null}
      {query.isLoading ? (
        <LoadingBlock label="正在读取取回任务…" />
      ) : !items.length ? (
        !query.isError ? (
          <EmptyBlock
            title="暂无取回任务"
            description="在设备详情的「文件」页点「下载」，文件会先取回到服务器，再从这里下载。"
          />
        ) : null
      ) : (
        <Panel
          title="取回任务"
          hint="离开页面不影响取回，文件暂存 24 小时。"
          actions={
            <Select<string> items={options} value={statusFilter} onValueChange={(value) => setStatusFilter(value ?? "")}>
              <SelectTrigger className="tnum w-40" aria-label="按取回状态筛选">
                <SelectValue />
              </SelectTrigger>
              <SelectContent align="start" alignItemWithTrigger={false}>
                <SelectGroup>
                  {options.map((option) => (
                    <SelectItem key={option.value} value={option.value} className={cn("tnum", tapClass)}>
                      {option.label}
                    </SelectItem>
                  ))}
                </SelectGroup>
              </SelectContent>
            </Select>
          }
          flush
        >
          {!visible.length ? (
            <EmptyBlock
              title="当前状态下暂无任务"
              action={<Button variant="outline" onClick={() => setStatusFilter("")}>查看全部</Button>}
            />
          ) : (
            <ul className="min-w-0 divide-y divide-border border-t border-border">
              {visible.map((item) => {
                const status = STATUS[item.status] ?? { label: item.status, variant: "neutral" as const };
                const active = ACTIVE.has(item.status);
                const left = item.status === "ready" ? remaining(item) : "";
                const retrying = retry.isPending && retry.variables.id === item.id;
                const knownSize = item.expected_bytes > 0;
                const progress = percent(item);
                return (
                  <li key={item.id} className="grid min-w-0 grid-cols-1 gap-3 px-6 py-4">
                    <div className="grid min-w-0 grid-cols-1 gap-2 sm:grid-cols-[minmax(0,1fr)_auto] sm:items-center sm:gap-4">
                      <div className="grid min-w-0 gap-1.5">
                        <div className="flex min-w-0 flex-wrap items-center gap-2">
                          <Badge variant={status.variant}>{status.label}</Badge>
                          <span className="min-w-0 text-sm font-semibold break-all">{item.name}</span>
                        </div>
                        <div className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1 text-xs text-muted-foreground">
                          <Link
                            to={`/device/${encodeURIComponent(item.device_uid)}/files`}
                            className="tap-target inline-flex min-h-11 min-w-0 items-center text-foreground underline underline-offset-2 lg:min-h-6"
                            title="返回该设备的文件管理"
                          >
                            {item.device_name || item.device_uid}
                          </Link>
                          <span className="min-w-0 break-all font-mono">{item.path}</span>
                        </div>
                        <div className="tnum flex min-w-0 flex-wrap items-center gap-x-4 gap-y-1 text-xs text-muted-foreground">
                          <span className="font-medium text-foreground">
                            {active && knownSize ? `${progress}% · ` : ""}
                            {active && !knownSize ? "已接收 " : ""}{formatBytes(item.received_bytes)}
                            {knownSize && item.status !== "ready" ? ` / ${formatBytes(item.expected_bytes)}` : ""}
                          </span>
                          <span>发起于 {formatDateTime(item.created_at_ms)}</span>
                          {item.status === "ready" && item.expires_at_ms ? (
                            <span className="text-foreground">
                              保留至 {formatDateTime(item.expires_at_ms)}
                              {left ? `（${left === "已过期" ? left : `剩 ${left}`}）` : ""}
                            </span>
                          ) : null}
                        </div>
                        {active && knownSize ? <Progress value={progress} aria-label={`${item.name} 取回进度`} /> : null}
                        {item.error ? <p className="text-xs leading-relaxed text-destructive">{item.error}</p> : null}
                      </div>

                      <div className="flex min-w-0 flex-wrap items-center gap-2">
                        {item.status === "ready" ? (
                          <a
                            href={api.transferContentUrl(item.id)}
                            className={cn(buttonVariants({ size: "sm" }), "no-underline", tapClass)}
                            aria-label={`下载 ${item.name}`}
                          >
                            <Download data-icon="inline-start" aria-hidden />下载
                          </a>
                        ) : null}
                        {item.status === "failed" || item.status === "cancelled" ? (
                          <Button
                            size="sm"
                            variant="outline"
                            className={tapClass}
                            disabled={retry.isPending || remove.isPending}
                            aria-label={`继续取回 ${item.name}`}
                            onClick={() => {
                              setFeedback(null);
                              retry.mutate(item);
                            }}
                          >
                            {retrying ? <Spinner /> : <RotateCcw data-icon="inline-start" aria-hidden />}
                            {retrying ? "提交中…" : "继续取回"}
                          </Button>
                        ) : null}
                        <Button
                          size="sm"
                          variant="ghost"
                          className={tapClass}
                          disabled={retrying || remove.isPending}
                          aria-label={`${active ? "取消取回" : "删除任务"} ${item.name}`}
                          onClick={() => setPendingDelete(item)}
                        >
                          <Trash2 data-icon="inline-start" aria-hidden />{active ? "取消" : "删除"}
                        </Button>
                      </div>
                    </div>
                    {feedback?.id === item.id ? <Banner tone={feedback.tone}>{feedback.text}</Banner> : null}
                  </li>
                );
              })}
            </ul>
          )}
        </Panel>
      )}

      <ConfirmDialog
        open={pendingDelete !== null}
        onOpenChange={(open) => {
          if (!open && !remove.isPending) setPendingDelete(null);
        }}
        title={activeDelete ? "取消取回并删除？" : "删除暂存文件？"}
        description={
          pendingDelete
            ? `将删除「${pendingDelete.name}」的取回任务与服务器上的暂存副本，不可恢复。`
            : ""
        }
        confirmLabel={activeDelete ? "取消取回并删除" : "删除"}
        busy={remove.isPending}
        onConfirm={() => {
          if (!pendingDelete) return;
          setFeedback(null);
          remove.mutate(pendingDelete);
        }}
      />
    </div>
  );
}
