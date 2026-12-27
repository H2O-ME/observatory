import { useCallback, useEffect, useState } from "react";
import type { FormEvent } from "react";
import { KeyRound, Plus, ShieldCheck, Trash2, UserPlus, UsersRound } from "lucide-react";

import { Banner } from "@/components/async-state";
import { PageHeader } from "@/components/page-header";
import { Section } from "@/components/section";
import { Button } from "@/components/ui/button";
import { Field, FieldLabel } from "@/components/ui/field";
import { Input } from "@/components/ui/input";
import { Spinner } from "@/components/ui/spinner";
import { Switch } from "@/components/ui/switch";
import { api, isApiError } from "@/lib/api";
import type { ConsoleUserItem } from "@/lib/types";
import { cn } from "@/lib/utils";

const FEATURE_OPTIONS: Array<{ key: string; label: string; hint: string }> = [
  { key: "dss", label: "视频监控", hint: "教学楼监控导览与视频播放" },
  { key: "wall", label: "设备墙", hint: "查看受控端列表、截图与文件浏览（只读）" },
  { key: "transfers", label: "文件取回", hint: "下载服务器已暂存的取回文件" },
  { key: "backup", label: "归档", hint: "查看远端备份与归档记录" },
  { key: "updates", label: "更新", hint: "查看受控端版本信息" },
  { key: "audit", label: "审计", hint: "查看操作日志" },
];

function PermissionChecks({
  value,
  onChange,
  disabled,
}: {
  value: string[];
  onChange: (next: string[]) => void;
  disabled?: boolean;
}) {
  const toggle = (key: string, checked: boolean) => {
    const next = checked ? [...value, key] : value.filter((k) => k !== key);
    onChange(Array.from(new Set(next)));
  };
  return (
    <div className="flex flex-wrap gap-2">
      {FEATURE_OPTIONS.map((opt) => {
        const checked = value.includes(opt.key);
        return (
          <label
            key={opt.key}
            title={opt.hint}
            className={cn(
              "flex cursor-pointer items-center gap-2 rounded-md border px-2.5 py-1.5 text-xs transition-colors select-none",
              checked ? "border-primary/40 bg-primary/5 font-medium text-foreground" : "border-border text-muted-foreground hover:bg-muted/50",
              disabled && "opacity-60",
            )}
          >
            <input
              type="checkbox"
              checked={checked}
              disabled={disabled}
              onChange={(e) => toggle(opt.key, e.target.checked)}
              className="size-3.5 accent-[#1d4ed8]"
            />
            {opt.label}
          </label>
        );
      })}
    </div>
  );
}

export function UsersPage() {
  const [users, setUsers] = useState<ConsoleUserItem[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  const [message, setMessage] = useState("");

  const [newUsername, setNewUsername] = useState("");
  const [newDisplay, setNewDisplay] = useState("");
  const [newPassword, setNewPassword] = useState("");
  const [newPerms, setNewPerms] = useState<string[]>(["dss"]);
  const [creating, setCreating] = useState(false);

  const [resetTarget, setResetTarget] = useState<number | null>(null);
  const [resetPassword, setResetPassword] = useState("");
  const [busyId, setBusyId] = useState<number | null>(null);

  const load = useCallback(async () => {
    setError("");
    try {
      const data = await api.listUsers();
      setUsers(data.users || []);
    } catch (failure) {
      setError(isApiError(failure) ? failure.message : "读取用户列表失败");
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  const submitCreate = async (event: FormEvent) => {
    event.preventDefault();
    if (creating) return;
    setError("");
    setMessage("");
    if (newPassword.length < 10) {
      setError("初始密码至少 10 位");
      return;
    }
    setCreating(true);
    try {
      await api.createUser({
        username: newUsername.trim(),
        display_name: newDisplay.trim() || newUsername.trim(),
        password: newPassword,
        permissions: newPerms,
      });
      setMessage(`已创建用户 ${newDisplay.trim() || newUsername.trim()}，对方在登录页填写用户名和密码即可登录`);
      setNewUsername("");
      setNewDisplay("");
      setNewPassword("");
      setNewPerms(["dss"]);
      await load();
    } catch (failure) {
      setError(isApiError(failure) ? failure.message : "创建用户失败");
    } finally {
      setCreating(false);
    }
  };

  const patchUser = async (u: ConsoleUserItem, body: Parameters<typeof api.updateUser>[1], okText: string) => {
    setBusyId(u.id);
    setError("");
    setMessage("");
    try {
      await api.updateUser(u.id, body);
      setMessage(okText);
      await load();
      return true;
    } catch (failure) {
      setError(isApiError(failure) ? failure.message : "保存失败");
      return false;
    } finally {
      setBusyId(null);
    }
  };

  const removeUser = async (u: ConsoleUserItem) => {
    if (!window.confirm(`确定删除用户「${u.display_name}」（${u.username}）？其登录将立即失效。`)) return;
    setBusyId(u.id);
    try {
      await api.deleteUser(u.id);
      setMessage(`已删除用户 ${u.username}`);
      await load();
    } catch (failure) {
      setError(isApiError(failure) ? failure.message : "删除失败");
    } finally {
      setBusyId(null);
    }
  };

  return (
    <div className="space-y-4">
      <PageHeader
        eyebrow="ACCESS CONTROL"
        title="用户管理"
        description="创建子用户并按功能授权（如仅开放「视频监控」给他人观看）。子用户为只读权限：不能执行远程命令、控制设备或修改系统设置；收回权限或停用后立即生效。"
      />

      {message ? <Banner tone="ok">{message}</Banner> : null}
      {error ? <Banner tone="error">{error}</Banner> : null}

      <Section
        title="新建子用户"
        icon={UserPlus}
        hint="对方登录时在用户名一栏填写账号；管理员本人留空或填 admin 即可。"
      >
        <form onSubmit={submitCreate} className="space-y-3">
          <div className="grid gap-3 sm:grid-cols-3">
            <Field>
              <FieldLabel htmlFor="nu-name" className="text-xs">登录用户名</FieldLabel>
              <Input
                id="nu-name"
                value={newUsername}
                onChange={(e) => setNewUsername(e.target.value)}
                placeholder="如 zhangsan"
                required
                autoComplete="off"
              />
            </Field>
            <Field>
              <FieldLabel htmlFor="nu-disp" className="text-xs">显示名称（备注）</FieldLabel>
              <Input
                id="nu-disp"
                value={newDisplay}
                onChange={(e) => setNewDisplay(e.target.value)}
                placeholder="如 张老师"
                autoComplete="off"
              />
            </Field>
            <Field>
              <FieldLabel htmlFor="nu-pw" className="text-xs">初始密码（至少 10 位）</FieldLabel>
              <Input
                id="nu-pw"
                type="text"
                value={newPassword}
                onChange={(e) => setNewPassword(e.target.value)}
                placeholder="设置初始登录密码"
                required
                autoComplete="off"
              />
            </Field>
          </div>
          <div className="space-y-1.5">
            <div className="flex items-center gap-2 text-xs text-muted-foreground">
              <ShieldCheck className="size-3.5" />
              开放功能（默认只开放视频监控）
            </div>
            <PermissionChecks value={newPerms} onChange={setNewPerms} />
          </div>
          <div className="flex flex-wrap gap-2">
            <Button type="submit" disabled={creating || !newUsername.trim() || !newPassword}>
              {creating ? <Spinner className="size-4" /> : <Plus className="size-4" />}
              创建用户
            </Button>
            <Button
              type="button"
              variant="outline"
              size="sm"
              onClick={() => setNewPerms(["dss"])}
            >
              仅监控观看
            </Button>
          </div>
        </form>
      </Section>

      <Section title={`已有子用户（${users.length}）`} icon={UsersRound} hint="修改权限后即时保存；停用或删除会让对方已登录的会话立即失效。">
        {loading ? (
          <div className="flex items-center gap-2 py-4 text-sm text-muted-foreground">
            <Spinner className="size-4" /> 正在读取…
          </div>
        ) : users.length === 0 ? (
          <p className="py-4 text-sm text-muted-foreground">还没有子用户。在上方创建一个并把用户名、密码发给需要观看监控的人即可。</p>
        ) : (
          <div className="space-y-3">
            {users.map((u) => (
              <div key={u.id} className="rounded-lg border border-border bg-background p-3.5">
                <div className="flex flex-wrap items-center justify-between gap-3">
                  <div className="min-w-0">
                    <div className="flex items-center gap-2">
                      <span className="text-sm font-semibold">{u.display_name}</span>
                      <span className="font-mono text-xs text-muted-foreground">@{u.username}</span>
                      <span
                        className={cn(
                          "rounded px-1.5 py-0.5 text-[10px] font-medium",
                          u.enabled ? "bg-primary/10 text-primary" : "bg-muted text-muted-foreground",
                        )}
                      >
                        {u.enabled ? "正常" : "已停用"}
                      </span>
                    </div>
                  </div>
                  <div className="flex items-center gap-3">
                    <label className="flex items-center gap-2 text-xs text-muted-foreground">
                      <Switch
                        checked={u.enabled}
                        disabled={busyId === u.id}
                        onCheckedChange={(checked: boolean) =>
                          void patchUser(u, { enabled: checked }, checked ? "已启用账号" : "已停用账号")
                        }
                      />
                      启用
                    </label>
                    <Button
                      size="sm"
                      variant="outline"
                      disabled={busyId === u.id}
                      onClick={() => {
                        setResetTarget(resetTarget === u.id ? null : u.id);
                        setResetPassword("");
                      }}
                    >
                      <KeyRound className="size-3.5" />
                      重置密码
                    </Button>
                    <Button
                      size="sm"
                      variant="ghost"
                      className="text-destructive hover:text-destructive"
                      disabled={busyId === u.id}
                      onClick={() => void removeUser(u)}
                    >
                      <Trash2 className="size-3.5" />
                      删除
                    </Button>
                  </div>
                </div>

                <div className="mt-3">
                  <PermissionChecks
                    value={u.permissions}
                    disabled={busyId === u.id}
                    onChange={(perms) => void patchUser(u, { permissions: perms }, `已更新 ${u.display_name} 的开放功能`)}
                  />
                </div>

                {resetTarget === u.id ? (
                  <form
                    className="mt-3 flex flex-wrap items-end gap-2 border-t border-border pt-3"
                    onSubmit={async (e) => {
                      e.preventDefault();
                      const ok = await patchUser(u, { password: resetPassword }, "密码已重置，旧登录已失效");
                      if (ok) {
                        setResetTarget(null);
                        setResetPassword("");
                      }
                    }}
                  >
                    <div className="min-w-[200px] flex-1">
                      <FieldLabel htmlFor={`rp-${u.id}`} className="mb-1 text-xs">新密码（至少 10 位）</FieldLabel>
                      <Input
                        id={`rp-${u.id}`}
                        type="text"
                        value={resetPassword}
                        onChange={(e) => setResetPassword(e.target.value)}
                        autoComplete="off"
                        required
                      />
                    </div>
                    <Button type="submit" size="sm" disabled={resetPassword.length < 10 || busyId === u.id}>
                      确认重置
                    </Button>
                  </form>
                ) : null}
              </div>
            ))}
          </div>
        )}
      </Section>
    </div>
  );
}
