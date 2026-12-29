/** 受控端上报的连接线路证据（纯展示，绝不按配置/域名/后缀推测）。 */

import type { Device } from "@/lib/types";

export interface RouteBadges {
  mainEdge: string;
  mainTransport: string;
  mainDoh: boolean;
  mainEch: boolean;
  uploadEdge: string;
  uploadDoh: boolean;
  uploadEch: boolean;
}

/** 功能页视角：该功能在受控端实际走哪条链路。 */
export type FeatureRouteKind = "files" | "timeline" | "live" | "commands" | "overview" | "settings";

export interface FeatureRouteView {
  /** 边缘徽标：ESA / Cloudflare / ""（识别不出则空，不显示） */
  edge: string;
  doh: boolean;
  ech: boolean;
  /** 中文解释（仅用于鼠标悬停 title，不在界面铺文字） */
  title: string;
}

function rec(raw: unknown): Record<string, unknown> {
  return raw && typeof raw === "object" && !Array.isArray(raw) ? (raw as Record<string, unknown>) : {};
}

function str(v: unknown): string {
  return typeof v === "string" ? v.trim() : "";
}

export function routeBadgesOf(device: Device): RouteBadges {
  const goR = parseRoute(rec(device.go?.sysinfo));
  if (goR.mainEdge || goR.uploadEdge) return goR;
  return parseRoute((device.sysinfo || {}) as Record<string, unknown>);
}

function parseRoute(sysinfo: Record<string, unknown>): RouteBadges {
  const r = rec(sysinfo.route);
  return {
    mainEdge: str(r.main_edge),
    mainTransport: str(r.main_transport),
    mainDoh: r.main_doh === true,
    mainEch: r.main_ech === true,
    uploadEdge: str(r.upload_edge),
    uploadDoh: r.upload_doh === true,
    uploadEch: r.upload_ech === true,
  };
}

const EMPTY_VIEW: FeatureRouteView = { edge: "", doh: false, ech: false, title: "" };

/**
 * 与 resolve_feature_target 对齐的“该功能此刻是否交给 Go 伴生端执行”判定：
 * 1. go_features 显式归属该功能，且 Go 在线且具备该功能执行能力；
 * 2. 或 Python 宿主离线/卸载，服务端已把可自动接管的功能折叠给在线 Go（capabilities 已折叠）。
 */
const GO_FAILOVER_FEATURES = new Set(["files", "screenshot", "timeline", "control", "exec"]);

function goOwnsFeature(device: Device, feature: string): boolean {
  if (device.agent_impl === "go") return true;
  const go = device.go;
  if (!go || go.state !== "online") return false;
  const ready = go.features ? go.features[feature] === true : false;
  const pyActive = go.python_state ? go.python_state === "online" || go.python_state === "uninstalling" : true;
  const pyOfflineFallback = !pyActive && GO_FAILOVER_FEATURES.has(feature);
  const owned = Array.isArray(go.owned) && go.owned.includes(feature);
  return (owned || pyOfflineFallback) && ready;
}

/**
 * 按功能取真实链路证据（该功能真正执行端的真实连接事实）：
 * - files / commands / live：由归属执行端的主链路请求-回执 / 主 WS 承载 → 取该执行端 main_* 事实；
 * - timeline：时间线画面来自采集归属端的帧上传通道 → 取该采集端最近一次真实 2xx 上传 upload_* 事实；
 * - overview：主链路视角。
 * 执行端未上报真实证据（如 Python 宿主未采集 route 字段）时 edge=""，前端不显示任何徽标。
 */
export function featureRouteOf(device: Device, feature: FeatureRouteKind): FeatureRouteView {
  const isGoDevice = device.agent_impl === "go";
  const goRoute = parseRoute(rec(device.go?.sysinfo));
  const hostRoute = parseRoute(device.sysinfo);

  const fromMain = (b: RouteBadges): FeatureRouteView =>
    b.mainEdge
      ? {
          edge: b.mainEdge,
          doh: b.mainDoh,
          ech: b.mainEch,
          title: `当前连接：${b.mainEdge}${b.mainDoh ? " · DoH" : ""}${b.mainEch ? " · ECH" : ""}`,
        }
      : EMPTY_VIEW;

  const fromUpload = (b: RouteBadges): FeatureRouteView =>
    b.uploadEdge
      ? {
          edge: b.uploadEdge,
          doh: b.uploadDoh,
          ech: b.uploadEch,
          title: `帧上传连接：${b.uploadEdge}${b.uploadDoh ? " · DoH" : ""}${b.uploadEch ? " · ECH" : ""}`,
        }
      : EMPTY_VIEW;

  if (feature === "timeline") {
    // timeline 归属：go_features 含 timeline 或 Python 宿主离线时由 Go 采集上传，否则 Python 采集上传。
    const goCapture = isGoDevice || goOwnsFeature(device, "timeline");
    return fromUpload(goCapture ? goRoute : hostRoute);
  }

  if (feature === "files" || feature === "live" || feature === "commands") {
    const ownerFeature = feature === "live" ? "control" : feature === "commands" ? "exec" : "files";
    const goExec = isGoDevice || goOwnsFeature(device, ownerFeature);
    return fromMain(goExec ? goRoute : hostRoute);
  }

  // overview / settings：主链路视角（有 Go 在线连接事实则优先取 Go，否则宿主）。
  const main = isGoDevice ? goRoute : goRoute.mainEdge ? goRoute : hostRoute;
  return fromMain(main);
}
