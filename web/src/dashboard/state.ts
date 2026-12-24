import type { CoworkerSummary, Group } from "./types";

interface DashboardState {
  // navs counts calls to nav(). A page reads it as it starts and, after each await, stops if
  // it has changed so stale async work never overwrites a newer page or leaks a timer/stream.
  navs: number;
  // Set on beforeunload so polls skip while the browser navigates away (preventing ALB OIDC nonce races).
  leaving: boolean;
  authMode: string;
  // The signed-in person as Tahoma names them: web:<email> or dev:<email>.
  meActor: string;
  // Every coworker and group as the sidebar last loaded them.
  coworkers: CoworkerSummary[];
  groups: Group[];
  // Whether Tahoma has an OpenAI key configured for voice calls.
  calls: boolean;
  // Whether Goals are enabled (true in both "true" and "drain" modes).
  goals: boolean;
  // Whether new goals and access tokens can be started (false in "drain" mode).
  goalsCanStart: boolean;
  // Number of goals currently waiting on the signed-in owner.
  goalsWaiting: number;
  // Build identity from /api/overview: version is the release tag if present, else short commit.
  version: string;
  tag: string;
  commit: string;
}

export const state: DashboardState = {
  navs: 0,
  leaving: false,
  authMode: "",
  meActor: "",
  coworkers: [],
  groups: [],
  calls: false,
  goals: false,
  goalsCanStart: false,
  goalsWaiting: 0,
  version: "",
  tag: "",
  commit: "",
};

export function coworkerById(id: string): CoworkerSummary | undefined {
  return state.coworkers.find((c) => c.ID === id);
}

export const coworkerName = (id: string) => coworkerById(id)?.Name || id;
export const rootName = () => coworkerById("tahoma")?.Name || "the root coworker";
