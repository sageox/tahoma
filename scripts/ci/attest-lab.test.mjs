// The lab harness's verdict is whatever result.json says, so these pin how it reads a run (counts,
// status, which run), what it lets a suite see (no lab secret), and what it refuses to hand over
// for publishing (an export with a secret or a symlink in it).
//
//   node --test scripts/ci/attest-lab.test.mjs
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { chmodSync, existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, symlinkSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { pathToFileURL } from 'node:url';
import { after, describe, it } from 'node:test';
import { LAB_SECRETS, REPO_ROOT, SUITES, chosen, countsOf, freeze, missingTool, runOf, runSuite, secretIn, skipReason, statusOf, suiteEnv } from './attest-lab.mjs';

const WRAPPER = join(REPO_ROOT, 'scripts/attest-lab.sh');
const scratch = mkdtempSync(join(tmpdir(), 'attest-lab-test-'));
after(() => rmSync(scratch, { recursive: true, force: true }));

let counter = 0;
function dir(files = {}) {
  counter += 1;
  const root = join(scratch, `case-${counter}`);
  mkdirSync(root, { recursive: true });
  for (const [name, text] of Object.entries(files)) {
    mkdirSync(join(root, name, '..'), { recursive: true });
    writeFileSync(join(root, name), text);
  }
  return root;
}

const finished = (outcome) => JSON.stringify({ kind: 'scenario-finished', outcome });

describe('chosen', () => {
  it('runs every lab suite by default', () => {
    assert.deepEqual(chosen(undefined), Object.keys(SUITES));
    assert.deepEqual(chosen(''), Object.keys(SUITES));
  });
  it('runs a named subset once each', () => {
    assert.deepEqual(chosen(' acceptance , acceptance'), ['acceptance']);
  });
  it('refuses an unknown name, or a list that names none', () => {
    assert.throws(() => chosen('acceptance,nope'), /unknown suite\(s\): nope/);
    assert.throws(() => chosen('toString'), /unknown suite/);
    assert.throws(() => chosen(' , '), /unknown suite/);
  });
});

describe('countsOf', () => {
  it('reads nothing from a run with no journal', () => {
    assert.deepEqual(countsOf(dir()), { passed: 0, failed: 0, unknown: 0 });
  });
  it('counts finished scenarios by outcome, anything else as unknown', () => {
    const journal = [
      JSON.stringify({ kind: 'scenario-started' }),
      finished('passed'),
      finished('passed'),
      finished('failed'),
      finished('skipped'),
      '{"kind":"scenario-finished", torn',
      '',
    ].join('\n');
    assert.deepEqual(countsOf(dir({ 'events.jsonl': journal })), { passed: 2, failed: 1, unknown: 2 });
  });
});

describe('statusOf', () => {
  const counts = (passed, failed, unknown = 0) => ({ passed, failed, unknown });
  it('is passed only when every scenario passed and attest agreed', () => {
    assert.deepEqual(statusOf(0, counts(11, 0)), { status: 'passed' });
    assert.deepEqual(statusOf(2, counts(11, 0)), { status: 'error', reason: 'exit-2' });
  });
  it('is failed when a scenario failed and attest said so', () => {
    assert.deepEqual(statusOf(4, counts(10, 1)), { status: 'failed' });
  });
  it('is an error, not a failure, when a run with a failed scenario is incomplete', () => {
    assert.deepEqual(statusOf(4, counts(10, 1, 1)), { status: 'error', reason: 'scenarios-did-not-run' });
    assert.deepEqual(statusOf(2, counts(10, 1)), { status: 'error', reason: 'exit-2' });
    assert.deepEqual(statusOf(0, counts(10, 1)), { status: 'error', reason: 'exit-0' });
  });
  it('is an error when a scenario never finished or none ran', () => {
    assert.deepEqual(statusOf(4, counts(10, 0, 1)), { status: 'error', reason: 'scenarios-did-not-run' });
    assert.deepEqual(statusOf(2, counts(0, 0)), { status: 'error', reason: 'no-scenarios (exit 2)' });
  });
});

describe('suiteEnv', () => {
  it('gives a suite no lab secret it does not need, and always Shuru sessions', () => {
    const env = suiteEnv(SUITES.acceptance, { PATH: '/bin', NODE_AUTH_TOKEN: 'a', ANTHROPIC_API_KEY: 'b', ATTEST_SESSION_BACKEND: 'docker' });
    assert.deepEqual(env, { PATH: '/bin', ATTEST_SESSION_BACKEND: 'shuru' });
  });
  it('keeps a secret a suite names', () => {
    assert.equal(suiteEnv({ needs: ['ANTHROPIC_API_KEY'] }, { ANTHROPIC_API_KEY: 'b' }).ANTHROPIC_API_KEY, 'b');
  });
  it('covers both secrets the lab hands over', () => {
    assert.deepEqual(LAB_SECRETS.toSorted(), ['ANTHROPIC_API_KEY', 'NODE_AUTH_TOKEN']);
  });
});

describe('skipReason', () => {
  it('names the secret in kebab case', () => {
    assert.equal(skipReason('SLACK_BOT_TOKEN'), 'no-slack-bot-token');
  });
});

describe('missingTool', () => {
  it('finds only executables, in any PATH directory', () => {
    const bin = dir({ go: '#!/bin/sh\n', npm: 'not executable' });
    chmodSync(join(bin, 'go'), 0o755);
    const other = dir({ shuru: '#!/bin/sh\n' });
    chmodSync(join(other, 'shuru'), 0o755);
    const path = `${bin}:${other}`;
    assert.equal(missingTool(['go', 'shuru'], path), undefined);
    assert.equal(missingTool(['go', 'npm', 'shuru'], path), 'npm');
    assert.equal(missingTool(['docker'], ''), 'docker');
  });
});

describe('secretIn', () => {
  const NODE_AUTH = 'ghp_ThisIsTheLabsPackagesReadToken0123456';
  it('passes a clean export', () => {
    assert.equal(secretIn(dir({ 'run.json': '{"ok":true}', 'report/index.html': '<p>Bearer short</p>' }), [NODE_AUTH]), null);
  });
  it('refuses a credential shape', () => {
    const root = dir({ 'a.txt': 'fine', 'deep/log.txt': `key sk-ant-${'x'.repeat(30)}` });
    assert.deepEqual(secretIn(root), { file: join(root, 'deep/log.txt'), why: 'secret-in-export' });
  });
  it("refuses the lab's own secret by value, even where no shape matches", () => {
    const value = 'plain-value-the-lab-holds';
    const root = dir({ 'events.jsonl': `{"header":"${value}"}` });
    assert.deepEqual(secretIn(root, [value]), { file: join(root, 'events.jsonl'), why: 'secret-in-export' });
  });
  it('ignores a value too short to mean anything, and an unset one', () => {
    assert.equal(secretIn(dir({ 'a.txt': 'the word short' }), ['short', undefined, '']), null);
  });
  it('skips inline screenshots for shapes, never for values', () => {
    const image = `data:image/png;base64,iVBORAKIA${'Q'.repeat(16)}==`;
    assert.equal(secretIn(dir({ 'page.html': `<img src="${image}">` })), null);
    const root = dir({ 'page.html': `<img src="data:image/png;base64,${NODE_AUTH}">` });
    assert.equal(secretIn(root, [NODE_AUTH])?.why, 'secret-in-export');
  });
  it('looks for no credential shape in images or fonts', () => {
    assert.equal(secretIn(dir({ 'shot.png': `sk-ant-${'x'.repeat(30)}` })), null);
  });
  it("still finds the lab's own secret in an image's or a font's bytes", () => {
    const root = dir({ 'shot.png': `\x89PNG...${NODE_AUTH}...`, 'face.woff2': 'wOF2' });
    assert.deepEqual(secretIn(root, [NODE_AUTH]), { file: join(root, 'shot.png'), why: 'secret-in-export' });
  });
  it('refuses a symlink, which could point anywhere once published', () => {
    const root = dir({ 'run.json': '{}' });
    symlinkSync('/etc/hosts', join(root, 'hosts'));
    assert.deepEqual(secretIn(root), { file: join(root, 'hosts'), why: 'symlink-in-export' });
  });
});

describe('freeze', () => {
  // A stand-in for @sageox/attest that writes which lab secrets its process could read.
  const attest = (() => {
    const root = dir({
      'fake-attest.mjs': [
        "import { mkdirSync, writeFileSync } from 'node:fs';",
        'export async function exportFrozenRun({ runDir, outDir }) {',
        "  if (runDir.endsWith('broken')) throw new Error('not a finished run');",
        '  mkdirSync(outDir, { recursive: true });',
        `  writeFileSync(outDir + '/seen.json', JSON.stringify(${JSON.stringify(LAB_SECRETS)}.filter((name) => process.env[name])));`,
        '}',
      ].join('\n'),
    });
    return pathToFileURL(join(root, 'fake-attest.mjs')).href;
  })();
  const env = { ...process.env, NODE_AUTH_TOKEN: 'ghp_ThisIsTheLabsPackagesReadToken0123456', ANTHROPIC_API_KEY: 'a-model-key-0123456789' };

  it('freezes in a process that cannot read the lab secrets the suite was denied', async () => {
    const out = join(dir(), 'export');
    assert.equal(await freeze(SUITES.acceptance, '/runs/run_a', out, join(scratch, 'freeze.log'), { env, attest }), 0);
    assert.deepEqual(JSON.parse(readFileSync(join(out, 'seen.json'), 'utf8')), []);
  });
  it('reports a freeze that failed by its exit code', async () => {
    const code = await freeze(SUITES.acceptance, '/runs/broken', join(dir(), 'export'), join(scratch, 'freeze-broken.log'), { env, attest });
    assert.notEqual(code, 0);
  });
});

describe('runSuite', () => {
  it("clears the suite's old export even when it cannot start", async () => {
    const out = dir({ 'exports/acceptance/run.json': '{"from":"an earlier run"}', 'exports/other/run.json': '{}' });
    mkdirSync(join(out, 'logs'));
    const entry = await runSuite('acceptance', out, join(out, 'logs'), { tools: ['no-such-tool-for-attest-lab'], needs: [] });
    assert.deepEqual(entry, { name: 'acceptance', status: 'error', reason: 'no-such-tool-for-attest-lab-missing' });
    assert.equal(existsSync(join(out, 'exports/acceptance')), false);
    assert.equal(existsSync(join(out, 'exports/other/run.json')), true);
  });
});

describe('runOf', () => {
  it('takes the run attest names', () => {
    assert.deepEqual(runOf('scenarios: 11 selected\nrun run_abc-123: failed\n', ['run_abc-123', 'run_other']), { runId: 'run_abc-123' });
  });
  it('falls back to the only new run directory', () => {
    assert.deepEqual(runOf('crashed\n', ['run_new']), { runId: 'run_new' });
  });
  it('never guesses between runs', () => {
    assert.deepEqual(runOf('run run_a: passed\nrun run_b: passed\n', []), { reason: 'several-runs (2)' });
    assert.deepEqual(runOf('', ['run_a', 'run_b']), { reason: 'overlapping-runs (2 new)' });
    assert.deepEqual(runOf('', []), { reason: 'no-run' });
  });
});

describe('scripts/attest-lab.sh', () => {
  const wrapper = (args, env = {}) =>
    spawnSync('bash', [WRAPPER, ...args], { encoding: 'utf8', env: { ...process.env, ATTEST_LAB_SUITES: '', ...env } });

  it('refuses bad arguments', () => {
    assert.equal(wrapper([]).status, 2);
    assert.equal(wrapper(['--out']).status, 2);
    assert.equal(wrapper(['--bogus', 'x']).status, 2);
  });
  it('refuses an unknown suite before it runs anything', () => {
    const out = join(scratch, 'unknown-suite');
    const run = wrapper(['--out', out], { ATTEST_LAB_SUITES: 'nope' });
    assert.equal(run.status, 2);
    assert.match(run.stderr, /unknown suite\(s\): nope/);
    assert.equal(existsSync(join(out, 'result.json')), false);
  });
  it('lists the same suites as SUITES for when node is missing', () => {
    const listed = readFileSync(WRAPPER, 'utf8').match(/^lab_suites=(.*)$/m)?.[1];
    assert.equal(listed, Object.keys(SUITES).join(','));
  });
});
