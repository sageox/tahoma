import React, { useMemo, useRef } from "react";
import { useFrame } from "@react-three/fiber";
import * as THREE from "three";
import { findStudioPath, getVisitorStandXZ } from "../data/pathfinding";
import type { CoworkerPlacement } from "../data/seats";
import type { PlayerPose } from "../types";
import { OptionalGLBProp } from "./AssetKit";

const LOUNGE_SPOTS: Array<[number, number]> = [
  [8.8, 5.8], // Conservatory sunbeam
  [6.1, 3.8], // Conservatory garden walkway
  [-8.6, 5.6], // Loft south-west lounge rug
  [-5.2, 1.4], // Loft central oak boulevard
  [-9.6, -6.9], // Café espresso warm nook
];

function angleDiff(from: number, to: number): number {
  let d = (to - from) % (Math.PI * 2);
  if (d > Math.PI) d -= Math.PI * 2;
  if (d < -Math.PI) d += Math.PI * 2;
  return d;
}

/** Articulated Pixar-editorial Shiba Inu fallback when Tripo3D `studio_pet.glb` isn't loaded. */
const SculptedStudioShiba: React.FC<{
  tailRef: React.RefObject<THREE.Group | null>;
  legsRef: React.RefObject<Array<THREE.Mesh | null>>;
  headRef: React.RefObject<THREE.Group | null>;
}> = ({ tailRef, legsRef, headRef }) => {
  const coat = "#d48b48";
  const cream = "#f4e6d2";
  const dark = "#1d1a18";
  return (
    <group>
      {/* Plump Shiba torso */}
      <mesh position={[0, 0.28, 0]} rotation={[Math.PI / 2, 0, 0]} castShadow receiveShadow>
        <capsuleGeometry args={[0.115, 0.26, 8, 14]} />
        <meshStandardMaterial color={coat} roughness={0.78} />
      </mesh>
      {/* Cream chest fluff */}
      <mesh position={[0, 0.26, 0.14]} castShadow>
        <sphereGeometry args={[0.105, 12, 10]} />
        <meshStandardMaterial color={cream} roughness={0.82} />
      </mesh>
      {/* Sage studio collar + gleaming brass tag */}
      <mesh position={[0, 0.34, 0.175]} rotation={[0.55, 0, 0]} castShadow>
        <torusGeometry args={[0.088, 0.014, 8, 18]} />
        <meshStandardMaterial color="#6da677" roughness={0.55} />
      </mesh>
      <mesh position={[0, 0.27, 0.255]}>
        <sphereGeometry args={[0.016, 10, 10]} />
        <meshStandardMaterial color="#e6bf62" metalness={0.88} roughness={0.2} />
      </mesh>

      {/* Expressive head group */}
      <group ref={headRef} position={[0, 0.43, 0.21]}>
        <mesh castShadow>
          <sphereGeometry args={[0.115, 16, 14]} />
          <meshStandardMaterial color={coat} roughness={0.78} />
        </mesh>
        {/* Cream cheeks & snout */}
        <mesh position={[0, -0.025, 0.075]} castShadow>
          <sphereGeometry args={[0.068, 12, 10]} />
          <meshStandardMaterial color={cream} roughness={0.82} />
        </mesh>
        {/* Cute dark button nose */}
        <mesh position={[0, -0.01, 0.138]}>
          <sphereGeometry args={[0.017, 10, 8]} />
          <meshStandardMaterial color={dark} roughness={0.3} />
        </mesh>
        {/* Glossy friendly eyes */}
        {[-0.044, 0.044].map((ex, i) => (
          <mesh key={i} position={[ex, 0.022, 0.098]}>
            <sphereGeometry args={[0.015, 10, 8]} />
            <meshPhysicalMaterial color={dark} roughness={0.1} clearcoat={1} />
          </mesh>
        ))}
        {/* Pointy upright ears */}
        {[-1, 1].map((side) => (
          <group key={side} position={[side * 0.068, 0.095, -0.01]} rotation={[0.15, 0, -side * 0.24]}>
            <mesh castShadow>
              <coneGeometry args={[0.038, 0.088, 6]} />
              <meshStandardMaterial color={coat} roughness={0.78} />
            </mesh>
            <mesh position={[0, -0.004, 0.014]} scale={[0.58, 0.68, 0.5]}>
              <coneGeometry args={[0.034, 0.075, 6]} />
              <meshStandardMaterial color="#f0c8b8" roughness={0.75} />
            </mesh>
          </group>
        ))}
      </group>

      {/* Curled wagging Shiba tail */}
      <group ref={tailRef} position={[0, 0.35, -0.2]}>
        <mesh position={[0, 0.06, -0.04]} rotation={[-0.65, 0, 0]} castShadow>
          <torusGeometry args={[0.065, 0.026, 8, 16, Math.PI * 1.28]} />
          <meshStandardMaterial color={coat} roughness={0.78} />
        </mesh>
      </group>

      {/* 4 nimble trotting legs */}
      {[
        [-0.068, 0.11, 0.12],
        [0.068, 0.11, 0.12],
        [-0.068, 0.11, -0.12],
        [0.068, 0.11, -0.12],
      ].map(([lx, ly, lz], i) => (
        <mesh
          key={i}
          ref={(el) => {
            if (legsRef.current) legsRef.current[i] = el;
          }}
          position={[lx, ly, lz]}
          castShadow
        >
          <capsuleGeometry args={[0.026, 0.14, 6, 8]} />
          <meshStandardMaterial color={i < 2 ? cream : coat} roughness={0.78} />
        </mesh>
      ))}
    </group>
  );
};

export interface StudioPetProps {
  placements: CoworkerPlacement[];
  activePods: Set<string>;
  petPosRef: React.MutableRefObject<[number, number]>;
  playerPoseRef: React.MutableRefObject<PlayerPose>;
  petSeq: number;
  onPet: () => void;
}

/**
 * Autonomous Studio Companion ("Mochi") wandering the 28m × 18m loft via A* pathfinding:
 * visits the busiest coworker, naps in Conservatory sunbeams, and happily greets & hops when petted!
 */
export const StudioPet: React.FC<StudioPetProps> = ({
  placements,
  activePods,
  petPosRef,
  playerPoseRef,
  petSeq,
  onPet,
}) => {
  const rootRef = useRef<THREE.Group>(null);
  const bodyRef = useRef<THREE.Group>(null);
  const tailRef = useRef<THREE.Group>(null);
  const headRef = useRef<THREE.Group>(null);
  const legsRef = useRef<Array<THREE.Mesh | null>>([null, null, null, null]);
  const heartsRef = useRef<THREE.Group>(null);

  const stateRef = useRef({
    x: -5.4,
    z: 4.9,
    yaw: 0.6,
    waypoints: [] as Array<[number, number]>,
    wpIndex: 0,
    dwellLeft: 4.5,
    trotCycle: 0,
    lastPetSeq: petSeq,
    happyT: 99,
    visitCounter: 0,
  });

  const placementsRef = useRef(placements);
  placementsRef.current = placements;
  const activePodsRef = useRef(activePods);
  activePodsRef.current = activePods;

  const heartMat = useMemo(
    () =>
      new THREE.MeshBasicMaterial({
        color: "#ff8ba7",
        transparent: true,
        opacity: 0.9,
        depthWrite: false,
        toneMapped: false,
      }),
    []
  );

  useFrame(({ clock }, delta) => {
    const dt = Math.min(delta, 0.05);
    const s = stateRef.current;

    if (petSeq !== s.lastPetSeq) {
      s.lastPetSeq = petSeq;
      s.happyT = 0;
      s.dwellLeft = Math.max(s.dwellLeft, 4.0);
    }
    s.happyT += dt;

    let moving = false;
    if (s.wpIndex < s.waypoints.length) {
      const wp = s.waypoints[s.wpIndex];
      const dx = wp[0] - s.x;
      const dz = wp[1] - s.z;
      const d = Math.hypot(dx, dz);
      const step = 1.28 * dt;
      if (d <= step + 0.06) {
        s.x = wp[0];
        s.z = wp[1];
        s.wpIndex++;
      } else {
        s.x += (dx / d) * step;
        s.z += (dz / d) * step;
        const targetYaw = Math.atan2(dx, dz);
        s.yaw += angleDiff(s.yaw, targetYaw) * Math.min(1, dt * 7);
      }
      s.trotCycle += dt * 11.5;
      moving = true;
    } else {
      s.dwellLeft -= dt;
      // Gently turn toward the player when standing nearby!
      const pdx = playerPoseRef.current.x - s.x;
      const pdz = playerPoseRef.current.z - s.z;
      if (Math.hypot(pdx, pdz) < 3.0) {
        const lookYaw = Math.atan2(pdx, pdz);
        s.yaw += angleDiff(s.yaw, lookYaw) * Math.min(1, dt * 4.2);
      }

      if (s.dwellLeft <= 0) {
        s.visitCounter++;
        const list = placementsRef.current;
        const pods = activePodsRef.current;
        let goal: [number, number] =
          LOUNGE_SPOTS[s.visitCounter % LOUNGE_SPOTS.length];

        // Alternate between visiting active coworkers and cozy sunlit spots
        if (list.length > 0 && s.visitCounter % 2 === 1) {
          const active = list.filter((p) => p.coworker.state === "running");
          const pool = active.length > 0 ? active : list;
          const pick = pool[(s.visitCounter * 3) % pool.length];
          goal = getVisitorStandXZ(pick.seat, pods, 1);
        }
        s.waypoints = findStudioPath([s.x, s.z], goal, pods);
        s.wpIndex = s.waypoints.length > 1 ? 1 : 0;
        s.dwellLeft = 10 + (s.visitCounter % 4) * 3;
      }
    }

    petPosRef.current[0] = s.x;
    petPosRef.current[1] = s.z;

    if (rootRef.current) {
      rootRef.current.position.set(s.x, 0, s.z);
      rootRef.current.rotation.set(0, s.yaw, 0);
    }

    const t = clock.elapsedTime;
    const isHappy = s.happyT < 2.1;
    if (bodyRef.current) {
      const hop = isHappy
        ? Math.abs(Math.sin(s.happyT * 9.5)) * 0.16 * Math.max(0, 1 - s.happyT / 2.1)
        : moving
          ? Math.abs(Math.sin(s.trotCycle)) * 0.025
          : 0;
      bodyRef.current.position.y = hop;
    }

    if (tailRef.current) {
      const wagSpeed = isHappy ? 22 : moving ? 12 : 6;
      const wagAmp = isHappy ? 0.55 : moving ? 0.28 : 0.18;
      tailRef.current.rotation.z = Math.sin(t * wagSpeed) * wagAmp;
    }

    if (headRef.current) {
      headRef.current.rotation.z = Math.sin(t * 1.4) * 0.08 + (isHappy ? 0.14 : 0);
      headRef.current.rotation.x = isHappy ? -0.18 : 0;
    }

    legsRef.current.forEach((leg, idx) => {
      if (!leg) return;
      if (moving) {
        const phase = idx === 0 || idx === 3 ? 0 : Math.PI;
        leg.rotation.x = Math.sin(s.trotCycle + phase) * 0.52;
      } else {
        leg.rotation.x = THREE.MathUtils.lerp(leg.rotation.x, 0, 0.2);
      }
    });

    if (heartsRef.current) {
      heartsRef.current.visible = isHappy;
      if (isHappy) {
        const u = s.happyT / 2.1;
        heartsRef.current.children.forEach((h, i) => {
          h.position.set(
            (i - 1) * 0.14 + Math.sin(s.happyT * 5 + i) * 0.04,
            0.72 + u * 0.55 + i * 0.08,
            0
          );
          h.scale.setScalar((1 - u) * 0.9);
          h.rotation.y = s.happyT * 2.4 + i;
        });
      }
    }
  });

  return (
    <group
      ref={rootRef}
      position={[-5.4, 0, 4.9]}
      onClick={(e) => {
        e.stopPropagation();
        onPet();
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
          name={["studio_pet", "pet"]}
          targetHeight={0.56}
          fallback={
            <SculptedStudioShiba tailRef={tailRef} legsRef={legsRef} headRef={headRef} />
          }
        />
      </group>

      {/* Generous click hitbox */}
      <mesh position={[0, 0.34, 0]} visible={false}>
        <cylinderGeometry args={[0.32, 0.32, 0.68, 8]} />
        <meshBasicMaterial transparent opacity={0} />
      </mesh>

      {/* Joyful heart sparkles when petted */}
      <group ref={heartsRef} visible={false}>
        {[0, 1, 2].map((i) => (
          <mesh key={i} material={heartMat}>
            <octahedronGeometry args={[0.042, 0]} />
          </mesh>
        ))}
      </group>
    </group>
  );
};
