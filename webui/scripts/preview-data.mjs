/**
 * Local-preview display-data adapter.
 *
 * Exports `previewData(req, res, { json, env, now, devices })`. It answers only
 * read-only GET requests whose shapes are missing or incomplete in the demo
 * mock server, and returns `false` for everything else so the caller's existing
 * routes continue to handle writes, downloads, media and unknown paths.
 *
 * Every value in this module is synthetic demo data:
 * - no real hosts/domains/accounts/credentials/device addresses are used
 *   (`console.preview.invalid` and `dav.preview.invalid` are reserved `.invalid`
 *   names, and no secret/token/password value is ever emitted);
 * - no network, filesystem, media, control, upload, download or execution
 *   logic is performed here;
 * - write endpoints are never claimed, so this module cannot expand the mock
 *   server's remote capabilities.
 */

const PREVIEW_VERSION = "0.3.7-mock";
const CONSOLE_HOST = "console.preview.invalid";
const BASE_URL = `https://${CONSOLE_HOST}`;
const LATEST_PYTHON_VERSION = "0.3.6";
const LATEST_GO_VERSION = "0.4.1";

// ------------------------------------------------------------------ helpers ---

function localTime(year, month, day, hour, minute, second = 0) {
  return new Date(year, month - 1, day, hour, minute, second).getTime();
}

function parseVersion(value) {
  const match = /^(\d+)\.(\d+)\.(\d+)$/.exec(String(value ?? "").trim());
  if (!match) return null;
  return [Number(match[1]), Number(match[2]), Number(match[3])];
}

function isOlderThan(candidate, latest) {
  const left = parseVersion(candidate);
  const right = parseVersion(latest);
  if (!right) return false;
  if (!left) return true;
  for (let index = 0; index < 3; index += 1) {
    if (left[index] !== right[index]) return left[index] < right[index];
  }
  return false;
}

function demoHex(seed) {
  let x = 0x9e3779b9;
  for (let index = 0; index < seed.length; index += 1) {
    x = Math.imul(x ^ seed.charCodeAt(index), 2654435761) >>> 0;
  }
  let out = "";
  for (let index = 0; index < 64; index += 1) {
    x = (Math.imul(x, 1664525) + 1013904223) >>> 0;
    out += ((x >>> 28) & 0xf).toString(16);
  }
  return out;
}

function deviceListFrom(devices) {
  return Array.isArray(devices) ? devices.filter((item) => item && typeof item === "object") : [];
}

function isGoImpl(device) {
  return String(device?.agent_impl || "").toLowerCase() === "go";
}

function channelCounts(deviceList) {
  if (!deviceList.length) return { ws: 3, poll: 1 };
  const counts = {};
  for (const device of deviceList) {
    const transport = String(device?.presence?.transport || "none");
    counts[transport] = (counts[transport] || 0) + 1;
  }
  return counts;
}

function pickTransferDevices(deviceList) {
  const valid = deviceList.filter((device) => device && device.uid);
  const onlineWindows = valid.filter(
    (device) =>
      device.presence?.state === "online" &&
      String(device.os_name || "").toLowerCase() === "windows",
  );
  if (onlineWindows.length) return onlineWindows;
  const online = valid.filter((device) => device.presence?.state === "online");
  return online.length ? online : valid;
}

function transferDeviceAt(pool, index) {
  if (!pool.length) {
    const n = (index % 3) + 1;
    return { uid: `DEMO-DEVICE-0${n}`, name: `演示设备 0${n}` };
  }
  const device = pool[index % pool.length];
  return {
    uid: String(device.uid),
    name: String(device.name || device.hostname || device.uid),
  };
}

// ------------------------------------------------------------ DSS cameras ---

const SEGMENTS = [
  { prefix: "一段", code: "1" },
  { prefix: "二段", code: "2" },
  { prefix: "三段", code: "3" },
];
const FLOOR_LABELS = ["一楼", "二楼", "三楼", "四楼", "五楼"];

/**
 * Synthetic channel id with the numeric `a$b$c$d` shape the real DSS channel
 * contract uses. The leading block is a demo-only number, not a real device id.
 */
function cameraId(segIndex, floor, bay) {
  const number = 9910000 + (segIndex + 1) * 10000 + floor * 100 + bay;
  return `${number}$1$${segIndex + 1}$1`;
}

function cameraName(segIndex, floor, bay) {
  return `${segIndex + 1}-${floor}0${bay}`;
}

function buildCameras() {
  const cameras = [];
  for (let segIndex = 0; segIndex < SEGMENTS.length; segIndex += 1) {
    for (let floor = 1; floor <= FLOOR_LABELS.length; floor += 1) {
      const group = `${SEGMENTS[segIndex].prefix}${FLOOR_LABELS[floor - 1]}`;
      const orgPath = `演示校区 · ${group}`;
      // Five south-side classrooms per floor: 101..105 / 201..205 / ... so the
      // 2D/3D campus plan can map each room bay to a real channel slot.
      for (let bay = 1; bay <= 5; bay += 1) {
        cameras.push({
          id: cameraId(segIndex, floor, bay),
          org: "演示校区",
          group,
          org_path: orgPath,
          name: cameraName(segIndex, floor, bay),
        });
      }
      // One corridor camera per floor exercises the 2D plan's "其他机位" row.
      cameras.push({
        id: cameraId(segIndex, floor, 99),
        org: "演示校区",
        group,
        org_path: orgPath,
        name: `${segIndex + 1}-${floor}楼走廊`,
      });
    }
  }
  return cameras;
}

const PREVIEW_CAMERAS = buildCameras();

// ------------------------------------------------------- DSS record files ---

const FILE_1_101 = {
  name: "2026-12-28_14-20-00_demo-1-101.mp4",
  cid: cameraId(0, 1, 1),
  label: "演示·1-101 教室 日常巡检",
  started_at_ms: localTime(2026, 12, 28, 14, 20, 0),
  size_bytes: 48_900_000,
  has_audio: true,
  complete: true,
  upload_state: "uploading",
  upload_percent: 46,
  upload_sent_bytes: 22_494_000,
};

const FILE_1_204_QUEUED = {
  name: "2026-12-28_13-40-00_demo-1-204.mp4",
  cid: cameraId(0, 2, 4),
  label: "演示·1-204 教室 实验课记录",
  started_at_ms: localTime(2026, 12, 28, 13, 40, 0),
  size_bytes: 103_650_000,
  has_audio: true,
  complete: true,
  upload_state: "queued",
  upload_percent: 0,
  webdav: false,
};

const FILE_1_204_UPLOADED = {
  name: "2026-12-28_13-10-00_demo-1-204.mp4",
  cid: cameraId(0, 2, 4),
  label: "演示·1-204 教室 实验课记录",
  started_at_ms: localTime(2026, 12, 28, 13, 10, 0),
  size_bytes: 103_650_000,
  has_audio: true,
  complete: true,
  webdav: true,
};

const FILE_3_304_A = {
  name: "2026-12-28_11-05-00_demo-3-304.mp4",
  cid: cameraId(2, 3, 4),
  label: "演示·3-304 教室 午间巡查",
  started_at_ms: localTime(2026, 12, 28, 11, 5, 0),
  size_bytes: 46_500_000,
  has_audio: false,
  complete: true,
  webdav: true,
};

const FILE_3_304_B = {
  name: "2026-12-28_11-15-00_demo-3-304.mp4",
  cid: cameraId(2, 3, 4),
  label: "演示·3-304 教室 午间巡查",
  started_at_ms: localTime(2026, 12, 28, 11, 15, 0),
  size_bytes: 46_500_000,
  has_audio: false,
  complete: true,
  webdav: true,
};

const FILE_2_105_OLD = {
  name: "2026-12-27_16-00-00_demo-2-105.mp4",
  cid: cameraId(1, 1, 5),
  label: "演示·2-105 教室 课后整理",
  started_at_ms: localTime(2026, 12, 27, 16, 0, 0),
  size_bytes: 48_900_000,
  has_audio: true,
  complete: true,
  webdav: true,
};

const RECORD_FILES = [
  FILE_1_101,
  FILE_1_204_QUEUED,
  FILE_1_204_UPLOADED,
  FILE_3_304_B,
  FILE_3_304_A,
  FILE_2_105_OLD,
];

const QUALITY_PROFILES = {
  "720p": { label: "720p 省空间", video_bps: 620_000 },
  "1080p": { label: "1080p 高清", video_bps: 1_350_000 },
};

function buildRecordTasks(nowMs) {
  const runningStart = nowMs - 12 * 60 * 1000;
  const runningDuration = 7200;
  const runningDeadline = runningStart + runningDuration * 1000;
  const scheduledStart = nowMs + 2 * 3600 * 1000;

  const started304 = localTime(2026, 12, 28, 11, 5, 0);
  const started204 = localTime(2026, 12, 28, 13, 10, 0);
  const failedStart = nowMs - 24 * 3600 * 1000;

  return [
    {
      cid: cameraId(0, 1, 1),
      label: "演示·1-101 教室 日常巡检",
      quality: "720p",
      quality_label: QUALITY_PROFILES["720p"].label,
      with_audio: true,
      duration_s: runningDuration,
      start_at_ms: runningStart,
      record_started_at_ms: runningStart,
      deadline_at_ms: runningDeadline,
      scheduled: false,
      remaining_s: Math.max(0, Math.round((runningDeadline - nowMs) / 1000)),
      elapsed_s: Math.max(0, Math.round((nowMs - runningStart) / 1000)),
      estimated_bytes: Math.round((620_000 + 32_000) * runningDuration / 8),
      started_at_ms: runningStart,
      running: true,
      state: "recording",
      last_error: "",
      segments_done: 1,
      last_segment_at_ms: runningStart + 600_000,
      output_files: [FILE_1_101.name],
      pending_segments: 0,
    },
    {
      cid: cameraId(1, 2, 3),
      label: "演示·2-203 教室 公开课录播",
      quality: "1080p",
      quality_label: QUALITY_PROFILES["1080p"].label,
      with_audio: true,
      duration_s: 3600,
      start_at_ms: scheduledStart,
      record_started_at_ms: 0,
      deadline_at_ms: 0,
      scheduled: true,
      remaining_s: null,
      elapsed_s: 0,
      estimated_bytes: Math.round((1_350_000 + 32_000) * 3600 / 8),
      started_at_ms: 0,
      running: true,
      state: "scheduled",
      last_error: "",
      segments_done: 0,
      last_segment_at_ms: 0,
      output_files: [],
      pending_segments: 0,
    },
    {
      cid: cameraId(0, 2, 4),
      label: "演示·1-204 教室 实验课记录",
      quality: "1080p",
      quality_label: QUALITY_PROFILES["1080p"].label,
      with_audio: true,
      duration_s: 1800,
      start_at_ms: started204,
      record_started_at_ms: started204,
      deadline_at_ms: started204 + 1800 * 1000,
      scheduled: false,
      remaining_s: 0,
      elapsed_s: 1800,
      estimated_bytes: Math.round((1_350_000 + 32_000) * 1800 / 8),
      started_at_ms: started204,
      running: false,
      state: "done",
      last_error: "",
      segments_done: 2,
      last_segment_at_ms: started204 + 1800 * 1000,
      output_files: [FILE_1_204_UPLOADED.name, FILE_1_204_QUEUED.name],
      pending_segments: 1,
    },
    {
      cid: cameraId(2, 3, 4),
      label: "演示·3-304 教室 午间巡查",
      quality: "720p",
      quality_label: QUALITY_PROFILES["720p"].label,
      with_audio: false,
      duration_s: 1200,
      start_at_ms: started304,
      record_started_at_ms: started304,
      deadline_at_ms: started304 + 1200 * 1000,
      scheduled: false,
      remaining_s: 0,
      elapsed_s: 1200,
      estimated_bytes: Math.round(620_000 * 1200 / 8),
      started_at_ms: started304,
      running: false,
      state: "done",
      last_error: "",
      segments_done: 2,
      last_segment_at_ms: started304 + 1200 * 1000,
      output_files: [FILE_3_304_A.name, FILE_3_304_B.name],
      pending_segments: 0,
    },
    {
      cid: cameraId(1, 4, 2),
      label: "演示·2-402 教室 夜间抽查",
      quality: "720p",
      quality_label: QUALITY_PROFILES["720p"].label,
      with_audio: true,
      duration_s: 1800,
      start_at_ms: failedStart,
      record_started_at_ms: failedStart,
      deadline_at_ms: failedStart + 1800 * 1000,
      scheduled: false,
      remaining_s: 0,
      elapsed_s: 1800,
      estimated_bytes: Math.round((620_000 + 32_000) * 1800 / 8),
      started_at_ms: failedStart,
      running: false,
      state: "error",
      last_error: "演示：通道连接中断，本段录制中止",
      segments_done: 0,
      last_segment_at_ms: 0,
      output_files: [],
      pending_segments: 0,
    },
  ];
}

// The local server owns the mutable copy. Keep the GET-only fixtures isolated.
export function recordingFixtures(nowMs) {
  return {
    cameras: PREVIEW_CAMERAS,
    tasks: buildRecordTasks(nowMs),
    files: RECORD_FILES.map((file) => ({ ...file })),
  };
}

function uploadSnapshot() {
  const uploading = FILE_1_101;
  const queued = RECORD_FILES.filter((file) => file.upload_state === "queued").map((file) => file.name);
  return {
    uploading,
    queued,
    localBytes: RECORD_FILES.reduce((sum, file) => sum + Number(file.size_bytes || 0), 0),
  };
}

function buildStorageInfo() {
  const { uploading, queued, localBytes } = uploadSnapshot();
  return {
    free_bytes: 734_003_200_000,
    total_bytes: 1_099_511_627_776,
    local_recordings_bytes: localBytes,
    webdav_enabled: true,
    webdav_status: {
      running: true,
      pending: queued.length,
      upload_file: uploading.name,
      upload_percent: uploading.upload_percent,
      upload_sent_bytes: uploading.upload_sent_bytes,
      upload_total_bytes: uploading.size_bytes,
      queued_files: queued,
      last_error: "",
      uploaded_count: 42,
    },
    profiles: {
      "720p": { label: QUALITY_PROFILES["720p"].label, video_bps: QUALITY_PROFILES["720p"].video_bps },
      "1080p": { label: QUALITY_PROFILES["1080p"].label, video_bps: QUALITY_PROFILES["1080p"].video_bps },
    },
  };
}

function buildWebdavConfig(nowMs) {
  const { uploading, queued } = uploadSnapshot();
  return {
    enabled: true,
    url: "https://dav.preview.invalid/recordings",
    username: "demo-webdav-readonly",
    // Only a boolean flag is exposed; no password/credential value exists here.
    has_password: true,
    remote_dir: "demo-recordings",
    keep_local: false,
    allow_private: false,
    upload_mbps: 8,
    status: {
      running: true,
      pending: queued.length,
      last_error: "",
      last_upload_at_ms: nowMs - 5 * 60 * 1000,
      last_file: FILE_3_304_A.name,
      uploaded_count: 42,
      upload_file: uploading.name,
      upload_sent_bytes: uploading.upload_sent_bytes,
      upload_total_bytes: uploading.size_bytes,
      upload_percent: uploading.upload_percent,
      queued_files: queued,
    },
    mock: true,
  };
}

// ----------------------------------------------------------------- settings ---

function makeSpec(kind, defaultValue, options = {}) {
  return {
    kind,
    default: options.secret ? null : defaultValue,
    min: options.min ?? null,
    max: options.max ?? null,
    choices: options.choices ?? [],
    per_device: Boolean(options.perDevice),
    secret: Boolean(options.secret),
    description: options.description ?? "",
  };
}

const SETTING_SPECS = {
  capture_enabled: makeSpec("bool", true, { perDevice: true, description: "采集总开关" }),
  capture_interval_s: makeSpec("int", 30, { min: 5, max: 3600, perDevice: true, description: "采集间隔（秒）" }),
  capture_on_change_only: makeSpec("bool", false, { perDevice: true, description: "仅画面变化时保存" }),
  capture_change_threshold: makeSpec("int", 8, { min: 1, max: 64, perDevice: true, description: "画面变化阈值" }),
  jpeg_quality: makeSpec("int", 72, { min: 30, max: 95, perDevice: true, description: "中间图质量" }),
  max_width: makeSpec("int", 1600, { min: 320, max: 3840, perDevice: true, description: "最长边像素" }),
  thumb_width: makeSpec("int", 320, { min: 96, max: 640, perDevice: true, description: "缩略图宽度" }),
  capture_scope: makeSpec("choice", "session", { choices: ["session", "console"], perDevice: true, description: "采集目标会话" }),
  lockscreen_capture_enabled: makeSpec("bool", true, { perDevice: true, description: "锁屏/登录界面画面采集" }),
  capture_backend: makeSpec("choice", "auto", { choices: ["auto", "dxgi", "gdi"], perDevice: true, description: "桌面采集后端" }),
  auto_unlock_enabled: makeSpec("bool", true, { perDevice: true, description: "锁屏时自动发送空密码解锁" }),
  poll_interval_s: makeSpec("int", 5, { min: 2, max: 120, perDevice: true, description: "轮询间隔（秒）" }),
  transport_reprobe_s: makeSpec("int", 120, { min: 30, max: 3600, description: "向上探测间隔（秒）" }),
  control_enabled: makeSpec("bool", true, { perDevice: true, description: "允许实时控制" }),
  control_fps: makeSpec("int", 8, { min: 1, max: 15, perDevice: true, description: "实时画面帧率" }),
  control_quality: makeSpec("int", 40, { min: 20, max: 85, perDevice: true, description: "实时画面质量" }),
  control_max_width: makeSpec("int", 1024, { min: 320, max: 3840, perDevice: true, description: "实时画面最长边像素" }),
  file_write_enabled: makeSpec("bool", true, { perDevice: true, description: "允许写入文件" }),
  file_upload_max_mb: makeSpec("int", 512, { min: 1, max: 8192, perDevice: true, description: "单文件上传上限（MB）" }),
  exec_enabled: makeSpec("bool", true, { perDevice: true, description: "允许远程命令执行（SYSTEM 身份）" }),
  auto_update: makeSpec("bool", true, { perDevice: true, description: "允许自动更新" }),
  go_features: makeSpec("str", "", { perDevice: true, description: "由 Go 伴生受控端接管的功能（逗号分隔；留空=全部由 Python 版执行）" }),
  update_rollout_uids: makeSpec("str", "", { description: "灰度更新设备名单（设备 UID，逗号分隔；留空=全部设备）" }),
  frame_retention_days: makeSpec("int", 14, { min: 1, max: 365, description: "画面保留天数" }),
  media_retention_interval_s: makeSpec("int", 300, { min: 30, max: 86_400, description: "媒体保留执行间隔（秒）" }),
  audit_retention_days: makeSpec("int", 180, { min: 7, max: 3650, description: "审计保留天数" }),
  command_retention_days: makeSpec("int", 30, { min: 1, max: 365, description: "命令保留天数" }),
  storage_quota_mb: makeSpec("int", 4096, { min: 256, max: 1_048_576, description: "数据卷配额（MB）" }),
  quota_target: makeSpec("int", 95, { min: 50, max: 99, description: "配额回收目标（百分比）" }),
  archive_enabled: makeSpec("bool", false, { description: "归档到远端仓库" }),
  archive_repo: makeSpec("str", "", { description: "归档仓库 owner/name" }),
  archive_token: makeSpec("str", "", { secret: true, description: "归档仓库令牌" }),
  archive_branch: makeSpec("str", "main", { description: "归档分支" }),
  archive_path_prefix: makeSpec("str", "frames", { description: "归档路径前缀" }),
  heartbeat_interval_s: makeSpec("int", 20, { min: 5, max: 300, perDevice: true, description: "心跳间隔（秒）" }),
  install_script_note: makeSpec("str", "", { description: "安装页备注" }),
  api_key: makeSpec("str", "", { secret: true, description: "控制台 API 密钥（留空禁用）" }),
};

function buildRollout(deviceList) {
  const eligible = deviceList.filter(
    (device) =>
      device &&
      device.uid &&
      !isGoImpl(device) &&
      device.presence?.state !== "uninstalling" &&
      device.presence?.state !== "uninstalled",
  );
  const candidate =
    eligible.find((device) => isOlderThan(device.agent_version, LATEST_PYTHON_VERSION)) ||
    eligible[0];
  const uids = candidate ? [String(candidate.uid).toUpperCase()] : [];
  return { uids, active: uids.length > 0 };
}

function buildSettingValues(deviceList) {
  const rollout = buildRollout(deviceList);
  return {
    capture_enabled: true,
    capture_interval_s: 30,
    capture_on_change_only: false,
    capture_change_threshold: 8,
    jpeg_quality: 72,
    max_width: 1600,
    thumb_width: 320,
    capture_scope: "session",
    lockscreen_capture_enabled: true,
    capture_backend: "auto",
    auto_unlock_enabled: true,
    poll_interval_s: 5,
    transport_reprobe_s: 120,
    control_enabled: true,
    control_fps: 8,
    control_quality: 40,
    control_max_width: 1024,
    file_write_enabled: true,
    file_upload_max_mb: 512,
    // Preview stays explicitly non-executing; the real server owns execution.
    exec_enabled: false,
    auto_update: true,
    go_features: "",
    update_rollout_uids: rollout.uids.join(","),
    frame_retention_days: 14,
    media_retention_interval_s: 300,
    audit_retention_days: 180,
    command_retention_days: 30,
    storage_quota_mb: 4096,
    quota_target: 95,
    archive_enabled: true,
    archive_repo: "demo-owner/observatory-preview-archive",
    archive_branch: "main",
    archive_path_prefix: "frames",
    heartbeat_interval_s: 20,
    install_script_note: "演示环境：数据均为本地模拟，不会连接真实设备或执行安装。",
    // api_key / archive_token are secrets: omitted from values by contract.
  };
}

// -------------------------------------------------------------- devices Go ---

function pickGoHostUid(deviceList) {
  const existing = deviceList.find((device) => device && device.uid && device.go);
  if (existing) return String(existing.uid);
  const onlineWindows = deviceList.find(
    (device) =>
      device &&
      device.uid &&
      !isGoImpl(device) &&
      device.presence?.state === "online" &&
      String(device.os_name || "").toLowerCase() === "windows",
  );
  if (onlineWindows) return String(onlineWindows.uid);
  const online = deviceList.find((device) => device && device.uid && device.presence?.state === "online");
  return online ? String(online.uid) : "";
}

function buildGoCompanion(host, nowMs) {
  return {
    uid: `${host.uid}-G`,
    state: "online",
    agent_version: LATEST_GO_VERSION,
    last_seen_ms: nowMs - 3000,
    age_ms: 3000,
    protocol: 3,
    transport: "ws",
    capture: { state: "ok", reason: "", sessions: 2, workers: [3, 7], at_ms: nowMs - 3000 },
    capabilities: {
      control: true,
      control_input: true,
      files: true,
      screenshot: true,
      timeline: true,
      update: true,
      uninstall: true,
    },
    features: {
      exec: true,
      files: true,
      screenshot: true,
      timeline: true,
      control: true,
      lifecycle: true,
      update: true,
      uninstall: true,
    },
    owned: ["files", "screenshot"],
    sysinfo: host.sysinfo && typeof host.sysinfo === "object" ? host.sysinfo : {},
    python_state: host.presence?.state || "online",
    python_agent_version: host.agent_version || "",
  };
}

function decorateDevices(deviceList, nowMs) {
  const hostUid = pickGoHostUid(deviceList);
  const devices = deviceList.map((device) => {
    const go = device.go ?? (device.uid === hostUid && !isGoImpl(device) ? buildGoCompanion(device, nowMs) : null);
    return {
      ...device,
      agent_impl: device.agent_impl || (isGoImpl(device) ? "go" : ""),
      host_uid: device.host_uid || "",
      go,
    };
  });
  return { devices, hostUid };
}

// ------------------------------------------------------------------ updates ---

function makePackage(kind, version, filename, sizeBytes, notes, createdAtMs, latestVersion) {
  const urlRoot = kind === "goagent" ? "/api/v1/public/go-agent" : "/api/v1/public/agent";
  return {
    kind,
    version,
    filename,
    size_bytes: sizeBytes,
    sha256: demoHex(`${kind}:${version}:${filename}`),
    notes,
    created_at_ms: createdAtMs,
    download_url: `${urlRoot}/${version}/package`,
    latest: version === latestVersion,
  };
}

function buildUpdatesPayload(deviceList, nowMs) {
  const day = 86_400_000;
  const rollout = buildRollout(deviceList);
  const rolloutSet = new Set(rollout.uids);

  const packages = [
    makePackage(
      "agent",
      "0.3.6",
      "observatory-agent-0.3.6.zip",
      48_200_000,
      "演示包：连接稳定性与文件分块传输改进",
      nowMs - 2 * day,
      LATEST_PYTHON_VERSION,
    ),
    makePackage(
      "agent",
      "0.3.5",
      "observatory-agent-0.3.5.zip",
      47_900_000,
      "演示包：文件管理器分块写入",
      nowMs - 9 * day,
      LATEST_PYTHON_VERSION,
    ),
    makePackage(
      "agent",
      "0.3.4",
      "observatory-agent-0.3.4.zip",
      47_100_000,
      "演示包：时间线缩略图墙",
      nowMs - 20 * day,
      LATEST_PYTHON_VERSION,
    ),
  ];

  const goPackages = [
    makePackage(
      "goagent",
      "0.4.1",
      "observatory-goagent-0.4.1.zip",
      32_400_000,
      "演示包：Go 伴生受控端，仅手动灰度部署",
      nowMs - 4 * day,
      LATEST_GO_VERSION,
    ),
    makePackage(
      "goagent",
      "0.4.0",
      "observatory-goagent-0.4.0.zip",
      31_800_000,
      "演示包：Go 伴生受控端基础能力",
      nowMs - 12 * day,
      LATEST_GO_VERSION,
    ),
  ];

  const outdated = [];
  for (const device of deviceList) {
    if (!device || !device.uid || isGoImpl(device)) continue;
    if (device.presence?.state === "uninstalling" || device.presence?.state === "uninstalled") continue;
    if (rolloutSet.size > 0 && !rolloutSet.has(String(device.uid).toUpperCase())) continue;
    if (isOlderThan(device.agent_version, LATEST_PYTHON_VERSION)) {
      outdated.push({
        uid: String(device.uid),
        name: String(device.name || device.uid),
        version: device.agent_version || "未知",
      });
    }
  }

  return {
    server_version: PREVIEW_VERSION,
    latest_agent_version: LATEST_PYTHON_VERSION,
    outdated,
    rollout_uids: rollout.uids,
    rollout_active: rollout.active,
    packages,
    go_agent: {
      latest_version: LATEST_GO_VERSION,
      install_script_url: "/api/v1/public/go-agent/install.ps1",
      install_command: `powershell -NoProfile -ExecutionPolicy Bypass -Command "irm ${BASE_URL}/api/v1/public/go-agent/install.ps1 | iex"`,
      packages: goPackages,
    },
    mock: true,
  };
}

// ------------------------------------------------------------ misc payloads ---

const USER_FEATURES = [
  { key: "dss", label: "视频监控" },
  { key: "wall", label: "设备墙" },
  { key: "transfers", label: "文件取回" },
  { key: "backup", label: "归档" },
  { key: "updates", label: "更新" },
  { key: "audit", label: "审计" },
];

function buildUsersPayload(nowMs) {
  const day = 86_400_000;
  return {
    users: [
      {
        id: 1,
        username: "demo_duty_teacher",
        display_name: "演示·值班老师",
        enabled: true,
        permissions: ["dss"],
        created_at_ms: nowMs - 40 * day,
        updated_at_ms: nowMs - 2 * day,
      },
      {
        id: 2,
        username: "demo_media_manager",
        display_name: "演示·录播管理员",
        enabled: true,
        permissions: ["dss", "wall", "transfers"],
        created_at_ms: nowMs - 25 * day,
        updated_at_ms: nowMs - 5 * day,
      },
      {
        id: 3,
        username: "demo_auditor",
        display_name: "演示·审计访客（已停用）",
        enabled: false,
        permissions: ["audit"],
        created_at_ms: nowMs - 12 * day,
        updated_at_ms: nowMs - 1 * day,
      },
    ],
    features: USER_FEATURES,
    mock: true,
  };
}

export function buildFileTransfersPayload(deviceList, nowMs) {
  const pool = pickTransferDevices(deviceList);
  const minute = 60_000;
  const hour = 3_600_000;
  const day = 86_400_000;
  const fakeSha = "demo".repeat(16);

  const row = (index, id, status, name, remotePath, expected, received, extra = {}) => {
    const device = transferDeviceAt(pool, index);
    return {
      id,
      device_uid: device.uid,
      device_name: device.name,
      path: remotePath,
      name,
      expected_bytes: expected,
      received_bytes: received,
      status,
      error: extra.error ?? null,
      sha256: fakeSha,
      created_at_ms: extra.created_at_ms ?? nowMs,
      completed_at_ms: extra.completed_at_ms ?? null,
      expires_at_ms: extra.expires_at_ms ?? null,
      content_url: extra.content_url ?? null,
      mock: true,
    };
  };

  const readyCompleted = nowMs - 25 * minute;
  const items = [
    row(0, 106, "pending", "课堂观察记录.pdf", "D:\\演示资料\\课堂观察记录.pdf", 2_480_000, 0, {
      created_at_ms: nowMs - 20_000,
    }),
    row(1, 105, "running", "实验课照片打包.zip", "D:\\演示资料\\实验课照片打包.zip", 18_420_000, 7_160_000, {
      created_at_ms: nowMs - 90_000,
    }),
    row(0, 104, "ready", "演示课程表.xlsx", "C:\\Users\\demo\\Documents\\演示课程表.xlsx", 184_320, 184_320, {
      created_at_ms: nowMs - 30 * minute,
      completed_at_ms: readyCompleted,
      expires_at_ms: readyCompleted + day,
      content_url: "/api/v1/file-transfers/104/content",
    }),
    row(1, 103, "failed", "旧档案扫描件.dat", "D:\\演示资料\\旧档案扫描件.dat", 5_120_000, 1_200_000, {
      error: "演示：受控端在取回过程中离线",
      created_at_ms: nowMs - 2 * hour,
      completed_at_ms: nowMs - 110 * minute,
    }),
    row(0, 102, "cancelled", "临时导出.log", "D:\\演示资料\\临时导出.log", 42_000, 0, {
      created_at_ms: nowMs - 3 * hour,
      completed_at_ms: nowMs - 170 * minute,
    }),
    row(1, 101, "expired", "过期的巡检录像.zip", "D:\\演示资料\\过期的巡检录像.zip", 9_900_000, 9_900_000, {
      created_at_ms: nowMs - 3 * day,
      completed_at_ms: nowMs - 3 * day + hour,
      expires_at_ms: nowMs - 2 * day,
    }),
  ];

  return { items, server_time_ms: nowMs, mock: true };
}

function buildAgentSkillStatus() {
  return {
    // Boolean only: no key or credential value is ever emitted.
    api_key_set: true,
    exec_enabled_default: false,
    version: PREVIEW_VERSION,
    console_host: CONSOLE_HOST,
    mock: true,
  };
}

function buildInstallInfo() {
  return {
    enabled: true,
    enroll_required: true,
    version: PREVIEW_VERSION,
    console_host: CONSOLE_HOST,
    base_urls: [BASE_URL],
    script_url: "/api/v1/public/install.ps1",
    cmd_url: "/api/v1/public/install.cmd",
    artifacts: [
      {
        kind: "cmd",
        label: "安装程序 (.cmd)",
        filename: `Observatory-Install-${PREVIEW_VERSION}.cmd`,
        url: "/api/v1/public/install.cmd",
        hint: "演示数据：本地预览使用，不会真正安装",
      },
      {
        kind: "ps1",
        label: "安装脚本 (.ps1)",
        filename: `Observatory-Install-${PREVIEW_VERSION}.ps1`,
        url: "/api/v1/public/install.ps1?download=1",
        hint: "演示数据：本地预览使用，不会真正执行",
      },
    ],
    note: "演示环境：仅用于本地界面预览，不提供真实安装脚本或凭据。",
    mock: true,
  };
}

function buildHealthPayload(deviceList, nowMs) {
  return {
    ok: true,
    product: "observatory",
    version: PREVIEW_VERSION,
    server_time_ms: nowMs,
    uptime_s: 4 * 86_400 + 5_400,
    carriers: channelCounts(deviceList),
    mock: true,
  };
}

function buildSystemPayload(deviceList) {
  return {
    version: PREVIEW_VERSION,
    uptime_s: 4 * 86_400 + 5_400,
    devices: deviceList.length,
    frames: 41_820,
    commands: 12_904,
    pending_commands: 1,
    channels: channelCounts(deviceList),
    control_sessions: 0,
    storage: {
      frames_bytes: 7_516_192_768,
      thumbs_bytes: 812_000_000,
      db_bytes: 204_000_000,
      disk_total: 1_099_511_627_776,
      disk_free: 734_003_200_000,
    },
    base_urls: [BASE_URL],
    console_host: CONSOLE_HOST,
    install: buildInstallInfo(),
    mock: true,
  };
}

function buildBackupOverview(nowMs) {
  return {
    configured: true,
    archive_enabled: true,
    repo: "demo-owner/observatory-preview-archive",
    branch: "main",
    summary: {
      statuses: { 待上传: 3, 已上传: 412, 失败: 1, 已删除: 58 },
      pending: 3,
      failed: 1,
      uploaded: 412,
      deleted: 58,
      enqueued: 474,
      verify_failed: 2,
      queue_full: 0,
      remote_deleted: 58,
      worker_errors: 3,
      queue_size: 3,
      worker_running: true,
      last_error: "",
    },
    recent_failures: [
      {
        id: 5,
        device_id: 1,
        frame_id: "4105",
        day: "2026-12-28",
        remote_path: "obs-archive/demo-device/2026-12-28/f4105.jpg",
        status: "失败",
        attempts: 4,
        created_at_ms: nowMs - 86_400_000,
        uploaded_at_ms: null,
        error: "演示：远端归档返回 503，重试 4 次仍失败",
      },
    ],
    statuses: ["待上传", "已上传", "失败", "已删除"],
    server_time_ms: nowMs,
    mock: true,
  };
}

function buildSessionPayload(req) {
  const authenticated = Boolean(req?.headers?.authorization);
  return {
    authenticated,
    totp_enabled: false,
    role: "admin",
    username: "demo-admin",
    display_name: "演示管理员",
    permissions: USER_FEATURES.map((feature) => feature.key),
    version: PREVIEW_VERSION,
    console_host: CONSOLE_HOST,
    base_urls: [BASE_URL],
    mock: true,
  };
}

// --------------------------------------------------------------- entry point ---

export function previewData(req, res, { json, env, now, devices } = {}) {
  if (!req || req.method !== "GET") return false;

  let pathname;
  try {
    pathname = new URL(String(req.url || "/"), "https://preview.invalid").pathname;
  } catch {
    return false;
  }

  const nowFn = typeof now === "function" ? now : () => Date.now();
  const nowMs = nowFn();
  const deviceList = deviceListFrom(devices);

  const writeJson = (status, body) => {
    if (typeof json === "function") {
      json(res, status, body);
      return true;
    }
    if (!res || typeof res.writeHead !== "function" || typeof res.end !== "function") return false;
    res.writeHead(status, { "Content-Type": "application/json", "Cache-Control": "no-store" });
    res.end(JSON.stringify(body));
    return true;
  };

  const send = (payload) => {
    const body =
      typeof env === "function"
        ? env(payload)
        : { data: payload, server_time_ms: nowMs };
    return writeJson(200, body);
  };

  // DSS status / camera directory / server-side recording metadata.
  if (pathname === "/api/v1/dss/status") {
    return send({
      configured: true,
      session_cached: true,
      accounts_total: 15,
      accounts_ready: 15,
      channels_cached: PREVIEW_CAMERAS.length,
      mock: true,
    });
  }

  if (pathname === "/api/v1/dss/cameras") {
    return send({ cameras: PREVIEW_CAMERAS, mock: true });
  }

  if (pathname === "/api/v1/dss/record/tasks") {
    return send({
      tasks: buildRecordTasks(nowMs),
      storage: buildStorageInfo(),
      mock: true,
    });
  }

  if (pathname === "/api/v1/dss/record/files") {
    return send({ files: RECORD_FILES, mock: true });
  }

  if (pathname === "/api/v1/dss/record/webdav/config") {
    return send({ config: buildWebdavConfig(nowMs), mock: true });
  }

  // Console users, staged file transfers and Agent access status.
  if (pathname === "/api/v1/users") {
    return send(buildUsersPayload(nowMs));
  }

  if (pathname === "/api/v1/file-transfers") {
    return send(buildFileTransfersPayload(deviceList, nowMs));
  }

  if (pathname === "/api/v1/console/agent-skill/status") {
    return send(buildAgentSkillStatus());
  }

  // Update page: Python packages + Go companion packages + rollout list.
  if (pathname === "/api/v1/updates") {
    return send({ ...buildUpdatesPayload(deviceList, nowMs), server_time_ms: nowMs });
  }

  // System health and detailed status + settings/install shown on those pages.
  if (pathname === "/api/v1/health") {
    // Public liveness endpoint is intentionally un-enveloped, matching main.py.
    return writeJson(200, buildHealthPayload(deviceList, nowMs));
  }

  if (pathname === "/api/v1/system") {
    return send({ ...buildSystemPayload(deviceList), server_time_ms: nowMs });
  }

  if (pathname === "/api/v1/settings") {
    return send({
      values: buildSettingValues(deviceList),
      specs: SETTING_SPECS,
      server_version: PREVIEW_VERSION,
      console_host: CONSOLE_HOST,
      base_urls: [BASE_URL],
      server_time_ms: nowMs,
      mock: true,
    });
  }

  if (pathname === "/api/v1/install") {
    return send(buildInstallInfo());
  }

  // Device DTOs with the Go/Python implementation fields the wall/update pages
  // read; derived from the caller's existing mock device list (no duplication).
  if (pathname === "/api/v1/devices") {
    const { devices: decorated } = decorateDevices(deviceList, nowMs);
    const counts = channelCounts(deviceList);
    return send({
      devices: decorated,
      server_version: PREVIEW_VERSION,
      channels: { ws: counts.ws ?? 0, poll: counts.poll ?? 0 },
      server_time_ms: nowMs,
      mock: true,
    });
  }

  if (/^\/api\/v1\/devices\/[^/]+$/.test(pathname)) {
    let uid;
    try {
      uid = decodeURIComponent(pathname.slice("/api/v1/devices/".length));
    } catch {
      uid = pathname.slice("/api/v1/devices/".length);
    }
    const { devices: decorated } = decorateDevices(deviceList, nowMs);
    const found = decorated.find((device) => device.uid === uid);
    if (!found) return false;
    return send({ device: found, server_time_ms: nowMs, mock: true });
  }

  const effectiveMatch = /^\/api\/v1\/settings\/effective\/([^/]+)$/.exec(pathname);
  if (effectiveMatch) {
    let uid;
    try {
      uid = decodeURIComponent(effectiveMatch[1]);
    } catch {
      uid = effectiveMatch[1];
    }
    const { hostUid } = decorateDevices(deviceList, nowMs);
    const settings = buildSettingValues(deviceList);
    if (uid === hostUid) settings.go_features = "files,screenshot";
    return send({
      uid,
      settings,
      server_time_ms: nowMs,
      mock: true,
    });
  }

  // Clean browser-facing metadata so previews never point at real hosts.
  if (pathname === "/api/v1/auth/session") {
    return send({ ...buildSessionPayload(req), server_time_ms: nowMs });
  }

  if (pathname === "/api/v1/public/bootstrap") {
    return send({ base_urls: [BASE_URL], mock: true });
  }

  if (pathname === "/api/v1/backup") {
    return send(buildBackupOverview(nowMs));
  }

  return false;
}
