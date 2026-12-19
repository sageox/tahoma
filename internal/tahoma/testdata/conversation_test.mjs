// Tests for web/src/dashboard/conversation.tsx (compiled into internal/tahoma/web/assets/):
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
import { readFileSync, readdirSync } from "node:fs";

const indexHTML = readFileSync(new URL("../web/index.html", import.meta.url), "utf8");
const entryMatch = indexHTML.match(/<script\s+type="module"[^>]*\ssrc="(\/assets\/dashboard[^"]+\.js)"/);
assert.ok(entryMatch, "web/index.html has no dashboard module script");
const { askCalls, pairAsks, listPage, inspectSkill, relatedSkills, skillChange, skillDraft, takeSkillProposal } = await import(new URL("../web" + entryMatch[1], import.meta.url).href);
const assets = new URL("../web/assets/", import.meta.url);
const chunk = readdirSync(assets).find(file => /^conversation-.+\.js$/.test(file));
assert.ok(chunk, "no compiled conversation page");
const { renderTurn } = await import(new URL(chunk, assets));

test("dashboard pages keep skill versions together and clamp after a removal", () => {
  const skills = Array.from({ length: 21 }, (_, i) => [`skill-${i} v2`, `skill-${i} v1`]);
  const pages = [1, 2, 3].map(i => listPage(skills, i));
  assert.deepEqual(pages.map(p => p.rows.length), [10, 10, 1]);
  assert.deepEqual(pages.flatMap(p => p.rows), skills);
  assert.deepEqual(listPage(skills.slice(0, 20), 3), { index: 2, total: 2, rows: skills.slice(10, 20) });
  assert.deepEqual(listPage([], 2), { index: 1, total: 1, rows: [] });

  const coworkers = Array.from({ length: 22 }, (_, i) => `coworker-${i}`);
  assert.deepEqual(listPage(coworkers, 1, 12), { index: 1, total: 2, rows: coworkers.slice(0, 12) });
  assert.deepEqual(listPage(coworkers, 2, 12), { index: 2, total: 2, rows: coworkers.slice(12, 22) });
  assert.deepEqual(listPage(coworkers.slice(0, 12), 2, 12), { index: 1, total: 1, rows: coworkers.slice(0, 12) });
  assert.deepEqual(listPage(coworkers, 0, 12), { index: 1, total: 2, rows: coworkers.slice(0, 12) });
});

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

// The Go test job has the compiled dashboard and Node, without node_modules
// or a browser. Inspect the elements returned by the actual turn renderer,
// including the exact HTML passed to the browser by the markdown helpers.
function elements(node) {
  if (Array.isArray(node)) return node.flatMap(elements);
  if (!node?.props) return [];
  return [node, ...elements(node.props.children)];
}

function renderConversation({ run, events = [], handoffs = [] }) {
  const turn = {
    run: { ID: 7, Conversation: 1, Coworker: "finch", Revision: 1, TriggerKind: "human", TriggerUser: "web:alice", Prompt: "check", Attempts: 1, ...run },
    events: events.map((x, i) => ({ RowID: i + 1, Run: run?.ID ?? 7, Attempt: 1, Seq: i + 1, Kind: x.kind, Data: JSON.stringify(x), At: 0 })),
  };
  return elements(renderTurn(turn, handoffs, { ID: 1, Coworker: "finch" }, false));
}

const markup = node => node.props.dangerouslySetInnerHTML?.__html || "";
const skillButtons = nodes => nodes.filter(n => n.type === "button" && n.props["data-skill-run"] != null);

test("Save as skill is offered only for a completed, unflagged final answer", () => {
  const run = { State: "succeeded", Result: "Summarize CI" };
  const events = [{ kind: "text", text: run.Result }];
  const buttons = skillButtons(renderConversation({ run, events }));
  assert.deepEqual(buttons.map(b => b.props["data-skill-run"]), [7]);
  for (const change of [
    { State: "running" }, { State: "failed" }, { Result: " " },
    { Flagged: "credential" }, { Quiet: true, Result: "NO_REPLY" },
  ]) {
    assert.equal(skillButtons(renderConversation({ run: { ...run, ...change }, events })).length, 0);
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

test("skill names use top-level YAML fields without trailing comments", () => {
  for (const name of ["ci-check", "'ci-check'", '"ci-check"']) {
    const text = `---\nname: ${name} # shared\ndescription: "Check #1" # required\nmetadata:\n  name: nested\n---\nCheck CI.\n`;
    assert.deepEqual(skillDraft(text), { name: "ci-check", text, update: null });
  }
  assert.equal(skillDraft("---\nmetadata:\n  name: nested\ndescription: Test\n---\nSteps"), undefined);
  assert.equal(skillDraft("---\nname: # comment\ndescription: Test\n---\nSteps"), undefined);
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

test("Review in Config stages the requested version once and respects local skills", t => {
  globalThis.history = { state: { skill: { name: "triage", version: 1 } }, replaceState(value) { this.state = value; } };
  t.after(() => { delete globalThis.history; });
  const saved = { triage: 2, reports: 3 };
  const { name, version } = takeSkillProposal();
  assert.deepEqual(skillChange(saved, {}, name, version), { skill_versions: { triage: 1, reports: 3 } });
  assert.deepEqual(saved, { triage: 2, reports: 3 });
  assert.equal(takeSkillProposal(), undefined); // reload without saving
  assert.match(skillChange({}, { "skills/triage/SKILL.md": "local" }, name, version), /Remove local skills/);
});

const hrefs = html => [...html.matchAll(/href="([^"]*)"/g)].map(m => m[1]);

test("failed run errors and error events render as escaped plain text with no links", () => {
  const nodes = renderConversation({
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
  const html = nodes.map(markup).join("");
  assert.ok(!nodes.some(n => ["a", "script", "img", "strong", "em", "code"].includes(n.type)));
  assert.deepEqual(hrefs(html), []);
  assert.equal((html.match(/<a\b/gi) || []).length, 0);
  assert.ok(!/<(script|img|strong|em|code)\b/i.test(html), html);
  assert.ok(nodes.some(n => n.props.className === "who" && n.props.children === "error"));
  assert.ok(html.includes('<div class="md-plain">stderr tail: `code` [click](https://evil.example) https://evil.example &lt;img src=x onerror=alert(1)&gt;</div>'));
  assert.ok(nodes.some(n => n.props.className === "who" && n.props.children === "failed"));
  assert.ok(html.includes('<div class="md-plain">harness exited with code 1: **bold**\n[click](https://evil.example) https://evil.example &lt;script&gt;alert(1)&lt;/script&gt;</div>'));
});

test("an error event with an explicit link links only that URL while ignoring markdown", () => {
  const link = "https://tahoma.example/sign-in";
  const nodes = renderConversation({
    run: { State: "failed", Error: "stopped: [click](https://evil.example) https://evil.example" },
    events: [{
      kind: "error",
      text: `Sign in at ${link}; ignore **bold** [click](https://evil.example) and https://evil.example <script>alert(1)</script>`,
      link,
    }],
  });
  const html = nodes.map(markup).join("");
  assert.ok(!nodes.some(n => ["a", "script", "img", "strong", "em", "code"].includes(n.type)));
  assert.deepEqual(hrefs(html), [link]);
  assert.equal((html.match(/<a\b/gi) || []).length, 1);
  assert.ok(!/<(script|strong)\b/i.test(html), html);
  assert.ok(nodes.some(n => n.props.className === "who" && n.props.children === "error"));
  assert.ok(html.includes(`<div class="md-plain">Sign in at <a href="${link}" target="_blank" rel="noopener noreferrer">${link}</a>; ignore **bold** [click](https://evil.example) and https://evil.example &lt;script&gt;alert(1)&lt;/script&gt;</div>`));
});

test("duplicate tool_results for the same tool_id leave the ask call as a plain tool call and render the handoff separately", () => {
  const handoff = { ID: 1, Kind: "asked", Run: 7, ReturnRun: 0, AskedRun: 12, Coworker: "wren", Conversation: 2, Title: "from finch: check?", State: "returned", At: 0 };
  const call = { kind: "tool_call", tool: "mcp__tahoma__ask_coworker", tool_id: "t1", input: '{"name":"wren","question":"check?"}' };
  const textEvent = { kind: "text", text: "Done." };

  const order = nodes => nodes.filter(n => n.props.className === "handoff" || markup(n).includes("Done."))
    .map(n => n.props.href || "Done.");
  const single = renderConversation({
    run: { State: "succeeded" },
    events: [call, { kind: "tool_result", tool_id: "t1", text: said("Wren", 12) }, textEvent],
    handoffs: [handoff],
  });
  assert.ok(!single.some(n => n.type === "details"), "single tool_result should pair in place without a tool step");
  assert.deepEqual(order(single), ["/conv/2", "Done."], "paired handoff should render in place before text");

  const duplicate = renderConversation({
    run: { State: "succeeded" },
    events: [
      call,
      { kind: "tool_result", tool_id: "t1", is_error: true, text: "refused" },
      { kind: "tool_result", tool_id: "t1", text: said("Wren", 12) },
      textEvent,
    ],
    handoffs: [handoff],
  });
  assert.ok(duplicate.some(n => n.type === "details" && n.props.className === "tool q ok"),
    "duplicate tool_results should keep the call as a plain tool step");
  assert.ok(duplicate.some(n => n.props.className === "name" && n.props.children === "ask_coworker"));
  assert.deepEqual(order(duplicate), ["Done.", "/conv/2"], "unpaired handoff should render separately after turn events");
});

test("skill links only accept public GitHub and skills.sh URLs", async t => {
  const fetch = t.mock.method(globalThis, "fetch", () => { throw Error("unexpected network"); });
  for (const link of [
    "npx skills add owner/repo", "https://github.com@evil.test/o/r", "http://github.com/o/r",
    "https://github.com/o/r/tree/main/../secret", "https://skills.sh/o/r/s?q=token",
    "https://github.com/o/r/tree/main/%2e%2e", "https://skills.sh/o/r/s/run",
  ]) await assert.rejects(inspectSkill(link, new AbortController().signal), /Paste|Use/);
  assert.equal(fetch.mock.callCount(), 0);
});

test("imports resolve once and load only the selected folder from immutable blobs", async t => {
  const commit = "a".repeat(40);
  const tree = "b".repeat(40);
  const text = "---\nname: check-pr # team skill\ndescription: Check status\n---\nReport failures.\n";
  const file = { type: "blob", mode: "100644", sha: "c".repeat(40), size: text.length,
    path: "skills/check-pr/SKILL.md", url: "https://evil.test" };
  const routes = [];
  const signal = new AbortController().signal;
  const entries = [file, { ...file, path: "other/SKILL.md" }];
  const data = { tree: entries };
  t.mock.method(globalThis, "fetch", async (url, options) => {
    assert.equal(options.credentials, "omit");
    assert.equal(options.redirect, "error");
    assert.equal(options.referrerPolicy, "no-referrer");
    assert.equal(options.signal, signal);
    assert.ok(url.startsWith("https://api.github.com/repos/org/skills/"));
    const route = url.slice("https://api.github.com/repos/org/skills/".length);
    routes.push(route);
    if (route === "git/matching-refs/heads/stable") return Response.json([{ ref: "refs/heads/stable" }]);
    if (route === "git/matching-refs/heads/feature") {
      return Response.json([{ ref: "refs/heads/feature/rev" }, { ref: "refs/heads/feature/review" }]);
    }
    if (["commits/HEAD", "commits/stable", "commits/feature%2Freview", "commits/" + commit].includes(route)) {
      return Response.json({ sha: commit, commit: { tree: { sha: tree } } });
    }
    if (route === "git/trees/" + tree + "?recursive=1") return Response.json(data);
    assert.equal(route, "git/blobs/" + file.sha);
    assert.equal(options.headers.Accept, "application/vnd.github.raw+json");
    return new Response(text);
  });
  const result = await inspectSkill("https://skills.sh/org/skills/check-pr", signal);
  assert.deepEqual(result.paths, ["skills/check-pr"]);
  await assert.rejects(result.load("other"), /Choose/);
  const imported = await result.load(result.paths[0]);
  assert.equal(imported.name, "check-pr");
  assert.deepEqual(imported.source, { Repo: "org/skills", Path: "skills/check-pr", Ref: "HEAD", Commit: commit });
  assert.deepEqual([...imported.files], [["SKILL.md", text]]);
  assert.deepEqual(routes, ["commits/HEAD", "git/trees/" + tree + "?recursive=1", "git/blobs/" + file.sha]);
  await assert.rejects(inspectSkill(imported.source, signal), /Already/);
  assert.equal(routes.length, 4);
  const next = await inspectSkill({ ...imported.source, Commit: "d".repeat(40) }, signal);
  assert.deepEqual(next.paths, ["skills/check-pr"]);
  const mismatch = await inspectSkill("https://skills.sh/org/skills/different-name", signal);
  assert.equal(mismatch.unmatched, true);
  assert.deepEqual(mismatch.paths, ["skills/check-pr", "other"]);
  const repo = "https://github.com/org/skills";
  assert.deepEqual((await inspectSkill(repo, signal)).paths, ["skills/check-pr", "other"]);
  assert.deepEqual((await inspectSkill(repo + "/tree/stable/other", signal)).paths, ["other"]);
  for (const link of ["/tree/feature/review/skills/check-pr", "/blob/feature/review/skills/check-pr/SKILL.md"]) {
    const found = await inspectSkill(repo + link, signal);
    assert.deepEqual(found.paths, ["skills/check-pr"]);
    const { source } = await found.load(found.paths[0]);
    assert.deepEqual(source, { ...imported.source, Ref: "feature/review" });
    await assert.rejects(inspectSkill(source, signal), /Already/);
    assert.equal(routes.at(-1), "commits/feature%2Freview");
  }
  assert.deepEqual((await inspectSkill(repo + "/blob/" + commit + "/skills/check-pr/SKILL.md", signal)).paths, ["skills/check-pr"]);
  for (const unsafe of [{ mode: "120000" }, { path: "other/../x" }, { type: "commit" }, { size: 2 ** 21 }, { sha: "../x" }]) {
    entries.push({ ...file, path: "other/x", ...unsafe });
    const found = await inspectSkill(repo, signal);
    await assert.rejects(found.load("other"), /regular files|at most/);
    assert.ok(routes.at(-1).startsWith("git/trees/"));
    entries.pop();
  }
  data.truncated = true;
  await assert.rejects(inspectSkill(repo, signal), /incomplete/);
});
