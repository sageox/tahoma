import * as THREE from "three";
import { mergeGeometries } from "three/examples/jsm/utils/BufferGeometryUtils.js";

const sphere = new THREE.SphereGeometry(1, 12, 8);
const face = new THREE.SphereGeometry(1, 22, 16);
const detail = new THREE.SphereGeometry(1, 8, 6);
const limb = new THREE.CapsuleGeometry(1, 3, 3, 10);
const glasses = new THREE.TorusGeometry(1, 0.09, 5, 20);

// A built-in rig for installations without avatar files. The same joints drive
// walking, typing, calls and reactions as on a loaded character. Each piece has
// one rigid bone influence, so the whole character takes one draw call.
export function buildStudioAvatar(seed: number) {
  const bones: THREE.Bone[] = [];
  const parts: THREE.BufferGeometry[] = [];
  function joint(parent: THREE.Bone | null, name: string, x: number, y: number, z = 0) {
    const bone = new THREE.Bone();
    bone.name = name;
    bone.position.set(x, y, z);
    parent?.add(bone);
    bones.push(bone);
    return bone;
  }

  function part(
    bone: THREE.Bone, shape: THREE.BufferGeometry, color: string,
    position: THREE.Vector3Tuple, scale: THREE.Vector3Tuple, tilt = 0
  ) {
    const origin = bone.getWorldPosition(new THREE.Vector3());
    const geometry = shape.clone().scale(...scale).rotateZ(tilt)
      .translate(origin.x + position[0], origin.y + position[1], origin.z + position[2]);
    const count = geometry.attributes.position.count;
    const colors = new THREE.Float32BufferAttribute(new Float32Array(count * 3), 3);
    const indices = new THREE.Uint16BufferAttribute(new Uint16Array(count * 4), 4);
    const weights = new THREE.Float32BufferAttribute(new Float32Array(count * 4), 4);
    const tint = new THREE.Color(color);
    const index = bones.indexOf(bone);
    for (let i = 0; i < count; i++) {
      colors.setXYZ(i, tint.r, tint.g, tint.b);
      indices.setX(i, index);
      weights.setX(i, 1);
    }
    geometry.setAttribute("color", colors);
    geometry.setAttribute("skinIndex", indices);
    geometry.setAttribute("skinWeight", weights);
    parts.push(geometry);
  }

  const jumper = ["#408478", "#c25c38", "#5277ac", "#bc8234", "#716299", "#be6173"][seed % 6];
  const skin = ["#f2bd91", "#ba7452", "#8b503a", "#de9563", "#f6c5a6"][(seed >>> 8) % 5];
  const hair = ["#37211d", "#24202b", "#9a4527", "#d19852", "#514036"][(seed >>> 16) % 5];
  const trousers = "#303d52";
  const ink = "#201923";

  const hips = joint(null, "Hips", 0, 0.82);
  const spine = joint(hips, "Spine", 0, 0.06);
  const waist = joint(spine, "Spine1", 0, 0.13);
  const chest = joint(waist, "Spine2", 0, 0.19);
  const neck = joint(chest, "Neck", 0, 0.09);
  const head = joint(neck, "Head", 0, 0.18);
  part(hips, sphere, trousers, [0, 0, 0], [0.175, 0.09, 0.125]);
  part(waist, limb, jumper, [0, 0.035, 0], [0.19, 0.092, 0.134]);
  part(chest, sphere, jumper, [0, -0.016, 0], [0.222, 0.103, 0.137]);
  part(neck, limb, skin, [0, 0, 0], [0.079, 0.046, 0.079]);
  part(head, face, skin, [0, 0, 0.008], [0.167, 0.184, 0.163]);
  part(head, face, hair, [0, 0.047, -0.046], [0.18, 0.186, 0.153]);
  part(head, face, hair, [0, 0.144, 0.051], [0.182, 0.089, 0.122], 0.22);
  part(head, sphere, hair, [-0.095, 0.105, 0.095], [0.08, 0.05, 0.067], 0.46);
  part(head, sphere, hair, [0.125, 0.099, 0.063], [0.053, 0.075, 0.083], 0.52);
  if (seed & 8) part(head, face, hair, [0, 0.14, -0.167], [0.104, 0.104, 0.105]);
  part(head, detail, skin, [0, -0.029, 0.17], [0.023, 0.018, 0.019]);
  part(head, detail, "#843f35", [0, -0.079, 0.155], [0.027, 0.006, 0.006]);
  if (seed & 16) part(head, detail, ink, [0, 0.005, 0.18], [0.026, 0.005, 0.005]);

  for (const sign of [-1, 1]) {
    const side = sign > 0 ? "Left" : "Right";
    part(head, detail, skin, [sign * 0.16, -0.014, 0], [0.033, 0.047, 0.029]);
    part(head, detail, ink, [sign * 0.064, -0.006, 0.161], [0.013, 0.022, 0.011]);
    part(head, detail, hair, [sign * 0.066, 0.041, 0.153], [0.029, 0.007, 0.008], -sign * 0.12);
    if (seed & 16) part(head, glasses, ink, [sign * 0.066, 0, 0.181], [0.052, 0.048, 0.05]);

    const thigh = joint(hips, side + "UpLeg", sign * 0.088, 0);
    const shin = joint(thigh, side + "Leg", 0, -0.36);
    const foot = joint(shin, side + "Foot", 0, -0.39);
    joint(foot, side + "ToeBase", 0, 0, 0.15);
    part(thigh, limb, trousers, [0, -0.18, 0], [0.083, 0.1, 0.084]);
    part(shin, limb, trousers, [0, -0.18, 0], [0.069, 0.1, 0.069]);
    part(foot, sphere, "#f6ede0", [0, -0.01, 0.056], [0.076, 0.06, 0.137]);

    const arm = joint(chest, side + "Arm", sign * 0.204, -0.012);
    const forearm = joint(arm, side + "ForeArm", 0, -0.29);
    const hand = joint(forearm, side + "Hand", 0, -0.265);
    part(arm, limb, jumper, [0, -0.145, 0], [0.073, 0.086, 0.074]);
    part(forearm, limb, jumper, [0, -0.109, 0], [0.063, 0.069, 0.063]);
    part(hand, sphere, skin, [0, 0, 0.033], [0.052, 0.032, 0.068]);
    for (const [i, finger] of ["Thumb", "Index", "Middle", "Ring", "Pinky"].entries()) {
      const digit = joint(hand, side + "Hand" + finger + "1", sign * (i - 2.5) * 0.021, 0, i ? 0.072 : 0.028);
      part(digit, detail, skin, [0, 0, 0.022], [0.012, 0.013, 0.038]);
    }
  }

  const mesh = new THREE.SkinnedMesh(
    mergeGeometries(parts),
    new THREE.MeshStandardMaterial({ vertexColors: true, roughness: 0.78 })
  );
  // Include seated legs and outstretched arms without scanning animated vertices each frame.
  mesh.boundingSphere = new THREE.Sphere(new THREE.Vector3(0, 0.94, 0), 1.32);
  mesh.add(hips);
  mesh.bind(new THREE.Skeleton(bones));
  return mesh;
}
