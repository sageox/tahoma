import { useEffect, useState } from "react";
import { ago, api, errorMessage, toast } from "./lib";
import { nav } from "./nav";
import { Actor } from "./records";
import { state } from "./state";
import type { SettingsResponse } from "./types";

export default function Settings() {
  const [settings, setSettings] = useState<SettingsResponse>();
  const [error, setError] = useState("");
  const [saving, setSaving] = useState(false);
  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    api<SettingsResponse>("/api/settings", undefined, signal)
      .then((result) => { if (!signal.aborted) setSettings(result); })
      .catch((e) => { if (!signal.aborted) setError(errorMessage(e)); });
    return () => controller.abort();
  }, []);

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
      <h2>SageOx</h2>
      <div className={on ? "tile row" : "tile row notice paused"}>
        <div className="grow" style={{ flex: "1 1 240px" }}>
          {on ? (
            <><b>Coworkers record their sessions to SageOx.</b> Turning this off stops automatic recording from each coworker's next turn;</>
          ) : (
            <><b>Recording turned off by <Actor actor={settings.off_by} /> {ago(settings.off_at)}.</b> Turns started since then aren't recorded automatically;</>
          )} team context and <code>ox&nbsp;query</code> keep working.
        </div>
        <button className={on ? undefined : "primary"} disabled={saving} onClick={() => setRecording(!on)}>
          Turn {on ? "off" : "on"} recording
        </button>
      </div>
    </>
  );
}
