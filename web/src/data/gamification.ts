import type { StageCoworker, StageResponse, StudioGameStats } from "../types";

export type DeskUnlockKind = "none" | "succulent" | "brass_star" | "gold_trophy";

export interface CoworkerProgression {
  level: number;
  xp: number;
  nextLevelXp: number;
  tier: 1 | 2 | 3 | 4;
  tierLabel: "Starter" | "Builder" | "Ace" | "MVP";
  onFire: boolean;
  deskUnlock: DeskUnlockKind;
}

export interface StudioMilestone {
  id: string;
  title: string;
  detail: string;
  unlocked: boolean;
  accent: string;
  shape: "star" | "cup" | "bolt" | "paw" | "globe" | "crown";
}

export interface StudioMomentum {
  score: number;
  label: "Quiet" | "Warming Up" | "In Flow" | "Shipping Hard";
  totalRuns24h: number;
  totalCost24h: number;
  activeCount: number;
  waitingCount: number;
  stuckCount: number;
  milestones: StudioMilestone[];
  unlockedCount: number;
}

/**
 * Coworker-agnostic progression computed strictly from live `/api/stage` activity
 * and session observations (zero coworker ID or name branches).
 */
export function computeCoworkerProgression(
  cw: StageCoworker,
  sessionBonusXp = 0
): CoworkerProgression {
  const recentErrors = (cw.recent_events || []).filter((e) => e.kind === "error").length;
  const recentSuccess = (cw.recent_events || []).filter(
    (e) => e.kind === "result" || e.kind === "tool_result"
  ).length;
  const activeBonus = cw.state === "running" ? 18 : cw.state === "queued" ? 6 : 0;
  const cleanStreakBonus = cw.runs_24h >= 5 && recentErrors === 0 ? 25 : 0;

  const xp = Math.max(
    0,
    Math.round(cw.runs_24h * 14 + recentSuccess * 6 + activeBonus + cleanStreakBonus + sessionBonusXp)
  );
  const level = Math.max(1, Math.min(12, Math.floor(xp / 80) + 1));
  const nextLevelXp = level * 80;

  let tier: 1 | 2 | 3 | 4 = 1;
  let tierLabel: CoworkerProgression["tierLabel"] = "Starter";
  let deskUnlock: DeskUnlockKind = "none";

  if (cw.runs_24h >= 22 || level >= 6) {
    tier = 4;
    tierLabel = "MVP";
    deskUnlock = "gold_trophy";
  } else if (cw.runs_24h >= 15 || level >= 5) {
    tier = 3;
    tierLabel = "Ace";
    deskUnlock = "brass_star";
  } else if (cw.runs_24h >= 10 || level >= 3) {
    tier = 2;
    tierLabel = "Builder";
    deskUnlock = "succulent";
  }

  const onFire =
    cw.state === "running" &&
    cw.runs_24h >= 16 &&
    recentErrors === 0 &&
    cw.status_card?.light !== "stuck";

  return {
    level,
    xp,
    nextLevelXp,
    tier,
    tierLabel,
    onFire,
    deskUnlock,
  };
}

/**
 * Compute studio-wide momentum and physical Loft Trophy Shelf unlocks from live
 * stage metrics and interactive session stats.
 */
export function computeStudioMomentum(
  stage: StageResponse,
  stats: StudioGameStats
): StudioMomentum {
  let totalRuns24h = 0;
  let totalCost24h = 0;
  let activeCount = 0;
  let waitingCount = 0;
  let stuckCount = 0;

  for (const cw of stage.coworkers) {
    totalRuns24h += cw.runs_24h || 0;
    totalCost24h += cw.cost_24h || 0;
    if (cw.state === "running") activeCount++;
    if (cw.status_card?.light === "stuck") stuckCount++;
    else if (cw.status_card?.light === "waiting" || cw.activity_kind === "waiting") waitingCount++;
  }

  const activeHandoffs = (stage.handoffs || []).filter((h) =>
    ["asked", "answering", "delegated", "answered"].includes(h.state)
  ).length;
  const servicePings = (stage.services || []).length;

  const rawScore =
    activeCount * 11 +
    Math.min(40, totalRuns24h * 0.25) +
    activeHandoffs * 7 +
    stats.unblocks * 14 +
    stats.coffeesServed * 6 +
    stats.completionsSeen * 8 +
    stats.bellsRung * 4;
  const score = Math.min(100, Math.round(rawScore));

  const label: StudioMomentum["label"] =
    score >= 78
      ? "Shipping Hard"
      : score >= 48
        ? "In Flow"
        : score >= 20
          ? "Warming Up"
          : "Quiet";

  const milestones: StudioMilestone[] = [
    {
      id: "studio-flow",
      title: "Studio in Flow",
      detail: `${activeCount} active · ${totalRuns24h} runs`,
      unlocked: activeCount >= 3 || totalRuns24h >= 25,
      accent: "#99c693",
      shape: "bolt",
    },
    {
      id: "team-handoff",
      title: "Team Sync",
      detail: `${activeHandoffs} live handoffs`,
      unlocked: activeHandoffs >= 1 || (stage.handoffs?.length ?? 0) >= 2,
      accent: "#82ccff",
      shape: "globe",
    },
    {
      id: "century-shippers",
      title: "Century Runs",
      detail: `${totalRuns24h}/100 runs today`,
      unlocked: totalRuns24h >= 100 || stats.completionsSeen >= 2,
      accent: "#e8bf60",
      shape: "crown",
    },
    {
      id: "human-assist",
      title: "Unblocker",
      detail: stats.unblocks > 0 ? `${stats.unblocks} assisted` : "Help a waiting coworker",
      unlocked: stats.unblocks >= 1 || (stage.coworkers.length > 0 && stuckCount === 0 && servicePings > 0),
      accent: "#f0c95c",
      shape: "star",
    },
    {
      id: "barista",
      title: "Studio Barista",
      detail: stats.coffeesServed > 0 ? `${stats.coffeesServed} coffees served` : "Serve espresso from Café",
      unlocked: stats.coffeesServed >= 1,
      accent: "#d6945c",
      shape: "cup",
    },
    {
      id: "pet-friend",
      title: "Best Friend",
      detail: stats.petCount > 0 ? `Petted ${stats.petCount}×` : "Pet the studio companion",
      unlocked: stats.petCount >= 1,
      accent: "#ea9ab2",
      shape: "paw",
    },
  ];

  const unlockedCount = milestones.filter((m) => m.unlocked).length;

  return {
    score,
    label,
    totalRuns24h,
    totalCost24h,
    activeCount,
    waitingCount,
    stuckCount,
    milestones,
    unlockedCount,
  };
}
