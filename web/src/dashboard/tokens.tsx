import { useEffect, useLayoutEffect, useRef, useState, type FormEvent } from "react";
import { ago, api, errorMessage, labelRecords, toast } from "./lib";
import { state } from "./state";
import type { AccessTokenItem, AccessTokensResponse, CreateAccessTokenResponse } from "./types";
import { Actor, Icon } from "./ui";

const EXPIRY_OPTIONS = [
  { days: 7, label: "7 days" },
  { days: 14, label: "14 days" },
  { days: 30, label: "30 days" },
];

function formatDate(unix: number): string {
  if (!unix) return "–";
  return new Date(unix * 1000).toLocaleDateString([], { month: "short", day: "numeric", year: "numeric" });
}

async function copyText(text: string): Promise<boolean> {
  try {
    if (navigator.clipboard?.writeText) {
      await navigator.clipboard.writeText(text);
      return true;
    }
  } catch {
    // Fall back to execCommand below.
  }
  try {
    const area = document.createElement("textarea");
    area.value = text;
    area.setAttribute("readonly", "");
    area.style.position = "fixed";
    area.style.opacity = "0";
    document.body.appendChild(area);
    area.select();
    const ok = document.execCommand("copy");
    document.body.removeChild(area);
    return ok;
  } catch {
    return false;
  }
}

function TokenStatusBadge({ token }: { token: AccessTokenItem }) {
  switch (token.status) {
    case "active":
      return <span className="badge ok">active</span>;
    case "stale_signin":
      return (
        <span className="badge warn" title="Owner has not signed in to the dashboard in the last 7 days">
          sign-in stale
        </span>
      );
    case "expired":
      return <span className="badge">expired</span>;
    case "revoked":
      return <span className="badge bad">revoked</span>;
    default:
      return <span className="badge">{token.status}</span>;
  }
}

export function AccessTokensSection({ canStart }: { canStart: boolean }) {
  const [data, setData] = useState<AccessTokensResponse>();
  const [error, setError] = useState("");
  const [name, setName] = useState("");
  const [days, setDays] = useState(30);
  const [creating, setCreating] = useState(false);
  const [revokingId, setRevokingId] = useState<number | null>(null);
  const [created, setCreated] = useState<CreateAccessTokenResponse | null>(null);
  const [copied, setCopied] = useState<"" | "token" | "cmd">("");
  const tableRef = useRef<HTMLDivElement>(null);

  async function load(signal?: AbortSignal) {
    try {
      const res = await api<AccessTokensResponse>("/api/tokens", undefined, signal);
      if (signal?.aborted) return;
      setData(res);
      setError("");
    } catch (e) {
      if (!signal?.aborted) setError(errorMessage(e));
    }
  }

  useEffect(() => {
    const controller = new AbortController();
    void load(controller.signal);
    return () => controller.abort();
  }, []);

  useLayoutEffect(() => {
    if (tableRef.current) labelRecords(tableRef.current);
  }, [data?.tokens]);

  async function createToken(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    const trimmed = name.trim();
    if (!trimmed || creating || !canStart) return;
    const n = state.navs;
    setCreating(true);
    try {
      const res = await api<CreateAccessTokenResponse>("/api/tokens", {
        name: trimmed,
        expires_in_days: days,
      });
      if (n !== state.navs || state.leaving) return;
      setCreated(res);
      setCopied("");
      setName("");
      toast(`Created access token "${res.record.name}"`);
      await load();
    } catch (err) {
      if (n === state.navs) toast(errorMessage(err), 6000);
    } finally {
      setCreating(false);
    }
  }

  async function revokeToken(token: AccessTokenItem) {
    if (revokingId !== null) return;
    if (!confirm(`Revoke access token "${token.name}"? Any coding agent using it will stop working immediately.`)) {
      return;
    }
    const n = state.navs;
    setRevokingId(token.id);
    try {
      await api(`/api/tokens/${token.id}/revoke`, {});
      if (n !== state.navs || state.leaving) return;
      if (created?.record.id === token.id) setCreated(null);
      toast(`Revoked "${token.name}"`);
      await load();
    } catch (err) {
      if (n === state.navs) toast(errorMessage(err), 6000);
    } finally {
      setRevokingId(null);
    }
  }

  async function handleCopy(kind: "token" | "cmd", text: string) {
    const ok = await copyText(text);
    if (ok) {
      setCopied(kind);
      toast(kind === "token" ? "Token copied" : "Command copied");
    } else {
      toast("Could not copy automatically; select and copy the text instead.");
    }
  }

  const mcpUrl = data?.mcp_url || (typeof location !== "undefined" ? `${location.origin}/mcp/goals` : "https://tahoma.example.com/mcp/goals");
  const claudeCmd = created
    ? `claude mcp add --transport http tahoma-goals ${mcpUrl} --header "Authorization: Bearer ${created.token}"`
    : "";
  const tokens = data?.tokens || [];

  return (
    <section className="tokens-section" aria-labelledby="tokens-heading">
      <h2 id="tokens-heading">Access tokens</h2>
      <p className="sub">
        Connect your coding agent (Claude Code, Codex, or another MCP client) to <code>{mcpUrl}</code> to start,
        check, message, or stop goals. Tokens cannot approve questions or accept results, expire within 30 days, and
        stop working if their owner has not signed in to the dashboard for 7 days.
      </p>

      {!canStart && (
        <div className="tile row notice paused" role="status">
          <div className="grow">
            <b>Goals are draining.</b> New access tokens cannot be created right now; existing tokens can still be revoked.
          </div>
        </div>
      )}

      {created && (
        <div className="panel token-once" role="status">
          <div className="row">
            <b className="grow">
              <Icon name="key-round" /> Token created: {created.record.name}
            </b>
            <button type="button" className="btn-sm" onClick={() => setCreated(null)}>Dismiss</button>
          </div>
          <p className="sub">
            Copy this token now. Tahoma stores only its hash and will not show it again.
          </p>
          <div className="token-value-row">
            <input
              type="text"
              readOnly
              value={created.token}
              aria-label="New access token"
              onFocus={(e) => e.currentTarget.select()}
            />
            <button type="button" className="primary btn-sm" onClick={() => void handleCopy("token", created.token)}>
              <Icon name={copied === "token" ? "check" : "copy"} />
              {copied === "token" ? "Copied" : "Copy token"}
            </button>
          </div>
          <details className="token-snippet" open>
            <summary>Connect Claude Code or another MCP client</summary>
            <pre>{claudeCmd}</pre>
            <div className="row">
              <button type="button" className="btn-sm" onClick={() => void handleCopy("cmd", claudeCmd)}>
                <Icon name={copied === "cmd" ? "check" : "copy"} />
                {copied === "cmd" ? "Copied command" : "Copy command"}
              </button>
              <span className="sub">Or add <code>{mcpUrl}</code> as a Streamable HTTP MCP server with <code>Authorization: Bearer &lt;token&gt;</code>.</span>
            </div>
          </details>
        </div>
      )}

      <div className="panel cfg-card token-create">
        <form className="row token-form" onSubmit={createToken}>
          <input
            id="token-name"
            type="text"
            placeholder="Token name (e.g. Laptop Claude Code)"
            aria-label="Token name"
            autoComplete="off"
            value={name}
            disabled={!canStart || creating}
            onChange={(e) => setName(e.target.value)}
          />
          <select
            id="token-expiry"
            aria-label="Expiration"
            value={days}
            disabled={!canStart || creating}
            onChange={(e) => setDays(Number(e.target.value))}
          >
            {EXPIRY_OPTIONS.map((opt) => (
              <option key={opt.days} value={opt.days}>Expires in {opt.label}</option>
            ))}
          </select>
          <button type="submit" className="primary" disabled={!canStart || creating || !name.trim()}>
            <Icon name="key-round" />
            {creating ? "Creating…" : "Create token"}
          </button>
        </form>
      </div>

      {error && <div className="empty" role="alert">{error}</div>}
      {!error && data && (
        <div ref={tableRef} className="tokens-list">
          {tokens.length === 0 ? (
            <div className="empty">No access tokens yet.</div>
          ) : (
            <div className="table-scroll" role="region" aria-label="Access tokens" tabIndex={0}>
              <table>
                <tbody>
                  <tr>
                    <th>Name</th>
                    <th>Owner</th>
                    <th>Token</th>
                    <th>Status</th>
                    <th>Last used</th>
                    <th>Expires</th>
                    <th>Action</th>
                  </tr>
                  {tokens.map((t) => (
                    <tr key={t.id} className={t.status === "revoked" || t.status === "expired" ? "reviewed" : undefined}>
                      <td>
                        <b>{t.name}</b>
                        <div className="sub">Created {ago(t.created_at)}</div>
                      </td>
                      <td><Actor actor={t.owner} /></td>
                      <td><code>{t.prefix}…</code></td>
                      <td>
                        <TokenStatusBadge token={t} />
                        {t.status === "revoked" && t.revoked_at > 0 && (
                          <div className="sub">
                            by <Actor actor={t.revoked_by} /> {ago(t.revoked_at)}
                          </div>
                        )}
                        {t.status === "stale_signin" && (
                          <div className="sub">Sign in to dashboard to resume</div>
                        )}
                      </td>
                      <td className="sub">{t.last_used_at ? ago(t.last_used_at) : "never"}</td>
                      <td className="sub">{formatDate(t.expires_at)}</td>
                      <td>
                        {t.status !== "revoked" ? (
                          <button
                            type="button"
                            className="btn-sm danger"
                            disabled={revokingId === t.id}
                            onClick={() => void revokeToken(t)}
                          >
                            {revokingId === t.id ? "Revoking…" : "Revoke"}
                          </button>
                        ) : (
                          <span className="sub">–</span>
                        )}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </div>
      )}
    </section>
  );
}
