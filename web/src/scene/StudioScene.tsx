import React, { Suspense, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Canvas, useFrame } from "@react-three/fiber";
import * as THREE from "three";
import type { StudioMomentum } from "../data/gamification";
import {
  findStudioPath,
  getChairExitXZ,
  getSeatWorldXZ,
  getVisitorStandXZ,
} from "../data/pathfinding";
import {
  ZONES,
  STUDIO_LANDMARKS,
  assignCoworkersToSeats,
  getActivePodIds,
  getActiveSeats,
  localToWorld,
  type CoworkerPlacement,
} from "../data/seats";
import type {
  AgentVisitAssignment,
  CameraGoal,
  CelebrationEvent,
  NavigationMode,
  PlayerPose,
  ProximityInteraction,
  StageResponse,
  StudioAtmosphere,
  ZoneId,
} from "../types";
import { StudioAssetProvider } from "./AssetKit";
import { CoworkerAvatar } from "./CoworkerAvatar";
import { CoworkerNavigation } from "./CoworkerNavigation";
import type { PhoneCallVisualPhase } from "./DeskPhone";
import { FirstPersonMug } from "./FirstPersonMug";
import { CelebrationBurst, NeedsPersonBeacon } from "./GamificationProps";
import { LightingAndEffects } from "./LightingAndEffects";
import { LiveWorkstationMonitors } from "./LiveMonitor";
import { MaticRobot, type MaticPose } from "./MaticRobot";
import { PaperPlaneArc } from "./PaperPlaneArc";
import { ServicePulseArc } from "./ServicePulseArc";
import { studioAudio } from "./StudioAudio";
import { StudioCompound } from "./StudioCompound";
import { StudioPet } from "./StudioPet";
import { isCoworkerActivelyTyping } from "./typingSync";

export interface StudioSceneProps {
  stage: StageResponse;
  momentum: StudioMomentum;
  selectedCoworkerId: string | null;
  activeCallCoworkerId?: string | null;
  activeCallPhase?: PhoneCallVisualPhase;
  activeCallSpeaking?: boolean;
  cameraGoal: CameraGoal;
  isOverview: boolean;
  navMode: NavigationMode;
  atmosphere: StudioAtmosphere;
  fpvTeleport: { x: number; z: number; yaw?: number; seq: number } | null;
  playerPoseRef: React.MutableRefObject<PlayerPose>;
  petPosRef: React.MutableRefObject<[number, number]>;
  maticPoseRef: React.MutableRefObject<MaticPose>;
  maticCleanupTarget: { x: number; z: number; seq: number } | null;
  maticInteractSeq: number;
  onInteractMatic: () => void;
  /** Coworker on a coffee run (the Coffee button or an idle break), until `onCoffeeRunEnd`. */
  coffeeRunId: string | null;
  onCoffeeRunEnd: (id: string) => void;
  /** Sends an idle coworker on a coffee break; App ignores it while a run is on. */
  onCoffeeBreak: (id: string) => void;
  /** Coworker id + timestamp when the user delivered an espresso in FPV. */
  deliveredCoffee?: { coworkerId: string; seq: number } | null;
  carryingCoffee: boolean;
  vinylPlaying: boolean;
  bellRingSeq: number;
  petSeq: number;
  celebrations: CelebrationEvent[];
  onToggleVinyl: () => void;
  onBrewEspresso: () => void;
  onRingBell: () => void;
  onPet: () => void;
  onFocusWhiteboard: () => void;
  onTurnCompleted: (coworkerId: string, deskPos: [number, number, number]) => void;
  onProximityChange: (interaction: ProximityInteraction | null) => void;
  onPointerLockChange: (locked: boolean) => void;
  onZoneWalkChange: (zone: ZoneId) => void;
  onSelectCoworker: (id: string) => void;
  onWalkReleaseFocus: () => void;
  zoomRef: React.RefObject<((distanceFactor: number) => void) | null>;
}

const BREAK_CHECK_MS = 15_000;
const BREAK_CHANCE = 0.12;
const IDLE_FOR_BREAK_S = 600;
const FRESH_COFFEE_MS = 5 * 60_000;

const ACTIVE_HANDOFF_STATES = new Set(["asked", "answering", "delegated", "answered"]);

/**
 * Throttled (~10 Hz) spatial audio + proximity interaction scanner inside the R3F loop.
 * Only notifies React when the closest interactable actually changes!
 */
const StudioProximityAndAudioDriver: React.FC<{
  placements: CoworkerPlacement[];
  awayCoworkerIds: Set<string>;
  navMode: NavigationMode;
  selectedCoworkerId: string | null;
  carryingCoffee: boolean;
  vinylPlaying: boolean;
  playerPoseRef: React.MutableRefObject<PlayerPose>;
  petPosRef: React.MutableRefObject<[number, number]>;
  maticPoseRef: React.MutableRefObject<MaticPose>;
  onProximityChange: (target: ProximityInteraction | null) => void;
}> = ({
  placements,
  awayCoworkerIds,
  navMode,
  selectedCoworkerId,
  carryingCoffee,
  vinylPlaying,
  playerPoseRef,
  petPosRef,
  maticPoseRef,
  onProximityChange,
}) => {
  const lastScanRef = useRef(0);
  const lastKeyRef = useRef("");

  useFrame(({ clock }) => {
    const now = clock.elapsedTime;
    if (now - lastScanRef.current < 0.1) return;
    lastScanRef.current = now;

    const px = playerPoseRef.current.x;
    const pz = playerPoseRef.current.z;

    // 1. Update spatial Web Audio soundscape (nearby typing clicks, vinyl distance, Ops hum)
    let closestTypingDist = Infinity;
    for (const p of placements) {
      if (!isCoworkerActivelyTyping(p.coworker, awayCoworkerIds.has(p.coworker.id))) continue;
      const d = Math.hypot(p.seat.deskPos[0] - px, p.seat.deskPos[2] - pz);
      if (d < closestTypingDist) closestTypingDist = d;
    }
    const [vx, , vz] = STUDIO_LANDMARKS.vinylConsole;
    const vinylDist = Math.hypot(vx - px, vz - pz);
    const opsDist = Math.hypot(10.5 - px, -4.6 - pz);
    const matic = maticPoseRef.current;
    const maticDist = Math.hypot(matic.x - px, matic.z - pz);
    studioAudio.updateSpatial({
      closestTypingDist,
      vinylDist,
      opsDist,
      maticDist,
      maticActive: matic.mode !== "docked" && matic.mode !== "dodging",
      nowSec: now,
    });

    // 2. Scan for closest contextual interaction in front of the player in FPV mode
    if (navMode !== "fpv" || selectedCoworkerId) {
      if (lastKeyRef.current !== "") {
        lastKeyRef.current = "";
        onProximityChange(null);
      }
      return;
    }

    const fwdX = -Math.sin(playerPoseRef.current.yaw);
    const fwdZ = -Math.cos(playerPoseRef.current.yaw);
    const isInFront = (tx: number, tz: number, dist: number) => {
      if (dist < 0.75) return true;
      const dot = ((tx - px) * fwdX + (tz - pz) * fwdZ) / dist;
      return dot > 0.18;
    };

    const maxRange = 2.7;
    let bestDist = maxRange;
    let best: ProximityInteraction | null = null;

    // Check Studio Pet
    const [petX, petZ] = petPosRef.current;
    const petDist = Math.hypot(petX - px, petZ - pz);
    if (petDist < Math.min(bestDist, 2.0) && isInFront(petX, petZ, petDist)) {
      bestDist = petDist;
      best = {
        kind: "pet",
        id: "studio-pet",
        title: "Mochi · Studio Companion",
        subtitle: "Wagging happily nearby",
        primaryLabel: "Pet Mochi",
      };
    }

    // Check Matic floor-cleaning robot
    if (maticDist < Math.min(bestDist, 2.05) && isInFront(matic.x, matic.z, maticDist)) {
      bestDist = maticDist;
      const modeText =
        matic.mode === "docked"
          ? "Charging at wall dock"
          : matic.mode === "dodging"
            ? "Yielding via 5-camera vision"
            : matic.mode === "confetti"
              ? "Cleaning up celebration confetti!"
              : matic.mode === "mopping"
                ? `Mopping ${matic.zoneLabel}`
                : `Vacuuming ${matic.zoneLabel}`;
      best = {
        kind: "matic",
        id: "matic-robot",
        title: "Matic · Floor Robot",
        subtitle: modeText,
        primaryLabel: "Next Clean Zone",
      };
    }

    // Check Café Espresso Machine
    const [ex, , ez] = STUDIO_LANDMARKS.espressoBar;
    const espDist = Math.hypot(ex - px, ez - pz);
    if (espDist < bestDist && isInFront(ex, ez, espDist)) {
      bestDist = espDist;
      best = {
        kind: "espresso",
        id: "espresso-bar",
        title: "Café Espresso Bar",
        subtitle: carryingCoffee
          ? "You're already carrying a fresh espresso — walk to any desk!"
          : "Pull a fresh espresso to carry across the studio",
        primaryLabel: carryingCoffee ? "Refresh Espresso" : "Brew Espresso",
      };
    }

    // Check Café Shipping Bell
    const [bx, , bz] = STUDIO_LANDMARKS.shippingBell;
    const bellDist = Math.hypot(bx - px, bz - pz);
    if (bellDist < Math.min(bestDist, 2.1) && isInFront(bx, bz, bellDist)) {
      bestDist = bellDist;
      best = {
        kind: "bell",
        id: "shipping-bell",
        title: "Brass Shipping Bell",
        subtitle: "Celebrate a shipped goal or clean run",
        primaryLabel: "Ring Bell",
      };
    }

    // Check Vinyl Listening Console
    if (vinylDist < Math.min(bestDist, 2.2) && isInFront(vx, vz, vinylDist)) {
      bestDist = vinylDist;
      best = {
        kind: "vinyl",
        id: "vinyl-console",
        title: "Loft Vinyl Console",
        subtitle: vinylPlaying ? "Spinning warm studio lo-fi" : "Drop the needle for ambient lo-fi",
        primaryLabel: vinylPlaying ? "Pause Vinyl" : "Play Studio Lo-Fi",
      };
    }

    // Check Live Rolling Whiteboards
    for (const [wbId, wbPos] of [
      ["wb-loft", STUDIO_LANDMARKS.loftWhiteboard],
      ["wb-cons", STUDIO_LANDMARKS.conservatoryWhiteboard],
    ] as const) {
      const wd = Math.hypot(wbPos[0] - px, wbPos[2] - pz);
      if (wd < Math.min(bestDist, 2.25) && isInFront(wbPos[0], wbPos[2], wd)) {
        bestDist = wd;
        best = {
          kind: "whiteboard",
          id: wbId,
          title: "Live Team Board",
          subtitle: "Workstreams, live handoffs & studio milestones",
          primaryLabel: "Inspect Board",
        };
      }
    }

    // Check Coworker Workstations
    for (const { coworker, seat } of placements) {
      const d = Math.hypot(seat.deskPos[0] - px, seat.deskPos[2] - pz);
      if (d < bestDist && isInFront(seat.deskPos[0], seat.deskPos[2], d)) {
        bestDist = d;
        const needsHelp =
          coworker.status_card?.light === "stuck" ||
          coworker.status_card?.light === "waiting" ||
          coworker.activity_kind === "waiting";
        best = {
          kind: "coworker",
          id: `cw:${coworker.id}`,
          coworkerId: coworker.id,
          title: coworker.name,
          subtitle:
            coworker.status_card?.needs ||
            coworker.status_card?.headline ||
            coworker.doing ||
            coworker.state,
          primaryLabel: carryingCoffee
            ? "Serve Espresso"
            : needsHelp
              ? "Unblock & Reply"
              : "Inspect & Reply",
          secondaryLabel: "Call",
          urgent: needsHelp,
        };
      }
    }

    const key = best
      ? `${best.kind}|${best.id}|${best.primaryLabel}|${best.subtitle}|${best.urgent ? 1 : 0}`
      : "";
    if (key !== lastKeyRef.current) {
      lastKeyRef.current = key;
      onProximityChange(best);
    }
  });

  return null;
};

const StudioContent: React.FC<StudioSceneProps> = ({
  stage,
  momentum,
  selectedCoworkerId,
  activeCallCoworkerId,
  activeCallPhase = "idle",
  activeCallSpeaking = false,
  cameraGoal,
  isOverview,
  navMode,
  atmosphere,
  fpvTeleport,
  playerPoseRef,
  petPosRef,
  maticPoseRef,
  maticCleanupTarget,
  maticInteractSeq,
  onInteractMatic,
  coffeeRunId,
  onCoffeeRunEnd,
  onCoffeeBreak,
  deliveredCoffee = null,
  carryingCoffee,
  vinylPlaying,
  bellRingSeq,
  petSeq,
  celebrations,
  onToggleVinyl,
  onBrewEspresso,
  onRingBell,
  onPet,
  onFocusWhiteboard,
  onTurnCompleted,
  onProximityChange,
  onPointerLockChange,
  onZoneWalkChange,
  onSelectCoworker,
  onWalkReleaseFocus,
  zoomRef,
}) => {
  const placements = useMemo<CoworkerPlacement[]>(
    () => assignCoworkersToSeats(stage.coworkers),
    [stage.coworkers]
  );

  const activePods = useMemo(() => getActivePodIds(placements), [placements]);
  const activeSeats = useMemo(() => getActiveSeats(activePods), [activePods]);

  const placementBySeatId = useMemo(() => {
    const map = new Map<string, CoworkerPlacement>();
    for (const p of placements) map.set(p.seat.id, p);
    return map;
  }, [placements]);

  const placementByCoworkerId = useMemo(() => {
    const map = new Map<string, CoworkerPlacement>();
    for (const p of placements) map.set(p.coworker.id, p);
    return map;
  }, [placements]);

  const [phoneInHandIds, setPhoneInHandIds] = useState<Set<string>>(() => new Set());
  const handlePhoneInHandChange = useCallback((coworkerId: string, inHand: boolean) => {
    setPhoneInHandIds((prev) => {
      const has = prev.has(coworkerId);
      if (has === inHand) return prev;
      const next = new Set(prev);
      if (inHand) next.add(coworkerId);
      else next.delete(coworkerId);
      return next;
    });
  }, []);

  const { visitByVisitorId, activeHandoffCoworkers } = useMemo(() => {
    const visitMap = new Map<string, AgentVisitAssignment>();
    const hostSlotCount = new Map<string, number>();
    const activeSet = new Set<string>();
    const hosts = new Set<string>();

    const handoffs = stage.handoffs || [];
    for (const h of handoffs) {
      if (!ACTIVE_HANDOFF_STATES.has(h.state)) continue;
      activeSet.add(h.from);
      activeSet.add(h.to);

      const fromP = placementByCoworkerId.get(h.from);
      const toP = placementByCoworkerId.get(h.to);
      if (!fromP || !toP || fromP.seat.id === toP.seat.id) continue;
      if (fromP.coworker.state === "paused") continue;
      if ((activeCallCoworkerId === h.from && activeCallPhase !== "idle") || phoneInHandIds.has(h.from)) continue;
      if (h.from === coffeeRunId || h.to === coffeeRunId) continue;
      if (visitMap.has(h.from) || hosts.has(h.from) || visitMap.has(h.to)) continue;

      const slotIdx = hostSlotCount.get(h.to) ?? 0;
      hostSlotCount.set(h.to, slotIdx + 1);

      const startExit = getChairExitXZ(fromP.seat, activePods);
      const standPos = getVisitorStandXZ(toP.seat, activePods, slotIdx);
      const lookAtPos = getSeatWorldXZ(toP.seat);
      const pathTo = findStudioPath(startExit, standPos, activePods);

      visitMap.set(h.from, {
        targetCoworkerId: h.to,
        targetSeat: toP.seat,
        standPos,
        lookAtPos,
        pathTo,
        title: h.title,
        handoffId: h.id,
      });
      hosts.add(h.to);
    }

    return {
      visitByVisitorId: visitMap,
      activeHandoffCoworkers: activeSet,
    };
  }, [stage.handoffs, placementByCoworkerId, activePods, activeCallCoworkerId, activeCallPhase, phoneInHandIds, coffeeRunId]);

  const [physicallyAwayIds, setPhysicallyAwayIds] = useState<Set<string>>(() => new Set());
  const handleAwayChange = useCallback((coworkerId: string, away: boolean) => {
    setPhysicallyAwayIds((prev) => {
      const has = prev.has(coworkerId);
      if (has === away) return prev;
      const next = new Set(prev);
      if (away) next.add(coworkerId);
      else next.delete(coworkerId);
      return next;
    });
  }, []);

  const [conversingHostByVisitor, setConversingHostByVisitor] = useState<Map<string, string>>(
    () => new Map()
  );
  const handleConversingHostChange = useCallback((visitorId: string, hostId: string | null) => {
    setConversingHostByVisitor((prev) => {
      const existing = prev.get(visitorId) ?? null;
      if (existing === hostId) return prev;
      const next = new Map(prev);
      if (hostId) next.set(visitorId, hostId);
      else next.delete(visitorId);
      return next;
    });
  }, []);

  const arrivedVisitorPosByHostId = useMemo(() => {
    const out = new Map<string, [number, number]>();
    for (const [visitorId, hostId] of conversingHostByVisitor.entries()) {
      const visit = visitByVisitorId.get(visitorId);
      if (visit && visit.targetCoworkerId === hostId && !out.has(hostId)) {
        out.set(hostId, visit.standPos);
      }
    }
    return out;
  }, [conversingHostByVisitor, visitByVisitorId]);

  const awayCoworkerIds = useMemo(() => {
    const out = new Set<string>(visitByVisitorId.keys());
    for (const id of physicallyAwayIds) out.add(id);
    for (const id of arrivedVisitorPosByHostId.keys()) out.add(id);
    return out;
  }, [visitByVisitorId, physicallyAwayIds, arrivedVisitorPosByHostId]);

  const [freshCoffeeUntil, setFreshCoffeeUntil] = useState<Map<string, number>>(() => new Map());
  const markFreshCoffee = useCallback((id: string) => {
    const until = Date.now() + FRESH_COFFEE_MS;
    setFreshCoffeeUntil((prev) => new Map(prev).set(id, until));
    window.setTimeout(() => {
      setFreshCoffeeUntil((prev) => {
        if (prev.get(id) !== until) return prev;
        const next = new Map(prev);
        next.delete(id);
        return next;
      });
    }, FRESH_COFFEE_MS);
  }, []);

  useEffect(() => {
    if (deliveredCoffee) {
      markFreshCoffee(deliveredCoffee.coworkerId);
    }
  }, [deliveredCoffee, markFreshCoffee]);

  const handleCoffeeRunEnd = useCallback(
    (id: string, withCoffee: boolean) => {
      onCoffeeRunEnd(id);
      if (withCoffee) markFreshCoffee(id);
    },
    [onCoffeeRunEnd, markFreshCoffee]
  );

  const view = {
    placements,
    coffeeRunId,
    selectedCoworkerId,
    activeCallCoworkerId,
    activeHandoffCoworkers,
    awayCoworkerIds,
    freshCoffeeUntil,
  };
  const breakView = useRef(view);
  useEffect(() => {
    breakView.current = view;
  });
  useEffect(() => {
    const timer = window.setInterval(() => {
      const v = breakView.current;
      if (v.coffeeRunId !== null || Math.random() >= BREAK_CHANCE) return;
      const now = Date.now() / 1000;
      const idle = v.placements.map((p) => p.coworker).filter(
        (c) =>
          c.state === "idle" &&
          now - c.last_active >= IDLE_FOR_BREAK_S &&
          c.status_card?.light !== "waiting" &&
          c.status_card?.light !== "stuck" &&
          c.id !== v.selectedCoworkerId &&
          c.id !== v.activeCallCoworkerId &&
          !v.activeHandoffCoworkers.has(c.id) &&
          !v.awayCoworkerIds.has(c.id) &&
          !v.freshCoffeeUntil.has(c.id)
      );
      if (idle.length > 0) onCoffeeBreak(idle[Math.floor(Math.random() * idle.length)].id);
    }, BREAK_CHECK_MS);
    return () => window.clearInterval(timer);
  }, [onCoffeeBreak]);

  const followCoworkerId =
    navMode === "explore" &&
    coffeeRunId !== null &&
    coffeeRunId === selectedCoworkerId &&
    activeCallCoworkerId !== coffeeRunId
      ? coffeeRunId
      : null;

  const handoffArcs = useMemo(() => {
    return (stage.handoffs || [])
      .map((h) => {
        const fromP = placementByCoworkerId.get(h.from);
        const toP = placementByCoworkerId.get(h.to);
        if (!fromP || !toP || fromP.seat.id === toP.seat.id) return null;
        return {
          id: h.id,
          from: localToWorld(fromP.seat.deskPos, fromP.seat.yaw, fromP.seat.handoffLocal),
          to: localToWorld(toP.seat.deskPos, toP.seat.yaw, toP.seat.handoffLocal),
          active: ACTIVE_HANDOFF_STATES.has(h.state),
        };
      })
      .filter((x): x is NonNullable<typeof x> => x !== null);
  }, [stage.handoffs, placementByCoworkerId]);

  // Compute live service call fiber-optic pulses arcing from calling desks to Ops Bay racks!
  const serviceArcs = useMemo(() => {
    const seen = new Set<string>();
    const out: Array<{
      id: string;
      service: string;
      from: [number, number, number];
      to: [number, number, number];
      seed: number;
    }> = [];
    (stage.services || []).forEach((svc, idx) => {
      const key = `${svc.coworker}:${svc.service}`;
      if (seen.has(key) || out.length >= 8) return;
      const p = placementByCoworkerId.get(svc.coworker);
      if (!p) return;
      seen.add(key);
      const from = localToWorld(p.seat.deskPos, p.seat.yaw, [0, 1.38, -0.25]);
      const rackZ = -7.2 + ((idx * 1.15) % 5.6);
      const rackY = 1.15 + ((idx * 0.43) % 1.3);
      out.push({
        id: key,
        service: svc.service,
        from,
        to: [STUDIO_LANDMARKS.opsRackTarget[0], rackY, rackZ],
        seed: idx + 1,
      });
    });
    return out;
  }, [stage.services, placementByCoworkerId]);

  return (
    <StudioAssetProvider assetsUrl={stage.assets_url}>
      <LightingAndEffects atmosphere={atmosphere} />
      <StudioCompound
        stage={stage}
        momentum={momentum}
        atmosphere={atmosphere}
        activePods={activePods}
        activeSeats={activeSeats}
        placementBySeatId={placementBySeatId}
        awayCoworkerIds={awayCoworkerIds}
        activeCallCoworkerId={activeCallCoworkerId}
        activeCallPhase={activeCallPhase}
        phoneInHandIds={phoneInHandIds}
        freshCoffeeUntil={freshCoffeeUntil}
        vinylPlaying={vinylPlaying}
        bellRingSeq={bellRingSeq}
        onToggleVinyl={onToggleVinyl}
        onBrewEspresso={onBrewEspresso}
        onRingBell={onRingBell}
        onFocusWhiteboard={onFocusWhiteboard}
      />

      {/* Precision Apple Studio Displays & MacBook Pro 16" screens on every active workstation */}
      {activeSeats.map((seat) => {
        const p = placementBySeatId.get(seat.id);
        const cw = p?.coworker ?? null;
        const cwOnCall =
          cw !== null &&
          ((activeCallCoworkerId === cw.id && activeCallPhase !== "idle") ||
            phoneInHandIds.has(cw.id));
        return (
          <LiveWorkstationMonitors
            key={seat.id}
            seat={seat}
            coworker={cw}
            selected={cw !== null && selectedCoworkerId === cw.id}
            onCall={cwOnCall}
            isAway={cw !== null && awayCoworkerIds.has(cw.id)}
            onSelectCoworker={onSelectCoworker}
          />
        );
      })}

      {/* Expressive Pixar-editorial human coworkers + waypoint beacons for waiting/stuck */}
      {placements.map(({ coworker, seat }) => {
        const visitTarget = visitByVisitorId.get(coworker.id) ?? null;
        const targetName = visitTarget
          ? placementByCoworkerId.get(visitTarget.targetCoworkerId)?.coworker.name
          : undefined;
        const isCallTarget = activeCallCoworkerId === coworker.id;
        const urgentBeacon =
          coworker.status_card?.light === "stuck"
            ? "stuck"
            : coworker.status_card?.light === "waiting" || coworker.activity_kind === "waiting"
              ? "waiting"
              : null;
        return (
          <React.Fragment key={coworker.id}>
            <CoworkerAvatar
              coworker={coworker}
              seat={seat}
              activePods={activePods}
              selected={selectedCoworkerId === coworker.id}
              inActiveHandoff={activeHandoffCoworkers.has(coworker.id)}
              visitTarget={visitTarget}
              visitTargetName={targetName}
              incomingVisitorPos={arrivedVisitorPosByHostId.get(coworker.id) ?? null}
              callPhase={isCallTarget ? activeCallPhase : "idle"}
              callSpeaking={isCallTarget && activeCallSpeaking}
              onAwayChange={handleAwayChange}
              onConversingHostChange={handleConversingHostChange}
              onPhoneInHandChange={handlePhoneInHandChange}
              coffeeRun={coffeeRunId === coworker.id}
              onCoffeeRunEnd={handleCoffeeRunEnd}
              isFpv={navMode === "fpv"}
              onTurnCompleted={onTurnCompleted}
              onSelect={onSelectCoworker}
            />
            {urgentBeacon && selectedCoworkerId !== coworker.id && (
              <NeedsPersonBeacon position={seat.deskPos} urgent={urgentBeacon} />
            )}
          </React.Fragment>
        );
      })}

      {/* Glowing origami paper-plane handoff arcs soaring overhead */}
      {handoffArcs.map((arc) => (
        <PaperPlaneArc key={arc.id} id={arc.id} from={arc.from} to={arc.to} active={arc.active} />
      ))}

      {/* Live external service call pulses arcing into the Ops Bay telemetry racks */}
      {serviceArcs.map((arc) => (
        <ServicePulseArc
          key={arc.id}
          id={arc.id}
          service={arc.service}
          from={arc.from}
          to={arc.to}
          seed={arc.seed}
        />
      ))}

      {/* Autonomous A* Studio Companion ("Mochi") */}
      <StudioPet
        placements={placements}
        activePods={activePods}
        petPosRef={petPosRef}
        playerPoseRef={playerPoseRef}
        petSeq={petSeq}
        onPet={onPet}
      />

      {/* Autonomous Matic floor-cleaning robot + charging dock */}
      <MaticRobot
        activePods={activePods}
        maticPoseRef={maticPoseRef}
        playerPoseRef={playerPoseRef}
        petPosRef={petPosRef}
        cleanupTarget={maticCleanupTarget}
        interactSeq={maticInteractSeq}
        onInteract={onInteractMatic}
      />

      {/* First-Person carried steaming espresso mug when brewed from the Café */}
      <FirstPersonMug visible={navMode === "fpv" && carryingCoffee} playerPoseRef={playerPoseRef} />

      {/* Festive 3D confetti bursts on shipped turns, unblocks, and bell rings */}
      {celebrations.map((ev) => (
        <CelebrationBurst key={ev.id} position={ev.position} createdAt={ev.createdAt} />
      ))}

      {/* Spatial audio + proximity interaction scanner */}
      <StudioProximityAndAudioDriver
        placements={placements}
        awayCoworkerIds={awayCoworkerIds}
        navMode={navMode}
        selectedCoworkerId={selectedCoworkerId}
        carryingCoffee={carryingCoffee}
        vinylPlaying={vinylPlaying}
        playerPoseRef={playerPoseRef}
        petPosRef={petPosRef}
        maticPoseRef={maticPoseRef}
        onProximityChange={onProximityChange}
      />

      {/* Dual Explore + Walk-In FPV camera controller */}
      <CoworkerNavigation
        cameraGoal={cameraGoal}
        isOverview={isOverview}
        navMode={navMode}
        fpvTeleport={fpvTeleport}
        followCoworkerId={followCoworkerId}
        activePods={activePods}
        playerPoseRef={playerPoseRef}
        onWalkReleaseFocus={onWalkReleaseFocus}
        onPointerLockChange={onPointerLockChange}
        onZoneWalkChange={onZoneWalkChange}
        zoomRef={zoomRef}
      />
    </StudioAssetProvider>
  );
};

export const StudioScene = React.memo(function StudioScene(props: StudioSceneProps) {
  return (
    <Canvas
      shadows="percentage"
      dpr={[1, 1.5]}
      camera={{ fov: 44, near: 0.1, far: 100, position: ZONES.loft.cameraPos }}
      gl={{
        antialias: false, // EffectComposer already multisamples the scene.
        powerPreference: "high-performance",
        toneMapping: THREE.ACESFilmicToneMapping,
        toneMappingExposure: 1.0,
      }}
    >
      <Suspense fallback={null}>
        <StudioContent {...props} />
      </Suspense>
    </Canvas>
  );
});
