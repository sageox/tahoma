import type { SeatSlot } from "../types";
import {
  clampWalkPoint,
  getActiveWalkColliders,
  localToWorld,
  STUDIO_BOUNDS,
  type RectCollider,
} from "./seats";

const CELL_SIZE = 0.35;
const AGENT_MARGIN = 0.28;
const GRID_W = Math.ceil((STUDIO_BOUNDS.maxX - STUDIO_BOUNDS.minX) / CELL_SIZE) + 1;
const GRID_H = Math.ceil((STUDIO_BOUNDS.maxZ - STUDIO_BOUNDS.minZ) / CELL_SIZE) + 1;

function worldToGrid(x: number, z: number): [number, number] {
  const gx = Math.max(
    0,
    Math.min(GRID_W - 1, Math.round((x - STUDIO_BOUNDS.minX) / CELL_SIZE))
  );
  const gz = Math.max(
    0,
    Math.min(GRID_H - 1, Math.round((z - STUDIO_BOUNDS.minZ) / CELL_SIZE))
  );
  return [gx, gz];
}

function gridToWorld(gx: number, gz: number): [number, number] {
  return [
    STUDIO_BOUNDS.minX + gx * CELL_SIZE,
    STUDIO_BOUNDS.minZ + gz * CELL_SIZE,
  ];
}

function isPointBlocked(
  x: number,
  z: number,
  colliders: RectCollider[],
  margin = AGENT_MARGIN
): boolean {
  if (
    x < STUDIO_BOUNDS.minX ||
    x > STUDIO_BOUNDS.maxX ||
    z < STUDIO_BOUNDS.minZ ||
    z > STUDIO_BOUNDS.maxZ
  ) {
    return true;
  }
  for (const b of colliders) {
    if (
      x > b.minX - margin &&
      x < b.maxX + margin &&
      z > b.minZ - margin &&
      z < b.maxZ + margin
    ) {
      return true;
    }
  }
  return false;
}

function buildBlockedGrid(colliders: RectCollider[]): Uint8Array {
  const grid = new Uint8Array(GRID_W * GRID_H);
  for (let gz = 0; gz < GRID_H; gz++) {
    const wz = STUDIO_BOUNDS.minZ + gz * CELL_SIZE;
    for (let gx = 0; gx < GRID_W; gx++) {
      const wx = STUDIO_BOUNDS.minX + gx * CELL_SIZE;
      if (isPointBlocked(wx, wz, colliders, AGENT_MARGIN)) {
        grid[gz * GRID_W + gx] = 1;
      }
    }
  }
  return grid;
}

function findNearestWalkableCell(
  gx: number,
  gz: number,
  blocked: Uint8Array
): [number, number] {
  if (!blocked[gz * GRID_W + gx]) return [gx, gz];
  for (let r = 1; r <= 10; r++) {
    let best: [number, number] | null = null;
    let bestD = Infinity;
    for (let dz = -r; dz <= r; dz++) {
      for (let dx = -r; dx <= r; dx++) {
        if (Math.abs(dx) !== r && Math.abs(dz) !== r) continue;
        const nx = gx + dx;
        const nz = gz + dz;
        if (nx < 0 || nx >= GRID_W || nz < 0 || nz >= GRID_H) continue;
        if (!blocked[nz * GRID_W + nx]) {
          const d = dx * dx + dz * dz;
          if (d < bestD) {
            bestD = d;
            best = [nx, nz];
          }
        }
      }
    }
    if (best) return best;
  }
  return [gx, gz];
}

function segmentClear(
  a: [number, number],
  b: [number, number],
  colliders: RectCollider[]
): boolean {
  const dx = b[0] - a[0];
  const dz = b[1] - a[1];
  const dist = Math.hypot(dx, dz);
  const steps = Math.max(2, Math.ceil(dist / 0.16));
  for (let i = 1; i < steps; i++) {
    const t = i / steps;
    if (isPointBlocked(a[0] + dx * t, a[1] + dz * t, colliders, AGENT_MARGIN * 0.92)) {
      return false;
    }
  }
  return true;
}

/** Smooth raw A* waypoints via line-of-sight string-pulling so walks curve naturally. */
function simplifyPath(
  pts: Array<[number, number]>,
  colliders: RectCollider[]
): Array<[number, number]> {
  if (pts.length <= 2) return pts;
  const out: Array<[number, number]> = [pts[0]];
  let anchor = 0;
  while (anchor < pts.length - 1) {
    let furthest = anchor + 1;
    for (let probe = pts.length - 1; probe > anchor + 1; probe--) {
      if (segmentClear(pts[anchor], pts[probe], colliders)) {
        furthest = probe;
        break;
      }
    }
    out.push(pts[furthest]);
    anchor = furthest;
  }
  return out;
}

/** Exact world-space [x, z] anchor where a seated coworker's avatar root sits. */
export function getSeatWorldXZ(seat: SeatSlot): [number, number] {
  const w = localToWorld(seat.deskPos, seat.yaw, seat.seatLocal);
  return [w[0], w[2]];
}

/** World yaw (radians around Y) so an avatar's local +Z faces the seat's desk/monitors. */
export function getSeatFacingYaw(seat: SeatSlot): number {
  return seat.yaw + Math.PI;
}

function nearestWalkableWorld(
  wx: number,
  wz: number,
  colliders: RectCollider[]
): [number, number] {
  const blocked = buildBlockedGrid(colliders);
  const [rawGX, rawGZ] = worldToGrid(wx, wz);
  const [gx, gz] = findNearestWalkableCell(rawGX, rawGZ, blocked);
  return gridToWorld(gx, gz);
}

/**
 * Clean standing/exit point right beside or behind the coworker's chair so they step
 * out of their chair/banquette smoothly without passing through furniture.
 */
export function getChairExitXZ(
  seat: SeatSlot,
  activePods?: Set<string>
): [number, number] {
  const colliders = getActiveWalkColliders(activePods);
  // Café booths sit against the west wall (+Z toward wall, -Z toward open café aisle),
  // so exit straight out onto the open aisle side (-Z) clear of the booth collider.
  const candidates: Array<[number, number, number]> =
    seat.kind === "cafe-booth"
      ? [
          [0.62, 0, -1.02],
          [-0.62, 0, -1.02],
          [0, 0, -1.12],
          [0.92, 0, -0.88],
          [-0.92, 0, -0.88],
          [0.86, 0, 0.36],
          [-0.86, 0, 0.36],
        ]
      : [
          [0.52, 0, 0.96],
          [-0.52, 0, 0.96],
          [0, 0, 1.12],
          [0.72, 0, 0.72],
          [-0.72, 0, 0.72],
        ];

  for (const loc of candidates) {
    const [wx, , wz] = localToWorld(seat.deskPos, seat.yaw, loc);
    if (!isPointBlocked(wx, wz, colliders, AGENT_MARGIN * 0.9)) {
      return [wx, wz];
    }
  }
  const fallback = localToWorld(seat.deskPos, seat.yaw, candidates[0]);
  const [cx, cz] = clampWalkPoint(fallback[0], fallback[2], activePods);
  if (!isPointBlocked(cx, cz, colliders, AGENT_MARGIN * 0.9)) {
    return [cx, cz];
  }
  return nearestWalkableWorld(cx, cz, colliders);
}

/**
 * Pick a warm, natural standing spot right next to `targetSeat` on the open aisle side
 * (~0.85m beside the seated teammate so both can chat comfortably without clipping).
 */
export function getVisitorStandXZ(
  targetSeat: SeatSlot,
  activePods?: Set<string>,
  slotIndex = 0
): [number, number] {
  const colliders = getActiveWalkColliders(activePods);
  const candidates: Array<[number, number, number]> =
    targetSeat.kind === "cafe-booth"
      ? [
          [0.58, 0, -1.0],
          [-0.58, 0, -1.0],
          [0.12, 0, -1.06],
          [0.92, 0, -0.84],
          [-0.92, 0, -0.84],
        ]
      : targetSeat.kind === "conservatory-laptop" || targetSeat.kind === "cafe-bistro"
        ? [
            [0.72, 0, 0.88],
            [-0.72, 0, 0.88],
            [0.18, 0, 1.18],
            [-0.18, 0, 1.18],
          ]
        : [
            [0.78, 0, 0.92],
            [-0.78, 0, 0.92],
            [0.24, 0, 1.24],
            [-0.24, 0, 1.24],
          ];

  const valid: Array<[number, number]> = [];
  for (const loc of candidates) {
    const [wx, , wz] = localToWorld(targetSeat.deskPos, targetSeat.yaw, loc);
    if (!isPointBlocked(wx, wz, colliders, AGENT_MARGIN * 0.9)) {
      valid.push([wx, wz]);
    }
  }
  if (valid.length > 0) {
    return valid[slotIndex % valid.length];
  }
  const fb = localToWorld(targetSeat.deskPos, targetSeat.yaw, candidates[0]);
  const [cx, cz] = clampWalkPoint(fb[0], fb[2], activePods);
  if (!isPointBlocked(cx, cz, colliders, AGENT_MARGIN * 0.9)) {
    return [cx, cz];
  }
  return nearestWalkableWorld(cx, cz, colliders);
}

/**
 * Fast 8-directional grid A* pathfinder across the 28m × 18m architectural studio.
 * Automatically navigates around walnut islands, café booths, travertine tables, ops
 * consoles, and through the Conservatory / Ops Bay glass doorways.
 */
export function findStudioPath(
  fromXZ: [number, number],
  toXZ: [number, number],
  activePods?: Set<string>
): Array<[number, number]> {
  const colliders = getActiveWalkColliders(activePods);
  if (segmentClear(fromXZ, toXZ, colliders)) {
    return [fromXZ, toXZ];
  }

  const blocked = buildBlockedGrid(colliders);
  const [rawSX, rawSZ] = worldToGrid(fromXZ[0], fromXZ[1]);
  const [rawGX, rawGZ] = worldToGrid(toXZ[0], toXZ[1]);
  const [sx, sz] = findNearestWalkableCell(rawSX, rawSZ, blocked);
  const [gx, gz] = findNearestWalkableCell(rawGX, rawGZ, blocked);

  const startIdx = sz * GRID_W + sx;
  const goalIdx = gz * GRID_W + gx;
  if (startIdx === goalIdx) return [fromXZ, toXZ];

  const size = GRID_W * GRID_H;
  const gScore = new Float32Array(size).fill(Infinity);
  const fScore = new Float32Array(size).fill(Infinity);
  const cameFrom = new Int32Array(size).fill(-1);
  const closed = new Uint8Array(size);
  const inOpen = new Uint8Array(size);

  // Compact binary min-heap on fScore
  const heap: number[] = [];
  const push = (idx: number) => {
    heap.push(idx);
    let i = heap.length - 1;
    while (i > 0) {
      const p = (i - 1) >> 1;
      if (fScore[heap[p]] <= fScore[heap[i]]) break;
      const tmp = heap[p];
      heap[p] = heap[i];
      heap[i] = tmp;
      i = p;
    }
  };
  const pop = (): number => {
    const top = heap[0];
    const last = heap.pop()!;
    if (heap.length > 0) {
      heap[0] = last;
      let i = 0;
      while (true) {
        const l = i * 2 + 1;
        const r = l + 1;
        let smallest = i;
        if (l < heap.length && fScore[heap[l]] < fScore[heap[smallest]]) smallest = l;
        if (r < heap.length && fScore[heap[r]] < fScore[heap[smallest]]) smallest = r;
        if (smallest === i) break;
        const tmp = heap[i];
        heap[i] = heap[smallest];
        heap[smallest] = tmp;
        i = smallest;
      }
    }
    return top;
  };

  const heuristic = (ax: number, az: number) => {
    const dx = Math.abs(ax - gx);
    const dz = Math.abs(az - gz);
    return Math.max(dx, dz) + (Math.SQRT2 - 1) * Math.min(dx, dz);
  };

  gScore[startIdx] = 0;
  fScore[startIdx] = heuristic(sx, sz);
  inOpen[startIdx] = 1;
  push(startIdx);

  const dirs: Array<[number, number, number]> = [
    [1, 0, 1],
    [-1, 0, 1],
    [0, 1, 1],
    [0, -1, 1],
    [1, 1, Math.SQRT2],
    [1, -1, Math.SQRT2],
    [-1, 1, Math.SQRT2],
    [-1, -1, Math.SQRT2],
  ];

  let found = false;
  while (heap.length > 0) {
    const cur = pop();
    if (closed[cur]) continue;
    if (cur === goalIdx) {
      found = true;
      break;
    }
    closed[cur] = 1;
    const cx = cur % GRID_W;
    const cz = (cur - cx) / GRID_W;

    for (const [dx, dz, cost] of dirs) {
      const nx = cx + dx;
      const nz = cz + dz;
      if (nx < 0 || nx >= GRID_W || nz < 0 || nz >= GRID_H) continue;
      const nIdx = nz * GRID_W + nx;
      if (closed[nIdx] || blocked[nIdx]) continue;
      // Prevent corner clipping through diagonal furniture edges
      if (dx !== 0 && dz !== 0) {
        if (blocked[cz * GRID_W + nx] || blocked[nz * GRID_W + cx]) continue;
      }
      const tentativeG = gScore[cur] + cost;
      if (tentativeG < gScore[nIdx]) {
        cameFrom[nIdx] = cur;
        gScore[nIdx] = tentativeG;
        fScore[nIdx] = tentativeG + heuristic(nx, nz);
        inOpen[nIdx] = 1;
        push(nIdx);
      }
    }
  }

  if (!found) {
    return [fromXZ, toXZ];
  }

  const raw: Array<[number, number]> = [];
  let trace = goalIdx;
  while (trace !== -1) {
    const tx = trace % GRID_W;
    const tz = (trace - tx) / GRID_W;
    raw.push(gridToWorld(tx, tz));
    trace = cameFrom[trace];
  }
  raw.reverse();
  raw[0] = fromXZ;
  raw[raw.length - 1] = toXZ;

  return simplifyPath(raw, colliders);
}
