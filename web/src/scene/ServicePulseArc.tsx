import React, { useEffect, useMemo, useRef } from "react";
import { useFrame } from "@react-three/fiber";
import * as THREE from "three";

const SERVICE_COLORS: Record<string, string> = {
  github: "#82ccff",
  slack: "#e091d8",
  aws: "#f2b25c",
  datadog: "#b394f6",
  linear: "#7aa2f7",
  postgres: "#5be0c8",
};

function colorForService(service: string): string {
  const lower = service.toLowerCase();
  for (const [key, hex] of Object.entries(SERVICE_COLORS)) {
    if (lower.includes(key)) return hex;
  }
  return "#5be0c8";
}

export interface ServicePulseArcProps {
  id: string;
  service: string;
  from: [number, number, number];
  to: [number, number, number];
  seed: number;
}

const _pt = new THREE.Vector3();

/**
 * Visualizes live external service calls (`stage.services` from `/api/stage`) as sleek
 * fiber-optic telemetry pulses arcing from the calling coworker's workstation into the
 * Ops Bay server rack wall.
 */
export const ServicePulseArc: React.FC<ServicePulseArcProps> = ({
  service,
  from,
  to,
  seed,
}) => {
  const packetRef = useRef<THREE.Mesh>(null);
  const trailRef = useRef<THREE.Mesh>(null);
  const ringRef = useRef<THREE.Mesh>(null);
  const color = useMemo(() => colorForService(service), [service]);
  const offset = useMemo(() => ((seed * 41) % 100) / 100, [seed]);

  const { curve, lineGeo } = useMemo(() => {
    const start = new THREE.Vector3(...from);
    const end = new THREE.Vector3(...to);
    const mid = start.clone().lerp(end, 0.5);
    mid.y = Math.min(3.7, Math.max(start.y, end.y) + 1.15);
    const cp1 = start.clone().lerp(mid, 0.65);
    cp1.y = mid.y - 0.15;
    const cp2 = mid.clone().lerp(end, 0.45);
    cp2.y = mid.y;
    const c = new THREE.CubicBezierCurve3(start, cp1, cp2, end);
    const geo = new THREE.TubeGeometry(c, 42, 0.0055, 5, false);
    return { curve: c, lineGeo: geo };
  }, [from, to]);

  useEffect(() => () => lineGeo.dispose(), [lineGeo]);

  useFrame(({ clock }) => {
    const u = (clock.elapsedTime * 0.28 + offset) % 1;
    if (packetRef.current) {
      curve.getPointAt(u, _pt);
      packetRef.current.position.copy(_pt);
      const s = 0.7 + Math.sin(u * Math.PI) * 0.6;
      packetRef.current.scale.setScalar(s);
    }
    if (trailRef.current) {
      const tu = Math.max(0, u - 0.045);
      curve.getPointAt(tu, _pt);
      trailRef.current.position.copy(_pt);
    }
    if (ringRef.current) {
      const arrival = u > 0.84 ? (u - 0.84) / 0.16 : 0;
      ringRef.current.visible = arrival > 0;
      if (arrival > 0) {
        ringRef.current.scale.setScalar(0.5 + arrival * 2.1);
        const mat = ringRef.current.material as THREE.MeshBasicMaterial;
        mat.opacity = (1 - arrival) * 0.65;
      }
    }
  });

  return (
    <group>
      <mesh geometry={lineGeo}>
        <meshBasicMaterial
          color={color}
          transparent
          opacity={0.22}
          depthWrite={false}
          blending={THREE.AdditiveBlending}
          toneMapped={false}
        />
      </mesh>
      <mesh ref={packetRef}>
        <octahedronGeometry args={[0.048, 0]} />
        <meshBasicMaterial color={color} toneMapped={false} />
      </mesh>
      <mesh ref={trailRef}>
        <sphereGeometry args={[0.026, 8, 8]} />
        <meshBasicMaterial
          color={color}
          transparent
          opacity={0.55}
          depthWrite={false}
          blending={THREE.AdditiveBlending}
          toneMapped={false}
        />
      </mesh>
      <mesh ref={ringRef} position={to} rotation={[0, -Math.PI / 2, 0]} visible={false}>
        <ringGeometry args={[0.07, 0.1, 20]} />
        <meshBasicMaterial
          color={color}
          transparent
          opacity={0.5}
          depthWrite={false}
          side={THREE.DoubleSide}
          toneMapped={false}
        />
      </mesh>
    </group>
  );
};
