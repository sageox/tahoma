import React, { useEffect, useRef } from "react";
import { assignCoworkersToSeats, STUDIO_LANDMARKS } from "../data/seats";
import type { MaticPose } from "../scene/MaticRobot";
import type { PlayerPose, StageResponse } from "../types";

const MAP_W = 216;
const MAP_H = 140;
const WORLD_MIN_X = -14;
const WORLD_MAX_X = 14;
const WORLD_MIN_Z = -9;
const WORLD_MAX_Z = 9;

function wxToPx(x: number): number {
  return ((x - WORLD_MIN_X) / (WORLD_MAX_X - WORLD_MIN_X)) * MAP_W;
}

function wzToPy(z: number): number {
  return ((z - WORLD_MIN_Z) / (WORLD_MAX_Z - WORLD_MIN_Z)) * MAP_H;
}

function pxToWorld(px: number, py: number): [number, number] {
  const x = WORLD_MIN_X + (px / MAP_W) * (WORLD_MAX_X - WORLD_MIN_X);
  const z = WORLD_MIN_Z + (py / MAP_H) * (WORLD_MAX_Z - WORLD_MIN_Z);
  return [x, z];
}

export interface StudioMinimapProps {
  stage: StageResponse;
  selectedCoworkerId: string | null;
  playerPoseRef: React.MutableRefObject<PlayerPose>;
  petPosRef: React.MutableRefObject<[number, number]>;
  maticPoseRef: React.MutableRefObject<MaticPose>;
  onTeleport: (x: number, z: number) => void;
}

export const StudioMinimap: React.FC<StudioMinimapProps> = ({
  stage,
  selectedCoworkerId,
  playerPoseRef,
  petPosRef,
  maticPoseRef,
  onTeleport,
}) => {
  const canvasRef = useRef<HTMLCanvasElement>(null);

  useEffect(() => {
    const placements = assignCoworkersToSeats(stage.coworkers);
    const byId = new Map(placements.map((p) => [p.coworker.id, p]));
    let raf = 0;
    let lastDraw = 0;

    const draw = (ts: number) => {
      raf = window.requestAnimationFrame(draw);
      if (ts - lastDraw < 65) return; // ~15fps crisp smooth radar with negligible CPU
      lastDraw = ts;

      const canvas = canvasRef.current;
      if (!canvas) return;
      const ctx = canvas.getContext("2d");
      if (!ctx) return;

      const dpr = Math.min(window.devicePixelRatio || 1, 2);
      if (canvas.width !== MAP_W * dpr || canvas.height !== MAP_H * dpr) {
        canvas.width = MAP_W * dpr;
        canvas.height = MAP_H * dpr;
      }
      ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
      ctx.clearRect(0, 0, MAP_W, MAP_H);

      // Floor zone washes
      // Loft (oak)
      ctx.fillStyle = "rgba(186, 146, 98, 0.24)";
      ctx.fillRect(0, 0, wxToPx(4.2), MAP_H);
      // Café corner highlight
      ctx.fillStyle = "rgba(218, 162, 92, 0.16)";
      ctx.fillRect(0, 0, wxToPx(-5.2), wzToPy(-1.2));
      // Conservatory (sunlit botanical)
      ctx.fillStyle = "rgba(138, 188, 134, 0.24)";
      ctx.fillRect(wxToPx(4.2), wzToPy(-0.5), MAP_W - wxToPx(4.2), MAP_H - wzToPy(-0.5));
      // Ops Bay (slate telemetry)
      ctx.fillStyle = "rgba(64, 118, 146, 0.26)";
      ctx.fillRect(wxToPx(4.2), 0, MAP_W - wxToPx(4.2), wzToPy(-0.5));

      // Interior architectural glass partitions (leaving doorways open!)
      ctx.strokeStyle = "rgba(232, 238, 244, 0.42)";
      ctx.lineWidth = 1.5;
      const px42 = wxToPx(4.2);
      ctx.beginPath();
      ctx.moveTo(px42, 0);
      ctx.lineTo(px42, wzToPy(-5.6));
      ctx.moveTo(px42, wzToPy(-2.8));
      ctx.lineTo(px42, wzToPy(2.2));
      ctx.moveTo(px42, wzToPy(5.0));
      ctx.lineTo(px42, MAP_H);
      ctx.moveTo(px42, wzToPy(-0.5));
      ctx.lineTo(MAP_W, wzToPy(-0.5));
      ctx.stroke();

      // Subtle zone labels
      ctx.font = '600 8px Inter, system-ui, sans-serif';
      ctx.fillStyle = "rgba(236, 242, 248, 0.44)";
      ctx.fillText("CAFÉ", 6, 10);
      ctx.fillText("LOFT", 6, MAP_H - 5);
      ctx.fillText("OPS BAY", px42 + 6, 10);
      ctx.fillText("CONSERVATORY", px42 + 6, MAP_H - 5);

      // Interactive landmark pips (Espresso & Vinyl)
      const [ex, , ez] = STUDIO_LANDMARKS.espressoBar;
      ctx.fillStyle = "#e5b46e";
      ctx.fillRect(wxToPx(ex) - 2.5, wzToPy(ez) - 2.5, 5, 5);
      const [vx, , vz] = STUDIO_LANDMARKS.vinylConsole;
      ctx.fillStyle = "#99a3d2";
      ctx.fillRect(wxToPx(vx) - 2.5, wzToPy(vz) - 2.5, 5, 5);

      // Active handoff lines
      ctx.strokeStyle = "rgba(153, 198, 147, 0.55)";
      ctx.lineWidth = 1.2;
      for (const h of stage.handoffs || []) {
        const a = byId.get(h.from);
        const b = byId.get(h.to);
        if (!a || !b) continue;
        ctx.beginPath();
        ctx.moveTo(wxToPx(a.seat.deskPos[0]), wzToPy(a.seat.deskPos[2]));
        ctx.lineTo(wxToPx(b.seat.deskPos[0]), wzToPy(b.seat.deskPos[2]));
        ctx.stroke();
      }

      // Coworker dots
      const pulse = 0.5 + 0.5 * Math.sin(ts * 0.006);
      for (const { coworker, seat } of placements) {
        const cx = wxToPx(seat.deskPos[0]);
        const cy = wzToPy(seat.deskPos[2]);
        const isStuck = coworker.status_card?.light === "stuck";
        const isWaiting =
          coworker.status_card?.light === "waiting" || coworker.activity_kind === "waiting";
        const isRunning = coworker.state === "running";

        if (isStuck || isWaiting) {
          ctx.strokeStyle = isStuck
            ? `rgba(234, 136, 118, ${0.45 + pulse * 0.5})`
            : `rgba(240, 201, 92, ${0.45 + pulse * 0.5})`;
          ctx.lineWidth = 1.4;
          ctx.beginPath();
          ctx.arc(cx, cy, 4.5 + pulse * 3.5, 0, Math.PI * 2);
          ctx.stroke();
        }

        ctx.fillStyle = isStuck
          ? "#ea8876"
          : isWaiting
            ? "#f0c95c"
            : isRunning
              ? "#99c693"
              : "#859099";
        ctx.beginPath();
        ctx.arc(cx, cy, coworker.id === selectedCoworkerId ? 4.2 : 3.1, 0, Math.PI * 2);
        ctx.fill();

        if (coworker.id === selectedCoworkerId) {
          ctx.strokeStyle = "#ffffff";
          ctx.lineWidth = 1.3;
          ctx.stroke();
        }
      }

      // Studio pet paw dot
      const [petX, petZ] = petPosRef.current;
      ctx.fillStyle = "#f2b880";
      ctx.beginPath();
      ctx.arc(wxToPx(petX), wzToPy(petZ), 2.8, 0, Math.PI * 2);
      ctx.fill();

      // Matic floor-cleaning robot icon (clean white square + mint LED pip)
      const mx = wxToPx(maticPoseRef.current.x);
      const my = wzToPy(maticPoseRef.current.z);
      ctx.fillStyle = "#f4f3ee";
      ctx.fillRect(mx - 3, my - 3, 6, 6);
      ctx.fillStyle = maticPoseRef.current.mode === "dodging" ? "#f0c95c" : "#64e6c0";
      ctx.fillRect(mx - 1.5, my - 1.5, 3, 3);

      // Player position + directional FOV cone
      const pose = playerPoseRef.current;
      const px = wxToPx(pose.x);
      const py = wzToPy(pose.z);
      // Forward vector in world XZ is (-sin(yaw), -cos(yaw))
      const dirAngle = Math.atan2(-Math.cos(pose.yaw), -Math.sin(pose.yaw));

      ctx.save();
      ctx.translate(px, py);
      ctx.fillStyle = "rgba(130, 204, 255, 0.24)";
      ctx.beginPath();
      ctx.moveTo(0, 0);
      ctx.arc(0, 0, 22, dirAngle - 0.5, dirAngle + 0.5);
      ctx.closePath();
      ctx.fill();

      ctx.fillStyle = "#82ccff";
      ctx.beginPath();
      ctx.arc(0, 0, 4.2, 0, Math.PI * 2);
      ctx.fill();
      ctx.strokeStyle = "#ffffff";
      ctx.lineWidth = 1.5;
      ctx.stroke();
      ctx.restore();
    };

    raf = window.requestAnimationFrame(draw);
    return () => window.cancelAnimationFrame(raf);
  }, [stage, selectedCoworkerId, playerPoseRef, petPosRef, maticPoseRef]);

  const handleClick = (e: React.MouseEvent<HTMLCanvasElement>) => {
    const rect = e.currentTarget.getBoundingClientRect();
    const px = ((e.clientX - rect.left) / rect.width) * MAP_W;
    const py = ((e.clientY - rect.top) / rect.height) * MAP_H;
    const [wx, wz] = pxToWorld(px, py);
    onTeleport(wx, wz);
  };

  return (
    <div className="minimap-card" title="Click anywhere on the map to walk there">
      <canvas
        ref={canvasRef}
        className="minimap-canvas"
        style={{ width: MAP_W, height: MAP_H }}
        onClick={handleClick}
      />
      <div className="minimap-foot">
        <span>Click map to jump</span>
        <span className="minimap-legend">
          <i className="dot-run" /> Active
          <i className="dot-warn" /> Needs you
        </span>
      </div>
    </div>
  );
};
