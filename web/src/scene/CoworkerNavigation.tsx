import React, { useEffect, useRef, useState } from "react";
import { useFrame, useThree, type ThreeEvent } from "@react-three/fiber";
import { CameraControls } from "@react-three/drei";
import type CameraControlsImpl from "camera-controls";
import * as THREE from "three";
import { clampWalkPoint, EYE_HEIGHT, STUDIO_BOUNDS } from "../data/seats";
import type { CameraGoal } from "../types";

export interface CoworkerNavigationProps {
  cameraGoal: CameraGoal;
  isOverview: boolean;
  /** Keeps the camera's target on this coworker's avatar as it walks; null leaves the camera be. */
  followCoworkerId: string | null;
  activePods: Set<string>;
  onWalkReleaseFocus: () => void;
  /** Filled in here with a function that multiplies the camera's distance to its target. */
  zoomRef: React.RefObject<((distanceFactor: number) => void) | null>;
}

// Zoom-out limit in every direction. STUDIO_BOUNDS limit only x and z, so a view looking steeply
// down could otherwise back away about 100 m, past the camera's far plane.
const MAX_DISTANCE = 26;

// Following a walking coworker: target at chest height, camera 3.6 m away looking about 26° down,
// farther and higher than the over-the-shoulder view so the room around the walk shows. The camera
// sits southeast of the coworker: the café, where the Coffee button sends them, is the studio's
// northwest corner, so the walk heads away from the camera and the walk back comes toward it.
const FOLLOW_TARGET_Y = 1.1;
const FOLLOW_DISTANCE = 3.6;
const FOLLOW_POLAR = 1.12;
const FOLLOW_AZIMUTH = Math.PI / 4;

const _spherical = new THREE.Spherical();
const _back = new THREE.Vector3();
const _camPos = new THREE.Vector3();
const _camTarget = new THREE.Vector3();
const _forward = new THREE.Vector3();
const _right = new THREE.Vector3();
const _move = new THREE.Vector3();
const _up = new THREE.Vector3(0, 1, 0);
const _followPos = new THREE.Vector3();

/** Matterport-style concentric floor ring following cursor & click ripple. */
const FloorReticle: React.FC<{
  hoverPos: [number, number] | null;
  ripple: { x: number; z: number; t0: number } | null;
}> = ({ hoverPos, ripple }) => {
  const rippleRef = useRef<THREE.Mesh>(null);

  useFrame(({ clock }) => {
    const m = rippleRef.current;
    if (!m || !ripple) return;
    const elapsed = clock.elapsedTime - ripple.t0;
    if (elapsed > 0.75) {
      m.visible = false;
      return;
    }
    m.visible = true;
    const p = elapsed / 0.75;
    m.scale.setScalar(1 + p * 1.15);
    const mat = m.material as THREE.MeshBasicMaterial;
    mat.opacity = (1 - p) * 0.55;
  });

  return (
    <>
      {hoverPos && (
        <group position={[hoverPos[0], 0.014, hoverPos[1]]} rotation={[-Math.PI / 2, 0, 0]}>
          {/* Outer soft translucent ring */}
          <mesh>
            <ringGeometry args={[0.31, 0.37, 48]} />
            <meshBasicMaterial
              color="#fff9ee"
              transparent
              opacity={0.62}
              depthWrite={false}
            />
          </mesh>
          {/* Inner crisp Matterport accent ring */}
          <mesh>
            <ringGeometry args={[0.21, 0.232, 48]} />
            <meshBasicMaterial
              color="#f5ecd8"
              transparent
              opacity={0.48}
              depthWrite={false}
            />
          </mesh>
          {/* Soft center glow disc */}
          <mesh>
            <circleGeometry args={[0.2, 32]} />
            <meshBasicMaterial
              color="#fff8eb"
              transparent
              opacity={0.1}
              depthWrite={false}
            />
          </mesh>
        </group>
      )}

      {ripple && (
        <mesh
          ref={rippleRef}
          position={[ripple.x, 0.016, ripple.z]}
          rotation={[-Math.PI / 2, 0, 0]}
        >
          <ringGeometry args={[0.32, 0.37, 48]} />
          <meshBasicMaterial
            color="#99c693"
            transparent
            opacity={0.5}
            depthWrite={false}
          />
        </mesh>
      )}
    </>
  );
};

export const CoworkerNavigation: React.FC<CoworkerNavigationProps> = ({
  cameraGoal,
  isOverview,
  followCoworkerId,
  activePods,
  onWalkReleaseFocus,
  zoomRef,
}) => {
  const controlsRef = useRef<CameraControlsImpl>(null);
  const { clock, gl, scene } = useThree();
  const followedRef = useRef<THREE.Object3D | null>(null);
  const keysRef = useRef<Set<string>>(new Set());
  const pointerDownXY = useRef<{ x: number; y: number } | null>(null);
  const [hoverPos, setHoverPos] = useState<[number, number] | null>(null);
  const [ripple, setRipple] = useState<{ x: number; z: number; t0: number } | null>(null);
  const initializedRef = useRef(false);

  // Smoothly apply camera goal transitions (initial loft POV, coworker shoulder focus, zone jumps, overview)
  useEffect(() => {
    const ctrl = controlsRef.current;
    if (!ctrl) return;
    const enableTransition = initializedRef.current && !cameraGoal.instant;
    initializedRef.current = true;
    void ctrl.setLookAt(
      cameraGoal.position[0],
      cameraGoal.position[1],
      cameraGoal.position[2],
      cameraGoal.target[0],
      cameraGoal.target[1],
      cameraGoal.target[2],
      enableTransition
    );
  }, [cameraGoal]);

  useEffect(() => {
    followedRef.current = null;
    const ctrl = controlsRef.current;
    if (!ctrl || !followCoworkerId) return;
    // rotateTo turns through the angle difference as given, so aim at the nearest equivalent
    const theta = ctrl.getSpherical(_spherical).theta;
    const turn = THREE.MathUtils.euclideanModulo(FOLLOW_AZIMUTH - theta + Math.PI, Math.PI * 2) - Math.PI;
    void ctrl.rotateTo(theta + turn, FOLLOW_POLAR, true);
    void ctrl.dollyTo(FOLLOW_DISTANCE, true);
  }, [followCoworkerId]);

  // camera-controls places the camera by its offset from the target, so moving the target carries
  // the camera along: it trails the walk and still orbits and zooms as usual. CoworkerAvatar names
  // its root group `coworker:<id>`.
  useFrame(() => {
    const ctrl = controlsRef.current;
    if (!ctrl || !followCoworkerId) return;
    followedRef.current ??= scene.getObjectByName(`coworker:${followCoworkerId}`) ?? null;
    if (!followedRef.current) return;
    followedRef.current.getWorldPosition(_followPos);
    void ctrl.moveTo(_followPos.x, FOLLOW_TARGET_Y, _followPos.z, true);
  });

  useEffect(() => {
    // Starts from the distance the current move ends at (getSpherical's default), so steps
    // taken during a transition add up.
    const zoomBy = (distanceFactor: number, smooth: boolean) => {
      const ctrl = controlsRef.current;
      if (ctrl) void ctrl.dollyTo(ctrl.getSpherical(_spherical).radius * distanceFactor, smooth);
    };
    zoomRef.current = (distanceFactor) => zoomBy(distanceFactor, true);

    // Chromium sends a trackpad pinch as wheel events with ctrlKey set and
    // deltaY = -100·ln(scale), so exp(deltaY / 100) dollies as far as the fingers spread: twice
    // as far apart, half the distance. CameraControls handles plain scrolling.
    const el = gl.domElement;
    const onWheel = (e: WheelEvent) => {
      if (!e.ctrlKey) return;
      e.preventDefault(); // else the browser zooms the page
      zoomBy(Math.exp(e.deltaY / 100), false);
    };
    el.addEventListener("wheel", onWheel, { passive: false });
    return () => {
      el.removeEventListener("wheel", onWheel);
      zoomRef.current = null;
    };
  }, [gl, zoomRef]);

  // Caps zooming out at STUDIO_BOUNDS, which keep walking inside the outer walls. Some outer walls
  // are solid boxes, so a camera backed through one shows a blank wall; the Loft view starts
  // 1.2 m from one.
  useFrame(() => {
    const ctrl = controlsRef.current;
    if (!ctrl) return;
    if (isOverview) {
      ctrl.maxDistance = Math.hypot(...cameraGoal.position);
      return;
    }
    ctrl.getTarget(_camTarget);
    ctrl.getPosition(_camPos);
    const distance = _back.subVectors(_camPos, _camTarget).length();
    _back.divideScalar(distance);
    let room = MAX_DISTANCE;
    if (_back.x > 0) room = Math.min(room, (STUDIO_BOUNDS.maxX - _camTarget.x) / _back.x);
    if (_back.x < 0) room = Math.min(room, (STUDIO_BOUNDS.minX - _camTarget.x) / _back.x);
    if (_back.z > 0) room = Math.min(room, (STUDIO_BOUNDS.maxZ - _camTarget.z) / _back.z);
    if (_back.z < 0) room = Math.min(room, (STUDIO_BOUNDS.minZ - _camTarget.z) / _back.z);
    // A followed coworker walks the target toward walls, so pull the camera in to stay inside them
    if (followCoworkerId && distance > room) void ctrl.dollyTo(room, true);
    // Never below the current distance: a camera already past the bounds (orbiting can put it
    // there) would otherwise jump inward on its next zoom.
    ctrl.maxDistance = Math.max(room, distance);
  });

  // Keyboard listener for WASD / Arrow smooth eye-level walking
  useEffect(() => {
    const isTypingTarget = (el: EventTarget | null) => {
      if (!(el instanceof HTMLElement)) return false;
      const tag = el.tagName;
      return tag === "INPUT" || tag === "TEXTAREA" || el.isContentEditable;
    };

    const onKeyDown = (e: KeyboardEvent) => {
      if (isTypingTarget(e.target)) return;
      const k = e.key.toLowerCase();
      if (["w", "a", "s", "d", "arrowup", "arrowdown", "arrowleft", "arrowright"].includes(k)) {
        keysRef.current.add(k);
      }
    };
    const onKeyUp = (e: KeyboardEvent) => {
      keysRef.current.delete(e.key.toLowerCase());
    };
    const onBlur = () => {
      keysRef.current.clear();
    };
    window.addEventListener("keydown", onKeyDown);
    window.addEventListener("keyup", onKeyUp);
    window.addEventListener("blur", onBlur);
    return () => {
      window.removeEventListener("keydown", onKeyDown);
      window.removeEventListener("keyup", onKeyUp);
      window.removeEventListener("blur", onBlur);
    };
  }, []);

  // Continuous smooth WASD / Arrow horizontal walking locked at EYE_HEIGHT
  useFrame((_, delta) => {
    const ctrl = controlsRef.current;
    const keys = keysRef.current;
    if (!ctrl || keys.size === 0) return;

    const fwd =
      (keys.has("w") || keys.has("arrowup") ? 1 : 0) -
      (keys.has("s") || keys.has("arrowdown") ? 1 : 0);
    const strafe =
      (keys.has("d") || keys.has("arrowright") ? 1 : 0) -
      (keys.has("a") || keys.has("arrowleft") ? 1 : 0);
    if (fwd === 0 && strafe === 0) return;

    ctrl.getPosition(_camPos);
    ctrl.getTarget(_camTarget);

    _forward.subVectors(_camTarget, _camPos);
    _forward.y = 0;
    if (_forward.lengthSq() < 1e-5) _forward.set(0, 0, -1);
    else _forward.normalize();

    _right.crossVectors(_forward, _up).normalize();
    _move.set(0, 0, 0).addScaledVector(_forward, fwd).addScaledVector(_right, strafe);
    if (_move.lengthSq() < 1e-5) return;
    _move.normalize();

    const step = Math.min(delta, 0.05) * 3.6;
    const [nextX, nextZ] = clampWalkPoint(
      _camPos.x + _move.x * step,
      _camPos.z + _move.z * step,
      activePods
    );
    const dx = nextX - _camPos.x;
    const dz = nextZ - _camPos.z;
    const nextY = isOverview ? _camPos.y : EYE_HEIGHT;
    const dy = nextY - _camPos.y;

    void ctrl.setLookAt(
      nextX,
      nextY,
      nextZ,
      _camTarget.x + dx,
      isOverview ? _camTarget.y : Math.max(0.7, Math.min(2.2, _camTarget.y + dy)),
      _camTarget.z + dz,
      false
    );
  });

  const handleFloorPointerDown = (e: ThreeEvent<PointerEvent>) => {
    pointerDownXY.current = { x: e.clientX, y: e.clientY };
  };

  const handleFloorMove = (e: ThreeEvent<PointerEvent>) => {
    const [cx, cz] = clampWalkPoint(e.point.x, e.point.z, activePods);
    setHoverPos([cx, cz]);
  };

  const handleFloorClick = (e: ThreeEvent<MouseEvent>) => {
    const down = pointerDownXY.current;
    if (down) {
      const dist = Math.hypot(e.clientX - down.x, e.clientY - down.y);
      if (dist > 6) return; // user dragged to orbit/look — don't walk!
    }
    const ctrl = controlsRef.current;
    if (!ctrl) return;

    const [destX, destZ] = clampWalkPoint(e.point.x, e.point.z, activePods);
    ctrl.getPosition(_camPos);
    ctrl.getTarget(_camTarget);

    // Keep natural forward view direction, nudging gently toward walking direction
    const walkDx = destX - _camPos.x;
    const walkDz = destZ - _camPos.z;
    const walkLen = Math.hypot(walkDx, walkDz);

    _forward.subVectors(_camTarget, _camPos);
    _forward.y = 0;
    if (_forward.lengthSq() < 1e-4) _forward.set(0, 0, -1);
    else _forward.normalize();

    if (walkLen > 0.65) {
      const walkDirX = walkDx / walkLen;
      const walkDirZ = walkDz / walkLen;
      _forward.x = THREE.MathUtils.lerp(_forward.x, walkDirX, 0.38);
      _forward.z = THREE.MathUtils.lerp(_forward.z, walkDirZ, 0.38);
      _forward.normalize();
    }

    const lookDist = 3.2;
    onWalkReleaseFocus();
    setRipple({ x: destX, z: destZ, t0: clock.elapsedTime });

    void ctrl.setLookAt(
      destX,
      EYE_HEIGHT,
      destZ,
      destX + _forward.x * lookDist,
      1.32,
      destZ + _forward.z * lookDist,
      true
    );
  };

  return (
    <>
      <CameraControls
        ref={controlsRef}
        makeDefault
        smoothTime={0.42}
        draggingSmoothTime={0.14}
        truckSpeed={0.85}
        polarRotateSpeed={0.58}
        azimuthRotateSpeed={0.62}
        minDistance={0.55}
        minPolarAngle={0.28}
        maxPolarAngle={Math.PI * 0.54}
        // CameraControls turns a ctrlKey wheel event (a pinch) into a lens zoom (camera.zoom).
        // Holding the zoom at 1 leaves pinches to onWheel, which moves the camera instead.
        minZoom={1}
        maxZoom={1}
      />

      {/* Full-studio click-to-walk floor raycast plane (28m × 18m) */}
      <mesh
        position={[0, 0.005, 0]}
        rotation={[-Math.PI / 2, 0, 0]}
        onPointerDown={handleFloorPointerDown}
        onPointerMove={handleFloorMove}
        onPointerOut={() => setHoverPos(null)}
        onClick={handleFloorClick}
      >
        <planeGeometry args={[27.6, 17.6]} />
        <meshBasicMaterial transparent opacity={0} depthWrite={false} />
      </mesh>

      <FloorReticle hoverPos={hoverPos} ripple={ripple} />
    </>
  );
};
