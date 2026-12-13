#!/usr/bin/env node
// The lab half of scripts/attest-lab.sh: runs each lab suite on this checkout with real Shuru
// microVM sessions, freezes every run that finished with Attest's exportFrozenRun, and writes
// <out>/result.json. It never publishes and reads no SageOx token: whoever runs the lab
// publishes each listed export with `ox attest publish --from <export>`.
//
//   node scripts/ci/attest-lab.mjs --out <absolute dir>      (ATTEST_LAB_SUITES=a,b runs a subset)
//
// result.json, one entry per suite:
//   {"version": 1, "repo": "sageox/tahoma", "commit": "<HEAD>",
//    "suites": [{"name", "status": "passed|failed|skipped|error", "reason"?, "run_id", "counts", "export"?}]}
// Only a passed or failed suite carries an export: <out>/exports/<name>, scanned for secrets first.
//
// Exit codes: 0 whenever it did its job, whatever the tests said (the verdict is in result.json);
// 2 when it could not (bad arguments, an unknown suite, nowhere to write, no git commit).
import { execFileSync, spawn, spawnSync } from 'node:child_process';
import { accessSync, closeSync, constants, existsSync, lstatSync, mkdirSync, openSync, readFileSync, readdirSync, rmSync, writeFileSync } from 'node:fs';
import { delimiter, dirname, isAbsolute, join, relative, resolve } from 'node:path';
import process from 'node:process';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { parseArgs } from 'node:util';

/** This checkout's root, from where this file lives, never from the caller's directory. */
export const REPO_ROOT = resolve(dirname(fileURLToPath(import.meta.url)), '..', '..');
const ACCEPTANCE = join(REPO_ROOT, 'acceptance');
const RUNS = join(ACCEPTANCE, '.attest/runs');

/**
 * The lab suites, in the order they run. `tools` must be on PATH, or the suite is an error
 * `<tool>-missing`; `needs` names any secret beyond the lab's own, or the suite is skipped
 * `no-<secret>`. scripts/attest-lab.sh lists the same names for when node itself is missing.
 *
 * acceptance: the whole acceptance/ corpus, against the bdd-tagged SUT (Go, Postgres in Docker),
 * each persona in a Shuru microVM.
 */
export const SUITES = {
  acceptance: { tools: ['go', 'npm', 'docker', 'shuru'], needs: [] },
};

/**
 * Secrets the lab hands this script. No suite gets them: npm reads the public registry and no
 * scenario drives a model. They are still looked for, by value, in every export.
 */
export const LAB_SECRETS = ['NODE_AUTH_TOKEN', 'ANTHROPIC_API_KEY'];

/** Credential shapes that must never leave in an export. */
const SECRET_SHAPES = [
  /sk-ant-[A-Za-z0-9_-]{20,}/,
  /sk_live_[A-Za-z0-9]{8,}/,
  /AKIA[0-9A-Z]{16}/,
  /\bre_[A-Za-z0-9]{20,}/,
  /-----BEGIN [A-Z ]*PRIVATE KEY-----/,
  /Bearer [A-Za-z0-9._-]{24,}/,
  /gh[pousr]_[A-Za-z0-9]{36,}/,
  /github_pat_[A-Za-z0-9_]{22,}/,
];
// A screenshot a report page inlines (`data:image/png;base64,...`) can spell a credential shape by
// chance, so the shapes skip those payloads. The exact values are still looked for everywhere.
const INLINE_BASE64 = /data:[\w.+-]+\/[\w.+-]+;base64,[A-Za-z0-9+/=]+/g;
// Shorter values would match by chance; the lab's real secrets are far longer.
const MIN_SECRET_LENGTH = 12;

/** The suites to run, in order: every lab suite, or the ATTEST_LAB_SUITES subset. Unknown names throw. */
export function chosen(list = process.env.ATTEST_LAB_SUITES) {
  if (!list) return Object.keys(SUITES);
  const names = [...new Set(list.split(',').map((name) => name.trim()).filter(Boolean))];
  const unknown = names.filter((name) => !Object.hasOwn(SUITES, name));
  if (unknown.length || !names.length) {
    throw new Error(`unknown suite(s): ${unknown.join(', ') || '(none named)'}; the suites are ${Object.keys(SUITES).join(', ')}`);
  }
  return names;
}

/** Scenario outcomes of one run, from its event journal; an outcome other than passed or failed is unknown. */
export function countsOf(runDir) {
  const counts = { passed: 0, failed: 0, unknown: 0 };
  const journal = join(runDir, 'events.jsonl');
  if (!existsSync(journal)) return counts;
  for (const line of readFileSync(journal, 'utf8').split('\n')) {
    if (!line.includes('"scenario-finished"')) continue;
    let event;
    try {
      event = JSON.parse(line);
    } catch {
      counts.unknown += 1;
      continue;
    }
    if (event.kind !== 'scenario-finished') continue;
    counts[event.outcome === 'passed' || event.outcome === 'failed' ? event.outcome : 'unknown'] += 1;
  }
  return counts;
}

/**
 * A suite's status from run.mjs's exit code (0 passed, 4 a scenario failed, 2 the harness) and its
 * counts. An incomplete run (a scenario never finished, none ran, or an exit code the counts do
 * not explain) is an error before it is a failure, so it never passes for an ordinary red run.
 */
export function statusOf(exitCode, counts) {
  if (counts.unknown > 0) return { status: 'error', reason: 'scenarios-did-not-run' };
  if (counts.passed + counts.failed === 0) return { status: 'error', reason: `no-scenarios (exit ${exitCode})` };
  if (exitCode !== (counts.failed > 0 ? 4 : 0)) return { status: 'error', reason: `exit-${exitCode}` };
  return { status: counts.failed > 0 ? 'failed' : 'passed' };
}

/**
 * A suite's environment: the lab's, less every lab secret the suite does not need (the SUT runs
 * tahoma's script harness on this machine), with real Shuru sessions whatever the caller had set.
 */
export function suiteEnv(suite, env = process.env) {
  const out = { ...env, ATTEST_SESSION_BACKEND: 'shuru' };
  for (const name of LAB_SECRETS) if (!suite.needs.includes(name)) delete out[name];
  return out;
}

/** `<secret>` as the kebab-case reason a suite is skipped for: SOME_TOKEN -> no-some-token. */
export function skipReason(secret) {
  return `no-${secret.toLowerCase().replaceAll('_', '-')}`;
}

/** The first of `tools` not on `path` as an executable, or undefined. */
export function missingTool(tools, path = process.env.PATH ?? '') {
  const dirs = path.split(delimiter).filter(Boolean);
  return tools.find(
    (tool) =>
      !dirs.some((dir) => {
        try {
          accessSync(join(dir, tool), constants.X_OK);
          return true;
        } catch {
          return false;
        }
      }),
  );
}

/** The text a file carries; a zip (a browser trace) is read through its entries, and null when it can't be. */
function textOf(file) {
  if (!/\.zip$/i.test(file)) return readFileSync(file, 'latin1');
  try {
    return execFileSync('unzip', ['-p', file], { encoding: 'latin1', maxBuffer: 1 << 30, stdio: ['ignore', 'pipe', 'ignore'] });
  } catch {
    return null;
  }
}

/**
 * Why `dir` must not leave this machine, or null: the first file holding a credential shape or one
 * of `values`, a zip that cannot be read, or a symlink (it could point anywhere once published).
 *
 * @returns {{file: string, why: 'secret-in-export' | 'symlink-in-export'} | null}
 */
export function secretIn(dir, values = []) {
  const literal = values.filter((value) => typeof value === 'string' && value.length >= MIN_SECRET_LENGTH);
  const walk = (current) => {
    for (const entry of readdirSync(current, { withFileTypes: true })) {
      const file = join(current, entry.name);
      if (entry.isSymbolicLink()) return { file, why: 'symlink-in-export' };
      if (entry.isDirectory()) {
        const hit = walk(file);
        if (hit) return hit;
        continue;
      }
      // images and fonts can spell a credential shape by chance; the exact values never do
      if (/\.(png|jpe?g|webp|gif|woff2?)$/i.test(entry.name)) {
        const bytes = readFileSync(file);
        if (literal.some((value) => bytes.includes(value))) return { file, why: 'secret-in-export' };
        continue;
      }
      const text = textOf(file);
      if (text === null) return { file, why: 'secret-in-export' };
      const shaped = text.replace(INLINE_BASE64, '');
      if (SECRET_SHAPES.some((shape) => shape.test(shaped)) || literal.some((value) => text.includes(value))) {
        return { file, why: 'secret-in-export' };
      }
    }
    return null;
  };
  return lstatSync(dir).isSymbolicLink() ? { file: dir, why: 'symlink-in-export' } : walk(dir);
}

/**
 * The run a suite made: the one its log names (attest prints `run <id>: <status>`), else the only
 * new run directory. Never a guess: two named runs, or several new directories, is a reason instead.
 */
export function runOf(log, fresh) {
  const named = [...new Set([...log.matchAll(/^run (run_[\w-]+): /gm)].map((match) => match[1]))];
  if (named.length === 1) return { runId: named[0] };
  if (named.length > 1) return { reason: `several-runs (${named.length})` };
  if (fresh.length === 1) return { runId: fresh[0] };
  return { reason: fresh.length ? `overlapping-runs (${fresh.length} new)` : 'no-run' };
}

const runDirs = () => new Set(existsSync(RUNS) ? readdirSync(RUNS).filter((id) => id.startsWith('run_')) : []);

/** Runs a command to completion with its output in `log`; resolves with its exit code (127 when it can't start). */
function run(command, args, { cwd, env, log }) {
  return new Promise((resolveRun) => {
    const fd = openSync(log, 'w');
    const child = spawn(command, args, { cwd, env, stdio: ['ignore', fd, fd] });
    let settled = false;
    const done = (code) => {
      if (settled) return;
      settled = true;
      closeSync(fd);
      resolveRun(code);
    };
    child.on('error', () => done(127));
    child.on('exit', (code, signal) => done(code ?? (signal ? 128 : 1)));
  });
}

const ATTEST = pathToFileURL(join(ACCEPTANCE, 'node_modules/@sageox/attest/dist/index.js')).href;
// Run as `node --input-type=module -e FREEZE <attest module url> <runDir> <outDir>`.
const FREEZE = `const [attest, runDir, outDir] = process.argv.slice(1);
const { exportFrozenRun } = await import(attest);
await exportFrozenRun({ runDir, outDir });`;

/**
 * Freezes a run into `outDir` with Attest's exportFrozenRun, in a child process with the suite's
 * environment: importing Attest evaluates the suite's npm packages, which must not see the lab
 * secrets the suite was denied. Resolves with the child's exit code; its output goes to `log`.
 */
export function freeze(suite, runDir, outDir, log, { env = process.env, attest = ATTEST } = {}) {
  return run(process.execPath, ['--input-type=module', '-e', FREEZE, attest, runDir, outDir], { cwd: REPO_ROOT, env: suiteEnv(suite, env), log });
}

/** Why the suite cannot start on this machine, or null: a missing tool, or a Docker that does not answer. */
function blocker(suite) {
  const tool = missingTool(suite.tools);
  if (tool) return `${tool}-missing`;
  // The SUT's Postgres runs in Docker (internal/tahoma/main_test.go); a CLI with no daemon fails late.
  if (suite.tools.includes('docker') && spawnSync('docker', ['info'], { stdio: 'ignore', timeout: 60_000 }).status !== 0) {
    return 'docker-not-running';
  }
  return null;
}

/** Runs one suite and returns its result.json entry. `suite` is SUITES[name] outside tests. */
export async function runSuite(name, outDir, logs, suite = SUITES[name]) {
  // A reused --out must not keep an earlier run's export beside this run's verdict.
  const exportDir = join(outDir, 'exports', name);
  rmSync(exportDir, { recursive: true, force: true });
  const missing = suite.needs.filter((secret) => !process.env[secret]);
  if (missing.length) return { name, status: 'skipped', reason: skipReason(missing[0]) };
  const blocked = blocker(suite);
  if (blocked) return { name, status: 'error', reason: blocked };

  // A fresh checkout has no node_modules. No install scripts run: nothing the suite needs has one.
  const npmLog = join(logs, `${name}-npm.log`);
  const installed = await run('npm', ['ci', '--ignore-scripts', '--no-audit', '--no-fund'], { cwd: ACCEPTANCE, env: process.env, log: npmLog });
  if (installed !== 0) return { name, status: 'error', reason: `npm-ci-failed (exit ${installed})` };

  const before = runDirs();
  const log = join(logs, `${name}.log`);
  const exitCode = await run(process.execPath, [join(ACCEPTANCE, 'scripts/run.mjs'), 'exec'], { cwd: REPO_ROOT, env: suiteEnv(suite), log });
  const fresh = [...runDirs()].filter((id) => !before.has(id));
  const { runId, reason } = runOf(readFileSync(log, 'utf8'), fresh);
  const runDir = runId && join(RUNS, runId);
  if (!runId || !existsSync(runDir)) return { name, status: 'error', reason: `${reason ?? 'run-missing'} (exit ${exitCode})` };

  const counts = countsOf(runDir);
  const entry = { name, ...statusOf(exitCode, counts), run_id: runId, counts };
  if (entry.status !== 'passed' && entry.status !== 'failed') return entry;
  const frozen = await freeze(suite, runDir, exportDir, join(logs, `${name}-freeze.log`));
  if (frozen !== 0) {
    rmSync(exportDir, { recursive: true, force: true });
    return { ...entry, status: 'error', reason: `freeze-failed (exit ${frozen})` };
  }
  const hit = secretIn(exportDir, LAB_SECRETS.map((secret) => process.env[secret]));
  if (hit) {
    rmSync(exportDir, { recursive: true, force: true });
    console.error(`attest-lab: ${name} ${hit.why}: ${relative(outDir, hit.file)}`);
    return { ...entry, status: 'error', reason: hit.why };
  }
  return { ...entry, export: exportDir };
}

async function main(argv) {
  const { values } = parseArgs({ args: argv, options: { out: { type: 'string' } }, strict: true });
  if (!values.out || !isAbsolute(values.out)) throw new Error('usage: attest-lab.mjs --out <absolute dir>');
  const names = chosen();
  const outDir = resolve(values.out);
  const logs = join(outDir, 'logs');
  mkdirSync(logs, { recursive: true });
  const commit = execFileSync('git', ['rev-parse', 'HEAD'], { cwd: REPO_ROOT, encoding: 'utf8' }).trim();
  const result = { version: 1, repo: 'sageox/tahoma', commit, suites: [] };
  // every entry has the same keys; a suite that never ran has no run and no counts
  for (const name of names) {
    const entry = await runSuite(name, outDir, logs);
    result.suites.push({ ...entry, run_id: entry.run_id ?? null, counts: entry.counts ?? null });
  }
  writeFileSync(join(outDir, 'result.json'), `${JSON.stringify(result, null, 2)}\n`);
  for (const suite of result.suites) {
    const counts = suite.counts ? ` ${JSON.stringify(suite.counts)}` : '';
    console.log(`attest-lab: ${suite.name} ${suite.status}${suite.reason ? ` (${suite.reason})` : ''}${counts}`);
  }
  return 0;
}

if (process.argv[1] && import.meta.url === pathToFileURL(resolve(process.argv[1])).href) {
  main(process.argv.slice(2)).then(
    (code) => {
      process.exitCode = code;
    },
    (error) => {
      console.error(`attest-lab: ${error.message}`);
      process.exitCode = 2;
    },
  );
}
