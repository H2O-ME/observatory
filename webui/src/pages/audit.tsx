import { useEffect, useRef, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { ChevronDown, ChevronRight, ChevronUp, RefreshCw } from "lucide-react";

import { EmptyBlock, ErrorBlock, LoadingBlock, Pager } from "@/components/async-state";
import { PageHeader } from "@/components/page-header";
import { Panel } from "@/components/panel";
import { Button } from "@/components/ui/button";
import { Field, FieldError, FieldGroup, FieldLabel } from "@/components/ui/field";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectGroup, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { useViewport } from "@/hooks/use-viewport";
import { api, isApiError } from "@/lib/api";
import { formatDate, formatTime } from "@/lib/format";
import { parseDateTimeLocal } from "@/lib/time-window";
import type { AuditEntry } from "@/lib/types";
import { cn } from "@/lib/utils";
import { canAccessFeature, useAuth } from "@/store/auth";

const PAGE = 50;

/** Keep the labels distinct: each action is an exact match on the server. */
const ACTION_LABEL: Record<string, string> = {
  "auth.login": "登录",
  "auth.login_failed": "登录失败",
  "auth.logout": "登出",
  "auth.totp_enable": "启用二次验证",
  "auth.totp_disable": "关闭二次验证",
  "auth.password_change": "修改密码",
  "settings.update": "更新设置",
  "settings.patch": "修改部分设置",
  "device.update": "更新设备信息",
  "device.patch": "修改部分设备信息",
  "device.create_command": "创建设备命令",
  "command.create": "创建命令",
  "control.grant": "远程控制",
  "control.revoke": "结束控制",
  "device.delete": "删除设备",
  "device.uninstall": "远程卸载",
  "device.enroll": "设备注册",
  "files.op": "文件操作",
  "updates.upload": "上传更新包",
  "package.upload": "上传安装包",
  "package.delete": "删除安装包",
  "install.token_create": "生成安装令牌",
  "install.token_created": "安装令牌已生成",
  "install.token_delete": "撤销安装令牌",
  "backup.retrieve": "取回归档",
  "backup.delete": "删除归档",
};

const ACTION_OPTIONS = [
  { value: "", label: "全部动作" },
  ...Object.entries(ACTION_LABEL).map(([value, label]) => ({ value, label })),
];

function AuditSelect({
  id, label, items, value, onChange, disabled,
}: {
  id: string;
  label: string;
  items: { value: string; label: string }[];
  value: string;
  onChange: (value: string) => void;
  disabled?: boolean;
}) {
  return (
    <Field data-disabled={disabled}>
      <FieldLabel htmlFor={id}>{label}</FieldLabel>
      <Select<string> items={items} value={value} disabled={disabled} onValueChange={(next) => onChange(next ?? "")}>
        <SelectTrigger id={id} aria-label={`按${label}筛选`} className="min-h-11 w-full lg:min-h-9">
          <SelectValue className="min-w-0 truncate" />
        </SelectTrigger>
        <SelectContent align="start" alignItemWithTrigger={false} className="max-w-[calc(100vw-2rem)]">
          <SelectGroup>
            {items.map((item) => (
              <SelectItem key={item.value} value={item.value} className="min-h-11 lg:min-h-8 [&>span]:min-w-0">
                <span className="min-w-0 whitespace-normal [overflow-wrap:anywhere]">{item.label}</span>
              </SelectItem>
            ))}
          </SelectGroup>
        </SelectContent>
      </Select>
    </Field>
  );
}

export function AuditPage() {
  const viewport = useViewport();
  const canListDevices = useAuth((state) => canAccessFeature(state, "wall"));
  const [action, setAction] = useState("");
  const [selectedDevice, setSelectedDevice] = useState("");
  const deviceUid = canListDevices ? selectedDevice : "";
  const [offset, setOffset] = useState(0);
  const [expanded, setExpanded] = useState<number | null>(null);
  const [filtersExpanded, setFiltersExpanded] = useState<boolean | null>(null);
  const filtersOpen = filtersExpanded ?? (viewport === "desktop");
  const [actor, setActor] = useState("");
  const [timeFrom, setTimeFrom] = useState("");
  const [timeTo, setTimeTo] = useState("");
  const resultsRef = useRef<HTMLDivElement>(null);
  const paging = useRef(false);

  const devicesQuery = useQuery({
    queryKey: ["devices"],
    queryFn: api.listDevices,
    enabled: canListDevices,
    staleTime: 60_000,
  });
  const devices = canListDevices ? devicesQuery.data?.devices ?? [] : [];
  const deviceOptions = [
    { value: "", label: "全部设备" },
    ...devices.map((device) => ({
      value: device.uid,
      label: device.name || device.hostname || `未命名设备（${device.uid}）`,
    })),
  ];
  if (deviceUid && !deviceOptions.some((item) => item.value === deviceUid)) {
    deviceOptions.push({ value: deviceUid, label: "已选设备（不在列表中）" });
  }

  const query = useQuery({
    queryKey: ["audit", action, deviceUid, PAGE, offset],
    queryFn: () => api.listAudit({ limit: PAGE, offset, action, deviceUid }),
    refetchInterval: 30_000,
  });

  // Only a deliberate page turn moves the reader, never polling or typing.
  useEffect(() => {
    if (!paging.current || query.isLoading) return;
    paging.current = false;
    resultsRef.current?.focus({ preventScroll: true });
    resultsRef.current?.scrollIntoView({ block: "start", behavior: "auto" });
  }, [offset, query.isLoading]);

  function changePage(next: number) {
    paging.current = true;
    setExpanded(null);
    setOffset(next);
  }

  function changeServerFilters(nextAction: string, nextDevice: string) {
    if (nextAction === action && nextDevice === deviceUid) return;
    paging.current = false;
    setAction(nextAction);
    setSelectedDevice(nextDevice);
    setExpanded(null);
    setOffset(0);
  }

  function clearPageFilters() {
    setActor("");
    setTimeFrom("");
    setTimeTo("");
  }

  const hasServerFilter = Boolean(action || deviceUid);
  const actorText = actor.trim();
  const actorSearch = actorText.toLowerCase();
  const fromMs = parseDateTimeLocal(timeFrom);
  const toMs = parseDateTimeLocal(timeTo);
  const invalidRange = fromMs !== null && toMs !== null && fromMs >= toMs;
  const pageSummary = [
    actorText && `操作者包含“${actorText}”`,
    !invalidRange && timeFrom && `从 ${timeFrom.replace("T", " ")}`,
    !invalidRange && timeTo && `至 ${timeTo.replace("T", " ")}（不含）`,
  ].filter(Boolean).join(" · ");

  // The server paginates first. Local filters never change its offset or total.
  const entries = query.data?.entries ?? [];
  const visible = entries.filter((entry) => {
    if (actorSearch && !(entry.actor || "console").toLowerCase().includes(actorSearch)) return false;
    if (invalidRange) return true;
    return (fromMs === null || entry.ts_ms >= fromMs) && (toMs === null || entry.ts_ms < toMs);
  });
  const groups: Array<{ day: string; items: AuditEntry[] }> = [];
  for (const entry of visible) {
    const day = formatDate(entry.ts_ms);
    const last = groups[groups.length - 1];
    if (last && last.day === day) last.items.push(entry);
    else groups.push({ day, items: [entry] });
  }

  const tap = viewport === "desktop" ? undefined : "min-h-11";
  const clearServerFilters = () => changeServerFilters("", "");

  return (
    <div className="grid w-full min-w-0 grid-cols-1 gap-4">
      <PageHeader
        title="审计日志"
        description="按服务器记录时间倒序排列，时间以本地时区显示。"
        inlineAction
        actions={
          <Button
            size="sm"
            variant="outline"
            className={tap}
            onClick={() => void query.refetch()}
            disabled={query.isFetching}
          >
            <RefreshCw data-icon="inline-start" className={cn(query.isFetching && "animate-spin")} aria-hidden />
            刷新
          </Button>
        }
      />

      <Panel bodyClassName="grid grid-cols-1 gap-4 p-4 sm:p-6">
        <div className="flex min-w-0 flex-wrap items-center justify-between gap-2">
          <div className="flex min-w-0 flex-wrap items-baseline gap-2">
            <h2 className="text-base">服务端筛选</h2>
            {query.data ? <span className="tnum text-xs text-muted-foreground">共 {query.data.total} 条</span> : null}
          </div>
          {hasServerFilter ? (
            <Button size="sm" variant="ghost" className={tap} onClick={clearServerFilters}>
              清除全局条件
            </Button>
          ) : null}
        </div>
        <FieldGroup className={cn("grid gap-4", canListDevices && viewport !== "watch" ? "grid-cols-2" : "grid-cols-1")}>
          <AuditSelect
            id="audit-action"
            label="动作"
            items={ACTION_OPTIONS}
            value={action}
            onChange={(next) => changeServerFilters(next, deviceUid)}
          />
          {canListDevices ? (
            <AuditSelect
              id="audit-device"
              label="设备"
              items={deviceOptions}
              value={deviceUid}
              disabled={!deviceUid && devices.length === 0}
              onChange={(next) => changeServerFilters(action, next)}
            />
          ) : null}
        </FieldGroup>
        {canListDevices && devicesQuery.isError ? (
          <p className="text-xs text-muted-foreground">设备列表暂不可用，仍可阅读审计记录。</p>
        ) : null}

        <div className="flex min-w-0 flex-wrap items-center justify-between gap-2 border-t border-border pt-4">
          <h2 className="text-base">当前页筛选</h2>
          <div className="flex items-center gap-2">
            {actor || timeFrom || timeTo ? (
              <Button size="sm" variant="ghost" className={tap} onClick={clearPageFilters}>
                清除页内条件
              </Button>
            ) : null}
            <Button
              size="sm"
              variant="outline"
              className={tap}
              onClick={() => setFiltersExpanded(!filtersOpen)}
              aria-expanded={filtersOpen}
              aria-controls="audit-page-filters"
              aria-label={filtersOpen ? "收起当前页筛选" : "展开当前页筛选"}
            >
              {filtersOpen ? "收起" : "展开"}
              {filtersOpen ? <ChevronUp data-icon="inline-end" aria-hidden /> : <ChevronDown data-icon="inline-end" aria-hidden />}
            </Button>
          </div>
        </div>
        <div id="audit-page-filters" hidden={!filtersOpen}>
          <FieldGroup className="grid grid-cols-1 gap-4 sm:grid-cols-2 md:grid-cols-[minmax(0,1fr)_minmax(0,1.3fr)_minmax(0,1.3fr)]">
            <Field className="sm:col-span-2 md:col-span-1">
              <FieldLabel htmlFor="audit-actor">操作者</FieldLabel>
              <Input
                id="audit-actor"
                value={actor}
                onChange={(event) => setActor(event.target.value)}
                placeholder="输入名称关键词"
                className={tap}
              />
            </Field>
            {[
              { id: "audit-from", label: "起始时间", value: timeFrom, setValue: setTimeFrom },
              { id: "audit-to", label: "结束时间（不含）", value: timeTo, setValue: setTimeTo },
            ].map(({ id, label, value, setValue }) => (
              <Field key={id} data-invalid={invalidRange}>
                <FieldLabel htmlFor={id}>{label}</FieldLabel>
                <Input
                  id={id}
                  type="datetime-local"
                  value={value}
                  onChange={(event) => setValue(event.target.value)}
                  className={cn("max-w-full px-2", tap)}
                  aria-invalid={invalidRange}
                  aria-describedby={invalidRange ? "audit-time-error" : undefined}
                />
              </Field>
            ))}
          </FieldGroup>
        </div>
        {!filtersOpen && (pageSummary || !invalidRange) ? (
          <p className="min-w-0 text-xs leading-relaxed text-muted-foreground [overflow-wrap:anywhere]">
            {pageSummary ? `已生效：${pageSummary}` : "按操作者和起止时间筛选当前页，翻页后保留条件。"}
          </p>
        ) : null}
        {invalidRange ? (
          <FieldError id="audit-time-error">结束时间必须晚于起始时间，暂未应用时间条件。</FieldError>
        ) : null}
      </Panel>

      <div
        ref={resultsRef}
        tabIndex={-1}
        className={cn("flex min-w-0 flex-wrap items-baseline justify-between gap-2", viewport === "watch" ? "scroll-mt-16" : "scroll-mt-4")}
      >
        <h2 className="text-base">审计记录</h2>
        <span role="status" className="tnum text-xs text-muted-foreground">
          {query.data ? `第 ${Math.floor(offset / PAGE) + 1} 页 · 本页匹配 ${visible.length} / ${entries.length} 条` : null}
        </span>
      </div>

      {query.isError ? (
        <ErrorBlock
          message={isApiError(query.error) ? query.error.message : "无法读取审计日志"}
          retryable
          onRetry={() => void query.refetch()}
        />
      ) : query.isLoading ? (
        <LoadingBlock label="正在读取审计日志…" rows={5} />
      ) : entries.length === 0 ? (
        <EmptyBlock
          title={offset > 0 ? "这一页已没有记录" : hasServerFilter ? "没有符合服务端条件的记录" : "暂无审计记录"}
          description={offset > 0 ? "记录总数已变化，请返回第一页。" : hasServerFilter ? "请调整全局筛选条件。" : "新的操作记录会显示在这里。"}
          action={offset > 0 ? (
            <Button variant="outline" className={tap} onClick={() => changePage(0)}>返回第一页</Button>
          ) : hasServerFilter ? (
            <Button variant="outline" className={tap} onClick={clearServerFilters}>清除全局条件</Button>
          ) : null}
        />
      ) : visible.length === 0 ? (
        <EmptyBlock
          title="当前页没有匹配记录"
          description="请调整操作者或时间范围，也可以保留条件查看其他页。"
          action={<Button variant="outline" className={tap} onClick={clearPageFilters}>查看本页全部记录</Button>}
        />
      ) : (
        <Panel flush>
          {groups.map((group, index) => (
            <div key={group.day} className={cn("min-w-0", index > 0 && "border-t border-border")}>
              <div className="tnum flex items-center justify-between gap-4 bg-muted px-4 py-2 text-xs text-muted-foreground sm:px-6">
                <h3 className="text-xs font-medium">{group.day}</h3>
                <span>{group.items.length} 条</span>
              </div>
              <ul className="divide-y divide-border">
                {group.items.map((entry) => (
                  <AuditRow
                    key={entry.id}
                    entry={entry}
                    open={expanded === entry.id}
                    onToggle={() => setExpanded(expanded === entry.id ? null : entry.id)}
                  />
                ))}
              </ul>
            </div>
          ))}
        </Panel>
      )}

      {query.data && (query.data.total > PAGE || offset > 0) ? (
        <div className={cn(viewport !== "desktop" && "[&_button]:min-h-11")}>
          <Pager total={query.data.total} limit={PAGE} offset={offset} onChange={changePage} busy={query.isFetching} />
        </div>
      ) : null}
    </div>
  );
}

function AuditRow({ entry, open, onToggle }: { entry: AuditEntry; open: boolean; onToggle: () => void }) {
  const hasDetail = Object.keys(entry.detail ?? {}).length > 0;
  const device = entry.device_name || entry.device_uid;
  const detailId = `audit-detail-${entry.id}`;
  const time = formatTime(entry.ts_ms);
  const label = ACTION_LABEL[entry.action] ?? "其他操作";

  return (
    <li className="grid min-w-0 grid-cols-[minmax(0,1fr)_auto] items-center gap-x-3 gap-y-1 px-4 py-3 [overflow-wrap:anywhere] sm:grid-cols-[14rem_minmax(0,1fr)_auto] sm:gap-x-4 sm:px-6">
      <div className="col-start-1 row-start-1 grid min-w-0 grid-cols-[auto_minmax(0,1fr)] items-baseline gap-2 sm:gap-4">
        <span className="tnum text-xs text-muted-foreground">{time}</span>
        <span className="text-sm font-medium">{label}</span>
      </div>
      <div className="col-start-1 col-end-3 row-start-2 min-w-0 text-xs leading-relaxed text-muted-foreground sm:col-start-2 sm:row-start-1">
        <div>{entry.actor || "console"}{device ? ` · ${device}` : ""}</div>
        <div>{entry.ip ? `${entry.ip} · ` : ""}<code className="font-mono">{entry.action}</code></div>
      </div>
      {hasDetail ? (
        <Button
          size="sm"
          variant="ghost"
          className="col-start-2 row-start-1 min-h-11 justify-self-end sm:col-start-3 lg:min-h-8"
          onClick={onToggle}
          aria-expanded={open}
          aria-controls={open ? detailId : undefined}
          aria-label={`${open ? "收起" : "展开"}${time} ${label}详情`}
        >
          详情
          {open ? <ChevronDown data-icon="inline-end" aria-hidden /> : <ChevronRight data-icon="inline-end" aria-hidden />}
        </Button>
      ) : null}
      {open && hasDetail ? (
        <pre id={detailId} className="col-span-full mt-2 min-w-0 rounded-md bg-muted p-3 font-mono text-xs leading-relaxed break-all whitespace-pre-wrap">
          {JSON.stringify(entry.detail, null, 2)}
        </pre>
      ) : null}
    </li>
  );
}
