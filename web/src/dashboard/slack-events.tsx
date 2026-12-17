import { useState } from "react";
import { ago } from "./lib";
import { Records, usePages } from "./records";
import type { SlackEventRow } from "./types";

export default function SlackEvents({ base, name }: { base: string; name: string }) {
  const [filter, setFilter] = useState({ state: "dropped_or_failed", q: "", delay: 0 });
  const { delay, ...params } = filter;
  const page = usePages<SlackEventRow>(base + "/slack-events?" + new URLSearchParams(params), delay);
  return (
    <>
      <div className="sub" style={{ marginBottom: 10 }}>
        Recent Slack events delivered to {name} (kept for 24 hours; raw payloads are never shown).
      </div>
      <div className="filters">
        <select id="sestate" aria-label="Event state" value={filter.state}
          onChange={(e) => setFilter({ ...filter, state: e.target.value, delay: 0 })}>
          <option value="dropped_or_failed">Dropped &amp; failed</option>
          <option value="dropped">Dropped</option>
          <option value="failed">Retrying (failed)</option>
          <option value="all">All events</option>
        </select>
        <input id="seq" placeholder="Search channel, thread, type…" aria-label="Search Slack events"
          value={filter.q} onChange={(e) => setFilter({ ...filter, q: e.target.value, delay: 250 })} />
      </div>
      <Records id="serows" label="Slack events" page={page} empty="No matching Slack events in the last 24 hours.">
        <tr><th>When</th><th>Channel</th><th>Thread / TS</th><th>Event</th><th>State</th><th>Reason</th></tr>
        {page?.rows.map((e) => (
          <tr key={e.event_id}>
            <td className="sub">{ago(e.updated_at)}</td>
            <td>{e.channel_name && e.channel ? `#${e.channel_name} (${e.channel})` : e.channel || "—"}</td>
            <td>
              <code>{e.thread_ts || e.ts || "—"}</code>
              {e.thread_ts && e.ts && e.thread_ts !== e.ts && <span className="sub"> · {e.ts}</span>}
            </td>
            <td><code>{e.subtype ? `${e.event_type}/${e.subtype}` : e.event_type || "—"}</code></td>
            <td>
              {e.state === "done" ? <span className="badge ok">done</span>
                : e.state === "dropped" ? <span className="badge bad">dropped</span>
                : e.error ? <span className="badge warn">retrying{e.attempts ? ` (${e.attempts})` : ""}</span>
                : <span className="badge run">received</span>}
            </td>
            <td className="full">{e.error || (e.state === "done" ? "Turn queued" : "—")}</td>
          </tr>
        ))}
      </Records>
    </>
  );
}
