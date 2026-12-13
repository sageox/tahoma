import type { JsonObject, RestCallAction, VerbContext } from '@sageox/attest';

// The SUT's control API (internal/tahoma/bdd_sut_test.go): the things a scenario needs that no
// person does in the dashboard. A fresh tahoma per scenario, a turn that stays running, and a
// move held back on its way to tahoma, as a slow network would.

function control(method: string, path: string, body: JsonObject | null): RestCallAction {
  return {
    executor: 'rest-api',
    kind: 'call',
    payload: {
      target: 'control',
      method,
      path,
      headers: {},
      query: {},
      bodyKind: body === null ? 'none' : 'json',
      body,
      // a reset stops one tahoma and starts another, migrations and all
      timeoutMs: 120_000,
      followRedirects: false,
      expectRedirects: null,
    },
  };
}

function record(value: unknown): Record<string, unknown> {
  return value !== null && typeof value === 'object' && !Array.isArray(value) ? (value as Record<string, unknown>) : {};
}

/** "Finch" -> "finch": the SUT creates each coworker under its lowercase name. */
function coworkerId(name: string): string {
  const id = name.trim().toLowerCase();
  if (!/^[a-z][a-z0-9-]*$/.test(id)) throw new Error(`"${name}" is not a coworker name this suite knows`);
  return id;
}

async function hold(ctx: VerbContext, persona: string, method: string, path: string, ms: number) {
  const answer = await ctx.dispatch(control('POST', '/hold', { persona, method, path, ms }));
  return { armed: record(answer.raw.json).armed === true };
}

export const verbs = {
  async reset(ctx: VerbContext, body: { coworkers: string }) {
    const answer = await ctx.dispatch(control('POST', '/reset', null));
    const coworkers = Object.keys(record(record(answer.raw.json).coworkers)).sort();
    const wanted = body.coworkers.split(/,|\band\b/).map((name) => name.trim()).filter(Boolean).map(coworkerId).sort();
    return { status: answer.raw.status, fresh: answer.raw.status === 200 && wanted.every((id) => coworkers.includes(id)), coworkers };
  },

  /** Starts a turn that sleeps for ten minutes (or says `say` first); the SUT answers once tahoma reports it running. */
  async startLongTurn(ctx: VerbContext, body: { coworker: string; say?: string }) {
    const answer = await ctx.dispatch(
      control('POST', '/turns', {
        coworker: coworkerId(body.coworker),
        seconds: 600,
        ...(body.say ? { prompt: `SAY ${body.say}\nSLEEP 600` } : {}),
      }),
    );
    const json = record(answer.raw.json);
    const run = json.run;
    const conversation = json.conversation;
    return {
      running: answer.raw.status === 200 && typeof run === 'number',
      run: typeof run === 'number' ? run : null,
      conversation: typeof conversation === 'number' ? conversation : null,
      say: body.say ?? '',
    };
  },

  /** The persona's next move of a coworker into a group waits `ms` at the SUT before tahoma sees it. */
  async holdNextMove(ctx: VerbContext, body: { persona: string; ms: number }) {
    return hold(ctx, body.persona, 'POST', '^/api/coworkers/[^/]+/group$', body.ms);
  },

  /** Sets a waiting status card on a coworker conversation (optionally in a Slack thread), backdated by `sinceAgoSeconds`. */
  async setWaitingStatus(
    ctx: VerbContext,
    body: { coworker: string; where: string; headline: string; needs: string; sinceAgoSeconds?: number },
  ) {
    const isSlack = body.where.startsWith('#');
    const answer = await ctx.dispatch(
      control('POST', '/status', {
        coworker: coworkerId(body.coworker),
        title: 'Status update',
        slack_channel: isSlack ? 'C0OPS' : '',
        slack_team: isSlack ? 'T0TEST' : '',
        channel_name: isSlack ? body.where : '',
        status: {
          light: 'waiting',
          headline: body.headline,
          needs: body.needs,
          stops: [
            { title: 'Prepare', state: 'done' },
            { title: 'Approve', state: 'now' },
            { title: 'Finish', state: 'next' },
          ],
        },
        since_ago_seconds: body.sinceAgoSeconds ?? 120,
      }),
    );
    const json = record(answer.raw.json);
    return {
      ok: answer.raw.status === 200 && typeof json.conversation === 'number',
      conversation: typeof json.conversation === 'number' ? json.conversation : null,
      channelName: isSlack ? body.where : '',
      slackChannel: isSlack ? 'C0OPS' : '',
      coworker: body.coworker,
    };
  },

  /** Runs a coworker follow-up turn in `conversation` that clears its status card via MCP. */
  async coworkerClearsStatus(ctx: VerbContext, body: { coworker: string; conversation: number | string }) {
    const answer = await ctx.dispatch(
      control('POST', '/turns', {
        coworker: coworkerId(body.coworker),
        conversation: Number(body.conversation),
        seconds: 0,
        prompt: 'CLEAR_STATUS',
      }),
    );
    return { cleared: answer.raw.status === 200 && typeof record(answer.raw.json).run === 'number' };
  },

  /** Reads fake Slack's posted messages and checks for a post matching `channel`, optional `threadTs`, and `contains`. */
  async hasSlackPost(ctx: VerbContext, body: { channel: string; threadTs?: string; contains: string }) {
    const answer = await ctx.dispatch(control('GET', '/slack/posts', null));
    const list = Array.isArray(answer.raw.json) ? answer.raw.json.map(record) : [];
    const matched = list.some(
      (p) =>
        p.channel === body.channel &&
        (!body.threadTs || p.thread_ts === body.threadTs) &&
        typeof p.text === 'string' &&
        p.text.includes(body.contains),
    );
    return { matched: answer.raw.status === 200 && matched };
  },

  /** Seeds a Slack channel id -> display name mapping in tahoma's KV store. */
  async setChannels(ctx: VerbContext, body: { id: string; name: string }) {
    const answer = await ctx.dispatch(control('POST', '/channels', { channels: { [body.id]: body.name } }));
    return {
      ok: answer.raw.status === 200 && record(answer.raw.json).ok === true,
      id: body.id,
    };
  },

  /** Creates or updates a flagged turn via POST /flag. */
  async flagTurn(
    ctx: VerbContext,
    body: { coworker?: string; run?: number | string; flag: string; minHits?: number },
  ) {
    const answer = await ctx.dispatch(
      control('POST', '/flag', {
        ...(body.coworker ? { coworker: coworkerId(body.coworker) } : {}),
        ...(body.run !== undefined && body.run !== '' ? { run: Number(body.run) } : {}),
        flags: [body.flag],
      }),
    );
    const json = record(answer.raw.json);
    const flagHits = typeof json.flag_hits === 'number' ? json.flag_hits : 0;
    return {
      flagged: answer.raw.status === 200 && typeof json.run === 'number',
      run: typeof json.run === 'number' ? json.run : null,
      hitsOk: flagHits >= (body.minHits ?? 1),
      coworker: body.coworker ?? '',
    };
  },

  /** Inserts a check-back row for `conversation`. */
  async addCheckBack(
    ctx: VerbContext,
    body: { conversation: number | string; run?: number | string; minutes: number | string; note: string; until: string },
  ) {
    const answer = await ctx.dispatch(
      control('POST', '/check-back', {
        conversation: Number(body.conversation),
        ...(body.run !== undefined && body.run !== '' ? { run: Number(body.run) } : {}),
        minutes: Number(body.minutes),
        note: body.note,
        until: body.until,
      }),
    );
    return {
      added: answer.raw.status === 200 && typeof record(answer.raw.json).conversation === 'number',
      note: body.note,
    };
  },

  /** Delays the persona's next GET /api/runs poll at the SUT proxy. */
  async holdRunsPoll(ctx: VerbContext, body: { persona: string; ms: number }) {
    return hold(ctx, body.persona, 'GET', '^/api/runs$', body.ms);
  },
};

export const verbsMeta = {
  reset: { title: 'Start a fresh tahoma with its coworkers' },
  startLongTurn: { title: 'Give the coworker a turn that keeps running' },
  holdNextMove: { title: "Hold the persona's next move on its way to tahoma" },
  setWaitingStatus: { title: "Set a waiting status card on the coworker's conversation" },
  coworkerClearsStatus: { title: 'Run a coworker turn that clears its status card' },
  hasSlackPost: { title: 'Check messages posted to fake Slack' },
  setChannels: { title: 'Seed Slack channel names in tahoma' },
  flagTurn: { title: 'Flag a turn with credential leak hits' },
  addCheckBack: { title: 'Schedule a check-back on a conversation' },
  holdRunsPoll: { title: "Hold the persona's next /api/runs poll" },
};
