import { Badge } from "@/components/ui/badge";
import type { RouteBadges } from "@/lib/route";
import { cn } from "@/lib/utils";

function edgeVariant(edge: string): "neutral" | "secondary" {
  return edge === "Cloudflare" ? "secondary" : "neutral";
}

/** 紧凑线路徽标组：ESA / Cloudflare + DoH + ECH（按受控端实际连接渲染）。 */
export function RouteBadgeRow({
  edge,
  doh,
  ech,
  extra,
  className,
}: {
  edge: string;
  doh?: boolean;
  ech?: boolean;
  extra?: string;
  className?: string;
}) {
  if (!edge) return null;
  return (
    <span className={cn("inline-flex flex-wrap items-center gap-1", className)}>
      <Badge variant={edgeVariant(edge)} className="h-5 px-1.5 text-[11px] font-medium">
        {edge}
      </Badge>
      {doh ? (
        <Badge variant="outline" className="h-5 px-1.5 text-[11px]">
          DoH
        </Badge>
      ) : null}
      {ech ? (
        <Badge variant="outline" className="h-5 px-1.5 text-[11px]">
          ECH
        </Badge>
      ) : null}
      {extra ? <span className="text-xs text-muted-foreground">{extra}</span> : null}
    </span>
  );
}

/** 卡片底部一行展示：主链路徽标 + 上传徽标。 */
export function CompactRouteBadges({ badges }: { badges: RouteBadges }) {
  if (!badges.mainEdge && !badges.uploadEdge) return null;
  const mainLabel = badges.mainEdge || "—";
  const uploadLabel = badges.uploadEdge || "—";
  return (
    <span className="inline-flex min-w-0 flex-wrap items-center gap-1">
      <Badge variant={edgeVariant(badges.mainEdge)} className="h-4.5 px-1.5 text-[10px] font-medium">
        {mainLabel}
      </Badge>
      {badges.mainDoh ? (
        <Badge variant="outline" className="h-4.5 px-1 text-[10px]">
          DoH
        </Badge>
      ) : null}
      <span className="text-[10px] text-muted-foreground">/</span>
      <Badge variant={edgeVariant(badges.uploadEdge)} className="h-4.5 px-1.5 text-[10px] font-medium">
        {uploadLabel}
      </Badge>
      {badges.uploadDoh ? (
        <Badge variant="outline" className="h-4.5 px-1 text-[10px]">
          DoH
        </Badge>
      ) : null}
      {badges.uploadEch ? (
        <Badge variant="outline" className="h-4.5 px-1 text-[10px]">
          ECH
        </Badge>
      ) : null}
    </span>
  );
}
