import React, { Suspense, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Canvas } from "@react-three/fiber";
import * as THREE from "three";
import {
  findStudioPath,
  getChairExitXZ,
  getSeatWorldXZ,
  getVisitorStandXZ,
} from "../data/pathfinding";
import {
  ZONES,
  assignCoworkersToSeats,
  getActivePodIds,
  getActiveSeats,
  localToWorld,
  type CoworkerPlacement,
} from "../data/seats";
import type { AgentVisitAssignment, CameraGoal, StageResponse } from "../types";
import { StudioAssetProvider } from "./AssetKit";
import { CoworkerAvatar } from "./CoworkerAvatar";
import { CoworkerNavigation } from "./CoworkerNavigation";
import type { PhoneCallVisualPhase } from "./DeskPhone";
import { LightingAndEffects } from "./LightingAndEffects";
import { LiveWorkstationMonitors } from "./LiveMonitor";
import { PaperPlaneArc } from "./PaperPlaneArc";
import { StudioCompound } from "./StudioCompound";

export interface StudioSceneProps {
  stage: StageResponse;
  selectedCoworkerId: string | null;
  activeCallCoworkerId?: string | null;
  activeCallPhase?: PhoneCallVisualPhase;
  activeCallSpeaking?: boolean;
  cameraGoal: CameraGoal;
  isOverview: boolean;
  /** Coworker on a coffee run (the Coffee button or an idle break), until `onCoffeeRunEnd`. */
  coffeeRunId: string | null;
  onCoffeeRunEnd: (id: string) => void;
  /** Sends an idle coworker on a coffee break; App ignores it while a run is on. */
  onCoffeeBreak: (id: string) => void;
  onSelectCoworker: (id: string) => void;
  onWalkReleaseFocus: () => void;
  zoomRef: React.RefObject<((distanceFactor: number) => void) | null>;
}

// Idle coffee breaks: every BREAK_CHECK_MS, with chance BREAK_CHANCE, one coworker idle for at
// least IDLE_FOR_BREAK_S goes for a coffee.
const BREAK_CHECK_MS = 15_000;
const BREAK_CHANCE = 0.12;
const IDLE_FOR_BREAK_S = 600;
// A coffee brought back from the café steams on the desk this long.
const FRESH_COFFEE_MS = 5 * 60_000;

// Non-terminal delegation/mention states emitted by /api/stage (see internal/tahoma/stage.go).
const ACTIVE_HANDOFF_STATES = new Set([
  "asked",
  "answering",
  "delegated",
  "answered",
]);

const StudioContent: React.FC<StudioSceneProps> = ({
  stage,
  selectedCoworkerId,
  activeCallCoworkerId,
  activeCallPhase = "idle",
  activeCallSpeaking = false,
  cameraGoal,
  isOverview,
  coffeeRunId,
  onCoffeeRunEnd,
  onCoffeeBreak,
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

  // Track which coworkers currently hold their smartphone in hand (hides the resting desk phone
  // and keeps the coworker seated until they finish setting the phone down).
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

  // Compute desk-to-desk walking visits whenever Agent A asks or tags Agent B!
  // Prevents circular chasing (a coworker currently hosting a visitor stays seated to host them).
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
      // Only let a non-paused coworker walk over, never walk away during an active phone call,
      // and never create a two-way chase loop
      if (fromP.coworker.state === "paused") continue;
      if ((activeCallCoworkerId === h.from && activeCallPhase !== "idle") || phoneInHandIds.has(h.from)) continue;
      // A coworker on a coffee run neither leaves it for a visit nor gets visited at an empty desk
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

  // Track avatars physically away from their chair (including walking_back & sitting_down)
  // so an unattended desk never resumes typing until the coworker sits back down.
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

  // Track which visitors have physically arrived beside their host (`locoState === "conversing"`)
  // so seated hosts stay focused down on their laptop/monitors until the teammate actually arrives!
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

  // Coworker id → when the coffee on their desk goes cold (Date.now() ms)
  const [freshCoffeeUntil, setFreshCoffeeUntil] = useState<Map<string, number>>(() => new Map());
  // Stable, as CoworkerAvatar's unmount cleanup is keyed on it
  const handleCoffeeRunEnd = useCallback(
    (id: string, withCoffee: boolean) => {
      onCoffeeRunEnd(id);
      if (!withCoffee) return;
      const until = Date.now() + FRESH_COFFEE_MS;
      setFreshCoffeeUntil((prev) => new Map(prev).set(id, until));
      window.setTimeout(() => {
        setFreshCoffeeUntil((prev) => {
          // A newer coffee keeps its own time
          if (prev.get(id) !== until) return prev;
          const next = new Map(prev);
          next.delete(id);
          return next;
        });
      }, FRESH_COFFEE_MS);
    },
    [onCoffeeRunEnd]
  );

  // A break goes to an idle coworker with a seat (only they have an avatar to report the run's
  // end) who isn't selected, on a call, in a handoff, away from the desk, waiting on a person, or
  // holding a fresh coffee. The timer reads this render's view.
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

  // The camera follows the selected coworker's coffee run, but a call with them takes the camera
  const followCoworkerId =
    coffeeRunId !== null && coffeeRunId === selectedCoworkerId && activeCallCoworkerId !== coffeeRunId
      ? coffeeRunId
      : null;

  // Compute world-space handoff endpoints for subtle overhead paper-plane arcs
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

  return (
    <StudioAssetProvider assetsUrl={stage.assets_url}>
      <LightingAndEffects />
      <StudioCompound
        activePods={activePods}
        activeSeats={activeSeats}
        placementBySeatId={placementBySeatId}
        awayCoworkerIds={awayCoworkerIds}
        activeCallCoworkerId={activeCallCoworkerId}
        activeCallPhase={activeCallPhase}
        phoneInHandIds={phoneInHandIds}
        freshCoffeeUntil={freshCoffeeUntil}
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

      {/* Expressive Pixar-editorial human coworkers with 10-finger typing, phone pickup & walking! */}
      {placements.map(({ coworker, seat }) => {
        const visitTarget = visitByVisitorId.get(coworker.id) ?? null;
        const targetName = visitTarget
          ? placementByCoworkerId.get(visitTarget.targetCoworkerId)?.coworker.name
          : undefined;
        const isCallTarget = activeCallCoworkerId === coworker.id;
        return (
          <CoworkerAvatar
            key={coworker.id}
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
            onSelect={onSelectCoworker}
          />
        );
      })}

      {/* Glowing origami paper-plane handoff arcs soaring overhead */}
      {handoffArcs.map((arc) => (
        <PaperPlaneArc
          key={arc.id}
          id={arc.id}
          from={arc.from}
          to={arc.to}
          active={arc.active}
        />
      ))}

      {/* Smooth eye-level walking & over-the-shoulder camera controller */}
      <CoworkerNavigation
        cameraGoal={cameraGoal}
        isOverview={isOverview}
        followCoworkerId={followCoworkerId}
        activePods={activePods}
        onWalkReleaseFocus={onWalkReleaseFocus}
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
