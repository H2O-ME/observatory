/**
 * In-memory preview filesystem & retrieval tasks.
 *
 * Never touches real files, devices or network services:
 * - Trees live in a Map per device uid; seeded from the mock device's disk list.
 * - Uploaded bytes are counted only; content is discarded.
 * - Downloaded transfer content is a clearly labelled demo text sample.
 */
import { buildFileTransfersPayload } from "./preview-data.mjs";

const CHUNK_MAX = 1024 * 1024;
const UPLOAD_MAX = 512 * 1024 * 1024;
const DAY = 86_400_000;
const NOW = () => Date.now();

function normPath(input) {
  const p = String(input || "").replace(/\//g, "\\").trim();
  const m = /^([a-z]):/i.exec(p);
  if (!m) return "";
  const rest = p.slice(2).replace(/\\+/g, "\\").replace(/\\+$/, "");
  return `${m[1].toUpperCase()}:${rest.startsWith("\\") ? rest : rest ? `\\${rest}` : "\\"}`;
}

function keyOf(p) {
  return normPath(p).toLowerCase();
}

function parentOf(p) {
  const n = normPath(p);
  if (/^[A-Z]:\\$/i.test(n)) return null;
  const idx = n.lastIndexOf("\\");
  return idx <= 2 ? `${n.slice(0, 2)}\\` : n.slice(0, idx);
}

function baseOf(p) {
  const n = normPath(p);
  return n.slice(n.lastIndexOf("\\") + 1);
}

function joinWin(dir, name) {
  const d = normPath(dir);
  return d.endsWith("\\") ? `${d}${name}` : `${d}\\${name}`;
}

function entryOut(node) {
  return {
    name: node.name,
    path: node.path,
    is_dir: node.isDir,
    size: node.isDir ? 0 : node.size,
    device_time_ms: node.mtimeMs,
    hidden: Boolean(node.hidden),
    drive: node.drive,
    free: node.free ?? 0,
    filesystem: node.filesystem ?? "",
  };
}

function patternMatch(name, pattern) {
  const clean = String(pattern || "").trim().replace(/^\*+|\*+$/g, "").toLowerCase();
  if (!clean) return true;
  if (!/[*?[\]]/.test(clean)) return name.toLowerCase().includes(clean);
  const rx = clean
    .replace(/[.+^${}()|\\]/g, "\\$&")
    .replace(/\*/g, ".*")
    .replace(/\?/g, ".");
  try {
    return new RegExp(`^${rx}$`, "i").test(name);
  } catch {
    return name.toLowerCase().includes(clean);
  }
}

function seedDeviceTree(device, t0) {
  const map = new Map();
  const rawDisks = Array.isArray(device.sysinfo?.disks) && device.sysinfo.disks.length
    ? device.sysinfo.disks
    : [{ mount: "C:", total: 40_000_000_000, free: 12_000_000_000 }];
  const drives = rawDisks.map((d) => {
    const root = `${String(d.mount).slice(0, 2).toUpperCase()}\\`;
    return { root, drive: root.slice(0, 2), size: d.total || 0, free: d.free || 0, filesystem: "NTFS" };
  });

  const addDir = (p, t = t0 - DAY * 30) => {
    const full = normPath(p);
    map.set(keyOf(full), {
      name: full.endsWith("\\") && /^[A-Z]:\\$/i.test(full) ? full : baseOf(full),
      path: full,
      isDir: true, size: 0, mtimeMs: t, hidden: false, drive: full.slice(0, 2),
    });
  };
  const addFile = (p, size, daysAgo = 3, hidden = false) => {
    const full = normPath(p);
    map.set(keyOf(full), {
      name: baseOf(full), path: full, isDir: false, size: Math.max(1, size),
      mtimeMs: t0 - daysAgo * DAY, hidden, drive: full.slice(0, 2),
    });
  };

  for (const d of drives) addDir(d.root, t0 - DAY * 120);

  addDir("C:\\Windows");
  addDir("C:\\Program Files", t0 - DAY * 90);
  addDir("C:\\Program Files (x86)", t0 - DAY * 90);
  addDir("C:\\ProgramData", t0 - DAY * 60);
  addDir("C:\\Users");
  addDir("C:\\Users\\Public");
  addDir("C:\\Users\\Public\\Documents");
  addDir("C:\\Users\\Public\\Desktop");
  addDir("C:\\Temp", t0 - DAY * 6);
  addFile("C:\\Windows\\System32\\kernel32.dll", 812_544, 120);
  addFile("C:\\Windows\\win.ini", 512, 200);
  addFile("C:\\Program Files\\observatory\\agent.exe", 4_812_800, 12);
  addFile("C:\\Users\\Public\\Desktop\\使用说明.txt", 2_048, 30);
  addFile("C:\\Users\\Public\\Documents\\交接说明.docx", 48_640, 5);
  addFile("C:\\Users\\Public\\Documents\\排班表.xlsx", 26_112, 2);
  addFile("C:\\Temp\\agent.log", 186_420, 1);
  addFile("C:\\Temp\\update.log", 64_200, 7);
  addFile("C:\\pagefile.sys", 2_147_483_648, 1, true);

  if (drives.some((d) => d.drive === "D:")) {
    addDir("D:\\演示资料", t0 - DAY * 20);
    addDir("D:\\演示资料\\照片归档", t0 - DAY * 8);
    addDir("D:\\备份", t0 - DAY * 45);
    addFile("D:\\演示资料\\课堂观察记录.pdf", 2_480_000, 1);
    addFile("D:\\演示资料\\实验课照片打包.zip", 18_420_000, 2);
    addFile("D:\\演示资料\\旧档案扫描件.dat", 5_120_000, 40);
    addFile("D:\\演示资料\\临时导出.log", 42_000, 3);
    addFile("D:\\演示资料\\照片归档\\README.txt", 1_024, 8);
    addFile("D:\\备份\\配置导出.json", 18_432, 14);
  }

  return { map, drives, rootMeta: new Map(drives.map((d) => [d.drive.toLowerCase(), d])) };
}

export function createPreviewFiles({ devices = [], now = NOW, json, env } = {}) {
  const trees = new Map();
  const transfers = new Map();
  const readyAt = new Map();
  let nextId = 200;

  for (const row of buildFileTransfersPayload(devices, now()).items) {
    transfers.set(row.id, { ...row });
  }

  const treeFor = (uid) => {
    const dev = devices.find((d) => String(d.uid) === String(uid));
    if (!dev || !dev.presence?.capabilities?.files) return null;
    let tree = trees.get(dev.uid);
    if (!tree) {
      tree = seedDeviceTree(dev, now());
      trees.set(dev.uid, tree);
    }
    return { dev, tree };
  };

  const send = (res, status, payload) => json(res, status, env(payload));
  const fail = (res, status, code, message) => {
    json(res, status, { code, message, retryable: false });
  };

  const listAt = (tree, rawPath) => {
    const driveList = tree.drives.map((d) => ({
      name: `本地磁盘 (${d.drive})`, path: d.root, is_dir: true, size: d.size,
      device_time_ms: 0, hidden: false, drive: d.drive, free: d.free, filesystem: d.filesystem,
    }));
    if (!rawPath) {
      return { path: "", parent: null, entries: [], drives: driveList, truncated: false, server_time_ms: now() };
    }
    const n = normPath(rawPath);
    if (!tree.rootMeta.has(n.slice(0, 2).toLowerCase())) return { error: `找不到驱动器：${rawPath}` };
    const self = tree.map.get(keyOf(n));
    if (!self || !self.isDir) return { error: `找不到目录：${rawPath}` };
    const prefix = n.endsWith("\\") ? n.toLowerCase() : `${n.toLowerCase()}\\`;
    const entries = [];
    for (const item of tree.map.values()) {
      if (item.path.toLowerCase() === n.toLowerCase()) continue;
      if (item.path.toLowerCase().startsWith(prefix)) {
        const rest = item.path.slice(prefix.length);
        if (rest && !rest.includes("\\")) entries.push(entryOut(item));
      }
    }
    entries.sort((a, b) => (a.is_dir !== b.is_dir ? (a.is_dir ? -1 : 1) : a.name.localeCompare(b.name, "zh-CN")));
    const parent = parentOf(n);
    return {
      path: n,
      parent: parent && tree.map.get(keyOf(parent))?.isDir ? parent : null,
      entries,
      drives: driveList,
      truncated: false,
      server_time_ms: now(),
    };
  };

  const doOp = (tree, body) => {
    const op = String(body?.op || "");
    if (op === "drives") {
      const listing = listAt(tree, tree.drives[0].root);
      return { data: { drives: listing.drives, path: "" } };
    }
    if (op === "list") {
      const listing = listAt(tree, body.path);
      if (listing.error) throw new Error(listing.error);
      return { data: listing };
    }
    if (op === "search") {
      const root = normPath(body.path);
      const prefix = `${root.replace(/\\$/, "")}\\`.toLowerCase();
      const entries = [];
      let truncated = false;
      for (const node of tree.map.values()) {
        if (node.path.toLowerCase() === root.toLowerCase()) continue;
        const p = node.path.toLowerCase();
        if (!p.startsWith(prefix)) continue;
        if (!body.recursive && p.slice(prefix.length).includes("\\")) continue;
        if (patternMatch(node.name, body.pattern)) {
          entries.push(entryOut(node));
          if (entries.length >= 500) { truncated = true; break; }
        }
      }
      return { data: { entries, truncated, path: root } };
    }
    if (op === "stat") {
      const node = tree.map.get(keyOf(body.path));
      if (!node) throw new Error(`找不到路径：${body.path}`);
      return { data: entryOut(node) };
    }
    if (["read", "write", "hash"].includes(op)) throw new Error("读写请使用 /files/raw 分片接口");

    const src = normPath(body.path);
    const srcKey = keyOf(src);
    if (op === "mkdir") {
      if (tree.map.has(srcKey)) throw new Error(`已存在：${src}`);
      if (src !== `${src.slice(0, 2)}\\` && !tree.map.get(keyOf(parentOf(src)))?.isDir) {
        throw new Error(`上级目录不存在：${parentOf(src)}`);
      }
      tree.map.set(srcKey, {
        name: baseOf(src), path: src, isDir: true, size: 0, mtimeMs: now(), hidden: false, drive: src.slice(0, 2),
      });
      return { data: { path: src } };
    }
    if (op === "delete") {
      const node = tree.map.get(srcKey);
      if (!node) throw new Error(`找不到文件或目录：${src}`);
      const prefix = `${src.toLowerCase()}\\`;
      if (node.isDir && !body.recursive) {
        const hasChild = [...tree.map.keys()].some((k) => k !== srcKey && k.startsWith(prefix));
        if (hasChild) throw new Error(`目录非空：${src}`);
      }
      for (const k of Array.from(tree.map.keys())) {
        if (k === srcKey || k.startsWith(prefix)) tree.map.delete(k);
      }
      return { data: { path: src } };
    }
    if (["rename", "copy", "move"].includes(op)) {
      const node = tree.map.get(srcKey);
      if (!node) throw new Error(`找不到源路径：${src}`);
      let target = normPath(String(body.target || ""));
      if (!target) throw new Error("缺少目标路径");
      const dstNode = tree.map.get(keyOf(target));
      if (op !== "rename" && dstNode?.isDir) target = joinWin(target, node.name);
      if (keyOf(target) === srcKey) throw new Error("目标路径与源路径相同");
      const dstParent = parentOf(target);
      if (dstParent && !tree.map.get(keyOf(dstParent))?.isDir) throw new Error(`目标目录不存在：${dstParent}`);
      if (op !== "copy" && tree.map.has(keyOf(target))) throw new Error(`目标已存在：${target}`);

      const srcLower = src.toLowerCase();
      if (node.isDir && srcLower !== `${src.slice(0, 2)}\\`.toLowerCase()) {
        if (target.toLowerCase().startsWith(`${srcLower}\\`)) throw new Error("不能把文件夹移动到它自己的子目录中");
        const oldNodes = [...tree.map.values()].filter((item) => {
          const k = item.path.toLowerCase();
          return k === srcLower || k.startsWith(`${srcLower}\\`);
        });
        if (op !== "copy") for (const item of oldNodes) tree.map.delete(keyOf(item.path));
        for (const item of oldNodes) {
          const nextPath = target + item.path.slice(src.length);
          tree.map.set(keyOf(nextPath), {
            ...item,
            path: nextPath,
            name: baseOf(nextPath),
            mtimeMs: op === "copy" ? now() : item.mtimeMs,
          });
        }
      } else {
        if (op !== "copy") tree.map.delete(srcKey);
        tree.map.set(keyOf(target), {
          ...node, path: target, name: baseOf(target),
          mtimeMs: op === "copy" ? now() : node.mtimeMs,
        });
      }
      return { data: { path: src, target } };
    }
    throw new Error(`不允许的文件操作: ${op}`);
  };

  const refreshTransfer = (row) => {
    const t = now();
    if (row.status === "pending" || row.status === "running") {
      if (!readyAt.has(row.id)) readyAt.set(row.id, row.created_at_ms + 12_000);
      const start = row.created_at_ms || t - 1000;
      const end = readyAt.get(row.id);
      const ratio = Math.max(0, Math.min(1, (t - start) / Math.max(1, end - start)));
      if (t >= end || row.id < 200 && row.status === "ready") {
        if (t >= end) {
          row.status = "ready";
          row.received_bytes = row.expected_bytes || row.received_bytes || 1024;
          row.expected_bytes = row.received_bytes;
          row.completed_at_ms = end;
          row.expires_at_ms = end + DAY;
          row.content_url = `/api/v1/file-transfers/${row.id}/content`;
        }
      } else {
        row.status = "running";
        row.received_bytes = Math.floor((row.expected_bytes || 1) * ratio);
      }
    }
    return row;
  };

  const readBody = (req) =>
    new Promise((resolve) => {
      const chunks = [];
      req.on("data", (c) => chunks.push(c));
      req.on("end", () => {
        try {
          const text = Buffer.concat(chunks).toString("utf8");
          resolve(text ? JSON.parse(text) : {});
        } catch {
          resolve({});
        }
      });
    });

  return function previewFiles(req, res, url) {
    const { pathname } = url;
    const method = req.method || "GET";

    if (/^\/api\/v1\/devices\/[^/]+\/files\/raw$/.test(pathname) && method === "PUT") {
      const uid = decodeURIComponent(pathname.split("/")[4]);
      const info = treeFor(uid);
      const target = normPath(url.searchParams.get("path"));
      const offset = Math.max(0, Number(url.searchParams.get("offset") || 0));
      const truncate = url.searchParams.get("truncate") === "true";
      if (!info) {
        fail(res, 400, "UNSUPPORTED", "设备当前不可操作文件");
        req.resume();
        return true;
      }
      let bytes = 0;
      req.on("data", (c) => { bytes += c.length; });
      req.on("end", () => {
        const { tree } = info;
        const existing = tree.map.get(keyOf(target));
        if (bytes > CHUNK_MAX || offset + bytes > UPLOAD_MAX || (bytes === 0 && !truncate)) {
          return fail(res, 400, "BAD_REQUEST", "分片为空、超过 1 MiB 或超出文件上传上限");
        }
        if (existing?.isDir) return fail(res, 400, "BAD_REQUEST", "目标是目录，不能写入文件");
        const parent = parentOf(target);
        if (parent && !tree.map.get(keyOf(parent))?.isDir) {
          return fail(res, 400, "BAD_REQUEST", `上级目录不存在：${parent}`);
        }
        const nextSize = truncate ? offset + bytes : Math.max(existing?.size || 0, offset + bytes);
        tree.map.set(keyOf(target), {
          name: baseOf(target), path: target, isDir: false, size: nextSize,
          mtimeMs: now(), hidden: false, drive: target.slice(0, 2),
        });
        send(res, 200, { ok: true, op: "write", data: { path: target, size: nextSize, written: bytes }, error: null, elapsed_ms: 2 });
      });
      return true;
    }

    if (!pathname.startsWith("/api/v1/devices/") && !pathname.startsWith("/api/v1/file-transfers")) return false;

    if (pathname === "/api/v1/file-transfers" && method === "GET") {
      const items = [...transfers.values()].map(refreshTransfer).sort((a, b) => b.id - a.id);
      send(res, 200, { items, server_time_ms: now() });
      return true;
    }

    const transferMatch = /^\/api\/v1\/file-transfers\/(\d+)(?:\/(resume|content))?$/.exec(pathname);
    if (transferMatch) {
      const id = Number(transferMatch[1]);
      const sub = transferMatch[2] || "";
      const row = transfers.get(id);
      if (!row) { fail(res, 404, "GONE", "取回任务不存在或已过期"); return true; }
      if (sub === "content" && method === "GET") {
        refreshTransfer(row);
        const sample = Buffer.from(
          `【Observatory 本地预览演示样本，非真实设备文件】\r\n\r\n原文件路径：${row.path}\r\n标注大小：${row.expected_bytes} 字节\r\n此内容仅用于本地 WebUI 预览下载闭环测试。\r\n`,
          "utf8",
        );
        res.writeHead(200, {
          "Content-Type": "text/plain; charset=utf-8",
          "Content-Length": sample.length,
          "Content-Disposition": `attachment; filename="preview-sample-${id}.txt"`,
          "Cache-Control": "no-store",
        });
        res.end(sample);
        return true;
      }
      if (sub === "resume" && method === "POST") {
        const offset = Math.max(0, row.received_bytes || 0);
        row.status = "pending";
        row.error = null;
        row.created_at_ms = now();
        readyAt.set(row.id, now() + 5000);
        send(res, 200, { ok: true, resume_offset: offset });
        return true;
      }
      if (!sub && method === "DELETE") {
        transfers.delete(id);
        readyAt.delete(id);
        send(res, 200, { ok: true });
        return true;
      }
      return false;
    }

    const m = /^\/api\/v1\/devices\/([^/]+)\/files(\/op|\/transfers)?$/.exec(pathname);
    if (!m) return false;
    const uid = decodeURIComponent(m[1]);
    const sub = m[2] || "";
    const info = treeFor(uid);
    if (!info) { fail(res, 400, "UNSUPPORTED", "设备当前不可操作文件"); return true; }

    if (!sub && method === "GET") {
      const result = listAt(info.tree, url.searchParams.get("path") || "");
      if (result.error) { fail(res, 400, "BAD_REQUEST", result.error); return true; }
      send(res, 200, result);
      return true;
    }

    if (sub === "/op" && method === "POST") {
      const handle = (body) => {
        try {
          const out = doOp(info.tree, body || {});
          send(res, 200, { ok: true, op: body?.op || "", data: out.data, error: null, elapsed_ms: 2 });
        } catch (err) {
          fail(res, 400, "BAD_REQUEST", err instanceof Error ? err.message : "操作失败");
        }
      };
      if (req.body !== undefined) handle(req.body);
      else readBody(req).then(handle);
      return true;
    }

    if (sub === "/transfers" && method === "POST") {
      const create = (body) => {
        const remote = normPath(body?.path);
        const node = info.tree.map.get(keyOf(remote));
        if (!node || node.isDir) {
          fail(res, 400, "BAD_REQUEST", `只能取回已存在的文件：${remote}`);
          return;
        }
        const id = nextId++;
        const row = {
          id, device_uid: info.dev.uid, device_name: info.dev.name || info.dev.uid,
          path: remote, name: node.name, expected_bytes: node.size, received_bytes: 0,
          status: "pending", error: null, sha256: "", created_at_ms: now(),
          completed_at_ms: null, expires_at_ms: null, content_url: null, mock: true,
        };
        transfers.set(id, row);
        readyAt.set(id, now() + 6500);
        send(res, 200, refreshTransfer(row));
      };
      if (req.body !== undefined) create(req.body);
      else readBody(req).then(create);
      return true;
    }

    return false;
  };
}
