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
  for (const file of ['setup.sh', 'compose.yaml', 'Dockerfile.compose']) {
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
  writeFileSync(join(cwd, 'go'), `#!/bin/sh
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

test('setup offers opt-in local SageOx login when ox is present and defaults to off', t => {
  const cwd = mkdtempSync(join(tmpdir(), 'tahoma-setup-ox-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  for (const file of ['setup.sh', 'compose.yaml', 'Dockerfile.compose']) {
    copyFileSync(new URL('../../' + file, import.meta.url), join(cwd, file));
  }
  for (const cli of ['docker', 'claude', 'ox']) {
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

  // Default answer to local SageOx prompt is no (isolated).
  const off = run('\ny\n\n');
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
  writeFileSync(join(cwd, 'go'), `#!/bin/sh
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
