import fs from "node:fs";
import path from "node:path";

export const OUT = path.resolve(process.env.STUDIO_ASSETS_DIR || ".context/studio-assets");

export function updateManifest(patch) {
  const manifestPath = path.join(OUT, "manifest.json");
  let cur = { avatars: {}, props: {}, animations: {}, textures: {}, hdri: null, hdris: {} };
  if (fs.existsSync(manifestPath)) {
    try {
      cur = { ...cur, ...JSON.parse(fs.readFileSync(manifestPath, "utf8")) };
    } catch {
      // An unreadable manifest is rebuilt from this batch.
    }
  }
  const next = {
    ...cur,
    ...patch,
    avatars: { ...(cur.avatars || {}), ...(patch.avatars || {}) },
    props: { ...(cur.props || {}), ...(patch.props || {}) },
    animations: { ...(cur.animations || {}), ...(patch.animations || {}) },
    textures: { ...(cur.textures || {}), ...(patch.textures || {}) },
    hdris: { ...(cur.hdris || {}), ...(patch.hdris || {}) },
    updatedAt: new Date().toISOString(),
  };
  fs.mkdirSync(OUT, { recursive: true });
  fs.writeFileSync(manifestPath, JSON.stringify(next, null, 2) + "\n");
}
