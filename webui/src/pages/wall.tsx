import { useQuery } from "@tanstack/react-query";
import { Link, useLocation, useNavigate } from "react-router-dom";

import { EmptyBlock, ErrorBlock } from "@/components/async-state";
import { DeviceCard } from "@/components/device-card";
import { PageHeader } from "@/components/page-header";
import { Button, buttonVariants } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { useViewport } from "@/hooks/use-viewport";
import { api, isApiError } from "@/lib/api";
import { isPollMode } from "@/lib/presence";
import type { Device } from "@/lib/types";
import { cn } from "@/lib/utils";
import { useAuth } from "@/store/auth";
import { useLive } from "@/store/live";

// Polling is a transport, not a presence state. A device can match both filters.
const filters: Array<{ id: string; label: string; hint?: string; matches: (device: Device) => boolean }> = [
  { id: "all", label: "全部", matches: () => true },
  { id: "online", label: "在线", matches: (d) => d.presence.state === "online" },
  { id: "degraded", label: "受限", matches: (d) => d.presence.state === "degraded" },
  {
    id: "offline", label: "离线", hint: "含已卸载的设备",
    matches: (d) => d.presence.state === "offline" || d.presence.state === "uninstalled",
  },
  { id: "uninstalling", label: "卸载中", matches: (d) => d.presence.state === "uninstalling" },
  { id: "poll", label: "仅轮询", hint: "按连接方式筛选，可能与其他状态重叠", matches: (d) => isPollMode(d.presence) },
];

export function WallPage() {
  const watch = useViewport() === "watch";
  const connected = useLive((state) => state.connected);
  const admin = useAuth((state) => state.role === "admin");
  const location = useLocation();
  const navigate = useNavigate();
  const active = filters.find((item) => item.id === location.state?.wallFilter) ?? filters[0];
  const changeFilter = (wallFilter: string) => {
    void navigate(location, { replace: true, state: { ...location.state, wallFilter } });
  };

  const { data, isLoading, isError, error, refetch, isFetching } = useQuery({
    queryKey: ["devices"],
    queryFn: api.listDevices,
    refetchInterval: connected ? 20_000 : 8_000,
  });

  const devices = data?.devices ?? [];
  const visible = devices.filter(active.matches);
  const columns = cn(
    "grid min-w-0 grid-cols-1 items-start gap-4 sm:grid-cols-2 xl:grid-cols-3",
    visible.length >= 4 && visible.length !== 6 && "2xl:grid-cols-4",
  );

  return (
    <Tabs value={active.id} onValueChange={(value) => changeFilter(String(value))} className={cn("min-w-0 gap-4", watch && "gap-3")}>
      <PageHeader
        title="设备墙"
        inlineAction
        toolbar={devices.length ? (
          <TabsList aria-label="设备状态与连接方式" className="max-w-full flex-wrap justify-start">
            {filters.map((item) => {
              const count = devices.filter(item.matches).length;
              if (!count && active.id !== item.id && (item.id === "uninstalling" || item.id === "poll")) return null;
              return (
                <TabsTrigger key={item.id} value={item.id} title={item.hint} className="flex-none px-2 sm:px-3">
                  {item.label}<span className="tnum font-normal text-muted-foreground">{count}</span>
                </TabsTrigger>
              );
            })}
          </TabsList>
        ) : undefined}
        description={!connected && data ? "实时连接中断，正在轮询更新" : undefined}
        actions={
          <Button variant="outline" onClick={() => void refetch()} disabled={isFetching} aria-label="刷新设备列表">
            刷新
          </Button>
        }
      />
      {isError ? (
        <ErrorBlock
          message={`${data ? "刷新失败，显示上次结果" : "无法读取设备列表"}：${isApiError(error) ? error.message : "未知错误"}`}
          retryable={!isApiError(error) || error.retryable}
          onRetry={() => void refetch()}
        />
      ) : null}
      {isLoading ? (
        <div className={columns} aria-busy="true" aria-label="正在加载设备">
          {[0, 1, 2].map((index) => (
            <div key={index} className="flex min-w-0 flex-col gap-2">
              <Skeleton className="ratio-16-9 w-full rounded-lg" />
              <Skeleton className="h-4 w-2/3" />
              <Skeleton className="h-4 w-1/3" />
            </div>
          ))}
        </div>
      ) : !data ? null : devices.length === 0 ? (
        <EmptyBlock
          title="还没有受控端"
          description={admin ? "在设置页获取安装程序，在目标机器上运行即可接入控制台。" : "请联系管理员确认设备是否已接入。"}
          action={admin ? (
            <Link to="/settings" className={cn(buttonVariants({ size: "sm" }), "no-underline")}>获取安装程序</Link>
          ) : null}
        />
      ) : (
        <TabsContent value={active.id} className="min-w-0">
          {visible.length ? (
            <div className={columns}>
              {visible.map((device) => (
                <DeviceCard key={device.uid} device={device} variant={watch ? "compact" : "full"} />
              ))}
            </div>
          ) : (
            <EmptyBlock
              title={`当前没有“${active.label}”设备`}
              action={<Button variant="outline" onClick={() => changeFilter("all")}>查看全部</Button>}
            />
          )}
        </TabsContent>
      )}
    </Tabs>
  );
}
