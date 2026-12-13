import * as THREE from "three";
import type { StageCoworker } from "../types";

/**
 * Shared typing cadence & burst timing helper so seated coworker 10-finger
 * animations, MacBook Pro scissor keys, and 65% mechanical keycaps stay
 * phase-locked on every frame with zero drift.
 */
export const TYPING_RATE_LEFT = 8.2;
export const TYPING_RATE_RIGHT = 8.9;
export const TYPING_RIGHT_OFFSET = 0.45;

/** Matches CoworkerAvatar's seated typing moods (`coding` & async `peer`) so keycaps only strike while hands type. */
export function isCoworkerActivelyTyping(
  coworker: StageCoworker | null | undefined,
  isAway: boolean
): boolean {
  if (!coworker || isAway) return false;
  if (coworker.state !== "running") return false;
  if (coworker.status_card?.light === "stuck" || coworker.status_card?.light === "waiting") {
    return false;
  }
  const k = coworker.activity_kind;
  return k !== "waiting" && k !== "thinking" && k !== "search";
}

export function coworkerAnimPhase(idHash: number): number {
  return (Math.abs(idHash) % 97) * 0.41;
}

export type DeskWorkPhase = "typing" | "mouse" | "reading";

export interface TypingFrameSample {
  /** Coworker-local animated clock (elapsed + animPhase). */
  t: number;
  /** Natural human work rhythm phase: focused typing bursts, mouse/trackpad scroll, or reading pause. */
  workPhase: DeskWorkPhase;
  /** Raw typing burst envelope [0.08..1.0]; pauses cleanly during mouse/reading or below 0.24. */
  burst: number;
  /** Whether fingers & keycaps are actively striking right now. */
  active: boolean;
  strokeL: number;
  phaseL: number;
  strokeR: number;
  phaseR: number;
}

export function sampleTypingFrame(elapsed: number, idHash: number): TypingFrameSample {
  const t = elapsed + coworkerAnimPhase(idHash);
  const workCycle = ((t * 0.085) % 1 + 1) % 1;
  const workPhase: DeskWorkPhase =
    workCycle >= 0.68 && workCycle < 0.84
      ? "mouse"
      : workCycle >= 0.84 && workCycle < 0.93
        ? "reading"
        : "typing";
  const rawBurst = Math.sin(t * 1.12) * 0.5 + 0.62;
  const active = workPhase === "typing" && rawBurst >= 0.24;
  const burst = active ? THREE.MathUtils.clamp(rawBurst, 0.3, 1.0) : 0.08;
  const lCycle = t * TYPING_RATE_LEFT;
  const rCycle = t * TYPING_RATE_RIGHT + TYPING_RIGHT_OFFSET;
  return {
    t,
    workPhase,
    burst,
    active,
    strokeL: Math.floor(lCycle),
    phaseL: ((lCycle % 1) + 1) % 1,
    strokeR: Math.floor(rCycle),
    phaseR: ((rCycle % 1) + 1) % 1,
  };
}
