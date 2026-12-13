import React, { useEffect, useMemo, useRef, useState } from "react";
import { createPortal, useFrame } from "@react-three/fiber";
import * as THREE from "three";
import * as SkeletonUtils from "three/examples/jsm/utils/SkeletonUtils.js";
import {
  findStudioPath,
  getChairExitXZ,
  getSeatFacingYaw,
  getSeatWorldXZ,
} from "../data/pathfinding";
import { COFFEE_STAND_XZ, ESPRESSO_CUP_POS, hashId } from "../data/seats";
import type {
  AgentVisitAssignment,
  ExpressionMood,
  SeatSlot,
  StageCoworker,
} from "../types";
import { loadCachedAvatarGLTF, useStudioAssets } from "./AssetKit";
import {
  buildHandheldPhoneGroup,
  getDeskPhoneLocal,
  type PhoneCallVisualPhase,
} from "./DeskPhone";
import { ExpressionBadge } from "./ExpressionBadge";
import {
  coworkerAnimPhase,
  isCoworkerActivelyTyping,
  sampleTypingFrame,
  TYPING_RATE_LEFT,
  TYPING_RATE_RIGHT,
  TYPING_RIGHT_OFFSET,
} from "./typingSync";
import { StudioCoffeeMug } from "./WorkstationKit";

type FingerName = "Thumb" | "Index" | "Middle" | "Ring" | "Pinky";
const FINGER_NAMES: FingerName[] = ["Thumb", "Index", "Middle", "Ring", "Pinky"];

interface FingerJointHandle {
  bone: THREE.Bone;
  /** Local rotation axis that curls this phalanx downward toward the palm / keyboard. */
  flexAxis: THREE.Vector3;
  /** Which segment: 0 = proximal (knuckle), 1 = middle, 2 = distal. */
  segment: 0 | 1 | 2;
}

interface FingerRig {
  left: Record<FingerName, FingerJointHandle[]>;
  right: Record<FingerName, FingerJointHandle[]>;
  hasFingers: boolean;
}

type PhoneAnimSubPhase =
  | "idle"
  | "ringing"
  | "reaching"
  | "lifting"
  | "on_call"
  | "lowering"
  | "returning";

interface HandheldPhoneRig {
  group: THREE.Group;
  screenMat: THREE.MeshStandardMaterial;
  screenRingMat: THREE.MeshBasicMaterial;
  wave1: THREE.Mesh;
  wave2: THREE.Mesh;
  dispose: () => void;
}

interface RigHandle {
  wrapper: THREE.Group;
  inner: THREE.Group;
  bones: Record<string, THREE.Bone>;
  boneEntries: Array<[string, THREE.Bone]>;
  seatedQuats: Record<string, THREE.Quaternion>;
  standingQuats: Record<string, THREE.Quaternion>;
  phoneReachQuats: Record<string, THREE.Quaternion>;
  phoneEarQuats: Record<string, THREE.Quaternion>;
  standingPhoneEarQuats: Record<string, THREE.Quaternion>;
  /** Seated right arm raised to wave: RightArm, RightForeArm and RightHand with their local quaternions. */
  raisedHand: Array<[THREE.Bone, THREE.Quaternion]>;
  /** Seated stretch, both arms straight up: the arm, forearm and hand bones of each side. */
  stretchArms: Array<[THREE.Bone, THREE.Quaternion]>;
  /** Seated left palm on the forehead (a turn failed): LeftArm, LeftForeArm and LeftHand. */
  facepalmArm: Array<[THREE.Bone, THREE.Quaternion]>;
  /** Seated right hand forward at shoulder height, turned like a handshake: RightArm,
   * RightForeArm and RightHand. Curled fingers then leave the straight thumb pointing up. */
  thumbsUpArm: Array<[THREE.Bone, THREE.Quaternion]>;
  /** Standing right arm carrying a mug back from the café, the same three bones. */
  carryMug: Array<[THREE.Bone, THREE.Quaternion]>;
  /** Empty group on RightHand where the carried mug is drawn during a coffee run; hidden unless the
   * arm carries it. */
  mugAnchor: THREE.Group | null;
  handheldPhone: HandheldPhoneRig | null;
  seatDropY: number;
  seatForwardZ: number;
  fingers: FingerRig;
  mixer: THREE.AnimationMixer | null;
  hasTypingClip: boolean;
  clonedMaterials: THREE.Material[];
}

interface PoseChannels {
  spinePitch: number;
  spineYaw: number;
  spineRoll: number;
  lArmPitch: number;
  lArmYaw: number;
  lArmRoll: number;
  rArmPitch: number;
  rArmYaw: number;
  rArmRoll: number;
  lForePitch: number;
  lForeYaw: number;
  rForePitch: number;
  rForeYaw: number;
  lHandPitch: number;
  lHandYaw: number;
  rHandPitch: number;
  rHandYaw: number;
  /** 0..1: how far the right arm is raised toward `RigHandle.raisedHand` (smoothstep-eased when applied). */
  rRaise: number;
  /** 0..1: how far the right arm has moved into `RigHandle.carryMug` (smoothstep-eased when applied). */
  rCarry: number;
  /** 0..1: how far both arms have moved into `RigHandle.stretchArms`. */
  stretch: number;
  /** 0..1: how far the left arm has moved into `RigHandle.facepalmArm`. */
  facepalm: number;
  /** 0..1: how far the right arm has moved into `RigHandle.thumbsUpArm`. */
  thumbsUp: number;
  headYaw: number;
  headPitch: number;
  headRoll: number;
}

type LocomotionPhase =
  | "seated"
  | "standing_up"
  | "walking_to"
  | "conversing"
  | "brewing"
  | "walking_back"
  | "sitting_down";

function createZeroPose(): PoseChannels {
  return {
    spinePitch: 0,
    spineYaw: 0,
    spineRoll: 0,
    lArmPitch: 0,
    lArmYaw: 0,
    lArmRoll: 0,
    rArmPitch: 0,
    rArmYaw: 0,
    rArmRoll: 0,
    lForePitch: 0,
    lForeYaw: 0,
    rForePitch: 0,
    rForeYaw: 0,
    lHandPitch: 0,
    lHandYaw: 0,
    rHandPitch: 0,
    rHandYaw: 0,
    rRaise: 0,
    rCarry: 0,
    stretch: 0,
    facepalm: 0,
    thumbsUp: 0,
    headYaw: 0,
    headPitch: 0,
    headRoll: 0,
  };
}

// Reusable scratch objects (zero allocations inside useFrame!)
const _vA = new THREE.Vector3();
const _vB = new THREE.Vector3();
const _curDir = new THREE.Vector3();
const _targetWorldDir = new THREE.Vector3();
const _qWorld = new THREE.Quaternion();
const _parentQ = new THREE.Quaternion();
const _parentQInv = new THREE.Quaternion();
const _qLocalDelta = new THREE.Quaternion();
const _wrapperQ = new THREE.Quaternion();
const _wrapperQInv = new THREE.Quaternion();
const _parentInWrapper = new THREE.Quaternion();
const _parentInWrapperInv = new THREE.Quaternion();
const _headWorld = new THREE.Vector3();
const _rootWorld = new THREE.Vector3();
const _toCam = new THREE.Vector3();
const _charQuatInv = new THREE.Quaternion();
const _euler = new THREE.Euler();
const _qCharDelta = new THREE.Quaternion();
const _qBase = new THREE.Quaternion();
const _qFingerDelta = new THREE.Quaternion();
const _tintColor = new THREE.Color();
const _axisTmp = new THREE.Vector3();

/** Subtle natural color-grade tints so 25–32 coworkers feel like unique individuals. */
const PERSONALITY_TINTS = [
  "#ffffff",
  "#fdf7f0",
  "#f3f6fb",
  "#f8f5ed",
  "#f0f6f2",
  "#fbf2ec",
  "#f5f2f9",
  "#f7f9f1",
];

/** Canonical 16-archetype affinity chains when resolving manifest avatars. */
const ARCHETYPE_FALLBACKS: Record<string, string[]> = {
  engineer: ["engineer", "systems", "mobile", "architect", "ops"],
  designer: ["designer", "uxresearcher", "devrel", "pm"],
  ops: ["ops", "security", "systems", "engineer"],
  strategist: ["strategist", "finops", "founder", "pm"],
  architect: ["architect", "systems", "engineer", "researcher"],
  researcher: ["researcher", "datascientist", "uxresearcher", "architect"],
  pm: ["pm", "success", "strategist", "designer"],
  founder: ["founder", "strategist", "finops", "pm"],
  security: ["security", "ops", "systems", "engineer"],
  datascientist: ["datascientist", "researcher", "systems", "engineer"],
  devrel: ["devrel", "designer", "success", "pm"],
  systems: ["systems", "architect", "engineer", "ops"],
  uxresearcher: ["uxresearcher", "designer", "researcher", "pm"],
  finops: ["finops", "strategist", "founder", "pm"],
  mobile: ["mobile", "engineer", "designer", "devrel"],
  success: ["success", "pm", "devrel", "strategist"],
};

/** Find a bone tolerating optional `mixamorig:` / `mixamorig` prefixes. */
function findBone(bones: Record<string, THREE.Bone>, shortName: string): THREE.Bone | undefined {
  return (
    bones[`mixamorig:${shortName}`] ||
    bones[`mixamorig${shortName}`] ||
    bones[shortName] ||
    Object.values(bones).find((b) => b.name.toLowerCase().endsWith(shortName.toLowerCase()))
  );
}

/** Shortest signed angle difference (radians in [-PI, PI]). */
function angleDiff(from: number, to: number): number {
  let d = (to - from) % (Math.PI * 2);
  if (d > Math.PI) d -= Math.PI * 2;
  if (d < -Math.PI) d += Math.PI * 2;
  return d;
}

/**
 * Shortest-arc world-space bone direction solver.
 * Rotates `bone` so (bone -> childBone) aligns with `desiredCharDir` in wrapper-local
 * space (+Z forward, +Y up, +X left). Safe on arbitrary Mixamo/Tripo rest poses.
 */
function swingBoneToDir(
  wrapper: THREE.Object3D,
  bone: THREE.Bone | undefined,
  childBone: THREE.Bone | undefined,
  desiredCharDir: [number, number, number]
) {
  if (!bone || !childBone || !bone.parent) return;
  wrapper.updateMatrixWorld(true);
  bone.getWorldPosition(_vA);
  childBone.getWorldPosition(_vB);
  _curDir.subVectors(_vB, _vA);
  if (_curDir.lengthSq() < 1e-6) return;
  _curDir.normalize();

  _targetWorldDir.set(desiredCharDir[0], desiredCharDir[1], desiredCharDir[2]).normalize();
  const wrapperWorldQ = wrapper.getWorldQuaternion(_parentQ);
  _targetWorldDir.applyQuaternion(wrapperWorldQ).normalize();

  _qWorld.setFromUnitVectors(_curDir, _targetWorldDir);

  bone.parent.getWorldQuaternion(_parentQ);
  _parentQInv.copy(_parentQ).invert();
  _qLocalDelta.copy(_parentQInv).multiply(_qWorld).multiply(_parentQ);

  bone.quaternion.premultiply(_qLocalDelta);
  bone.updateWorldMatrix(true, false);
}

/**
 * Analytical 2-bone Shoulder -> Elbow -> Wrist IK solver in wrapper-local space.
 * Places the coworker's wrist directly over the keyboard home-row target while keeping
 * elbows softly tucked down/outward and preventing over-extension.
 */
function solveTwoBoneArmIK(
  wrapper: THREE.Object3D,
  arm: THREE.Bone | undefined,
  foreArm: THREE.Bone | undefined,
  hand: THREE.Bone | undefined,
  targetWrapperPos: [number, number, number],
  poleDirWrapper: [number, number, number]
) {
  if (!arm || !foreArm || !hand) return;
  wrapper.updateMatrixWorld(true);

  const wPos = new THREE.Vector3();
  const sWorld = arm.getWorldPosition(new THREE.Vector3());
  const eWorld = foreArm.getWorldPosition(new THREE.Vector3());
  const hWorld = hand.getWorldPosition(new THREE.Vector3());

  const invWrapperMat = wrapper.matrixWorld.clone().invert();
  const S = sWorld.clone().applyMatrix4(invWrapperMat);
  const E0 = eWorld.clone().applyMatrix4(invWrapperMat);
  const H0 = hWorld.clone().applyMatrix4(invWrapperMat);

  const L1 = S.distanceTo(E0);
  const L2 = E0.distanceTo(H0);
  if (L1 < 0.05 || L2 < 0.05) return;

  wPos.set(targetWrapperPos[0], targetWrapperPos[1], targetWrapperPos[2]);
  const toTarget = wPos.clone().sub(S);
  let dist = toTarget.length();
  const minD = Math.abs(L1 - L2) + 0.03;
  const maxD = (L1 + L2) * 0.945; // keep a natural ~18° minimum elbow bend
  if (dist < 1e-4) return;
  const clampedDist = THREE.MathUtils.clamp(dist, minD, maxD);
  const dir = toTarget.clone().normalize();

  // Law of cosines: distance along S->T to elbow projection, plus perpendicular elbow offset
  const a = (L1 * L1 - L2 * L2 + clampedDist * clampedDist) / (2 * clampedDist);
  const h = Math.sqrt(Math.max(0, L1 * L1 - a * a));

  const pole = new THREE.Vector3(...poleDirWrapper).normalize();
  const bendDir = pole.clone().addScaledVector(dir, -pole.dot(dir));
  if (bendDir.lengthSq() < 1e-5) bendDir.set(0, -1, 0);
  else bendDir.normalize();

  const elbowPos = S.clone().addScaledVector(dir, a).addScaledVector(bendDir, h);
  const targetPos = S.clone().addScaledVector(dir, clampedDist);

  const upperDir = elbowPos.clone().sub(S).normalize();
  const lowerDir = targetPos.clone().sub(elbowPos).normalize();

  swingBoneToDir(wrapper, arm, foreArm, [upperDir.x, upperDir.y, upperDir.z]);
  swingBoneToDir(wrapper, foreArm, hand, [lowerDir.x, lowerDir.y, lowerDir.z]);
}

/**
 * Point a rigged hand's fingers (hand -> Middle1) along `desiredForward`, then twist it about
 * that axis so its knuckle line (Pinky1 -> Index1) points along the part of `desiredAcrossDir`
 * perpendicular to the fingers. That sets where the palm faces: fingers x knuckles for the
 * left hand, knuckles x fingers for the right. Directions are wrapper-local (+X left, +Y up,
 * +Z forward).
 */
function alignHand(
  wrapper: THREE.Object3D,
  bones: Record<string, THREE.Bone>,
  side: "Left" | "Right",
  desiredForward: [number, number, number],
  desiredAcrossDir: [number, number, number]
) {
  const hand = findBone(bones, `${side}Hand`);
  const middle1 = findBone(bones, `${side}HandMiddle1`);
  const index1 = findBone(bones, `${side}HandIndex1`);
  const pinky1 = findBone(bones, `${side}HandPinky1`);
  if (!hand || !middle1 || !hand.parent) return;

  swingBoneToDir(wrapper, hand, middle1, desiredForward);

  if (!index1 || !pinky1) return;
  wrapper.updateMatrixWorld(true);
  const invWrapperQ = wrapper.getWorldQuaternion(new THREE.Quaternion()).invert();

  const pHand = hand.getWorldPosition(new THREE.Vector3());
  const pMid = middle1.getWorldPosition(new THREE.Vector3());
  const pIdx = index1.getWorldPosition(new THREE.Vector3());
  const pPnk = pinky1.getWorldPosition(new THREE.Vector3());

  const fwd = pMid.clone().sub(pHand).applyQuaternion(invWrapperQ).normalize();
  const across = pIdx.clone().sub(pPnk).applyQuaternion(invWrapperQ);
  across.addScaledVector(fwd, -across.dot(fwd));
  if (across.lengthSq() < 1e-6) return;
  across.normalize();

  const desiredAcross = new THREE.Vector3(...desiredAcrossDir);
  desiredAcross.addScaledVector(fwd, -desiredAcross.dot(fwd));
  if (desiredAcross.lengthSq() < 1e-6) return;
  desiredAcross.normalize();

  const cosA = THREE.MathUtils.clamp(across.dot(desiredAcross), -1, 1);
  const cross = across.clone().cross(desiredAcross);
  const sinA = cross.dot(fwd);
  const twistAngle = Math.atan2(sinA, cosA);

  if (Math.abs(twistAngle) > 0.01) {
    const fwdWorld = fwd
      .clone()
      .applyQuaternion(wrapper.getWorldQuaternion(new THREE.Quaternion()))
      .normalize();
    const twistWorldQ = new THREE.Quaternion().setFromAxisAngle(fwdWorld, twistAngle);
    hand.parent.getWorldQuaternion(_parentQ);
    _parentQInv.copy(_parentQ).invert();
    _qLocalDelta.copy(_parentQInv).multiply(twistWorldQ).multiply(_parentQ);
    hand.quaternion.premultiply(_qLocalDelta);
    hand.updateWorldMatrix(true, false);
  }
}

// LeftHand holding the phone to the ear: fingers up and back along the head, palm facing the left ear (-X).
const PHONE_EAR_FINGERS: [number, number, number] = [-0.18, 0.88, -0.44];
const PHONE_EAR_ACROSS: [number, number, number] = [0, -0.22, -0.975];

/**
 * Attach a real-scale titanium smartphone directly to the LeftHand bone right after
 * `phoneEarQuats` is solved, computing its exact bone-local transform geometrically from
 * wrist/knuckle landmarks so it rides cleanly inside the curled fingers on every avatar rig.
 */
function attachHandheldPhoneToLeftHand(
  wrapper: THREE.Object3D,
  bones: Record<string, THREE.Bone>
): HandheldPhoneRig | null {
  const hand = findBone(bones, "LeftHand");
  if (!hand) return null;

  const built = buildHandheldPhoneGroup();
  const waveGeo = new THREE.RingGeometry(0.021, 0.0245, 28);
  const waveMat1 = new THREE.MeshBasicMaterial({
    color: "#6ef0aa",
    transparent: true,
    opacity: 0.42,
    depthWrite: false,
    side: THREE.DoubleSide,
    toneMapped: false,
  });
  const waveMat2 = new THREE.MeshBasicMaterial({
    color: "#a8f5cc",
    transparent: true,
    opacity: 0.34,
    depthWrite: false,
    side: THREE.DoubleSide,
    toneMapped: false,
  });
  const wave1 = new THREE.Mesh(waveGeo, waveMat1);
  wave1.position.set(0, 0.044, -0.026);
  wave1.visible = false;
  const wave2 = new THREE.Mesh(waveGeo, waveMat2);
  wave2.position.set(0, 0.044, -0.026);
  wave2.visible = false;
  built.group.add(wave1, wave2);
  built.group.visible = false;

  wrapper.updateMatrixWorld(true);
  const middle1 = findBone(bones, "LeftHandMiddle1");
  const index1 = findBone(bones, "LeftHandIndex1");
  const pinky1 = findBone(bones, "LeftHandPinky1");

  const pHand = hand.getWorldPosition(new THREE.Vector3());
  const pMid = middle1
    ? middle1.getWorldPosition(new THREE.Vector3())
    : pHand.clone().add(new THREE.Vector3(-0.015, 0.07, -0.03));

  const handFwd = pMid.clone().sub(pHand);
  if (handFwd.lengthSq() < 1e-6) handFwd.set(-0.18, 0.88, -0.44);
  handFwd.normalize();

  let palmNormal = new THREE.Vector3(-0.92, 0.08, -0.38).normalize();
  if (index1 && pinky1) {
    const pIdx = index1.getWorldPosition(new THREE.Vector3());
    const pPnk = pinky1.getWorldPosition(new THREE.Vector3());
    const across = pIdx.sub(pPnk);
    across.addScaledVector(handFwd, -across.dot(handFwd));
    if (across.lengthSq() > 1e-6) {
      across.normalize();
      palmNormal = handFwd.clone().cross(across).normalize();
    }
  }

  // Build orthonormal phone basis in world space:
  // +Y along fingers toward earpiece, +Z (OLED screen) facing inward toward ear along palmNormal
  const phoneY = handFwd.clone().normalize();
  const phoneZ = palmNormal.clone().addScaledVector(phoneY, -palmNormal.dot(phoneY)).normalize();
  const phoneX = new THREE.Vector3().crossVectors(phoneY, phoneZ).normalize();
  const rotMat = new THREE.Matrix4().makeBasis(phoneX, phoneY, phoneZ);

  // Nestle phone comfortably right against the palm/knuckles so curled fingers wrap around chassis
  const phoneCenterWorld = pHand
    .clone()
    .lerp(pMid, 0.72)
    .addScaledVector(phoneZ, 0.021)
    .addScaledVector(phoneY, 0.012);

  const phoneWorldMat = new THREE.Matrix4().compose(
    phoneCenterWorld,
    new THREE.Quaternion().setFromRotationMatrix(rotMat),
    new THREE.Vector3(1, 1, 1)
  );

  // Convert into LeftHand-bone-local space (compensates automatically for any avatar height scale!)
  const handWorldInv = hand.matrixWorld.clone().invert();
  const localMat = handWorldInv.multiply(phoneWorldMat);
  localMat.decompose(built.group.position, built.group.quaternion, built.group.scale);

  hand.add(built.group);

  return {
    group: built.group,
    screenMat: built.screenMat,
    screenRingMat: built.screenRingMat,
    wave1,
    wave2,
    dispose: () => {
      built.group.removeFromParent();
      waveGeo.dispose();
      waveMat1.dispose();
      waveMat2.dispose();
      built.dispose();
    },
  };
}

/**
 * Call while the arm is in its solved mug-carrying pose. Adds an empty group to the RightHand bone,
 * placed so a mug drawn into it (with a portal) stands upright against the palm.
 */
function attachMugAnchorToRightHand(
  wrapper: THREE.Object3D,
  bones: Record<string, THREE.Bone>
): THREE.Group | null {
  const hand = findBone(bones, "RightHand");
  const middle1 = findBone(bones, "RightHandMiddle1");
  const index1 = findBone(bones, "RightHandIndex1");
  const pinky1 = findBone(bones, "RightHandPinky1");
  if (!hand || !middle1 || !index1 || !pinky1) return null;

  wrapper.updateMatrixWorld(true);
  const pHand = hand.getWorldPosition(new THREE.Vector3());
  const pMid = middle1.getWorldPosition(new THREE.Vector3());
  const fingers = pMid.clone().sub(pHand).normalize();
  const knuckles = index1
    .getWorldPosition(new THREE.Vector3())
    .sub(pinky1.getWorldPosition(new THREE.Vector3()));
  // A right palm faces knuckles × fingers (see alignHand)
  const palm = knuckles.cross(fingers).normalize();
  const up = new THREE.Vector3(0, 1, 0).applyQuaternion(
    wrapper.getWorldQuaternion(new THREE.Quaternion())
  );
  // The fallback mug's handle is on its local +X: turn that toward the hand, kept level
  const handleDir = palm.clone().negate().addScaledVector(up, palm.dot(up)).normalize();
  const basis = new THREE.Matrix4().makeBasis(
    handleDir,
    up,
    new THREE.Vector3().crossVectors(handleDir, up)
  );
  // StudioCoffeeMug's origin is its base: its middle (about 5 cm up) goes at the palm, 5.5 cm out
  const base = pHand.clone().lerp(pMid, 0.55).addScaledVector(palm, 0.055).addScaledVector(up, -0.05);
  const mugWorld = new THREE.Matrix4().compose(
    base,
    new THREE.Quaternion().setFromRotationMatrix(basis),
    new THREE.Vector3(1, 1, 1)
  );

  const anchor = new THREE.Group();
  anchor.visible = false;
  hand.matrixWorld.clone().invert().multiply(mugWorld).decompose(anchor.position, anchor.quaternion, anchor.scale);
  hand.add(anchor);
  return anchor;
}

/**
 * Compute desk phone resting target in wrapper-local space (+X left, +Y up, +Z forward toward desk)
 * so the left hand glides straight onto the MagSafe charging puck during pickup/putdown.
 */
function getDeskPhoneWrapperTarget(seat: SeatSlot): [number, number, number] {
  const { pos } = getDeskPhoneLocal(seat);
  const wx = -(pos[0] - seat.seatLocal[0]);
  const wy = pos[1] + 0.055;
  const wz = -(pos[2] - seat.seatLocal[2]) - 0.03;
  return [wx, wy, wz];
}

/**
 * Inspects all 10 articulated Mixamo/Tripo finger chains (if present) AFTER hands are
 * pronated palms-down over the keyboard, computing each bone's exact local downward
 * flexion axis so positive curl angles ALWAYS bend fingers cleanly toward the keys!
 */
function buildFingerRig(wrapper: THREE.Object3D, bones: Record<string, THREE.Bone>): FingerRig {
  const emptySide = (): Record<FingerName, FingerJointHandle[]> => ({
    Thumb: [],
    Index: [],
    Middle: [],
    Ring: [],
    Pinky: [],
  });
  const left = emptySide();
  const right = emptySide();
  let totalJoints = 0;

  wrapper.updateMatrixWorld(true);
  const wrapperWorldQ = wrapper.getWorldQuaternion(new THREE.Quaternion());
  const worldDown = new THREE.Vector3(0, -1, 0).applyQuaternion(wrapperWorldQ).normalize();

  const collectSide = (side: "Left" | "Right", bucket: Record<FingerName, FingerJointHandle[]>) => {
    for (const finger of FINGER_NAMES) {
      for (let seg = 1; seg <= 3; seg++) {
        const bone = findBone(bones, `${side}Hand${finger}${seg}`);
        const child = findBone(bones, `${side}Hand${finger}${seg + 1}`);
        if (!bone) continue;
        // Compute world finger direction (bone -> child, or fallback to parent -> bone)
        const p0 = bone.getWorldPosition(new THREE.Vector3());
        const p1 = child
          ? child.getWorldPosition(new THREE.Vector3())
          : p0.clone().add(new THREE.Vector3(0, 0, 0.03).applyQuaternion(wrapperWorldQ));
        const fDir = p1.sub(p0);
        if (fDir.lengthSq() < 1e-8) continue;
        fDir.normalize();

        // Flexion axis in world space: rotating fDir around (fDir × worldDown) swings fDir DOWN toward keys!
        const worldFlexAxis = new THREE.Vector3().crossVectors(fDir, worldDown);
        if (worldFlexAxis.lengthSq() < 1e-6) {
          worldFlexAxis.set(side === "Left" ? 1 : -1, 0, 0).applyQuaternion(wrapperWorldQ);
        } else {
          worldFlexAxis.normalize();
        }
        // Convert flexion axis into bone's local space (using bone's current seated world quaternion)
        const boneWorldQInv = bone.getWorldQuaternion(new THREE.Quaternion()).invert();
        const localFlexAxis = worldFlexAxis.applyQuaternion(boneWorldQInv).normalize();

        bucket[finger].push({
          bone,
          flexAxis: localFlexAxis,
          segment: (seg - 1) as 0 | 1 | 2,
        });
        totalJoints++;
      }
    }
  };

  collectSide("Left", left);
  collectSide("Right", right);

  return { left, right, hasFingers: totalJoints >= 10 };
}

/** Keyboard wrist targets in wrapper-local space (+X left, +Y up, +Z forward toward desk). */
function getKeyboardWristTargets(seat: SeatSlot): {
  left: [number, number, number];
  right: [number, number, number];
  seatDropY: number;
  seatForwardZ: number;
} {
  if (seat.kind === "dual-desk") {
    return {
      left: [0.135, 0.842, 0.35],
      right: [-0.045, 0.842, 0.35],
      seatDropY: -0.25,
      seatForwardZ: 0.04,
    };
  }
  if (seat.kind === "ops-console") {
    return {
      left: [0.135, 0.836, 0.365],
      right: [-0.045, 0.836, 0.365],
      seatDropY: -0.25,
      seatForwardZ: 0.04,
    };
  }
  if (seat.kind === "cafe-booth") {
    return {
      left: [0.11, 0.852, 0.378],
      right: [-0.05, 0.852, 0.378],
      seatDropY: -0.24,
      seatForwardZ: 0.065,
    };
  }
  if (seat.kind === "cafe-bistro") {
    return {
      left: [0.11, 0.844, 0.375],
      right: [-0.05, 0.844, 0.375],
      seatDropY: -0.3,
      seatForwardZ: 0.055,
    };
  }
  // conservatory-laptop
  return {
    left: [0.11, 0.86, 0.382],
    right: [-0.05, 0.86, 0.382],
    seatDropY: -0.3,
    seatForwardZ: 0.055,
  };
}

/**
 * Resolve which avatar .glb from manifest.json to assign to this coworker.
 * Supports all 16 archetypes gracefully, hashing deterministically across available avatars.
 */
function resolveAvatarRelPath(
  coworker: StageCoworker,
  avatars: Record<string, string>,
  avatarList: string[]
): string | null {
  if (avatarList.length === 0) return null;
  const preferred = (coworker.avatar || "").trim().toLowerCase();
  if (preferred && avatars[preferred]) return avatars[preferred];

  if (preferred) {
    const partial = Object.entries(avatars).find(
      ([k]) => k.includes(preferred) || preferred.includes(k)
    );
    if (partial) return partial[1];

    const chain = ARCHETYPE_FALLBACKS[preferred];
    if (chain) {
      const availableMatches = chain.filter((k) => Boolean(avatars[k]));
      if (availableMatches.length > 0 && hashId(coworker.id) % 3 !== 0) {
        return avatars[availableMatches[0]];
      }
    }
  }

  return avatarList[hashId(coworker.id) % avatarList.length];
}

/** Derive the live expressive mood from coworker state, activity, status card & handoffs. */
export function resolveCoworkerMood(
  coworker: StageCoworker,
  inActiveHandoff: boolean
): ExpressionMood {
  if (coworker.state === "paused") return "paused";
  if (coworker.status_card?.light === "stuck") return "stuck";
  if (
    coworker.status_card?.light === "waiting" ||
    coworker.activity_kind === "waiting" ||
    coworker.state === "queued"
  ) {
    return "waiting";
  }
  if (coworker.state === "running") {
    if (
      coworker.activity_kind === "peer" ||
      (inActiveHandoff &&
        coworker.activity_kind !== "terminal" &&
        coworker.activity_kind !== "code" &&
        coworker.activity_kind !== "thinking" &&
        coworker.activity_kind !== "search")
    ) {
      return "peer";
    }
    if (coworker.activity_kind === "thinking" || coworker.activity_kind === "search") {
      return "thinking";
    }
    return "coding";
  }
  if (inActiveHandoff) return "peer";
  return "idle";
}

/** Tasteful warm Pixar-editorial bust placeholder used only when no GLB avatars exist yet. */
const FallbackEditorialBust: React.FC<{
  coworker: StageCoworker;
  accentHex: string;
}> = ({ coworker, accentHex }) => {
  const palette = useMemo(() => {
    const sweaters = ["#586b54", "#6e5544", "#48586b", "#7a6152", "#51615c", "#6c596b"];
    return sweaters[hashId(coworker.id) % sweaters.length];
  }, [coworker.id]);

  return (
    <group position={[0, 0.48, 0]}>
      <mesh position={[0, 0.25, 0]} castShadow>
        <capsuleGeometry args={[0.16, 0.24, 12, 20]} />
        <meshStandardMaterial color={palette} roughness={0.86} />
      </mesh>
      {[-0.17, 0.17].map((x) => (
        <mesh key={x} position={[x, 0.24, 0.14]} rotation={[1.18, 0, 0]} castShadow>
          <capsuleGeometry args={[0.055, 0.24, 8, 14]} />
          <meshStandardMaterial color={palette} roughness={0.86} />
        </mesh>
      ))}
      <mesh position={[0, 0.56, 0.02]} castShadow>
        <sphereGeometry args={[0.125, 22, 22]} />
        <meshStandardMaterial color="#e6c7ad" roughness={0.68} />
      </mesh>
      <mesh position={[0, 0.43, 0.02]} rotation={[Math.PI / 2, 0, 0]}>
        <torusGeometry args={[0.095, 0.022, 10, 20]} />
        <meshStandardMaterial color={accentHex} roughness={0.75} />
      </mesh>
    </group>
  );
};

/** Seconds a coworker on a coffee run spends at the espresso machine. */
const BREW_SECONDS = 5;

type TurnReaction = "stretch" | "thumbsUp" | "facepalm";
/** How long each end-of-turn reaction plays, in seconds. */
const REACTION_SECONDS: Record<TurnReaction, number> = { stretch: 3.4, thumbsUp: 1.8, facepalm: 2.6 };
/** A turn that succeeds after running this long ends in a thumbs-up; this long, in a stretch. */
const THUMBS_UP_AFTER_S = 30;
const STRETCH_AFTER_S = 120;

export interface CoworkerAvatarProps {
  coworker: StageCoworker;
  seat: SeatSlot;
  activePods: Set<string>;
  selected: boolean;
  inActiveHandoff?: boolean;
  /** If set, this coworker stands up, walks via A* to the target teammate's desk, and chats! */
  visitTarget?: AgentVisitAssignment | null;
  /** Target coworker's display name for badge cue while walking/chatting. */
  visitTargetName?: string;
  /** If another coworker has walked over to visit this coworker's desk, their standing [x, z]. */
  incomingVisitorPos?: [number, number] | null;
  /** Active voice call phase targeting this coworker ("idle" when not being called). */
  callPhase?: PhoneCallVisualPhase;
  /** True while this coworker is actively speaking on the phone call. */
  callSpeaking?: boolean;
  /** Reports whether this avatar is physically away from their chair (including return walk). */
  onAwayChange?: (coworkerId: string, away: boolean) => void;
  /** Reports the host coworker ID ONLY while this visitor has physically arrived and is conversing. */
  onConversingHostChange?: (visitorId: string, hostId: string | null) => void;
  /** Reports when the coworker's hand is holding their smartphone (hides the resting desk phone). */
  onPhoneInHandChange?: (coworkerId: string, inHand: boolean) => void;
  /** Set by the Studio's Coffee button: walk to the café espresso machine, make a coffee, and carry
   * it back to the desk. Only its change to true starts a run; App clears it on `onCoffeeRunEnd`.
   * StudioScene sends no visits to a coworker on a run. */
  coffeeRun?: boolean;
  /** Reports that the coffee run is over: back in the chair (`withCoffee` unless a call cut it
   * short before the coffee was made), or cut off by a seat change or unmount. */
  onCoffeeRunEnd?: (coworkerId: string, withCoffee: boolean) => void;
  onSelect: (id: string) => void;
}

export const CoworkerAvatar: React.FC<CoworkerAvatarProps> = ({
  coworker,
  seat,
  activePods,
  selected,
  inActiveHandoff = false,
  visitTarget = null,
  visitTargetName,
  incomingVisitorPos = null,
  callPhase = "idle",
  callSpeaking = false,
  onAwayChange,
  onConversingHostChange,
  onPhoneInHandChange,
  coffeeRun = false,
  onCoffeeRunEnd,
  onSelect,
}) => {
  const { assetsUrl, manifest } = useStudioAssets();
  const [hovered, setHovered] = useState(false);
  const [rig, setRig] = useState<RigHandle | null>(null);
  const [locoState, setLocoState] = useState<LocomotionPhase>("seated");
  const [phoneInHand, setPhoneInHand] = useState(false);

  const phoneAnimRef = useRef<{
    subPhase: PhoneAnimSubPhase;
    progress: number;
    inHand: boolean;
  }>({
    subPhase: "idle",
    progress: 0,
    inHand: false,
  });

  const homeXZ = useMemo(() => getSeatWorldXZ(seat), [seat]);
  const homeYaw = useMemo(() => getSeatFacingYaw(seat), [seat]);
  const chairExitXZ = useMemo(() => getChairExitXZ(seat, activePods), [seat, activePods]);

  const rootGroupRef = useRef<THREE.Group>(null);
  const poseRef = useRef<PoseChannels>(createZeroPose());
  const targetPoseRef = useRef<PoseChannels>(createZeroPose());
  const frameCounterRef = useRef(hashId(coworker.id) % 4);
  const accumDeltaRef = useRef(0);

  // Locomotion mutable state inside ref so useFrame runs at 60 FPS with zero React re-renders
  const locoRef = useRef<{
    phase: LocomotionPhase;
    posX: number;
    posZ: number;
    yaw: number;
    standBlend: number;
    walkCycle: number;
    waypoints: Array<[number, number]>;
    wpIndex: number;
    activeTargetId: string | null;
    standPos: [number, number] | null;
    lookAtPos: [number, number] | null;
    /** On a coffee run: the end of the walk out means brewing, not conversing. */
    coffee: boolean;
    /** Seconds spent at the espresso machine. */
    brewT: number;
    /** The coffee is made and in the right hand, until the coworker sits back down. */
    cupInHand: boolean;
  }>({
    phase: "seated",
    posX: homeXZ[0],
    posZ: homeXZ[1],
    yaw: homeYaw,
    standBlend: 0,
    walkCycle: 0,
    waypoints: [],
    wpIndex: 0,
    activeTargetId: null,
    standPos: null,
    lookAtPos: null,
    coffee: false,
    brewT: 0,
    cupInHand: false,
  });

  // Reset anchor cleanly if the coworker is reassigned to a different seat
  const prevSeatIdRef = useRef(seat.id);
  useEffect(() => {
    if (prevSeatIdRef.current !== seat.id) {
      prevSeatIdRef.current = seat.id;
      const l = locoRef.current;
      l.phase = "seated";
      l.posX = homeXZ[0];
      l.posZ = homeXZ[1];
      l.yaw = homeYaw;
      l.standBlend = 0;
      l.waypoints = [];
      l.wpIndex = 0;
      l.activeTargetId = null;
      l.cupInHand = false;
      setLocoState("seated");
      if (l.coffee) {
        l.coffee = false;
        onCoffeeRunEnd?.(coworker.id, false);
      }
    }
  }, [seat.id, homeXZ, homeYaw, coworker.id, onCoffeeRunEnd]);

  // Report physical away state (keeps desk keyboard quiet during walking_back & sitting_down!)
  useEffect(() => {
    onAwayChange?.(coworker.id, locoState !== "seated");
  }, [coworker.id, locoState, onAwayChange]);

  useEffect(() => {
    return () => {
      onAwayChange?.(coworker.id, false);
    };
  }, [coworker.id, onAwayChange]);

  // Report arrival beside host desk ONLY once physically standing in "conversing"
  const conversingHostId = locoState === "conversing" ? (visitTarget?.targetCoworkerId ?? null) : null;
  useEffect(() => {
    onConversingHostChange?.(coworker.id, conversingHostId);
  }, [coworker.id, conversingHostId, onConversingHostChange]);

  useEffect(() => {
    return () => {
      onConversingHostChange?.(coworker.id, null);
    };
  }, [coworker.id, onConversingHostChange]);

  // Report seamless desk <-> hand smartphone transfer
  useEffect(() => {
    onPhoneInHandChange?.(coworker.id, phoneInHand);
  }, [coworker.id, phoneInHand, onPhoneInHandChange]);

  useEffect(() => {
    return () => {
      onPhoneInHandChange?.(coworker.id, false);
    };
  }, [coworker.id, onPhoneInHandChange]);

  // Drive smooth pickup -> ear hold -> putdown transitions from active call phase.
  // If the coworker is still walking back to their desk (locoState !== "seated"), wait in
  // "ringing" until they sit down so the smartphone never teleports across the room!
  useEffect(() => {
    const p = phoneAnimRef.current;
    if (callPhase === "ringing") {
      if (p.subPhase === "idle" || p.subPhase === "returning") {
        p.subPhase = "ringing";
        p.progress = 0;
      }
    } else if (callPhase === "connected") {
      if (locoState !== "seated") {
        // Stay ringing while walking back to desk; pickup begins the moment they sit down
        if (p.subPhase === "idle" || p.subPhase === "returning") {
          p.subPhase = "ringing";
          p.progress = 0;
        }
        return;
      }
      if (p.subPhase === "idle" || p.subPhase === "ringing" || p.subPhase === "returning") {
        p.subPhase = "reaching";
        p.progress = 0;
      } else if (p.subPhase === "lowering") {
        // Interrupted hang-up -> lift cleanly back to ear
        p.subPhase = "lifting";
        p.progress = 1 - p.progress;
      }
    } else if (callPhase === "hanging_up" || callPhase === "idle") {
      if (p.subPhase === "on_call" || p.subPhase === "lifting") {
        const wasLifting = p.subPhase === "lifting";
        p.subPhase = "lowering";
        p.progress = wasLifting ? 1 - p.progress : 0;
      } else if (p.subPhase === "reaching") {
        p.subPhase = "returning";
        p.progress = 1 - p.progress;
      } else if (p.subPhase === "ringing") {
        p.subPhase = "idle";
        p.progress = 0;
      }
    }
  }, [callPhase, locoState]);

  // Trigger smooth desk-to-desk walking whenever `visitTarget` starts, changes, or ends!
  useEffect(() => {
    const l = locoRef.current;
    if (visitTarget) {
      if (l.activeTargetId === visitTarget.targetCoworkerId && l.phase !== "walking_back" && l.phase !== "sitting_down") {
        // Check if the host moved to another seat or standing spot; if so, reroute there!
        const prevStand = l.standPos;
        const standMoved =
          !prevStand ||
          Math.hypot(
            prevStand[0] - visitTarget.standPos[0],
            prevStand[1] - visitTarget.standPos[1]
          ) > 0.15;
        l.standPos = visitTarget.standPos;
        l.lookAtPos = visitTarget.lookAtPos;
        if (!standMoved) return;

        if (l.phase === "standing_up") {
          l.waypoints = findStudioPath(chairExitXZ, visitTarget.standPos, activePods);
          l.wpIndex = 0;
        } else {
          l.waypoints = findStudioPath([l.posX, l.posZ], visitTarget.standPos, activePods);
          l.wpIndex = 0;
          l.phase = "walking_to";
          setLocoState("walking_to");
        }
        return;
      }
      l.activeTargetId = visitTarget.targetCoworkerId;
      l.standPos = visitTarget.standPos;
      l.lookAtPos = visitTarget.lookAtPos;

      if (l.phase === "seated" || l.phase === "sitting_down") {
        l.waypoints = visitTarget.pathTo;
        l.wpIndex = 0;
        l.phase = "standing_up";
        setLocoState("standing_up");
      } else {
        // Already standing or walking — reroute directly from current floor spot!
        l.waypoints = findStudioPath([l.posX, l.posZ], visitTarget.standPos, activePods);
        l.wpIndex = 0;
        l.phase = "walking_to";
        setLocoState("walking_to");
      }
    } else if (l.activeTargetId !== null) {
      l.activeTargetId = null;
      l.standPos = null;
      l.lookAtPos = null;
      if (l.phase !== "seated" && l.phase !== "sitting_down") {
        l.waypoints = findStudioPath([l.posX, l.posZ], chairExitXZ, activePods);
        l.wpIndex = 0;
        l.phase = "walking_back";
        setLocoState("walking_back");
      }
    }
  }, [visitTarget, activePods, chairExitXZ]);

  // The Coffee button: stand up (or turn from wherever the coworker stands) and walk to the
  // espresso machine. Keyed on `coffeeRun` alone, so later prop changes don't restart the run.
  // The HUD disables Coffee during a call with the coworker.
  useEffect(() => {
    const l = locoRef.current;
    if (!coffeeRun || l.coffee) return;
    l.coffee = true;
    l.brewT = 0;
    l.lookAtPos = [ESPRESSO_CUP_POS[0], ESPRESSO_CUP_POS[2]];
    l.wpIndex = 0;
    if (l.phase === "seated" || l.phase === "sitting_down") {
      l.waypoints = findStudioPath(chairExitXZ, COFFEE_STAND_XZ, activePods);
      l.phase = "standing_up";
      setLocoState("standing_up");
    } else {
      l.waypoints = findStudioPath([l.posX, l.posZ], COFFEE_STAND_XZ, activePods);
      l.phase = "walking_to";
      setLocoState("walking_to");
    }
  }, [coffeeRun]);

  // A call during a coffee run sends the coworker back to the desk, where they pick up.
  useEffect(() => {
    const l = locoRef.current;
    if (callPhase === "idle" || !l.coffee) return;
    if (l.phase === "standing_up" || l.phase === "walking_to" || l.phase === "brewing") {
      l.waypoints = findStudioPath([l.posX, l.posZ], chairExitXZ, activePods);
      l.wpIndex = 0;
      l.phase = "walking_back";
      setLocoState("walking_back");
    }
  }, [callPhase, chairExitXZ, activePods]);

  // Unmounted mid-run (the coworker left the stage): App's Coffee button waits for this
  useEffect(() => {
    return () => {
      if (locoRef.current.coffee) onCoffeeRunEnd?.(coworker.id, false);
    };
  }, [coworker.id, onCoffeeRunEnd]);

  // The end of work this page saw running: an error gets a facepalm, a success a stretch if the
  // work ran long or a thumbs-up if it wasn't short. Keyed on state alone; the frame loop plays the
  // reaction only while the coworker sits at the desk.
  const runningSinceRef = useRef<number | null>(null);
  const reactionRef = useRef<{ kind: TurnReaction | null; t: number }>({ kind: null, t: 0 });
  useEffect(() => {
    if (coworker.state === "running") {
      runningSinceRef.current ??= Date.now();
      return;
    }
    // Running into queued work is the same stretch of work, and /api/stage then sends the queued
    // run's events: wait for idle, when they are the last turn's again.
    if (coworker.state === "queued") return;
    const since = runningSinceRef.current;
    runningSinceRef.current = null;
    if (since === null || coworker.state === "paused") return;
    const ranS = (Date.now() - since) / 1000;
    const end = [...coworker.recent_events].reverse().find((e) => e.kind === "result" || e.kind === "error");
    const kind: TurnReaction | null =
      end?.kind === "error"
        ? "facepalm"
        : end?.kind !== "result"
          ? null
          : ranS >= STRETCH_AFTER_S
            ? "stretch"
            : ranS >= THUMBS_UP_AFTER_S
              ? "thumbsUp"
              : null;
    if (kind) reactionRef.current = { kind, t: 0 };
  }, [coworker.state]);

  const idHash = useMemo(() => hashId(coworker.id), [coworker.id]);
  const animPhase = useMemo(() => coworkerAnimPhase(idHash), [idHash]);
  const mood = useMemo(
    () => resolveCoworkerMood(coworker, inActiveHandoff || Boolean(visitTarget) || Boolean(incomingVisitorPos)),
    [coworker, inActiveHandoff, visitTarget, incomingVisitorPos]
  );

  const avatarRelPath = useMemo(
    () => resolveAvatarRelPath(coworker, manifest.avatars, manifest.avatarList),
    [coworker, manifest.avatars, manifest.avatarList]
  );

  // Load, clone, orient (+Z forward), solve BOTH relaxed standing baseline & IK-aligned seated typing baseline
  useEffect(() => {
    if (!avatarRelPath) {
      setRig(null);
      return;
    }
    let cancelled = false;
    let activeRig: RigHandle | null = null;

    loadCachedAvatarGLTF(assetsUrl, avatarRelPath).then((asset) => {
      if (cancelled || !asset) return;

      const cloned = SkeletonUtils.clone(asset.scene) as THREE.Group;
      const bones: Record<string, THREE.Bone> = {};
      const clonedMaterials: THREE.Material[] = [];

      const tintHex = PERSONALITY_TINTS[idHash % PERSONALITY_TINTS.length];
      _tintColor.set(tintHex);
      const roughNudge = ((idHash % 5) - 2) * 0.02;

      cloned.traverse((obj) => {
        if ((obj as THREE.Bone).isBone) {
          const bone = obj as THREE.Bone;
          bones[bone.name] = bone;
        }
        if ((obj as THREE.Mesh).isMesh) {
          const mesh = obj as THREE.Mesh;
          mesh.castShadow = true;
          mesh.receiveShadow = true;
          mesh.frustumCulled = false;

          const cloneMat = (m: THREE.Material): THREE.Material => {
            const c = m.clone();
            clonedMaterials.push(c);
            if ("roughness" in c) {
              const std = c as THREE.MeshStandardMaterial;
              if ((std.metalness ?? 0) < 0.3) {
                std.roughness = THREE.MathUtils.clamp(
                  Math.max(std.roughness ?? 0.65, 0.58) + roughNudge,
                  0.52,
                  0.88
                );
              }
              std.color.multiply(_tintColor);
              std.envMapIntensity = 0.85;
              std.needsUpdate = true;
            }
            return c;
          };

          if (Array.isArray(mesh.material)) {
            mesh.material = mesh.material.map(cloneMat);
          } else if (mesh.material) {
            mesh.material = cloneMat(mesh.material);
          }
        }
      });

      const wrapper = new THREE.Group();
      const inner = new THREE.Group();
      inner.add(cloned);
      wrapper.add(inner);

      // Normalize natural standing height (~1.69m..1.76m subtle diversity!)
      wrapper.updateMatrixWorld(true);
      const box = new THREE.Box3().setFromObject(cloned);
      const size = new THREE.Vector3();
      const center = new THREE.Vector3();
      box.getSize(size);
      box.getCenter(center);
      const naturalHeight = 1.7 + ((idHash % 7) - 3) * 0.01;
      const scale = size.y > 0.2 ? naturalHeight / size.y : 1;
      cloned.scale.setScalar(scale);
      cloned.position.set(-center.x * scale, -box.min.y * scale, -center.z * scale);

      // Auto-detect character forward direction in XZ from (LeftToeBase - LeftFoot)
      wrapper.updateMatrixWorld(true);
      const leftFoot = findBone(bones, "LeftFoot");
      const leftToe = findBone(bones, "LeftToeBase");
      if (leftFoot && leftToe) {
        const pFoot = leftFoot.getWorldPosition(new THREE.Vector3());
        const pToe = leftToe.getWorldPosition(new THREE.Vector3());
        const fx = pToe.x - pFoot.x;
        const fz = pToe.z - pFoot.z;
        if (fx * fx + fz * fz > 1e-6) {
          inner.rotation.y = -Math.atan2(fx, fz);
        }
      }

      let mixer: THREE.AnimationMixer | null = null;
      let hasTypingClip = false;
      if (asset.animations.length > 0) {
        const match = asset.animations.find((c) => /typing|sit|idle/i.test(c.name));
        if (match) {
          mixer = new THREE.AnimationMixer(cloned);
          mixer.clipAction(match).play();
          hasTypingClip = true;
        }
      }

      const spine = findBone(bones, "Spine");
      const spine2 = findBone(bones, "Spine2") || findBone(bones, "Spine1");
      const neck = findBone(bones, "Neck");
      const head = findBone(bones, "Head");

      const lUpLeg = findBone(bones, "LeftUpLeg");
      const lLeg = findBone(bones, "LeftLeg");
      const lFoot = findBone(bones, "LeftFoot");
      const lToe = findBone(bones, "LeftToeBase");

      const rUpLeg = findBone(bones, "RightUpLeg");
      const rLeg = findBone(bones, "RightLeg");
      const rFoot = findBone(bones, "RightFoot");
      const rToe = findBone(bones, "RightToeBase");

      const lArm = findBone(bones, "LeftArm");
      const lForeArm = findBone(bones, "LeftForeArm");
      const lHand = findBone(bones, "LeftHand");

      const rArm = findBone(bones, "RightArm");
      const rForeArm = findBone(bones, "RightForeArm");
      const rHand = findBone(bones, "RightHand");

      const kbTargets = getKeyboardWristTargets(seat);

      // ---- 1. SOLVE RELAXED NATURAL STANDING BASELINE (for walking & conversing!) ----
      // Always solve standingQuats (even when an avatar has a seated/idle clip) so
      // visits suspend the clip and walk naturally instead of sliding while seated.
      const standingQuats: Record<string, THREE.Quaternion> = {};
      {
        inner.position.set(0, 0, 0);
        swingBoneToDir(wrapper, spine, spine2, [0, 0.995, 0.03]);
        swingBoneToDir(wrapper, lUpLeg, lLeg, [0.04, -0.995, 0.02]);
        swingBoneToDir(wrapper, rUpLeg, rLeg, [-0.04, -0.995, 0.02]);
        swingBoneToDir(wrapper, lLeg, lFoot, [0.02, -0.998, -0.02]);
        swingBoneToDir(wrapper, rLeg, rFoot, [-0.02, -0.998, -0.02]);
        swingBoneToDir(wrapper, lFoot, lToe, [0.05, -0.06, 1.0]);
        swingBoneToDir(wrapper, rFoot, rToe, [-0.05, -0.06, 1.0]);
        // Relaxed hanging arms with gentle natural elbow softness
        swingBoneToDir(wrapper, lArm, lForeArm, [0.16, -0.97, 0.08]);
        swingBoneToDir(wrapper, rArm, rForeArm, [-0.16, -0.97, 0.08]);
        swingBoneToDir(wrapper, lForeArm, lHand, [0.04, -0.94, 0.28]);
        swingBoneToDir(wrapper, rForeArm, rHand, [-0.04, -0.94, 0.28]);
        swingBoneToDir(wrapper, neck, head, [0, 0.995, 0.04]);
      }
      for (const [k, b] of Object.entries(bones)) {
        standingQuats[k] = b.quaternion.clone();
      }

      // ---- 2. SOLVE SEATED POSTURE + EXACT KEYBOARD ARM IK + PALMS-DOWN TYPING HANDS ----
      inner.position.set(0, kbTargets.seatDropY, kbTargets.seatForwardZ);
      if (!hasTypingClip) {
        swingBoneToDir(wrapper, spine, spine2, [0, 0.99, 0.09]);

        swingBoneToDir(wrapper, lUpLeg, lLeg, [0.11, 0.04, 1.0]);
        swingBoneToDir(wrapper, rUpLeg, rLeg, [-0.11, 0.04, 1.0]);

        swingBoneToDir(wrapper, lLeg, lFoot, [0.02, -1.0, 0.06]);
        swingBoneToDir(wrapper, rLeg, rFoot, [-0.02, -1.0, 0.06]);

        swingBoneToDir(wrapper, lFoot, lToe, [0.06, -0.08, 1.0]);
        swingBoneToDir(wrapper, rFoot, rToe, [-0.06, -0.08, 1.0]);

        // Place Left & Right wrists right over the keyboard/MacBook home row via 2-bone IK!
        solveTwoBoneArmIK(
          wrapper,
          lArm,
          lForeArm,
          lHand,
          kbTargets.left,
          [0.42, -0.84, -0.26]
        );
        solveTwoBoneArmIK(
          wrapper,
          rArm,
          rForeArm,
          rHand,
          kbTargets.right,
          [-0.42, -0.84, -0.26]
        );

        // Pronate both hands palms-down with fingertips hovering cleanly over keycaps
        alignHand(wrapper, bones, "Left", [-0.12, -0.07, 0.99], [-1, 0, 0]);
        alignHand(wrapper, bones, "Right", [0.12, -0.07, 0.99], [1, 0, 0]);

        swingBoneToDir(wrapper, neck, head, [0, 0.99, 0.08]);
      } else if (mixer) {
        // Sample the clip's initial seated pose so standing_up / sitting_down slerp smoothly
        mixer.update(0);
      }

      // Measure articulated finger flexion axes while hands are pronated over keyboard
      const fingers = buildFingerRig(wrapper, bones);

      const seatedQuats: Record<string, THREE.Quaternion> = {};
      for (const [k, b] of Object.entries(bones)) {
        seatedQuats[k] = b.quaternion.clone();
      }

      // ---- 2b. SOLVE SEATED RAISED RIGHT HAND (a waiting coworker waves at a nearby viewer) ----
      // Elbow out to the side near shoulder height, forearm upright beside the head, palm forward.
      const raisedHand: Array<[THREE.Bone, THREE.Quaternion]> = [];
      if (rArm && rForeArm && rHand) {
        swingBoneToDir(wrapper, rArm, rForeArm, [-0.86, -0.12, 0.3]);
        swingBoneToDir(wrapper, rForeArm, rHand, [0.05, 0.99, 0.12]);
        alignHand(wrapper, bones, "Right", [0, 0.99, 0.1], [1, 0, 0]);
        for (const b of [rArm, rForeArm, rHand]) {
          raisedHand.push([b, b.quaternion.clone()]);
          b.quaternion.copy(seatedQuats[b.name]);
        }
      }

      // ---- 2c. SOLVE SEATED STRETCH (a long turn just finished) ----
      // Both arms straight up above the head, elbows soft and out, palms forward.
      const stretchArms: Array<[THREE.Bone, THREE.Quaternion]> = [];
      if (lArm && lForeArm && lHand && rArm && rForeArm && rHand && head) {
        wrapper.updateMatrixWorld(true);
        const h = head.getWorldPosition(new THREE.Vector3());
        solveTwoBoneArmIK(wrapper, lArm, lForeArm, lHand, [h.x + 0.14, h.y + 0.45, h.z + 0.02], [0.9, 0.1, -0.3]);
        solveTwoBoneArmIK(wrapper, rArm, rForeArm, rHand, [h.x - 0.14, h.y + 0.45, h.z + 0.02], [-0.9, 0.1, -0.3]);
        alignHand(wrapper, bones, "Left", [0, 0.99, 0.1], [-1, 0, 0]);
        alignHand(wrapper, bones, "Right", [0, 0.99, 0.1], [1, 0, 0]);
        for (const b of [lArm, lForeArm, lHand, rArm, rForeArm, rHand]) {
          stretchArms.push([b, b.quaternion.clone()]);
          b.quaternion.copy(seatedQuats[b.name]);
        }
      }

      // ---- 2d. SOLVE SEATED FACEPALM (a turn failed) ----
      // Left palm across the forehead, fingers up toward the right temple, elbow out and down.
      // Aimed a little low and forward of the upright head: the head bows into the hand.
      const facepalmArm: Array<[THREE.Bone, THREE.Quaternion]> = [];
      if (lArm && lForeArm && lHand && head) {
        wrapper.updateMatrixWorld(true);
        const h = head.getWorldPosition(new THREE.Vector3());
        solveTwoBoneArmIK(wrapper, lArm, lForeArm, lHand, [h.x + 0.03, h.y + 0.04, h.z + 0.16], [0.8, -0.5, -0.1]);
        alignHand(wrapper, bones, "Left", [-0.4, 0.9, 0.05], [0.9, 0.4, 0]);
        for (const b of [lArm, lForeArm, lHand]) {
          facepalmArm.push([b, b.quaternion.clone()]);
          b.quaternion.copy(seatedQuats[b.name]);
        }
      }

      // ---- 2e. SOLVE SEATED THUMBS-UP (a turn succeeded) ----
      // Right hand forward at shoulder height, fingers forward and palm inward: a right hand's
      // thumb points along fingers × palm, which is then up.
      const thumbsUpArm: Array<[THREE.Bone, THREE.Quaternion]> = [];
      if (rArm && rForeArm && rHand && head) {
        wrapper.updateMatrixWorld(true);
        const h = head.getWorldPosition(new THREE.Vector3());
        solveTwoBoneArmIK(wrapper, rArm, rForeArm, rHand, [h.x - 0.2, h.y - 0.1, h.z + 0.3], [-0.5, -0.8, -0.2]);
        alignHand(wrapper, bones, "Right", [0.15, 0.25, 0.95], [0, 1, 0]);
        for (const b of [rArm, rForeArm, rHand]) {
          thumbsUpArm.push([b, b.quaternion.clone()]);
          b.quaternion.copy(seatedQuats[b.name]);
        }
      }

      // ---- 3. SOLVE LEFT-ARM SMARTPHONE REACH & EAR-HOLD IK + ATTACH HANDHELD PHONE ----
      const phoneArmNames = ["LeftArm", "LeftForeArm", "LeftHand"] as const;
      const phoneReachQuats: Record<string, THREE.Quaternion> = {};
      const phoneEarQuats: Record<string, THREE.Quaternion> = {};
      const standingPhoneEarQuats: Record<string, THREE.Quaternion> = {};
      let handheldPhone: HandheldPhoneRig | null = null;

      if (lArm && lForeArm && lHand) {
        // 3a. Reach pose: left hand glides directly onto the desk MagSafe phone pad
        const deskPhoneTarget = getDeskPhoneWrapperTarget(seat);
        solveTwoBoneArmIK(
          wrapper,
          lArm,
          lForeArm,
          lHand,
          deskPhoneTarget,
          [0.52, -0.82, -0.18]
        );
        alignHand(wrapper, bones, "Left", [0.1, -0.24, 0.96], [-1, 0, 0]);
        for (const n of phoneArmNames) {
          const b = findBone(bones, n);
          if (b) phoneReachQuats[b.name] = b.quaternion.clone();
        }

        // 3b. Seated ear-hold pose: measure actual Head bone height so phone lands right at left ear!
        for (const [k, b] of Object.entries(bones)) {
          if (seatedQuats[k]) b.quaternion.copy(seatedQuats[k]);
        }
        wrapper.updateMatrixWorld(true);
        const headSeatedPos = head
          ? head.getWorldPosition(new THREE.Vector3())
          : new THREE.Vector3(0, 1.24, 0.12);
        const seatedEarTarget: [number, number, number] = [
          headSeatedPos.x + 0.168,
          headSeatedPos.y - 0.022,
          headSeatedPos.z + 0.082,
        ];
        solveTwoBoneArmIK(
          wrapper,
          lArm,
          lForeArm,
          lHand,
          seatedEarTarget,
          [0.54, -0.78, 0.28]
        );
        alignHand(wrapper, bones, "Left", PHONE_EAR_FINGERS, PHONE_EAR_ACROSS);
        for (const n of phoneArmNames) {
          const b = findBone(bones, n);
          if (b) phoneEarQuats[b.name] = b.quaternion.clone();
        }

        // Attach the real-scale titanium smartphone geometrically to LeftHand in ear-hold pose!
        handheldPhone = attachHandheldPhoneToLeftHand(wrapper, bones);

        // 3c. Standing ear-hold pose (for answering a call while walking/standing!)
        inner.position.set(0, 0, 0);
        for (const [k, b] of Object.entries(bones)) {
          if (standingQuats[k]) b.quaternion.copy(standingQuats[k]);
        }
        wrapper.updateMatrixWorld(true);
        const headStandPos = head
          ? head.getWorldPosition(new THREE.Vector3())
          : new THREE.Vector3(0, 1.5, 0.04);
        const standEarTarget: [number, number, number] = [
          headStandPos.x + 0.168,
          headStandPos.y - 0.022,
          headStandPos.z + 0.082,
        ];
        solveTwoBoneArmIK(
          wrapper,
          lArm,
          lForeArm,
          lHand,
          standEarTarget,
          [0.54, -0.78, 0.28]
        );
        alignHand(wrapper, bones, "Left", PHONE_EAR_FINGERS, PHONE_EAR_ACROSS);
        for (const n of phoneArmNames) {
          const b = findBone(bones, n);
          if (b) standingPhoneEarQuats[b.name] = b.quaternion.clone();
        }

        // Restore seated posture cleanly
        inner.position.set(0, kbTargets.seatDropY, kbTargets.seatForwardZ);
        for (const [k, b] of Object.entries(bones)) {
          if (seatedQuats[k]) b.quaternion.copy(seatedQuats[k]);
        }
        wrapper.updateMatrixWorld(true);
      }

      // ---- 4. SOLVE STANDING RIGHT ARM CARRYING A MUG BACK FROM THE CAFÉ + ITS MUG ANCHOR ----
      // Upper arm hanging, elbow bent about 90°, wrist forward at waist height, thumb up.
      const carryMug: Array<[THREE.Bone, THREE.Quaternion]> = [];
      let mugAnchor: THREE.Group | null = null;
      if (rArm && rForeArm && rHand) {
        inner.position.set(0, 0, 0);
        for (const [k, b] of Object.entries(bones)) {
          if (standingQuats[k]) b.quaternion.copy(standingQuats[k]);
        }
        solveTwoBoneArmIK(wrapper, rArm, rForeArm, rHand, [-0.16, 1.12, 0.25], [-0.3, -0.85, -0.45]);
        alignHand(wrapper, bones, "Right", [0.22, 0.04, 0.97], [0, 1, 0]);
        for (const b of [rArm, rForeArm, rHand]) carryMug.push([b, b.quaternion.clone()]);
        mugAnchor = attachMugAnchorToRightHand(wrapper, bones);

        inner.position.set(0, kbTargets.seatDropY, kbTargets.seatForwardZ);
        for (const [k, b] of Object.entries(bones)) {
          if (seatedQuats[k]) b.quaternion.copy(seatedQuats[k]);
        }
        wrapper.updateMatrixWorld(true);
      }

      activeRig = {
        wrapper,
        inner,
        bones,
        boneEntries: Object.entries(bones),
        seatedQuats,
        standingQuats,
        phoneReachQuats,
        phoneEarQuats,
        standingPhoneEarQuats,
        raisedHand,
        stretchArms,
        facepalmArm,
        thumbsUpArm,
        carryMug,
        mugAnchor,
        handheldPhone,
        seatDropY: kbTargets.seatDropY,
        seatForwardZ: kbTargets.seatForwardZ,
        fingers,
        mixer,
        hasTypingClip,
        clonedMaterials,
      };
      setRig(activeRig);
    });

    return () => {
      cancelled = true;
      if (activeRig) {
        activeRig.handheldPhone?.dispose();
        activeRig.clonedMaterials.forEach((m) => m.dispose());
      }
    };
  }, [assetsUrl, avatarRelPath, seat, idHash]);

  // Full 60 FPS Expressive Acting + A* Desk-to-Desk Walking + 10-Finger Keyboard Typing!
  useFrame(({ clock, camera }, delta) => {
    const root = rootGroupRef.current;
    if (!root) return;

    const l = locoRef.current;
    const clampedDelta = Math.min(delta, 0.06);

    // ---- STEP 1: ADVANCE LOCOMOTION STATE MACHINE AT FULL 60Hz (EVEN BEFORE LOD STRIDE!) ----
    let isMoving = false;
    if (l.phase === "standing_up") {
      l.standBlend = Math.min(1, l.standBlend + clampedDelta / 0.55);
      const u = THREE.MathUtils.smoothstep(l.standBlend, 0, 1);
      l.posX = THREE.MathUtils.lerp(homeXZ[0], chairExitXZ[0], u);
      l.posZ = THREE.MathUtils.lerp(homeXZ[1], chairExitXZ[1], u);
      if (l.waypoints.length > 1) {
        const nextWp = l.waypoints[1];
        const targetYaw = Math.atan2(nextWp[0] - l.posX, nextWp[1] - l.posZ);
        l.yaw += angleDiff(l.yaw, targetYaw) * Math.min(1, clampedDelta * 5.5);
      }
      if (l.standBlend >= 1) {
        l.phase = "walking_to";
        l.wpIndex = l.waypoints.length > 1 ? 1 : 0;
        setLocoState("walking_to");
      }
      isMoving = true;
    } else if (l.phase === "walking_to" || l.phase === "walking_back") {
      l.standBlend = 1;
      const wp = l.waypoints[l.wpIndex];
      if (!wp) {
        if (l.phase === "walking_to") {
          l.phase = l.coffee ? "brewing" : "conversing";
          setLocoState(l.phase);
        } else {
          l.phase = "sitting_down";
          setLocoState("sitting_down");
        }
      } else {
        const dx = wp[0] - l.posX;
        const dz = wp[1] - l.posZ;
        const d = Math.hypot(dx, dz);
        const speed = 1.48; // comfortable natural office stroll (~1.5 m/s)
        const step = speed * clampedDelta;
        if (d <= step + 0.05) {
          l.posX = wp[0];
          l.posZ = wp[1];
          l.wpIndex++;
          if (l.wpIndex >= l.waypoints.length) {
            if (l.phase === "walking_to") {
              l.phase = l.coffee ? "brewing" : "conversing";
              setLocoState(l.phase);
            } else {
              l.phase = "sitting_down";
              setLocoState("sitting_down");
            }
          }
        } else {
          l.posX += (dx / d) * step;
          l.posZ += (dz / d) * step;
          const moveYaw = Math.atan2(dx, dz);
          l.yaw += angleDiff(l.yaw, moveYaw) * Math.min(1, clampedDelta * 7.5);
        }
        l.walkCycle += clampedDelta * 6.8;
        isMoving = true;
      }
    } else if (l.phase === "conversing" || l.phase === "brewing") {
      l.standBlend = 1;
      if (l.lookAtPos) {
        const faceYaw = Math.atan2(l.lookAtPos[0] - l.posX, l.lookAtPos[1] - l.posZ);
        l.yaw += angleDiff(l.yaw, faceYaw) * Math.min(1, clampedDelta * 5.2);
      }
      if (l.phase === "brewing") {
        l.brewT += clampedDelta;
        if (l.brewT >= BREW_SECONDS) {
          l.cupInHand = true;
          l.waypoints = findStudioPath([l.posX, l.posZ], chairExitXZ, activePods);
          l.wpIndex = 0;
          l.phase = "walking_back";
          setLocoState("walking_back");
        }
      }
    } else if (l.phase === "sitting_down") {
      l.standBlend = Math.max(0, l.standBlend - clampedDelta / 0.55);
      const u = THREE.MathUtils.smoothstep(l.standBlend, 0, 1);
      l.posX = THREE.MathUtils.lerp(homeXZ[0], chairExitXZ[0], u);
      l.posZ = THREE.MathUtils.lerp(homeXZ[1], chairExitXZ[1], u);
      l.yaw += angleDiff(l.yaw, homeYaw) * Math.min(1, clampedDelta * 6.5);
      if (l.standBlend <= 0) {
        l.posX = homeXZ[0];
        l.posZ = homeXZ[1];
        l.yaw = homeYaw;
        l.phase = "seated";
        setLocoState("seated");
        if (l.coffee) {
          l.coffee = false;
          onCoffeeRunEnd?.(coworker.id, l.cupInHand);
        }
        l.cupInHand = false;
      }
      isMoving = true;
    } else {
      l.standBlend = 0;
      l.posX = homeXZ[0];
      l.posZ = homeXZ[1];
      l.yaw = homeYaw;
    }

    // A reaction plays out in the chair; leaving the chair drops it
    const reaction = reactionRef.current;
    if (reaction.kind) {
      reaction.t += clampedDelta;
      if (reaction.t >= REACTION_SECONDS[reaction.kind] || l.phase !== "seated") reaction.kind = null;
    }

    // Apply live world floor transform immediately
    root.position.set(l.posX, 0, l.posZ);
    root.rotation.set(0, l.yaw, 0);

    if (!rig) return;

    // Distance-tiered skeletal update cadence (walking/selected/close <= 12m always runs at 60Hz!)
    root.getWorldPosition(_rootWorld);
    const distSq = _rootWorld.distanceToSquared(camera.position);
    accumDeltaRef.current += clampedDelta;
    frameCounterRef.current++;

    // Advance realistic smartphone pickup / ear-hold / putdown timeline at full 60Hz
    const pa = phoneAnimRef.current;
    const setHandPhoneState = (held: boolean) => {
      if (pa.inHand !== held) {
        pa.inHand = held;
        setPhoneInHand(held);
      }
    };
    if (pa.subPhase === "ringing") {
      pa.progress += clampedDelta;
      setHandPhoneState(false);
    } else if (pa.subPhase === "reaching") {
      pa.progress = Math.min(1, pa.progress + clampedDelta / 0.36);
      setHandPhoneState(false);
      if (pa.progress >= 1) {
        pa.subPhase = "lifting";
        pa.progress = 0;
        setHandPhoneState(true);
      }
    } else if (pa.subPhase === "lifting") {
      pa.progress = Math.min(1, pa.progress + clampedDelta / 0.48);
      setHandPhoneState(true);
      if (pa.progress >= 1) {
        pa.subPhase = "on_call";
        pa.progress = 1;
      }
    } else if (pa.subPhase === "on_call") {
      setHandPhoneState(true);
    } else if (pa.subPhase === "lowering") {
      pa.progress = Math.min(1, pa.progress + clampedDelta / 0.48);
      setHandPhoneState(true);
      if (pa.progress >= 1) {
        pa.subPhase = "returning";
        pa.progress = 0;
        setHandPhoneState(false);
      }
    } else if (pa.subPhase === "returning") {
      pa.progress = Math.min(1, pa.progress + clampedDelta / 0.36);
      setHandPhoneState(false);
      if (pa.progress >= 1) {
        pa.subPhase = "idle";
        pa.progress = 0;
      }
    } else {
      setHandPhoneState(false);
    }

    const phoneActive = pa.subPhase !== "idle";

    const stride = isMoving || phoneActive || selected || distSq < 144 ? 1 : distSq < 324 ? 2 : 4;
    if (frameCounterRef.current % stride !== 0) return;

    const dt = Math.min(accumDeltaRef.current, 0.12);
    accumDeltaRef.current = 0;

    // Suspend any embedded seated/idle clip during desk-to-desk visits, phone calls, or an
    // end-of-turn reaction so procedural standing, walking, phone pickup, and reaction animations
    // drive the skeleton cleanly.
    if (rig.mixer && l.phase === "seated" && l.standBlend <= 0.001 && !phoneActive && !reactionRef.current.kind) {
      rig.inner.position.set(0, rig.seatDropY, rig.seatForwardZ);
      rig.mixer.update(dt);
      // The clip moves the arms from here, so a mug carried back is gone at once
      poseRef.current.rCarry = 0;
      if (rig.mugAnchor) rig.mugAnchor.visible = false;
      return;
    }

    const elapsed = clock.getElapsedTime();
    const typingSample = sampleTypingFrame(elapsed, idHash);
    const t = elapsed + animPhase;
    const dist = Math.sqrt(distSq);
    const standU = THREE.MathUtils.smoothstep(l.standBlend, 0, 1);

    // Smoothly lift character out of chair (plus gentle natural stride bounce when walking!)
    const walkBob =
      l.phase === "walking_to" || l.phase === "walking_back"
        ? Math.abs(Math.sin(l.walkCycle)) * 0.032
        : 0;
    rig.inner.position.set(
      0,
      THREE.MathUtils.lerp(rig.seatDropY, walkBob, standU),
      THREE.MathUtils.lerp(rig.seatForwardZ, 0, standU)
    );

    // Blend baseline skeleton between seated and standing poses
    if (standU > 0.001 && standU < 0.999) {
      for (const [name, bone] of rig.boneEntries) {
        const sq = rig.seatedQuats[name];
        const stq = rig.standingQuats[name];
        if (sq && stq) {
          bone.quaternion.copy(sq).slerp(stq, standU);
        }
      }
    } else {
      const src = standU >= 0.999 ? rig.standingQuats : rig.seatedQuats;
      for (const [name, bone] of rig.boneEntries) {
        const q = src[name];
        if (q) bone.quaternion.copy(q);
      }
    }

    // Override ONLY the Left Arm baseline for realistic smartphone reach / lift / ear-hold / putdown!
    // Right Arm remains on the keyboard/MacBook so working coworkers keep typing one-handed!
    const phoneInLeftArm = pa.subPhase !== "idle" && pa.subPhase !== "ringing";
    if (phoneInLeftArm) {
      const earMap = standU > 0.5 ? rig.standingPhoneEarQuats : rig.phoneEarQuats;
      const reachMap = standU > 0.5 ? rig.standingQuats : rig.phoneReachQuats;
      const smoothP = THREE.MathUtils.smoothstep(pa.progress, 0, 1);

      for (const armShort of ["LeftArm", "LeftForeArm", "LeftHand"] as const) {
        const bone = findBone(rig.bones, armShort);
        if (!bone) continue;
        const reachQ = reachMap[bone.name];
        const earQ = earMap[bone.name];
        if (!reachQ || !earQ) continue;

        if (pa.subPhase === "reaching") {
          bone.quaternion.slerp(reachQ, smoothP);
        } else if (pa.subPhase === "lifting") {
          bone.quaternion.copy(reachQ).slerp(earQ, smoothP);
        } else if (pa.subPhase === "on_call") {
          bone.quaternion.copy(earQ);
        } else if (pa.subPhase === "lowering") {
          bone.quaternion.copy(earQ).slerp(reachQ, smoothP);
        } else if (pa.subPhase === "returning") {
          _qBase.copy(bone.quaternion);
          bone.quaternion.copy(reachQ).slerp(_qBase, smoothP);
        }
      }
    }

    // Sync handheld smartphone visibility + active speaking voice-wave rings
    if (rig.handheldPhone) {
      const hp = rig.handheldPhone;
      hp.group.visible = pa.inHand;
      if (pa.inHand) {
        const atEar = pa.subPhase === "on_call";
        // Proximity sensor dims OLED slightly when held right against ear; brightens on lift/lower
        hp.screenMat.emissiveIntensity = atEar ? (callSpeaking ? 0.42 : 0.2) : 0.95;
        hp.screenRingMat.opacity = atEar ? (callSpeaking ? 0.5 : 0.25) : 0.92;

        const showWaves = atEar && callSpeaking;
        const animatePhoneWave = (mesh: THREE.Mesh, offset: number) => {
          if (!showWaves) {
            mesh.visible = false;
            return;
          }
          mesh.visible = true;
          const wp = (elapsed * 1.15 + offset) % 1;
          const sc = 0.85 + wp * 1.95;
          mesh.scale.set(sc, sc, 1);
          mesh.position.set(0, 0.046, -0.024 - wp * 0.065);
          (mesh.material as THREE.MeshBasicMaterial).opacity = (1 - wp) * 0.4;
        };
        animatePhoneWave(hp.wave1, 0);
        animatePhoneWave(hp.wave2, 0.5);
      }
    }

    const isLaptopSeat =
      seat.kind === "cafe-booth" ||
      seat.kind === "cafe-bistro" ||
      seat.kind === "conservatory-laptop";

    const target = targetPoseRef.current;
    target.spinePitch = 0;
    target.spineYaw = 0;
    target.spineRoll = 0;
    target.lArmPitch = 0;
    target.lArmYaw = 0;
    target.lArmRoll = 0;
    target.rArmPitch = 0;
    target.rArmYaw = 0;
    target.rArmRoll = 0;
    target.lForePitch = 0;
    target.lForeYaw = 0;
    target.rForePitch = 0;
    target.rForeYaw = 0;
    target.lHandPitch = 0;
    target.lHandYaw = 0;
    target.rHandPitch = 0;
    target.rHandYaw = 0;
    target.rRaise = 0;
    target.rCarry = 0;
    target.stretch = 0;
    target.facepalm = 0;
    target.thumbsUp = 0;
    target.headYaw = 0;
    target.headPitch = 0;
    target.headRoll = 0;

    const breath = Math.sin(t * (mood === "paused" ? 0.9 : 1.55)) * 0.017;

    // ---- STEP 2: COMPUTE UPPER-BODY & WALKING CHANNELS ----
    let typingIntensity = 0;
    let isWalking = l.phase === "walking_to" || l.phase === "walking_back";
    let isConversingStanding = l.phase === "conversing";

    if (isWalking) {
      const s = Math.sin(l.walkCycle);
      const c = Math.cos(l.walkCycle);
      target.spinePitch = 0.05 + Math.abs(s) * 0.025;
      target.spineYaw = -s * 0.11;
      target.spineRoll = c * 0.035;
      // Natural opposite arm swing with subtle elbow bend
      target.lArmPitch = -s * 0.34;
      target.rArmPitch = s * 0.34;
      target.lForePitch = -0.22 - Math.max(0, s) * 0.24;
      target.rForePitch = -0.22 - Math.max(0, -s) * 0.24;
      target.headYaw = Math.sin(t * 0.8) * 0.08;
      target.headPitch = 0.03;
      target.headRoll = -c * 0.02;
    } else if (isConversingStanding) {
      // Standing beside teammate's desk: relaxed asymmetric conversational posture & natural gestures!
      const gestureAccent = Math.sin(t * 2.15) * 0.5 + 0.5;
      target.spinePitch = 0.045 + breath;
      target.spineYaw = -0.05 + Math.sin(t * 0.65) * 0.06;
      target.spineRoll = Math.sin(t * 0.5) * 0.025;
      // Right arm gesturing casually at mid-chest/rib height
      target.rArmPitch = -0.22 - gestureAccent * 0.14;
      target.rArmYaw = 0.14 + Math.cos(t * 1.7) * 0.08;
      target.rArmRoll = -0.09;
      target.rForePitch = -0.78 - Math.sin(t * 2.7) * 0.18;
      target.rForeYaw = 0.26 + Math.sin(t * 2.0) * 0.14;
      target.rHandPitch = Math.sin(t * 3.2) * 0.14;
      // Left arm resting comfortably lower near waist with soft elbow bend (asymmetric & human)
      target.lArmPitch = -0.09 + Math.cos(t * 1.4) * 0.05;
      target.lArmYaw = -0.06;
      target.lArmRoll = 0.06;
      target.lForePitch = -0.34 + Math.cos(t * 1.9) * 0.09;
      target.lForeYaw = -0.18 + Math.cos(t * 1.5) * 0.06;
      target.lHandPitch = Math.cos(t * 2.4) * 0.08;
      // Looking slightly downward toward the seated teammate & nodding warmly
      target.headYaw = Math.sin(t * 0.85) * 0.11;
      target.headPitch = 0.16 + Math.sin(t * 2.4) * 0.055;
      target.headRoll = Math.sin(t * 1.0) * 0.045;
    } else if (l.phase === "brewing") {
      // At the espresso machine: leaning in, right hand at the machine, left hand on the counter.
      // While it pours, a look around the room; then the right hand reaches down for the cup.
      const lookAround =
        THREE.MathUtils.smoothstep(l.brewT, 1.6, 2.2) *
        (1 - THREE.MathUtils.smoothstep(l.brewT, 3.3, 3.9));
      const reachDown = THREE.MathUtils.smoothstep(l.brewT, 4.0, BREW_SECONDS);
      const tap = Math.max(0, Math.sin(t * 6)) * (1 - THREE.MathUtils.smoothstep(l.brewT, 1.2, 1.6));
      target.spinePitch = 0.16 + breath + reachDown * 0.05;
      target.spineYaw = (idHash % 2 ? 0.08 : -0.08) * lookAround;
      target.rArmPitch = -0.8 + reachDown * 0.12;
      target.rArmYaw = 0.06;
      target.rForePitch = -0.42 + reachDown * 0.22 + tap * 0.08;
      target.rForeYaw = 0.12;
      target.rHandPitch = 0.25;
      target.lArmPitch = -0.5;
      target.lArmYaw = -0.06;
      target.lForePitch = -0.5;
      target.lForeYaw = -0.18;
      target.lHandPitch = 0.2;
      target.headPitch = 0.3 * (1 - lookAround) + 0.04 * lookAround + reachDown * 0.12;
      target.headYaw = (idHash % 2 ? 0.7 : -0.7) * lookAround;
    } else if (l.phase === "standing_up" || l.phase === "sitting_down") {
      target.spinePitch = 0.14 * Math.sin(standU * Math.PI);
      target.headPitch = 0.05;
    } else if (incomingVisitorPos && mood !== "paused") {
      // Seated host receiving a visiting teammate standing beside their desk: turn warmly toward them!
      _vA.set(incomingVisitorPos[0] - l.posX, 0, incomingVisitorPos[1] - l.posZ);
      root.getWorldQuaternion(_charQuatInv).invert();
      _vA.applyQuaternion(_charQuatInv);
      const visYaw = THREE.MathUtils.clamp(Math.atan2(_vA.x, _vA.z), -0.95, 0.95);
      target.spinePitch = -0.02 + breath;
      target.spineYaw = visYaw * 0.42;
      target.headYaw = visYaw * 0.58 + Math.sin(t * 1.1) * 0.06;
      target.headPitch = -0.16 + Math.sin(t * 2.4) * 0.055; // looking slightly up at standing visitor + nodding
      target.headRoll = Math.sin(t * 0.85) * 0.04;
      // Expressive seated explaining gestures
      target.rArmPitch = -0.18;
      target.rForePitch = -0.34 + Math.sin(t * 2.9) * 0.14;
      target.rForeYaw = Math.sin(t * 2.1) * 0.12;
      target.rHandPitch = Math.sin(t * 3.4) * 0.15;
      target.lArmPitch = -0.12;
      target.lForePitch = -0.2 + Math.cos(t * 2.5) * 0.1;
    } else if (mood === "coding") {
      // Realistic multi-phase human desk work (phase-locked with keyboard keycaps via typingSync.ts):
      // focused touch-typing bursts -> reading & mouse/trackpad scroll -> brief reading beat -> next burst!
      const isMousePhase = !phoneActive && typingSample.workPhase === "mouse";
      const isReadPause = !phoneActive && typingSample.workPhase === "reading";
      const burst = typingSample.burst;
      typingIntensity = typingSample.active ? burst : 0;

      // Stepped natural reading dwell across dual Studio Displays (or focused center on laptop)
      const monitorDwell = isLaptopSeat
        ? Math.sin(t * 0.38) * 0.055
        : Math.tanh(Math.sin(t * 0.42) * 2.3) * 0.18;

      target.spinePitch = (isLaptopSeat ? 0.11 : 0.055) + breath + (isReadPause ? -0.025 : 0);
      target.spineYaw = isLaptopSeat ? Math.sin(t * 0.35) * 0.02 : monitorDwell * 0.18;

      if (isMousePhase) {
        // Right hand glides naturally over to mouse / trackpad while scrolling & reading output
        target.lArmPitch = -0.01;
        target.lForePitch = 0.02;
        target.rArmPitch = isLaptopSeat ? 0.01 : -0.03;
        target.rArmYaw = isLaptopSeat ? 0.04 : -0.14;
        target.rForePitch = 0.01 + Math.sin(t * 2.6) * 0.018;
        target.rForeYaw = isLaptopSeat ? 0.08 + Math.sin(t * 1.9) * 0.04 : -0.18 + Math.sin(t * 2.1) * 0.05;
        target.rHandPitch = Math.sin(t * 4.5) * 0.03;
      } else if (isReadPause) {
        // Brief contemplative reading beat with fingers resting lightly on home row
        target.lArmPitch = -0.01;
        target.rArmPitch = -0.01;
        target.lForePitch = 0.015;
        target.rForePitch = 0.015;
      } else {
        // Active touch-typing over keyboard with subtle forearm micro-lift & wrist traverse
        target.lArmPitch = -0.02;
        target.rArmPitch = -0.02;
        target.lForePitch = (Math.sin(t * 8.2) * 0.032 + Math.sin(t * 13.4) * 0.016) * burst;
        target.rForePitch = (Math.sin(t * 8.9 + 2.1) * 0.032 + Math.cos(t * 14.1) * 0.016) * burst;
        target.lForeYaw = Math.sin(t * 3.4) * 0.045 * burst;
        target.rForeYaw = Math.cos(t * 3.7) * 0.045 * burst;
        target.lHandPitch = (-0.04 + Math.sin(t * 16.4) * 0.065) * burst;
        target.rHandPitch = (-0.04 + Math.cos(t * 17.8) * 0.065) * burst;
        target.lHandYaw = Math.sin(t * 4.5) * 0.04 * burst;
        target.rHandYaw = Math.cos(t * 4.9) * 0.04 * burst;
      }

      // True human screen-locked gaze: eyes look directly into MacBook display (~29° down) or Studio Displays (~13° down)
      target.headYaw = monitorDwell;
      target.headPitch =
        (isLaptopSeat ? 0.5 : 0.21) +
        (isReadPause ? Math.sin(t * 2.1) * 0.038 : Math.sin(t * 1.1) * 0.024);
      target.headRoll = (isReadPause ? 0.045 : 0) + Math.sin(t * 0.48) * 0.024;
    } else if (mood === "thinking") {
      // Thoughtful screen-reading chin-rest pose: eyes stay focused on the screen while pondering!
      target.spinePitch = (isLaptopSeat ? 0.06 : 0.015) + breath;
      target.spineYaw = -0.03;
      target.spineRoll = 0.025;
      target.rArmPitch = -0.42;
      target.rArmYaw = 0.18;
      target.rArmRoll = -0.08;
      target.rForePitch = -1.12 + Math.sin(t * 0.9) * 0.03;
      target.rForeYaw = 0.42;
      target.rHandPitch = -0.2;
      target.lForePitch = 0.04 + Math.sin(t * 0.8) * 0.015;
      target.headYaw = Math.sin(t * 0.36) * (isLaptopSeat ? 0.08 : 0.14);
      target.headPitch = (isLaptopSeat ? 0.44 : 0.17) + Math.sin(t * 0.85) * 0.035;
      target.headRoll = 0.075 + Math.sin(t * 0.55) * 0.03;
    } else if (mood === "waiting") {
      // Sits upright, looks toward aisle; raises the right hand to wave as the camera comes within
      // 6.5m (fully by 5m). Not while selected: the focus camera sits over the right shoulder, where
      // the raised hand would block the view of the screen. Not while the phone rings or is in use.
      target.spinePitch = (isLaptopSeat ? 0.02 : -0.01) + breath;
      target.spineYaw = 0.08;
      target.lArmPitch = isLaptopSeat ? -0.14 : -0.1;
      target.lForePitch = isLaptopSeat ? -0.16 : -0.05;

      const raise = selected || phoneActive ? 0 : THREE.MathUtils.smoothstep(6.5 - dist, 0, 1.5);
      target.rRaise = raise;
      // Right hand lifted off the keys while lowered; the raised pose itself is `rig.raisedHand`
      target.rArmPitch = -0.16 * (1 - raise);
      target.rArmRoll = -0.1 * (1 - raise);
      target.rForePitch = -0.3 * (1 - raise);
      target.rForeYaw = 0.05 * (1 - raise);

      target.headYaw = 0.14 + Math.sin(t * 0.65) * 0.12;
      target.headPitch = THREE.MathUtils.lerp(isLaptopSeat ? 0.32 : 0.1, 0.02, raise) + Math.sin(t * 1.1) * 0.025;
      target.headRoll = -0.04 * raise;
    } else if (mood === "stuck") {
      target.spinePitch = (isLaptopSeat ? 0.1 : 0.055) + breath * 1.25;
      target.spineRoll = -0.03;
      target.lArmPitch = -0.56;
      target.lArmYaw = -0.14;
      target.lArmRoll = 0.24;
      target.lForePitch = -1.2 + Math.sin(t * 1.6) * 0.035;
      target.lForeYaw = -0.46;
      target.lHandPitch = -0.2;
      target.rArmRoll = -0.1;
      target.rForePitch = -0.06 + Math.sin(t * 2.2) * 0.025;
      target.headYaw = Math.sin(t * 2.0) * 0.1;
      target.headPitch = (isLaptopSeat ? 0.45 : 0.2) + Math.sin(t * 1.4) * 0.025;
      target.headRoll = -0.08 + Math.sin(t * 2.0) * 0.025;
    } else if (mood === "peer") {
      // Seated async handoff/chat at desk: use the exact same typing gate as the keyboard/MacBook
      // so idle coworkers in an active handoff read calmly with resting hands instead of ghost-typing.
      // (Face-to-face gestures happen in `isConversingStanding` & `incomingVisitorPos` once a visitor arrives.)
      const canTypePeer = isCoworkerActivelyTyping(
        coworker,
        Boolean(incomingVisitorPos) || Boolean(visitTarget) || l.phase !== "seated"
      );
      const msgBurst = canTypePeer ? typingSample.burst : 0;
      typingIntensity = canTypePeer && typingSample.active ? msgBurst : 0;
      target.spinePitch = (isLaptopSeat ? 0.1 : 0.05) + breath;
      target.spineYaw = Math.sin(t * 0.55) * 0.035;
      if (canTypePeer && typingSample.active) {
        target.lArmPitch = -0.02;
        target.rArmPitch = -0.02;
        target.lForePitch = (Math.sin(t * 8.6) * 0.03 + Math.sin(t * 14.0) * 0.015) * msgBurst;
        target.rForePitch = (Math.sin(t * 9.1 + 1.8) * 0.03 + Math.cos(t * 14.4) * 0.015) * msgBurst;
        target.lForeYaw = Math.sin(t * 3.8) * 0.04 * msgBurst;
        target.rForeYaw = Math.cos(t * 4.0) * 0.04 * msgBurst;
        target.lHandPitch = (-0.035 + Math.sin(t * 16.2) * 0.06) * msgBurst;
        target.rHandPitch = (-0.035 + Math.cos(t * 17.5) * 0.06) * msgBurst;
      } else {
        target.lForePitch = 0.02 + Math.sin(t * 0.8) * 0.012;
        target.rForePitch = 0.02 + Math.cos(t * 0.8) * 0.012;
      }
      target.headYaw = Math.sin(t * 0.5) * (isLaptopSeat ? 0.06 : 0.14);
      target.headPitch = (isLaptopSeat ? 0.48 : 0.2) + Math.sin(t * 1.4) * 0.03;
      target.headRoll = Math.sin(t * 0.7) * 0.03;
    } else if (mood === "paused") {
      target.spinePitch = -0.02 + breath;
      target.lForePitch = 0.05;
      target.rForePitch = 0.05;
      target.headPitch = 0.34 + breath * 0.8;
      target.headYaw = 0.04;
      target.headRoll = 0.06;
    } else {
      // Relaxed idle at workstation: still oriented naturally toward laptop/monitors (never ceiling-staring!)
      target.spinePitch = (isLaptopSeat ? 0.04 : -0.02) + breath * 1.1;
      target.spineYaw = Math.sin(t * 0.35) * 0.04;
      target.lForePitch = 0.03 + Math.sin(t * 0.7) * 0.015;
      target.rForePitch = 0.03 + Math.cos(t * 0.7) * 0.015;
      target.headYaw = Math.sin(t * 0.28) * 0.16;
      target.headPitch = (isLaptopSeat ? 0.36 : 0.13) + Math.sin(t * 0.45) * 0.025;
      target.headRoll = Math.sin(t * 0.25) * 0.028;
    }

    // Carrying the coffee back: the right arm holds `rig.carryMug` instead of swinging or gesturing
    if (l.cupInHand) {
      target.rCarry = 1;
      target.rArmPitch = 0;
      target.rArmYaw = 0;
      target.rArmRoll = 0;
      target.rForePitch = 0;
      target.rForeYaw = 0;
      target.rHandPitch = 0;
      target.rHandYaw = 0;
    }

    // End-of-turn reaction, unless the phone has the coworker's attention
    const reacting = phoneActive ? null : reactionRef.current.kind;
    const rt = reactionRef.current.t;
    if (reacting === "stretch") {
      // Arms up over 0.8 s with a slow side-to-side lean, down over the last 0.8 s
      const dur = REACTION_SECONDS.stretch;
      const w = THREE.MathUtils.smoothstep(rt, 0, 0.8) * (1 - THREE.MathUtils.smoothstep(rt, dur - 0.8, dur));
      target.stretch = w;
      target.lArmPitch = target.lArmYaw = target.lArmRoll = 0;
      target.rArmPitch = target.rArmYaw = target.rArmRoll = 0;
      target.lForePitch = target.lForeYaw = target.rForePitch = target.rForeYaw = 0;
      target.lHandPitch = target.lHandYaw = target.rHandPitch = target.rHandYaw = 0;
      target.spinePitch = THREE.MathUtils.lerp(target.spinePitch, -0.12, w);
      target.spineRoll = Math.sin(rt * 2.4) * 0.08 * w;
      target.headPitch = THREE.MathUtils.lerp(target.headPitch, -0.3, w);
      target.headYaw *= 1 - w;
    } else if (reacting === "thumbsUp") {
      // Thumb up over 0.35 s with a small forward nudge and a nod, down over the last 0.45 s
      const dur = REACTION_SECONDS.thumbsUp;
      const w = THREE.MathUtils.smoothstep(rt, 0, 0.35) * (1 - THREE.MathUtils.smoothstep(rt, dur - 0.45, dur));
      const nudge = rt > 0.4 && rt < 1.1 ? Math.max(0, Math.sin((rt - 0.4) * 9)) : 0;
      target.thumbsUp = w;
      target.rArmPitch = target.rArmYaw = target.rArmRoll = 0;
      target.rForePitch = -nudge * 0.12;
      target.rForeYaw = target.rHandPitch = target.rHandYaw = 0;
      target.headPitch -= (0.05 + nudge * 0.05) * w;
    } else if (reacting === "facepalm") {
      // Palm to the forehead over 0.4 s, head bowed into it with a small slow shake
      const dur = REACTION_SECONDS.facepalm;
      const w = THREE.MathUtils.smoothstep(rt, 0, 0.4) * (1 - THREE.MathUtils.smoothstep(rt, dur - 0.5, dur));
      target.facepalm = w;
      target.lArmPitch = target.lArmYaw = target.lArmRoll = 0;
      target.lForePitch = target.lForeYaw = target.lHandPitch = target.lHandYaw = 0;
      target.spinePitch = THREE.MathUtils.lerp(target.spinePitch, 0.1, w);
      target.headPitch = THREE.MathUtils.lerp(target.headPitch, 0.3, w);
      target.headYaw = Math.sin(rt * 4) * 0.06 * w;
      target.headRoll = THREE.MathUtils.lerp(target.headRoll, -0.06, w);
    }

    // Overlay realistic phone call reactions:
    // - While ringing/reaching: glance down-left toward the vibrating desk phone!
    // - While on call: natural head tilt toward left ear, conversational speaking/listening nods,
    //   and KEEP RIGHT HAND TYPING whenever the coworker is actively working/coding!
    if (pa.subPhase === "ringing" || pa.subPhase === "reaching") {
      target.headYaw = 0.32 + Math.sin(t * 2.2) * 0.04;
      target.headPitch = 0.24;
      target.headRoll = 0.07;
      target.spineYaw = 0.08;
      if (pa.subPhase === "reaching") {
        target.lArmPitch = 0;
        target.lArmYaw = 0;
        target.lArmRoll = 0;
        target.lForePitch = 0;
        target.lForeYaw = 0;
        target.lHandPitch = 0;
        target.lHandYaw = 0;
      }
    } else if (pa.subPhase === "lifting" || pa.subPhase === "on_call" || pa.subPhase === "lowering" || pa.subPhase === "returning") {
      const liftArc =
        pa.subPhase === "lifting" || pa.subPhase === "lowering"
          ? Math.sin(pa.progress * Math.PI)
          : 0;
      // Smooth outward curve during lift/lower so hand never clips shoulder/chest
      target.lArmPitch = pa.subPhase === "on_call" ? Math.sin(t * 1.45) * 0.014 : -0.06 * liftArc;
      target.lArmYaw = 0;
      target.lArmRoll = pa.subPhase === "on_call" ? 0.01 * Math.sin(t * 1.2) : 0.16 * liftArc;
      target.lForePitch = pa.subPhase === "on_call" ? (callSpeaking ? Math.sin(t * 3.8) * 0.018 : 0) : 0;
      target.lForeYaw = 0;
      target.lHandPitch = 0;
      target.lHandYaw = 0;

      if (pa.subPhase === "on_call") {
        // Warm, engaged phone posture: subtle head tilt toward phone, keeping eyes on screen if multitasking
        const nodAmp = callSpeaking ? 0.052 : 0.028;
        const nodFreq = callSpeaking ? 4.3 : 1.85;
        target.headRoll = 0.095 + Math.sin(t * 1.3) * 0.025;
        const baseCallPitch =
          typingIntensity > 0.05
            ? isLaptopSeat
              ? 0.42
              : 0.18
            : isLaptopSeat
              ? 0.22
              : 0.06;
        target.headPitch = baseCallPitch + Math.sin(t * nodFreq) * nodAmp;
        target.headYaw =
          typingIntensity > 0.05
            ? Math.sin(t * 0.65) * 0.12
            : 0.12 + Math.sin(t * 0.85) * 0.12;
        target.spinePitch = (typingIntensity > 0.05 ? (isLaptopSeat ? 0.08 : 0.045) : 0.01) + breath;
        target.spineRoll = 0.035;

        // If NOT actively coding, let the free right hand make subtle relaxed talking gestures!
        if (typingIntensity <= 0.05 && !isWalking) {
          target.rArmPitch = -0.1 + (callSpeaking ? Math.sin(t * 2.2) * 0.05 : 0);
          target.rForePitch = -0.24 + (callSpeaking ? Math.sin(t * 3.1) * 0.12 : Math.sin(t * 1.1) * 0.02);
          target.rForeYaw = callSpeaking ? Math.cos(t * 2.4) * 0.1 : 0;
          target.rHandPitch = callSpeaking ? Math.sin(t * 3.8) * 0.12 : 0;
        }
      } else if (pa.subPhase === "lowering") {
        target.headYaw = 0.24 * pa.progress;
        target.headPitch = 0.18 * pa.progress;
        target.headRoll = 0.09 * (1 - pa.progress);
      }
    }

    // Proximity Glance ONLY for coworkers actively waiting for a person ("Needs you") so
    // focused coding/thinking coworkers never yank their gaze up off their laptop/monitors!
    const headBone = findBone(rig.bones, "Head");
    const glanceDist = 3.4;
    if (
      headBone &&
      mood === "waiting" &&
      !isWalking &&
      !isConversingStanding &&
      l.phase !== "brewing" &&
      !incomingVisitorPos &&
      !phoneActive &&
      dist < glanceDist &&
      dist > 0.35
    ) {
      headBone.getWorldPosition(_headWorld);
      _toCam.subVectors(camera.position, _headWorld);
      root.getWorldQuaternion(_charQuatInv).invert();
      _toCam.applyQuaternion(_charQuatInv);
      const camYaw = Math.atan2(_toCam.x, _toCam.z);
      const clampedYaw = THREE.MathUtils.clamp(camYaw * 0.58, -0.68, 0.68);
      const camPitch = THREE.MathUtils.clamp(-_toCam.y * 0.18, -0.14, 0.14);
      const weight = THREE.MathUtils.smoothstep(glanceDist - dist, 0, 1.5) * (selected ? 0.32 : 0.82);
      target.headYaw = THREE.MathUtils.lerp(target.headYaw, clampedYaw, weight);
      target.headPitch = THREE.MathUtils.lerp(target.headPitch, camPitch, weight);
    }

    // Smoothly blend all pose channels
    const cur = poseRef.current;
    const damp = Math.min(1, dt * 6.0);
    cur.spinePitch = THREE.MathUtils.lerp(cur.spinePitch, target.spinePitch, damp);
    cur.spineYaw = THREE.MathUtils.lerp(cur.spineYaw, target.spineYaw, damp);
    cur.spineRoll = THREE.MathUtils.lerp(cur.spineRoll, target.spineRoll, damp);
    cur.lArmPitch = THREE.MathUtils.lerp(cur.lArmPitch, target.lArmPitch, damp);
    cur.lArmYaw = THREE.MathUtils.lerp(cur.lArmYaw, target.lArmYaw, damp);
    cur.lArmRoll = THREE.MathUtils.lerp(cur.lArmRoll, target.lArmRoll, damp);
    cur.rArmPitch = THREE.MathUtils.lerp(cur.rArmPitch, target.rArmPitch, damp);
    cur.rArmYaw = THREE.MathUtils.lerp(cur.rArmYaw, target.rArmYaw, damp);
    cur.rArmRoll = THREE.MathUtils.lerp(cur.rArmRoll, target.rArmRoll, damp);
    cur.lForePitch = THREE.MathUtils.lerp(cur.lForePitch, target.lForePitch, damp * 1.45);
    cur.lForeYaw = THREE.MathUtils.lerp(cur.lForeYaw, target.lForeYaw, damp * 1.45);
    cur.rForePitch = THREE.MathUtils.lerp(cur.rForePitch, target.rForePitch, damp * 1.45);
    cur.rForeYaw = THREE.MathUtils.lerp(cur.rForeYaw, target.rForeYaw, damp * 1.45);
    cur.lHandPitch = THREE.MathUtils.lerp(cur.lHandPitch, target.lHandPitch, damp * 1.7);
    cur.lHandYaw = THREE.MathUtils.lerp(cur.lHandYaw, target.lHandYaw, damp * 1.7);
    cur.rHandPitch = THREE.MathUtils.lerp(cur.rHandPitch, target.rHandPitch, damp * 1.7);
    cur.rHandYaw = THREE.MathUtils.lerp(cur.rHandYaw, target.rHandYaw, damp * 1.7);
    // Slower than the other channels so lifting the arm to wave takes about half a second
    cur.rRaise = THREE.MathUtils.lerp(cur.rRaise, target.rRaise, Math.min(1, dt * 3.3));
    cur.rCarry = THREE.MathUtils.lerp(cur.rCarry, target.rCarry, Math.min(1, dt * 4));
    cur.stretch = THREE.MathUtils.lerp(cur.stretch, target.stretch, Math.min(1, dt * 10));
    cur.facepalm = THREE.MathUtils.lerp(cur.facepalm, target.facepalm, Math.min(1, dt * 10));
    cur.thumbsUp = THREE.MathUtils.lerp(cur.thumbsUp, target.thumbsUp, Math.min(1, dt * 10));
    cur.headYaw = THREE.MathUtils.lerp(cur.headYaw, target.headYaw, damp);
    cur.headPitch = THREE.MathUtils.lerp(cur.headPitch, target.headPitch, damp);
    cur.headRoll = THREE.MathUtils.lerp(cur.headRoll, target.headRoll, damp);

    // Apply character-local Euler deltas cleanly on top of blended (seated <-> standing) baseline
    rig.wrapper.updateMatrixWorld(true);
    rig.wrapper.getWorldQuaternion(_wrapperQ);
    _wrapperQInv.copy(_wrapperQ).invert();

    const applyCharDelta = (shortName: string, pitchX: number, yawY: number, rollZ: number) => {
      const bone = findBone(rig.bones, shortName);
      if (!bone || !bone.parent) return;
      _qBase.copy(bone.quaternion);
      bone.parent.getWorldQuaternion(_parentQ);
      _parentInWrapper.copy(_wrapperQInv).multiply(_parentQ);
      _parentInWrapperInv.copy(_parentInWrapper).invert();

      _euler.set(pitchX, yawY, rollZ, "YXZ");
      _qCharDelta.setFromEuler(_euler);
      _qLocalDelta.copy(_parentInWrapperInv).multiply(_qCharDelta).multiply(_parentInWrapper);

      bone.quaternion.copy(_qLocalDelta).multiply(_qBase);
      bone.updateWorldMatrix(true, false);
    };

    // Apply bipedal walking legs when in walking_to / walking_back!
    if (isWalking) {
      const strideS = Math.sin(l.walkCycle);
      const strideC = Math.cos(l.walkCycle);
      const lHip = -strideS * 0.44;
      const rHip = strideS * 0.44;
      const lKnee = Math.max(0, strideC) * 0.66 + 0.06;
      const rKnee = Math.max(0, -strideC) * 0.66 + 0.06;
      const lAnkle = -lHip * 0.35 - lKnee * 0.25;
      const rAnkle = -rHip * 0.35 - rKnee * 0.25;

      applyCharDelta("Hips", 0, strideS * 0.07, strideC * 0.035);
      applyCharDelta("LeftUpLeg", lHip, 0, 0);
      applyCharDelta("RightUpLeg", rHip, 0, 0);
      applyCharDelta("LeftLeg", lKnee, 0, 0);
      applyCharDelta("RightLeg", rKnee, 0, 0);
      applyCharDelta("LeftFoot", lAnkle, 0, 0);
      applyCharDelta("RightFoot", rAnkle, 0, 0);
    } else if (isConversingStanding || l.phase === "brewing") {
      // Subtle natural standing weight shift while chatting or waiting on the espresso machine
      const sway = Math.sin(t * 0.55) * 0.035;
      applyCharDelta("Hips", 0, Math.sin(t * 0.4) * 0.04, sway);
    }

    applyCharDelta("Spine1", cur.spinePitch * 0.55, cur.spineYaw * 0.45, cur.spineRoll * 0.5);
    applyCharDelta("Spine2", cur.spinePitch * 0.45, cur.spineYaw * 0.55, cur.spineRoll * 0.5);

    // Eased so the arm starts and ends its lift gently
    const raiseW = THREE.MathUtils.smoothstep(cur.rRaise, 0, 1);
    if (raiseW > 0.001) {
      for (const [bone, q] of rig.raisedHand) bone.quaternion.slerp(q, raiseW);
    }
    const carryW = THREE.MathUtils.smoothstep(cur.rCarry, 0, 1);
    if (carryW > 0.001) {
      for (const [bone, q] of rig.carryMug) bone.quaternion.slerp(q, carryW);
    }
    // The mug, drawn only during a run, shows once the hand is on its way from the machine
    if (rig.mugAnchor) rig.mugAnchor.visible = carryW > 0.3;
    const stretchW = cur.stretch;
    if (stretchW > 0.001) {
      for (const [bone, q] of rig.stretchArms) bone.quaternion.slerp(q, stretchW);
    }
    if (cur.facepalm > 0.001) {
      for (const [bone, q] of rig.facepalmArm) bone.quaternion.slerp(q, cur.facepalm);
    }
    if (cur.thumbsUp > 0.001) {
      for (const [bone, q] of rig.thumbsUpArm) bone.quaternion.slerp(q, cur.thumbsUp);
    }
    // Wave: the upright forearm swings side to side about the elbow (character-forward axis),
    // and the hand trails it slightly.
    const waveRoll = Math.sin(t * 8.5) * 0.24 * raiseW;
    const waveHandRoll = Math.sin(t * 8.5 - 0.9) * 0.16 * raiseW;

    applyCharDelta("LeftArm", cur.lArmPitch, cur.lArmYaw, cur.lArmRoll);
    applyCharDelta("RightArm", cur.rArmPitch, cur.rArmYaw, cur.rArmRoll);

    applyCharDelta("LeftForeArm", cur.lForePitch, cur.lForeYaw, 0);
    applyCharDelta("RightForeArm", cur.rForePitch, cur.rForeYaw, waveRoll);

    applyCharDelta("LeftHand", cur.lHandPitch, cur.lHandYaw, 0);
    applyCharDelta("RightHand", cur.rHandPitch, cur.rHandYaw, waveHandRoll);

    applyCharDelta("Neck", cur.headPitch * 0.42, cur.headYaw * 0.42, cur.headRoll * 0.4);
    applyCharDelta("Head", cur.headPitch * 0.58, cur.headYaw * 0.58, cur.headRoll * 0.6);

    // ---- STEP 3: ARTICULATED 10-FINGER TOUCH-TYPING, PHONE GRIP & EXPRESSIVE HAND POSE ----
    if (rig.fingers.hasFingers) {
      const animateHandFingers = (
        handSide: Record<FingerName, FingerJointHandle[]>,
        isLeftHand: boolean,
        sideSeed: number,
        rate: number
      ) => {
        const strokeIdx = Math.floor(t * rate + sideSeed);
        const strokePhase = (t * rate + sideSeed) % 1;
        // Strike envelope: fast crisp downward key press + smooth finger lift
        const strike = Math.max(0, Math.sin(Math.min(1, strokePhase * 1.9) * Math.PI));
        // Deterministic per-stroke active finger (weighted realistically toward Index/Middle/Ring/Thumb)
        const pattern: FingerName[] = ["Index", "Middle", "Ring", "Index", "Thumb", "Middle", "Pinky", "Index", "Ring", "Middle"];
        const activeFinger = pattern[(strokeIdx * 3 + (idHash % 7)) % pattern.length];

        const grippingPhone =
          isLeftHand &&
          (pa.subPhase === "lifting" || pa.subPhase === "on_call" || pa.subPhase === "lowering");
        const grippingMug = !isLeftHand && carryW > 0.3;
        const reachingPhone = isLeftHand && (pa.subPhase === "reaching" || pa.subPhase === "returning");

        for (let fi = 0; fi < FINGER_NAMES.length; fi++) {
          const fname = FINGER_NAMES[fi];
          const chain = handSide[fname];
          if (!chain.length) continue;

          let curl0 = 0.16; // knuckle (proximal)
          let curl1 = 0.22; // middle phalanx
          let curl2 = 0.14; // fingertip (distal)

          if (grippingPhone || grippingMug) {
            // Realistic firm wrap around the titanium smartphone chassis (or the mug)!
            if (fname === "Thumb") {
              curl0 = 0.34;
              curl1 = 0.42;
              curl2 = 0.22;
            } else {
              curl0 = 0.56 + (fi === 4 ? 0.08 : 0);
              curl1 = 0.72;
              curl2 = 0.48;
            }
          } else if (reachingPhone) {
            // Open C-shaped grasping hand approaching or releasing desk phone
            curl0 = 0.22;
            curl1 = 0.26;
            curl2 = 0.14;
          } else if (typingIntensity > 0.05 && standU < 0.1) {
            // Arched touch-typing hand resting cleanly over keycaps (Right hand keeps typing while Left holds phone!)
            const isThumb = fname === "Thumb";
            const isStriking = fname === activeFinger;
            const strikeBoost = isStriking ? strike * typingIntensity : 0;
            const hoverLift = !isStriking && !isThumb ? -0.04 * typingIntensity * Math.sin(t * 6.5 + fi) : 0;

            if (isThumb) {
              // Thumb hovers gently over Spacebar, pressing cleanly when triggered
              curl0 = 0.12 + strikeBoost * 0.24;
              curl1 = 0.16 + strikeBoost * 0.28;
              curl2 = 0.1 + strikeBoost * 0.16;
            } else {
              // Natural touch-typing arch + crisp individual finger dip down onto the keycap!
              curl0 = 0.24 + strikeBoost * 0.42 + hoverLift;
              curl1 = 0.42 + strikeBoost * 0.28;
              curl2 = 0.24 + strikeBoost * 0.18;
            }
          } else if (isConversingStanding || incomingVisitorPos || mood === "peer" || (pa.subPhase === "on_call" && callSpeaking)) {
            // Expressive open gesturing hand while talking
            const wave = Math.sin(t * 2.4 + fi * 0.5 + sideSeed) * 0.12;
            curl0 = 0.2 + wave;
            curl1 = 0.28 + wave * 0.8;
            curl2 = 0.18 + wave * 0.5;
          } else if (isWalking) {
            // Natural relaxed walking hand curve
            curl0 = 0.3;
            curl1 = 0.38;
            curl2 = 0.24;
          }

          const isThumb = fname === "Thumb";
          if (!isLeftHand && cur.thumbsUp > 0.001) {
            // Thumbs-up: fingers in a fist, thumb straight
            curl0 = THREE.MathUtils.lerp(curl0, isThumb ? 0 : 1.0, cur.thumbsUp);
            curl1 = THREE.MathUtils.lerp(curl1, isThumb ? 0 : 1.25, cur.thumbsUp);
            curl2 = THREE.MathUtils.lerp(curl2, isThumb ? 0 : 0.85, cur.thumbsUp);
          } else if (!isLeftHand && raiseW > 0.001) {
            // Raised waving hand: fingers nearly straight, thumb relaxed
            curl0 = THREE.MathUtils.lerp(curl0, isThumb ? 0.12 : 0.04, raiseW);
            curl1 = THREE.MathUtils.lerp(curl1, isThumb ? 0.1 : 0.06, raiseW);
            curl2 = THREE.MathUtils.lerp(curl2, isThumb ? 0.05 : 0.04, raiseW);
          }
          if (stretchW > 0.001) {
            // Stretching: fingers straight up
            curl0 = THREE.MathUtils.lerp(curl0, isThumb ? 0.12 : 0.04, stretchW);
            curl1 = THREE.MathUtils.lerp(curl1, isThumb ? 0.1 : 0.06, stretchW);
            curl2 = THREE.MathUtils.lerp(curl2, isThumb ? 0.05 : 0.04, stretchW);
          }

          for (const joint of chain) {
            const angle = joint.segment === 0 ? curl0 : joint.segment === 1 ? curl1 : curl2;
            _axisTmp.copy(joint.flexAxis);
            _qFingerDelta.setFromAxisAngle(_axisTmp, angle);
            joint.bone.quaternion.multiply(_qFingerDelta);
          }
        }
      };

      animateHandFingers(rig.fingers.left, true, 0.0, TYPING_RATE_LEFT);
      animateHandFingers(rig.fingers.right, false, TYPING_RIGHT_OFFSET, TYPING_RATE_RIGHT);
    }
  });

  const isStanding = locoState !== "seated";
  const isOnPhoneCall = callPhase !== "idle" || phoneInHand;
  const badgeLabelOverride =
    callPhase === "ringing"
      ? "Ringing…"
      : callPhase === "connected"
        ? mood === "coding"
          ? "On call · Typing"
          : callSpeaking
            ? "Speaking on call"
            : "On call"
        : callPhase === "hanging_up"
          ? "Hanging up…"
          : locoState === "walking_to" || locoState === "standing_up"
            ? visitTargetName
              ? `Walking to ${visitTargetName}`
              : coffeeRun
                ? "Getting coffee"
                : "Heading over"
            : locoState === "brewing"
              ? "Making coffee"
              : locoState === "conversing"
                ? visitTargetName
                  ? `Talking with ${visitTargetName}`
                  : "Chatting"
                : locoState === "walking_back" || locoState === "sitting_down"
                  ? "Heading back"
                  : undefined;

  const ringColor =
    isOnPhoneCall
      ? "#6ef0aa"
      : locoState === "conversing" || locoState === "walking_to"
        ? "#99c693"
        : mood === "stuck"
          ? "#ea8876"
          : mood === "waiting"
            ? "#f0c95c"
            : selected
              ? "#99c693"
              : "#e8d8b4";
  const showRing =
    hovered ||
    selected ||
    isOnPhoneCall ||
    mood === "waiting" ||
    mood === "stuck" ||
    locoState === "conversing" ||
    locoState === "walking_to";

  return (
    <>
      <group
        ref={rootGroupRef}
        name={`coworker:${coworker.id}`}
        position={[homeXZ[0], 0, homeXZ[1]]}
        rotation={[0, homeYaw, 0]}
        onClick={(e) => {
          e.stopPropagation();
          onSelect(coworker.id);
        }}
        onPointerOver={(e) => {
          e.stopPropagation();
          setHovered(true);
          document.body.style.cursor = "pointer";
        }}
        onPointerOut={() => {
          setHovered(false);
          document.body.style.cursor = "";
        }}
      >
        {rig ? (
          <primitive object={rig.wrapper} />
        ) : (
          <FallbackEditorialBust coworker={coworker} accentHex={seat.accentHex} />
        )}
        {rig?.mugAnchor &&
          coffeeRun &&
          createPortal(
            <StudioCoffeeMug position={[0, 0, 0]} accentHex={seat.accentHex} coaster={false} />,
            rig.mugAnchor
          )}

        {/* Generous invisible click capsule around coworker */}
        <mesh position={[0, isStanding ? 1.05 : 0.95, 0]} visible={false}>
          <cylinderGeometry args={[0.38, 0.38, 1.5, 10]} />
          <meshBasicMaterial transparent opacity={0} />
        </mesh>

        {/* Subtle warm floor halo ring when hovered, selected, walking/conversing, waiting, or stuck */}
        {showRing && (
          <mesh position={[0, 0.012, 0]} rotation={[-Math.PI / 2, 0, 0]}>
            <ringGeometry args={[0.42, 0.475, 36]} />
            <meshBasicMaterial
              color={ringColor}
              transparent
              opacity={selected || mood === "stuck" || locoState === "conversing" ? 0.65 : 0.46}
              depthWrite={false}
            />
          </mesh>
        )}

        {/* Crisp GPU-billboarded editorial expression micro-badge */}
        <ExpressionBadge
          name={coworker.name}
          mood={
            coffeeRun ? "idle" : locoState === "conversing" || locoState === "walking_to" ? "peer" : mood
          }
          hovered={hovered}
          selected={selected}
          phase={animPhase}
          standing={isStanding}
          labelOverride={badgeLabelOverride}
          onCall={isOnPhoneCall}
        />
      </group>
      {/* The cup filling on the drip tray; the hand takes it when brewing ends */}
      {locoState === "brewing" && (
        <StudioCoffeeMug position={ESPRESSO_CUP_POS} accentHex={seat.accentHex} coaster={false} />
      )}
    </>
  );
};
