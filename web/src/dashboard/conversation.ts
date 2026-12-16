// A handoff (handoffs.go) is one ask_coworker delegation with where its other end is: the
// conversation of the coworker asked, or of the coworker that asked. handStates is what the
// asker's page says of each state, and the badge it says it in.

import {
  $,
  ago,
  api,
  dur,
  errorMessage,
  esc,
  icon,
  js,
  logo,
  money,
  onCtrlEnter,
  pic,
  redirectToLoginIfOIDC,
  stateBadge,
  statusCard,
  toast,
} from "./lib";
import { md, mdPage, mdPlain, mdSetNames } from "./markdown";
import { saveAsSkill } from "./skills";
import { coworkerById, state } from "./state";
import type {
  ChangeView,
  CheckBack,
  ConversationResponse,
  EventData,
  Handoff,
  Run,
  RunEventRow,
  StatusCardData,
} from "./types";
import { nameHTML, plainTitle } from "./words";

const handStates: Record<string, [string, string]> = {
  asked: ["warn", "waiting to start"],
  answering: ["run", "working"],
  delegated: ["run", "asked another coworker"],
  answered: ["ok", "answered"],
  returned: ["ok", "answered"],
  failed: ["bad", "couldn't answer"],
};

const handLive = (h: Handoff): boolean => ["asked", "answering", "delegated"].includes(h.State);
const cwName = (id: string): string => coworkerById(id)?.Name || id;
// handWhen is how long a handoff has been in its state while that can still change, else when it ended.
const handWhen = (at: number, live: boolean): string =>
  !live || ago(at) === "just now" ? ago(at) : "for " + ago(at).replace(" ago", "");
// isAsk matches ask_coworker as each harness names it: mcp__tahoma__ask_coworker, tahoma.ask_coworker.
const isAsk = (tool?: string): boolean => /(^|__|\.)ask_coworker$/.test(tool || "");

// handoffRow is an ask in the asker's turn: who was asked and what, how that stands, and a
// link to the conversation where they answer. Every word of it is Tahoma's record of the ask,
// none the harness's report of the call: the question is that conversation's title, which is its
// start after "from <asker>: " (ask_coworker), masked as a tool event is (maskHandoffs).
function handoffRow(h: Handoff): string {
  const [cls, label] = handStates[h.State] || ["", esc(h.State)];
  const live = handLive(h);
  return `<a class="handoff" href="/conv/${h.Conversation}"><span class="hwho">${icon("corner-down-right")}${pic(coworkerById(h.Coworker)?.Picture)}Asked ${esc(cwName(h.Coworker))}</span>
    <span class="hq">${esc(h.Title.replace(/^from [^:]+: /, ""))}</span><span class="badge ${cls}">${label}</span><time class="sub" data-at="${h.At}"${live ? " data-live" : ""}>${handWhen(h.At, live)}</time>${icon("chevron-right")}</a>`;
}

export interface AskCall<ID = number | string> {
  id: ID;
  text?: string;
}

// pairAsks gives each of a turn's ask_coworker calls that went through the handoff it made: the
// one whose first turn (AskedRun) is the run the call's result names, "Asked Wren (run 12). …"
// (ask_coworker). Asks made together reach the database in any order, so the order of the calls
// says nothing of which handoff is whose. A call left over is paired only when it is the one
// call and the one handoff left over, and not when its result names a run and the handoff has
// another: those are known to be different asks (the call's handoff is gone, and the handoff's
// call isn't among these). Otherwise it stays a tool call, and the handoffs left over get rows
// of their own. calls are {id, text}: a call's id and its result's text (askCalls). It returns
// a Map from a call's id to its handoff.
export function pairAsks<ID = number | string, H extends Pick<Handoff, "AskedRun"> = Handoff>(
  calls: AskCall<ID>[],
  asks: H[]
): Map<ID, H> {
  const by = new Map<ID, H>();
  const left = new Set(asks);
  const rest: Array<{ id: ID; run: number }> = [];
  for (const c of calls) {
    const run = +(/\(run (\d+)\)/.exec(c.text || "")?.[1] || 0);
    const h = run ? asks.find((item) => item.AskedRun === run && left.has(item)) : undefined;
    if (h) {
      by.set(c.id, h);
      left.delete(h);
    } else {
      rest.push({ id: c.id, run });
    }
  }
  const [h] = left;
  if (rest.length === 1 && left.size === 1 && !(rest[0].run && h.AskedRun)) by.set(rest[0].id, h);
  return by;
}

export interface ToolCallRow {
  row: number;
  x: EventData;
}

// askCalls picks the ask_coworker calls that went through from a turn's tool calls, as pairAsks
// takes them. tcs are {row, x}: a call's event's RowID and its data; results are the turn's
// tool results by tool_id, and resultCounts (when given) counts how many tool_result events
// arrived for each tool_id. A call is known by its RowID, which Tahoma gave it. Its tool_id
// is the harness's word: one that two calls share, or that received more than one result, says
// nothing of whose result it is, so neither is taken, and a call can't pass for another by
// using its id.
export function askCalls(
  tcs: ToolCallRow[],
  results: Record<string, EventData | undefined>,
  resultCounts?: Record<string, number>
): AskCall<number>[] {
  const n = new Map<string | undefined, number>();
  tcs.forEach((c) => n.set(c.x.tool_id, (n.get(c.x.tool_id) || 0) + 1));
  return tcs
    .filter(({ x }) => {
      const res = x.tool_id ? results[x.tool_id] : undefined;
      return (
        isAsk(x.tool) &&
        n.get(x.tool_id) === 1 &&
        !!res &&
        !res.is_error &&
        (!resultCounts || resultCounts[x.tool_id!] === 1)
      );
    })
    .map((c) => ({ id: c.row, text: results[c.x.tool_id!]?.text }));
}

// short is a title cut to fit a turn's heading.
const short = (s: string): string => (s.length > 60 ? s.slice(0, 58) + "…" : s);

// handWho heads a turn another coworker started: the one that asked for this conversation
// (verb "asked", then the start of the title of the conversation it asked from) or the one whose
// answer the turn brings back (verb "answered"), linked to that coworker's conversation.
const handWho = (h: Handoff, verb: "asked" | "answered"): string =>
  `<a href="/conv/${h.Conversation}" title="${esc(plainTitle(h.Title))}">${pic(coworkerById(h.Coworker)?.Picture)}${esc(cwName(h.Coworker))} ${verb}</a>${
    verb === "asked" && h.Title ? ` · ${esc(short(plainTitle(h.Title)))}` : ""
  }`;

export async function conversation(id: number): Promise<void> {
  const n = state.navs;
  const d = await api<ConversationResponse>("/api/conversations/" + id);
  if (n !== state.navs) return;
  const cv = d.conversation;
  const cw = coworkerById(cv.Coworker);
  const face = pic(cw?.Picture);
  const name = cw?.Name || cv.Coworker;
  // A conversation another coworker asked for says who asked, in place of where it is.
  const asker = (d.handoffs || []).find((h) => h.Kind === "from");
  $<HTMLElement>("#main")!.innerHTML = `
    <div class="row"><a href="/c/${esc(cv.Coworker)}">← ${esc(name)}</a></div>
    <div class="row" style="margin-top:6px"><h1 class="grow">${esc(plainTitle(cv.Title) || "Conversation")}</h1>
      ${cv.Channel ? `<span class="badge">Slack ${esc(d.channel_name || cv.Channel)}</span>` : asker ? `<a class="badge" href="/conv/${asker.Conversation}" title="${esc(plainTitle(asker.Title))}">asked by ${esc(cwName(asker.Coworker))}</a>` : `<span class="badge">web</span>`}
      ${cv.SessionID ? `<span class="badge" title="harness session">${logo(cv.Harness)} ${esc(cv.SessionID.slice(0, 12))}</span>` : ""}
      <label class="row" style="gap:4px;font-size:12.5px;color:var(--muted)"><input type="checkbox" id="rawt" style="width:auto"> all events</label></div>
    <button id="earlier" style="margin-top:14px">Show earlier turns</button>
    <div class="timeline" id="tl"></div>
    <div id="scard"></div>
    <div id="cback"></div>
    <div class="composer">${cv.Channel ? `<div class="cnote">A reply goes in the Slack thread too, in ${esc(d.slack_where || "Slack")}</div>` : ""}<textarea id="reply" rows="2" placeholder="Reply…"></textarea><button class="primary" id="send">${icon("send")}Send</button></div>`;

  // The page holds the newest turns and loads earlier ones on request; next is the cursor
  // of the turns before the oldest it holds ("" when it holds the first).
  const runs: Record<number, Run> = {};
  const events: Record<number, RunEventRow[]> = {};
  const seen = new Set<number>();
  const hands = new Map<string, Handoff>();
  // What has been typed in a secret's field, by card: its text, selection and focus, kept in
  // the page alone across redraws (with all events shown, the card has no field) until the
  // card is answered.
  const drafts = new Map<
    string,
    { value: string; start: number | null; end: number | null; focused: boolean }
  >();
  // The change cards this page has drawn: one drawn first while it can be answered opens
  // beside its Confirm (approvalCard), and then keeps the reader's open or closed.
  const shownChanges = new Set<string>();
  let next = d.next;

  // The handoffs the page holds, by kind and delegation: a later copy of one has its newer state.
  const addHands = (hs?: Handoff[]) => (hs || []).forEach((h) => hands.set(h.Kind + h.ID, h));
  const add = (rs?: Run[], evs?: RunEventRow[]) => {
    (rs || []).forEach((r) => {
      const prev = runs[r.ID];
      if (prev) {
        if (!r.Prompt && prev.Prompt) r.Prompt = prev.Prompt;
        if (!r.Result && prev.Result) r.Result = prev.Result;
        runs[r.ID] = Object.assign({}, prev, r);
      } else {
        runs[r.ID] = r;
      }
    });
    (evs || []).forEach((e) => {
      if (!seen.has(e.RowID)) {
        seen.add(e.RowID);
        (events[e.Run] ||= []).push(e);
      }
    });
  };

  const render = () => {
    const earlierBtn = $<HTMLButtonElement>("#earlier");
    if (earlierBtn) earlierBtn.hidden = !next;
    const raw = !!$<HTMLInputElement>("#rawt")?.checked;
    // A redraw keeps open the steps the reader opened, and the drafts in secrets' fields.
    const opened = new Set(
      [...document.querySelectorAll<HTMLElement>("#tl details[open][data-k]")].map(
        (el) => el.dataset.k || ""
      )
    );
    for (const i of document.querySelectorAll<HTMLInputElement>("#tl .approval input")) {
      const cid = i.dataset.id;
      if (cid) {
        drafts.set(cid, {
          value: i.value,
          start: i.selectionStart,
          end: i.selectionEnd,
          focused: i === document.activeElement,
        });
      }
    }
    // In the order the runs were taken: a run that continues a request after work_in has the place of its first run.
    const place = (rid: number) => runs[rid].Continues || rid;
    const ids = Object.keys(runs)
      .map(Number)
      .sort((a, b) => place(a) - place(b) || a - b);
    const hs = [...hands.values()];
    // The turns' markdown draws at most MD_PAGE elements between them, the newest turns' first.
    mdPage();
    $<HTMLElement>("#tl")!.innerHTML = ids
      .reverse()
      .map((rid) => {
        const r = runs[rid];
        const evs = (events[rid] || []).sort((a, b) => a.RowID - b.RowID);
        // The turn's asks, oldest first; the
        // turn that brought an answer back; and the turn another coworker asked for.
        const asks = hs.filter((h) => h.Kind === "asked" && h.Run === rid).sort((a, b) => a.ID - b.ID);
        const back = hs.find((h) => h.Kind === "asked" && h.ReturnRun === rid);
        const from = hs.find((h) => h.Kind === "from" && h.Run === rid);
        // A run that continues a request after work_in has work_in's prompt, not the request's sender's.
        const who = r.Continues
          ? "work_in"
          : r.TriggerKind === "human"
            ? null
            : r.TriggerKind === "cron"
              ? "schedule"
              : r.TriggerKind === "check_back"
                ? "check-back"
                : r.TriggerKind === "alert"
                  ? "alert from " + r.TriggerUser
                  : r.TriggerKind === "watch"
                    ? "watched message from " + r.TriggerUser
                    : r.TriggerKind === "peer"
                      ? cwName(r.TriggerUser)
                      : r.TriggerKind === "webhook"
                        ? "webhook " + r.TriggerUser
                        : r.TriggerUser;
        const whoHTML =
          !r.Continues && back
            ? handWho(back, "answered")
            : !r.Continues && from
              ? handWho(from, "asked")
              : who === null
                ? nameHTML(r.TriggerUser)
                : esc(who);
        const files = (r.Files || []).map((f) => f.name || f.id).join(", ");
        let html = `<div class="msg user"><div class="who">${whoHTML} · turn ${r.ID}</div>${md(r.Prompt)}${files ? `<div class="sub">attached: ${esc(files)}</div>` : ""}</div>`;
        const results: Record<string, EventData> = {};
        const resultCounts: Record<string, number> = {};
        const answers: Record<string, string | undefined> = {};
        evs.forEach((e) => {
          const x = JSON.parse(e.Data) as EventData;
          if (x.kind === "tool_result" && x.tool_id) {
            results[x.tool_id] = x;
            resultCounts[x.tool_id] = (resultCounts[x.tool_id] || 0) + 1;
          }
          if (x.approval) answers[x.approval] = x.text;
        });
        // An ask that went through is its handoff; one refused, or still being made, is a tool call like any other.
        const tcs: ToolCallRow[] = raw
          ? []
          : evs
              .map((e) => ({ row: e.RowID, x: JSON.parse(e.Data) as EventData }))
              .filter((c) => c.x.kind === "tool_call");
        const paired = pairAsks(askCalls(tcs, results, resultCounts), asks);
        const rowed = new Set(paired.values());
        let attempt: number | null = null;
        let lastText = "";
        let steps: EventData[] = [];
        // Tool calls in a row, between the coworker's messages, are drawn as one group of steps.
        const flush = () => {
          html += toolSteps(steps, results, r.State === "running", opened);
          steps = [];
        };
        for (const e of evs) {
          const x = JSON.parse(e.Data) as EventData;
          if (e.Attempt > 0 && attempt !== null && e.Attempt !== attempt) {
            flush();
            html += `<div class="status">— attempt ${e.Attempt} —</div>`;
          }
          if (e.Attempt > 0) attempt = e.Attempt;
          if (raw) {
            html += rawEvent(e, x);
            continue;
          }
          if (x.kind === "tool_call" && paired.has(e.RowID)) {
            flush();
            html += handoffRow(paired.get(e.RowID)!);
            continue;
          }
          if (x.kind === "tool_call") {
            steps.push(x);
            continue;
          }
          if (
            x.kind === "tool_result" ||
            x.kind === "result" ||
            (x.kind === "text" && !x.text) ||
            (x.quiet && (x.kind === "status" || e.Kind === "status"))
          )
            continue;
          if (x.approval) continue; // the answer to a question shows in its card
          if (x.kind === "text" && r.Quiet && (x.text || "").trim() === "NO_REPLY") continue; // said below
          flush();
          if (x.kind === "approval" && x.change && x.id && !shownChanges.has(x.id)) {
            shownChanges.add(x.id);
            if (answers[x.id] === undefined && Number(x.expires_at || 0) * 1000 > Date.now())
              opened.add("chg-" + x.id);
          }
          if (x.kind === "approval")
            html += approvalCard(x, x.id ? answers[x.id] : undefined, opened);
          else if (x.kind === "text") {
            lastText = x.text || "";
            html += `<div class="msg"><div class="who">${face}${esc(name)}</div>${md(x.text)}</div>`;
          } else if (x.kind === "status" || e.Kind === "status") {
            html += `<div class="status">${mdPlain(x.text, x.link)}</div>`;
          } else if (x.kind === "error") {
            html += `<div class="msg" style="border-color:var(--bad)"><div class="who">error</div>${mdPlain(x.text, x.link)}</div>`;
          }
        }
        flush();
        // Asks whose tool call the page doesn't have, as once its events are no longer kept, or couldn't pair.
        if (!raw) html += asks.filter((h) => !rowed.has(h)).map((h) => handoffRow(h)).join("");
        // A quiet turn whose whole answer is NO_REPLY posted nothing (Server.deliver).
        if (r.State === "succeeded" && r.Quiet && (r.Result || "").trim() === "NO_REPLY" && !raw) {
          html += `<div class="status">${esc(name)} had nothing to add, so nothing was posted.</div>`;
        } else if (
          r.State === "succeeded" &&
          r.Result &&
          !raw &&
          r.Result.trim() !== lastText.trim()
        ) {
          html += `<div class="msg" style="border-color:var(--ok)"><div class="who">${face}${esc(name)} · final answer</div>${md(r.Result)}</div>`;
        }
        if (r.State === "failed" && !raw) {
          html += `<div class="msg" style="border-color:var(--bad)"><div class="who">failed</div>${mdPlain(r.Error)}</div>`;
        }
        html += `<div class="runfoot">${stateBadge(r.State)} <span>r${r.Revision}</span> <span>attempt ${r.Attempts}</span>
        ${r.StartedAt ? `<span>${dur(r.StartedAt, r.EndedAt || null)}</span>` : ""} ${r.CostUSD ? `<span>${money(r.CostUSD)}</span>` : ""}
        ${r.TokensIn ? `<span>${r.TokensIn.toLocaleString()} in / ${(r.TokensOut || 0).toLocaleString()} out</span>` : ""}
        ${r.SandboxID ? `<span>${esc(r.SandboxID)}</span>` : ""} ${r.Flagged ? `<span class="badge bad">credential flagged: ${esc(r.Flagged)}</span>` : ""}
        ${!raw && r.State === "succeeded" && !r.Flagged && r.Result?.trim() && !(r.Quiet && r.Result.trim() === "NO_REPLY")
          ? `<button class="btn-subtle" data-skill-run="${r.ID}">${icon("save")}Save as skill</button>` : ""}
        ${r.State === "running" || r.State === "queued" ? `<button onclick="cancelRun(${r.ID})">${icon("x")}Cancel</button>` : ""}</div>`;
        return html;
      })
      .reverse()
      .join("");
    for (const button of document.querySelectorAll<HTMLButtonElement>("#tl button[data-skill-run]")) {
      button.onclick = () => {
        // The old timeline stays visible until the next conversation has loaded.
        if (n !== state.navs) return;
        void saveAsSkill(runs[Number(button.dataset.skillRun)].Result!, cv);
      };
    }
    const fields = new Map<string, HTMLInputElement>(
      [...document.querySelectorAll<HTMLInputElement>("#tl .approval input")]
        .filter((i) => !!i.dataset.id)
        .map((i) => [i.dataset.id!, i])
    );
    for (const [cid, draft] of drafts) {
      const i = fields.get(cid);
      if (i) {
        i.value = draft.value;
        if (draft.focused) {
          i.focus();
          i.setSelectionRange(draft.start, draft.end);
        }
      } else if (!raw) {
        drafts.delete(cid); // answered or expired
      }
    }
  };

  // The coworker's status card (set_status) comes after the newest turn, where the conversation
  // stands now, and scrolls with the turns; the stream sends it again when it changes. Its Reply
  // is the page's own box, under it, so a draft there outlives every change to the card.
  // Someone reading at the end of the page stays there as the card and the check-back line
  // under it change size, so new turns keep coming into view (soon).
  const atEnd = () => innerHeight + scrollY >= document.body.scrollHeight - 80;
  const keepEnd = (f: () => void) => {
    const end = atEnd();
    f();
    if (end) scrollTo(0, document.body.scrollHeight);
  };

  let shown = "";
  const showStatus = (x: StatusCardData) => {
    const key = JSON.stringify([x.status, x.status_answer, x.status_reply, x.status_last]);
    if (key === shown) return;
    shown = key;
    const card = statusCard(x, { coworker: name, reply: () => $<HTMLTextAreaElement>("#reply")?.focus() });
    keepEnd(() => $<HTMLElement>("#scard")?.replaceChildren(...(card ? [card] : [])));
  };
  let lastCard: StatusCardData = d;
  showStatus(d);

  // A check-back the coworker set (check_back) shows under the card until its turn is
  // queued; the stream sends it with the card. Cancel deletes it.
  const showCheckBack = (cb?: CheckBack | null) => {
    if (!cb) {
      keepEnd(() => $<HTMLElement>("#cback")?.replaceChildren());
      return;
    }
    const at = new Date(cb.due_at * 1000);
    const today = at.toDateString() === new Date().toDateString();
    const whenStr =
      at.toLocaleTimeString([], { hour: "numeric", minute: "2-digit" }) +
      (today ? "" : " " + at.toLocaleDateString([], { weekday: "short" }));
    keepEnd(() => {
      const cback = $<HTMLElement>("#cback");
      if (cback) {
        cback.innerHTML = `<div class="cback">${icon("history")}<span class="grow"><b>Checking back at ${esc(whenStr)}</b>, until ${esc(cb.until)}<span class="sub">${esc(cb.note)}</span></span><button id="cbcancel">${icon("x")}Cancel</button></div>`;
      }
    });
    const cancelBtn = $<HTMLButtonElement>("#cbcancel");
    if (cancelBtn) {
      cancelBtn.onclick = async () => {
        try {
          await api(`/api/conversations/${id}/check-back/cancel`, {});
          if (n === state.navs) {
            showCheckBack(null);
            toast("Check-back cancelled");
          }
        } catch (e) {
          if (n === state.navs) toast("Not cancelled: " + errorMessage(e), 6000);
        }
      };
    }
  };
  showCheckBack(d.check_back);

  state.timer = setInterval(() => {
    shown = "";
    showStatus(lastCard); // its "Waiting 2h" and "updated 5m ago" move on
    // A question card that has expired since it was drawn loses its buttons.
    if (
      [...document.querySelectorAll<HTMLElement>(".approval[data-exp]")].some(
        (c) => +(c.dataset.exp || 0) * 1000 <= Date.now()
      )
    )
      soon();
    document.querySelectorAll<HTMLElement>("#tl time[data-at]").forEach((t) => {
      t.textContent = handWhen(+(t.dataset.at || 0), "live" in t.dataset);
    });
  }, 30000);

  mdSetNames(d.names);
  add(d.runs, d.events);
  addHands(d.handoffs);
  render();

  const rawt = $<HTMLInputElement>("#rawt");
  if (rawt) rawt.onchange = render;

  let pending = false;
  const soon = () => {
    if (!pending) {
      pending = true;
      requestAnimationFrame(() => {
        pending = false;
        keepEnd(render);
      });
    }
  };

  // The stream sends what the page doesn't have: events after `after`, and changes to the
  // turns from `from` on. Showing earlier turns streams again from the earliest shown, so
  // an unfinished turn among them keeps updating. EventSource sends Last-Event-ID on
  // reconnect so events are resumed without gaps or duplicates. listen leaves the stream
  // closed while the tab is hidden, and visibilitychange calls listen again.
  const oldest = (rs?: Run[]) => (rs?.length ? rs[rs.length - 1].ID : 0); // pages come newest first
  let after = d.after;
  let from = oldest(d.runs);

  state.listen = () => {
    if (state.stream) state.stream.close();
    if (document.hidden) return;
    const loaded = Object.values(runs);
    const known = loaded.reduce((m, r) => (r.ID > m ? r.ID : m), 0);
    const open = loaded
      .filter((r) => r.State === "queued" || r.State === "running")
      .map((r) => r.ID)
      .join(",");
    const es = new EventSource(
      `/api/conversations/${id}/stream?after=${after}&from=${from}&known=${known}${open ? `&open=${open}` : ""}`
    );
    state.stream = es;
    es.addEventListener("ev", (m) => {
      const e = JSON.parse((m as MessageEvent).data) as RunEventRow;
      after = e.RowID;
      add([], [e]);
      soon();
    });
    es.addEventListener("names", (m) => {
      mdSetNames(JSON.parse((m as MessageEvent).data) as Record<string, string>);
      soon();
    });
    es.addEventListener("runs", (m) => {
      add(JSON.parse((m as MessageEvent).data) as Run[], []);
      soon();
    });
    es.addEventListener("status", (m) => {
      lastCard = JSON.parse((m as MessageEvent).data) as StatusCardData;
      showStatus(lastCard);
      showCheckBack(lastCard.check_back);
    });
    // Every handoff of the turns streamed, so one that is gone (its coworker was deleted) goes from the page.
    es.addEventListener("handoffs", (m) => {
      hands.clear();
      addHands(JSON.parse((m as MessageEvent).data) as Handoff[]);
      soon();
    });
    let checkingAuth = false;
    es.onerror = () => {
      if (es.readyState !== EventSource.CLOSED || state.authMode !== "oidc" || state.leaving || checkingAuth) {
        return;
      }
      checkingAuth = true;
      void fetch("/api/overview", { credentials: "same-origin" })
        .then((r) => {
          if (redirectToLoginIfOIDC(r)) {
            es.close();
          }
        })
        .catch(() => {})
        .finally(() => {
          checkingAuth = false;
        });
    };
  };
  state.listen();

  const earlierBtn = $<HTMLButtonElement>("#earlier");
  if (earlierBtn) {
    earlierBtn.onclick = async () => {
      const p = await api<ConversationResponse>(`/api/conversations/${id}?before=${next}`);
      const h = document.body.scrollHeight;
      if (n !== state.navs) return; // another page is on screen now
      add(p.runs, p.events);
      addHands(p.handoffs);
      next = p.next;
      mdSetNames(p.names);
      render();
      scrollBy(0, document.body.scrollHeight - h); // keep in view what was
      from = oldest(p.runs);
      state.listen?.();
    };
  }

  // The reply stays in the box until Tahoma has it: a refused or failed send says why and
  // leaves the words to send again. While one is on its way, Send does nothing.
  let sending = false;
  const send = async () => {
    const box = $<HTMLTextAreaElement>("#reply");
    const sendBtn = $<HTMLButtonElement>("#send");
    if (!box || !sendBtn) return;
    const text = box.value.trim();
    if (!text || sending) return;
    sending = true;
    sendBtn.disabled = true;
    try {
      const r = await api<{ posted?: boolean }>("/api/chat", { conversation: id, text });
      if (box.value.trim() === text) box.value = "";
      if (cv.Channel && n === state.navs)
        toast(r.posted ? "Sent, and posted in the Slack thread." : "Sent. It couldn't be posted in the Slack thread.");
    } catch (e) {
      if (n === state.navs) toast("Not sent: " + errorMessage(e), 6000);
    } finally {
      sending = false;
      const curSend = $<HTMLButtonElement>("#send");
      if (curSend) curSend.disabled = false;
    }
  };
  const sendBtn = $<HTMLButtonElement>("#send");
  const replyEl = $<HTMLTextAreaElement>("#reply");
  if (sendBtn) sendBtn.onclick = () => void send();
  if (replyEl) onCtrlEnter(replyEl, () => void send());
  setTimeout(() => scrollTo(0, document.body.scrollHeight), 300);
}

// rawEvent shows one stored event as a row: number, kind, a readable summary and
// time; opening it lists every field, with JSON input formatted and text unescaped.
function rawEvent(e: RunEventRow, x: EventData): string {
  // A text event with only a session id is the harness announcing its session.
  const kind = x.kind === "text" && !x.text && x.session_id ? "session" : x.kind || e.Kind;
  const line = (s: unknown) => String(s || "").replace(/\s+/g, " ").trim();
  const summary =
    kind === "tool_call"
      ? `${x.tool || "tool"} ${line(x.input)}`
      : kind === "tool_result"
        ? (x.is_error ? "error: " : "") + (line(x.text) || "(no output)")
        : kind === "result"
          ? `${money(x.cost_usd)} · ${(x.tokens_in || 0).toLocaleString()} in / ${(x.tokens_out || 0).toLocaleString()} out`
          : line(x.text) || x.session_id || "";
  const fields = Object.entries(x)
    .filter(([k]) => k !== "kind")
    .map(([k, v]) => {
      const s = k === "input" ? pretty(String(v ?? "")) : typeof v === "string" ? v : JSON.stringify(v);
      return `<dt>${esc(k)}</dt><dd>${s.length > 80 || s.includes("\n") ? `<pre>${esc(s)}</pre>` : `<code>${esc(s)}</code>`}</dd>`;
    })
    .join("");
  const at = e.At ? new Date(e.At).toLocaleTimeString() : "";
  return `<details class="tool ev ${x.is_error ? "err" : ""}"><summary><span class="seq">#${e.Seq}</span><span class="kind k-${esc(kind)}">${esc(kind.replace("_", " "))}</span>
    <span class="prev">${esc(summary.slice(0, 220))}</span><span class="at">${at}</span></summary><div class="body"><dl>${fields}</dl></div></details>`;
}

const TOOL_STATE_LABELS: Record<string, string> = {
  ok: "done",
  err: "error",
  run: "running",
  cut: "no result",
};

// toolSteps draws a run of tool calls as quiet lines, below the coworker's words: each says the
// tool and the input's telling part (a command, a file, a headline) and opens to the whole
// input and result. Two or more fold into one line, "N steps", that says the latest; it stays
// open across redraws once the reader opens it (opened holds the keys of the open ones).
function toolSteps(
  steps: EventData[],
  results: Record<string, EventData | undefined>,
  running: boolean,
  opened: Set<string>
): string {
  if (!steps.length) return "";
  const row = (x: EventData) => {
    const res = x.tool_id ? results[x.tool_id] : undefined;
    const [tool, server] = toolParts(x.tool);
    const k = "t" + (x.tool_id || "");
    // A call with no result in a turn that has ended was cut off (cancelled, or the harness
    // stopped): it says so rather than pass for done.
    const st = res ? (res.is_error ? "err" : "ok") : running ? "run" : "cut";
    return `<details class="tool q ${st}" data-k="${esc(k)}"${opened.has(k) ? " open" : ""}><summary>${icon("chevron-right", "icon tchev")}<span class="tdot" role="img" aria-label="${TOOL_STATE_LABELS[st]}"></span><span class="name">${esc(tool)}</span>${server ? `<span class="srv">${esc(server)}</span>` : ""}<span class="prev">${esc(toolPreview(x.tool, x.input))}</span>${st === "err" ? `<span class="terr">error</span>` : st === "cut" ? `<span class="tcut">no result</span>` : ""}</summary>
      <div class="body"><div class="sub">input</div><pre>${esc(pretty(x.input))}</pre>${res ? `<div class="sub">result</div><pre>${esc(res.text || "")}</pre>` : ""}</div></details>`;
  };
  if (steps.length === 1) return row(steps[0]);
  // While any call is unfinished (calls can run side by side) the group says the first of them.
  const open = running ? steps.find((x) => !(x.tool_id && results[x.tool_id])) : undefined;
  const shown = open || steps[steps.length - 1];
  const k = "g" + (steps[0].tool_id || "");
  const [tool] = toolParts(shown.tool);
  const errs = steps.filter((x) => (x.tool_id ? results[x.tool_id]?.is_error : false)).length;
  return `<details class="steps${open ? " run" : ""}" data-k="${esc(k)}"${opened.has(k) ? " open" : ""}><summary>${icon("chevron-right", "icon tchev")}<span class="tdot" aria-hidden="true"></span><span class="n">${steps.length} steps</span>${errs ? `<span class="terr">${errs} failed</span>` : ""}<span class="prev">${open ? "now: " : "last: "}${esc(tool)} ${esc(toolPreview(shown.tool, shown.input))}</span></summary><div class="stepsbody">${steps.map(row).join("")}</div></details>`;
}

// toolParts is a tool's name as a person reads it, with the MCP server it came from apart:
// mcp__tahoma__set_status is ["set_status", "tahoma"].
function toolParts(t?: string): [string, string] {
  const s = String(t || "");
  const i = s.startsWith("mcp__") ? s.indexOf("__", 6) : -1; // a server's name is one character or more
  return i > 0 && i + 2 < s.length ? [s.slice(i + 2), s.slice(5, i)] : [s || "tool", ""];
}

// toolPreview is the part of a tool's input that says what the call does: a shell command, a
// file, an address, a search, a headline; else the first text in it, else the input itself.
function toolPreview(_tool?: string, input?: string): string {
  let x: unknown;
  try {
    x = JSON.parse(input || "");
  } catch {
    return String(input || "").slice(0, 200);
  }
  if (!x || typeof x !== "object") return String(input || "").slice(0, 200);
  const rec = x as Record<string, unknown>;
  const keys = [
    "command",
    "file_path",
    "path",
    "notebook_path",
    "url",
    "query",
    "pattern",
    "headline",
    "description",
    "prompt",
    "text",
    "name",
  ];
  const v =
    keys.map((k) => rec[k]).find((val) => typeof val === "string" && val.trim()) ??
    Object.values(rec).find((val) => typeof val === "string" && val.trim());
  const s = typeof v === "string" ? v : String(input ?? ""); // not x again: stringify can throw on deep input
  return s.replace(/\s+/g, " ").trim().slice(0, 200);
}

function pretty(s?: string): string {
  try {
    return JSON.stringify(JSON.parse(s || ""), null, 2);
  } catch {
    return s || "";
  }
}

export async function cancelRun(id: number): Promise<void> {
  await api(`/api/runs/${id}/cancel`, {});
  toast("Cancelling run " + id);
}

// approvalCard draws a question a turn put to the person who started it (askApproval): its
// buttons for that person while it is open, whom it waits on for anyone else, then Tahoma's
// words for the answer (answer, the status event naming the question), or that it expired.
// Every word is Tahoma's or the coworker's, so all of it is set as text.
function approvalCard(x: EventData, answer: string | undefined, opened: Set<string>): string {
  const exp = Number(x.expires_at || 0);
  const open = answer === undefined && exp * 1000 > Date.now();
  const foot =
    answer !== undefined
      ? `<div class="sub">${esc(answer)}</div>`
      : !open
        ? `<div class="sub">Expired: nothing was done.</div>`
        : x.asker === state.meActor && x.secret
          ? `<form class="row" onsubmit="saveSecret(event,${js(x.id)})"><input type="password" autocomplete="off" required data-id="${esc(x.id)}" aria-label="${esc(x.title)}" placeholder="Paste it here"><button class="${esc(x.style)}">${esc(x.yes)}</button><button type="button" onclick="answerApproval(this,${js(x.id)},false)">${esc(x.no)}</button></form>`
          : x.asker === state.meActor
            ? `<div class="row"><button class="${esc(x.style)}" onclick="answerApproval(this,${js(x.id)},true)">${esc(x.yes)}</button><button onclick="answerApproval(this,${js(x.id)},false)">${esc(x.no)}</button></div>`
            : `<div class="sub">Waiting on ${nameHTML(x.asker)}.</div>`;
  // A change shows itself whole, as its confirm page does, open beside Confirm while it can be
  // answered (render opens it), so its values are seen and not only the coworker's words.
  let whole = "";
  if (x.change && open && x.id) {
    const k = "chg-" + x.id;
    if (!changeViews.has(x.id)) void loadChange(x.id);
    whole = `<details data-k="${esc(k)}"${opened.has(k) ? " open" : ""}><summary>The whole change</summary><div class="chg" data-id="${esc(x.id)}">${changeViews.get(x.id) ?? "Loading…"}</div></details>`;
  }
  return `<div class="approval${open ? `" data-exp="${exp}` : " done"}"><b>${esc(x.title)}</b><div class="q">${esc(x.text)}</div>${whole}${foot}</div>`;
}

// What open change questions' cards show of them, by card, read once (apiApprovalChange):
// each field's old value over its new one. Values are config, shown as text. A failed read
// is kept only until it is tried again, with Retry or the next redraw.
const changeViews = new Map<string, string>();
export async function loadChange(id: string): Promise<void> {
  changeViews.set(id, "Loading…");
  let html: string;
  try {
    const d = await api<ChangeView>("/api/approvals/" + encodeURIComponent(id));
    html =
      (d.stale ? `<div class="sub">${esc(d.stale)}</div>` : "") +
      `<table>${(d.changes || [])
        .map(
          (c) =>
            `<tr><th>${esc(c.Field)}</th><td>${c.Old ? `<pre>${esc(c.Old)}</pre><div class="sub">↓</div>` : ""}<pre>${esc(c.New)}</pre></td></tr>`
        )
        .join("")}</table>`;
    changeViews.set(id, html);
  } catch (e) {
    changeViews.delete(id);
    html = `<div class="sub">${esc(errorMessage(e))} <button onclick="loadChange(${js(id)})">Retry</button></div>`;
  }
  for (const d of document.querySelectorAll<HTMLElement>("#tl .approval .chg")) {
    if (d.dataset.id === id) d.innerHTML = html;
  }
}

// answerApproval sends the answer (apiApproval); its words come back as the card's answer.
export async function answerApproval(
  btn: HTMLButtonElement | HTMLElement,
  id: string,
  yes: boolean,
  value?: string
): Promise<boolean> {
  const bs = btn.closest(".row")?.querySelectorAll<HTMLButtonElement>("button") ?? [];
  bs.forEach((b) => {
    b.disabled = true;
  });
  try {
    const r = await api<{ message: string }>("/api/approvals/" + encodeURIComponent(id), {
      Yes: yes,
      Value: value,
    });
    toast(r.message);
    return true;
  } catch (e) {
    bs.forEach((b) => {
      b.disabled = false;
    });
    toast(errorMessage(e));
    return false;
  }
}

// saveSecret is Save on a secret's card: the value goes to Tahoma over the dashboard's
// sign-in, and from the field only once it is saved.
export async function saveSecret(e: SubmitEvent, id: string): Promise<void> {
  e.preventDefault();
  const form = e.target as HTMLFormElement | null;
  const input = form?.querySelector<HTMLInputElement>("input");
  const btn = e.submitter || form?.querySelector<HTMLButtonElement>("button");
  if (!input || !btn) return;
  if (await answerApproval(btn, id, true, input.value)) input.value = "";
}
