import React, { useLayoutEffect, useMemo, useRef } from "react";
import { useFrame } from "@react-three/fiber";
import * as THREE from "three";
import type { DeskUnlockKind } from "../data/gamification";
import type { SeatSlot } from "../types";
import { OptionalGLBProp, RoundedBox, useStudioAssets } from "./AssetKit";
import {
  DeskPhoneStation,
  getDeskPhoneLocal,
  type PhoneCallVisualPhase,
} from "./DeskPhone";
import { DeskProgressionProp } from "./GamificationProps";
import { MacMiniUnit } from "./OpsBayHardware";
import { sampleTypingFrame } from "./typingSync";

// ==================== SHARED PROCEDURAL GEOMETRIES & TEXTURES ====================

let sharedMechKeyGeo: THREE.BufferGeometry | null = null;
function getSculptedMechKeyGeo(): THREE.BufferGeometry {
  if (sharedMechKeyGeo) return sharedMechKeyGeo;
  // Sculpted Cherry-profile tapered mechanical keycap (1×1×1 unit)
  const geo = new THREE.BoxGeometry(1, 1, 1);
  const pos = geo.attributes.position as THREE.BufferAttribute;
  for (let i = 0; i < pos.count; i++) {
    const y = pos.getY(i);
    if (y > 0) {
      pos.setX(i, pos.getX(i) * 0.78);
      pos.setZ(i, pos.getZ(i) * 0.76);
    }
  }
  geo.computeVertexNormals();
  sharedMechKeyGeo = geo;
  return geo;
}

let sharedNotebookTex: THREE.CanvasTexture | null = null;
function getRuledNotebookTexture(): THREE.CanvasTexture {
  if (sharedNotebookTex) return sharedNotebookTex;
  const W = 512;
  const H = 384;
  const c = document.createElement("canvas");
  c.width = W;
  c.height = H;
  const ctx = c.getContext("2d")!;

  // Warm cream archival paper
  ctx.fillStyle = "#f7f1e3";
  ctx.fillRect(0, 0, W, H);

  // Center gutter binding shadow
  const gutter = ctx.createLinearGradient(W * 0.44, 0, W * 0.56, 0);
  gutter.addColorStop(0, "rgba(130, 114, 92, 0)");
  gutter.addColorStop(0.5, "rgba(110, 94, 72, 0.28)");
  gutter.addColorStop(1, "rgba(130, 114, 92, 0)");
  ctx.fillStyle = gutter;
  ctx.fillRect(W * 0.44, 0, W * 0.12, H);

  // Subtle architectural ruled horizontal lines on both pages
  ctx.strokeStyle = "rgba(155, 144, 126, 0.34)";
  ctx.lineWidth = 1;
  for (let y = 36; y < H - 24; y += 18) {
    ctx.beginPath();
    ctx.moveTo(20, y);
    ctx.lineTo(W * 0.46, y);
    ctx.stroke();

    ctx.beginPath();
    ctx.moveTo(W * 0.54, y);
    ctx.lineTo(W - 20, y);
    ctx.stroke();
  }

  // Subtle margin line
  ctx.strokeStyle = "rgba(182, 134, 118, 0.28)";
  ctx.beginPath();
  ctx.moveTo(46, 20);
  ctx.lineTo(46, H - 20);
  ctx.stroke();

  // Editorial handwritten-style note strokes (left page) & clean architecture diagram (right page)
  ctx.strokeStyle = "rgba(44, 48, 44, 0.52)";
  ctx.lineWidth = 2;
  for (let row = 0; row < 10; row++) {
    const y = 49 + row * 18;
    const lineW = 85 + ((row * 53) % 105);
    ctx.beginPath();
    ctx.moveTo(54, y);
    ctx.lineTo(54 + lineW, y + (row % 2 === 0 ? -1 : 1));
    ctx.stroke();
  }

  // Minimalist flowchart boxes on right page
  ctx.strokeStyle = "rgba(66, 98, 68, 0.58)";
  ctx.lineWidth = 2;
  ctx.strokeRect(W * 0.59, 62, 74, 34);
  ctx.strokeRect(W * 0.78, 62, 74, 34);
  ctx.strokeRect(W * 0.68, 132, 86, 38);
  ctx.beginPath();
  ctx.moveTo(W * 0.59 + 74, 79);
  ctx.lineTo(W * 0.78, 79);
  ctx.moveTo(W * 0.66, 96);
  ctx.lineTo(W * 0.74, 132);
  ctx.stroke();

  const tex = new THREE.CanvasTexture(c);
  tex.anisotropy = 8;
  tex.colorSpace = THREE.SRGBColorSpace;
  tex.needsUpdate = true;
  sharedNotebookTex = tex;
  return tex;
}

// ==================== 65% CUSTOM MECHANICAL KEYBOARD (68 INSTANCED KEYCAPS) ====================

interface MechKeySpec {
  x: number;
  z: number;
  w: number;
  role: "esc" | "enter" | "mod" | "alpha" | "space";
}

function buildMech65Layout(): MechKeySpec[] {
  const pitch = 0.0192; // 19.2mm authentic Cherry MX key pitch
  const gap = 0.0021;
  const totalU = 16.0; // 65% layout: 15u main + 1u right nav column
  const startX = -(totalU * pitch) / 2;
  const startZ = -2 * pitch;
  const keys: MechKeySpec[] = [];

  const pushRow = (
    rowIdx: number,
    defs: Array<[number, MechKeySpec["role"]]>
  ) => {
    let cursorU = 0;
    const z = startZ + rowIdx * pitch;
    for (const [u, role] of defs) {
      keys.push({
        x: startX + (cursorU + u * 0.5) * pitch,
        z,
        w: u * pitch - gap,
        role,
      });
      cursorU += u;
    }
  };

  // Row 0: Esc (sage) + 1..0 + - + = + Backspace(2u) + Del (16u, 15 keys)
  pushRow(0, [
    [1, "esc"],
    [1, "alpha"], [1, "alpha"], [1, "alpha"], [1, "alpha"], [1, "alpha"],
    [1, "alpha"], [1, "alpha"], [1, "alpha"], [1, "alpha"], [1, "alpha"],
    [1, "alpha"], [1, "alpha"],
    [2, "mod"],
    [1, "mod"],
  ]);
  // Row 1: Tab(1.5u) + QWERTY.. + \(1.5u) + PgUp (16u, 15 keys)
  pushRow(1, [
    [1.5, "mod"],
    [1, "alpha"], [1, "alpha"], [1, "alpha"], [1, "alpha"], [1, "alpha"],
    [1, "alpha"], [1, "alpha"], [1, "alpha"], [1, "alpha"], [1, "alpha"],
    [1, "alpha"], [1, "alpha"],
    [1.5, "mod"],
    [1, "mod"],
  ]);
  // Row 2: Caps(1.75u) + ASDF.. + Enter(2.25u amber) + PgDn (16u, 14 keys)
  pushRow(2, [
    [1.75, "mod"],
    [1, "alpha"], [1, "alpha"], [1, "alpha"], [1, "alpha"], [1, "alpha"],
    [1, "alpha"], [1, "alpha"], [1, "alpha"], [1, "alpha"], [1, "alpha"],
    [1, "alpha"],
    [2.25, "enter"],
    [1, "mod"],
  ]);
  // Row 3: LShift(2.25u) + ZXCV.. + RShift(1.75u) + Up + End (16u, 14 keys)
  pushRow(3, [
    [2.25, "mod"],
    [1, "alpha"], [1, "alpha"], [1, "alpha"], [1, "alpha"], [1, "alpha"],
    [1, "alpha"], [1, "alpha"], [1, "alpha"], [1, "alpha"], [1, "alpha"],
    [1.75, "mod"],
    [1, "mod"],
    [1, "mod"],
  ]);
  // Row 4: Ctrl(1.25) + Opt(1.25) + Cmd(1.25) + Space(6.25) + Alt(1) + Fn(1) + Ctrl(1) + Left + Down + Right (16u, 10 keys)
  pushRow(4, [
    [1.25, "mod"],
    [1.25, "mod"],
    [1.25, "mod"],
    [6.25, "space"],
    [1, "mod"],
    [1, "mod"],
    [1, "mod"],
    [1, "mod"],
    [1, "mod"],
    [1, "mod"],
  ]);

  return keys;
}

const MECH_65_KEYS = buildMech65Layout(); // 68 individual sculpted keycaps!
const MECH_LEFT_TYPING_KEYS = [16, 17, 18, 19, 20, 31, 32, 33, 34, 35, 45, 46, 47, 48];
const MECH_RIGHT_TYPING_KEYS = [21, 22, 23, 24, 25, 36, 37, 38, 39, 40, 49, 50, 51, 61];
const _dummy = new THREE.Object3D();
const _col = new THREE.Color();

function mechKeyColor(role: MechKeySpec["role"], isOps: boolean, pressed = false): string {
  if (pressed) return role === "enter" ? "#f0be67" : role === "esc" ? "#b4deb0" : "#4b5463";
  if (role === "esc") return "#99c693"; // Signature SageOx sage-green Esc!
  if (role === "enter") return "#d9a54c"; // Warm studio amber Enter!
  if (role === "space") return isOps ? "#343e4c" : "#3a3f48";
  if (role === "mod") return isOps ? "#222933" : "#282c34";
  return isOps ? "#2c3440" : "#343942";
}

export const MechanicalKeyboard65: React.FC<{
  position: [number, number, number];
  isOps?: boolean;
  typing?: boolean;
  typingHand?: "both" | "right";
  typingSeed?: number;
}> = ({ position, isOps = false, typing = false, typingHand = "both", typingSeed = 0 }) => {
  const instRef = useRef<THREE.InstancedMesh>(null);
  const lastPressedRef = useRef<[number, number]>([-1, -1]);
  const keyGeo = useMemo(() => getSculptedMechKeyGeo(), []);

  useLayoutEffect(() => {
    const inst = instRef.current;
    if (!inst) return;
    const keyD = 0.0192 - 0.0022;
    const keyH = 0.0095;
    MECH_65_KEYS.forEach((k, idx) => {
      _dummy.position.set(k.x, keyH * 0.5, k.z);
      _dummy.rotation.set(0, 0, 0);
      _dummy.scale.set(k.w, keyH, keyD);
      _dummy.updateMatrix();
      inst.setMatrixAt(idx, _dummy.matrix);
      _col.set(mechKeyColor(k.role, isOps, false));
      inst.setColorAt(idx, _col);
    });
    inst.instanceMatrix.needsUpdate = true;
    if (inst.instanceColor) inst.instanceColor.needsUpdate = true;
  }, [isOps]);

  // Tactile 2.8mm Cherry MX keycap depression synced with seated coworker typing bursts
  useFrame(({ clock }) => {
    const inst = instRef.current;
    if (!inst) return;
    const keyD = 0.0192 - 0.0022;
    const keyH = 0.0095;
    const [prevL, prevR] = lastPressedRef.current;

    const resetKey = (idx: number) => {
      if (idx < 0 || idx >= MECH_65_KEYS.length) return;
      const k = MECH_65_KEYS[idx];
      _dummy.position.set(k.x, keyH * 0.5, k.z);
      _dummy.rotation.set(0, 0, 0);
      _dummy.scale.set(k.w, keyH, keyD);
      _dummy.updateMatrix();
      inst.setMatrixAt(idx, _dummy.matrix);
      _col.set(mechKeyColor(k.role, isOps, false));
      inst.setColorAt(idx, _col);
    };

    if (!typing) {
      if (prevL !== -1 || prevR !== -1) {
        resetKey(prevL);
        resetKey(prevR);
        lastPressedRef.current = [-1, -1];
        inst.instanceMatrix.needsUpdate = true;
        if (inst.instanceColor) inst.instanceColor.needsUpdate = true;
      }
      return;
    }

    const sample = sampleTypingFrame(clock.elapsedTime, typingSeed);
    if (!sample.active) {
      if (prevL !== -1 || prevR !== -1) {
        resetKey(prevL);
        resetKey(prevR);
        lastPressedRef.current = [-1, -1];
        inst.instanceMatrix.needsUpdate = true;
        if (inst.instanceColor) inst.instanceColor.needsUpdate = true;
      }
      return;
    }

    const { strokeL, phaseL, strokeR, phaseR } = sample;
    const seedPos = Math.abs(typingSeed);
    const useLeft = typingHand === "both";
    const idxL = useLeft
      ? MECH_LEFT_TYPING_KEYS[(strokeL * 5 + seedPos) % MECH_LEFT_TYPING_KEYS.length]
      : -1;
    const idxR = MECH_RIGHT_TYPING_KEYS[(strokeR * 9 + seedPos) % MECH_RIGHT_TYPING_KEYS.length];

    if (prevL !== idxL) resetKey(prevL);
    if (prevR !== idxR) resetKey(prevR);

    const pressKey = (idx: number, phase: number) => {
      if (idx < 0) return;
      const k = MECH_65_KEYS[idx];
      const press = Math.max(0, Math.sin(Math.min(1, phase * 1.85) * Math.PI));
      const travel = press * 0.0028;
      _dummy.position.set(k.x, keyH * 0.5 - travel, k.z);
      _dummy.rotation.set(0, 0, 0);
      _dummy.scale.set(k.w, keyH, keyD);
      _dummy.updateMatrix();
      inst.setMatrixAt(idx, _dummy.matrix);
      _col.set(mechKeyColor(k.role, isOps, press > 0.35));
      inst.setColorAt(idx, _col);
    };

    pressKey(idxL, phaseL);
    pressKey(idxR, phaseR);
    lastPressedRef.current = [idxL, idxR];
    inst.instanceMatrix.needsUpdate = true;
    if (inst.instanceColor) inst.instanceColor.needsUpdate = true;
  });

  return (
    <group position={position} rotation={[0.085, 0, 0]}>
      {/* CNC machined dark anodized aluminum 65% frame */}
      <RoundedBox
        args={[0.332, 0.019, 0.118]}
        radius={0.0045}
        smoothness={3}
        castShadow
        receiveShadow
      >
        <meshPhysicalMaterial
          color={isOps ? "#1a2028" : "#1f2228"}
          metalness={0.78}
          roughness={0.28}
          clearcoat={0.2}
        />
      </RoundedBox>
      {/* Subtle brushed brass weight lip peeking at top-rear edge */}
      <mesh position={[0, 0.001, -0.0595]}>
        <boxGeometry args={[0.18, 0.006, 0.003]} />
        <meshStandardMaterial color="#c49c54" metalness={0.88} roughness={0.22} />
      </mesh>
      {/* Recessed matte black switch plate */}
      <mesh position={[0, 0.0095, 0]}>
        <boxGeometry args={[0.312, 0.002, 0.1]} />
        <meshStandardMaterial color="#101215" roughness={0.72} />
      </mesh>
      {/* All 68 sculpted mechanical keycaps via single GPU InstancedMesh */}
      <instancedMesh
        ref={instRef}
        args={[keyGeo, undefined, MECH_65_KEYS.length]}
        position={[0, 0.0096, 0]}
        castShadow
      >
        <meshStandardMaterial color="#ffffff" roughness={0.54} metalness={0.05} />
      </instancedMesh>
      {/* Subtle coiled braided USB-C cable running out rear-left */}
      <mesh position={[-0.085, 0.002, -0.092]} rotation={[Math.PI / 2, 0, 0.08]}>
        <cylinderGeometry args={[0.003, 0.003, 0.075, 8]} />
        <meshStandardMaterial color="#2a2f36" roughness={0.75} />
      </mesh>
      <mesh position={[-0.04, 0.004, -0.125]} rotation={[0, 0, Math.PI / 2]}>
        <cylinderGeometry args={[0.0075, 0.0075, 0.088, 12]} />
        <meshStandardMaterial color="#343b44" roughness={0.68} />
      </mesh>
    </group>
  );
};

// ==================== SCULPTED CONTOURED ERGONOMIC MOUSE ====================

export const ErgonomicMouse: React.FC<{ position: [number, number, number] }> = ({
  position,
}) => (
  <group position={position} rotation={[0, -0.06, 0]}>
    {/* Low ergonomic thumb-rest base wing (on left side for right-handed grip) */}
    <RoundedBox args={[0.074, 0.01, 0.112]} radius={0.004} smoothness={2} position={[-0.005, 0.005, 0.003]} castShadow>
      <meshStandardMaterial color="#1c1f24" roughness={0.46} metalness={0.18} />
    </RoundedBox>
    {/* Sculpted arched main palm hump */}
    <RoundedBox args={[0.062, 0.028, 0.098]} radius={0.013} smoothness={3} position={[0.001, 0.017, 0.005]} castShadow>
      <meshPhysicalMaterial color="#262a31" roughness={0.32} metalness={0.15} clearcoat={0.28} />
    </RoundedBox>
    {/* Front sloped left & right click paddles separated by crisp center channel */}
    <RoundedBox args={[0.026, 0.015, 0.044]} radius={0.005} smoothness={2} position={[-0.014, 0.017, -0.032]} rotation={[0.18, 0, 0]}>
      <meshPhysicalMaterial color="#2b3038" roughness={0.3} metalness={0.14} clearcoat={0.26} />
    </RoundedBox>
    <RoundedBox args={[0.026, 0.015, 0.044]} radius={0.005} smoothness={2} position={[0.016, 0.017, -0.032]} rotation={[0.18, 0, 0]}>
      <meshPhysicalMaterial color="#2b3038" roughness={0.3} metalness={0.14} clearcoat={0.26} />
    </RoundedBox>
    {/* Machined metallic scroll wheel */}
    <mesh position={[0.001, 0.024, -0.029]} rotation={[0, 0, Math.PI / 2]}>
      <cylinderGeometry args={[0.0068, 0.0068, 0.006, 14]} />
      <meshStandardMaterial color="#aeb4bd" metalness={0.86} roughness={0.22} />
    </mesh>
    {/* Subtle sage status micro-dot behind scroll wheel */}
    <mesh position={[0.001, 0.0312, -0.008]} rotation={[-Math.PI / 2, 0, 0]}>
      <circleGeometry args={[0.0018, 10]} />
      <meshStandardMaterial color="#99c693" emissive="#99c693" emissiveIntensity={1.6} toneMapped={false} />
    </mesh>
  </group>
);

// ==================== APPLE STUDIO DISPLAY + ARTICULATED DUAL VESA ARM ====================

export interface AppleStudioDisplayProps {
  texture: THREE.Texture;
  position: [number, number, number];
  rotation?: [number, number, number];
  active?: boolean;
  isOps?: boolean;
}

export const AppleStudioDisplay: React.FC<AppleStudioDisplayProps> = ({
  texture,
  position,
  rotation = [0, 0, 0],
  active = true,
  isOps = false,
}) => {
  const monW = 0.618;
  const monH = 0.348;
  const bezelPad = 0.022;
  const shellW = monW + bezelPad;
  const shellH = monH + bezelPad;
  const housingColor = isOps ? "#2c323b" : "#c9cfd6";

  return (
    <group position={position} rotation={rotation}>
      {/* Brushed anodized aluminum Studio Display enclosure */}
      <RoundedBox
        args={[shellW, shellH, 0.018]}
        radius={0.0065}
        smoothness={3}
        position={[0, 0, -0.009]}
        castShadow
        receiveShadow
      >
        <meshPhysicalMaterial
          color={housingColor}
          metalness={0.84}
          roughness={0.22}
          clearcoat={0.22}
          clearcoatRoughness={0.24}
        />
      </RoundedBox>

      {/* Rear top thermal ventilation slot */}
      <mesh position={[0, shellH * 0.43, -0.0184]}>
        <boxGeometry args={[shellW * 0.62, 0.006, 0.002]} />
        <meshStandardMaterial color="#181b20" roughness={0.7} />
      </mesh>

      {/* Rear VESA mount puck & silver studio medallion */}
      <mesh position={[0, -0.012, -0.022]} rotation={[Math.PI / 2, 0, 0]} castShadow>
        <cylinderGeometry args={[0.044, 0.048, 0.012, 20]} />
        <meshStandardMaterial color={isOps ? "#222730" : "#b8bec6"} metalness={0.82} roughness={0.25} />
      </mesh>
      <mesh position={[0, 0.068, -0.0185]} rotation={[0, Math.PI, 0]}>
        <circleGeometry args={[0.022, 24]} />
        <meshPhysicalMaterial
          color={isOps ? "#464e5a" : "#e2e6eb"}
          metalness={0.94}
          roughness={0.1}
        />
      </mesh>

      {/* Jet-black edge-to-edge front glass bezel */}
      <mesh position={[0, 0, 0.0005]}>
        <planeGeometry args={[shellW - 0.008, shellH - 0.008]} />
        <meshPhysicalMaterial
          color="#080a0c"
          roughness={0.08}
          metalness={0.1}
          clearcoat={0.9}
          clearcoatRoughness={0.08}
        />
      </mesh>

      {/* Tiny centered top-bezel Center Stage webcam lens */}
      <mesh position={[0, shellH / 2 - 0.0075, 0.0012]}>
        <circleGeometry args={[0.0026, 12]} />
        <meshStandardMaterial color="#1c2738" metalness={0.75} roughness={0.15} />
      </mesh>

      {/* Crisp Live 5K CanvasTexture Display */}
      <mesh position={[0, -0.001, 0.0014]}>
        <planeGeometry args={[monW, monH]} />
        <meshStandardMaterial
          map={texture}
          emissiveMap={texture}
          emissive="#ffffff"
          emissiveIntensity={active ? 0.8 : 0.34}
          roughness={0.2}
          metalness={0.04}
        />
      </mesh>
    </group>
  );
};

/** Articulated brushed-aluminum dual-monitor VESA arm with hydraulic joints & rear cable routing. */
export const ArticulatedDualVesaArm: React.FC<{ isOps?: boolean }> = ({ isOps = false }) => {
  const metal = isOps ? "#343b45" : "#c2c7ce";
  return (
    <group>
      {/* Heavy machined C-clamp desk base */}
      <RoundedBox
        args={[0.105, 0.022, 0.095]}
        radius={0.005}
        position={[0, isOps ? 0.773 : 0.779, -0.355]}
        castShadow
      >
        <meshStandardMaterial color={metal} metalness={0.82} roughness={0.24} />
      </RoundedBox>
      {/* Vertical anodized mast pole */}
      <mesh position={[0, 0.96, -0.355]} castShadow>
        <cylinderGeometry args={[0.019, 0.021, 0.37, 14]} />
        <meshStandardMaterial color={metal} metalness={0.84} roughness={0.22} />
      </mesh>
      {/* Dual collar hub */}
      <mesh position={[0, 1.03, -0.355]} castShadow>
        <cylinderGeometry args={[0.028, 0.028, 0.044, 16]} />
        <meshStandardMaterial color="#23272e" metalness={0.7} roughness={0.3} />
      </mesh>
      {/* Left & Right articulated swing arms reaching forward to VESA pucks */}
      {[-1, 1].map((side) => (
        <group key={side}>
          {/* Lower arm segment */}
          <mesh
            position={[side * 0.145, 1.035, -0.32]}
            rotation={[0, -side * 0.24, Math.PI / 2]}
            castShadow
          >
            <cylinderGeometry args={[0.012, 0.013, 0.3, 10]} />
            <meshStandardMaterial color={metal} metalness={0.84} roughness={0.22} />
          </mesh>
          {/* Mid elbow knuckle */}
          <mesh position={[side * 0.27, 1.04, -0.285]} castShadow>
            <cylinderGeometry args={[0.018, 0.018, 0.036, 12]} />
            <meshStandardMaterial color="#23272e" metalness={0.7} roughness={0.3} />
          </mesh>
          {/* Upper link to VESA mount */}
          <mesh
            position={[side * 0.305, 1.05, -0.258]}
            rotation={[0.2, -side * 0.48, Math.PI / 2]}
            castShadow
          >
            <cylinderGeometry args={[0.011, 0.011, 0.1, 10]} />
            <meshStandardMaterial color={metal} metalness={0.84} roughness={0.22} />
          </mesh>
          {/* Subtle dark braided power/Thunderbolt rear cable dropping cleanly */}
          <mesh position={[side * 0.15, 0.91, -0.34]} rotation={[0, 0, side * 0.28]}>
            <cylinderGeometry args={[0.0038, 0.0038, 0.26, 6]} />
            <meshStandardMaterial color="#181a1e" roughness={0.78} />
          </mesh>
        </group>
      ))}
    </group>
  );
};

// ==================== COFFEE STEAM, SCULPTED MUG & OPEN NOTEBOOK ====================

const _steamPos = new THREE.Vector3();

/** Distance-throttled gentle rising steam wisps above warm coffee mugs. */
export const CoffeeSteam: React.FC<{ position: [number, number, number] }> = ({ position }) => {
  const groupRef = useRef<THREE.Group>(null);
  const wisps = useMemo(
    () => [
      { phase: 0, xOff: -0.007, zOff: 0.004, speed: 0.55 },
      { phase: 2.1, xOff: 0.008, zOff: -0.005, speed: 0.48 },
      { phase: 4.2, xOff: 0.0, zOff: 0.007, speed: 0.62 },
    ],
    []
  );

  useFrame(({ clock, camera }) => {
    const g = groupRef.current;
    if (!g) return;
    g.getWorldPosition(_steamPos);
    const distSq = _steamPos.distanceToSquared(camera.position);
    if (distSq > 81) {
      // Beyond 9m hide tiny steam wisps for zero overhead
      if (g.visible) g.visible = false;
      return;
    }
    if (!g.visible) g.visible = true;
    const t = clock.elapsedTime;
    g.children.forEach((child, i) => {
      const w = wisps[i];
      if (!w) return;
      const cycle = ((t * w.speed + w.phase) % 2.4) / 2.4;
      child.position.set(
        w.xOff + Math.sin(t * 1.4 + w.phase) * 0.013,
        cycle * 0.16,
        w.zOff + Math.cos(t * 1.1 + w.phase) * 0.011
      );
      child.scale.setScalar(0.45 + cycle * 0.85);
      const mesh = child as THREE.Mesh;
      const mat = mesh.material as THREE.MeshBasicMaterial;
      mat.opacity = Math.sin(cycle * Math.PI) * 0.21;
    });
  });

  return (
    <group ref={groupRef} position={position}>
      {wisps.map((_, idx) => (
        <mesh key={idx}>
          <sphereGeometry args={[0.016, 7, 7]} />
          <meshBasicMaterial color="#fff8ee" transparent opacity={0.18} depthWrite={false} />
        </mesh>
      ))}
    </group>
  );
};

/** Ceramic stoneware mug (prefers Tripo3D ceramic_mug GLB when available, else sculpted C-handle mug). */
export const StudioCoffeeMug: React.FC<{
  position: [number, number, number];
  accentHex?: string;
  steam?: boolean;
  /** False for a mug in a coworker's hand or on the espresso machine. */
  coaster?: boolean;
}> = ({ position, accentHex = "#ece3d5", steam = true, coaster = true }) => (
  <group position={position}>
    {/* Natural cork coaster */}
    {coaster && (
      <mesh position={[0, 0.0035, 0]} receiveShadow>
        <cylinderGeometry args={[0.052, 0.052, 0.007, 18]} />
        <meshStandardMaterial color="#b38c64" roughness={0.92} />
      </mesh>
    )}
    <OptionalGLBProp
      name={["ceramic_mug", "mug"]}
      targetHeight={0.098}
      position={[0, 0.007, 0]}
      fallback={
        <group position={[0, 0.007, 0]}>
          {/* Tapered glazed stoneware mug body */}
          <mesh position={[0, 0.047, 0]} castShadow>
            <cylinderGeometry args={[0.041, 0.035, 0.094, 20]} />
            <meshPhysicalMaterial
              color="#efe7da"
              roughness={0.34}
              clearcoat={0.35}
              clearcoatRoughness={0.25}
            />
          </mesh>
          {/* Subtle glazed accent band near foot */}
          <mesh position={[0, 0.016, 0]}>
            <cylinderGeometry args={[0.0372, 0.0358, 0.016, 20]} />
            <meshStandardMaterial color={accentHex} roughness={0.45} />
          </mesh>
          {/* Sculpted C-handle */}
          <mesh position={[0.04, 0.048, 0]} rotation={[0, 0, -Math.PI / 2]} castShadow>
            <torusGeometry args={[0.025, 0.0062, 10, 16, Math.PI]} />
            <meshPhysicalMaterial color="#efe7da" roughness={0.34} clearcoat={0.35} />
          </mesh>
          {/* Rich crema espresso liquid surface */}
          <mesh position={[0, 0.088, 0]}>
            <cylinderGeometry args={[0.035, 0.035, 0.005, 16]} />
            <meshPhysicalMaterial color="#3c2214" roughness={0.14} clearcoat={0.6} />
          </mesh>
        </group>
      }
    />
    {steam && <CoffeeSteam position={[0, 0.114, 0]} />}
  </group>
);

/** Open cream linen studio notebook with ruled canvas spread, bookmark & brass fountain pen. */
export const OpenStudioNotebook: React.FC<{
  position: [number, number, number];
  rotation?: [number, number, number];
  accentHex: string;
}> = ({ position, rotation = [0, -0.16, 0], accentHex }) => {
  const pageTex = useMemo(() => getRuledNotebookTexture(), []);
  return (
    <group position={position} rotation={rotation}>
      {/* Hardbound textured linen cover */}
      <RoundedBox args={[0.25, 0.01, 0.185]} radius={0.003} smoothness={2} castShadow receiveShadow>
        <meshStandardMaterial color="#584c40" roughness={0.84} />
      </RoundedBox>
      {/* Cream ruled open page block */}
      <RoundedBox args={[0.236, 0.011, 0.172]} radius={0.002} smoothness={2} position={[0, 0.005, 0]} receiveShadow>
        <meshStandardMaterial color="#f6efe1" roughness={0.9} />
      </RoundedBox>
      {/* Ruled & sketched top spread */}
      <mesh position={[0, 0.0112, 0]} rotation={[-Math.PI / 2, 0, 0]}>
        <planeGeometry args={[0.232, 0.168]} />
        <meshStandardMaterial map={pageTex} roughness={0.88} />
      </mesh>
      {/* Woven bookmark ribbon tail */}
      <mesh position={[0.008, 0.005, 0.102]} rotation={[0.1, 0.2, 0]}>
        <boxGeometry args={[0.009, 0.0012, 0.042]} />
        <meshStandardMaterial color={accentHex} roughness={0.78} />
      </mesh>
      {/* Faceted machined brass pen resting diagonally across right page */}
      <group position={[0.078, 0.016, 0.012]} rotation={[0, 0.34, Math.PI / 2]}>
        <mesh castShadow>
          <cylinderGeometry args={[0.0046, 0.0046, 0.142, 8]} />
          <meshStandardMaterial color="#cca456" metalness={0.9} roughness={0.2} />
        </mesh>
        {/* Tapered pen nib */}
        <mesh position={[0, 0.08, 0]}>
          <coneGeometry args={[0.0045, 0.019, 8]} />
          <meshStandardMaterial color="#24272c" metalness={0.8} roughness={0.25} />
        </mesh>
      </group>
    </group>
  );
};

// ==================== FALLBACK FURNITURE & NEW DEEP STUDIO PROPS ====================

export const FallbackOfficeChair: React.FC = () => (
  <group>
    <mesh position={[0, 0.07, 0]} castShadow>
      <cylinderGeometry args={[0.028, 0.032, 0.1, 12]} />
      <meshStandardMaterial color="#2a2d32" metalness={0.55} roughness={0.38} />
    </mesh>
    {[0, 1, 2, 3, 4].map((i) => {
      const a = (i * Math.PI * 2) / 5;
      return (
        <group key={i} rotation={[0, a, 0]}>
          <mesh position={[0, 0.055, 0.16]} rotation={[0.08, 0, 0]} castShadow>
            <boxGeometry args={[0.032, 0.022, 0.3]} />
            <meshStandardMaterial color="#2b2e33" metalness={0.55} roughness={0.35} />
          </mesh>
          <mesh position={[0, 0.025, 0.29]}>
            <cylinderGeometry args={[0.024, 0.024, 0.026, 10]} />
            <meshStandardMaterial color="#181a1d" roughness={0.6} />
          </mesh>
        </group>
      );
    })}
    <mesh position={[0, 0.27, 0]} castShadow>
      <cylinderGeometry args={[0.024, 0.028, 0.36, 12]} />
      <meshStandardMaterial color="#1f2226" metalness={0.7} roughness={0.28} />
    </mesh>
    <RoundedBox args={[0.48, 0.06, 0.46]} radius={0.024} position={[0, 0.455, 0.01]} castShadow receiveShadow>
      <meshStandardMaterial color="#25282c" roughness={0.86} />
    </RoundedBox>
    <RoundedBox args={[0.46, 0.54, 0.036]} radius={0.015} position={[0, 0.78, 0.22]} rotation={[-0.08, 0, 0]} castShadow>
      <meshStandardMaterial color="#202327" roughness={0.82} />
    </RoundedBox>
  </group>
);

export const FallbackWoodChair: React.FC = () => (
  <group>
    {[
      [-0.19, -0.18],
      [0.19, -0.18],
      [-0.19, 0.19],
      [0.19, 0.19],
    ].map(([lx, lz], i) => (
      <mesh key={i} position={[lx, 0.225, lz]} castShadow>
        <cylinderGeometry args={[0.016, 0.013, 0.45, 10]} />
        <meshStandardMaterial color="#7e5836" roughness={0.54} />
      </mesh>
    ))}
    <RoundedBox args={[0.44, 0.038, 0.42]} radius={0.014} position={[0, 0.455, 0]} castShadow receiveShadow>
      <meshStandardMaterial color="#8d6540" roughness={0.5} />
    </RoundedBox>
    <RoundedBox args={[0.44, 0.18, 0.032]} radius={0.012} position={[0, 0.72, 0.19]} castShadow>
      <meshStandardMaterial color="#7e5836" roughness={0.52} />
    </RoundedBox>
  </group>
);

/** Articulated brass desk lamp (pure emissive bulb for Bloom — zero pointLights!). */
export const FallbackBrassLamp: React.FC<{ lit?: boolean }> = ({ lit = true }) => (
  <group>
    <mesh position={[0, 0.015, 0]} castShadow>
      <cylinderGeometry args={[0.085, 0.095, 0.03, 20]} />
      <meshStandardMaterial color="#b9924c" metalness={0.85} roughness={0.26} />
    </mesh>
    <mesh position={[0, 0.17, 0.02]} rotation={[0.18, 0, 0]} castShadow>
      <cylinderGeometry args={[0.011, 0.013, 0.32, 10]} />
      <meshStandardMaterial color="#c49d56" metalness={0.85} roughness={0.24} />
    </mesh>
    <mesh position={[0, 0.36, -0.05]} rotation={[-0.65, 0, 0]} castShadow>
      <cylinderGeometry args={[0.01, 0.01, 0.24, 10]} />
      <meshStandardMaterial color="#c49d56" metalness={0.85} roughness={0.24} />
    </mesh>
    <group position={[0, 0.42, -0.14]} rotation={[0.45, 0, 0]}>
      <mesh castShadow>
        <coneGeometry args={[0.085, 0.13, 20, 1, true]} />
        <meshStandardMaterial
          color="#c59e54"
          metalness={0.86}
          roughness={0.22}
          side={THREE.DoubleSide}
        />
      </mesh>
      <mesh position={[0, -0.03, 0]}>
        <sphereGeometry args={[0.032, 12, 12]} />
        <meshStandardMaterial
          color={lit ? "#fff4d4" : "#807a6d"}
          emissive={lit ? "#ffd280" : "#000000"}
          emissiveIntensity={lit ? 2.4 : 0}
          toneMapped={false}
        />
      </mesh>
    </group>
  </group>
);

export const FallbackPottedPlant: React.FC<{ tall?: boolean }> = ({ tall = false }) => {
  const s = tall ? 1 : 0.58;
  const leaves = useRef<THREE.InstancedMesh>(null);
  useLayoutEffect(() => {
    const plant = leaves.current!;
    const leaf = new THREE.Object3D();
    for (let i = 0; i < plant.count; i++) {
      // Spiral from broad, arching outer leaves to upright new growth.
      const height = i / plant.count;
      leaf.rotation.set(0, i * 2.4, 1.18 - height, "YXZ");
      leaf.scale.set(0.12, 0.31 + height * 0.27, 0.032);
      leaf.position.set(0, leaf.scale.y * 0.93, 0).applyQuaternion(leaf.quaternion);
      leaf.updateMatrix();
      plant.setMatrixAt(i, leaf.matrix);
      plant.setColorAt(i, new THREE.Color(["#397050", "#609446", "#42683b", "#739f54"][i % 4]));
    }
    plant.instanceMatrix.needsUpdate = true;
  }, []);
  return (
    <group scale={s}>
      <mesh position={[0, 0.22, 0]} castShadow receiveShadow>
        <cylinderGeometry args={[0.21, 0.16, 0.44, 18]} />
        <meshStandardMaterial color="#c59272" roughness={0.82} />
      </mesh>
      <instancedMesh ref={leaves} args={[undefined, undefined, 17]} position={[0, 0.41, 0]} castShadow>
        <sphereGeometry args={[1, 7, 6]} />
        <meshStandardMaterial roughness={0.65} />
      </instancedMesh>
    </group>
  );
};

export const FallbackEspressoMachine: React.FC = () => (
  <group>
    <mesh position={[0, 0.03, 0]} castShadow>
      <boxGeometry args={[0.64, 0.06, 0.44]} />
      <meshStandardMaterial color="#232528" metalness={0.7} roughness={0.32} />
    </mesh>
    <mesh position={[0, 0.26, -0.05]} castShadow>
      <boxGeometry args={[0.62, 0.42, 0.34]} />
      <meshStandardMaterial color="#cfd3d8" metalness={0.86} roughness={0.2} />
    </mesh>
    {[-0.315, 0.315].map((x) => (
      <mesh key={x} position={[x, 0.24, -0.04]} castShadow>
        <boxGeometry args={[0.024, 0.38, 0.36]} />
        <meshStandardMaterial color="#603d25" roughness={0.48} />
      </mesh>
    ))}
  </group>
);

/** Deep studio couch supporting Tripo3D `studio_couch` GLB with warm mid-century fallback. */
export const StudioCouchProp: React.FC<{
  position: [number, number, number];
  rotation?: [number, number, number];
}> = ({ position, rotation = [0, 0, 0] }) => (
  <group position={position} rotation={rotation}>
    <OptionalGLBProp
      name={["studio_couch", "couch", "sofa"]}
      targetHeight={0.84}
      fallback={
        <group>
          {/* Tapered walnut mid-century base plinth + legs */}
          <RoundedBox args={[2.16, 0.12, 0.88]} radius={0.02} position={[0, 0.22, 0]} castShadow receiveShadow>
            <meshStandardMaterial color="#5c3a22" roughness={0.5} />
          </RoundedBox>
          {[
            [-0.96, -0.34],
            [0.96, -0.34],
            [-0.96, 0.34],
            [0.96, 0.34],
          ].map(([lx, lz], i) => (
            <mesh key={i} position={[lx, 0.09, lz]} castShadow>
              <cylinderGeometry args={[0.024, 0.018, 0.18, 10]} />
              <meshStandardMaterial color="#4e311d" roughness={0.5} />
            </mesh>
          ))}
          {/* 3 plush warm oatmeal bouclé seat cushions */}
          {[-0.64, 0, 0.64].map((cx) => (
            <RoundedBox
              key={cx}
              args={[0.62, 0.19, 0.78]}
              radius={0.06}
              smoothness={3}
              position={[cx, 0.37, 0.03]}
              castShadow
              receiveShadow
            >
              <meshStandardMaterial color="#d8cec0" roughness={0.92} />
            </RoundedBox>
          ))}
          {/* Tufted backrest cushions */}
          {[-0.64, 0, 0.64].map((cx) => (
            <RoundedBox
              key={`b-${cx}`}
              args={[0.62, 0.42, 0.19]}
              radius={0.06}
              smoothness={3}
              position={[cx, 0.62, -0.31]}
              rotation={[0.1, 0, 0]}
              castShadow
            >
              <meshStandardMaterial color="#d4c9ba" roughness={0.92} />
            </RoundedBox>
          ))}
          {/* Sculpted side armrests */}
          {[-1.02, 1.02].map((ax) => (
            <RoundedBox
              key={ax}
              args={[0.14, 0.38, 0.84]}
              radius={0.05}
              smoothness={3}
              position={[ax, 0.47, 0]}
              castShadow
            >
              <meshStandardMaterial color="#d1c6b7" roughness={0.92} />
            </RoundedBox>
          ))}
          {/* Sage & terracotta accent throw pillows */}
          <RoundedBox args={[0.32, 0.32, 0.1]} radius={0.04} position={[-0.78, 0.56, -0.14]} rotation={[0.18, 0.25, 0.1]} castShadow>
            <meshStandardMaterial color="#738f6e" roughness={0.88} />
          </RoundedBox>
          <RoundedBox args={[0.3, 0.3, 0.1]} radius={0.04} position={[0.78, 0.56, -0.14]} rotation={[0.18, -0.22, -0.08]} castShadow>
            <meshStandardMaterial color="#b86c4b" roughness={0.88} />
          </RoundedBox>
        </group>
      }
    />
  </group>
);

/** Styled architectural bookshelf supporting Tripo3D `bookshelf_styled` GLB with walnut/steel fallback. */
export const StyledBookshelfProp: React.FC<{
  position: [number, number, number];
  rotation?: [number, number, number];
}> = ({ position, rotation = [0, 0, 0] }) => (
  <group position={position} rotation={rotation}>
    <OptionalGLBProp
      name={["bookshelf_styled", "bookshelf"]}
      targetHeight={2.12}
      fallback={
        <group>
          {/* Matte blackened steel vertical uprights */}
          {[
            [-0.78, -0.18],
            [0.78, -0.18],
            [-0.78, 0.18],
            [0.78, 0.18],
          ].map(([ux, uz], i) => (
            <mesh key={i} position={[ux, 1.06, uz]} castShadow>
              <boxGeometry args={[0.028, 2.12, 0.028]} />
              <meshStandardMaterial color="#1f2226" metalness={0.62} roughness={0.38} />
            </mesh>
          ))}
          {/* 5 oiled walnut shelves + curated books & stoneware vases */}
          {[0.24, 0.68, 1.12, 1.56, 2.0].map((sy, rowIdx) => (
            <group key={rowIdx} position={[0, sy, 0]}>
              <RoundedBox args={[1.62, 0.036, 0.38]} radius={0.006} castShadow receiveShadow>
                <meshStandardMaterial color="#6e4a2d" roughness={0.48} />
              </RoundedBox>
              {/* Curated vertical book stacks */}
              {rowIdx < 4 &&
                [-0.58, -0.49, -0.41, -0.34, 0.18, 0.26, 0.35].map((bx, bi) => {
                  const h = 0.22 + ((rowIdx * 3 + bi) % 4) * 0.03;
                  const cols = ["#455a47", "#b8744e", "#3d485c", "#d2c3aa", "#7c5840", "#99a3d2", "#83967a"];
                  return (
                    <mesh key={bi} position={[bx + (rowIdx % 2) * 0.12, h / 2 + 0.018, 0]} castShadow>
                      <boxGeometry args={[0.048, h, 0.24]} />
                      <meshStandardMaterial color={cols[(rowIdx + bi) % cols.length]} roughness={0.78} />
                    </mesh>
                  );
                })}
              {/* Accent stoneware vessel */}
              {rowIdx % 2 === 1 && (
                <mesh position={[0.56, 0.115, 0]} castShadow>
                  <cylinderGeometry args={[0.055, 0.075, 0.19, 16]} />
                  <meshStandardMaterial color={rowIdx === 1 ? "#e6dccb" : "#99c693"} roughness={0.5} />
                </mesh>
              )}
            </group>
          ))}
        </group>
      }
    />
  </group>
);

// ==================== COMPLETE WORKSTATION HARDWARE KIT PER SEAT ====================

export const StudioDeskKit: React.FC<{
  seat: SeatSlot;
  isPaused?: boolean;
  /** The coworker brought a coffee back from the café in the last few minutes: the mug steams. */
  freshCoffee?: boolean;
  isTyping?: boolean;
  typingHand?: "both" | "right";
  typingSeed?: number;
  callPhase?: PhoneCallVisualPhase;
  phoneInHand?: boolean;
  deskUnlock?: DeskUnlockKind;
  onFire?: boolean;
}> = ({
  seat,
  isPaused = false,
  freshCoffee = false,
  isTyping = false,
  typingHand = "both",
  typingSeed = 0,
  callPhase = "idle",
  phoneInHand = false,
  deskUnlock = "none",
  onFire = false,
}) => {
  const { materials } = useStudioAssets();
  const hasHeadphones = (typingSeed + seat.id.length) % 2 === 0;
  const phoneSpot = getDeskPhoneLocal(seat);

  if (seat.kind === "dual-desk") {
    return (
      <group position={seat.deskPos} rotation={[0, seat.yaw, 0]}>
        {/* Rich oiled American walnut tabletop (1.80m × 0.052m × 0.86m) */}
        <RoundedBox
          args={[1.8, 0.052, 0.86]}
          radius={0.008}
          smoothness={3}
          position={[0, 0.742, 0]}
          castShadow
          receiveShadow
        >
          <meshPhysicalMaterial
            color="#8d603b"
            map={materials.walnut.map}
            normalMap={materials.walnut.normalMap}
            bumpMap={materials.walnut.bumpMap}
            bumpScale={materials.walnut.bumpScale ?? 0.008}
            roughnessMap={materials.walnut.roughnessMap}
            roughness={0.44}
            metalness={0.04}
            clearcoat={0.16}
            clearcoatRoughness={0.35}
          />
        </RoundedBox>
        {/* Recessed chamfered underside apron */}
        <mesh position={[0, 0.708, 0]} castShadow>
          <boxGeometry args={[1.72, 0.018, 0.78]} />
          <meshStandardMaterial color="#3c2617" roughness={0.55} />
        </mesh>

        {/* Brushed dark architectural steel frame legs */}
        {[-0.8, 0.8].map((x) => (
          <group key={x} position={[x, 0, 0]}>
            <mesh position={[0, 0.355, -0.32]} castShadow>
              <boxGeometry args={[0.04, 0.71, 0.04]} />
              <meshStandardMaterial color="#22252a" metalness={0.65} roughness={0.34} />
            </mesh>
            <mesh position={[0, 0.355, 0.32]} castShadow>
              <boxGeometry args={[0.04, 0.71, 0.04]} />
              <meshStandardMaterial color="#22252a" metalness={0.65} roughness={0.34} />
            </mesh>
            <mesh position={[0, 0.03, 0]} castShadow>
              <boxGeometry args={[0.04, 0.034, 0.68]} />
              <meshStandardMaterial color="#22252a" metalness={0.65} roughness={0.34} />
            </mesh>
          </group>
        ))}

        {/* Under-desk drawer pedestal on left */}
        <RoundedBox args={[0.36, 0.54, 0.52]} radius={0.012} position={[-0.58, 0.29, -0.04]} castShadow receiveShadow>
          <meshStandardMaterial color="#26292e" roughness={0.55} metalness={0.25} />
        </RoundedBox>

        {/* Stitched charcoal wool-felt desk mat with crisp 4-sided stitched trim */}
        <group position={[0, 0.77, 0.14]}>
          <RoundedBox args={[0.92, 0.005, 0.4]} radius={0.0025} receiveShadow>
            <meshStandardMaterial color="#23262b" roughness={0.94} />
          </RoundedBox>
          <mesh position={[0, 0.0028, 0.191]}>
            <boxGeometry args={[0.896, 0.0008, 0.002]} />
            <meshStandardMaterial color="#3c4048" roughness={0.9} />
          </mesh>
          <mesh position={[0, 0.0028, -0.191]}>
            <boxGeometry args={[0.896, 0.0008, 0.002]} />
            <meshStandardMaterial color="#3c4048" roughness={0.9} />
          </mesh>
          <mesh position={[-0.448, 0.0028, 0]}>
            <boxGeometry args={[0.002, 0.0008, 0.382]} />
            <meshStandardMaterial color="#3c4048" roughness={0.9} />
          </mesh>
          <mesh position={[0.448, 0.0028, 0]}>
            <boxGeometry args={[0.002, 0.0008, 0.382]} />
            <meshStandardMaterial color="#3c4048" roughness={0.9} />
          </mesh>
        </group>

        {/* Sculpted 65% Mechanical Keyboard (68 instanced beveled keycaps, sage Esc + amber Enter!) */}
        <MechanicalKeyboard65
          position={[-0.045, 0.783, 0.16]}
          typing={isTyping}
          typingHand={typingHand}
          typingSeed={typingSeed}
        />

        {/* Workstation smartphone on MagSafe charging puck (lights up & rings when called!) */}
        <DeskPhoneStation
          position={phoneSpot.pos}
          rotationY={phoneSpot.rotY}
          callPhase={callPhase}
          inHand={phoneInHand}
        />

        {/* Optional sculptural over-ear studio headphones on walnut desk stand */}
        {hasHeadphones && (
          <OptionalGLBProp
            name={["desk_headphones"]}
            targetHeight={0.25}
            position={[-0.72, 0.768, -0.14]}
            rotation={[0, 0.45, 0]}
            fallback={null}
          />
        )}

        {/* Contoured Ergonomic Wireless Mouse */}
        <ErgonomicMouse position={[0.275, 0.773, 0.17]} />

        {/* Articulated brushed-aluminum dual-monitor VESA arm */}
        <ArticulatedDualVesaArm />

        {/* Curated walnut & brass valet organizer (alternating with open linen notebook) */}
        {!hasHeadphones ? (
          <OptionalGLBProp
            name={["desk_valet"]}
            targetHeight={0.14}
            position={[0.53, 0.77, 0.14]}
            rotation={[0, -0.22, 0]}
            fallback={<OpenStudioNotebook position={[0.53, 0.772, 0.18]} accentHex={seat.accentHex} />}
          />
        ) : (
          <OpenStudioNotebook position={[0.53, 0.772, 0.18]} accentHex={seat.accentHex} />
        )}

        {/* Ceramic coffee mug with C-handle, steaming while the coffee is fresh */}
        <StudioCoffeeMug
          position={[-0.64, 0.768, 0.14]}
          accentHex={seat.accentHex}
          steam={freshCoffee}
        />

        {/* Earned coworker tier desk prop (succulent -> brass star -> golden trophy!) */}
        <DeskProgressionProp
          kind={deskUnlock}
          onFire={onFire}
          position={[0.68, 0.768, 0.04]}
        />

        {/* Articulated brass desk lamp on right-rear corner (emissive glow only, zero pointLights!) */}
        <group position={[0.74, 0.768, -0.22]} rotation={[0, -0.85, 0]}>
          <OptionalGLBProp
            name={["desk_lamp", "lamp"]}
            targetHeight={0.46}
            fallback={<FallbackBrassLamp lit={!isPaused} />}
          />
        </group>

        {/* Ergonomic mesh chair facing monitors (local -Z) */}
        <group position={seat.seatLocal}>
          <OptionalGLBProp
            name={["office_chair", "chair"]}
            targetHeight={1.04}
            rotation={[0, Math.PI, 0]}
            fallback={<FallbackOfficeChair />}
          />
        </group>
      </group>
    );
  }

  if (seat.kind === "cafe-booth") {
    return (
      <group position={seat.deskPos} rotation={[0, seat.yaw, 0]}>
        {/* Rich oiled walnut pedestal café table */}
        <RoundedBox
          args={[0.96, 0.048, 0.76]}
          radius={0.012}
          smoothness={3}
          position={[0, 0.735, -0.1]}
          castShadow
          receiveShadow
        >
          <meshPhysicalMaterial
            color="#8d603b"
            map={materials.walnut.map}
            normalMap={materials.walnut.normalMap}
            roughnessMap={materials.walnut.roughnessMap}
            roughness={0.44}
            metalness={0.04}
            clearcoat={0.16}
            clearcoatRoughness={0.35}
          />
        </RoundedBox>
        <mesh position={[0, 0.36, -0.1]} castShadow>
          <cylinderGeometry args={[0.038, 0.046, 0.71, 14]} />
          <meshStandardMaterial color="#212327" metalness={0.7} roughness={0.32} />
        </mesh>
        <mesh position={[0, 0.016, -0.1]} receiveShadow>
          <cylinderGeometry args={[0.26, 0.28, 0.032, 20]} />
          <meshStandardMaterial color="#1d1f23" metalness={0.68} roughness={0.36} />
        </mesh>

        {/* Ceramic cappuccino cup & saucer beside MacBook Pro */}
        <StudioCoffeeMug
          position={[0.31, 0.76, -0.06]}
          accentHex={seat.accentHex}
          steam={freshCoffee}
        />

        <DeskProgressionProp
          kind={deskUnlock}
          onFire={onFire}
          position={[-0.34, 0.76, -0.26]}
        />

        {/* Workstation smartphone on MagSafe charging puck */}
        <DeskPhoneStation
          position={phoneSpot.pos}
          rotationY={phoneSpot.rotY}
          callPhase={callPhase}
          inHand={phoneInHand}
        />

        {/* Sculpted tufted cognac-leather café banquette (Tripo v3.5 GLB with architectural fallback) */}
        <group position={[0, 0, 0.62]}>
          <OptionalGLBProp
            name={["cafe_banquette"]}
            targetHeight={0.96}
            rotation={[0, 0, 0]}
            fallback={
              <group>
                <RoundedBox args={[1.24, 0.26, 0.52]} radius={0.02} smoothness={2} position={[0, 0.13, 0.01]} castShadow receiveShadow>
                  <meshStandardMaterial color="#462d1c" roughness={0.56} />
                </RoundedBox>
                <RoundedBox
                  args={[1.3, 0.2, 0.58]}
                  radius={0.07}
                  smoothness={4}
                  position={[0, 0.355, -0.02]}
                  castShadow
                  receiveShadow
                >
                  <meshPhysicalMaterial
                    color="#9a522b"
                    bumpMap={materials.leather.bumpMap}
                    bumpScale={0.01}
                    roughness={0.48}
                    metalness={0.02}
                    clearcoat={0.15}
                    clearcoatRoughness={0.42}
                  />
                </RoundedBox>
                {[-0.45, -0.15, 0.15, 0.45].map((cx) => (
                  <RoundedBox
                    key={cx}
                    args={[0.295, 0.54, 0.17]}
                    radius={0.07}
                    smoothness={4}
                    position={[cx, 0.69, 0.2]}
                    rotation={[-0.06, 0, 0]}
                    castShadow
                    receiveShadow
                  >
                    <meshPhysicalMaterial
                      color="#9a522b"
                      bumpMap={materials.leather.bumpMap}
                      bumpScale={0.01}
                      roughness={0.46}
                      metalness={0.02}
                      clearcoat={0.15}
                      clearcoatRoughness={0.42}
                    />
                  </RoundedBox>
                ))}
                <RoundedBox args={[1.28, 0.52, 0.05]} radius={0.015} position={[0, 0.68, 0.27]} castShadow>
                  <meshStandardMaterial color="#4a301e" roughness={0.54} />
                </RoundedBox>
              </group>
            }
          />
        </group>
      </group>
    );
  }

  if (seat.kind === "cafe-bistro") {
    return (
      <group position={seat.deskPos} rotation={[0, seat.yaw, 0]}>
        {/* Round oiled-walnut bistro table with brass-ringed edge & cast-iron pedestal */}
        <mesh position={[0, 0.735, -0.08]} castShadow receiveShadow>
          <cylinderGeometry args={[0.48, 0.48, 0.044, 28]} />
          <meshPhysicalMaterial
            color="#8d603b"
            map={materials.walnut.map}
            normalMap={materials.walnut.normalMap}
            roughness={0.42}
            clearcoat={0.18}
          />
        </mesh>
        {/* Subtle brushed brass rim trim */}
        <mesh position={[0, 0.735, -0.08]} rotation={[Math.PI / 2, 0, 0]}>
          <torusGeometry args={[0.481, 0.008, 8, 32]} />
          <meshStandardMaterial color="#c49d56" metalness={0.86} roughness={0.24} />
        </mesh>
        <mesh position={[0, 0.36, -0.08]} castShadow>
          <cylinderGeometry args={[0.032, 0.04, 0.71, 14]} />
          <meshStandardMaterial color="#212327" metalness={0.72} roughness={0.32} />
        </mesh>
        <mesh position={[0, 0.016, -0.08]} receiveShadow>
          <cylinderGeometry args={[0.25, 0.27, 0.032, 20]} />
          <meshStandardMaterial color="#1c1e22" metalness={0.7} roughness={0.34} />
        </mesh>

        {/* Warm stoneware coffee cup */}
        <StudioCoffeeMug
          position={[0.29, 0.757, -0.04]}
          accentHex={seat.accentHex}
          steam={freshCoffee}
        />

        {/* Workstation smartphone on MagSafe charging puck */}
        <DeskPhoneStation
          position={phoneSpot.pos}
          rotationY={phoneSpot.rotY}
          callPhase={callPhase}
          inHand={phoneInHand}
        />

        {/* Real Poly Haven wood dining chair tucked snugly beneath seated avatar */}
        <group position={[seat.seatLocal[0], seat.seatLocal[1], seat.seatLocal[2] - 0.01]}>
          <OptionalGLBProp
            name={["wood_chair"]}
            targetHeight={0.94}
            rotation={[0, Math.PI, 0]}
            fallback={<FallbackWoodChair />}
          />
        </group>
      </group>
    );
  }

  if (seat.kind === "conservatory-laptop") {
    return (
      <group position={seat.deskPos} rotation={[0, seat.yaw, 0]}>
        {/* Real Poly Haven wood dining chair facing communal travertine table */}
        <group position={[seat.seatLocal[0], seat.seatLocal[1], seat.seatLocal[2] - 0.01]}>
          <OptionalGLBProp
            name={["wood_chair"]}
            targetHeight={0.94}
            rotation={[0, Math.PI, 0]}
            fallback={<FallbackWoodChair />}
          />
        </group>
        {/* Ceramic herbal tea mug */}
        <StudioCoffeeMug
          position={[0.29, 0.774, -0.08]}
          accentHex={seat.accentHex}
          steam={freshCoffee}
        />

        <DeskProgressionProp
          kind={deskUnlock}
          onFire={onFire}
          position={[0.32, 0.774, -0.26]}
        />

        {/* Workstation smartphone on MagSafe charging puck */}
        <DeskPhoneStation
          position={phoneSpot.pos}
          rotationY={phoneSpot.rotY}
          callPhase={callPhase}
          inHand={phoneInHand}
        />
      </group>
    );
  }

  // ops-console (Mission Control dual Studio Display workstation)
  return (
    <group position={seat.deskPos} rotation={[0, seat.yaw, 0]}>
      {/* Dark stitched console pad */}
      <RoundedBox args={[0.88, 0.005, 0.38]} radius={0.0025} position={[0, 0.764, 0.14]} receiveShadow>
        <meshStandardMaterial color="#141921" roughness={0.9} />
      </RoundedBox>

      {/* 65% Mechanical Keyboard (Ops slate colorway with sage Esc & amber Enter) */}
      <MechanicalKeyboard65
        position={[-0.045, 0.777, 0.14]}
        isOps
        typing={isTyping}
        typingHand={typingHand}
        typingSeed={typingSeed}
      />

      {/* Workstation smartphone on MagSafe charging puck */}
      <DeskPhoneStation
        position={phoneSpot.pos}
        rotationY={phoneSpot.rotY}
        callPhase={callPhase}
        inHand={phoneInHand}
      />

      {/* Optional studio headphones on Ops console */}
      {hasHeadphones && (
        <OptionalGLBProp
          name={["desk_headphones"]}
          targetHeight={0.25}
          position={[-0.56, 0.762, -0.06]}
          rotation={[0, 0.35, 0]}
          fallback={null}
        />
      )}

      {/* Contoured ergonomic mouse */}
      <ErgonomicMouse position={[0.265, 0.767, 0.15]} />

      {/* Articulated dark anodized VESA dual-monitor arm */}
      <ArticulatedDualVesaArm isOps />

      {/* Precision anodized silver Apple Mac Mini tucked cleanly beneath right Studio Display */}
      <MacMiniUnit
        position={[0.28, 0.762, -0.22]}
        rotation={[0, -0.14, 0]}
        scale={0.82}
        ledPhase={typingSeed}
        castShadow
      />

      {/* Subtle emerald Mission Control telemetry accent strip */}
      <mesh position={[0, 0.762, -0.37]}>
        <boxGeometry args={[1.32, 0.008, 0.012]} />
        <meshStandardMaterial
          color={isPaused ? "#364642" : "#5cd49b"}
          emissive={isPaused ? "#000000" : "#5cd49b"}
          emissiveIntensity={isPaused ? 0 : 1.25}
          toneMapped={false}
        />
      </mesh>

      {/* Ceramic mug */}
      <StudioCoffeeMug
        position={[0.56, 0.761, 0.12]}
        accentHex={seat.accentHex}
        steam={freshCoffee}
      />

      <DeskProgressionProp
        kind={deskUnlock}
        onFire={onFire}
        position={[0.58, 0.761, -0.18]}
      />

      {/* Ergonomic mesh chair */}
      <group position={seat.seatLocal}>
        <OptionalGLBProp
          name={["office_chair", "chair"]}
          targetHeight={1.04}
          rotation={[0, Math.PI, 0]}
          fallback={<FallbackOfficeChair />}
        />
      </group>
    </group>
  );
};
