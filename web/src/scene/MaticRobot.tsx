import React, { useMemo, useRef } from "react";
import { useFrame } from "@react-three/fiber";
import * as THREE from "three";
import { findStudioPath } from "../data/pathfinding";
import { clampWalkPoint, getFloorSurface, getZoneAtPoint, STUDIO_LANDMARKS } from "../data/seats";
import type { PlayerPose } from "../types";
import { OptionalGLBProp, RoundedBox } from "./AssetKit";

const MATIC_CLEARANCE = 0.36;

export interface MaticPose {
  x: number;
  z: number;
  mode: "vacuuming" | "mopping" | "confetti" | "dodging" | "docked";
  zoneLabel: string;
}

/** Studio floor cleaning route waypoints across all four architectural wings. */
const CLEANING_ROUTE: Array<[number, number]> = [
  [-5.6, 5.2], // Loft south oak boulevard
  [-4.6, 1.6], // Loft central aisle (near whiteboard)
  [-3.8, 5.4], // Loft east-south aisle
  [-7.2, -1.2], // Loft-Café transition
  [-10.4, -4.4], // Café espresso & bistro floor
  [-9.8, -6.9], // Café bar front
  [2.5, 3.6], // Approaching Conservatory doorway
  [5.8, 4.4], // Conservatory travertine walkway
  [9.4, 6.2], // Conservatory sunlit garden floor
  [9.6, 1.2], // Conservatory north glass aisle
  [2.5, -4.2], // Approaching Ops Bay doorway
  [5.8, -4.6], // Ops Bay slate corridor
  [9.5, -5.8], // Ops Bay center aisle
  [-6.45, -8.02], // Return near charging dock
];

function angleDiff(from: number, to: number): number {
  let d = (to - from) % (Math.PI * 2);
  if (d > Math.PI) d -= Math.PI * 2;
  if (d < -Math.PI) d += Math.PI * 2;
  return d;
}

const ZONE_LABELS = {
  loft: "Loft oak floor",
  cafe: "Café floorboards",
  conservatory: "Conservatory travertine",
  ops: "Ops Bay slate",
} as const;

/** Low-profile minimalist white Matic charging dock pad against the studio wall. */
export const MaticChargingDock: React.FC<{
  position?: [number, number, number];
  charging?: boolean;
}> = ({ position = STUDIO_LANDMARKS.maticDock, charging = false }) => (
  <group position={position}>
    {/* Slim matte-white low-profile docking plate */}
    <RoundedBox args={[0.42, 0.022, 0.34]} radius={0.008} position={[0, 0.011, 0.08]} castShadow receiveShadow>
      <meshPhysicalMaterial color="#ecebe6" roughness={0.38} clearcoat={0.18} />
    </RoundedBox>
    {/* Subtle rear magnetic contact backstop */}
    <RoundedBox args={[0.38, 0.14, 0.055]} radius={0.014} position={[0, 0.075, -0.07]} castShadow receiveShadow>
      <meshPhysicalMaterial color="#f2f1ec" roughness={0.34} clearcoat={0.22} />
    </RoundedBox>
    {/* Dual brushed-brass charging contact pads */}
    {[-0.07, 0.07].map((cx) => (
      <mesh key={cx} position={[cx, 0.068, -0.041]}>
        <boxGeometry args={[0.032, 0.014, 0.004]} />
        <meshStandardMaterial color="#cfa95a" metalness={0.9} roughness={0.2} />
      </mesh>
    ))}
    {/* Subtle dock alignment LED */}
    <mesh position={[0, 0.125, -0.04]}>
      <sphereGeometry args={[0.007, 10, 10]} />
      <meshStandardMaterial
        color={charging ? "#6ef0aa" : "#8fd8ff"}
        emissive={charging ? "#6ef0aa" : "#6cc6ff"}
        emissiveIntensity={charging ? 2.4 : 1.1}
        toneMapped={false}
      />
    </mesh>
  </group>
);

/**
 * Iconic upright matte-white Matic floor-cleaning robot fallback (when Tripo3D `matic_robot.glb`
 * is absent): rounded sculptural body, articulated front mop/vacuum deck with spinning roller,
 * 5 angled RGB-IR camera lenses, large side drive wheels, and friendly brow status LED bar.
 */
const SculptedMaticBody: React.FC<{
  rollerRef: React.RefObject<THREE.Mesh | null>;
  wheelLRef: React.RefObject<THREE.Mesh | null>;
  wheelRRef: React.RefObject<THREE.Mesh | null>;
  ledMatRef: React.RefObject<THREE.MeshStandardMaterial | null>;
  visionMatRef: React.RefObject<THREE.MeshBasicMaterial | null>;
}> = ({ rollerRef, wheelLRef, wheelRRef, ledMatRef, visionMatRef }) => (
  <group>
    {/* Articulated forward cleaning head deck (+Z front) */}
    <group position={[0, 0.048, 0.185]}>
      <RoundedBox args={[0.31, 0.078, 0.135]} radius={0.018} smoothness={3} castShadow receiveShadow>
        <meshPhysicalMaterial color="#f3f2ed" roughness={0.34} clearcoat={0.25} />
      </RoundedBox>
      {/* Matte charcoal soft bumper skirt */}
      <RoundedBox args={[0.32, 0.022, 0.142]} radius={0.008} position={[0, -0.026, 0.002]}>
        <meshStandardMaterial color="#2c3138" roughness={0.78} />
      </RoundedBox>
      {/* Spinning sage/white microfiber mop & vacuum roller */}
      <mesh
        ref={rollerRef}
        position={[0, -0.028, 0.012]}
        rotation={[0, 0, Math.PI / 2]}
        castShadow
      >
        <cylinderGeometry args={[0.024, 0.024, 0.265, 16]} />
        <meshStandardMaterial color="#6e9e86" roughness={0.85} />
      </mesh>
      {/* Subtle forward low-light RGB-IR vision sweep glow on the floor */}
      <mesh position={[0, -0.042, 0.24]} rotation={[-Math.PI / 2, 0, 0]}>
        <circleGeometry args={[0.26, 20, Math.PI * 0.18, Math.PI * 0.64]} />
        <meshBasicMaterial
          ref={visionMatRef}
          color="#82e6d0"
          transparent
          opacity={0.14}
          depthWrite={false}
          blending={THREE.AdditiveBlending}
          toneMapped={false}
        />
      </mesh>
    </group>

    {/* Signature upright sculptural matte-white Matic main chassis */}
    <RoundedBox
      args={[0.285, 0.225, 0.305]}
      radius={0.046}
      smoothness={4}
      position={[0, 0.158, -0.02]}
      castShadow
      receiveShadow
    >
      <meshPhysicalMaterial
        color="#f5f4ef"
        roughness={0.32}
        metalness={0.04}
        clearcoat={0.28}
        clearcoatRoughness={0.26}
      />
    </RoundedBox>

    {/* Recessed top water-tank / HEPA lid seam & subtle gray accent collar */}
    <RoundedBox
      args={[0.22, 0.014, 0.215]}
      radius={0.006}
      position={[0, 0.272, -0.03]}
      receiveShadow
    >
      <meshStandardMaterial color="#e4e3dd" roughness={0.44} />
    </RoundedBox>
    {/* Rear translucent smoked HEPA bay accent */}
    <RoundedBox
      args={[0.21, 0.135, 0.022]}
      radius={0.01}
      position={[0, 0.155, -0.172]}
      castShadow
    >
      <meshPhysicalMaterial color="#3c444d" roughness={0.26} metalness={0.15} clearcoat={0.5} />
    </RoundedBox>

    {/* Dark glass panoramic front camera visor housing the 5 angled RGB-IR lenses */}
    <RoundedBox
      args={[0.23, 0.056, 0.022]}
      radius={0.014}
      position={[0, 0.195, 0.128]}
    >
      <meshPhysicalMaterial color="#11151b" roughness={0.1} metalness={0.2} clearcoat={0.9} />
    </RoundedBox>
    {/* 3 front-facing & angled 45° stereo camera lens rings + 2 side-corner lenses */}
    {[
      [-0.068, 0.195, 0.14, 0.22],
      [0.0, 0.195, 0.141, 0],
      [0.068, 0.195, 0.14, -0.22],
    ].map(([lx, ly, lz, ry], i) => (
      <group key={i} position={[lx, ly, lz]} rotation={[0, ry, 0]}>
        <mesh rotation={[Math.PI / 2, 0, 0]}>
          <cylinderGeometry args={[0.015, 0.015, 0.006, 16]} />
          <meshStandardMaterial color="#4a5564" metalness={0.85} roughness={0.22} />
        </mesh>
        <mesh position={[0, 0, 0.0035]} rotation={[Math.PI / 2, 0, 0]}>
          <cylinderGeometry args={[0.01, 0.01, 0.002, 14]} />
          <meshPhysicalMaterial color="#0b1826" roughness={0.05} clearcoat={1} />
        </mesh>
      </group>
    ))}
    {/* Side 45° peripheral RGB-IR cameras */}
    {[-1, 1].map((side) => (
      <mesh
        key={side}
        position={[side * 0.142, 0.192, 0.068]}
        rotation={[0, 0, Math.PI / 2]}
      >
        <cylinderGeometry args={[0.013, 0.013, 0.008, 14]} />
        <meshStandardMaterial color="#1b222c" metalness={0.6} roughness={0.2} />
      </mesh>
    ))}

    {/* Friendly glowing brow LED status bar */}
    <RoundedBox args={[0.14, 0.01, 0.008]} radius={0.004} position={[0, 0.238, 0.132]}>
      <meshStandardMaterial
        ref={ledMatRef}
        color="#82f2d2"
        emissive="#64e6c0"
        emissiveIntensity={2.0}
        toneMapped={false}
      />
    </RoundedBox>

    {/* Large independent side drive wheels with dark rubber tread & brushed hubcaps */}
    {[-1, 1].map((side) => (
      <group key={side} position={[side * 0.156, 0.088, -0.02]}>
        <mesh
          ref={side < 0 ? wheelLRef : wheelRRef}
          rotation={[0, 0, Math.PI / 2]}
          castShadow
        >
          <cylinderGeometry args={[0.086, 0.086, 0.036, 22]} />
          <meshStandardMaterial color="#252930" roughness={0.78} metalness={0.12} />
        </mesh>
        <mesh
          position={[side * 0.019, 0, 0]}
          rotation={[0, 0, Math.PI / 2]}
        >
          <cylinderGeometry args={[0.048, 0.048, 0.006, 18]} />
          <meshStandardMaterial color="#d4d7dc" metalness={0.76} roughness={0.26} />
        </mesh>
      </group>
    ))}
  </group>
);

export interface MaticRobotProps {
  activePods: Set<string>;
  maticPoseRef: React.MutableRefObject<MaticPose>;
  playerPoseRef: React.MutableRefObject<PlayerPose>;
  petPosRef: React.MutableRefObject<[number, number]>;
  /** Optional world spot where confetti/celebration just fell — Matic eagerly rolls over to clean it! */
  cleanupTarget?: { x: number; z: number; seq: number } | null;
  /** Incremented when user greets / dispatches Matic via click or [E]. */
  interactSeq: number;
  onInteract: () => void;
}

/**
 * Autonomous Matic floor-cleaning robot gliding smoothly across all 4 studio zones via A*,
 * vacuuming oak & mopping travertine/slate, politely yielding to you or Mochi via its 5-camera
 * obstacle vision, cleaning up celebration confetti, and docking to recharge!
 */
export const MaticRobot: React.FC<MaticRobotProps> = ({
  activePods,
  maticPoseRef,
  playerPoseRef,
  petPosRef,
  cleanupTarget = null,
  interactSeq,
  onInteract,
}) => {
  const rootRef = useRef<THREE.Group>(null);
  const bodyRef = useRef<THREE.Group>(null);
  const rollerRef = useRef<THREE.Mesh | null>(null);
  const wheelLRef = useRef<THREE.Mesh | null>(null);
  const wheelRRef = useRef<THREE.Mesh | null>(null);
  const ledMatRef = useRef<THREE.MeshStandardMaterial | null>(null);
  const visionMatRef = useRef<THREE.MeshBasicMaterial | null>(null);
  const sparklesRef = useRef<THREE.InstancedMesh>(null);

  const sparkleCount = 12;
  const dummy = useMemo(() => new THREE.Object3D(), []);
  const trailRef = useRef<Array<{ x: number; z: number; bornAt: number }>>(
    Array.from({ length: sparkleCount }, () => ({ x: 0, z: -99, bornAt: -99 }))
  );
  const trailCursorRef = useRef(0);
  const lastSparkleAtRef = useRef(0);

  const stateRef = useRef({
    x: -4.85,
    z: 1.95,
    yaw: -0.25,
    routeIdx: 0,
    waypoints: [] as Array<[number, number]>,
    wpIndex: 0,
    dwellLeft: 0.2,
    docked: false,
    cleaningConfetti: false,
    lastCleanupSeq: 0,
    lastInteractSeq: interactSeq,
    happyT: 99,
  });

  const activePodsRef = useRef(activePods);
  activePodsRef.current = activePods;

  useFrame(({ clock }, delta) => {
    const dt = Math.min(delta, 0.05);
    const s = stateRef.current;
    const t = clock.elapsedTime;

    // React to fresh celebration confetti: roll over to a clear spot beside it to clean it up!
    if (cleanupTarget && cleanupTarget.seq !== s.lastCleanupSeq) {
      s.lastCleanupSeq = cleanupTarget.seq;
      s.docked = false;
      s.cleaningConfetti = true;
      s.dwellLeft = 0;
      const goal = clampWalkPoint(
        cleanupTarget.x,
        cleanupTarget.z,
        activePodsRef.current,
        MATIC_CLEARANCE
      );
      s.waypoints = findStudioPath([s.x, s.z], goal, activePodsRef.current);
      s.wpIndex = s.waypoints.length > 1 ? 1 : 0;
    }

    // React to user high-five / dispatch
    if (interactSeq !== s.lastInteractSeq) {
      s.lastInteractSeq = interactSeq;
      s.happyT = 0;
      s.docked = false;
      s.cleaningConfetti = false;
      s.routeIdx = (s.routeIdx + 1) % CLEANING_ROUTE.length;
      const rawGoal = CLEANING_ROUTE[s.routeIdx];
      const goal = clampWalkPoint(rawGoal[0], rawGoal[1], activePodsRef.current, MATIC_CLEARANCE);
      s.waypoints = findStudioPath([s.x, s.z], goal, activePodsRef.current);
      s.wpIndex = s.waypoints.length > 1 ? 1 : 0;
    }
    s.happyT += dt;

    // Check 5-camera vision obstacle yielding (player or Mochi directly in front)
    const fwdX = Math.sin(s.yaw);
    const fwdZ = Math.cos(s.yaw);
    const isAhead = (ox: number, oz: number, radius: number) => {
      const dx = ox - s.x;
      const dz = oz - s.z;
      const d = Math.hypot(dx, dz);
      if (d > radius || d < 0.05) return false;
      const dot = (dx * fwdX + dz * fwdZ) / d;
      return dot > 0.42;
    };
    const yielding =
      !s.docked &&
      (isAhead(playerPoseRef.current.x, playerPoseRef.current.z, 1.05) ||
        isAhead(petPosRef.current[0], petPosRef.current[1], 0.85));

    let moving = false;
    let stepDist = 0;

    if (yielding) {
      // Politely pause and angle cameras slightly while waiting
      moving = false;
    } else if (s.wpIndex < s.waypoints.length) {
      const wp = s.waypoints[s.wpIndex];
      const dx = wp[0] - s.x;
      const dz = wp[1] - s.z;
      const d = Math.hypot(dx, dz);
      const speed = s.cleaningConfetti ? 0.96 : 0.72; // smooth calm Matic glide!
      const step = speed * dt;
      if (d <= step + 0.05) {
        s.x = wp[0];
        s.z = wp[1];
        s.wpIndex++;
        if (s.wpIndex >= s.waypoints.length) {
          const nearDock =
            Math.hypot(s.x - STUDIO_LANDMARKS.maticDock[0], s.z - STUDIO_LANDMARKS.maticDock[2]) < 0.9;
          s.docked = nearDock;
          s.dwellLeft = nearDock ? 8.0 : s.cleaningConfetti ? 3.5 : 1.8;
          s.cleaningConfetti = false;
        }
      } else {
        const targetYaw = Math.atan2(dx, dz);
        const turnDelta = angleDiff(s.yaw, targetYaw);
        s.yaw += turnDelta * Math.min(1, dt * 5.8);
        // Smooth turn-before-accelerate so Matic pivots gracefully like real independent wheels
        if (Math.abs(turnDelta) < 0.65) {
          s.x += (dx / d) * step;
          s.z += (dz / d) * step;
          stepDist = step;
        }
      }
      moving = true;
    } else {
      s.dwellLeft -= dt;
      if (s.docked) {
        // Align neatly facing +Z away from north wall dock
        s.yaw += angleDiff(s.yaw, 0) * Math.min(1, dt * 4);
      }
      if (s.dwellLeft <= 0) {
        s.docked = false;
        s.routeIdx = (s.routeIdx + 1) % CLEANING_ROUTE.length;
        const rawGoal = CLEANING_ROUTE[s.routeIdx];
        const goal = clampWalkPoint(rawGoal[0], rawGoal[1], activePodsRef.current, MATIC_CLEARANCE);
        s.waypoints = findStudioPath([s.x, s.z], goal, activePodsRef.current);
        s.wpIndex = s.waypoints.length > 1 ? 1 : 0;
      }
    }

    const surface = getFloorSurface(s.x, s.z);
    const zone = getZoneAtPoint(s.x, s.z);
    const mode: MaticPose["mode"] = s.docked
      ? "docked"
      : yielding
        ? "dodging"
        : s.cleaningConfetti
          ? "confetti"
          : surface === "oak"
            ? "vacuuming"
            : "mopping";

    maticPoseRef.current.x = s.x;
    maticPoseRef.current.z = s.z;
    maticPoseRef.current.mode = mode;
    maticPoseRef.current.zoneLabel = ZONE_LABELS[zone];

    if (rootRef.current) {
      rootRef.current.position.set(s.x, 0, s.z);
      rootRef.current.rotation.set(0, s.yaw, 0);
    }

    // Playful wiggle when greeted by user!
    if (bodyRef.current) {
      if (s.happyT < 1.1) {
        const w = Math.sin(s.happyT * 18) * Math.exp(-s.happyT * 2.5);
        bodyRef.current.rotation.y = w * 0.28;
        bodyRef.current.position.y = Math.abs(w) * 0.018;
      } else {
        bodyRef.current.rotation.y = 0;
        bodyRef.current.position.y = 0;
      }
    }

    // Spin wheels & front cleaning roller proportionally
    if (wheelLRef.current && wheelRRef.current) {
      const wheelSpin = stepDist / 0.086;
      wheelLRef.current.rotation.x += wheelSpin;
      wheelRRef.current.rotation.x += wheelSpin;
    }
    if (rollerRef.current && moving && !s.docked) {
      rollerRef.current.rotation.x -= dt * 11.5;
    }

    // Update brow LED color based on live robot state
    if (ledMatRef.current) {
      if (s.happyT < 1.2) {
        ledMatRef.current.emissive.set("#9ef5a8");
        ledMatRef.current.emissiveIntensity = 3.2;
      } else if (yielding) {
        ledMatRef.current.emissive.set("#f2c252");
        ledMatRef.current.emissiveIntensity = 2.4 + Math.sin(t * 10) * 0.6;
      } else if (s.docked) {
        ledMatRef.current.emissive.set("#72e89d");
        ledMatRef.current.emissiveIntensity = 1.4 + Math.sin(t * 2.5) * 0.6;
      } else if (s.cleaningConfetti) {
        ledMatRef.current.emissive.set("#ffd972");
        ledMatRef.current.emissiveIntensity = 2.6;
      } else {
        ledMatRef.current.emissive.set(surface === "oak" ? "#6ce4c4" : "#74c8ff");
        ledMatRef.current.emissiveIntensity = 2.0;
      }
    }

    if (visionMatRef.current) {
      visionMatRef.current.opacity = s.docked ? 0.0 : yielding ? 0.22 : 0.12 + Math.sin(t * 3.2) * 0.03;
      visionMatRef.current.color.set(yielding ? "#f2c252" : surface === "oak" ? "#7ae6cc" : "#7ad0ff");
    }

    // Drop subtle fresh-cleaned floor sparkle glints behind Matic while actively cleaning
    if (moving && stepDist > 0.002 && t - lastSparkleAtRef.current > 0.26) {
      lastSparkleAtRef.current = t;
      const slot = trailRef.current[trailCursorRef.current];
      trailCursorRef.current = (trailCursorRef.current + 1) % sparkleCount;
      slot.x = s.x - fwdX * 0.16 + (Math.random() - 0.5) * 0.2;
      slot.z = s.z - fwdZ * 0.16 + (Math.random() - 0.5) * 0.2;
      slot.bornAt = t;
    }

    if (sparklesRef.current) {
      for (let i = 0; i < sparkleCount; i++) {
        const sp = trailRef.current[i];
        const age = t - sp.bornAt;
        if (age < 0 || age > 2.2) {
          dummy.position.set(0, -10, 0);
          dummy.scale.setScalar(0.001);
        } else {
          const u = age / 2.2;
          const sc = Math.sin(u * Math.PI) * 0.022;
          dummy.position.set(sp.x, 0.02 + u * 0.08, sp.z);
          dummy.rotation.set(0, t * 2 + i, Math.PI / 4);
          dummy.scale.setScalar(sc);
        }
        dummy.updateMatrix();
        sparklesRef.current.setMatrixAt(i, dummy.matrix);
      }
      sparklesRef.current.instanceMatrix.needsUpdate = true;
    }
  });

  return (
    <>
      <MaticChargingDock charging={maticPoseRef.current.mode === "docked"} />

      <group
        ref={rootRef}
        position={[-4.85, 0, 1.95]}
        onClick={(e) => {
          e.stopPropagation();
          onInteract();
        }}
        onPointerOver={(e) => {
          e.stopPropagation();
          document.body.style.cursor = "pointer";
        }}
        onPointerOut={() => {
          document.body.style.cursor = "";
        }}
      >
        <group ref={bodyRef}>
          <OptionalGLBProp
            name={["matic_robot", "matic"]}
            targetHeight={0.28}
            fallback={
              <SculptedMaticBody
                rollerRef={rollerRef}
                wheelLRef={wheelLRef}
                wheelRRef={wheelRRef}
                ledMatRef={ledMatRef}
                visionMatRef={visionMatRef}
              />
            }
          />
        </group>

        {/* Generous click hitbox */}
        <mesh position={[0, 0.16, 0.04]} visible={false}>
          <cylinderGeometry args={[0.26, 0.26, 0.34, 8]} />
          <meshBasicMaterial transparent opacity={0} />
        </mesh>
      </group>

      {/* Subtle clean-floor sparkle glints trailing behind Matic */}
      <instancedMesh ref={sparklesRef} args={[undefined, undefined, sparkleCount]}>
        <octahedronGeometry args={[1, 0]} />
        <meshBasicMaterial
          color="#ccf7eb"
          transparent
          opacity={0.78}
          depthWrite={false}
          toneMapped={false}
        />
      </instancedMesh>
    </>
  );
};
