// Tests for web/src/dashboard/conversation.ts (compiled into internal/tahoma/web/assets/):
// pairing ask_coworker calls with handoffs (askCalls, pairAsks) and rendering failed-run
// errors and error events as plain text. TestConversationPagePairsAsks (handoffs_test.go)
// runs this file with `node --test`; run it alone with
//
//   node --test internal/tahoma/testdata/conversation_test.mjs
//
// The compiled dashboard ESM bundle exports askCalls, pairAsks, and conversation without
// triggering DOM side effects when loaded in Node.
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

const indexHTML = readFileSync(new URL("../web/index.html", import.meta.url), "utf8");
const entryMatch = indexHTML.match(/<script\s+type="module"[^>]*\ssrc="(\/assets\/dashboard[^"]+\.js)"/);
assert.ok(entryMatch, "web/index.html has no dashboard module script");
const { askCalls, pairAsks, conversation, relatedSkills, skillDraft, skillPicker } = await import(new URL("../web" + entryMatch[1], import.meta.url).href);
// pair is pairAsks with each call's handoff by its coworker: {call id: coworker}.
const pair = (calls, asks) => Object.fromEntries([...pairAsks(calls, asks)].map(([id, h]) => [id, h.Coworker]));
const said = (who, run) => `Asked ${who} (run ${run}). End your turn now; their answer will arrive as a new message.`;

test("asks made together pair by the run each result names, whichever reached the database first", () => {
  // Robin's delegation was inserted first, though the call to Wren comes first in the turn.
  const asks = [{ ID: 1, Coworker: "robin", AskedRun: 11 }, { ID: 2, Coworker: "wren", AskedRun: 12 }];
  const calls = [{ id: "a", text: said("Wren", 12) }, { id: "b", text: said("Robin", 11) }];
  assert.deepEqual(pair(calls, asks), { a: "wren", b: "robin" });
});

test("two asks of one coworker in a turn keep their own handoffs", () => {
  const asks = [{ ID: 1, Coworker: "wren", AskedRun: 11 }, { ID: 2, Coworker: "wren", AskedRun: 12 }];
  const got = pairAsks([{ id: "a", text: said("Wren", 12) }, { id: "b", text: said("Wren", 11) }], asks);
  assert.equal(got.get("a").ID, 2);
  assert.equal(got.get("b").ID, 1);
});

test("one call whose result names no run pairs with the one handoff left", () => {
  const asks = [{ ID: 1, Coworker: "robin", AskedRun: 11 }, { ID: 2, Coworker: "wren", AskedRun: 0 }];
  assert.deepEqual(pair([{ id: "a", text: "Asked Wren." }, { id: "b", text: said("Robin", 11) }], asks), { a: "wren", b: "robin" });
});

test("calls that can't be told apart pair with nothing", () => {
  const asks = [{ ID: 1, Coworker: "robin", AskedRun: 0 }, { ID: 2, Coworker: "wren", AskedRun: 0 }];
  assert.deepEqual(pair([{ id: "a", text: "" }, { id: "b" }], asks), {});
});

test("a call for a handoff the page doesn't have pairs with nothing", () => {
  assert.deepEqual(pair([{ id: "a", text: said("Wren", 12) }], []), {});
  assert.deepEqual(pair([{ id: "a", text: said("Wren", 12) }, { id: "b", text: said("Robin", 11) }], [{ ID: 1, Coworker: "robin", AskedRun: 11 }]), { b: "robin" });
});

test("a call that names one run doesn't pair with the one handoff left when that has another", () => {
  // Wren's handoff is gone (its coworker was deleted) and Robin's call isn't among these.
  assert.deepEqual(pair([{ id: "a", text: said("Wren", 12) }], [{ ID: 1, Coworker: "robin", AskedRun: 11 }]), {});
  // A handoff whose first turn is gone has no run to disagree with.
  assert.deepEqual(pair([{ id: "a", text: said("Wren", 12) }], [{ ID: 1, Coworker: "wren", AskedRun: 0 }]), { a: "wren" });
});

test("a call is taken by its event, and not when it shares a tool id with another call", () => {
  const ask = (row, id) => ({ row, x: { kind: "tool_call", tool: "mcp__tahoma__ask_coworker", tool_id: id, input: "{}" } });
  const bash = (row, id) => ({ row, x: { kind: "tool_call", tool: "Bash", tool_id: id, input: "{}" } });
  const results = { t1: { text: "ok" }, t2: { text: said("Wren", 12) }, t3: { text: "no coworker", is_error: true } };
  const taken = tcs => JSON.parse(JSON.stringify(askCalls(tcs, results)));
  // The ask that went through, by its event's RowID; a refused one and one still being made are left.
  assert.deepEqual(taken([bash(7, "t1"), ask(8, "t2"), ask(9, "t3"), ask(10, "t4")]), [{ id: 8, text: said("Wren", 12) }]);
  // An ask that uses an earlier call's id takes neither that call's place nor a row.
  assert.deepEqual(taken([bash(7, "t2"), ask(8, "t2")]), []);
  assert.deepEqual(taken([ask(7, "t2"), ask(8, "t2")]), []);
});

test("a call whose tool id received more than one result is excluded when resultCounts is given", () => {
  const ask = (row, id) => ({ row, x: { kind: "tool_call", tool: "mcp__tahoma__ask_coworker", tool_id: id, input: "{}" } });
  const results = { t1: { text: said("Wren", 12) }, t2: { text: said("Robin", 11) } };
  const taken = (tcs, counts) => JSON.parse(JSON.stringify(askCalls(tcs, results, counts)));
  assert.deepEqual(taken([ask(7, "t1"), ask(8, "t2")], { t1: 1, t2: 2 }), [{ id: 7, text: said("Wren", 12) }]);
  assert.deepEqual(taken([ask(7, "t1")], { t1: 2 }), []);
});

// renderConversation runs conversation() against a minimal mock page and returns the
// rendered timeline HTML (#tl).
async function renderConversation({ run, events = [], handoffs = [] }) {
  const elem = () => ({
    innerHTML: "", hidden: false, checked: false, value: "", disabled: false,
    replaceChildren() {}, addEventListener() {},
  });
  const els = {
    "#main": elem(), "#tl": elem(), "#earlier": elem(), "#rawt": elem(),
    "#scard": elem(), "#cback": elem(), "#reply": elem(), "#send": elem(),
  };
  const payload = {
    conversation: { ID: 1, Coworker: "finch", Title: "Check logs", Harness: "acp", Channel: "", SessionID: "" },
    runs: [{ ID: 7, Conversation: 1, Coworker: "finch", Revision: 1, TriggerKind: "human", TriggerUser: "web:alice", Prompt: "check", Attempts: 1, ...run }],
    events: events.map((x, i) => ({ RowID: i + 1, Run: run?.ID ?? 7, Attempt: 1, Seq: i + 1, Kind: x.kind, Data: JSON.stringify(x), At: 0 })),
    handoffs, next: "", after: events.length, names: {},
  };
  const mocks = {
    innerHeight: 800,
    scrollY: 0,
    scrollTo() {},
    scrollBy() {},
    setInterval: () => 0,
    setTimeout: () => 0,
    addEventListener() {},
    fetch: async () => ({ ok: true, status: 200, text: async () => JSON.stringify(payload) }),
    document: { hidden: true, body: { scrollHeight: 0 }, querySelector: s => els[s] || null, querySelectorAll: () => [] },
  };
  const saved = new Map();
  for (const [k, v] of Object.entries(mocks)) {
    saved.set(k, Object.getOwnPropertyDescriptor(globalThis, k));
    Object.defineProperty(globalThis, k, { value: v, configurable: true, writable: true });
  }
  try {
    await conversation(1);
    return els["#tl"].innerHTML;
  } finally {
    for (const [k, desc] of saved) {
      if (desc) Object.defineProperty(globalThis, k, desc);
      else delete globalThis[k];
    }
  }
}

test("Save as skill is offered only for a completed, unflagged final answer", async () => {
  const run = { State: "succeeded", Result: "Summarize CI" };
  const events = [{ kind: "text", text: run.Result }];
  const html = await renderConversation({ run, events });
  assert.equal((html.match(/data-skill-run="7"/g) || []).length, 1);
  for (const change of [
    { State: "running" }, { State: "failed" }, { Result: " " },
    { Flagged: "credential" }, { Quiet: true, Result: "NO_REPLY" },
  ]) {
    assert.doesNotMatch(await renderConversation({ run: { ...run, ...change }, events }), /data-skill-run/);
  }
});

test("skill drafts preserve nested code and require a complete file before review", () => {
  const chat = { Coworker: "finch", Kind: "web", Title: "Draft a skill" };
  const file = "---\nname: ci-check\ndescription: Report failed checks.\n---\n\n```sh\ncheck\n```\n";
  const fenced = "````markdown\n" + file + "````";
  for (const answer of [file, fenced, fenced.replaceAll("\n", "\r\n")]) {
    assert.deepEqual(skillDraft(answer, chat), { name: "ci-check", text: file, update: null });
  }
  for (const answer of ["CI passed", "Here is an example:\n" + fenced, fenced + "\n" + fenced,
    "---\nname: ci-check\n---\nSteps", "---\nname: ci-check\ndescription: Report checks.\n---"]) {
    assert.equal(skillDraft(answer, chat), undefined);
  }
});

test("only the root dashboard chat's original version can identify a proposed update", () => {
  const file = "---\nname: ci-check\ndescription: Report failures.\n---\n\nCheck CI.";
  const chat = { Coworker: "tahoma", Kind: "web", Title: "ci-check v2 · Draft a skill update." };
  const answer = file + "\nci-check v9 · Draft a skill update.";
  assert.deepEqual(skillDraft(answer, chat).update, { name: "ci-check", version: 2 });
  for (const change of [{ Coworker: "finch" }, { Kind: "ask" }, { Kind: "slack" }, { Title: "Draft a new shared skill." }]) {
    assert.equal(skillDraft(answer, { ...chat, ...change }).update, null);
  }
});

test("a new skill brief suggests up to three current versions using distinct words", () => {
  const checks = { Name: "pr-ci", Description: "Summarize checks for open pull requests", Connections: ["github-ci"] };
  const reports = ["monthly", "weekly", "daily"].map(Name =>
    ({ Name, Description: "List open pull requests in the team report", Connections: [] }));
  const catalog = new Map(reports.map(v => [v.Name, [v]]));
  catalog.set(checks.Name, [checks, { ...checks, Description: "Release notes" }]);
  assert.deepEqual(relatedSkills("CI for open pull requests", catalog), [checks, ...reports.slice(0, 2)]);
  assert.deepEqual(relatedSkills("GitHub", catalog), [checks]);
  assert.deepEqual(relatedSkills("release notes", catalog), []);
  assert.deepEqual(relatedSkills("in the report report", catalog), []);
  assert.deepEqual(relatedSkills("", catalog), []);
});

test("Review in Config stages the requested version once and respects local skills", async t => {
  const versions = [2, 1].map(Version => ({ Name: "triage", Version, Description: "Triage issues", Connections: [] }));
  const requests = [];
  t.mock.method(globalThis, "fetch", async (url, init) => {
    requests.push([url, init.method ?? "GET"]);
    return Response.json(versions);
  });
  t.mock.method(globalThis, "setTimeout", () => 0); // toast dismissal
  const element = () => ({
    isConnected: true, value: "", querySelector: element, append() {}, replaceChildren() {}, scrollIntoView() {},
  });
  globalThis.document = { querySelector: element, createElement: element };
  globalThis.history = { replaceState(value) { this.state = value; } };
  t.after(() => { delete globalThis.document; delete globalThis.history; });

  const proposal = { skill: { name: "triage", version: 1 } };
  const saved = { sandbox: "docker", skill_versions: { triage: 2 } };
  const sync = t.mock.fn();
  async function open(files = {}) {
    const draft = structuredClone(saved);
    skillPicker(() => draft, () => files, sync);
    await new Promise(resolve => setImmediate(resolve)); // allow the catalog read to finish
    return draft;
  }

  history.state = proposal;
  assert.deepEqual((await open()).skill_versions, { triage: 1 });
  assert.equal(history.state, null);
  assert.deepEqual(await open(), saved); // reload without saving
  history.state = proposal;
  delete saved.skill_versions;
  assert.deepEqual(await open({ "skills/triage/SKILL.md": "local" }), saved);
  assert.equal(sync.mock.callCount(), 1);
  assert.deepEqual(requests, Array(3).fill(["/api/skills", "GET"]));
});

const hrefs = html => [...html.matchAll(/href="([^"]*)"/g)].map(m => m[1]);

test("failed run errors and error events render as escaped plain text with no links", async () => {
  const html = await renderConversation({
    run: {
      State: "failed",
      Error: "harness exited with code 1: **bold**\n[click](https://evil.example) https://evil.example <script>alert(1)</script>",
    },
    events: [{
      kind: "error",
      text: "stderr tail: `code` [click](https://evil.example) https://evil.example <img src=x onerror=alert(1)>",
    }, {
      kind: "error",
      text: "bad link: javascript:alert(1)",
      link: "javascript:alert(1)",
    }],
  });
  assert.deepEqual(hrefs(html), []);
  assert.equal((html.match(/<a\b/gi) || []).length, 0);
  assert.ok(!/<(script|img|strong|em|code)\b/i.test(html), html);
  assert.ok(html.includes('<div class="who">error</div><div class="md-plain">stderr tail: `code` [click](https://evil.example) https://evil.example &lt;img src=x onerror=alert(1)&gt;</div>'));
  assert.ok(html.includes('<div class="who">failed</div><div class="md-plain">harness exited with code 1: **bold**\n[click](https://evil.example) https://evil.example &lt;script&gt;alert(1)&lt;/script&gt;</div>'));
});

test("an error event with an explicit link links only that URL while ignoring markdown", async () => {
  const link = "https://tahoma.example/sign-in";
  const html = await renderConversation({
    run: { State: "failed", Error: "stopped: [click](https://evil.example) https://evil.example" },
    events: [{
      kind: "error",
      text: `Sign in at ${link}; ignore **bold** [click](https://evil.example) and https://evil.example <script>alert(1)</script>`,
      link,
    }],
  });
  assert.deepEqual(hrefs(html), [link]);
  assert.equal((html.match(/<a\b/gi) || []).length, 1);
  assert.ok(!/<(script|strong)\b/i.test(html), html);
  assert.ok(html.includes(`<div class="who">error</div><div class="md-plain">Sign in at <a href="${link}" target="_blank" rel="noopener noreferrer">${link}</a>; ignore **bold** [click](https://evil.example) and https://evil.example &lt;script&gt;alert(1)&lt;/script&gt;</div>`));
});

test("duplicate tool_results for the same tool_id leave the ask call as a plain tool call and render the handoff separately", async () => {
  const handoff = { ID: 1, Kind: "asked", Run: 7, ReturnRun: 0, AskedRun: 12, Coworker: "wren", Conversation: 2, Title: "from finch: check?", State: "returned", At: 0 };
  const call = { kind: "tool_call", tool: "mcp__tahoma__ask_coworker", tool_id: "t1", input: '{"name":"wren","question":"check?"}' };
  const textEvent = { kind: "text", text: "Done." };

  const singleHTML = await renderConversation({
    run: { State: "succeeded" },
    events: [call, { kind: "tool_result", tool_id: "t1", text: said("Wren", 12) }, textEvent],
    handoffs: [handoff],
  });
  assert.ok(!singleHTML.includes('<details class="tool'), "single tool_result should pair in place without a tool step");
  assert.equal((singleHTML.match(/class="handoff"/g) || []).length, 1);
  assert.ok(singleHTML.indexOf('href="/conv/2"') < singleHTML.indexOf("Done."), "paired handoff should render in place before text");

  const dupHTML = await renderConversation({
    run: { State: "succeeded" },
    events: [
      call,
      { kind: "tool_result", tool_id: "t1", is_error: true, text: "refused" },
      { kind: "tool_result", tool_id: "t1", text: said("Wren", 12) },
      textEvent,
    ],
    handoffs: [handoff],
  });
  assert.ok(dupHTML.includes('<details class="tool q ok"'), "duplicate tool_results should keep the call as a plain tool step");
  assert.ok(dupHTML.includes('<span class="name">ask_coworker</span>'));
  assert.equal((dupHTML.match(/class="handoff"/g) || []).length, 1);
  assert.ok(dupHTML.indexOf("Done.") < dupHTML.indexOf('href="/conv/2"'), "unpaired handoff should render separately after turn events");
});
