// Publishing never decides a verdict, and `ox attest publish` can exit 0 on a rejected run, so
// these pin what the step does with every way ox can answer: published, rejected, failed, absent.
//
//   node --test scripts/ci/
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { chmodSync, copyFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, realpathSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { after, describe, it } from 'node:test';
import { REPO_ROOT, parsePublishResult, readRepoConfig, redact, reportUrl } from './attest-publish.mjs';

const TOKEN = 'sox_pat_0123456789abcdef-secret';
const REPO_ID = 'repo_00000000-0000-0000-0000-000000000001';

// realpath: a child's cwd is reported through macOS's /var -> /private/var symlink
const scratch = realpathSync(mkdtempSync(join(tmpdir(), 'attest-publish-test-')));
after(() => rmSync(scratch, { recursive: true, force: true }));

// Keep the test independent of the checkout's SageOx identity.
const checkout = join(scratch, 'repo');
for (const path of ['scripts/ci', 'scripts/lib', '.sageox']) mkdirSync(join(checkout, path), { recursive: true });
for (const path of ['scripts/ci/attest-publish.mjs', 'scripts/lib/ox-release.mjs']) {
  copyFileSync(join(REPO_ROOT, path), join(checkout, path));
}
writeFileSync(join(checkout, '.sageox', 'config.json'), JSON.stringify({repo_id: REPO_ID}));
const SCRIPT = join(checkout, 'scripts/ci/attest-publish.mjs');

let counter = 0;
/**
 * A scratch directory with an export (a run.json) and a fake ox that records its arguments, the
 * token it was given and the directory it ran in, then answers as the test says. It has NO
 * .sageox/config.json on purpose: the script must take the repository identity from the
 * checkout it lives in, wherever it is started from.
 */
function workspace({ runJson = true } = {}) {
  counter += 1;
  const root = join(scratch, `case-${counter}`);
  mkdirSync(join(root, 'export'), { recursive: true });
  if (runJson) writeFileSync(join(root, 'export', 'run.json'), '{}');
  const ox = join(root, 'fake-ox');
  writeFileSync(
    ox,
    [
      '#!/bin/sh',
      'printf "%s\\n" "$@" > "$FAKE_OX_ARGS"',
      'printf "%s" "$SAGEOX_TOKEN" > "$FAKE_OX_TOKEN"',
      'pwd -P > "$FAKE_OX_CWD"',
      'printf "%s\\n" "$FAKE_OX_STDOUT"',
      'printf "%s\\n" "$FAKE_OX_STDERR" >&2',
      'exit "${FAKE_OX_EXIT:-0}"',
      '',
    ].join('\n'),
  );
  chmodSync(ox, 0o755);
  return {
    root,
    ox,
    args: join(root, 'args.txt'),
    tokenSeen: join(root, 'token.txt'),
    oxCwd: join(root, 'cwd.txt'),
    summary: join(root, 'summary.md'),
  };
}

// token: null means "leave SAGEOX_TOKEN out of the environment" (undefined would take the default)
function publish(ws, { token = TOKEN, stdout = '', stderr = '', exit = 0, extra = [] } = {}) {
  const env = {
    PATH: process.env.PATH,
    GITHUB_STEP_SUMMARY: ws.summary,
    FAKE_OX_ARGS: ws.args,
    FAKE_OX_TOKEN: ws.tokenSeen,
    FAKE_OX_CWD: ws.oxCwd,
    FAKE_OX_STDOUT: stdout,
    FAKE_OX_STDERR: stderr,
    FAKE_OX_EXIT: String(exit),
  };
  if (token !== null) env.SAGEOX_TOKEN = token;
  return spawnSync(
    process.execPath,
    [SCRIPT, '--export', 'export', '--out', 'publication', '--ox-bin', ws.ox, ...extra],
    { cwd: ws.root, encoding: 'utf8', env },
  );
}

const result = (status, extra = {}) =>
  JSON.stringify({ run_id: 'bdd_01abc', status, archive_sha256: 'f'.repeat(64), journal: '/tmp/j', ...extra });

describe('attest-publish', () => {
  it('skips with a visible notice, and never starts ox, when there is no token', () => {
    const ws = workspace();
    const done = publish(ws, { token: null });
    assert.equal(done.status, 0);
    assert.match(done.stdout, /SAGEOX_TOKEN is not set/);
    assert.equal(existsSync(ws.args), false, 'ox must not run without a token');
    assert.match(readFileSync(ws.summary, 'utf8'), /Not published.*SAGEOX_TOKEN/s);
    const blank = publish(workspace(), { token: '   ' });
    assert.equal(blank.status, 0);
    assert.match(blank.stdout, /SAGEOX_TOKEN is not set/);
  });

  it('publishes the export with the token in the environment only, and links the run', () => {
    const ws = workspace();
    const url = `https://sageox.ai/repo/${REPO_ID}/attest/runs/bdd_01abc`;
    const done = publish(ws, { stdout: `a notice from ox\n${result('published', { url })}` });
    assert.equal(done.status, 0, done.stdout + done.stderr);
    const args = readFileSync(ws.args, 'utf8').trim().split('\n');
    assert.deepEqual(args.slice(0, 2), ['attest', 'publish']);
    assert.ok(args.includes('--json') && args.includes('--no-input'));
    assert.equal(args[args.indexOf('--from') + 1], join(ws.root, 'export'));
    assert.equal(args[args.indexOf('--out') + 1], join(ws.root, 'publication'));
    assert.ok(!args.join(' ').includes(TOKEN), 'the token must never be an argument');
    assert.equal(readFileSync(ws.tokenSeen, 'utf8'), TOKEN);
    assert.match(done.stdout, /published bdd_01abc/);
    assert.match(readFileSync(ws.summary, 'utf8'), new RegExp(`\\[open the report\\]\\(${url.replace(/[.]/g, '\\.')}\\)`));
  });

  // ox finds the repository through .git and .sageox/config.json, so it must start there no matter
  // where this script was started.
  it('runs ox from the repository root, wherever the script was started', () => {
    const ws = workspace();
    const done = publish(ws, { stdout: result('published') });
    assert.equal(done.status, 0, done.stdout + done.stderr);
    assert.equal(readFileSync(ws.oxCwd, 'utf8').trim(), realpathSync(checkout));
  });

  it('builds the run page link itself when ox does not return one', () => {
    const ws = workspace();
    const done = publish(ws, { stdout: result('published') });
    assert.equal(done.status, 0);
    assert.match(readFileSync(ws.summary, 'utf8'), new RegExp(`https://sageox\\.ai/repo/${REPO_ID}/attest/runs/bdd_01abc`));
  });

  it('treats a rejected run as not published even though ox exited 0', () => {
    const ws = workspace();
    const done = publish(ws, { stdout: result('rejected'), exit: 0 });
    assert.equal(done.status, 1);
    assert.match(done.stdout, /did not publish this run \(rejected\)/);
    assert.match(readFileSync(ws.summary, 'utf8'), /Not published.*never changes the BDD verdict/s);
  });

  it('treats a run still processing as not published: the step cannot claim what the server has not said', () => {
    const done = publish(workspace(), { stdout: result('processing') });
    assert.equal(done.status, 1);
    assert.match(done.stdout, /\(processing\)/);
  });

  it('fails softly when ox fails, and scrubs the token from whatever ox said', () => {
    const ws = workspace();
    const done = publish(ws, { stdout: '', stderr: `request failed with bearer ${TOKEN}`, exit: 1 });
    assert.equal(done.status, 1);
    assert.doesNotMatch(done.stdout + done.stderr + readFileSync(ws.summary, 'utf8'), new RegExp(TOKEN));
    assert.match(done.stdout, /did not publish this run/);
  });

  it('warns, rather than crashes, when the export step left no run.json', () => {
    const ws = workspace({ runJson: false });
    const done = publish(ws);
    assert.equal(done.status, 1);
    assert.match(done.stdout, /run\.json does not exist/);
    assert.equal(existsSync(ws.args), false);
  });

  it('exits 2 for a bad invocation', () => {
    const ws = workspace();
    assert.equal(publish(ws, { extra: ['--bogus'] }).status, 2);
  });
});

describe('helpers', () => {
  it('parsePublishResult takes the last JSON line that has a status', () => {
    assert.deepEqual(parsePublishResult(`noise\n{"x":1}\n${result('published')}\ntrailing\n`).status, 'published');
    assert.equal(parsePublishResult('no json here'), null);
    assert.equal(parsePublishResult('{"x":1}'), null);
  });

  it('redact removes every copy of a secret, and does nothing without one', () => {
    assert.equal(redact(`a ${TOKEN} b ${TOKEN}`, TOKEN), 'a *** b ***');
    assert.equal(redact('plain', ''), 'plain');
  });

  it('reportUrl joins the endpoint, repo and run without doubling slashes', () => {
    assert.equal(
      reportUrl({ endpoint: 'https://sageox.ai/', repoId: REPO_ID, runId: 'bdd_1' }),
      `https://sageox.ai/repo/${REPO_ID}/attest/runs/bdd_1`,
    );
  });

  it("reads the configured SageOx repository identity", () => {
    const { repoId, endpoint } = readRepoConfig(checkout);
    assert.equal(repoId, REPO_ID);
    assert.equal(endpoint, 'https://sageox.ai');
    const dir = join(scratch, 'no-repo-id');
    mkdirSync(join(dir, '.sageox'), { recursive: true });
    writeFileSync(join(dir, '.sageox', 'config.json'), '{}');
    assert.throws(() => readRepoConfig(dir), /repo_id/);
  });
});
