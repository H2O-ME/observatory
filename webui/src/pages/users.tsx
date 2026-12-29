import { useState } from "react";
import type { FormEvent } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { KeyRound, Plus, RefreshCw, Trash2, UsersRound } from "lucide-react";

import { Banner, EmptyBlock, ErrorBlock, LoadingBlock } from "@/components/async-state";
import { ConfirmDialog } from "@/components/confirm-dialog";
import { PageHeader } from "@/components/page-header";
import { Panel } from "@/components/panel";
import { Button } from "@/components/ui/button";
import { Field, FieldGroup, FieldLabel, FieldLegend, FieldSet } from "@/components/ui/field";
import { Input } from "@/components/ui/input";
import { Spinner } from "@/components/ui/spinner";
import { Switch } from "@/components/ui/switch";
import { toast } from "@/components/ui/toast";
import { api, isApiError } from "@/lib/api";
import type { ConsoleUserItem } from "@/lib/types";
import { cn } from "@/lib/utils";

const FEATURE_OPTIONS = [
  { key: "dss", label: "视频监控", hint: "教学楼监控导览与视频播放" },
  { key: "wall", label: "设备墙", hint: "受控端列表、截图与文件浏览" },
  { key: "transfers", label: "文件取回", hint: "下载服务器已暂存的取回文件" },
  { key: "backup", label: "归档", hint: "远端备份与归档记录" },
  { key: "updates", label: "更新", hint: "受控端版本信息" },
  { key: "audit", label: "审计", hint: "操作日志" },
];

function PermissionChecks({ value, onChange, disabled, label }: {
  value: string[];
  onChange: (next: string[]) => void;
  disabled: boolean;
  label: string;
}) {
  return (
    <FieldSet disabled={disabled} className="gap-2">
      <FieldLegend className="mb-2">{label} · 已选 {value.length} 项</FieldLegend>
      <div className="grid min-w-0 grid-cols-2 gap-2 sm:grid-cols-3 xl:grid-cols-6">
        {FEATURE_OPTIONS.map((opt) => {
          const checked = value.includes(opt.key);
          return (
            <label
              key={opt.key}
              title={opt.hint}
              className={cn(
                "flex min-h-11 min-w-0 cursor-pointer items-center gap-2 rounded-md border px-2.5 py-1.5 text-sm lg:min-h-9",
                checked ? "border-border-strong bg-muted font-medium" : "border-border text-muted-foreground hover:bg-muted",
                disabled && "cursor-not-allowed opacity-60",
              )}
            >
              <input
                type="checkbox"
                className="size-4 shrink-0 accent-primary"
                checked={checked}
                onChange={(e) => onChange(e.target.checked ? [...value, opt.key] : value.filter((key) => key !== opt.key))}
              />
              {opt.label}
            </label>
          );
        })}
      </div>
    </FieldSet>
  );
}

export function UsersPage() {
  const client = useQueryClient();
  const query = useQuery({ queryKey: ["users"], queryFn: api.listUsers });
  const users = query.data?.users ?? [];
  const [permissionTarget, setPermissionTarget] = useState<number | null>(null);
  const [showCreate, setShowCreate] = useState(false);
  const [newUsername, setNewUsername] = useState("");
  const [newDisplay, setNewDisplay] = useState("");
  const [newPassword, setNewPassword] = useState("");
  const [newPerms, setNewPerms] = useState<string[]>(["dss"]);
  const [resetTarget, setResetTarget] = useState<number | null>(null);
  const [resetPassword, setResetPassword] = useState("");
  const [pending, setPending] = useState<{ user: ConsoleUserItem; action: "delete" | "disable" } | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const enabled = users.filter((u) => u.enabled).length;

  const closeCreate = () => {
    setShowCreate(false);
    setNewUsername("");
    setNewDisplay("");
    setNewPassword("");
    setNewPerms(["dss"]);
    setError("");
  };
  const changeReset = (id: number | null) => {
    setResetTarget(id);
    setResetPassword("");
    setError("");
  };

  // Serialize writes through the list refresh so a stale row can't undo a newer change.
  const save = async (run: () => Promise<unknown>, message: string, done?: () => void) => {
    if (busy) return;
    setBusy(true);
    setError("");
    try {
      await run();
      done?.();
      toast.add({ type: "success", title: message });
      await client.invalidateQueries({ queryKey: ["users"] });
    } catch (failure) {
      const detail = isApiError(failure) ? failure.message : "无法保存，请重试";
      setError(detail);
      toast.add({ type: "error", title: "操作失败", description: detail });
    } finally {
      setBusy(false);
      setPending(null);
    }
  };

  const submitCreate = (event: FormEvent) => {
    event.preventDefault();
    const username = newUsername.trim();
    if (!username || newPassword.length < 10) return;
    void save(() => api.createUser({
      username, display_name: newDisplay.trim() || username, password: newPassword, permissions: newPerms,
    }), `已创建用户 ${username}`, closeCreate);
  };
  const confirm = () => {
    if (!pending) return;
    const { user, action } = pending;
    const remove = action === "delete";
    void save(
      () => remove ? api.deleteUser(user.id) : api.updateUser(user.id, { enabled: false }),
      `已${remove ? "删除" : "停用"}用户 ${user.username}`,
      () => changeReset(null),
    );
  };

  return (
    <div className="flex min-w-0 flex-col gap-4">
      <PageHeader
        title="用户管理"
        description={query.data ? `共 ${users.length} 个子用户 · ${enabled} 个启用 · ${users.length - enabled} 个停用` : "管理子用户和只读权限"}
        actions={
          <>
            <Button
              variant="outline" className="min-h-11 lg:min-h-9" disabled={query.isFetching || busy}
              onClick={() => void query.refetch()}
            >
              <RefreshCw data-icon="inline-start" className={cn(query.isFetching && "animate-spin")} />刷新
            </Button>
            <Button
              aria-expanded={showCreate} disabled={busy} className="min-h-11 lg:min-h-9"
              onClick={() => {
                if (showCreate) closeCreate();
                else { changeReset(null); setShowCreate(true); }
              }}
            >
              {!showCreate && <Plus data-icon="inline-start" />}{showCreate ? "取消新建" : "新建用户"}
            </Button>
          </>
        }
      />
      {query.isError ? (
        <ErrorBlock
          message={isApiError(query.error) ? query.error.message : "读取用户列表失败"}
          retryable onRetry={() => void query.refetch()}
        />
      ) : null}
      {error ? <Banner tone="error">{error}</Banner> : null}
      {showCreate ? (
        <Panel title="新建子用户" hint="子用户仅可访问授权的功能，不能控制设备、执行命令或修改系统设置。">
          <form onSubmit={submitCreate}>
            <FieldGroup className="gap-4">
              <FieldGroup className="grid gap-3 sm:grid-cols-3">
                <Field>
                  <FieldLabel htmlFor="nu-name">登录用户名</FieldLabel>
                  <Input id="nu-name" value={newUsername} disabled={busy} onChange={(e) => setNewUsername(e.target.value)} autoComplete="off" required className="h-11 lg:h-9" />
                </Field>
                <Field>
                  <FieldLabel htmlFor="nu-disp">显示名称（选填）</FieldLabel>
                  <Input id="nu-disp" value={newDisplay} disabled={busy} onChange={(e) => setNewDisplay(e.target.value)} placeholder="默认使用登录用户名" autoComplete="off" className="h-11 lg:h-9" />
                </Field>
                <Field>
                  <FieldLabel htmlFor="nu-pw">初始密码（至少 10 位）</FieldLabel>
                  <Input id="nu-pw" type="password" value={newPassword} disabled={busy} onChange={(e) => setNewPassword(e.target.value)} minLength={10} autoComplete="new-password" required className="h-11 lg:h-9" />
                </Field>
              </FieldGroup>
              <PermissionChecks label="开放功能" value={newPerms} disabled={busy} onChange={setNewPerms} />
              <div className="flex flex-wrap items-center justify-end gap-2">
                <Button type="button" variant="outline" disabled={busy} onClick={() => setNewPerms(["dss"])} className="min-h-11 lg:min-h-9">仅监控观看</Button>
                <Button type="submit" disabled={busy || !newUsername.trim() || newPassword.length < 10} className="min-h-11 lg:min-h-9">
                  {busy ? <Spinner /> : <Plus data-icon="inline-start" />}创建用户
                </Button>
              </div>
            </FieldGroup>
          </form>
        </Panel>
      ) : null}
      {query.isLoading ? <LoadingBlock label="正在读取用户…" /> : users.length ? (
        <Panel title="子用户" hint="权限调整立即生效。停用或删除账号会结束现有登录。">
          <ul className="divide-y divide-border">
            {users.map((user) => (
              <li key={user.id} className="flex min-w-0 flex-col gap-3 py-4 last:pb-0">
                <div className="flex min-w-0 flex-wrap items-center justify-between gap-2">
                  <div className="flex min-w-0 flex-wrap items-baseline gap-2 break-all">
                    <span className="text-sm font-semibold">{user.display_name || user.username}</span>
                    {user.display_name !== user.username && <span className="text-xs text-muted-foreground">@{user.username}</span>}
                    <Button
                      variant="ghost" size="sm" disabled={busy} aria-expanded={permissionTarget === user.id}
                      onClick={() => setPermissionTarget(permissionTarget === user.id ? null : user.id)}
                    >
                      {permissionTarget === user.id ? "收起权限" : `权限 ${user.permissions.length} 项`}
                    </Button>
                  </div>
                  <div className="flex min-w-0 flex-wrap items-center gap-2">
                    <label className="mr-1 flex min-h-11 items-center gap-2 text-sm lg:min-h-9">
                      <Switch
                        aria-label={`启用 ${user.username}`} checked={user.enabled} disabled={busy}
                        onCheckedChange={(checked) => {
                          if (!checked) setPending({ user, action: "disable" });
                          else void save(() => api.updateUser(user.id, { enabled: true }), `已启用 ${user.username}`);
                        }}
                      />启用
                    </label>
                    <Button
                      size="sm" variant="outline" disabled={busy} aria-expanded={resetTarget === user.id}
                      className="min-h-11 lg:min-h-9" onClick={() => changeReset(resetTarget === user.id ? null : user.id)}
                    >
                      <KeyRound data-icon="inline-start" />{resetTarget === user.id ? "取消重置" : "重置密码"}
                    </Button>
                    <Button
                      size="sm" variant="ghost" disabled={busy} aria-label={`删除用户 ${user.username}`}
                      className="min-h-11 lg:min-h-9" onClick={() => setPending({ user, action: "delete" })}
                    >
                      <Trash2 data-icon="inline-start" />删除
                    </Button>
                  </div>
                </div>
                {permissionTarget === user.id ? (
                  <PermissionChecks
                    label={`${user.username} 的开放功能`} value={user.permissions} disabled={busy}
                    onChange={(permissions) => void save(() => api.updateUser(user.id, { permissions }), `已更新 ${user.username} 的权限`)}
                  />
                ) : null}
                {resetTarget === user.id ? (
                  <form
                    className="flex min-w-0 flex-wrap items-end gap-2"
                    onSubmit={(e) => {
                      e.preventDefault();
                      if (resetPassword.length < 10) return;
                      void save(() => api.updateUser(user.id, { password: resetPassword }), "密码已重置，旧登录已失效", () => changeReset(null));
                    }}
                  >
                    <Field className="sm:w-80">
                      <FieldLabel htmlFor={`rp-${user.id}`}>新密码（至少 10 位，重置后旧登录失效）</FieldLabel>
                      <Input id={`rp-${user.id}`} type="password" minLength={10} disabled={busy} value={resetPassword} onChange={(e) => setResetPassword(e.target.value)} autoComplete="new-password" required className="h-11 lg:h-9" />
                    </Field>
                    <Button type="submit" disabled={busy || resetPassword.length < 10} className="min-h-11 lg:min-h-9">确认重置</Button>
                  </form>
                ) : null}
              </li>
            ))}
          </ul>
        </Panel>
      ) : query.isError || showCreate ? null : (
        <EmptyBlock icon={UsersRound} title="还没有子用户" description="使用「新建用户」分配只读权限。" />
      )}
      <ConfirmDialog
        open={Boolean(pending)} onOpenChange={(open) => { if (!open && !busy) setPending(null); }}
        title={pending?.action === "delete" ? "删除子用户？" : "停用子用户？"}
        description={`账号「${pending?.user.username ?? ""}」的现有登录会立即失效。${pending?.action === "delete" ? "删除后无法恢复。" : "之后可以重新启用。"}`}
        confirmLabel={pending?.action === "delete" ? "确认删除" : "确认停用"}
        onConfirm={confirm} busy={busy}
      />
    </div>
  );
}
