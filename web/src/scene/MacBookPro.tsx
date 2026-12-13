import React, { useLayoutEffect, useMemo, useRef } from "react";
import { useFrame } from "@react-three/fiber";
import { RoundedBox } from "@react-three/drei";
import * as THREE from "three";
import { sampleTypingFrame } from "./typingSync";

export interface MacBookProProps {
  /** Live Retina display CanvasTexture */
  screenTexture: THREE.Texture;
  /** Space Black or Classic Silver anodized aluminum finish */
  finish?: "space-black" | "silver";
  /** Illuminates subtle warm-white keycap backlight & webcam LED */
  active?: boolean;
  /** Animates crisp live keycap strikes synchronized with seated finger typing */
  typing?: boolean;
  /** Restricts keycap presses to right-half keys while the left hand holds a phone */
  typingHand?: "both" | "right";
  /** Deterministic phase seed so neighboring laptops type on independent rhythms */
  typingSeed?: number;
  /** Lights the tiny emerald FaceTime camera dot when active/on-call */
  cameraOn?: boolean;
  position?: [number, number, number];
  rotation?: [number, number, number];
}

interface KeycapSpec {
  x: number;
  z: number;
  w: number;
  d: number;
  isTouchId?: boolean;
}

const KEY_PITCH_X = 0.274 / 14.5; // ~18.9mm authentic Apple Magic Keyboard pitch
const KEY_PITCH_Z = 0.0181;
const KEY_GAP = 0.0019;

/** Build exact 78-key ANSI Apple MacBook Pro 16" layout with Touch ID & inverted-T arrows. */
function buildMacBook78KeyLayout(): KeycapSpec[] {
  const keys: KeycapSpec[] = [];
  const totalW = 14.5 * KEY_PITCH_X;
  const startX = -totalW / 2;
  const startZ = -((6 * KEY_PITCH_Z) / 2) + KEY_PITCH_Z * 0.5;

  const pushRow = (
    rowIdx: number,
    widths: number[],
    rowDepthScale = 1.0,
    touchIdLast = false
  ) => {
    let cursorU = 0;
    const z = startZ + rowIdx * KEY_PITCH_Z;
    const d = KEY_PITCH_Z * rowDepthScale - KEY_GAP;
    widths.forEach((u, idx) => {
      const w = u * KEY_PITCH_X - KEY_GAP;
      const x = startX + (cursorU + u * 0.5) * KEY_PITCH_X;
      keys.push({
        x,
        z,
        w,
        d,
        isTouchId: touchIdLast && idx === widths.length - 1,
      });
      cursorU += u;
    });
  };

  // Row 0: Function row (Esc 1.5u + F1..F12 + Touch ID = 14 keys)
  pushRow(0, [1.5, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1.0], 0.78, true);
  // Row 1: Number row (13×1u + Delete 1.5u = 14 keys)
  pushRow(1, [1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1.5]);
  // Row 2: QWERTY row (Tab 1.5u + 13×1u = 14 keys)
  pushRow(2, [1.5, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1]);
  // Row 3: ASDF row (Caps 1.75u + 11×1u + Return 1.75u = 13 keys)
  pushRow(3, [1.75, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1.75]);
  // Row 4: ZXCV row (L-Shift 2.25u + 10×1u + R-Shift 2.25u = 12 keys)
  pushRow(4, [2.25, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 2.25]);

  // Row 5: Bottom modifier row + wide spacebar + inverted-T arrow cluster (11 keys)
  const z5 = startZ + 5 * KEY_PITCH_Z;
  const fullD = KEY_PITCH_Z - KEY_GAP;
  const halfD = (KEY_PITCH_Z - KEY_GAP * 1.5) * 0.5;
  const modifiers = [1.0, 1.0, 1.0, 1.25, 5.0, 1.25, 1.0]; // 11.5u
  let cursorU = 0;
  for (const u of modifiers) {
    keys.push({
      x: startX + (cursorU + u * 0.5) * KEY_PITCH_X,
      z: z5,
      w: u * KEY_PITCH_X - KEY_GAP,
      d: fullD,
    });
    cursorU += u;
  }

  // Inverted-T arrow keys in final 3.0u
  const arrowW = 1.0 * KEY_PITCH_X - KEY_GAP;
  const zTopHalf = z5 - halfD * 0.5 - KEY_GAP * 0.25;
  const zBotHalf = z5 + halfD * 0.5 + KEY_GAP * 0.25;
  // Left arrow (bottom-left half-height)
  keys.push({ x: startX + (cursorU + 0.5) * KEY_PITCH_X, z: zBotHalf, w: arrowW, d: halfD });
  // Up arrow (top-middle half-height)
  keys.push({ x: startX + (cursorU + 1.5) * KEY_PITCH_X, z: zTopHalf, w: arrowW, d: halfD });
  // Down arrow (bottom-middle half-height)
  keys.push({ x: startX + (cursorU + 1.5) * KEY_PITCH_X, z: zBotHalf, w: arrowW, d: halfD });
  // Right arrow (bottom-right half-height)
  keys.push({ x: startX + (cursorU + 2.5) * KEY_PITCH_X, z: zBotHalf, w: arrowW, d: halfD });

  return keys;
}

const MACBOOK_KEYS = buildMacBook78KeyLayout();

/** Shared tapered beveled unit keycap BufferGeometry (top face slightly narrower to catch edge speculars). */
let sharedBevelKeycapGeo: THREE.BufferGeometry | null = null;
function getBevelKeycapGeometry(): THREE.BufferGeometry {
  if (sharedBevelKeycapGeo) return sharedBevelKeycapGeo;
  // Build clean 1×1×1 beveled frustum keycap centered at origin, bottom at y = -0.5, top at y = +0.5
  const b = 0.5; // base half-width
  const t = 0.43; // top half-width (bevel taper)
  const geo = new THREE.BoxGeometry(1, 1, 1);
  const pos = geo.attributes.position as THREE.BufferAttribute;
  for (let i = 0; i < pos.count; i++) {
    const y = pos.getY(i);
    if (y > 0) {
      pos.setX(i, (pos.getX(i) / b) * t);
      pos.setZ(i, (pos.getZ(i) / b) * t);
    }
  }
  geo.computeVertexNormals();
  sharedBevelKeycapGeo = geo;
  return geo;
}

/** Shared crisp micro-perforated acoustic speaker grille CanvasTexture. */
const speakerGrilleCache = new Map<string, THREE.CanvasTexture>();
function getSpeakerGrilleTexture(finish: "space-black" | "silver"): THREE.CanvasTexture {
  const existing = speakerGrilleCache.get(finish);
  if (existing) return existing;

  const W = 128;
  const H = 512;
  const c = document.createElement("canvas");
  c.width = W;
  c.height = H;
  const ctx = c.getContext("2d")!;

  ctx.fillStyle = finish === "space-black" ? "#26292e" : "#c8cdd3";
  ctx.fillRect(0, 0, W, H);

  ctx.fillStyle = finish === "space-black" ? "#0b0c0e" : "#22252a";
  const cols = 10;
  const rows = 44;
  const stepX = (W - 22) / (cols - 1);
  const stepY = (H - 28) / (rows - 1);
  for (let r = 0; r < rows; r++) {
    for (let col = 0; col < cols; col++) {
      const x = 11 + col * stepX;
      const y = 14 + r * stepY;
      ctx.beginPath();
      ctx.arc(x, y, 2.35, 0, Math.PI * 2);
      ctx.fill();
    }
  }

  const tex = new THREE.CanvasTexture(c);
  tex.anisotropy = 8;
  tex.colorSpace = THREE.SRGBColorSpace;
  tex.needsUpdate = true;
  speakerGrilleCache.set(finish, tex);
  return tex;
}

const _dummy = new THREE.Object3D();
const _keyCol = new THREE.Color();

// Left-hand and right-hand alpha + spacebar key indices in MACBOOK_KEYS for realistic live typing depression
const LEFT_TYPING_KEYS = [29, 30, 31, 32, 33, 43, 44, 45, 46, 47, 56, 57, 58, 59];
const RIGHT_TYPING_KEYS = [34, 35, 36, 37, 38, 48, 49, 50, 51, 52, 60, 61, 62, 71];

export const MacBookPro: React.FC<MacBookProProps> = ({
  screenTexture,
  finish = "space-black",
  active = true,
  typing = false,
  typingHand = "both",
  typingSeed = 0,
  cameraOn = false,
  position = [0, 0, 0],
  rotation = [0, 0, 0],
}) => {
  const keyMeshRef = useRef<THREE.InstancedMesh>(null);
  const lastPressedRef = useRef<[number, number]>([-1, -1]);
  const keyGeo = useMemo(() => getBevelKeycapGeometry(), []);
  const speakerTex = useMemo(() => getSpeakerGrilleTexture(finish), [finish]);

  const palette = useMemo(
    () =>
      finish === "space-black"
        ? {
            body: "#434954",
            bodyBelly: "#313640",
            trackpad: "#3a404a",
            trackpadEdge: "#21252c",
            emblem: "#8b95a5",
          }
        : {
            body: "#d4d9df",
            bodyBelly: "#c1c7cf",
            trackpad: "#ccd2d9",
            trackpadEdge: "#9aa1aa",
            emblem: "#eef2f7",
          },
    [finish]
  );

  // Populate all 78 beveled keycaps in a single GPU InstancedMesh
  useLayoutEffect(() => {
    const inst = keyMeshRef.current;
    if (!inst) return;
    const keyHeight = 0.0024;
    MACBOOK_KEYS.forEach((k, idx) => {
      _dummy.position.set(k.x, keyHeight * 0.5, k.z);
      _dummy.rotation.set(0, 0, 0);
      _dummy.scale.set(k.w, keyHeight, k.d);
      _dummy.updateMatrix();
      inst.setMatrixAt(idx, _dummy.matrix);
      _keyCol.set(k.isTouchId ? "#0d0f12" : "#16181c");
      inst.setColorAt(idx, _keyCol);
    });
    inst.instanceMatrix.needsUpdate = true;
    if (inst.instanceColor) inst.instanceColor.needsUpdate = true;
  }, []);

  // Animate crisp live keystrokes (1.6mm scissor-switch travel + subtle backlight catch) while typing
  useFrame(({ clock }) => {
    const inst = keyMeshRef.current;
    if (!inst) return;
    const keyHeight = 0.0024;
    const [prevL, prevR] = lastPressedRef.current;

    const resetKey = (idx: number) => {
      if (idx < 0 || idx >= MACBOOK_KEYS.length) return;
      const k = MACBOOK_KEYS[idx];
      _dummy.position.set(k.x, keyHeight * 0.5, k.z);
      _dummy.rotation.set(0, 0, 0);
      _dummy.scale.set(k.w, keyHeight, k.d);
      _dummy.updateMatrix();
      inst.setMatrixAt(idx, _dummy.matrix);
      _keyCol.set(k.isTouchId ? "#0d0f12" : "#16181c");
      inst.setColorAt(idx, _keyCol);
    };

    if (!typing || !active) {
      if (prevL !== -1 || prevR !== -1) {
        resetKey(prevL);
        resetKey(prevR);
        lastPressedRef.current = [-1, -1];
        inst.instanceMatrix.needsUpdate = true;
        if (inst.instanceColor) inst.instanceColor.needsUpdate = true;
      }
      return;
    }

    const sample = sampleTypingFrame(clock.getElapsedTime(), typingSeed);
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
      ? LEFT_TYPING_KEYS[(strokeL * 7 + seedPos) % LEFT_TYPING_KEYS.length]
      : -1;
    const idxR = RIGHT_TYPING_KEYS[(strokeR * 11 + seedPos) % RIGHT_TYPING_KEYS.length];

    if (prevL !== idxL) resetKey(prevL);
    if (prevR !== idxR) resetKey(prevR);

    const pressKey = (idx: number, phase: number) => {
      if (idx < 0) return;
      const k = MACBOOK_KEYS[idx];
      const press = Math.max(0, Math.sin(Math.min(1, phase * 1.8) * Math.PI));
      const travel = press * 0.0016;
      _dummy.position.set(k.x, keyHeight * 0.5 - travel, k.z);
      _dummy.rotation.set(0, 0, 0);
      _dummy.scale.set(k.w, keyHeight, k.d);
      _dummy.updateMatrix();
      inst.setMatrixAt(idx, _dummy.matrix);
      _keyCol.set(press > 0.35 ? "#2b303a" : "#16181c");
      inst.setColorAt(idx, _keyCol);
    };

    pressKey(idxL, phaseL);
    pressKey(idxR, phaseR);
    lastPressedRef.current = [idxL, idxR];
    inst.instanceMatrix.needsUpdate = true;
    if (inst.instanceColor) inst.instanceColor.needsUpdate = true;
  });

  // Dimensions: authentic Apple MacBook Pro 16" (0.355m × 0.016m × 0.248m)
  const baseW = 0.355;
  const baseH = 0.013;
  const baseD = 0.248;
  const lidW = 0.355;
  const lidH = 0.236;
  const lidOpenRad = -((108 - 90) * Math.PI) / 180; // 108° open angle

  return (
    <group position={position} rotation={rotation}>
      {/* ==================== MACHINED ALUMINUM UNIBODY BASE ==================== */}
      {/* 4 low-profile matte-black rubber feet grounding chassis cleanly at y = 0 */}
      {[
        [-0.142, -0.095],
        [0.142, -0.095],
        [-0.142, 0.095],
        [0.142, 0.095],
      ].map(([fx, fz], i) => (
        <mesh key={i} position={[fx, 0.0014, fz]}>
          <cylinderGeometry args={[0.011, 0.012, 0.0028, 12]} />
          <meshStandardMaterial color="#111214" roughness={0.92} />
        </mesh>
      ))}

      {/* Sculpted lower belly taper */}
      <RoundedBox
        args={[baseW - 0.018, 0.004, baseD - 0.018]}
        radius={0.002}
        smoothness={2}
        position={[0, 0.0042, 0]}
        receiveShadow
      >
        <meshPhysicalMaterial
          color={palette.bodyBelly}
          metalness={0.82}
          roughness={0.28}
          clearcoat={0.2}
        />
      </RoundedBox>

      {/* Main machined Space Black / Silver aluminum unibody chassis */}
      <RoundedBox
        args={[baseW, baseH, baseD]}
        radius={0.006}
        smoothness={3}
        position={[0, 0.0095, 0]}
        castShadow
        receiveShadow
      >
        <meshPhysicalMaterial
          color={palette.body}
          metalness={0.82}
          roughness={0.24}
          clearcoat={0.25}
          clearcoatRoughness={0.22}
        />
      </RoundedBox>

      {/* Front-center signature thumb-open cutout recess */}
      <mesh position={[0, 0.0138, baseD / 2 - 0.002]}>
        <boxGeometry args={[0.068, 0.0048, 0.007]} />
        <meshStandardMaterial color="#14161a" metalness={0.6} roughness={0.4} />
      </mesh>

      {/* Side precision ports (left: MagSafe + 2× Thunderbolt; right: HDMI + TB + SD) */}
      {[-0.072, -0.044, -0.024].map((pz, i) => (
        <mesh key={`lp-${i}`} position={[-baseW / 2 - 0.0003, 0.0095, pz]}>
          <boxGeometry args={[0.0012, i === 0 ? 0.0038 : 0.0028, i === 0 ? 0.014 : 0.009]} />
          <meshStandardMaterial color="#0b0c0e" roughness={0.6} />
        </mesh>
      ))}
      {[-0.07, -0.044, -0.016].map((pz, i) => (
        <mesh key={`rp-${i}`} position={[baseW / 2 + 0.0003, 0.0095, pz]}>
          <boxGeometry args={[0.0012, 0.0028, i === 2 ? 0.022 : 0.012]} />
          <meshStandardMaterial color="#0b0c0e" roughness={0.6} />
        </mesh>
      ))}

      {/* ==================== RECESSED KEYBOARD WELL + 78 INSTANCED KEYCAPS ==================== */}
      <group position={[0, 0.0161, -0.044]}>
        {/* Matte jet-black anodized keyboard well */}
        <mesh position={[0, -0.0002, 0]}>
          <boxGeometry args={[0.282, 0.0012, 0.114]} />
          <meshStandardMaterial color="#0e1013" roughness={0.62} metalness={0.2} />
        </mesh>

        {/* Subtle warm-white under-keycap backlight glow layer */}
        <mesh position={[0, 0.0005, 0]} rotation={[-Math.PI / 2, 0, 0]}>
          <planeGeometry args={[0.273, 0.106]} />
          <meshStandardMaterial
            color="#1c1914"
            emissive="#ffe7c2"
            emissiveIntensity={active ? 0.55 : 0.04}
            roughness={0.8}
          />
        </mesh>

        {/* All 78 individual beveled keycaps in a single GPU InstancedMesh */}
        <instancedMesh
          ref={keyMeshRef}
          args={[keyGeo, undefined, MACBOOK_KEYS.length]}
          position={[0, 0.0006, 0]}
        >
          <meshStandardMaterial
            color="#ffffff"
            roughness={0.44}
            metalness={0.08}
          />
        </instancedMesh>

        {/* Subtle circular tactile ring highlight on Touch ID button (top-right key) */}
        <mesh position={[0.1275, 0.0032, -0.0452]} rotation={[-Math.PI / 2, 0, 0]}>
          <ringGeometry args={[0.0046, 0.0056, 20]} />
          <meshStandardMaterial color="#3c4048" metalness={0.7} roughness={0.25} />
        </mesh>
      </group>

      {/* ==================== FLANKING MICRO-PERFORATED SPEAKER GRILLES ==================== */}
      {[-0.156, 0.156].map((sx, idx) => (
        <mesh key={idx} position={[sx, 0.0162, -0.044]} rotation={[-Math.PI / 2, 0, 0]}>
          <planeGeometry args={[0.024, 0.112]} />
          <meshStandardMaterial
            map={speakerTex}
            roughness={0.38}
            metalness={0.65}
          />
        </mesh>
      ))}

      {/* ==================== FLUSH GLASS FORCE TOUCH TRACKPAD (0.155m × 0.095m) ==================== */}
      <group position={[0, 0.0161, 0.068]}>
        {/* Chamfered hairline perimeter highlight */}
        <mesh position={[0, 0, 0]} rotation={[-Math.PI / 2, 0, 0]}>
          <planeGeometry args={[0.157, 0.097]} />
          <meshStandardMaterial color={palette.trackpadEdge} roughness={0.3} metalness={0.7} />
        </mesh>
        {/* Satin glass touch surface */}
        <mesh position={[0, 0.0003, 0]} rotation={[-Math.PI / 2, 0, 0]}>
          <planeGeometry args={[0.154, 0.094]} />
          <meshPhysicalMaterial
            color={palette.trackpad}
            metalness={0.26}
            roughness={0.16}
            clearcoat={0.72}
            clearcoatRoughness={0.14}
          />
        </mesh>
      </group>

      {/* ==================== DARK CLUTCH HINGE BARREL ==================== */}
      <mesh position={[0, 0.0145, -baseD / 2 + 0.007]} rotation={[0, 0, Math.PI / 2]}>
        <cylinderGeometry args={[0.0052, 0.0052, 0.244, 14]} />
        <meshStandardMaterial color="#121417" metalness={0.45} roughness={0.42} />
      </mesh>

      {/* ==================== ULTRA-THIN CHAMFERED DISPLAY LID (108° OPEN) ==================== */}
      <group position={[0, 0.0155, -baseD / 2 + 0.008]} rotation={[lidOpenRad, 0, 0]}>
        {/* Machined anodized aluminum rear display lid with crisp metallic sheen */}
        <RoundedBox
          args={[lidW, lidH, 0.0048]}
          radius={0.0024}
          smoothness={3}
          position={[0, lidH / 2, -0.0025]}
          castShadow
        >
          <meshPhysicalMaterial
            color={palette.body}
            metalness={0.76}
            roughness={0.26}
            clearcoat={0.28}
            clearcoatRoughness={0.18}
            envMapIntensity={1.35}
          />
        </RoundedBox>

        {/* Subtle anodized perimeter bevel trim & rear rubber hinge gasket */}
        <mesh position={[0, 0.005, -0.0049]}>
          <boxGeometry args={[lidW - 0.036, 0.007, 0.0012]} />
          <meshStandardMaterial color="#181b20" roughness={0.55} metalness={0.3} />
        </mesh>

        {/* Sleek mirror-polished metallic emblem (precision ring + inner facet) on outer rear lid */}
        <group position={[0, lidH * 0.53, -0.0052]} rotation={[0, Math.PI, 0]}>
          <mesh>
            <ringGeometry args={[0.0125, 0.0165, 32]} />
            <meshPhysicalMaterial
              color={palette.emblem}
              metalness={0.96}
              roughness={0.07}
              clearcoat={0.9}
              envMapIntensity={1.6}
            />
          </mesh>
          <mesh position={[0, 0, 0.0001]} rotation={[0, 0, Math.PI / 4]}>
            <planeGeometry args={[0.011, 0.011]} />
            <meshPhysicalMaterial
              color={palette.emblem}
              metalness={0.96}
              roughness={0.07}
              clearcoat={0.9}
              envMapIntensity={1.6}
            />
          </mesh>
        </group>

        {/* Full-bleed jet-black glossy glass front display bezel */}
        <mesh position={[0, lidH / 2, 0.0002]}>
          <planeGeometry args={[lidW - 0.006, lidH - 0.006]} />
          <meshPhysicalMaterial
            color="#07080a"
            roughness={0.08}
            metalness={0.08}
            clearcoat={0.9}
            clearcoatRoughness={0.08}
          />
        </mesh>

        {/* Crisp Live Retina Display seated cleanly inside bezel */}
        <mesh position={[0, lidH / 2 + 0.001, 0.0008]}>
          <planeGeometry args={[lidW - 0.015, lidH - 0.018]} />
          <meshStandardMaterial
            map={screenTexture}
            emissiveMap={screenTexture}
            emissive="#ffffff"
            emissiveIntensity={active ? 0.85 : 0.32}
            roughness={0.18}
            metalness={0.04}
          />
        </mesh>

        {/* Signature Apple MacBook Pro top-center Camera Notch + active green webcam LED */}
        <group position={[0, lidH - 0.012, 0.0012]}>
          <mesh>
            <planeGeometry args={[0.036, 0.0095]} />
            <meshBasicMaterial color="#050607" />
          </mesh>
          {/* Tiny camera lens glass */}
          <mesh position={[-0.003, 0.0002, 0.0003]}>
            <circleGeometry args={[0.0018, 12]} />
            <meshStandardMaterial color="#1a2433" metalness={0.7} roughness={0.15} />
          </mesh>
          {/* Tiny glowing green webcam status indicator when active or on-call */}
          <mesh position={[0.005, 0.0002, 0.0003]}>
            <circleGeometry args={[0.0012, 10]} />
            <meshStandardMaterial
              color={cameraOn || active ? "#42f083" : "#152119"}
              emissive={cameraOn || active ? "#42f083" : "#000000"}
              emissiveIntensity={cameraOn ? 3.0 : active ? 1.5 : 0}
              toneMapped={false}
            />
          </mesh>
        </group>
      </group>
    </group>
  );
};
