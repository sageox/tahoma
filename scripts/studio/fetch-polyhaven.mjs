#!/usr/bin/env node
// Downloads CC0 PBR textures, studio HDRI, and selected hero glTF props from Poly Haven
// into .context/studio-assets/ and updates manifest.json.
import fs from "node:fs";
import path from "node:path";
import { OUT, updateManifest } from "./manifest.mjs";

const UA = "TahomaStudio/1.0";

async function fetchJSON(url) {
  const res = await fetch(url, { headers: { "User-Agent": UA } });
  if (!res.ok) throw new Error(`HTTP ${res.status} for ${url}`);
  return res.json();
}

async function downloadFile(url, dest) {
  if (fs.existsSync(dest) && fs.statSync(dest).size > 0) return;
  fs.mkdirSync(path.dirname(dest), { recursive: true });
  const res = await fetch(url, { headers: { "User-Agent": UA } });
  if (!res.ok) throw new Error(`HTTP ${res.status} downloading ${url}`);
  const buf = Buffer.from(await res.arrayBuffer());
  fs.writeFileSync(dest, buf);
}

const TEXTURES = {
  oak_floor: "wood_floor",
  walnut: "natural_walnut_veneer",
  brick: "brick_wall_04",
  plaster: "clay_plaster",
  concrete: "brushed_concrete",
};

const HDRI_SLOTS = {
  morning: "art_studio",
  golden: "studio_small_08",
  night: "moonless_golf",
};

// Download 1K PBR maps (Diffuse, Normal GL, Roughness) for each surface material
async function fetchTextures() {
  const results = {};
  for (const [slot, id] of Object.entries(TEXTURES)) {
    console.log(`[polyhaven] texture ${slot} <- ${id}`);
    const files = await fetchJSON(`https://api.polyhaven.com/files/${id}`);
    const maps = {};
    const wanted = [
      ["map", files.Diffuse],
      ["normalMap", files.nor_gl],
      ["roughnessMap", files.Rough],
    ];
    for (const [key, entry] of wanted) {
      const res1k = entry?.["1k"];
      const picked = res1k?.jpg || res1k?.png;
      if (!picked?.url) continue;
      const ext = picked.url.endsWith(".png") ? "png" : "jpg";
      const rel = `textures/${slot}_${key}.${ext}`;
      await downloadFile(picked.url, path.join(OUT, rel));
      maps[key] = rel;
    }
    results[slot] = maps;
  }
  return results;
}

async function fetchHDRIs() {
  const hdris = {};
  for (const [slot, id] of Object.entries(HDRI_SLOTS)) {
    try {
      console.log(`[polyhaven] hdri ${slot} <- ${id}`);
      const files = await fetchJSON(`https://api.polyhaven.com/files/${id}`);
      const picked = files.hdri?.["1k"]?.hdr || files.hdri?.["2k"]?.hdr;
      if (!picked?.url) {
        console.warn("[polyhaven] no .hdr found for", id);
        continue;
      }
      const rel = `hdris/${id}.hdr`;
      await downloadFile(picked.url, path.join(OUT, rel));
      hdris[slot] = rel;
    } catch (err) {
      console.warn(`[polyhaven] skipping optional hdri ${slot} (${id}):`, err.message);
    }
  }
  return { hdri: hdris.morning || Object.values(hdris)[0] || null, hdris };
}

const PROPS = {
  plant_tall: "potted_plant_02",
  plant_small: "potted_plant_04",
  plant_broad: "potted_plant_01",
  desk_lamp: "desk_lamp_arm_01",
  wood_chair: "dining_chair_02",
  lounge_chair: "mid_century_lounge_chair",
  books: "book_encyclopedia_set_01",
};

function safeJoin(baseDir, relPath) {
  if (typeof relPath !== "string" || !relPath || path.isAbsolute(relPath)) {
    throw new Error(`Refusing unsafe asset path: ${String(relPath)}`);
  }
  const root = path.resolve(baseDir);
  const dest = path.resolve(root, relPath);
  if (dest !== root && !dest.startsWith(root + path.sep)) {
    throw new Error(`Refusing path escaping ${root}: ${relPath}`);
  }
  return dest;
}

async function fetchProps() {
  const results = {};
  for (const [slot, id] of Object.entries(PROPS)) {
    console.log(`[polyhaven] prop ${slot} <- ${id}`);
    const files = await fetchJSON(`https://api.polyhaven.com/files/${id}`);
    const gltf = files.gltf?.["1k"]?.gltf;
    if (!gltf?.url) continue;
    const baseDir = path.join(OUT, "props", slot);
    const gltfName = `${id}_1k.gltf`;
    await downloadFile(gltf.url, safeJoin(baseDir, gltfName));
    for (const [relPath, info] of Object.entries(gltf.include || {})) {
      await downloadFile(info.url, safeJoin(baseDir, relPath));
    }
    results[slot] = `props/${slot}/${gltfName}`;
  }
  return results;
}

const [textures, { hdri, hdris }, props] = await Promise.all([
  fetchTextures(),
  fetchHDRIs(),
  fetchProps(),
]);
updateManifest({ textures, hdri, hdris, props });
console.log(`[polyhaven] updated ${path.join(OUT, "manifest.json")}`);
console.log("[polyhaven] done!");
