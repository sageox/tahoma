import { auditLog } from "./audit";
import { skillPicker } from "./skills";
import { groupOptions } from "./groups";
import {
  fileLang,
  fileLangLabel,
  highlightCode,
  renderMarkdownFile,
} from "./highlight";
import {
  $,
  ago,
  api,
  apiText,
  errorMessage,
  esc,
  icon,
  js,
  labelRecords,
  later,
  logo,
  money,
  onCtrlEnter,
  openModal,
  pager,
  pic,
  stateBadge,
  statusLine,
  tableBox,
  toast,
} from "./lib";
import { mdPage } from "./markdown";
import { go, nav, setNavigation, sidebar } from "./nav";
import { coworkerById, state } from "./state";
import type {
  Channel,
  Connection,
  ConversationListItem,
  CoworkerConfig,
  CoworkerDetail,
  CoworkerRecord,
  CoworkerSummary,
  Grant,
  ImportState,
  ImportedFolder,
  MemoryFile,
  ModelOption,
  PagedResponse,
  ResourceHistoryResponse,
  ResourceSample,
  ResourceStats,
  Revision,
  Schedule,
  SignInStatus,
  SlackEventRow,
} from "./types";
import {
  choiceRisk,
  configNote,
  createConfirm,
  cronWords,
  formKeyProblem,
  imageRisk,
  importAfter,
  importedImageWarns,
  nameHTML,
  nextRunWords,
  plainTitle,
  readTahomaJSON,
  serviceName,
  setupRisk,
} from "./words";

const cwURL = (id: string, path = ""): string => "/api/coworkers/" + encodeURIComponent(id) + path;

type OpsSubTab = "activity" | "slack-events" | "resources" | "terminal";
const OPS_SUB_TABS: readonly OpsSubTab[] = ["activity", "slack-events", "resources", "terminal"];
const isOpsSubTab = (v: string | undefined): v is OpsSubTab =>
  !!v && (OPS_SUB_TABS as readonly string[]).includes(v);

interface ResourceMetric {
  name: string;
  icon: string;
  read: (s: ResourceStats) => number;
  unit: string;
  format: (v: number) => string;
  capacity?: string;
  total?: number;
  limit?: number;
}

const rootName = () => esc(coworkerById("tahoma")?.Name || "the root coworker");

export async function coworker(id: string, tab: string, arg?: string): Promise<void> {
  const n = state.navs;
  const base = cwURL(id);
  // Map legacy top-level tab URLs onto the consolidated 5-tab layout so bookmarks,
  // alerts and links (/schedules, /activity, /slack-events, /resources, /terminal) stay valid.
  let activeTab = tab;
  let opsSub: OpsSubTab = "activity";
  let focusSchedules = false;
  if (tab === "schedules") {
    activeTab = "config";
    focusSchedules = true;
  } else if (isOpsSubTab(tab)) {
    activeTab = "ops";
    opsSub = tab;
  } else if (tab === "ops") {
    activeTab = "ops";
    opsSub = isOpsSubTab(arg) ? arg : "activity";
  }

  const d = await api<CoworkerDetail>(
    base + (activeTab === "access" || activeTab === "config" ? "?tab=" + activeTab : "")
  );
  if (n !== state.navs) return;
  const c = d.coworker;
  const cfg = d.config;
  const monitored = ["e2b", "nitro"].includes(cfg.sandbox);
  const tabs = ["conversations", "config", "memory", "access", "ops"];
  const tabLabel: Record<string, string> = { ops: "Ops" };
  const x: Partial<CoworkerSummary> = coworkerById(id) || {};
  const about = intro(cfg.instructions, c.Name);
  const slack = slackState(id, c, d);
  const onResources = activeTab === "ops" && opsSub === "resources";

  $<HTMLElement>("#main")!.innerHTML = `
    <div class="head">${pic(x.Picture)}
      <div class="name"><h1>${esc(c.Name)}</h1>${id === "tahoma" ? "" : `<button id="renamebtn" title="Rename" aria-label="Rename ${esc(c.Name)}" onclick="renameCoworker(${js(id)},${js(c.Name)},${js(cfg.handle)})">${icon("pencil")}</button>`}</div>
      <div class="role" title="${esc(about)}">${esc(about)}</div>
      <div class="now ${esc(x.State)}"><span class="dot ${esc(x.State)}"></span>${esc(doing(x))}</div>
      <div class="acts">${state.calls ? `<button class="callbtn" onclick="startCall(${js(id)},${js(c.Name)})">${icon("phone")}Call</button>` : ""}
        ${c.PausedAt || id === "tahoma" ? "" : `<button onclick="pause(${js(id)},${js(c.Name)},true)">${icon("pause")}Pause</button>`}
        ${id === "tahoma" ? "" : `<button class="danger" onclick="deleteCoworker(this,${js(id)},${js(c.Name)})">${icon("trash-2")}Delete</button>`}</div>
      <dl class="about tile"><dt>Model</dt><dd>${logo(cfg.harness, d.turn_model || cfg.model)}</dd><dt>Sandbox</dt><dd>${logo(cfg.sandbox, cfg.image)}</dd>
        <dt>Slack</dt><dd class="${slack.cls}">${slack.fact}</dd><dt>Revision</dt><dd><a href="/c/${esc(id)}/config">r${c.Revision} · Config →</a></dd>
        <dt id="groupdt" ${state.groups.length ? "" : "hidden"}><label for="groupsel">Group</label></dt><dd id="groupdd" ${state.groups.length ? "" : "hidden"}><select id="groupsel" data-cw="${esc(id)}" onchange="moveToGroup(this.dataset.cw, +this.value)">${groupOptions(id)}</select></dd></dl></div>
    ${
      c.PausedAt
        ? `<div class="tile row notice paused"><div class="grow"><b>Paused by ${nameHTML(c.PausedBy)} ${ago(c.PausedAt)}.</b>
      ${esc(c.Name)} takes no turns until it is resumed: a Slack message gets a reply saying it is paused, and its schedules are skipped.</div>
      <button class="primary" onclick="pause(${js(id)},${js(c.Name)},false)">${icon("play")}Resume</button></div>`
        : ""
    }
    ${slack.notice}
    ${sandboxNotice(id, c, cfg, d)}
    ${monitored && !onResources ? '<div id="resource-warning" role="status"></div>' : ""}
    <div class="tabs">${tabs
      .map(
        (t) =>
          `<a href="/c/${esc(id)}/${t}" class="${t === activeTab ? "on" : ""}">${esc(tabLabel[t] || t[0].toUpperCase() + t.slice(1))}</a>`
      )
      .join("")}</div>
    <div id="tab"></div>`;

  const el = $<HTMLElement>("#tab")!;
  const warning = $<HTMLElement>("#resource-warning");
  let opsBody: HTMLElement | null = null;
  if (activeTab === "ops") {
    const opsTabs: Array<{ id: OpsSubTab; label: string }> = [
      { id: "activity", label: "Activity" },
      { id: "slack-events", label: "Slack events" },
      ...(monitored
        ? [
            { id: "resources" as const, label: "Resources" },
            { id: "terminal" as const, label: "Terminal" },
          ]
        : []),
    ];
    el.innerHTML = `<div class="subtabs" role="navigation" aria-label="Operations views">${opsTabs
      .map(
        (st) =>
          `<a href="/c/${esc(id)}/ops/${st.id}" class="${st.id === opsSub ? "on" : ""}">${esc(st.label)}</a>`
      )
      .join("")}</div><div id="ops-body"></div>`;
    opsBody = $<HTMLElement>("#ops-body")!;
    if (opsSub === "resources") {
      opsBody.innerHTML = monitored
        ? '<section id="resources" aria-label="Sandbox resources"><p class="resource-empty">Loading readings…</p></section>'
        : '<div class="empty">Resource readings are available for E2B and Nitro sandboxes.</div>';
    }
  }
  const reading = $<HTMLElement>("#resources");
  let samples: ResourceSample[] = [];
  let lastRead = 0;
  let refreshing = false;

  const refresh = async () => {
    if (refreshing) return;
    refreshing = true;
    try {
      if (warning) {
        const sample = await api<ResourceSample | null>(base + "/resources");
        const low = sample
          ? resourceMetrics(sample.stats).filter((m) => m.limit != null && m.read(sample.stats) < m.limit)
          : [];
        warning.innerHTML =
          sample && low.length
            ? `<p class="resource-alert">${icon("triangle-alert")}
          <strong>${low.map((m) => "Low " + m.name.toLowerCase() + " · " + m.format(m.read(sample.stats)) + " " + m.unit).join(" / ")}</strong>
          <span>Measured ${ago(sample.at)}</span><a href="/c/${esc(id)}/ops/resources">View resources →</a></p>`
            : "";
        return;
      }
      if (!reading) return;
      // Re-read the last two minutes in case concurrent probes finished out of order.
      const since = lastRead - 120;
      const { latest: sample, history: recent, end } = await api<ResourceHistoryResponse>(
        base + "/resources?history=24h&since=" + since
      );
      samples = samples.filter((p) => p.at >= end - 86400 && p.at < since).concat(recent);
      lastRead = end;
      reading.innerHTML = resourceSummary(sample, samples, end);
    } catch {
      if (reading) reading.innerHTML = '<p class="resource-empty">Resource readings are unavailable.</p>';
    } finally {
      refreshing = false;
    }
  };

  const readings = () => {
    if (monitored) {
      state.timer = setInterval(() => {
        if (!document.hidden && !state.leaving) void refresh();
      }, 30000);
    }
  };
  if (monitored) void refresh();

  // While a move runs, the page looks every 3 seconds. Once it is done, only the notice is
  // drawn again: a redraw of the page would lose edits on the Config tab or a draft.
  if (d.sandbox_moving) {
    state.timer = setInterval(async () => {
      if (document.hidden || state.leaving) return;
      const latest = await api<CoworkerDetail>(base).catch(() => null);
      if (!latest || latest.sandbox_moving || n !== state.navs) return;
      if (state.timer) clearInterval(state.timer);
      state.timer = null;
      await redrawNotice(id, latest);
      if (monitored) void refresh();
      readings();
    }, 3000);
  } else {
    readings();
  }

  if (activeTab === "conversations") {
    el.innerHTML = `
      <div class="composer" style="position:static;padding-top:0"><textarea id="first" rows="2" placeholder="Start a conversation with ${esc(c.Name)}…"></textarea><button class="primary" onclick="startChat(${js(id)})">${icon("send")}Send</button></div>
      <div class="filters" id="conv-filters">
        <input id="cq" placeholder="Search conversation titles…" aria-label="Search conversation titles">
        <div id="conv-pages" hidden><div class="row" role="group" aria-label="Conversation pages">
          <button id="conv-prev">Previous</button><span class="sub" role="status"></span><button id="conv-next">Next</button>
        </div></div>
      </div><div id="convs"></div>`;
    onCtrlEnter($<HTMLTextAreaElement>("#first")!, () => void startChat(id));
    const cq = $<HTMLInputElement>("#cq")!;
    const container = $("#convs")!;
    const pages = $("#conv-pages")!;
    const prev = $<HTMLButtonElement>("#conv-prev")!;
    const next = $<HTMLButtonElement>("#conv-next")!;
    // Keep only the starting cursor of each visited page. Back from a conversation
    // restores the search and page without fetching all the preceding rows.
    cq.value = history.state?.q || "";
    let request = 0;
    const load = async (cursors: string[]) => {
      if (n !== state.navs) return;
      const current = ++request;
      const q = cq.value;
      const params = new URLSearchParams({ q, before: cursors.at(-1)!, limit: "10" });
      prev.disabled = next.disabled = true;
      let page: PagedResponse<ConversationListItem>;
      try {
        page = await api(`${base}/conversations?${params}`);
      } catch (e) {
        if (current !== request || n !== state.navs) return;
        pages.hidden = true;
        container.innerHTML = `<div class="empty">${esc(errorMessage(e))} <button>Retry</button></div>`;
        $("button", container)!.onclick = () => void load(cursors);
        return;
      }
      if (current !== request || n !== state.navs) return;
      history.replaceState({ q, cursors }, "");
      pages.hidden = cursors.length === 1 && !page.next;
      $("[role=status]", pages)!.textContent = `Page ${cursors.length}`;
      prev.disabled = cursors.length === 1;
      next.disabled = !page.next;
      prev.onclick = () => void load(cursors.slice(0, -1));
      next.onclick = () => void load([...cursors, page.next]);
      const vs = page.rows || [];
      container.innerHTML = vs.length
        ? tableBox(
            "Conversations",
            `<th>Conversation</th><th>Where</th><th class="num">Turns</th><th class="num">Cost</th><th>Last</th><th>Updated</th>`,
            vs
              .map(
                (v) =>
                  `<tr class="click" onclick="go('/conv/${v.ID}')"><td class="full">${esc(plainTitle(v.Title) || "(untitled)")}<div data-status="${v.ID}"></div></td><td>${v.Channel ? `<span class="badge">Slack ${esc(v.ChannelName || v.Channel)}</span>` : `<span class="badge">web</span>`}</td><td class="num">${v.Runs}</td><td class="num">${money(v.Cost)}</td><td>${v.LastState ? stateBadge(v.LastState) : ""}</td><td class="sub">${ago(v.Updated)}</td></tr>`
              )
              .join("")
          )
        : cursors.length > 1
          ? '<div class="empty">No conversations left on this page.</div>'
          : q
            ? `<div class="empty">No conversation title has “${esc(q)}”.</div>`
            : `<div class="empty">No conversations yet. Mention ${esc(c.Name)} in Slack or start one above.</div>`;
      labelRecords(container);
      for (const v of vs) {
        if (v.Status) $(`[data-status="${v.ID}"]`, container)?.replaceChildren(statusLine(v.Status));
      }
      if (el.getBoundingClientRect().top < 0) el.scrollIntoView();
    };
    const search = later(() => void load([""]));
    cq.oninput = () => {
      request++;
      prev.disabled = next.disabled = true;
      search();
    };
    void load(history.state?.cursors || [""]);
  } else if (activeTab === "config") {
    const root = id === "tahoma";
    const { instructions, files, voice, ...settings } = cfg; // the voice has its own field
    cfgFiles = { "AGENTS.md": instructions || "", "SOUL.md": "", "setup.sh": "", ...(files || {}) };
    cfgSavedFiles = structuredClone(cfgFiles);
    cfgRawText = JSON.stringify(settings, null, 2);
    cfgSavedRaw = cfgRawText;
    cfgSavedVoice = voice || "";
    cfgRawError = "";
    cfgCoworkerID = id;
    cfgCoworkerName = c.Name;
    cfgNextRev = c.Revision + 1;
    cfgReadOnly = root;
    cfgFileMode = new Map();
    const scheds = d.schedules || [];
    const nowS = Date.now() / 1000;
    const populatedCount = Object.values(cfgFiles).filter((v) => v.trim()).length + 1; // +1 for tahoma.json
    el.innerHTML = `
      <div class="split config">
        <div class="cfg-main">
          ${
            root
              ? `<div class="tile row notice paused" style="margin-top:0"><div class="grow">${esc(c.Name)}'s config is set in code and applied on startup: its files live in <code>internal/tahoma/root/</code>, and its harness, sandbox and image come from <code>TAHOMA_DEFAULT_*</code> settings.</div></div>`
              : ""
          }
          <section class="panel cfg-card" aria-labelledby="cfg-files-title">
            <div class="cfg-card-head">
              <h2 id="cfg-files-title">Files &amp; config</h2>
              <span class="badge" id="cfgfiles-count">${populatedCount} ${populatedCount === 1 ? "file" : "files"}</span>
              <button type="button" class="btn-subtle cfg-head-action" onclick="location.href=${js(base + "/export")}" title="Download AGENTS.md, SOUL.md, skills/, setup.sh, tahoma.json and memory/. Secrets stay here.">${icon("download")}Export bundle</button>
            </div>
            <div class="cfg-files" id="cfgfiles"></div>
            ${root ? "" : '<div id="cfg-skills"></div>'}
            <div id="cfg-files-dirty" class="cfg-inline-save cfg-dirty-bar" hidden></div>
            ${
              root
                ? ""
                : `<div class="cfg-files-add">
              <div class="row"><input id="newfile" placeholder="Add a skill by name, or a file path: skills/triage/scripts/check.py"><button type="button" onclick="addFile()">${icon("plus")}Add</button></div>
              <div class="sub cfg-hint">Skills follow the Agent Skills format for Claude Code, Codex and OpenCode (requires docker, e2b, nitro, daytona or rex sandbox).</div>
            </div>`
            }
          </section>
          ${
            root
              ? `<section class="panel cfg-card" aria-labelledby="cfg-root-settings">
            <div class="cfg-card-head"><h2 id="cfg-root-settings">Behavior</h2></div>
            <div class="cfg-row cfg-row-inline"><div class="cfg-row-info"><h3>Voice on calls</h3></div><div class="cfg-row-ctrl"><span class="sub">${esc(d.voice)}</span></div></div>
          </section>`
              : configForm(id, c.Name, d, voice, c.Revision + 1)
          }
          <section class="panel cfg-card${focusSchedules ? " cfg-highlight" : ""}" id="cfg-schedules" aria-labelledby="cfg-scheds-title">
            <div class="cfg-card-head">
              <h2 id="cfg-scheds-title">Schedules</h2>
              <span class="badge" id="cfg-scheds-count"${scheds.length ? "" : " hidden"}>${scheds.length}</span>
              <span class="badge">live</span>
              <span class="sub cfg-head-sub">Changes apply immediately (not part of revisions)</span>
            </div>
            <div id="cfg-scheds-body">${renderSchedulesList(scheds, c.Name, nowS)}</div>
          </section>
        </div>
        <aside class="cfg-side">
          ${
            root
              ? ""
              : `<section class="panel cfg-card cfg-ask" aria-labelledby="askh-title">
            <h3 id="askh-title"><label for="askh">Ask ${rootName()} to change it</label></h3>
            <textarea id="askh" rows="2" placeholder="Connect it to Linear, or give it a daily summary at 9"></textarea>
            <div class="cfg-ask-foot">
              <span class="sub">Starts a chat with ${rootName()}; its change becomes a new revision.</span>
              <button type="button" onclick="askRoot(${js(id)},${js(c.Name)})">${icon("send")}Ask</button>
            </div>
          </section>`
          }
          <section class="cfg-revs" aria-labelledby="cfg-revs-title">
            <div class="cfg-side-head"><h2 id="cfg-revs-title">Revisions</h2><span class="badge" id="cfg-cur-rev" data-rev="${c.Revision}">r${c.Revision}</span></div>
            <div id="revs"></div>
          </section>
        </aside>
      </div>`;
    if (!root) startConfigForm(id, c.Name, d, settings);
    drawFiles(c.Name, root);
    if (focusSchedules) {
      requestAnimationFrame(() =>
        $("#cfg-schedules")?.scrollIntoView({ behavior: "smooth", block: "start" })
      );
    }
    const revs = pager<Revision>(
      $<HTMLElement>("#revs")!,
      (next) => `${base}/revisions?before=${next || ""}`,
      (rs) =>
        rs
          .map(
            (r) => `
          <div class="tile rev-item"><div class="row"><b>r${r.N}</b>${r.N === c.Revision ? `<span class="badge ok">current</span>` : ""}<span class="grow"></span><span class="sub">${ago(r.CreatedAt)}</span></div>
          <div class="sub rev-note">${nameHTML(r.Author)}${r.Note ? `: ${esc(r.Note)}` : ""}</div>
          <div class="row rev-acts"><button class="btn-sm" onclick="showDiff(${r.N})">${icon("git-compare")}Changes</button>${root || r.N === c.Revision ? "" : `<button class="btn-sm" onclick="rollback(${js(id)},${r.N})">${icon("history")}Restore</button>`}</div></div>`
          )
          .join(""),
      ""
    );
    // showDiff shows what revision revN changed: revision revN-1's config beside revN's. Each Rename and
    // reviseFrom numbers its revision one past the last. revN-1 is loaded unless revN is the last row
    // loaded; then it is the first row of the page of revisions before revN. The dialog opens before
    // that page is read, so a second click lands on it instead of opening another.
    window.showDiff = async (revN: number) => {
      const m = openModal(
        `<div class="wide"><div class="row"><h1 id="diff-title" class="grow" tabindex="-1" autofocus>Changes in r${revN}</h1><button onclick="this.closest('.modal').close()">Close</button></div></div>`,
        { labelBy: "diff-title", page: id }
      );
      const parseConfig = (r?: Revision) => (r ? (JSON.parse(r.Config) as CoworkerConfig) : undefined);
      let prev = revs.rows.find((row) => row.N === revN - 1);
      if (revN > 1 && !prev) {
        try {
          prev = (await api<{ rows: Revision[] }>(`${base}/revisions?before=${revN}`)).rows[0];
        } catch (e) {
          m.close();
          toast(errorMessage(e));
          return;
        }
      }
      const curRev = revs.rows.find((row) => row.N === revN);
      $<HTMLElement>(".wide", m)?.insertAdjacentHTML(
        "beforeend",
        configDiff(parseConfig(prev), parseConfig(curRev), revN - 1, revN)
      );
    };
    window.addFile = () => {
      const input = $<HTMLInputElement>("#newfile");
      if (!input) return;
      const v = input.value.trim();
      if (!v) return;
      const p = v === SETTINGS_FILE ? SETTINGS_FILE : v.includes("/") ? v : `skills/${v}/SKILL.md`;
      input.value = "";
      if (p === SETTINGS_FILE) {
        cfgFileMode.set(SETTINGS_FILE, "write");
        drawFiles(c.Name, false, SETTINGS_FILE);
        $<HTMLTextAreaElement>("#cfg")?.focus();
        return;
      }
      if (!(p in cfgFiles)) {
        cfgFiles[p] = v.includes("/")
          ? ""
          : `---\nname: ${v}\ndescription: What this skill does, and when to use it.\n---\n\n`;
      }
      cfgFileMode.set(p, "write");
      drawFiles(c.Name, false, p);
      $<HTMLTextAreaElement>(`#cfgfiles textarea[data-path="${CSS.escape(p)}"]`)?.focus();
    };
  } else if (activeTab === "memory") {
    el.innerHTML = `<div class="split"><div><div class="filters"><input id="fq" placeholder="Filter by path…"></div><div class="files" id="files"></div></div><div class="viewer" id="file">Select a file.</div></div>
      <div class="sub" style="margin-top:8px">Copied from the coworker's <code>memory/</code> git repo after each turn, so it survives the sandbox.</div>`;
    let open = arg ? decodeURIComponent(arg) : "";
    const show = async (path: string) => {
      open = path;
      const fileEl = $("#file");
      if (!fileEl) return;
      try {
        fileEl.textContent = await apiText(`${base}/file?path=${encodeURIComponent(path)}`);
      } catch (e) {
        if (!state.leaving) fileEl.textContent = errorMessage(e);
      }
    };
    // Opening a file leaves the list as it is: its filter, and the pages loaded.
    window.openFile = (a: HTMLAnchorElement) => {
      history.pushState(null, "", a.href);
      document.querySelectorAll("#files a.on").forEach((item) => item.classList.remove("on"));
      a.classList.add("on");
      if (a.dataset.path) void show(a.dataset.path);
    };
    const load = () =>
      pager<MemoryFile>(
        $<HTMLElement>("#files")!,
        (next) =>
          `${base}/files?` +
          new URLSearchParams({ q: $<HTMLInputElement>("#fq")?.value || "", after: next || "" }),
        (fs) =>
          fs
            .map(
              (f) =>
                `<a href="/c/${esc(id)}/memory/${encodeURIComponent(f.Path)}" data-path="${esc(f.Path)}" class="${f.Path === open ? "on" : ""}" onclick="openFile(this); return false">${esc(f.Path)} <span class="sub">${f.Size}B</span></a>`
            )
            .join(""),
        `<div class="sub" style="padding:6px 10px">${$<HTMLInputElement>("#fq")?.value ? "No path matches." : "No memory yet. Coworkers keep markdown notes in <code>$TAHOMA_HOME/memory</code>; they appear here after a turn."}</div>`
      );
    const fq = $<HTMLInputElement>("#fq");
    if (fq) fq.oninput = later(load);
    load();
    if (open) void show(open);
  } else if (activeTab === "access") {
    const cwSecrets = d.secrets || [];
    const globalSecrets = d.global_secrets || [];
    const sandboxEnv = d.sandbox_env || [];
    const repos = cfg.repos || [];
    const conns = cfg.connections || [];
    const notReadyCount = (d.not_ready || []).length;
    el.innerHTML = `<div class="access-stack">
      <section class="panel cfg-card" aria-labelledby="access-conns-title">
        <div class="cfg-card-head">
          <h2 id="access-conns-title">Connections</h2>
          ${conns.length ? `<span class="badge">${conns.length}</span>` : ""}
          ${notReadyCount ? `<span class="badge warn">${notReadyCount} needs attention</span>` : ""}
        </div>
        <p class="sub access-intro">Services ${esc(c.Name)} can call through Tahoma's proxy. Each sign-in belongs to ${esc(c.Name)} alone; every call is logged in <a href="/c/${esc(id)}/ops/activity">Ops → Activity</a>.</p>
        <div id="access-conns">${renderAccessConnections(id, c.Name, d)}</div>
      </section>

      <section class="panel cfg-card" aria-labelledby="access-secrets-title">
        <div class="cfg-card-head">
          <h2 id="access-secrets-title">Secrets</h2>
          ${cwSecrets.length ? `<span class="badge ok">${cwSecrets.length} set</span>` : ""}
        </div>
        <p class="sub access-intro">Names like <code>SAGEOX_TOKEN</code> become environment variables in the sandbox. Other names (e.g. <code>linear.key</code>) stay in Tahoma and are only used by the connection proxy.${sandboxEnv.length ? ` Names marked <em>deployment</em> are copied into every coworker's sandbox (<code>TAHOMA_SANDBOX_ENV</code>); saving one here with the same name, such as <code>${esc(sandboxEnv[0])}</code>, overrides it for ${esc(c.Name)}.` : ""}</p>
        ${
          cwSecrets.length || globalSecrets.length || sandboxEnv.length
            ? `<div class="secret-groups">
          ${cwSecrets.length ? `<div class="secret-group"><span class="secret-group-label">${esc(c.Name)}</span><div class="row">${cwSecrets.map((name) => `<span class="badge ok"><code>${esc(name)}</code></span>`).join("")}</div></div>` : ""}
          ${globalSecrets.length ? `<div class="secret-group"><span class="secret-group-label">Global</span><div class="row">${globalSecrets.map((name) => `<span class="badge"><code>${esc(name)}</code></span>`).join("")}</div></div>` : ""}
          ${sandboxEnv.length ? `<div class="secret-group"><span class="secret-group-label">Deployment</span><div class="row">${sandboxEnv.map((name) => `<span class="badge"><code>${esc(name)}</code></span>`).join("")}</div></div>` : ""}
        </div>`
            : `<div class="cfg-empty">No secrets set for ${esc(c.Name)}.</div>`
        }
        <form class="row secret-form" onsubmit="event.preventDefault();setSecret(${js(id)})">
          <input id="sname" class="secret-name" placeholder="NAME" autocomplete="off">
          <input id="sval" class="secret-val" type="password" placeholder="value" autocomplete="off">
          <button type="submit">Save secret</button>
        </form>
      </section>

      ${temporaryAccess(d)}

      <section class="panel cfg-card" aria-labelledby="access-repos-title">
        <div class="cfg-card-head">
          <h2 id="access-repos-title">Repositories</h2>
          ${repos.length ? `<span class="badge">${repos.length}</span>` : ""}
        </div>
        ${
          repos.length
            ? `<div class="row">${repos
                .map((r) => {
                  const u = d.repo_links[r];
                  return u
                    ? `<a class="badge" href="${esc(u)}" target="_blank" rel="noopener">${esc(u.replace(/^https?:\/\/[^/]+\//, ""))}</a>`
                    : `<span class="badge">${esc(r)}</span>`;
                })
                .join("")}</div>
              <p class="sub access-foot">Cloned with the <code>GITHUB_TOKEN</code> secret; each conversation gets its own worktree.</p>`
            : `<div class="cfg-empty">No repositories configured.</div>`
        }
      </section>
    </div>`;
    bindAccessConnect(id);
  } else if (activeTab === "ops" && opsBody) {
    if (opsSub === "activity") {
      auditLog(
        opsBody,
        id,
        `<div class="sub" style="margin-bottom:10px">Everything done to or by ${esc(c.Name)}: config changes, secrets set, services connected and revoked, terminals opened in its sandbox, and every call it made to a connected service.</div>`
      );
    } else if (opsSub === "slack-events") {
      opsBody.innerHTML = `<div class="sub" style="margin-bottom:10px">Recent Slack events delivered to ${esc(c.Name)} (kept for 24 hours; raw payloads are never shown).</div>
        <div class="filters">
          <select id="sestate">
            <option value="dropped_or_failed">Dropped &amp; failed</option>
            <option value="dropped">Dropped</option>
            <option value="failed">Retrying (failed)</option>
            <option value="all">All events</option>
          </select>
          <input id="seq" placeholder="Search channel, thread, type…">
        </div>
        <div id="serows"></div>`;
      const badge = (e: SlackEventRow) =>
        e.state === "done"
          ? `<span class="badge ok">done</span>`
          : e.state === "dropped"
            ? `<span class="badge bad">dropped</span>`
            : e.error
              ? `<span class="badge warn">retrying${e.attempts ? ` (${e.attempts})` : ""}</span>`
              : `<span class="badge run">received</span>`;
      const chan = (e: SlackEventRow) =>
        e.channel_name && e.channel ? `#${e.channel_name} (${e.channel})` : e.channel || "—";
      const kind = (e: SlackEventRow) =>
        e.subtype ? `${e.event_type}/${e.subtype}` : e.event_type || "—";
      const tsCell = (e: SlackEventRow) =>
        e.thread_ts && e.ts && e.thread_ts !== e.ts
          ? `<code>${esc(e.thread_ts)}</code> <span class="sub">· ${esc(e.ts)}</span>`
          : `<code>${esc(e.thread_ts || e.ts || "—")}</code>`;
      const load = () =>
        pager<SlackEventRow>(
          $<HTMLElement>("#serows")!,
          (next) =>
            `${base}/slack-events?` +
            new URLSearchParams({
              state: $<HTMLSelectElement>("#sestate")?.value || "",
              q: $<HTMLInputElement>("#seq")?.value || "",
              before: next || "",
            }),
          (rows) =>
            tableBox(
              "Slack events",
              `<th>When</th><th>Channel</th><th>Thread / TS</th><th>Event</th><th>State</th><th>Reason</th>`,
              rows
                .map(
                  (e) =>
                    `<tr><td class="sub">${ago(e.updated_at)}</td><td>${esc(chan(e))}</td><td>${tsCell(e)}</td><td><code>${esc(kind(e))}</code></td><td>${badge(e)}</td><td class="full">${esc(e.error || (e.state === "done" ? "Turn queued" : ""))}</td></tr>`
                )
                .join("")
            ),
          `<div class="empty">No matching Slack events in the last 24 hours.</div>`
        );
      const sestate = $<HTMLSelectElement>("#sestate");
      const seq = $<HTMLInputElement>("#seq");
      if (sestate) sestate.onchange = load;
      if (seq) seq.oninput = later(load);
      load();
    } else if (opsSub === "terminal") {
      if (!monitored) {
        opsBody.innerHTML = `<div class="empty">Terminal is available for E2B and Nitro sandboxes.</div>`;
      } else {
        opsBody.innerHTML = `<div class="sub">A shell in ${esc(c.Name)}'s sandbox, as the user its turns run as, with none of its secrets in the environment. Leaving this tab ends the shell; opening one shows in Activity.</div><div class="term" id="term"></div>`;
        await terminal(id, $<HTMLElement>("#term")!);
      }
    }
  }
}

// intro is the start of AGENTS.md, up to its first subheading, as plain text: its markdown marks
// dropped, the lines of a paragraph (often wrapped mid-sentence) joined with spaces, a heading
// and each paragraph joined as sentences, and the coworker's name left off the front, as a
// heading like "# Finch: triages Sentry" has it.
function intro(mdText: string | undefined, name: string): string {
  let t = (mdText || "")
    .slice(0, 1000)
    .split(/\n#{2,}\s/)[0]
    .replace(/^#+\s+(.*)$/gm, "$1\n")
    .split(/\n\s*\n/)
    .map((p) => p.replace(/[`*]/g, "").replace(/\s+/g, " ").trim())
    .filter(Boolean)
    .reduce((a, p) => (a ? a + (/[.!?:;]$/.test(a) ? " " : ". ") + p : p), "");
  if (t.toLowerCase().startsWith(name.toLowerCase()))
    t = t.slice(name.length).replace(/^\s*[.:—–-]\s*/, "");
  return t.charAt(0).toUpperCase() + t.slice(1);
}

// doing is what the coworker x (in /api/overview's list) is doing, as the sidebar last loaded it.
const doing = (x: Partial<CoworkerSummary>): string =>
  x.State === "running"
    ? (x.Running || 0) > 1
      ? `Running ${x.Running} turns`
      : "Running"
    : x.State === "queued"
      ? "Queued"
      : x.State === "paused"
        ? "Paused"
        : x.LastActive
          ? "Idle · active " + ago(x.LastActive)
          : "Idle";

// slackState is Slack's line in the About box and, when a person has something to do, a notice
// with the action: install the coworker's app, reinstall it for scopes it lacks, or create it.
function slackState(
  id: string,
  c: CoworkerRecord,
  d: CoworkerDetail
): { cls: string; fact: string; notice: string } {
  const notice = (text: string, button: string) =>
    `<div class="tile row notice"><div class="grow">${text}</div>${button}</div>`;
  if ((c.SlackState === "installed" || c.SlackState === "needs_reinstall") && !d.reinstall)
    return { cls: "ok", fact: icon("circle-check") + "Installed", notice: "" };
  if (d.install_url) {
    const abandoned = c.SlackState === "abandoned";
    const fact = d.reinstall ? "Needs reinstall" : abandoned ? "Install timed out" : "Not installed";
    const msg = d.reinstall
      ? `<b>Its Slack app needs new permissions.</b> Reinstall it to grant them.`
      : abandoned
        ? `<b>Its Slack app install timed out.</b> Install its app so people can mention ${esc(c.Name)}.`
        : `<b>Not in Slack yet.</b> Install its app so people can mention ${esc(c.Name)}.`;
    return {
      cls: "warn",
      fact: icon("triangle-alert") + fact,
      notice: notice(
        msg,
        `<button onclick="window.open(${js(d.install_url)}, '_blank')">${d.reinstall ? "Reinstall" : "Install"} in Slack →</button>`
      ),
    };
  }
  return {
    cls: "",
    fact: "No app",
    notice: d.slack_ready
      ? notice(
          `<b>No Slack app yet.</b> Create one so ${esc(c.Name)} can join Slack.`,
          `<button onclick="createApp(${js(id)})">Create Slack app</button>`
        )
      : "",
  };
}

function temporaryAccess(d: CoworkerDetail): string {
  const cfg = d.config;
  const accounts = Object.entries(cfg.aws || {}).sort(([a], [b]) => a.localeCompare(b));
  const dm = cfg.tailnet_dm;
  const threads = d.tailnet_threads || [];
  const unverified = d.tailnet_unverified || [];
  const aws =
    accounts.length || cfg.aws_role || d.aws_last_issued
      ? `<div class="access-subcard access-service">
    ${logo("AWS")}<div><b>AWS</b>
    ${
      accounts.length
        ? `<div class="sub">This agent can request one-hour credentials during a turn.</div>
      ${accounts
        .map(
          ([account, grant]) =>
            `<div class="access-line"><code>${esc(account)}</code>${grant.policies?.length ? " · " + grant.policies.map(esc).join(", ") : ""}
        ${grant.statements?.length ? `<details><summary>Inline permissions</summary><pre>${esc(JSON.stringify(grant.statements, null, 2))}</pre></details>` : ""}</div>`
        )
        .join("")}`
        : ""
    }
    ${cfg.aws_role ? `<div class="sub">Alert-triggered turns can assume <code>${esc(cfg.aws_role)}</code> for up to one hour.</div>` : ""}
    ${d.aws_last_issued ? `<div class="sub">Last issued · ${esc(d.aws_last_issued)}</div>` : ""}
    </div></div>`
      : "";
  const tailscale =
    d.tailnet_enabled || dm || unverified.length
      ? `<div class="access-subcard access-service">
    ${logo("Tailscale")}<div><b>Tailscale</b>
    <div class="sub">${d.tailnet_enabled ? "A manager can approve tailnet access for a Slack thread for eight hours." : "Tailnet enrollment is unavailable for this agent."}</div>
    ${dm ? `<div class="access-line">Standing DM configuration · <a href="/conv/${esc(dm.conversation)}">Conversation #${esc(dm.conversation)}</a> · operator ${esc(d.tailnet_operator || dm.operator)}</div>` : ""}
    ${unverified.map((u) => `<div class="access-line"><span class="badge warn">unverified device</span> Run #${esc(u.run_id)}${u.node_hash ? ` · device ${esc(u.node_hash)}` : ""} <button class="btn-sm" onclick="markTailnetDeviceGone(${js(d.coworker.ID)}, ${Number(u.run_id)})">Mark device gone</button></div>`).join("")}
    ${threads.map((t) => `<div class="access-line"><a href="/conv/${esc(t.id)}">${esc(t.title || "Thread #" + t.id)}</a> · approved by ${esc(t.by)} until ${esc(new Date(t.until * 1000).toLocaleString())}</div>`).join("")}
    </div></div>`
      : "";
  return `<section class="panel cfg-card" aria-labelledby="access-temp-title">
    <div class="cfg-card-head"><h2 id="access-temp-title">Temporary access</h2></div>
    ${aws || tailscale ? `<div class="access-services">${aws}${tailscale}</div>` : '<div class="cfg-empty">No temporary AWS or tailnet access configured.</div>'}
  </section>`;
}

export async function markTailnetDeviceGone(id: string, runId: number): Promise<void> {
  if (!confirm(`Confirm that tailnet device for run #${runId} is gone and unblock ${id}?`)) return;
  try {
    await api(`/api/coworkers/${encodeURIComponent(id)}/tailnet/devices/${runId}/gone`, {});
    toast(`Marked tailnet device for run #${runId} gone.`);
    await nav();
  } catch (e) {
    toast(errorMessage(e));
  }
}

// renderSchedulesList renders a coworker's live schedules as readable rows inside the Config tab.
function renderSchedulesList(scheds: Schedule[], name: string, nowS: number): string {
  if (!scheds.length) {
    return `<div class="cfg-empty">No schedules yet. Ask ${esc(name)} something like “every weekday at 9, summarize new Sentry issues”.</div>`;
  }
  return `<div class="sched-list">${scheds
    .map((s) => {
      const next = s.Enabled && s.Next ? nextRunWords(s.Next, s.TZ, nowS) : "";
      const channel = s.ChannelLabel || s.Channel || "web";
      return `<article class="sched-item${s.Enabled ? "" : " is-paused"}">
        <div class="sched-head">
          <div class="sched-when">
            <span class="sched-cadence">${cronCell(s.Cron)}</span>
            ${s.TZ ? `<span class="badge">${esc(s.TZ)}</span>` : ""}
            ${s.Enabled ? (next ? `<span class="sched-next">next ${esc(next)}</span>` : "") : `<span class="badge warn">paused</span>`}
          </div>
          <div class="sched-acts">
            <button type="button" class="btn-sm" onclick="sched(${s.ID},'${s.Enabled ? "disable" : "enable"}')">${s.Enabled ? "Pause" : "Resume"}</button>
            <button type="button" class="btn-sm danger" onclick="sched(${s.ID},'delete')">Delete</button>
          </div>
        </div>
        <div class="sched-prompt">${esc(s.Prompt)}</div>
        <div class="sched-meta">
          <span>#${s.ID}</span>
          <span>Channel: ${esc(channel)}</span>
          <span>${s.LastFire ? `Last fired ${ago(s.LastFire)}` : "Never fired"}</span>
        </div>
      </article>`;
    })
    .join("")}</div>`;
}

// connectionHost returns a connection URL's ASCII host (punycode for IDN lookalikes), or "".
function connectionHost(url?: string): string {
  if (!url) return "";
  try {
    return new URL(url).host;
  } catch {
    return "";
  }
}

// renderAccessConnections unifies configured connections, OAuth/provider sign-in state and
// active grants into a single scannable list on the Access tab, with Connect, Revoke and Remove.
function renderAccessConnections(id: string, name: string, d: CoworkerDetail): string {
  const nowS = Date.now() / 1000;
  const conns: Connection[] = d.config.connections || [];
  const grants = d.grants || [];
  const signIns = d.sign_ins || [];
  const notReady = new Set(d.not_ready || []);
  const grantByConn = new Map<string, Grant>(grants.map((g) => [g.Conn, g]));
  const signInByConn = new Map<string, SignInStatus>(signIns.map((si) => [si.Conn, si]));
  const configuredIds = new Set(conns.map((c) => c.id));

  const formatSignInNote = (si: SignInStatus): string => {
    const parts: string[] = [];
    if (si.LinkEnds > nowS) {
      const until = new Date(si.LinkEnds * 1000).toLocaleTimeString([], {
        hour: "numeric",
        minute: "2-digit",
      });
      parts.push(`${esc(si.LinkFor || "Someone")} has a sign-in link until ${esc(until)}.`);
    } else if (si.LinkEnds && !si.Failed) {
      parts.push(`Sign-in link for ${esc(si.LinkFor || "someone")} expired ${ago(si.LinkEnds)}.`);
    }
    if (si.Failed) {
      const ended = si.Status === "needs_signin";
      parts.push(
        `${ended ? `Sign-in ended ${ago(si.FailedAt)}` : `Sign-in by ${nameHTML(si.FailedBy)} failed ${ago(si.FailedAt)}`}: ${esc(si.Failed)}`
      );
    }
    return parts.join(" ");
  };

  const renderRow = (
    connId: string,
    conn: Connection | undefined,
    grant: Grant | undefined,
    si: SignInStatus | undefined
  ): string => {
    const kind = conn?.kind || (conn ? "mcp" : "");
    const title = serviceName(connId);
    const showRawId = title.toLowerCase() !== connId.toLowerCase();
    const isNotReady = conn ? notReady.has(connId) : true;
    const effectiveSi: SignInStatus | undefined =
      si ||
      (grant?.Ended
        ? {
            Conn: connId,
            Status: "needs_signin",
            Failed: grant.EndedError,
            FailedAt: grant.EndedAt,
            LinkEnds: 0,
            Revocable: true,
          }
        : undefined);

    let badgeLabel = "connected";
    let badgeCls = "ok";
    const notes: string[] = [];
    const actions: string[] = [];

    if (!conn) {
      badgeLabel = grant?.Ended ? "needs sign-in" : grant ? "active grant" : "pending";
      badgeCls = grant?.Ended ? "bad" : grant ? "ok" : "warn";
    } else if (!isNotReady) {
      badgeLabel = "connected";
      badgeCls = "ok";
    } else if (effectiveSi) {
      if (effectiveSi.LinkEnds > nowS) [badgeLabel, badgeCls] = ["waiting for sign-in", "warn"];
      else if (effectiveSi.Failed)
        [badgeLabel, badgeCls] = [
          effectiveSi.Status === "needs_signin" ? "needs sign-in again" : "sign-in failed",
          "bad",
        ];
      else [badgeLabel, badgeCls] = ["needs sign-in", "warn"];
      if (si) {
        actions.push(
          `<button type="button" class="btn-sm primary" data-conn="${esc(connId)}">Connect</button>`
        );
      }
    } else {
      badgeLabel = "waiting for secrets";
      badgeCls = "warn";
      notes.push("Not available to turns until its secrets are set in Secrets below.");
    }

    if (effectiveSi && (isNotReady || !conn || grant?.Ended)) {
      const siNote = formatSignInNote(effectiveSi);
      if (siNote) notes.push(siNote);
    }
    if (grant) {
      const prefix = isNotReady && grant.Ended ? "Previously approved" : "Approved";
      notes.push(
        `${prefix} by ${nameHTML(grant.GrantedBy)} ${ago(grant.GrantedAt)} · last used ${grant.LastUsed ? ago(grant.LastUsed) : "never"}`
      );
    }

    if (grant || effectiveSi?.Revocable) {
      actions.push(
        `<button type="button" class="btn-sm danger" onclick="revokeGrant(${js(id)},${js(connId)})">Revoke</button>`
      );
    } else if (conn && kind === "mcp") {
      actions.push(
        `<button type="button" class="btn-sm danger" onclick="revokeGrant(${js(id)},${js(connId)})">Remove</button>`
      );
    }

    const metaParts: string[] = [];
    if (conn) {
      const host = connectionHost(conn.url);
      if (kind === "google") metaParts.push("<span>Google sign-in</span>");
      else if (host) metaParts.push(`<span title="${esc(conn.url)}">${esc(host)}</span>`);
      else if (conn.url) metaParts.push(`<span>${esc(conn.url)}</span>`);
      else if (conn.app) metaParts.push(`<span>${esc(conn.app)}</span>`);

      if (!isNotReady) {
        metaParts.push(
          kind === "google"
            ? `<span>Harness sees <code>/mcp/c/${esc(connId)}</code> and <code>GOOGLE_ACCESS_TOKEN</code></span>`
            : `<span>Harness sees <code>/mcp/c/${esc(connId)}</code></span>`
        );
      } else if (effectiveSi) {
        metaParts.push("<span>Unavailable to turns until signed in</span>");
      }
    }

    return `<article class="conn-item" data-conn-row="${esc(connId)}">
      <div class="conn-head">
        <div class="conn-title">
          <b>${esc(title)}</b>
          ${showRawId ? `<code class="conn-id">${esc(connId)}</code>` : ""}
          ${kind ? `<span class="badge">${esc(kind)}</span>` : `<span class="badge">removed from config</span>`}
          <span class="badge ${badgeCls}" data-conn-badge>${esc(badgeLabel)}</span>
        </div>
        ${actions.length ? `<div class="conn-acts">${actions.join("")}</div>` : ""}
      </div>
      ${metaParts.length ? `<div class="conn-meta">${metaParts.join('<span class="sep">·</span>')}</div>` : ""}
      ${notes.length ? `<div class="conn-notes">${notes.map((line) => `<div>${line}</div>`).join("")}</div>` : ""}
    </article>`;
  };

  const rows: string[] = conns.map((conn) =>
    renderRow(conn.id, conn, grantByConn.get(conn.id), signInByConn.get(conn.id))
  );
  // Keep any active grant or sign-in whose connection is no longer listed in config visible & revocable.
  const extraIds = new Set<string>();
  for (const g of grants) if (!configuredIds.has(g.Conn)) extraIds.add(g.Conn);
  for (const si of signIns) if (!configuredIds.has(si.Conn)) extraIds.add(si.Conn);
  for (const connId of extraIds) {
    rows.push(renderRow(connId, undefined, grantByConn.get(connId), signInByConn.get(connId)));
  }

  if (!rows.length) {
    return `<div class="cfg-empty">No connections configured. Ask ${rootName()} on <a href="/c/${esc(id)}/config">Config</a> to connect ${esc(name)} to a service, or add one in Edit raw JSON.</div>`;
  }
  return `<div class="conn-list">${rows.join("")}</div>`;
}

// bindAccessConnect attaches the Connect flow (startConnect) to buttons inside #access-conns.
function bindAccessConnect(id: string): void {
  const box = $<HTMLElement>("#access-conns");
  if (!box) return;
  box.onclick = async (e) => {
    const b = (e.target as Element | null)?.closest<HTMLButtonElement>("button[data-conn]");
    if (!b || !b.dataset.conn) return;
    const tabWin = window.open("", "_blank"); // now, while the click counts, so no popup blocker stops it
    b.disabled = true;
    try {
      const r = await api<{ url: string }>(
        cwURL(id, `/connections/${encodeURIComponent(b.dataset.conn)}/connect`),
        {}
      );
      const badge = b.closest(".conn-item")?.querySelector("[data-conn-badge]");
      if (badge) {
        badge.className = "badge warn";
        badge.textContent = "waiting for sign-in";
      }
      if (tabWin) {
        tabWin.opener = null;
        tabWin.location.href = r.url;
      } else {
        b.outerHTML = `<a class="btn-link" href="${esc(r.url)}" target="_blank" rel="noopener">Open sign-in page →</a>`;
      }
    } catch (err) {
      tabWin?.close();
      toast(errorMessage(err));
    } finally {
      b.disabled = false;
    }
  };
}

// The probe runs for up to 45 seconds, then sleeps for 60. A missed probe or a
// different sandbox starts a new segment, even if both readings have the same value.
function resourceChart(history: ResourceSample[], end: number, metric: ResourceMetric): string {
  const segments: Array<Array<{ x: number; value: number }>> = [];
  let previous: ResourceSample | null = null;
  for (const sample of history) {
    const value = metric.read(sample.stats);
    if (!Number.isFinite(value)) {
      previous = null;
      continue;
    }
    if (!previous || sample.at - previous.at > 110 || sample.sandbox !== previous.sandbox)
      segments.push([]);
    segments[segments.length - 1].push({ x: 1000 * (1 - (end - sample.at) / 86400), value });
    previous = sample;
  }
  const points = segments.flat();
  if (!points.length) return '<div class="resource-gap">No measurements in the last 24 hours</div>';
  const min = points.reduce((n, p) => Math.min(n, p.value), Infinity);
  const max = points.reduce((n, p) => Math.max(n, p.value), -Infinity);
  const y = (v: number) => (min === max ? 24 : 44 - (40 * (v - min)) / (max - min));
  const range = min === max ? metric.format(min) : metric.format(min) + " – " + metric.format(max);
  const marks = segments
    .map((segment) => {
      const first = segment[0];
      const last = segment[segment.length - 1];
      if (segment.length === 1)
        return `<circle cx="${first.x.toFixed(2)}" cy="${y(first.value)}" r="2.5"/>`;
      const line = segment.map((p) => p.x.toFixed(2) + "," + y(p.value).toFixed(2)).join(" ");
      return `<rect x="${first.x.toFixed(2)}" width="${(last.x - first.x).toFixed(2)}" height="48"/>
      <polyline points="${line}"/>`;
    })
    .join("");
  return `<div class="resource-plot"><svg viewBox="0 0 1000 48" preserveAspectRatio="none" role="img"
    aria-label="${metric.name}, last 24 hours: ${range} ${metric.unit}. ${points.length} readings.">
    ${marks}</svg><div class="resource-scale"><span>${metric.format(max)}</span><span>${metric.format(min)}</span></div></div>`;
}

function resourceMetrics(s: ResourceStats): ResourceMetric[] {
  const GiB = 2 ** 30;
  const decimals = (v: number) => v.toFixed(1);
  return [
    {
      name: "Disk space",
      icon: "hard-drive",
      read: (st) => st.disk_free / GiB,
      unit: "GiB free",
      format: decimals,
      capacity: (s.disk_total / GiB).toFixed(1) + " GiB total",
      total: s.disk_total / GiB,
      limit: 2,
    },
    {
      name: "Memory",
      icon: "memory-stick",
      read: (st) => st.memory_free / GiB,
      unit: "GiB available",
      format: decimals,
      capacity: (s.memory_total / GiB).toFixed(1) + " GiB total",
      total: s.memory_total / GiB,
      limit: s.memory_total / GiB / 10,
    },
    {
      name: "Inodes",
      icon: "files",
      read: (st) => (st.inodes_total > 0 ? (100 * st.inodes_free) / st.inodes_total : NaN),
      unit: "% free",
      format: decimals,
      capacity: s.inodes_total > 0 ? s.inodes_total.toLocaleString() + " total" : "",
      total: 100,
      limit: 10,
    },
    {
      name: "Worktrees",
      icon: "git-branch",
      read: (st) => st.worktrees,
      unit: "checkouts",
      format: String,
    },
  ];
}

function resourceSummary(
  sample: ResourceSample | null,
  history: ResourceSample[],
  end: number
): string {
  if (!sample) return '<p class="resource-empty">Waiting for a reading from a turn or terminal.</p>';
  const s = sample.stats;
  const rows = resourceMetrics(s).map((m) => {
    const value = m.read(s);
    const low = m.limit != null && value < m.limit;
    const meter =
      m.total && Number.isFinite(value)
        ? `<div class="resource-meter" role="meter" aria-label="${m.name}"
      aria-valuemin="0" aria-valuemax="${m.total}" aria-valuenow="${value}" aria-valuetext="${m.format(value)} ${m.unit}"
      title="Warning below ${m.format(m.limit ?? 0)} ${m.unit}">
      <i style="width:${Math.min(100, (100 * value) / m.total)}%"></i><b style="left:${Math.min(100, (100 * (m.limit ?? 0)) / m.total)}%"></b></div>`
        : "";
    return `<div class="resource-metric${low ? " low" : ""}">
      <div><div class="resource-label">${icon(m.icon, "resource-icon " + m.icon)}${m.name}${low ? '<span class="badge warn">Low</span>' : ""}</div>
      <div class="resource-value">${Number.isFinite(value) ? m.format(value) : "–"}<small>${m.unit}</small></div>
      ${meter}${m.capacity ? `<div class="resource-caption">${m.capacity}</div>` : ""}</div>
      ${resourceChart(history, end, m)}</div>`;
  });
  // A sample taken before the probe counted kept checkouts puts them with the unchecked ones.
  const rest = Math.max(0, s.worktrees - s.busy - s.clean_idle - (s.kept || 0));
  const groups: Array<[string, number, string, string?]> = [
    ["busy", s.busy, "In use or queued"],
    ["idle", s.clean_idle, "Clean and idle"],
    ...(s.kept === undefined
      ? ([["other", rest, "Other"]] as Array<[string, number, string, string?]>)
      : ([
          [
            "kept",
            s.kept,
            "Unsaved work",
            "Changed or untracked files, commits no remote has, a git operation in progress, a lock, or not Tahoma's checkout",
          ],
          ["other", rest, "Not checked", "git failed or took too long, or the scan ran out of time"],
        ] as Array<[string, number, string, string?]>)),
  ];
  return `
    <div class="resource-history-head"><div><b>Last 24 hours</b> <small class="resource-caption">Measured ${ago(sample.at)}</small></div><span><i></i>No measurements</span></div>
    ${rows.join("")}
    <div class="resource-axis" aria-hidden="true"><span>24h ago</span><span>18h</span><span>12h</span><span>6h</span><span>Now</span></div>
    <div class="resource-worktrees">
      <div class="resource-label">Current worktrees<span class="resource-caption">Clean ones go when their scheduled turn ends, or when idle below 2 GiB free${s.partial ? " · Partial scan" : ""}</span></div>
      <div class="worktree-meter" aria-hidden="true">${groups
        .filter(([, count]) => count > 0)
        .map(([key, count]) => `<i class="${key}" style="flex:${Number(count)}"></i>`)
        .join("")}</div>
      <div class="worktree-legend">${groups
        .map(
          ([key, count, label, why]) =>
            `<span${why ? ` title="${esc(why)}"` : ""}><i class="${key}"></i><b>${esc(count)}</b> ${label}</span>`
        )
        .join("")}</div>
    </div>`;
}

// Config tab editing state: files (AGENTS.md, SOUL.md, setup.sh, skills/*), raw settings JSON
// (tahoma.json), and per-file view/write/preview mode so every file opens rendered (Markdown
// or syntax-highlighted Shell/JSON/code) and can be edited and saved inline.
const SETTINGS_FILE = "tahoma.json";
type FileEditMode = "view" | "write" | "preview";

let cfgFiles: Record<string, string> = {};
let cfgSavedFiles: Record<string, string> = {};
let cfgRawText = "{}";
let cfgSavedRaw = "{}";
let cfgSavedVoice = "";
let cfgRawError = "";
let cfgCoworkerID = "";
let cfgCoworkerName = "";
let cfgNextRev = 2;
let cfgReadOnly = false;
let cfgFileMode = new Map<string, FileEditMode>();
let syncBehaviorFromRaw: ((raw: string) => void) | null = null;
let updateBehaviorDirty: (() => void) | null = null;

// fileOrder puts AGENTS.md first, then SOUL.md, then setup.sh, then skills by path (each skill's
// SKILL.md ahead of the files beside it), and tahoma.json last.
const fileRank = (p: string): number =>
  p === "AGENTS.md" ? 0 : p === "SOUL.md" ? 1 : p === "setup.sh" ? 2 : p === SETTINGS_FILE ? 4 : 3;
const fileKey = (p: string): string => p.replace(/\/SKILL\.md$/, "/");
const fileOrder = (a: string, b: string): number =>
  fileRank(a) - fileRank(b) || fileKey(a).localeCompare(fileKey(b));

const fileMetaLabel = (content: string): { text: string; empty: boolean } => {
  if (!content.trim()) return { text: "empty", empty: true };
  const lines = content.split("\n").length;
  return { text: `${lines} ${lines === 1 ? "line" : "lines"}`, empty: false };
};

const isFileDirty = (p: string): boolean => {
  if (p === SETTINGS_FILE) return cfgRawText !== cfgSavedRaw;
  return (cfgFiles[p] ?? "") !== (cfgSavedFiles[p] ?? "") || !(p in cfgSavedFiles);
};

const removedFiles = (): string[] =>
  Object.keys(cfgSavedFiles).filter((p) => !(p in cfgFiles));

function dirtyFilePaths(): string[] {
  const dirty: string[] = [];
  for (const p of Object.keys(cfgFiles).sort(fileOrder)) {
    if (isFileDirty(p)) dirty.push(p);
  }
  for (const p of removedFiles().sort(fileOrder)) dirty.push(p);
  if (cfgRawText !== cfgSavedRaw) dirty.push(SETTINGS_FILE);
  return dirty;
}

function defaultSaveNote(cfg: Record<string, unknown>, focusPath?: string): string {
  const parts: string[] = [];
  const behavior = formNote(cfg);
  if (behavior) parts.push(behavior);
  const voiceVal = $<HTMLSelectElement>("#voice")?.value || "";
  if (voiceVal !== cfgSavedVoice) {
    parts.push(voiceVal ? `set voice to ${voiceVal}` : "use default voice");
  }
  const changedFiles: string[] = [];
  for (const p of Object.keys(cfgFiles).sort(fileOrder)) {
    if ((cfgFiles[p] ?? "") !== (cfgSavedFiles[p] ?? "")) {
      changedFiles.push(p in cfgSavedFiles ? `update ${p}` : `add ${p}`);
    }
  }
  for (const p of removedFiles().sort(fileOrder)) changedFiles.push(`remove ${p}`);
  if (cfgRawText !== cfgSavedRaw && !behavior) {
    changedFiles.push(`update ${SETTINGS_FILE}`);
  }
  if (changedFiles.length) parts.push(changedFiles.join(", "));
  else if (focusPath) parts.push(`update ${focusPath}`);
  const joined = parts.filter(Boolean).join("; ");
  return joined ? joined.charAt(0).toUpperCase() + joined.slice(1) : "";
}

function renderFilePreview(path: string, content: string): string {
  if (!content.trim()) {
    return `<div class="cfg-file-empty"><span>No content in <code>${esc(path)}</code> yet.</span>${
      cfgReadOnly
        ? ""
        : `<button type="button" class="btn-sm" data-file-action="edit" data-path="${esc(path)}">${icon("pencil")}Add ${esc(path)}</button>`
    }</div>`;
  }
  const lang = fileLang(path);
  if (lang === "markdown") return renderMarkdownFile(content);
  return highlightCode(content, lang);
}

function renderFileBody(
  path: string,
  val: string,
  readOnly: boolean,
  removable: boolean
): string {
  const lang = fileLang(path);
  const mode: FileEditMode = readOnly ? "view" : cfgFileMode.get(path) || "view";
  const dirty = !readOnly && isFileDirty(path);
  const isRaw = path === SETTINGS_FILE;
  const noteHint = defaultSaveNote(cfgSettings, path) || `Update ${path}`;

  if (mode === "view") {
    const hasContent = !!val.trim();
    return `<div class="cfg-file-bar">
      <div class="cfg-file-bar-l">
        <span class="cfg-lang-tag">${esc(fileLangLabel(lang))}</span>
        ${dirty ? `<span class="badge warn">unsaved</span>` : ""}
      </div>
      <div class="cfg-file-bar-r">
        ${hasContent ? `<button type="button" class="btn-subtle btn-xs" data-file-action="copy" data-path="${esc(path)}">Copy</button>` : ""}
        ${readOnly ? "" : `<button type="button" class="btn-sm" data-file-action="edit" data-path="${esc(path)}">${icon("pencil")}${hasContent ? "Edit" : "Add"}</button>`}
        ${!readOnly && removable ? `<button type="button" class="btn-sm danger" data-file-action="remove" data-path="${esc(path)}">Remove</button>` : ""}
      </div>
    </div>
    <div class="cfg-file-view">${renderFilePreview(path, val)}</div>
    ${
      dirty
        ? `<div class="cfg-inline-save">
      <div class="cfg-save-row">
        <input class="cfg-inline-note" data-note-for="${esc(path)}" placeholder="${esc(noteHint)}">
        <button type="button" class="btn-sm" data-file-action="cancel" data-path="${esc(path)}">Discard</button>
        <button type="button" class="primary btn-sm" data-file-action="save" data-path="${esc(path)}">${icon("save")}Save as revision ${cfgNextRev}</button>
      </div>
      <div class="sub cfg-save-hint">New turns use revision ${cfgNextRev}; running turns keep the one they started with.</div>
    </div>`
        : ""
    }`;
  }

  const writeLabel = lang === "markdown" ? "Write" : "Code";
  const rows = Math.min(26, Math.max(path === "AGENTS.md" || isRaw ? 10 : 6, val.split("\n").length + 2));
  return `<div class="cfg-file-bar">
    <div class="cfg-file-bar-l">
      <div class="cfg-seg" role="tablist" aria-label="Editor view">
        <button type="button" role="tab" aria-selected="${mode === "write"}" class="${mode === "write" ? "on" : ""}" data-file-action="mode-write" data-path="${esc(path)}">${writeLabel}</button>
        <button type="button" role="tab" aria-selected="${mode === "preview"}" class="${mode === "preview" ? "on" : ""}" data-file-action="mode-preview" data-path="${esc(path)}">Preview</button>
      </div>
      <span class="cfg-lang-tag">${esc(fileLangLabel(lang))}</span>
      ${dirty ? `<span class="badge warn">unsaved</span>` : ""}
    </div>
    <div class="cfg-file-bar-r">
      <button type="button" class="btn-subtle btn-xs" data-file-action="cancel" data-path="${esc(path)}">Cancel</button>
      ${removable ? `<button type="button" class="btn-sm danger" data-file-action="remove" data-path="${esc(path)}">Remove</button>` : ""}
    </div>
  </div>
  ${
    mode === "write"
      ? `<div class="cfg-file-editor">
    <textarea ${isRaw ? 'id="cfg" ' : ""}data-path="${esc(path)}" rows="${rows}" spellcheck="${lang === "markdown"}" aria-label="${esc(path)}">${esc(val)}</textarea>
    ${isRaw ? `<div class="sub cfg-bad" id="cfgbad" role="status">${esc(cfgRawError)}</div>` : ""}
  </div>`
      : `<div class="cfg-file-view">${renderFilePreview(path, val)}</div>`
  }
  <div class="cfg-inline-save">
    <div class="cfg-save-row">
      <input class="cfg-inline-note" data-note-for="${esc(path)}" placeholder="${esc(noteHint)}">
      <button type="button" class="primary btn-sm" data-file-action="save" data-path="${esc(path)}">${icon("save")}Save as revision ${cfgNextRev}</button>
    </div>
    <div class="sub cfg-save-hint">New turns use revision ${cfgNextRev}; running turns keep the one they started with. Press ⌘/Ctrl+Enter to save.</div>
  </div>`;
}

// hasNonBehaviorRawChanges reports whether tahoma.json differs from the saved revision
// outside the watch / call_people fields owned by the Behavior & channels card.
function hasNonBehaviorRawChanges(): boolean {
  if (cfgRawText === cfgSavedRaw) return false;
  try {
    const a = JSON.parse(cfgRawText) as Record<string, unknown>;
    const b = JSON.parse(cfgSavedRaw) as Record<string, unknown>;
    const strip = (o: Record<string, unknown>) => {
      const { watch: _w, call_people: _c, ...rest } = o;
      void _w;
      void _c;
      return JSON.stringify(rest);
    };
    return strip(a) !== strip(b);
  } catch {
    return true;
  }
}

// updateFilesDirtyBar shows a summary Save bar at the bottom of the Files & config card
// whenever there are unsaved file changes not already visible inside an expanded open file
// (for example, after removing a skill file or collapsing an edited file).
function updateFilesDirtyBar(): void {
  const bar = $<HTMLElement>("#cfg-files-dirty");
  if (!bar || cfgReadOnly) return;
  const behaviorBarVisible = !($<HTMLElement>("#cfg-behavior-save")?.hidden ?? true);
  const dirty = dirtyFilePaths().filter(
    (p) => !(p === SETTINGS_FILE && behaviorBarVisible && !hasNonBehaviorRawChanges())
  );
  const openPaths = new Set(
    [...document.querySelectorAll<HTMLElement>("#cfgfiles details[open]")].map((d) => d.dataset.path)
  );
  const removed = removedFiles();
  const hiddenDirty = dirty.filter((p) => !openPaths.has(p) || removed.includes(p));
  if (!hiddenDirty.length) {
    bar.hidden = true;
    bar.innerHTML = "";
    return;
  }
  const labels = dirty.map((p) => (removed.includes(p) ? `removed ${p}` : p)).join(", ");
  const hint = defaultSaveNote(cfgSettings) || "What changed and why";
  bar.hidden = false;
  bar.innerHTML = `<div class="cfg-dirty-head"><span class="badge warn">unsaved</span><span class="sub">${esc(labels)}</span></div>
    <div class="cfg-save-row">
      <input class="cfg-inline-note" id="cfg-dirty-note" placeholder="${esc(hint)}">
      <button type="button" class="btn-sm" id="cfg-dirty-discard">Discard</button>
      <button type="button" class="primary btn-sm" id="cfg-dirty-save">${icon("save")}Save as revision ${cfgNextRev}</button>
    </div>`;
  $<HTMLButtonElement>("#cfg-dirty-discard")?.addEventListener("click", () => {
    cfgFiles = structuredClone(cfgSavedFiles);
    cfgRawText = cfgSavedRaw;
    cfgRawError = "";
    cfgFileMode.clear();
    syncBehaviorFromRaw?.(cfgRawText);
    drawFiles(cfgCoworkerName, cfgReadOnly);
    updateBehaviorDirty?.();
  });
  const save = () => void revise(cfgCoworkerID, $<HTMLInputElement>("#cfg-dirty-note")?.value);
  $<HTMLButtonElement>("#cfg-dirty-save")?.addEventListener("click", save);
  const noteInput = $<HTMLInputElement>("#cfg-dirty-note");
  if (noteInput) onCtrlEnter(noteInput, save);
}

// drawFiles shows the Config tab's files (including tahoma.json), each closed until clicked,
// rendered as parsed Markdown or syntax-highlighted code by default, with inline Edit & Save.
function drawFiles(name: string, readOnly = false, add?: string): void {
  mdPage();
  const about: Record<string, string> = {
    "AGENTS.md": `What ${name} does. Sent at the start of each conversation.`,
    "SOUL.md": `Who ${name} is: voice, tone, what it won't do. Optional; sent before AGENTS.md.`,
    "setup.sh": `Installs what ${name} needs beyond its image, in each new sandbox. Optional.`,
    [SETTINGS_FILE]: `Raw settings JSON, synced with Behavior & channels below.`,
  };
  const corePaths = new Set(["AGENTS.md", "SOUL.md", "setup.sh", SETTINGS_FILE]);
  const open = new Set(
    [...document.querySelectorAll<HTMLElement>("#cfgfiles details[open]")].map((d) => d.dataset.path)
  );
  if (add) open.add(add);
  const box = $<HTMLElement>("#cfgfiles");
  if (!box) return;

  const updateCount = () => {
    const badge = $<HTMLElement>("#cfgfiles-count");
    if (!badge) return;
    const populated = Object.values(cfgFiles).filter((v) => v.trim()).length + 1;
    badge.textContent = `${populated} ${populated === 1 ? "file" : "files"}`;
  };

  const allPaths = [...Object.keys(cfgFiles), SETTINGS_FILE].sort(fileOrder);
  box.innerHTML = allPaths
    .map((p) => {
      const val = p === SETTINGS_FILE ? cfgRawText : cfgFiles[p] || "";
      const meta = fileMetaLabel(val);
      const dirty = !readOnly && isFileDirty(p);
      const removable = !corePaths.has(p);
      return `<details class="cfg-file"${p === SETTINGS_FILE ? ' id="rawcfg"' : ""} data-path="${esc(p)}"${open.has(p) ? " open" : ""}>
        <summary>${icon("chevron-right", "icon tchev")}<code>${esc(p)}</code><span class="sub cfg-file-desc">${esc(about[p] || "")}</span>${dirty ? `<span class="badge warn cfg-file-dirty">unsaved</span>` : ""}<span class="cfg-file-meta${meta.empty ? " is-empty" : ""}">${meta.text}</span></summary>
        <div class="cfg-file-body">${renderFileBody(p, val, readOnly, removable)}</div>
      </details>`;
    })
    .join("");
  updateCount();
  updateFilesDirtyBar();

  const wireFileRow = (details: HTMLDetailsElement) => {
    const p = details.dataset.path;
    if (!p) return;
    const isRaw = p === SETTINGS_FILE;
    const ta = details.querySelector<HTMLTextAreaElement>("textarea");
    if (ta) {
      const doSave = () => {
        const noteVal = details.querySelector<HTMLInputElement>(".cfg-inline-note")?.value;
        void revise(cfgCoworkerID, noteVal);
      };
      onCtrlEnter(ta, doSave);
      ta.oninput = () => {
        if (isRaw) {
          cfgRawText = ta.value;
          syncBehaviorFromRaw?.(ta.value);
        } else {
          cfgFiles[p] = ta.value;
        }
        const meta = fileMetaLabel(ta.value);
        const metaEl = details.querySelector<HTMLElement>(".cfg-file-meta");
        if (metaEl) {
          metaEl.textContent = meta.text;
          metaEl.classList.toggle("is-empty", meta.empty);
        }
        const dirtyNow = isFileDirty(p);
        const sumDirty = details.querySelector<HTMLElement>(".cfg-file-dirty");
        if (dirtyNow && !sumDirty && metaEl) {
          metaEl.insertAdjacentHTML("beforebegin", `<span class="badge warn cfg-file-dirty">unsaved</span>`);
        } else if (!dirtyNow && sumDirty) {
          sumDirty.remove();
        }
        updateCount();
        updateFilesDirtyBar();
        if (isRaw) updateBehaviorDirty?.();
      };
    }
    const noteEl = details.querySelector<HTMLInputElement>(".cfg-inline-note");
    if (noteEl) {
      onCtrlEnter(noteEl, () => void revise(cfgCoworkerID, noteEl.value));
    }
  };

  box.querySelectorAll<HTMLDetailsElement>("details.cfg-file").forEach((det) => {
    wireFileRow(det);
    det.addEventListener("toggle", () => updateFilesDirtyBar());
  });

  box.onclick = (e) => {
    const btn = (e.target as Element | null)?.closest<HTMLButtonElement>("button[data-file-action]");
    if (!btn) return;
    const action = btn.dataset.fileAction;
    const p = btn.dataset.path;
    if (!p || !action) return;
    const details = btn.closest<HTMLDetailsElement>("details.cfg-file");

    if (action === "copy") {
      const val = p === SETTINGS_FILE ? cfgRawText : cfgFiles[p] || "";
      void navigator.clipboard?.writeText(val).then(() => {
        btn.textContent = "Copied";
        setTimeout(() => {
          if (btn.isConnected) btn.textContent = "Copy";
        }, 1500);
      });
      return;
    }
    if (action === "edit" || action === "mode-write") {
      cfgFileMode.set(p, "write");
      drawFiles(name, readOnly, p);
      const ta = $<HTMLTextAreaElement>(
        p === SETTINGS_FILE ? "#cfg" : `#cfgfiles textarea[data-path="${CSS.escape(p)}"]`
      );
      ta?.focus();
      return;
    }
    if (action === "mode-preview") {
      cfgFileMode.set(p, "preview");
      drawFiles(name, readOnly, p);
      return;
    }
    if (action === "cancel") {
      if (p === SETTINGS_FILE) {
        cfgRawText = cfgSavedRaw;
        cfgRawError = "";
        syncBehaviorFromRaw?.(cfgRawText);
        updateBehaviorDirty?.();
      } else if (p in cfgSavedFiles) {
        cfgFiles[p] = cfgSavedFiles[p];
      } else {
        delete cfgFiles[p];
      }
      cfgFileMode.set(p, "view");
      drawFiles(name, readOnly, p in cfgFiles || p === SETTINGS_FILE ? p : undefined);
      return;
    }
    if (action === "remove") {
      delete cfgFiles[p];
      cfgFileMode.delete(p);
      drawFiles(name, readOnly);
      return;
    }
    if (action === "save") {
      const noteVal = details?.querySelector<HTMLInputElement>(".cfg-inline-note")?.value;
      void revise(cfgCoworkerID, noteVal);
    }
  };
}

// configDiff is revision na's config (a) beside revision nb's (b), as git diff shows a change:
// each file that differs, AGENTS.md (the instructions) included, then the settings if they
// differ. An empty file is none. Without a, as for r1, every line of b is added.
function configDiff(
  a: CoworkerConfig | undefined,
  b: CoworkerConfig | undefined,
  na: number,
  nb: number
): string {
  const texts = ({ instructions, files, ...settings }: CoworkerConfig): Record<string, string> => ({
    "AGENTS.md": instructions || "",
    ...(files || {}),
    settings: JSON.stringify(settings, null, 2),
  });
  const ta: Record<string, string> = a ? texts(a) : {};
  const tb: Record<string, string> = b ? texts(b) : {};
  const lines = (s?: string) => (s ? s.split("\n") : []);
  // Settings go last. No file is named settings: a coworker's files are SOUL.md, setup.sh and skills/ (validateFiles).
  const paths = Object.keys({ ...ta, ...tb })
    .filter((p) => (ta[p] || "") !== (tb[p] || ""))
    .sort((p, q) => Number(p === "settings") - Number(q === "settings") || fileOrder(p, q));
  if (!paths.length) return `<div class="empty" style="margin-top:14px">r${na} is the same as r${nb}.</div>`;
  return `<div class="diff"><div class="rev">${a ? `r${na}` : ""}</div><div class="rev">r${nb}</div>${paths
    .map((p) => `<div class="file">${esc(p)}</div>${sideBySide(lineDiff(lines(ta[p]), lines(tb[p])))}`)
    .join("")}</div>`;
}

type DiffSide = [" " | "-" | "+", string] | null;
type DiffRow = [DiffSide, DiffSide];

// lineDiff pairs the lines of a and b as rows of [old, new] sides. A side is [" ", line] for a
// line in both, ["-", line] for one only in a, or ["+", line] for one only in b. The lines
// removed between two lines in both sit beside the lines added there, the shorter run padded
// with null.
function lineDiff(a: string[], b: string[]): DiffRow[] {
  // LCS line diff; configs are small.
  const n = a.length;
  const m = b.length;
  const L = Array.from({ length: n + 1 }, () => new Int32Array(m + 1));
  for (let i = n - 1; i >= 0; i--)
    for (let j = m - 1; j >= 0; j--)
      L[i][j] = a[i] === b[j] ? L[i + 1][j + 1] + 1 : Math.max(L[i + 1][j], L[i][j + 1]);
  let i = 0;
  let j = 0;
  const del: DiffSide[] = [];
  const add: DiffSide[] = [];
  const rows: DiffRow[] = [];
  const pair = () => {
    while (del.length || add.length) rows.push([del.shift() ?? null, add.shift() ?? null]);
  };
  while (i < n || j < m) {
    if (i < n && j < m && a[i] === b[j]) {
      pair();
      rows.push([
        [" ", a[i++]],
        [" ", b[j++]],
      ]);
    } else if (j < m && (i === n || L[i][j + 1] >= L[i + 1][j])) {
      add.push(["+", b[j++]]);
    } else {
      del.push(["-", a[i++]]);
    }
  }
  pair();
  return rows;
}

// sideBySide is lineDiff's rows as the diff grid's cells, two to a row. Consecutive lines in
// both with no change within 3 rows fold into one row, as git diff shows only hunks; a single
// such line stays, since its fold would take as much room.
function sideBySide(rows: DiffRow[]): string {
  const near = rows.map((_, k) =>
    rows.slice(Math.max(0, k - 3), k + 4).some(([old]) => old?.[0] !== " ")
  );
  const cell = (s: DiffSide, right = false) =>
    s
      ? `<div class="${s[0] === "-" ? "del" : s[0] === "+" ? "add" : right ? "repeat" : ""}">${s[0]} ${esc(s[1])}</div>`
      : `<div class="none"></div>`;
  let out = "";
  let folded = 0;
  const fold = () => {
    const f = folded ? `<div class="fold">⋯ ${folded} unchanged lines</div>` : "";
    folded = 0;
    return f;
  };
  rows.forEach((r, k) => {
    if (r[0]?.[0] !== " ") {
      if (!k || rows[k - 1][0]?.[0] === " ") out += fold() + '<div class="changes">';
      out += cell(r[0]) + cell(r[1]);
      if (k === rows.length - 1 || rows[k + 1][0]?.[0] === " ") out += "</div>";
    } else if (near[k] || ((near[k - 1] ?? true) && (near[k + 1] ?? true))) {
      out += fold() + cell(r[0]) + cell(r[1], true);
    } else {
      folded++;
    }
  });
  return out + fold();
}

// voiceOptions are the choices of a coworker's voice on calls (voice.go): Tahoma's pick,
// named when it is the voice in use, then GPT-Live's voices by language.
const voiceOptions = (d: CoworkerDetail, voice?: string): string =>
  `<option value="">${voice ? "Picked by Tahoma" : "Picked by Tahoma: " + esc(d.voice)}</option>` +
  Object.entries(d.voices || {})
    .map(
      ([lang, names]) =>
        `<optgroup label="${esc(lang)}">${names.map((v) => `<option${v === voice ? " selected" : ""}>${esc(v)}</option>`).join("")}</optgroup>`
    )
    .join("");

export async function startChat(id: string): Promise<void> {
  const text = ($<HTMLTextAreaElement>("#first")?.value || "").trim();
  if (!text) return;
  const r = await api<{ conversation: number }>("/api/chat", { coworker: id, text });
  go("/conv/" + r.conversation);
}

export async function revise(id: string, noteOverride?: string): Promise<void> {
  let cfg: Record<string, unknown>;
  try {
    cfg = JSON.parse(cfgRawText || "{}") as Record<string, unknown>;
  } catch (e) {
    toast("Settings are not valid JSON: " + errorMessage(e));
    return;
  }
  const { "AGENTS.md": instructions, ...files } = cfgFiles;
  for (const p of ["SOUL.md", "setup.sh"])
    if (!(files[p] || "").trim()) delete files[p]; // the box is always there; empty means none
  cfg.instructions = instructions;
  cfg.files = files;
  const voiceVal = $<HTMLSelectElement>("#voice")?.value;
  if (voiceVal) cfg.voice = voiceVal;
  else delete cfg.voice;
  const noteText =
    (noteOverride ?? $<HTMLInputElement>("#note")?.value ?? "").trim() || defaultSaveNote(cfg);
  try {
    const r = await api<{ revision: number }>(cwURL(id, "/revise"), {
      config: cfg,
      base: cfgNextRev - 1,
      note: noteText,
    });
    toast("Saved revision " + r.revision);
    await nav();
    showSandboxNotice();
  } catch (e) {
    toast(errorMessage(e));
  }
}

// The Config tab's behavior & channels form (configForm): watched channels, calling people,
// and call voice. The form edits cfgSettings, synced live with tahoma.json in Files & config,
// and reveals an inline Save bar inside the card whenever changes are unsaved.
let cfgSettings: Partial<CoworkerConfig> = {};
let cfgSaved: Partial<CoworkerConfig> = {};
let cfgNames = new Map<string, string>();

function configForm(
  id: string,
  name: string,
  d: CoworkerDetail,
  voice: string | undefined,
  nextRev: number
): string {
  return `<section class="panel cfg-card cfgform" aria-labelledby="cfgform-title">
    <div class="cfg-card-head"><h2 id="cfgform-title">Behavior &amp; channels</h2></div>
    <p class="sub cfg-warn" id="cfgformbad" role="status" hidden>The form waits until the JSON in tahoma.json is valid.</p>
    <fieldset id="cfgfields">
      <div class="cfg-row cfg-row-stack">
        <div class="cfg-row-info">
          <h3 id="watch-title">Watched channels</h3>
          <p class="sub">Every message in these wakes ${esc(name)}, not only mentions. ${esc(name)} must be in each channel.</p>
        </div>
        <div class="chips" id="watchchips" aria-labelledby="watch-title"></div>
        <div class="chanpick"><input id="chanq" placeholder="Add a channel: type its name" autocomplete="off" role="combobox" aria-autocomplete="list"
          aria-expanded="false" aria-controls="chanlist" aria-label="Add a watched channel"><div id="chanlist" role="listbox" aria-label="Channels" hidden></div></div>
      </div>
      <div class="cfg-row cfg-row-inline">
        <div class="cfg-row-info">
          <h3 id="call-title">Calling people</h3>
          <p class="sub" id="call-about">When ${esc(name)}'s status card in a Slack thread is waiting or stuck, end its answer with a line mentioning the people it waits on. Once per person per conversation; never in DMs.</p>
        </div>
        <div class="cfg-row-ctrl">
          <label class="switchrow"><input type="checkbox" role="switch" id="callpeople" aria-labelledby="call-title" aria-describedby="call-about"></label>
        </div>
      </div>
      <div class="cfg-row cfg-row-inline">
        <div class="cfg-row-info">
          <h3><label for="voice">Voice on calls</label></h3>
          <p class="sub">Spoken voice used when calling ${esc(name)} from the dashboard or Studio.</p>
        </div>
        <div class="cfg-row-ctrl">
          <select id="voice" class="cfg-select">${voiceOptions(d, voice)}</select>
        </div>
      </div>
    </fieldset>
    <div id="cfg-behavior-save" class="cfg-inline-save" hidden>
      <div class="cfg-save-row">
        <input id="note" placeholder="What changed and why">
        <button type="button" class="btn-sm" id="cfg-behavior-discard">Discard</button>
        <button type="button" class="primary btn-sm" onclick="revise(${js(id)})">${icon("save")}Save as revision ${nextRev}</button>
      </div>
      <div class="sub cfg-save-hint">New turns use revision ${nextRev}; running turns keep the one they started with.</div>
    </div>
  </section>`;
}

function startConfigForm(
  id: string,
  name: string,
  d: CoworkerDetail,
  settings: Partial<CoworkerConfig>
): void {
  cfgSettings = structuredClone(settings);
  cfgSaved = d.config;
  cfgNames = new Map(
    Object.entries(d.watch_names || {})
      .filter(([, v]) => v.startsWith("#"))
      .map(([k, v]) => [k, v.slice(1)])
  );
  const n = state.navs;
  const list = <T>(v: unknown): T[] => (Array.isArray(v) ? (v as T[]) : []);
  let channels: Channel[] | null = null; // the channels to pick from, once /channels answers

  const refreshBehaviorSave = () => {
    const bar = $<HTMLElement>("#cfg-behavior-save");
    if (!bar) return;
    if (cfgRawError) {
      bar.hidden = true;
      return;
    }
    const voiceVal = $<HTMLSelectElement>("#voice")?.value || "";
    const watchNow = JSON.stringify(list<string>(cfgSettings.watch));
    const watchWas = JSON.stringify(list<string>(cfgSaved.watch));
    const callDirty = (cfgSettings.call_people === true) !== (cfgSaved.call_people === true);
    const voiceDirty = voiceVal !== cfgSavedVoice;
    const dirty = watchNow !== watchWas || callDirty || voiceDirty;
    bar.hidden = !dirty;
    const noteEl = $<HTMLInputElement>("#note");
    if (noteEl) noteEl.placeholder = defaultSaveNote(cfgSettings) || "What changed and why";
  };
  updateBehaviorDirty = refreshBehaviorSave;

  const sync = () => {
    cfgRawText = JSON.stringify(cfgSettings, null, 2);
    cfgRawError = "";
    const cfgTa = $<HTMLTextAreaElement>("#cfg");
    if (cfgTa) cfgTa.value = cfgRawText;
    else drawFiles(name, false);
    refreshBehaviorSave();
    updateFilesDirtyBar();
  };

  const drawSkills = skillPicker(() => cfgSettings, () => cfgFiles, sync);

  const drawWatch = () => {
    const w = list<string>(cfgSettings.watch);
    const chips = $<HTMLElement>("#watchchips");
    if (!chips) return;
    chips.innerHTML = w.length
      ? w
          .map((ch) => {
            const cname = cfgNames.get(ch);
            const label = cname ? "#" + cname : "a channel Tahoma has no name for";
            return `<span class="chip"${cname ? "" : ` title="${esc(ch)}"`}>${esc(label)}<button type="button" data-ch="${esc(ch)}" aria-label="Stop watching ${esc(label)}">×</button></span>`;
          })
          .join("")
      : `<span class="sub">None: ${esc(name)} wakes only when mentioned.</span>`;
  };

  const watchChips = $<HTMLElement>("#watchchips");
  if (watchChips) {
    watchChips.onclick = (e) => {
      const b = (e.target as Element | null)?.closest<HTMLButtonElement>("button[data-ch]");
      if (!b) return;
      const w = list<string>(cfgSettings.watch).filter((ch) => ch !== b.dataset.ch);
      if (w.length) cfgSettings.watch = w;
      else delete cfgSettings.watch;
      sync();
      drawWatch();
      $<HTMLInputElement>("#chanq")?.focus();
    };
  }

  // The channel picker: matches for what is typed, those starting with it first; arrows move,
  // Enter or a click adds one, Escape clears.
  const q = $<HTMLInputElement>("#chanq")!;
  const menu = $<HTMLElement>("#chanlist")!;
  let matches: Channel[] = [];
  let active = 0;

  const drawMenu = () => {
    const t = q.value.trim().replace(/^#/, "").toLowerCase();
    const w = new Set(list<string>(cfgSettings.watch));
    matches =
      t && channels
        ? channels
            .filter((c) => !w.has(c.id) && c.name.toLowerCase().includes(t))
            .sort(
              (a, b) =>
                Number(b.name.toLowerCase().startsWith(t)) - Number(a.name.toLowerCase().startsWith(t)) ||
                a.name.localeCompare(b.name)
            )
            .slice(0, 8)
        : [];
    active = Math.min(active, Math.max(0, matches.length - 1));
    menu.hidden = !t || document.activeElement !== q;
    q.setAttribute("aria-expanded", String(!menu.hidden));
    menu.innerHTML = matches.length
      ? matches
          .map(
            (c, k) =>
              `<div role="option" id="chan-${k}" data-k="${k}" aria-selected="${k === active}">#${esc(c.name)}</div>`
          )
          .join("")
      : `<div class="sub">${channels ? `No channel “${esc(t)}”. These are the public channels ${esc(name)}'s Slack app sees, and the ones Tahoma has seen.` : "Loading channels…"}</div>`;
    if (matches.length) q.setAttribute("aria-activedescendant", "chan-" + active);
    else q.removeAttribute("aria-activedescendant");
  };

  const pick = (c: Channel) => {
    cfgSettings.watch = [...list<string>(cfgSettings.watch), c.id];
    cfgNames.set(c.id, c.name);
    q.value = "";
    active = 0;
    sync();
    drawWatch();
    drawMenu();
  };

  q.oninput = () => {
    active = 0;
    drawMenu();
  };
  q.onfocus = q.onblur = () => setTimeout(drawMenu);
  q.onkeydown = (e) => {
    if (e.key === "ArrowDown" || e.key === "ArrowUp") {
      e.preventDefault();
      if (matches.length)
        active = (active + (e.key === "ArrowDown" ? 1 : matches.length - 1)) % matches.length;
      drawMenu();
    } else if (e.key === "Enter") {
      e.preventDefault();
      if (matches[active]) pick(matches[active]);
    } else if (e.key === "Escape" && q.value) {
      e.preventDefault();
      q.value = "";
      drawMenu();
    }
  };
  menu.onmousedown = (e) => e.preventDefault(); // the input keeps the focus
  menu.onclick = (e) => {
    const o = (e.target as Element | null)?.closest<HTMLElement>("[data-k]");
    if (o && o.dataset.k != null) {
      const m = matches[+o.dataset.k];
      if (m) pick(m);
    }
  };

  // An answer after the person has left the page is dropped.
  api<Channel[]>(cwURL(id, "/channels"))
    .then((cs) => {
      if (n !== state.navs) return;
      channels = cs;
      for (const c of cs) cfgNames.set(c.id, c.name);
      drawWatch();
      drawMenu();
    })
    .catch((e) => {
      if (n === state.navs) {
        channels = [];
        toast("Could not list Slack channels: " + errorMessage(e));
      }
    });

  // The call switch: on is "call_people": true, off is no key, as Tahoma saves it.
  const drawCall = () => {
    const cb = $<HTMLInputElement>("#callpeople");
    if (cb) cb.checked = cfgSettings.call_people === true;
  };
  const callPeople = $<HTMLInputElement>("#callpeople");
  if (callPeople) {
    callPeople.onchange = (e) => {
      if ((e.target as HTMLInputElement).checked) cfgSettings.call_people = true;
      else delete cfgSettings.call_people;
      sync();
    };
  }
  const voiceEl = $<HTMLSelectElement>("#voice");
  if (voiceEl) {
    voiceEl.onchange = () => refreshBehaviorSave();
  }
  const noteInput = $<HTMLInputElement>("#note");
  if (noteInput) onCtrlEnter(noteInput, () => void revise(id, noteInput.value));

  $<HTMLButtonElement>("#cfg-behavior-discard")?.addEventListener("click", () => {
    let next: Record<string, unknown>;
    try {
      const parsed = JSON.parse(cfgRawText);
      next =
        parsed && typeof parsed === "object" && !Array.isArray(parsed)
          ? (parsed as Record<string, unknown>)
          : structuredClone(settings);
    } catch {
      next = structuredClone(settings);
    }
    const savedWatch = list<string>(cfgSaved.watch);
    if (savedWatch.length) next.watch = [...savedWatch];
    else delete next.watch;
    if (cfgSaved.call_people === true) next.call_people = true;
    else delete next.call_people;
    if (voiceEl) voiceEl.value = cfgSavedVoice;
    cfgRawText = JSON.stringify(next, null, 2);
    syncBehaviorFromRaw?.(cfgRawText);
    drawFiles(name, false);
  });

  // Valid JSON typed in tahoma.json redraws Behavior & channels; invalid JSON or odd-case
  // keys disable the form until fixed.
  syncBehaviorFromRaw = (raw: string) => {
    let v: unknown;
    try {
      v = JSON.parse(raw);
    } catch (e) {
      v = e;
    }
    const odd = v instanceof Error ? "" : formKeyProblem(v);
    const ok = !!v && typeof v === "object" && !Array.isArray(v) && !(v instanceof Error) && !odd;
    const fields = $<HTMLFieldSetElement>("#cfgfields");
    const formBad = $<HTMLElement>("#cfgformbad");
    const bad = $<HTMLElement>("#cfgbad");
    cfgRawError = ok
      ? ""
      : v instanceof Error
        ? "Not valid JSON yet: " + v.message
        : odd || "The settings must be a JSON object.";
    if (fields) fields.disabled = !ok;
    if (!ok) drawSkills(true);
    if (formBad) formBad.hidden = ok;
    if (bad) bad.textContent = cfgRawError;
    if (!ok) {
      refreshBehaviorSave();
      return;
    }
    cfgSettings = v as Partial<CoworkerConfig>;
    drawSkills();
    drawWatch();
    drawMenu();
    drawCall();
    refreshBehaviorSave();
  };

  const askh = $<HTMLTextAreaElement>("#askh");
  if (askh) onCtrlEnter(askh, () => void askRoot(id, name));

  drawWatch();
  drawCall();
  refreshBehaviorSave();
}

// formNote is a revision's note for what the form changed, when the person writes none:
// "Watch #deploys; stop watching #ops".
const formNote = (cfg: Partial<CoworkerConfig> | Record<string, unknown>): string =>
  configNote(cfgSaved, cfg, Object.fromEntries(cfgNames));

// askRoot starts a conversation with the root coworker, asking it to change
// this coworker's config, as startChat starts one with a coworker.
export async function askRoot(id: string, _name: string): Promise<void> {
  const ta = $<HTMLTextAreaElement>("#askh");
  const text = (ta?.value || "").trim();
  if (!text) {
    ta?.focus();
    return;
  }
  try {
    // The id, not the name: anyone who can rename the coworker writes its name, and this
    // prompt runs as the person asking.
    const r = await api<{ conversation: number }>("/api/chat", {
      coworker: "tahoma",
      text: `Change the config of coworker ${id}: ${text}`,
    });
    go("/conv/" + r.conversation);
  } catch (e) {
    toast(errorMessage(e));
  }
}

export async function rollback(id: string, n: number): Promise<void> {
  try {
    const r = await api<{ revision: number }>(cwURL(id, "/rollback"), { Revision: n });
    toast(`Restored r${n} as r${r.revision}`);
    await nav();
    showSandboxNotice();
  } catch (e) {
    toast(errorMessage(e));
  }
}

// After a save, the Config tab's button is far below the page's top, where the notice of a
// sandbox the new revision changes appears.
const showSandboxNotice = (): void => $("#sbnotice")?.scrollIntoView({ block: "center" });

export async function sched(id: number, action: string): Promise<void> {
  if (action === "delete" && !confirm("Delete this schedule? It will stop firing.")) return;
  try {
    await api(`/api/schedules/${id}`, { Action: action });
    toast(
      action === "delete" ? "Schedule deleted" : action === "disable" ? "Schedule paused" : "Schedule resumed"
    );
    const body = $<HTMLElement>("#cfg-scheds-body");
    if (body && cfgCoworkerID) {
      const d = await api<CoworkerDetail>(cwURL(cfgCoworkerID, "?tab=config"));
      const scheds = d.schedules || [];
      const countEl = $<HTMLElement>("#cfg-scheds-count");
      if (countEl) {
        countEl.textContent = String(scheds.length);
        countEl.hidden = !scheds.length;
      }
      body.innerHTML = renderSchedulesList(scheds, d.coworker?.Name || cfgCoworkerName, Date.now() / 1000);
      return;
    }
    await nav();
  } catch (e) {
    toast(errorMessage(e));
  }
}

export async function revokeGrant(id: string, conn: string): Promise<void> {
  // The message says when the service did not confirm the revoke; it stays up long enough to read.
  try {
    const r = await api<{ message?: string }>(
      cwURL(id, `/grants/${encodeURIComponent(conn)}/revoke`),
      {}
    );
    toast(r.message || `Revoked ${conn}`, /did not confirm/.test(r.message || "") ? 20000 : 0);
    await nav();
  } catch (e) {
    toast(errorMessage(e));
  }
}

export async function setSecret(id: string): Promise<void> {
  try {
    await api(cwURL(id, "/secrets"), {
      Name: ($<HTMLInputElement>("#sname")?.value || "").trim(),
      Value: $<HTMLInputElement>("#sval")?.value || "",
    });
    toast("Saved");
    await nav();
  } catch (e) {
    toast(errorMessage(e));
  }
}

export async function pause(id: string, name: string, paused: boolean): Promise<void> {
  if (
    paused &&
    !confirm(
      `Pause ${name}? Its running turns are cancelled, and it takes no turns until it is resumed.`
    )
  )
    return;
  try {
    const r = await api<{ message: string }>(cwURL(id, "/pause"), { Paused: paused });
    toast(r.message);
    await nav();
  } catch (e) {
    toast(errorMessage(e));
  }
}

// deleteCoworker is the Delete button on a coworker's page (apiDelete). Tahoma answers once
// the coworker's turns have stopped, which can take minutes, so the button stays disabled
// until then, and someone who has moved on to another page meanwhile stays there, with only
// the sidebar redrawn. What it couldn't remove, or credentials still valid elsewhere, stay
// up to read.
export async function deleteCoworker(
  btn: HTMLButtonElement,
  id: string,
  name: string
): Promise<void> {
  if (
    !confirm(
      `Delete ${name}? Its Slack app, sandbox, memory, conversations, schedules and secrets are deleted and its sign-ins revoked. This cannot be undone.`
    )
  )
    return;
  btn.disabled = true;
  toast(`Deleting ${name}…`);
  try {
    const r = await api<{ message: string }>(cwURL(id, "/delete"), {});
    toast(r.message, /Not removed|still valid/.test(r.message) ? 20000 : 0);
    const page = location.pathname;
    if (page === "/c/" + id || page.startsWith("/c/" + id + "/")) go("/");
    else void sidebar().catch(() => {});
  } catch (e) {
    btn.disabled = false;
    toast(errorMessage(e));
  }
}

// slug is how Slack mentions a name, as Tahoma's Slug makes it: "Paul Bunyan" is paul-bunyan.
const slug = (s: string): string =>
  s
    .trim()
    .toLowerCase()
    .replace(/[ _]/g, "-")
    .replace(/[^a-z0-9-]/g, "")
    .replace(/^-+|-+$/g, "");

// renameCoworker asks for a coworker's new name, and optionally a Slack handle, and renames
// it (apiRename): its Slack app and mention follow; its id, and this page's address, stay.
// handle is its handle now, which the rename replaces with the one typed, or none.
export function renameCoworker(id: string, name: string, handle = ""): void {
  // Focus goes back to the Rename button, the one a rename's redraw makes included.
  const m = openModal(
    `<div class="narrow"><form><h1 id="rename-title" style="margin-bottom:14px">Rename ${esc(name)}</h1>
    <div class="form">
      <label for="r_name">Name</label><input id="r_name" value="${esc(name)}" required autocomplete="off">
      <label for="r_handle">Slack handle</label><input id="r_handle" autocomplete="off" aria-describedby="r_about">
    </div>
    <div class="sub" id="r_about" style="margin-top:12px">Slack shows the new name within a minute.${handle ? ` A handle left empty drops <code>@${esc(handle)}</code>.` : ""} Its id and this page's address stay <code>${esc(id)}</code>.</div>
    <div class="row" style="margin-top:16px;justify-content:flex-end"><button type="button" onclick="this.closest('.modal').close()">Cancel</button><button class="primary" id="r_go">${icon("pencil")}Rename</button></div></form></div>`,
    { labelBy: "rename-title", page: id, onClose: () => $<HTMLButtonElement>("#renamebtn")?.focus() }
  );
  const nameEl = $<HTMLInputElement>("#r_name", m)!;
  const handleEl = $<HTMLInputElement>("#r_handle", m)!;
  const hint = () => {
    const s = slug(nameEl.value);
    handleEl.placeholder = s ? `Optional: instead of @${s}` : "Optional";
  };
  nameEl.oninput = hint;
  hint();
  nameEl.select();
  $<HTMLFormElement>("form", m)!.onsubmit = async (e) => {
    e.preventDefault();
    const body = { name: nameEl.value.trim(), handle: handleEl.value.trim().replace(/^@/, "") };
    if (body.name === name && body.handle === handle) {
      m.close();
      return; // nothing to change
    }
    const b = $<HTMLButtonElement>("#r_go", m)!;
    b.disabled = true;
    try {
      const r = await api<{ message: string }>(cwURL(id, "/rename"), body);
      m.close();
      toast(r.message);
      await nav();
      $<HTMLButtonElement>("#renamebtn")?.focus();
    } catch (err) {
      toast(errorMessage(err));
    } finally {
      b.disabled = false;
    }
  };
}

// sandboxNotice is what to do, at the top of the coworker's page, when its sandbox isn't what
// its revision asks for, or what is being done about it now. Without one it is "".
function sandboxNotice(
  id: string,
  c: CoworkerRecord,
  cfg: CoworkerConfig,
  d: CoworkerDetail
): string {
  const name = esc(c.Name);
  const m = d.sandbox_moving;
  if (m)
    return busyNotice(
      m.text[0].toUpperCase() + m.text.slice(1),
      `Started ${ago(m.at)}. A new sandbox can take a few minutes; this page updates when it is done.`
    );
  let text: string;
  let button: string;
  if (d.sandbox_resize) {
    text = `<b>Running at ${esc(d.sandbox_resize.has)}.</b> Its revision asks for ${esc(d.sandbox_resize.wants)}: a pod keeps the size it started with, so the change waits for this one to stop.`;
    button = `<button class="primary" onclick="restartSandbox(${js(id)},${js(c.Name)},${js(d.sandbox_resize.wants)})">Restart now</button>`;
  } else if (d.sandbox_note || d.sandbox_from) {
    text = !d.sandbox_from
      ? `<b>Sandbox from an older build of ${esc(cfg.image || "its image")}.</b>
      Tahoma moves a coworker to a new sandbox at its next turn when nothing would be lost; it kept ${name}'s because ${esc(d.sandbox_note)}.`
      : d.sandbox_note
        ? `<b>Still in its ${esc(d.sandbox_from)} sandbox.</b>
      Tahoma moves a coworker to a ${esc(cfg.sandbox)} sandbox at its next turn when nothing would be lost; it kept ${name}'s ${esc(d.sandbox_from)} sandbox because ${esc(d.sandbox_note)}.`
        : `<b>Moving to a ${esc(cfg.sandbox)} sandbox.</b>
      ${name}'s turns, terminal and tools stay in its ${esc(d.sandbox_from)} sandbox until its next turn moves it, with its memory and threads, when nothing would be lost.`;
    button = `<button class="${d.sandbox_note ? "danger" : "primary"}" onclick="replaceSandbox(${js(id)},${js(c.Name)},${js(d.sandbox_note)},${js(d.sandbox_from)},${js(cfg.sandbox)})">${d.sandbox_from ? "Move now" : "Replace sandbox"}</button>`;
  } else {
    return "";
  }
  return `<div id="sbnotice" class="tile row notice" role="status"><div class="grow">${text}</div>${button}</div>`;
}

// redrawNotice draws the sandbox notice again from the coworker's page data x, fetched when
// not given, leaving the rest of the page and any edits on it as they are.
async function redrawNotice(id: string, x?: CoworkerDetail | null): Promise<void> {
  const data = x ?? (await api<CoworkerDetail>(cwURL(id)).catch(() => null));
  const noticeEl = $("#sbnotice");
  if (data && noticeEl) noticeEl.outerHTML = sandboxNotice(id, data.coworker, data.config, data);
}

const busyNotice = (title: string, detail: string): string =>
  `<div id="sbnotice" class="tile row notice busy" role="status"><span class="spin" aria-hidden="true"></span><div class="grow"><b>${esc(title)}…</b> ${esc(detail)}</div></div>`;

export async function replaceSandbox(
  id: string,
  name: string,
  note?: string,
  from?: string,
  to?: string
): Promise<void> {
  const question = from
    ? `Move ${name} to a ${to} sandbox now?`
    : `Replace ${name}'s sandbox with a new one from the latest build of its image?`;
  const ask = !note
    ? `Move ${name} to a ${to} sandbox now, as its next turn would? Its memory, with its history, and its Claude Code and Codex threads carry over, and its ${from} sandbox is removed; when something would be lost, it stays and this page says why. A new sandbox can take a few minutes.`
    : note.startsWith("copying ") // Tahoma couldn't copy out of it, as when its disk is full
      ? `${question} Its memory and its Claude Code and Codex threads come from Tahoma's copies of its last turn, since ${note}; what only the old sandbox has is lost.`
      : `${question} What only the old sandbox has is lost: ${note}. Memory, and Claude Code and Codex threads, carry over.`;
  if (!confirm(ask)) return;
  const noticeEl = $("#sbnotice");
  if (noticeEl) {
    noticeEl.outerHTML = from
      ? busyNotice(`Moving to a ${to} sandbox`, "A new sandbox can take a few minutes.")
      : busyNotice("Replacing its sandbox", "Its next turn starts in the new one.");
  }
  try {
    // The note shown, whose loss the person just confirmed: Tahoma deletes a kept sandbox
    // only when it is still the reason Tahoma kept it.
    await api(cwURL(id, "/sandbox/replace"), { note: note || "" });
    toast(
      !from
        ? `${name}'s next turn starts in a new sandbox`
        : note
          ? `${name}'s next turn starts in a ${to} sandbox`
          : `${name} moved to a ${to} sandbox`
    );
  } catch (e) {
    toast(errorMessage(e));
  }
  await redrawNotice(id);
}

export async function restartSandbox(id: string, name: string, wants: string): Promise<void> {
  if (
    !confirm(
      `Restart ${name}'s sandbox now? Its pod stops, and with it whatever runs there, such as an open terminal; its next turn starts a new pod with ${wants}. Its home, with its repos and memory, stays.`
    )
  )
    return;
  const noticeEl = $("#sbnotice");
  if (noticeEl) noticeEl.outerHTML = busyNotice("Restarting its sandbox", "Stopping its pod.");
  try {
    await api(cwURL(id, "/sandbox/restart"), {});
    toast(`${name}'s next turn starts a new pod with ${wants}`);
  } catch (e) {
    toast(errorMessage(e));
  }
  await redrawNotice(id);
}

// xterm.js loads when the first terminal opens: it is bigger than the rest of the
// dashboard. The integrity hashes pin these exact files, so the CDN can't give the
// page other code.
let xtermPromise: Promise<unknown[]> | null = null;
const loadXterm = () =>
  (xtermPromise ??= Promise.all(
    [
      "xterm@6.0.0/css/xterm.css sha384-n2n7twoohnW+d3myBKaUgl7DSiwidw6MkQy9oesGzkPpMjejKRR3XlnD+5yCdtBD",
      "xterm@6.0.0/lib/xterm.js sha384-f/1U6Z9wM4D71a5eRXEZnyOTMOvjqxr2XLwh+Go1OvIl3L3tOcvUrzudnhbECwl4",
      "addon-fit@0.11.0/lib/addon-fit.js sha384-txoiwu4RR2GD3qySbaj+BbzibkLbSJRcfqGYMu6z1EqHil4A2dyBiBW5dlacG6OR",
    ].map(
      (f) =>
        new Promise((ok, fail) => {
          const [path, integrity] = f.split(" ");
          const href = "https://cdn.jsdelivr.net/npm/@xterm/" + path;
          const tag = path.endsWith(".css")
            ? Object.assign(document.createElement("link"), { rel: "stylesheet", href })
            : Object.assign(document.createElement("script"), { src: href });
          Object.assign(tag, {
            integrity,
            crossOrigin: "anonymous",
            onload: ok,
            onerror: () => {
              xtermPromise = null;
              fail(new Error(`Couldn't load ${href}`));
            },
          });
          document.head.append(tag);
        })
    )
  ));

// terminal opens a shell in the coworker's sandbox (apiTerminal) in container. nav() closes it
// with the page, which ends the shell.
async function terminal(id: string, container: HTMLElement): Promise<void> {
  const n = state.navs;
  const mono = getComputedStyle(document.documentElement).getPropertyValue("--mono");
  await Promise.all([loadXterm(), document.fonts.load("13px " + mono)]);
  if (n !== state.navs) return;
  if (!window.Terminal || !window.FitAddon) throw new Error("xterm failed to initialize");
  const term = new window.Terminal({
    fontFamily: mono,
    fontSize: 13,
    fontWeightBold: 600,
    cursorBlink: true,
  });
  const fit = new window.FitAddon.FitAddon();
  term.loadAddon(fit);
  term.open(container);
  fit.fit();
  const ws = new WebSocket(
    `${location.origin.replace(/^http/, "ws")}${cwURL(id, "/terminal")}?cols=${term.cols}&rows=${term.rows}`
  );
  ws.binaryType = "arraybuffer";
  ws.onmessage = (e) => term.write(new Uint8Array(e.data as ArrayBuffer));
  ws.onclose = (e) => {
    // Tahoma says why before it closes normally (1000); any other close broke the
    // connection. Either way the cursor goes, as the shell takes no more keys.
    term.write((e.code === 1000 ? "" : "\r\n\x1b[2mDisconnected.\x1b[0m") + "\x1b[?25l");
    container.insertAdjacentHTML(
      "afterend",
      `<button style="margin-top:10px" onclick="nav()">Open a new shell</button>`
    );
    // Tahoma closed an idle terminal so the sandbox can pause: coming back to this page
    // (nav.ts calls listen when it is shown) or a key opens a new shell, resuming it.
    if (e.reason === "idle") {
      state.listen = () => {
        if (!document.hidden) void nav();
      };
    }
  };
  const send = (m: unknown) => {
    if (ws.readyState === WebSocket.OPEN) ws.send(JSON.stringify(m));
  };
  term.onData((input) => (ws.readyState === WebSocket.OPEN ? send({ input }) : state.listen?.()));
  term.onResize(({ cols, rows }) => send({ cols, rows }));
  const resized = new ResizeObserver(() => fit.fit());
  resized.observe(container);
  state.stream = {
    close() {
      resized.disconnect();
      ws.onclose = null;
      ws.close();
      term.dispose();
    },
  };
  term.focus();
}

export async function createApp(id: string): Promise<void> {
  try {
    const r = await api<{ install_url: string }>(cwURL(id, "/slack-app"), {});
    window.open(r.install_url, "_blank");
    await nav();
  } catch (e) {
    toast(errorMessage(e));
  }
}

// cronCell is a schedule's cron in words, with the cron itself as the tooltip; when cronWords
// doesn't know the pattern, the cron itself.
function cronCell(cron: string): string {
  const words = cronWords(cron);
  return words ? `<span class="cron" title="${esc(cron)}">${esc(words)}</span>` : `<code>${esc(cron)}</code>`;
}

export function newCoworker(): void {
  setNavigation(false);
  const m = openModal(
    `<div><h1 id="new-title" tabindex="-1" autofocus>New coworker</h1><div class="sub" style="margin-bottom:14px">Or just ask <b>${rootName()}</b> in Slack: “create Finch to triage Sentry in #ops, use codex”.</div>
    <div class="row" style="margin-bottom:14px"><button id="n_pick">Import a folder…</button><input id="n_dir" type="file" webkitdirectory hidden><span class="sub" id="n_got">AGENTS.md, SOUL.md, setup.sh and skills/, from an export or another agent tool</span></div>
    <div class="fieldwarn" id="n_setup_warn" role="status" style="margin-bottom:14px" hidden></div>
    <div class="form">
      <label for="n_name">Name</label><input id="n_name" placeholder="Paul Bunyan">
      <label for="n_handle">Slack handle</label><input id="n_handle" placeholder="Optional: @bunyan instead of @paul-bunyan">
      <label for="n_ins">Instructions (AGENTS.md)</label><textarea id="n_ins" rows="5" placeholder="You triage new Sentry issues…"></textarea>
      <label for="n_soul">Soul (SOUL.md)</label><textarea id="n_soul" rows="3" placeholder="Optional. Who it is: warm and direct, short answers…"></textarea>
      <label for="n_h">Harness</label><select id="n_h"><option value="">default</option><option>claude</option><option>codex</option><option>opencode</option><option value="script">script (tests only)</option></select>
      <div class="fieldwarn" id="n_h_warn" role="status" hidden></div>
      <label for="n_model">Model</label><select id="n_model"><option value="">harness default</option></select>
      <label for="n_sb">Sandbox</label><select id="n_sb"><option value="">default</option><option value="local">local (not isolated)</option><option>docker</option><option>e2b</option><option>nitro</option><option>daytona</option><option>rex</option></select>
      <div class="fieldwarn" id="n_sb_warn" role="status" hidden></div>
      <label for="n_img">Image</label><input id="n_img" placeholder="tahoma-base:latest / E2B template / Daytona snapshot / Rex server">
      <div class="fieldwarn" id="n_img_warn" role="status" hidden></div>
      <label for="n_repos">Repos</label><input id="n_repos" placeholder="owner/repo, owner/other">
      <label for="n_ch">Slack channel</label><input id="n_ch" placeholder="#ops">
    </div>
    <div class="row" style="margin-top:16px;justify-content:flex-end"><button onclick="this.closest('.modal').close()">Cancel</button><button class="primary" id="n_go">Create</button></div></div>`,
    { labelBy: "new-title" }
  );

  // Model is a dropdown of the chosen harness's models. It is typed instead when Tahoma has
  // no list for the harness (OpenCode, acp) or can't read one. The field is disabled while
  // its list loads, so nothing is picked from the last harness's list, and only the latest
  // request's answer is used. The model the field holds when it arrives stays chosen (an
  // imported folder's), added to the list if the list lacks it.
  let asking = 0;
  const models = async () => {
    const reqN = ++asking;
    const curModel = $<HTMLSelectElement | HTMLInputElement>("#n_model", m)!;
    curModel.disabled = true;
    const harnessVal = $<HTMLSelectElement>("#n_h", m)!.value;
    const got = await api<ModelOption[]>("/api/models?harness=" + encodeURIComponent(harnessVal)).catch(
      () => [] as ModelOption[]
    );
    if (reqN !== asking) return;
    const old = $<HTMLSelectElement | HTMLInputElement>("#n_model", m)!;
    const keep = old.value;
    if (got.length) {
      const sel = document.createElement("select");
      sel.id = "n_model";
      sel.innerHTML =
        `<option value="">harness default</option>` +
        got
          .map(
            (c) =>
              `<option value="${esc(c.ID)}">${esc(c.Description ? c.ID + " · " + c.Description : c.ID)}</option>`
          )
          .join("");
      if (keep && ![...sel.options].some((o) => o.value === keep)) sel.append(new Option(keep, keep));
      sel.value = keep;
      old.replaceWith(sel);
    } else {
      const inp = document.createElement("input");
      inp.id = "n_model";
      inp.placeholder = "harness default";
      inp.value = keep;
      old.replaceWith(inp);
    }
  };

  // Some choices give up what a coworker people use should have (choiceRisk, words.ts): the
  // script harness, and the local and machine sandboxes. Choosing one, or leaving "default"
  // where the deployment's default is one, says so under the field, and Create asks once more.
  let imported: ImportState = { files: {}, settings: {}, image: "" };
  const defaults: Record<"#n_h" | "#n_sb", string> = { "#n_h": "", "#n_sb": "" };
  let unknown = false; // the defaults couldn't be read

  const risks = () =>
    (["#n_h", "#n_sb"] as const)
      .map((f) => {
        const field = f === "#n_h" ? "harness" : "sandbox";
        const sel = $<HTMLSelectElement>(f, m)!;
        const v = sel.value || defaults[f];
        const says = choiceRisk(field, v, imported.settings.args);
        const why =
          !sel.value && unknown
            ? `Tahoma couldn't say what its default ${field} is: choose one.`
            : says
              ? (sel.value ? "" : `The default here is ${v}. `) + says
              : "";
        const w = $<HTMLElement>(f + "_warn", m)!;
        w.textContent = why;
        w.hidden = !why;
        return why;
      })
      .filter(Boolean);

  const warn = (sel: string, why: string) => {
    const w = $<HTMLElement>(sel, m)!;
    w.textContent = why;
    w.hidden = !why;
    return why;
  };

  // An imported setup.sh, and an image the import chose that is still in the field.
  const setupWarn = () => warn("#n_setup_warn", setupRisk(imported.files["setup.sh"]));
  // imported.image is the image the last import that set one put in the field (importAfter,
  // words.ts); it warns until the field says something else.
  const imageWarn = () => {
    const imgVal = $<HTMLInputElement>("#n_img", m)!.value;
    return warn("#n_img_warn", importedImageWarns(imgVal, imported) ? imageRisk(imgVal) : "");
  };

  $<HTMLInputElement>("#n_img", m)!.oninput = imageWarn;

  const defaultsRead = api<CoworkerDetail>("/api/coworkers/tahoma")
    .then((d) => {
      defaults["#n_h"] = d.config?.harness || "";
      defaults["#n_sb"] = d.config?.sandbox || "";
      for (const f of ["#n_h", "#n_sb"] as const) {
        if (defaults[f]) $<HTMLSelectElement>(f, m)!.options[0].text = `default (${defaults[f]})`;
      }
    })
    .catch(() => {
      unknown = true;
    })
    .then(risks);

  $<HTMLSelectElement>("#n_h", m)!.onchange = () => {
    $<HTMLSelectElement | HTMLInputElement>("#n_model", m)!.value = "";
    void models();
    risks();
  }; // a model is its harness's
  $<HTMLSelectElement>("#n_sb", m)!.onchange = risks;
  void models();

  $<HTMLButtonElement>("#n_pick", m)!.onclick = () => $<HTMLInputElement>("#n_dir", m)!.click();

  // The whole folder is read before the form changes, and Create waits for it, so a
  // person never creates from half a folder, or from the last folder's skills.
  $<HTMLInputElement>("#n_dir", m)!.onchange = async (e) => {
    const goBtn = $<HTMLButtonElement>("#n_go", m)!;
    const gotEl = $<HTMLElement>("#n_got", m)!;
    const files = (e.target as HTMLInputElement).files;
    if (!files) return;
    goBtn.disabled = true;
    try {
      const got = await importFolder(files);
      for (const [f, v] of Object.entries(got.form)) {
        const fieldEl = $<HTMLInputElement | HTMLTextAreaElement | HTMLSelectElement>(f, m);
        if (!fieldEl) continue;
        if (f === "#n_name" && fieldEl.value) continue; // a name already typed stays
        if (
          fieldEl.tagName === "SELECT" &&
          ![...(fieldEl as HTMLSelectElement).options].some((o) => o.value === v)
        ) {
          (fieldEl as HTMLSelectElement).append(new Option(v, v));
        }
        fieldEl.value = v;
      }
      imported = importAfter(imported, got, $<HTMLInputElement>("#n_img", m)!.value);
      void models();
      risks();
      setupWarn();
      imageWarn(); // the folder may have set the harness, the sandbox, the args, setup.sh or the image
      gotEl.textContent = got.seen.length
        ? `Imported ${got.seen.join(", ")}. Memory and schedules are not imported.`
        : "No AGENTS.md, SOUL.md, setup.sh, skills/ or tahoma.json in that folder.";
    } catch (err) {
      // importFolder checked everything before the form changed, so the form, imported and the
      // warnings for what they hold stay as they were (importAfter of a failure).
      imported = importAfter(imported, err instanceof Error ? err : new Error(String(err)));
      gotEl.textContent = "That folder was not imported: " + errorMessage(err);
    } finally {
      goBtn.disabled = false;
    }
  };

  $<HTMLButtonElement>("#n_go", m)!.onclick = async () => {
    await defaultsRead;
    const hVal = $<HTMLSelectElement>("#n_h", m)!.value;
    const sbVal = $<HTMLSelectElement>("#n_sb", m)!.value;
    if (unknown && (!hVal || !sbVal)) {
      risks();
      toast("Choose a harness and a sandbox: Tahoma couldn't say what its defaults are.");
      return;
    }
    risks();
    setupWarn();
    imageWarn();
    const ask = createConfirm({
      harness: hVal || defaults["#n_h"],
      sandbox: sbVal || defaults["#n_sb"],
      args: imported.settings.args,
      setup: !!imported.files["setup.sh"],
      image: !$<HTMLElement>("#n_img_warn", m)!.hidden,
    });
    if (ask && !confirm(ask)) return;
    const filesOut: Record<string, string> = { ...imported.files };
    const soulVal = $<HTMLTextAreaElement>("#n_soul", m)!.value;
    if (soulVal.trim()) filesOut["SOUL.md"] = soulVal;
    const body = {
      ...imported.settings,
      name: $<HTMLInputElement>("#n_name", m)!.value,
      handle: $<HTMLInputElement>("#n_handle", m)!.value,
      instructions: $<HTMLTextAreaElement>("#n_ins", m)!.value,
      files: filesOut,
      harness: hVal,
      model: $<HTMLSelectElement | HTMLInputElement>("#n_model", m)!.value,
      sandbox: sbVal,
      image: $<HTMLInputElement>("#n_img", m)!.value,
      channel: $<HTMLInputElement>("#n_ch", m)!.value,
      repos: $<HTMLInputElement>("#n_repos", m)!
        .value.split(",")
        .map((s) => s.trim())
        .filter(Boolean),
    };
    try {
      const created = await api<{ ID: string }>("/api/coworkers", body);
      m.close();
      go("/c/" + created.ID);
    } catch (e) {
      toast(errorMessage(e));
    }
  };
}

// importFolder reads a folder holding AGENTS.md, SOUL.md, setup.sh, skills/ and an export's
// tahoma.json: the values for the new-coworker form's fields (form, by selector), the
// files the form has no field for (setup.sh and skills), and the settings it has none
// for. An export's memory and schedules are not imported.
async function importFolder(list: FileList): Promise<ImportedFolder> {
  const got: ImportedFolder = { form: {}, files: {}, settings: {}, seen: [] };
  for (const f of Array.from(list)) {
    const [dir, ...rest] = f.webkitRelativePath.split("/");
    const p = rest.join("/");
    got.form["#n_name"] ||= dir;
    if (p === "AGENTS.md") got.form["#n_ins"] = await f.text();
    else if (p === "SOUL.md") got.form["#n_soul"] = await f.text();
    else if (p === "setup.sh" || p.startsWith("skills/")) got.files[p] = await f.text();
    else if (p === "tahoma.json") {
      const {
        fields: { name, handle, harness, model, sandbox, image, repos, channel },
        settings,
      } = readTahomaJSON(await f.text());
      got.settings = settings;
      Object.entries({
        "#n_name": name,
        "#n_handle": handle,
        "#n_h": harness,
        "#n_model": model,
        "#n_sb": sandbox,
        "#n_img": image,
        "#n_ch": channel,
        "#n_repos": repos?.join(", "),
      }).forEach(([k, v]) => {
        if (v) got.form[k] = v;
      });
    } else continue;
    const what = p.startsWith("skills/") ? "skills" : p;
    if (!got.seen.includes(what)) got.seen.push(what);
  }
  return got;
}
