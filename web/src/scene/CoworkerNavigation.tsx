import React, { useEffect, useRef, useState } from "react";
import { useFrame, useThree, type ThreeEvent } from "@react-three/fiber";
import { CameraControls } from "@react-three/drei";
import type CameraControlsImpl from "camera-controls";
import * as THREE from "three";
import {
  clampWalkPoint,
  EYE_HEIGHT,
  FPV_ENTRY_POSE,
  FPV_WALK_RADIUS,
  getFloorSurface,
  getZoneAtPoint,
  slideWalkPoint,
  STUDIO_BOUNDS,
} from "../data/seats";
import type { CameraGoal, NavigationMode, PlayerPose, ZoneId } from "../types";
import { studioAudio } from "./StudioAudio";

export interface CoworkerNavigationProps {
  cameraGoal: CameraGoal;
  isOverview: boolean;
  navMode: NavigationMode;
  /** Optional explicit teleport target (e.g. clicking the minimap or dropping into FPV). */
  fpvTeleport?: { x: number; z: number; yaw?: number; seq: number } | null;
  /** Keeps the camera's target on this coworker's avatar as it walks; null leaves the camera be. */
  followCoworkerId: string | null;
  activePods: Set<string>;
  playerPoseRef: React.MutableRefObject<PlayerPose>;
  onWalkReleaseFocus: () => void;
  onPointerLockChange?: (locked: boolean) => void;
  onZoneWalkChange?: (zone: ZoneId) => void;
  /** Filled in here with a function that multiplies the camera's distance to its target. */
  zoomRef: React.RefObject<((distanceFactor: number) => void) | null>;
}

const MAX_DISTANCE = 26;
const EXPLORE_FOV = 44;
const FPV_FOV = 62;
const FPV_EYE_HEIGHT = 1.6;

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
const _fpvEuler = new THREE.Euler(0, 0, 0, "YXZ");
const _lookDir = new THREE.Vector3();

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
          <mesh>
            <ringGeometry args={[0.31, 0.37, 48]} />
            <meshBasicMaterial color="#fff9ee" transparent opacity={0.62} depthWrite={false} />
          </mesh>
          <mesh>
            <ringGeometry args={[0.21, 0.232, 48]} />
            <meshBasicMaterial color="#f5ecd8" transparent opacity={0.48} depthWrite={false} />
          </mesh>
          <mesh>
            <circleGeometry args={[0.2, 32]} />
            <meshBasicMaterial color="#fff8eb" transparent opacity={0.1} depthWrite={false} />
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
          <meshBasicMaterial color="#99c693" transparent opacity={0.5} depthWrite={false} />
        </mesh>
      )}
    </>
  );
};

export const CoworkerNavigation: React.FC<CoworkerNavigationProps> = ({
  cameraGoal,
  isOverview,
  navMode,
  fpvTeleport = null,
  followCoworkerId,
  activePods,
  playerPoseRef,
  onWalkReleaseFocus,
  onPointerLockChange,
  onZoneWalkChange,
  zoomRef,
}) => {
  const controlsRef = useRef<CameraControlsImpl>(null);
  const { camera, clock, gl, scene } = useThree();
  const followedRef = useRef<THREE.Object3D | null>(null);
  const keysRef = useRef<Set<string>>(new Set());
  const pointerDownXY = useRef<{ x: number; y: number } | null>(null);
  const [hoverPos, setHoverPos] = useState<[number, number] | null>(null);
  const [ripple, setRipple] = useState<{ x: number; z: number; t0: number } | null>(null);
  const initializedRef = useRef(false);
  const lastReportedZoneRef = useRef<ZoneId>("loft");
  const activePodsRef = useRef(activePods);
  activePodsRef.current = activePods;
  const lastTeleportSeqRef = useRef<number | null>(null);
  const lastCameraGoalSeqRef = useRef<number | null>(null);

  // True First-Person state (mutable ref -> 60 FPS with zero React allocations)
  const fpvRef = useRef({
    x: FPV_ENTRY_POSE.position[0],
    z: FPV_ENTRY_POSE.position[2],
    yaw: FPV_ENTRY_POSE.yaw,
    pitch: -0.04,
    velX: 0,
    velZ: 0,
    bobPhase: 0,
    lastStepHalf: 0,
    dragging: false,
    dragMoved: false,
    lastClientX: 0,
    lastClientY: 0,
    locked: false,
  });

  const prevNavModeRef = useRef<NavigationMode>(navMode);

  // Sync pose cleanly when toggling between Explore and FPV
  useEffect(() => {
    const prev = prevNavModeRef.current;
    prevNavModeRef.current = navMode;

    if (navMode === "fpv" && prev !== "fpv") {
      // If coming from Overview or high up, spawn cleanly at the South Entry doors;
      // otherwise drop straight into FPV at the camera's current walkable floor position!
      const fromOverview = camera.position.y > 4.2;
      if (fromOverview) {
        fpvRef.current.x = FPV_ENTRY_POSE.position[0];
        fpvRef.current.z = FPV_ENTRY_POSE.position[2];
        fpvRef.current.yaw = FPV_ENTRY_POSE.yaw;
        fpvRef.current.pitch = -0.04;
      } else {
        const [sx, sz] = clampWalkPoint(
          camera.position.x,
          camera.position.z,
          activePodsRef.current,
          FPV_WALK_RADIUS
        );
        fpvRef.current.x = sx;
        fpvRef.current.z = sz;
        camera.getWorldDirection(_lookDir);
        fpvRef.current.yaw = Math.atan2(-_lookDir.x, -_lookDir.z);
        fpvRef.current.pitch = THREE.MathUtils.clamp(
          Math.asin(THREE.MathUtils.clamp(_lookDir.y, -0.95, 0.95)),
          -1.05,
          1.05
        );
      }
      fpvRef.current.velX = 0;
      fpvRef.current.velZ = 0;
      setHoverPos(null);
    } else if (navMode === "explore" && prev === "fpv") {
      if (document.pointerLockElement === gl.domElement) {
        document.exitPointerLock?.();
      }
      fpvRef.current.locked = false;
      onPointerLockChange?.(false);
      // Sync CameraControls seamlessly from current FPV pose so there's zero snap
      const ctrl = controlsRef.current;
      if (ctrl) {
        const { x, z, yaw, pitch } = fpvRef.current;
        const dist = 3.2;
        const dx = -Math.sin(yaw) * Math.cos(pitch) * dist;
        const dy = Math.sin(pitch) * dist;
        const dz = -Math.cos(yaw) * Math.cos(pitch) * dist;
        void ctrl.setLookAt(x, EYE_HEIGHT, z, x + dx, EYE_HEIGHT + dy, z + dz, false);
      }
    }
  }, [navMode, camera, gl, onPointerLockChange]);

  // Explicit FPV teleport (e.g., Walk In entry button or clicking the minimap) — applied once per seq
  useEffect(() => {
    if (!fpvTeleport || fpvTeleport.seq === lastTeleportSeqRef.current) return;
    lastTeleportSeqRef.current = fpvTeleport.seq;
    const margin = navMode === "fpv" ? FPV_WALK_RADIUS : 0.24;
    const [cx, cz] = clampWalkPoint(fpvTeleport.x, fpvTeleport.z, activePodsRef.current, margin);
    if (navMode === "fpv") {
      fpvRef.current.x = cx;
      fpvRef.current.z = cz;
      fpvRef.current.velX = 0;
      fpvRef.current.velZ = 0;
      if (fpvTeleport.yaw !== undefined) {
        fpvRef.current.yaw = fpvTeleport.yaw;
        fpvRef.current.pitch = -0.04;
      }
    } else {
      const ctrl = controlsRef.current;
      if (ctrl) {
        const yaw = fpvTeleport.yaw ?? playerPoseRef.current.yaw;
        const lookX = cx - Math.sin(yaw) * 3.2;
        const lookZ = cz - Math.cos(yaw) * 3.2;
        void ctrl.setLookAt(cx, EYE_HEIGHT, cz, lookX, 1.32, lookZ, true);
      }
    }
  }, [fpvTeleport, navMode, playerPoseRef]);

  // Pointer Lock & seamless drag-to-look listeners while in FPV
  useEffect(() => {
    if (navMode !== "fpv") return;
    const el = gl.domElement;

    const onLockChange = () => {
      const locked = document.pointerLockElement === el;
      fpvRef.current.locked = locked;
      onPointerLockChange?.(locked);
    };

    const onMouseMove = (e: MouseEvent) => {
      const f = fpvRef.current;
      if (f.locked) {
        f.yaw -= e.movementX * 0.0022;
        f.pitch = THREE.MathUtils.clamp(f.pitch - e.movementY * 0.002, -1.12, 1.12);
      } else if (f.dragging) {
        const dx = e.clientX - f.lastClientX;
        const dy = e.clientY - f.lastClientY;
        if (Math.hypot(dx, dy) > 1.5) f.dragMoved = true;
        f.lastClientX = e.clientX;
        f.lastClientY = e.clientY;
        f.yaw += dx * 0.0038;
        f.pitch = THREE.MathUtils.clamp(f.pitch + dy * 0.0032, -1.12, 1.12);
      }
    };

    const onPointerDown = (e: PointerEvent) => {
      if (e.button !== 0) return;
      const f = fpvRef.current;
      f.dragging = true;
      f.dragMoved = false;
      f.lastClientX = e.clientX;
      f.lastClientY = e.clientY;
    };

    const onPointerUp = (e: PointerEvent) => {
      if (e.button !== 0) return;
      const f = fpvRef.current;
      const wasClick = f.dragging && !f.dragMoved;
      f.dragging = false;
      // Clicking the 3D canvas cleanly enters pointer lock for classic mouse-look
      if (wasClick && !f.locked && document.pointerLockElement !== el) {
        try {
          const maybePromise = el.requestPointerLock?.() as unknown as Promise<void> | undefined;
          if (maybePromise && typeof maybePromise.catch === "function") {
            maybePromise.catch(() => {
              // Drag-look fallback remains active seamlessly
            });
          }
        } catch {
          // ignore
        }
      }
    };

    document.addEventListener("pointerlockchange", onLockChange);
    window.addEventListener("mousemove", onMouseMove);
    el.addEventListener("pointerdown", onPointerDown);
    window.addEventListener("pointerup", onPointerUp);

    return () => {
      document.removeEventListener("pointerlockchange", onLockChange);
      window.removeEventListener("mousemove", onMouseMove);
      el.removeEventListener("pointerdown", onPointerDown);
      window.removeEventListener("pointerup", onPointerUp);
    };
  }, [navMode, gl, onPointerLockChange]);

  // Smoothly apply new camera goal transitions in Explore mode (never re-apply a stale goal after exiting FPV)
  useEffect(() => {
    if (navMode === "fpv" || cameraGoal.seq === lastCameraGoalSeqRef.current) return;
    const ctrl = controlsRef.current;
    if (!ctrl) return;
    lastCameraGoalSeqRef.current = cameraGoal.seq;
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
  }, [cameraGoal, navMode]);

  useEffect(() => {
    followedRef.current = null;
    if (navMode === "fpv") return;
    const ctrl = controlsRef.current;
    if (!ctrl || !followCoworkerId) return;
    const theta = ctrl.getSpherical(_spherical).theta;
    const turn =
      THREE.MathUtils.euclideanModulo(FOLLOW_AZIMUTH - theta + Math.PI, Math.PI * 2) - Math.PI;
    void ctrl.rotateTo(theta + turn, FOLLOW_POLAR, true);
    void ctrl.dollyTo(FOLLOW_DISTANCE, true);
  }, [followCoworkerId, navMode]);

  useFrame(() => {
    if (navMode === "fpv") return;
    const ctrl = controlsRef.current;
    if (!ctrl || !followCoworkerId) return;
    followedRef.current ??= scene.getObjectByName(`coworker:${followCoworkerId}`) ?? null;
    if (!followedRef.current) return;
    followedRef.current.getWorldPosition(_followPos);
    void ctrl.moveTo(_followPos.x, FOLLOW_TARGET_Y, _followPos.z, true);
  });

  useEffect(() => {
    const zoomBy = (distanceFactor: number, smooth: boolean) => {
      if (navMode === "fpv") return;
      const ctrl = controlsRef.current;
      if (ctrl) void ctrl.dollyTo(ctrl.getSpherical(_spherical).radius * distanceFactor, smooth);
    };
    zoomRef.current = (distanceFactor) => zoomBy(distanceFactor, true);

    const el = gl.domElement;
    const onWheel = (e: WheelEvent) => {
      if (!e.ctrlKey || navMode === "fpv") return;
      e.preventDefault();
      zoomBy(Math.exp(e.deltaY / 100), false);
    };
    el.addEventListener("wheel", onWheel, { passive: false });
    return () => {
      el.removeEventListener("wheel", onWheel);
      zoomRef.current = null;
    };
  }, [gl, zoomRef, navMode]);

  // Cap zoom-out at STUDIO_BOUNDS in Explore mode
  useFrame(() => {
    if (navMode === "fpv") return;
    const ctrl = controlsRef.current;
    if (!ctrl) return;
    if (isOverview) {
      ctrl.maxDistance = Math.hypot(...cameraGoal.position);
      return;
    }
    ctrl.getTarget(_camTarget);
    ctrl.getPosition(_camPos);
    const distance = _back.subVectors(_camPos, _camTarget).length();
    if (distance < 1e-4) return;
    _back.divideScalar(distance);
    let room = MAX_DISTANCE;
    if (_back.x > 0) room = Math.min(room, (STUDIO_BOUNDS.maxX - _camTarget.x) / _back.x);
    if (_back.x < 0) room = Math.min(room, (STUDIO_BOUNDS.minX - _camTarget.x) / _back.x);
    if (_back.z > 0) room = Math.min(room, (STUDIO_BOUNDS.maxZ - _camTarget.z) / _back.z);
    if (_back.z < 0) room = Math.min(room, (STUDIO_BOUNDS.minZ - _camTarget.z) / _back.z);
    if (followCoworkerId && distance > room) void ctrl.dollyTo(room, true);
    ctrl.maxDistance = Math.max(room, distance);
  });

  // Keyboard listener for WASD / Arrows / Shift / Q-E turn
  useEffect(() => {
    const isTypingTarget = (el: EventTarget | null) => {
      if (!(el instanceof HTMLElement)) return false;
      const tag = el.tagName;
      return tag === "INPUT" || tag === "TEXTAREA" || el.isContentEditable;
    };

    const onKeyDown = (e: KeyboardEvent) => {
      if (isTypingTarget(e.target)) return;
      const k = e.key.toLowerCase();
      if (
        ["w", "a", "s", "d", "q", "arrowup", "arrowdown", "arrowleft", "arrowright", "shift"].includes(k)
      ) {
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

  // Main per-frame locomotion + smooth FOV morph + shared PlayerPoseRef update
  useFrame((_, delta) => {
    const dt = Math.min(delta, 0.05);
    const persp = camera as THREE.PerspectiveCamera;
    const targetFov = navMode === "fpv" ? FPV_FOV : EXPLORE_FOV;
    if (Math.abs(persp.fov - targetFov) > 0.04) {
      persp.fov = THREE.MathUtils.lerp(persp.fov, targetFov, Math.min(1, dt * 8));
      persp.updateProjectionMatrix();
    }

    const keys = keysRef.current;

    if (navMode === "fpv") {
      const f = fpvRef.current;
      // Optional keyboard turn with Q / ArrowLeft / ArrowRight when not strafing
      const fwdInput =
        (keys.has("w") || keys.has("arrowup") ? 1 : 0) -
        (keys.has("s") || keys.has("arrowdown") ? 1 : 0);
      const strafeInput =
        (keys.has("d") ? 1 : 0) - (keys.has("a") ? 1 : 0);
      const turnInput =
        (keys.has("arrowleft") || keys.has("q") ? 1 : 0) -
        (keys.has("arrowright") ? 1 : 0);
      if (turnInput !== 0) {
        f.yaw += turnInput * dt * 1.9;
      }

      const maxSpeed = keys.has("shift") ? 4.8 : 2.9;
      const fx = -Math.sin(f.yaw);
      const fz = -Math.cos(f.yaw);
      const rx = Math.cos(f.yaw);
      const rz = -Math.sin(f.yaw);

      let wishX = fx * fwdInput + rx * strafeInput;
      let wishZ = fz * fwdInput + rz * strafeInput;
      const wishLen = Math.hypot(wishX, wishZ);
      if (wishLen > 1e-4) {
        wishX = (wishX / wishLen) * maxSpeed;
        wishZ = (wishZ / wishLen) * maxSpeed;
      }

      const accel = wishLen > 1e-4 ? 11 : 13;
      f.velX = THREE.MathUtils.lerp(f.velX, wishX, Math.min(1, dt * accel));
      f.velZ = THREE.MathUtils.lerp(f.velZ, wishZ, Math.min(1, dt * accel));

      const speed = Math.hypot(f.velX, f.velZ);
      if (speed > 0.01) {
        const [nx, nz] = slideWalkPoint(
          f.x,
          f.z,
          f.x + f.velX * dt,
          f.z + f.velZ * dt,
          activePods,
          FPV_WALK_RADIUS
        );
        // Zero velocity on blocked axis for crisp wall sliding
        if (Math.abs(nx - (f.x + f.velX * dt)) > 0.002) f.velX *= 0.2;
        if (Math.abs(nz - (f.z + f.velZ * dt)) > 0.002) f.velZ *= 0.2;
        f.x = nx;
        f.z = nz;

        // Subtle natural head-bob + surface-matched footstep audio
        const strideRate = keys.has("shift") ? 11.4 : 8.6;
        f.bobPhase += dt * strideRate * Math.min(1, speed / 2.2);
        const halfIdx = Math.floor((f.bobPhase + Math.PI * 0.5) / Math.PI);
        if (halfIdx !== f.lastStepHalf) {
          f.lastStepHalf = halfIdx;
          studioAudio.playFootstep(getFloorSurface(f.x, f.z));
        }
      } else {
        f.velX = 0;
        f.velZ = 0;
      }

      const bobAmp = Math.min(1, speed / 2.6) * 0.022;
      const bobY = Math.sin(f.bobPhase) * bobAmp;
      const bobRoll = Math.cos(f.bobPhase * 0.5) * bobAmp * 0.28;

      camera.position.set(f.x, FPV_EYE_HEIGHT + bobY, f.z);
      _fpvEuler.set(f.pitch, f.yaw, bobRoll, "YXZ");
      camera.quaternion.setFromEuler(_fpvEuler);

      const zone = getZoneAtPoint(f.x, f.z);
      playerPoseRef.current.x = f.x;
      playerPoseRef.current.z = f.z;
      playerPoseRef.current.yaw = f.yaw;
      playerPoseRef.current.speed = speed;
      playerPoseRef.current.zone = zone;
      if (zone !== lastReportedZoneRef.current) {
        lastReportedZoneRef.current = zone;
        onZoneWalkChange?.(zone);
      }
      return;
    }

    // Explore mode WASD horizontal walk
    const ctrl = controlsRef.current;
    if (ctrl && keys.size > 0) {
      const fwd =
        (keys.has("w") || keys.has("arrowup") ? 1 : 0) -
        (keys.has("s") || keys.has("arrowdown") ? 1 : 0);
      const strafe =
        (keys.has("d") || keys.has("arrowright") ? 1 : 0) -
        (keys.has("a") || keys.has("arrowleft") ? 1 : 0);
      if (fwd !== 0 || strafe !== 0) {
        ctrl.getPosition(_camPos);
        ctrl.getTarget(_camTarget);
        _forward.subVectors(_camTarget, _camPos);
        _forward.y = 0;
        if (_forward.lengthSq() < 1e-5) _forward.set(0, 0, -1);
        else _forward.normalize();

        _right.crossVectors(_forward, _up).normalize();
        _move.set(0, 0, 0).addScaledVector(_forward, fwd).addScaledVector(_right, strafe);
        if (_move.lengthSq() > 1e-5) {
          _move.normalize();
          const step = dt * (keys.has("shift") ? 5.2 : 3.6);
          const [nextX, nextZ] = slideWalkPoint(
            _camPos.x,
            _camPos.z,
            _camPos.x + _move.x * step,
            _camPos.z + _move.z * step,
            activePods,
            0.24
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
        }
      }
    }

    // Keep playerPoseRef fresh in Explore mode too (feeds minimap & spatial audio)
    camera.getWorldDirection(_lookDir);
    const px = THREE.MathUtils.clamp(camera.position.x, STUDIO_BOUNDS.minX, STUDIO_BOUNDS.maxX);
    const pz = THREE.MathUtils.clamp(camera.position.z, STUDIO_BOUNDS.minZ, STUDIO_BOUNDS.maxZ);
    const zone = getZoneAtPoint(px, pz);
    playerPoseRef.current.x = px;
    playerPoseRef.current.z = pz;
    playerPoseRef.current.yaw = Math.atan2(-_lookDir.x, -_lookDir.z);
    playerPoseRef.current.speed = 0;
    playerPoseRef.current.zone = zone;
  });

  const handleFloorPointerDown = (e: ThreeEvent<PointerEvent>) => {
    if (navMode === "fpv") return;
    pointerDownXY.current = { x: e.clientX, y: e.clientY };
  };

  const handleFloorMove = (e: ThreeEvent<PointerEvent>) => {
    if (navMode === "fpv") {
      if (hoverPos !== null) setHoverPos(null);
      return;
    }
    const [cx, cz] = clampWalkPoint(e.point.x, e.point.z, activePods);
    setHoverPos([cx, cz]);
  };

  const handleFloorClick = (e: ThreeEvent<MouseEvent>) => {
    if (navMode === "fpv") return;
    const down = pointerDownXY.current;
    if (down) {
      const dist = Math.hypot(e.clientX - down.x, e.clientY - down.y);
      if (dist > 6) return;
    }
    const ctrl = controlsRef.current;
    if (!ctrl) return;

    const [destX, destZ] = clampWalkPoint(e.point.x, e.point.z, activePods);
    ctrl.getPosition(_camPos);
    ctrl.getTarget(_camTarget);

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
        enabled={navMode === "explore"}
        makeDefault
        smoothTime={0.42}
        draggingSmoothTime={0.14}
        truckSpeed={0.85}
        polarRotateSpeed={0.58}
        azimuthRotateSpeed={0.62}
        minDistance={0.55}
        minPolarAngle={0.28}
        maxPolarAngle={Math.PI * 0.54}
        minZoom={1}
        maxZoom={1}
      />

      {navMode === "explore" && (
        <>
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
      )}
    </>
  );
};
