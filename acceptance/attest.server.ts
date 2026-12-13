import { mkdirSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { createAttestApp, defineSurface, restApiExecutor, webExecutor, webSurface } from '@sageox/attest';
import type { SessionProvider, SessionSpec } from '@sageox/attest';
import { shuruProvider } from '@sageox/attest/backends/shuru';
import { viewportExecutor } from './executors/viewport.js';
import { dialogExecutor } from './executors/dialog.js';
import { folderImportExecutor } from './executors/folder-import.js';

// Host-side registration: the attest CLI imports this file; it never ships into a session, so
// deployment facts are derived here and nowhere else (the corpus and personas carry no URL).
//
// The SUT (internal/tahoma/bdd_sut_test.go) serves one origin per persona, each signing every
// request as that person, plus a control API. scripts/run.mjs starts it and exports the origins,
// already rewritten to an address the sessions can reach (in a Shuru microVM or a Docker
// container, localhost is the session itself). Compiling needs no SUT, so placeholders stand in.
function originFrom(name: string, fallback: string): string {
  const value = process.env[name] ?? fallback;
  let url: URL;
  try {
    url = new URL(value);
  } catch {
    throw new Error(`${name} must be an http(s) origin such as http://192.168.1.20:8080, got "${value}"`);
  }
  if (url.protocol !== 'http:' && url.protocol !== 'https:') throw new Error(`${name} must use http or https, got "${value}"`);
  return url.origin;
}

const origins: Record<string, string> = {
  olivia: originFrom('TAHOMA_OLIVIA_URL', 'http://olivia.tahoma.invalid'),
  tom: originFrom('TAHOMA_TOM_URL', 'http://tom.tahoma.invalid'),
};
const controlUrl = originFrom('TAHOMA_CONTROL_URL', 'http://control.tahoma.invalid');
// The SUT answers only a caller holding this run's token (bdd_sut_test.go). REST calls send it
// in X-Auth-Token, which Attest redacts by name. A browser brings it once, in its session's base
// URL; the SUT turns it into a cookie, and dashboard.ts registers it as a session secret first,
// so Attest masks it in everything the session records.
const token = process.env.TAHOMA_BDD_TOKEN ?? 'compile-only';
const withToken = { 'X-Auth-Token': token };

/** A persona's session base URL: their origin, carrying the token for the browser's first visit. */
function sessionBase(origin: string): string {
  const url = new URL('/', origin);
  url.searchParams.set('tahoma_bdd', token);
  return url.href;
}

const app = createAttestApp({
  project: {
    name: 'tahoma',
    acceptanceRoot: new URL('./', import.meta.url),
    features: 'features/**/*.feature',
    businessActions: 'business-actions/**/*.md',
    verifications: 'verifications/**/*.md',
    compiledRoot: 'compiled',
  },
  compiler: {
    excludedTags: ['@pending', '@speculative', '@wip'],
    phaseBuckets: { Given: 'fast', When: 'primary', Then: 'verification' },
    ambiguity: 'fail',
    requireFreshBeforeExpand: true,
    runSpecVersion: 2,
  },
  personas: 'personas.md',
  evidence: { runsRoot: '.attest/runs', cacheRoot: '.attest/cache' },
  session: {
    // Each persona's session gets its own origin instead (sessions() below); this one is what
    // the backend's preflight checks before any session boots.
    baseUrl: origins.olivia,
    // The SUT is plain HTTP on the host, which an allowlist (TLS SNI) cannot name.
    allowAllHosts: true,
  },
});

// Browser steps live on the `web` surface: attest exec decides a run needs a real browser by
// looking for steps there.
const web = app.registerSurface(webSurface);
app.registerDrivers({ surface: web, root: new URL('./drivers/web/', import.meta.url) });
const api = app.registerSurface(defineSurface({ id: 'api', title: "tahoma's API, as the persona" }));
app.registerDrivers({ surface: api, root: new URL('./drivers/api/', import.meta.url) });
const sut = app.registerSurface(defineSurface({ id: 'sut', title: 'The SUT control API' }));
app.registerDrivers({ surface: sut, root: new URL('./drivers/sut/', import.meta.url) });

app.registerExecutor(webExecutor);
// One target per persona, so a REST call is made as that person through their own origin.
app.registerExecutor(restApiExecutor, {
  baseUrl: controlUrl,
  targets: {
    control: { baseUrl: controlUrl, defaultHeaders: withToken },
    olivia: { baseUrl: origins.olivia, defaultHeaders: withToken },
    tom: { baseUrl: origins.tom, defaultHeaders: withToken },
  },
});
app.registerExecutor(viewportExecutor);
app.registerExecutor(dialogExecutor);
app.registerExecutor(folderImportExecutor);
app.useSessionProvider(sessions());

/**
 * Shuru sessions (or the Docker stand-in, ATTEST_SESSION_BACKEND=docker puts it first on PATH),
 * each with its persona's own origin as its base URL, and one scenario at a time.
 *
 * One at a time because every scenario resets the one tahoma the SUT serves. A two-persona
 * scenario fills both of exec's two session slots (scripts/run.mjs), but two one-persona
 * scenarios would share them, so a session of the next scenario waits here until every session
 * of the current one has ended.
 */
function sessions(): SessionProvider {
  const inner = shuruProvider({
    // scripts/run.mjs names the image for the Attest recipe revision it was built from
    checkpoint: process.env.ATTEST_CHECKPOINT ?? 'attest-base',
    // The Docker stand-in bind-mounts the staged session; Docker on macOS (colima, Docker
    // Desktop) shares only the home directory with its VM, not the OS temp directory.
    ...(process.env.ATTEST_SESSION_BACKEND === 'docker' ? { stagingRoot: ownDirectory(new URL('./.attest/staging/', import.meta.url)) } : {}),
  });
  let current: { scenario: string; live: number } | null = null;
  const waiting: Array<() => void> = [];

  async function enter(scenario: string): Promise<void> {
    while (current !== null && current.scenario !== scenario) await new Promise<void>((wake) => waiting.push(wake));
    current ??= { scenario, live: 0 };
    current.live += 1;
  }
  function leave(): void {
    if (current === null || --current.live > 0) return;
    current = null;
    for (const wake of waiting.splice(0)) wake();
  }

  return {
    ...inner,
    async provision(spec: SessionSpec) {
      const origin = origins[spec.persona];
      if (origin === undefined) throw new Error(`no SUT origin for persona "${spec.persona}" (attest.server.ts)`);
      const baseUrl = sessionBase(origin);
      await enter(spec.scenarioInstanceId ?? spec.sessionId);
      let session;
      try {
        session = await inner.provision({ ...spec, baseUrl });
      } catch (error) {
        leave();
        throw error;
      }
      let ended = false;
      return {
        ...session,
        async teardown() {
          try {
            await session.teardown();
          } finally {
            if (!ended) {
              ended = true;
              leave();
            }
          }
        },
      };
    },
  };
}

/** A directory only this user can write, as Attest requires of a staging root. */
function ownDirectory(url: URL): string {
  const path = fileURLToPath(url);
  mkdirSync(path, { recursive: true, mode: 0o700 });
  return path;
}

export default app;
