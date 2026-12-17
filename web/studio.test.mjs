// Run with node --experimental-strip-types --test studio.test.mjs from web/.
import assert from "node:assert/strict";
import test from "node:test";
import { Box3, PerspectiveCamera, Vector3 } from "three";
import { getViewVantage } from "./src/data/seats.ts";
import { buildStudioAvatar } from "./src/scene/studioAvatar.ts";

test("Overview keeps all four corners of the floor in frame", () => {
  for (const aspect of [390 / 844, 1, 4 / 3, 16 / 9]) {
    const view = getViewVantage("overview", aspect);
    const camera = new PerspectiveCamera(44, aspect, 0.1, 100);
    camera.position.set(...view.position);
    camera.lookAt(...view.target);
    camera.updateMatrixWorld();
    for (const x of [-14, 14]) {
      for (const z of [-9, 9]) {
        const point = new Vector3(x, 0, z).project(camera);
        assert.ok(point.toArray().every(n => Math.abs(n) < 1), `corner ${x},${z} at aspect ${aspect}`);
      }
    }
  }
});

test("built-in coworkers have grounded feet and independent, articulated hands", () => {
  const avatar = buildStudioAvatar(24);
  const other = buildStudioAvatar(24);
  const bounds = new Box3().setFromObject(avatar);
  assert.ok(Math.abs(bounds.min.y) < 0.001);
  assert.ok(bounds.max.y > 1.6 && bounds.max.y < 1.8);
  for (const side of ["Left", "Right"]) {
    const hand = avatar.skeleton.getBoneByName(side + "Hand");
    const finger = hand.getObjectByName(side + "HandMiddle1");
    const index = avatar.skeleton.bones.indexOf(finger);
    assert.ok(index >= 0);
    const indices = avatar.geometry.attributes.skinIndex;
    const vertex = indices.array.indexOf(index) / indices.itemSize;
    assert.ok(Number.isInteger(vertex) && vertex >= 0);
    const before = avatar.getVertexPosition(vertex, new Vector3());
    hand.rotation.x = Math.PI / 2;
    avatar.updateMatrixWorld();
    assert.ok(avatar.getVertexPosition(vertex, new Vector3()).distanceTo(before) > 0.05);
    assert.deepEqual(other.getVertexPosition(vertex, new Vector3()), before);
  }
});
