import { Link } from "react-router-dom";

import { FrameView } from "@/components/frame-view";
import { StatusBadge } from "@/components/status-badge";
import { formatAge } from "@/lib/format";
import { isPollMode } from "@/lib/presence";
import { routeBadgesOf } from "@/lib/route";
import { CompactRouteBadges } from "@/components/route-badges";
import type { Device } from "@/lib/types";
import { cn } from "@/lib/utils";

const GO_STATE_LABEL: Record<string, string> = {
  online: "在线",
  degraded: "受限",
  offline: "离线",
  uninstalling: "卸载中",
  uninstalled: "已卸载",
};

/** 当前生效的受控端实现（go / py+go）。 */
export function goBadge(device: Device): { label: string; title: string } | null {
  const companion = device.go;
  const isGoImpl = (device.agent_impl || "").toLowerCase() === "go" || device.presence.python_offline;
  if (companion) {
    const state = GO_STATE_LABEL[companion.state] ?? companion.state;
    const pyState = companion.python_state || (device.presence.python_offline ? "offline" : "online");
    if (isGoImpl && (pyState === "offline" || pyState === "uninstalled")) {
      return {
        label: "go",
        title: `当前由 Go 受控端独立运行 v${device.agent_version || companion.agent_version || "?"}（Python 端未运行）`,
      };
    }
    return {
      label: isGoImpl ? "go" : "py+go",
      title: `Python+Go 并存：Python ${pyState === "online" ? "在线" : pyState === "degraded" ? "受限" : "离线"}，Go ${state} (v${companion.agent_version || "?"})`,
    };
  }
  if (isGoImpl) {
    return { label: "go", title: "Go 受控端（独立运行）" };
  }
  return null;
}

interface Props {
  device: Device;
  variant?: "full" | "compact";
}

/** Keep the thumbnail unobstructed. Only surface resource pressure on the wall. */
export function DeviceCard({ device, variant = "full" }: Props) {
  const name = device.name || device.hostname || device.uid;
  const offline = device.presence.state === "offline" || device.presence.state === "uninstalled";
  const go = goBadge(device);
  const version = [go?.label, device.agent_version && `v${device.agent_version}`].filter(Boolean).join(" ");
  const cpu = device.sysinfo.cpu_percent;
  const memory = device.sysinfo.mem_percent;
  const pressure = !offline && variant === "full" ? [
    typeof cpu === "number" && Number.isFinite(cpu) && cpu >= 90 && `CPU ${cpu.toFixed(0)}%`,
    typeof memory === "number" && Number.isFinite(memory) && memory >= 90 && `内存 ${memory.toFixed(0)}%`,
  ].filter(Boolean).join(" · ") : "";
  const detail = [isPollMode(device.presence) && "仅轮询", pressure || version].filter(Boolean).join(" · ");
  const route = routeBadgesOf(device);

  return (
    <Link
      to={`/device/${encodeURIComponent(device.uid)}`}
      className="group block min-w-0 rounded-lg no-underline"
    >
      <div className={cn(
        "frame-stage ratio-16-9 w-full overflow-hidden rounded-lg border border-border transition-colors group-hover:border-border-strong",
        offline && "opacity-75",
      )}>
        <div className="absolute-fill">
          <FrameView uid={device.uid} frameId={device.latest_frame_id} variant="thumb" alt="" />
        </div>
      </div>
      <div className="mt-2 flex min-w-0 items-center justify-between gap-2">
        <span className="truncate text-sm font-medium" title={name}>{name}</span>
        <StatusBadge presence={device.presence} compact />
      </div>
      <div className="tnum mt-0.5 flex min-w-0 items-center justify-between gap-2 text-xs text-muted-foreground">
        <span className="shrink-0">{formatAge(device.presence.age_ms)}</span>
        <span className={cn("truncate", pressure && "text-warning")} title={go?.title || version}>
          <CompactRouteBadges badges={route} />{detail}
        </span>
      </div>
    </Link>
  );
}
