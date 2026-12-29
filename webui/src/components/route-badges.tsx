import type { Device } from "@/lib/types";
import { featureRouteOf, type FeatureRouteKind, type RouteBadges } from "@/lib/route";
import { cn } from "@/lib/utils";

/** 功能页工具栏内嵌的真实链路指示（按该功能实际执行端与通道取证据）。 */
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
  return <QuietRouteBadge edge={r.edge} doh={r.doh} ech={r.ech} title={r.title} className={className} />;
}

/**
 * 极低调线路徽标：无边框、无底色、10px 浅灰纯小字，紧跟在工具栏/标题行末尾。
 * 只渲染真实证据（edge 为空即不渲染），组合完全自由（如 `ESA DoH` / `Cloudflare DoH ECH`）。
 */
export function QuietRouteBadge({
  edge,
  doh,
  ech,
  title,
  className,
}: {
  edge: string;
  doh?: boolean;
  ech?: boolean;
  title?: string;
  className?: string;
}) {
  if (!edge) return null;
  return (
    <span
      title={title || `当前连接：${edge}`}
      aria-label={`当前链路 ${edge}${doh ? " DoH" : ""}${ech ? " ECH" : ""}`}
      className={cn("ml-1.5 inline-flex shrink-0 items-center gap-1 font-mono text-[10px] leading-none text-faint select-none", className)}
    >
      <span>{edge}</span>
      {doh ? <span>DoH</span> : null}
      {ech ? <span>ECH</span> : null}
    </span>
  );
}

/** 设备卡片底部一行低调摘要：主链路 + 上传链路（全是无底色小灰字）。 */
export function CompactRouteBadges({ badges }: { badges: RouteBadges }) {
  if (!badges.mainEdge && !badges.uploadEdge) return null;
  return (
    <span className="inline-flex min-w-0 flex-wrap items-center gap-x-2 gap-y-0.5 font-mono text-[10px] leading-none text-faint">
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
