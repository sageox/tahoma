import type { Root } from "react-dom/client";
import type { CoworkerSummary, Group, StreamLike } from "./types";

export interface DashboardState {
  // nav() calls cleanup() before drawing the next page.
  root: Root | null;
  stream: StreamLike | null;
  timer: ReturnType<typeof setInterval> | null;
  listen: (() => void) | null;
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
}

export const state: DashboardState = {
  root: null,
  stream: null,
  timer: null,
  listen: null,
  navs: 0,
  leaving: false,
  authMode: "",
  meActor: "",
  coworkers: [],
  groups: [],
  calls: false,
};

export function coworkerById(id: string): CoworkerSummary | undefined {
  return state.coworkers.find((c) => c.ID === id);
}

export function cleanup(): void {
  state.root?.unmount();
  state.root = null;
  if (state.stream) {
    state.stream.close();
    state.stream = null;
  }
  if (state.timer) {
    clearInterval(state.timer);
    state.timer = null;
  }
  state.listen = null;
  document.querySelectorAll<HTMLDialogElement>("dialog[data-page][open]").forEach((d) => d.close());
}
