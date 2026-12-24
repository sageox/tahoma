import { useState } from "react";
import { ago, api, errorMessage, toast, useGet } from "./lib";
import { nav } from "./nav";
import { state } from "./state";
import { AccessTokensSection } from "./tokens";
import type { SettingsResponse } from "./types";
import { Actor } from "./ui";

export default function Settings() {
  const { data: settings, error } = useGet<SettingsResponse>("/api/settings");
  const [saving, setSaving] = useState(false);

  async function setRecording(on: boolean) {
    const n = state.navs;
    setSaving(true);
    try {
      await api("/api/settings", { sageox_recording: on });
      if (n === state.navs && !state.leaving) await nav();
    } catch (e) {
      if (n === state.navs) toast(errorMessage(e));
    } finally {
      setSaving(false);
    }
  }

  if (error) return <div className="empty">{error}</div>;
  if (!settings) return null;
  const on = settings.sageox_recording;
  return (
    <>
      <h1>Settings</h1>
      <div className="sub">These apply to every coworker.</div>
      <h2>SageOx (optional)</h2>
      <div className={on ? "tile row" : "tile row notice paused"}>
        <div className="grow" style={{ flex: "1 1 240px" }}>
          {on ? (
            <><b>Automatic recording is on for coworkers configured to use SageOx.</b> Turning it off takes effect on their next turn.</>
          ) : (
            <><b>Recording turned off by <Actor actor={settings.off_by} /> {ago(settings.off_at)}.</b> Connected coworkers can still use team context and <code>ox&nbsp;query</code>.</>
          )} This setting does not connect your deployment to SageOx.
        </div>
        <button className={on ? undefined : "primary"} disabled={saving} onClick={() => setRecording(!on)}>
          Turn {on ? "off" : "on"} recording
        </button>
      </div>
      {settings.goals_enabled && <AccessTokensSection canStart={!!settings.goals_can_start} />}
    </>
  );
}
