import { Banner } from "@/components/async-state";
import { PageHeader } from "@/components/page-header";
import { StatusBadge } from "@/components/status-badge";
import { Button } from "@/components/ui/button";
import { formatAge, formatDateTime } from "@/lib/format";
import type { Device } from "@/lib/types";

interface Props {
  device: Device;
  isFetching: boolean;
  onRefresh: () => void;
}

export function DeviceHero({ device, isFetching, onRefresh }: Props) {
  const reason = device.presence.state !== "online" ? device.presence.reason : "";
  return (
    <div className="grid min-w-0 grid-cols-1 gap-3">
      <PageHeader
        backTo="/wall"
        backLabel="返回设备墙"
        inlineAction
        title={
          <span className="flex min-w-0 flex-wrap items-center gap-2">
            <span className="min-w-0 [overflow-wrap:anywhere]">{device.name || device.hostname || device.uid}</span>
            <StatusBadge presence={device.presence} compact />
          </span>
        }
        actions={
          <>
            <span className="tnum hidden text-sm text-muted-foreground sm:inline" title={formatDateTime(device.last_seen_ms)}>
              最近上报 {formatAge(device.presence.age_ms)}
            </span>
            <Button variant="outline" onClick={onRefresh} aria-label="刷新设备信息" aria-busy={isFetching} disabled={isFetching}>
              刷新
            </Button>
          </>
        }
      />
      {reason ? <Banner tone="warn">{reason}</Banner> : null}
    </div>
  );
}
