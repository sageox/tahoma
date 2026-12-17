import { useState } from "react";
import { ago } from "./lib";
import { Actor, Records, usePages } from "./records";
import { state } from "./state";
import type { AuditRow, CoworkerRecord } from "./types";

export default function AuditLog({ coworker }: { coworker?: CoworkerRecord }) {
  const [request, setRequest] = useState({
    coworker: coworker?.ID || "",
    kind: "",
    q: "",
    delay: 0,
  });
  const { delay, ...params } = request;
  const page = usePages<AuditRow>("/api/audit?" + new URLSearchParams(params), delay);

  // A filter starts at the top. Only typing waits for a pause.
  function filter(field: "coworker" | "kind" | "q", value: string) {
    setRequest({ ...request, [field]: value, delay: field === "q" ? 250 : 0 });
  }

  return (
    <>
      {coworker ? (
        <div className="sub" style={{ marginBottom: 10 }}>
          Everything done to or by {coworker.Name}: config changes, secrets set, services connected and
          revoked, terminals opened in its sandbox, and every call it made to a connected service.
        </div>
      ) : (
        <>
          <h1>Audit log</h1>
          <div className="sub" style={{ marginBottom: 16 }}>Who changed what. Secret values are never recorded.</div>
        </>
      )}
      <div className="filters">
        {!coworker && (
          <select id="acw" aria-label="Coworker" value={request.coworker} onChange={(e) => filter("coworker", e.target.value)}>
            <option value="">All coworkers</option>
            {state.coworkers.map((c) => <option key={c.ID} value={c.ID}>{c.Name}</option>)}
          </select>
        )}
        <select id="akind" aria-label="Action type" value={request.kind} onChange={(e) => filter("kind", e.target.value)}>
          <option value="">All</option>
          <option value="changes">Config changes</option>
          <option value="secrets">Secrets</option>
          <option value="connections">Connect / revoke</option>
          <option value="calls">Service calls</option>
        </select>
        <input id="aq" aria-label="Search audit log" placeholder="Search actor, action, detail…"
          value={request.q} onChange={(e) => filter("q", e.target.value)} />
      </div>
      <Records id="auditrows" label="Audit log" empty="Nothing yet." page={page}>
        <tr><th>When</th><th>Actor</th>{!coworker && <th>Coworker</th>}<th>Action</th><th>Detail</th></tr>
        {page?.rows.map((a) => (
          <tr key={a.id}>
            <td className="sub">{ago(a.at)}</td>
            <td><Actor actor={a.actor} /></td>
            {!coworker && <td>{a.coworker}</td>}
            <td>{a.action}</td>
            <td className="full">{String(a.detail).slice(0, 200)}</td>
          </tr>
        ))}
      </Records>
    </>
  );
}
