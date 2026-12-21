import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { copyFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';

function checkout(t, env = {}) {
  const cwd = mkdtempSync(join(tmpdir(), 'tahoma-setup-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  for (const file of ['setup.sh', 'compose.yaml', 'compose.temporal.yaml', 'Dockerfile.compose']) {
    copyFileSync(new URL('../../' + file, import.meta.url), join(cwd, file));
  }
  for (const cli of ['docker', 'claude', 'codex', 'agy', 'gemini', 'copilot', 'opencode']) {
    writeFileSync(join(cwd, cli), `#!/bin/sh
case "$0" in
  */claude) echo '{"loggedIn":true,"authMethod":"claude.ai","email":"private@example.com"}' ;;
  */codex) test "$*" = "login status" ;;
esac
`, { mode: 0o755 });
  }
  return (answers, ...flags) => {
    // setup.sh reads a terminal even when stdin is piped. Give it a private tty.
    const r = spawnSync('python3', ['-c', `
import os, pty, sys
master, slave = pty.openpty()
os.write(master, sys.stdin.buffer.read())
os.set_inheritable(master, True)
os.dup2(slave, 0)
os.execvp('bash', ['bash', 'setup.sh', '--no-start', '--skip-validate', *sys.argv[1:]])
`, ...flags], { cwd, env: { PATH: cwd + ':/usr/bin:/bin', HOME: cwd, ...env }, input: answers, encoding: 'utf8', timeout: 10000 });
    const file = join(cwd, '.env');
    return { status: r.status, output: r.stdout + r.stderr, env: existsSync(file) ? readFileSync(file, 'utf8') : '' };
  };
}

test('a detected login still requires explicit host access', t => {
  const run = checkout(t);
  const denied = run('\n\n');
  assert.match(denied.output, /Choose provider \[claude\]/);
  assert.doesNotMatch(denied.output, /private@example/);
  assert.equal(denied.status, 1);
  assert.equal(denied.env, '');
  const allowed = run('\ny\n');
  assert.equal(allowed.status, 0, allowed.output);
  assert.match(allowed.env, /TAHOMA_DEFAULT_HARNESS='claude'/);
  assert.match(allowed.env, /TAHOMA_DEFAULT_SANDBOX='machine'/);
  assert.doesNotMatch(allowed.env, /TOKEN|API_KEY|private@example/);
  assert.equal(run('', '--non-interactive').env, allowed.env);
});

test('local choices reuse one machine and clear old ACP commands on reconfigure', t => {
  const run = checkout(t);
  let image;
  for (const [cli, command] of [['agy', 'agy acp'], ['gemini', 'gemini --acp'], ['copilot', 'copilot --acp'], ['opencode'], ['codex']]) {
    const r = run(cli + '\ny\n', '--reconfigure');
    assert.equal(r.status, 0, r.output);
    image ??= r.env.match(/TAHOMA_DEFAULT_IMAGE='dev-\w+'/)[0];
    assert.ok(r.env.includes(image));
    assert.ok(r.env.includes(`TAHOMA_DEFAULT_HARNESS='${command ? 'acp' : cli}'`));
    assert.equal(r.env.match(/TAHOMA_DEFAULT_ACP_COMMAND='([^']+)'/)?.[1], command);
  }
  const demo = run('4\nn\n1\nn\nn\nn\n', '--reconfigure');
  assert.equal(demo.status, 0, demo.output);
  assert.match(demo.env, /TAHOMA_DEFAULT_SANDBOX='local'/);
  assert.doesNotMatch(demo.env, /TAHOMA_DEFAULT_IMAGE/);
});

test('non-interactive Docker setup accepts a Claude subscription token', t => {
  const run = checkout(t, { CLAUDE_CODE_OAUTH_TOKEN: 'fake-token' });
  const docker = run('', '--non-interactive');
  assert.equal(docker.status, 0, docker.output);
  assert.match(docker.env, /TAHOMA_DEFAULT_SANDBOX='docker'/);
  assert.match(docker.env, /TAHOMA_SANDBOX_ENV='CLAUDE_CODE_OAUTH_TOKEN'/);
  assert.doesNotMatch(docker.output, /fake-token/);
});

test('local Temporal is opt-in and keeps the same overlay, deployment and private password', t => {
  const run = checkout(t, { TAHOMA_DEFAULT_HARNESS: 'script', COMPOSE_FILE: 'compose.yaml:extra.yaml' });
  const initial = run('', '--non-interactive');
  assert.equal(initial.status, 0, initial.output);
  assert.doesNotMatch(initial.env, /TEMPORAL|TAHOMA_SCHEDULER|compose\.temporal/);
  const enabled = run('', '--non-interactive', '--temporal');
  assert.equal(enabled.status, 0, enabled.output);
  assert.match(enabled.env, /^COMPOSE_FILE='compose.yaml:extra.yaml:compose.temporal.yaml'$/m);
  assert.match(enabled.env, /^TAHOMA_SCHEDULER='temporal'$/m);
  assert.match(enabled.env, /^TAHOMA_TEMPORAL_DEPLOYMENT='local-[a-f0-9]+'$/m);
  const secret = enabled.env.match(/^TEMPORAL_POSTGRES_PASSWORD='([a-f0-9]{64})'$/m)[1];
  assert.notEqual(secret, enabled.env.match(/^POSTGRES_PASSWORD='([^']+)'$/m)[1]);
  assert.ok(!enabled.output.includes(secret));
  assert.equal(run('', '--non-interactive', '--temporal').env, enabled.env);
});

test('Temporal settings survive setup without duplicating the overlay or exposing credentials', t => {
  const run = checkout(t, {
    TAHOMA_DEFAULT_HARNESS: 'script',
    TAHOMA_TEMPORAL_NAMESPACE: 'dev',
    TAHOMA_TEMPORAL_DEPLOYMENT: 'demo',
    TEMPORAL_POSTGRES_PASSWORD: 'private-test-value',
  });
  assert.doesNotMatch(run('', '--non-interactive').env, /private-test-value/);
  const first = run('', '--non-interactive', '--temporal');
  assert.equal(first.status, 0, first.output);
  assert.match(first.env, /^COMPOSE_FILE='compose.yaml:compose.temporal.yaml'$/m);
  assert.match(first.env, /^TAHOMA_TEMPORAL_DEPLOYMENT='demo'$/m);
  assert.match(first.env, /^TAHOMA_TEMPORAL_NAMESPACE='dev'$/m);
  assert.match(first.env, /^TEMPORAL_POSTGRES_PASSWORD='private-test-value'$/m);
  assert.doesNotMatch(first.output, /private-test-value/);
  const settings = s => s.split('\n').filter(line => line.includes('=')).sort();
  assert.deepEqual(settings(run('', '--non-interactive').env), settings(first.env));
  assert.equal(run('', '--non-interactive', '--temporal').env, first.env);
});

test('repeated startup leaves an active daemon on the same container alone', t => {
  const cwd = mkdtempSync(join(tmpdir(), 'tahoma-machine-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  const dir = join(cwd, 'data', 'dev-machine');
  mkdirSync(dir, { recursive: true });
  writeFileSync(join(dir, 'name'), 'dev-test\n');
  writeFileSync(join(dir, 'pid'), '2147483647 same-container\n');
  writeFileSync(join(cwd, 'docker'), `#!/bin/sh
test "$*" = "compose ps -q tahoma" && echo same-container
`, { mode: 0o755 });
  writeFileSync(join(cwd, 'ps'), '#!/bin/sh\necho "$PWD/data/dev-machine/tahoma machine"\n', { mode: 0o755 });
  const script = new URL('../dev-machine.sh', import.meta.url);
  const r = spawnSync('bash', [fileURLToPath(script), 'start'], { cwd, env: { PATH: cwd + ':/usr/bin:/bin' }, encoding: 'utf8' });
  assert.equal(r.status, 0, r.stderr);
  assert.match(r.stdout, /already running/);
});
