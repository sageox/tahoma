import React, { useEffect, useMemo, useRef } from "react";
import { useFrame } from "@react-three/fiber";
import * as THREE from "three";
import { OptionalGLBProp } from "./AssetKit";

/** Sculpted crisp origami paper plane dart (fallback if paper_plane.glb isn't loaded). */
const SculptedOrigamiPlane: React.FC = () => {
  const geom = useMemo(() => {
    const g = new THREE.BufferGeometry();
    // Sharp origami dart pointing along +Z, wings spread on X, crisp center fold keel
    const positions = new Float32Array([
      // Left upper wing
      0, 0.015, 0.24,   -0.16, 0.028, -0.14,   -0.018, 0.012, -0.12,
      // Right upper wing
      0, 0.015, 0.24,    0.018, 0.012, -0.12,   0.16, 0.028, -0.14,
      // Left center fold keel
      0, 0.015, 0.24,   -0.018, 0.012, -0.12,   0, -0.045, -0.1,
      // Right center fold keel
      0, 0.015, 0.24,    0, -0.045, -0.1,       0.018, 0.012, -0.12,
    ]);
    g.setAttribute("position", new THREE.BufferAttribute(positions, 3));
    g.computeVertexNormals();
    return g;
  }, []);

  useEffect(() => () => geom.dispose(), [geom]);

  return (
    <mesh geometry={geom}>
      <meshStandardMaterial
        color="#fff6dc"
        emissive="#f4d078"
        emissiveIntensity={1.4}
        roughness={0.35}
        side={THREE.DoubleSide}
        toneMapped={false}
      />
    </mesh>
  );
};

export interface PaperPlaneArcProps {
  id: number;
  from: [number, number, number];
  to: [number, number, number];
  active: boolean;
}

const _pos = new THREE.Vector3();
const _tan = new THREE.Vector3();
const _lookTarget = new THREE.Vector3();

export const PaperPlaneArc: React.FC<PaperPlaneArcProps> = ({ id, from, to, active }) => {
  const planeRef = useRef<THREE.Group>(null);
  const motesRef = useRef<THREE.Group>(null);
  const phaseOffset = useMemo(() => ((((id * 37) % 100) + 100) % 100) / 100, [id]);

  // Soaring graceful overhead cubic Bézier curve (peaking comfortably below 3.8m timber trusses)
  const { curve, tubeGeo } = useMemo(() => {
    const start = new THREE.Vector3(...from);
    const end = new THREE.Vector3(...to);
    const dist = start.distanceTo(end);
    const peakY = Math.min(3.55, 2.35 + dist * 0.13);

    // Slight graceful lateral curve so arcs feel airy and organic
    const mid = start.clone().lerp(end, 0.5);
    const dir = end.clone().sub(start);
    const perp = new THREE.Vector3(-dir.z, 0, dir.x).normalize();
    const sway = (id % 2 === 0 ? 1 : -1) * Math.min(1.1, dist * 0.12);

    const cp1 = start
      .clone()
      .lerp(end, 0.3)
      .addScaledVector(perp, sway * 0.8);
    cp1.y = peakY;

    const cp2 = start
      .clone()
      .lerp(end, 0.72)
      .addScaledVector(perp, sway * 0.6);
    cp2.y = peakY + 0.12;

    const c = new THREE.CubicBezierCurve3(start, cp1, cp2, end);

    // Build vertex-colored luminous ribbon tube (sage-green #99c693 -> warm gold #f2cb6e)
    const segs = 64;
    const radialSegs = 6;
    const geo = new THREE.TubeGeometry(c, segs, 0.011, radialSegs, false);
    const count = geo.attributes.position.count;
    const colors = new Float32Array(count * 3);
    const cStart = new THREE.Color("#99c693");
    const cEnd = new THREE.Color("#f3cd70");
    const tmp = new THREE.Color();

    for (let i = 0; i < count; i++) {
      // TubeGeometry orders rings along tubular segments
      const ringIdx = Math.floor(i / (radialSegs + 1));
      const u = Math.min(1, ringIdx / segs);
      tmp.copy(cStart).lerp(cEnd, u);
      colors[i * 3] = tmp.r;
      colors[i * 3 + 1] = tmp.g;
      colors[i * 3 + 2] = tmp.b;
    }
    geo.setAttribute("color", new THREE.BufferAttribute(colors, 3));
    void mid;
    return { curve: c, tubeGeo: geo };
  }, [from, to, id]);

  useEffect(() => () => tubeGeo.dispose(), [tubeGeo]);

  const moteOffsets = useMemo(
    () => [0.025, 0.048, 0.072, 0.098, 0.126, 0.156, 0.19, 0.225],
    []
  );

  useFrame(({ clock }) => {
    const speed = active ? 0.16 : 0.085;
    const u = (((clock.getElapsedTime() * speed + phaseOffset) % 1) + 1) % 1;

    if (planeRef.current) {
      curve.getPointAt(u, _pos);
      curve.getTangentAt(u, _tan).normalize();
      planeRef.current.position.copy(_pos);
      _lookTarget.copy(_pos).add(_tan);
      planeRef.current.lookAt(_lookTarget);
      // Graceful slight bank roll
      planeRef.current.rotateZ(Math.sin(u * Math.PI * 2) * 0.22);
      // Soft scale-in/out at desk endpoints
      const edgeFade = Math.sin(Math.min(1, Math.max(0, u)) * Math.PI);
      planeRef.current.scale.setScalar(0.65 + edgeFade * 0.45);
    }

    if (motesRef.current) {
      motesRef.current.children.forEach((child, idx) => {
        const lag = moteOffsets[idx] ?? 0.05;
        const mu = (u - lag + 1) % 1;
        curve.getPointAt(mu, _pos);
        const flutter = clock.getElapsedTime() * 3.0 + idx * 1.4;
        child.position.set(
          _pos.x + Math.sin(flutter) * 0.035,
          _pos.y + Math.cos(flutter * 1.2) * 0.03,
          _pos.z + Math.cos(flutter * 0.9) * 0.035
        );
        const fade = Math.max(0, 1 - idx / moteOffsets.length) * Math.sin(mu * Math.PI);
        child.scale.setScalar(0.45 + fade * 0.9);
      });
    }
  });

  return (
    <group>
      {/* Translucent luminous sage-to-gold handoff curve */}
      <mesh geometry={tubeGeo}>
        <meshBasicMaterial
          vertexColors
          transparent
          opacity={active ? 0.52 : 0.28}
          depthWrite={false}
          blending={THREE.AdditiveBlending}
          toneMapped={false}
        />
      </mesh>

      {/* Gliding origami paper plane */}
      <group ref={planeRef}>
        <OptionalGLBProp
          name={["paper_plane"]}
          targetHeight={0.14}
          fallback={<SculptedOrigamiPlane />}
        />
      </group>

      {/* Sparkling golden trail motes */}
      <group ref={motesRef}>
        {moteOffsets.map((_, idx) => (
          <mesh key={idx}>
            <sphereGeometry args={[0.015, 6, 6]} />
            <meshBasicMaterial
              color={idx % 2 === 0 ? "#ffe596" : "#b2e2ab"}
              transparent
              opacity={0.78 - idx * 0.08}
              depthWrite={false}
              blending={THREE.AdditiveBlending}
              toneMapped={false}
            />
          </mesh>
        ))}
      </group>
    </group>
  );
};
