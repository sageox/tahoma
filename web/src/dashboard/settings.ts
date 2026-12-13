import { $, ago, api, errorMessage, toast } from "./lib";
import { nav } from "./nav";
import { state } from "./state";
import type { SettingsResponse } from "./types";
import { nameHTML } from "./words";

// settings draws the Settings page: what applies to every coworker. Recording off makes every
// turn started after it run with OX_SESSION_RECORDING=disabled and OX_SESSION_PUBLISHING=manual
// (sandboxEnv).
export async function settings(): Promise<void> {
  const n = state.navs;
  const st = await api<SettingsResponse>("/api/settings");
  if (n !== state.navs) return;
  const on = st.sageox_recording;
  $<HTMLElement>("#main")!.innerHTML = `<h1>Settings</h1><div class="sub">These apply to every coworker.</div><h2>SageOx</h2>
    <div class="tile row${on ? "" : " notice paused"}"><div class="grow" style="flex:1 1 240px">${
      on
        ? "<b>Coworkers record their sessions to SageOx.</b> Turning this off stops automatic recording from each coworker's next turn;"
        : `<b>Recording turned off by ${nameHTML(st.off_by)} ${ago(st.off_at)}.</b> Turns started since then aren't recorded automatically;`
    }
      team context and <code>ox&nbsp;query</code> keep working.</div>
      <button ${on ? "" : `class="primary" `}onclick="setRecording(${!on})">Turn ${on ? "off" : "on"} recording</button></div>`;
}

export async function setRecording(on: boolean): Promise<void> {
  try {
    await api("/api/settings", { sageox_recording: on });
    await nav();
  } catch (e) {
    toast(errorMessage(e));
  }
}
