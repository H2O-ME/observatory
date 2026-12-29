/**
 * TypeScript mirrors of the 0.3.0 server DTOs (spec §2.2, §4.3, §5.4).
 *
 * Three rules keep this file honest:
 *  - Every console response is an `Envelope`: `{ data, server_time_ms, deadline_ms }`.
 *    `data` is the DTO below; nothing here describes the transport.
 *  - `server_time_ms` is the server clock. `device_time_ms` is a timestamp the
 *    device itself reported. The two are never mixed (spec C5).
 *  - Optional fields only appear where the server marks them optional, so the
 *    compiler catches a DTO drift instead of a UI silently rendering `undefined`.
 *
 * Cross-checked against `server/observatory/console/{dto,devices,frames,files,
 * settings,audit,updates,backup,install,system}.py` on 2026-10 (0.3.0).
 */

// ------------------------------------------------------------------ transport ---

export type ApiErrorCode =
  | "AUTH"
  | "GONE"
  | "BAD_REQUEST"
  | "UNSUPPORTED"
  | "TIMEOUT"
  | "RATE"
  | "INTERNAL";

/** Error body of the 0.3.0 API (spec §5.5). `detail` is legacy-FastAPI tolerance. */
export interface ApiErrorBody {
  code?: ApiErrorCode;
  message?: string;
  retryable?: boolean;
  detail?: unknown;
}

/** One console response. `deadline_ms` is the server budget for the operation. */
export interface Envelope<T> {
  data: T;
  server_time_ms: number;
  deadline_ms?: number | null;
}

// ------------------------------------------------------------------- presence ---

export type PresenceState = "online" | "degraded" | "offline" | "uninstalling" | "uninstalled";
export type TransportKind = "ws" | "poll" | "none";

/**
 * What the device can actually do right now, decided once by the server
 * (`presence.py`). The console gates controls on these flags and never derives
 * its own answer from `state` or from timestamps.
 */
export interface Capabilities {
  control: boolean;
  /** 0.3.29：触控板（仅输入、不传画面）是否可用。 */
  control_input?: boolean;
  files: boolean;
  screenshot: boolean;
  timeline: boolean;
  update: boolean;
  uninstall: boolean;
}

export type CaptureSessionState =
  | "ACTIVE"
  | "LOCKED"
  | "LOGON_UI"
  | "SECURE_DESKTOP"
  | "DISCONNECTED"
  | "NO_SESSION"
  | "";

export interface CaptureHealth {
  state: string;
  reason: string;
  sessions: number | null;
  workers: number[];
  /** Server clock: when the agent last reported this health block. */
  at_ms: number;
  /** 0.3.56+：会话内真实桌面/锁屏状态（缺省表示旧版受控端未上报）。 */
  session_state?: CaptureSessionState;
  /** 会话内 OpenInputDesktop 拿到的真实输入桌面名（Default / Winlogon 等）。 */
  desktop?: string;
  /** 实际采集后端：dxgi / gdi。 */
  backend?: string;
  session_id?: number;
  error_kind?: string;
}

export interface Presence {
  state: PresenceState;
  transport: TransportKind;
  reason: string;
  /** Server clock: last contact recorded by the server. */
  last_seen_ms: number;
  /** Server-computed age of `last_seen_ms`, in ms. The console only renders it. */
  age_ms: number | null;
  channel_since_ms: number | null;
  capabilities: Capabilities;
  capture: CaptureHealth | null;
  /** Non-empty when the agent cannot auto-upgrade; null when it can. */
  self_update_blocked: string | null;
  /** Protocol version the agent currently speaks (2 = legacy, 3 = 0.3.0). */
  protocol: number;
  /**
   * Carrier of the row that actually executes live control (server, 0.3.33).
   * Present on a host card only while a Go companion owns `control`: the
   * companion's carrier, which can differ from the host link's (Python link
   * degraded to polling while the Go companion is still on WebSocket).
   * `transport` always stays the true carrier of this row.
   */
  control_transport?: TransportKind;
  /** True when Python host is offline/uninstalled and the Go companion supplies this card's presence. */
  python_offline?: boolean;
}

// -------------------------------------------------------------------- devices ---

/**
 * 同机并存的 Go 伴生受控端摘要（服务端把 Go 记录折叠到主机卡片上）。
 * `agent_impl === "go"` 的设备自身就是 Go 受控端，没有单独的 `go` 摘要。
 */
export interface GoCompanion {
  uid: string;
  state: PresenceState;
  agent_version: string;
  last_seen_ms: number;
  age_ms: number | null;
  protocol: number;
  /** The companion's own carrier and capability verdict (server, 0.3.33). */
  transport?: TransportKind;
  capabilities?: Capabilities;
  /** Per handover feature: whether it can be handed to Go right now (server, 0.3.33). */
  features?: Record<string, boolean>;
  /** Features this host currently hands to Go (server, 0.3.33; `go_features` is not in any settings view). */
  owned?: string[];
  sysinfo?: Record<string, unknown>;
  python_state?: string;
  python_agent_version?: string;
}

export interface Device {
  uid: string;
  name: string;
  hostname: string;
  os_name: string;
  os_version: string;
  arch: string;
  agent_version: string;
  /** 受控端实现类型：`""`/`"python"` = 现有 Python 受控端，`"go"` = Go 阶段 1 受控端。 */
  agent_impl: string;
  /** Go 伴生记录的同机主机 uid（`OBS-<MachineGuid12>`）；Python 记录为空。 */
  host_uid: string;
  /** Go 伴生受控端摘要（仅主机卡片非空；Go-only 设备为 null/缺席）。 */
  go?: GoCompanion | null;
  /** 服务端给出的各功能当前真实执行端（与 resolve_feature_target 同口径）：值为 "go" 或 "host"。 */
  feature_owners?: Record<string, string>;
  /** Protocol version the agent speaks (0.3.0 adds `v3`). */
  protocol: number;
  /** Agent boot identifier; changes on every service restart (A2). */
  boot_id: string | null;
  /** Server clock: enrolment time. */
  enrolled_at_ms: number;
  /** Server clock: last contact. */
  last_seen_ms: number;
  /** Server clock: when the uninstall command was accepted; null while installed. */
  uninstalled_at_ms: number | null;
  note: string;
  presence: Presence;
  sysinfo: Record<string, unknown>;
  /** Effective settings for this device (global values + per-device overrides). */
  settings: Record<string, unknown>;
  latest_frame_id: number | null;
  server_time_ms: number;
}

export interface DeviceList {
  devices: Device[];
  server_version: string;
  channels?: { ws: number; poll: number };
  server_time_ms: number;
}

export interface DeviceEnvelope {
  device: Device;
  server_time_ms: number;
}

export interface DevicePatch {
  name?: string;
  note?: string;
  settings?: Record<string, unknown>;
}

// ------------------------------------------------------------------- commands ---

/**
 * `running`: the agent accepted the command and is still working (uninstall).
 * `unconfirmed`: the deadline passed with no reliable ACK — the outcome is
 *  *unknown*, which is not the same as failure and must not be shown as one.
 */
export type CommandStatus =
  | "pending"
  | "dispatched"
  | "running"
  | "ok"
  | "error"
  | "timeout"
  | "unconfirmed"
  | "cancelled";

export interface Command {
  /** Journal id (string: it is a UUID, not a database row id). */
  id: string;
  type: string;
  /** Alias kept by the server (`kind`) for the 0.2.x page. */
  kind: string;
  status: CommandStatus;
  payload: Record<string, unknown>;
  result: unknown;
  error: string | null;
  /** Machine-readable failure reason (A6): GONE / UNSUPPORTED / TIMEOUT / ... */
  error_code: string | null;
  /** Server budget the command was dispatched with (§5.4). */
  deadline_ms: number;
  attempts: number;
  created_at_ms: number;
  dispatched_at_ms: number | null;
  finished_at_ms: number | null;
}

export interface CommandList {
  commands: Command[];
  server_time_ms: number;
}

export interface UninstallAccepted {
  command_id: string;
  status: CommandStatus;
  message: string;
}

// --------------------------------------------------------------------- frames ---

export interface Frame {
  id: number;
  /** Server clock: when the server stored the frame (sort key for the grid). */
  ts_ms: number;
  /** Capture time reported by the device (spec C5 naming). */
  device_time_ms: number;
  width: number;
  height: number;
  size_bytes: number;
  has_thumb: boolean;
  kind: string;
  /** Interactive session the frame was captured in; 0 when unknown. */
  session: number;
}

export interface FrameList {
  frames: Frame[];
  total: number;
  limit: number;
  offset: number;
  server_time_ms: number;
}

export interface LatestFrame {
  frame: Frame | null;
  server_time_ms: number;
}

export interface TimelineBucket {
  /** Server clock: first frame in the bucket (the bucket's own timestamp). */
  ts_ms: number;
  /** Device-reported capture time; equal to `ts_ms` until media lands it separately. */
  device_time_ms: number;
  /** Frame id to use for the thumbnail (the first/best frame in the bucket). */
  frame_id: number | null;
  frame_count: number;
  session: number;
}

export interface Timeline {
  from_ms: number;
  to_ms: number;
  /** Server-chosen bucket width; the console never invents its own. */
  bucket_ms: number;
  buckets: TimelineBucket[];
  total_frames: number;
  server_time_ms: number;
}

// ---------------------------------------------------------------------- files ---

export interface FileEntry {
  name: string;
  path: string;
  is_dir: boolean;
  size: number;
  /** Time reported by the controlled machine (spec C5). */
  device_time_ms: number;
  hidden: boolean;
  /** Drive letter ("C:") for drive entries, "" for ordinary entries. */
  drive: string;
  /** Free bytes; the server sends 0 for ordinary entries, drives carry the value. */
  free: number;
  /** Filesystem label for drives ("NTFS"); "" otherwise. */
  filesystem: string;
}

export interface FileList {
  path: string;
  parent: string | null;
  entries: FileEntry[];
  drives: FileEntry[];
  truncated: boolean;
  server_time_ms: number;
}

export interface FileOpResult {
  ok: boolean;
  op: string;
  /**
   * Raw agent payload. For `list`/`drives` the console maps entries to
   * `FileEntry`; for `search` and `stat` this is the agent's own shape
   * (`mtime_ms`), so callers must normalise before rendering.
   */
  data: Record<string, unknown>;
  error: string | null;
  elapsed_ms: number;
}

export type FileOpName =
  | "list"
  | "stat"
  | "mkdir"
  | "delete"
  | "rename"
  | "copy"
  | "move"
  | "search"
  | "drives"
  | "read"
  | "write"
  | "hash";

export interface FileOpRequest {
  op: FileOpName;
  path?: string;
  target?: string | null;
  recursive?: boolean;
  pattern?: string | null;
  offset?: number;
  length?: number;
}

/** One chunk of a chunked download (`GET /files/raw`). */
export interface FileChunk {
  blob: Blob;
  /** Total file size reported by the agent (`X-File-Size`). */
  size: number;
  /** Offset of this chunk (`X-Chunk-Offset`). */
  offset: number;
  /** True when this chunk reaches the end of the file (`X-Eof`). */
  eof: boolean;
}

// ------------------------------------------------------------- file transfers ---

/**
 * One server-side staged retrieval (`POST /devices/{uid}/files/transfers`).
 *
 * The server pulls the file from the device itself, so the transfer survives a
 * closed tab or a different device. It is downloadable for a fixed 24 h.
 */
export interface FileTransfer {
  id: number;
  device_uid: string;
  device_name: string;
  /** Remote path on the device (display only). */
  path: string;
  /** Basename, used as the download filename. */
  name: string;
  expected_bytes: number;
  received_bytes: number;
  status: "pending" | "running" | "ready" | "failed" | "cancelled" | "expired" | string;
  error: string | null;
  sha256: string;
  created_at_ms: number;
  completed_at_ms: number | null;
  /** Only ``ready`` rows have a retention clock (completed + 24 h). */
  expires_at_ms: number | null;
  content_url: string | null;
}

export interface FileTransferList {
  items: FileTransfer[];
  server_time_ms: number;
}

// -------------------------------------------------------------------- control ---

export interface ControlGrant {
  token: string;
  /** Server clock: when the grant stops being valid. */
  expires_at_ms: number;
  fps: number;
  quality: number;
  /** false = 触控板模式（受控端不采集、不上行画面）。 */
  video?: boolean;
  ws_path: string;
  /** 观看端 WS 候选域名（优先序，非锁定）。不同网络到各域名质量不同，
   *  客户端逐个尝试并在失败时切换；同源 host 作为最终回退。 */
  ws_bases?: string[];
  server_time_ms: number;
}

// ---------------------------------------------------------------------- auth ---

export type UserRole = "admin" | "user";

export interface LoginResult {
  token: string;
  expires_at_ms: number;
  version: string;
  role?: UserRole;
  username?: string;
  display_name?: string;
  permissions?: string[];
}

export interface SessionInfo {
  authenticated: boolean;
  totp_enabled: boolean;
  role?: UserRole;
  username?: string;
  display_name?: string;
  permissions?: string[];
  version: string;
  console_host: string;
  base_urls: string[];
  server_time_ms: number;
}

export interface ConsoleUserItem {
  id: number;
  username: string;
  display_name: string;
  enabled: boolean;
  permissions: string[];
  created_at_ms: number;
  updated_at_ms: number;
}

export interface UsersListResponse {
  users: ConsoleUserItem[];
  features: Array<{ key: string; label: string }>;
}

export interface TotpSetup {
  secret: string;
  uri: string;
}

export interface OkResult {
  ok: boolean;
  message: string;
  token?: string;
}

// ------------------------------------------------------------------- settings ---

export type SettingKind = "bool" | "int" | "str" | "choice" | "optional_str";

export interface SettingSpec {
  kind: SettingKind;
  /** Secret specs always report `null` here; the value never reaches a browser. */
  default: unknown;
  min: number | null;
  max: number | null;
  choices: string[];
  per_device: boolean;
  secret: boolean;
  description: string;
}

export interface SettingsPayload {
  values: Record<string, unknown>;
  specs: Record<string, SettingSpec>;
  server_version: string;
  console_host?: string;
  base_urls?: string[];
  /** Present on PATCH: how many live agents received the new config. */
  pushed_to?: number;
  server_time_ms: number;
}

/** `GET /settings/effective/{uid}` — server truth for one device, secrets stripped. */
export interface EffectiveSettings {
  uid: string;
  /** Global defaults + stored values + this device's overrides, agent-safe view. */
  settings: Record<string, unknown>;
  server_time_ms: number;
}

// ---------------------------------------------------------------------- audit ---

export interface AuditEntry {
  id: number;
  /** Server clock. */
  ts_ms: number;
  actor: string;
  action: string;
  device_uid: string;
  device_name: string;
  ip: string;
  detail: Record<string, unknown>;
}

export interface AuditList {
  entries: AuditEntry[];
  total: number;
  server_time_ms: number;
}

// -------------------------------------------------------------------- updates ---

export interface Package {
  /** 包类型：`agent` = 现有 Python 受控端（自动更新）；`goagent` = Go 并存包（只手动部署）。 */
  kind: string;
  version: string;
  filename: string;
  size_bytes: number;
  sha256: string;
  notes: string;
  created_at_ms: number;
  download_url: string;
  /** 上传响应附带：是否为该类型的当前最新版本。 */
  latest?: boolean;
}

/** Go 受控端并存包（独立版本线，手动灰度部署，不参与 Python 自动更新）。 */
export interface GoAgentPackages {
  latest_version: string | null;
  install_script_url: string;
  /** 经设备 exec 命令通道手工下发的部署一行命令；服务器未配置主机名时为空串。 */
  install_command: string;
  packages: Package[];
}

export interface UpdateStatus {
  server_version: string;
  /** Highest semver among uploaded packages (`PackageService.latest`). */
  latest_agent_version: string | null;
  outdated: Array<{ uid: string; name: string; version: string }>;
  /** 灰度更新名单（设备 UID）；非空时自动更新只推给名单内设备。 */
  rollout_uids: string[];
  rollout_active: boolean;
  packages: Package[];
  go_agent: GoAgentPackages;
  server_time_ms: number;
}

// --------------------------------------------------------------------- install ---

export interface InstallArtifact {
  kind: "cmd" | "ps1";
  label: string;
  filename: string;
  /** Fixed public URL; no credential is embedded or required. */
  url: string;
  hint: string;
}

export interface InstallInfo {
  enabled: boolean;
  enroll_required: boolean;
  version: string;
  console_host: string;
  base_urls: string[];
  script_url: string;
  cmd_url: string;
  artifacts: InstallArtifact[];
  /** Only `GET /install` adds the operator note. */
  note?: string;
}

// ---------------------------------------------------------------------- backup ---

export interface BackupSummary {
  /** Database rows per archive status (`待上传` / `已上传` / `失败` / `已删除`). */
  statuses: Record<string, number>;
  pending: number;
  failed: number;
  uploaded: number;
  deleted: number;
  /** Process counters since the server started. */
  enqueued: number;
  verify_failed: number;
  queue_full: number;
  remote_deleted: number;
  worker_errors: number;
  queue_size: number;
  worker_running: boolean;
  last_error: string;
}

export interface BackupFailure {
  id: number;
  device_id: number;
  frame_id: string | null;
  day: string;
  remote_path: string;
  status: string;
  attempts: number;
  created_at_ms: number;
  uploaded_at_ms: number | null;
  error: string;
}

export interface BackupOverview {
  configured: boolean;
  archive_enabled: boolean;
  repo: string;
  branch: string;
  summary: BackupSummary;
  recent_failures: BackupFailure[];
  statuses: string[];
  server_time_ms: number;
}

export interface BackupEntry {
  id: number;
  device_id: number;
  device_uid: string;
  device_name: string;
  frame_id: string | null;
  /** UTC day the archive belongs to (`YYYY-MM-DD`). */
  day: string;
  remote_path: string;
  sha256: string;
  size_bytes: number;
  status: string;
  attempts: number;
  created_at_ms: number;
  uploaded_at_ms: number | null;
  error: string;
  /** True when a local frame row still exists (download is possible). */
  local_available: boolean;
  server_time_ms: number;
}

export interface BackupList {
  entries: BackupEntry[];
  total: number;
  limit: number;
  offset: number;
  statuses: string[];
  server_time_ms: number;
}

export interface BackupFrameInfo {
  id: number;
  ts_ms: number;
  device_time_ms: number;
  width: number;
  height: number;
  size_bytes: number;
  sha256: string;
}

export interface BackupDetailEntry extends Omit<BackupEntry, "device_uid" | "device_name" | "local_available"> {
  device_uid: string;
  device_name: string;
  local_available: boolean;
  frame?: BackupFrameInfo;
}

export interface BackupDetail {
  entry: BackupDetailEntry;
  server_time_ms: number;
}

// --------------------------------------------------------------------- system ---

export interface SystemStatus {
  version: string;
  uptime_s: number;
  devices: number;
  frames: number;
  commands: number;
  pending_commands: number;
  /** Carrier → session count (`link/registry.counts()`: ws / poll / …). */
  channels: Record<string, number>;
  control_sessions: number;
  /** Server process storage footprint; all sizes are bytes. */
  storage: {
    frames_bytes: number;
    thumbs_bytes: number;
    db_bytes: number;
    disk_total: number;
    disk_free: number;
  };
  base_urls: string[];
  console_host: string;
  install: InstallInfo;
  server_time_ms: number;
}

/** `GET /api/v1/health` — public liveness payload (no auth). */
export interface HealthInfo {
  ok: boolean;
  product: string;
  version: string;
  server_time_ms: number;
  uptime_s: number;
  /** Carrier → session count, same source as `SystemStatus.channels`. */
  carriers: Record<string, number>;
}

// ------------------------------------------------------------- console socket ---

/** Server→console event envelope (`console/events.py::build`). */
export interface LiveEvent {
  type: string;
  /** Server clock: the moment the server emitted the event. */
  ts_ms: number;
  /** Also present, kept for clients that only know the new name. */
  server_time_ms?: number;
  device_uid?: string;
  data?: Record<string, unknown>;
}