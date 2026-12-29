/** 受控端上报的连接线路徽标信息（纯展示，不参与在线/路由判定）。 */

import type { Device } from "@/lib/types";

export interface RouteBadges {
  /** 主链路服务商徽标：ESA / Cloudflare / ""（未上报） */
  mainEdge: string;
  /** 主链路载体：ws / poll / "" */
  mainTransport: string;
  /** 主链路是否使用 DoH 解析 */
  mainDoh: boolean;
  /** 上传线路服务商徽标：Cloudflare / ESA / "" */
  uploadEdge: string;
  uploadDoh: boolean;
  uploadEch: boolean;
}

function rec(raw: unknown): Record<string, unknown> {
  return raw && typeof raw === "object" && !Array.isArray(raw) ? (raw as Record<string, unknown>) : {};
}

function str(v: unknown): string {
  return typeof v === "string" ? v.trim() : "";
}

export function routeBadgesOf(device: Device): RouteBadges {
  const goSys = rec(device.go?.sysinfo);
  const hostSys = rec(device.sysinfo);
  const r = Object.keys(rec(goSys.route)).length > 0 ? rec(goSys.route) : rec(hostSys.route);

  const mainEdge = str(r.main_edge);
  const uploadMode = str(r.upload_mode);
  const uploadEdge = str(r.upload_edge) || (uploadMode === "cf-ech" || uploadMode === "cf-tls" ? "Cloudflare" : uploadMode ? "ESA" : "");

  return {
    mainEdge,
    mainTransport: str(r.main_transport),
    mainDoh: r.main_doh === true,
    uploadEdge,
    uploadDoh: r.upload_doh === true,
    uploadEch: r.upload_ech === true,
  };
}
