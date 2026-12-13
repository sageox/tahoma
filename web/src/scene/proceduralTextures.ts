import * as THREE from "three";

export interface PBRMaterialMaps {
  map: THREE.Texture;
  normalMap?: THREE.Texture;
  bumpMap?: THREE.Texture;
  roughnessMap?: THREE.Texture;
  bumpScale?: number;
}

function makeCanvas(w: number, h: number): [HTMLCanvasElement, CanvasRenderingContext2D] {
  const c = document.createElement("canvas");
  c.width = w;
  c.height = h;
  const ctx = c.getContext("2d")!;
  return [c, ctx];
}

function finalizeTexture(
  canvas: HTMLCanvasElement,
  repeatX: number,
  repeatY: number,
  isColor: boolean
): THREE.CanvasTexture {
  const tex = new THREE.CanvasTexture(canvas);
  tex.wrapS = THREE.RepeatWrapping;
  tex.wrapT = THREE.RepeatWrapping;
  tex.repeat.set(repeatX, repeatY);
  tex.anisotropy = 16;
  tex.colorSpace = isColor ? THREE.SRGBColorSpace : THREE.NoColorSpace;
  tex.needsUpdate = true;
  return tex;
}

/** Deterministic PRNG (Mulberry32) so textures look crisp & consistent across loads. */
function mulberry32(seed: number) {
  let a = seed >>> 0;
  return () => {
    a |= 0;
    a = (a + 0x6d2b79f5) | 0;
    let t = Math.imul(a ^ (a >>> 15), 1 | a);
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

/** Wide sunlit honey-oak floorboards (color + bump + roughness). */
export function createOakFloorMaps(repeatX = 5.5, repeatY = 5.5): PBRMaterialMaps {
  const W = 512;
  const H = 512;
  const [cCol, col] = makeCanvas(W, H);
  const [cBmp, bmp] = makeCanvas(W, H);
  const [cRgh, rgh] = makeCanvas(W, H);
  const rand = mulberry32(101);

  const plankCount = 8;
  const plankW = W / plankCount;

  col.fillStyle = "#9b7249";
  col.fillRect(0, 0, W, H);
  bmp.fillStyle = "#b8b8b8";
  bmp.fillRect(0, 0, W, H);
  rgh.fillStyle = "#7a7a7a";
  rgh.fillRect(0, 0, W, H);

  for (let p = 0; p < plankCount; p++) {
    const x0 = p * plankW;
    const jointY = Math.floor(((p * 173 + 91) % H));
    const segments: [number, number][] = [
      [0, jointY],
      [jointY, H],
    ];

    for (const [yStart, yEnd] of segments) {
      const hSeg = yEnd - yStart;
      if (hSeg <= 0) continue;
      // Warm honey/golden oak variation per plank
      const hue = 29 + (rand() - 0.5) * 6;
      const sat = 38 + (rand() - 0.5) * 10;
      const lig = 48 + (rand() - 0.5) * 9;
      col.fillStyle = `hsl(${hue}, ${sat}%, ${lig}%)`;
      col.fillRect(x0, yStart, plankW, hSeg);

      const roughVal = Math.floor(110 + (rand() - 0.5) * 32);
      rgh.fillStyle = `rgb(${roughVal},${roughVal},${roughVal})`;
      rgh.fillRect(x0, yStart, plankW, hSeg);

      // Fine wood grain streaks
      const streakCount = 34;
      for (let s = 0; s < streakCount; s++) {
        const sx = x0 + 2 + rand() * (plankW - 4);
        const dark = rand() > 0.4;
        col.strokeStyle = dark
          ? `rgba(68, 42, 18, ${0.07 + rand() * 0.12})`
          : `rgba(225, 188, 138, ${0.05 + rand() * 0.08})`;
        col.lineWidth = 0.7 + rand() * 1.8;
        col.beginPath();
        col.moveTo(sx, yStart);
        const wobble = (rand() - 0.5) * 5;
        col.bezierCurveTo(
          sx + wobble,
          yStart + hSeg * 0.33,
          sx - wobble,
          yStart + hSeg * 0.66,
          sx + wobble * 0.4,
          yEnd
        );
        col.stroke();

        bmp.strokeStyle = dark ? "rgba(85,85,85,0.22)" : "rgba(210,210,210,0.16)";
        bmp.lineWidth = 1;
        bmp.beginPath();
        bmp.moveTo(sx, yStart);
        bmp.lineTo(sx + wobble * 0.3, yEnd);
        bmp.stroke();
      }

      // Occasional organic knot
      if (rand() < 0.28 && hSeg > 90) {
        const kx = x0 + plankW * (0.25 + rand() * 0.5);
        const ky = yStart + hSeg * (0.25 + rand() * 0.5);
        const kr = 3 + rand() * 4.5;
        const grad = col.createRadialGradient(kx, ky, 0.5, kx, ky, kr * 2);
        grad.addColorStop(0, "rgba(58, 34, 15, 0.52)");
        grad.addColorStop(0.6, "rgba(92, 58, 28, 0.2)");
        grad.addColorStop(1, "rgba(92, 58, 28, 0)");
        col.fillStyle = grad;
        col.beginPath();
        col.ellipse(kx, ky, kr, kr * 2.1, 0, 0, Math.PI * 2);
        col.fill();
      }
    }

    // Plank seam (long edge)
    col.fillStyle = "rgba(42, 26, 12, 0.55)";
    col.fillRect(x0, 0, 1.5, H);
    bmp.fillStyle = "#222222";
    bmp.fillRect(x0, 0, 2, H);
    rgh.fillStyle = "#d8d8d8";
    rgh.fillRect(x0, 0, 2, H);

    // End joint seam
    col.fillStyle = "rgba(42, 26, 12, 0.45)";
    col.fillRect(x0, jointY, plankW, 1.5);
    bmp.fillStyle = "#303030";
    bmp.fillRect(x0, jointY, plankW, 2);
  }

  return {
    map: finalizeTexture(cCol, repeatX, repeatY, true),
    bumpMap: finalizeTexture(cBmp, repeatX, repeatY, false),
    roughnessMap: finalizeTexture(cRgh, repeatX, repeatY, false),
    bumpScale: 0.014,
  };
}

/** Rich oiled American walnut wood for desks and café tabletops. */
export function createWalnutMaps(repeatX = 1.6, repeatY = 1.2): PBRMaterialMaps {
  const W = 512;
  const H = 512;
  const [cCol, col] = makeCanvas(W, H);
  const [cBmp, bmp] = makeCanvas(W, H);
  const [cRgh, rgh] = makeCanvas(W, H);
  const rand = mulberry32(202);

  const baseGrad = col.createLinearGradient(0, 0, 0, H);
  baseGrad.addColorStop(0, "#63412a");
  baseGrad.addColorStop(0.45, "#543521");
  baseGrad.addColorStop(0.75, "#6b472d");
  baseGrad.addColorStop(1, "#593823");
  col.fillStyle = baseGrad;
  col.fillRect(0, 0, W, H);

  bmp.fillStyle = "#909090";
  bmp.fillRect(0, 0, W, H);
  rgh.fillStyle = "#626262";
  rgh.fillRect(0, 0, W, H);

  for (let i = 0; i < 160; i++) {
    const y = rand() * H;
    const isDark = rand() > 0.35;
    col.strokeStyle = isDark
      ? `rgba(34, 18, 9, ${0.1 + rand() * 0.22})`
      : `rgba(148, 102, 66, ${0.08 + rand() * 0.14})`;
    col.lineWidth = 1 + rand() * 3.5;
    col.beginPath();
    col.moveTo(0, y);
    const wave = (rand() - 0.5) * 18;
    col.bezierCurveTo(W * 0.33, y + wave, W * 0.66, y - wave, W, y + wave * 0.3);
    col.stroke();

    bmp.strokeStyle = isDark ? "rgba(50,50,50,0.3)" : "rgba(180,180,180,0.2)";
    bmp.lineWidth = 1;
    bmp.beginPath();
    bmp.moveTo(0, y);
    bmp.lineTo(W, y + wave * 0.3);
    bmp.stroke();

    const rv = isDark ? 82 : 112;
    rgh.strokeStyle = `rgba(${rv},${rv},${rv},0.25)`;
    rgh.beginPath();
    rgh.moveTo(0, y);
    rgh.lineTo(W, y + wave * 0.2);
    rgh.stroke();
  }

  return {
    map: finalizeTexture(cCol, repeatX, repeatY, true),
    bumpMap: finalizeTexture(cBmp, repeatX, repeatY, false),
    roughnessMap: finalizeTexture(cRgh, repeatX, repeatY, false),
    bumpScale: 0.008,
  };
}

/** Sunlit warm reclaimed Brooklyn/SoHo brick wall with warm lime mortar. */
export function createBrickMaps(repeatX = 4.2, repeatY = 2.0): PBRMaterialMaps {
  const W = 512;
  const H = 512;
  const [cCol, col] = makeCanvas(W, H);
  const [cBmp, bmp] = makeCanvas(W, H);
  const [cRgh, rgh] = makeCanvas(W, H);
  const rand = mulberry32(303);

  // Warm sand-gray mortar background
  col.fillStyle = "#c9bfb0";
  col.fillRect(0, 0, W, H);
  bmp.fillStyle = "#262626";
  bmp.fillRect(0, 0, W, H);
  rgh.fillStyle = "#f2f2f2";
  rgh.fillRect(0, 0, W, H);

  const rows = 12;
  const cols = 4;
  const rowH = H / rows;
  const colW = W / cols;
  const mortar = 4;

  const palette = [
    [168, 108, 82],
    [154, 96, 73],
    [179, 124, 96],
    [142, 89, 68],
    [186, 141, 114],
    [161, 114, 90],
  ];

  for (let r = 0; r < rows; r++) {
    const offset = r % 2 === 0 ? 0 : colW * 0.5;
    for (let c = -1; c <= cols; c++) {
      const bx = c * colW + offset + mortar * 0.5;
      const by = r * rowH + mortar * 0.5;
      const bw = colW - mortar;
      const bh = rowH - mortar;

      const base = palette[Math.floor(rand() * palette.length)];
      const shift = (rand() - 0.5) * 18;
      const cr = Math.min(255, Math.max(0, Math.round(base[0] + shift)));
      const cg = Math.min(255, Math.max(0, Math.round(base[1] + shift * 0.85)));
      const cb = Math.min(255, Math.max(0, Math.round(base[2] + shift * 0.75)));

      col.fillStyle = `rgb(${cr},${cg},${cb})`;
      col.fillRect(bx, by, bw, bh);

      // Subtle limewash / sunlit dust texture on each brick
      for (let d = 0; d < 18; d++) {
        const dx = bx + rand() * bw;
        const dy = by + rand() * bh;
        col.fillStyle =
          rand() > 0.45
            ? `rgba(232, 220, 204, ${0.06 + rand() * 0.14})`
            : `rgba(72, 42, 28, ${0.05 + rand() * 0.12})`;
        col.fillRect(dx, dy, 4 + rand() * 14, 3 + rand() * 8);
      }

      const bVal = Math.floor(175 + (rand() - 0.5) * 35);
      bmp.fillStyle = `rgb(${bVal},${bVal},${bVal})`;
      bmp.fillRect(bx + 1, by + 1, bw - 2, bh - 2);

      const rVal = Math.floor(195 + (rand() - 0.5) * 28);
      rgh.fillStyle = `rgb(${rVal},${rVal},${rVal})`;
      rgh.fillRect(bx, by, bw, bh);
    }
  }

  return {
    map: finalizeTexture(cCol, repeatX, repeatY, true),
    bumpMap: finalizeTexture(cBmp, repeatX, repeatY, false),
    roughnessMap: finalizeTexture(cRgh, repeatX, repeatY, false),
    bumpScale: 0.026,
  };
}

/** Honed Roman travertine stone tiles for the Botanical Conservatory. */
export function createTravertineMaps(repeatX = 3.2, repeatY = 3.2): PBRMaterialMaps {
  const W = 512;
  const H = 512;
  const [cCol, col] = makeCanvas(W, H);
  const [cBmp, bmp] = makeCanvas(W, H);
  const [cRgh, rgh] = makeCanvas(W, H);
  const rand = mulberry32(404);

  col.fillStyle = "#dfd5c3";
  col.fillRect(0, 0, W, H);
  bmp.fillStyle = "#b5b5b5";
  bmp.fillRect(0, 0, W, H);
  rgh.fillStyle = "#969696";
  rgh.fillRect(0, 0, W, H);

  // Sedimentary stone veins
  for (let i = 0; i < 110; i++) {
    const y = rand() * H;
    col.fillStyle =
      rand() > 0.5
        ? `rgba(176, 160, 136, ${0.08 + rand() * 0.14})`
        : `rgba(248, 243, 232, ${0.09 + rand() * 0.14})`;
    col.fillRect(0, y, W, 2 + rand() * 10);
  }

  // Fine mineral pores
  for (let i = 0; i < 360; i++) {
    const px = rand() * W;
    const py = rand() * H;
    col.fillStyle = `rgba(145, 130, 108, ${0.08 + rand() * 0.14})`;
    col.fillRect(px, py, 3 + rand() * 14, 1.5);
    bmp.fillStyle = "rgba(85,85,85,0.28)";
    bmp.fillRect(px, py, 3 + rand() * 12, 1.5);
  }

  // Large architectural tile grid (2x2)
  const step = W / 2;
  col.strokeStyle = "rgba(138, 126, 108, 0.42)";
  col.lineWidth = 2;
  bmp.strokeStyle = "#404040";
  bmp.lineWidth = 3;
  rgh.strokeStyle = "#dcdcdc";
  rgh.lineWidth = 3;
  for (let g = 0; g <= W; g += step) {
    col.beginPath();
    col.moveTo(g, 0);
    col.lineTo(g, H);
    col.stroke();
    col.beginPath();
    col.moveTo(0, g);
    col.lineTo(W, g);
    col.stroke();

    bmp.beginPath();
    bmp.moveTo(g, 0);
    bmp.lineTo(g, H);
    bmp.stroke();
    bmp.beginPath();
    bmp.moveTo(0, g);
    bmp.lineTo(W, g);
    bmp.stroke();

    rgh.beginPath();
    rgh.moveTo(g, 0);
    rgh.lineTo(g, H);
    rgh.stroke();
    rgh.beginPath();
    rgh.moveTo(0, g);
    rgh.lineTo(W, g);
    rgh.stroke();
  }

  return {
    map: finalizeTexture(cCol, repeatX, repeatY, true),
    bumpMap: finalizeTexture(cBmp, repeatX, repeatY, false),
    roughnessMap: finalizeTexture(cRgh, repeatX, repeatY, false),
    bumpScale: 0.01,
  };
}

/** Warm architectural Venetian limewash plaster for loft walls & ceiling. */
export function createPlasterMaps(repeatX = 3, repeatY = 2): PBRMaterialMaps {
  const W = 512;
  const H = 512;
  const [cCol, col] = makeCanvas(W, H);
  const [cBmp, bmp] = makeCanvas(W, H);
  const rand = mulberry32(505);

  col.fillStyle = "#ece5d9";
  col.fillRect(0, 0, W, H);
  bmp.fillStyle = "#888888";
  bmp.fillRect(0, 0, W, H);

  for (let i = 0; i < 85; i++) {
    const x = rand() * W;
    const y = rand() * H;
    const r = 35 + rand() * 85;
    const g = col.createRadialGradient(x, y, 4, x, y, r);
    const warm = rand() > 0.5;
    g.addColorStop(0, warm ? "rgba(218, 206, 188, 0.14)" : "rgba(255, 252, 246, 0.14)");
    g.addColorStop(1, "rgba(236, 229, 217, 0)");
    col.fillStyle = g;
    col.fillRect(x - r, y - r, r * 2, r * 2);

    bmp.fillStyle = warm ? "rgba(110,110,110,0.08)" : "rgba(155,155,155,0.08)";
    bmp.beginPath();
    bmp.arc(x, y, r * 0.5, 0, Math.PI * 2);
    bmp.fill();
  }

  return {
    map: finalizeTexture(cCol, repeatX, repeatY, true),
    bumpMap: finalizeTexture(cBmp, repeatX, repeatY, false),
    bumpScale: 0.006,
  };
}

/** Dark architectural slate tiles for the Mission Control Ops Bay. */
export function createSlateMaps(repeatX = 3, repeatY = 3): PBRMaterialMaps {
  const W = 512;
  const H = 512;
  const [cCol, col] = makeCanvas(W, H);
  const [cBmp, bmp] = makeCanvas(W, H);
  const [cRgh, rgh] = makeCanvas(W, H);
  const rand = mulberry32(606);

  col.fillStyle = "#20252c";
  col.fillRect(0, 0, W, H);
  bmp.fillStyle = "#909090";
  bmp.fillRect(0, 0, W, H);
  rgh.fillStyle = "#8a8a8a";
  rgh.fillRect(0, 0, W, H);

  const tiles = 2;
  const step = W / tiles;
  for (let ty = 0; ty < tiles; ty++) {
    for (let tx = 0; tx < tiles; tx++) {
      const shade = 29 + Math.floor((rand() - 0.5) * 9);
      col.fillStyle = `rgb(${shade},${shade + 4},${shade + 10})`;
      col.fillRect(tx * step + 2, ty * step + 2, step - 4, step - 4);
      const rv = 128 + Math.floor((rand() - 0.5) * 26);
      rgh.fillStyle = `rgb(${rv},${rv},${rv})`;
      rgh.fillRect(tx * step + 2, ty * step + 2, step - 4, step - 4);
    }
  }

  for (let i = 0; i < 90; i++) {
    const x = rand() * W;
    const y = rand() * H;
    col.fillStyle = `rgba(110, 128, 148, ${0.03 + rand() * 0.05})`;
    col.fillRect(x, y, 25 + rand() * 75, 2 + rand() * 6);
  }

  col.strokeStyle = "#121519";
  col.lineWidth = 3;
  bmp.strokeStyle = "#282828";
  bmp.lineWidth = 3;
  for (let g = 0; g <= W; g += step) {
    col.beginPath();
    col.moveTo(g, 0);
    col.lineTo(g, H);
    col.stroke();
    col.beginPath();
    col.moveTo(0, g);
    col.lineTo(W, g);
    col.stroke();
    bmp.beginPath();
    bmp.moveTo(g, 0);
    bmp.lineTo(g, H);
    bmp.stroke();
    bmp.beginPath();
    bmp.moveTo(0, g);
    bmp.lineTo(W, g);
    bmp.stroke();
  }

  return {
    map: finalizeTexture(cCol, repeatX, repeatY, true),
    bumpMap: finalizeTexture(cBmp, repeatX, repeatY, false),
    roughnessMap: finalizeTexture(cRgh, repeatX, repeatY, false),
    bumpScale: 0.009,
  };
}

/** Caramel full-grain leather for the Café banquette seating. */
export function createLeatherMaps(repeatX = 2, repeatY = 2): PBRMaterialMaps {
  const W = 256;
  const H = 256;
  const [cCol, col] = makeCanvas(W, H);
  const [cBmp, bmp] = makeCanvas(W, H);
  const rand = mulberry32(707);

  col.fillStyle = "#9c5e35";
  col.fillRect(0, 0, W, H);
  bmp.fillStyle = "#808080";
  bmp.fillRect(0, 0, W, H);

  for (let i = 0; i < 650; i++) {
    const x = rand() * W;
    const y = rand() * H;
    const r = 1.5 + rand() * 3.2;
    col.fillStyle =
      rand() > 0.5 ? "rgba(186, 122, 74, 0.14)" : "rgba(92, 48, 22, 0.15)";
    col.beginPath();
    col.arc(x, y, r, 0, Math.PI * 2);
    col.fill();
    bmp.fillStyle = rand() > 0.5 ? "rgba(175,175,175,0.22)" : "rgba(85,85,85,0.22)";
    bmp.beginPath();
    bmp.arc(x, y, r, 0, Math.PI * 2);
    bmp.fill();
  }

  return {
    map: finalizeTexture(cCol, repeatX, repeatY, true),
    bumpMap: finalizeTexture(cBmp, repeatX, repeatY, false),
    bumpScale: 0.008,
  };
}

/** Reclaimed exposed loft timber beams. */
export function createTimberMaps(repeatX = 2.5, repeatY = 1): PBRMaterialMaps {
  const W = 512;
  const H = 256;
  const [cCol, col] = makeCanvas(W, H);
  const [cBmp, bmp] = makeCanvas(W, H);
  const rand = mulberry32(808);

  col.fillStyle = "#6c4b2e";
  col.fillRect(0, 0, W, H);
  bmp.fillStyle = "#8c8c8c";
  bmp.fillRect(0, 0, W, H);

  for (let i = 0; i < 95; i++) {
    const y = rand() * H;
    col.strokeStyle =
      rand() > 0.4
        ? `rgba(46, 28, 14, ${0.14 + rand() * 0.2})`
        : `rgba(148, 108, 68, ${0.1 + rand() * 0.14})`;
    col.lineWidth = 1.2 + rand() * 3;
    col.beginPath();
    col.moveTo(0, y);
    col.lineTo(W, y + (rand() - 0.5) * 6);
    col.stroke();

    bmp.strokeStyle = "rgba(40,40,40,0.32)";
    bmp.lineWidth = 1.2;
    bmp.beginPath();
    bmp.moveTo(0, y);
    bmp.lineTo(W, y);
    bmp.stroke();
  }

  return {
    map: finalizeTexture(cCol, repeatX, repeatY, true),
    bumpMap: finalizeTexture(cBmp, repeatX, repeatY, false),
    bumpScale: 0.016,
  };
}

/**
 * Painted golden-hour sunlit architectural exterior backdrop for Loft & Café windows:
 * warm morning cream-gold sky gradient, soft out-of-focus neighboring loft brick/limestone
 * facades, warm sunlit morning haze, and soft street-level olive treetops.
 */
export function createSunlitExteriorTexture(variant: "city" | "garden" = "city"): THREE.CanvasTexture {
  const W = 512;
  const H = 512;
  const [canvas, ctx] = makeCanvas(W, H);
  const rand = mulberry32(variant === "city" ? 909 : 991);

  // Luminous golden-morning sky gradient
  const sky = ctx.createLinearGradient(0, 0, 0, H);
  if (variant === "garden") {
    sky.addColorStop(0, "#e6f0e4");
    sky.addColorStop(0.42, "#f7f3e3");
    sky.addColorStop(0.75, "#e6ebd6");
    sky.addColorStop(1, "#c8d6b8");
  } else {
    sky.addColorStop(0, "#fdf6e4");
    sky.addColorStop(0.38, "#fce8c4");
    sky.addColorStop(0.72, "#f5dec0");
    sky.addColorStop(1, "#e6ceb2");
  }
  ctx.fillStyle = sky;
  ctx.fillRect(0, 0, W, H);

  // Soft golden sun bloom in upper-left sky
  const sun = ctx.createRadialGradient(W * 0.28, H * 0.22, 12, W * 0.28, H * 0.22, 230);
  sun.addColorStop(0, "rgba(255, 252, 235, 0.95)");
  sun.addColorStop(0.4, "rgba(255, 232, 182, 0.5)");
  sun.addColorStop(1, "rgba(255, 224, 168, 0)");
  ctx.fillStyle = sun;
  ctx.fillRect(0, 0, W, H);

  if (variant === "city") {
    // Soft out-of-focus neighboring SoHo / Brooklyn brick & limestone lofts
    const buildings = [
      { x: -10, w: 175, y: 175, col: "#dfd0be", cornice: "#cbb9a4" },
      { x: 162, w: 168, y: 140, col: "#d5beaa", cornice: "#bfa58e" },
      { x: 325, w: 198, y: 205, col: "#e1d4c4", cornice: "#cdbdab" },
    ];
    for (const b of buildings) {
      ctx.fillStyle = b.col;
      ctx.fillRect(b.x, b.y, b.w, H - b.y);
      // Cornice band
      ctx.fillStyle = b.cornice;
      ctx.fillRect(b.x - 4, b.y, b.w + 8, 12);
      // Soft architectural facade windows
      ctx.fillStyle = "rgba(182, 164, 148, 0.34)";
      const cols = 4;
      const pad = 16;
      const winW = (b.w - pad * (cols + 1)) / cols;
      for (let row = 0; row < 5; row++) {
        const wy = b.y + 28 + row * 56;
        if (wy > H - 40) break;
        for (let c = 0; c < cols; c++) {
          const wx = b.x + pad + c * (winW + pad);
          ctx.fillRect(wx, wy, winW, 38);
        }
      }
    }
  }

  // Soft sunlit olive & sage treetop silhouettes along lower edge
  const canopyCount = variant === "garden" ? 36 : 16;
  for (let i = 0; i < canopyCount; i++) {
    const cx = rand() * W;
    const cy = variant === "garden" ? H * (0.48 + rand() * 0.52) : H * (0.78 + rand() * 0.24);
    const r = (variant === "garden" ? 36 : 26) + rand() * 44;
    const g = ctx.createRadialGradient(cx, cy - r * 0.2, 4, cx, cy, r);
    const lightLeaf = rand() > 0.45;
    g.addColorStop(
      0,
      lightLeaf ? "rgba(154, 178, 126, 0.52)" : "rgba(116, 145, 96, 0.48)"
    );
    g.addColorStop(1, "rgba(130, 156, 108, 0)");
    ctx.fillStyle = g;
    ctx.beginPath();
    ctx.arc(cx, cy, r, 0, Math.PI * 2);
    ctx.fill();
  }

  // Soft golden morning atmospheric haze veil over everything so background stays airy & recessed
  const haze = ctx.createLinearGradient(0, 0, 0, H);
  haze.addColorStop(0, "rgba(255, 250, 236, 0.22)");
  haze.addColorStop(0.65, "rgba(255, 242, 214, 0.34)");
  haze.addColorStop(1, "rgba(248, 234, 206, 0.42)");
  ctx.fillStyle = haze;
  ctx.fillRect(0, 0, W, H);

  const tex = new THREE.CanvasTexture(canvas);
  tex.colorSpace = THREE.SRGBColorSpace;
  tex.anisotropy = 8;
  tex.needsUpdate = true;
  return tex;
}
