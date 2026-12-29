import React, { useEffect, useMemo, useRef } from "react";
import { useFrame } from "@react-three/fiber";
import * as THREE from "three";
import {
  CONSERVATORY_TABLES,
  hashId,
  LOFT_ISLANDS,
  OPS_CONSOLE_ROWS,
  STUDIO_LANDMARKS,
  type CoworkerPlacement,
} from "../data/seats";
import {
  computeCoworkerProgression,
  type StudioMomentum,
} from "../data/gamification";
import type { SeatSlot, StageResponse, StudioAtmosphere } from "../types";
import { OptionalGLBProp, RoundedBox, useStudioAssets } from "./AssetKit";
import type { PhoneCallVisualPhase } from "./DeskPhone";
import {
  LoftTrophyShelf,
  ShippingBellProp,
  SpinningVinylDeck,
} from "./GamificationProps";
import { LiveWhiteboard } from "./LiveWhiteboard";
import { OpsConsoleComputePod, OpsNorthWallLab, OpsRackWall } from "./OpsBayHardware";
import { createSunlitExteriorTexture } from "./proceduralTextures";
import { isCoworkerActivelyTyping } from "./typingSync";
import {
  FallbackEspressoMachine,
  FallbackPottedPlant,
  StudioCouchProp,
  StudioDeskKit,
  StyledBookshelfProp,
} from "./WorkstationKit";

/** Reusable steel-framed multi-pane industrial window with painted golden-hour exterior backdrop. */
const IndustrialWindow: React.FC<{
  position: [number, number, number];
  rotation?: [number, number, number];
  width: number;
  height: number;
  cols?: number;
  rows?: number;
  sunbeam?: boolean;
  atmosphere?: StudioAtmosphere;
  exteriorTex: THREE.Texture;
}> = ({
  position,
  rotation = [0, 0, 0],
  width,
  height,
  cols = 3,
  rows = 4,
  sunbeam = false,
  atmosphere = "morning",
  exteriorTex,
}) => {
  const frameDepth = 0.24;
  const bar = 0.045;
  const exteriorTint =
    atmosphere === "night"
      ? "#1e2c44"
      : atmosphere === "golden"
        ? "#ffd6a0"
        : "#ffffff";
  const beamColor = atmosphere === "golden" ? "#ffbe73" : "#ffe5b4";
  const beamOpacity = atmosphere === "golden" ? 0.056 : 0.036;
  return (
    <group position={position} rotation={rotation}>
      <mesh position={[0, 0, -0.14]}>
        <planeGeometry args={[width - 0.02, height - 0.02]} />
        <meshBasicMaterial map={exteriorTex} color={exteriorTint} />
      </mesh>

      {/* Matte black steel outer frame */}
      <mesh position={[0, height / 2, 0]} castShadow>
        <boxGeometry args={[width + bar, bar * 1.4, frameDepth]} />
        <meshStandardMaterial color="#1f2124" metalness={0.55} roughness={0.42} />
      </mesh>
      <mesh position={[0, -height / 2, 0]} castShadow>
        <boxGeometry args={[width + bar, bar * 1.6, frameDepth + 0.04]} />
        <meshStandardMaterial color="#1f2124" metalness={0.55} roughness={0.42} />
      </mesh>
      <mesh position={[-width / 2, 0, 0]} castShadow>
        <boxGeometry args={[bar * 1.4, height, frameDepth]} />
        <meshStandardMaterial color="#1f2124" metalness={0.55} roughness={0.42} />
      </mesh>
      <mesh position={[width / 2, 0, 0]} castShadow>
        <boxGeometry args={[bar * 1.4, height, frameDepth]} />
        <meshStandardMaterial color="#1f2124" metalness={0.55} roughness={0.42} />
      </mesh>

      {Array.from({ length: cols - 1 }).map((_, idx) => {
        const x = -width / 2 + ((idx + 1) * width) / cols;
        return (
          <mesh key={`v-${idx}`} position={[x, 0, 0.02]}>
            <boxGeometry args={[0.026, height, 0.04]} />
            <meshStandardMaterial color="#23262a" metalness={0.55} roughness={0.4} />
          </mesh>
        );
      })}
      {Array.from({ length: rows - 1 }).map((_, idx) => {
        const y = -height / 2 + ((idx + 1) * height) / rows;
        return (
          <mesh key={`h-${idx}`} position={[0, y, 0.02]}>
            <boxGeometry args={[width, 0.026, 0.04]} />
            <meshStandardMaterial color="#23262a" metalness={0.55} roughness={0.4} />
          </mesh>
        );
      })}

      {sunbeam && atmosphere !== "night" && (
        <mesh position={[0, -0.62, 2.35]} rotation={[-0.48, 0, 0]}>
          <planeGeometry args={[width * 0.92, 4.8]} />
          <meshBasicMaterial
            color={beamColor}
            transparent
            opacity={beamOpacity}
            depthWrite={false}
            blending={THREE.AdditiveBlending}
            side={THREE.DoubleSide}
          />
        </mesh>
      )}
    </group>
  );
};

/** Architectural 4-desk Loft Island walnut & acoustic-felt center privacy spine with tabletop greenery & books. */
const LoftIslandPrivacySpine: React.FC<{ center: [number, number, number] }> = ({
  center,
}) => {
  const { materials } = useStudioAssets();
  return (
    <group position={center}>
      {/* Structural blackened-steel cable trough base */}
      <mesh position={[0, 0.38, 0]} castShadow receiveShadow>
        <boxGeometry args={[3.56, 0.74, 0.12]} />
        <meshStandardMaterial color="#1d2025" metalness={0.58} roughness={0.42} />
      </mesh>
      {/* Chamfered charcoal acoustic wool felt privacy screen */}
      <RoundedBox
        args={[3.68, 0.38, 0.14]}
        radius={0.018}
        smoothness={2}
        position={[0, 0.93, 0]}
        castShadow
        receiveShadow
      >
        <meshStandardMaterial color="#2c3035" roughness={0.95} />
      </RoundedBox>
      {/* Oiled American walnut top planter/book ledge */}
      <RoundedBox
        args={[3.74, 0.038, 0.19]}
        radius={0.008}
        smoothness={2}
        position={[0, 1.135, 0]}
        castShadow
        receiveShadow
      >
        <meshPhysicalMaterial
          color="#8d603b"
          map={materials.walnut.map}
          normalMap={materials.walnut.normalMap}
          roughness={0.44}
          clearcoat={0.16}
        />
      </RoundedBox>
      {/* Curated tabletop botanicals + reference books along the island spine */}
      <OptionalGLBProp
        name={["plant_small", "plant"]}
        targetHeight={0.34}
        position={[-1.42, 1.154, 0]}
        rotation={[0, 0.7, 0]}
        fallback={
          <group position={[-1.42, 1.154, 0]} scale={0.34}>
            <FallbackPottedPlant />
          </group>
        }
      />
      <OptionalGLBProp
        name={["books"]}
        targetHeight={0.15}
        position={[0.0, 1.154, 0]}
        rotation={[0, 0.12, 0]}
        fallback={null}
      />
      <OptionalGLBProp
        name={["plant_small", "plant"]}
        targetHeight={0.32}
        position={[1.42, 1.154, 0]}
        rotation={[0, 2.3, 0]}
        fallback={
          <group position={[1.42, 1.154, 0]} scale={0.32}>
            <FallbackPottedPlant />
          </group>
        }
      />
    </group>
  );
};

/** Open skylight perimeter curb frame (thin edges + translucent sunlit sky pane). */
const OpenSkylightFrame: React.FC<{
  position: [number, number, number];
  width: number;
  depth: number;
}> = ({ position, width, depth }) => {
  const bar = 0.08;
  const h = 0.14;
  return (
    <group position={position}>
      <mesh position={[0, 0, -depth / 2]}>
        <boxGeometry args={[width + bar, h, bar]} />
        <meshStandardMaterial color="#2b2e33" metalness={0.5} roughness={0.42} />
      </mesh>
      <mesh position={[0, 0, depth / 2]}>
        <boxGeometry args={[width + bar, h, bar]} />
        <meshStandardMaterial color="#2b2e33" metalness={0.5} roughness={0.42} />
      </mesh>
      <mesh position={[-width / 2, 0, 0]}>
        <boxGeometry args={[bar, h, depth]} />
        <meshStandardMaterial color="#2b2e33" metalness={0.5} roughness={0.42} />
      </mesh>
      <mesh position={[width / 2, 0, 0]}>
        <boxGeometry args={[bar, h, depth]} />
        <meshStandardMaterial color="#2b2e33" metalness={0.5} roughness={0.42} />
      </mesh>
      <mesh position={[0, 0, 0]}>
        <boxGeometry args={[0.04, 0.07, depth]} />
        <meshStandardMaterial color="#2b2e33" metalness={0.5} roughness={0.42} />
      </mesh>
      <mesh position={[0, 0.02, 0]} rotation={[Math.PI / 2, 0, 0]}>
        <planeGeometry args={[width - bar, depth - bar]} />
        <meshBasicMaterial
          color="#fffcf4"
          transparent
          opacity={0.86}
          depthWrite={false}
          side={THREE.DoubleSide}
        />
      </mesh>
    </group>
  );
};

export interface StudioCompoundProps {
  stage: StageResponse;
  momentum: StudioMomentum;
  atmosphere: StudioAtmosphere;
  activePods: Set<string>;
  activeSeats: SeatSlot[];
  placementBySeatId: Map<string, CoworkerPlacement>;
  awayCoworkerIds?: Set<string>;
  activeCallCoworkerId?: string | null;
  activeCallPhase?: PhoneCallVisualPhase;
  phoneInHandIds?: Set<string>;
  /** Coworkers whose desk coffee is fresh from the café, each with when it goes cold. */
  freshCoffeeUntil?: ReadonlyMap<string, number>;
  vinylPlaying: boolean;
  bellRingSeq: number;
  onToggleVinyl: () => void;
  onBrewEspresso: () => void;
  onRingBell: () => void;
  onFocusWhiteboard: () => void;
}

/** High-DPI procedural mid-century editorial art prints for the South Loft gallery wall. */
function createGalleryArtTexture(variant: 0 | 1 | 2): THREE.CanvasTexture {
  const c = document.createElement("canvas");
  c.width = 512;
  c.height = 640;
  const ctx = c.getContext("2d")!;

  // Cream archival museum matboard
  ctx.fillStyle = "#f2ece0";
  ctx.fillRect(0, 0, 512, 640);

  // Subtle recessed inner paper border
  ctx.fillStyle = variant === 0 ? "#ebe0ce" : variant === 1 ? "#e1e8dd" : "#eae2d5";
  ctx.fillRect(46, 54, 420, 532);
  ctx.strokeStyle = "rgba(74, 58, 42, 0.16)";
  ctx.lineWidth = 2;
  ctx.strokeRect(46, 54, 420, 532);

  if (variant === 0) {
    // Warm Terracotta & Ochre Bauhaus Architectural Arch
    ctx.fillStyle = "#c97a54";
    ctx.beginPath();
    ctx.arc(256, 310, 134, Math.PI, 0, false);
    ctx.lineTo(390, 520);
    ctx.lineTo(122, 520);
    ctx.closePath();
    ctx.fill();

    ctx.fillStyle = "#e4b86a";
    ctx.beginPath();
    ctx.arc(298, 224, 56, 0, Math.PI * 2);
    ctx.fill();

    ctx.fillStyle = "#3a4a3f";
    ctx.fillRect(122, 438, 174, 82);

    ctx.strokeStyle = "#2b2a27";
    ctx.lineWidth = 3;
    ctx.beginPath();
    ctx.moveTo(96, 520);
    ctx.lineTo(416, 520);
    ctx.stroke();
  } else if (variant === 1) {
    // Botanical Sage & Forest Mid-Century Leaf Composition
    ctx.fillStyle = "#5f8162";
    ctx.beginPath();
    ctx.ellipse(244, 340, 108, 152, -0.22, 0, Math.PI * 2);
    ctx.fill();

    ctx.fillStyle = "#8fb38b";
    ctx.beginPath();
    ctx.ellipse(294, 290, 74, 118, 0.32, 0, Math.PI * 2);
    ctx.fill();

    // Crisp organic cream stem & leaf ribs
    ctx.strokeStyle = "#f2ece0";
    ctx.lineWidth = 5;
    ctx.lineCap = "round";
    ctx.beginPath();
    ctx.moveTo(222, 515);
    ctx.quadraticCurveTo(246, 360, 274, 178);
    ctx.stroke();

    ctx.lineWidth = 3;
    for (let k = 0; k < 4; k++) {
      const yy = 240 + k * 58;
      ctx.beginPath();
      ctx.moveTo(256 - k * 5, yy);
      ctx.lineTo(175, yy - 24);
      ctx.moveTo(256 - k * 5, yy + 10);
      ctx.lineTo(342, yy - 16);
      ctx.stroke();
    }
  } else {
    // Minimalist Studio Horizon & Geometric Monolith Study
    ctx.fillStyle = "#d9b468";
    ctx.beginPath();
    ctx.arc(256, 250, 94, 0, Math.PI * 2);
    ctx.fill();

    ctx.fillStyle = "#33424f";
    ctx.beginPath();
    ctx.moveTo(92, 520);
    ctx.lineTo(222, 292);
    ctx.lineTo(352, 520);
    ctx.closePath();
    ctx.fill();

    ctx.fillStyle = "#a8684c";
    ctx.beginPath();
    ctx.moveTo(212, 520);
    ctx.lineTo(324, 344);
    ctx.lineTo(426, 520);
    ctx.closePath();
    ctx.fill();

    ctx.strokeStyle = "#f2ece0";
    ctx.lineWidth = 3.5;
    ctx.beginPath();
    ctx.moveTo(96, 360);
    ctx.lineTo(416, 360);
    ctx.stroke();
  }

  const tex = new THREE.CanvasTexture(c);
  tex.colorSpace = THREE.SRGBColorSpace;
  tex.anisotropy = 8;
  return tex;
}

export const StudioCompound: React.FC<StudioCompoundProps> = ({
  stage,
  momentum,
  atmosphere,
  activePods,
  activeSeats,
  placementBySeatId,
  awayCoworkerIds,
  activeCallCoworkerId = null,
  activeCallPhase = "idle",
  phoneInHandIds,
  freshCoffeeUntil,
  vinylPlaying,
  bellRingSeq,
  onToggleVinyl,
  onBrewEspresso,
  onRingBell,
  onFocusWhiteboard,
}) => {
  const { materials } = useStudioAssets();

  // Cut away the roof and interior glass once the camera rises above them.
  // Also works when orbiting or zooming out from a desk.
  const roof = useRef<THREE.Group>(null);
  const southWall = useRef<THREE.Group>(null);
  useFrame(({ camera }) => {
    const inside = camera.position.y < 4.35;
    if (roof.current) roof.current.visible = inside;
    if (southWall.current) southWall.current.visible = inside || camera.position.z < 0;
  });

  const cityExteriorTex = useMemo(() => createSunlitExteriorTexture("city"), []);
  const gardenExteriorTex = useMemo(() => createSunlitExteriorTexture("garden"), []);
  const galleryArtTex = useMemo(
    () => [createGalleryArtTexture(0), createGalleryArtTexture(1), createGalleryArtTexture(2)],
    []
  );

  useEffect(() => {
    return () => {
      cityExteriorTex.dispose();
      gardenExteriorTex.dispose();
      galleryArtTex.forEach((t) => t.dispose());
    };
  }, [cityExteriorTex, gardenExteriorTex, galleryArtTex]);

  const creamPlasterProps = {
    color: "#ebe2d4",
    normalMap: materials.plaster.normalMap,
    bumpMap: materials.plaster.bumpMap,
    bumpScale: 0.006,
    roughnessMap: materials.plaster.roughnessMap,
    roughness: 0.88,
  };

  return (
    <group name="studio-compound">
      {/* ==================== FLOORS (28m × 18m at y = 0) ==================== */}
      {/* Zone 1 & 2: Warm wide-plank oak floorboards (x: -14..+4.2, z: -9..+9) */}
      <mesh position={[-4.9, 0, 0]} rotation={[-Math.PI / 2, 0, 0]} receiveShadow>
        <planeGeometry args={[18.2, 18.0]} />
        <meshStandardMaterial
          map={materials.oak_floor.map}
          normalMap={materials.oak_floor.normalMap}
          bumpMap={materials.oak_floor.bumpMap}
          bumpScale={materials.oak_floor.bumpScale ?? 0.014}
          roughnessMap={materials.oak_floor.roughnessMap}
          roughness={0.62}
        />
      </mesh>

      {/* Zone 3: Warm limestone-cream Roman travertine conservatory floor (x: +4.2..+14, z: -0.5..+9) */}
      <mesh position={[9.1, 0.001, 4.25]} rotation={[-Math.PI / 2, 0, 0]} receiveShadow>
        <planeGeometry args={[9.8, 9.5]} />
        <meshStandardMaterial
          color="#ddd4c6"
          map={materials.travertine.map}
          bumpMap={materials.travertine.bumpMap}
          bumpScale={0.012}
          roughnessMap={materials.travertine.roughnessMap}
          roughness={0.64}
        />
      </mesh>

      {/* Zone 4: Matte dark architectural slate Ops Bay floor (x: +4.2..+14, z: -9..-0.5) */}
      <mesh position={[9.1, 0.001, -4.75]} rotation={[-Math.PI / 2, 0, 0]} receiveShadow>
        <planeGeometry args={[9.8, 8.5]} />
        <meshStandardMaterial
          map={materials.slate.map}
          bumpMap={materials.slate.bumpMap}
          bumpScale={0.008}
          roughnessMap={materials.slate.roughnessMap}
          roughness={0.56}
        />
      </mesh>

      {/* Brushed brass doorway threshold trims at Conservatory & Ops Bay grand doorways */}
      <mesh position={[4.2, 0.004, 3.6]}>
        <boxGeometry args={[0.08, 0.006, 2.8]} />
        <meshStandardMaterial color="#b99654" metalness={0.82} roughness={0.28} />
      </mesh>
      <mesh position={[4.2, 0.004, -4.2]}>
        <boxGeometry args={[0.08, 0.006, 2.8]} />
        <meshStandardMaterial color="#8a96a0" metalness={0.78} roughness={0.32} />
      </mesh>

      {/* ==================== WEST BRICK WALL (x = -14.0, len 18m, h 4.4m) ==================== */}
      <group position={[-14.0, 0, 0]}>
        {/* Lower brick dado */}
        <mesh position={[0, 0.46, 0]} receiveShadow>
          <boxGeometry args={[0.26, 0.92, 18.2]} />
          <meshStandardMaterial
            color="#e7d6c5"
            map={materials.brick.map}
            normalMap={materials.brick.normalMap}
            bumpMap={materials.brick.bumpMap}
            bumpScale={materials.brick.bumpScale ?? 0.025}
            roughnessMap={materials.brick.roughnessMap}
            roughness={0.86}
          />
        </mesh>
        {/* Upper brick header above windows */}
        <mesh position={[0, 4.035, 0]} receiveShadow>
          <boxGeometry args={[0.26, 0.73, 18.2]} />
          <meshStandardMaterial
            color="#e7d6c5"
            map={materials.brick.map}
            normalMap={materials.brick.normalMap}
            bumpMap={materials.brick.bumpMap}
            bumpScale={0.025}
            roughnessMap={materials.brick.roughnessMap}
            roughness={0.86}
          />
        </mesh>
        {/* Brick piers framing 5 tall west industrial windows */}
        {[
          { z: 8.15, len: 1.9 },
          { z: 4.575, len: 0.8 },
          { z: 1.525, len: 0.8 },
          { z: -1.525, len: 0.8 },
          { z: -4.575, len: 0.8 },
          { z: -8.15, len: 1.9 },
        ].map((pier, idx) => (
          <mesh key={idx} position={[0, 2.295, pier.z]} castShadow receiveShadow>
            <boxGeometry args={[0.28, 2.75, pier.len]} />
            <meshStandardMaterial
              color="#e7d6c5"
              map={materials.brick.map}
              normalMap={materials.brick.normalMap}
              bumpMap={materials.brick.bumpMap}
              bumpScale={0.025}
              roughnessMap={materials.brick.roughnessMap}
              roughness={0.86}
            />
          </mesh>
        ))}

        {/* 5 Tall Industrial Black-Steel Windows with golden-hour exterior & sunbeams */}
        {[6.1, 3.05, 0.0, -3.05, -6.1].map((wz, idx) => (
          <IndustrialWindow
            key={idx}
            position={[0.02, 2.295, wz]}
            rotation={[0, Math.PI / 2, 0]}
            width={2.25}
            height={2.75}
            cols={3}
            rows={4}
            sunbeam={idx < 3}
            atmosphere={atmosphere}
            exteriorTex={cityExteriorTex}
          />
        ))}

        {/* Classic cast-iron radiators under Loft west windows */}
        {[6.1, 3.05].map((rz, rIdx) => (
          <group key={rIdx} position={[0.22, 0.36, rz]}>
            {Array.from({ length: 11 }).map((_, i) => (
              <mesh key={i} position={[0, 0, -0.5 + i * 0.1]} castShadow>
                <boxGeometry args={[0.14, 0.56, 0.045]} />
                <meshStandardMaterial color="#ddd5c8" roughness={0.55} metalness={0.22} />
              </mesh>
            ))}
          </group>
        ))}
      </group>

      {/* ==================== NORTH REAR WALL (z = -9.0) ==================== */}
      <group position={[0, 0, -9.0]}>
        {/* Solid warm-cream plaster behind Café Espresso Bar (x: -14..-6.2) */}
        <mesh position={[-10.1, 2.2, 0]} receiveShadow>
          <boxGeometry args={[7.8, 4.4, 0.24]} />
          <meshStandardMaterial {...creamPlasterProps} />
        </mesh>
        {/* Windowed North Loft plaster wall (x: -6.2..+4.2) */}
        <mesh position={[-1.0, 0.56, 0]} receiveShadow>
          <boxGeometry args={[10.4, 1.12, 0.24]} />
          <meshStandardMaterial {...creamPlasterProps} />
        </mesh>
        <mesh position={[-1.0, 4.035, 0]} receiveShadow>
          <boxGeometry args={[10.4, 0.73, 0.24]} />
          <meshStandardMaterial {...creamPlasterProps} />
        </mesh>
        {[-5.65, -2.5, 0.5, 3.65].map((px, i) => (
          <mesh key={i} position={[px, 2.395, 0]} receiveShadow>
            <boxGeometry args={[i === 0 || i === 3 ? 1.1 : 0.86, 2.55, 0.26]} />
            <meshStandardMaterial {...creamPlasterProps} />
          </mesh>
        ))}
        {[-4.0, -1.0, 2.0].map((wx, i) => (
          <IndustrialWindow
            key={i}
            position={[wx, 2.395, 0.02]}
            width={2.15}
            height={2.55}
            cols={3}
            rows={3}
            atmosphere={atmosphere}
            exteriorTex={cityExteriorTex}
          />
        ))}

        {/* Ops Bay dark acoustic north wall (x: +4.2..+14) */}
        <mesh position={[9.1, 2.2, 0]} receiveShadow>
          <boxGeometry args={[9.8, 4.4, 0.24]} />
          <meshStandardMaterial color="#191e26" roughness={0.82} />
        </mesh>
      </group>

      {/* ==================== SOUTH ENTRY WALL (z = +9.0) ==================== */}
      <group ref={southWall} position={[0, 0, 9.0]}>
        <mesh position={[-4.9, 2.2, 0]} receiveShadow>
          <boxGeometry args={[18.2, 4.4, 0.24]} />
          <meshStandardMaterial {...creamPlasterProps} />
        </mesh>
        {/* Conservatory sunlit south full-height glass facade (x: +4.2..+14) */}
        <IndustrialWindow
          position={[9.1, 2.2, -0.02]}
          rotation={[0, Math.PI, 0]}
          width={9.4}
          height={4.1}
          cols={7}
          rows={4}
          atmosphere={atmosphere}
          exteriorTex={gardenExteriorTex}
        />

        {/* Architectural South Entry Double Glass Studio Door Vestibule (x = -7.6) */}
        <group position={[-7.6, 0, -0.13]}>
          {/* Heavy blackened steel portal surround */}
          <mesh position={[-1.08, 1.38, 0]} castShadow>
            <boxGeometry args={[0.09, 2.76, 0.14]} />
            <meshStandardMaterial color="#1d2025" metalness={0.62} roughness={0.38} />
          </mesh>
          <mesh position={[1.08, 1.38, 0]} castShadow>
            <boxGeometry args={[0.09, 2.76, 0.14]} />
            <meshStandardMaterial color="#1d2025" metalness={0.62} roughness={0.38} />
          </mesh>
          <mesh position={[0, 2.76, 0]} castShadow>
            <boxGeometry args={[2.28, 0.1, 0.16]} />
            <meshStandardMaterial color="#1d2025" metalness={0.62} roughness={0.38} />
          </mesh>
          {/* Warm walnut lintel header + brushed brass plaque */}
          <RoundedBox args={[2.12, 0.18, 0.06]} radius={0.01} position={[0, 2.94, -0.04]} castShadow>
            <meshPhysicalMaterial color="#7d5230" map={materials.walnut.map} roughness={0.44} />
          </RoundedBox>
          <mesh position={[0, 2.94, -0.075]}>
            <boxGeometry args={[0.92, 0.055, 0.008]} />
            <meshStandardMaterial color="#d8b263" metalness={0.88} roughness={0.22} />
          </mesh>
          {/* Twin frosted-glass door panels + vertical brushed brass handles */}
          {[-0.51, 0.51].map((dx, di) => (
            <group key={di} position={[dx, 1.36, -0.01]}>
              <mesh>
                <boxGeometry args={[0.98, 2.66, 0.03]} />
                <meshPhysicalMaterial
                  color={atmosphere === "night" ? "#1b283b" : "#dce7e4"}
                  transparent
                  opacity={0.34}
                  roughness={0.14}
                  metalness={0.1}
                />
              </mesh>
              <mesh position={[di === 0 ? 0.42 : -0.42, -0.18, -0.045]} castShadow>
                <cylinderGeometry args={[0.011, 0.011, 0.54, 12]} />
                <meshStandardMaterial color="#cfa557" metalness={0.9} roughness={0.2} />
              </mesh>
            </group>
          ))}
          {/* Woven charcoal & sage entryway welcome mat */}
          <RoundedBox args={[2.18, 0.012, 1.05]} radius={0.005} position={[0, 0.006, -0.78]} receiveShadow>
            <meshStandardMaterial color="#2f3533" roughness={0.96} />
          </RoundedBox>
          <mesh position={[0, 0.013, -0.78]} rotation={[-Math.PI / 2, 0, 0]}>
            <ringGeometry args={[0.26, 0.29, 28]} />
            <meshBasicMaterial color="#99c693" transparent opacity={0.55} />
          </mesh>
        </group>

        {/* Framed Architectural Digest gallery art prints on South Loft wall (facing -Z into Loft!) */}
        {[-4.6, -2.8, -1.0].map((ax, i) => (
          <group key={i} position={[ax, 2.34, -0.145]}>
            {/* Sculpted oiled walnut gallery frame */}
            <RoundedBox args={[1.04, 1.28, 0.045]} radius={0.008} smoothness={2} castShadow receiveShadow>
              <meshStandardMaterial color="#5c3b23" map={materials.walnut.map} roughness={0.44} />
            </RoundedBox>
            {/* Crisp archival art print + museum glass facing -Z into the Loft */}
            <mesh position={[0, 0, -0.024]} rotation={[0, Math.PI, 0]}>
              <planeGeometry args={[0.92, 1.16]} />
              <meshPhysicalMaterial
                map={galleryArtTex[i]}
                roughness={0.28}
                clearcoat={0.45}
                clearcoatRoughness={0.18}
              />
            </mesh>
          </group>
        ))}

        {/* Physical Loft Trophy Shelf populated by unlocked studio milestones */}
        <LoftTrophyShelf
          position={[STUDIO_LANDMARKS.trophyShelf[0], STUDIO_LANDMARKS.trophyShelf[1], -0.22]}
          rotation={[0, Math.PI, 0]}
          milestones={momentum.milestones}
        />
      </group>

      {/* ==================== EAST WALL (x = +14.0) ==================== */}
      <group position={[14.0, 0, 0]}>
        {/* Conservatory sunlit full-height garden glass wall (z: -0.5..+9.0) */}
        <IndustrialWindow
          position={[-0.02, 2.2, 4.25]}
          rotation={[0, -Math.PI / 2, 0]}
          width={9.2}
          height={4.12}
          cols={7}
          rows={4}
          atmosphere={atmosphere}
          exteriorTex={gardenExteriorTex}
        />
        {/* Ops Bay matte dark east wall behind telemetry server racks */}
        <mesh position={[0, 2.2, -4.75]} receiveShadow>
          <boxGeometry args={[0.24, 4.4, 8.6]} />
          <meshStandardMaterial color="#151920" roughness={0.82} />
        </mesh>
      </group>

      <group ref={roof}>
        {/* ==================== CEILING (y = 4.42m), TIMBER TRUSSES & SKYLIGHTS ==================== */}
        <mesh position={[-4.9, 4.42, 0]} rotation={[Math.PI / 2, 0, 0]}>
          <planeGeometry args={[18.3, 18.0]} />
          <meshStandardMaterial color="#f2eadc" roughness={0.92} />
        </mesh>
        <mesh position={[9.1, 4.42, -4.75]} rotation={[Math.PI / 2, 0, 0]}>
          <planeGeometry args={[9.8, 8.5]} />
          <meshStandardMaterial color="#171b22" roughness={0.9} />
        </mesh>

        {/* 5 Heavy Exposed Timber Loft Roof Cross-Beams + Knee Braces */}
        {[6.4, 3.2, 0.0, -3.2, -6.4].map((bz, i) => (
          <group key={i} position={[-4.9, 4.02, bz]}>
            <mesh castShadow receiveShadow>
              <boxGeometry args={[18.0, 0.25, 0.22]} />
              <meshStandardMaterial
                map={materials.timber.map}
                bumpMap={materials.timber.bumpMap}
                bumpScale={0.016}
                roughness={0.76}
              />
            </mesh>
            <mesh position={[-8.5, -0.36, 0]} rotation={[0, 0, -0.78]} castShadow>
              <boxGeometry args={[0.16, 1.0, 0.16]} />
              <meshStandardMaterial map={materials.timber.map} roughness={0.76} />
            </mesh>
            <mesh position={[8.5, -0.36, 0]} rotation={[0, 0, 0.78]} castShadow>
              <boxGeometry args={[0.16, 1.0, 0.16]} />
              <meshStandardMaterial map={materials.timber.map} roughness={0.76} />
            </mesh>
          </group>
        ))}

        {/* 3 Open Overhead Skylights illuminating Loft islands & central boulevard */}
        <OpenSkylightFrame position={[-4.8, 4.36, 4.8]} width={4.4} depth={2.1} />
        <OpenSkylightFrame position={[-4.8, 4.36, 1.6]} width={4.4} depth={2.1} />
        <OpenSkylightFrame position={[-1.4, 4.36, -1.6]} width={4.2} depth={2.1} />

        {/* Conservatory sunlit black-steel glass roof ribs */}
        <group position={[9.1, 4.38, 4.25]}>
          <mesh rotation={[Math.PI / 2, 0, 0]}>
            <planeGeometry args={[9.8, 9.5]} />
            <meshBasicMaterial color="#f5f8ee" transparent opacity={0.48} />
          </mesh>
          {[-3.8, -1.9, 0, 1.9, 3.8].map((rz) => (
            <mesh key={rz} position={[0, -0.04, rz]}>
              <boxGeometry args={[9.8, 0.08, 0.06]} />
              <meshStandardMaterial color="#1f2326" metalness={0.55} roughness={0.42} />
            </mesh>
          ))}
          {[-3.2, 0, 3.2].map((rx) => (
            <mesh key={rx} position={[rx, -0.05, 0]}>
              <boxGeometry args={[0.07, 0.1, 9.5]} />
              <meshStandardMaterial color="#1f2326" metalness={0.55} roughness={0.42} />
            </mesh>
          ))}
        </group>

        {/* ==================== ARCHITECTURAL GLASS PARTITIONS ==================== */}
        {/* North-South partition at x = +4.2 with 2.8m grand doorways into Conservatory & Ops Bay */}
        <group position={[4.2, 0, 0]}>
          <mesh position={[0, 4.3, 0]}>
            <boxGeometry args={[0.1, 0.22, 18.0]} />
            <meshStandardMaterial color="#1d2024" metalness={0.6} roughness={0.38} />
          </mesh>
          <mesh position={[0, 3.02, 0]}>
            <boxGeometry args={[0.07, 0.07, 18.0]} />
            <meshStandardMaterial color="#1d2024" metalness={0.6} roughness={0.38} />
          </mesh>
          {[
            { zCenter: 7.0, len: 4.0, smoked: false },
            { zCenter: -0.3, len: 5.0, smoked: false },
            { zCenter: -7.3, len: 3.4, smoked: true },
          ].map((seg, idx) => (
            <group key={idx} position={[0, 0, seg.zCenter]}>
              <mesh position={[0, 2.15, 0]}>
                <boxGeometry args={[0.02, 4.25, seg.len]} />
                <meshPhysicalMaterial
                  color={seg.smoked ? "#1b2633" : "#e8f0ec"}
                  transparent
                  opacity={seg.smoked ? 0.34 : 0.13}
                  roughness={0.07}
                  metalness={0.08}
                  reflectivity={0.9}
                  depthWrite={false}
                />
              </mesh>
              <mesh position={[0, 0.05, 0]}>
                <boxGeometry args={[0.08, 0.1, seg.len]} />
                <meshStandardMaterial color="#1d2024" metalness={0.6} roughness={0.4} />
              </mesh>
              <mesh position={[0, 1.5, 0]}>
                <boxGeometry args={[0.05, 0.045, seg.len]} />
                <meshStandardMaterial color="#1d2024" metalness={0.6} roughness={0.4} />
              </mesh>
            </group>
          ))}
          {/* Vertical blackened-steel mullions framing doorways (z: +2.2..+5.0 and -5.6..-2.8) */}
          {[8.95, 7.0, 5.0, 2.2, 0.5, -0.5, -2.8, -5.6, -7.3, -8.95].map((mz, idx) => (
            <mesh key={idx} position={[0, 2.15, mz]} castShadow>
              <boxGeometry args={[0.075, 4.3, 0.075]} />
              <meshStandardMaterial color="#1d2024" metalness={0.62} roughness={0.38} />
            </mesh>
          ))}
          {/* Transom glass panes above doorways */}
          {[3.6, -4.2].map((dz, idx) => (
            <mesh key={idx} position={[0, 3.66, dz]}>
              <boxGeometry args={[0.02, 1.24, 2.75]} />
              <meshPhysicalMaterial
                color={idx === 1 ? "#1b2633" : "#e8f0ec"}
                transparent
                opacity={idx === 1 ? 0.32 : 0.13}
                roughness={0.07}
                depthWrite={false}
              />
            </mesh>
          ))}
        </group>

        {/* East-West smoked-glass partition between Conservatory & Ops Bay (z = -0.5, x: 4.2..14.0) */}
        <group position={[9.1, 0, -0.5]}>
          <mesh position={[0, 2.15, 0]}>
            <boxGeometry args={[9.75, 4.25, 0.02]} />
            <meshPhysicalMaterial
              color="#1f2c35"
              transparent
              opacity={0.28}
              roughness={0.07}
              depthWrite={false}
            />
          </mesh>
          {[-4.85, -2.4, 0, 2.4, 4.85].map((mx) => (
            <mesh key={mx} position={[mx, 2.15, 0]}>
              <boxGeometry args={[0.07, 4.3, 0.07]} />
              <meshStandardMaterial color="#1d2024" metalness={0.6} roughness={0.38} />
            </mesh>
          ))}
          {[0.05, 1.5, 3.02, 4.3].map((my) => (
            <mesh key={my} position={[0, my, 0]}>
              <boxGeometry args={[9.8, 0.06, 0.07]} />
              <meshStandardMaterial color="#1d2024" metalness={0.6} roughness={0.38} />
            </mesh>
          ))}
        </group>
      </group>

      {/* ==================== ZONE 2: CAFÉ ESPRESSO BAR & BRASS PENDANTS ==================== */}
      <group position={[-10.3, 0, -8.2]}>
        <mesh position={[0, 0.46, 0]} castShadow receiveShadow>
          <boxGeometry args={[5.8, 0.92, 0.88]} />
          <meshPhysicalMaterial
            color="#8d603b"
            map={materials.walnut.map}
            normalMap={materials.walnut.normalMap}
            roughness={0.48}
            clearcoat={0.12}
          />
        </mesh>
        <RoundedBox args={[5.94, 0.058, 0.96]} radius={0.01} position={[0, 0.94, 0.03]} castShadow receiveShadow>
          <meshStandardMaterial color="#e3dacb" map={materials.travertine.map} roughness={0.4} />
        </RoundedBox>
        <group
          position={[-1.15, 0.97, 0.0]}
          onClick={(e) => {
            e.stopPropagation();
            onBrewEspresso();
          }}
          onPointerOver={() => {
            document.body.style.cursor = "pointer";
          }}
          onPointerOut={() => {
            document.body.style.cursor = "";
          }}
        >
          {/* The model's front faces its +X: turned to face the room, as the fallback does */}
          <OptionalGLBProp
            name={["espresso_machine", "espresso"]}
            targetHeight={0.52}
            rotation={[0, -Math.PI / 2, 0]}
            fallback={<FallbackEspressoMachine />}
          />
        </group>
        {/* Interactive brass Shipping Bell on the Café counter */}
        <ShippingBellProp
          position={[1.05, 0.97, 0.32]}
          ringSeq={bellRingSeq}
          onRing={onRingBell}
        />
        {/* Commercial Italian burr coffee grinder + boutique pastry display case */}
        <OptionalGLBProp
          name={["barista_grinder"]}
          targetHeight={0.44}
          position={[-0.22, 0.97, -0.04]}
          rotation={[0, 0.12, 0]}
          fallback={
            <mesh position={[-0.22, 1.15, -0.05]} castShadow>
              <cylinderGeometry args={[0.08, 0.095, 0.36, 16]} />
              <meshStandardMaterial color="#25282c" metalness={0.5} roughness={0.35} />
            </mesh>
          }
        />
        <OptionalGLBProp
          name={["pastry_display"]}
          targetHeight={0.38}
          position={[1.45, 0.97, 0.02]}
          rotation={[0, -0.15, 0]}
          fallback={
            <mesh position={[1.45, 1.07, 0.02]}>
              <sphereGeometry args={[0.16, 16, 12, 0, Math.PI * 2, 0, Math.PI * 0.5]} />
              <meshPhysicalMaterial color="#f5f8fa" transparent opacity={0.28} roughness={0.08} clearcoat={0.9} />
            </mesh>
          }
        />
        {/* Boutique sparkling water & tea hydration station flanking the bar */}
        <OptionalGLBProp
          name={["water_dispenser"]}
          targetHeight={1.12}
          position={[3.42, 0, -0.05]}
          rotation={[0, -0.18, 0]}
          fallback={null}
        />

        {/* Floating walnut backbar shelves */}
        {[1.76, 2.24].map((sy, idx) => (
          <group key={idx} position={[0, sy, -0.48]}>
            <mesh castShadow receiveShadow>
              <boxGeometry args={[5.1, 0.042, 0.28]} />
              <meshPhysicalMaterial
                color="#8d603b"
                map={materials.walnut.map}
                roughness={0.48}
                clearcoat={0.14}
              />
            </mesh>
            {idx === 0 &&
              [-2.0, -1.4, -0.8, -0.2, 0.4, 1.0, 1.6, 2.1].map((cx, ci) => (
                <mesh key={ci} position={[cx, 0.085, 0]} castShadow>
                  <cylinderGeometry args={[0.045, 0.04, 0.12, 12]} />
                  <meshStandardMaterial
                    color={ci % 3 === 0 ? "#efe6d8" : ci % 3 === 1 ? "#b67e54" : "#889a7e"}
                    roughness={0.42}
                  />
                </mesh>
              ))}
            {idx === 1 && (
              <>
                <OptionalGLBProp
                  name={["books"]}
                  targetHeight={0.24}
                  position={[-1.45, 0.022, 0]}
                  rotation={[0, 0, 0]}
                  fallback={null}
                />
                {[0.65, 1.25, 1.85].map((cx, ci) => (
                  <mesh key={ci} position={[cx, 0.085, 0]} castShadow>
                    <cylinderGeometry args={[0.045, 0.04, 0.12, 12]} />
                    <meshStandardMaterial
                      color={ci % 2 === 0 ? "#efe6d8" : "#99c693"}
                      roughness={0.42}
                    />
                  </mesh>
                ))}
              </>
            )}
          </group>
        ))}

        {/* 3 Hanging Brushed Brass Dome Pendants (emissive glow into Bloom, zero pointLights!) */}
        {[-1.85, 0.0, 1.85].map((px, i) => (
          <group key={i} position={[px, 2.58, 0.25]}>
            <mesh position={[0, 0.9, 0]}>
              <cylinderGeometry args={[0.008, 0.008, 1.8, 8]} />
              <meshStandardMaterial color="#1c1d20" roughness={0.5} />
            </mesh>
            <mesh castShadow>
              <coneGeometry args={[0.21, 0.2, 22, 1, true]} />
              <meshStandardMaterial
                color="#c9a259"
                metalness={0.86}
                roughness={0.22}
                side={THREE.DoubleSide}
              />
            </mesh>
            <mesh position={[0, -0.05, 0]}>
              <sphereGeometry args={[0.046, 12, 12]} />
              <meshStandardMaterial
                color="#fff3d2"
                emissive="#ffca78"
                emissiveIntensity={atmosphere === "night" ? 4.4 : atmosphere === "golden" ? 3.5 : 2.8}
                toneMapped={false}
              />
            </mesh>
          </group>
        ))}
      </group>

      {/* ==================== SUNLIT SOUTH-WEST LOFT LOUNGE NOOK & STUDIO HERITAGE PROPS ==================== */}
      {/* Tactile woven wool area rug anchoring the SW Loft Lounge */}
      <group position={[-11.35, 0.004, 7.05]} rotation={[0, 0.14, 0]}>
        <RoundedBox args={[3.9, 0.012, 2.75]} radius={0.005} receiveShadow>
          <meshStandardMaterial color="#d8cbb8" roughness={0.96} />
        </RoundedBox>
        <mesh position={[0, 0.007, 0]} rotation={[-Math.PI / 2, 0, 0]}>
          <planeGeometry args={[3.55, 2.4]} />
          <meshStandardMaterial color="#c9baa4" roughness={0.98} />
        </mesh>
      </group>

      <StudioCouchProp position={[-12.45, 0, 7.1]} rotation={[0, Math.PI * 0.42, 0]} />
      <OptionalGLBProp
        name={["coffee_table_lounge"]}
        targetHeight={0.44}
        position={[-11.2, 0, 6.65]}
        rotation={[0, 0.35, 0]}
        fallback={null}
      />
      <OptionalGLBProp
        name={["floor_lamp_arc"]}
        targetHeight={2.05}
        position={[-13.05, 0, 5.95]}
        rotation={[0, 0.72, 0]}
        fallback={null}
      />
      <OptionalGLBProp
        name={["lounge_chair"]}
        targetHeight={0.84}
        position={[-10.2, 0, 7.65]}
        rotation={[0, Math.PI * 0.78, 0]}
        fallback={null}
      />
      <StyledBookshelfProp position={[-11.8, 0, 8.6]} rotation={[0, Math.PI, 0]} />
      <StyledBookshelfProp position={[0.8, 0, 8.6]} rotation={[0, Math.PI, 0]} />

      {/* Mid-century walnut vinyl listening console + interactive spinning turntable + acoustic guitar */}
      <OptionalGLBProp
        name={["vinyl_console"]}
        targetHeight={0.86}
        position={[-4.6, 0, 8.45]}
        rotation={[0, Math.PI, 0]}
        fallback={
          <group position={[-4.6, 0, 8.45]}>
            <RoundedBox args={[1.64, 0.62, 0.48]} radius={0.014} position={[0, 0.44, 0]} castShadow receiveShadow>
              <meshPhysicalMaterial color="#7d5331" map={materials.walnut.map} roughness={0.46} clearcoat={0.14} />
            </RoundedBox>
            {[-0.68, 0.68].map((lx) => (
              <mesh key={lx} position={[lx, 0.08, 0]} castShadow>
                <cylinderGeometry args={[0.022, 0.015, 0.16, 10]} />
                <meshStandardMaterial color="#23262c" metalness={0.6} roughness={0.35} />
              </mesh>
            ))}
          </group>
        }
      />
      <SpinningVinylDeck
        position={[-4.6, 0.76, 8.45]}
        playing={vinylPlaying}
        onToggle={onToggleVinyl}
      />
      <OptionalGLBProp
        name={["acoustic_guitar"]}
        targetHeight={1.06}
        position={[-3.32, 0, 8.32]}
        rotation={[0, Math.PI - 0.34, 0]}
        fallback={null}
      />
      <OptionalGLBProp
        name={["coat_rack"]}
        targetHeight={1.74}
        position={[-13.15, 0, 4.35]}
        rotation={[0, 0.65, 0]}
        fallback={null}
      />
      <OptionalGLBProp
        name={["wall_planter_shelf"]}
        targetHeight={0.56}
        position={[-5.75, 2.02, -8.84]}
        rotation={[0, 0, 0]}
        fallback={null}
      />

      {/* Live rolling glass team whiteboards in Loft & Conservatory */}
      <LiveWhiteboard
        position={[-4.4, 0, -0.7]}
        rotation={[0, 0.32, 0]}
        stage={stage}
        momentum={momentum}
        onClick={onFocusWhiteboard}
      />
      <LiveWhiteboard
        position={[5.2, 0, 1.38]}
        rotation={[0, -0.52, 0]}
        stage={stage}
        momentum={momentum}
        onClick={onFocusWhiteboard}
      />

      {/* ==================== DYNAMIC LOFT 4-DESK STUDIO ISLAND PRIVACY SPINES ==================== */}
      {LOFT_ISLANDS.filter((isl) => activePods.has(isl.podId)).map((isl) => (
        <LoftIslandPrivacySpine key={isl.podId} center={isl.center} />
      ))}

      {/* ==================== ZONE 3: CONSERVATORY COMMUNAL TRAVERTINE TABLES ==================== */}
      {CONSERVATORY_TABLES.filter((tbl) => activePods.has(tbl.podId)).map((tbl) => (
        <group key={tbl.podId} position={tbl.center}>
          <RoundedBox
            args={[1.32, 0.068, 3.9]}
            radius={0.014}
            smoothness={3}
            position={[0, 0.74, 0]}
            castShadow
            receiveShadow
          >
            <meshStandardMaterial
              color="#e2d9cb"
              map={materials.travertine.map}
              bumpMap={materials.travertine.bumpMap}
              bumpScale={0.008}
              roughness={0.5}
            />
          </RoundedBox>
          {[-1.35, 1.35].map((lz) => (
            <RoundedBox
              key={lz}
              args={[0.78, 0.72, 0.15]}
              radius={0.012}
              position={[0, 0.36, lz]}
              castShadow
              receiveShadow
            >
              <meshStandardMaterial
                color="#dcd2c2"
                map={materials.travertine.map}
                roughness={0.56}
              />
            </RoundedBox>
          ))}
          {/* Ceramic stoneware centerpiece vessels */}
          <mesh position={[0, 0.89, -0.55]} castShadow>
            <cylinderGeometry args={[0.055, 0.092, 0.24, 18]} />
            <meshStandardMaterial color="#e6dccb" roughness={0.58} />
          </mesh>
          <OptionalGLBProp
            name={["plant_small", "plant"]}
            targetHeight={0.38}
            position={[0, 0.774, 0.65]}
            rotation={[0, 1.1, 0]}
            fallback={null}
          />
        </group>
      ))}

      {/* ==================== ZONE 4: OPS BAY MISSION CONTROL CONSOLE ROWS & RACKS ==================== */}
      {OPS_CONSOLE_ROWS.filter((row) => activePods.has(row.podId)).map((row) => (
        <group key={row.podId} position={[row.x, 0, -4.65]}>
          <RoundedBox
            args={[1.04, 0.044, 6.95]}
            radius={0.008}
            smoothness={2}
            position={[0, 0.74, 0]}
            castShadow
            receiveShadow
          >
            <meshStandardMaterial color="#1b2028" metalness={0.44} roughness={0.32} />
          </RoundedBox>
          {[-3.15, -1.05, 1.05, 3.15].map((lz) => (
            <mesh key={lz} position={[0, 0.36, lz]} castShadow>
              <boxGeometry args={[0.78, 0.72, 0.05]} />
              <meshStandardMaterial color="#14181e" metalness={0.6} roughness={0.4} />
            </mesh>
          ))}
          {/* South & North endcap open-frame NVIDIA RTX eGPU dock + stacked Mac Mini nodes */}
          <OpsConsoleComputePod position={[0.06, 0.762, 3.31]} rotation={[0, -0.24, 0]} />
          <OpsConsoleComputePod position={[0.06, 0.762, -3.31]} rotation={[0, 0.24, 0]} />
        </group>
      ))}
      <OpsRackWall />
      <OpsNorthWallLab stage={stage} />

      {/* ==================== ALL ACTIVE WORKSTATION HARDWARE KITS (UP TO 32 SEATS) ==================== */}
      {activeSeats.map((seat) => {
        const placement = placementBySeatId.get(seat.id);
        const cw = placement?.coworker;
        const isAway = Boolean(cw && awayCoworkerIds?.has(cw.id));
        const isTyping = isCoworkerActivelyTyping(cw, isAway);
        const isOnCall = Boolean(cw && activeCallCoworkerId === cw.id && activeCallPhase !== "idle");
        const inHand = Boolean(cw && phoneInHandIds?.has(cw.id));
        const prog = cw ? computeCoworkerProgression(cw) : null;
        return (
          <StudioDeskKit
            key={seat.id}
            seat={seat}
            isPaused={cw?.state === "paused"}
            freshCoffee={Boolean(cw && freshCoffeeUntil?.has(cw.id))}
            isTyping={isTyping}
            typingHand={isOnCall || inHand ? "right" : "both"}
            typingSeed={hashId(cw?.id ?? seat.id)}
            callPhase={isOnCall ? activeCallPhase : "idle"}
            phoneInHand={inHand}
            deskUnlock={prog?.deskUnlock ?? "none"}
            onFire={prog?.onFire ?? false}
          />
        );
      })}

      {/* ==================== LUSH MULTI-SPECIES BOTANICAL COLLECTION ==================== */}
      {/* Statement fiddle-leaf figs & Mediterranean olive trees + Poly Haven foliage */}
      {[
        { pos: [-13.2, 0, 8.1] as [number, number, number], h: 1.78, rot: 0.45, names: ["fiddle_fig_planter", "plant_broad", "plant_tall"] },
        { pos: [4.95, 0, 8.1] as [number, number, number], h: 1.66, rot: 0.8, names: ["monstera_ceramic", "fiddle_fig_planter", "plant_broad"] },
        { pos: [13.05, 0, 7.6] as [number, number, number], h: 1.88, rot: 2.4, names: ["potted_olive_tree", "plant_broad", "plant_tall"] },
        { pos: [5.0, 0, 0.45] as [number, number, number], h: 1.72, rot: 1.65, names: ["potted_olive_tree", "plant_broad", "plant_tall"] },
        { pos: [9.4, 0, 0.42] as [number, number, number], h: 1.52, rot: 0.25, names: ["monstera_ceramic", "plant_broad", "plant_tall"] },
        { pos: [3.2, 0, 8.1] as [number, number, number], h: 1.64, rot: 1.1, names: ["monstera_ceramic", "fiddle_fig_planter", "plant_broad"] },
      ].map((p, idx) => (
        <OptionalGLBProp
          key={`broad-${idx}`}
          name={p.names}
          targetHeight={p.h}
          position={p.pos}
          rotation={[0, p.rot, 0]}
          fallback={
            <group position={p.pos} rotation={[0, p.rot, 0]}>
              <FallbackPottedPlant tall />
            </group>
          }
        />
      ))}

      {/* Tall statement botanicals */}
      {[
        { pos: [-13.1, 0, 0.85] as [number, number, number], h: 1.48, rot: 1.2, names: ["plant_tall", "plant"] },
        { pos: [3.25, 0, -8.1] as [number, number, number], h: 1.58, rot: 2.1, names: ["fiddle_fig_planter", "plant_tall"] },
        { pos: [13.0, 0, 0.55] as [number, number, number], h: 1.82, rot: 3.1, names: ["potted_olive_tree", "plant_tall"] },
        { pos: [13.05, 0, 4.4] as [number, number, number], h: 1.54, rot: 1.9, names: ["plant_tall", "plant"] },
        { pos: [7.2, 0, 0.42] as [number, number, number], h: 1.38, rot: 0.9, names: ["plant_tall", "plant"] },
        { pos: [-6.5, 0, -8.15] as [number, number, number], h: 1.44, rot: 2.6, names: ["plant_tall", "plant"] },
      ].map((p, idx) => (
        <OptionalGLBProp
          key={`tall-${idx}`}
          name={p.names}
          targetHeight={p.h}
          position={p.pos}
          rotation={[0, p.rot, 0]}
          fallback={
            <group position={p.pos} rotation={[0, p.rot, 0]}>
              <FallbackPottedPlant tall />
            </group>
          }
        />
      ))}

      {/* Accent plants clustered around conservatory glass & studio corners */}
      {[
        { pos: [13.1, 0, 2.3] as [number, number, number], h: 0.96, rot: 0.7 },
        { pos: [7.2, 0, 8.15] as [number, number, number], h: 0.9, rot: 2.3 },
        { pos: [10.6, 0, 8.15] as [number, number, number], h: 0.94, rot: 1.4 },
        { pos: [5.0, 0, 6.2] as [number, number, number], h: 0.88, rot: 3.0 },
        { pos: [-2.75, 0, 8.25] as [number, number, number], h: 0.94, rot: 0.5 },
        { pos: [-13.15, 0, -7.0] as [number, number, number], h: 0.88, rot: 1.7 },
      ].map((p, idx) => (
        <OptionalGLBProp
          key={`small-${idx}`}
          name={["plant_small", "plant"]}
          targetHeight={p.h}
          position={p.pos}
          rotation={[0, p.rot, 0]}
          fallback={
            <group position={p.pos} rotation={[0, p.rot, 0]}>
              <FallbackPottedPlant />
            </group>
          }
        />
      ))}
    </group>
  );
};
