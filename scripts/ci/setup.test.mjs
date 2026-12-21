import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { copyFileSync, existsSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync, symlinkSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';

const TOOLS_PKG = JSON.parse(readFileSync(new URL('../../images/e2b/tools/package.json', import.meta.url), 'utf8'));
const CLAUDE_ACP_SPEC = `@agentclientprotocol/claude-agent-acp@${TOOLS_PKG.dependencies['@agentclientprotocol/claude-agent-acp']}`;
const CODEX_ACP_SPEC = `@agentclientprotocol/codex-acp@${TOOLS_PKG.dependencies['@agentclientprotocol/codex-acp']}`;

function checkout(t, env = {}, opts = {}) {
  const {
    adapters = ['claude-agent-acp', 'codex-acp'],
    nodeVersion = 'v22.23.5',
    withNpm = true,
    copyTools = true,
  } = opts;
  const cwd = mkdtempSync(join(tmpdir(), 'tahoma-setup-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  for (const file of ['setup.sh', 'compose.yaml', 'Dockerfile.compose']) {
    copyFileSync(new URL('../../' + file, import.meta.url), join(cwd, file));
  }
  if (copyTools) {
    mkdirSync(join(cwd, 'images', 'e2b', 'tools'), { recursive: true });
    for (const file of ['package.json', 'package-lock.json']) {
      copyFileSync(new URL('../../images/e2b/tools/' + file, import.meta.url), join(cwd, 'images', 'e2b', 'tools', file));
    }
  }
  for (const cli of ['docker', 'claude', 'codex', 'agy', 'gemini', 'copilot', 'opencode']) {
    writeFileSync(join(cwd, cli), `#!/bin/sh
case "$0" in
  */claude) echo '{"loggedIn":true,"authMethod":"claude.ai","email":"private@example.com"}' ;;
  */codex) test "$*" = "login status" ;;
esac
`, { mode: 0o755 });
  }
  for (const adapter of adapters) {
    writeFileSync(join(cwd, adapter), '#!/bin/sh\nexit 0\n', { mode: 0o755 });
  }
  if (nodeVersion) {
    writeFileSync(join(cwd, 'node'), `#!/bin/sh
if [ "$1" = "-v" ]; then echo "${nodeVersion}"; exit 0; fi
exit 0
`, { mode: 0o755 });
  }
  const npmLog = join(cwd, 'npm-calls.log');
  if (withNpm) {
    writeFileSync(join(cwd, 'npm'), `#!/bin/sh
printf '%s\\n' "$*" >> "${npmLog}"
if [ "$1" = "ci" ] && [ "$2" = "--prefix" ]; then
  dest="$3"
  mkdir -p "$dest/node_modules/.bin"
  if grep -q claude-agent-acp "$dest/package.json" 2>/dev/null; then
    printf '#!/bin/sh\\nexit 0\\n' > "$dest/node_modules/.bin/claude-agent-acp"
    chmod +x "$dest/node_modules/.bin/claude-agent-acp"
  fi
  if grep -q codex-acp "$dest/package.json" 2>/dev/null; then
    printf '#!/bin/sh\\nexit 0\\n' > "$dest/node_modules/.bin/codex-acp"
    chmod +x "$dest/node_modules/.bin/codex-acp"
  fi
fi
exit 0
`, { mode: 0o755 });
  }
  // Build an isolated system bin dir so host node/npm or global ACP adapters in /usr/bin cannot leak in.
  const sysbin = join(cwd, '.sysbin');
  mkdirSync(sysbin);
  const blocked = new Set(['claude-agent-acp', 'codex-acp']);
  if (!nodeVersion) blocked.add('node');
  if (!withNpm) blocked.add('npm');
  for (const dir of ['/usr/bin', '/bin']) {
    if (!existsSync(dir)) continue;
    for (const name of readdirSync(dir)) {
      if (blocked.has(name)) continue;
      const dst = join(sysbin, name);
      if (existsSync(dst)) continue;
      try { symlinkSync(join(dir, name), dst); } catch {}
    }
  }
  const run = (answers, ...flags) => {
    // setup.sh reads a terminal even when stdin is piped. Give it a private tty.
    const r = spawnSync('python3', ['-c', `
import os, pty, sys
master, slave = pty.openpty()
os.write(master, sys.stdin.buffer.read())
os.set_inheritable(master, True)
os.dup2(slave, 0)
os.execvp('bash', ['bash', 'setup.sh', '--no-start', '--skip-validate', *sys.argv[1:]])
`, ...flags], { cwd, env: { PATH: cwd + ':' + sysbin, HOME: cwd, ...env }, input: answers, encoding: 'utf8', timeout: 10000 });
    const file = join(cwd, '.env');
    return {
      status: r.status,
      output: r.stdout + r.stderr,
      env: existsSync(file) ? readFileSync(file, 'utf8') : '',
      npmCalls: existsSync(npmLog) ? readFileSync(npmLog, 'utf8').trim().split('\n').filter(Boolean) : [],
    };
  };
  run.cwd = cwd;
  return run;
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

test('missing Claude ACP adapter is shown in provider list and installs into workspace by default', t => {
  const run = checkout(t, {}, { adapters: [] });
  const r = run('\ny\n\n');
  assert.equal(r.status, 0, r.output);
  assert.match(r.output, /claude-agent-acp not installed/);
  assert.ok(r.output.includes(CLAUDE_ACP_SPEC), r.output);
  assert.deepEqual(r.npmCalls, ['ci --prefix data/dev-machine/claude --no-audit --no-fund']);

  const pkg = JSON.parse(readFileSync(join(run.cwd, 'data', 'dev-machine', 'claude', 'package.json'), 'utf8'));
  assert.deepEqual(pkg, {
    dependencies: {
      '@agentclientprotocol/claude-agent-acp': TOOLS_PKG.dependencies['@agentclientprotocol/claude-agent-acp'],
    },
  });
  assert.equal(
    readFileSync(join(run.cwd, 'data', 'dev-machine', 'claude', 'package-lock.json'), 'utf8'),
    readFileSync(join(run.cwd, 'images', 'e2b', 'tools', 'package-lock.json'), 'utf8'),
  );

  // Re-running setup keeps .env and does not re-prompt or re-install when up to date.
  const again = run('\n');
  assert.equal(again.status, 0, again.output);
  assert.doesNotMatch(again.output, /Choose how to install/);
  assert.equal(again.npmCalls.length, 1);

  // When package-lock.json drifts, setup detects the outdated workspace adapter and updates it.
  writeFileSync(join(run.cwd, 'data', 'dev-machine', 'claude', 'package-lock.json'), '{}\n');
  const updated = run('\n1\n');
  assert.equal(updated.status, 0, updated.output);
  assert.match(updated.output, /is out of date with/);
  assert.equal(updated.npmCalls.length, 2);
});

test('missing Codex ACP adapter can be skipped or installed globally', t => {
  const run = checkout(t, {}, { adapters: [] });
  const skipped = run('codex\ny\n3\n');
  assert.equal(skipped.status, 0, skipped.output);
  assert.match(skipped.output, /codex-acp not installed/);
  assert.ok(skipped.output.includes(`npm i -g ${CODEX_ACP_SPEC}`), skipped.output);
  assert.deepEqual(skipped.npmCalls, []);
  assert.match(skipped.env, /TAHOMA_DEFAULT_HARNESS='codex'/);

  const globalInstall = run('\n2\n');
  assert.equal(globalInstall.status, 0, globalInstall.output);
  assert.deepEqual(globalInstall.npmCalls, [`install -g ${CODEX_ACP_SPEC}`]);
});

test('missing Node/npm warns clearly when ACP adapter is missing', t => {
  const run = checkout(t, {}, { adapters: [], nodeVersion: null, withNpm: false });
  const declined = run('\ny\nn\n');
  assert.equal(declined.status, 1);
  assert.match(declined.output, /Node 22\+ and npm are required/);
  assert.ok(declined.output.includes(`npm i -g ${CLAUDE_ACP_SPEC}`), declined.output);
  assert.equal(declined.env, '');

  const continued = run('\ny\ny\n');
  assert.equal(continued.status, 0, continued.output);
  assert.match(continued.env, /TAHOMA_DEFAULT_HARNESS='claude'/);
});

test('local sandbox with missing ACP adapter prompts for global install on --no-start', t => {
  const run = checkout(t, {}, { adapters: [] });
  writeFileSync(join(run.cwd, '.env'), [
    "TAHOMA_DEFAULT_HARNESS='claude'",
    "TAHOMA_DEFAULT_SANDBOX='local'",
    "ANTHROPIC_API_KEY='sk-test-fake'",
    "TAHOMA_DEV_USER='dev@localhost'",
  ].join('\n') + '\n', { mode: 0o600 });
  // Keep existing .env (Enter), then confirm global install (y), then skip Slack/GitHub/E2B/OpenAI.
  const r = run('\ny\nn\nn\nn\nn\n');
  assert.equal(r.status, 0, r.output);
  assert.ok(r.output.includes(`Install claude-agent-acp globally now (npm i -g ${CLAUDE_ACP_SPEC})?`), r.output);
  assert.deepEqual(r.npmCalls, [`install -g ${CLAUDE_ACP_SPEC}`]);
});

test('external registered machine does not prompt to install ACP adapter on setup host', t => {
  const run = checkout(t, {}, { adapters: [] });
  writeFileSync(join(run.cwd, '.env'), [
    "TAHOMA_DEFAULT_HARNESS='claude'",
    "TAHOMA_DEFAULT_SANDBOX='machine'",
    "TAHOMA_DEFAULT_IMAGE='remote-laptop'",
    "ANTHROPIC_API_KEY='sk-test-fake'",
    "TAHOMA_DEV_USER='dev@localhost'",
  ].join('\n') + '\n', { mode: 0o600 });
  // Keep existing .env (Enter), then skip Slack/GitHub/E2B/OpenAI; no adapter prompt should appear.
  const r = run('\nn\nn\nn\nn\n');
  assert.equal(r.status, 0, r.output);
  assert.match(r.output, /must be installed on registered machine 'remote-laptop'/);
  assert.ok(r.output.includes(`npm i -g ${CLAUDE_ACP_SPEC}`), r.output);
  assert.deepEqual(r.npmCalls, []);
});

test('non-interactive Docker setup accepts a Claude subscription token', t => {
  const run = checkout(t, { CLAUDE_CODE_OAUTH_TOKEN: 'fake-token' });
  const docker = run('', '--non-interactive');
  assert.equal(docker.status, 0, docker.output);
  assert.match(docker.env, /TAHOMA_DEFAULT_SANDBOX='docker'/);
  assert.match(docker.env, /TAHOMA_SANDBOX_ENV='CLAUDE_CODE_OAUTH_TOKEN'/);
  assert.doesNotMatch(docker.output, /fake-token/);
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

test('dev-machine.sh warns on unpaired dev-* .env and respects TAHOMA_SKIP_ADAPTER_INSTALL', t => {
  const script = fileURLToPath(new URL('../dev-machine.sh', import.meta.url));
  const cwd = mkdtempSync(join(tmpdir(), 'tahoma-machine-unpaired-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  writeFileSync(join(cwd, '.env'), "TAHOMA_DEFAULT_SANDBOX='machine'\nTAHOMA_DEFAULT_IMAGE='dev-0123456789abcdef'\n");

  const startUnpaired = spawnSync('bash', [script, 'start'], { cwd, env: { PATH: '/usr/bin:/bin' }, encoding: 'utf8' });
  assert.equal(startUnpaired.status, 0);
  assert.match(startUnpaired.stderr, /data\/dev-machine\/name is missing/);
  assert.match(startUnpaired.stderr, /\.\/setup\.sh --reconfigure/);

  const stopUnpaired = spawnSync('bash', [script, 'stop'], { cwd, env: { PATH: '/usr/bin:/bin' }, encoding: 'utf8' });
  assert.equal(stopUnpaired.status, 0);
  assert.equal(stopUnpaired.stderr, '');

  // Paired checkout with TAHOMA_SKIP_ADAPTER_INSTALL=1 should warn instead of running npm.
  const dir = join(cwd, 'data', 'dev-machine');
  mkdirSync(dir, { recursive: true });
  writeFileSync(join(dir, 'name'), 'dev-0123456789abcdef\n');
  mkdirSync(join(cwd, 'images', 'e2b', 'tools'), { recursive: true });
  for (const file of ['package.json', 'package-lock.json']) {
    copyFileSync(new URL('../../images/e2b/tools/' + file, import.meta.url), join(cwd, 'images', 'e2b', 'tools', file));
  }
  const npmLog = join(cwd, 'npm.log');
  writeFileSync(join(cwd, 'npm'), `#!/bin/sh\necho "$*" >> "${npmLog}"\n`, { mode: 0o755 });
  writeFileSync(join(cwd, 'go'), `#!/bin/sh
if [ "$1" = "version" ]; then echo "go version go1.26.12 linux/amd64"; exit 0; fi
out=""
while [ "$#" -gt 0 ]; do
  if [ "$1" = "-o" ]; then out="$2"; shift 2; continue; fi
  shift
done
printf '#!/bin/sh\\nsleep 30\\n' > "$out"
chmod +x "$out"
`, { mode: 0o755 });
  writeFileSync(join(cwd, 'docker'), `#!/bin/sh
case "$*" in
  "compose ps -q tahoma") echo container-1 ;;
  "compose port tahoma 8080") echo 127.0.0.1:8080 ;;
  "compose exec -T tahoma sh -ec "*) echo claude ;;
  "compose exec -T tahoma tahoma-entrypoint.sh add-machine "*) echo "TAHOMA_URL=http://127.0.0.1:8080 TAHOMA_MACHINE_TOKEN=tok-test tahoma machine" ;;
esac
`, { mode: 0o755 });
  const r = spawnSync('bash', [script, 'start'], {
    cwd,
    env: { PATH: cwd + ':/usr/bin:/bin', TAHOMA_SKIP_ADAPTER_INSTALL: '1' },
    encoding: 'utf8',
    timeout: 10000,
  });
  try {
    assert.equal(r.status, 0, r.stderr);
    assert.match(r.stderr, /claude-agent-acp is not installed/);
    assert.ok(r.stderr.includes(`npm i -g ${CLAUDE_ACP_SPEC}`), r.stderr);
    assert.equal(existsSync(npmLog), false);
  } finally {
    if (existsSync(join(dir, 'pid'))) {
      const pid = Number(readFileSync(join(dir, 'pid'), 'utf8').trim().split(/\s+/)[0]);
      if (pid > 1) {
        try { process.kill(pid); } catch {}
      }
    }
  }
});
