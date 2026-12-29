import React, { useMemo, useRef } from "react";
import { useFrame } from "@react-three/fiber";
import * as THREE from "three";
import type { DeskUnlockKind, StudioMilestone } from "../data/gamification";
import { OptionalGLBProp, RoundedBox, useStudioAssets } from "./AssetKit";

/** Earned desk progression prop unlocked from a coworker's real run volume & clean streaks. */
export const DeskProgressionProp: React.FC<{
  kind: DeskUnlockKind;
  onFire?: boolean;
  position: [number, number, number];
}> = ({ kind, onFire = false, position }) => {
  const starRef = useRef<THREE.Group>(null);
  const sparkRef = useRef<THREE.Group>(null);

  useFrame(({ clock }) => {
    const t = clock.elapsedTime;
    if (starRef.current) {
      starRef.current.rotation.y = t * 0.55;
    }
    if (sparkRef.current) {
      sparkRef.current.children.forEach((c, idx) => {
        const u = (t * 0.75 + idx * 0.33) % 1;
        c.position.set(
          Math.sin(t * 2.1 + idx * 2.0) * 0.045,
          0.1 + u * 0.24,
          Math.cos(t * 1.9 + idx * 2.0) * 0.045
        );
        c.scale.setScalar((1 - u) * 0.9);
      });
    }
  });

  if (kind === "none") return null;

  return (
    <group position={position}>
      {kind === "succulent" && (
        <OptionalGLBProp
          name={["desk_succulent"]}
          targetHeight={0.13}
          fallback={
            <group>
              <mesh position={[0, 0.032, 0]} castShadow>
                <cylinderGeometry args={[0.042, 0.032, 0.064, 14]} />
                <meshStandardMaterial color="#c4815e" roughness={0.78} />
              </mesh>
              {[0, 1, 2, 3, 4, 5].map((i) => {
                const a = (i * Math.PI * 2) / 6;
                return (
                  <mesh
                    key={i}
                    position={[Math.cos(a) * 0.022, 0.072, Math.sin(a) * 0.022]}
                    rotation={[0.45 * Math.sin(a), a, -0.45 * Math.cos(a)]}
                    castShadow
                  >
                    <sphereGeometry args={[0.022, 8, 8]} />
                    <meshStandardMaterial color={i % 2 === 0 ? "#6da273" : "#87b988"} roughness={0.55} />
                  </mesh>
                );
              })}
              <mesh position={[0, 0.086, 0]}>
                <sphereGeometry args={[0.017, 8, 8]} />
                <meshStandardMaterial color="#9ccf96" roughness={0.5} />
              </mesh>
            </group>
          }
        />
      )}

      {kind === "brass_star" && (
        <OptionalGLBProp
          name={["desk_trophy"]}
          targetHeight={0.18}
          fallback={
            <group>
              <RoundedBox args={[0.085, 0.024, 0.085]} radius={0.004} position={[0, 0.012, 0]} castShadow>
                <meshStandardMaterial color="#3c2a1c" roughness={0.46} />
              </RoundedBox>
              <mesh position={[0, 0.044, 0]} castShadow>
                <cylinderGeometry args={[0.008, 0.012, 0.04, 10]} />
                <meshStandardMaterial color="#c9a152" metalness={0.88} roughness={0.22} />
              </mesh>
              <group ref={starRef} position={[0, 0.1, 0]}>
                <mesh castShadow>
                  <octahedronGeometry args={[0.042, 0]} />
                  <meshPhysicalMaterial
                    color="#d8b05c"
                    metalness={0.9}
                    roughness={0.18}
                    clearcoat={0.5}
                    emissive="#8a621c"
                    emissiveIntensity={0.22}
                  />
                </mesh>
              </group>
            </group>
          }
        />
      )}

      {kind === "gold_trophy" && (
        <OptionalGLBProp
          name={["gold_trophy", "desk_trophy"]}
          targetHeight={0.21}
          fallback={
            <group>
              <RoundedBox args={[0.092, 0.032, 0.092]} radius={0.005} position={[0, 0.016, 0]} castShadow>
                <meshStandardMaterial color="#181c22" metalness={0.5} roughness={0.34} />
              </RoundedBox>
              <mesh position={[0, 0.016, 0.047]}>
                <planeGeometry args={[0.06, 0.014]} />
                <meshStandardMaterial color="#f0c869" metalness={0.9} roughness={0.2} />
              </mesh>
              <mesh position={[0, 0.06, 0]} castShadow>
                <cylinderGeometry args={[0.012, 0.022, 0.056, 14]} />
                <meshStandardMaterial color="#e8be59" metalness={0.92} roughness={0.18} />
              </mesh>
              <mesh position={[0, 0.132, 0]} castShadow>
                <cylinderGeometry args={[0.046, 0.022, 0.092, 18]} />
                <meshPhysicalMaterial
                  color="#f4cb66"
                  metalness={0.94}
                  roughness={0.14}
                  clearcoat={0.6}
                  emissive="#d9a132"
                  emissiveIntensity={onFire ? 0.45 : 0.16}
                />
              </mesh>
              {[-1, 1].map((side) => (
                <mesh key={side} position={[side * 0.046, 0.132, 0]} rotation={[0, 0, side * 0.2]}>
                  <torusGeometry args={[0.022, 0.0045, 8, 16, Math.PI]} />
                  <meshStandardMaterial color="#f4cb66" metalness={0.94} roughness={0.16} />
                </mesh>
              ))}
            </group>
          }
        />
      )}

      {onFire && (
        <group ref={sparkRef}>
          {[0, 1, 2].map((i) => (
            <mesh key={i}>
              <octahedronGeometry args={[0.011, 0]} />
              <meshBasicMaterial
                color={i % 2 === 0 ? "#ffd972" : "#99c693"}
                transparent
                opacity={0.8}
                depthWrite={false}
                toneMapped={false}
              />
            </mesh>
          ))}
        </group>
      )}
    </group>
  );
};

/** Subtle translucent vertical waypoint pillar above coworkers who need a human. */
export const NeedsPersonBeacon: React.FC<{
  position: [number, number, number];
  urgent: "waiting" | "stuck";
}> = ({ position, urgent }) => {
  const diamondRef = useRef<THREE.Mesh>(null);
  const beamRef = useRef<THREE.Mesh>(null);
  const color = urgent === "stuck" ? "#ea8876" : "#f0c95c";

  useFrame(({ clock }) => {
    const t = clock.elapsedTime;
    if (diamondRef.current) {
      diamondRef.current.position.y = 2.34 + Math.sin(t * 2.8) * 0.08;
      diamondRef.current.rotation.y = t * 1.4;
    }
    if (beamRef.current) {
      const mat = beamRef.current.material as THREE.MeshBasicMaterial;
      mat.opacity = 0.048 + Math.sin(t * 2.4) * 0.018;
    }
  });

  return (
    <group position={position}>
      <mesh ref={beamRef} position={[0, 2.85, 0]}>
        <cylinderGeometry args={[0.03, 0.14, 1.85, 16, 1, true]} />
        <meshBasicMaterial
          color={color}
          transparent
          opacity={0.05}
          depthWrite={false}
          side={THREE.DoubleSide}
          blending={THREE.AdditiveBlending}
          toneMapped={false}
        />
      </mesh>
      <mesh ref={diamondRef} position={[0, 2.34, 0]}>
        <octahedronGeometry args={[0.075, 0]} />
        <meshBasicMaterial color={color} toneMapped={false} />
      </mesh>
    </group>
  );
};

/** Physical floating walnut Trophy Shelf on the South Loft wall holding unlocked studio milestones. */
export const LoftTrophyShelf: React.FC<{
  position: [number, number, number];
  rotation?: [number, number, number];
  milestones: StudioMilestone[];
}> = ({ position, rotation = [0, Math.PI, 0], milestones }) => {
  const { materials } = useStudioAssets();

  return (
    <group position={position} rotation={rotation}>
      {/* Floating oiled walnut architectural shelf */}
      <RoundedBox args={[1.64, 0.045, 0.26]} radius={0.008} castShadow receiveShadow>
        <meshPhysicalMaterial
          color="#7f5432"
          map={materials.walnut.map}
          roughness={0.44}
          clearcoat={0.18}
        />
      </RoundedBox>
      {/* Subtle brushed brass wall brackets */}
      {[-0.64, 0.64].map((bx) => (
        <mesh key={bx} position={[bx, -0.055, -0.09]} castShadow>
          <boxGeometry args={[0.026, 0.09, 0.06]} />
          <meshStandardMaterial color="#c49d56" metalness={0.86} roughness={0.24} />
        </mesh>
      ))}
      {/* Warm under-shelf LED accent bar */}
      <mesh position={[0, -0.025, -0.04]}>
        <boxGeometry args={[1.46, 0.007, 0.012]} />
        <meshStandardMaterial
          color="#ffe6b5"
          emissive="#ffcb78"
          emissiveIntensity={1.6}
          toneMapped={false}
        />
      </mesh>

      {/* 6 Milestone Trophies */}
      {milestones.slice(0, 6).map((m, idx) => {
        const tx = -0.625 + idx * 0.25;
        return (
          <group key={m.id} position={[tx, 0.024, 0.01]}>
            {/* Pedestal base */}
            <RoundedBox args={[0.12, 0.024, 0.12]} radius={0.004} position={[0, 0.012, 0]} castShadow>
              <meshStandardMaterial
                color={m.unlocked ? "#1c2026" : "#3a3e44"}
                metalness={0.45}
                roughness={0.4}
              />
            </RoundedBox>
            {m.unlocked ? (
              <group position={[0, 0.026, 0]}>
                {m.shape === "crown" && (
                  <mesh position={[0, 0.075, 0]} castShadow>
                    <dodecahedronGeometry args={[0.058, 0]} />
                    <meshPhysicalMaterial
                      color={m.accent}
                      metalness={0.9}
                      roughness={0.18}
                      emissive={m.accent}
                      emissiveIntensity={0.28}
                    />
                  </mesh>
                )}
                {m.shape === "star" && (
                  <mesh position={[0, 0.075, 0]} castShadow>
                    <octahedronGeometry args={[0.058, 0]} />
                    <meshPhysicalMaterial
                      color={m.accent}
                      metalness={0.88}
                      roughness={0.2}
                      emissive={m.accent}
                      emissiveIntensity={0.28}
                    />
                  </mesh>
                )}
                {m.shape === "bolt" && (
                  <mesh position={[0, 0.08, 0]} rotation={[0, 0.4, 0.25]} castShadow>
                    <coneGeometry args={[0.044, 0.14, 5]} />
                    <meshPhysicalMaterial
                      color={m.accent}
                      metalness={0.78}
                      roughness={0.22}
                      emissive={m.accent}
                      emissiveIntensity={0.32}
                    />
                  </mesh>
                )}
                {m.shape === "globe" && (
                  <mesh position={[0, 0.075, 0]} castShadow>
                    <icosahedronGeometry args={[0.052, 1]} />
                    <meshPhysicalMaterial
                      color={m.accent}
                      metalness={0.75}
                      roughness={0.22}
                      emissive={m.accent}
                      emissiveIntensity={0.3}
                    />
                  </mesh>
                )}
                {m.shape === "cup" && (
                  <mesh position={[0, 0.06, 0]} castShadow>
                    <cylinderGeometry args={[0.04, 0.032, 0.095, 16]} />
                    <meshPhysicalMaterial
                      color={m.accent}
                      metalness={0.72}
                      roughness={0.26}
                      emissive={m.accent}
                      emissiveIntensity={0.22}
                    />
                  </mesh>
                )}
                {m.shape === "paw" && (
                  <mesh position={[0, 0.065, 0]} castShadow>
                    <torusKnotGeometry args={[0.036, 0.014, 40, 8]} />
                    <meshPhysicalMaterial
                      color={m.accent}
                      metalness={0.7}
                      roughness={0.25}
                      emissive={m.accent}
                      emissiveIntensity={0.3}
                    />
                  </mesh>
                )}
              </group>
            ) : (
              /* Frosted silhouette placeholder for locked milestones */
              <mesh position={[0, 0.075, 0]}>
                <octahedronGeometry args={[0.042, 0]} />
                <meshStandardMaterial color="#8f969e" transparent opacity={0.22} roughness={0.6} />
              </mesh>
            )}
          </group>
        );
      })}
    </group>
  );
};

/** Interactive vintage brushed-brass Shipping Bell on the Café counter. */
export const ShippingBellProp: React.FC<{
  position: [number, number, number];
  ringSeq: number;
  onRing: () => void;
}> = ({ position, ringSeq, onRing }) => {
  const bellRef = useRef<THREE.Group>(null);
  const ringWaveRef = useRef<THREE.Mesh>(null);
  const animRef = useRef({ lastSeq: ringSeq, t: 99 });

  if (ringSeq !== animRef.current.lastSeq) {
    animRef.current.lastSeq = ringSeq;
    animRef.current.t = 0;
  }

  useFrame((_, delta) => {
    animRef.current.t += Math.min(delta, 0.05);
    const t = animRef.current.t;
    if (bellRef.current) {
      if (t < 0.7) {
        const bounce = Math.sin(t * 28) * Math.exp(-t * 5.2);
        bellRef.current.scale.set(1 + bounce * 0.08, 1 - bounce * 0.12, 1 + bounce * 0.08);
      } else {
        bellRef.current.scale.set(1, 1, 1);
      }
    }
    if (ringWaveRef.current) {
      if (t < 0.9) {
        ringWaveRef.current.visible = true;
        const p = t / 0.9;
        ringWaveRef.current.scale.setScalar(1 + p * 4.5);
        ringWaveRef.current.position.y = 0.08 + p * 0.25;
        (ringWaveRef.current.material as THREE.MeshBasicMaterial).opacity = (1 - p) * 0.75;
      } else {
        ringWaveRef.current.visible = false;
      }
    }
  });

  return (
    <group
      position={position}
      onClick={(e) => {
        e.stopPropagation();
        onRing();
      }}
      onPointerOver={() => {
        document.body.style.cursor = "pointer";
      }}
      onPointerOut={() => {
        document.body.style.cursor = "";
      }}
    >
      <group ref={bellRef}>
        <OptionalGLBProp
          name={["shipping_bell"]}
          targetHeight={0.12}
          fallback={
            <group>
              <mesh position={[0, 0.01, 0]} castShadow>
                <cylinderGeometry args={[0.072, 0.078, 0.02, 22]} />
                <meshStandardMaterial color="#2a211b" roughness={0.5} />
              </mesh>
              <mesh position={[0, 0.02, 0]} castShadow>
                <sphereGeometry args={[0.062, 22, 14, 0, Math.PI * 2, 0, Math.PI * 0.5]} />
                <meshPhysicalMaterial
                  color="#dfb65c"
                  metalness={0.94}
                  roughness={0.14}
                  clearcoat={0.6}
                />
              </mesh>
              <mesh position={[0, 0.088, 0]} castShadow>
                <cylinderGeometry args={[0.012, 0.01, 0.016, 12]} />
                <meshStandardMaterial color="#f0cf78" metalness={0.95} roughness={0.15} />
              </mesh>
            </group>
          }
        />
      </group>
      <mesh ref={ringWaveRef} position={[0, 0.08, 0]} rotation={[-Math.PI / 2, 0, 0]} visible={false}>
        <ringGeometry args={[0.06, 0.075, 28]} />
        <meshBasicMaterial
          color="#ffe082"
          transparent
          opacity={0.7}
          depthWrite={false}
          side={THREE.DoubleSide}
          toneMapped={false}
        />
      </mesh>
    </group>
  );
};

/** Interactive spinning vinyl platter + floating note motes mounted atop the Loft Vinyl Console. */
export const SpinningVinylDeck: React.FC<{
  position: [number, number, number];
  playing: boolean;
  onToggle: () => void;
}> = ({ position, playing, onToggle }) => {
  const platterRef = useRef<THREE.Group>(null);
  const notesRef = useRef<THREE.Group>(null);

  useFrame(({ clock }, delta) => {
    if (platterRef.current && playing) {
      platterRef.current.rotation.y -= Math.min(delta, 0.05) * 2.2;
    }
    if (notesRef.current) {
      notesRef.current.visible = playing;
      if (playing) {
        const t = clock.elapsedTime;
        notesRef.current.children.forEach((child, idx) => {
          const u = (t * 0.45 + idx * 0.33) % 1;
          child.position.set(
            Math.sin(t * 1.8 + idx * 2.2) * 0.16,
            0.12 + u * 0.52,
            Math.cos(t * 1.5 + idx * 2.2) * 0.12
          );
          child.scale.setScalar(0.55 + Math.sin(u * Math.PI) * 0.7);
        });
      }
    }
  });

  return (
    <group
      position={position}
      onClick={(e) => {
        e.stopPropagation();
        onToggle();
      }}
      onPointerOver={() => {
        document.body.style.cursor = "pointer";
      }}
      onPointerOut={() => {
        document.body.style.cursor = "";
      }}
    >
      {/* Brushed silver turntable plinth */}
      <RoundedBox args={[0.46, 0.05, 0.36]} radius={0.008} position={[0, 0.025, 0]} castShadow>
        <meshStandardMaterial color="#c9ced6" metalness={0.78} roughness={0.28} />
      </RoundedBox>
      {/* Spinning black vinyl disc + terracotta center label */}
      <group ref={platterRef} position={[-0.04, 0.056, 0]}>
        <mesh castShadow>
          <cylinderGeometry args={[0.145, 0.145, 0.008, 28]} />
          <meshPhysicalMaterial color="#141619" roughness={0.24} clearcoat={0.7} />
        </mesh>
        <mesh position={[0, 0.005, 0]}>
          <cylinderGeometry args={[0.048, 0.048, 0.004, 18]} />
          <meshStandardMaterial
            color={playing ? "#e09a56" : "#a86d46"}
            emissive={playing ? "#e09a56" : "#000000"}
            emissiveIntensity={playing ? 0.65 : 0}
          />
        </mesh>
      </group>
      {/* Tonearm pivoting over the record when playing */}
      <mesh
        position={[0.15, 0.072, -0.05]}
        rotation={[0, playing ? 0.42 : 0.05, Math.PI / 2]}
      >
        <cylinderGeometry args={[0.004, 0.004, 0.22, 8]} />
        <meshStandardMaterial color="#e0e4eb" metalness={0.9} roughness={0.2} />
      </mesh>
      {/* Status LED */}
      <mesh position={[0.19, 0.054, 0.14]}>
        <sphereGeometry args={[0.008, 8, 8]} />
        <meshStandardMaterial
          color={playing ? "#8ef0a8" : "#5e646e"}
          emissive={playing ? "#6ef0aa" : "#000000"}
          emissiveIntensity={playing ? 2.2 : 0}
          toneMapped={false}
        />
      </mesh>
      {/* Floating warm music spark motes while lo-fi plays */}
      <group ref={notesRef} visible={false}>
        {[0, 1, 2].map((i) => (
          <mesh key={i}>
            <octahedronGeometry args={[0.022, 0]} />
            <meshBasicMaterial
              color={i % 2 === 0 ? "#ffd88a" : "#99c693"}
              transparent
              opacity={0.78}
              depthWrite={false}
              toneMapped={false}
            />
          </mesh>
        ))}
      </group>
    </group>
  );
};

/** 3D celebratory confetti / gold-sage sparkle burst for shipped runs, unblocks, and bell rings! */
export const CelebrationBurst: React.FC<{
  position: [number, number, number];
  createdAt: number;
}> = ({ position, createdAt }) => {
  const instRef = useRef<THREE.InstancedMesh>(null);
  const count = 34;
  const dummy = useMemo(() => new THREE.Object3D(), []);
  const particles = useMemo(() => {
    const palette = ["#ffd972", "#99c693", "#82ccff", "#f4a38c", "#f5e9cf"];
    return Array.from({ length: count }, (_, i) => {
      const angle = (i / count) * Math.PI * 2 + (i % 3) * 0.19;
      const speed = 0.75 + ((i * 19) % 10) * 0.12;
      const lift = 1.6 + ((i * 13) % 10) * 0.16;
      return {
        vx: Math.cos(angle) * speed,
        vy: lift,
        vz: Math.sin(angle) * speed,
        rx: (i % 5) * 1.4,
        ry: ((i * 3) % 7) * 1.1,
        color: new THREE.Color(palette[i % palette.length]),
      };
    });
  }, []);

  const coloredRef = useRef(false);

  useFrame(() => {
    const inst = instRef.current;
    if (!inst) return;
    if (!coloredRef.current) {
      coloredRef.current = true;
      particles.forEach((p, idx) => inst.setColorAt(idx, p.color));
      if (inst.instanceColor) inst.instanceColor.needsUpdate = true;
    }

    const elapsed = (Date.now() - createdAt) / 1000;
    if (elapsed > 2.6) {
      inst.visible = false;
      return;
    }
    inst.visible = true;
    const fade = Math.max(0, 1 - elapsed / 2.6);
    for (let i = 0; i < count; i++) {
      const p = particles[i];
      const drag = Math.exp(-elapsed * 1.4);
      const x = p.vx * elapsed * drag;
      const y = p.vy * elapsed - 1.35 * elapsed * elapsed;
      const z = p.vz * elapsed * drag;
      dummy.position.set(x, Math.max(-0.9, y), z);
      dummy.rotation.set(elapsed * 4.5 + p.rx, elapsed * 3.8 + p.ry, elapsed * 2.6);
      dummy.scale.set(0.036 * fade, 0.018 * fade, 0.008 * fade);
      dummy.updateMatrix();
      inst.setMatrixAt(i, dummy.matrix);
    }
    inst.instanceMatrix.needsUpdate = true;
  });

  return (
    <instancedMesh ref={instRef} args={[undefined, undefined, count]} position={position}>
      <boxGeometry args={[1, 1, 1]} />
      <meshBasicMaterial color="#ffffff" toneMapped={false} />
    </instancedMesh>
  );
};
