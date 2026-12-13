import React, { useMemo, useRef } from "react";
import { useFrame } from "@react-three/fiber";
import { RoundedBox } from "@react-three/drei";
import * as THREE from "three";
import type { SeatSlot } from "../types";

export type PhoneCallVisualPhase = "idle" | "ringing" | "connected" | "hanging_up";

/**
 * Desk-local [x, y, z] resting position for each seat's wireless charging puck & smartphone.
 * Placed cleanly on the coworker's LEFT side (desk-local -X, completely clear of mouse & mug)
 * so the left hand grabs and lifts the phone to the left ear while the right hand keeps typing.
 */
export function getDeskPhoneLocal(seat: SeatSlot): {
  pos: [number, number, number];
  rotY: number;
} {
  if (seat.kind === "dual-desk") {
    return { pos: [-0.35, 0.773, 0.14], rotY: 0.14 };
  }
  if (seat.kind === "ops-console") {
    return { pos: [-0.35, 0.767, 0.14], rotY: 0.14 };
  }
  if (seat.kind === "cafe-booth") {
    return { pos: [-0.295, 0.76, 0.055], rotY: 0.16 };
  }
  if (seat.kind === "cafe-bistro") {
    return { pos: [-0.285, 0.758, 0.04], rotY: 0.18 };
  }
  // conservatory-laptop
  return { pos: [-0.295, 0.775, 0.04], rotY: 0.16 };
}

/**
 * Build a crisp 3D flagship titanium smartphone group (dimensions: 0.074m × 0.150m × 0.0085m)
 * centered at origin with screen facing +Z, top/earpiece along +Y, and rear triple-camera island on -Z.
 * Used both on the desk charging pad (rotated flat) and attached directly to the LeftHand bone.
 */
export function buildHandheldPhoneGroup(): {
  group: THREE.Group;
  screenMat: THREE.MeshStandardMaterial;
  screenRingMat: THREE.MeshBasicMaterial;
  dispose: () => void;
} {
  const group = new THREE.Group();
  group.name = "handheld-smartphone";

  const geoms: THREE.BufferGeometry[] = [];
  const mats: THREE.Material[] = [];

  const track = <G extends THREE.BufferGeometry, M extends THREE.Material>(
    g: G,
    m: M
  ): THREE.Mesh => {
    geoms.push(g);
    mats.push(m);
    const mesh = new THREE.Mesh(g, m);
    mesh.castShadow = true;
    mesh.receiveShadow = true;
    return mesh;
  };

  // Brushed natural-titanium unibody chassis
  const bodyGeo = new THREE.BoxGeometry(0.074, 0.15, 0.0082);
  const bodyMat = new THREE.MeshPhysicalMaterial({
    color: "#363b42",
    metalness: 0.86,
    roughness: 0.24,
    clearcoat: 0.3,
  });
  group.add(track(bodyGeo, bodyMat));

  // Matte frosted glass rear panel (-Z)
  const backGeo = new THREE.PlaneGeometry(0.068, 0.144);
  const backMat = new THREE.MeshPhysicalMaterial({
    color: "#22262c",
    metalness: 0.22,
    roughness: 0.42,
    clearcoat: 0.35,
  });
  const backMesh = track(backGeo, backMat);
  backMesh.position.set(0, 0, -0.0043);
  backMesh.rotation.y = Math.PI;
  group.add(backMesh);

  // Rear precision triple-camera glass plateau (highly visible when held to ear!)
  const camIslandGeo = new THREE.BoxGeometry(0.031, 0.031, 0.0026);
  const camIslandMat = new THREE.MeshPhysicalMaterial({
    color: "#1b1f25",
    metalness: 0.4,
    roughness: 0.18,
    clearcoat: 0.8,
  });
  const camIsland = track(camIslandGeo, camIslandMat);
  camIsland.position.set(0.014, 0.048, -0.0052);
  group.add(camIsland);

  const lensRingGeo = new THREE.CylinderGeometry(0.0056, 0.0056, 0.0022, 14);
  const lensRingMat = new THREE.MeshStandardMaterial({
    color: "#7a828c",
    metalness: 0.92,
    roughness: 0.18,
  });
  const lensGlassGeo = new THREE.CylinderGeometry(0.0038, 0.0038, 0.0025, 12);
  const lensGlassMat = new THREE.MeshPhysicalMaterial({
    color: "#090d14",
    metalness: 0.3,
    roughness: 0.06,
    clearcoat: 1.0,
  });
  geoms.push(lensRingGeo, lensGlassGeo);
  mats.push(lensRingMat, lensGlassMat);

  const lensOffsets: Array<[number, number]> = [
    [0.021, 0.055],
    [0.021, 0.041],
    [0.008, 0.048],
  ];
  for (const [lx, ly] of lensOffsets) {
    const ring = new THREE.Mesh(lensRingGeo, lensRingMat);
    ring.position.set(lx, ly, -0.0066);
    ring.rotation.x = Math.PI / 2;
    group.add(ring);

    const glass = new THREE.Mesh(lensGlassGeo, lensGlassMat);
    glass.position.set(lx, ly, -0.0068);
    glass.rotation.x = Math.PI / 2;
    group.add(glass);
  }

  // Front OLED display glass (+Z)
  const screenGeo = new THREE.PlaneGeometry(0.068, 0.143);
  const screenMat = new THREE.MeshStandardMaterial({
    color: "#0e131a",
    emissive: "#1f5a3f",
    emissiveIntensity: 0.35,
    roughness: 0.12,
    metalness: 0.1,
  });
  const screenMesh = track(screenGeo, screenMat);
  screenMesh.position.set(0, 0, 0.0043);
  group.add(screenMesh);

  // Dynamic Island bezel pill at top of screen
  const islandGeo = new THREE.PlaneGeometry(0.02, 0.0055);
  const islandMat = new THREE.MeshBasicMaterial({ color: "#05070a" });
  const islandMesh = track(islandGeo, islandMat);
  islandMesh.position.set(0, 0.061, 0.0045);
  group.add(islandMesh);

  // Active call glowing green avatar ring on OLED screen
  const ringGeo = new THREE.RingGeometry(0.011, 0.0145, 24);
  const screenRingMat = new THREE.MeshBasicMaterial({
    color: "#6ef0aa",
    transparent: true,
    opacity: 0.85,
    toneMapped: false,
  });
  const ringMesh = track(ringGeo, screenRingMat);
  ringMesh.position.set(0, 0.014, 0.0046);
  group.add(ringMesh);

  // Subtle machined titanium side button
  const btnGeo = new THREE.BoxGeometry(0.0018, 0.018, 0.003);
  const btnMesh = track(btnGeo, lensRingMat);
  btnMesh.position.set(0.0378, 0.014, 0);
  group.add(btnMesh);

  return {
    group,
    screenMat,
    screenRingMat,
    dispose: () => {
      geoms.forEach((g) => g.dispose());
      mats.forEach((m) => m.dispose());
    },
  };
}

/**
 * Sleek workstation MagSafe wireless charging pad + resting titanium smartphone.
 * - Idle: dim OLED lock screen resting cleanly on the matte-leather puck.
 * - Ringing: emerald incoming-call glow, realistic buzz vibration bursts, and expanding ring waves!
 * - Picked up (`inHand`): phone seamlessly disappears from desk as the avatar's hand grips it!
 */
export const DeskPhoneStation: React.FC<{
  position: [number, number, number];
  rotationY?: number;
  callPhase?: PhoneCallVisualPhase;
  inHand?: boolean;
}> = ({ position, rotationY = 0, callPhase = "idle", inHand = false }) => {
  const phoneGroupRef = useRef<THREE.Group>(null);
  const screenMatRef = useRef<THREE.MeshStandardMaterial>(null);
  const wave1Ref = useRef<THREE.Mesh>(null);
  const wave2Ref = useRef<THREE.Mesh>(null);
  const ledMatRef = useRef<THREE.MeshStandardMaterial>(null);

  const isRinging = callPhase === "ringing" && !inHand;

  // Screen lock-clock graphic canvas (shared lightweight texture per mount)
  const idleGlowColor = useMemo(() => new THREE.Color("#16212c"), []);
  const ringGlowColor = useMemo(() => new THREE.Color("#3de694"), []);

  useFrame(({ clock }) => {
    const t = clock.getElapsedTime();
    const pg = phoneGroupRef.current;

    if (pg && !inHand) {
      if (isRinging) {
        // Authentic iPhone desk vibration pattern: 0.72s rapid buzz, 0.58s pause
        const cycle = t % 1.3;
        const buzzing = cycle < 0.72;
        const jitterX = buzzing ? Math.sin(t * 78) * 0.0019 : 0;
        const jitterZ = buzzing ? Math.cos(t * 92) * 0.0014 : 0;
        const jitterRot = buzzing ? Math.sin(t * 64) * 0.022 : 0;
        pg.position.set(jitterX, 0.0095, jitterZ);
        pg.rotation.set(0, jitterRot, 0);
      } else {
        pg.position.set(0, 0.0095, 0);
        pg.rotation.set(0, 0, 0);
      }
    }

    if (screenMatRef.current) {
      if (isRinging) {
        const pulse = 0.65 + Math.sin(t * 7.5) * 0.35;
        screenMatRef.current.emissive.copy(ringGlowColor);
        screenMatRef.current.emissiveIntensity = 1.15 + pulse * 0.75;
      } else {
        screenMatRef.current.emissive.copy(idleGlowColor);
        screenMatRef.current.emissiveIntensity = 0.22;
      }
    }

    if (ledMatRef.current) {
      if (isRinging) {
        ledMatRef.current.emissive.set("#4ef2a1");
        ledMatRef.current.emissiveIntensity = 2.0 + Math.sin(t * 9) * 0.8;
      } else if (inHand && callPhase === "connected") {
        ledMatRef.current.emissive.set("#99c693");
        ledMatRef.current.emissiveIntensity = 0.9;
      } else {
        ledMatRef.current.emissive.set("#d4b97a");
        ledMatRef.current.emissiveIntensity = 0.45;
      }
    }

    // Expanding translucent acoustic ring waves above the desk phone while ringing
    const animateWave = (mesh: THREE.Mesh | null, offset: number) => {
      if (!mesh) return;
      if (!isRinging) {
        mesh.visible = false;
        return;
      }
      mesh.visible = true;
      const p = (t * 0.95 + offset) % 1;
      const s = 1 + p * 2.4;
      mesh.scale.set(s, s, 1);
      mesh.position.y = 0.02 + p * 0.085;
      const mat = mesh.material as THREE.MeshBasicMaterial;
      mat.opacity = (1 - p) * 0.62;
    };

    animateWave(wave1Ref.current, 0);
    animateWave(wave2Ref.current, 0.5);
  });

  return (
    <group position={position} rotation={[0, rotationY, 0]}>
      {/* Slim matte-leather & anodized aluminum MagSafe desk charging puck */}
      <mesh position={[0, 0.0028, 0]} castShadow receiveShadow>
        <cylinderGeometry args={[0.042, 0.044, 0.0056, 24]} />
        <meshStandardMaterial color="#1f2329" roughness={0.62} metalness={0.32} />
      </mesh>
      <mesh position={[0, 0.0057, 0]} rotation={[Math.PI / 2, 0, 0]}>
        <torusGeometry args={[0.041, 0.0012, 8, 28]} />
        <meshStandardMaterial color="#7d848e" metalness={0.84} roughness={0.28} />
      </mesh>
      {/* Subtle MagSafe alignment ring + micro charging indicator dot */}
      <mesh position={[0, 0.0058, 0]} rotation={[-Math.PI / 2, 0, 0]}>
        <ringGeometry args={[0.019, 0.022, 24]} />
        <meshBasicMaterial color="#3c434d" transparent opacity={0.55} />
      </mesh>
      <mesh position={[0, 0.004, 0.045]}>
        <sphereGeometry args={[0.0024, 8, 8]} />
        <meshStandardMaterial
          ref={ledMatRef}
          color="#d4b97a"
          emissive="#d4b97a"
          emissiveIntensity={0.45}
          toneMapped={false}
        />
      </mesh>

      {/* Resting Titanium Smartphone (hides seamlessly the instant the avatar's hand picks it up!) */}
      <group ref={phoneGroupRef} position={[0, 0.0095, 0]} visible={!inHand}>
        {/* Brushed titanium chassis lying flat on charging puck */}
        <RoundedBox args={[0.074, 0.0082, 0.15]} radius={0.003} smoothness={2} castShadow receiveShadow>
          <meshPhysicalMaterial
            color="#363b42"
            metalness={0.86}
            roughness={0.24}
            clearcoat={0.3}
          />
        </RoundedBox>
        {/* Front OLED glass facing up */}
        <mesh position={[0, 0.0043, 0]} rotation={[-Math.PI / 2, 0, 0]}>
          <planeGeometry args={[0.068, 0.142]} />
          <meshStandardMaterial
            ref={screenMatRef}
            color="#0e141c"
            emissive="#16212c"
            emissiveIntensity={0.22}
            roughness={0.1}
            metalness={0.12}
          />
        </mesh>
        {/* Dynamic Island pill at top edge (-Z) */}
        <mesh position={[0, 0.0045, -0.059]} rotation={[-Math.PI / 2, 0, 0]}>
          <planeGeometry args={[0.02, 0.0052]} />
          <meshBasicMaterial color="#05070a" />
        </mesh>
        {/* Crisp caller ring icon when ringing */}
        {isRinging && (
          <group position={[0, 0.0047, -0.006]} rotation={[-Math.PI / 2, 0, 0]}>
            <mesh>
              <ringGeometry args={[0.013, 0.0175, 24]} />
              <meshBasicMaterial color="#e8fff2" toneMapped={false} />
            </mesh>
            <mesh position={[0, -0.036, 0]}>
              <planeGeometry args={[0.044, 0.007]} />
              <meshBasicMaterial color="#d8ffea" toneMapped={false} />
            </mesh>
          </group>
        )}
      </group>

      {/* Expanding acoustic ring pulses rising from the vibrating phone */}
      <mesh ref={wave1Ref} position={[0, 0.025, 0]} rotation={[-Math.PI / 2, 0, 0]} visible={false}>
        <ringGeometry args={[0.045, 0.052, 32]} />
        <meshBasicMaterial
          color="#69f0ab"
          transparent
          opacity={0.55}
          depthWrite={false}
          side={THREE.DoubleSide}
          toneMapped={false}
        />
      </mesh>
      <mesh ref={wave2Ref} position={[0, 0.025, 0]} rotation={[-Math.PI / 2, 0, 0]} visible={false}>
        <ringGeometry args={[0.045, 0.052, 32]} />
        <meshBasicMaterial
          color="#a8f5cc"
          transparent
          opacity={0.45}
          depthWrite={false}
          side={THREE.DoubleSide}
          toneMapped={false}
        />
      </mesh>
    </group>
  );
};
