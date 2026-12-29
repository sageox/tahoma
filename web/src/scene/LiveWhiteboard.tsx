import React, { useEffect, useMemo } from "react";
import * as THREE from "three";
import type { StudioMomentum } from "../data/gamification";
import type { StageResponse } from "../types";
import { RoundedBox, useStudioAssets } from "./AssetKit";

const BOARD_W = 1024;
const BOARD_H = 640;

function drawBoardRoundRect(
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

function drawWhiteboardCanvas(
  ctx: CanvasRenderingContext2D,
  stage: StageResponse,
  momentum: StudioMomentum
) {
  // Architectural frosted gallery whiteboard glass
  ctx.fillStyle = "#f4f1ea";
  ctx.fillRect(0, 0, BOARD_W, BOARD_H);

  // Subtle architectural dot grid
  ctx.fillStyle = "rgba(80, 92, 86, 0.16)";
  for (let y = 36; y < BOARD_H - 20; y += 28) {
    for (let x = 36; x < BOARD_W - 20; x += 28) {
      ctx.fillRect(x, y, 2, 2);
    }
  }

  // Header strip
  ctx.fillStyle = "#1d2723";
  ctx.fillRect(0, 0, BOARD_W, 84);
  ctx.fillStyle = "#99c693";
  ctx.beginPath();
  ctx.arc(44, 42, 10, 0, Math.PI * 2);
  ctx.fill();

  ctx.fillStyle = "#f4f2ec";
  ctx.font = '600 28px "Hedvig Letters Serif", Georgia, serif';
  ctx.fillText("Tahoma Studio · Live Team Board", 68, 52);

  // Momentum badge on top right
  const badgeText = `${momentum.label.toUpperCase()} · ${momentum.score} PTS`;
  ctx.font = '700 16px "Spline Sans Mono", ui-monospace, monospace';
  const bw = ctx.measureText(badgeText).width + 30;
  ctx.fillStyle = "rgba(153, 198, 147, 0.2)";
  drawBoardRoundRect(ctx, BOARD_W - bw - 28, 22, bw, 40, 20);
  ctx.fill();
  ctx.strokeStyle = "#99c693";
  ctx.lineWidth = 2;
  ctx.stroke();
  ctx.fillStyle = "#d8f5d3";
  ctx.fillText(badgeText, BOARD_W - bw - 13, 48);

  // Summary metric cards
  const metrics = [
    { label: "ACTIVE NOW", value: `${momentum.activeCount} / ${stage.coworkers.length}`, col: "#356e4d" },
    { label: "RUNS (24H)", value: String(momentum.totalRuns24h), col: "#2c5f8a" },
    { label: "NEEDS PERSON", value: String(momentum.waitingCount + momentum.stuckCount), col: momentum.waitingCount + momentum.stuckCount > 0 ? "#b87a1c" : "#356e4d" },
    { label: "TROPHIES", value: `${momentum.unlockedCount} / ${momentum.milestones.length}`, col: "#8b6324" },
  ];

  const cardW = (BOARD_W - 72 - 3 * 18) / 4;
  metrics.forEach((m, idx) => {
    const x = 36 + idx * (cardW + 18);
    const y = 108;
    ctx.fillStyle = "#ffffff";
    drawBoardRoundRect(ctx, x, y, cardW, 96, 12);
    ctx.fill();
    ctx.strokeStyle = "rgba(42, 54, 48, 0.14)";
    ctx.lineWidth = 1.5;
    ctx.stroke();

    ctx.fillStyle = "#6c7670";
    ctx.font = '700 13px "Spline Sans Mono", ui-monospace, monospace';
    ctx.fillText(m.label, x + 18, y + 30);

    ctx.fillStyle = m.col;
    ctx.font = '700 32px Inter, system-ui, sans-serif';
    ctx.fillText(m.value, x + 18, y + 74);
  });

  // Left column: Active Work & Needs Attention
  const leftX = 36;
  const colY = 232;
  const leftW = 570;

  ctx.fillStyle = "#222b26";
  ctx.font = '700 16px "Spline Sans Mono", ui-monospace, monospace';
  ctx.fillText("LIVE STUDIO WORKSTREAMS", leftX, colY);

  const sorted = [...stage.coworkers].sort((a, b) => {
    const rank = (c: typeof a) =>
      c.status_card?.light === "stuck"
        ? 0
        : c.status_card?.light === "waiting"
          ? 1
          : c.state === "running"
            ? 2
            : 3;
    return rank(a) - rank(b) || b.runs_24h - a.runs_24h;
  });

  sorted.slice(0, 5).forEach((cw, i) => {
    const ry = colY + 22 + i * 70;
    ctx.fillStyle = "#ffffff";
    drawBoardRoundRect(ctx, leftX, ry, leftW, 58, 10);
    ctx.fill();
    ctx.strokeStyle =
      cw.status_card?.light === "stuck"
        ? "rgba(196, 84, 66, 0.55)"
        : cw.status_card?.light === "waiting"
          ? "rgba(202, 146, 36, 0.55)"
          : "rgba(42, 54, 48, 0.12)";
    ctx.lineWidth = 1.6;
    ctx.stroke();

    const dot =
      cw.status_card?.light === "stuck"
        ? "#cc5c4a"
        : cw.status_card?.light === "waiting"
          ? "#cc9424"
          : cw.state === "running"
            ? "#448a5c"
            : "#828c85";
    ctx.fillStyle = dot;
    ctx.beginPath();
    ctx.arc(leftX + 20, ry + 29, 6.5, 0, Math.PI * 2);
    ctx.fill();

    ctx.fillStyle = "#1a221d";
    ctx.font = '700 17px Inter, system-ui, sans-serif';
    ctx.fillText(cw.name, leftX + 38, ry + 25);

    ctx.fillStyle = "#5c6862";
    ctx.font = '500 14px Inter, system-ui, sans-serif';
    const summary = (cw.status_card?.headline || cw.activity || cw.doing || cw.state).slice(0, 48);
    ctx.fillText(summary, leftX + 38, ry + 46);

    ctx.fillStyle = "#6c7670";
    ctx.font = '600 13px "Spline Sans Mono", ui-monospace, monospace';
    const runsTxt = `${cw.runs_24h} runs`;
    ctx.fillText(runsTxt, leftX + leftW - ctx.measureText(runsTxt).width - 16, ry + 34);
  });

  // Right column: Live Handoffs & Studio Milestones
  const rightX = leftX + leftW + 24;
  const rightW = BOARD_W - rightX - 36;

  ctx.fillStyle = "#222b26";
  ctx.font = '700 16px "Spline Sans Mono", ui-monospace, monospace';
  ctx.fillText("LIVE HANDOFFS", rightX, colY);

  const nameById = new Map(stage.coworkers.map((c) => [c.id, c.name]));
  const handoffs = (stage.handoffs || []).slice(0, 3);
  if (handoffs.length === 0) {
    ctx.fillStyle = "#7a857e";
    ctx.font = '500 15px Inter, system-ui, sans-serif';
    ctx.fillText("No active desk handoffs right now.", rightX, colY + 46);
  } else {
    handoffs.forEach((h, i) => {
      const hy = colY + 22 + i * 54;
      ctx.fillStyle = "#eef4ec";
      drawBoardRoundRect(ctx, rightX, hy, rightW, 44, 9);
      ctx.fill();
      ctx.fillStyle = "#254d34";
      ctx.font = '700 14px Inter, system-ui, sans-serif';
      const pair = `${nameById.get(h.from) || h.from} → ${nameById.get(h.to) || h.to}`;
      ctx.fillText(pair.slice(0, 32), rightX + 14, hy + 20);
      ctx.fillStyle = "#53695a";
      ctx.font = '400 13px Inter, system-ui, sans-serif';
      ctx.fillText((h.title || h.state).slice(0, 38), rightX + 14, hy + 37);
    });
  }

  // Milestones checklist
  const msY = colY + 208;
  ctx.fillStyle = "#222b26";
  ctx.font = '700 16px "Spline Sans Mono", ui-monospace, monospace';
  ctx.fillText("STUDIO MILESTONES", rightX, msY);

  momentum.milestones.forEach((m, i) => {
    const my = msY + 22 + i * 24;
    ctx.fillStyle = m.unlocked ? "#2e6b44" : "#8c9690";
    ctx.font = '700 14px Inter, system-ui, sans-serif';
    ctx.fillText(m.unlocked ? "✓" : "○", rightX + 4, my);
    ctx.fillStyle = m.unlocked ? "#1c2620" : "#7c8580";
    ctx.font = m.unlocked ? '600 14px Inter, system-ui, sans-serif' : '400 14px Inter, system-ui, sans-serif';
    ctx.fillText(`${m.title} — ${m.detail}`.slice(0, 38), rightX + 24, my);
  });
}

export interface LiveWhiteboardProps {
  position: [number, number, number];
  rotation?: [number, number, number];
  stage: StageResponse;
  momentum: StudioMomentum;
  onClick?: () => void;
}

/**
 * Architectural rolling glass & walnut studio whiteboard displaying live team workstreams,
 * active handoffs, and studio momentum/milestones right inside the 3D loft.
 */
export const LiveWhiteboard: React.FC<LiveWhiteboardProps> = ({
  position,
  rotation = [0, 0, 0],
  stage,
  momentum,
  onClick,
}) => {
  const { materials } = useStudioAssets();

  const { canvas, texture } = useMemo(() => {
    const c = document.createElement("canvas");
    c.width = BOARD_W;
    c.height = BOARD_H;
    const t = new THREE.CanvasTexture(c);
    t.colorSpace = THREE.SRGBColorSpace;
    t.anisotropy = 8;
    return { canvas: c, texture: t };
  }, []);

  useEffect(() => () => texture.dispose(), [texture]);

  const fingerprint = useMemo(
    () =>
      JSON.stringify([
        momentum.score,
        momentum.unlockedCount,
        momentum.totalRuns24h,
        stage.handoffs.map((h) => `${h.id}:${h.state}`),
        stage.coworkers.slice(0, 8).map((c) => `${c.id}:${c.state}:${c.runs_24h}:${c.status_card?.light}`),
      ]),
    [stage, momentum]
  );

  useEffect(() => {
    const ctx = canvas.getContext("2d");
    if (!ctx) return;
    drawWhiteboardCanvas(ctx, stage, momentum);
    texture.needsUpdate = true;
  }, [fingerprint, canvas, texture, stage, momentum]);

  return (
    <group
      position={position}
      rotation={rotation}
      onClick={(e) => {
        if (!onClick) return;
        e.stopPropagation();
        onClick();
      }}
      onPointerOver={() => {
        if (onClick) document.body.style.cursor = "pointer";
      }}
      onPointerOut={() => {
        document.body.style.cursor = "";
      }}
    >
      {/* Matte-black rolling architectural steel stand uprights & base feet */}
      {[-0.78, 0.78].map((x) => (
        <group key={x} position={[x, 0, 0]}>
          <mesh position={[0, 0.94, 0]} castShadow>
            <boxGeometry args={[0.036, 1.84, 0.036]} />
            <meshStandardMaterial color="#1f2328" metalness={0.62} roughness={0.38} />
          </mesh>
          <mesh position={[0, 0.04, 0]} castShadow>
            <boxGeometry args={[0.044, 0.034, 0.56]} />
            <meshStandardMaterial color="#1b1f24" metalness={0.64} roughness={0.38} />
          </mesh>
          {[-0.24, 0.24].map((cz) => (
            <mesh key={cz} position={[0, 0.018, cz]} rotation={[0, 0, Math.PI / 2]}>
              <cylinderGeometry args={[0.018, 0.018, 0.022, 10]} />
              <meshStandardMaterial color="#14161a" roughness={0.7} />
            </mesh>
          ))}
        </group>
      ))}
      {/* Lower cross brace */}
      <mesh position={[0, 0.34, 0]} castShadow>
        <boxGeometry args={[1.54, 0.028, 0.028]} />
        <meshStandardMaterial color="#1f2328" metalness={0.62} roughness={0.38} />
      </mesh>
      {/* Oiled walnut marker tray ledge */}
      <RoundedBox args={[1.58, 0.038, 0.12]} radius={0.008} position={[0, 0.86, 0.03]} castShadow>
        <meshPhysicalMaterial
          color="#855835"
          map={materials.walnut.map}
          roughness={0.46}
          clearcoat={0.14}
        />
      </RoundedBox>
      {/* Colorful dry-erase markers resting on tray */}
      {[
        { x: -0.32, col: "#448a5c" },
        { x: -0.18, col: "#d68c3a" },
        { x: -0.04, col: "#3d7ab8" },
      ].map((mk, i) => (
        <mesh key={i} position={[mk.x, 0.888, 0.055]} rotation={[0, 0.08, Math.PI / 2]}>
          <cylinderGeometry args={[0.008, 0.008, 0.11, 8]} />
          <meshStandardMaterial color={mk.col} roughness={0.35} />
        </mesh>
      ))}
      {/* Glass board structural backing frame */}
      <RoundedBox args={[1.54, 0.98, 0.03]} radius={0.01} position={[0, 1.38, 0]} castShadow receiveShadow>
        <meshStandardMaterial color="#20252a" metalness={0.55} roughness={0.4} />
      </RoundedBox>
      {/* Front & back live board faces so walking around either side in FPV shows crisp live stats! */}
      <mesh position={[0, 1.38, 0.017]}>
        <planeGeometry args={[1.48, 0.92]} />
        <meshStandardMaterial map={texture} roughness={0.22} metalness={0.05} />
      </mesh>
      <mesh position={[0, 1.38, -0.017]} rotation={[0, Math.PI, 0]}>
        <planeGeometry args={[1.48, 0.92]} />
        <meshStandardMaterial map={texture} roughness={0.22} metalness={0.05} />
      </mesh>
    </group>
  );
};
