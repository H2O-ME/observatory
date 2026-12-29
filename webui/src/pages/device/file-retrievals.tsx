import { useState } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { Link } from "react-router-dom";
import { Download } from "lucide-react";

import { Banner, EmptyBlock, ErrorBlock } from "@/components/async-state";
import { ConfirmDialog } from "@/components/confirm-dialog";
import { Badge } from "@/components/ui/badge";
import { Button, buttonVariants } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Progress } from "@/components/ui/progress";
import { api, isApiError } from "@/lib/api";
import { formatBytes, formatDateTime } from "@/lib/format";
import type { FileTransfer } from "@/lib/types";

const STATUS: Record<string, { label: string; variant: "default" | "neutral" | "success" | "destructive" }> = {
  pending: { label: "排队中", variant: "neutral" },
  running: { label: "取回中", variant: "default" },
  ready: { label: "可下载", variant: "success" },
  failed: { label: "失败", variant: "destructive" },
  cancelled: { label: "已取消", variant: "neutral" },
  expired: { label: "已过期", variant: "neutral" },
};

function failureText(error: unknown, fallback: string) {
  return isApiError(error) ? error.message : error instanceof Error ? error.message : fallback;
}

/** On-demand dialog for background server-side retrievals of one device. */
export function FileRetrievals({
  open,
  onOpenChange,
  items,
  loading,
  error,
  onRetry,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  items: FileTransfer[];
  loading: boolean;
  error: string;
  onRetry: () => void;
}) {
  const queryClient = useQueryClient();
  const [pendingCancel, setPendingCancel] = useState<FileTransfer | null>(null);
  const [feedback, setFeedback] = useState<{ tone: "ok" | "error"; text: string } | null>(null);

  const invalidate = () => void queryClient.invalidateQueries({ queryKey: ["file-transfers"] });
  const cancel = useMutation({
    mutationFn: (id: number) => api.deleteTransfer(id),
    onSuccess: () => {
      setFeedback({ tone: "ok", text: "已取消并清理服务端暂存" });
      invalidate();
    },
    onError: (err) => setFeedback({ tone: "error", text: failureText(err, "取消取回失败") }),
    onSettled: () => setPendingCancel(null),
  });
  const resume = useMutation({
    mutationFn: (id: number) => api.resumeTransfer(id),
    onSuccess: (res) => {
      const offset = Number(res.resume_offset || 0);
      setFeedback({
        tone: "ok",
        text: offset > 0 ? `已从断点继续取回（已取 ${formatBytes(offset)}）` : "已重新加入取回队列",
      });
      invalidate();
    },
    onError: (err) => setFeedback({ tone: "error", text: failureText(err, "继续取回失败") }),
  });

  const busy = cancel.isPending || resume.isPending;

  return (
    <>
      <Dialog
        open={open}
        onOpenChange={(next) => {
          if (!next) setFeedback(null);
          onOpenChange(next);
        }}
      >
        <DialogContent size="md" className="min-w-0">
          <DialogHeader>
            <DialogTitle>取回任务</DialogTitle>
            <DialogDescription>服务端后台从设备取回，关闭窗口或离开本页不会中断。</DialogDescription>
          </DialogHeader>

          {error ? <ErrorBlock message={error} retryable onRetry={onRetry} /> : null}
          {feedback ? <Banner tone={feedback.tone}>{feedback.text}</Banner> : null}

          {!error && !items.length && !loading ? (
            <EmptyBlock
              title="暂无取回任务"
              description="勾选文件后点「取回」，完成即可在这里下载到本机。"
              className="p-5"
            />
          ) : (
            <ul className="max-h-[52vh] min-w-0 divide-y divide-border overflow-y-auto pr-1">
              {items.map((item) => {
                const status = STATUS[item.status] ?? { label: item.status, variant: "neutral" as const };
                const pct = item.expected_bytes > 0
                  ? Math.min(100, Math.round((item.received_bytes / item.expected_bytes) * 100))
                  : 0;
                return (
                  <li key={item.id} className="flex min-w-0 flex-col gap-2 py-3 first:pt-0 sm:flex-row sm:items-center sm:justify-between">
                    <div className="min-w-0 flex-1">
                      <div className="flex min-w-0 items-center gap-2">
                        <span className="truncate text-sm font-medium" title={item.name || item.path}>
                          {item.name || item.path}
                        </span>
                        <Badge variant={status.variant}>{status.label}</Badge>
                      </div>
                      <p className="mt-0.5 truncate font-mono text-xs text-muted-foreground" title={item.path}>
                        {item.path}
                      </p>
                      {item.status === "pending" || item.status === "running" ? (
                        <div className="mt-2 flex items-center gap-3">
                          <Progress className="flex-1" value={pct} />
                          <span className="tnum shrink-0 text-xs text-muted-foreground">
                            {formatBytes(item.received_bytes)}
                            {item.expected_bytes > 0 ? ` / ${formatBytes(item.expected_bytes)}` : ""}
                          </span>
                        </div>
                      ) : item.status === "ready" ? (
                        <p className="tnum mt-1 text-xs text-muted-foreground">
                          {formatBytes(item.received_bytes || item.expected_bytes)}
                          {item.expires_at_ms ? ` · 保留至 ${formatDateTime(item.expires_at_ms)}` : ""}
                        </p>
                      ) : item.error ? (
                        <p className="mt-1 text-xs text-destructive">{item.error}</p>
                      ) : null}
                    </div>

                    <div className="flex shrink-0 items-center gap-1.5">
                      {item.status === "ready" ? (
                        <a href={api.transferContentUrl(item.id)} className={buttonVariants({ size: "sm" })}>
                          <Download data-icon="inline-start" aria-hidden />
                          下载
                        </a>
                      ) : null}
                      {item.status === "pending" || item.status === "running" ? (
                        <Button size="sm" variant="ghost" disabled={busy} onClick={() => setPendingCancel(item)}>
                          取消
                        </Button>
                      ) : null}
                      {item.status === "failed" || item.status === "cancelled" ? (
                        <Button
                          size="sm"
                          variant="outline"
                          disabled={busy}
                          onClick={() => resume.mutate(item.id)}
                        >
                          继续取回
                        </Button>
                      ) : null}
                    </div>
                  </li>
                );
              })}
            </ul>
          )}

          <DialogFooter>
            <Link
              to="/transfers"
              onClick={() => onOpenChange(false)}
              className="mr-auto inline-flex min-h-11 items-center text-xs text-muted-foreground underline-offset-4 hover:text-foreground hover:underline"
            >
              全部取回任务 →
            </Link>
            <Button size="sm" variant="outline" onClick={() => onOpenChange(false)}>关闭</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <ConfirmDialog
        open={pendingCancel !== null}
        onOpenChange={(next) => {
          if (!next && !cancel.isPending) setPendingCancel(null);
        }}
        title="取消这次取回？"
        description={
          pendingCancel
            ? `将停止取回「${pendingCancel.name || pendingCancel.path}」，并删除服务端已暂存的部分内容。`
            : ""
        }
        confirmLabel="停止并清理"
        busy={cancel.isPending}
        onConfirm={() => {
          if (pendingCancel) cancel.mutate(pendingCancel.id);
        }}
      />
    </>
  );
}
