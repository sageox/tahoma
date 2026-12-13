import React, { useEffect, useMemo, useRef } from "react";
import { useFrame } from "@react-three/fiber";
import * as THREE from "three";
import { hashId } from "../data/seats";
import type { SeatSlot, StageCoworker } from "../types";
import { MacBookPro } from "./MacBookPro";
import { isCoworkerActivelyTyping } from "./typingSync";
import { AppleStudioDisplay } from "./WorkstationKit";

const SCREEN_W = 1024;
const SCREEN_H = 576;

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

function wrapText(
  ctx: CanvasRenderingContext2D,
  text: string,
  maxWidth: number,
  maxLines: number
): string[] {
  const words = text.split(/\s+/).filter(Boolean);
  const lines: string[] = [];
  let current = "";
  for (const word of words) {
    const test = current ? `${current} ${word}` : word;
    if (ctx.measureText(test).width <= maxWidth) {
      current = test;
    } else {
      if (current) lines.push(current);
      current = word;
      if (lines.length >= maxLines - 1) break;
    }
  }
  if (current && lines.length < maxLines) {
    lines.push(current);
  }
  if (lines.length === maxLines) {
    let last = lines[maxLines - 1];
    while (last.length > 4 && ctx.measureText(last + "…").width > maxWidth) {
      last = last.slice(0, -1);
    }
    if (words.join(" ").length > lines.join(" ").length + 2) {
      lines[maxLines - 1] = last + "…";
    }
  }
  return lines;
}

function stateColor(cw: StageCoworker | null): string {
  if (!cw) return "#6b736c";
  if (cw.state === "paused") return "#707770";
  if (cw.status_card?.light === "stuck") return "#d77e6c";
  if (cw.status_card?.light === "waiting" || cw.activity_kind === "waiting") return "#d9b654";
  if (cw.state === "running") return "#99c693";
  if (cw.state === "queued") return "#99a3d2";
  return "#7b847a";
}

/** Draw the Left Monitor: crisp code/terminal/activity stream. */
function drawWorkScreen(
  ctx: CanvasRenderingContext2D,
  cw: StageCoworker | null,
  cursorOn: boolean,
  isOps: boolean
) {
  ctx.fillStyle = isOps ? "#0b1016" : "#0e1210";
  ctx.fillRect(0, 0, SCREEN_W, SCREEN_H);

  // Top title bar
  ctx.fillStyle = isOps ? "#131b24" : "#161b17";
  ctx.fillRect(0, 0, SCREEN_W, 40);
  ctx.fillStyle = "#2b332d";
  ctx.fillRect(0, 40, SCREEN_W, 1);

  // macOS-style quiet window dots
  ["#d77e6c", "#d9b654", "#99c693"].forEach((c, i) => {
    ctx.fillStyle = c;
    ctx.beginPath();
    ctx.arc(24 + i * 20, 20, 5.5, 0, Math.PI * 2);
    ctx.fill();
  });

  // Tab header
  ctx.fillStyle = "#b7b6a3";
  ctx.font = '500 15px "Spline Sans Mono", ui-monospace, monospace';
  const tabTitle = cw
    ? `${cw.name.toLowerCase()} — ${cw.activity_kind || "workspace"} (${cw.harness || "agent"})`
    : "studio — standing by";
  ctx.fillText(tabTitle, 96, 25);

  if (!cw) {
    ctx.fillStyle = "rgba(153, 198, 147, 0.14)";
    ctx.font = '400 28px "Hedvig Letters Serif", Georgia, serif';
    ctx.fillText("Tahoma Studio", 64, 286);
    ctx.fillStyle = "#6c736b";
    ctx.font = '400 16px Inter, system-ui, sans-serif';
    ctx.fillText("Open workstation · ready for a coworker", 64, 318);
    return;
  }

  // Left file/explorer sidebar
  const sideW = 198;
  ctx.fillStyle = isOps ? "#0f151d" : "#121613";
  ctx.fillRect(0, 41, sideW, SCREEN_H - 41);
  ctx.fillStyle = "#232a24";
  ctx.fillRect(sideW, 41, 1, SCREEN_H - 41);

  ctx.fillStyle = "#7f877b";
  ctx.font = '600 11px Inter, system-ui, sans-serif';
  ctx.fillText("WORKSPACE", 18, 70);

  const navItems = [
    cw.sandbox ? `sandbox/${cw.sandbox}` : "sandbox/default",
    cw.model ? cw.model.slice(0, 19) : "model/active",
    `runs · ${cw.runs_24h} (24h)`,
    `state · ${cw.state}`,
    cw.place ? `zone · ${cw.place}` : "zone · studio",
  ];
  navItems.forEach((item, i) => {
    const y = 96 + i * 32;
    if (i === 0) {
      ctx.fillStyle = "rgba(153, 198, 147, 0.12)";
      roundRect(ctx, 10, y - 18, sideW - 20, 26, 5);
      ctx.fill();
      ctx.fillStyle = "#99c693";
    } else {
      ctx.fillStyle = "#a5a89b";
    }
    ctx.font = '400 13px "Spline Sans Mono", ui-monospace, monospace';
    ctx.fillText(item, 18, y);
  });

  // Main live terminal / code editor pane
  const paneX = sideW + 24;
  const paneW = SCREEN_W - paneX - 28;

  const dotCol = stateColor(cw);
  ctx.fillStyle = isOps ? "#14202b" : "#1a201b";
  roundRect(ctx, paneX, 58, paneW, 56, 10);
  ctx.fill();
  ctx.strokeStyle = "rgba(153, 198, 147, 0.25)";
  ctx.lineWidth = 1;
  ctx.stroke();

  ctx.fillStyle = dotCol;
  ctx.beginPath();
  ctx.arc(paneX + 20, 86, 6, 0, Math.PI * 2);
  ctx.fill();

  ctx.fillStyle = "#e8e7dd";
  ctx.font = '600 17px Inter, system-ui, sans-serif';
  ctx.fillText(cw.doing || cw.state, paneX + 36, 82);

  ctx.fillStyle = "#a9ab9c";
  ctx.font = '400 14px Inter, system-ui, sans-serif';
  const actLine = wrapText(ctx, cw.activity || "Waiting for next task…", paneW - 48, 1)[0] || "";
  ctx.fillText(actLine, paneX + 36, 103);

  const events = cw.recent_events?.length
    ? cw.recent_events.slice(-6)
    : [{ kind: "status" as const, summary: cw.activity || "Standing by", at: cw.last_active }];

  let y = 148;
  let lineNum = 1;
  for (const ev of events) {
    if (y > SCREEN_H - 58) break;
    ctx.fillStyle = "#555d55";
    ctx.font = '400 14px "Spline Sans Mono", ui-monospace, monospace';
    ctx.fillText(String(lineNum).padStart(2, "0"), paneX, y);

    const isErr = ev.kind === "error";
    const isCall = ev.kind === "tool_call";
    const isRes = ev.kind === "tool_result" || ev.kind === "result";
    const tag = isCall
      ? `$ ${ev.tool || "tool"}`
      : isRes
        ? "✓"
        : isErr
          ? "✕"
          : "›";
    ctx.fillStyle = isErr
      ? "#d77e6c"
      : isCall
        ? "#99c693"
        : isRes
          ? "#99a3d2"
          : "#d9b654";
    ctx.font = '600 14px "Spline Sans Mono", ui-monospace, monospace';
    ctx.fillText(tag, paneX + 32, y);

    const textX = paneX + 32 + Math.max(26, ctx.measureText(tag).width + 12);
    const maxW = SCREEN_W - textX - 24;
    ctx.fillStyle = isCall ? "#eef0e6" : isRes ? "#b8c4b7" : "#d8d7cb";
    ctx.font = '400 15px "Spline Sans Mono", ui-monospace, monospace';
    const lines = wrapText(ctx, ev.summary || "", maxW, 2);
    lines.forEach((ln, li) => {
      ctx.fillText(ln, textX, y + li * 22);
    });
    y += Math.max(1, lines.length) * 22 + 16;
    lineNum++;
  }

  // Live blinking prompt line at bottom
  const promptY = SCREEN_H - 28;
  ctx.fillStyle = "#99c693";
  ctx.font = '600 15px "Spline Sans Mono", ui-monospace, monospace';
  const promptStr = `${cw.id}@studio:~$ `;
  ctx.fillText(promptStr, paneX, promptY);
  if (cw.state === "running" && cursorOn) {
    const cx = paneX + ctx.measureText(promptStr).width + 2;
    ctx.fillStyle = "#99c693";
    ctx.fillRect(cx, promptY - 14, 10, 18);
  }
}

/** Draw the Right Monitor: Tahoma dark UI & rich Status Card. */
function drawTahomaScreen(
  ctx: CanvasRenderingContext2D,
  cw: StageCoworker | null,
  isOps: boolean
) {
  ctx.fillStyle = isOps ? "#0c1117" : "#111512";
  ctx.fillRect(0, 0, SCREEN_W, SCREEN_H);

  const bgGrad = ctx.createRadialGradient(
    SCREEN_W * 0.5,
    SCREEN_H * 0.35,
    40,
    SCREEN_W * 0.5,
    SCREEN_H * 0.5,
    560
  );
  bgGrad.addColorStop(0, isOps ? "rgba(100, 210, 180, 0.08)" : "rgba(153, 198, 147, 0.07)");
  bgGrad.addColorStop(1, "rgba(0,0,0,0)");
  ctx.fillStyle = bgGrad;
  ctx.fillRect(0, 0, SCREEN_W, SCREEN_H);

  // Top Tahoma bar
  ctx.fillStyle = "#171c18";
  ctx.fillRect(0, 0, SCREEN_W, 54);
  ctx.fillStyle = "#29302a";
  ctx.fillRect(0, 54, SCREEN_W, 1);

  ctx.fillStyle = "#99c693";
  ctx.beginPath();
  ctx.arc(34, 27, 8, 0, Math.PI * 2);
  ctx.fill();
  ctx.fillStyle = "#e8e7dd";
  ctx.font = '400 22px "Hedvig Letters Serif", Georgia, serif';
  ctx.fillText("Tahoma", 52, 34);

  if (!cw) {
    ctx.fillStyle = "#7d857b";
    ctx.font = '400 18px Inter, system-ui, sans-serif';
    ctx.fillText("No active thread on this screen", 340, 300);
    return;
  }

  const card = cw.status_card;
  if (card?.in_slack && card.slack_where) {
    const label = `Slack · ${card.slack_where}`;
    ctx.font = '500 14px Inter, system-ui, sans-serif';
    const w = ctx.measureText(label).width + 26;
    ctx.fillStyle = "rgba(153, 198, 147, 0.14)";
    roundRect(ctx, SCREEN_W - w - 28, 14, w, 28, 14);
    ctx.fill();
    ctx.fillStyle = "#99c693";
    ctx.fillText(label, SCREEN_W - w - 15, 33);
  }

  const cardX = 56;
  const cardY = 86;
  const cardW = SCREEN_W - 112;
  const cardH = 428;

  ctx.fillStyle = isOps ? "#131b24" : "#181d19";
  roundRect(ctx, cardX, cardY, cardW, cardH, 20);
  ctx.fill();
  ctx.strokeStyle =
    card?.light === "waiting"
      ? "rgba(217, 182, 84, 0.48)"
      : card?.light === "stuck"
        ? "rgba(215, 126, 108, 0.55)"
        : "rgba(153, 198, 147, 0.3)";
  ctx.lineWidth = 2;
  ctx.stroke();

  const col = stateColor(cw);
  const statusLabel =
    cw.state === "paused"
      ? "Paused"
      : card?.light === "waiting"
        ? "Waiting for a person"
        : card?.light === "stuck"
          ? "Needs help"
          : cw.state === "running"
            ? "Moving"
            : cw.state === "queued"
              ? "Queued"
              : "Idle";

  ctx.fillStyle = col;
  ctx.beginPath();
  ctx.arc(cardX + 42, cardY + 46, 9, 0, Math.PI * 2);
  ctx.fill();

  ctx.fillStyle = "#e8e7dd";
  ctx.font = '600 22px Inter, system-ui, sans-serif';
  ctx.fillText(cw.name, cardX + 64, cardY + 53);

  ctx.fillStyle = col;
  ctx.font = '600 16px Inter, system-ui, sans-serif';
  const nameW = ctx.measureText(cw.name).width;
  ctx.fillText(`·  ${statusLabel}`, cardX + 78 + nameW, cardY + 53);

  const headline =
    card?.headline || card?.title || cw.activity || cw.doing || "Standing by";
  ctx.fillStyle = "#f4f2ec";
  ctx.font = '600 38px Inter, system-ui, sans-serif';
  const headLines = wrapText(ctx, headline, cardW - 72, 2);
  headLines.forEach((ln, idx) => {
    ctx.fillText(ln, cardX + 36, cardY + 124 + idx * 48);
  });

  const stops = card?.stops || [];
  const barY = cardY + 236;
  if (stops.length > 0) {
    const doneCount = stops.filter((s) => s.state === "done").length;
    const nowIdx = stops.findIndex((s) => s.state === "now");
    const frac =
      nowIdx >= 0
        ? (nowIdx + 0.55) / stops.length
        : Math.max(0.15, doneCount / stops.length);

    ctx.fillStyle = "#262d27";
    roundRect(ctx, cardX + 36, barY, cardW - 72, 12, 6);
    ctx.fill();
    ctx.fillStyle = col;
    roundRect(ctx, cardX + 36, barY, Math.max(24, (cardW - 72) * frac), 12, 6);
    ctx.fill();

    const colW = (cardW - 72) / stops.length;
    stops.slice(0, 4).forEach((st, i) => {
      const sx = cardX + 36 + i * colW;
      const sy = barY + 42;
      ctx.fillStyle =
        st.state === "done"
          ? "#99c693"
          : st.state === "now"
            ? "#f4f2ec"
            : "#6d746c";
      ctx.font =
        st.state === "now"
          ? '600 15px Inter, system-ui, sans-serif'
          : '400 14px Inter, system-ui, sans-serif';
      const label = wrapText(ctx, `${i + 1}. ${st.title}`, colW - 14, 2);
      label.forEach((l, li) => ctx.fillText(l, sx, sy + li * 20));
    });
  } else {
    ctx.fillStyle = "#a5a79a";
    ctx.font = '400 20px Inter, system-ui, sans-serif';
    const subLines = wrapText(ctx, cw.doing || "Ready for instructions", cardW - 72, 2);
    subLines.forEach((l, i) => ctx.fillText(l, cardX + 36, barY + 12 + i * 28));
  }

  const calloutText = card?.needs
    ? `Needs${card.who ? ` (${card.who})` : ""}: ${card.needs}`
    : card?.next
      ? `Next: ${card.next}`
      : `Conversation #${cw.conversation_id || "—"} · ${cw.runs_24h} runs today`;

  ctx.fillStyle = card?.needs
    ? "rgba(217, 182, 84, 0.14)"
    : "rgba(255, 255, 255, 0.04)";
  roundRect(ctx, cardX + 36, cardY + cardH - 82, cardW - 72, 54, 12);
  ctx.fill();
  ctx.fillStyle = card?.needs ? "#f0cf73" : "#b8b9aa";
  ctx.font = '500 17px Inter, system-ui, sans-serif';
  const callLine = wrapText(ctx, calloutText, cardW - 108, 1)[0] || "";
  ctx.fillText(callLine, cardX + 54, cardY + cardH - 49);
}

/** Combined crisp MacBook Pro Retina display (macOS menu bar + live Tahoma card + terminal). */
function drawLaptopScreen(
  ctx: CanvasRenderingContext2D,
  cw: StageCoworker | null,
  cursorOn: boolean
) {
  ctx.fillStyle = "#101411";
  ctx.fillRect(0, 0, SCREEN_W, SCREEN_H);

  // Sleek macOS top menu bar leaving space around top-center notch
  ctx.fillStyle = "#171c18";
  ctx.fillRect(0, 0, SCREEN_W, 44);
  const col = stateColor(cw);
  ctx.fillStyle = col;
  ctx.beginPath();
  ctx.arc(26, 22, 6.5, 0, Math.PI * 2);
  ctx.fill();
  ctx.fillStyle = "#e8e7dd";
  ctx.font = '600 18px Inter, system-ui, sans-serif';
  ctx.fillText(cw ? `${cw.name} · ${cw.doing || cw.state}` : "Tahoma Studio", 44, 28);

  if (!cw) {
    ctx.fillStyle = "rgba(153, 198, 147, 0.2)";
    ctx.font = '400 30px "Hedvig Letters Serif", Georgia, serif';
    ctx.fillText("Tahoma Studio", 68, 286);
    ctx.fillStyle = "#6c736b";
    ctx.font = '400 17px Inter, system-ui, sans-serif';
    ctx.fillText("Open MacBook workstation · ready for a coworker", 68, 322);
    return;
  }

  // Right menu bar status chip
  ctx.fillStyle = "#989d92";
  ctx.font = '500 14px "Spline Sans Mono", ui-monospace, monospace';
  ctx.fillText(`${cw.harness || "agent"} · ${cw.runs_24h} runs`, SCREEN_W - 210, 27);

  // Top Tahoma status card
  const headline = cw.status_card?.headline || cw.activity || cw.doing;
  ctx.fillStyle = "#1a201b";
  roundRect(ctx, 28, 62, SCREEN_W - 56, 178, 14);
  ctx.fill();
  ctx.strokeStyle =
    cw.status_card?.light === "waiting"
      ? "rgba(217, 182, 84, 0.45)"
      : cw.status_card?.light === "stuck"
        ? "rgba(215, 126, 108, 0.5)"
        : "rgba(153, 198, 147, 0.28)";
  ctx.lineWidth = 2;
  ctx.stroke();

  ctx.fillStyle = "#f4f2ec";
  ctx.font = '600 31px Inter, system-ui, sans-serif';
  const lines = wrapText(ctx, headline, SCREEN_W - 112, 2);
  lines.forEach((ln, i) => ctx.fillText(ln, 54, 116 + i * 40));

  if (cw.status_card?.needs || cw.status_card?.next) {
    ctx.fillStyle = cw.status_card.needs ? "#e6c365" : "#99c693";
    ctx.font = '500 18px Inter, system-ui, sans-serif';
    const note = cw.status_card.needs
      ? `Needs: ${cw.status_card.needs}`
      : `Next: ${cw.status_card.next}`;
    ctx.fillText(wrapText(ctx, note, SCREEN_W - 112, 1)[0] || "", 54, 212);
  }

  // Bottom live terminal stream
  const events = (cw.recent_events || []).slice(-4);
  let y = 286;
  for (const ev of events) {
    ctx.fillStyle = ev.kind === "tool_call" ? "#99c693" : "#99a3d2";
    ctx.font = '600 16px "Spline Sans Mono", ui-monospace, monospace';
    const prefix = ev.kind === "tool_call" ? `$ ${ev.tool || "run"} ` : "› ";
    ctx.fillText(prefix, 34, y);
    const px = 34 + ctx.measureText(prefix).width;
    ctx.fillStyle = "#dcdbd0";
    ctx.font = '400 16px "Spline Sans Mono", ui-monospace, monospace';
    ctx.fillText(wrapText(ctx, ev.summary, SCREEN_W - px - 34, 1)[0] || "", px, y);
    y += 42;
  }

  if (cw.state === "running" && cursorOn) {
    ctx.fillStyle = "#99c693";
    ctx.fillRect(34, SCREEN_H - 42, 12, 20);
  }
}

// Shared static textures for empty workstations (saves ~2.3MB VRAM per empty seat!)
let sharedEmptyWorkTex: THREE.CanvasTexture | null = null;
let sharedEmptyTahomaTex: THREE.CanvasTexture | null = null;
let sharedEmptyLaptopTex: THREE.CanvasTexture | null = null;

function getSharedEmptyTextures() {
  if (!sharedEmptyWorkTex) {
    const c = document.createElement("canvas");
    c.width = 512;
    c.height = 288;
    const ctx = c.getContext("2d")!;
    ctx.scale(0.5, 0.5);
    drawWorkScreen(ctx, null, false, false);
    sharedEmptyWorkTex = new THREE.CanvasTexture(c);
    sharedEmptyWorkTex.colorSpace = THREE.SRGBColorSpace;
  }
  if (!sharedEmptyTahomaTex) {
    const c = document.createElement("canvas");
    c.width = 512;
    c.height = 288;
    const ctx = c.getContext("2d")!;
    ctx.scale(0.5, 0.5);
    drawTahomaScreen(ctx, null, false);
    sharedEmptyTahomaTex = new THREE.CanvasTexture(c);
    sharedEmptyTahomaTex.colorSpace = THREE.SRGBColorSpace;
  }
  if (!sharedEmptyLaptopTex) {
    const c = document.createElement("canvas");
    c.width = 512;
    c.height = 288;
    const ctx = c.getContext("2d")!;
    ctx.scale(0.5, 0.5);
    drawLaptopScreen(ctx, null, false);
    sharedEmptyLaptopTex = new THREE.CanvasTexture(c);
    sharedEmptyLaptopTex.colorSpace = THREE.SRGBColorSpace;
  }
  return {
    emptyWork: sharedEmptyWorkTex,
    emptyTahoma: sharedEmptyTahomaTex,
    emptyLaptop: sharedEmptyLaptopTex,
  };
}

export interface LiveWorkstationMonitorsProps {
  seat: SeatSlot;
  coworker: StageCoworker | null;
  selected?: boolean;
  onCall?: boolean;
  isAway?: boolean;
  onSelectCoworker?: (id: string) => void;
}

const _monWorldPos = new THREE.Vector3();

export const LiveWorkstationMonitors: React.FC<LiveWorkstationMonitorsProps> = ({
  seat,
  coworker,
  selected = false,
  onCall = false,
  isAway = false,
  onSelectCoworker,
}) => {
  const isDual = seat.kind === "dual-desk" || seat.kind === "ops-console";
  const isOps = seat.kind === "ops-console";
  const hasCoworker = coworker !== null;

  const groupRef = useRef<THREE.Group>(null);
  const emptyTex = useMemo(() => getSharedEmptyTextures(), []);

  // Only allocate dedicated live high-DPI CanvasTextures for occupied seats!
  const liveCanvases = useMemo(() => {
    if (!hasCoworker) return null;
    const lc = document.createElement("canvas");
    lc.width = SCREEN_W;
    lc.height = SCREEN_H;
    const lt = new THREE.CanvasTexture(lc);
    lt.anisotropy = 12;
    lt.colorSpace = THREE.SRGBColorSpace;
    lt.minFilter = THREE.LinearMipmapLinearFilter;
    lt.magFilter = THREE.LinearFilter;

    if (!isDual) {
      return { leftCanvas: lc, leftTex: lt, rightCanvas: null, rightTex: null };
    }

    const rc = document.createElement("canvas");
    rc.width = SCREEN_W;
    rc.height = SCREEN_H;
    const rt = new THREE.CanvasTexture(rc);
    rt.anisotropy = 12;
    rt.colorSpace = THREE.SRGBColorSpace;
    rt.minFilter = THREE.LinearMipmapLinearFilter;
    rt.magFilter = THREE.LinearFilter;

    return { leftCanvas: lc, leftTex: lt, rightCanvas: rc, rightTex: rt };
  }, [hasCoworker, isDual]);

  useEffect(() => {
    return () => {
      liveCanvases?.leftTex.dispose();
      liveCanvases?.rightTex?.dispose();
    };
  }, [liveCanvases]);

  const fingerprint = coworker
    ? JSON.stringify([
        coworker.id,
        coworker.name,
        coworker.state,
        coworker.doing,
        coworker.activity,
        coworker.activity_kind,
        coworker.runs_24h,
        coworker.recent_events?.slice(-6).map((e) => `${e.kind}:${e.tool}:${e.summary}`),
        coworker.status_card?.light,
        coworker.status_card?.headline,
        coworker.status_card?.needs,
        coworker.status_card?.next,
        coworker.status_card?.stops?.map((s) => `${s.state}:${s.title}`),
      ])
    : "empty";

  const cursorRef = useRef(true);
  const lastBlinkRef = useRef(0);
  const lastDataDrawRef = useRef(0);
  const dirtyRef = useRef(true);
  const drawnOnceRef = useRef(false);
  const coworkerRef = useRef(coworker);
  coworkerRef.current = coworker;

  const redrawAll = () => {
    if (!liveCanvases || !coworkerRef.current) return;
    const lctx = liveCanvases.leftCanvas.getContext("2d");
    if (!lctx) return;
    if (isDual && liveCanvases.rightCanvas && liveCanvases.rightTex) {
      const rctx = liveCanvases.rightCanvas.getContext("2d");
      drawWorkScreen(lctx, coworkerRef.current, cursorRef.current, isOps);
      liveCanvases.leftTex.needsUpdate = true;
      if (rctx) {
        drawTahomaScreen(rctx, coworkerRef.current, isOps);
        liveCanvases.rightTex.needsUpdate = true;
      }
    } else {
      drawLaptopScreen(lctx, coworkerRef.current, cursorRef.current);
      liveCanvases.leftTex.needsUpdate = true;
    }
    dirtyRef.current = false;
    drawnOnceRef.current = true;
  };

  // Mark dirty when coworker data changes; draw immediately on first paint or if focused
  useEffect(() => {
    dirtyRef.current = true;
    if (!drawnOnceRef.current || selected) {
      redrawAll();
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [fingerprint, isDual, isOps, selected, liveCanvases]);

  // Distance-Tiered LOD in useFrame:
  // - Data redraws beyond 10m throttle to 2.5s intervals (zero 60-canvas spikes!)
  // - Blinking cursor (1.2 Hz) runs ONLY within 8m of camera OR on the focused coworker!
  useFrame(({ clock, camera }) => {
    if (!liveCanvases || !coworkerRef.current) return;
    const g = groupRef.current;
    if (!g) return;
    g.getWorldPosition(_monWorldPos);
    const distSq = _monWorldPos.distanceToSquared(camera.position);
    const now = clock.getElapsedTime();

    if (dirtyRef.current) {
      const within10m = distSq < 100 || selected;
      if (within10m || now - lastDataDrawRef.current >= 2.5) {
        lastDataDrawRef.current = now;
        redrawAll();
      }
    }

    // Blinking terminal cursor strictly gated to <= 8m or selected
    if (coworkerRef.current.state === "running" && (selected || distSq < 64)) {
      if (now - lastBlinkRef.current >= 0.82) {
        lastBlinkRef.current = now;
        cursorRef.current = !cursorRef.current;
        const lctx = liveCanvases.leftCanvas.getContext("2d");
        if (lctx) {
          if (isDual) drawWorkScreen(lctx, coworkerRef.current, cursorRef.current, isOps);
          else drawLaptopScreen(lctx, coworkerRef.current, cursorRef.current);
          liveCanvases.leftTex.needsUpdate = true;
        }
      }
    }
  });

  const handleClick = (e: { stopPropagation: () => void }) => {
    if (!coworker || !onSelectCoworker) return;
    e.stopPropagation();
    onSelectCoworker(coworker.id);
  };

  const isActive = coworker !== null && coworker.state !== "paused";
  const leftTex = liveCanvases?.leftTex ?? (isDual ? emptyTex.emptyWork : emptyTex.emptyLaptop);
  const rightTex = liveCanvases?.rightTex ?? emptyTex.emptyTahoma;

  if (isDual) {
    const monY = 1.075;
    return (
      <group
        ref={groupRef}
        position={seat.deskPos}
        rotation={[0, seat.yaw, 0]}
        onClick={handleClick}
        onPointerOver={() => {
          if (coworker) document.body.style.cursor = "pointer";
        }}
        onPointerOut={() => {
          document.body.style.cursor = "";
        }}
      >
        {/* Left Apple Studio Display (Live Terminal & Activity Stream) */}
        <AppleStudioDisplay
          texture={leftTex}
          position={[-0.335, monY, -0.23]}
          rotation={[0, 0.13, 0]}
          active={isActive}
          isOps={isOps}
        />

        {/* Right Apple Studio Display (Live Tahoma Thread & Status Card) */}
        <AppleStudioDisplay
          texture={rightTex}
          position={[0.335, monY, -0.23]}
          rotation={[0, -0.13, 0]}
          active={isActive}
          isOps={isOps}
        />
      </group>
    );
  }

  // Café booth, Café bistro, and Conservatory precision Apple MacBook Pro 16"
  const lapY =
    seat.kind === "cafe-booth"
      ? 0.759
      : seat.kind === "cafe-bistro"
        ? 0.757
        : 0.774;
  const lapZ =
    seat.kind === "cafe-booth"
      ? 0.03
      : seat.kind === "cafe-bistro"
        ? 0.03
        : 0.01;
  const finish = hashId(coworker?.id ?? seat.id) % 2 === 0 ? "space-black" : "silver";

  return (
    <group
      ref={groupRef}
      position={seat.deskPos}
      rotation={[0, seat.yaw, 0]}
      onClick={handleClick}
      onPointerOver={() => {
        if (coworker) document.body.style.cursor = "pointer";
      }}
      onPointerOut={() => {
        document.body.style.cursor = "";
      }}
    >
      <MacBookPro
        screenTexture={leftTex}
        finish={finish}
        active={isActive}
        typing={isCoworkerActivelyTyping(coworker, isAway)}
        typingHand={onCall ? "right" : "both"}
        typingSeed={hashId(coworker?.id ?? seat.id)}
        cameraOn={onCall || (coworker?.state === "running" && coworker.activity_kind === "peer")}
        position={[-0.03, lapY, lapZ]}
      />
    </group>
  );
};
