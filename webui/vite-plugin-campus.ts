import { readFile } from "node:fs/promises";
import path from "node:path";
import { promisify } from "node:util";
import { gzip } from "node:zlib";
import type { Plugin } from "vite";
import { readCampusMesh } from "./src/lib/campus-mesh";

const compress = promisify(gzip);

async function pack(source: Uint8Array) {
  const bytes = new Uint8Array(source);
  readCampusMesh(bytes, "pack");
  return compress(bytes, { level: 9 });
}

// Keep the original hashed URL as a fallback. The sidecar is opaque binary,
// not HTTP Content-Encoding: gzip, so ordinary static hosting is sufficient.
export function campusMeshes(): Plugin {
  return {
    name: "campus-meshes",
    configureServer(server) {
      server.middlewares.use(async (req, res, next) => {
        const match = /^\/src\/assets\/campus\/([a-z0-9_]+\.bin)\.qsgz$/.exec(req.url?.split("?")[0] ?? "");
        if (!match) return next();
        try {
          const source = await readFile(path.join(server.config.root, "src/assets/campus", match[1]));
          const bytes = await pack(source);
          res.setHeader("Content-Type", "application/octet-stream");
          res.setHeader("Cache-Control", "no-cache");
          res.end(bytes);
        } catch (error) {
          next(error);
        }
      });
    },
    async generateBundle(_, bundle) {
      for (const asset of Object.values(bundle)) {
        if (asset.type !== "asset" || typeof asset.source === "string") continue;
        if (!asset.originalFileNames.some((file) => file.startsWith("src/assets/campus/") && file.endsWith(".bin"))) continue;
        this.emitFile({ type: "asset", fileName: `${asset.fileName}.qsgz`, source: await pack(asset.source) });
      }
    },
  };
}
