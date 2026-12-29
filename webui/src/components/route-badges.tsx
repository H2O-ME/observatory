import type { Device } from "@/lib/types";
import { featureRouteOf, type FeatureRouteKind, type RouteBadges } from "@/lib/route";
import { cn } from "@/lib/utils";

/** 功能页工具栏右侧固定显示的真实链路小胶囊（细边框、无彩色填充，悬停看中文详情）。 */
export function FeatureRouteBadge({
  device,
  feature,
  className,
}: {
  device: Device;
  feature: FeatureRouteKind;
  className?: string;
}) {
  const r = featureRouteOf(device, feature);
  if (!r.edge) return null;
  return (
    <span
      title={r.title}
      aria-label={`当前链路 ${r.edge}${r.doh ? " DoH" : ""}${r.ech ? " ECH" : ""}`}
      className={cn(
        "ml-2 inline-flex h-5 shrink-0 cursor-default items-center gap-1.5 rounded-full border border-border bg-muted/40 px-2 align-middle font-sans text-[11px] leading-none font-normal text-muted-foreground select-none",
        className,
      )}
    >
      <span className="font-medium text-foreground/80">{r.edge}</span>
      {r.doh ? <span>DoH</span> : null}
      {r.ech ? <span>ECH</span> : null}
    </span>
  );
}

/** 设备卡片底部一行低调摘要：主链路 + 上传链路。 */
export function CompactRouteBadges({ badges }: { badges: RouteBadges }) {
  if (!badges.mainEdge && !badges.uploadEdge) return null;
  return (
    <span className="inline-flex min-w-0 flex-wrap items-center gap-x-2 gap-y-0.5 font-mono text-[10px] leading-none text-muted-foreground">
      {badges.mainEdge ? (
        <span title={`主连接：${badges.mainEdge}`}>
          {badges.mainEdge}
          {badges.mainDoh ? " DoH" : ""}
          {badges.mainEch ? " ECH" : ""}
        </span>
      ) : null}
      {badges.uploadEdge ? (
        <span title={`上传连接：${badges.uploadEdge}`}>
          {badges.uploadEdge}
          {badges.uploadDoh ? " DoH" : ""}
          {badges.uploadEch ? " ECH" : ""}
        </span>
      ) : null}
    </span>
  );
}
