import { useEffect, useMemo, useState } from "react";
import { Link } from "react-router-dom";
import { RotateCcw, Save } from "lucide-react";

import { Banner, EmptyBlock } from "@/components/async-state";
import { MetaChip } from "@/components/page-header";
import { Panel } from "@/components/panel";
import { Button, buttonVariants } from "@/components/ui/button";
import { Spinner } from "@/components/ui/spinner";
import { useViewport } from "@/hooks/use-viewport";
import type { Device } from "@/lib/types";
import { cn } from "@/lib/utils";

/**
 * 渲染顺序与中文名。"此刻能否交给 Go"不在这里推导：服务端在主机卡片的
 * `go.features` 里给出（与下发时的执行者判定同源），本组件只渲染结果。
 */
const GO_FEATURES: { key: string; label: string; hint: string }[] = [
  { key: "exec", label: "命令执行", hint: "exec 命令通道" },
  { key: "files", label: "文件管理", hint: "浏览、读写与传输" },
  { key: "screenshot", label: "截图", hint: "即时截图命令" },
  { key: "timeline", label: "时间线采集", hint: "周期采屏与帧上传" },
  { key: "control", label: "实时控制", hint: "控制画面与输入注入" },
  { key: "lifecycle", label: "系统与生命周期", hint: "系统信息、日志尾部、重载配置、重启/关机/重启服务" },
  { key: "update", label: "自动更新", hint: "受控端自更新（Go 安装包线）" },
  { key: "uninstall", label: "远程卸载", hint: "远程卸载命令（只卸载执行端自身）" },
];

function parseFeatures(raw: unknown): Set<string> {
  const text = typeof raw === "string" ? raw : "";
  return new Set(
    text
      .split(/[\s,;]+/)
      .map((item) => item.trim().toLowerCase())
      .filter(Boolean),
  );
}

function sameSet(a: Set<string>, b: Set<string>): boolean {
  return a.size === b.size && [...a].every((item) => b.has(item));
}

/** 两边各有多少项不一样（保存按钮上的变更数）。 */
function diffCount(a: Set<string>, b: Set<string>): number {
  let count = 0;
  for (const key of a) if (!b.has(key)) count++;
  for (const key of b) if (!a.has(key)) count++;
  return count;
}

const CARRIER_LABEL: Record<string, string> = { ws: "WebSocket 链路", poll: "轮询链路" };

/**
 * Go 伴生受控端的功能归属面板（并存灰度的切换入口）。
 *
 * 每个功能在 Python 版与 Go 版之间二选一：选择先暂存，点「保存归属」才写回
 * 设备设置 `go_features`；「全部回到 Python 版」立即写回空值——救回不需要再
 * 等一次保存确认。
 */
export function GoFeaturePanel({
  device,
  goFeatures,
  busy,
  onApply,
}: {
  device: Device;
  /** 当前生效的 go_features（空 = 全部由 Python 版执行）。 */
  goFeatures: string;
  busy: boolean;
  /** 写回 go_features；返回是否成功（失败时保留暂存的选择）。 */
  onApply: (goFeatures: string) => Promise<boolean>;
}) {
  const viewport = useViewport();
  const touch = viewport !== "desktop";
  const companion = device.go;
  // 当前归属以主机卡片 go.owned 为准（go_features 不出现在任何设置视图里）；
  // 旧版服务端没有这个字段时退回生效设置里的字符串。
  const ownedKey = companion?.owned ? companion.owned.join(",") : "";
  const current = useMemo(
    () => (ownedKey ? new Set(ownedKey.split(",").map((item) => item.trim().toLowerCase())) : parseFeatures(goFeatures)),
    [ownedKey, goFeatures],
  );
  const [draft, setDraft] = useState<Set<string> | null>(null);
  // 生效值变了（保存成功后刷新、或别处改过）：暂存的选择作废，以生效值为准。
  useEffect(() => setDraft(null), [ownedKey, goFeatures]);

  const selected = draft ?? current;
  const changed = diffCount(current, selected);
  const readiness = companion?.features ?? {};

  const choose = (key: string, owner: "python" | "go") => {
    if (owner === "go" && readiness[key] !== true && !current.has(key)) return;
    const next = new Set(selected);
    if (owner === "go") next.add(key);
    else next.delete(key);
    setDraft(sameSet(next, current) ? null : next);
  };

  const apply = async (next: Set<string>) => {
    const ok = await onApply([...next].join(","));
    if (ok) setDraft(null);
  };

  if (!companion) {
    return (
      <Panel
        title="Go 伴生受控端"
        hint="Python 与 Go 受控端同机并存时，在这里逐个功能灰度切换"
        className="min-w-0"
      >
        <EmptyBlock
          title="这台设备还没有安装 Go 伴生受控端"
          description="Go 受控端只经命令通道对选中的设备手动部署，不随安装程序推送。"
          action={
            <Link to="/updates" className={cn(buttonVariants({ variant: "outline", size: "sm" }), "no-underline")}>
              到更新页灰度部署
            </Link>
          }
        />
      </Panel>
    );
  }

  const online = companion.state === "online";
  const autoTakeover =
    online &&
    (companion.python_state === "offline" ||
      companion.python_state === "uninstalled" ||
      device.presence.python_offline === true);
  // 生效值里出现但列表没有的功能（服务端新增）：原样列出，避免保存时被悄悄丢掉。
  const known = new Set(GO_FEATURES.map((feature) => feature.key));
  const rows = [
    ...GO_FEATURES,
    ...[...selected].filter((key) => !known.has(key)).map((key) => ({ key, label: key, hint: "" })),
  ];

  return (
    <Panel
      title="Go 伴生受控端"
      hint="按功能分别指定执行端。选择会暂存，保存归属后生效。"
      bodyClassName="px-4 pt-1 pb-4 sm:px-6 sm:pb-6"
      actions={<MetaChip tone={online ? "ok" : "default"}>{online ? "在线" : "离线"}</MetaChip>}
    >
      <div className="grid min-w-0 grid-cols-1 gap-4">
        <div className="min-w-0">
          <p className="tnum flex flex-wrap gap-x-4 gap-y-1 text-sm">
            <span className="min-w-0 break-all font-mono">{companion.uid}</span>
            <span>v{companion.agent_version || "?"}</span>
            {companion.transport && <span>{CARRIER_LABEL[companion.transport] ?? companion.transport}</span>}
          </p>
          <p className="mt-2 text-sm leading-relaxed text-muted-foreground">
            Go 离线或功能未就绪时，请求由 Python 处理。已发给 Go 的请求失败后不会在 Python 上重试。
          </p>
        </div>
        <Banner tone="warn" title="切换实时控制归属会立即结束当前会话">
          “全部回到 Python 版”会立即生效，不需要再点保存。
        </Banner>
        {autoTakeover ? (
          <Banner tone="info" title="Go 正在自动接管">
            Python 端{companion.python_state === "uninstalled" ? "已卸载" : "未运行"}，当前可用的功能由 Go 端处理。下方显示的是配置归属。
          </Banner>
        ) : null}

        <div className="grid min-w-0">
          {rows.map((feature) => {
            const owned = selected.has(feature.key);
            const canGo = readiness[feature.key] === true || current.has(feature.key);
            return (
              <div
                key={feature.key}
                className="grid min-w-0 gap-2 border-b border-border-soft py-4 first:pt-0 last:border-b-0 last:pb-0 sm:grid-cols-[minmax(0,1fr)_auto] sm:items-center sm:gap-4"
              >
                <div className="min-w-0">
                  <p className="flex flex-wrap items-center gap-2 text-sm leading-snug font-medium text-foreground">
                    <span>{feature.label}</span>
                    {autoTakeover && !owned && readiness[feature.key] === true ? (
                      <MetaChip tone="ok" className="shrink-0">
                        Go 自动接管中
                      </MetaChip>
                    ) : null}
                  </p>
                  {feature.hint ? <p className="mt-1 text-sm leading-relaxed text-muted-foreground">{feature.hint}</p> : null}
                  {!canGo && <p className="mt-1 text-xs text-muted-foreground">Go 端尚未就绪，暂不可选。</p>}
                </div>
                <OwnerSwitch
                  label={feature.label}
                  value={owned ? "go" : "python"}
                  goDisabled={!canGo}
                  goTitle={
                    canGo
                      ? "由 Go 伴生受控端执行"
                      : "Go 伴生当前接不了这个功能（离线、版本过低或尚未实现），会留在 Python 版"
                  }
                  disabled={busy}
                  touch={touch}
                  onChange={(owner) => choose(feature.key, owner)}
                />
              </div>
            );
          })}
        </div>

        <div className="grid min-w-0 grid-cols-1 gap-2 sm:flex sm:flex-wrap sm:justify-end [&_button]:h-11 lg:[&_button]:h-9">
          <Button
            size="sm"
            variant="outline"
            disabled={busy || (current.size === 0 && draft === null)}
            onClick={() => void apply(new Set())}
          >
            <RotateCcw className="size-3.5" />
            全部回到 Python 版
          </Button>
          <Button size="sm" disabled={busy || draft === null || changed === 0} onClick={() => void apply(selected)}>
            {busy ? <Spinner className="size-4" /> : <Save className="size-4" />}
            保存归属{changed > 0 ? `（${changed} 项变更）` : ""}
          </Button>
        </div>
      </div>
    </Panel>
  );
}

function OwnerSwitch({
  label,
  value,
  goDisabled,
  goTitle,
  disabled,
  touch,
  onChange,
}: {
  label: string;
  value: "python" | "go";
  goDisabled: boolean;
  goTitle: string;
  disabled: boolean;
  touch: boolean;
  onChange: (owner: "python" | "go") => void;
}) {
  return (
    <div
      role="radiogroup"
      aria-label={`${label}由谁执行`}
      className={cn(
        "inline-flex items-center rounded-md border border-border bg-card p-0.5",
        touch ? "min-h-11 w-full" : "min-h-9",
      )}
    >
      {(["python", "go"] as const).map((owner) => {
        const text = owner === "python" ? "Python 版" : "Go 版";
        const blocked = disabled || (owner === "go" && goDisabled);
        return (
          <button
            key={owner}
            type="button"
            role="radio"
            aria-checked={value === owner}
            disabled={blocked}
            title={owner === "go" ? goTitle : "由 Python 受控端执行"}
            onClick={() => onChange(owner)}
            className={cn(
              "rounded-sm px-3 text-xs font-medium transition-colors disabled:cursor-not-allowed disabled:opacity-50",
              touch ? "min-h-10 flex-1" : "min-h-8",
              value === owner ? "bg-foreground text-background" : "text-muted-foreground hover:text-foreground",
            )}
          >
            {text}
          </button>
        );
      })}
    </div>
  );
}
