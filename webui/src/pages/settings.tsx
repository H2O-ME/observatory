import { useEffect, useMemo, useState } from "react";
import type { ReactNode } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "react-router-dom";
import { Check, Download, Link2 } from "lucide-react";

import { ErrorBlock, LoadingBlock } from "@/components/async-state";
import { ConfirmDialog } from "@/components/confirm-dialog";
import { MetaChip, PageHeader } from "@/components/page-header";
import { Panel } from "@/components/panel";
import { Button, buttonVariants } from "@/components/ui/button";
import { Field, FieldError, FieldGroup, FieldLabel } from "@/components/ui/field";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectGroup, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Spinner } from "@/components/ui/spinner";
import { Switch } from "@/components/ui/switch";
import { toast } from "@/components/ui/toast";
import { useViewport } from "@/hooks/use-viewport";
import { api, isApiError } from "@/lib/api";
import type { SettingSpec } from "@/lib/types";
import { cn } from "@/lib/utils";

/** Unknown keys stay accessible when a newer server adds a spec. */
const GROUPS = [
  { id: "capture", title: "采集", keys: [
    "capture_enabled", "capture_interval_s", "capture_on_change_only", "capture_change_threshold",
    "jpeg_quality", "max_width", "thumb_width", "capture_scope", "lockscreen_capture_enabled",
    "capture_backend", "auto_unlock_enabled",
  ] },
  { id: "transport", title: "连接与传输", keys: [
    "ws_enabled", "poll_interval_s", "transport_reprobe_s", "heartbeat_interval_s",
    "route_upload_cf_enabled", "route_ech_mode", "route_cf_preferred_domains", "route_doh_urls", "route_cf_base_url",
  ] },
  { id: "control", title: "实时控制", keys: ["control_enabled", "control_fps", "control_quality", "control_max_width"] },
  { id: "exec", title: "远程命令", keys: ["exec_enabled"] },
  { id: "security", title: "安全", keys: ["api_key"] },
  { id: "files", title: "文件管理", keys: ["file_write_enabled", "file_upload_max_mb"] },
  { id: "updates", title: "更新", keys: ["auto_update", "update_channel", "dss_relay_uids"] },
  { id: "retention", title: "保留与配额", keys: ["frame_retention_days", "audit_retention_days", "command_retention_days", "storage_quota_mb", "quota_target"] },
  { id: "archive", title: "归档", keys: ["archive_enabled", "archive_repo", "archive_branch", "archive_path_prefix", "archive_token"] },
  { id: "install", title: "安装", keys: ["install_script_note"] },
];

function specLabel(key: string, spec: SettingSpec): string {
  return spec.description || key;
}

function integerError(spec: SettingSpec, value: unknown) {
  if (value == null || value === "") return "请输入整数";
  const number = Number(value);
  if (!Number.isSafeInteger(number)) return "必须是整数，不能包含小数";
  if (spec.min != null && number < spec.min) return `不能小于 ${spec.min}`;
  if (spec.max != null && number > spec.max) return `不能大于 ${spec.max}`;
  return "";
}

function showField(key: string) {
  const field = document.getElementById(`setting-${key}`);
  field?.focus({ preventScroll: true });
  field?.scrollIntoView({ block: "center" });
}

/** Keep one draft across all groups and refetches; never search or echo secret values. */
export function SettingsPage() {
  const queryClient = useQueryClient();
  const viewport = useViewport();
  const watch = viewport === "watch";
  const desktop = viewport === "desktop";
  const touch = !desktop;

  const [draft, setDraft] = useState<Record<string, unknown> | null>(null);
  const [baseline, setBaseline] = useState<Record<string, unknown> | null>(null);
  const [secrets, setSecrets] = useState<Record<string, string>>({});
  const [section, setSection] = useState("");
  const [details, setDetails] = useState(false);
  const [review, setReview] = useState(false);
  const [discardOpen, setDiscardOpen] = useState(false);
  const [error, setError] = useState("");
  const [saving, setSaving] = useState(false);
  const [copied, setCopied] = useState("");

  const query = useQuery({ queryKey: ["settings"], queryFn: api.getSettings });
  const installQuery = useQuery({ queryKey: ["install"], queryFn: api.getInstall, staleTime: 60_000 });

  useEffect(() => {
    if (!query.data || draft !== null) return;
    setDraft(query.data.values);
    setBaseline(query.data.values);
  }, [query.data, draft]);

  const dirty = useMemo(() => {
    const keys = new Set<string>();
    if (draft && baseline) {
      for (const key of Object.keys(draft)) {
        if (!Object.is(draft[key], baseline[key])) keys.add(key);
      }
    }
    for (const key of Object.keys(secrets)) {
      if (secrets[key].trim()) keys.add(key);
    }
    return keys;
  }, [draft, baseline, secrets]);

  useEffect(() => {
    if (!dirty.size) {
      setReview(false);
      return;
    }
    const warn = (event: BeforeUnloadEvent) => {
      event.preventDefault();
      event.returnValue = "";
    };
    window.addEventListener("beforeunload", warn);
    return () => window.removeEventListener("beforeunload", warn);
  }, [dirty.size]);

  const specs = query.data?.specs ?? {};
  const grouped = new Set(GROUPS.flatMap((group) => group.keys));
  const leftovers = Object.keys(specs).filter((key) => !grouped.has(key));
  const sections = GROUPS.map((group) => ({
    ...group,
    keys: group.keys.filter((key) => specs[key]),
  })).filter((group) => group.keys.length > 0);
  if (leftovers.length) sections.push({ id: "other", title: "其他", keys: leftovers });
  if (!sections.some((group) => group.id === "install")) {
    sections.push({ id: "install", title: "安装", keys: [] });
  }
  const active = sections.find((group) => group.id === section) ?? sections[0];
  const fieldSections = review
    ? sections.map((group) => ({ ...group, keys: group.keys.filter((key) => dirty.has(key)) })).filter((group) => group.keys.length)
    : [active];
  const errors = new Map<string, string>();
  for (const key of dirty) {
    if (specs[key]?.kind !== "int") continue;
    const issue = integerError(specs[key], draft?.[key]);
    if (issue) errors.set(key, issue);
  }

  const update = (key: string, value: unknown) => {
    setError("");
    if (specs[key].secret) {
      setSecrets((current) => ({ ...current, [key]: String(value ?? "") }));
    } else {
      setDraft((current) => (current ? { ...current, [key]: value } : current));
    }
  };

  const reset = () => {
    if (!query.data) return;
    setDraft(query.data.values);
    setBaseline(query.data.values);
    setSecrets({});
    setDiscardOpen(false);
    setReview(false);
    setError("");
    toast.add({ type: "success", title: "已放弃所有未保存的修改" });
  };

  const save = async () => {
    if (!draft || !query.data || saving || !dirty.size) return;
    const [firstError] = errors.keys();
    if (firstError) {
      setReview(true);
      requestAnimationFrame(() => showField(firstError));
      return;
    }
    const values: Record<string, unknown> = {};
    for (const key of dirty) {
      values[key] = specs[key]?.secret ? secrets[key].trim() : draft[key];
    }
    setSaving(true);
    setError("");
    try {
      const result = await api.patchSettings(values);
      queryClient.setQueryData(["settings"], result);
      setDraft(result.values);
      setBaseline(result.values);
      setSecrets({});
      setReview(false);
      toast.add({
        type: "success",
        title: `已保存 ${dirty.size} 项设置`,
        description: typeof result.pushed_to === "number" ? `已推送到 ${result.pushed_to} 台在线设备` : undefined,
      });
      void queryClient.invalidateQueries({ queryKey: ["system"] });
      void queryClient.invalidateQueries({ queryKey: ["install"] });
    } catch (failure) {
      setError(isApiError(failure) ? failure.message : "保存失败，请重试");
    } finally {
      setSaving(false);
    }
  };

  const copy = async (text: string, tag: string) => {
    try {
      await navigator.clipboard.writeText(text);
      setCopied(tag);
      window.setTimeout(() => setCopied(""), 2000);
    } catch {
      toast.add({ type: "error", title: "复制失败，请手动选择文本" });
    }
  };

  const absolute = (url: string) => (url.startsWith("http") ? url : `${location.origin}${url}`);

  if (query.isLoading || (query.data && !draft)) {
    return (
      <div className="w-full min-w-0">
        <PageHeader
          title="设置"
          description="修改只在点“保存”后生效并推送给在线受控端；草稿只保存在本页。"
        />
        <div className="mt-4">
          <LoadingBlock label="正在读取设置…" rows={6} />
        </div>
      </div>
    );
  }

  if (query.isError && !query.data) {
    return (
      <div className="w-full min-w-0">
        <PageHeader title="设置" description="服务端全局配置" />
        <div className="mt-4">
          <ErrorBlock
            message={isApiError(query.error) ? query.error.message : "无法读取设置"}
            retryable
            onRetry={() => void query.refetch()}
          />
        </div>
      </div>
    );
  }

  const install = installQuery.data;
  const sectionItems = sections.map(({ id, title }) => ({ value: id, label: title }));
  const toggleReview = () => {
    setReview(!review);
    requestAnimationFrame(() => document.getElementById("settings-filters")?.scrollIntoView({ block: "start" }));
  };

  return (
    <div className={cn("flex w-full min-w-0 flex-col gap-4", watch && "gap-3")}>
      <PageHeader
        title={review ? `待保存的修改（${dirty.size}）` : "设置"}
        inlineAction
        actions={review ? <Button variant="outline" onClick={toggleReview}>返回设置</Button> : (
          <Button variant="outline" aria-pressed={details} onClick={() => setDetails(!details)}>
            {details ? "隐藏参数说明" : "显示参数说明"}
          </Button>
        )}
      />
      {query.isError ? <ErrorBlock message="刷新失败，已保留当前草稿" retryable onRetry={() => void query.refetch()} /> : null}
      <div id="settings-filters" className={cn("grid min-w-0 scroll-mt-4 grid-cols-1 items-start gap-4", !review && "lg:grid-cols-[11rem_minmax(0,1fr)]", watch && "scroll-mt-14")}>
        {!review && (desktop ? (
          <nav
            className="sticky top-4 flex min-w-0 flex-col gap-0.5 rounded-lg border border-border bg-card p-1.5"
            aria-label="设置分组"
          >
            {sections.map(({ id, title, keys }) => {
              const changed = keys.filter((key) => dirty.has(key)).length;
              const selected = active.id === id;
              return (
                <button
                  key={id}
                  type="button"
                  aria-pressed={selected}
                  className={cn(
                    "relative flex h-9 w-full items-center justify-between gap-2 rounded-md px-2.5 text-left text-sm transition-colors",
                    selected
                      ? "bg-secondary font-medium text-secondary-foreground before:absolute before:top-1/2 before:left-0 before:h-4 before:w-0.5 before:[transform:translateY(-50%)] before:rounded-full before:bg-foreground"
                      : "text-muted-foreground hover:bg-muted hover:text-foreground",
                  )}
                  onClick={() => setSection(id)}
                >
                  <span className="truncate">{title}</span>
                  {changed > 0 ? (
                    <span className="tnum shrink-0 text-xs text-muted-foreground" aria-label={`${changed} 项未保存`}>
                      {changed}
                    </span>
                  ) : null}
                </button>
              );
            })}
          </nav>
        ) : (
          <Select items={sectionItems} value={active.id} onValueChange={(id) => { if (id) setSection(id); }}>
            <SelectTrigger className="w-full" aria-label="设置分组"><SelectValue /></SelectTrigger>
            <SelectContent>
              <SelectGroup>
                {sectionItems.map(({ value, label }) => <SelectItem key={value} value={value}>{label}</SelectItem>)}
              </SelectGroup>
            </SelectContent>
          </Select>
        ))}
        <div className="grid min-w-0 grid-cols-1 gap-4">
          {fieldSections.map((group) => group.keys.length ? (
            <Panel
              key={group.id} flush title={desktop || review ? group.title : undefined}
              hint={group.id === "exec" ? "远程命令以设备最高权限（SYSTEM）执行。" : undefined}
            >
              <FieldGroup className="gap-0 divide-y divide-border">
                {group.keys.map((key) => (
                  <SettingField
                    key={key} name={key} spec={specs[key]} details={details}
                    value={specs[key].secret ? secrets[key] ?? "" : draft?.[key]}
                    dirty={dirty.has(key)} issue={errors.get(key)} disabled={saving} touch={touch}
                    onChange={(value) => update(key, value)}
                    onUndo={() => update(key, specs[key].secret ? "" : baseline?.[key])}
                  />
                ))}
              </FieldGroup>
            </Panel>
          ) : null)}

          {!review && active.id === "install" ? (
            <div className="min-w-0">
              <SettingsCard
                title="安装受控端"
                description="安装脚本内不含任何凭据：下载即可用，设备首次上线会自动注册（不需要审批、不需要令牌）。删除设备后重新安装同样自动注册。"
                actions={<MetaChip tone="ok">开放注册</MetaChip>}
              >
                <div className="min-w-0">
                  {installQuery.isError ? (
                    <ErrorBlock
                      message={isApiError(installQuery.error) ? installQuery.error.message : "无法读取安装信息"}
                      retryable
                      onRetry={() => void installQuery.refetch()}
                    />
                  ) : (
                    <>
                      <div className="grid min-w-0 gap-1.5 sm:grid-cols-2">
                        <a
                          href={install?.cmd_url ?? "/api/v1/public/install.cmd"}
                          download={`Observatory-Install-${install?.version ?? ""}.cmd`}
                          className={cn(
                            buttonVariants({ variant: "default", size: "sm" }),
                            "h-11 min-w-0 justify-center no-underline sm:h-9",
                          )}
                        >
                          <Download className="mr-1.5 size-4 shrink-0" />
                          <span className="truncate">下载安装程序 (.cmd)</span>
                        </a>
                        <a
                          href={`${install?.script_url ?? "/api/v1/public/install.ps1"}?download=1`}
                          download={`Observatory-Install-${install?.version ?? ""}.ps1`}
                          className={cn(
                            buttonVariants({ variant: "outline", size: "sm" }),
                            "h-11 min-w-0 justify-center no-underline sm:h-9",
                          )}
                        >
                          <Download className="mr-1.5 size-4 shrink-0" />
                          <span className="truncate">下载安装脚本 (.ps1)</span>
                        </a>
                        <Button
                          size="sm"
                          variant="ghost"
                          className="h-11 justify-center sm:col-span-2 sm:h-9"
                          onClick={() =>
                            void copy(absolute(install?.cmd_url ?? "/api/v1/public/install.cmd"), "cmd")
                          }
                        >
                          {copied === "cmd" ? (
                            <Check className="mr-1.5 size-4" />
                          ) : (
                            <Link2 className="mr-1.5 size-4" />
                          )}
                          复制下载链接
                        </Button>
                      </div>
                      <p className="mt-3 text-xs leading-relaxed text-muted-foreground">
                        版本 {install?.version ?? "—"}；安装时只弹一次 UAC，之后自动更新、远程卸载都不再提示。命令行安装：
                      </p>
                      <code className="mt-1.5 block min-w-0 break-all rounded-md border border-border bg-muted px-2.5 py-2 font-mono text-xs leading-relaxed text-muted-foreground">
                        irm {absolute(install?.script_url ?? "/api/v1/public/install.ps1")} | iex
                      </code>
                    </>
                  )}
                </div>
              </SettingsCard>
            </div>
          ) : null}
          {!review && active.id === "security" ? (
            <Link to="/account" className={cn(buttonVariants({ variant: "outline" }), "w-fit no-underline")}>
              账户与二次验证
            </Link>
          ) : null}
        </div>
      </div>

      {dirty.size > 0 ? (
        <div
          className={cn(
            "sticky z-10 flex min-w-0 flex-col gap-2 rounded-xl border border-border bg-card p-2 shadow-sm lg:bottom-4 lg:p-3",
            watch ? "bottom-[calc(3rem+env(safe-area-inset-bottom))]" : "bottom-[calc(4rem+env(safe-area-inset-bottom))]",
          )}
        >
          {error ? <ErrorBlock message={error} /> : null}
          <div className="flex min-w-0 items-center justify-between gap-1.5">
            <Button
              variant="ghost"
              size="sm"
              aria-pressed={review}
              disabled={saving}
              onClick={toggleReview}
              className="min-h-11 lg:min-h-9"
            >
              {review ? "返回设置" : `${dirty.size} 项待保存`}
            </Button>
            <div className="flex items-center gap-1.5">
              <Button variant="outline" size="sm" disabled={saving} onClick={() => setDiscardOpen(true)} className="min-h-11 lg:min-h-9">
                放弃
              </Button>
              <Button size="sm" disabled={saving} onClick={() => void save()} className="min-h-11 lg:min-h-9">
                {saving ? <Spinner /> : null}
                {saving ? "保存中" : errors.size ? `检查 ${errors.size} 项` : "保存全部"}
              </Button>
            </div>
          </div>
        </div>
      ) : null}
      <ConfirmDialog
        open={discardOpen}
        onOpenChange={setDiscardOpen}
        title="放弃所有修改？"
        description={`将清除全部 ${dirty.size} 项未保存的修改，包括其他分组和当前筛选隐藏的项目。`}
        confirmLabel="放弃全部"
        onConfirm={reset}
      />
    </div>
  );
}

/** Supplementary information uses the same panel as the editable sections. */
function SettingsCard({
  title,
  description,
  actions,
  children,
}: {
  title: ReactNode;
  description?: ReactNode;
  actions?: ReactNode;
  children: ReactNode;
}) {
  return (
    <Panel title={title} hint={description} actions={actions} bodyClassName="px-4 pt-1 pb-4 sm:px-6">
      {children}
    </Panel>
  );
}

function SettingField({
  name,
  spec,
  value,
  dirty,
  issue,
  disabled,
  touch,
  details,
  onChange,
  onUndo,
}: {
  name: string;
  spec: SettingSpec;
  value: unknown;
  dirty: boolean;
  issue?: string;
  disabled: boolean;
  touch: boolean;
  details: boolean;
  onChange: (value: unknown) => void;
  onUndo: () => void;
}) {
  const id = `setting-${name}`;
  const label = specLabel(name, spec);
  const range = spec.kind === "int" && (spec.min != null || spec.max != null)
    ? `范围 ${spec.min ?? "—"} 至 ${spec.max ?? "—"}`
    : "";
  const height = touch ? "min-h-11" : "min-h-9";
  const toggle = spec.kind === "bool";

  return (
    <Field
      data-invalid={Boolean(issue)}
      data-disabled={disabled}
      className={cn(
        "grid min-w-0 items-center gap-2 px-4 py-3 sm:grid-cols-[minmax(0,1fr)_16rem] sm:gap-6 sm:px-6",
        toggle && "grid-cols-[minmax(0,1fr)_auto]",
      )}
    >
      <div className="flex min-w-0 flex-col gap-1">
        <div className="flex min-w-0 flex-wrap items-center gap-2">
          <FieldLabel htmlFor={id} className="min-w-0 break-words">{label}</FieldLabel>
          {dirty ? (
            <Button size="xs" variant="ghost" disabled={disabled} onClick={onUndo} aria-label={`撤销修改：${label}`}>
              撤销
            </Button>
          ) : null}
        </div>
        {details || spec.secret ? (
          <div className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1 text-xs text-muted-foreground">
            {details ? (
              <>
                <code className="min-w-0 break-all font-mono">{name}</code>
                <span>{spec.per_device ? "可按设备覆盖" : "仅全局"}</span>
                {range ? <span>{range}</span> : null}
              </>
            ) : null}
            {spec.secret ? <span>已配置值不回显，留空表示不修改</span> : null}
          </div>
        ) : null}
      </div>
      <div className="flex min-w-0 flex-col items-end gap-1">
        {spec.secret ? (
          <Input
            id={id} type="password" autoComplete="new-password" disabled={disabled}
            value={String(value ?? "")} onChange={(event) => onChange(event.target.value)}
            placeholder="留空不修改" className={height}
          />
        ) : toggle ? (
          <Switch id={id} checked={Boolean(value)} onCheckedChange={onChange} disabled={disabled} aria-label={label} />
        ) : spec.kind === "choice" ? (
          <Select
            value={String(value ?? spec.choices[0] ?? "")} disabled={disabled}
            onValueChange={(next) => onChange(next)}
          >
            <SelectTrigger id={id} className={cn("w-full", height)}>
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectGroup>
                {spec.choices.map((choice) => <SelectItem key={choice} value={choice}>{choice}</SelectItem>)}
              </SelectGroup>
            </SelectContent>
          </Select>
        ) : spec.kind === "int" ? (
          <Input
            id={id} type="number" inputMode="numeric" disabled={disabled}
            min={spec.min ?? undefined} max={spec.max ?? undefined} step={1}
            aria-invalid={Boolean(issue)} aria-describedby={issue ? `${id}-error` : undefined}
            value={String(value ?? "")}
            onChange={(event) => onChange(event.target.value === "" ? "" : Number(event.target.value))}
            className={cn("tnum text-right", height)}
          />
        ) : (
          <Input
            id={id} disabled={disabled} value={String(value ?? "")}
            onChange={(event) => onChange(event.target.value)} className={height}
            placeholder={spec.kind === "optional_str" ? "可留空" : undefined}
          />
        )}
        {issue ? <FieldError id={`${id}-error`}>{issue}</FieldError> : null}
      </div>
    </Field>
  );
}