#!/usr/bin/env node
// Generates Pixar-editorial rigged human coworker GLBs (with 65-bone Mixamo finger rigs)
// and lush architectural studio props via Tripo3D OpenAPI v3 (v3.5-20261108 + v3.0-20260909 rig),
// optimizes embedded textures for crisp fast web loading, saves into .context/studio-assets/,
// and updates manifest.json.
//
// Usage:
//   node scripts/studio/tripo-generate.mjs                     # generate missing avatars in .context/studio-refs/
//   node scripts/studio/tripo-generate.mjs engineer mobile     # generate specific avatars by name
//   node scripts/studio/tripo-generate.mjs --props             # generate missing studio props via v3.5 text-to-model
//   node scripts/studio/tripo-generate.mjs --props-only        # only generate missing props (skip avatars)
//   node scripts/studio/tripo-generate.mjs --pet               # generate & quadruped-rig studio_pet.glb companion
//   node scripts/studio/tripo-generate.mjs --retarget <taskId> # export standalone Mixamo animation clip GLBs from a rigged avatar task
//   node scripts/studio/tripo-generate.mjs --force             # overwrite existing GLBs (e.g., upgrade to v3.5 + finger rig)
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { OUT, updateManifest } from "./manifest.mjs";

// Load TRIPO_API_KEY from env or .context/tripo.env without ever logging it.
function loadKey() {
  if (process.env.TRIPO_API_KEY) return process.env.TRIPO_API_KEY.trim();
  const envFile = path.resolve(".context/tripo.env");
  if (fs.existsSync(envFile)) {
    for (const line of fs.readFileSync(envFile, "utf8").split(/\r?\n/)) {
      const m = line.match(/^\s*(?:export\s+)?TRIPO_API_KEY\s*=\s*(.+?)\s*$/);
      if (m) return m[1].replace(/^['"]|['"]$/g, "").trim();
    }
  }
  throw new Error("TRIPO_API_KEY not set (put TRIPO_API_KEY=... in .context/tripo.env)");
}

let API_KEY = null;
const REFS = path.resolve(".context/studio-refs");
const V3 = "https://openapi.tripo3d.ai/v3";
const V2 = "https://api.tripo3d.ai/v2/openapi";
const GEN_MODEL = process.env.TRIPO_MODEL || "v3.5-20261108";
const RIG_MODEL = process.env.TRIPO_RIG_MODEL || "v3.0-20260909";
const MAX_CONCURRENCY = Number(process.env.TRIPO_CONCURRENCY || 4);

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

async function tripoJSON(url, opts = {}) {
  if (!API_KEY) API_KEY = loadKey();
  const res = await fetch(url, {
    ...opts,
    headers: {
      Authorization: `Bearer ${API_KEY}`,
      ...(opts.body && !(opts.body instanceof FormData) ? { "Content-Type": "application/json" } : {}),
      ...(opts.headers || {}),
    },
  });
  const text = await res.text();
  let json;
  try {
    json = JSON.parse(text);
  } catch {
    throw new Error(`Non-JSON (${res.status}) from ${url}: ${text.slice(0, 200)}`);
  }
  if (!res.ok || (json.code !== undefined && json.code !== 0)) {
    throw new Error(`Tripo error (${res.status}) ${url}: ${JSON.stringify(json)}`);
  }
  return json.data ?? json;
}

async function uploadImageV3(filePath) {
  const buf = fs.readFileSync(filePath);
  const ext = path.extname(filePath).slice(1).toLowerCase() || "jpg";
  const mime = ext === "png" ? "image/png" : "image/jpeg";
  const form = new FormData();
  form.append("file", new Blob([buf], { type: mime }), path.basename(filePath));
  const data = await tripoJSON(`${V3}/files`, { method: "POST", body: form });
  return { token: data.file_token || data.image_token || data.token, ext };
}

async function pollTaskV3(taskId, label) {
  for (let i = 0; i < 200; i++) {
    const data = await tripoJSON(`${V3}/tasks/${taskId}`);
    const status = data.status;
    if (status === "success") {
      console.log(`  [${label}] ${taskId} succeeded`);
      return data;
    }
    if (status === "failed" || status === "cancelled" || status === "banned" || status === "expired") {
      throw new Error(`Task ${taskId} (${label}) ${status}: ${JSON.stringify(data)}`);
    }
    if (i % 5 === 0) console.log(`  [${label}] ${status} (${data.progress ?? 0}%)...`);
    await sleep(3000);
  }
  throw new Error(`Timeout polling task ${taskId}`);
}

/**
 * Downscale oversized embedded textures (>1024px) inside a GLB using macOS `sips`
 * while keeping all glTF meshes, skins, joints, weights, and animations byte-accurate.
 * Shrinks ~9 MB v3.5 GLBs down to ~1.5–2.4 MB for fast web delivery with crisp detail.
 */
function optimizeGlbTextures(glbBuf, maxDim = 1024) {
  if (process.platform !== "darwin") return glbBuf;
  if (glbBuf.length < 2_500_000) return glbBuf;
  try {
    const magic = glbBuf.readUInt32LE(0);
    if (magic !== 0x46546c67) return glbBuf;
    const jsonLen = glbBuf.readUInt32LE(12);
    const gltf = JSON.parse(glbBuf.subarray(20, 20 + jsonLen).toString("utf8"));
    const binHeaderOffset = 20 + jsonLen;
    if (binHeaderOffset + 8 > glbBuf.length) return glbBuf;
    const binLen = glbBuf.readUInt32LE(binHeaderOffset);
    const binStart = binHeaderOffset + 8;
    const binBuf = glbBuf.subarray(binStart, binStart + binLen);
    if (!Array.isArray(gltf.images) || !Array.isArray(gltf.bufferViews)) return glbBuf;

    // Identify images that MUST stay lossless PNG: normal maps (tangent-space vectors)
    // and base-color maps referenced by transparent/cutout/transmissive materials.
    const keepPngSet = new Set();
    for (const mat of gltf.materials || []) {
      const normIdx = mat.normalTexture?.index;
      if (normIdx !== undefined && gltf.textures?.[normIdx]?.source !== undefined) {
        keepPngSet.add(gltf.textures[normIdx].source);
      }
      const needsAlpha =
        mat.alphaMode === "BLEND" ||
        mat.alphaMode === "MASK" ||
        Boolean(mat.extensions?.KHR_materials_transmission);
      const baseIdx = mat.pbrMetallicRoughness?.baseColorTexture?.index;
      if (needsAlpha && baseIdx !== undefined && gltf.textures?.[baseIdx]?.source !== undefined) {
        keepPngSet.add(gltf.textures[baseIdx].source);
      }
    }

    const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "glb-opt-"));
    try {
      const bvReplacement = new Map();
      const bvNewMime = new Map();

      for (let imgIdx = 0; imgIdx < gltf.images.length; imgIdx++) {
        const img = gltf.images[imgIdx];
        if (img.bufferView === undefined) continue;
        const bv = gltf.bufferViews[img.bufferView];
        const origOffset = bv.byteOffset || 0;
        const origSlice = binBuf.subarray(origOffset, origOffset + bv.byteLength);
        const isPng = img.mimeType === "image/png";
        const inPath = path.join(tmpDir, `in_${imgIdx}.${isPng ? "png" : "jpg"}`);
        fs.writeFileSync(inPath, origSlice);

        // Preserve PNG for normal maps, transparent/cutout materials, or PNGs with an alpha channel;
        // convert opaque albedo & ORM maps to high-quality 1024px JPEG (q=88).
        let keepPng = keepPngSet.has(imgIdx);
        if (isPng && !keepPng) {
          try {
            const alphaInfo = execFileSync("sips", ["-g", "hasAlpha", inPath], { encoding: "utf8" });
            if (/hasAlpha:\s*yes/i.test(alphaInfo)) keepPng = true;
          } catch {
            keepPng = true;
          }
        }
        const outExt = keepPng && isPng ? "png" : "jpg";
        const outPath = path.join(tmpDir, `out_${imgIdx}.${outExt}`);
        const sipsArgs = ["-Z", String(maxDim)];
        if (outExt === "jpg") {
          sipsArgs.push("-s", "format", "jpeg", "-s", "formatOptions", "88");
        } else {
          sipsArgs.push("-s", "format", "png");
        }
        sipsArgs.push(inPath, "--out", outPath);
        execFileSync("sips", sipsArgs, { stdio: "ignore" });
        const optBuf = fs.readFileSync(outPath);
        if (optBuf.length < origSlice.length) {
          bvReplacement.set(img.bufferView, optBuf);
          bvNewMime.set(imgIdx, outExt === "png" ? "image/png" : "image/jpeg");
        }
      }

      if (bvReplacement.size === 0) return glbBuf;

      // Rebuild BIN buffer cleanly with 4-byte alignment for every bufferView
      const chunks = [];
      let cursor = 0;
      for (let i = 0; i < gltf.bufferViews.length; i++) {
        const bv = gltf.bufferViews[i];
        const origOffset = bv.byteOffset || 0;
        const data = bvReplacement.has(i)
          ? bvReplacement.get(i)
          : binBuf.subarray(origOffset, origOffset + bv.byteLength);
        const pad = (4 - (cursor % 4)) % 4;
        if (pad) {
          chunks.push(Buffer.alloc(pad));
          cursor += pad;
        }
        bv.byteOffset = cursor;
        bv.byteLength = data.length;
        chunks.push(data);
        cursor += data.length;
      }
      const endPad = (4 - (cursor % 4)) % 4;
      if (endPad) {
        chunks.push(Buffer.alloc(endPad));
        cursor += endPad;
      }
      const newBin = Buffer.concat(chunks);
      if (gltf.buffers?.[0]) gltf.buffers[0].byteLength = newBin.length;
      for (const [imgIdx, mime] of bvNewMime) {
        gltf.images[imgIdx].mimeType = mime;
      }

      let newJsonBuf = Buffer.from(JSON.stringify(gltf), "utf8");
      const jsonPad = (4 - (newJsonBuf.length % 4)) % 4;
      if (jsonPad) {
        newJsonBuf = Buffer.concat([newJsonBuf, Buffer.alloc(jsonPad, 0x20)]);
      }
      const totalLen = 12 + 8 + newJsonBuf.length + 8 + newBin.length;
      const out = Buffer.alloc(totalLen);
      out.writeUInt32LE(0x46546c67, 0);
      out.writeUInt32LE(2, 4);
      out.writeUInt32LE(totalLen, 8);
      out.writeUInt32LE(newJsonBuf.length, 12);
      out.writeUInt32LE(0x4e4f534a, 16);
      newJsonBuf.copy(out, 20);
      const binOff = 20 + newJsonBuf.length;
      out.writeUInt32LE(newBin.length, binOff);
      out.writeUInt32LE(0x004e4942, binOff + 4);
      newBin.copy(out, binOff + 8);
      return out;
    } finally {
      fs.rmSync(tmpDir, { recursive: true, force: true });
    }
  } catch (err) {
    console.warn(`  [optimize] skipped texture compression: ${err.message}`);
    return glbBuf;
  }
}

async function downloadFile(url, dest) {
  fs.mkdirSync(path.dirname(dest), { recursive: true });
  const res = await fetch(url);
  if (!res.ok) throw new Error(`HTTP ${res.status} downloading ${url}`);
  const raw = Buffer.from(await res.arrayBuffer());
  const buf = dest.endsWith(".glb") ? optimizeGlbTextures(raw) : raw;
  fs.writeFileSync(dest, buf);
  const savedNote =
    buf.length < raw.length
      ? ` (optimized from ${(raw.length / 1024 / 1024).toFixed(2)} MB)`
      : "";
  console.log(`  saved ${dest} (${(buf.length / 1024 / 1024).toFixed(2)} MB${savedNote})`);
}

function inspectJointCount(glbPath) {
  try {
    const buf = fs.readFileSync(glbPath);
    const jsonLen = buf.readUInt32LE(12);
    const gltf = JSON.parse(buf.subarray(20, 20 + jsonLen).toString("utf8"));
    return gltf.skins?.[0]?.joints?.length || 0;
  } catch {
    return 0;
  }
}

async function generateRiggedAvatar(name, refPath, force) {
  const destRel = `avatars/${name}.glb`;
  const destPath = path.join(OUT, destRel);
  if (!force && fs.existsSync(destPath) && fs.statSync(destPath).size > 100_000) {
    const joints = inspectJointCount(destPath);
    if (joints >= 50) {
      console.log(`[avatar:${name}] already has ${joints}-bone finger rig, skipping`);
      return destRel;
    }
    console.log(`[avatar:${name}] existing avatar only has ${joints} joints (no fingers), upgrading to ${GEN_MODEL} + ${RIG_MODEL}...`);
  }

  console.log(`[avatar:${name}] uploading ${refPath}...`);
  const { token, ext } = await uploadImageV3(refPath);

  console.log(`[avatar:${name}] generating 3D PBR model with ${GEN_MODEL}...`);
  const genTask = await tripoJSON(`${V3}/generation/image-to-model`, {
    method: "POST",
    body: JSON.stringify({
      model: GEN_MODEL,
      file: { type: ext, file_token: token },
      texture: true,
      pbr: true,
      texture_quality: "detailed",
      auto_size: true,
      face_limit: 36000,
    }),
  });
  const genResult = await pollTaskV3(genTask.task_id, `${name}:model`);

  let finalUrl = genResult.output?.model_url || genResult.output?.pbr_model || genResult.output?.model;
  try {
    console.log(`[avatar:${name}] auto-rigging 65-bone humanoid skeleton (${RIG_MODEL})...`);
    const rigTask = await tripoJSON(`${V3}/animations/rig`, {
      method: "POST",
      body: JSON.stringify({
        input: genTask.task_id,
        model: RIG_MODEL,
        rig_type: "biped",
        spec: "mixamo",
        out_format: "glb",
      }),
    });
    const rigResult = await pollTaskV3(rigTask.task_id, `${name}:rig`);
    const riggedUrl = rigResult.output?.model_url || rigResult.output?.model || rigResult.output?.pbr_model;
    if (riggedUrl) {
      finalUrl = riggedUrl;
      console.log(`[avatar:${name}] rigged ${RIG_MODEL} Mixamo GLB ready!`);
    }
  } catch (err) {
    console.warn(`[avatar:${name}] auto-rig failed, falling back to unrigged model:`, err.message);
  }

  if (!finalUrl) throw new Error(`No output model URL for ${name}: ${JSON.stringify(genResult)}`);
  await downloadFile(finalUrl, destPath);
  const joints = inspectJointCount(destPath);
  console.log(`[avatar:${name}] verified ${joints} skeletal joints`);
  updateManifest({ avatars: { [name]: destRel } });
  return destRel;
}

async function generateTextProp(name, prompt, force) {
  const destRel = `props/${name}.glb`;
  const destPath = path.join(OUT, destRel);
  if (!force && fs.existsSync(destPath) && fs.statSync(destPath).size > 50_000) {
    console.log(`[prop:${name}] already exists, skipping`);
    return destRel;
  }
  console.log(`[prop:${name}] generating via ${GEN_MODEL} text-to-model...`);
  const genTask = await tripoJSON(`${V3}/generation/text-to-model`, {
    method: "POST",
    body: JSON.stringify({
      model: GEN_MODEL,
      prompt,
      texture: true,
      pbr: true,
      texture_quality: "detailed",
      face_limit: 26000,
    }),
  });
  const res = await pollTaskV3(genTask.task_id, `prop:${name}`);
  const url = res.output?.model_url || res.output?.pbr_model || res.output?.model;
  if (!url) throw new Error(`No output URL for prop ${name}`);
  await downloadFile(url, destPath);
  updateManifest({ props: { [name]: destRel } });
  return destRel;
}

const STUDIO_PROPS = [
  ["office_chair", "Sleek modern ergonomic black mesh office swivel chair inspired by Herman Miller Aeron, brushed aluminum 5-star base with casters, clean studio PBR product design, Pixar-editorial architectural quality"],
  ["espresso_machine", "Boutique brushed stainless steel and walnut Italian espresso coffee machine for a sunlit architectural studio cafe bar, warm tactile PBR materials, clean geometry"],
  ["studio_couch", "Modern mid-century cognac leather 3-seater architectural studio sofa with tufted cushions, bolster pillows, and tapered oiled walnut legs, clean tactile PBR materials, Architectural Digest loft style"],
  ["bookshelf_styled", "Tall open oiled walnut and matte black steel architectural bookcase filled neatly with art books, ceramic vases, and small potted trailing plants, clean Pixar-editorial PBR interior asset"],
  ["ceramic_mug", "Artisanal speckled stoneware ceramic coffee mug with sculpted C-handle and dark espresso coffee inside, warm cozy Pixar-editorial PBR texture"],
  ["whiteboard_easel", "Sleek rolling matte-black architectural studio freestanding glass whiteboard easel on subtle casters, oiled walnut marker ledge holding colorful dry-erase markers and eraser, crisp studio design sketches drawn cleanly on white board, Architectural Digest loft style, PBR"],
  ["floor_lamp_arc", "Mid-century modern sculptural brushed-brass curved arc floor lamp with warm cream linen drum shade and solid travertine marble cylindrical base, refined Pixar-editorial architectural interior furniture, PBR"],
  ["vinyl_console", "Mid-century modern oiled American walnut low media credenza sideboard with a sleek silver hi-fi vinyl turntable on top, pair of warm walnut bookshelf speakers, and neatly stored colorful vinyl record sleeves inside open shelving, Architectural Digest loft PBR asset"],
  ["coffee_table_lounge", "Sculptural oval honed travertine marble and oiled walnut mid-century coffee table with two stacked art architecture hardcover books and a small ceramic stoneware bowl on top, clean Pixar-editorial PBR interior furniture"],
  ["water_dispenser", "Minimalist boutique office sparkling water and hot tea hydration tower in matte-black steel and brushed brass with glass carafe and stacked stoneware tumblers on a slim walnut base, clean architectural PBR asset"],
  ["pastry_display", "Boutique cafe countertop glass and oiled walnut pastry display dome case holding fresh golden flaky croissants and artisan pastries on a white ceramic pedestal plate, warm cozy Pixar-editorial PBR asset"],
  ["fiddle_fig_planter", "Lush tall architectural indoor fiddle-leaf fig tree with large sculpted deep-green veined leaves planted in a modern fluted matte terracotta ceramic cylindrical planter on a low walnut stand, Pixar-editorial archviz PBR"],
  ["desk_headphones", "Premium sculptural over-ear studio headphones in anodized brushed silver aluminum and warm cognac leather earcups resting neatly on a curved oiled walnut desktop headphone stand, crisp Pixar-editorial PBR desk accessory"],
  ["potted_olive_tree", "Graceful Mediterranean indoor olive tree with slender silvery-green foliage branches planted in a large hand-thrown cream stoneware ceramic planter pot with dark soil, sunlit botanical conservatory archviz PBR"],
  ["wall_planter_shelf", "Modern floating oiled walnut wooden studio shelf holding two small stoneware ceramic planters with cascading trailing pothos vines, a tiny sculptural brass figurine, and leaning framed abstract art print, clean archviz PBR"],
  ["cafe_banquette", "Mid-century modern boutique cafe two-seater booth banquette sofa with plush vertical channel-tufted warm cognac leather seat and backrest cushions on a recessed oiled American walnut wood base plinth, clean Pixar-editorial archviz PBR"],
  ["barista_grinder", "Commercial Italian boutique matte-black steel and brushed chrome burr espresso coffee grinder with clear glass bean hopper filled with roasted coffee beans and walnut tamper beside it, sunlit cafe bar PBR asset"],
  ["monstera_ceramic", "Lush sculptural indoor Monstera Deliciosa tropical plant with large glossy split fenestrated emerald-green leaves planted in a modern ribbed cream stoneware ceramic cylinder planter, sunlit botanical conservatory archviz PBR"],
  ["desk_valet", "Minimalist oiled American walnut and brushed brass architectural desktop organizer valet tray holding a cream linen notebook, brass pen, and tiny terracotta potted succulent, crisp Pixar-editorial PBR desk accessory"],
  ["coat_rack", "Mid-century modern sculpted oiled American walnut tripod standing coat rack with brass hooks holding a neatly draped olive canvas chore jacket and warm cream canvas studio tote bag, Architectural Digest loft PBR asset"],
  ["acoustic_guitar", "Warm vintage satin spruce and mahogany acoustic guitar resting cleanly on a minimalist oiled walnut A-frame floor stand, sunlit creative studio loft PBR interior asset"],
  ["desk_succulent", "Charming miniature potted echeveria succulent rosette plant in a hand-thrown matte terracotta geometric ceramic planter pot with pebbles, crisp Pixar-editorial PBR desk accessory"],
  ["desk_trophy", "Sculptural architectural brushed-brass faceted geometric star award mounted on a small oiled walnut plinth base, clean luxury studio desk collectible PBR asset"],
  ["gold_trophy", "Sleek modern sculptural brushed-gold architectural studio trophy cup on a matte obsidian marble pedestal base, refined Pixar-editorial PBR collectible asset"],
  ["shipping_bell", "Vintage boutique hotel brushed-brass countertop call service bell resting on a turned dark oiled walnut wooden base, crisp sunlit cafe bar PBR prop"],
  ["matic_robot", "Sleek modern upright matte pearl-white Matic floor-cleaning robot with rounded sculptural boxy body, forward articulated mop and vacuum roller head, dark glass panoramic front visor housing five angled RGB-IR camera lenses, subtle glowing mint brow LED bar, and two large matte-black side drive wheels, Pixar-editorial Apple industrial design PBR product asset"],
];

async function generateRiggedPet(force) {
  const destRel = "props/studio_pet.glb";
  const destPath = path.join(OUT, destRel);
  if (!force && fs.existsSync(destPath) && fs.statSync(destPath).size > 50_000) {
    console.log("[pet:studio_pet] already exists, skipping");
    return destRel;
  }
  console.log(`[pet:studio_pet] generating studio Shiba companion via ${GEN_MODEL}...`);
  const genTask = await tripoJSON(`${V3}/generation/text-to-model`, {
    method: "POST",
    body: JSON.stringify({
      model: GEN_MODEL,
      prompt:
        "Charming friendly Pixar-editorial Shiba Inu studio office dog standing in a clean neutral pose wearing a sage-green collar with a tiny brass tag, warm ginger and cream fur, clean studio PBR game-ready quadruped character",
      texture: true,
      pbr: true,
      texture_quality: "detailed",
      auto_size: true,
      face_limit: 24000,
    }),
  });
  const genRes = await pollTaskV3(genTask.task_id, "pet:model");
  let finalUrl = genRes.output?.model_url || genRes.output?.pbr_model || genRes.output?.model;
  try {
    console.log(`[pet:studio_pet] auto-rigging quadruped skeleton (${RIG_MODEL})...`);
    const rigTask = await tripoJSON(`${V3}/animations/rig`, {
      method: "POST",
      body: JSON.stringify({
        input: genTask.task_id,
        model: RIG_MODEL,
        rig_type: "quadruped",
        out_format: "glb",
      }),
    });
    const rigRes = await pollTaskV3(rigTask.task_id, "pet:rig");
    finalUrl = rigRes.output?.model_url || rigRes.output?.model || finalUrl;
  } catch (err) {
    console.warn("[pet:studio_pet] quadruped auto-rig failed, using static mesh:", err.message);
  }
  if (!finalUrl) throw new Error("No output URL for studio_pet");
  await downloadFile(finalUrl, destPath);
  updateManifest({ props: { studio_pet: destRel } });
  return destRel;
}

const RETARGET_PRESETS = [
  ["walk", "preset:biped:walk"],
  ["idle", "preset:biped:idle"],
  ["cheer", "preset:biped:cheer"],
];

async function generateRetargetClips(rigTaskId, force) {
  for (const [clipName, preset] of RETARGET_PRESETS) {
    const destRel = `animations/${clipName}.glb`;
    const destPath = path.join(OUT, destRel);
    if (!force && fs.existsSync(destPath) && fs.statSync(destPath).size > 4_000) {
      console.log(`[anim:${clipName}] already exists, skipping`);
      continue;
    }
    console.log(`[anim:${clipName}] retargeting ${preset} from rig task ${rigTaskId}...`);
    const task = await tripoJSON(`${V3}/animations/retarget`, {
      method: "POST",
      body: JSON.stringify({
        input: rigTaskId,
        animation: preset,
        animate_in_place: true,
        export_with_geometry: false,
        out_format: "glb",
      }),
    });
    const res = await pollTaskV3(task.task_id, `anim:${clipName}`);
    const url = res.output?.model_url || res.output?.model;
    if (!url) throw new Error(`No output URL for animation ${clipName}`);
    await downloadFile(url, destPath);
    updateManifest({ animations: { [clipName]: destRel } });
  }
}

async function runPool(tasks, concurrency) {
  const results = [];
  let idx = 0;
  async function worker() {
    while (idx < tasks.length) {
      const cur = idx++;
      try {
        results[cur] = { status: "fulfilled", value: await tasks[cur]() };
      } catch (err) {
        results[cur] = { status: "rejected", reason: err };
      }
    }
  }
  await Promise.all(Array.from({ length: Math.min(concurrency, tasks.length) }, worker));
  return results;
}

const rawArgv = process.argv.slice(2);
const flags = new Set(rawArgv.filter((a) => a.startsWith("--")));
const retargetIdx = rawArgv.indexOf("--retarget");
const retargetTaskId = retargetIdx >= 0 ? rawArgv[retargetIdx + 1] : null;
if (retargetIdx >= 0 && (!retargetTaskId || retargetTaskId.startsWith("--"))) {
  console.error("Usage error: --retarget requires a rigged avatar <taskId> argument.");
  process.exit(1);
}
const args = rawArgv.filter((a, i) => !a.startsWith("--") && (retargetIdx < 0 || i !== retargetIdx + 1));
const doProps = flags.has("--props") || flags.has("--props-only");
const propsOnly = flags.has("--props-only");
const doPet = flags.has("--pet");
const force = flags.has("--force");

API_KEY = loadKey();
const bal = await tripoJSON(`${V2}/user/balance`);
console.log(`[tripo] balance: ${bal.balance} credits (frozen: ${bal.frozen}) | model=${GEN_MODEL} rig=${RIG_MODEL}`);

const tasks = [];

if (retargetTaskId) {
  tasks.push(() => generateRetargetClips(retargetTaskId, force));
}

if (doPet) {
  tasks.push(() => generateRiggedPet(force));
}

if (!propsOnly && !retargetTaskId && (!doPet || args.length > 0)) {
  const refFiles = fs.existsSync(REFS)
    ? fs.readdirSync(REFS).filter((f) => /\.(jpg|jpeg|png)$/i.test(f)).sort()
    : [];
  const selected = args.length
    ? refFiles.filter((f) => args.includes(path.basename(f, path.extname(f))))
    : refFiles;
  for (const f of selected) {
    const name = path.basename(f, path.extname(f));
    tasks.push(() => generateRiggedAvatar(name, path.join(REFS, f), force));
  }
}

if (doProps) {
  const selectedProps =
    propsOnly && args.length
      ? STUDIO_PROPS.filter(([name]) => args.includes(name))
      : STUDIO_PROPS;
  for (const [name, prompt] of selectedProps) {
    tasks.push(() => generateTextProp(name, prompt, force));
  }
}

const settled = await runPool(tasks, MAX_CONCURRENCY);
let failed = 0;
for (const r of settled) {
  if (r.status === "rejected") {
    failed++;
    console.error("FAILED:", r.reason);
  }
}
const balAfter = await tripoJSON(`${V2}/user/balance`);
console.log(`[tripo] done (${settled.length - failed}/${settled.length} succeeded) | remaining balance: ${balAfter.balance} credits`);
if (failed > 0) process.exitCode = 1;
