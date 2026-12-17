import { useState, type FormEvent } from "react";
import { ago, api, errorMessage, toast } from "./lib";
import { nav } from "./nav";
import { usePagination } from "./records";
import { rootName, state } from "./state";
import type { Connection, CoworkerDetail, Grant, SignInStatus } from "./types";
import { Actor, Logo } from "./ui";
import { serviceName } from "./words";

// connectionHost returns a connection URL's ASCII host (punycode for IDN lookalikes), or "".
function connectionHost(url?: string): string {
  if (!url) return "";
  try {
    return new URL(url).host;
  } catch {
    return "";
  }
}

function SignInNote({ status: si }: { status: SignInStatus }) {
  const waiting = si.LinkEnds > Date.now() / 1000;
  const ended = si.Status === "needs_signin";
  if (!waiting && !si.LinkEnds && !si.Failed) return null;
  return <div>
    {waiting
      ? `${si.LinkFor || "Someone"} has a sign-in link until ${new Date(si.LinkEnds * 1000).toLocaleTimeString([], { hour: "numeric", minute: "2-digit" })}.`
      : !!si.LinkEnds && !si.Failed && `Sign-in link for ${si.LinkFor || "someone"} expired ${ago(si.LinkEnds)}.`}
    {si.Failed && <>{waiting && " "}{ended ? "Sign-in ended" : <>Sign-in by <Actor actor={si.FailedBy} /> failed</>} {ago(si.FailedAt)}: {si.Failed}</>}
  </div>;
}

function Service({ base, id, conn, grant, signIn, ready }: {
  base: string; id: string; conn?: Connection; grant?: Grant; signIn?: SignInStatus; ready: boolean;
}) {
  const [pending, setPending] = useState(false);
  const [waiting, setWaiting] = useState(false);
  const [link, setLink] = useState("");
  const kind = conn?.kind || (conn ? "mcp" : "");
  const title = serviceName(id);
  const status: SignInStatus | undefined = signIn || (grant?.Ended ? {
    Conn: id, Status: "needs_signin", Failed: grant.EndedError, FailedAt: grant.EndedAt, LinkEnds: 0, Revocable: true,
  } : undefined);
  const revoke = grant || status?.Revocable;
  const connect = !!conn && !ready && !!signIn;
  const remove = revoke || kind === "mcp";
  let badge = "connected";
  let color = "ok";
  if (!conn) {
    badge = grant?.Ended ? "needs sign-in" : grant ? "active grant" : "pending";
    color = grant?.Ended ? "bad" : grant ? "ok" : "warn";
  } else if (!ready) {
    color = "warn";
    if (!status) badge = "waiting for secrets";
    else if (waiting || status.LinkEnds > Date.now() / 1000) badge = "waiting for sign-in";
    else if (status.Failed) {
      badge = status.Status === "needs_signin" ? "needs sign-in again" : "sign-in failed";
      color = "bad";
    } else badge = "needs sign-in";
  }

  async function startConnect() {
    const n = state.navs;
    // Open within the click handler. Offer the link inline if popups are blocked.
    const tab = window.open("", "_blank");
    setPending(true);
    try {
      const result = await api<{ url: string }>(base + "/connections/" + encodeURIComponent(id) + "/connect", {});
      if (n !== state.navs) return tab?.close();
      setWaiting(true);
      if (tab) {
        tab.opener = null;
        tab.location.href = result.url;
      } else setLink(result.url);
    } catch (e) {
      tab?.close();
      if (n === state.navs) toast(errorMessage(e));
    } finally {
      setPending(false);
    }
  }

  async function revokeGrant() {
    const n = state.navs;
    setPending(true);
    try {
      const r = await api<{ message?: string }>(base + "/grants/" + encodeURIComponent(id) + "/revoke", {});
      toast(r.message || `Revoked ${id}`, /did not confirm/.test(r.message || "") ? 20000 : 0);
      if (n === state.navs) await nav();
    } catch (e) {
      toast(errorMessage(e));
    } finally {
      setPending(false);
    }
  }

  const host = connectionHost(conn?.url);
  const service = kind === "google" ? "Google sign-in" : host || conn?.url || conn?.app;
  const availability = ready ? <>Harness sees <code>/mcp/c/{id}</code>{kind === "google" && <> and <code>GOOGLE_ACCESS_TOKEN</code></>}</>
    : status && "Unavailable to turns until signed in";
  const note = status && (!ready || grant?.Ended) && (status.LinkEnds || status.Failed);
  return <article className="conn-item" data-conn-row={id}>
    <div className="conn-head">
      <div className="conn-title">
        <b>{title}</b>
        {title.toLowerCase() !== id.toLowerCase() && <code className="conn-id">{id}</code>}
        <span className="badge">{kind || "removed from config"}</span>
        <span className={"badge " + color} data-conn-badge="">{badge}</span>
      </div>
      {(connect || remove) && <div className="conn-acts">
        {connect && (link ? <a className="btn-link" href={link} target="_blank" rel="noopener">Open sign-in page →</a> :
          <button type="button" className="btn-sm primary" data-conn={id} disabled={pending} onClick={startConnect}>Connect</button>)}
        {remove && <button type="button" className="btn-sm danger" disabled={pending} onClick={revokeGrant}>
          {revoke ? "Revoke" : "Remove"}
        </button>}
      </div>}
    </div>
    {conn && (service || availability) && <div className="conn-meta">
      {service && <span title={host && kind !== "google" ? conn.url : undefined}>{service}</span>}
      {service && availability && <span className="sep">·</span>}
      {availability && <span>{availability}</span>}
    </div>}
    {(!ready && !status || note || grant) && <div className="conn-notes">
      {conn && !ready && !status && <div>Not available to turns until its secrets are set in Secrets below.</div>}
      {note && <SignInNote status={status} />}
      {grant && <div>{!ready && grant.Ended ? "Previously approved" : "Approved"} by <Actor actor={grant.GrantedBy} /> {ago(grant.GrantedAt)} · last used {grant.LastUsed ? ago(grant.LastUsed) : "never"}</div>}
    </div>}
  </article>;
}

function TemporaryAccess({ d, base }: { d: CoworkerDetail; base: string }) {
  const cfg = d.config;
  const accounts = Object.entries(cfg.aws || {}).sort(([a], [b]) => a.localeCompare(b));
  const dm = cfg.tailnet_dm;
  const unverified = d.tailnet_unverified || [];
  const aws = !!(accounts.length || cfg.aws_role || d.aws_last_issued);
  const tailscale = !!(d.tailnet_enabled || dm || unverified.length);
  async function markGone(runId: number) {
    if (!confirm(`Confirm that tailnet device for run #${runId} is gone and unblock ${d.coworker.ID}?`)) return;
    const n = state.navs;
    try {
      await api(base + `/tailnet/devices/${runId}/gone`, {});
      toast(`Marked tailnet device for run #${runId} gone.`);
      if (n === state.navs) await nav();
    } catch (e) {
      toast(errorMessage(e));
    }
  }
  return <section className="panel cfg-card" aria-labelledby="access-temp-title">
    <div className="cfg-card-head"><h2 id="access-temp-title">Temporary access</h2></div>
    {aws || tailscale ? <div className="access-services">
      {aws && <div className="access-subcard access-service">
        <Logo name="AWS" /><div><b>AWS</b>
          {!!accounts.length && <div className="sub">This agent can request one-hour credentials during a turn.</div>}
          {accounts.map(([account, grant]) => <div key={account} className="access-line">
            <code>{account}</code>{!!grant.policies?.length && " · " + grant.policies.join(", ")}
            {!!grant.statements?.length && <details><summary>Inline permissions</summary><pre>{JSON.stringify(grant.statements, null, 2)}</pre></details>}
          </div>)}
          {cfg.aws_role && <div className="sub">Alert-triggered turns can assume <code>{cfg.aws_role}</code> for up to one hour.</div>}
          {d.aws_last_issued && <div className="sub">Last issued · {d.aws_last_issued}</div>}
        </div>
      </div>}
      {tailscale && <div className="access-subcard access-service">
        <Logo name="Tailscale" /><div><b>Tailscale</b>
          <div className="sub">{d.tailnet_enabled ? "A manager can approve tailnet access for a Slack thread for eight hours." : "Tailnet enrollment is unavailable for this agent."}</div>
          {dm && <div className="access-line">Standing DM configuration · <a href={"/conv/" + dm.conversation}>Conversation #{dm.conversation}</a> · operator {d.tailnet_operator || dm.operator}</div>}
          {unverified.map(u => <div key={u.run_id} className="access-line">
            <span className="badge warn">unverified device</span> Run #{u.run_id}{u.node_hash && " · device " + u.node_hash}{" "}
            <button className="btn-sm" onClick={() => markGone(u.run_id)}>Mark device gone</button>
          </div>)}
          {d.tailnet_threads?.map(t => <div key={t.id} className="access-line">
            <a href={"/conv/" + t.id}>{t.title || "Thread #" + t.id}</a> · approved by {t.by} until {new Date(t.until * 1000).toLocaleString()}
          </div>)}
        </div>
      </div>}
    </div> : <div className="cfg-empty">No temporary AWS or tailnet access configured.</div>}
  </section>;
}

export default function Access({ d, base }: { d: CoworkerDetail; base: string }) {
  const { ID: id, Name: name } = d.coworker;
  const conns = new Map(d.config.connections?.map(c => [c.id, c]));
  const grants = new Map(d.grants?.map(g => [g.Conn, g]));
  const signIns = new Map(d.sign_ins?.map(si => [si.Conn, si]));
  // Keep past grants visible and revocable after the connection leaves config.
  const ids = [...new Set([...conns.keys(), ...grants.keys(), ...signIns.keys()])];
  const connections = usePagination(ids, "Connection");
  const notReady = new Set(d.not_ready || []);
  const repos = d.config.repos || [];
  const groups = [
    { label: name, names: d.secrets, cls: "badge ok" },
    { label: "Global", names: d.global_secrets, cls: "badge" },
    { label: "Deployment", names: d.sandbox_env, cls: "badge" },
  ].filter(g => g.names?.length);
  const [saving, setSaving] = useState(false);
  async function save(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    const data = new FormData(e.currentTarget);
    const n = state.navs;
    setSaving(true);
    try {
      await api(base + "/secrets", { Name: String(data.get("Name")).trim(), Value: data.get("Value") });
      toast("Saved");
      if (n === state.navs) await nav();
    } catch (err) {
      toast(errorMessage(err));
    } finally {
      setSaving(false);
    }
  }
  return <div className="access-stack">
    <section className="panel cfg-card" aria-labelledby="access-conns-title">
      <div className="cfg-card-head">
        <h2 id="access-conns-title">Connections</h2>
        {!!conns.size && <span className="badge">{conns.size}</span>}
        {!!notReady.size && <span className="badge warn">{notReady.size} needs attention</span>}
        {connections.controls}
      </div>
      <p className="sub access-intro">Services {name} can call through Tahoma's proxy. Each sign-in belongs to {name} alone; every call is logged in <a href={`/c/${id}/ops/activity`}>Ops → Activity</a>.</p>
      <div id="access-conns">
        {ids.length ? <div className="conn-list">
          {/* Keep pending sign-ins and popup fallback links alive across pages. */}
          {ids.map(key => <div key={key} hidden={!connections.rows.includes(key)}>
            <Service id={key} base={base} conn={conns.get(key)}
              grant={grants.get(key)} signIn={signIns.get(key)} ready={conns.has(key) && !notReady.has(key)} />
          </div>)}
        </div> : <div className="cfg-empty">No connections configured. Ask {rootName()} on <a href={`/c/${id}/config`}>Config</a> to connect {name} to a service, or add one in Edit raw JSON.</div>}
      </div>
    </section>

    <section className="panel cfg-card" aria-labelledby="access-secrets-title">
      <div className="cfg-card-head">
        <h2 id="access-secrets-title">Secrets</h2>
        {!!d.secrets?.length && <span className="badge ok">{d.secrets.length} set</span>}
      </div>
      <p className="sub access-intro">Names like <code>SAGEOX_TOKEN</code> become environment variables in the sandbox. Other names (e.g. <code>linear.key</code>) stay in Tahoma and are only used by the connection proxy.
        {!!d.sandbox_env?.length && <> Names marked <em>deployment</em> are copied into every coworker's sandbox (<code>TAHOMA_SANDBOX_ENV</code>); saving one here with the same name, such as <code>{d.sandbox_env[0]}</code>, overrides it for {name}.</>}
      </p>
      {groups.length ? <div className="secret-groups">
        {groups.map(g => <div key={g.label + g.cls} className="secret-group">
          <span className="secret-group-label">{g.label}</span>
          <div className="row">{g.names?.map(key => <span key={key} className={g.cls}><code>{key}</code></span>)}</div>
        </div>)}
      </div> : <div className="cfg-empty">No secrets set for {name}.</div>}
      <form className="row secret-form" onSubmit={save}>
        <input id="sname" name="Name" className="secret-name" placeholder="NAME" autoComplete="off" />
        <input id="sval" name="Value" className="secret-val" type="password" placeholder="value" autoComplete="off" />
        <button type="submit" disabled={saving}>Save secret</button>
      </form>
    </section>

    <TemporaryAccess d={d} base={base} />
    <section className="panel cfg-card" aria-labelledby="access-repos-title">
      <div className="cfg-card-head">
        <h2 id="access-repos-title">Repositories</h2>
        {!!repos.length && <span className="badge">{repos.length}</span>}
      </div>
      {repos.length ? <>
        <div className="row">{repos.map(repo => {
          const url = d.repo_links[repo];
          return url ? <a key={repo} className="badge" href={url} target="_blank" rel="noopener">{url.replace(/^https?:\/\/[^/]+\//, "")}</a>
            : <span key={repo} className="badge">{repo}</span>;
        })}</div>
        <p className="sub access-foot">Cloned with the <code>GITHUB_TOKEN</code> secret; each conversation gets its own worktree.</p>
      </> : <div className="cfg-empty">No repositories configured.</div>}
    </section>
  </div>;
}
