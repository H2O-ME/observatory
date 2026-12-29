import { readCampusMesh, type PackedGroup } from "./campus-mesh";

// Just 16 immutable assets (13 MB decoded). Keep promises, not WebGL handles,
// so both views and a restored WebGL context can reuse the same buffers.
const meshes = new Map<string, Promise<PackedGroup[]>>();

async function fetchMesh(url: string, required: readonly string[], packed: boolean) {
  const response = await fetch(packed ? url.replace(/\.bin(?=\?|$)/, ".bin.qsgz") : url);
  if (!response.ok) throw new Error(`HTTP ${response.status}`);
  const data = packed
    ? await new Response(response.body!.pipeThrough(new DecompressionStream("gzip"))).arrayBuffer()
    : await response.arrayBuffer();
  const groups = readCampusMesh(new Uint8Array(data), packed ? "unpack" : "raw");
  if (!required.every((name) => groups.some((group) => group.name === name && group.batches.length))) {
    throw new Error("campus mesh mismatch");
  }
  return groups;
}

export function loadCampusMesh(url: string, required: readonly string[]) {
  if (!url) return Promise.reject(new Error("campus asset missing"));
  const existing = meshes.get(url);
  if (existing) return existing;
  const request = typeof DecompressionStream === "function"
    ? fetchMesh(url, required, true).catch(() => fetchMesh(url, required, false))
    : fetchMesh(url, required, false);
  meshes.set(url, request);
  // A failed prefetch must never poison retry or a later explicit selection.
  void request.catch(() => meshes.delete(url));
  return request;
}
