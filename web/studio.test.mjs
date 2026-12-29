// Run with node --experimental-strip-types --test studio.test.mjs from web/.
import assert from "node:assert/strict";
import test from "node:test";
import { Box3, PerspectiveCamera, Vector3 } from "three";
import {
  clampWalkPoint,
  FPV_WALK_RADIUS,
  getFloorSurface,
  getViewVantage,
  getZoneAtPoint,
  slideWalkPoint,
  STUDIO_BOUNDS,
  STUDIO_LANDMARKS,
} from "./src/data/seats.ts";
import { computeCoworkerProgression, computeStudioMomentum } from "./src/data/gamification.ts";
import { createDemoStage } from "./src/data/demoStage.ts";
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

test("FPV wall sliding stays inside studio bounds and classifies surfaces and zones", () => {
  const [sx, sz] = slideWalkPoint(-13.1, 0, -20, 1.2);
  assert.ok(sx >= STUDIO_BOUNDS.minX && sx <= STUDIO_BOUNDS.maxX);
  assert.ok(sz >= STUDIO_BOUNDS.minZ && sz <= STUDIO_BOUNDS.maxZ);
  // Sliding along west wall preserves free Z motion
  assert.ok(sz > 0.5, `expected smooth Z slide along west wall, got z=${sz}`);

  assert.equal(getFloorSurface(-6, 3), "oak");
  assert.equal(getFloorSurface(8, 3), "travertine");
  assert.equal(getFloorSurface(10, -4), "slate");

  assert.equal(getZoneAtPoint(-6, 3), "loft");
  assert.equal(getZoneAtPoint(-10, -5), "cafe");
  assert.equal(getZoneAtPoint(8, 4), "conservatory");
  assert.equal(getZoneAtPoint(10, -4), "ops");
});

test("clamped map landings and Matic cleanup targets stay outside colliders and walkable", () => {
  // Landing on the vinyl console collider with FPV_WALK_RADIUS should remain immediately walkable
  const [lx, lz] = clampWalkPoint(-4.6, 8.2, undefined, FPV_WALK_RADIUS);
  assert.ok(lz <= 7.9 - FPV_WALK_RADIUS + 1e-9, `expected vinyl landing north of console, got z=${lz}`);
  const [wx, wz] = slideWalkPoint(lx, lz, lx + 0.12, lz - 0.12, undefined, FPV_WALK_RADIUS);
  assert.ok(Math.hypot(wx - lx, wz - lz) > 0.05, `expected free movement after landing, moved to (${wx}, ${wz})`);

  // Shipping bell & deep café bar spots should clamp in front of the bar rather than into the north wall
  const [bx, bz] = clampWalkPoint(
    STUDIO_LANDMARKS.shippingBell[0],
    STUDIO_LANDMARKS.shippingBell[2],
    undefined,
    0.36
  );
  assert.ok(bx >= STUDIO_BOUNDS.minX && bx <= STUDIO_BOUNDS.maxX);
  assert.ok(bz >= -7.55 + 0.36 - 1e-9, `expected shipping bell target clear of café bar, got z=${bz}`);

  const [, deepBarZ] = clampWalkPoint(-11.45, -8.35, undefined, 0.36);
  assert.ok(deepBarZ >= -7.55 + 0.36 - 1e-9, `expected wall-hugging café bar clamp inside studio, got z=${deepBarZ}`);
});

test("coworker progression and studio momentum are coworker-agnostic and monotonic", () => {
  const stage = createDemoStage(0, 24);
  const starter = { ...stage.coworkers[0], runs_24h: 2, state: "idle", recent_events: [] };
  const builder = { ...starter, runs_24h: 12, state: "running" };
  const ace = { ...starter, runs_24h: 17, state: "running" };
  const mvp = { ...starter, runs_24h: 25, state: "running" };

  const pStarter = computeCoworkerProgression(starter);
  const pBuilder = computeCoworkerProgression(builder);
  const pAce = computeCoworkerProgression(ace);
  const pMvp = computeCoworkerProgression(mvp);

  assert.equal(pStarter.deskUnlock, "none");
  assert.equal(pBuilder.deskUnlock, "succulent");
  assert.equal(pAce.deskUnlock, "brass_star");
  assert.equal(pMvp.deskUnlock, "gold_trophy");
  assert.ok(pMvp.xp > pAce.xp && pAce.xp > pBuilder.xp && pBuilder.xp > pStarter.xp);
  assert.equal(pMvp.onFire, true);

  const mBase = computeStudioMomentum(stage, {
    unblocks: 0,
    coffeesServed: 0,
    petCount: 0,
    bellsRung: 0,
    completionsSeen: 0,
  });
  const mActive = computeStudioMomentum(stage, {
    unblocks: 2,
    coffeesServed: 1,
    petCount: 1,
    bellsRung: 1,
    completionsSeen: 1,
  });
  assert.ok(mActive.score >= mBase.score);
  assert.ok(mActive.unlockedCount > mBase.unlockedCount);
});
