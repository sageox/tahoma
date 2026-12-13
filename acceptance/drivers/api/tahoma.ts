import type { JsonObject, RestCallAction, VerbContext } from '@sageox/attest';

// tahoma's own API, called as the persona through their own origin (the rest-api target named
// after them), so every call is signed in as that person. Givens use it as a shortcut for what
// the dashboard would do; Thens use it to read what tahoma saved.

interface Group {
  ID: number;
  Name: string;
}
interface Coworker {
  ID: string;
  Group: number;
}
interface Overview {
  groups: Group[];
  coworkers: Coworker[];
}

function call(persona: string, method: string, path: string, body: JsonObject | null = null): RestCallAction {
  return {
    executor: 'rest-api',
    kind: 'call',
    payload: {
      target: persona,
      method,
      path,
      headers: {},
      query: {},
      bodyKind: body === null ? 'none' : 'json',
      body,
      timeoutMs: null,
      followRedirects: false,
      expectRedirects: null,
    },
  };
}

function record(value: unknown): Record<string, unknown> {
  return value !== null && typeof value === 'object' && !Array.isArray(value) ? (value as Record<string, unknown>) : {};
}

function rows(value: unknown): Record<string, unknown>[] {
  const list = record(value).rows;
  return Array.isArray(list) ? list.map(record) : [];
}

/** "Finch" -> "finch": the SUT creates each coworker under its lowercase name. */
function coworkerId(name: string): string {
  const id = name.trim().toLowerCase();
  if (!/^[a-z][a-z0-9-]*$/.test(id)) throw new Error(`"${name}" is not a coworker name this suite knows`);
  return id;
}

/** "Finch and Wren" -> ["finch", "wren"]. */
function coworkerIds(names: string): string[] {
  return names.split(/,|\band\b/).map((name) => name.trim()).filter(Boolean).map(coworkerId);
}

/** A step names no group as the words "no group"; a group's own name comes quoted. */
function isNoGroup(group: string): boolean {
  return group.trim().toLowerCase() === 'no group';
}

/** Throws on anything but 200: a shortcut that silently failed would make the scenario lie. */
async function ok(ctx: VerbContext, action: RestCallAction): Promise<unknown> {
  const answer = await ctx.dispatch(action);
  if (answer.status !== 'completed' || answer.raw.status !== 200) {
    throw new Error(`${action.payload.method} ${action.payload.path} answered ${answer.raw.status}: ${answer.raw.body.slice(0, 200)}`);
  }
  return answer.raw.json;
}

async function overview(ctx: VerbContext, persona: string): Promise<Overview> {
  const json = record(await ok(ctx, call(persona, 'GET', '/api/overview')));
  return {
    groups: Array.isArray(json.groups) ? (json.groups as Group[]) : [],
    coworkers: Array.isArray(json.coworkers) ? (json.coworkers as Coworker[]) : [],
  };
}

async function groupId(ctx: VerbContext, persona: string, name: string): Promise<number> {
  const existing = (await overview(ctx, persona)).groups.find((g) => g.Name === name);
  if (existing) return existing.ID;
  const created = record(await ok(ctx, call(persona, 'POST', '/api/groups', { Name: name })));
  if (typeof created.ID !== 'number') throw new Error(`creating the group "${name}" returned no ID`);
  return created.ID;
}

async function move(ctx: VerbContext, persona: string, coworkers: string, group: number): Promise<void> {
  const now = await overview(ctx, persona);
  for (const id of coworkerIds(coworkers)) {
    if (now.coworkers.find((c) => c.ID === id)?.Group === group) continue;
    await ok(ctx, call(persona, 'POST', `/api/coworkers/${encodeURIComponent(id)}/group`, { Group: group }));
  }
}

const sleep = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms));

export const verbs = {
  async createGroups(ctx: VerbContext, body: { persona: string; names: string[] }) {
    for (const name of body.names) await groupId(ctx, body.persona, name);
    const names = (await overview(ctx, body.persona)).groups.map((g) => g.Name);
    return { exist: body.names.every((name) => names.includes(name)), groups: names };
  },

  async deleteAllGroups(ctx: VerbContext, body: { persona: string }) {
    for (const g of (await overview(ctx, body.persona)).groups) {
      await ok(ctx, call(body.persona, 'POST', `/api/groups/${g.ID}/delete`, {}));
    }
    return { groups: (await overview(ctx, body.persona)).groups.length };
  },

  async putInGroup(ctx: VerbContext, body: { persona: string; coworkers: string; group: string }) {
    await move(ctx, body.persona, body.coworkers, await groupId(ctx, body.persona, body.group));
    return verbs.groupOf(ctx, body);
  },

  async takeOutOfGroups(ctx: VerbContext, body: { persona: string; coworkers: string }) {
    await move(ctx, body.persona, body.coworkers, 0);
    return verbs.groupOf(ctx, { ...body, group: 'no group' });
  },

  /** Whether tahoma has each coworker in `group` ("no group": in none), as `persona` reads it. */
  async groupOf(ctx: VerbContext, body: { persona: string; coworkers: string; group: string }) {
    const now = await overview(ctx, body.persona);
    const want = isNoGroup(body.group) ? 0 : now.groups.find((g) => g.Name === body.group)?.ID;
    const seen: Record<string, string> = {};
    for (const id of coworkerIds(body.coworkers)) {
      const c = now.coworkers.find((x) => x.ID === id);
      seen[id] = c === undefined ? 'missing' : c.Group === 0 ? 'no group' : (now.groups.find((g) => g.ID === c.Group)?.Name ?? `group ${c.Group}`);
    }
    const match = want !== undefined && coworkerIds(body.coworkers).every((id) => now.coworkers.find((c) => c.ID === id)?.Group === want);
    return { match, seen };
  },

  async groupNamesAre(ctx: VerbContext, body: { persona: string; names: string[] }) {
    const names = (await overview(ctx, body.persona)).groups.map((g) => g.Name);
    return { match: names.length === body.names.length && names.every((n, i) => n === body.names[i]), groups: names };
  },

  /**
   * Every coworker's config revision, by ID: a snapshot a later step compares against. Attest
   * exports only scalars, so the snapshot also comes as one JSON string.
   */
  async revisions(ctx: VerbContext, body: { persona: string }) {
    const out: Record<string, number> = {};
    for (const c of (await overview(ctx, body.persona)).coworkers) {
      const revision = record(record(await ok(ctx, call(body.persona, 'GET', `/api/coworkers/${encodeURIComponent(c.ID)}`))).coworker).Revision;
      if (typeof revision === 'number') out[c.ID] = revision;
    }
    return { revisions: out, snapshot: JSON.stringify(out) };
  },

  /** Each coworker's config is at the revision `before` (a revisions() snapshot) recorded, with no newer revision listed. */
  async revisionsUnchanged(ctx: VerbContext, body: { persona: string; coworkers: string; before: string }) {
    const seen: Record<string, { revision: unknown; newest: unknown; before: unknown }> = {};
    let unchanged = true;
    for (const id of coworkerIds(body.coworkers)) {
      const path = `/api/coworkers/${encodeURIComponent(id)}`;
      const revision = record(record(await ok(ctx, call(body.persona, 'GET', path))).coworker).Revision;
      const listed = await ok(ctx, call(body.persona, 'GET', `${path}/revisions`));
      const newest = (Array.isArray(listed) ? listed.map(record) : rows(listed))[0]?.N;
      const before = record(JSON.parse(body.before))[id];
      seen[id] = { revision, newest, before };
      unchanged &&= typeof before === 'number' && revision === before && newest === before;
    }
    return { unchanged, seen };
  },

  /** Sends each coworker a message from the dashboard's chat and waits for its turn to end. */
  async answer(ctx: VerbContext, body: { persona: string; coworkers: string }) {
    const outcomes: Record<string, string> = {};
    for (const id of coworkerIds(body.coworkers)) {
      const sent = record(await ok(ctx, call(body.persona, 'POST', '/api/chat', { coworker: id, text: 'Are you still there?' })));
      const run = sent.run;
      outcomes[id] = 'not sent';
      if (typeof run !== 'number') continue;
      // a script turn ends in about a second; 60 s covers a cold sandbox
      for (const deadline = Date.now() + 60_000; Date.now() < deadline; await sleep(250)) {
        const found = rows(await ok(ctx, call(body.persona, 'GET', `/api/runs?coworker=${encodeURIComponent(id)}`))).find((r) => r.ID === run);
        outcomes[id] = typeof found?.State === 'string' ? found.State : 'not listed';
        if (outcomes[id] === 'succeeded' || outcomes[id] === 'failed') break;
      }
    }
    return { answered: Object.values(outcomes).every((state) => state === 'succeeded'), outcomes };
  },

  async runningTurns(ctx: VerbContext, body: { persona: string; coworker: string }) {
    const id = coworkerId(body.coworker);
    const listed = rows(await ok(ctx, call(body.persona, 'GET', `/api/runs?state=running&coworker=${encodeURIComponent(id)}`)));
    return { running: listed.length };
  },

  /** Whether the coworker's newest audit row says `persona` (as tahoma knows them) did `action` (and optional `detail`), read as `readerPersona ?? persona`. */
  async newestAudit(
    ctx: VerbContext,
    body: { persona: string; readerPersona?: string; coworker: string; action: string; detail?: string },
  ) {
    const id = coworkerId(body.coworker);
    const email = record(record(await ok(ctx, call(body.persona, 'GET', '/api/overview'))).me).email;
    const newest = rows(await ok(ctx, call(body.readerPersona ?? body.persona, 'GET', `/api/audit?coworker=${encodeURIComponent(id)}`)))[0] ?? {};
    const wantActor = `web:${String(email)}`;
    return {
      match:
        newest.actor === wantActor &&
        newest.action === body.action &&
        (body.detail === undefined || newest.detail === body.detail),
      newest: { actor: String(newest.actor ?? ''), action: String(newest.action ?? ''), detail: String(newest.detail ?? '') },
    };
  },

  /** Waits for the coworker's human turn with `text` on `conversation` to succeed and returns its Slack thread. */
  async conversationAnswer(ctx: VerbContext, body: { persona: string; conversation: number | string; text: string }) {
    const convId = Number(body.conversation);
    let thread = '';
    let turnState = '';
    for (const deadline = Date.now() + 30_000; Date.now() < deadline; await sleep(250)) {
      const data = record(await ok(ctx, call(body.persona, 'GET', `/api/conversations/${convId}`)));
      const conv = record(data.conversation);
      thread = typeof conv.Thread === 'string' ? conv.Thread : '';
      const runList = Array.isArray(data.runs) ? data.runs.map(record) : [];
      const found = runList.find((r) => r.TriggerKind === 'human' && r.Prompt === body.text);
      turnState = typeof found?.State === 'string' ? found.State : '';
      if (turnState === 'succeeded' || turnState === 'failed') break;
    }
    return { answered: turnState === 'succeeded', turnState, thread };
  },

  /** Reads a coworker's config and revisions as `persona` sees them. */
  async coworkerConfig(
    ctx: VerbContext,
    body: {
      persona: string;
      coworker: string;
      revision: number | string;
      watch: string;
      channelId: string;
      call: string;
      note: string;
      autoNote: string;
    },
  ) {
    const id = coworkerId(body.coworker);
    const callVal = body.call.trim().toLowerCase();
    if (callVal !== 'enabled' && callVal !== 'disabled') throw new Error(`unexpected calling people state "${body.call}"`);
    const detail = record(await ok(ctx, call(body.persona, 'GET', `/api/coworkers/${encodeURIComponent(id)}?tab=config`)));
    const cw = record(detail.coworker);
    const cfg = record(detail.config);
    const revsRaw = await ok(ctx, call(body.persona, 'GET', `/api/coworkers/${encodeURIComponent(id)}/revisions`));
    const revRows = Array.isArray(revsRaw) ? revsRaw.map(record) : rows(revsRaw);
    const newestNote = typeof revRows[0]?.Note === 'string' ? revRows[0].Note : '';
    const watch = Array.isArray(cfg.watch) ? cfg.watch.map(String) : [];
    const wantWatch = body.watch === 'no channels' ? [] : [body.channelId];
    const wantNote = body.note === 'the auto note' ? body.autoNote : body.note;
    return {
      matches:
        cw.Revision === Number(body.revision) &&
        watch.length === wantWatch.length &&
        wantWatch.every((ch) => watch.includes(ch)) &&
        (cfg.call_people === true) === (callVal === 'enabled') &&
        newestNote === wantNote,
      revision: cw.Revision ?? null,
      watch,
      callPeople: cfg.call_people === true,
      newestNote,
    };
  },

  /** Checks whether `coworker` exists in `persona`'s overview, and optionally matches imported config fields. */
  async coworkerState(
    ctx: VerbContext,
    body: { persona: string; coworker: string; instructionsFor?: string; image?: string; args?: string[]; setup?: string },
  ) {
    const id = coworkerId(body.coworker);
    const now = await overview(ctx, body.persona);
    if (!now.coworkers.some((c) => c.ID === id)) return { exists: false, matchesConfig: false };
    if (body.instructionsFor === undefined && body.image === undefined && body.args === undefined && body.setup === undefined) {
      return { exists: true, matchesConfig: true };
    }
    const detail = record(await ok(ctx, call(body.persona, 'GET', `/api/coworkers/${encodeURIComponent(id)}?tab=config`)));
    const cfg = record(detail.config);
    const files = record(cfg.files);
    const args = Array.isArray(cfg.args) ? cfg.args.map(String) : [];
    const matchesConfig =
      (body.instructionsFor === undefined || cfg.instructions === `${body.instructionsFor} instructions`) &&
      (body.image === undefined || cfg.image === body.image) &&
      (body.args === undefined || (args.length === body.args.length && body.args.every((a, i) => args[i] === a))) &&
      (body.setup === undefined || files['setup.sh'] === body.setup);
    return { exists: true, matchesConfig };
  },

  /** Reads total unreviewed flagged turns from overview and flagged runs listing as `persona`. */
  async flaggedCounts(ctx: VerbContext, body: { persona: string; coworker: string; expectCount: number | string }) {
    const id = coworkerId(body.coworker);
    const ov = record(await ok(ctx, call(body.persona, 'GET', '/api/overview')));
    const totals = record(ov.totals);
    const cws = Array.isArray(ov.coworkers) ? ov.coworkers.map(record) : [];
    const cw = cws.find((c) => c.ID === id);
    const unreviewed = rows(await ok(ctx, call(body.persona, 'GET', '/api/runs?state=flagged'))).filter((r) => !r.FlagReviewedAt);
    const totalFlagged = typeof totals.flagged === 'number' ? totals.flagged : 0;
    const coworkerFlagged = typeof cw?.Flagged === 'number' ? cw.Flagged : 0;
    const want = Number(body.expectCount);
    return {
      totalFlagged,
      coworkerFlagged,
      unreviewedRows: unreviewed.length,
      matches: totalFlagged === want && coworkerFlagged === want && unreviewed.length === want,
    };
  },

  /** Reads a specific flagged turn's review status and hit count as `persona`. */
  async flaggedTurnState(ctx: VerbContext, body: { persona: string; run: number | string; expectHits: number | string }) {
    const runId = Number(body.run);
    const found = rows(await ok(ctx, call(body.persona, 'GET', '/api/runs?state=flagged'))).find((r) => r.ID === runId);
    const flagHits = typeof found?.FlagHits === 'number' ? found.FlagHits : 0;
    return {
      found: found !== undefined,
      reviewed: Boolean(found?.FlagReviewedAt),
      flagHits,
      hitsMatch: flagHits === Number(body.expectHits),
    };
  },

  /** Reads a conversation's check-back presence and a turn's state as `persona`. */
  async conversationTurnAndCheckBack(ctx: VerbContext, body: { persona: string; conversation: number | string; run: number | string }) {
    const convId = Number(body.conversation);
    const runId = Number(body.run);
    const data = record(await ok(ctx, call(body.persona, 'GET', `/api/conversations/${convId}`)));
    const runList = Array.isArray(data.runs) ? data.runs.map(record) : [];
    const found = runList.find((r) => r.ID === runId);
    return {
      hasCheckBack: data.check_back !== null && data.check_back !== undefined,
      turnState: typeof found?.State === 'string' ? found.State : '',
    };
  },
};

export const verbsMeta = {
  createGroups: { title: 'Create the groups (API shortcut)' },
  deleteAllGroups: { title: 'Delete every group (API shortcut)' },
  putInGroup: { title: 'Put coworkers in a group (API shortcut)' },
  takeOutOfGroups: { title: 'Take coworkers out of every group (API shortcut)' },
  groupOf: { title: "Read each coworker's group from tahoma" },
  groupNamesAre: { title: "Read tahoma's groups" },
  revisions: { title: "Record every coworker's config revision" },
  revisionsUnchanged: { title: "Compare each coworker's config revision with the recorded one" },
  answer: { title: 'Send each coworker a message and wait for its answer' },
  runningTurns: { title: 'Count the turns tahoma reports running' },
  newestAudit: { title: "Read the coworker's newest audit row" },
  conversationAnswer: { title: 'Wait for the coworker turn answering the reply and read its Slack thread' },
  coworkerConfig: { title: "Read the coworker's saved config and newest revision" },
  coworkerState: { title: 'Check whether tahoma has the coworker and its imported config' },
  flaggedCounts: { title: 'Read flagged turn counts from overview and runs' },
  flaggedTurnState: { title: "Read a flagged turn's review status and hit count" },
  conversationTurnAndCheckBack: { title: 'Read a conversation check-back and turn state' },
};
