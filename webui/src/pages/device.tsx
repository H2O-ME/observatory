import { Link, useNavigate, useParams } from "react-router-dom";
import { useQuery } from "@tanstack/react-query";
import { ChevronLeft } from "lucide-react";

import { ErrorBlock } from "@/components/async-state";
import { DeviceHero } from "@/pages/device/device-hero";
import { CommandsView } from "@/pages/device/commands-view";
import { FilesView } from "@/pages/device/files-view";
import { LiveView } from "@/pages/device/live-view";
import { OverviewView } from "@/pages/device/overview-view";
import { DeviceSettingsView } from "@/pages/device/settings-view";
import { TimelineView } from "@/pages/device/timeline-view";
import { Skeleton } from "@/components/ui/skeleton";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { api, isApiError } from "@/lib/api";
import { useViewport } from "@/hooks/use-viewport";
import { useLive } from "@/store/live";
import { cn } from "@/lib/utils";

const TABS = [
  { value: "overview", label: "概览" },
  { value: "live", label: "实时" },
  { value: "timeline", label: "时间线" },
  { value: "files", label: "文件" },
  { value: "commands", label: "命令" },
  { value: "settings", label: "设置" },
] as const;

type TabValue = (typeof TABS)[number]["value"];

function isTabValue(value: string): value is TabValue {
  return TABS.some((tab) => tab.value === value);
}

/**
 * Device shell: identity, telemetry and a responsive six-tab navigation.
 *
 * The active tab lives in the URL (`/device/:uid/<tab>`), so a link to the live
 * view stays a link to the live view after a reload. The 0.2.x URLs (`/` and
 * `/devices/:uid`) are served by the same component.
 */
export function DevicePage() {
  const params = useParams();
  const uid = params.uid ?? "";
  const splat = params["*"] ?? "";
  const requestedTab = splat.split("/")[0] ?? "";
  const tab: TabValue = isTabValue(requestedTab) ? requestedTab : "overview";
  const navigate = useNavigate();
  const viewport = useViewport();
  const connected = useLive((state) => state.connected);
  const watch = viewport === "watch";

  const query = useQuery({
    queryKey: ["device", uid],
    queryFn: () => api.getDevice(uid),
    enabled: Boolean(uid),
    refetchInterval: connected ? 10_000 : 4_000,
  });

  const device = query.data?.device;
  const desktop = viewport === "desktop";
  const fileWorkspace = desktop && tab === "files";

  const selectTab = (value: string) => {
    const next: TabValue = isTabValue(value) ? value : "overview";
    navigate(`/device/${encodeURIComponent(uid)}/${next}`);
  };

  if (query.isError && !device) {
    return (
      <div className="grid min-w-0 gap-4 [overflow-wrap:anywhere]">
        <Link
          to="/wall"
          className="inline-flex min-h-11 items-center text-xs text-muted-foreground no-underline hover:text-foreground"
        >
          <ChevronLeft className="mr-1 size-4" aria-hidden />
          返回设备墙
        </Link>
        <ErrorBlock
          message={`无法读取设备：${isApiError(query.error) ? query.error.message : "未知错误"}`}
        />
      </div>
    );
  }

  if (!device) {
    return (
      <div className="grid min-w-0 gap-4" aria-busy="true" aria-label="正在读取设备信息">
        <div className="flex min-w-0 items-start gap-3">
          <Skeleton className="size-9 shrink-0 rounded-md" />
          <div className="grid min-w-0 flex-1 gap-2">
            <Skeleton className="h-7 w-2/3 max-w-56" />
            <Skeleton className="h-4 w-full max-w-72" />
          </div>
        </div>
        {desktop ? <Skeleton className="h-28 w-full rounded-2xl" /> : null}
        <Skeleton className="h-24 w-full rounded-md sm:h-11" />
        <Skeleton className="h-64 w-full rounded-2xl" />
      </div>
    );
  }

  return (
    <div className={cn(
      "grid min-w-0 grid-cols-1 gap-4 [overflow-wrap:anywhere]",
      fileWorkspace && "h-full min-h-[26rem] grid-rows-[auto_minmax(0,1fr)]",
    )}>
      <DeviceHero device={device} isFetching={query.isFetching} onRefresh={() => void query.refetch()} />

      <Tabs
        value={tab}
        onValueChange={selectTab}
        className={cn("min-h-0 min-w-0 gap-4", fileWorkspace && "flex-1")}
      >
        <TabsList
          aria-label="设备管理"
          variant={desktop ? "line" : "default"}
          className={cn(
            "w-full min-w-0 group-data-[orientation=horizontal]/tabs:h-auto",
            desktop ? "justify-start" : "grid grid-cols-3 gap-1 p-1 sm:grid-cols-6",
          )}
        >
          {TABS.map(({ value, label }) => (
            <TabsTrigger
              key={value}
              value={value}
              className={cn(
                "h-auto min-w-0 data-active:font-semibold",
                desktop ? "min-h-9 flex-none" : "min-h-11 px-1",
                watch && "text-xs",
              )}
            >
              {label}
            </TabsTrigger>
          ))}
        </TabsList>

        <TabsContent value="overview">
          <OverviewView device={device} onRefresh={() => void query.refetch()} />
        </TabsContent>
        {/* keepMounted: switching tabs used to unmount these views — a live
            control session was silently revoked, a file transfer aborted, a
            journal page position lost. Cheap views (overview/timeline/settings)
            still unmount to stop their timers. */}
        <TabsContent value="live" keepMounted>
          <LiveView device={device} />
        </TabsContent>
        <TabsContent value="timeline">
          <TimelineView device={device} />
        </TabsContent>
        <TabsContent
          value="files"
          keepMounted
          className={cn(fileWorkspace && "h-full min-h-0 overflow-hidden")}
        >
          {/* key=uid：/device/:uid/* 切设备不重挂载，路径/搜索/页码等本地状态会串设备 */}
          <FilesView key={device.uid} device={device} />
        </TabsContent>
        <TabsContent value="commands" keepMounted>
          <CommandsView key={device.uid} device={device} />
        </TabsContent>
        <TabsContent value="settings">
          <DeviceSettingsView device={device} />
        </TabsContent>
      </Tabs>
    </div>
  );
}
