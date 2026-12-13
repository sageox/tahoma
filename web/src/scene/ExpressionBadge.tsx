import React, { useEffect, useMemo, useRef } from "react";
import { useFrame } from "@react-three/fiber";
import * as THREE from "three";
import type { ExpressionMood } from "../types";

export interface ExpressionBadgeProps {
  name: string;
  mood: ExpressionMood;
  hovered: boolean;
  selected: boolean;
  phase: number;
  standing?: boolean;
  labelOverride?: string;
  onCall?: boolean;
}

const BADGE_W = 360;
const BADGE_H = 128;

interface MoodTheme {
  accent: string;
  border: string;
  bg: string;
  label: string;
}

const MOOD_THEME: Record<ExpressionMood, MoodTheme> = {
  coding: {
    accent: "#99c693",
    border: "rgba(153, 198, 147, 0.45)",
    bg: "rgba(18, 23, 19, 0.86)",
    label: "Coding",
  },
  thinking: {
    accent: "#a8b4e0",
    border: "rgba(168, 180, 224, 0.48)",
    bg: "rgba(18, 21, 27, 0.86)",
    label: "Thinking",
  },
  waiting: {
    accent: "#f0c95c",
    border: "rgba(240, 201, 92, 0.72)",
    bg: "rgba(38, 30, 14, 0.92)",
    label: "Needs you",
  },
  stuck: {
    accent: "#ea8876",
    border: "rgba(234, 136, 118, 0.78)",
    bg: "rgba(42, 19, 17, 0.92)",
    label: "Stuck",
  },
  peer: {
    accent: "#8fd4ab",
    border: "rgba(143, 212, 171, 0.52)",
    bg: "rgba(17, 25, 22, 0.88)",
    label: "Handoff",
  },
  idle: {
    accent: "#8f978d",
    border: "rgba(220, 218, 208, 0.24)",
    bg: "rgba(20, 22, 20, 0.76)",
    label: "Idle",
  },
  paused: {
    accent: "#7b838a",
    border: "rgba(190, 196, 204, 0.26)",
    bg: "rgba(18, 20, 24, 0.76)",
    label: "Paused",
  },
};

function drawRoundedPill(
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

function drawMoodIcon(
  ctx: CanvasRenderingContext2D,
  mood: ExpressionMood,
  cx: number,
  cy: number,
  step: number,
  accent: string,
  onCall = false
) {
  ctx.save();
  ctx.translate(cx, cy);

  if (onCall) {
    // Pulsing emerald handset + live soundwave arcs while ringing or on call
    ctx.fillStyle = "rgba(105, 240, 171, 0.2)";
    ctx.beginPath();
    ctx.arc(0, 0, 17 + (step % 2) * 2.5, 0, Math.PI * 2);
    ctx.fill();

    ctx.strokeStyle = "#6ef0aa";
    ctx.lineWidth = 3.6;
    ctx.lineCap = "round";
    ctx.beginPath();
    ctx.arc(-2, 2, 10, Math.PI * 0.85, Math.PI * 1.48);
    ctx.stroke();

    // Crisp miniature handset dots
    ctx.fillStyle = "#6ef0aa";
    ctx.beginPath();
    ctx.arc(-9, -4, 3.2, 0, Math.PI * 2);
    ctx.arc(3, 9, 3.2, 0, Math.PI * 2);
    ctx.fill();

    // Animated outgoing audio waves
    ctx.lineWidth = 2.4;
    ctx.globalAlpha = step % 2 === 0 ? 0.95 : 0.45;
    ctx.beginPath();
    ctx.arc(2, -4, 6.5, -Math.PI * 0.42, Math.PI * 0.12);
    ctx.stroke();
    ctx.globalAlpha = step % 2 === 1 ? 0.95 : 0.35;
    ctx.beginPath();
    ctx.arc(2, -4, 11.5, -Math.PI * 0.42, Math.PI * 0.12);
    ctx.stroke();
    ctx.restore();
    return;
  }

  if (mood === "coding") {
    // Crisp sage terminal prompt `>_` with subtle blinking underscore
    ctx.strokeStyle = accent;
    ctx.lineWidth = 4.2;
    ctx.lineCap = "round";
    ctx.lineJoin = "round";
    ctx.beginPath();
    ctx.moveTo(-12, -9);
    ctx.lineTo(-2, 0);
    ctx.lineTo(-12, 9);
    ctx.stroke();

    if (step % 2 === 0) {
      ctx.fillStyle = accent;
      ctx.fillRect(3, 4, 12, 4.5);
    }
  } else if (mood === "thinking") {
    // Pulsing 3-dot thought bubble sequence
    [-11, 0, 11].forEach((dx, idx) => {
      const active = step % 3 === idx;
      const yOff = active ? -4.5 : 1;
      ctx.fillStyle = active ? "#dce3ff" : accent;
      ctx.globalAlpha = active ? 1 : 0.58;
      ctx.beginPath();
      ctx.arc(dx, yOff, active ? 4.8 : 3.7, 0, Math.PI * 2);
      ctx.fill();
    });
  } else if (mood === "waiting") {
    // Warm-gold glowing question / raised-hand attention mark
    ctx.fillStyle = "rgba(240, 201, 92, 0.22)";
    ctx.beginPath();
    ctx.arc(0, 0, 18 + (step % 2) * 2, 0, Math.PI * 2);
    ctx.fill();

    ctx.fillStyle = accent;
    ctx.font = '700 28px Inter, system-ui, sans-serif';
    ctx.textAlign = "center";
    ctx.textBaseline = "middle";
    ctx.fillText("?", 0, 1);
  } else if (mood === "stuck") {
    // Pulsing coral alert exclamation
    ctx.fillStyle = "rgba(234, 136, 118, 0.26)";
    ctx.beginPath();
    ctx.arc(0, 0, 18 + (step % 2) * 2.5, 0, Math.PI * 2);
    ctx.fill();

    ctx.fillStyle = accent;
    ctx.font = '800 30px Inter, system-ui, sans-serif';
    ctx.textAlign = "center";
    ctx.textBaseline = "middle";
    ctx.fillText("!", 0, 1);
  } else if (mood === "peer") {
    // Sage origami paper-plane vector glyph
    ctx.fillStyle = accent;
    ctx.beginPath();
    ctx.moveTo(14, -10);
    ctx.lineTo(-14, 0);
    ctx.lineTo(-3, 4);
    ctx.lineTo(14, -10);
    ctx.closePath();
    ctx.fill();

    ctx.beginPath();
    ctx.moveTo(14, -10);
    ctx.lineTo(-1, 13);
    ctx.lineTo(-3, 4);
    ctx.closePath();
    ctx.globalAlpha = 0.72;
    ctx.fill();
  } else if (mood === "paused") {
    // Soft drifting "z z" standby glyph
    ctx.fillStyle = accent;
    ctx.font = '600 20px Inter, system-ui, sans-serif';
    ctx.textAlign = "center";
    ctx.textBaseline = "middle";
    ctx.fillText("z", -6, 4 - (step % 2) * 2);
    ctx.globalAlpha = 0.72;
    ctx.font = '600 15px Inter, system-ui, sans-serif';
    ctx.fillText("z", 8, -7 + (step % 2) * 2);
  } else {
    // Calm idle dot
    ctx.fillStyle = accent;
    ctx.beginPath();
    ctx.arc(0, 0, 6.5, 0, Math.PI * 2);
    ctx.fill();
  }

  ctx.restore();
}

function drawBadgeCanvas(
  ctx: CanvasRenderingContext2D,
  name: string,
  mood: ExpressionMood,
  showName: boolean,
  step: number,
  labelOverride?: string,
  onCall = false
) {
  ctx.clearRect(0, 0, BADGE_W, BADGE_H);
  const theme = onCall
    ? {
        accent: "#6ef0aa",
        border: "rgba(110, 240, 170, 0.72)",
        bg: "rgba(14, 31, 23, 0.92)",
        label: "On call",
      }
    : MOOD_THEME[mood];
  const label = labelOverride || theme.label;

  if (!showName) {
    // Compact circular glass expression badge when far away
    const cx = BADGE_W / 2;
    const cy = BADGE_H / 2;
    const r = 34;

    ctx.fillStyle = theme.bg;
    ctx.beginPath();
    ctx.arc(cx, cy, r, 0, Math.PI * 2);
    ctx.fill();

    ctx.strokeStyle = theme.border;
    ctx.lineWidth = 3;
    ctx.stroke();

    drawMoodIcon(ctx, mood, cx, cy, step, theme.accent, onCall);
    return;
  }

  // Full sleek glass pill with icon + coworker name + tiny mood cue
  ctx.font = '600 26px Inter, system-ui, sans-serif';
  const cleanName = name.length > 13 ? name.slice(0, 12) + "…" : name;
  const nameW = ctx.measureText(cleanName).width;
  ctx.font = '500 18px Inter, system-ui, sans-serif';
  const subW = ctx.measureText(label).width;
  const textW = Math.max(nameW, subW);

  const pillH = 78;
  const pillW = Math.min(BADGE_W - 18, Math.max(156, 78 + textW + 28));
  const px = (BADGE_W - pillW) / 2;
  const py = (BADGE_H - pillH) / 2 - 4;

  // Soft elevation shadow
  ctx.save();
  ctx.shadowColor = "rgba(8, 10, 8, 0.42)";
  ctx.shadowBlur = 14;
  ctx.shadowOffsetY = 5;
  ctx.fillStyle = theme.bg;
  drawRoundedPill(ctx, px, py, pillW, pillH, pillH / 2);
  ctx.fill();
  ctx.restore();

  // Crisp hairline glass border
  ctx.strokeStyle = theme.border;
  ctx.lineWidth = 2.6;
  drawRoundedPill(ctx, px, py, pillW, pillH, pillH / 2);
  ctx.stroke();

  // Tiny centered pointer stem beneath pill
  ctx.fillStyle = theme.bg;
  ctx.beginPath();
  ctx.moveTo(BADGE_W / 2 - 8, py + pillH - 1);
  ctx.lineTo(BADGE_W / 2 + 8, py + pillH - 1);
  ctx.lineTo(BADGE_W / 2, py + pillH + 10);
  ctx.closePath();
  ctx.fill();

  // Left circular icon medallion
  const iconCx = px + 39;
  const iconCy = py + pillH / 2;
  ctx.fillStyle = "rgba(255, 255, 255, 0.06)";
  ctx.beginPath();
  ctx.arc(iconCx, iconCy, 24, 0, Math.PI * 2);
  ctx.fill();
  drawMoodIcon(ctx, mood, iconCx, iconCy, step, theme.accent, onCall);

  // Coworker name + subtle mood cue
  const textX = px + 74;
  ctx.textAlign = "left";
  ctx.textBaseline = "middle";
  ctx.fillStyle = "#f4f2ec";
  ctx.font = '600 25px Inter, system-ui, sans-serif';
  ctx.fillText(cleanName, textX, py + 28);

  ctx.fillStyle = theme.accent;
  ctx.font = '500 17px Inter, system-ui, sans-serif';
  ctx.fillText(label, textX, py + 54);
}

const _spriteWorldPos = new THREE.Vector3();

export const ExpressionBadge: React.FC<ExpressionBadgeProps> = ({
  name,
  mood,
  hovered,
  selected,
  phase,
  standing = false,
  labelOverride,
  onCall = false,
}) => {
  const spriteRef = useRef<THREE.Sprite>(null);
  const matRef = useRef<THREE.SpriteMaterial>(null);

  const { canvas, texture } = useMemo(() => {
    const c = document.createElement("canvas");
    c.width = BADGE_W;
    c.height = BADGE_H;
    const t = new THREE.CanvasTexture(c);
    t.colorSpace = THREE.SRGBColorSpace;
    t.minFilter = THREE.LinearFilter;
    t.magFilter = THREE.LinearFilter;
    return { canvas: c, texture: t };
  }, []);

  useEffect(() => () => texture.dispose(), [texture]);

  const lastDrawKeyRef = useRef("");
  const lastStepTimeRef = useRef(0);
  const animStepRef = useRef(0);

  // Paint immediately when name/mood/hovered/labelOverride/onCall changes
  useEffect(() => {
    const ctx = canvas.getContext("2d");
    if (!ctx) return;
    const showName = hovered || onCall || mood === "waiting" || mood === "stuck" || Boolean(labelOverride);
    drawBadgeCanvas(ctx, name, mood, showName, animStepRef.current, labelOverride, onCall);
    texture.needsUpdate = true;
    lastDrawKeyRef.current = `${name}|${mood}|${showName}|${animStepRef.current}|${labelOverride || ""}|${onCall ? 1 : 0}`;
  }, [canvas, texture, name, mood, hovered, labelOverride, onCall]);

  useFrame(({ clock, camera }) => {
    const sp = spriteRef.current;
    const mat = matRef.current;
    if (!sp || !mat) return;

    const t = clock.getElapsedTime();
    sp.getWorldPosition(_spriteWorldPos);
    const dist = _spriteWorldPos.distanceTo(camera.position);

    // Gentle buoyant float above the coworker's head (raises cleanly when standing/walking)
    const urgent = mood === "waiting" || mood === "stuck";
    const bobAmp = urgent ? 0.026 : 0.014;
    const bobFreq = urgent ? 2.6 : 1.4;
    const baseY = standing ? 1.88 : 1.56;
    sp.position.y = THREE.MathUtils.lerp(
      sp.position.y,
      baseY + Math.sin(t * bobFreq + phase) * bobAmp,
      0.16
    );

    // Auto-fade cleanly when zoomed super close (< 1.45m) or in focused over-the-shoulder view
    // so it NEVER obstructs the coworker's head or monitors!
    let targetOpacity = 0.94;
    if (selected || dist < 1.45) {
      targetOpacity = 0;
    } else if (dist < 2.15) {
      targetOpacity = ((dist - 1.45) / 0.7) * 0.94;
    } else if (dist > 14 && !urgent && !hovered) {
      targetOpacity = 0.58;
    } else if (dist > 8 && !urgent && !hovered) {
      targetOpacity = 0.76;
    }

    mat.opacity = THREE.MathUtils.lerp(mat.opacity, targetOpacity, 0.16);
    sp.visible = mat.opacity > 0.02;
    if (!sp.visible) return;

    // Show full Name + Mood pill on hover, when urgent, when calling/visiting, or within 6.5m!
    const showName = hovered || urgent || onCall || Boolean(labelOverride) || dist < 6.5;

    // Subtle animated step tick (2 Hz) only for lively moods within 12m
    const animatedMood =
      onCall ||
      mood === "thinking" ||
      mood === "coding" ||
      mood === "waiting" ||
      mood === "stuck" ||
      mood === "paused";
    if (animatedMood && (dist < 12 || urgent || onCall) && t - lastStepTimeRef.current >= 0.55) {
      lastStepTimeRef.current = t;
      animStepRef.current = (animStepRef.current + 1) % 6;
    }

    const drawKey = `${name}|${mood}|${showName}|${animStepRef.current}|${labelOverride || ""}|${onCall ? 1 : 0}`;
    if (drawKey !== lastDrawKeyRef.current) {
      const ctx = canvas.getContext("2d");
      if (ctx) {
        drawBadgeCanvas(ctx, name, mood, showName, animStepRef.current, labelOverride, onCall);
        texture.needsUpdate = true;
        lastDrawKeyRef.current = drawKey;
      }
    }

    // Distance-compensated comfortable world scale
    const baseScale = showName ? 0.62 : 0.5;
    const distScale = THREE.MathUtils.clamp(dist * 0.095, 0.72, 1.45);
    const pulse = urgent ? 1 + Math.sin(t * 3.4 + phase) * 0.04 : 1;
    const w = baseScale * distScale * pulse;
    const h = w * (BADGE_H / BADGE_W);
    sp.scale.set(w, h, 1);
  });

  return (
    <sprite ref={spriteRef} position={[0, 1.56, 0]} renderOrder={12}>
      <spriteMaterial
        ref={matRef}
        map={texture}
        transparent
        opacity={0.9}
        depthWrite={false}
        depthTest={true}
        toneMapped={false}
      />
    </sprite>
  );
};
