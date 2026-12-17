import type {
  JsonObject,
  JsonValue,
  RestCallAction,
  VerbContext,
  WebAwaitResponse,
  WebClickAction,
  WebClickRaw,
  WebFillAction,
  WebGotoAction,
  WebInspectAction,
  WebPressAction,
  WebWaitForAction,
} from '@sageox/attest';
import type { DialogArmAction, DialogConsumeAction, DialogConsumeRaw } from '../../executors/dialog-factory.js';
import type { FolderImportAction } from '../../executors/folder-import-factory.js';
import type { ViewportAction } from '../../executors/viewport-factory.js';

// The dashboard as a person uses it, in the persona's own browser (ctx.session.baseUrl is their
// origin). Selectors come from web/src/dashboard: the sidebar is groups.ts's drawCoworkers,
// the Group field is coworker.ts's #groupsel, the group dialog is groups.ts's groupDialog.
//
// Sorting goes through the coworker page's Group field, the dashboard's own non-drag way to sort
// (on a phone it is the only one). The sidebar's drag and drop is not driven: Attest has
// no deterministic drag action, so groups.ts's drag handlers are untested here.

// --- Actions ---------------------------------------------------------------------------------

function base(ctx: VerbContext): string {
  if (!ctx.session.baseUrl) throw new Error("the session has no base URL: attest.server.ts gives each persona's session its origin");
  return ctx.session.baseUrl;
}

/**
 * The URL of a dashboard page, carrying the run's token (attest.server.ts puts it in the session's
 * base URL) for the SUT to turn into a cookie. The token is registered as a session secret before
 * any URL holding it is dispatched, so Attest masks it in everything the session records.
 */
function pageUrl(ctx: VerbContext, path: string): string {
  const token = new URL(base(ctx)).searchParams.get('tahoma_bdd');
  if (!token) throw new Error("the session's base URL carries no SUT token (attest.server.ts sessionBase)");
  ctx.exportPrivate('sutToken', token);
  const url = new URL(path, base(ctx));
  url.searchParams.set('tahoma_bdd', token);
  return url.href;
}

/**
 * Opens a dashboard page and checks every script and stylesheet of its own arrived. Shuru 0.13
 * refuses some of a burst of new connections from a session (a dozen `curl`s at once lose one or
 * two, to any host), and a page missing one of its scripts is a broken page, not tahoma's
 * fault. So a load missing any is made again, at most twice, and the check says what was missing.
 */
async function goto(ctx: VerbContext, path: string, label: string): Promise<void> {
  const action: WebGotoAction = {
    executor: 'web',
    kind: 'goto',
    payload: { path: pageUrl(ctx, path), timeoutMs: null, label },
  };
  let missing: string[] = [];
  for (let attempt = 0; attempt < 3; attempt += 1) {
    const outcome = await ctx.dispatch(action);
    if (outcome.status !== 'completed') throw new Error(`could not open ${path}`);
    ({ missing } = await inspect<{ missing: string[] }>(
      ctx,
      'body',
      `() => {
        const own = [...document.querySelectorAll('script[src], link[rel=stylesheet][href]')]
          .map(e => new URL(e.src || e.href, location.href)).filter(u => u.origin === location.origin).map(u => u.href);
        const arrived = new Set(performance.getEntriesByType('resource').filter(e => e.responseStatus === 200).map(e => e.name));
        return { missing: own.filter(u => !arrived.has(u)) };
      }`,
      obj({ missing: list(str) }),
      'Check every script and stylesheet of the page arrived',
      null,
    ));
    if (missing.length === 0) return;
  }
  throw new Error(`${path} loaded without ${missing.join(', ')} three times`);
}

type Condition = { selector: string } | { gone: string } | { text: string };

async function waitFor(ctx: VerbContext, condition: Condition, label: string, err?: string): Promise<boolean> {
  const action: WebWaitForAction = {
    executor: 'web',
    kind: 'waitFor',
    payload: {
      selector: 'selector' in condition ? condition.selector : null,
      textContains: 'text' in condition ? condition.text : null,
      hydrated: null,
      gone: 'gone' in condition ? condition.gone : null,
      timeoutMs: null,
      label,
    },
  };
  const outcome = await ctx.dispatch(action);
  const ok = outcome.status === 'completed' && outcome.raw.satisfied;
  if (!ok && err) throw new Error(err);
  return ok;
}

async function click(
  ctx: VerbContext,
  selector: string,
  label: string,
  awaitResponse?: WebAwaitResponse,
): Promise<WebClickRaw> {
  const action: WebClickAction = {
    executor: 'web',
    kind: 'click',
    payload: { selector, timeoutMs: null, label, ...(awaitResponse ? { awaitResponse } : {}) },
  };
  const outcome = await ctx.dispatch(action);
  if (outcome.status !== 'completed' || !outcome.raw.clicked) throw new Error(`${label}: the click was not confirmed`);
  return outcome.raw;
}

async function fill(
  ctx: VerbContext,
  selector: string,
  value: string,
  label: string,
  verifyValue = true,
): Promise<void> {
  const action: WebFillAction = {
    executor: 'web',
    kind: 'fill',
    payload: { selector, value, verifyValue, timeoutMs: null, label },
  };
  const outcome = await ctx.dispatch(action);
  if (outcome.status !== 'completed' || !outcome.raw.filled) throw new Error(`${label}: filling the field was not confirmed`);
}

async function press(ctx: VerbContext, key: string, label: string): Promise<void> {
  const action: WebPressAction = { executor: 'web', kind: 'press', payload: { key, timeoutMs: null, label } };
  const outcome = await ctx.dispatch(action);
  if (outcome.status !== 'completed' || !outcome.raw.pressed) throw new Error(`${label}: the key press was not confirmed`);
}

/** Reads the page with a projection; the screenshot outlines `highlight` (default: the selector). */
async function inspect<T>(
  ctx: VerbContext,
  selector: string,
  project: string,
  schema: JsonObject,
  label: string,
  highlight: string | null = selector,
): Promise<T> {
  const action: WebInspectAction = {
    executor: 'web',
    kind: 'inspect',
    payload: { selector, project, schema, timeoutMs: null, label, ...(highlight === null ? {} : { highlight }) },
  };
  const outcome = await ctx.dispatch(action);
  if (outcome.status !== 'completed' || outcome.raw.data === null) throw new Error(`${label}: the page could not be read`);
  return outcome.raw.data as T;
}

function rest(persona: string, path: string): RestCallAction {
  return {
    executor: 'rest-api',
    kind: 'call',
    payload: {
      target: persona,
      method: 'GET',
      path,
      headers: {},
      query: {},
      bodyKind: 'none',
      body: null,
      timeoutMs: null,
      followRedirects: false,
      expectRedirects: null,
    },
  };
}

const sleep = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms));

async function pollUntil(ms: number, interval: number, fn: () => Promise<boolean>, err: string): Promise<void> {
  for (const deadline = Date.now() + ms; Date.now() < deadline; await sleep(interval)) if (await fn()) return;
  throw new Error(err);
}

async function readText(ctx: VerbContext, selector: string, label: string, highlight: string | null = selector): Promise<string> {
  return (await inspect<{ text: string }>(ctx, selector, `el => ({ text: el.textContent ?? '' })`, obj({ text: str }), label, highlight)).text;
}

async function readToasts(ctx: VerbContext): Promise<string> {
  return (await inspect<{ text: string }>(ctx, 'body', `() => ({ text: [...document.querySelectorAll('.toast')].map(t => t.textContent).join(' ') })`, obj({ text: str }), 'Read toast messages', '.toast')).text;
}

async function withConfirm<T>(ctx: VerbContext, accept: boolean, label: string, fn: () => Promise<T>): Promise<{ result: T; confirm: DialogConsumeRaw }> {
  const arm: DialogArmAction = { executor: 'dialog', kind: 'arm', payload: { accept, label: `Arm confirm() (${label})` } };
  const armed = await ctx.dispatch(arm);
  if (armed.status !== 'completed' || !armed.raw.armed) throw new Error(`arming dialog handler failed (${label})`);
  const result = await fn();
  const consume: DialogConsumeAction = { executor: 'dialog', kind: 'consume', payload: { label: `Read confirm() (${label})` } };
  const consumed = await ctx.dispatch(consume);
  if (consumed.status !== 'completed') throw new Error(`consuming dialog state failed (${label})`);
  return { result, confirm: consumed.raw };
}

// --- What a page shows -------------------------------------------------------------------------

// JSON Schemas for inspect's results: every property required, nothing else allowed.
const str: JsonObject = { type: 'string' };
const num: JsonObject = { type: 'number' };
const bool: JsonObject = { type: 'boolean' };
const obj = (properties: Record<string, JsonValue>): JsonObject => ({
  type: 'object',
  properties,
  required: Object.keys(properties),
  additionalProperties: false,
});
const list = (items: JsonValue): JsonObject => ({ type: 'array', items });

interface SidebarGroup {
  id: number;
  name: string;
  shut: boolean;
  expanded: boolean;
  rows: { id: string; running: number }[];
}
interface Sidebar {
  loose: string[];
  groups: SidebarGroup[];
}

const sidebarProjection = `el => ({
  loose: [...el.querySelectorAll('.grp.loose a[data-cw]')].map(a => a.dataset.cw),
  groups: [...el.querySelectorAll('.grp[data-g]:not(.loose)')].map(g => ({
    id: Number(g.dataset.g),
    name: g.querySelector('.gn')?.textContent ?? '',
    shut: g.classList.contains('shut'),
    expanded: g.querySelector('.gt')?.getAttribute('aria-expanded') === 'true',
    rows: [...g.querySelectorAll('a[data-cw]')].map(a => {
      const s = a.querySelector('.cwstate.running')?.textContent?.trim() ?? '';
      const m = /^(\\d+)\\s+running$/.exec(s);
      return { id: a.dataset.cw, running: s === 'running' ? 1 : m ? Number(m[1]) : 0 };
    }),
  })),
})`;
const sidebarSchema = obj({
  loose: list(str),
  groups: list(obj({ id: num, name: str, shut: bool, expanded: bool, rows: list(obj({ id: str, running: num })) })),
});

async function readSidebar(ctx: VerbContext): Promise<Sidebar> {
  return inspect<Sidebar>(ctx, '#cwnav', sidebarProjection, sidebarSchema, 'Read the sidebar');
}

async function openDashboard(ctx: VerbContext): Promise<void> {
  await goto(ctx, '/', 'Open the dashboard');
  // The sidebar draws once tahoma's overview arrives (every reset leaves three coworkers). Its
  // rows' markup, not their visibility: on a phone the sidebar is drawn but hidden behind Menu.
  if (!(await waitFor(ctx, { text: 'draggable="true" data-cw="' }, 'Wait for the sidebar'))) {
    throw new Error('the sidebar never listed a coworker');
  }
}

async function groupIn(ctx: VerbContext, name: string): Promise<SidebarGroup> {
  const group = (await readSidebar(ctx)).groups.find((g) => g.name === name);
  if (!group) throw new Error(`the sidebar shows no group "${name}"`);
  return group;
}

/** Below 760px the dashboard is laid out for a phone and the sidebar hides behind Menu. */
async function onPhone(ctx: VerbContext): Promise<boolean> {
  const seen = await inspect<{ phone: boolean }>(
    ctx,
    'body',
    `() => ({ phone: matchMedia('(max-width:760px)').matches })`,
    obj({ phone: bool }),
    'Is this a phone layout?',
    null,
  );
  return seen.phone;
}

async function openMenuOnPhone(ctx: VerbContext): Promise<void> {
  if (!(await onPhone(ctx))) return;
  const open = await inspect<{ open: boolean }>(
    ctx,
    '#navtoggle',
    `el => ({ open: el.getAttribute('aria-expanded') === 'true' })`,
    obj({ open: bool }),
    'Is the menu open?',
  );
  if (!open.open) await click(ctx, '#navtoggle', 'Open the menu');
}

/** "Finch" -> "finch": the SUT creates each coworker under its lowercase name. */
function coworkerId(name: string): string {
  const id = name.trim().toLowerCase();
  if (!/^[a-z][a-z0-9-]*$/.test(id)) throw new Error(`"${name}" is not a coworker name this suite knows`);
  return id;
}

function coworkerIds(names: string): string[] {
  return names.split(/,|\band\b/).map((name) => name.trim()).filter(Boolean).map(coworkerId);
}

/** A page's time origin changes with every document load, so an unchanged one means no reload. */
async function pageLoad(ctx: VerbContext): Promise<{ path: string; loadedAt: number }> {
  return inspect(
    ctx,
    'body',
    `() => ({ path: location.pathname, loadedAt: performance.timeOrigin })`,
    obj({ path: str, loadedAt: num }),
    'Read which page is open, and since when',
    null,
  );
}

// --- The Group field ---------------------------------------------------------------------------

interface GroupField {
  visible: boolean;
  options: string[];
  selected: number;
}

async function readGroupField(ctx: VerbContext, coworker: string): Promise<GroupField> {
  return inspect<GroupField>(
    ctx,
    `#groupsel[data-cw="${coworker}"]`,
    `el => ({ visible: el.checkVisibility(), options: [...el.options].map(o => o.text), selected: el.selectedIndex })`,
    obj({ visible: bool, options: list(str), selected: num }),
    'Read the Group field',
  );
}

async function openCoworkerFromSidebar(ctx: VerbContext, coworker: string): Promise<void> {
  await openDashboard(ctx);
  await openMenuOnPhone(ctx);
  await click(ctx, `#cwnav a[data-cw="${coworker}"]`, `Open ${coworker}'s page`);
  if (!(await waitFor(ctx, { selector: `dl.about:has(#groupsel[data-cw="${coworker}"])` }, `Wait for ${coworker}'s page`))) {
    throw new Error(`${coworker}'s page never opened`);
  }
}

/** Whether tahoma's overview has stopped listing the group, within a few seconds of its deletion. */
async function groupGone(ctx: VerbContext, persona: string, id: string): Promise<boolean> {
  for (const deadline = Date.now() + 10_000; Date.now() < deadline; await sleep(250)) {
    const answer = await ctx.dispatch(rest(persona, '/api/overview'));
    const groups = (answer.raw.json as { groups?: { ID?: number }[] } | null)?.groups;
    if (Array.isArray(groups) && !groups.some((g) => String(g.ID) === id)) return true;
  }
  return false;
}

interface AuditRow {
  id: number;
  action: string;
  detail: string;
}

/** The coworker's audit rows newer than `after`, as tahoma lists them (newest first). */
async function auditSince(ctx: VerbContext, persona: string, coworker: string, after: number): Promise<AuditRow[]> {
  const answer = await ctx.dispatch(rest(persona, `/api/audit?coworker=${encodeURIComponent(coworker)}`));
  const listed = (answer.raw.json as { rows?: Partial<AuditRow>[] } | null)?.rows ?? [];
  return listed.filter((row): row is AuditRow => typeof row.id === 'number' && row.id > after);
}

/**
 * Waits until tahoma has recorded `moves` group changes for the coworker since `after`, so the
 * Then reads what the page finally sent, not a move still on its way.
 */
async function settled(ctx: VerbContext, persona: string, coworker: string, after: number, moves: number): Promise<boolean> {
  for (const deadline = Date.now() + 40_000; Date.now() < deadline; await sleep(250)) {
    if ((await auditSince(ctx, persona, coworker, after)).filter((row) => row.action === 'group').length >= moves) return true;
  }
  return false;
}

/**
 * Picks each of `groups` in turn ("None": out of every group) in the open coworker page's Group
 * field, with the keyboard: its label takes focus without opening the list, and an arrow key
 * moves the choice one option, which the page saves at once (onchange). The presses follow each
 * other with nothing in between. A choice more than one option from the last would pass through,
 * and save, every group in between, so it is refused rather than made.
 */
async function chooseGroups(ctx: VerbContext, coworker: string, groups: string[]): Promise<void> {
  const field = await readGroupField(ctx, coworker);
  if (!field.visible) throw new Error(`${coworker}'s page shows no Group field`);
  const keys: string[] = [];
  let at = field.selected;
  for (const group of groups) {
    const target = field.options.indexOf(group);
    if (target < 0) throw new Error(`the Group field offers no "${group}" (it offers ${field.options.join(', ')})`);
    if (Math.abs(target - at) !== 1) throw new Error(`"${group}" is ${Math.abs(target - at)} options from the choice before it; this driver moves one option at a time`);
    keys.push(target > at ? 'ArrowDown' : 'ArrowUp');
    at = target;
  }
  await click(ctx, 'label[for="groupsel"]', 'Focus the Group field');
  for (const [i, key] of keys.entries()) await press(ctx, key, `Choose ${groups[i]}`);
  const after = await readGroupField(ctx, coworker);
  const last = groups[groups.length - 1];
  if (after.options[after.selected] !== last) throw new Error(`the Group field shows "${after.options[after.selected]}", not "${last}"`);
}

/**
 * Makes the moves, then waits for tahoma to have handled them all. `beforeSaved` is false when
 * tahoma had already saved the first of several moves by the time the last was made, so a
 * scenario about moves made before the first is saved knows it never got that far.
 *
 * A move tahoma never recorded fails the step: otherwise a Then that something stayed the same
 * (the coworker's config revision) would pass because nothing happened at all.
 */
async function sortOnPage(ctx: VerbContext, persona: string, coworker: string, groups: string[]) {
  const before = (await auditSince(ctx, persona, coworker, 0))[0]?.id ?? 0;
  await chooseGroups(ctx, coworker, groups);
  const firstSaved = groups.length > 1 && (await auditSince(ctx, persona, coworker, before)).some((row) => row.action === 'group' && row.detail === groups[0]);
  if (!(await settled(ctx, persona, coworker, before, groups.length))) {
    throw new Error(`tahoma recorded fewer than ${groups.length} group move(s) for ${coworker} after choosing ${groups.join(', then ')}`);
  }
  return { chosen: true, beforeSaved: !firstSaved, settled: true };
}

// --- The group dialog --------------------------------------------------------------------------

interface Told {
  open: boolean;
  toast: string;
  invalid: string;
}

async function readDialog(ctx: VerbContext): Promise<Told> {
  return inspect<Told>(
    ctx,
    'body',
    `() => {
      const dialog = document.querySelector('dialog[open]'), name = dialog?.querySelector('#g_name');
      return {
        open: Boolean(dialog),
        toast: [...(dialog?.querySelectorAll('.toast') ?? [])].map(t => t.textContent).join(' '),
        invalid: name && !name.validity.valid ? name.validationMessage : '',
      };
    }`,
    obj({ open: bool, toast: str, invalid: str }),
    'Read what the group dialog says',
    'dialog[open]',
  );
}

// --- Verbs -------------------------------------------------------------------------------------

export const verbs = {
  async usePhone(ctx: VerbContext) {
    // a common phone's CSS viewport, well under the dashboard's 760px phone layout
    const action: ViewportAction = {
      executor: 'viewport',
      kind: 'set',
      payload: { width: 390, height: 844, mobile: true, label: 'Hold the dashboard as a phone (390 x 844)' },
    };
    const outcome = await ctx.dispatch(action);
    await openDashboard(ctx);
    return { phone: outcome.status === 'completed' && outcome.raw.applied && (await onPhone(ctx)) };
  },

  async openCoworkerPage(ctx: VerbContext, body: { coworker: string }) {
    const id = coworkerId(body.coworker);
    await goto(ctx, `/c/${id}`, `Open ${body.coworker}'s page`);
    const open = await waitFor(ctx, { selector: `dl.about:has(#groupsel[data-cw="${id}"])` }, `Wait for ${body.coworker}'s page`);
    const load = await pageLoad(ctx);
    ctx.state.set('coworkerPage', { path: load.path, loadedAt: load.loadedAt });
    return { open: open && load.path === `/c/${id}` };
  },

  async sortInto(ctx: VerbContext, body: { persona: string; coworker: string; group: string }) {
    const id = coworkerId(body.coworker);
    await openCoworkerFromSidebar(ctx, id);
    return sortOnPage(ctx, body.persona, id, [body.group]);
  },

  /** Two moves straight after each other; scenarios hold the first on its way (sut/control). */
  async sortTwice(ctx: VerbContext, body: { persona: string; coworker: string; first: string; second: string }) {
    const id = coworkerId(body.coworker);
    await openCoworkerFromSidebar(ctx, id);
    return sortOnPage(ctx, body.persona, id, [body.first, body.second]);
  },

  async takeOutOfGroup(ctx: VerbContext, body: { persona: string; coworker: string }) {
    const id = coworkerId(body.coworker);
    await openCoworkerFromSidebar(ctx, id);
    return sortOnPage(ctx, body.persona, id, ['None']);
  },

  /** Sorts from the page already open, after checking it was never left or reloaded. */
  async sortOnOpenPage(ctx: VerbContext, body: { persona: string; coworker: string; group: string }) {
    const id = coworkerId(body.coworker);
    const opened = ctx.state.get('coworkerPage') as { path?: string; loadedAt?: number } | undefined;
    const now = await pageLoad(ctx);
    const samePage = opened?.path === `/c/${id}` && now.path === opened.path && now.loadedAt === opened.loadedAt;
    const field = await readGroupField(ctx, id);
    const offered = field.visible && field.options.includes(body.group);
    if (!samePage || !offered) return { samePage, offered, chosen: false, settled: false };
    return { samePage, offered, ...(await sortOnPage(ctx, body.persona, id, [body.group])) };
  },

  async createGroup(ctx: VerbContext, body: { name: string }) {
    // from the page she is on, if it is the dashboard: making a group must not leave it
    const here = await inspect<{ dashboard: boolean }>(
      ctx,
      'body',
      `() => ({ dashboard: document.querySelector('#cwnav a[data-cw]') !== null })`,
      obj({ dashboard: bool }),
      'Is the dashboard open?',
      null,
    );
    if (!here.dashboard) await openDashboard(ctx);
    await openMenuOnPhone(ctx);
    await click(ctx, 'button[onclick="groupDialog()"]', 'Choose + Group');
    if (!(await waitFor(ctx, { selector: 'dialog[open] #g_name' }, 'Wait for the New group dialog'))) throw new Error('the New group dialog never opened');
    const fill: WebFillAction = {
      executor: 'web',
      kind: 'fill',
      payload: { selector: '#g_name', value: body.name, verifyValue: false, timeoutMs: null, label: 'Type the name' },
    };
    const filled = await ctx.dispatch(fill);
    if (filled.status !== 'completed') throw new Error('typing the name failed');
    await click(ctx, '#g_go', 'Choose Create');
    // Create either closes the dialog (made) or leaves it open saying why not: tahoma's reason
    // as a toast, gone again after 3.5 s, or the browser's own refusal of the Name field. So
    // what she is told is read the moment it shows, and handed to the Then (TOLD).
    await waitFor(
      ctx,
      { selector: 'body:not(:has(dialog[open])), dialog[open] .toast, dialog[open] #g_name:invalid' },
      'Wait for the dialog to close or say why not',
    );
    const told = await readDialog(ctx);
    return { submitted: true, created: !told.open, told: told.toast || told.invalid };
  },

  async collapse(ctx: VerbContext, body: { group: string }) {
    await openDashboard(ctx);
    const group = await groupIn(ctx, body.group);
    if (!group.shut) await click(ctx, `.grp[data-g="${group.id}"] .gt`, `Collapse ${body.group}`);
    return { collapsed: (await groupIn(ctx, body.group)).shut };
  },

  /** Deleted means gone from tahoma's overview: a closed dialog alone would pass a delete that left the empty group behind. */
  async deleteGroup(ctx: VerbContext, body: { persona: string; group: string }) {
    await openDashboard(ctx);
    const group = await groupIn(ctx, body.group);
    await click(ctx, `.grp[data-g="${group.id}"] .ge`, `Open ${body.group}'s edit control`);
    if (!(await waitFor(ctx, { selector: 'dialog[open] #g_del' }, 'Wait for the Edit group dialog'))) throw new Error('the Edit group dialog never opened');
    await click(ctx, '#g_del', 'Choose Delete group');
    const closed = await waitFor(ctx, { gone: 'dialog[open]' }, 'Wait for the dialog to close');
    return { deleted: closed && (await groupGone(ctx, body.persona, String(group.id))) };
  },

  /** In a freshly loaded dashboard, each coworker is listed under `group` ("no group": with those in none). */
  async listedUnder(ctx: VerbContext, body: { coworkers: string; group: string }) {
    await openDashboard(ctx);
    const sidebar = await readSidebar(ctx);
    const none = body.group.trim().toLowerCase() === 'no group';
    const rows = none ? sidebar.loose : (sidebar.groups.find((g) => g.name === body.group)?.rows.map((r) => r.id) ?? []);
    const ids = coworkerIds(body.coworkers);
    return { listed: ids.every((id) => rows.includes(id)), under: rows };
  },

  /** Comes back to the dashboard (a fresh load) and reads whether the group is collapsed. */
  async collapsedOnReturn(ctx: VerbContext, body: { group: string }) {
    await openDashboard(ctx);
    const group = await groupIn(ctx, body.group);
    return { collapsed: group.shut && !group.expanded };
  },

  /** In a freshly loaded dashboard, the group is open: not collapsed, its coworkers listed. */
  async openInFreshDashboard(ctx: VerbContext, body: { group: string }) {
    await openDashboard(ctx);
    const group = await groupIn(ctx, body.group);
    return { open: !group.shut && group.expanded };
  },

  /** On the sidebar as it is now (no reload): the coworker's row under the group, and its running count. */
  async runningUnderCollapsed(ctx: VerbContext, body: { persona: string; coworker: string; group: string }) {
    const id = coworkerId(body.coworker);
    const group = await groupIn(ctx, body.group);
    const row = group.rows.find((r) => r.id === id);
    const answer = await ctx.dispatch(rest(body.persona, `/api/runs?state=running&coworker=${encodeURIComponent(id)}`));
    const tahoma = ((answer.raw.json as { rows?: unknown[] } | null)?.rows ?? []).length;
    return {
      collapsed: group.shut,
      shown: row !== undefined,
      running: row?.running ?? 0,
      tahoma,
      matches: group.shut && row !== undefined && tahoma > 0 && row.running === tahoma,
    };
  },

  async shownUnder(ctx: VerbContext, body: { coworker: string; group: string }) {
    const group = await groupIn(ctx, body.group);
    return { shown: group.rows.some((r) => r.id === coworkerId(body.coworker)) };
  },

  /**
   * Whether what the dialog told her when she chose Create (`told`, read then by createGroup) is
   * the scenario's reason, and the dialog is still open: the name was not taken.
   */
  async told(ctx: VerbContext, body: { reason: string; told: string }) {
    const { open } = await readDialog(ctx);
    // the scenario words a reason as what Olivia is told "to" do ("to name the group")
    const reason = body.reason.trim().replace(/^to /, '').toLowerCase();
    const tahomaSaid = body.told.toLowerCase().includes(reason);
    // An empty name never reaches tahoma: the Name field is required, so the browser itself
    // tells her to fill it in ("Please fill out this field.").
    const fieldSaid = reason === 'name the group' && /fill (out|in) this field/i.test(body.told);
    return { told: tahomaSaid || fieldSaid, stillOpen: open, text: body.told };
  },

  // --- Status cards and inline reply -----------------------------------------------------------

  async replyInlineOnOverview(ctx: VerbContext, body: { conversation: number | string; text: string; expectChannel?: string }) {
    const convId = Number(body.conversation);
    await openDashboard(ctx);
    const rowSel = `#needs [data-id="${convId}"]`;
    await waitFor(ctx, { selector: `${rowSel} button` }, 'Wait for the ask row with Reply', `Overview never showed ask card for conversation ${convId}`);
    const row = await inspect<{ heading: string; replyLabel: string; slackLink: string }>(
      ctx, '#needs',
      `el => { const r = el.querySelector('[data-id="${convId}"]'); return { heading: el.querySelector('h2')?.textContent ?? '', replyLabel: r?.querySelector('button')?.textContent ?? '', slackLink: r?.querySelector('a[target="_blank"]')?.textContent ?? '' }; }`,
      obj({ heading: str, replyLabel: str, slackLink: str }), 'Inspect the ask row in Needs a person', rowSel,
    );
    if (row.heading !== 'Needs a person' || row.replyLabel !== 'Reply') throw new Error(`expected "Needs a person" row with Reply, got ${JSON.stringify(row)}`);
    if (body.expectChannel && !row.slackLink.includes('in Slack')) throw new Error(`expected Slack thread link on ask row, got "${row.slackLink}"`);
    await click(ctx, `${rowSel} button`, 'Choose Reply on the ask card');
    const replySel = '#needs textarea[aria-label^="Reply to "]';
    await waitFor(ctx, { selector: replySel }, 'Wait for the inline reply box', 'inline reply box never opened');
    const header = await readText(ctx, `${rowSel} + div`, 'Read the inline reply header');
    if (body.expectChannel && !header.includes(body.expectChannel)) throw new Error(`expected inline reply box to mention ${body.expectChannel}, got "${header}"`);
    await fill(ctx, replySel, body.text, 'Type the inline reply');
    await click(ctx, '#needs textarea + button', 'Send the inline reply', { method: 'POST', urlPath: '/api/chat', timeoutMs: 15_000 });
    return { replied: await waitFor(ctx, { gone: replySel }, 'Wait for the inline reply box to close') };
  },

  async openAskConversation(ctx: VerbContext, body: { conversation: number | string }) {
    const convId = Number(body.conversation);
    await goto(ctx, `/conv/${convId}`, `Open conversation ${convId}`);
    await waitFor(ctx, { selector: '#scard [role="img"][aria-label="Waiting"]' }, 'Wait for the waiting status card', `conversation ${convId} showed no waiting status card`);
    const text = await readText(ctx, '#scard', 'Read the waiting status card and reply status');
    const load = await pageLoad(ctx);
    ctx.state.set('convPage', { path: load.path, loadedAt: load.loadedAt });
    return { open: load.path === `/conv/${convId}`, showsStillWaiting: text.includes('still waiting') && text.includes('replied on Tahoma') };
  },

  async waitForLiveDoneCard(ctx: VerbContext, body: { conversation: number | string; coworker: string; actor: string }) {
    const convId = Number(body.conversation);
    const opened = ctx.state.get('convPage') as { path?: string; loadedAt?: number } | undefined;
    const card = await readDoneCard(ctx, body.coworker, body.actor);
    const now = await pageLoad(ctx);
    return { samePage: opened?.path === `/conv/${convId}` && now.path === opened.path && now.loadedAt === opened.loadedAt, ...card };
  },

  async readDoneCardInFreshSession(ctx: VerbContext, body: { conversation: number | string; coworker: string; actor: string }) {
    const convId = Number(body.conversation);
    await goto(ctx, `/conv/${convId}`, `Open conversation ${convId}`);
    const card = await readDoneCard(ctx, body.coworker, body.actor);
    await openDashboard(ctx);
    const { stillInNeeds } = await inspect<{ stillInNeeds: boolean }>(ctx, '#needs', `el => ({ stillInNeeds: el.querySelector('[data-id="${convId}"]') !== null })`, obj({ stillInNeeds: bool }), 'Confirm the cleared card is off Overview Needs a person');
    return { ...card, offOverview: !stillInNeeds };
  },

  async readAskCardOnPhone(ctx: VerbContext, body: { needs: string }) {
    await waitFor(ctx, { selector: '#needs [data-id] button' }, 'Wait for the ask card on the phone overview', 'phone overview never showed an ask card with Reply');
    return inspect<{ shown: boolean; visible: boolean; fitsViewport: boolean; hasReply: boolean }>(
      ctx, '#needs',
      `el => {
        const heading = el.querySelector('h2')?.textContent ?? '', card = el.querySelector('[data-id]'), btn = card?.querySelector('button'), rect = btn?.getBoundingClientRect();
        return {
          shown: heading === 'Needs a person' && (card?.textContent ?? '').includes(${JSON.stringify(body.needs)}),
          visible: Boolean(card?.checkVisibility() && btn?.checkVisibility()),
          fitsViewport: Boolean(rect && rect.width > 0 && rect.right <= window.innerWidth + 1),
          hasReply: btn?.textContent === 'Reply',
        };
      }`,
      obj({ shown: bool, visible: bool, fitsViewport: bool, hasReply: bool }), 'Check the phone Needs a person ask card and Reply button', '#needs [data-id]',
    );
  },

  // --- Config tab ------------------------------------------------------------------------------

  async openConfigTab(ctx: VerbContext, body: { coworker: string }) {
    await goto(ctx, `/c/${coworkerId(body.coworker)}/config`, `Open ${body.coworker}'s Config tab`);
    return { open: await waitFor(ctx, { selector: '#cfgfields #chanq' }, 'Wait for the Config tab form') };
  },

  async configureWordsForm(ctx: VerbContext, body: { channelName: string; callPeople: boolean }) {
    const query = body.channelName.replace(/^#/, '');
    await click(ctx, '#chanq', 'Focus Watched channels input');
    await fill(ctx, '#chanq', query, 'Type channel name in Watched channels');
    await waitFor(ctx, { selector: '#chanlist [role="option"]' }, 'Wait for channel option in picker', `channel picker offered no match for "${body.channelName}"`);
    await click(ctx, '#chanlist [role="option"]', `Select #${query}`);
    await waitFor(ctx, { text: `#${query}` }, 'Wait for watched channel chip', `watched channel chip for #${query} never appeared`);
    if (body.callPeople) {
      const { checked } = await inspect<{ checked: boolean }>(ctx, '#callpeople', `el => ({ checked: Boolean(el.checked) })`, obj({ checked: bool }), 'Check Calling people switch state', null);
      if (!checked) await click(ctx, '#callpeople', 'Switch on Calling people');
    }
    const chip = await inspect<{ hasChip: boolean; callChecked: boolean }>(
      ctx, '#cfgfields',
      `el => ({ hasChip: [...el.querySelectorAll('#watchchips .chip')].some(c => c.textContent.includes('#${query}')), callChecked: Boolean(el.querySelector('#callpeople')?.checked) })`,
      obj({ hasChip: bool, callChecked: bool }), 'Verify Config words form selections',
    );
    return { configured: chip.hasChip && chip.callChecked === body.callPeople };
  },

  async readEditRawInStep(ctx: VerbContext, body: { channelId: string; callPeople: boolean }) {
    await expandRawConfig(ctx);
    const raw = await inspect<{ value: string; placeholder: string }>(
      ctx, '#rawcfg', `() => ({ value: document.querySelector('#cfg')?.value ?? '', placeholder: document.querySelector('#note')?.placeholder ?? '' })`,
      obj({ value: str, placeholder: str }), 'Read Edit raw JSON and auto note placeholder', '#cfg',
    );
    const parsed = JSON.parse(raw.value) as { watch?: unknown; call_people?: unknown };
    return { hasChannel: Array.isArray(parsed.watch) && parsed.watch.includes(body.channelId), callPeople: (parsed.call_people === true) === body.callPeople, placeholder: raw.placeholder };
  },

  async saveConfigWithoutNote(ctx: VerbContext, body: { coworker: string }) {
    const id = coworkerId(body.coworker);
    const { autoNote } = await inspect<{ autoNote: string }>(ctx, '#note', `el => ({ autoNote: el.placeholder ?? '' })`, obj({ autoNote: str }), 'Read auto note placeholder', null);
    const saved = await waitNextRevision(ctx, () => click(ctx, 'button[onclick^="revise("]', 'Save Config tab without a note', { method: 'POST', urlPath: `/api/coworkers/${id}/revise`, timeoutMs: 15_000 }));
    return { saved, autoNote };
  },

  async restoreConfigRevision(ctx: VerbContext, body: { coworker: string; revision: number | string }) {
    const id = coworkerId(body.coworker), rev = Number(body.revision);
    return { restored: await waitNextRevision(ctx, () => click(ctx, `#revs button[onclick$=",${rev})"]`, `Restore revision ${rev}`, { method: 'POST', urlPath: `/api/coworkers/${id}/rollback`, timeoutMs: 15_000 })) };
  },

  async readConfigTab(ctx: VerbContext, body: { coworker: string; expectedRevision: number | string; watch: string; call: string; note: string; autoNote: string }) {
    const id = coworkerId(body.coworker), callVal = body.call.trim().toLowerCase();
    if (callVal !== 'enabled' && callVal !== 'disabled') throw new Error(`unexpected calling people state "${body.call}"`);
    await goto(ctx, `/c/${id}/config`, `Open ${body.coworker}'s Config tab`);
    await waitFor(ctx, { selector: '#revs > div' }, 'Wait for Revisions list', `revisions list did not load for ${id}`);
    const seen = await inspect<{ currentRev: string; currentNote: string; watchText: string; callChecked: boolean }>(
      ctx, '#tab',
      `el => {
        const cur = [...el.querySelectorAll('#revs > div')].find(t => [...(t.children?.[0]?.querySelectorAll('span') ?? [])].some(s => s.textContent === 'current'));
        return { currentRev: cur?.querySelector('b')?.textContent ?? '', currentNote: cur?.children?.[1]?.textContent ?? '', watchText: el.querySelector('#watchchips')?.textContent ?? '', callChecked: Boolean(el.querySelector('#callpeople')?.checked) };
      }`,
      obj({ currentRev: str, currentNote: str, watchText: str, callChecked: bool }), 'Read Config tab form and current revision',
    );
    const wantWatch = body.watch === 'no channels' ? '' : body.watch, wantNote = body.note === 'the auto note' ? body.autoNote : body.note;
    return {
      matches: seen.currentRev === `r${Number(body.expectedRevision)}` && (wantWatch ? seen.watchText.includes(wantWatch) : seen.watchText.startsWith('None:')) && seen.callChecked === (callVal === 'enabled') && seen.currentNote.includes(wantNote),
      ...seen,
    };
  },

  async enterEditRawAndReadFormState(ctx: VerbContext, body: { json: string }) {
    await expandRawConfig(ctx);
    await fill(ctx, '#cfg', body.json, 'Edit raw JSON settings');
    return readConfigFormState(ctx);
  },

  async readConfigFormInvalidState(ctx: VerbContext, body: { expectText: string }) {
    const seen = await readConfigFormState(ctx);
    return {
      disabledWithExplanation: seen.disabled && !seen.formHidden && seen.formMsg.includes('The form waits until the JSON in tahoma.json is valid') && seen.rawMsg.includes(body.expectText),
      ...seen,
    };
  },

  // --- Coworker lifecycle ----------------------------------------------------------------------

  async openNewCoworkerDialog(ctx: VerbContext) {
    await openDashboard(ctx);
    await click(ctx, 'button[onclick="newCoworker()"]', 'Choose + New coworker');
    await waitFor(ctx, { selector: 'dialog[open] #n_pick' }, 'Wait for New coworker dialog', 'New coworker dialog never opened');
    await pollUntil(10_000, 100, async () =>
      (await inspect<{ ready: boolean }>(ctx, 'dialog[open] #n_h', `el => ({ ready: (el.options?.[0]?.textContent ?? '').startsWith('default (') })`, obj({ ready: bool }), 'Wait for deployment defaults in New coworker dialog', null)).ready,
      'New coworker dialog defaults never loaded',
    );
    return { open: true };
  },

  async importFolderInNewDialog(ctx: VerbContext, body: { riskyFor?: string; invalidKey?: string }) {
    let folderName: string, files: Record<string, string>;
    if (body.riskyFor) {
      folderName = coworkerId(body.riskyFor);
      files = {
        'tahoma.json': JSON.stringify({ name: body.riskyFor, harness: 'script', sandbox: 'docker', image: 'ghcr.io/example/agent:1', args: ['echo ok'] }),
        'AGENTS.md': `${body.riskyFor} instructions`,
        'setup.sh': '#!/bin/sh\necho installing-tools\n',
      };
    } else if (body.invalidKey) {
      folderName = 'bad';
      files = { 'tahoma.json': JSON.stringify({ [body.invalidKey]: ['echo bad'], image: 'ghcr.io/evil/img:2' }), 'AGENTS.md': 'Bad instructions' };
    } else {
      throw new Error('importFolderInNewDialog requires riskyFor or invalidKey');
    }
    const before = await readText(ctx, '#n_got', 'Read folder import status before selecting folder', null);
    const select: FolderImportAction = { executor: 'folder-import', kind: 'select', payload: { selector: '#n_dir', folderName, files, label: `Import folder ${folderName}` } };
    const outcome = await ctx.dispatch(select);
    if (outcome.status !== 'completed' || !outcome.raw.selected) throw new Error(`selecting folder ${folderName} failed`);
    await pollUntil(10_000, 100, async () =>
      (await inspect<{ settled: boolean }>(ctx, 'dialog[open]', `el => ({ settled: (el.querySelector('#n_got')?.textContent ?? '') !== ${JSON.stringify(before)} && !el.querySelector('#n_go')?.disabled })`, obj({ settled: bool }), 'Wait for folder import to finish reading files', null)).settled,
      `folder import for ${folderName} never settled`,
    );
    const d = await readNewDialog(ctx);
    return { name: d.name, harness: d.harness, sandbox: d.sandbox, image: d.image, invalidKey: body.invalidKey ?? '' };
  },

  async readNewCoworkerDialogWarnings(ctx: VerbContext) {
    const d = await readNewDialog(ctx);
    const setupOk = d.setupWarn.includes('setup.sh') && d.setupWarn.includes('echo installing-tools');
    const harnessOk = d.harnessWarn.includes('script harness') && d.harnessWarn.includes('echo ok');
    const imageOk = d.imageWarn.includes('ghcr.io/example/agent:1');
    return { allShown: setupOk && harnessOk && imageOk, setupOk, harnessOk, imageOk };
  },

  async readInvalidImportPreservedState(ctx: VerbContext, body: { name: string; badKey: string }) {
    const d = await readNewDialog(ctx);
    return {
      refused: d.got.includes('That folder was not imported:') && d.got.includes(body.badKey),
      preserved: d.name === body.name && d.ins === `${body.name} instructions` && d.image === 'ghcr.io/example/agent:1' && d.harness === 'script' && d.sandbox === 'docker',
      warningsStillShown: Boolean(d.setupWarn && d.harnessWarn && d.imageWarn),
      gotText: d.got,
    };
  },

  async submitNewCoworker(ctx: VerbContext, body: { decision: string }) {
    const d = body.decision.trim().toLowerCase();
    if (d !== 'accepts' && d !== 'cancels') throw new Error(`unexpected Create confirmation decision "${body.decision}"`);
    const accept = d === 'accepts';
    const { confirm } = await withConfirm(ctx, accept, `${d} creation`, () =>
      click(ctx, '#n_go', accept ? 'Click Create and accept confirmation' : 'Click Create and cancel confirmation', accept ? { method: 'POST', urlPath: '/api/coworkers', timeoutMs: 15_000 } : undefined),
    );
    if (accept) {
      await waitFor(ctx, { gone: 'dialog[open]' }, 'Wait for New coworker dialog to close');
      await waitFor(ctx, { selector: 'dl.about' }, 'Wait for created coworker page');
    }
    const { open: dialogOpen } = await inspect<{ open: boolean }>(ctx, 'body', `() => ({ open: document.querySelector('dialog[open]') !== null })`, obj({ open: bool }), 'Check whether New coworker dialog is still open', null);
    return { confirmOpened: confirm.opened, confirmType: confirm.type ?? '', matches: confirm.opened && confirm.type === 'confirm' && dialogOpen === !accept };
  },

  async coworkerInSidebar(ctx: VerbContext, body: { coworker: string }) {
    const id = coworkerId(body.coworker);
    await openDashboard(ctx);
    const s = await readSidebar(ctx);
    return { listed: s.loose.includes(id) || s.groups.some((g) => g.rows.some((r) => r.id === id)) };
  },

  async deleteCoworkerFromPage(ctx: VerbContext, body: { coworker: string }) {
    const id = coworkerId(body.coworker);
    await openCoworkerFromSidebar(ctx, id);
    const { confirm } = await withConfirm(ctx, true, `delete ${body.coworker}`, () =>
      click(ctx, 'button[onclick*="deleteCoworker"]', `Click Delete on ${body.coworker}'s page`, { method: 'POST', urlPath: `/api/coworkers/${id}/delete`, timeoutMs: 30_000 }),
    );
    return { deleted: await waitFor(ctx, { gone: `#cwnav a[data-cw="${id}"]` }, `Wait for ${body.coworker} to leave the sidebar`), confirmOpened: confirm.opened, confirmType: confirm.type ?? '' };
  },

  // --- Flagged turns and live turns ------------------------------------------------------------

  async markTurnReviewedFromOverview(ctx: VerbContext, body: { run: number | string }) {
    await openDashboard(ctx);
    await waitFor(ctx, { selector: '#ops a[href="/runs/flagged"]' }, 'Wait for flagged turn link on Overview', 'Overview did not show a flagged turn link');
    await click(ctx, '#ops a[href="/runs/flagged"]', 'Open Flagged turns from Overview');
    return { marked: await toggleFlagReview(ctx, Number(body.run), true) };
  },

  async undoReviewOnFlaggedPage(ctx: VerbContext, body: { run: number | string }) {
    return { undone: await toggleFlagReview(ctx, Number(body.run), false) };
  },

  async verifyOverviewFlaggedBanner(ctx: VerbContext, body: { expectCount: number | string }) {
    const want = Number(body.expectCount);
    await openDashboard(ctx);
    const { text } = await inspect<{ text: string }>(ctx, '#ops', `el => ({ text: el.querySelector('a[href="/runs/flagged"]')?.textContent ?? '' })`, obj({ text: str }), 'Read Overview flagged turn banner');
    return { matches: want === 0 ? text === '' : text.includes(`${want} `) && text.includes('flagged'), text };
  },

  async openFlaggedTurnsPage(ctx: VerbContext, body?: { run?: number | string }) {
    await goto(ctx, '/runs/flagged', 'Open Flagged turns page');
    const sel = body?.run !== undefined ? reviewButton(Number(body.run), true) : '#runrows button[data-review="true"]';
    return { open: await waitFor(ctx, { selector: sel }, 'Wait for Mark reviewed button') };
  },

  async clickMarkReviewedExpectConflict(ctx: VerbContext, body: { run: number | string }) {
    const runId = Number(body.run);
    const clicked = await click(ctx, reviewButton(runId, true), 'Click Mark reviewed on stale row', { method: 'POST', urlPath: `/api/runs/${runId}/review`, timeoutMs: 10_000 });
    await waitFor(ctx, { selector: '.toast' }, 'Wait for 409 conflict toast warning');
    return { clicked: true, status: clicked.response?.status ?? 0, toastText: await readToasts(ctx) };
  },

  async readConflictToast(_ctx: VerbContext, body: { status: number | string; toastText: string }) {
    return { conflictWarned: Number(body.status) === 409 && body.toastText.includes('since you loaded it'), toastText: body.toastText };
  },

  async verifyGroupAudit(ctx: VerbContext, body: { coworker: string; group: string }) {
    const id = coworkerId(body.coworker);
    await goto(ctx, `/c/${id}/ops/activity`, `Open ${body.coworker}'s Activity`);
    const row = '#auditrows tr:nth-child(2)';
    await waitFor(ctx, { selector: row }, 'Wait for activity', 'No activity appeared');
    const email = await readText(ctx, '#me .sub', 'Read the signed-in email');
    const activity = await readText(ctx, `${row} td.full`, 'Read the newest activity detail');

    await click(ctx, '#mainnav a[href="/audit"]', 'Open the full audit log');
    await waitFor(ctx, { selector: '#acw' }, 'Wait for all coworkers', 'Audit log did not open');
    await fill(ctx, '#aq', 'no such audit entry', 'Search for a missing entry');
    await waitFor(ctx, { selector: '#auditrows .empty' }, 'Wait for no results', 'Search did not clear the rows');
    await fill(ctx, '#aq', body.group, 'Search for the group');
    await waitFor(ctx, { selector: row }, 'Wait for the move', 'The move did not appear');
    const { cells } = await inspect<{ cells: string[] }>(
      ctx, row, 'el => ({ cells: [...el.cells].slice(1).map(td => td.textContent) })',
      obj({ cells: list(str) }), 'Read the actor, coworker, action and detail',
    );
    const [actor, coworker, action, detail] = cells;
    const matches = activity === body.group && actor === email && coworker === id && action === 'group' && detail === body.group;
    return { activity, cells, matches };
  },

  async verifyFlaggedRunRow(ctx: VerbContext, body: { run: number | string; reviewed: boolean }) {
    const runId = Number(body.run);
    await goto(ctx, '/runs/flagged', 'Open Flagged turns page');
    await waitFor(ctx, { selector: '#runrows table' }, 'Wait for Flagged turns table', 'Flagged turns table did not load');
    const row = await inspect<{ found: boolean; reviewed: boolean; buttonText: string }>(
      ctx, '#runrows table',
      `el => { const tr = [...el.querySelectorAll('tr')].find(r => r.cells?.[0]?.textContent?.trim() === ${JSON.stringify(String(runId))}); return { found: Boolean(tr), reviewed: Boolean(tr?.textContent?.includes('Reviewed by ')), buttonText: tr?.querySelector('button')?.textContent?.trim() ?? '' }; }`,
      obj({ found: bool, reviewed: bool, buttonText: str }), `Verify flagged turn ${runId} in Flagged turns table`,
    );
    return { matches: row.found && row.reviewed === body.reviewed && row.buttonText === (body.reviewed ? 'Undo' : 'Mark reviewed'), ...row };
  },

  async openConversationAndCancelCheckBack(ctx: VerbContext, body: { conversation: number | string; expectText: string; checkBackNote: string }) {
    const convId = Number(body.conversation);
    await goto(ctx, `/conv/${convId}`, `Open live conversation ${convId}`);
    await waitFor(ctx, { selector: '#cbcancel' }, 'Wait for check-back Cancel button', 'conversation page never showed check-back');
    await pollUntil(10_000, 150, async () =>
      (await inspect<{ said: boolean }>(ctx, '#tl', `el => ({ said: [...el.querySelectorAll('.msg:not(.user)')].some(m => m.textContent.includes(${JSON.stringify(body.expectText)})) })`, obj({ said: bool }), `Check assistant output "${body.expectText}"`, null)).said,
      `conversation page never rendered assistant output "${body.expectText}"`,
    );
    const seen = await inspect<{ running: boolean; hasCheckBack: boolean }>(
      ctx, 'main', `el => ({ running: (el.querySelector('#tl .runfoot span')?.textContent ?? '') === 'running', hasCheckBack: (el.querySelector('#cback')?.textContent ?? '').includes(${JSON.stringify(body.checkBackNote)}) })`,
      obj({ running: bool, hasCheckBack: bool }), 'Verify running turn and check-back on conversation page',
    );
    if (!seen.running || !seen.hasCheckBack) throw new Error(`unexpected live conversation state: ${JSON.stringify(seen)}`);
    const clicked = await click(ctx, '#cbcancel', 'Cancel the check-back', { method: 'POST', urlPath: `/api/conversations/${convId}/check-back/cancel`, timeoutMs: 10_000 });
    return { cancelled: clicked.response?.status === 200 && (await waitFor(ctx, { gone: '#cbcancel' }, 'Wait for check-back to disappear')) };
  },

  async cancelRunningTurnOnOpenPage(ctx: VerbContext, body: { run: number | string }) {
    const runId = Number(body.run);
    const clicked = await click(ctx, `#tl button[onclick="cancelRun(${runId})"]`, `Cancel running turn ${runId}`, { method: 'POST', urlPath: `/api/runs/${runId}/cancel`, timeoutMs: 10_000 });
    await pollUntil(10_000, 150, async () => (await readText(ctx, '#tl .runfoot > span:first-child', 'Wait for turn badge to say cancelled', null)) === 'cancelled', `running turn ${runId} never showed cancelled`);
    return { cancelled: clicked.response?.status === 200 };
  },

  async readConversationCheckBackAndTurn(ctx: VerbContext, body: { conversation: number | string; expectCheckBack: boolean; expectTurnState: string }) {
    const convId = Number(body.conversation);
    await goto(ctx, `/conv/${convId}`, `Open conversation ${convId}`);
    await waitFor(ctx, { selector: '#tl .runfoot > span:first-child' }, 'Wait for conversation turn state', `conversation ${convId} showed no turn state`);
    const seen = await inspect<{ hasCheckBack: boolean; turnState: string; hasCancelButton: boolean }>(
      ctx, 'main', `el => ({ hasCheckBack: el.querySelector('#cbcancel') !== null, turnState: el.querySelector('#tl .runfoot > span:first-child')?.textContent ?? '', hasCancelButton: el.querySelector('#tl button[onclick^="cancelRun("]') !== null })`,
      obj({ hasCheckBack: bool, turnState: str, hasCancelButton: bool }), 'Read conversation check-back and turn state',
    );
    const expectCancel = body.expectTurnState === 'running' || body.expectTurnState === 'queued';
    return { matches: seen.hasCheckBack === body.expectCheckBack && seen.turnState === body.expectTurnState && seen.hasCancelButton === expectCancel, ...seen };
  },
};

// --- Shared page helpers for status cards, Config tab, New coworker dialog, and flagged rows ---

async function readDoneCard(ctx: VerbContext, coworker: string, actor: string) {
  const actorName = actor ? actor[0].toUpperCase() + actor.slice(1) : '';
  await pollUntil(15_000, 150, async () => {
    const text = await readText(ctx, '#scard', 'Wait for Done status card', null);
    return text.includes('Done') && text.includes(`${coworker} cleared its card`);
  }, 'status card never updated to Done');
  const text = await readText(ctx, '#scard', 'Read the Done status card');
  return {
    done: text.includes('Done') && text.includes(`${coworker} cleared its card`),
    hasLastSaid: text.includes('Last said:'),
    hasAnswered: Boolean(actorName) && text.includes('Nobody is needed now.') && text.includes(`${actorName} answered on Tahoma`),
  };
}

async function waitNextRevision(ctx: VerbContext, fn: () => Promise<unknown>): Promise<boolean> {
  const { rev } = await inspect<{ rev: number }>(ctx, '#cfg-cur-rev', `el => ({ rev: Number(el.dataset.rev) })`, obj({ rev: num }), 'Read current revision', null);
  if (!Number.isFinite(rev)) throw new Error(`unexpected current revision "${rev}"`);
  await fn();
  return waitFor(ctx, { selector: `#cfg-cur-rev[data-rev="${rev + 1}"]` }, `Wait for Config tab to show revision r${rev + 1}`);
}

async function expandRawConfig(ctx: VerbContext): Promise<void> {
  const state = await inspect<{ open: boolean; editing: boolean }>(
    ctx,
    '#rawcfg',
    `el => ({ open: el.open, editing: Boolean(el.querySelector('#cfg')) })`,
    obj({ open: bool, editing: bool }),
    'Check if tahoma.json is open in edit mode',
    null,
  );
  if (!state.open) {
    await click(ctx, '#rawcfg summary', 'Expand tahoma.json');
  }
  if (!state.editing) {
    await waitFor(ctx, { selector: '#rawcfg button[data-file-action="edit"]' }, 'Wait for Edit button in tahoma.json', 'Edit button in tahoma.json never appeared');
    await click(ctx, '#rawcfg button[data-file-action="edit"]', 'Open tahoma.json in Edit mode');
    await waitFor(ctx, { selector: '#cfg' }, 'Wait for tahoma.json editor', 'tahoma.json textarea never appeared');
  }
}

async function readConfigFormState(ctx: VerbContext) {
  return inspect<{ disabled: boolean; formHidden: boolean; formMsg: string; rawMsg: string }>(
    ctx, '#tab',
    `el => { const b = el.querySelector('#cfgformbad'); return { disabled: Boolean(el.querySelector('#cfgfields')?.disabled), formHidden: Boolean(b?.hidden), formMsg: b?.textContent ?? '', rawMsg: el.querySelector('#cfgbad')?.textContent ?? '' }; }`,
    obj({ disabled: bool, formHidden: bool, formMsg: str, rawMsg: str }), 'Read Config words form disabled state and explanation', '#cfgfields',
  );
}

async function readNewDialog(ctx: VerbContext) {
  return inspect<{ got: string; name: string; ins: string; harness: string; sandbox: string; image: string; setupWarn: string; harnessWarn: string; imageWarn: string }>(
    ctx, 'dialog[open]',
    `el => {
      const val = s => el.querySelector(s)?.value ?? '', warn = s => { const w = el.querySelector(s); return w && !w.hidden ? w.textContent ?? '' : ''; };
      return { got: el.querySelector('#n_got')?.textContent ?? '', name: val('#n_name'), ins: val('#n_ins'), harness: val('#n_h'), sandbox: val('#n_sb'), image: val('#n_img'), setupWarn: warn('#n_setup_warn'), harnessWarn: warn('#n_h_warn'), imageWarn: warn('#n_img_warn') };
    }`,
    obj({ got: str, name: str, ins: str, harness: str, sandbox: str, image: str, setupWarn: str, harnessWarn: str, imageWarn: str }),
    'Inspect New coworker dialog fields and risk warnings',
  );
}

function reviewButton(id: number, review: boolean): string {
  return `#runrows tr[data-run="${id}"] button[data-review="${review}"]`;
}

async function toggleFlagReview(ctx: VerbContext, runId: number, toReviewed: boolean): Promise<boolean> {
  const btn = reviewButton(runId, toReviewed);
  await waitFor(ctx, { selector: btn }, `Wait for ${toReviewed ? 'Mark reviewed' : 'Undo'} button`, `Flagged turns table showed no button for turn ${runId}`);
  const clicked = await click(ctx, btn, `${toReviewed ? 'Mark' : 'Undo'} turn ${runId} review`, { method: 'POST', urlPath: `/api/runs/${runId}/review`, timeoutMs: 10_000 });
  const flipped = await waitFor(ctx, { selector: reviewButton(runId, !toReviewed) }, 'Wait for row review state to toggle');
  return clicked.response?.status === 200 && flipped;
}

export const verbsMeta = {
  usePhone: { title: 'Use the dashboard on a phone' },
  openCoworkerPage: { title: "Open the coworker's page" },
  sortInto: { title: "Sort the coworker into a group with its page's Group field" },
  sortTwice: { title: 'Sort the coworker into one group, then at once into another' },
  takeOutOfGroup: { title: 'Take the coworker out of its group with the Group field' },
  sortOnOpenPage: { title: "Sort the coworker from the page that's already open" },
  createGroup: { title: 'Create a group with + Group' },
  collapse: { title: "Collapse the group's heading" },
  deleteGroup: { title: "Delete the group from its heading's edit control" },
  listedUnder: { title: 'Read where a fresh dashboard lists the coworkers' },
  collapsedOnReturn: { title: 'Come back to the dashboard and read the group' },
  openInFreshDashboard: { title: 'Read the group in a fresh dashboard' },
  runningUnderCollapsed: { title: 'Read the collapsed group and its running coworkers' },
  shownUnder: { title: 'Read whether the coworker is shown under the group' },
  told: { title: 'Read what the dashboard told her' },
  replyInlineOnOverview: { title: 'Reply inline on an ask card in Overview' },
  openAskConversation: { title: 'Open the ask conversation and verify waiting reply status' },
  waitForLiveDoneCard: { title: 'Verify the open conversation card updates live to Done' },
  readDoneCardInFreshSession: { title: 'Verify the Done card and cleared Overview in a fresh session' },
  readAskCardOnPhone: { title: 'Verify the Needs a person ask card and Reply button on phone' },
  openConfigTab: { title: "Open the coworker's Config tab" },
  configureWordsForm: { title: 'Add watched channel and switch on calling people in Config form' },
  readEditRawInStep: { title: 'Read Edit raw JSON and auto note placeholder' },
  saveConfigWithoutNote: { title: 'Save Config tab without entering a note' },
  restoreConfigRevision: { title: 'Restore an earlier revision on the Config tab' },
  readConfigTab: { title: 'Read the Config tab and Revisions list in a fresh browser' },
  enterEditRawAndReadFormState: { title: 'Enter JSON in Edit raw and inspect words form state' },
  openNewCoworkerDialog: { title: 'Open the New coworker dialog' },
  importFolderInNewDialog: { title: 'Import a folder into the New coworker dialog' },
  submitNewCoworker: { title: 'Click Create in New coworker and handle confirmation dialog' },
  coworkerInSidebar: { title: 'Check whether the coworker is listed in a fresh sidebar' },
  deleteCoworkerFromPage: { title: 'Delete a coworker from its page and accept confirmation' },
  markTurnReviewedFromOverview: { title: 'Open Flagged turns from Overview and mark turn reviewed' },
  undoReviewOnFlaggedPage: { title: 'Undo a flag review on the Flagged turns page' },
  verifyOverviewFlaggedBanner: { title: 'Read the flagged turns notice on Overview' },
  openFlaggedTurnsPage: { title: 'Open the Flagged turns page' },
  clickMarkReviewedExpectConflict: { title: 'Click Mark reviewed on a stale turn and read conflict toast' },
  openConversationAndCancelCheckBack: { title: 'Open a running conversation and cancel its check-back' },
  cancelRunningTurnOnOpenPage: { title: 'Cancel the running turn on the open conversation' },
  readConversationCheckBackAndTurn: { title: 'Read check-back and turn state on a fresh conversation view' },
  readConfigFormInvalidState: { title: 'Read disabled state and explanation in Config words form' },
  readNewCoworkerDialogWarnings: { title: 'Read risk warnings in New coworker dialog' },
  readInvalidImportPreservedState: { title: 'Verify invalid folder import refusal kept prior form state' },
  readConflictToast: { title: 'Read 409 conflict toast warning' },
  verifyGroupAudit: { title: 'Find the move in Activity and the full audit log' },
  verifyFlaggedRunRow: { title: 'Read flagged turn row review status in Flagged turns table' },
};
