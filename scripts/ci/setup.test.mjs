import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { copyFileSync, existsSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync, symlinkSync, utimesSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';

const TOOLS_PKG = JSON.parse(readFileSync(new URL('../../images/e2b/tools/package.json', import.meta.url), 'utf8'));
const CLAUDE_ACP_SPEC = `@agentclientprotocol/claude-agent-acp@${TOOLS_PKG.dependencies['@agentclientprotocol/claude-agent-acp']}`;
const CODEX_ACP_SPEC = `@agentclientprotocol/codex-acp@${TOOLS_PKG.dependencies['@agentclientprotocol/codex-acp']}`;

test('Temporal startup probes only the Temporal scheduler and propagates failed readiness', (t) => {
  const cwd = mkdtempSync(join(tmpdir(), 'tahoma-ready-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  const ready = fileURLToPath(new URL('../../scripts/temporal-ready.sh', import.meta.url));
  writeFileSync(join(cwd, 'docker'), `#!/bin/sh
case "$*" in
  "compose config --services") echo "$SERVICES" ;;
  "compose exec -T tahoma printenv TAHOMA_SCHEDULER") echo "$SCHEDULER" ;;
  "compose wait temporal-namespace") echo 'no containers for project' >&2; exit 1 ;;
  "compose exec -T tahoma /usr/local/bin/tahoma-entrypoint.sh scheduler start-local")
    echo probed; exit "$RESULT" ;;
  "compose port temporal-ui 8080") echo 127.0.0.1:8233 ;;
  *) exit 99 ;;
esac
`, { mode: 0o755 });
  const run = (services, scheduler, result) => spawnSync('bash', [ready], {
    cwd, encoding: 'utf8',
    env: { PATH: cwd + ':/usr/bin:/bin', SERVICES: services, SCHEDULER: scheduler, RESULT: String(result) },
  });
  const disabled = run('tahoma', 'postgres', 1);
  assert.equal(disabled.status, 0);
  assert.doesNotMatch(disabled.stdout, /probed/);
  const delays = run('temporal-namespace', 'postgres', 1);
  assert.equal(delays.status, 0, delays.stderr);
  assert.doesNotMatch(delays.stdout, /probed/);
  assert.match(delays.stdout, /Temporal UI/);
  const enabled = run('temporal-namespace', 'temporal', 0);
  assert.equal(enabled.status, 0, enabled.stderr);
  assert.match(enabled.stdout, /probed/);
  assert.match(enabled.stdout, /Temporal UI/);
  const failed = run('temporal-namespace', 'temporal', 7);
  assert.equal(failed.status, 7);
  assert.doesNotMatch(failed.stdout, /Temporal UI/);
});

function checkout(t, env = {}, opts = {}) {
  const {
    adapters = ['claude-agent-acp', 'codex-acp'],
    nodeVersion = 'v22.23.5',
    withNpm = true,
    copyTools = true,
  } = opts;
  const cwd = mkdtempSync(join(tmpdir(), 'tahoma-setup-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  for (const file of ['setup.sh', 'compose.yaml', 'compose.temporal.yaml', 'Dockerfile.compose']) {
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
  const blocked = new Set(['claude-agent-acp', 'codex-acp', 'ox']);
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

test('web builds reuse dependencies until a manifest changes and respect the install opt-out', t => {
  const cwd = mkdtempSync(join(tmpdir(), 'tahoma-web-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  const script = fileURLToPath(new URL('../build-web.sh', import.meta.url));
  const run = (optOut = '0') => spawnSync('bash', [script], {
    cwd, encoding: 'utf8', env: { PATH: cwd + ':/usr/bin:/bin', TAHOMA_NO_AUTO_INSTALL: optOut },
  });
  writeFileSync(join(cwd, 'npm'), '#!/bin/sh\necho "npm $3"\n', { mode: 0o755 });
  mkdirSync(join(cwd, 'web/node_modules/.bin'), { recursive: true });
  writeFileSync(join(cwd, 'web/node_modules/.bin/vite'), '', { mode: 0o755 });
  const installed = join(cwd, 'web/node_modules/.package-lock.json');
  writeFileSync(installed, '');
  utimesSync(installed, 200, 200);
  for (const name of ['package.json', 'package-lock.json']) {
    const manifest = join(cwd, 'web', name);
    writeFileSync(manifest, '');
    utimesSync(manifest, 300, 300);
    const blocked = run('1');
    assert.equal(blocked.status, 1);
    assert.match(blocked.stderr, /TAHOMA_NO_AUTO_INSTALL/);
    assert.doesNotMatch(blocked.stderr, /^npm /m);
    assert.equal(run().stderr, 'npm ci\nnpm run\n');
    utimesSync(manifest, 100, 100);
    assert.equal(run('1').stderr, 'npm run\n');
  }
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

  // Skipping the adapter still builds the UI for the native binary.
  const dir = join(cwd, 'data', 'dev-machine');
  mkdirSync(dir, { recursive: true });
  writeFileSync(join(dir, 'name'), 'dev-0123456789abcdef\n');
  mkdirSync(join(cwd, 'images', 'e2b', 'tools'), { recursive: true });
  for (const file of ['package.json', 'package-lock.json']) {
    copyFileSync(new URL('../../images/e2b/tools/' + file, import.meta.url), join(cwd, 'images', 'e2b', 'tools', file));
  }
  writeFileSync(join(cwd, 'node'), '#!/bin/sh\necho v22.24.0\n', { mode: 0o755 });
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
    assert.deepEqual(readFileSync(npmLog, 'utf8').trim().split('\n'), [
      '--prefix web ci --no-audit --no-fund',
      '--prefix web run build',
    ]);
  } finally {
    if (existsSync(join(dir, 'pid'))) {
      const pid = Number(readFileSync(join(dir, 'pid'), 'utf8').trim().split(/\s+/)[0]);
      if (pid > 1) {
        try { process.kill(pid); } catch {}
      }
    }
  }
});

test('setup.sh --check and --check-json work without Docker or a TTY and redact secrets', t => {
  const cwd = mkdtempSync(join(tmpdir(), 'tahoma-check-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  for (const file of ['setup.sh', 'compose.yaml', 'Dockerfile.compose', 'go.mod', 'mise.toml']) {
    copyFileSync(new URL('../../' + file, import.meta.url), join(cwd, file));
  }
  const fakeBin = join(cwd, 'bin');
  mkdirSync(fakeBin, { recursive: true });
  writeFileSync(join(fakeBin, 'claude'), `#!/bin/sh
echo '{"loggedIn":true,"authMethod":"claude.ai","subscriptionType":"max","email":"private@example.com"}'
`, { mode: 0o755 });
  writeFileSync(join(fakeBin, 'codex'), `#!/bin/sh
test "$*" = "login status"
`, { mode: 0o755 });
  writeFileSync(join(fakeBin, 'go'), `#!/bin/sh
test "$GOTOOLCHAIN" = "local" || exit 99
echo "go version go1.25.0 linux/amd64"
`, { mode: 0o755 });
  writeFileSync(join(fakeBin, 'node'), `#!/bin/sh
echo "v20.11.0"
`, { mode: 0o755 });
  writeFileSync(join(fakeBin, 'npm'), `#!/bin/sh
echo "10.8.0"
`, { mode: 0o755 });

  // Restrict PATH to fakeBin + /usr/bin:/bin so docker/just/mise are absent on PATH (or overridden by a missing stub).
  const env = {
    PATH: fakeBin + ':/usr/bin:/bin',
    HOME: cwd,
    ANTHROPIC_API_KEY: 'sk-ant-super-secret-value',
  };

  const jsonRes = spawnSync('bash', ['setup.sh', '--check-json'], { cwd, env, encoding: 'utf8', timeout: 10000 });
  assert.equal(jsonRes.status, 0, jsonRes.stderr);
  assert.doesNotMatch(jsonRes.stdout + jsonRes.stderr, /private@example|super-secret-value/);
  assert.equal(existsSync(join(cwd, '.env')), false);
  assert.equal(existsSync(join(cwd, 'data')), false);

  const report = JSON.parse(jsonRes.stdout);
  assert.equal(report.requirements.go, '1.26.12');
  assert.equal(report.requirements.node_major, 22);
  assert.equal(report.tools.go.installed, true);
  assert.equal(report.tools.go.version, '1.25.0');
  assert.equal(report.tools.go.meets_requirement, false);
  assert.equal(report.tools.node.installed, true);
  assert.equal(report.tools.node.major, 20);
  assert.equal(report.tools.node.meets_requirement, false);
  assert.equal(report.local_clis.claude.installed, true);
  assert.equal(report.local_clis.claude.authenticated, true);
  assert.equal(report.local_clis.claude.plan, 'max');
  assert.equal(report.local_clis.codex.installed, true);
  assert.equal(report.local_clis.codex.authenticated, true);
  assert.equal(report.env_vars_present.ANTHROPIC_API_KEY, true);
  assert.equal(report.env_vars_present.CODEX_API_KEY, false);
  assert.equal(report.state.env_exists, false);
  assert.equal(report.state.sandbox_image, 'tahoma-base:latest');

  const humanRes = spawnSync('bash', ['setup.sh', '--check'], { cwd, env, encoding: 'utf8', timeout: 10000 });
  assert.equal(humanRes.status, 0, humanRes.stderr);
  assert.match(humanRes.stdout, /Tahoma onboarding preflight/);
  assert.match(humanRes.stdout, /OUTDATED \(go1\.25\.0/);
  assert.match(humanRes.stdout, /OUTDATED \(v20\.11\.0/);
  assert.doesNotMatch(humanRes.stdout + humanRes.stderr, /private@example|super-secret-value/);
});

test('non-interactive --host-agent requires explicit host-access confirmation and validates conflicts', t => {
  const cwd = mkdtempSync(join(tmpdir(), 'tahoma-host-agent-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  for (const file of ['setup.sh', 'compose.yaml', 'Dockerfile.compose', 'go.mod', 'mise.toml']) {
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
  const runNoTty = (args, extraEnv = {}) => {
    const r = spawnSync('bash', ['setup.sh', '--non-interactive', '--no-start', ...args], {
      cwd,
      env: { PATH: cwd + ':/usr/bin:/bin', HOME: cwd, ...extraEnv },
      encoding: 'utf8',
      timeout: 10000,
    });
    const file = join(cwd, '.env');
    return { status: r.status, output: r.stdout + r.stderr, env: existsSync(file) ? readFileSync(file, 'utf8') : '' };
  };

  // Missing --allow-host-access must fail without writing .env or data/dev-machine.
  const denied = runNoTty(['--host-agent', 'claude']);
  assert.equal(denied.status, 1);
  assert.match(denied.output, /--allow-host-access/);
  assert.equal(denied.env, '');
  assert.equal(existsSync(join(cwd, 'data', 'dev-machine', 'name')), false);

  // Invalid CLI name is rejected.
  const badCli = runNoTty(['--host-agent', 'unknown', '--allow-host-access']);
  assert.equal(badCli.status, 1);
  assert.match(badCli.output, /invalid --host-agent/);

  // Public URL / Slack conflicts with host-agent mode.
  const conflict = runNoTty(['--host-agent', 'claude', '--allow-host-access'], { TAHOMA_PUBLIC_URL: 'https://tahoma.example.com' });
  assert.equal(conflict.status, 1);
  assert.match(conflict.output, /loopback dev login without Slack, OIDC, or ALB/);

  // With --allow-host-access, claude configures machine sandbox cleanly.
  const claude = runNoTty(['--host-agent', 'claude', '--allow-host-access']);
  assert.equal(claude.status, 0, claude.output);
  assert.match(claude.env, /TAHOMA_DEFAULT_HARNESS='claude'/);
  assert.match(claude.env, /TAHOMA_DEFAULT_SANDBOX='machine'/);
  const devImg = claude.env.match(/TAHOMA_DEFAULT_IMAGE='(dev-\w+)'/)?.[1];
  assert.ok(devImg, claude.env);
  assert.doesNotMatch(claude.output + claude.env, /private@example/);

  // Env-var form switches to ACP CLI (agy) while reusing the same machine name.
  const agy = runNoTty([], { TAHOMA_SETUP_HOST_AGENT: 'agy', TAHOMA_SETUP_ALLOW_HOST_ACCESS: '1' });
  assert.equal(agy.status, 0, agy.output);
  assert.match(agy.env, /TAHOMA_DEFAULT_HARNESS='acp'/);
  assert.match(agy.env, /TAHOMA_DEFAULT_ACP_COMMAND='agy acp'/);
  assert.ok(agy.env.includes(`TAHOMA_DEFAULT_IMAGE='${devImg}'`));

  // Switching away to Docker clears the old dev-machine image and ACP command.
  const docker = runNoTty(['--skip-validate'], {
    TAHOMA_DEFAULT_SANDBOX: 'docker',
    TAHOMA_DEFAULT_HARNESS: 'claude',
    ANTHROPIC_API_KEY: 'fake-key',
  });
  assert.equal(docker.status, 0, docker.output);
  assert.match(docker.env, /TAHOMA_DEFAULT_SANDBOX='docker'/);
  assert.match(docker.env, /TAHOMA_DEFAULT_IMAGE='tahoma-base:latest'/);
  assert.doesNotMatch(docker.env, /TAHOMA_DEFAULT_ACP_COMMAND/);
  assert.doesNotMatch(docker.env, new RegExp(devImg));
});

test('setup.sh rejects unauthenticated claude CLI and outdated Go/Node prereqs before starting', t => {
  const cwd = mkdtempSync(join(tmpdir(), 'tahoma-prereqs-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  for (const file of ['setup.sh', 'compose.yaml', 'Dockerfile.compose', 'go.mod', 'mise.toml']) {
    copyFileSync(new URL('../../' + file, import.meta.url), join(cwd, file));
  }
  writeFileSync(join(cwd, 'docker'), '#!/bin/sh\nexit 0\n', { mode: 0o755 });
  writeFileSync(join(cwd, 'claude'), '#!/bin/sh\necho \'{"loggedIn":false}\'\n', { mode: 0o755 });

  // Unauthenticated claude fails when validation is enabled.
  const unauth = spawnSync('bash', ['setup.sh', '--non-interactive', '--no-start', '--host-agent', 'claude', '--allow-host-access'], {
    cwd,
    env: { PATH: cwd + ':/usr/bin:/bin', HOME: cwd },
    encoding: 'utf8',
    timeout: 10000,
  });
  assert.equal(unauth.status, 1);
  assert.match(unauth.stderr, /not signed in to claude\.ai/);

  // Make claude signed in, but provide an outdated Go binary without --no-start.
  writeFileSync(join(cwd, 'claude'), '#!/bin/sh\necho \'{"loggedIn":true,"authMethod":"claude.ai"}\'\n', { mode: 0o755 });
  writeFileSync(join(cwd, 'go'), '#!/bin/sh\necho "go version go1.25.1 linux/amd64"\n', { mode: 0o755 });
  const oldGo = spawnSync('bash', ['setup.sh', '--non-interactive', '--host-agent', 'claude', '--allow-host-access'], {
    cwd,
    env: { PATH: cwd + ':/usr/bin:/bin', HOME: cwd },
    encoding: 'utf8',
    timeout: 10000,
  });
  assert.equal(oldGo.status, 1);
  assert.match(oldGo.stderr, /Go 1\.26\.12\+ is required/);

  // Upgrade Go stub, provide outdated Node + npm without claude-agent-acp on PATH.
  writeFileSync(join(cwd, 'go'), '#!/bin/sh\necho "go version go1.26.12 linux/amd64"\n', { mode: 0o755 });
  writeFileSync(join(cwd, 'node'), '#!/bin/sh\necho "v20.10.0"\n', { mode: 0o755 });
  writeFileSync(join(cwd, 'npm'), '#!/bin/sh\necho "10.0.0"\n', { mode: 0o755 });
  const oldNode = spawnSync('bash', ['setup.sh', '--non-interactive', '--host-agent', 'claude', '--allow-host-access'], {
    cwd,
    env: { PATH: cwd + ':/usr/bin:/bin', HOME: cwd },
    encoding: 'utf8',
    timeout: 10000,
  });
  assert.equal(oldNode.status, 1);
  assert.match(oldNode.stderr, /Node 22\+ is required/);
});

test('tahoma-onboarding skill is mirrored between .agents/skills and .claude/skills', () => {
  const agentsSkill = readFileSync(new URL('../../.agents/skills/tahoma-onboarding/SKILL.md', import.meta.url), 'utf8');
  const claudeSkill = readFileSync(new URL('../../.claude/skills/tahoma-onboarding/SKILL.md', import.meta.url), 'utf8');
  assert.equal(agentsSkill, claudeSkill);
  assert.match(agentsSkill, /^---\nname: tahoma-onboarding\ndescription: /);
  assert.match(agentsSkill, /\.\/setup\.sh --check-json/);
  assert.match(agentsSkill, /--allow-host-access/);
});

test('setup.sh --check-json handles failing tool shims without aborting under pipefail', t => {
  const cwd = mkdtempSync(join(tmpdir(), 'tahoma-shims-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  for (const file of ['setup.sh', 'compose.yaml', 'Dockerfile.compose', 'go.mod', 'mise.toml']) {
    copyFileSync(new URL('../../' + file, import.meta.url), join(cwd, file));
  }
  const shimBin = join(cwd, 'bin');
  mkdirSync(shimBin, { recursive: true });
  for (const tool of ['go', 'node', 'npm', 'just', 'mise']) {
    writeFileSync(join(shimBin, tool), '#!/bin/sh\necho "mise ERROR: version not installed" >&2\nexit 1\n', { mode: 0o755 });
  }
  const env = { PATH: shimBin + ':/usr/bin:/bin', HOME: cwd };

  const jsonRes = spawnSync('bash', ['setup.sh', '--check-json'], { cwd, env, encoding: 'utf8', timeout: 10000 });
  assert.equal(jsonRes.status, 0, jsonRes.stderr);
  const report = JSON.parse(jsonRes.stdout);
  assert.equal(report.tools.go.installed, true);
  assert.equal(report.tools.go.version, null);
  assert.equal(report.tools.go.meets_requirement, false);
  assert.equal(report.tools.node.installed, true);
  assert.equal(report.tools.node.version, null);
  assert.equal(report.tools.node.major, null);
  assert.equal(report.tools.node.meets_requirement, false);

  const humanRes = spawnSync('bash', ['setup.sh', '--check'], { cwd, env, encoding: 'utf8', timeout: 10000 });
  assert.equal(humanRes.status, 0, humanRes.stderr);
  assert.match(humanRes.stdout, /Go:\s+UNUSABLE/);
  assert.match(humanRes.stdout, /Node \/ npm:\s+UNUSABLE/);

  // A failing Go shim must also be rejected when starting host-agent mode.
  writeFileSync(join(shimBin, 'docker'), '#!/bin/sh\nexit 0\n', { mode: 0o755 });
  writeFileSync(join(shimBin, 'claude'), '#!/bin/sh\necho \'{"loggedIn":true,"authMethod":"claude.ai"}\'\n', { mode: 0o755 });
  const startRes = spawnSync('bash', ['setup.sh', '--non-interactive', '--host-agent', 'claude', '--allow-host-access'], {
    cwd,
    env,
    encoding: 'utf8',
    timeout: 10000,
  });
  assert.equal(startRes.status, 1);
  assert.match(startRes.stderr, /Go 1\.26\.12\+ is required/);
});

test('switching from paired or unpaired machine .env to Docker resets machine image, ACP harness, and pairing status', t => {
  const cwd = mkdtempSync(join(tmpdir(), 'tahoma-switch-docker-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  for (const file of ['setup.sh', 'compose.yaml', 'Dockerfile.compose', 'go.mod', 'mise.toml']) {
    copyFileSync(new URL('../../' + file, import.meta.url), join(cwd, file));
  }
  for (const cli of ['docker', 'gemini']) {
    writeFileSync(join(cwd, cli), '#!/bin/sh\nexit 0\n', { mode: 0o755 });
  }
  const runNoTty = (args, extraEnv = {}) => {
    const r = spawnSync('bash', ['setup.sh', ...args], {
      cwd,
      env: { PATH: cwd + ':/usr/bin:/bin', HOME: cwd, ...extraEnv },
      encoding: 'utf8',
      timeout: 10000,
    });
    const file = join(cwd, '.env');
    return { status: r.status, stdout: r.stdout, output: r.stdout + r.stderr, env: existsSync(file) ? readFileSync(file, 'utf8') : '' };
  };

  // 1. Paired host-agent with ACP harness (gemini), then switch to Docker with only TAHOMA_DEFAULT_SANDBOX=docker + key.
  const gem = runNoTty(['--non-interactive', '--no-start', '--host-agent', 'gemini', '--allow-host-access'], {
    TAHOMA_LOCAL_SAGEOX_LOGIN: 'true',
  });
  assert.equal(gem.status, 0, gem.output);
  assert.match(gem.env, /TAHOMA_DEFAULT_HARNESS='acp'/);
  assert.match(gem.env, /TAHOMA_DEFAULT_ACP_COMMAND='gemini --acp'/);
  assert.match(gem.env, /TAHOMA_LOCAL_SAGEOX_LOGIN='true'/);

  const checkPaired = JSON.parse(runNoTty(['--check-json']).stdout);
  assert.equal(checkPaired.state.dev_machine_paired, true);

  const dockerFromPaired = runNoTty(['--non-interactive', '--no-start', '--skip-validate'], {
    TAHOMA_DEFAULT_SANDBOX: 'docker',
    ANTHROPIC_API_KEY: 'fake-anthropic-key',
  });
  assert.equal(dockerFromPaired.status, 0, dockerFromPaired.output);
  assert.match(dockerFromPaired.env, /TAHOMA_DEFAULT_SANDBOX='docker'/);
  assert.match(dockerFromPaired.env, /TAHOMA_DEFAULT_HARNESS='claude'/);
  assert.match(dockerFromPaired.env, /TAHOMA_DEFAULT_IMAGE='tahoma-base:latest'/);
  assert.doesNotMatch(dockerFromPaired.env, /TAHOMA_DEFAULT_ACP_COMMAND/);
  assert.doesNotMatch(dockerFromPaired.env, /TAHOMA_LOCAL_SAGEOX_LOGIN/);
  assert.doesNotMatch(dockerFromPaired.env, /dev-/);

  // Even though data/dev-machine/name still exists on disk, preflight must report dev_machine_paired=false once switched to Docker.
  const checkAfterDocker = JSON.parse(runNoTty(['--check-json']).stdout);
  assert.equal(checkAfterDocker.state.dev_machine_paired, false);

  // 2. Copied/unpaired .env with no data/dev-machine/name switching to Docker must also clear the inherited dev-* image and ACP harness.
  rmSync(join(cwd, 'data'), { recursive: true, force: true });
  writeFileSync(join(cwd, '.env'), [
    "TAHOMA_DEFAULT_SANDBOX='machine'",
    "TAHOMA_DEFAULT_IMAGE='dev-copied12345678'",
    "TAHOMA_DEFAULT_HARNESS='acp'",
    "TAHOMA_DEFAULT_ACP_COMMAND='gemini --acp'",
    "TAHOMA_DEV_USER='dev@localhost'",
  ].join('\n') + '\n', { mode: 0o600 });

  const checkUnpaired = JSON.parse(runNoTty(['--check-json']).stdout);
  assert.equal(checkUnpaired.state.dev_machine_paired, false);

  const dockerFromUnpaired = runNoTty(['--non-interactive', '--no-start', '--skip-validate'], {
    TAHOMA_DEFAULT_SANDBOX: 'docker',
    CODEX_API_KEY: 'fake-codex-key',
  });
  assert.equal(dockerFromUnpaired.status, 0, dockerFromUnpaired.output);
  assert.match(dockerFromUnpaired.env, /TAHOMA_DEFAULT_SANDBOX='docker'/);
  assert.match(dockerFromUnpaired.env, /TAHOMA_DEFAULT_HARNESS='codex'/);
  assert.match(dockerFromUnpaired.env, /TAHOMA_DEFAULT_IMAGE='tahoma-base:latest'/);
  assert.doesNotMatch(dockerFromUnpaired.env, /TAHOMA_DEFAULT_ACP_COMMAND/);
  assert.doesNotMatch(dockerFromUnpaired.env, /dev-copied12345678/);
});

test('dev-machine puts coworker work root outside the repo and strips host SageOx env vars', t => {
  const cwd = mkdtempSync(join(tmpdir(), 'tahoma-machine-repo-'));
  const home = mkdtempSync(join(tmpdir(), 'tahoma-machine-home-'));
  t.after(() => {
    rmSync(cwd, { recursive: true, force: true });
    rmSync(home, { recursive: true, force: true });
  });
  const dir = join(cwd, 'data', 'dev-machine');
  mkdirSync(dir, { recursive: true });
  writeFileSync(join(dir, 'name'), 'dev-isolated\n');
  const envLog = join(home, 'daemon-env.txt');
  writeFileSync(join(cwd, 'docker'), `#!/bin/sh
case "$*" in
  "compose ps -q tahoma") echo container-123 ;;
  "compose port tahoma 8080") echo 127.0.0.1:8080 ;;
  "compose exec -T tahoma sh -ec"*) echo claude ;;
  "compose exec -T tahoma tahoma-entrypoint.sh add-machine dev-isolated")
    echo "TAHOMA_URL=http://127.0.0.1:8080 TAHOMA_MACHINE_TOKEN=tok-abc tahoma machine" ;;
  *) echo "unexpected docker args: $*" >&2; exit 1 ;;
esac
`, { mode: 0o755 });
  writeFileSync(join(cwd, 'claude-agent-acp'), '#!/bin/sh\nexit 0\n', { mode: 0o755 });
  writeFileSync(join(cwd, 'node'), '#!/bin/sh\nif [ "$1" = "-v" ]; then echo "v22.23.5"; exit 0; fi\nexit 0\n', { mode: 0o755 });
  writeFileSync(join(cwd, 'npm'), '#!/bin/sh\necho "10.9.0"\n', { mode: 0o755 });
  writeFileSync(join(cwd, 'go'), `#!/bin/sh
if [ "$1" = "version" ]; then echo "go version go1.26.12 linux/amd64"; exit 0; fi
out=""
while [ "$#" -gt 0 ]; do
  if [ "$1" = "-o" ]; then out="$2"; shift 2; continue; fi
  shift
done
cat <<'SH' > "$out"
#!/bin/sh
{
  printf 'ROOT=%s\\n' "\${TAHOMA_MACHINE_ROOT:-}"
  printf 'SAGEOX_TOKEN=%s\\n' "\${SAGEOX_TOKEN:-}"
  printf 'OX_TOKEN=%s\\n' "\${OX_TOKEN:-}"
  printf 'SAGEOX_AGENT_ID=%s\\n' "\${SAGEOX_AGENT_ID:-}"
  printf 'OX_USER_CONFIG=%s\\n' "\${OX_USER_CONFIG:-}"
  printf 'OX_SESSION_RECORDING=%s\\n' "\${OX_SESSION_RECORDING:-}"
} > ${JSON.stringify(envLog)}
sleep 30
SH
chmod 755 "$out"
`, { mode: 0o755 });

  const script = new URL('../dev-machine.sh', import.meta.url);
  const r = spawnSync('bash', [fileURLToPath(script), 'start'], {
    cwd,
    env: {
      PATH: cwd + ':/usr/bin:/bin',
      HOME: home,
      SAGEOX_TOKEN: 'oxt_host_leak',
      OX_TOKEN: 'oxt_host_alt',
      SAGEOX_AGENT_ID: 'OxHost1',
      OX_USER_CONFIG: '/tmp/host-ox.yaml',
      OX_SESSION_RECORDING: 'auto',
    },
    encoding: 'utf8',
    timeout: 10000,
  });
  t.after(() => {
    spawnSync('bash', [fileURLToPath(script), 'stop'], {
      cwd,
      env: { PATH: cwd + ':/usr/bin:/bin', HOME: home },
      encoding: 'utf8',
    });
  });
  assert.equal(r.status, 0, r.stderr + r.stdout);
  const recorded = readFileSync(envLog, 'utf8');
  const expectedRoot = join(home, 'tahoma-machine', 'dev-isolated');
  assert.match(recorded, new RegExp(`^ROOT=${expectedRoot.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')}$`, 'm'));
  assert.ok(!expectedRoot.startsWith(cwd), 'work root must live outside the repo checkout');
  assert.match(recorded, /^SAGEOX_TOKEN=$/m);
  assert.match(recorded, /^OX_TOKEN=$/m);
  assert.match(recorded, /^SAGEOX_AGENT_ID=$/m);
  assert.match(recorded, /^OX_USER_CONFIG=$/m);
  assert.match(recorded, /^OX_SESSION_RECORDING=$/m);
});

test('setup skips SageOx for a CLI alone and defaults login sharing to off', t => {
  const cwd = mkdtempSync(join(tmpdir(), 'tahoma-setup-ox-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  for (const file of ['setup.sh', 'compose.yaml', 'Dockerfile.compose']) {
    copyFileSync(new URL('../../' + file, import.meta.url), join(cwd, file));
  }
  for (const cli of ['docker', 'claude', 'claude-agent-acp', 'ox']) {
    writeFileSync(join(cwd, cli), `#!/bin/sh
case "$0" in
  */claude) echo '{"loggedIn":true,"authMethod":"claude.ai"}' ;;
esac
`, { mode: 0o755 });
  }
  const run = (answers, flags = [], extraEnv = {}) => {
    const r = spawnSync('python3', ['-c', `
import os, pty, sys
master, slave = pty.openpty()
os.write(master, sys.stdin.buffer.read())
os.set_inheritable(master, True)
os.dup2(slave, 0)
os.execvp('bash', ['bash', 'setup.sh', '--no-start', '--skip-validate', *sys.argv[1:]])
`, ...flags], { cwd, env: { PATH: cwd + ':/usr/bin:/bin', HOME: cwd, ...extraEnv }, input: answers, encoding: 'utf8', timeout: 10000 });
    const file = join(cwd, '.env');
    return { status: r.status, output: r.stdout + r.stderr, env: existsSync(file) ? readFileSync(file, 'utf8') : '' };
  };

  const unlinked = run('\ny\n');
  assert.equal(unlinked.status, 0, unlinked.output);
  assert.doesNotMatch(unlinked.output, /Share your local SageOx login/);
  assert.doesNotMatch(unlinked.env, /TAHOMA_LOCAL_SAGEOX_LOGIN/);

  // Default answer to local SageOx prompt is no (isolated).
  mkdirSync(join(cwd, '.config/sageox'), { recursive: true });
  writeFileSync(join(cwd, '.config/sageox/auth.json'), '{}');
  const off = run('\ny\n\n', ['--reconfigure']);
  assert.equal(off.status, 0, off.output);
  assert.match(off.output, /Share your local SageOx login with local coworkers\? \[y\/N\]/);
  assert.doesNotMatch(off.env, /TAHOMA_LOCAL_SAGEOX_LOGIN/);

  // Explicit opt-in saves TAHOMA_LOCAL_SAGEOX_LOGIN='true'.
  const on = run('\ny\ny\n', ['--reconfigure']);
  assert.equal(on.status, 0, on.output);
  assert.match(on.env, /TAHOMA_LOCAL_SAGEOX_LOGIN='true'/);

  // Reconfiguring back to no clears TAHOMA_LOCAL_SAGEOX_LOGIN.
  const offAgain = run('\ny\nn\n', ['--reconfigure']);
  assert.equal(offAgain.status, 0, offAgain.output);
  assert.match(offAgain.output, /Share your local SageOx login with local coworkers\? \[Y\/n\]/);
  assert.doesNotMatch(offAgain.env, /TAHOMA_LOCAL_SAGEOX_LOGIN/);

  // Invalid non-interactive value is rejected.
  const bad = run('', ['--non-interactive'], { TAHOMA_LOCAL_SAGEOX_LOGIN: 'maybe' });
  assert.notEqual(bad.status, 0);
  assert.match(bad.output, /TAHOMA_LOCAL_SAGEOX_LOGIN/);
});

test('dev-machine shares host SageOx login when TAHOMA_LOCAL_SAGEOX_LOGIN=true', t => {
  const cwd = mkdtempSync(join(tmpdir(), 'tahoma-machine-ox-repo-'));
  const home = mkdtempSync(join(tmpdir(), 'tahoma-machine-ox-home-'));
  t.after(() => {
    rmSync(cwd, { recursive: true, force: true });
    rmSync(home, { recursive: true, force: true });
  });
  const dir = join(cwd, 'data', 'dev-machine');
  mkdirSync(dir, { recursive: true });
  writeFileSync(join(dir, 'name'), 'dev-shared\n');
  const envLog = join(home, 'daemon-env.txt');
  writeFileSync(join(cwd, 'docker'), `#!/bin/sh
case "$*" in
  "compose ps -q tahoma") echo container-456 ;;
  "compose port tahoma 8080") echo 127.0.0.1:8080 ;;
  "compose exec -T tahoma sh -ec"*) echo "claude true" ;;
  "compose exec -T tahoma tahoma-entrypoint.sh add-machine dev-shared")
    echo "TAHOMA_URL=http://127.0.0.1:8080 TAHOMA_MACHINE_TOKEN=tok-xyz tahoma machine" ;;
  *) echo "unexpected docker args: $*" >&2; exit 1 ;;
esac
`, { mode: 0o755 });
  writeFileSync(join(cwd, 'claude-agent-acp'), '#!/bin/sh\nexit 0\n', { mode: 0o755 });
  writeFileSync(join(cwd, 'node'), '#!/bin/sh\nif [ "$1" = "-v" ]; then echo "v22.23.5"; exit 0; fi\nexit 0\n', { mode: 0o755 });
  writeFileSync(join(cwd, 'npm'), '#!/bin/sh\necho "10.9.0"\n', { mode: 0o755 });
  writeFileSync(join(cwd, 'go'), `#!/bin/sh
if [ "$1" = "version" ]; then echo "go version go1.26.12 linux/amd64"; exit 0; fi
out=""
while [ "$#" -gt 0 ]; do
  if [ "$1" = "-o" ]; then out="$2"; shift 2; continue; fi
  shift
done
cat <<'SH' > "$out"
#!/bin/sh
{
  printf 'ROOT=%s\\n' "\${TAHOMA_MACHINE_ROOT:-}"
  printf 'LOCAL_SAGEOX=%s\\n' "\${TAHOMA_LOCAL_SAGEOX_LOGIN:-}"
  printf 'SAGEOX_TOKEN=%s\\n' "\${SAGEOX_TOKEN:-}"
} > ${JSON.stringify(envLog)}
sleep 30
SH
chmod 755 "$out"
`, { mode: 0o755 });

  const script = new URL('../dev-machine.sh', import.meta.url);
  const r = spawnSync('bash', [fileURLToPath(script), 'start'], {
    cwd,
    env: {
      PATH: cwd + ':/usr/bin:/bin',
      HOME: home,
      SAGEOX_TOKEN: 'oxt_host_opted_in',
    },
    encoding: 'utf8',
    timeout: 10000,
  });
  t.after(() => {
    spawnSync('bash', [fileURLToPath(script), 'stop'], {
      cwd,
      env: { PATH: cwd + ':/usr/bin:/bin', HOME: home },
      encoding: 'utf8',
    });
  });
  assert.equal(r.status, 0, r.stderr + r.stdout);
  const recorded = readFileSync(envLog, 'utf8');
  const expectedRoot = join(home, 'tahoma-machine', 'dev-shared');
  assert.match(recorded, new RegExp(`^ROOT=${expectedRoot.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')}$`, 'm'));
  assert.match(recorded, /^LOCAL_SAGEOX=true$/m);
  assert.match(recorded, /^SAGEOX_TOKEN=oxt_host_opted_in$/m);
});

test('dev-machine migrates existing data/dev-machine/work and repairs git worktrees', t => {
  const cwd = mkdtempSync(join(tmpdir(), 'tahoma-machine-mig-repo-'));
  const home = mkdtempSync(join(tmpdir(), 'tahoma-machine-mig-home-'));
  t.after(() => {
    rmSync(cwd, { recursive: true, force: true });
    rmSync(home, { recursive: true, force: true });
  });
  const dir = join(cwd, 'data', 'dev-machine');
  const legacyWork = join(dir, 'work');
  const repoDir = join(legacyWork, 'cw1', 'repos', 'app');
  const wtDir = join(legacyWork, 'cw1', 'conv', '1', 'app');
  mkdirSync(repoDir, { recursive: true });
  mkdirSync(join(legacyWork, 'cw1', 'conv', '1'), { recursive: true });
  writeFileSync(join(dir, 'name'), 'dev-migrate\n');
  writeFileSync(join(legacyWork, 'cw1', 'notes.txt'), 'unpushed notes\n');

  const gitEnv = { ...process.env, GIT_AUTHOR_NAME: 'test', GIT_AUTHOR_EMAIL: 't@example.com', GIT_COMMITTER_NAME: 'test', GIT_COMMITTER_EMAIL: 't@example.com' };
  assert.equal(spawnSync('git', ['-C', repoDir, 'init', '-q'], { env: gitEnv }).status, 0);
  writeFileSync(join(repoDir, 'README.md'), 'hello\n');
  assert.equal(spawnSync('git', ['-C', repoDir, 'add', 'README.md'], { env: gitEnv }).status, 0);
  assert.equal(spawnSync('git', ['-C', repoDir, 'commit', '-qm', 'init'], { env: gitEnv }).status, 0);
  assert.equal(spawnSync('git', ['-C', repoDir, 'worktree', 'add', '-q', '-b', 'tahoma/conv-1', wtDir], { env: gitEnv }).status, 0);
  writeFileSync(join(wtDir, 'dirty.txt'), 'keep me\n');

  writeFileSync(join(cwd, 'docker'), `#!/bin/sh
case "$*" in
  "compose ps -q tahoma") echo container-mig ;;
  "compose port tahoma 8080") echo 127.0.0.1:8080 ;;
  "compose exec -T tahoma sh -ec"*) echo claude ;;
  "compose exec -T tahoma tahoma-entrypoint.sh add-machine dev-migrate")
    echo "TAHOMA_URL=http://127.0.0.1:8080 TAHOMA_MACHINE_TOKEN=tok-mig tahoma machine" ;;
  *) echo "unexpected docker args: $*" >&2; exit 1 ;;
esac
`, { mode: 0o755 });
  writeFileSync(join(cwd, 'claude-agent-acp'), '#!/bin/sh\nexit 0\n', { mode: 0o755 });
  writeFileSync(join(cwd, 'node'), '#!/bin/sh\nif [ "$1" = "-v" ]; then echo "v22.23.5"; exit 0; fi\nexit 0\n', { mode: 0o755 });
  writeFileSync(join(cwd, 'npm'), '#!/bin/sh\necho "10.9.0"\n', { mode: 0o755 });
  writeFileSync(join(cwd, 'go'), `#!/bin/sh
if [ "$1" = "version" ]; then echo "go version go1.26.12 linux/amd64"; exit 0; fi
out=""
while [ "$#" -gt 0 ]; do
  if [ "$1" = "-o" ]; then out="$2"; shift 2; continue; fi
  shift
done
printf '#!/bin/sh\\nsleep 30\\n' > "$out"
chmod 755 "$out"
`, { mode: 0o755 });

  const script = fileURLToPath(new URL('../dev-machine.sh', import.meta.url));
  const r = spawnSync('bash', [script, 'start'], {
    cwd,
    env: { PATH: cwd + ':/usr/bin:/bin:/opt/homebrew/bin:/usr/local/bin', HOME: home },
    encoding: 'utf8',
    timeout: 10000,
  });
  t.after(() => {
    spawnSync('bash', [script, 'stop'], {
      cwd,
      env: { PATH: cwd + ':/usr/bin:/bin', HOME: home },
      encoding: 'utf8',
    });
  });
  assert.equal(r.status, 0, r.stderr + r.stdout);
  assert.match(r.stdout, /Migrated existing local machine work/);
  assert.equal(existsSync(legacyWork), false, 'legacy data/dev-machine/work should be moved');

  const newRoot = join(home, 'tahoma-machine', 'dev-migrate');
  assert.equal(readFileSync(join(newRoot, 'cw1', 'notes.txt'), 'utf8'), 'unpushed notes\n');
  const movedWt = join(newRoot, 'cw1', 'conv', '1', 'app');
  assert.equal(readFileSync(join(movedWt, 'dirty.txt'), 'utf8'), 'keep me\n');
  const wtStatus = spawnSync('git', ['-C', movedWt, 'status', '--short'], { encoding: 'utf8' });
  assert.equal(wtStatus.status, 0, wtStatus.stderr);
  assert.match(wtStatus.stdout, /\?\? dirty\.txt/);
});

test('dev-machine refuses to overwrite when both legacy work and new root are non-empty', t => {
  const cwd = mkdtempSync(join(tmpdir(), 'tahoma-machine-both-repo-'));
  const home = mkdtempSync(join(tmpdir(), 'tahoma-machine-both-home-'));
  t.after(() => {
    rmSync(cwd, { recursive: true, force: true });
    rmSync(home, { recursive: true, force: true });
  });
  const dir = join(cwd, 'data', 'dev-machine');
  const legacyWork = join(dir, 'work');
  const newRoot = join(home, 'tahoma-machine', 'dev-both');
  mkdirSync(join(legacyWork, 'cw-old'), { recursive: true });
  mkdirSync(join(newRoot, 'cw-new'), { recursive: true });
  writeFileSync(join(dir, 'name'), 'dev-both\n');
  writeFileSync(join(legacyWork, 'cw-old', 'a.txt'), 'old\n');
  writeFileSync(join(newRoot, 'cw-new', 'b.txt'), 'new\n');

  writeFileSync(join(cwd, 'docker'), `#!/bin/sh
case "$*" in
  "compose ps -q tahoma") echo container-both ;;
  "compose port tahoma 8080") echo 127.0.0.1:8080 ;;
  "compose exec -T tahoma sh -ec"*) echo claude ;;
  "compose exec -T tahoma tahoma-entrypoint.sh add-machine dev-both")
    echo "TAHOMA_URL=http://127.0.0.1:8080 TAHOMA_MACHINE_TOKEN=tok-both tahoma machine" ;;
  *) echo "unexpected docker args: $*" >&2; exit 1 ;;
esac
`, { mode: 0o755 });
  writeFileSync(join(cwd, 'claude-agent-acp'), '#!/bin/sh\nexit 0\n', { mode: 0o755 });
  writeFileSync(join(cwd, 'node'), '#!/bin/sh\nif [ "$1" = "-v" ]; then echo "v22.23.5"; exit 0; fi\nexit 0\n', { mode: 0o755 });
  writeFileSync(join(cwd, 'npm'), '#!/bin/sh\necho "10.9.0"\n', { mode: 0o755 });
  writeFileSync(join(cwd, 'go'), `#!/bin/sh
if [ "$1" = "version" ]; then echo "go version go1.26.12 linux/amd64"; exit 0; fi
out=""
while [ "$#" -gt 0 ]; do
  if [ "$1" = "-o" ]; then out="$2"; shift 2; continue; fi
  shift
done
printf '#!/bin/sh\\nsleep 30\\n' > "$out"
chmod 755 "$out"
`, { mode: 0o755 });

  const script = fileURLToPath(new URL('../dev-machine.sh', import.meta.url));
  const r = spawnSync('bash', [script, 'start'], {
    cwd,
    env: { PATH: cwd + ':/usr/bin:/bin', HOME: home },
    encoding: 'utf8',
    timeout: 10000,
  });
  assert.notEqual(r.status, 0);
  assert.match(r.stderr, /local machine work exists in both/);
  assert.match(r.stderr, /TAHOMA_MACHINE_ROOT/);
  assert.equal(readFileSync(join(legacyWork, 'cw-old', 'a.txt'), 'utf8'), 'old\n');
  assert.equal(readFileSync(join(newRoot, 'cw-new', 'b.txt'), 'utf8'), 'new\n');
});

test('reconfiguring from a machine .env without data/dev-machine resets sandbox and image for Docker', t => {
  const cwd = mkdtempSync(join(tmpdir(), 'tahoma-setup-reconf-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  for (const file of ['setup.sh', 'compose.yaml', 'Dockerfile.compose']) {
    copyFileSync(new URL('../../' + file, import.meta.url), join(cwd, file));
  }
  writeFileSync(join(cwd, 'docker'), '#!/bin/sh\nexit 0\n', { mode: 0o755 });
  writeFileSync(join(cwd, '.env'), [
    "TAHOMA_DEFAULT_HARNESS='acp'",
    "TAHOMA_DEFAULT_ACP_COMMAND='agy acp'",
    "TAHOMA_DEFAULT_SANDBOX='machine'",
    "TAHOMA_DEFAULT_IMAGE='dev-98583460a021cf5a'",
  ].join('\n') + '\n');
  const run = (answers, flags, env = {}) => {
    // bash's `read -rs` uses TCSAFLUSH on macOS, discarding unread PTY input, so feed one
    // line at a time once the prompt stops writing.
    const r = spawnSync('python3', ['-c', `
import os, pty, select, subprocess, sys
lines = sys.stdin.buffer.read().splitlines(keepends=True)
master, slave = pty.openpty()
proc = subprocess.Popen(['bash', 'setup.sh', '--no-start', '--skip-validate', *sys.argv[1:]],
    stdin=slave, stdout=slave, stderr=slave, close_fds=True)
os.close(slave)
out = bytearray()
idx = 0
while True:
    r, _, _ = select.select([master], [], [], 0.05)
    if r:
        try:
            chunk = os.read(master, 4096)
        except OSError:
            break
        if not chunk:
            break
        out.extend(chunk)
    elif proc.poll() is not None:
        break
    elif idx < len(lines):
        os.write(master, lines[idx])
        idx += 1
os.close(master)
sys.stdout.buffer.write(out)
sys.exit(proc.wait())
`, ...flags], { cwd, env: { PATH: cwd + ':/usr/bin:/bin', HOME: cwd, ...env }, input: answers, encoding: 'utf8', timeout: 10000 });
    return { status: r.status, output: r.stdout + r.stderr, env: readFileSync(join(cwd, '.env'), 'utf8') };
  };
  const docker = run('token\nfake-oauth-token\nn\n1\nn\nn\nn\n', ['--reconfigure']);
  assert.equal(docker.status, 0, docker.output);
  assert.match(docker.env, /TAHOMA_DEFAULT_SANDBOX='docker'/);
  assert.match(docker.env, /TAHOMA_DEFAULT_IMAGE='tahoma-base:latest'/);
  assert.doesNotMatch(docker.env, /dev-98583460a021cf5a/);
  assert.doesNotMatch(docker.env, /TAHOMA_DEFAULT_ACP_COMMAND/);
  // Also verify choosing option 4 ("Explore without a model") from a stale machine .env clears image & ACP command.
  writeFileSync(join(cwd, '.env'), [
    "TAHOMA_DEFAULT_HARNESS='acp'",
    "TAHOMA_DEFAULT_ACP_COMMAND='agy acp'",
    "TAHOMA_DEFAULT_SANDBOX='machine'",
    "TAHOMA_DEFAULT_IMAGE='dev-98583460a021cf5a'",
  ].join('\n') + '\n');
  const demo = run('4\nn\n1\nn\nn\nn\n', ['--reconfigure']);
  assert.equal(demo.status, 0, demo.output);
  assert.match(demo.env, /TAHOMA_DEFAULT_SANDBOX='local'/);
  assert.doesNotMatch(demo.env, /TAHOMA_DEFAULT_IMAGE/);
  assert.doesNotMatch(demo.env, /TAHOMA_DEFAULT_ACP_COMMAND/);
});

test('non-interactive Docker setup covers all supported harnesses', t => {
  const cwd = mkdtempSync(join(tmpdir(), 'tahoma-setup-harnesses-ni-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  for (const file of ['setup.sh', 'compose.yaml', 'Dockerfile.compose']) {
    copyFileSync(new URL('../../' + file, import.meta.url), join(cwd, file));
  }
  writeFileSync(join(cwd, 'docker'), '#!/bin/sh\nexit 0\n', { mode: 0o755 });
  const runCase = (env) => {
    const file = join(cwd, '.env');
    rmSync(file, { force: true });
    const r = spawnSync('bash', ['setup.sh', '--no-start', '--skip-validate', '--non-interactive'], {
      cwd,
      env: { PATH: cwd + ':/usr/bin:/bin', HOME: cwd, ...env },
      encoding: 'utf8',
      timeout: 10000,
    });
    return { status: r.status, output: r.stdout + r.stderr, env: existsSync(file) ? readFileSync(file, 'utf8') : '' };
  };
  const cases = [
    {
      name: 'claude (API key)',
      env: { ANTHROPIC_API_KEY: 'sk-ant-test' },
      wantHarness: 'claude',
      wantSandboxEnv: 'ANTHROPIC_API_KEY',
    },
    {
      name: 'claude (OAuth token)',
      env: { CLAUDE_CODE_OAUTH_TOKEN: 'oauth-test' },
      wantHarness: 'claude',
      wantSandboxEnv: 'CLAUDE_CODE_OAUTH_TOKEN',
    },
    {
      name: 'codex',
      env: { CODEX_API_KEY: 'sk-codex-test' },
      wantHarness: 'codex',
      wantSandboxEnv: 'CODEX_API_KEY',
    },
    {
      name: 'agy (GEMINI_API_KEY)',
      env: { GEMINI_API_KEY: 'gem-test' },
      wantHarness: 'acp',
      wantACP: 'agy acp',
      wantSandboxEnv: 'GEMINI_API_KEY',
    },
    {
      name: 'gemini CLI (GOOGLE_API_KEY with custom image)',
      env: {
        GOOGLE_API_KEY: 'goog-test',
        TAHOMA_DEFAULT_HARNESS: 'acp',
        TAHOMA_DEFAULT_ACP_COMMAND: 'gemini --acp',
        TAHOMA_DEFAULT_IMAGE: 'custom-gemini:latest',
      },
      wantHarness: 'acp',
      wantACP: 'gemini --acp',
      wantImage: 'custom-gemini:latest',
      wantSandboxEnv: 'GOOGLE_API_KEY',
    },
    {
      name: 'copilot (COPILOT_GITHUB_TOKEN with custom image)',
      env: {
        COPILOT_GITHUB_TOKEN: 'ghu-test',
        TAHOMA_DEFAULT_IMAGE: 'custom-copilot:latest',
      },
      wantHarness: 'acp',
      wantACP: 'copilot --acp',
      wantImage: 'custom-copilot:latest',
      wantSandboxEnv: 'COPILOT_GITHUB_TOKEN',
    },
    {
      name: 'opencode (OPENROUTER_API_KEY)',
      env: { OPENROUTER_API_KEY: 'sk-or-test' },
      wantHarness: 'opencode',
      wantSandboxEnv: 'OPENROUTER_API_KEY',
    },
    {
      name: 'opencode with custom sandbox env persisted to .env',
      env: { TAHOMA_DEFAULT_HARNESS: 'opencode', TAHOMA_SANDBOX_ENV: 'GROQ_API_KEY', GROQ_API_KEY: 'gsk-test' },
      wantHarness: 'opencode',
      wantSandboxEnv: 'GROQ_API_KEY',
      wantExtraEnv: "GROQ_API_KEY='gsk-test'",
    },
  ];
  for (const tc of cases) {
    const res = runCase(tc.env);
    assert.equal(res.status, 0, `${tc.name}: ${res.output}`);
    assert.match(res.env, /TAHOMA_DEFAULT_SANDBOX='docker'/, tc.name);
    assert.match(res.env, new RegExp(`TAHOMA_DEFAULT_IMAGE='${tc.wantImage ?? 'tahoma-base:latest'}'`), tc.name);
    assert.match(res.env, new RegExp(`TAHOMA_DEFAULT_HARNESS='${tc.wantHarness}'`), tc.name);
    assert.match(res.env, new RegExp(`TAHOMA_SANDBOX_ENV='[^']*${tc.wantSandboxEnv}[^']*'`), tc.name);
    if (tc.wantACP) {
      assert.match(res.env, new RegExp(`TAHOMA_DEFAULT_ACP_COMMAND='${tc.wantACP}'`), tc.name);
    } else {
      assert.doesNotMatch(res.env, /TAHOMA_DEFAULT_ACP_COMMAND/, tc.name);
    }
    if (tc.wantExtraEnv) {
      assert.ok(res.env.includes(tc.wantExtraEnv), `${tc.name}: expected ${tc.wantExtraEnv} in .env:\n${res.env}`);
    }
  }

  // Reject Docker configurations that lack the selected agent or usable credential.
  const rejected = [
    {
      name: 'copilot on default tahoma-base:latest',
      env: { COPILOT_GITHUB_TOKEN: 'ghu-test' },
      wantErr: /does not bundle 'copilot'/,
    },
    {
      name: 'gemini --acp on default tahoma-base:latest',
      env: { GOOGLE_API_KEY: 'goog-test', TAHOMA_DEFAULT_HARNESS: 'acp', TAHOMA_DEFAULT_ACP_COMMAND: 'gemini --acp' },
      wantErr: /does not bundle 'gemini'/,
    },
    {
      name: 'GOOGLE_API_KEY alone without explicit harness',
      env: { GOOGLE_API_KEY: 'goog-test' },
      wantErr: /GOOGLE_API_KEY.*GEMINI_API_KEY/,
    },
    {
      name: 'agy acp with only GOOGLE_API_KEY',
      env: { GOOGLE_API_KEY: 'goog-test', TAHOMA_DEFAULT_HARNESS: 'acp', TAHOMA_DEFAULT_ACP_COMMAND: 'agy acp' },
      wantErr: /Antigravity \(agy\) requires GEMINI_API_KEY/,
    },
    {
      name: 'custom TAHOMA_SANDBOX_ENV key without a value',
      env: { TAHOMA_DEFAULT_HARNESS: 'opencode', TAHOMA_SANDBOX_ENV: 'GROQ_API_KEY' },
      wantErr: /set a model credential/,
    },
    {
      name: 'withheld control-plane secret named in TAHOMA_SANDBOX_ENV',
      env: { TAHOMA_DEFAULT_HARNESS: 'opencode', TAHOMA_SANDBOX_ENV: 'TAHOMA_SECRET_KEY', TAHOMA_SECRET_KEY: '0123456789abcdef' },
      wantErr: /set a model credential/,
    },
  ];
  for (const tc of rejected) {
    const res = runCase(tc.env);
    assert.notEqual(res.status, 0, `${tc.name} should fail`);
    assert.match(res.output, tc.wantErr, `${tc.name}: ${res.output}`);
  }

  // External registered machine, local, and Docker deployments with saved dashboard secrets
  // (plus launcher-wrapped ACP commands like `node /usr/local/bin/claude-agent-acp`) stay usable.
  for (const tc of [
    {
      name: 'registered machine agy without GEMINI_API_KEY',
      env: { TAHOMA_DEFAULT_SANDBOX: 'machine', TAHOMA_DEFAULT_IMAGE: 'laptop', TAHOMA_DEFAULT_HARNESS: 'acp', TAHOMA_DEFAULT_ACP_COMMAND: 'agy acp', ANTHROPIC_API_KEY: 'sk-ant-shared' },
      wantACP: 'agy acp',
    },
    {
      name: 'local agy without GEMINI_API_KEY',
      env: { TAHOMA_DEFAULT_SANDBOX: 'local', TAHOMA_DEFAULT_HARNESS: 'acp', TAHOMA_DEFAULT_ACP_COMMAND: 'agy acp', ANTHROPIC_API_KEY: 'sk-ant-shared' },
      wantACP: 'agy acp',
    },
    {
      name: 'docker agy with dashboard-saved Gemini key and shared Anthropic key',
      env: { TAHOMA_DEFAULT_SANDBOX: 'docker', TAHOMA_DEFAULT_HARNESS: 'acp', TAHOMA_DEFAULT_ACP_COMMAND: 'agy acp', ANTHROPIC_API_KEY: 'sk-ant-shared' },
      wantACP: 'agy acp',
    },
    {
      name: 'docker ACP command launched via node on tahoma-base:latest',
      env: { TAHOMA_DEFAULT_SANDBOX: 'docker', TAHOMA_DEFAULT_HARNESS: 'acp', TAHOMA_DEFAULT_ACP_COMMAND: 'node /usr/local/bin/claude-agent-acp', ANTHROPIC_API_KEY: 'sk-ant-shared' },
      wantACP: 'node /usr/local/bin/claude-agent-acp',
    },
  ]) {
    const res = runCase(tc.env);
    assert.equal(res.status, 0, `${tc.name}: ${res.output}`);
    assert.match(res.env, new RegExp(`TAHOMA_DEFAULT_ACP_COMMAND='${tc.wantACP.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')}'`), tc.name);
  }
});

test('interactive Docker setup supports Antigravity (5) and OpenCode (6)', t => {
  const cwd = mkdtempSync(join(tmpdir(), 'tahoma-setup-harnesses-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  for (const file of ['setup.sh', 'compose.yaml', 'Dockerfile.compose']) {
    copyFileSync(new URL('../../' + file, import.meta.url), join(cwd, file));
  }
  writeFileSync(join(cwd, 'docker'), '#!/bin/sh\nexit 0\n', { mode: 0o755 });
  const run = (answers, flags = []) => {
    const r = spawnSync('python3', ['-c', `
import os, pty, select, subprocess, sys
lines = sys.stdin.buffer.read().splitlines(keepends=True)
master, slave = pty.openpty()
proc = subprocess.Popen(['bash', 'setup.sh', '--no-start', '--skip-validate', *sys.argv[1:]],
    stdin=slave, stdout=slave, stderr=slave, close_fds=True)
os.close(slave)
out = bytearray()
idx = 0
while True:
    r, _, _ = select.select([master], [], [], 0.05)
    if r:
        try:
            chunk = os.read(master, 4096)
        except OSError:
            break
        if not chunk:
            break
        out.extend(chunk)
    elif proc.poll() is not None:
        break
    elif idx < len(lines):
        os.write(master, lines[idx])
        idx += 1
os.close(master)
sys.stdout.buffer.write(out)
sys.exit(proc.wait())
`, ...flags], { cwd, env: { PATH: cwd + ':/usr/bin:/bin', HOME: cwd }, input: answers, encoding: 'utf8', timeout: 10000 });
    return { status: r.status, output: r.stdout + r.stderr, env: readFileSync(join(cwd, '.env'), 'utf8') };
  };

  const agy = run('5\ngem-interactive\nn\n1\nn\nn\nn\n');
  assert.equal(agy.status, 0, agy.output);
  assert.match(agy.env, /TAHOMA_DEFAULT_HARNESS='acp'/);
  assert.match(agy.env, /TAHOMA_DEFAULT_ACP_COMMAND='agy acp'/);
  assert.match(agy.env, /TAHOMA_DEFAULT_SANDBOX='docker'/);
  assert.match(agy.env, /TAHOMA_DEFAULT_IMAGE='tahoma-base:latest'/);
  assert.match(agy.env, /GEMINI_API_KEY='gem-interactive'/);
  assert.match(agy.env, /TAHOMA_SANDBOX_ENV='[^']*GEMINI_API_KEY[^']*'/);

  const oc = run('6\n3\nsk-or-interactive\nn\n1\nn\nn\nn\n', ['--reconfigure']);
  assert.equal(oc.status, 0, oc.output);
  assert.match(oc.env, /TAHOMA_DEFAULT_HARNESS='opencode'/);
  assert.doesNotMatch(oc.env, /TAHOMA_DEFAULT_ACP_COMMAND/);
  assert.match(oc.env, /TAHOMA_DEFAULT_SANDBOX='docker'/);
  assert.match(oc.env, /OPENROUTER_API_KEY='sk-or-interactive'/);
  assert.match(oc.env, /TAHOMA_SANDBOX_ENV='[^']*OPENROUTER_API_KEY[^']*'/);
});

test('setup.sh resolves TAHOMA_COMMIT and TAHOMA_VERSION from caller env, .env, or git and prints startup log', t => {
  const cwd = mkdtempSync(join(tmpdir(), 'tahoma-commit-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  for (const file of ['setup.sh', 'compose.yaml', 'Dockerfile.compose']) {
    copyFileSync(new URL('../../' + file, import.meta.url), join(cwd, file));
  }
  mkdirSync(join(cwd, 'scripts'), { recursive: true });
  writeFileSync(join(cwd, 'scripts', 'dev-machine.sh'), '#!/bin/sh\nexit 0\n', { mode: 0o755 });
  copyFileSync(new URL('../../scripts/temporal-ready.sh', import.meta.url), join(cwd, 'scripts', 'temporal-ready.sh'));
  const envLog = join(cwd, 'compose-commit.log');
  writeFileSync(join(cwd, 'docker'), `#!/bin/sh
if [ "$1" = "compose" ] && [ "$2" = "up" ]; then
  c="unset"
  if [ "\${TAHOMA_COMMIT+x}" = "x" ]; then c="set:$TAHOMA_COMMIT"; fi
  v="unset"
  if [ "\${TAHOMA_VERSION+x}" = "x" ]; then v="set:$TAHOMA_VERSION"; fi
  printf '%s|%s\\n' "$c" "$v" >> "${envLog}"
elif [ "$1" = "compose" ] && [ "$2" = "logs" ]; then
  echo 'time=2026-12-22T01:00:00.000Z level=INFO msg="tahoma listening" addr=0.0.0.0:8080 commit=9ab12cd'
fi
exit 0
`, { mode: 0o755 });
  writeFileSync(join(cwd, 'curl'), '#!/bin/sh\nexit 0\n', { mode: 0o755 });
  writeFileSync(join(cwd, 'git'), `#!/bin/sh
if [ "$1" = "rev-parse" ]; then echo 9ab12cd; exit 0; fi
if [ "$1" = "describe" ]; then echo v0.1.0; exit 0; fi
exit 128
`, { mode: 0o755 });

  const baseEnv = {
    PATH: cwd + ':/usr/bin:/bin',
    HOME: cwd,
    TAHOMA_DEFAULT_HARNESS: 'script',
    TAHOMA_DEFAULT_SANDBOX: 'local',
    TAHOMA_SKIP_SANDBOX_IMAGE: '1',
  };

  // 1. No caller env and no .env -> falls back to git commit + exact tag, and prints startup log line.
  const r1 = spawnSync('bash', ['setup.sh', '--non-interactive', '--skip-validate'], { cwd, env: baseEnv, encoding: 'utf8', timeout: 10000 });
  assert.equal(r1.status, 0, r1.stdout + r1.stderr);
  assert.match(r1.stdout, /msg="tahoma listening".*commit=9ab12cd/);

  // 2. .env defines TAHOMA_COMMIT without TAHOMA_VERSION -> honored over git, without attaching HEAD's tag.
  writeFileSync(join(cwd, '.env'), readFileSync(join(cwd, '.env'), 'utf8') + "TAHOMA_COMMIT='from-dotenv'\n", { mode: 0o600 });
  const r2 = spawnSync('bash', ['setup.sh', '--non-interactive', '--skip-validate'], { cwd, env: baseEnv, encoding: 'utf8', timeout: 10000 });
  assert.equal(r2.status, 0, r2.stdout + r2.stderr);
  assert.match(readFileSync(join(cwd, '.env'), 'utf8'), /^TAHOMA_COMMIT='from-dotenv'$/m);

  // 3. .env defines both TAHOMA_COMMIT and TAHOMA_VERSION and git fails -> honors both from .env.
  writeFileSync(join(cwd, '.env'), readFileSync(join(cwd, '.env'), 'utf8') + "TAHOMA_VERSION='v0.2.0'\n", { mode: 0o600 });
  writeFileSync(join(cwd, 'git'), '#!/bin/sh\nexit 128\n', { mode: 0o755 });
  const r3 = spawnSync('bash', ['setup.sh', '--non-interactive', '--skip-validate'], { cwd, env: baseEnv, encoding: 'utf8', timeout: 10000 });
  assert.equal(r3.status, 0, r3.stdout + r3.stderr);

  // 4. Caller TAHOMA_COMMIT and TAHOMA_VERSION override .env.
  const r4 = spawnSync('bash', ['setup.sh', '--non-interactive', '--skip-validate'], {
    cwd,
    env: { ...baseEnv, TAHOMA_COMMIT: 'custom99', TAHOMA_VERSION: 'v0.9.0' },
    encoding: 'utf8',
    timeout: 10000,
  });
  assert.equal(r4.status, 0, r4.stdout + r4.stderr);

  // 5. Neither caller, .env, nor git provides values -> leaves both unset.
  rmSync(join(cwd, '.env'));
  const r5 = spawnSync('bash', ['setup.sh', '--non-interactive', '--skip-validate'], { cwd, env: baseEnv, encoding: 'utf8', timeout: 10000 });
  assert.equal(r5.status, 0, r5.stdout + r5.stderr);

  assert.deepEqual(readFileSync(envLog, 'utf8').trim().split('\n'), [
    'set:9ab12cd|set:v0.1.0',
    'set:from-dotenv|unset',
    'set:from-dotenv|set:v0.2.0',
    'set:custom99|set:v0.9.0',
    'unset|unset',
  ]);
});

test('dev-machine.sh embeds TAHOMA_COMMIT and TAHOMA_VERSION and prints machine startup log', t => {
  const cwd = mkdtempSync(join(tmpdir(), 'tahoma-dev-machine-commit-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  const dir = join(cwd, 'data', 'dev-machine');
  mkdirSync(dir, { recursive: true });
  writeFileSync(join(dir, 'name'), 'dev-0123456789abcdef\n');
  writeFileSync(join(cwd, 'node'), '#!/bin/sh\necho v22.24.0\n', { mode: 0o755 });
  writeFileSync(join(cwd, 'npm'), '#!/bin/sh\nexit 0\n', { mode: 0o755 });
  const goLog = join(cwd, 'go-build.log');
  writeFileSync(join(cwd, 'go'), `#!/bin/sh
if [ "$1" = "version" ]; then echo "go version go1.26.12 linux/amd64"; exit 0; fi
printf '%s\\n' "$*" >> "${goLog}"
out=""
while [ "$#" -gt 0 ]; do
  if [ "$1" = "-o" ]; then out="$2"; shift 2; continue; fi
  shift
done
cat <<'MOCK' > "$out"
#!/bin/sh
echo 'time=2026-12-22T01:00:00Z level=INFO msg="tahoma machine" commit=git1234'
sleep 30
MOCK
chmod +x "$out"
`, { mode: 0o755 });
  writeFileSync(join(cwd, 'docker'), `#!/bin/sh
case "$*" in
  "compose ps -q tahoma") echo container-1 ;;
  "compose port tahoma 8080") echo 127.0.0.1:8080 ;;
  "compose exec -T tahoma sh -ec "*) echo script ;;
  "compose exec -T tahoma tahoma-entrypoint.sh add-machine "*) echo "TAHOMA_URL=http://127.0.0.1:8080 TAHOMA_MACHINE_TOKEN=tok-test tahoma machine" ;;
esac
`, { mode: 0o755 });
  writeFileSync(join(cwd, 'git'), `#!/bin/sh
if [ "$1" = "rev-parse" ]; then echo git1234; exit 0; fi
if [ "$1" = "describe" ]; then echo v0.1.0; exit 0; fi
exit 128
`, { mode: 0o755 });

  const script = fileURLToPath(new URL('../../scripts/dev-machine.sh', import.meta.url));
  const killDaemon = () => {
    const pidFile = join(dir, 'pid');
    if (existsSync(pidFile)) {
      const pid = Number(readFileSync(pidFile, 'utf8').trim().split(/\s+/)[0]);
      if (pid > 1) {
        try { process.kill(pid); } catch {}
      }
      rmSync(pidFile, { force: true });
    }
  };
  t.after(killDaemon);

  const run = (cmd, extraEnv = {}) => {
    const r = spawnSync('bash', [script, cmd], {
      cwd,
      env: { PATH: cwd + ':/usr/bin:/bin', HOME: cwd, ...extraEnv },
      encoding: 'utf8',
      timeout: 10000,
    });
    assert.equal(r.status, 0, r.stdout + r.stderr);
    return r;
  };

  // 1. start with git fallback (commit + exact tag) and verify startup log line is surfaced
  const r1 = run('start');
  assert.match(r1.stdout, /msg="tahoma machine" commit=git1234/);
  // 2. restart honoring .env TAHOMA_COMMIT over git (no stale HEAD tag attached)
  writeFileSync(join(cwd, '.env'), "TAHOMA_COMMIT='env5678'\n", { mode: 0o600 });
  run('restart');
  // 3. restart honoring caller TAHOMA_COMMIT and TAHOMA_VERSION over .env
  run('restart', { TAHOMA_COMMIT: 'caller9', TAHOMA_VERSION: 'v0.9.0' });
  killDaemon();

  const lines = readFileSync(goLog, 'utf8').trim().split('\n');
  assert.equal(lines.length, 3);
  assert.match(lines[0], /-ldflags=-X github\.com\/sageox\/tahoma\/internal\/tahoma\.commit=git1234 -X github\.com\/sageox\/tahoma\/internal\/tahoma\.version=v0\.1\.0/);
  assert.match(lines[1], /-ldflags=-X github\.com\/sageox\/tahoma\/internal\/tahoma\.commit=env5678/);
  assert.doesNotMatch(lines[1], /tahoma\.version=/);
  assert.match(lines[2], /-ldflags=-X github\.com\/sageox\/tahoma\/internal\/tahoma\.commit=caller9 -X github\.com\/sageox\/tahoma\/internal\/tahoma\.version=v0\.9\.0/);
});
