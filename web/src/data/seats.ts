import type { SeatSlot, StageCoworker, ViewTargetId, ZoneId } from "../types";

export const EYE_HEIGHT = 1.56;
export const FPV_WALK_RADIUS = 0.3;

/** First-person walk-in spawn right inside the South Entry glass doors, facing the sunlit Loft. */
export const FPV_ENTRY_POSE = {
  position: [-7.4, 1.6, 7.55] as [number, number, number],
  target: [-5.6, 1.42, 2.8] as [number, number, number],
  yaw: -0.34,
};

/** Single source of truth for interactive architectural studio landmarks. */
export const STUDIO_LANDMARKS = {
  entryDoor: [-7.6, 0, 8.86] as [number, number, number],
  espressoBar: [-11.45, 0.97, -8.02] as [number, number, number],
  shippingBell: [-9.25, 0.97, -7.88] as [number, number, number],
  vinylConsole: [-4.6, 0.86, 8.45] as [number, number, number],
  loftWhiteboard: [-4.4, 0, -0.7] as [number, number, number],
  conservatoryWhiteboard: [5.2, 0, 1.38] as [number, number, number],
  trophyShelf: [2.42, 1.78, 8.78] as [number, number, number],
  opsRackTarget: [13.5, 1.65, -4.6] as [number, number, number],
  maticDock: [-6.45, 0, -8.58] as [number, number, number],
};

/** Expanded 28m × 18m sunlit architectural studio walkable bounds */
export const STUDIO_BOUNDS = {
  minX: -13.35,
  maxX: 13.35,
  minZ: -8.35,
  maxZ: 8.35,
};

export interface RectCollider {
  minX: number;
  maxX: number;
  minZ: number;
  maxZ: number;
  /** Optional pod ID — if set, collider is only active while that pod is mounted */
  podId?: string;
}

export interface LoftIslandSpec {
  podId: string;
  corePod: boolean;
  center: [number, number, number];
}

export const LOFT_ISLANDS: LoftIslandSpec[] = [
  { podId: "loft-island-1", corePod: true, center: [-7.8, 0, 3.6] },
  { podId: "loft-island-2", corePod: false, center: [-0.9, 0, 3.6] },
  { podId: "loft-island-3", corePod: false, center: [-0.9, 0, -3.4] },
];

export const CONSERVATORY_TABLES: Array<{
  podId: string;
  corePod: boolean;
  center: [number, number, number];
}> = [
  { podId: "cons-table-1", corePod: true, center: [7.6, 0, 3.8] },
  { podId: "cons-table-2", corePod: false, center: [11.4, 0, 3.8] },
];

export const OPS_CONSOLE_ROWS: Array<{
  podId: string;
  corePod: boolean;
  x: number;
}> = [
  { podId: "ops-row-1", corePod: true, x: 11.45 },
  { podId: "ops-row-2", corePod: false, x: 7.75 },
];

/**
 * Axis-aligned obstacle boxes for walls, glass partitions (with grand 2.8m
 * doorways into Conservatory at z: +2.2..+5.0 and Ops Bay at z: -5.6..-2.8),
 * islands, booths, tables, and consoles.
 */
export const ALL_WALK_COLLIDERS: RectCollider[] = [
  // Interior North-South architectural glass partition at x = +4.2
  { minX: 3.9, maxX: 4.5, minZ: 5.05, maxZ: 9.0 },
  { minX: 3.9, maxX: 4.5, minZ: -2.75, maxZ: 2.15 },
  { minX: 3.9, maxX: 4.5, minZ: -9.0, maxZ: -5.65 },
  // Smoked-glass divider between Conservatory and Ops Bay at z = -0.5
  { minX: 4.0, maxX: 14.0, minZ: -0.82, maxZ: -0.18 },

  // Café Espresso bar along North-West wall
  { minX: -13.6, maxX: -7.1, minZ: -9.0, maxZ: -7.55 },

  // South-West Loft lounge sofa + lounge chair + bookshelf nook + coffee table
  { minX: -13.6, maxX: -9.8, minZ: 5.5, maxZ: 8.8 },

  // South Loft vinyl hi-fi credenza against south plaster wall
  { minX: -5.8, maxX: -3.4, minZ: 7.9, maxZ: 8.9 },

  // Rolling collaboration glass whiteboards (Loft & Conservatory)
  { minX: -4.95, maxX: -3.85, minZ: -1.15, maxZ: -0.25 },
  { minX: 4.75, maxX: 5.65, minZ: 0.9, maxZ: 1.85 },

  // Café core booths & bistro
  { minX: -13.8, maxX: -11.9, minZ: -6.75, maxZ: -2.65, podId: "cafe-core" },
  { minX: -9.2, maxX: -8.0, minZ: -6.4, maxZ: -5.2, podId: "cafe-core" },

  // Café extra booth & bistros
  { minX: -13.8, maxX: -11.9, minZ: -2.2, maxZ: -0.4, podId: "cafe-extra" },
  { minX: -9.2, maxX: -8.0, minZ: -4.05, maxZ: -2.85, podId: "cafe-extra" },
  { minX: -7.0, maxX: -5.8, minZ: -6.25, maxZ: -5.05, podId: "cafe-extra" },

  // Loft 4-desk walnut islands (desktop + center privacy spine footprint)
  { minX: -9.75, maxX: -5.85, minZ: 2.55, maxZ: 4.65, podId: "loft-island-1" },
  { minX: -2.85, maxX: 1.05, minZ: 2.55, maxZ: 4.65, podId: "loft-island-2" },
  { minX: -2.85, maxX: 1.05, minZ: -4.45, maxZ: -2.35, podId: "loft-island-3" },

  // Conservatory travertine communal tables
  { minX: 6.85, maxX: 8.35, minZ: 1.75, maxZ: 5.85, podId: "cons-table-1" },
  { minX: 10.65, maxX: 12.15, minZ: 1.75, maxZ: 5.85, podId: "cons-table-2" },

  // Ops Bay Mission Control console rows + East server rack wall
  { minX: 10.85, maxX: 14.0, minZ: -8.3, maxZ: -1.1, podId: "ops-row-1" },
  { minX: 7.15, maxX: 8.35, minZ: -8.3, maxZ: -1.1, podId: "ops-row-2" },
];

/**
 * Where a cup stands on the café espresso machine's drip tray while it pours (StudioCompound puts
 * the machine at x -11.45, z -8.2, facing the room), and the floor spot just off the bar's
 * collider where a coworker stands to use it.
 */
export const ESPRESSO_CUP_POS: [number, number, number] = [-11.45, 1.045, -8.02];
export const COFFEE_STAND_XZ: [number, number] = [-11.45, -7.52];

const ACCENT_PALETTE = [
  "#99c693",
  "#d9b654",
  "#99a3d2",
  "#d6945c",
  "#6fbe94",
  "#c99b66",
  "#64d2b4",
  "#c4889a",
];

function buildLoftIslandSeats(): SeatSlot[] {
  const result: SeatSlot[] = [];
  let seq = 1;
  for (const island of LOFT_ISLANDS) {
    const [cx, , cz] = island.center;
    const layout: Array<{ dx: number; dz: number; yaw: number }> = [
      { dx: -0.94, dz: 0.52, yaw: 0 },
      { dx: 0.94, dz: 0.52, yaw: 0 },
      { dx: 0.94, dz: -0.52, yaw: Math.PI },
      { dx: -0.94, dz: -0.52, yaw: Math.PI },
    ];
    for (const s of layout) {
      result.push({
        id: `loft-${seq}`,
        zone: "loft",
        kind: "dual-desk",
        podId: island.podId,
        corePod: island.corePod,
        deskPos: [cx + s.dx, 0, cz + s.dz],
        yaw: s.yaw,
        seatLocal: [0, 0, 0.57],
        focusCameraLocal: [0.92, 1.53, 0.85],
        focusTargetLocal: [-0.04, 1.04, -0.22],
        handoffLocal: [0.05, 1.72, -0.08],
        accentHex: ACCENT_PALETTE[(seq - 1) % ACCENT_PALETTE.length],
      });
      seq++;
    }
  }
  return result;
}

/** 32 spacious architectural workstation seats across 4 distinct wings. */
export const SEATS: SeatSlot[] = [
  // ==================== ZONE 1: WALNUT DESK LOFT (12 seats in 3 islands) ====================
  ...buildLoftIslandSeats(),

  // ==================== ZONE 2: CAFÉ WING (6 MacBook Pro seats: 3 booths + 3 bistros) ====================
  {
    id: "cafe-1",
    zone: "cafe",
    kind: "cafe-booth",
    podId: "cafe-core",
    corePod: true,
    deskPos: [-12.5, 0, -5.8],
    yaw: -Math.PI / 2,
    seatLocal: [0, 0, 0.52],
    focusCameraLocal: [0.76, 1.36, 0.56],
    focusTargetLocal: [-0.04, 0.94, -0.06],
    handoffLocal: [0.0, 1.66, 0.0],
    accentHex: "#d6945c",
  },
  {
    id: "cafe-2",
    zone: "cafe",
    kind: "cafe-booth",
    podId: "cafe-core",
    corePod: true,
    deskPos: [-12.5, 0, -3.55],
    yaw: -Math.PI / 2,
    seatLocal: [0, 0, 0.52],
    focusCameraLocal: [0.76, 1.36, 0.56],
    focusTargetLocal: [-0.04, 0.94, -0.06],
    handoffLocal: [0.0, 1.66, 0.0],
    accentHex: "#c99b66",
  },
  {
    id: "cafe-4",
    zone: "cafe",
    kind: "cafe-bistro",
    podId: "cafe-core",
    corePod: true,
    deskPos: [-8.6, 0, -5.8],
    yaw: Math.PI * 0.78,
    seatLocal: [0, 0, 0.52],
    focusCameraLocal: [0.72, 1.35, 0.84],
    focusTargetLocal: [-0.04, 0.94, -0.08],
    handoffLocal: [0.0, 1.66, 0.0],
    accentHex: "#d9b654",
  },
  {
    id: "cafe-3",
    zone: "cafe",
    kind: "cafe-booth",
    podId: "cafe-extra",
    corePod: false,
    deskPos: [-12.5, 0, -1.3],
    yaw: -Math.PI / 2,
    seatLocal: [0, 0, 0.52],
    focusCameraLocal: [0.76, 1.36, 0.56],
    focusTargetLocal: [-0.04, 0.94, -0.06],
    handoffLocal: [0.0, 1.66, 0.0],
    accentHex: "#99c693",
  },
  {
    id: "cafe-5",
    zone: "cafe",
    kind: "cafe-bistro",
    podId: "cafe-extra",
    corePod: false,
    deskPos: [-8.6, 0, -3.45],
    yaw: Math.PI * 0.65,
    seatLocal: [0, 0, 0.52],
    focusCameraLocal: [0.72, 1.35, 0.84],
    focusTargetLocal: [-0.04, 0.94, -0.08],
    handoffLocal: [0.0, 1.66, 0.0],
    accentHex: "#99a3d2",
  },
  {
    id: "cafe-6",
    zone: "cafe",
    kind: "cafe-bistro",
    podId: "cafe-extra",
    corePod: false,
    deskPos: [-6.4, 0, -5.65],
    yaw: Math.PI * 0.92,
    seatLocal: [0, 0, 0.52],
    focusCameraLocal: [0.72, 1.35, 0.84],
    focusTargetLocal: [-0.04, 0.94, -0.08],
    handoffLocal: [0.0, 1.66, 0.0],
    accentHex: "#6fbe94",
  },

  // ==================== ZONE 3: BOTANICAL CONSERVATORY (6 MacBook Pro seats) ====================
  {
    id: "cons-1",
    zone: "conservatory",
    kind: "conservatory-laptop",
    podId: "cons-table-1",
    corePod: true,
    deskPos: [7.14, 0, 2.55],
    yaw: -Math.PI / 2,
    seatLocal: [0, 0, 0.54],
    focusCameraLocal: [0.64, 1.36, 0.92],
    focusTargetLocal: [-0.04, 0.95, -0.1],
    handoffLocal: [0.0, 1.68, 0.0],
    accentHex: "#6fbe94",
  },
  {
    id: "cons-2",
    zone: "conservatory",
    kind: "conservatory-laptop",
    podId: "cons-table-1",
    corePod: true,
    deskPos: [8.06, 0, 3.8],
    yaw: Math.PI / 2,
    seatLocal: [0, 0, 0.54],
    focusCameraLocal: [0.64, 1.36, 0.92],
    focusTargetLocal: [-0.04, 0.95, -0.1],
    handoffLocal: [0.0, 1.68, 0.0],
    accentHex: "#8cc4a2",
  },
  {
    id: "cons-3",
    zone: "conservatory",
    kind: "conservatory-laptop",
    podId: "cons-table-1",
    corePod: true,
    deskPos: [7.14, 0, 5.05],
    yaw: -Math.PI / 2,
    seatLocal: [0, 0, 0.54],
    focusCameraLocal: [0.64, 1.36, 0.92],
    focusTargetLocal: [-0.04, 0.95, -0.1],
    handoffLocal: [0.0, 1.68, 0.0],
    accentHex: "#99c693",
  },
  {
    id: "cons-4",
    zone: "conservatory",
    kind: "conservatory-laptop",
    podId: "cons-table-2",
    corePod: false,
    deskPos: [10.94, 0, 2.55],
    yaw: -Math.PI / 2,
    seatLocal: [0, 0, 0.54],
    focusCameraLocal: [0.64, 1.36, 0.92],
    focusTargetLocal: [-0.04, 0.95, -0.1],
    handoffLocal: [0.0, 1.68, 0.0],
    accentHex: "#d9b654",
  },
  {
    id: "cons-5",
    zone: "conservatory",
    kind: "conservatory-laptop",
    podId: "cons-table-2",
    corePod: false,
    deskPos: [11.86, 0, 3.8],
    yaw: Math.PI / 2,
    seatLocal: [0, 0, 0.54],
    focusCameraLocal: [0.64, 1.36, 0.92],
    focusTargetLocal: [-0.04, 0.95, -0.1],
    handoffLocal: [0.0, 1.68, 0.0],
    accentHex: "#c99b66",
  },
  {
    id: "cons-6",
    zone: "conservatory",
    kind: "conservatory-laptop",
    podId: "cons-table-2",
    corePod: false,
    deskPos: [10.94, 0, 5.05],
    yaw: -Math.PI / 2,
    seatLocal: [0, 0, 0.54],
    focusCameraLocal: [0.64, 1.36, 0.92],
    focusTargetLocal: [-0.04, 0.95, -0.1],
    handoffLocal: [0.0, 1.68, 0.0],
    accentHex: "#99a3d2",
  },

  // ==================== ZONE 4: OPS / MISSION CONTROL BAY (8 dual-monitor seats) ====================
  ...[-7.2, -5.5, -3.8, -2.1].map((z, idx): SeatSlot => ({
    id: `ops-${idx + 1}`,
    zone: "ops",
    kind: "ops-console",
    podId: "ops-row-1",
    corePod: true,
    deskPos: [11.35, 0, z],
    yaw: -Math.PI / 2,
    seatLocal: [0, 0, 0.57],
    focusCameraLocal: [0.92, 1.53, 0.85],
    focusTargetLocal: [-0.04, 1.04, -0.22],
    handoffLocal: [0.05, 1.72, -0.08],
    accentHex: ACCENT_PALETTE[(idx + 4) % ACCENT_PALETTE.length],
  })),
  ...[-7.2, -5.5, -3.8, -2.1].map((z, idx): SeatSlot => ({
    id: `ops-${idx + 5}`,
    zone: "ops",
    kind: "ops-console",
    podId: "ops-row-2",
    corePod: false,
    deskPos: [7.65, 0, z],
    yaw: -Math.PI / 2,
    seatLocal: [0, 0, 0.57],
    focusCameraLocal: [0.92, 1.53, 0.85],
    focusTargetLocal: [-0.04, 1.04, -0.22],
    handoffLocal: [0.05, 1.72, -0.08],
    accentHex: ACCENT_PALETTE[(idx + 1) % ACCENT_PALETTE.length],
  })),
];

export interface ZoneMeta {
  id: ZoneId;
  label: string;
  tagline: string;
  cameraPos: [number, number, number];
  cameraTarget: [number, number, number];
}

export const ZONES: Record<ZoneId, ZoneMeta> = {
  loft: {
    id: "loft",
    label: "Loft",
    tagline: "Walnut Desk Loft",
    cameraPos: [-4.25, 1.78, 7.65],
    cameraTarget: [-7.8, 1.02, 3.3],
  },
  cafe: {
    id: "cafe",
    label: "Café",
    tagline: "Espresso Banquette",
    cameraPos: [-6.4, EYE_HEIGHT, -0.2],
    cameraTarget: [-11.2, 1.12, -5.8],
  },
  conservatory: {
    id: "conservatory",
    label: "Conservatory",
    tagline: "Botanical Glass Wing",
    cameraPos: [5.4, EYE_HEIGHT, 7.65],
    cameraTarget: [9.4, 1.12, 3.2],
  },
  ops: {
    id: "ops",
    label: "Ops Bay",
    tagline: "Mission Control",
    cameraPos: [5.4, EYE_HEIGHT, -1.6],
    cameraTarget: [10.6, 1.18, -5.2],
  },
};

export function getViewVantage(view: ViewTargetId, aspect = 1.6): {
  position: [number, number, number];
  target: [number, number, number];
} {
  if (view === "overview") {
    // Look along the long axis on phones. Leave room for the HUD around the
    // 28 × 18 m floor at the Studio camera's 44° vertical field of view.
    const portrait = aspect < 1;
    const height = Math.min(60, portrait ? Math.max(42, 26 / aspect) : Math.max(26, 40 / aspect));
    return { position: portrait ? [height * 0.31, height, 0] : [0, height, height * 0.31], target: [0, 0, 0] };
  }
  return {
    position: ZONES[view].cameraPos,
    target: ZONES[view].cameraTarget,
  };
}

/** Transform a seat-local point into world space using Three.js Y-rotation. */
export function localToWorld(
  origin: [number, number, number],
  yaw: number,
  local: [number, number, number]
): [number, number, number] {
  const c = Math.cos(yaw);
  const s = Math.sin(yaw);
  const wx = origin[0] + local[0] * c + local[2] * s;
  const wy = origin[1] + local[1];
  const wz = origin[2] - local[0] * s + local[2] * c;
  return [wx, wy, wz];
}

/**
 * 3/4 side-front call vantage framing the coworker's face, desk smartphone pickup,
 * left hand holding the phone to their ear, and right hand typing on their keyboard/MacBook.
 */
export function getCallCameraVantage(seat: SeatSlot): {
  position: [number, number, number];
  target: [number, number, number];
} {
  if (seat.kind === "cafe-booth") {
    return {
      position: localToWorld(seat.deskPos, seat.yaw, [-0.88, 1.34, -0.52]),
      target: localToWorld(seat.deskPos, seat.yaw, [-0.04, 1.04, 0.36]),
    };
  }
  if (seat.kind === "cafe-bistro" || seat.kind === "conservatory-laptop") {
    return {
      position: localToWorld(seat.deskPos, seat.yaw, [-1.08, 1.4, 0.02]),
      target: localToWorld(seat.deskPos, seat.yaw, [-0.04, 1.11, 0.32]),
    };
  }
  // dual-desk and ops-console: open aisle on left-side behind/beside desk framing face, phone & keyboard
  return {
    position: localToWorld(seat.deskPos, seat.yaw, [-1.18, 1.46, 0.04]),
    target: localToWorld(seat.deskPos, seat.yaw, [-0.06, 1.12, 0.37]),
  };
}

/** Deterministic string hash (FNV-1a 32-bit) for coworker-agnostic placement. */
export function hashId(input: string): number {
  let h = 2166136261;
  for (let i = 0; i < input.length; i++) {
    h ^= input.charCodeAt(i);
    h = Math.imul(h, 16777619);
  }
  return h >>> 0;
}

/** Normalize an arbitrary place string into one of the 4 studio zones. */
export function normalizePlace(place?: string): ZoneId | null {
  if (!place) return null;
  const p = place.trim().toLowerCase();
  if (!p) return null;
  if (p === "loft" || p === "desk" || p === "studio" || p === "main") return "loft";
  if (p === "cafe" || p === "café" || p === "coffee" || p === "booth" || p === "lounge") {
    return "cafe";
  }
  if (
    p === "conservatory" ||
    p === "garden" ||
    p === "greenhouse" ||
    p === "sunroom" ||
    p === "botanical"
  ) {
    return "conservatory";
  }
  if (p === "ops" || p === "bay" || p === "control" || p === "mission" || p === "lab") {
    return "ops";
  }
  return null;
}

export interface CoworkerPlacement {
  coworker: StageCoworker;
  seat: SeatSlot;
}

/**
 * Coworker-agnostic, group-aware deterministic seat allocator for up to 32 coworkers.
 * 1. Honors `coworker.place` first; unassigned coworkers map deterministically by Tahoma `group`.
 * 2. Clusters coworkers from the same `group` together inside the same island/pod.
 * 3. Fills core architectural pods first so 4–6 coworkers feel intimate and cozy,
 *    while 12–32 coworkers expand seamlessly into additional studio islands and rows!
 */
export function assignCoworkersToSeats(
  coworkers: StageCoworker[]
): CoworkerPlacement[] {
  const used = new Set<string>();
  const placements: CoworkerPlacement[] = [];
  const zoneOrder: ZoneId[] = ["loft", "cafe", "conservatory", "ops"];

  const pickNextInZone = (zone: ZoneId): SeatSlot | null => {
    // SEATS is ordered corePod-first within each zone, so picking sequentially
    // naturally fills Island 1 -> Island 2 -> Island 3 without stranding solo desks.
    const free = SEATS.find((s) => s.zone === zone && !used.has(s.id));
    return free ?? null;
  };

  // Bucket coworkers by resolved target zone, preserving group cohesion
  const byZone = new Map<ZoneId, StageCoworker[]>();
  for (const z of zoneOrder) byZone.set(z, []);

  for (const cw of coworkers) {
    const explicitZone = normalizePlace(cw.place);
    const zone =
      explicitZone ??
      zoneOrder[
        cw.group > 0 ? (cw.group - 1) % zoneOrder.length : hashId(cw.id) % zoneOrder.length
      ];
    byZone.get(zone)!.push(cw);
  }

  // Within each zone, cluster by group ID (deterministic tie-break by hashId)
  // so teammates in the same Tahoma Group sit side-by-side at the same island/table
  const overflow: StageCoworker[] = [];
  for (const zone of zoneOrder) {
    const list = byZone.get(zone)!;
    list.sort((a, b) => {
      if (a.group !== b.group) return a.group - b.group;
      return hashId(a.id) - hashId(b.id);
    });
    for (const cw of list) {
      const seat = pickNextInZone(zone);
      if (seat) {
        used.add(seat.id);
        placements.push({ coworker: cw, seat });
      } else {
        overflow.push(cw);
      }
    }
  }

  // Spill any zone overflow cleanly into remaining open seats across other zones
  for (const cw of overflow) {
    const fallback = SEATS.find((s) => !used.has(s.id));
    if (!fallback) break;
    used.add(fallback.id);
    placements.push({ coworker: cw, seat: fallback });
  }

  return placements;
}

/**
 * Compute the set of active architectural pods to render:
 * always includes all core anchor pods, plus any optional pod with >= 1 seated coworker.
 */
export function getActivePodIds(placements: CoworkerPlacement[]): Set<string> {
  const active = new Set<string>();
  for (const s of SEATS) {
    if (s.corePod) active.add(s.podId);
  }
  for (const p of placements) {
    active.add(p.seat.podId);
  }
  return active;
}

/** Active seats belonging to mounted pods. */
export function getActiveSeats(activePods: Set<string>): SeatSlot[] {
  return SEATS.filter((s) => activePods.has(s.podId));
}

/** Active obstacle colliders matching currently mounted pods. */
export function getActiveWalkColliders(activePods?: Set<string>): RectCollider[] {
  if (!activePods) return ALL_WALK_COLLIDERS;
  return ALL_WALK_COLLIDERS.filter((c) => !c.podId || activePods.has(c.podId));
}

/** Clamp a candidate (x, z) floor point inside the 28m×18m studio and clear of active furniture. */
export function clampWalkPoint(
  x: number,
  z: number,
  activePods?: Set<string>,
  margin = 0.24
): [number, number] {
  const colliders = getActiveWalkColliders(activePods);
  let cx = Math.max(STUDIO_BOUNDS.minX, Math.min(STUDIO_BOUNDS.maxX, x));
  let cz = Math.max(STUDIO_BOUNDS.minZ, Math.min(STUDIO_BOUNDS.maxZ, z));

  for (let pass = 0; pass < 2; pass++) {
    for (const box of colliders) {
      const minX = box.minX - margin;
      const maxX = box.maxX + margin;
      const minZ = box.minZ - margin;
      const maxZ = box.maxZ + margin;
      if (cx > minX && cx < maxX && cz > minZ && cz < maxZ) {
        const rawLeft = Math.abs(cx - minX);
        const rawRight = Math.abs(maxX - cx);
        const rawTop = Math.abs(cz - minZ);
        const rawBot = Math.abs(maxZ - cz);
        // Prefer pushing toward sides that remain inside STUDIO_BOUNDS so wall-hugging
        // colliders (like the Café bar or vinyl console) never trap a clamped landing spot.
        let dLeft = minX >= STUDIO_BOUNDS.minX ? rawLeft : Infinity;
        let dRight = maxX <= STUDIO_BOUNDS.maxX ? rawRight : Infinity;
        let dTop = minZ >= STUDIO_BOUNDS.minZ ? rawTop : Infinity;
        let dBot = maxZ <= STUDIO_BOUNDS.maxZ ? rawBot : Infinity;
        let minD = Math.min(dLeft, dRight, dTop, dBot);
        if (!Number.isFinite(minD)) {
          dLeft = rawLeft;
          dRight = rawRight;
          dTop = rawTop;
          dBot = rawBot;
          minD = Math.min(dLeft, dRight, dTop, dBot);
        }
        if (minD === dLeft) cx = minX;
        else if (minD === dRight) cx = maxX;
        else if (minD === dTop) cz = minZ;
        else cz = maxZ;
      }
    }
    cx = Math.max(STUDIO_BOUNDS.minX, Math.min(STUDIO_BOUNDS.maxX, cx));
    cz = Math.max(STUDIO_BOUNDS.minZ, Math.min(STUDIO_BOUNDS.maxZ, cz));
  }
  return [cx, cz];
}

/**
 * Smooth axis-separated circle-vs-AABB collision sliding for first-person walking
 * so brushing diagonally against a desk or glass partition glides cleanly instead of snagging.
 */
export function slideWalkPoint(
  curX: number,
  curZ: number,
  nextX: number,
  nextZ: number,
  activePods?: Set<string>,
  radius = 0.28
): [number, number] {
  const colliders = getActiveWalkColliders(activePods);
  const blocked = (px: number, pz: number) => {
    if (
      px < STUDIO_BOUNDS.minX ||
      px > STUDIO_BOUNDS.maxX ||
      pz < STUDIO_BOUNDS.minZ ||
      pz > STUDIO_BOUNDS.maxZ
    ) {
      return true;
    }
    for (const box of colliders) {
      if (
        px > box.minX - radius &&
        px < box.maxX + radius &&
        pz > box.minZ - radius &&
        pz < box.maxZ + radius
      ) {
        return true;
      }
    }
    return false;
  };

  let rx = Math.max(STUDIO_BOUNDS.minX, Math.min(STUDIO_BOUNDS.maxX, nextX));
  let rz = Math.max(STUDIO_BOUNDS.minZ, Math.min(STUDIO_BOUNDS.maxZ, nextZ));

  if (!blocked(rx, rz)) return [rx, rz];
  // Try sliding along X only, then Z only
  if (!blocked(rx, curZ)) return [rx, curZ];
  if (!blocked(curX, rz)) return [curX, rz];
  return clampWalkPoint(curX, curZ, activePods, radius);
}

/** Which architectural floor material is under `(x, z)` (for footsteps & ambiance). */
export function getFloorSurface(x: number, z: number): "oak" | "travertine" | "slate" {
  if (x >= 4.2) {
    return z >= -0.5 ? "travertine" : "slate";
  }
  return "oak";
}

/** Which studio zone `(x, z)` is currently inside (updates active zone pill while walking). */
export function getZoneAtPoint(x: number, z: number): ZoneId {
  if (x >= 4.2) {
    return z >= -0.5 ? "conservatory" : "ops";
  }
  if (x <= -5.2 && z <= -1.2) {
    return "cafe";
  }
  return "loft";
}
