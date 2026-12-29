import React, { useEffect, useLayoutEffect, useMemo, useRef } from "react";
import { useFrame } from "@react-three/fiber";
import { RoundedBox } from "./AssetKit";
import * as THREE from "three";
import { RoundedBoxGeometry } from "three/examples/jsm/geometries/RoundedBoxGeometry.js";
import { mergeGeometries } from "three/examples/jsm/utils/BufferGeometryUtils.js";
import type { StageResponse } from "../types";

// ==================== PROCEDURAL HARDWARE TEXTURES (CACHED ONCE) ====================

const textureCache = new Map<string, THREE.CanvasTexture>();

function getCachedTexture(
  key: string,
  width: number,
  height: number,
  draw: (ctx: CanvasRenderingContext2D, w: number, h: number) => void
): THREE.CanvasTexture {
  const existing = textureCache.get(key);
  if (existing) return existing;

  const canvas = document.createElement("canvas");
  canvas.width = width;
  canvas.height = height;
  const ctx = canvas.getContext("2d")!;
  draw(ctx, width, height);

  const tex = new THREE.CanvasTexture(canvas);
  tex.colorSpace = THREE.SRGBColorSpace;
  tex.anisotropy = 8;
  tex.needsUpdate = true;
  textureCache.set(key, tex);
  return tex;
}

function roundRect(
  ctx: CanvasRenderingContext2D,
  x: number,
  y: number,
  w: number,
  h: number,
  r: number
) {
  ctx.beginPath();
  ctx.moveTo(x + r, y);
  ctx.arcTo(x + w, y, x + w, y + h, r);
  ctx.arcTo(x + w, y + h, x, y + h, r);
  ctx.arcTo(x, y + h, x, y, r);
  ctx.arcTo(x, y, x + w, y, r);
  ctx.closePath();
}

/** Iconic NVIDIA DGX (H200 / B200) gold geometric lattice 4U server front bezel. */
function getDgxBezelTexture(modelLabel: "H200" | "B200"): THREE.CanvasTexture {
  return getCachedTexture(`dgx-bezel-${modelLabel}`, 1024, 256, (ctx, w, h) => {
    // Deep anodized obsidian chassis base
    ctx.fillStyle = "#0e1217";
    ctx.fillRect(0, 0, w, h);

    // Subtle metallic chamfer border
    ctx.strokeStyle = "#353c47";
    ctx.lineWidth = 6;
    ctx.strokeRect(4, 4, w - 8, h - 8);

    // Signature NVIDIA DGX faceted gold triangular/diamond intake mesh
    const meshX = 48;
    const meshY = 20;
    const meshW = w - 96;
    const meshH = h - 46;

    ctx.fillStyle = "#07090c";
    ctx.fillRect(meshX, meshY, meshW, meshH);

    // Draw metallic champagne-gold geometric lattice facets
    const cellW = 32;
    const cellH = 28;
    for (let row = 0; row * cellH < meshH + cellH; row++) {
      for (let col = 0; col * cellW < meshW + cellW; col++) {
        const cx = meshX + col * cellW + (row % 2 === 0 ? 0 : cellW * 0.5);
        const cy = meshY + row * cellH;
        // Faceted chamfered triangular highlight
        const shade = ((col * 7 + row * 13) % 5) / 5;
        ctx.strokeStyle = `rgba(${210 + Math.round(shade * 34)}, ${174 + Math.round(shade * 28)}, ${94 + Math.round(shade * 26)}, 0.88)`;
        ctx.lineWidth = 2.4;
        ctx.beginPath();
        ctx.moveTo(cx, cy - cellH * 0.48);
        ctx.lineTo(cx + cellW * 0.48, cy + cellH * 0.44);
        ctx.lineTo(cx - cellW * 0.48, cy + cellH * 0.44);
        ctx.closePath();
        ctx.stroke();

        // Subtle dark metallic inner bevel
        ctx.fillStyle = shade > 0.55 ? "rgba(218, 182, 102, 0.16)" : "rgba(18, 22, 28, 0.72)";
        ctx.fill();
      }
    }

    // Crisp outer gold accent frame around mesh
    const goldGrad = ctx.createLinearGradient(meshX, meshY, meshX + meshW, meshY + meshH);
    goldGrad.addColorStop(0, "#e2c376");
    goldGrad.addColorStop(0.5, "#b79244");
    goldGrad.addColorStop(1, "#e7cb82");
    ctx.strokeStyle = goldGrad;
    ctx.lineWidth = 4;
    ctx.strokeRect(meshX, meshY, meshW, meshH);

    // Center obsidian DGX emblem plate
    const plateW = 320;
    const plateH = 92;
    const px = (w - plateW) / 2;
    const py = (h - 24 - plateH) / 2 + 8;
    ctx.fillStyle = "#0b0e13";
    roundRect(ctx, px, py, plateW, plateH, 8);
    ctx.fill();
    ctx.strokeStyle = "#d3b264";
    ctx.lineWidth = 3;
    ctx.stroke();

    // NVIDIA green vertical accent bar on left of emblem plate
    ctx.fillStyle = "#76b900";
    roundRect(ctx, px + 14, py + 16, 10, plateH - 32, 3);
    ctx.fill();

    // Bold NVIDIA DGX typography
    ctx.fillStyle = "#eef2f6";
    ctx.font = '700 32px Inter, system-ui, -apple-system, sans-serif';
    ctx.fillText("NVIDIA", px + 36, py + 48);

    ctx.fillStyle = "#76b900";
    ctx.font = '700 32px Inter, system-ui, -apple-system, sans-serif';
    ctx.fillText("DGX", px + 164, py + 48);

    ctx.fillStyle = "#d9bc75";
    ctx.font = '600 18px "Spline Sans Mono", ui-monospace, monospace';
    ctx.fillText(`${modelLabel} · 8× GPU SUPERPOD`, px + 36, py + 76);

    // Bottom status bar with mini green telemetry ticks
    ctx.fillStyle = "#141922";
    ctx.fillRect(meshX, h - 22, meshW, 14);
    for (let i = 0; i < 8; i++) {
      ctx.fillStyle = i === 7 && modelLabel === "H200" ? "#56d4c0" : "#76b900";
      ctx.fillRect(meshX + 18 + i * 28, h - 18, 16, 6);
    }
    ctx.fillStyle = "#7a8594";
    ctx.font = '600 11px "Spline Sans Mono", ui-monospace, monospace';
    ctx.fillText("NVLINK 900GB/S · THERMAL NOMINAL", w - 310, h - 11);
  });
}

/** Crisp RTX / H100 GPU spine label texture (for glowing green NVIDIA top-edge badges). */
function getGpuSpineTexture(label: "GEFORCE RTX" | "NVIDIA H200" | "RTX 5090"): THREE.CanvasTexture {
  return getCachedTexture(`gpu-spine-${label}`, 512, 96, (ctx, w, h) => {
    ctx.fillStyle = "#161a20";
    ctx.fillRect(0, 0, w, h);

    // Machined titanium edge rails
    ctx.fillStyle = "#7c828b";
    ctx.fillRect(0, 0, w, 7);
    ctx.fillRect(0, h - 7, w, 7);

    // Left NVIDIA green claw/stripe badge
    ctx.fillStyle = "#76b900";
    roundRect(ctx, 18, 22, 46, h - 44, 6);
    ctx.fill();
    ctx.fillStyle = "#0b1106";
    ctx.beginPath();
    ctx.arc(41, h / 2, 13, 0, Math.PI * 2);
    ctx.fill();
    ctx.fillStyle = "#8ce000";
    ctx.beginPath();
    ctx.arc(44, h / 2, 7, 0, Math.PI * 2);
    ctx.fill();

    // Glowing NVIDIA typography
    ctx.fillStyle = "#95eb00";
    ctx.font = '800 40px Inter, system-ui, -apple-system, sans-serif';
    ctx.fillText(label, 82, 62);

    // Subtle right fin vents
    ctx.fillStyle = "#0a0d11";
    for (let x = w - 88; x < w - 18; x += 10) {
      ctx.fillRect(x, 18, 5, h - 36);
    }
  });
}

/** Vented anodized black NVIDIA RTX Founders Edition backplate texture (-Z side). */
function getGpuBackplateTexture(label: "GEFORCE RTX" | "NVIDIA H200" | "RTX 5090"): THREE.CanvasTexture {
  return getCachedTexture(`gpu-backplate-${label}`, 512, 224, (ctx, w, h) => {
    ctx.fillStyle = "#14181f";
    ctx.fillRect(0, 0, w, h);

    // Outer gunmetal chamfer border
    ctx.strokeStyle = "#4c5460";
    ctx.lineWidth = 6;
    ctx.strokeRect(4, 4, w - 8, h - 8);

    // Signature Founders Edition V-cutout exposed fin flow-through vent on right half
    ctx.fillStyle = "#0a0d11";
    ctx.beginPath();
    ctx.moveTo(w * 0.56, 20);
    ctx.lineTo(w - 22, 20);
    ctx.lineTo(w - 22, h - 20);
    ctx.lineTo(w * 0.56, h - 20);
    ctx.lineTo(w * 0.48, h * 0.5);
    ctx.closePath();
    ctx.fill();

    // Brushed metallic flow-through heatsink fin lines inside vent
    ctx.fillStyle = "#525a66";
    for (let x = Math.round(w * 0.56); x < w - 24; x += 9) {
      ctx.fillRect(x, 24, 3, h - 48);
    }

    // Center X-bracket retention screw boss
    ctx.strokeStyle = "#8a929e";
    ctx.lineWidth = 4;
    ctx.strokeRect(w * 0.34, h * 0.34, 42, 42);
    ctx.fillStyle = "#222933";
    ctx.fillRect(w * 0.34 + 6, h * 0.34 + 6, 30, 30);

    // Crisp NVIDIA green accent stripe & model marking on left solid backplate
    ctx.fillStyle = "#76b900";
    ctx.fillRect(24, 24, 8, h - 48);
    ctx.fillStyle = "#cfd8e3";
    ctx.font = '700 26px Inter, system-ui, -apple-system, sans-serif';
    ctx.fillText(label, 48, 74);
    ctx.fillStyle = "#76b900";
    ctx.font = '600 16px "Spline Sans Mono", ui-monospace, monospace';
    ctx.fillText("NVIDIA ARCHITECTURE", 48, 108);
    ctx.fillStyle = "#6c7685";
    ctx.font = '500 13px "Spline Sans Mono", ui-monospace, monospace';
    ctx.fillText("FLOW-THROUGH THERMAL", 48, h - 32);
  });
}

/** Dense brushed aluminum GPU fin-stack heatsink texture. */
function getHeatsinkFinTexture(): THREE.CanvasTexture {
  return getCachedTexture("gpu-heatsink-fins", 256, 256, (ctx, w, h) => {
    ctx.fillStyle = "#12151a";
    ctx.fillRect(0, 0, w, h);

    for (let x = 0; x < w; x += 6) {
      ctx.fillStyle = x % 12 === 0 ? "#777e89" : "#59606a";
      ctx.fillRect(x, 0, 2.5, h);
    }
    // Subtle dark cross-brace heatpipe line
    ctx.fillStyle = "rgba(180, 152, 108, 0.32)";
    ctx.fillRect(0, h * 0.3, w, 10);
    ctx.fillRect(0, h * 0.68, w, 10);
  });
}

/** 1U 400GbE InfiniBand / Fiber Top-of-Rack Switch faceplate texture. */
function getSwitch1UTexture(label: string): THREE.CanvasTexture {
  return getCachedTexture(`switch-1u-${label}`, 1024, 128, (ctx, w, h) => {
    ctx.fillStyle = "#171c23";
    ctx.fillRect(0, 0, w, h);
    ctx.strokeStyle = "#313945";
    ctx.lineWidth = 3;
    ctx.strokeRect(2, 2, w - 4, h - 4);

    // Left status block
    ctx.fillStyle = "#222933";
    ctx.fillRect(14, 14, 156, h - 28);
    ctx.fillStyle = "#76b900";
    ctx.fillRect(24, 26, 8, h - 52);
    ctx.fillStyle = "#d8e0ea";
    ctx.font = '700 18px "Spline Sans Mono", ui-monospace, monospace';
    ctx.fillText(label, 42, 56);
    ctx.fillStyle = "#79c8b4";
    ctx.font = '600 13px "Spline Sans Mono", ui-monospace, monospace';
    ctx.fillText("400GbE · QSFP", 42, 82);

    // 24 QSFP-DD transceiver cages in 2 rows of 12
    const startX = 192;
    const cageW = 28;
    const gap = 8;
    for (let bank = 0; bank < 3; bank++) {
      const bankX = startX + bank * (8 * (cageW + gap) + 18);
      for (let i = 0; i < 8; i++) {
        const px = bankX + i * (cageW + gap);
        // Upper & lower metallic cage
        for (let r = 0; r < 2; r++) {
          const py = 20 + r * 48;
          ctx.fillStyle = "#080b0f";
          ctx.fillRect(px, py, cageW, 34);
          ctx.strokeStyle = "#6c7684";
          ctx.lineWidth = 1.8;
          ctx.strokeRect(px, py, cageW, 34);

          // Tiny fiber transceiver pull-tab color (aqua OM4 or NVIDIA green)
          const active = (bank * 11 + i * 5 + r * 3) % 5 !== 0;
          if (active) {
            ctx.fillStyle = (i + bank) % 3 === 0 ? "#76b900" : "#34d4c2";
            ctx.fillRect(px + 5, py + 11, cageW - 10, 12);
          }
          // Link LED dot
          ctx.fillStyle = active ? (i % 4 === 0 ? "#f0c250" : "#5ef2a0") : "#232a32";
          ctx.fillRect(px + cageW - 7, py - 6, 5, 4);
        }
      }
    }
  });
}

/** 2U High-Density 12-Bay NVMe Flash Storage Array faceplate texture. */
function getNvmeArrayTexture(): THREE.CanvasTexture {
  return getCachedTexture("nvme-array-2u", 1024, 200, (ctx, w, h) => {
    ctx.fillStyle = "#12161d";
    ctx.fillRect(0, 0, w, h);
    ctx.strokeStyle = "#2c3440";
    ctx.lineWidth = 4;
    ctx.strokeRect(3, 3, w - 6, h - 6);

    const cols = 4;
    const rows = 3;
    const padX = 28;
    const padY = 18;
    const gapX = 12;
    const gapY = 10;
    const sledW = (w - padX * 2 - gapX * (cols - 1)) / cols;
    const sledH = (h - padY * 2 - gapY * (rows - 1)) / rows;

    for (let r = 0; r < rows; r++) {
      for (let c = 0; c < cols; c++) {
        const x = padX + c * (sledW + gapX);
        const y = padY + r * (sledH + gapY);

        ctx.fillStyle = "#1b212a";
        roundRect(ctx, x, y, sledW, sledH, 4);
        ctx.fill();
        ctx.strokeStyle = "#36404e";
        ctx.lineWidth = 1.6;
        ctx.stroke();

        // Perforated vent dots on drive sled
        ctx.fillStyle = "#0a0d12";
        for (let vx = x + 36; vx < x + sledW - 26; vx += 11) {
          for (let vy = y + 10; vy < y + sledH - 8; vy += 10) {
            ctx.fillRect(vx, vy, 6, 5);
          }
        }

        // Brushed latch button on left
        ctx.fillStyle = "#6c7684";
        roundRect(ctx, x + 8, y + 10, 18, sledH - 20, 3);
        ctx.fill();

        // Tiny green/cyan NVMe activity LED on right
        ctx.fillStyle = (r * 4 + c) % 5 === 2 ? "#46d8c8" : "#67e896";
        ctx.fillRect(x + sledW - 14, y + sledH / 2 - 4, 6, 8);
      }
    }
  });
}

/** 4U Bottom Rack UPS / Power Unit faceplate with mini OLED telemetry strip. */
function getRackUpsTexture(loadKw: string): THREE.CanvasTexture {
  return getCachedTexture(`rack-ups-${loadKw}`, 512, 224, (ctx, w, h) => {
    ctx.fillStyle = "#11151b";
    ctx.fillRect(0, 0, w, h);
    ctx.strokeStyle = "#2b323d";
    ctx.lineWidth = 4;
    ctx.strokeRect(3, 3, w - 6, h - 6);

    // Slatted intake grille on left & right
    ctx.fillStyle = "#080a0e";
    for (let y = 24; y < h - 24; y += 14) {
      ctx.fillRect(22, y, 160, 7);
      ctx.fillRect(w - 182, y, 160, 7);
    }

    // Center mini OLED power status screen
    const ox = 198;
    const oy = 46;
    const ow = w - 396;
    const oh = h - 92;
    ctx.fillStyle = "#071018";
    roundRect(ctx, ox, oy, ow, oh, 6);
    ctx.fill();
    ctx.strokeStyle = "#3a4b5c";
    ctx.lineWidth = 2;
    ctx.stroke();

    ctx.fillStyle = "#5edca0";
    ctx.font = '700 22px "Spline Sans Mono", ui-monospace, monospace';
    ctx.fillText(loadKw, ox + 14, oy + 46);
    ctx.fillStyle = "#8aa0b5";
    ctx.font = '600 13px "Spline Sans Mono", ui-monospace, monospace';
    ctx.fillText("UPS · 100%", ox + 14, oy + 76);

    // Green load bar
    ctx.fillStyle = "#192832";
    ctx.fillRect(ox + 14, oy + 92, ow - 28, 12);
    ctx.fillStyle = "#76b900";
    ctx.fillRect(ox + 14, oy + 92, (ow - 28) * 0.78, 12);
  });
}

/** Rack header nameplate texture (`GPU-01`, `MAC-01`, `DGX-CORE`, etc.). */
function getRackHeaderTexture(tag: string, sub: string, accent: string): THREE.CanvasTexture {
  return getCachedTexture(`rack-hdr-${tag}-${sub}`, 512, 96, (ctx, w, h) => {
    ctx.fillStyle = "#10141b";
    ctx.fillRect(0, 0, w, h);
    ctx.fillStyle = accent;
    ctx.fillRect(0, h - 8, w, 8);

    ctx.fillStyle = accent;
    ctx.beginPath();
    ctx.arc(34, h / 2 - 4, 10, 0, Math.PI * 2);
    ctx.fill();

    ctx.fillStyle = "#eef2f6";
    ctx.font = '700 32px "Spline Sans Mono", ui-monospace, monospace';
    ctx.fillText(tag, 58, 55);

    ctx.fillStyle = "#8b98a8";
    ctx.font = '600 20px "Spline Sans Mono", ui-monospace, monospace';
    ctx.fillText(sub, w - ctx.measureText(sub).width - 24, 53);
  });
}

/** Crisp compact `nvidia-smi` live bench monitor texture. */
function getNvidiaSmiTexture(): THREE.CanvasTexture {
  return getCachedTexture("nvidia-smi-bench", 640, 400, (ctx, w, h) => {
    ctx.fillStyle = "#080d12";
    ctx.fillRect(0, 0, w, h);

    // Header bar
    ctx.fillStyle = "#121a22";
    ctx.fillRect(0, 0, w, 40);
    ctx.fillStyle = "#76b900";
    ctx.fillRect(0, 38, w, 2);
    ctx.fillStyle = "#9ef000";
    ctx.font = '700 18px "Spline Sans Mono", ui-monospace, monospace';
    ctx.fillText("NVIDIA-SMI · OPS BENCH TELEMETRY", 18, 26);

    const rows = [
      ["GPU 0", "RTX 5090", "61°C", "94%", "29.4 / 32 GiB", 0.94],
      ["GPU 1", "RTX 5090", "59°C", "91%", "28.8 / 32 GiB", 0.91],
      ["GPU 2", "H200 SXM", "54°C", "87%", "124 / 141 GiB", 0.87],
      ["GPU 3", "H200 SXM", "56°C", "89%", "128 / 141 GiB", 0.89],
    ] as const;

    rows.forEach(([id, name, temp, util, mem, frac], idx) => {
      const y = 78 + idx * 72;
      ctx.fillStyle = "#101820";
      roundRect(ctx, 18, y - 24, w - 36, 58, 6);
      ctx.fill();

      ctx.fillStyle = "#76b900";
      ctx.font = '700 16px "Spline Sans Mono", ui-monospace, monospace';
      ctx.fillText(id, 30, y);

      ctx.fillStyle = "#e2e8f0";
      ctx.font = '600 16px "Spline Sans Mono", ui-monospace, monospace';
      ctx.fillText(name, 108, y);

      ctx.fillStyle = "#f0be58";
      ctx.fillText(temp, 230, y);

      ctx.fillStyle = "#6ee6a8";
      ctx.fillText(util, 305, y);

      ctx.fillStyle = "#9cb0c4";
      ctx.font = '500 14px "Spline Sans Mono", ui-monospace, monospace';
      ctx.fillText(mem, 375, y);

      // Utilization bar
      ctx.fillStyle = "#1a2530";
      ctx.fillRect(30, y + 12, w - 60, 10);
      ctx.fillStyle = "#76b900";
      ctx.fillRect(30, y + 12, (w - 60) * frac, 10);
    });

    ctx.fillStyle = "#7a8da0";
    ctx.font = '500 13px "Spline Sans Mono", ui-monospace, monospace';
    ctx.fillText("CUDA 12.8 · NVLINK ACTIVE · FAN CURVE AUTO · 1,680 W", 20, h - 18);
  });
}

/** Large North-Wall Mission Control Telemetry Board texture driven by live /api/stage data. */
function drawTelemetryWallCanvas(
  ctx: CanvasRenderingContext2D,
  w: number,
  h: number,
  tick: number,
  stage?: StageResponse
) {
  ctx.fillStyle = "#090d13";
  ctx.fillRect(0, 0, w, h);

  const rad = ctx.createRadialGradient(w * 0.28, h * 0.45, 40, w * 0.28, h * 0.45, 580);
  rad.addColorStop(0, "rgba(118, 185, 0, 0.09)");
  rad.addColorStop(1, "rgba(0, 0, 0, 0)");
  ctx.fillStyle = rad;
  ctx.fillRect(0, 0, w, h);

  const rad2 = ctx.createRadialGradient(w * 0.76, h * 0.45, 40, w * 0.76, h * 0.45, 480);
  rad2.addColorStop(0, "rgba(84, 212, 198, 0.08)");
  rad2.addColorStop(1, "rgba(0, 0, 0, 0)");
  ctx.fillStyle = rad2;
  ctx.fillRect(0, 0, w, h);

  const coworkers = stage?.coworkers ?? [];
  const activeCount = coworkers.filter((c) => c.state === "running").length;
  const waitingCount = coworkers.filter(
    (c) => c.status_card?.light === "waiting" || c.activity_kind === "waiting"
  ).length;
  const stuckCount = coworkers.filter((c) => c.status_card?.light === "stuck").length;
  const totalRuns = coworkers.reduce((sum, c) => sum + (c.runs_24h || 0), 0);
  const totalCost = coworkers.reduce((sum, c) => sum + (c.cost_24h || 0), 0);
  const handoffs = stage?.handoffs ?? [];
  const services = stage?.services ?? [];

  // Top Header Strip
  ctx.fillStyle = "#10161f";
  ctx.fillRect(0, 0, w, 68);
  ctx.fillStyle = "#222d3a";
  ctx.fillRect(0, 68, w, 2);

  ctx.fillStyle = stuckCount > 0 ? "#ea8876" : waitingCount > 0 ? "#f0c95c" : "#76b900";
  ctx.fillRect(28, 18, 10, 32);
  ctx.fillStyle = "#eef3f8";
  ctx.font = '700 26px Inter, system-ui, -apple-system, sans-serif';
  ctx.fillText("TAHOMA OPS BAY · LIVE STUDIO TELEMETRY", 52, 44);

  // Right status pill
  const pillText =
    coworkers.length > 0
      ? `${activeCount}/${coworkers.length} ACTIVE · ${totalRuns} RUNS · $${totalCost.toFixed(2)}`
      : "STANDBY · AWAITING COWORKERS";
  ctx.font = '600 15px "Spline Sans Mono", ui-monospace, monospace';
  const pillW = Math.min(500, ctx.measureText(pillText).width + 58);
  ctx.fillStyle =
    stuckCount > 0
      ? "rgba(234, 136, 118, 0.18)"
      : "rgba(118, 185, 0, 0.16)";
  roundRect(ctx, w - pillW - 28, 16, pillW, 36, 18);
  ctx.fill();
  ctx.strokeStyle =
    stuckCount > 0 ? "rgba(234, 136, 118, 0.55)" : "rgba(118, 185, 0, 0.55)";
  ctx.lineWidth = 1.5;
  ctx.stroke();
  ctx.fillStyle = stuckCount > 0 ? "#f59c8b" : "#8ee300";
  ctx.beginPath();
  ctx.arc(w - pillW - 6, 34, 6, 0, Math.PI * 2);
  ctx.fill();
  ctx.fillStyle = stuckCount > 0 ? "#ffd9d1" : "#d8f5a2";
  ctx.fillText(pillText, w - pillW + 10, 40);

  // === LEFT CARD: LIVE COWORKER WORKLOADS ===
  const lx = 28;
  const ly = 92;
  const lw = 732;
  const lh = h - 120;
  ctx.fillStyle = "#0e141c";
  roundRect(ctx, lx, ly, lw, lh, 14);
  ctx.fill();
  ctx.strokeStyle = "rgba(118, 185, 0, 0.34)";
  ctx.lineWidth = 2;
  ctx.stroke();

  ctx.fillStyle = "#8ee300";
  ctx.font = '700 20px "Spline Sans Mono", ui-monospace, monospace';
  ctx.fillText("LIVE COWORKER WORKLOAD · TOP RUNNERS (24H)", lx + 24, ly + 40);
  ctx.fillStyle = "#8c9db0";
  ctx.font = '500 15px "Spline Sans Mono", ui-monospace, monospace';
  ctx.fillText(
    `${activeCount} RUNNING · ${waitingCount} WAITING · ${stuckCount} STUCK · ${handoffs.length} HANDOFFS`,
    lx + 24,
    ly + 66
  );

  const sortedCw = [...coworkers]
    .sort((a, b) => (b.state === "running" ? 1 : 0) - (a.state === "running" ? 1 : 0) || b.runs_24h - a.runs_24h)
    .slice(0, 8);
  const maxRuns = Math.max(10, ...sortedCw.map((c) => c.runs_24h || 0));

  if (sortedCw.length === 0) {
    ctx.fillStyle = "#7a8da0";
    ctx.font = '500 18px Inter, system-ui, sans-serif';
    ctx.fillText("No coworkers online yet — switch to Demo or start a run.", lx + 24, ly + 130);
  } else {
    sortedCw.forEach((cw, idx) => {
      const rowY = ly + 106 + idx * 54;
      const basePct = Math.max(0.14, Math.min(0.98, (cw.runs_24h || 1) / maxRuns));
      const wave = cw.state === "running" ? Math.sin(tick * 0.75 + idx * 1.2) * 0.04 : 0;
      const pct = Math.max(0.12, Math.min(0.99, basePct + wave));
      const isStuck = cw.status_card?.light === "stuck";
      const isWait = cw.status_card?.light === "waiting" || cw.activity_kind === "waiting";

      ctx.fillStyle = "#dce5ee";
      ctx.font = '600 16px "Spline Sans Mono", ui-monospace, monospace';
      ctx.fillText(cw.name.slice(0, 12).toUpperCase(), lx + 24, rowY);

      const bx = lx + 168;
      const bw = 318;
      ctx.fillStyle = "#18222d";
      roundRect(ctx, bx, rowY - 16, bw, 20, 4);
      ctx.fill();

      const barGrad = ctx.createLinearGradient(bx, 0, bx + bw, 0);
      if (isStuck) {
        barGrad.addColorStop(0, "#b84e3d");
        barGrad.addColorStop(1, "#ea8876");
      } else if (isWait) {
        barGrad.addColorStop(0, "#b38724");
        barGrad.addColorStop(1, "#f0c95c");
      } else if (cw.state === "running") {
        barGrad.addColorStop(0, "#5da300");
        barGrad.addColorStop(1, "#9af000");
      } else {
        barGrad.addColorStop(0, "#3b4c5e");
        barGrad.addColorStop(1, "#627b94");
      }
      ctx.fillStyle = barGrad;
      roundRect(ctx, bx, rowY - 16, bw * pct, 20, 4);
      ctx.fill();

      ctx.fillStyle = isStuck ? "#f59c8b" : isWait ? "#f5d77a" : "#a9f22c";
      ctx.font = '700 15px "Spline Sans Mono", ui-monospace, monospace';
      ctx.fillText(`${cw.runs_24h}r`, bx + bw + 14, rowY);

      ctx.fillStyle = "#899db2";
      ctx.font = '500 14px "Spline Sans Mono", ui-monospace, monospace';
      const detail = `${cw.harness || "agent"} · ${(cw.doing || cw.state).slice(0, 16)}`;
      ctx.fillText(detail, bx + bw + 66, rowY);
    });
  }

  // === RIGHT TOP CARD: SANDBOX & COWORKER FLEET MATRIX ===
  const rx = lx + lw + 24;
  const rw = w - rx - 28;
  const rTopH = 290;
  ctx.fillStyle = "#0e141c";
  roundRect(ctx, rx, ly, rw, rTopH, 14);
  ctx.fill();
  ctx.strokeStyle = "rgba(186, 206, 224, 0.32)";
  ctx.lineWidth = 2;
  ctx.stroke();

  const sandboxCounts = new Map<string, number>();
  const harnessCounts = new Map<string, number>();
  for (const cw of coworkers) {
    const sb = cw.sandbox || "local";
    const hn = cw.harness || "agent";
    sandboxCounts.set(sb, (sandboxCounts.get(sb) ?? 0) + 1);
    harnessCounts.set(hn, (harnessCounts.get(hn) ?? 0) + 1);
  }
  const sbSummary = Array.from(sandboxCounts.entries())
    .map(([k, v]) => `${k.toUpperCase()}:${v}`)
    .join(" · ") || "NO SANDBOXES";

  ctx.fillStyle = "#e6eef6";
  ctx.font = '700 20px "Spline Sans Mono", ui-monospace, monospace';
  ctx.fillText("COWORKER SANDBOX FLEET", rx + 24, ly + 40);
  ctx.fillStyle = "#8aa0b5";
  ctx.font = '500 14px "Spline Sans Mono", ui-monospace, monospace';
  ctx.fillText(sbSummary.slice(0, 52), rx + 24, ly + 66);

  // 4 × 6 live coworker node tiles
  const cols = 6;
  const rows = 4;
  const tileW = (rw - 48 - (cols - 1) * 10) / cols;
  const tileH = 38;
  for (let r = 0; r < rows; r++) {
    for (let c = 0; c < cols; c++) {
      const idx = r * cols + c;
      const cw = coworkers[idx];
      const tx = rx + 24 + c * (tileW + 10);
      const ty = ly + 88 + r * (tileH + 10);
      const active = cw?.state === "running";
      const stuck = cw?.status_card?.light === "stuck";
      const wait = cw?.status_card?.light === "waiting";
      const pulse = active && (idx + tick) % 5 === 0;

      ctx.fillStyle = !cw
        ? "#10161e"
        : stuck
          ? "#341b1a"
          : wait
            ? "#302814"
            : pulse
              ? "#22382c"
              : "#18222c";
      roundRect(ctx, tx, ty, tileW, tileH, 6);
      ctx.fill();
      ctx.strokeStyle = !cw
        ? "#1e2732"
        : stuck
          ? "#ea8876"
          : wait
            ? "#f0c95c"
            : active
              ? "#62e6b0"
              : "#344454";
      ctx.lineWidth = 1.4;
      ctx.stroke();

      if (cw) {
        ctx.fillStyle = stuck ? "#ea8876" : wait ? "#f0c95c" : active ? "#7ef5ba" : "#6f8092";
        ctx.beginPath();
        ctx.arc(tx + tileW - 10, ty + 11, 3.4, 0, Math.PI * 2);
        ctx.fill();

        ctx.fillStyle = "#d0dfee";
        ctx.font = '600 12px "Spline Sans Mono", ui-monospace, monospace';
        ctx.fillText(cw.name.slice(0, 6), tx + 8, ty + 25);
      }
    }
  }

  // === RIGHT BOTTOM CARD: LIVE SERVICE PINGS & HARNESS MIX ===
  const rbY = ly + rTopH + 22;
  const rbH = lh - rTopH - 22;
  ctx.fillStyle = "#0e141c";
  roundRect(ctx, rx, rbY, rw, rbH, 14);
  ctx.fill();
  ctx.strokeStyle = "rgba(86, 212, 178, 0.3)";
  ctx.lineWidth = 2;
  ctx.stroke();

  ctx.fillStyle = "#62dfbe";
  ctx.font = '700 19px "Spline Sans Mono", ui-monospace, monospace';
  ctx.fillText("EXTERNAL SERVICE CALLS & HARNESSES", rx + 24, rbY + 38);

  const cards: Array<{ id: string; kind: string; metric: string; accent: string }> = [];
  const svcCounts = new Map<string, number>();
  for (const s of services) {
    svcCounts.set(s.service, (svcCounts.get(s.service) ?? 0) + 1);
  }
  for (const [svc, cnt] of Array.from(svcCounts.entries()).slice(0, 4)) {
    cards.push({
      id: svc.toUpperCase().slice(0, 8),
      kind: "SERVICE",
      metric: `${cnt} ping${cnt === 1 ? "" : "s"}`,
      accent: "#58d4c0",
    });
  }
  for (const [hn, cnt] of Array.from(harnessCounts.entries()).slice(0, 3)) {
    cards.push({
      id: hn.toUpperCase().slice(0, 8),
      kind: "HARNESS",
      metric: `${cnt} cw`,
      accent: "#8ee300",
    });
  }
  if (cards.length === 0) {
    cards.push(
      { id: "STAGE", kind: "API", metric: "LIVE", accent: "#76b900" },
      { id: "HANDOFF", kind: "SYNC", metric: `${handoffs.length}`, accent: "#58d4c0" }
    );
  }

  const shown = cards.slice(0, 6);
  const bayW = (rw - 48 - (shown.length - 1) * 10) / shown.length;
  shown.forEach((b, i) => {
    const bx = rx + 24 + i * (bayW + 10);
    const by = rbY + 58;
    const bh = rbH - 78;
    ctx.fillStyle = "#151d27";
    roundRect(ctx, bx, by, bayW, bh, 8);
    ctx.fill();

    ctx.fillStyle = b.accent;
    roundRect(ctx, bx, by, bayW, 6, 3);
    ctx.fill();

    ctx.fillStyle = "#eef3f8";
    ctx.font = '700 13px "Spline Sans Mono", ui-monospace, monospace';
    ctx.fillText(b.id, bx + 10, by + 34);

    ctx.fillStyle = "#899db2";
    ctx.font = '500 11px "Spline Sans Mono", ui-monospace, monospace';
    ctx.fillText(b.kind, bx + 10, by + 54);

    ctx.fillStyle = b.accent;
    ctx.font = '700 17px "Spline Sans Mono", ui-monospace, monospace';
    ctx.fillText(b.metric, bx + 10, by + bh - 18);
  });
}

// ==================== SHARED VECTOR APPLE LOGO GEOMETRY (CACHED ONCE) ====================

let sharedAppleLogoGeo: THREE.BufferGeometry | null = null;

/**
 * Crisp vector Apple silhouette (bitten body + tilted leaf) built from smooth cubic Béziers
 * centered at origin in XY (+Y = top/leaf, +X = right/bite, total height ≈ 1.0 unit).
 * Shared across every MacMiniUnit for razor-sharp edges at any zoom distance.
 */
function getAppleLogoGeometry(): THREE.BufferGeometry {
  if (sharedAppleLogoGeo) return sharedAppleLogoGeo;

  // Map 0..100 (y-down) design coordinates into centered y-up unit space
  const pt = (x: number, y: number): [number, number] => [(x - 50) / 96, (52 - y) / 96];

  const body = new THREE.Shape();
  body.moveTo(...pt(50, 31));
  // Top-right lobe over to upper bite cusp
  body.bezierCurveTo(...pt(58, 31), ...pt(62, 26), ...pt(70, 26));
  body.bezierCurveTo(...pt(78, 26), ...pt(84, 30), ...pt(87, 37));
  // Signature concave circular bite on the right side
  body.bezierCurveTo(...pt(78, 41), ...pt(74, 48), ...pt(74, 55));
  body.bezierCurveTo(...pt(74, 63), ...pt(80, 69), ...pt(88, 71));
  // Lower-right cheek sweeping into right foot
  body.bezierCurveTo(...pt(85, 81), ...pt(77, 96), ...pt(67, 96));
  // Gentle bottom center cleft between left and right feet
  body.bezierCurveTo(...pt(60, 96), ...pt(57, 92), ...pt(50, 92));
  body.bezierCurveTo(...pt(43, 92), ...pt(40, 96), ...pt(33, 96));
  // Full smooth left cheek rising to top-left lobe peak and back to top dimple
  body.bezierCurveTo(...pt(22, 96), ...pt(13, 78), ...pt(13, 56));
  body.bezierCurveTo(...pt(13, 37), ...pt(22, 26), ...pt(31, 26));
  body.bezierCurveTo(...pt(39, 26), ...pt(43, 31), ...pt(50, 31));

  const leaf = new THREE.Shape();
  leaf.moveTo(...pt(49, 24));
  leaf.bezierCurveTo(...pt(48, 13), ...pt(57, 5), ...pt(68, 4));
  leaf.bezierCurveTo(...pt(69, 15), ...pt(60, 24), ...pt(49, 24));

  const geo = new THREE.ShapeGeometry([body, leaf], 24);
  sharedAppleLogoGeo = geo;
  return geo;
}

// ==================== SHARED MERGED HARDWARE GEOMETRIES & MATERIALS ====================

function mergeParts(parts: THREE.BufferGeometry[]): THREE.BufferGeometry {
  const normalized = parts.map((g) => {
    const nonIdx = g.index ? g.toNonIndexed() : g;
    // Ensure identical attribute set (position, normal, uv) across mixed primitive types
    if (!nonIdx.getAttribute("normal")) nonIdx.computeVertexNormals();
    return nonIdx;
  });
  const merged = mergeGeometries(normalized, false);
  for (let i = 0; i < parts.length; i++) {
    if (normalized[i] !== parts[i]) normalized[i].dispose();
    parts[i].dispose();
  }
  if (!merged) throw new Error("Failed to merge Ops Bay hardware geometry");
  return merged;
}

interface SharedMacMiniAssets {
  bodyGeo: THREE.BufferGeometry;
  darkPartsGeo: THREE.BufferGeometry;
  appleLogoGeo: THREE.BufferGeometry;
  ledGeo: THREE.BufferGeometry;
  silverMat: THREE.MeshPhysicalMaterial;
  darkMat: THREE.MeshStandardMaterial;
  logoMat: THREE.MeshPhysicalMaterial;
  ledWhiteMat: THREE.MeshStandardMaterial;
  ledMintMat: THREE.MeshStandardMaterial;
}

let cachedMacMiniAssets: SharedMacMiniAssets | null = null;

function getMacMiniAssets(): SharedMacMiniAssets {
  if (cachedMacMiniAssets) return cachedMacMiniAssets;

  const w = 0.165;
  const h = 0.052;
  const d = 0.165;

  const bodyGeo = new RoundedBoxGeometry(w, h, d, 3, 0.011);
  bodyGeo.translate(0, 0.007 + h * 0.5, 0);

  // Merge circular recessed thermal foot + front USB-C slots + 3.5mm audio jack into 1 draw call
  const foot = new THREE.CylinderGeometry(w * 0.41, w * 0.39, 0.008, 18);
  foot.translate(0, 0.004, 0);

  const usbc1 = new THREE.BoxGeometry(0.011, 0.0045, 0.001);
  usbc1.translate(-0.024, 0.007 + h * 0.42, d * 0.5 + 0.0006);

  const usbc2 = new THREE.BoxGeometry(0.011, 0.0045, 0.001);
  usbc2.translate(-0.006, 0.007 + h * 0.42, d * 0.5 + 0.0006);

  const jack = new THREE.CylinderGeometry(0.0024, 0.0024, 0.001, 10);
  jack.rotateX(Math.PI / 2);
  jack.translate(0.014, 0.007 + h * 0.42, d * 0.5 + 0.0006);

  const darkPartsGeo = mergeParts([foot, usbc1, usbc2, jack]);

  const ledGeo = new THREE.SphereGeometry(0.0034, 8, 8);
  ledGeo.translate(w * 0.34, 0.007 + h * 0.44, d * 0.5 + 0.0012);

  cachedMacMiniAssets = {
    bodyGeo,
    darkPartsGeo,
    appleLogoGeo: getAppleLogoGeometry(),
    ledGeo,
    silverMat: new THREE.MeshPhysicalMaterial({
      color: "#d5dce4",
      metalness: 0.86,
      roughness: 0.22,
      clearcoat: 0.28,
      clearcoatRoughness: 0.25,
    }),
    darkMat: new THREE.MeshStandardMaterial({
      color: "#12151a",
      roughness: 0.65,
      metalness: 0.28,
    }),
    logoMat: new THREE.MeshPhysicalMaterial({
      color: "#14171d",
      metalness: 0.86,
      roughness: 0.07,
      clearcoat: 1.0,
      clearcoatRoughness: 0.05,
      envMapIntensity: 1.6,
    }),
    ledWhiteMat: new THREE.MeshStandardMaterial({
      color: "#f4fffc",
      emissive: "#e8f8ff",
      emissiveIntensity: 2.3,
      toneMapped: false,
    }),
    ledMintMat: new THREE.MeshStandardMaterial({
      color: "#f4fffc",
      emissive: "#8cf5c8",
      emissiveIntensity: 2.3,
      toneMapped: false,
    }),
  };
  return cachedMacMiniAssets;
}

type GpuLabel = "GEFORCE RTX" | "NVIDIA H200" | "RTX 5090";

interface SharedGpuAssets {
  coreGeo: THREE.BufferGeometry;
  backplateGeo: THREE.BufferGeometry;
  spineGeo: THREE.BufferGeometry;
  trimGeo: THREE.BufferGeometry;
  darkDetailGeo: THREE.BufferGeometry;
  glowGeo: THREE.BufferGeometry;
  rotorGeo: THREE.BufferGeometry;
  coreMat: THREE.MeshStandardMaterial;
  titaniumMat: THREE.MeshStandardMaterial;
  goldMat: THREE.MeshStandardMaterial;
  darkDetailMat: THREE.MeshStandardMaterial;
  glowMat: THREE.MeshStandardMaterial;
  rotorMat: THREE.MeshStandardMaterial;
  spineMats: Record<GpuLabel, THREE.MeshStandardMaterial>;
  backplateMats: Record<GpuLabel, THREE.MeshStandardMaterial>;
}

let cachedGpuAssets: SharedGpuAssets | null = null;

function getGpuAssets(): SharedGpuAssets {
  if (cachedGpuAssets) return cachedGpuAssets;

  const coreGeo = new RoundedBoxGeometry(0.31, 0.138, 0.056, 2, 0.005);
  coreGeo.translate(0, 0.072, 0);

  const backplateGeo = new THREE.PlaneGeometry(0.302, 0.13);
  backplateGeo.rotateY(Math.PI);
  backplateGeo.translate(0, 0.072, -0.029);

  const spineGeo = new THREE.PlaneGeometry(0.25, 0.044);
  spineGeo.rotateX(-Math.PI / 2);
  spineGeo.translate(0, 0.147, 0);

  // Merge top/bottom X-frame rails, left I/O bracket, diagonal X-bars, and both fan surround rings (7 parts -> 1 mesh!)
  const topRail = new THREE.BoxGeometry(0.314, 0.011, 0.062);
  topRail.translate(0, 0.141, 0);
  const botRail = new THREE.BoxGeometry(0.314, 0.009, 0.062);
  botRail.translate(0, 0.004, 0);
  const ioBracket = new THREE.BoxGeometry(0.006, 0.146, 0.064);
  ioBracket.translate(-0.158, 0.072, 0);
  const xBar1 = new THREE.BoxGeometry(0.14, 0.011, 0.005);
  xBar1.rotateZ(0.42);
  xBar1.translate(0, 0.072, 0.0305);
  const xBar2 = new THREE.BoxGeometry(0.14, 0.011, 0.005);
  xBar2.rotateZ(-0.42);
  xBar2.translate(0, 0.072, 0.0305);
  const ringL = new THREE.TorusGeometry(0.052, 0.0042, 8, 22);
  ringL.translate(-0.082, 0.072, 0.032);
  const ringR = new THREE.TorusGeometry(0.052, 0.0042, 8, 22);
  ringR.translate(0.082, 0.072, 0.032);
  const trimGeo = mergeParts([topRail, botRail, ioBracket, xBar1, xBar2, ringL, ringR]);

  // Merge recessed dark fan wells + right end cap (3 parts -> 1 mesh!)
  const wellL = new THREE.CylinderGeometry(0.052, 0.052, 0.005, 20);
  wellL.rotateX(Math.PI / 2);
  wellL.translate(-0.082, 0.072, 0.029);
  const wellR = new THREE.CylinderGeometry(0.052, 0.052, 0.005, 20);
  wellR.rotateX(Math.PI / 2);
  wellR.translate(0.082, 0.072, 0.029);
  const endCap = new THREE.BoxGeometry(0.008, 0.142, 0.062);
  endCap.translate(0.158, 0.072, 0);
  const darkDetailGeo = mergeParts([wellL, wellR, endCap]);

  // Merge all glowing NVIDIA green edge strips + static center hub dots (5 parts -> 1 mesh!)
  const glowL = new THREE.BoxGeometry(0.003, 0.104, 0.014);
  glowL.translate(-0.163, 0.072, 0);
  const glowR = new THREE.BoxGeometry(0.003, 0.104, 0.014);
  glowR.translate(0.163, 0.072, 0);
  const glowTop = new THREE.BoxGeometry(0.22, 0.0055, 0.0025);
  glowTop.translate(0, 0.141, 0.032);
  const dotL = new THREE.CylinderGeometry(0.0045, 0.0045, 0.001, 10);
  dotL.rotateX(Math.PI / 2);
  dotL.translate(-0.082, 0.072, 0.0355);
  const dotR = new THREE.CylinderGeometry(0.0045, 0.0045, 0.001, 10);
  dotR.rotateX(Math.PI / 2);
  dotR.translate(0.082, 0.072, 0.0355);
  const glowGeo = mergeParts([glowL, glowR, glowTop, dotL, dotR]);

  // Merge center hub + 6 angled blades into 1 single spinning fan rotor geometry (7 parts -> 1 mesh!)
  const rotorParts: THREE.BufferGeometry[] = [];
  const hub = new THREE.CylinderGeometry(0.014, 0.014, 0.005, 12);
  hub.rotateX(Math.PI / 2);
  rotorParts.push(hub);
  for (let bi = 0; bi < 6; bi++) {
    const a = (bi * Math.PI * 2) / 6;
    const blade = new THREE.BoxGeometry(0.032, 0.009, 0.002);
    blade.rotateZ(a);
    blade.translate(Math.cos(a) * 0.028, Math.sin(a) * 0.028, 0);
    rotorParts.push(blade);
  }
  const rotorGeo = mergeParts(rotorParts);

  const labels: GpuLabel[] = ["GEFORCE RTX", "NVIDIA H200", "RTX 5090"];
  const spineMats = {} as Record<GpuLabel, THREE.MeshStandardMaterial>;
  const backplateMats = {} as Record<GpuLabel, THREE.MeshStandardMaterial>;
  for (const lbl of labels) {
    const st = getGpuSpineTexture(lbl);
    spineMats[lbl] = new THREE.MeshStandardMaterial({
      map: st,
      emissive: "#76b900",
      emissiveMap: st,
      emissiveIntensity: 1.15,
      roughness: 0.28,
      metalness: 0.4,
      toneMapped: false,
    });
    backplateMats[lbl] = new THREE.MeshStandardMaterial({
      map: getGpuBackplateTexture(lbl),
      metalness: 0.62,
      roughness: 0.34,
    });
  }

  cachedGpuAssets = {
    coreGeo,
    backplateGeo,
    spineGeo,
    trimGeo,
    darkDetailGeo,
    glowGeo,
    rotorGeo,
    coreMat: new THREE.MeshStandardMaterial({
      color: "#1b2027",
      map: getHeatsinkFinTexture(),
      metalness: 0.74,
      roughness: 0.34,
    }),
    titaniumMat: new THREE.MeshStandardMaterial({
      color: "#8f96a0",
      metalness: 0.86,
      roughness: 0.24,
    }),
    goldMat: new THREE.MeshStandardMaterial({
      color: "#c8a75b",
      metalness: 0.86,
      roughness: 0.24,
    }),
    darkDetailMat: new THREE.MeshStandardMaterial({
      color: "#12161c",
      roughness: 0.52,
      metalness: 0.5,
    }),
    glowMat: new THREE.MeshStandardMaterial({
      color: "#8ef000",
      emissive: "#76b900",
      emissiveIntensity: 2.0,
      toneMapped: false,
    }),
    rotorMat: new THREE.MeshStandardMaterial({
      color: "#343c48",
      metalness: 0.7,
      roughness: 0.32,
    }),
    spineMats,
    backplateMats,
  };
  return cachedGpuAssets;
}

// ==================== SHARED CURVED CABLE HELPER ====================

/** Smooth draped braided cable / fiber patch cord between two local 3D points. */
const CableArc: React.FC<{
  from: [number, number, number];
  to: [number, number, number];
  sag?: number;
  outX?: number;
  outZ?: number;
  radius?: number;
  color: string;
}> = ({ from, to, sag = 0.05, outX = 0, outZ = 0, radius = 0.0045, color }) => {
  const geo = useMemo(() => {
    const mid = new THREE.Vector3(
      (from[0] + to[0]) * 0.5 + outX,
      Math.min(from[1], to[1]) - sag,
      (from[2] + to[2]) * 0.5 + outZ
    );
    const curve = new THREE.CatmullRomCurve3([
      new THREE.Vector3(...from),
      mid,
      new THREE.Vector3(...to),
    ]);
    return new THREE.TubeGeometry(curve, 12, radius, 6, false);
  }, [from, to, sag, outX, outZ, radius]);

  useEffect(() => () => geo.dispose(), [geo]);

  return (
    <mesh geometry={geo}>
      <meshStandardMaterial color={color} roughness={0.55} metalness={0.18} />
    </mesh>
  );
};

// ==================== REUSABLE HERO HARDWARE UNITS ====================

/**
 * Precision CNC-anodized silver Apple Mac Mini (M4 / Pro silhouette).
 * Front fascia faces local +Z (USB-C / Thunderbolt ports, 3.5mm jack, crisp white power LED).
 * Uses shared merged geometries & materials (4 meshes total per unit).
 */
export const MacMiniUnit: React.FC<{
  position?: [number, number, number];
  rotation?: [number, number, number];
  scale?: number;
  ledPhase?: number;
  castShadow?: boolean;
}> = ({
  position = [0, 0, 0],
  rotation = [0, 0, 0],
  scale = 1,
  ledPhase = 0,
  castShadow = false,
}) => {
  const assets = useMemo(() => getMacMiniAssets(), []);
  const h = 0.052;

  return (
    <group position={position} rotation={rotation} scale={scale}>
      {/* Recessed matte-black thermal foot + front USB-C / 3.5mm ports (1 merged mesh) */}
      <mesh geometry={assets.darkPartsGeo} material={assets.darkMat} receiveShadow={castShadow} />

      {/* CNC anodized silver aluminum unibody enclosure */}
      <mesh
        geometry={assets.bodyGeo}
        material={assets.silverMat}
        castShadow={castShadow}
        receiveShadow={castShadow}
      />

      {/* Inlaid mirror-gloss obsidian bitten Apple logo centered on top face (vector ShapeGeometry) */}
      <mesh
        geometry={assets.appleLogoGeo}
        material={assets.logoMat}
        position={[0, 0.007 + h + 0.0005, 0]}
        rotation={[-Math.PI / 2, 0, 0]}
        scale={0.044}
      />

      {/* Iconic crisp white power status LED dot on front-right */}
      <mesh
        geometry={assets.ledGeo}
        material={ledPhase % 5 === 0 ? assets.ledMintMat : assets.ledWhiteMat}
      />
    </group>
  );
};

/**
 * Flagship NVIDIA GeForce RTX Founders Edition / Compute Accelerator Card.
 * Local orientation:
 * - Card length runs along local X (-0.155 .. +0.155)
 * - Card height runs along local Y (0 .. 0.142)
 * - Card thickness (3-slot shroud) runs along local Z (-0.031 .. +0.031)
 * - Fan face faces +Z; glowing NVIDIA green spine faces +Y (and front-edge glow faces ±X / +Z).
 * Uses shared merged geometries & materials (8 meshes total per card, down from 33).
 */
export const NvidiaGpuCard: React.FC<{
  position?: [number, number, number];
  rotation?: [number, number, number];
  scale?: number;
  label?: GpuLabel;
  accent?: "titanium" | "gold";
  castShadow?: boolean;
}> = ({
  position = [0, 0, 0],
  rotation = [0, 0, 0],
  scale = 1,
  label = "GEFORCE RTX",
  accent = "titanium",
  castShadow = false,
}) => {
  const assets = useMemo(() => getGpuAssets(), []);

  return (
    <group position={position} rotation={rotation} scale={scale}>
      {/* Dense aluminum fin-stack core */}
      <mesh
        geometry={assets.coreGeo}
        material={assets.coreMat}
        castShadow={castShadow}
        receiveShadow={castShadow}
      />

      {/* Anodized black vented flow-through GPU backplate on -Z face */}
      <mesh geometry={assets.backplateGeo} material={assets.backplateMats[label]} />

      {/* Top illuminated NVIDIA GEFORCE RTX / H200 spine badge */}
      <mesh geometry={assets.spineGeo} material={assets.spineMats[label]} />

      {/* Merged X-frame rails, I/O bracket, diagonal X-shroud bars & dual fan rings (1 mesh) */}
      <mesh
        geometry={assets.trimGeo}
        material={accent === "gold" ? assets.goldMat : assets.titaniumMat}
      />

      {/* Merged recessed dark fan wells & right end cap (1 mesh) */}
      <mesh geometry={assets.darkDetailGeo} material={assets.darkDetailMat} />

      {/* Merged glowing NVIDIA green edge bars & center hub dots (1 mesh) */}
      <mesh geometry={assets.glowGeo} material={assets.glowMat} />

      {/* Dual spinning 6-blade axial fan rotors (1 merged mesh per rotor = 2 meshes) */}
      <mesh
        name="gpu-fan-rotor"
        geometry={assets.rotorGeo}
        material={assets.rotorMat}
        position={[-0.082, 0.072, 0.032]}
      />
      <mesh
        name="gpu-fan-rotor"
        geometry={assets.rotorGeo}
        material={assets.rotorMat}
        position={[0.082, 0.072, 0.032]}
      />
    </group>
  );
};

/**
 * Compact Desktop External NVIDIA GPU (eGPU) Compute Dock + Mini Stack for Ops Console endcaps.
 * Gives an up-close foreground hero of an exposed glowing NVIDIA GPU & silver Mac Mini right beside the desks!
 */
export const OpsConsoleComputePod: React.FC<{
  position: [number, number, number];
  rotation?: [number, number, number];
}> = ({ position, rotation = [0, 0, 0] }) => {
  const groupRef = useRef<THREE.Group>(null);
  const rotorsRef = useRef<THREE.Object3D[]>([]);

  useEffect(() => {
    const list: THREE.Object3D[] = [];
    groupRef.current?.traverse((obj) => {
      if (obj.name === "gpu-fan-rotor") list.push(obj);
    });
    rotorsRef.current = list;
  }, []);

  useFrame((_, delta) => {
    const dt = Math.min(delta, 0.05);
    const list = rotorsRef.current;
    for (let i = 0; i < list.length; i++) {
      list[i].rotation.z -= dt * 7.5;
    }
  });

  return (
    <group ref={groupRef} position={position} rotation={rotation}>
      {/* Compact open-frame anodized titanium eGPU dock holding a live NVIDIA RTX card */}
      <group position={[-0.12, 0, 0]}>
        {/* Heavy dark aluminum base cradle */}
        <RoundedBox args={[0.34, 0.022, 0.14]} radius={0.005} position={[0, 0.011, 0]} castShadow receiveShadow>
          <meshStandardMaterial color="#181d24" metalness={0.68} roughness={0.34} />
        </RoundedBox>
        {/* Minimal brushed-steel side carry arch framing the exposed GPU */}
        <mesh position={[-0.165, 0.105, 0]} castShadow>
          <boxGeometry args={[0.012, 0.19, 0.125]} />
          <meshStandardMaterial color="#242b35" metalness={0.72} roughness={0.32} />
        </mesh>
        <mesh position={[0.165, 0.105, 0]} castShadow>
          <boxGeometry args={[0.012, 0.19, 0.125]} />
          <meshStandardMaterial color="#242b35" metalness={0.72} roughness={0.32} />
        </mesh>
        <mesh position={[0, 0.198, -0.056]}>
          <boxGeometry args={[0.34, 0.01, 0.012]} />
          <meshStandardMaterial color="#38414e" metalness={0.78} roughness={0.28} />
        </mesh>
        {/* Seated flagship RTX 5090 card inside the open dock */}
        <NvidiaGpuCard
          position={[0, 0.024, 0.006]}
          scale={0.95}
          label="RTX 5090"
          accent="titanium"
          castShadow
        />
      </group>

      {/* Stacked pair of gleaming silver Mac Minis beside the eGPU dock */}
      <group position={[0.18, 0, 0]}>
        <MacMiniUnit position={[0, 0, 0]} scale={0.86} ledPhase={0} castShadow />
        <MacMiniUnit position={[0, 0.051, 0]} scale={0.86} ledPhase={1} castShadow />
        <CableArc
          from={[-0.06, 0.04, -0.06]}
          to={[-0.16, 0.09, -0.05]}
          sag={0.01}
          outZ={-0.03}
          radius={0.0038}
          color="#34d4c2"
        />
      </group>
    </group>
  );
};

// ==================== RACK-MOUNT BLADES FOR THE 7-BAY EAST DATA CENTER WALL ====================

/** Iconic 4U NVIDIA DGX (H200 / B200) Gold-Lattice Compute Blade inside a rack bay (facing -X). */
const RackDgxBlade: React.FC<{ y: number; model: "H200" | "B200" }> = ({ y, model }) => {
  const bezelTex = useMemo(() => getDgxBezelTexture(model), [model]);
  return (
    <group position={[0, y, 0]}>
      {/* 4U server chassis body */}
      <mesh castShadow receiveShadow>
        <boxGeometry args={[0.45, 0.34, 0.84]} />
        <meshStandardMaterial color="#13171e" metalness={0.62} roughness={0.38} />
      </mesh>
      {/* Signature gold geometric front bezel facing -X into Ops Bay */}
      <mesh position={[-0.228, 0, 0]} rotation={[0, -Math.PI / 2, 0]}>
        <planeGeometry args={[0.82, 0.32]} />
        <meshStandardMaterial
          map={bezelTex}
          emissive="#76b900"
          emissiveMap={bezelTex}
          emissiveIntensity={0.38}
          metalness={0.55}
          roughness={0.34}
        />
      </mesh>
      {/* Glowing NVIDIA green bezel accent bar on left & right of DGX faceplate */}
      <mesh position={[-0.233, -0.145, 0]}>
        <boxGeometry args={[0.006, 0.01, 0.78]} />
        <meshStandardMaterial
          color="#86dc00"
          emissive="#76b900"
          emissiveIntensity={1.65}
          toneMapped={false}
        />
      </mesh>
      {/* Brushed aluminum rack-mount pull handles */}
      {[-0.395, 0.395].map((hz) => (
        <group key={hz} position={[-0.244, 0, hz]}>
          <mesh>
            <boxGeometry args={[0.032, 0.22, 0.016]} />
            <meshStandardMaterial color="#8f98a4" metalness={0.86} roughness={0.24} />
          </mesh>
        </group>
      ))}
    </group>
  );
};

/** 1U Top-of-Rack 400GbE / InfiniBand Switch (facing -X). */
const RackSwitch1U: React.FC<{ y: number; label: string }> = ({ y, label }) => {
  const tex = useMemo(() => getSwitch1UTexture(label), [label]);
  return (
    <group position={[0, y, 0]}>
      <mesh castShadow>
        <boxGeometry args={[0.43, 0.105, 0.84]} />
        <meshStandardMaterial color="#161b23" metalness={0.65} roughness={0.36} />
      </mesh>
      <mesh position={[-0.217, 0, 0]} rotation={[0, -Math.PI / 2, 0]}>
        <planeGeometry args={[0.82, 0.098]} />
        <meshStandardMaterial
          map={tex}
          emissive="#4ee8b8"
          emissiveMap={tex}
          emissiveIntensity={0.42}
          roughness={0.35}
          metalness={0.4}
        />
      </mesh>
    </group>
  );
};

/** 2U High-Density NVMe Flash Storage Array (facing -X). */
const RackNvme2U: React.FC<{ y: number }> = ({ y }) => {
  const tex = useMemo(() => getNvmeArrayTexture(), []);
  return (
    <group position={[0, y, 0]}>
      <mesh castShadow>
        <boxGeometry args={[0.44, 0.19, 0.84]} />
        <meshStandardMaterial color="#131820" metalness={0.6} roughness={0.4} />
      </mesh>
      <mesh position={[-0.222, 0, 0]} rotation={[0, -Math.PI / 2, 0]}>
        <planeGeometry args={[0.82, 0.18]} />
        <meshStandardMaterial
          map={tex}
          emissive="#58e09e"
          emissiveMap={tex}
          emissiveIntensity={0.28}
          roughness={0.42}
          metalness={0.38}
        />
      </mesh>
    </group>
  );
};

/** Bottom 4U Rack UPS Power Module (facing -X). */
const RackUps4U: React.FC<{ y: number; loadKw: string }> = ({ y, loadKw }) => {
  const tex = useMemo(() => getRackUpsTexture(loadKw), [loadKw]);
  return (
    <group position={[0, y, 0]}>
      <mesh castShadow receiveShadow>
        <boxGeometry args={[0.45, 0.34, 0.84]} />
        <meshStandardMaterial color="#10141a" metalness={0.58} roughness={0.44} />
      </mesh>
      <mesh position={[-0.227, 0, 0]} rotation={[0, -Math.PI / 2, 0]}>
        <planeGeometry args={[0.82, 0.32]} />
        <meshStandardMaterial
          map={tex}
          emissive="#76b900"
          emissiveMap={tex}
          emissiveIntensity={0.32}
          roughness={0.45}
        />
      </mesh>
    </group>
  );
};

/**
 * Open-Frame Multi-GPU Shelf holding 5 flagship NVIDIA GPUs standing upright in a row!
 * Each card is angled slightly so BOTH the glowing NVIDIA green spine AND the dual spinning fans
 * are clearly visible from across the Ops Bay!
 */
const RackOpenGpuShelf: React.FC<{
  y: number;
  label?: "GEFORCE RTX" | "NVIDIA H200" | "RTX 5090";
  accent?: "titanium" | "gold";
}> = ({ y, label = "GEFORCE RTX", accent = "titanium" }) => {
  const zSlots = [-0.32, -0.16, 0, 0.16, 0.32];
  return (
    <group position={[0, y, 0]}>
      {/* Heavy vented matte-black rack shelf deck */}
      <mesh position={[0, 0, 0]} castShadow receiveShadow>
        <boxGeometry args={[0.44, 0.02, 0.84]} />
        <meshStandardMaterial color="#1a2029" metalness={0.68} roughness={0.35} />
      </mesh>
      {/* Subtle cool-green under-lip rack illumination bar lighting the bay below */}
      <mesh position={[-0.21, -0.012, 0]}>
        <boxGeometry args={[0.01, 0.006, 0.78]} />
        <meshStandardMaterial
          color="#a8ff4a"
          emissive="#76b900"
          emissiveIntensity={1.6}
          toneMapped={false}
        />
      </mesh>
      {/* Top PCIe power distribution crossbar */}
      <mesh position={[-0.08, 0.25, 0]}>
        <boxGeometry args={[0.022, 0.018, 0.82]} />
        <meshStandardMaterial color="#252c36" metalness={0.72} roughness={0.32} />
      </mesh>

      {/* 5 side-by-side flagship NVIDIA GPUs mounted on risers: glowing green end faces -X, spinning fans angle toward SW camera (+Z/-X) */}
      {zSlots.map((gz, gi) => (
        <group key={gi} position={[-0.01, 0.018, gz]}>
          {/* Dark PCIe riser base block */}
          <mesh position={[0, 0.008, 0]}>
            <boxGeometry args={[0.26, 0.016, 0.052]} />
            <meshStandardMaterial color="#0f1318" metalness={0.4} roughness={0.55} />
          </mesh>
          <NvidiaGpuCard
            position={[0, 0.018, 0]}
            rotation={[0, -0.2, 0]}
            scale={0.98}
            label={label}
            accent={accent}
          />
          {/* Curved 12VHPWR braided power lead up to top rail */}
          <CableArc
            from={[-0.08, 0.165, 0.01]}
            to={[-0.08, 0.245, 0]}
            sag={-0.015}
            outX={-0.035}
            radius={0.0042}
            color="#20252d"
          />
        </group>
      ))}
    </group>
  );
};

/**
 * Broadside Open Showcase NVIDIA GPU Shelf holding 2 flagship Founders Edition GPUs mounted
 * FULL-FRONTAL facing -X directly into the Ops Bay so both spinning axial fans, titanium X-frames,
 * and glowing green `GEFORCE RTX` / `RTX 5090` badges pop unmistakably!
 */
const RackShowcaseGpuShelf: React.FC<{
  y: number;
  label?: "GEFORCE RTX" | "NVIDIA H200" | "RTX 5090";
  accent?: "titanium" | "gold";
}> = ({ y, label = "RTX 5090", accent = "titanium" }) => (
  <group position={[0, y, 0]}>
    {/* Heavy vented rack shelf deck */}
    <mesh castShadow receiveShadow>
      <boxGeometry args={[0.44, 0.02, 0.84]} />
      <meshStandardMaterial color="#1a2029" metalness={0.68} roughness={0.35} />
    </mesh>
    {/* Under-lip NVIDIA green glow strip */}
    <mesh position={[-0.21, -0.012, 0]}>
      <boxGeometry args={[0.01, 0.006, 0.78]} />
      <meshStandardMaterial
        color="#a8ff4a"
        emissive="#76b900"
        emissiveIntensity={1.6}
        toneMapped={false}
      />
    </mesh>
    {/* Rear dark riser backplane behind the two showcase GPUs */}
    <mesh position={[0.06, 0.14, 0]}>
      <boxGeometry args={[0.02, 0.24, 0.8]} />
      <meshStandardMaterial color="#11161e" metalness={0.55} roughness={0.48} />
    </mesh>
    {/* Two full-frontal flagship GPUs facing straight -X (plus subtle top glowing NVIDIA badge strip) */}
    {[-0.21, 0.21].map((gz, gi) => (
      <group key={gi} position={[-0.08, 0.028, gz]}>
        {/* Vertical PCIe riser bracket */}
        <mesh position={[0.04, 0.012, 0]}>
          <boxGeometry args={[0.08, 0.024, 0.34]} />
          <meshStandardMaterial color="#0e1218" metalness={0.5} roughness={0.5} />
        </mesh>
        <NvidiaGpuCard
          position={[0, 0.024, 0]}
          rotation={[0, -Math.PI / 2, 0]}
          scale={1.12}
          label={label}
          accent={accent}
        />
        {/* Braided 12VHPWR power lead curving back to the riser backplane */}
        <CableArc
          from={[0.0, 0.18, 0.0]}
          to={[0.14, 0.23, 0.0]}
          sag={-0.02}
          radius={0.0048}
          color="#20252d"
        />
      </group>
    ))}
  </group>
);

/**
 * Dedicated Apple Silicon Mac Mini Cluster Shelf holding 4 gleaming anodized silver Mac Minis side-by-side
 * with flush under-shelf white LED accent lighting and looped aqua Thunderbolt/10GbE cables.
 */
const RackMacMiniShelf: React.FC<{
  y: number;
  seedOffset: number;
  stacked?: boolean;
  underLit?: boolean;
}> = ({ y, seedOffset, stacked = false, underLit = true }) => {
  const zSlots = [-0.295, -0.098, 0.098, 0.295];
  return (
    <group position={[0, y, 0]}>
      {/* Satin dark-slate aluminum cluster shelf tray */}
      <mesh castShadow receiveShadow>
        <boxGeometry args={[0.44, 0.02, 0.84]} />
        <meshStandardMaterial color="#1d242e" metalness={0.7} roughness={0.32} />
      </mesh>
      {/* Brushed silver shelf front trim */}
      <mesh position={[-0.222, 0, 0]}>
        <boxGeometry args={[0.006, 0.022, 0.84]} />
        <meshStandardMaterial color="#8f9aa8" metalness={0.86} roughness={0.24} />
      </mesh>
      {/* Flush under-shelf recessed cool-white LED strip lighting the Mac Mini tier below (never floating!) */}
      {underLit && (
        <mesh position={[-0.2, -0.012, 0]}>
          <boxGeometry args={[0.01, 0.005, 0.78]} />
          <meshStandardMaterial
            color="#f2f9ff"
            emissive="#cce8ff"
            emissiveIntensity={1.65}
            toneMapped={false}
          />
        </mesh>
      )}

      {/* 4 anodized silver Mac Minis facing -X (or double-stacked pairs = 8 per shelf!) */}
      {zSlots.map((mz, mi) => (
        <group key={mi} position={[-0.05, 0.011, mz]}>
          <MacMiniUnit
            rotation={[0, -Math.PI / 2, 0]}
            scale={1.06}
            ledPhase={seedOffset + mi}
          />
          {stacked && (
            <MacMiniUnit
              position={[0, 0.062, 0]}
              rotation={[0, -Math.PI / 2, 0]}
              scale={1.06}
              ledPhase={seedOffset + mi + 4}
            />
          )}
          {/* Crisp aqua Thunderbolt interconnect cable looping cleanly to the rear rail */}
          <CableArc
            from={[0.09, 0.032, 0]}
            to={[0.17, 0.09, 0.06]}
            sag={0.01}
            outZ={0.02}
            radius={0.0036}
            color="#38d4c4"
          />
        </group>
      ))}
    </group>
  );
};

/**
 * Full 7-Bay East Ops Bay Data Center Wall (x = 13.68, z = -8.0 .. -1.4).
 * Replaces flat monolithic boxes with open 4-post compute racks housing NVIDIA DGX H200/B200 nodes,
 * open-frame multi-GPU RTX shelves with spinning fans, gleaming Apple Silicon Mac Mini clusters,
 * 400GbE InfiniBand switches, draped fiber-optic bundles, overhead cable ladder, and cold-aisle floor grates.
 */
export const OpsRackWall: React.FC = () => {
  const wallRef = useRef<THREE.Group>(null);
  const rotorsRef = useRef<THREE.Object3D[]>([]);
  const pulseLedsRef = useRef<THREE.Group>(null);

  useEffect(() => {
    const list: THREE.Object3D[] = [];
    wallRef.current?.traverse((obj) => {
      if (obj.name === "gpu-fan-rotor") list.push(obj);
    });
    rotorsRef.current = list;
  }, []);

  useFrame(({ clock }, delta) => {
    const dt = Math.min(delta, 0.05);
    // Smoothly spin all visible GPU axial cooling fans across the racks (cached flat array!)
    const rotors = rotorsRef.current;
    for (let i = 0; i < rotors.length; i++) {
      rotors[i].rotation.z -= dt * 8.2;
    }

    // Subtle organic breathing on rack telemetry pillar indicators
    const g = pulseLedsRef.current;
    if (g) {
      const t = clock.elapsedTime;
      g.children.forEach((child, idx) => {
        const m = (child as THREE.Mesh).material as THREE.MeshStandardMaterial;
        m.emissiveIntensity = 1.0 + Math.sin(t * 2.2 + idx * 1.13) * 0.55;
      });
    }
  });

  const bays = useMemo(
    () => [
      { z: -8.0, tag: "GPU-01", sub: "DGX · RTX", accent: "#76b900", kind: "gpu-dgx" as const, kw: "3.4 kW" },
      { z: -6.9, tag: "GPU-02", sub: "15× RTX", accent: "#76b900", kind: "gpu-open" as const, kw: "3.8 kW" },
      { z: -5.8, tag: "MAC-01", sub: "MLX FARM", accent: "#d4e0ee", kind: "mac-cluster" as const, kw: "1.6 kW" },
      { z: -4.7, tag: "DGX-00", sub: "SUPERPOD", accent: "#dbb860", kind: "dgx-core" as const, kw: "4.6 kW" },
      { z: -3.6, tag: "GPU-03", sub: "15× RTX", accent: "#76b900", kind: "gpu-open" as const, kw: "3.7 kW" },
      { z: -2.5, tag: "MAC-02", sub: "MLX FARM", accent: "#d4e0ee", kind: "mac-cluster" as const, kw: "1.5 kW" },
      { z: -1.4, tag: "GPU-04", sub: "EDGE GPU", accent: "#56d4c0", kind: "gpu-dgx" as const, kw: "2.9 kW" },
    ],
    []
  );

  return (
    <group ref={wallRef} position={[13.66, 0, 0]}>
      {/* ==================== 7 OPEN-ARCHITECTURAL 42U COMPUTE RACK BAYS ==================== */}
      {bays.map((bay, bi) => {
        const hdrTex = getRackHeaderTexture(bay.tag, bay.sub, bay.accent);
        return (
          <group key={bay.tag} position={[0, 0, bay.z]}>
            {/* Solid recessed matte-obsidian rear backplane & top/bottom plinths */}
            <mesh position={[0.22, 1.72, 0]} receiveShadow>
              <boxGeometry args={[0.04, 3.44, 0.94]} />
              <meshStandardMaterial color="#10141b" metalness={0.45} roughness={0.62} />
            </mesh>
            {/* Heavy base plinth */}
            <mesh position={[0, 0.08, 0]} castShadow receiveShadow>
              <boxGeometry args={[0.48, 0.16, 0.94]} />
              <meshStandardMaterial color="#12161e" metalness={0.6} roughness={0.42} />
            </mesh>
            {/* Top rack crown header with crisp illuminated bay tag */}
            <mesh position={[0, 3.36, 0]} castShadow>
              <boxGeometry args={[0.48, 0.18, 0.94]} />
              <meshStandardMaterial color="#131821" metalness={0.62} roughness={0.38} />
            </mesh>
            <mesh position={[-0.243, 3.36, 0]} rotation={[0, -Math.PI / 2, 0]}>
              <planeGeometry args={[0.88, 0.15]} />
              <meshStandardMaterial
                map={hdrTex}
                emissive={bay.accent}
                emissiveMap={hdrTex}
                emissiveIntensity={0.45}
                roughness={0.32}
              />
            </mesh>

            {/* 4 heavy structural blackened-steel rack posts + slim silver perforated front mounting rails */}
            {[
              [-0.22, -0.45],
              [-0.22, 0.45],
              [0.21, -0.45],
              [0.21, 0.45],
            ].map(([px, pz], pi) => (
              <mesh key={pi} position={[px, 1.72, pz]} castShadow>
                <boxGeometry args={[0.042, 3.44, 0.042]} />
                <meshStandardMaterial color="#171c24" metalness={0.68} roughness={0.36} />
              </mesh>
            ))}
            {/* Metallic U-marking vertical rail trim on front left/right posts */}
            {[-0.425, 0.425].map((rz) => (
              <mesh key={rz} position={[-0.232, 1.72, rz]}>
                <boxGeometry args={[0.008, 3.12, 0.012]} />
                <meshStandardMaterial color="#586372" metalness={0.82} roughness={0.28} />
              </mesh>
            ))}
            {/* Thin side divider panels with upper ventilation cutouts */}
            {[-0.46, 0.46].map((sz) => (
              <mesh key={sz} position={[0.02, 1.72, sz]}>
                <boxGeometry args={[0.42, 3.3, 0.012]} />
                <meshStandardMaterial color="#12161e" metalness={0.55} roughness={0.48} />
              </mesh>
            ))}

            {/* Vertical fiber-optic trunk cables running neatly along the bay's front-right channel */}
            <CableArc
              from={[-0.19, 3.12, 0.40]}
              to={[-0.19, 1.48, 0.40]}
              sag={0.02}
              outX={-0.02}
              radius={0.0065}
              color={bay.kind === "mac-cluster" ? "#38d4c4" : "#76b900"}
            />
            <CableArc
              from={[-0.19, 3.10, -0.40]}
              to={[-0.19, 1.85, -0.40]}
              sag={0.02}
              outX={-0.02}
              radius={0.0055}
              color="#38d4c4"
            />

            {/* ==================== CURATED BAY HARDWARE CONTENTS ==================== */}
            <RackSwitch1U y={3.14} label={bay.tag} />
            {/* Neat patch cord swoops dropping from top-of-rack switch into vertical channel */}
            <CableArc
              from={[-0.22, 3.13, 0.14]}
              to={[-0.2, 3.04, 0.4]}
              sag={0.03}
              outX={-0.03}
              radius={0.0042}
              color="#38d4c4"
            />
            <CableArc
              from={[-0.22, 3.13, -0.06]}
              to={[-0.2, 3.04, -0.4]}
              sag={0.04}
              outX={-0.035}
              radius={0.0042}
              color="#76b900"
            />

            {bay.kind === "gpu-dgx" && (
              <>
                <RackDgxBlade y={2.76} model={bi === 0 ? "B200" : "H200"} />
                <RackShowcaseGpuShelf y={2.12} label="RTX 5090" accent="titanium" />
                <RackOpenGpuShelf y={1.62} label="GEFORCE RTX" accent="titanium" />
                <RackDgxBlade y={1.16} model="H200" />
                <RackNvme2U y={0.78} />
                <RackUps4U y={0.38} loadKw={bay.kw} />
              </>
            )}

            {bay.kind === "gpu-open" && (
              <>
                <RackOpenGpuShelf y={2.64} label="RTX 5090" accent="titanium" />
                <RackShowcaseGpuShelf y={2.14} label="GEFORCE RTX" accent="gold" />
                <RackDgxBlade y={1.66} model="H200" />
                <RackOpenGpuShelf y={1.06} label="NVIDIA H200" accent="titanium" />
                <RackNvme2U y={0.76} />
                <RackUps4U y={0.38} loadKw={bay.kw} />
              </>
            )}

            {bay.kind === "dgx-core" && (
              <>
                <RackSwitch1U y={2.99} label="NVLINK-01" />
                <RackDgxBlade y={2.66} model="B200" />
                <RackShowcaseGpuShelf y={2.02} label="NVIDIA H200" accent="gold" />
                <RackDgxBlade y={1.58} model="H200" />
                <RackDgxBlade y={1.14} model="B200" />
                <RackNvme2U y={0.78} />
                <RackUps4U y={0.38} loadKw={bay.kw} />
              </>
            )}

            {bay.kind === "mac-cluster" && (
              <>
                {/* Top recessed cool-white light bar tucked cleanly under the 1U top switch */}
                <mesh position={[-0.2, 3.08, 0]}>
                  <boxGeometry args={[0.01, 0.005, 0.78]} />
                  <meshStandardMaterial
                    color="#f2f9ff"
                    emissive="#cce8ff"
                    emissiveIntensity={1.65}
                    toneMapped={false}
                  />
                </mesh>
                <RackMacMiniShelf y={2.74} seedOffset={bi * 20 + 0} stacked />
                <RackMacMiniShelf y={2.38} seedOffset={bi * 20 + 8} stacked />
                <RackMacMiniShelf y={2.02} seedOffset={bi * 20 + 16} />
                <RackMacMiniShelf y={1.68} seedOffset={bi * 20 + 24} stacked />
                <RackMacMiniShelf y={1.32} seedOffset={bi * 20 + 32} underLit={false} />
                <RackNvme2U y={0.96} />
                <RackNvme2U y={0.73} />
                <RackUps4U y={0.38} loadKw={bay.kw} />
              </>
            )}
          </group>
        );
      })}

      {/* Breathing top crown status accent beacons across all 7 bays */}
      <group ref={pulseLedsRef}>
        {bays.map((bay, idx) => (
          <mesh key={idx} position={[-0.244, 3.43, bay.z]}>
            <boxGeometry args={[0.008, 0.012, 0.72]} />
            <meshStandardMaterial
              color={bay.accent}
              emissive={bay.accent}
              emissiveIntensity={1.2}
              toneMapped={false}
            />
          </mesh>
        ))}
      </group>

      {/* ==================== OVERHEAD DATA CENTER CABLE LADDER TRAY (y = 3.58) ==================== */}
      <group position={[-0.08, 3.58, -4.7]}>
        {/* Longitudinal black-steel ladder side rails */}
        {[-0.18, 0.18].map((rx) => (
          <mesh key={rx} position={[rx, 0, 0]}>
            <boxGeometry args={[0.025, 0.055, 7.6]} />
            <meshStandardMaterial color="#1c222c" metalness={0.72} roughness={0.35} />
          </mesh>
        ))}
        {/* Transverse ladder rungs */}
        {Array.from({ length: 19 }).map((_, idx) => (
          <mesh key={idx} position={[0, -0.015, -3.6 + idx * 0.4]}>
            <boxGeometry args={[0.36, 0.014, 0.022]} />
            <meshStandardMaterial color="#252d3a" metalness={0.68} roughness={0.38} />
          </mesh>
        ))}
        {/* Bundled fiber-optic & power trunks riding inside the overhead tray */}
        <mesh position={[-0.07, 0.012, 0]}>
          <boxGeometry args={[0.045, 0.032, 7.4]} />
          <meshStandardMaterial color="#1a222b" roughness={0.6} />
        </mesh>
        <mesh position={[0.01, 0.012, 0]}>
          <boxGeometry args={[0.032, 0.024, 7.4]} />
          <meshStandardMaterial color="#2eb8a8" roughness={0.45} metalness={0.2} />
        </mesh>
        <mesh position={[0.075, 0.012, 0]}>
          <boxGeometry args={[0.028, 0.022, 7.4]} />
          <meshStandardMaterial color="#67a300" roughness={0.45} metalness={0.2} />
        </mesh>
        {/* Vertical suspension rods to Ops Bay ceiling (y = 4.42) */}
        {[-3.2, -1.0, 1.2, 3.2].map((rz) => (
          <React.Fragment key={rz}>
            <mesh position={[-0.17, 0.42, rz]}>
              <cylinderGeometry args={[0.008, 0.008, 0.84, 8]} />
              <meshStandardMaterial color="#3c4552" metalness={0.8} roughness={0.3} />
            </mesh>
            <mesh position={[0.17, 0.42, rz]}>
              <cylinderGeometry args={[0.008, 0.008, 0.84, 8]} />
              <meshStandardMaterial color="#3c4552" metalness={0.8} roughness={0.3} />
            </mesh>
          </React.Fragment>
        ))}
      </group>

      {/* ==================== COLD-AISLE PERFORATED FLOOR VENTILATION GRATES ==================== */}
      {bays.map((bay, idx) => (
        <group key={`grate-${idx}`} position={[-0.95, 0.004, bay.z]}>
          {/* Dark brushed-steel vent frame */}
          <mesh receiveShadow>
            <boxGeometry args={[0.62, 0.005, 0.84]} />
            <meshStandardMaterial color="#1c232d" metalness={0.72} roughness={0.42} />
          </mesh>
          {/* Perforated airflow vent slots */}
          {[-0.24, -0.12, 0, 0.12, 0.24].map((vz, vi) => (
            <mesh key={vi} position={[0, 0.003, vz]}>
              <boxGeometry args={[0.48, 0.002, 0.042]} />
              <meshStandardMaterial color="#0b0f14" roughness={0.85} />
            </mesh>
          ))}
        </group>
      ))}
    </group>
  );
};

// ==================== NORTH WALL COMPUTE HARDWARE LAB & TELEMETRY WALL ====================

/**
 * Architectural North Wall installation for the Ops Bay (z = -8.88, x = 4.4..13.4):
 * - Fluted dark acoustic wall slats (1 InstancedMesh draw call)
 * - Open industrial GPU & Mac Mini hardware showcase shelf + live open-air GPU test bench
 * - Wall-mounted Mission Control Cluster Telemetry display (NVIDIA GPU Pool + Mac Mini Cluster)
 * - Overhead cable ladder tying cleanly into the East Rack Wall at the NE corner
 */
export const OpsNorthWallLab: React.FC<{ stage?: StageResponse }> = ({ stage }) => {
  const labRootRef = useRef<THREE.Group>(null);
  const rotorsRef = useRef<THREE.Object3D[]>([]);
  const slatsRef = useRef<THREE.InstancedMesh>(null);
  const telemetryCanvasRef = useRef<HTMLCanvasElement | null>(null);
  const telemetryTexRef = useRef<THREE.CanvasTexture | null>(null);
  const stageRef = useRef<StageResponse | undefined>(stage);
  const lastDrawRef = useRef(0);
  const tickRef = useRef(0);

  stageRef.current = stage;

  const smiTex = useMemo(() => getNvidiaSmiTexture(), []);

  useEffect(() => {
    const list: THREE.Object3D[] = [];
    labRootRef.current?.traverse((obj) => {
      if (obj.name === "gpu-fan-rotor") list.push(obj);
    });
    rotorsRef.current = list;
  }, []);

  // Create live-updating Mission Control Telemetry Wall CanvasTexture once
  const telemetryTex = useMemo(() => {
    const c = document.createElement("canvas");
    c.width = 1408;
    c.height = 640;
    const ctx = c.getContext("2d")!;
    drawTelemetryWallCanvas(ctx, c.width, c.height, 0, stageRef.current);
    const tex = new THREE.CanvasTexture(c);
    tex.colorSpace = THREE.SRGBColorSpace;
    tex.anisotropy = 8;
    tex.needsUpdate = true;
    telemetryCanvasRef.current = c;
    telemetryTexRef.current = tex;
    return tex;
  }, []);

  useEffect(() => {
    if (!telemetryCanvasRef.current || !telemetryTexRef.current) return;
    const ctx = telemetryCanvasRef.current.getContext("2d");
    if (!ctx) return;
    drawTelemetryWallCanvas(
      ctx,
      telemetryCanvasRef.current.width,
      telemetryCanvasRef.current.height,
      tickRef.current,
      stage
    );
    telemetryTexRef.current.needsUpdate = true;
  }, [stage]);

  useEffect(() => {
    return () => {
      telemetryTex.dispose();
    };
  }, [telemetryTex]);

  // Populate 64 architectural matte-charcoal acoustic slats along the North Wall in 1 draw call
  const slatCount = 64;
  useLayoutEffect(() => {
    const inst = slatsRef.current;
    if (!inst) return;
    const dummy = new THREE.Object3D();
    for (let i = 0; i < slatCount; i++) {
      const x = 4.52 + i * 0.14;
      dummy.position.set(x, 2.2, -8.86);
      dummy.scale.set(1, 1, 1);
      dummy.updateMatrix();
      inst.setMatrixAt(i, dummy.matrix);
    }
    inst.instanceMatrix.needsUpdate = true;
  }, []);

  useFrame(({ clock }, delta) => {
    const dt = Math.min(delta, 0.05);
    const rotors = rotorsRef.current;
    for (let i = 0; i < rotors.length; i++) {
      rotors[i].rotation.z -= dt * 7.8;
    }

    // Gently refresh telemetry wall every 2.4s so cluster bars & node tiles stay subtly alive
    const now = clock.elapsedTime;
    if (now - lastDrawRef.current >= 2.4 && telemetryCanvasRef.current && telemetryTexRef.current) {
      lastDrawRef.current = now;
      tickRef.current += 1;
      const ctx = telemetryCanvasRef.current.getContext("2d");
      if (ctx) {
        drawTelemetryWallCanvas(
          ctx,
          telemetryCanvasRef.current.width,
          telemetryCanvasRef.current.height,
          tickRef.current,
          stageRef.current
        );
        telemetryTexRef.current.needsUpdate = true;
      }
    }
  });

  return (
    <group ref={labRootRef} name="ops-north-wall-lab">
      {/* Subtle architectural dark acoustic wood/slate vertical slats spanning North Wall */}
      <instancedMesh ref={slatsRef} args={[undefined, undefined, slatCount]} receiveShadow>
        <boxGeometry args={[0.048, 4.28, 0.036]} />
        <meshStandardMaterial color="#1f2631" roughness={0.74} metalness={0.22} />
      </instancedMesh>

      {/* ==================== OPEN INDUSTRIAL GPU & MAC MINI SHOWCASE SHELF (x = 6.7, z = -8.62) ==================== */}
      {/* Front edge sits at z = -8.39 — cleanly outside STUDIO_BOUNDS.minZ (-8.35) */}
      <group position={[6.7, 0, -8.62]}>
        {/* Structural open-span industrial lab frame (3.5m wide × 2.86m tall × 0.46m deep, unobstructed front!) */}
        {[-1.72, 1.72].map((ux) => (
          <React.Fragment key={ux}>
            <mesh position={[ux, 1.43, -0.21]} castShadow>
              <boxGeometry args={[0.046, 2.86, 0.046]} />
              <meshStandardMaterial color="#181d25" metalness={0.7} roughness={0.34} />
            </mesh>
            <mesh position={[ux, 1.43, 0.21]} castShadow>
              <boxGeometry args={[0.046, 2.86, 0.046]} />
              <meshStandardMaterial color="#181d25" metalness={0.7} roughness={0.34} />
            </mesh>
            {/* Slim brushed aluminum vertical inlay on front corner posts */}
            <mesh position={[ux, 1.43, 0.234]}>
              <boxGeometry args={[0.012, 2.74, 0.004]} />
              <meshStandardMaterial color="#6b7686" metalness={0.85} roughness={0.26} />
            </mesh>
          </React.Fragment>
        ))}
        {/* Rear structural intermediate stanchions so front showcase stays 100% open */}
        {[-0.58, 0.58].map((rx) => (
          <mesh key={`rear-${rx}`} position={[rx, 1.43, -0.21]}>
            <boxGeometry args={[0.036, 2.86, 0.036]} />
            <meshStandardMaterial color="#181d25" metalness={0.68} roughness={0.36} />
          </mesh>
        ))}

        {/* Perforated backpeg / dark brushed steel back panel */}
        <mesh position={[0, 1.43, -0.22]} receiveShadow>
          <boxGeometry args={[3.46, 2.82, 0.018]} />
          <meshStandardMaterial color="#11161e" metalness={0.55} roughness={0.5} />
        </mesh>

        {/* Heavy floor-level power & storage cabinet base (y = 0..0.78) */}
        <RoundedBox args={[3.42, 0.74, 0.44]} radius={0.01} position={[0, 0.39, 0]} castShadow receiveShadow>
          <meshStandardMaterial color="#151a22" metalness={0.56} roughness={0.44} />
        </RoundedBox>
        {/* Cabinet drawer seams & brushed handles */}
        {[-1.12, 0, 1.12].map((dx) => (
          <group key={dx} position={[dx, 0.4, 0.224]}>
            <mesh position={[0, 0.16, 0]}>
              <boxGeometry args={[1.02, 0.28, 0.008]} />
              <meshStandardMaterial color="#1b222c" metalness={0.52} roughness={0.42} />
            </mesh>
            <mesh position={[0, -0.16, 0]}>
              <boxGeometry args={[1.02, 0.28, 0.008]} />
              <meshStandardMaterial color="#1b222c" metalness={0.52} roughness={0.42} />
            </mesh>
            <mesh position={[0, 0.22, 0.012]}>
              <boxGeometry args={[0.24, 0.014, 0.014]} />
              <meshStandardMaterial color="#8792a0" metalness={0.86} roughness={0.24} />
            </mesh>
            <mesh position={[0, -0.1, 0.012]}>
              <boxGeometry args={[0.24, 0.014, 0.014]} />
              <meshStandardMaterial color="#8792a0" metalness={0.86} roughness={0.24} />
            </mesh>
          </group>
        ))}

        {/* 4 Heavy Steel & Anodized Aluminum Shelving Decks + Integrated LED Task Strips */}
        {[0.78, 1.44, 2.02, 2.58, 2.86].map((sy, si) => (
          <group key={si} position={[0, sy, 0]}>
            <RoundedBox args={[3.48, 0.036, 0.46]} radius={0.006} castShadow receiveShadow>
              <meshStandardMaterial color="#1b212b" metalness={0.68} roughness={0.34} />
            </RoundedBox>
            <mesh position={[0, 0, 0.232]}>
              <boxGeometry args={[3.46, 0.012, 0.006]} />
              <meshStandardMaterial color="#7d8796" metalness={0.86} roughness={0.24} />
            </mesh>
            {/* Under-shelf recessed LED glow bar illuminating the GPUs & Mac Minis below */}
            {si > 0 && (
              <mesh position={[0, -0.02, 0.16]}>
                <boxGeometry args={[3.26, 0.007, 0.012]} />
                <meshStandardMaterial
                  color={si === 2 ? "#e2f4ff" : si === 3 ? "#b8ff5c" : "#eef6ff"}
                  emissive={si === 2 ? "#9fd8ff" : si === 3 ? "#76b900" : "#cce4ff"}
                  emissiveIntensity={1.65}
                  toneMapped={false}
                />
              </mesh>
            )}
          </group>
        ))}

        {/* === TIER 1 (y = 0.80): OPEN-AIR 5× NVIDIA GPU TEST BENCH + `nvidia-smi` MONITOR + MAC MINI TOWER === */}
        <group>
          {/* Open-air brushed-aluminum 5-GPU test bench frame on left (x = -1.08) */}
          <group position={[-1.08, 0.80, 0.02]}>
            <RoundedBox args={[1.04, 0.028, 0.36]} radius={0.005} position={[0, 0.014, 0]} castShadow receiveShadow>
              <meshStandardMaterial color="#252d38" metalness={0.78} roughness={0.28} />
            </RoundedBox>
            {/* Test bench top power crossbar */}
            <mesh position={[0, 0.23, -0.14]}>
              <boxGeometry args={[1.0, 0.02, 0.024]} />
              <meshStandardMaterial color="#2f3845" metalness={0.75} roughness={0.3} />
            </mesh>
            {/* 5 upright flagship NVIDIA RTX 5090 / H200 GPUs slotted front-to-back, angled gently toward the Ops Bay camera */}
            {[-0.40, -0.20, 0.0, 0.20, 0.40].map((gx, gi) => (
              <NvidiaGpuCard
                key={gi}
                position={[gx, 0.03, 0.0]}
                rotation={[0, -Math.PI / 2 + 0.26, 0]}
                scale={1.0}
                label={gi < 3 ? "RTX 5090" : "NVIDIA H200"}
                accent={gi >= 3 ? "gold" : "titanium"}
              />
            ))}
          </group>

          {/* Compact tilted diagnostic `nvidia-smi` bench display in center (x = -0.05) */}
          <group position={[-0.08, 0.80, 0.0]} rotation={[-0.14, 0.06, 0]}>
            <mesh position={[0, 0.01, -0.02]}>
              <boxGeometry args={[0.24, 0.016, 0.16]} />
              <meshStandardMaterial color="#252c36" metalness={0.78} roughness={0.28} />
            </mesh>
            <mesh position={[0, 0.14, -0.04]}>
              <boxGeometry args={[0.04, 0.24, 0.018]} />
              <meshStandardMaterial color="#2b3340" metalness={0.8} roughness={0.26} />
            </mesh>
            <RoundedBox args={[0.56, 0.36, 0.024]} radius={0.008} position={[0, 0.26, 0]} castShadow>
              <meshStandardMaterial color="#181d25" metalness={0.7} roughness={0.3} />
            </RoundedBox>
            <mesh position={[0, 0.26, 0.013]}>
              <planeGeometry args={[0.52, 0.32]} />
              <meshBasicMaterial map={smiTex} toneMapped={false} />
            </mesh>
          </group>

          {/* Right Bench: Gleaming 2×3 Stacked Apple Mac Mini Desktop Cluster Tower (6 Mac Minis!) */}
          <group position={[0.98, 0.80, 0.02]}>
            {[-0.22, 0.0, 0.22].map((mx, col) => (
              <React.Fragment key={col}>
                <MacMiniUnit position={[mx, 0, 0]} scale={1.08} ledPhase={col} />
                <MacMiniUnit position={[mx, 0.064, 0]} scale={1.08} ledPhase={col + 3} />
                {col === 1 && <MacMiniUnit position={[mx, 0.128, 0]} scale={1.08} ledPhase={7} />}
              </React.Fragment>
            ))}
            {/* Looped aqua Thunderbolt 5 fabric cables */}
            <CableArc from={[-0.22, 0.09, -0.08]} to={[0.0, 0.15, -0.08]} sag={0.01} outZ={-0.06} color="#34d4c2" />
            <CableArc from={[0.0, 0.09, -0.08]} to={[0.22, 0.09, -0.08]} sag={0.01} outZ={-0.06} color="#34d4c2" />
          </group>
        </group>

        {/* === TIER 2 (y = 1.46): GLEAMING 10-NODE APPLE SILICON MAC MINI CLUSTER ARRAY === */}
        <group position={[0, 1.46, 0.03]}>
          {/* Left bank: 5 Mac Minis */}
          {[-1.44, -1.19, -0.94, -0.69, -0.44].map((mx, i) => (
            <group key={`ml-${i}`} position={[mx, 0, 0]}>
              <MacMiniUnit scale={1.1} ledPhase={i} />
              {i % 2 === 0 && <MacMiniUnit position={[0, 0.065, 0]} scale={1.1} ledPhase={i + 5} />}
            </group>
          ))}

          {/* Center compact dark 10GbE / Thunderbolt aggregation hub */}
          <group position={[0, 0.055, -0.02]}>
            <RoundedBox args={[0.38, 0.095, 0.24]} radius={0.006} castShadow>
              <meshStandardMaterial color="#181e27" metalness={0.68} roughness={0.34} />
            </RoundedBox>
            {[-0.13, -0.08, -0.03, 0.02, 0.07, 0.12].map((lx, li) => (
              <mesh key={li} position={[lx, 0.01, 0.122]}>
                <boxGeometry args={[0.024, 0.014, 0.004]} />
                <meshStandardMaterial
                  color={li % 2 === 0 ? "#5ef0a8" : "#38d4c4"}
                  emissive={li % 2 === 0 ? "#5ef0a8" : "#38d4c4"}
                  emissiveIntensity={1.6}
                  toneMapped={false}
                />
              </mesh>
            ))}
          </group>

          {/* Right bank: 5 Mac Minis */}
          {[0.44, 0.69, 0.94, 1.19, 1.44].map((mx, i) => (
            <group key={`mr-${i}`} position={[mx, 0, 0]}>
              <MacMiniUnit scale={1.1} ledPhase={i + 2} />
              {i % 2 === 1 && <MacMiniUnit position={[0, 0.065, 0]} scale={1.1} ledPhase={i + 7} />}
            </group>
          ))}
        </group>

        {/* === TIER 3 (y = 2.04): HERO DISPLAY ROW OF 7 FLAGSHIP NVIDIA GPUs === */}
        <group position={[0, 2.04, 0.03]}>
          {[-1.38, -0.92, -0.46, 0.0, 0.46, 0.92, 1.38].map((gx, gi) => (
            <group key={gi} position={[gx, 0, 0]}>
              {/* Sleek matte steel display cradle stand */}
              <mesh position={[0, 0.01, 0]}>
                <boxGeometry args={[0.34, 0.02, 0.16]} />
                <meshStandardMaterial color="#1c222b" metalness={0.7} roughness={0.35} />
              </mesh>
              <NvidiaGpuCard
                position={[0, 0.022, 0]}
                rotation={[0, gi % 2 === 0 ? 0.16 : -0.16, 0]}
                scale={1.12}
                label={gi % 3 === 0 ? "GEFORCE RTX" : gi % 3 === 1 ? "RTX 5090" : "NVIDIA H200"}
                accent={gi === 3 || gi === 6 ? "gold" : "titanium"}
              />
            </group>
          ))}
        </group>

        {/* === TIER 4 (y = 2.60): SPARE HARDWARE BOXES, FIBER REELS & MODULAR PSUs === */}
        <group position={[0, 2.60, 0]}>
          {/* NVIDIA Founder-style matte-black & green hardware boxes on left */}
          {[-1.35, -0.92, -0.5].map((bx, bi) => (
            <group key={bi} position={[bx, 0.105, 0]}>
              <RoundedBox args={[0.34, 0.21, 0.28]} radius={0.008} castShadow>
                <meshStandardMaterial color="#181d24" roughness={0.62} metalness={0.22} />
              </RoundedBox>
              <mesh position={[0, 0.03, 0.142]}>
                <boxGeometry args={[0.28, 0.026, 0.004]} />
                <meshStandardMaterial
                  color="#76b900"
                  emissive="#76b900"
                  emissiveIntensity={0.65}
                />
              </mesh>
            </group>
          ))}

          {/* Coiled fiber-optic patch spools in center */}
          {[
            { x: 0.18, col: "#34d4c2" },
            { x: 0.44, col: "#76b900" },
            { x: 0.70, col: "#e0b453" },
          ].map((s, si) => (
            <mesh key={si} position={[s.x, 0.11, 0.02]} rotation={[0.12, 0.15, 0]} castShadow>
              <torusGeometry args={[0.095, 0.024, 10, 22]} />
              <meshStandardMaterial color={s.col} roughness={0.48} metalness={0.18} />
            </mesh>
          ))}

          {/* Brushed aluminum modular server PSU units on right */}
          {[1.15, 1.46].map((px, pi) => (
            <RoundedBox key={pi} args={[0.24, 0.16, 0.3]} radius={0.008} position={[px, 0.08, 0]} castShadow>
              <meshStandardMaterial color="#6e7784" metalness={0.82} roughness={0.28} />
            </RoundedBox>
          ))}
        </group>
      </group>

      {/* ==================== WALL-MOUNTED MISSION CONTROL TELEMETRY DISPLAY (x = 10.75, y = 2.42) ==================== */}
      <group position={[10.75, 2.42, -8.8]}>
        {/* Recessed anodized wall mount bracket */}
        <mesh position={[0, 0, -0.03]}>
          <boxGeometry args={[3.4, 1.48, 0.04]} />
          <meshStandardMaterial color="#11151b" metalness={0.65} roughness={0.38} />
        </mesh>
        {/* Slim dark titanium outer bezel */}
        <RoundedBox args={[3.56, 1.58, 0.048]} radius={0.016} smoothness={3} castShadow>
          <meshStandardMaterial color="#1a2029" metalness={0.76} roughness={0.28} />
        </RoundedBox>
        {/* Crisp live-updating telemetry display face (+Z) */}
        <mesh position={[0, 0, 0.026]}>
          <planeGeometry args={[3.44, 1.46]} />
          <meshBasicMaterial map={telemetryTex} toneMapped={false} />
        </mesh>
        {/* Subtle bottom NVIDIA green & cyan ambient light-bar under the wall board */}
        <mesh position={[-0.85, -0.805, 0.01]}>
          <boxGeometry args={[1.6, 0.01, 0.016]} />
          <meshStandardMaterial
            color="#8ef000"
            emissive="#76b900"
            emissiveIntensity={1.6}
            toneMapped={false}
          />
        </mesh>
        <mesh position={[0.85, -0.805, 0.01]}>
          <boxGeometry args={[1.6, 0.01, 0.016]} />
          <meshStandardMaterial
            color="#5be0c8"
            emissive="#38c8b4"
            emissiveIntensity={1.4}
            toneMapped={false}
          />
        </mesh>
      </group>

      {/* ==================== ILLUMINATED COMPUTE CREDENZA BENCH UNDER TELEMETRY WALL (x = 10.75, z = -8.62) ==================== */}
      {/* Directly visible in the default Ops Bay view: showcases open NVIDIA RTX GPUs + gleaming Mac Mini stacks! */}
      <group position={[10.75, 0, -8.62]}>
        {/* Matte-obsidian heavy steel low credenza frame (3.5m × 0.84m × 0.44m, front edge z = -8.40) */}
        <RoundedBox args={[3.46, 0.8, 0.44]} radius={0.01} position={[0, 0.41, 0]} castShadow receiveShadow>
          <meshStandardMaterial color="#141921" metalness={0.6} roughness={0.42} />
        </RoundedBox>
        {/* Brushed slate-titanium workbench top slab */}
        <RoundedBox args={[3.52, 0.038, 0.46]} radius={0.006} position={[0, 0.825, 0]} castShadow receiveShadow>
          <meshStandardMaterial color="#1f2631" metalness={0.7} roughness={0.32} />
        </RoundedBox>
        {/* Brushed silver front lip + recessed emerald/NVIDIA-green under-lip strip */}
        <mesh position={[0, 0.825, 0.233]}>
          <boxGeometry args={[3.48, 0.01, 0.005]} />
          <meshStandardMaterial color="#7d8898" metalness={0.86} roughness={0.24} />
        </mesh>
        {/* Upper recessed shelf floating neatly under the Telemetry Wall (y = 1.24) */}
        <RoundedBox args={[3.44, 0.028, 0.36]} radius={0.005} position={[0, 1.24, -0.04]} castShadow receiveShadow>
          <meshStandardMaterial color="#1c232d" metalness={0.68} roughness={0.34} />
        </RoundedBox>
        <mesh position={[0, 1.224, 0.12]}>
          <boxGeometry args={[3.26, 0.006, 0.01]} />
          <meshStandardMaterial
            color="#e2f6ff"
            emissive="#b5e3ff"
            emissiveIntensity={1.55}
            toneMapped={false}
          />
        </mesh>

        {/* Credenza Deck (y = 0.845): Left 4× Open NVIDIA RTX 5090 / H200 Showcase Rig facing +Z */}
        <group position={[-0.95, 0.845, 0.02]}>
          <RoundedBox args={[1.48, 0.024, 0.32]} radius={0.005} position={[0, 0.012, 0]} castShadow>
            <meshStandardMaterial color="#232b36" metalness={0.76} roughness={0.28} />
          </RoundedBox>
          {[-0.54, -0.18, 0.18, 0.54].map((gx, gi) => (
            <NvidiaGpuCard
              key={gi}
              position={[gx, 0.026, 0.0]}
              rotation={[0, gi % 2 === 0 ? 0.14 : -0.14, 0]}
              scale={1.06}
              label={gi < 2 ? "RTX 5090" : "NVIDIA H200"}
              accent={gi >= 2 ? "gold" : "titanium"}
            />
          ))}
        </group>

        {/* Credenza Deck (y = 0.845): Right Gleaming 2×4 Stacked Apple Mac Mini Farm (8 Mac Minis!) */}
        <group position={[0.88, 0.845, 0.02]}>
          {[-0.54, -0.28, -0.02, 0.24, 0.50].map((mx, mi) => (
            <React.Fragment key={mi}>
              <MacMiniUnit position={[mx, 0, 0]} scale={1.06} ledPhase={mi + 1} />
              {mi < 4 && <MacMiniUnit position={[mx, 0.062, 0]} scale={1.06} ledPhase={mi + 6} />}
            </React.Fragment>
          ))}
        </group>

        {/* Upper Floating Shelf (y = 1.255): Mini-Cluster of 6 Silver Mac Minis + 3 Angled Flagship GPUs */}
        <group position={[0, 1.255, -0.02]}>
          {[-1.36, -0.92, -0.48].map((gx, gi) => (
            <NvidiaGpuCard
              key={`up-g-${gi}`}
              position={[gx, 0.01, 0.01]}
              rotation={[0, 0.18, 0]}
              scale={1.04}
              label="GEFORCE RTX"
              accent={gi === 1 ? "gold" : "titanium"}
            />
          ))}
          {[0.12, 0.36, 0.60, 0.84, 1.08, 1.32].map((mx, mi) => (
            <MacMiniUnit key={`up-m-${mi}`} position={[mx, 0, 0.01]} scale={1.04} ledPhase={mi + 3} />
          ))}
        </group>
      </group>

      {/* ==================== OVERHEAD NORTH-WALL CABLE LADDER BRIDGING INTO EAST RACK WALL ==================== */}
      <group position={[9.25, 3.58, -8.56]}>
        {[-0.14, 0.14].map((rz) => (
          <mesh key={rz} position={[0, 0, rz]}>
            <boxGeometry args={[8.5, 0.055, 0.025]} />
            <meshStandardMaterial color="#1c222c" metalness={0.72} roughness={0.35} />
          </mesh>
        ))}
        {Array.from({ length: 21 }).map((_, idx) => (
          <mesh key={idx} position={[-4.0 + idx * 0.4, -0.015, 0]}>
            <boxGeometry args={[0.022, 0.014, 0.28]} />
            <meshStandardMaterial color="#252d3a" metalness={0.68} roughness={0.38} />
          </mesh>
        ))}
        {/* Bundled emerald/aqua fiber trunks connecting North Lab into East Rack Wall */}
        <mesh position={[0, 0.012, -0.04]}>
          <boxGeometry args={[8.4, 0.026, 0.036]} />
          <meshStandardMaterial color="#2eb8a8" roughness={0.45} metalness={0.2} />
        </mesh>
        <mesh position={[0, 0.012, 0.04]}>
          <boxGeometry args={[8.4, 0.024, 0.032]} />
          <meshStandardMaterial color="#67a300" roughness={0.45} metalness={0.2} />
        </mesh>
      </group>
    </group>
  );
};
