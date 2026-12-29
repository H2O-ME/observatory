export interface PackedGroup {
  name: string;
  batches: Array<{ verts: Uint8Array; indices: Uint8Array }>;
  ox: number;
  oy: number;
  oz: number;
}

// QSCN stores interleaved vertices. Group like bytes and delta-code each column
// before gzip. Headers stay in place, so the same reader handles both layouts.
type Layout = "raw" | "pack" | "unpack";

function transform(data: Uint8Array, rows: number, stride: number, layout: Layout) {
  if (layout === "raw") return;
  const output = new Uint8Array(data.length);
  for (let col = 0; col < stride; col++) {
    let prev = 0;
    let i = col * rows;
    if (layout === "pack") {
      for (let j = col; j < data.length; j += stride) {
        output[i++] = data[j] - prev;
        prev = data[j];
      }
    } else {
      for (let j = col; j < data.length; j += stride) {
        prev = (prev + data[i++]) & 255;
        output[j] = prev;
      }
    }
  }
  data.set(output);
}

/** The two transform modes mutate their input; returned GPU views share its buffer. */
export function readCampusMesh(bytes: Uint8Array, layout: Layout = "raw"): PackedGroup[] {
  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  if (bytes.length < 12 || view.getUint32(0, false) !== 0x5153434e || view.getUint16(4, true) !== 5) {
    throw new Error("bad QSCN v5 mesh magic");
  }
  const decoder = new TextDecoder();
  const groups: PackedGroup[] = [];
  let offset = 12;
  const read = (count: number, stride: number) => {
    const end = offset + count * stride;
    if (end > bytes.length) throw new Error("truncated QSCN batch");
    const data = bytes.subarray(offset, end);
    transform(data, count, stride, layout);
    offset = end;
    return data;
  };
  for (let g = 0; g < view.getUint16(6, true); g++) {
    const count = view.getUint32(offset, true);
    const ox = view.getFloat32(offset + 4, true);
    const oy = view.getFloat32(offset + 8, true);
    const oz = view.getFloat32(offset + 12, true);
    const nameLen = view.getUint8(offset + 20);
    offset += 24;
    const name = decoder.decode(bytes.subarray(offset, offset + nameLen));
    offset += nameLen;
    const batches: PackedGroup["batches"] = [];
    for (let b = 0; b < count; b++) {
      const vertices = view.getUint32(offset, true);
      const indices = view.getUint32(offset + 4, true);
      offset += 8;
      batches.push({ verts: read(vertices, 12), indices: read(indices, 2) });
    }
    groups.push({ name, batches, ox, oy, oz });
  }
  if (offset !== bytes.length) throw new Error("invalid QSCN length");
  return groups;
}
