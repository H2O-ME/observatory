import { useMemo, useState } from "react";
import { Link } from "react-router-dom";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Lock, RotateCcw, Save, TriangleAlert } from "lucide-react";

import { Banner, EmptyBlock, ErrorBlock, LoadingBlock } from "@/components/async-state";
import { MetaChip } from "@/components/page-header";
import { Panel } from "@/components/panel";
import { FeatureRouteBadge } from "@/components/route-badges";
import { Section } from "@/components/section";
import { Badge } from "@/components/ui/badge";
import { Button, buttonVariants } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Spinner } from "@/components/ui/spinner";
import { useViewport } from "@/hooks/use-viewport";
import { api, isApiError } from "@/lib/api";
import type { Device, SettingSpec } from "@/lib/types";
import { cn } from "@/lib/utils";
import { GoFeaturePanel } from "./go-features-panel";

const INHERIT = "__inherit__";

function showValue(value: unknown): string {
  if (value === undefined || value === null || value === "") return "（空）";
  if (typeof value === "boolean") return value ? "开" : "关";
  return String(value);
}

/**
 * Per-device settings.
 *
 * Two different numbers exist for every key and the page shows both:
 *  - 全局默认: the stored global value (`GET /settings` → `values`);
 *  - 本设备有效: the server-computed effective view (`GET /settings/effective/{uid}`).
 * An input left alone means "inherit"; a filled input becomes an override sent
 * through `PATCH /devices/{uid}` (`settings`), which the server stores on the
 * device row and immediately pushes to a connected agent.
 *
 * Server limit (reported as G7): `PATCH /devices/{uid}` can set an override but
 * cannot delete one. The page says so instead of pretending "restore default"
 * works.
 */
export function DeviceSettingsView({ device }: { device: Device }) {
  const queryClient = useQueryClient();
  const viewport = useViewport();
  const touch = viewport !== "desktop";
  const uid = device.uid;
  // Go 伴生行自己没有"归属"可切；go_features 的归属切换在专用面板里做，不再
  // 当成普通文本项渲染。
  const isGoRow = (device.agent_impl || "").toLowerCase() === "go";

  const settingsQuery = useQuery({ queryKey: ["settings"], queryFn: api.getSettings, staleTime: 30_000 });
  const effectiveQuery = useQuery({
    queryKey: ["device-settings", uid],
    queryFn: () => api.getEffectiveSettings(uid),
  });

  const [edits, setEdits] = useState<Record<string, unknown>>({});
  const [busy, setBusy] = useState(false);
  const [message, setMessage] = useState("");
  const [error, setError] = useState("");

  const specs = settingsQuery.data?.specs ?? {};
  const globalValues = settingsQuery.data?.values ?? {};
  const effectiveValues = effectiveQuery.data?.settings ?? {};
  const goFeatures = typeof effectiveValues.go_features === "string" ? effectiveValues.go_features : "";

  const overridable = useMemo(
    () =>
      Object.entries(specs)
        .filter(([key, spec]) => spec.per_device && !spec.secret && key !== "go_features")
        .sort(([a], [b]) => a.localeCompare(b)),
    [specs],
  );
  const globalOnly = useMemo(
    () =>
      Object.entries(specs)
        .filter(([, spec]) => !spec.per_device && !spec.secret)
        .map(([key]) => key)
        .sort(),
    [specs],
  );

  const editCount = Object.keys(edits).length;
  const canSave = !busy && editCount > 0;

  const setEdit = (key: string, value: unknown) => {
    setEdits((current) => {
      const next = { ...current };
      if (value === INHERIT || value === "" || value === undefined) delete next[key];
      else next[key] = value;
      return next;
    });
  };

  const save = async () => {
    const values: Record<string, unknown> = {};
    for (const [key, value] of Object.entries(edits)) {
      const spec = specs[key];
      if (!spec) continue;
      if (spec.kind === "int") {
        if (value === "" || value === null || value === undefined) {
          setError(`${spec.description || key} 不能为空`);
          return;
        }
        const number = Number(value);
        if (!Number.isFinite(number)) {
          setError(`${spec.description || key} 必须是整数`);
          return;
        }
        values[key] = Math.trunc(number);
      } else {
        values[key] = value;
      }
    }
    if (Object.keys(values).length === 0) {
      setMessage("没有需要保存的覆盖");
      return;
    }
    setBusy(true);
    setError("");
    setMessage("");
    try {
      await api.patchDevice(uid, { settings: values });
      setMessage(
        `已保存 ${Object.keys(values).length} 项本设备覆盖；在线受控端会立即收到新配置，离线设备会在重新上线后收到。`,
      );
      setEdits({});
      await refreshDevice();
    } catch (failure) {
      setError(isApiError(failure) ? failure.message : "保存失败");
    } finally {
      setBusy(false);
    }
  };

  const isOverridden = (key: string) =>
    Object.prototype.hasOwnProperty.call(effectiveValues, key) &&
    JSON.stringify(effectiveValues[key]) !== JSON.stringify(globalValues[key]);

  const refreshDevice = async () => {
    await queryClient.invalidateQueries({ queryKey: ["device", uid] });
    await queryClient.invalidateQueries({ queryKey: ["device-settings", uid] });
    await queryClient.invalidateQueries({ queryKey: ["devices"] });
  };

  /** 写回 go_features（空 = 全部回到 Python 版）；失败时保留面板里暂存的选择。 */
  const applyGoFeatures = async (value: string): Promise<boolean> => {
    setBusy(true);
    setError("");
    setMessage("");
    try {
      await api.patchDevice(uid, { settings: { go_features: value } });
      setMessage(
        value
          ? `已更新 Go 伴生受控端的功能归属：${value}。之后的请求按新归属下发。`
          : "已全部回到 Python 版：之后的请求立即由 Python 受控端执行。",
      );
      await refreshDevice();
      return true;
    } catch (failure) {
      setError(isApiError(failure) ? failure.message : "保存失败");
      return false;
    } finally {
      setBusy(false);
    }
  };

  const loadError =
    settingsQuery.isError || effectiveQuery.isError
      ? isApiError(settingsQuery.error)
        ? settingsQuery.error.message
        : isApiError(effectiveQuery.error)
          ? effectiveQuery.error.message
          : "无法读取设备设置"
      : "";
  const loading = settingsQuery.isLoading || effectiveQuery.isLoading;

  return (
    <div className="w-full min-w-0">
      <div className="grid min-w-0 grid-cols-1 gap-4 sm:grid-cols-[minmax(0,1fr)_auto] sm:items-center">
        <div className="min-w-0">
          <h2 className="text-base font-semibold">
            设备设置
            <span className="ml-2 text-xs font-normal text-muted-foreground">链路</span>
            <FeatureRouteBadge device={device} feature="settings" className="font-normal" />
          </h2>
          <p className="mt-1 text-sm leading-relaxed text-muted-foreground">
            仅影响 <span className="break-all font-medium text-foreground">{device.name || uid}</span>。其他设备请查看
            <Link to="/settings" className="ml-1 text-primary underline underline-offset-4">全局设置</Link>。
          </p>
        </div>
        <div className="grid min-w-0 grid-cols-2 gap-2 [&_button]:h-11 lg:[&_button]:h-9">
          <Button
            size="sm"
            variant="outline"
            onClick={() => {
              setEdits({});
              setMessage("已放弃未保存的覆盖");
              setError("");
            }}
            disabled={!canSave}
          >
            <RotateCcw className="size-3.5" />
            放弃修改
          </Button>
          <Button size="sm" disabled={!canSave} onClick={() => void save()}>
            {busy ? <Spinner className="size-4" /> : <Save className="size-4" />}
            保存覆盖{editCount > 0 ? `（${editCount} 项）` : ""}
          </Button>
        </div>
      </div>

      <div className="mt-4 grid min-w-0 grid-cols-1 gap-4">
        {message ? <Banner tone="ok">{message}</Banner> : null}
        {error ? (
          <Banner tone="error" title="保存失败">
            {error}
          </Banner>
        ) : null}

        {loadError ? (
          <ErrorBlock
            message={loadError}
            retryable
            onRetry={() => {
              void settingsQuery.refetch();
              void effectiveQuery.refetch();
            }}
          />
        ) : loading ? (
          <LoadingBlock label="正在读取设置与生效值…" rows={6} />
        ) : (
          <>
            {isGoRow ? null : (
              <GoFeaturePanel device={device} goFeatures={goFeatures} busy={busy} onApply={applyGoFeatures} />
            )}
            <Panel
              title="设备覆盖项"
              hint="留空只会放弃本次编辑，不会删除已保存的覆盖。"
              actions={<MetaChip className="tnum">{overridable.length} 项</MetaChip>}
              bodyClassName="grid min-w-0 grid-cols-1 gap-4 px-4 pt-1 pb-4 sm:px-6 sm:pb-6"
            >
              {overridable.length === 0 ? (
                <div>
                  <EmptyBlock
                    title="没有可按设备覆盖的设置"
                    description="服务端当前没有声明 per_device 的设置键；全部配置都在全局设置页维护。"
                    action={
                      <Link
                        to="/settings"
                        className={cn(buttonVariants({ variant: "outline", size: "sm" }), "no-underline")}
                      >
                        打开全局设置
                      </Link>
                    }
                  />
                </div>
              ) : (
                <div className="grid min-w-0 grid-cols-1">
                  {overridable.map(([key, spec]) => (
                    <DeviceSettingRow
                      key={key}
                      name={key}
                      spec={spec}
                      globalValue={globalValues[key]}
                      effectiveValue={effectiveValues[key]}
                      overridden={isOverridden(key)}
                      editValue={edits[key]}
                      touch={touch}
                      onChange={(value) => setEdit(key, value)}
                      onFillGlobal={() => {
                        const value = globalValues[key];
                        if (spec.kind === "bool") setEdit(key, value ? "true" : "false");
                        else setEdit(key, typeof value === "number" ? value : String(value ?? ""));
                      }}
                    />
                  ))}
                </div>
              )}
            </Panel>

            <Section
              title="只支持全局的设置"
              hint={`${globalOnly.length} 项只能在设置页修改`}
              icon={Lock}
              tone="quiet"
            >
              <div className="flex min-w-0 flex-wrap gap-1.5">
                {globalOnly.length === 0 ? (
                  <p className="text-xs text-muted-foreground">—</p>
                ) : (
                  globalOnly.map((key) => (
                    <span
                      key={key}
                      className="min-w-0 break-all rounded-sm border border-border bg-card px-2 py-1 font-mono text-xs leading-relaxed text-muted-foreground"
                    >
                      {key}
                    </span>
                  ))
                )}
              </div>
            </Section>

            <Section title="已知限制" icon={TriangleAlert} tone="warn">
              <p className="text-xs leading-relaxed text-muted-foreground">
                服务端只支持写入/覆盖，暂不支持删除某条覆盖。要回到全局行为，可点该行的“填全局值”再保存（会留下一条与全局相同的覆盖）。
              </p>
            </Section>
          </>
        )}
      </div>
    </div>
  );
}

function DeviceSettingRow({
  name,
  spec,
  globalValue,
  effectiveValue,
  overridden,
  editValue,
  touch,
  onChange,
  onFillGlobal,
}: {
  name: string;
  spec: SettingSpec;
  globalValue: unknown;
  effectiveValue: unknown;
  overridden: boolean;
  editValue: unknown;
  touch: boolean;
  onChange: (value: unknown) => void;
  onFillGlobal: () => void;
}) {
  const id = `device-setting-${name}`;
  const effectiveText = showValue(effectiveValue);
  const draftLabel = editValue === undefined
    ? "保持现有设置"
    : `覆盖为：${spec.kind === "bool" ? (editValue === "true" ? "开" : "关") : String(editValue)}`;

  return (
    <div className="grid min-w-0 gap-3 border-b border-border-soft py-4 first:pt-0 last:border-b-0 last:pb-0 md:grid-cols-[minmax(0,1fr)_minmax(0,18rem)] md:items-center md:gap-4">
      <div className="min-w-0">
        <div className="flex min-w-0 flex-wrap items-center gap-2">
          <label htmlFor={id} className="min-w-0 text-sm font-medium">{spec.description || name}</label>
          {editValue !== undefined ? (
            <Badge variant="warning">未保存</Badge>
          ) : (
            <Badge variant={overridden ? "outline" : "neutral"}>{overridden ? "与全局不同" : "与全局一致"}</Badge>
          )}
        </div>
        {spec.description && <p className="mt-1 break-all font-mono text-xs text-muted-foreground">{name}</p>}
        <dl className="tnum mt-2 flex min-w-0 flex-wrap gap-x-4 gap-y-1 text-sm">
          <div className="min-w-0"><dt className="inline text-muted-foreground">全局 </dt><dd className="inline">{showValue(globalValue)}</dd></div>
          <div className="min-w-0"><dt className="inline text-muted-foreground">当前生效 </dt><dd className="inline font-medium">{effectiveText}</dd></div>
          {spec.kind === "int" && (spec.min !== null || spec.max !== null) && (
            <div><dt className="inline text-muted-foreground">范围 </dt><dd className="inline">{spec.min ?? "—"} 至 {spec.max ?? "—"}</dd></div>
          )}
        </dl>
      </div>

      <div className="grid min-w-0 grid-cols-[minmax(0,1fr)_auto] items-center gap-1.5">
        {spec.kind === "bool" ? (
          <Select
            value={editValue === undefined ? INHERIT : String(editValue)}
            onValueChange={(value) => onChange(String(value) === INHERIT ? INHERIT : String(value))}
          >
            <SelectTrigger id={id} size="sm" className={cn("w-full min-w-0", touch && "min-h-11")}>
              <SelectValue className="min-w-0 truncate">{draftLabel}</SelectValue>
            </SelectTrigger>
            <SelectContent>
              <SelectItem value={INHERIT}>保持现有设置</SelectItem>
              <SelectItem value="true">覆盖为：开</SelectItem>
              <SelectItem value="false">覆盖为：关</SelectItem>
            </SelectContent>
          </Select>
        ) : spec.kind === "choice" ? (
          <Select
            value={editValue === undefined ? INHERIT : String(editValue)}
            onValueChange={(value) => onChange(String(value) === INHERIT ? INHERIT : String(value))}
          >
            <SelectTrigger id={id} size="sm" className={cn("w-full min-w-0", touch && "min-h-11")}>
              <SelectValue className="min-w-0 truncate">{draftLabel}</SelectValue>
            </SelectTrigger>
            <SelectContent>
              <SelectItem value={INHERIT}>保持现有设置</SelectItem>
              {spec.choices.map((choice) => (
                <SelectItem key={choice} value={choice}>
                  覆盖为：{choice}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        ) : (
          <Input
            id={id}
            type={spec.kind === "int" ? "number" : "text"}
            inputMode={spec.kind === "int" ? "numeric" : undefined}
            value={editValue === undefined ? "" : String(editValue)}
            placeholder={`当前：${effectiveText}`}
            onChange={(event) =>
              onChange(
                event.target.value === ""
                  ? INHERIT
                  : spec.kind === "int"
                    ? Number(event.target.value)
                    : event.target.value,
              )
            }
            className={cn(touch && "h-11")}
          />
        )}
        <Button
          size="sm"
          variant="outline"
          className={cn("shrink-0", touch && "h-11")}
          title="填入全局默认值（保存后成为覆盖）"
          aria-label={`填入 ${name} 的全局默认值`}
          onClick={onFillGlobal}
        >
          填全局值
        </Button>
      </div>
    </div>
  );
}
