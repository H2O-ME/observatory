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
export type FeatureRouteKind = "files" | "timeline" | "live" | "control_input" | "commands" | "overview" | "settings";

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
 * - 优先采用服务端下发的 device.feature_owners（与 resolve_feature_target 同口径）：
 *   files/live/commands 取归属端 main_*（主链路请求-回执或主 WS）；
 *   timeline 优先取采集归属端最近一次真实 2xx 上传 upload_*，尚未产生上传时回落该采集端主链路连接事实并在 title 说明。
 */
export function featureRouteOf(device: Device, feature: FeatureRouteKind): FeatureRouteView {
  const isGoDevice = device.agent_impl === "go";
  const goRoute = parseRoute(rec(device.go?.sysinfo));
  const hostRoute = parseRoute(device.sysinfo);

  const fromMain = (b: RouteBadges, label: string): FeatureRouteView =>
    b.mainEdge
      ? {
          edge: b.mainEdge,
          doh: b.mainDoh,
          ech: b.mainEch,
          title: `${label}连接：${b.mainEdge}${b.mainDoh ? " · DoH" : ""}${b.mainEch ? " · ECH" : ""}`,
        }
      : EMPTY_VIEW;

  const owners = (device as unknown as { feature_owners?: Record<string, string> }).feature_owners || {};

  if (feature === "timeline") {
    const useGo = isGoDevice || (owners.timeline ? owners.timeline === "go" : goOwnsFeature(device, "timeline"));
    const r = useGo ? goRoute : hostRoute;
    const side = useGo ? "Go 采集端" : "Python 采集端";
    if (r.uploadEdge) {
      return {
        edge: r.uploadEdge,
        doh: r.uploadDoh,
        ech: r.uploadEch,
        title: `时间线帧上传（${side}）最近一次真实上传：${r.uploadEdge}${r.uploadDoh ? " · DoH" : ""}${r.uploadEch ? " · ECH" : ""}`,
      };
    }
    // 尚未产生真实上传时展示采集端当前真实主连接，并在 title 说明上传未发生，绝不把主链路说成已上传。
    return fromMain(r, `${side}当前主链路（暂无新帧上传）`);
  }

  if (feature === "files" || feature === "live" || feature === "control_input" || feature === "commands") {
    const key =
      feature === "live" ? "control"
      : feature === "control_input" ? "control_input"
      : feature === "commands" ? "exec"
      : "files";
    const useGo = isGoDevice || (owners[key] ? owners[key] === "go" : goOwnsFeature(device, key));
    return fromMain(useGo ? goRoute : hostRoute, feature === "live" ? "实时控制主链路" : "当前主链路");
  }

  const main = isGoDevice ? goRoute : goRoute.mainEdge ? goRoute : hostRoute;
  return fromMain(main, "当前主链路");
}
