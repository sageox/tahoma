import React, { useRef } from "react";
import { useFrame } from "@react-three/fiber";
import * as THREE from "three";
import type { PlayerPose } from "../types";
import { StudioCoffeeMug } from "./WorkstationKit";

const _offset = new THREE.Vector3();

/**
 * Diegetic first-person steaming ceramic espresso mug carried in bottom-right view
 * after brewing at the Café bar, ready to deliver to any coworker's desk.
 */
export const FirstPersonMug: React.FC<{
  visible: boolean;
  playerPoseRef: React.MutableRefObject<PlayerPose>;
}> = ({ visible, playerPoseRef }) => {
  const groupRef = useRef<THREE.Group>(null);
  const swayPhase = useRef(0);

  useFrame(({ camera, clock }, delta) => {
    const g = groupRef.current;
    if (!g) return;
    if (!visible) {
      g.visible = false;
      return;
    }
    g.visible = true;
    const speed = playerPoseRef.current.speed;
    swayPhase.current += Math.min(delta, 0.05) * (speed > 0.2 ? 8.2 : 1.8);
    const bobY = Math.sin(swayPhase.current) * (speed > 0.2 ? 0.011 : 0.0025);
    const bobX = Math.cos(swayPhase.current * 0.5) * (speed > 0.2 ? 0.008 : 0.0015);

    _offset.set(0.24 + bobX, -0.21 + bobY, -0.46).applyQuaternion(camera.quaternion);
    g.position.copy(camera.position).add(_offset);
    g.quaternion.copy(camera.quaternion);
    g.rotateY(-0.55);
    g.rotateX(0.08 + Math.sin(clock.elapsedTime * 1.4) * 0.015);
  });

  return (
    <group ref={groupRef} visible={false}>
      <StudioCoffeeMug position={[0, -0.04, 0]} accentHex="#d9a54c" steam coaster={false} />
    </group>
  );
};
