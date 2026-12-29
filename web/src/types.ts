export type ActivityKind =
  | "terminal"
  | "code"
  | "search"
  | "service"
  | "peer"
  | "thinking"
  | "waiting"
  | "idle";

export type CoworkerState = "running" | "queued" | "idle" | "paused";

export interface StageEvent {
  kind: "tool_call" | "tool_result" | "text" | "status" | "result" | "error";
  tool?: string;
  summary: string;
  at: number;
}

export interface StageStatusStop {
  title: string;
  sub?: string;
  state: "done" | "now" | "next";
}

export interface StageStatusCard {
  conversation_id: number;
  title: string;
  light: "moving" | "waiting" | "stuck";
  headline: string;
  needs?: string;
  next?: string;
  who?: string;
  stops?: StageStatusStop[];
  since: number;
  updated_at: number;
  in_slack?: boolean;
  slack_where?: string;
  slack_link?: string;
}

export interface StageCoworker {
  id: string;
  name: string;
  picture: string;
  state: CoworkerState;
  group: number;
  harness: string;
  sandbox: string;
  model: string;
  running: number;
  queued: number;
  runs_24h: number;
  cost_24h: number;
  last_active: number;
  doing: string;
  activity: string;
  activity_kind: ActivityKind;
  conversation_id: number;
  recent_events: StageEvent[];
  status_card?: StageStatusCard | null;
  place: string;
  avatar: string;
}

export interface StageGroup {
  id: number;
  name: string;
}

export interface StageHandoff {
  id: number;
  from: string;
  to: string;
  title: string;
  state: string;
  kind?: "delegation" | "mention" | string;
  conversation_id: number;
  updated_at: number;
}

export interface AgentVisitAssignment {
  /** Coworker ID being visited */
  targetCoworkerId: string;
  /** Target coworker's desk/seat slot */
  targetSeat: SeatSlot;
  /** World [x, z] spot beside target's desk where the visitor stands to chat */
  standPos: [number, number];
  /** World [x, z] position of target coworker's head/seat to face while talking */
  lookAtPos: [number, number];
  /** Smooth walkable [x, z] polyline from visitor's chair clearance to standPos */
  pathTo: Array<[number, number]>;
  /** Handoff/tag summary shown in subtle collaboration state */
  title: string;
  /** Handoff id */
  handoffId: number;
}

export interface StageServicePing {
  coworker: string;
  service: string;
  at: number;
}

export interface StageResponse {
  coworkers: StageCoworker[];
  groups: StageGroup[];
  handoffs: StageHandoff[];
  services: StageServicePing[];
  voice: boolean;
  assets_url: string;
  auth?: string;
  version?: string;
  tag?: string;
  commit?: string;
  me: { email?: string; name?: string; picture?: string };
}

export type ZoneId = "loft" | "cafe" | "conservatory" | "ops";
export type ViewTargetId = ZoneId | "overview";

export type StudioAtmosphere = "morning" | "golden" | "night";
export type NavigationMode = "explore" | "fpv";

export interface PlayerPose {
  x: number;
  z: number;
  /** Radians around Y; 0 = facing -Z (North), +PI/2 = facing -X (West). */
  yaw: number;
  /** Current horizontal walk speed in m/s. */
  speed: number;
  zone: ZoneId;
}

export type ProximityKind =
  | "coworker"
  | "espresso"
  | "vinyl"
  | "bell"
  | "whiteboard"
  | "pet"
  | "matic";

export interface ProximityInteraction {
  kind: ProximityKind;
  id: string;
  title: string;
  subtitle: string;
  primaryLabel: string;
  secondaryLabel?: string;
  urgent?: boolean;
  coworkerId?: string;
}

export interface StudioGameStats {
  unblocks: number;
  coffeesServed: number;
  petCount: number;
  bellsRung: number;
  completionsSeen: number;
}

export interface CelebrationEvent {
  id: number;
  position: [number, number, number];
  color?: string;
  createdAt: number;
}

export type DemoScale = 6 | 24;

export type ExpressionMood =
  | "coding"
  | "thinking"
  | "waiting"
  | "stuck"
  | "peer"
  | "idle"
  | "paused";

export type SeatKind =
  | "dual-desk"
  | "cafe-booth"
  | "cafe-bistro"
  | "conservatory-laptop"
  | "ops-console";

export interface SeatSlot {
  id: string;
  zone: ZoneId;
  kind: SeatKind;
  /** Architectural pod/island group so optional pods mount dynamically on occupancy */
  podId: string;
  /** Always-dressed anchor pod so the studio never looks empty with 4-6 coworkers */
  corePod: boolean;
  deskPos: [number, number, number];
  /** Radians around Y; local -Z is the direction the seated coworker faces */
  yaw: number;
  /** Local-space chair/seat anchor offset relative to deskPos */
  seatLocal: [number, number, number];
  /** Local-space camera eye offset for over-the-shoulder focus */
  focusCameraLocal: [number, number, number];
  /** Local-space camera look-at offset for over-the-shoulder focus */
  focusTargetLocal: [number, number, number];
  /** Local-space anchor for overhead handoff paper-plane arcs */
  handoffLocal: [number, number, number];
  /** Accent palette index for subtle workstation personalization (mug/notebook) */
  accentHex: string;
}

export interface TextureSetManifest {
  color?: string;
  normal?: string;
  roughness?: string;
  bump?: string;
  ao?: string;
}

export interface StudioManifest {
  avatars: Record<string, string>;
  avatarList: string[];
  props: Record<string, string>;
  animations?: Record<string, string>;
  textures: Record<string, TextureSetManifest>;
  hdri?: string;
  hdris?: Partial<Record<StudioAtmosphere, string>>;
}

export interface CameraGoal {
  position: [number, number, number];
  target: [number, number, number];
  instant?: boolean;
  /** Incrementing token to force re-trigger even for identical coordinates */
  seq: number;
}
