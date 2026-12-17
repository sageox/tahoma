import { useEffect, useLayoutEffect, useRef, useState } from "react";
import { createRoot } from "react-dom/client";
import { ago, api, errorMessage, labelRecords, loadVisible, toast } from "./lib";
import { state } from "./state";
import type { AuditRow, CoworkerRecord, PagedResponse } from "./types";
import { plainName } from "./words";

export function mountAudit(el: HTMLElement, coworker?: CoworkerRecord) {
  const root = createRoot(el);
  root.render(<AuditLog coworker={coworker} />);
  return root;
}

function AuditLog({ coworker }: { coworker?: CoworkerRecord }) {
  const [request, setRequest] = useState({
    coworker: coworker?.ID || "",
    kind: "",
    q: "",
    before: "",
    delay: 0,
  });
  const [page, setPage] = useState<PagedResponse<AuditRow>>();
  const [busy, setBusy] = useState(false);
  const container = useRef<HTMLDivElement>(null);

  // A filter starts at the top. Only typing waits for a pause.
  function filter(field: "coworker" | "kind" | "q", value: string) {
    setRequest({ ...request, [field]: value, before: "", delay: field === "q" ? 250 : 0 });
  }

  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    const { delay, ...params } = request;
    setBusy(true);
    const timer = setTimeout(async () => {
      try {
        const result = await api<PagedResponse<AuditRow>>(
          "/api/audit?" + new URLSearchParams(params),
          undefined,
          signal
        );
        if (signal.aborted) return;
        setPage((previous) => params.before
          ? { rows: [...(previous?.rows || []), ...(result.rows || [])], next: result.next }
          : result
        );
      } catch (e) {
        if (signal.aborted) return;
        if (!params.before) setPage(undefined);
        toast(errorMessage(e));
      } finally {
        if (!signal.aborted) setBusy(false);
      }
    }, delay);
    return () => {
      clearTimeout(timer);
      controller.abort();
    };
  }, [request]);

  useLayoutEffect(() => {
    labelRecords(container.current!);
    if (page?.next) loadVisible();
  }, [page]);

  const rows = page?.rows || [];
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
      <div id="auditrows" ref={container}>
        {page && !rows.length && <div className="empty">Nothing yet.</div>}
        {rows.length > 0 && (
          <div className="table-scroll" role="region" aria-label="Audit log" tabIndex={0}>
            <table>
              <tbody>
                <tr><th>When</th><th>Actor</th>{!coworker && <th>Coworker</th>}<th>Action</th><th>Detail</th></tr>
                {rows.map((a) => {
                  const name = plainName(a.actor);
                  return (
                    <tr key={a.id}>
                      <td className="sub">{ago(a.at)}</td>
                      <td>{name === a.actor ? name : <span title={a.actor}>{name}</span>}</td>
                      {!coworker && <td>{a.coworker}</td>}
                      <td>{a.action}</td>
                      <td className="full">{String(a.detail).slice(0, 200)}</td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        )}
        {page?.next && (
          <button
            className="more"
            disabled={busy}
            onClick={() => setRequest({ ...request, before: page.next, delay: 0 })}
          >
            Load more
          </button>
        )}
      </div>
    </>
  );
}
