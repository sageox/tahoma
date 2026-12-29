import React, { useEffect, useMemo, useRef } from "react";
import { useFrame } from "@react-three/fiber";
import * as THREE from "three";
import { Environment, Lightformer } from "@react-three/drei";
import { Bloom, EffectComposer, N8AO, ToneMapping } from "@react-three/postprocessing";
import { ToneMappingMode } from "postprocessing";
import type { StudioAtmosphere } from "../types";
import { useStudioAssets } from "./AssetKit";

const ATMOSPHERE_CONFIG: Record<
  StudioAtmosphere,
  {
    bg: string;
    fogColor: string;
    sunPos: [number, number, number];
    sunColor: string;
    sunIntensity: number;
    hemiSky: string;
    hemiGround: string;
    hemiIntensity: number;
    envIntensity: number;
    loftColor: string;
    loftIntensity: number;
    cafeColor: string;
    cafeIntensity: number;
    consColor: string;
    consIntensity: number;
    opsColor: string;
    opsIntensity: number;
    bloomIntensity: number;
  }
> = {
  morning: {
    bg: "#ede5d6",
    fogColor: "#ede5d6",
    sunPos: [-19.5, 9.6, 6.4],
    sunColor: "#fff1d6",
    sunIntensity: 3.15,
    hemiSky: "#f2f7ff",
    hemiGround: "#b48e70",
    hemiIntensity: 1.06,
    envIntensity: 0.78,
    loftColor: "#fff6e6",
    loftIntensity: 2.6,
    cafeColor: "#ffd89c",
    cafeIntensity: 2.4,
    consColor: "#f6faee",
    consIntensity: 2.4,
    opsColor: "#b8d9df",
    opsIntensity: 1.9,
    bloomIntensity: 0.3,
  },
  golden: {
    bg: "#e6c79c",
    fogColor: "#e6c79c",
    sunPos: [-22.5, 4.9, 8.8],
    sunColor: "#ffba6b",
    sunIntensity: 3.55,
    hemiSky: "#ffd9a8",
    hemiGround: "#8d5b3a",
    hemiIntensity: 0.92,
    envIntensity: 0.68,
    loftColor: "#ffe0b2",
    loftIntensity: 2.1,
    cafeColor: "#ffc470",
    cafeIntensity: 3.1,
    consColor: "#ffe7be",
    consIntensity: 2.1,
    opsColor: "#8ec5d6",
    opsIntensity: 2.1,
    bloomIntensity: 0.42,
  },
  night: {
    bg: "#0e1624",
    fogColor: "#0e1624",
    sunPos: [-16, 12, -8],
    sunColor: "#89abd8",
    sunIntensity: 0.95,
    hemiSky: "#4c6a94",
    hemiGround: "#3b2c20",
    hemiIntensity: 0.62,
    envIntensity: 0.38,
    loftColor: "#ffd291",
    loftIntensity: 3.6,
    cafeColor: "#ffbe68",
    cafeIntensity: 4.5,
    consColor: "#a6ced4",
    consIntensity: 1.7,
    opsColor: "#6be0d0",
    opsIntensity: 3.1,
    bloomIntensity: 0.52,
  },
};

/** Sunbeam floating dust motes drifting lazily through Loft & Conservatory daylight. */
const SunbeamDustMotes: React.FC<{ visible: boolean; color: string }> = ({ visible, color }) => {
  const pointsRef = useRef<THREE.Points>(null);
  const count = 90;

  const { geometry, seeds } = useMemo(() => {
    const pos = new Float32Array(count * 3);
    const seedArr = new Float32Array(count * 3);
    for (let i = 0; i < count; i++) {
      // Cluster motes inside Loft sunlit bays and Conservatory atrium
      const inCons = i % 3 === 0;
      const x = inCons ? 5.2 + ((i * 37) % 80) * 0.1 : -13.2 + ((i * 53) % 160) * 0.1;
      const y = 0.7 + ((i * 29) % 30) * 0.1;
      const z = inCons ? 0.5 + ((i * 41) % 75) * 0.1 : -6.5 + ((i * 61) % 140) * 0.1;
      pos[i * 3] = x;
      pos[i * 3 + 1] = y;
      pos[i * 3 + 2] = z;
      seedArr[i * 3] = x;
      seedArr[i * 3 + 1] = y;
      seedArr[i * 3 + 2] = z;
    }
    const geo = new THREE.BufferGeometry();
    geo.setAttribute("position", new THREE.BufferAttribute(pos, 3));
    return { geometry: geo, seeds: seedArr };
  }, []);

  useEffect(() => () => geometry.dispose(), [geometry]);

  useFrame(({ clock }) => {
    const pts = pointsRef.current;
    if (!pts || !visible) return;
    const t = clock.elapsedTime;
    const attr = geometry.attributes.position as THREE.BufferAttribute;
    for (let i = 0; i < count; i++) {
      const bx = seeds[i * 3];
      const by = seeds[i * 3 + 1];
      const bz = seeds[i * 3 + 2];
      attr.setXYZ(
        i,
        bx + Math.sin(t * 0.28 + i) * 0.26,
        by + Math.cos(t * 0.22 + i * 1.3) * 0.18,
        bz + Math.sin(t * 0.25 + i * 0.7) * 0.22
      );
    }
    attr.needsUpdate = true;
  });

  if (!visible) return null;

  return (
    <points ref={pointsRef} geometry={geometry}>
      <pointsMaterial
        color={color}
        size={0.042}
        transparent
        opacity={0.34}
        depthWrite={false}
        blending={THREE.AdditiveBlending}
      />
    </points>
  );
};

/** Animated falling rain streaks outside the industrial west & conservatory glass in Night mode. */
const NightWindowRain: React.FC<{ visible: boolean }> = ({ visible }) => {
  const instRef = useRef<THREE.InstancedMesh>(null);
  const count = 110;
  const dummy = useMemo(() => new THREE.Object3D(), []);
  const drops = useMemo(() => {
    return Array.from({ length: count }, (_, i) => {
      const onWest = i < 65;
      return {
        x: onWest ? -14.22 : 14.22,
        y0: (i * 0.73) % 4.2,
        z: onWest ? -7.8 + ((i * 1.37) % 15.6) : 0.0 + ((i * 1.19) % 8.6),
        speed: 4.2 + (i % 5) * 0.75,
        len: 0.18 + (i % 3) * 0.07,
      };
    });
  }, []);

  useFrame(({ clock }) => {
    const inst = instRef.current;
    if (!inst || !visible) return;
    const t = clock.elapsedTime;
    for (let i = 0; i < count; i++) {
      const d = drops[i];
      const y = 4.35 - (((t * d.speed + d.y0) % 4.1) + 0.1);
      dummy.position.set(d.x, y, d.z);
      dummy.rotation.set(0, 0, 0.08);
      dummy.scale.set(0.008, d.len, 0.008);
      dummy.updateMatrix();
      inst.setMatrixAt(i, dummy.matrix);
    }
    inst.instanceMatrix.needsUpdate = true;
  });

  if (!visible) return null;

  return (
    <instancedMesh ref={instRef} args={[undefined, undefined, count]}>
      <boxGeometry args={[1, 1, 1]} />
      <meshBasicMaterial
        color="#a6cef0"
        transparent
        opacity={0.38}
        depthWrite={false}
        blending={THREE.AdditiveBlending}
      />
    </instancedMesh>
  );
};

export interface LightingAndEffectsProps {
  atmosphere?: StudioAtmosphere;
}

export const LightingAndEffects: React.FC<LightingAndEffectsProps> = ({
  atmosphere = "morning",
}) => {
  const { hdriTexture, hdriTextures } = useStudioAssets();
  const sun = useRef<THREE.DirectionalLight>(null);
  const nextShadow = useRef(0);
  const cfg = ATMOSPHERE_CONFIG[atmosphere];
  const activeHdri = hdriTextures[atmosphere] ?? (atmosphere === "morning" ? hdriTexture : null);

  // Force an immediate shadow refresh when switching atmosphere time-of-day
  useEffect(() => {
    if (sun.current) {
      sun.current.shadow.needsUpdate = true;
      nextShadow.current = 0;
    }
  }, [atmosphere]);

  // Reuse full-room shadow map between updates (24 Hz) so moving actors stay crisp & fast.
  useFrame(({ clock }) => {
    if (sun.current && clock.elapsedTime >= nextShadow.current) {
      sun.current.shadow.needsUpdate = true;
      nextShadow.current = clock.elapsedTime + 1 / 24;
    }
  });

  return (
    <>
      <color attach="background" args={[cfg.bg]} />
      <fog attach="fog" args={[cfg.fogColor, 64, 92]} />

      {activeHdri ? (
        <Environment
          key={`hdri-${atmosphere}`}
          map={activeHdri}
          environmentIntensity={cfg.envIntensity}
        />
      ) : (
        <Environment
          key={`proc-${atmosphere}`}
          resolution={256}
          frames={1}
          environmentIntensity={cfg.envIntensity}
        >
          <Lightformer
            form="rect"
            intensity={atmosphere === "night" ? 1.1 : atmosphere === "golden" ? 4.0 : 3.2}
            color={atmosphere === "night" ? "#4e70a8" : atmosphere === "golden" ? "#ffbe73" : "#ffe9c2"}
            scale={[14, 5, 1]}
            position={[-16, 2.8, 0]}
            rotation={[0, Math.PI / 2, 0]}
          />
          <Lightformer
            form="rect"
            intensity={atmosphere === "night" ? 0.65 : 2.5}
            color={atmosphere === "night" ? "#293c5e" : atmosphere === "golden" ? "#ffdfba" : "#f5f8ff"}
            scale={[16, 10, 1]}
            position={[0, 8, 0]}
            rotation={[Math.PI / 2, 0, 0]}
          />
          <Lightformer
            form="rect"
            intensity={atmosphere === "night" ? 0.9 : 1.7}
            color={atmosphere === "night" ? "#45a69c" : "#e7f2e0"}
            scale={[10, 4.5, 1]}
            position={[16, 2.6, 3]}
            rotation={[0, -Math.PI / 2, 0]}
          />
          <Lightformer
            form="rect"
            intensity={atmosphere === "night" ? 1.4 : 0.8}
            color={atmosphere === "night" ? "#9c6d3a" : "#c89a6a"}
            scale={[24, 16, 1]}
            position={[0, -4, 0]}
            rotation={[-Math.PI / 2, 0, 0]}
          />
        </Environment>
      )}

      {/* Light 1/6: Directional Sun / Moon pouring through west loft windows */}
      <directionalLight
        ref={sun}
        shadow-autoUpdate={false}
        position={cfg.sunPos}
        intensity={cfg.sunIntensity}
        color={cfg.sunColor}
        castShadow
        shadow-mapSize={[2048, 2048]}
        shadow-camera-left={-17}
        shadow-camera-right={17}
        shadow-camera-top={12}
        shadow-camera-bottom={-12}
        shadow-camera-near={1}
        shadow-camera-far={52}
        shadow-bias={-0.0003}
        shadow-normalBias={0.026}
        shadow-radius={3}
      />

      {/* Light 2/6: Sky / Floor Hemisphere Bounce */}
      <hemisphereLight args={[cfg.hemiSky, cfg.hemiGround, cfg.hemiIntensity]} />

      {/* Light 3/6: Loft central skylight / warm evening loft fill */}
      <pointLight
        position={[-4.2, 3.9, 1.4]}
        color={cfg.loftColor}
        intensity={cfg.loftIntensity}
        distance={19}
        decay={1.6}
      />

      {/* Light 4/6: Café warm espresso amber pendant pool */}
      <pointLight
        position={[-10.2, 3.3, -5.2]}
        color={cfg.cafeColor}
        intensity={cfg.cafeIntensity}
        distance={14}
        decay={1.7}
      />

      {/* Light 5/6: Conservatory botanical atrium glow */}
      <pointLight
        position={[9.2, 3.9, 4.2]}
        color={cfg.consColor}
        intensity={cfg.consIntensity}
        distance={15}
        decay={1.6}
      />

      {/* Light 6/6: Ops Bay cool telemetry accent fill */}
      <pointLight
        position={[9.4, 3.4, -4.7]}
        color={cfg.opsColor}
        intensity={cfg.opsIntensity}
        distance={14}
        decay={1.7}
      />

      {/* Subtle ambient atmosphere particles */}
      <SunbeamDustMotes
        visible={atmosphere !== "night"}
        color={atmosphere === "golden" ? "#ffd79a" : "#fff5de"}
      />
      <NightWindowRain visible={atmosphere === "night"} />

      {/* Film-Grade Post-Processing: N8AO + gentle emissive Bloom + ACES Filmic */}
      <EffectComposer multisampling={4}>
        <N8AO aoRadius={0.65} intensity={1.32} distanceFalloff={0.8} halfRes />
        <Bloom mipmapBlur luminanceThreshold={1.08} intensity={cfg.bloomIntensity} />
        <ToneMapping mode={ToneMappingMode.ACES_FILMIC} />
      </EffectComposer>
    </>
  );
};
