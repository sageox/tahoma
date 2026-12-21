import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { copyFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';

const repoRoot = fileURLToPath(new URL('../..', import.meta.url));
const scriptPath = join(repoRoot, 'scripts', 'docker-sandboxes.sh');

function makeFixture(t, state) {
  const cwd = mkdtempSync(join(tmpdir(), 'tahoma-sandboxes-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  const binDir = join(cwd, 'bin');
  mkdirSync(binDir, { recursive: true });
  const logFile = join(cwd, 'calls.log');
  const stateFile = join(cwd, 'state.json');
  writeFileSync(stateFile, JSON.stringify(state));

  // Stub `docker` in Node so we can inspect exact invocations and return realistic Go-template output.
  const dockerStub = join(binDir, 'docker');
  writeFileSync(dockerStub, `#!/usr/bin/env node
const fs = require('node:fs');
const args = process.argv.slice(2);
const state = JSON.parse(fs.readFileSync(${JSON.stringify(stateFile)}, 'utf8'));
fs.appendFileSync(${JSON.stringify(logFile)}, JSON.stringify(args) + '\\n');

if (args[0] === 'info') {
  process.exit(0);
}
if (args[0] === 'compose' && args[1] === 'version') {
  console.log('Docker Compose version v2.0.0');
  process.exit(0);
}
if (args[0] === 'compose' && args[1] === 'config') {
  if (state.composeConfigError) {
    process.stderr.write(state.composeConfigError + '\\n');
    process.exit(1);
  }
  const project = state.composeProject ?? 'baghdad';
  const net = state.composeNetwork ?? 'tahoma';
  process.stdout.write(\`name: \${project}\\nnetworks:\\n  backend:\\n    name: \${project}_backend\\n    internal: true\\n  tahoma:\\n    name: \${net}\\n\`);
  process.exit(0);
}
if (args[0] === 'compose' && (args[1] === 'stop' || args[1] === 'down')) {
  process.exit(0);
}
if (args[0] === 'network' && args[1] === 'inspect') {
  const netName = args[args.length - 1];
  const net = (state.networks || {})[netName];
  if (!net) {
    process.stderr.write(\`Error response from daemon: network \${netName} not found\\n\`);
    process.exit(1);
  }
  console.log(\`\${net.id}|\${net.project || ''}\`);
  process.exit(0);
}
if (args[0] === 'ps') {
  const ids = state.psResults || [];
  if (ids.length > 0) {
    console.log(ids.join('\\n'));
  }
  process.exit(0);
}
if (args[0] === 'inspect') {
  const cid = args[args.length - 1];
  const c = (state.containers || {})[cid];
  if (!c) {
    process.stderr.write(\`Error: No such object: \${cid}\\n\`);
    process.exit(1);
  }
  const lines = [\`C /\${c.name}\`];
  for (const [netName, netId] of Object.entries(c.networks || {})) {
    lines.push(\`N \${netName}=\${netId}\`);
  }
  for (const vol of c.volumes || []) {
    lines.push(\`V \${vol}\`);
  }
  process.stdout.write(lines.join('\\n') + '\\n');
  process.exit(0);
}
if (args[0] === 'rm' || args[0] === 'volume') {
  process.exit(0);
}
process.stderr.write('unexpected docker invocation: ' + args.join(' ') + '\\n');
process.exit(99);
`, { mode: 0o755 });

  return {
    cwd,
    binDir,
    env: {
      PATH: `${binDir}:${dirname(process.execPath)}:/usr/bin:/bin`,
      HOME: cwd,
    },
    calls() {
      if (!existsSync(logFile)) return [];
      return readFileSync(logFile, 'utf8').trim().split('\n').filter(Boolean).map(l => JSON.parse(l));
    },
  };
}

test('removes running and created sibling containers on project-owned network while keeping volumes', t => {
  const fx = makeFixture(t, {
    composeProject: 'myproj',
    composeNetwork: 'tahoma',
    networks: { tahoma: { id: 'net-123', project: 'myproj' } },
    psResults: ['cid-run', 'cid-created', 'cid-stale'],
    containers: {
      'cid-run': {
        name: 'tahoma-abc-finch-1',
        networks: { tahoma: 'net-123' },
        volumes: ['tahoma-abc-finch-1-home', 'unrelated-vol'],
      },
      'cid-created': {
        name: 'tahoma-abc-wren-2',
        networks: { tahoma: '' },
        volumes: ['tahoma-abc-wren-2-home'],
      },
      'cid-stale': {
        name: 'tahoma-old-lark-3',
        networks: { tahoma: 'old-net-999' },
        volumes: ['tahoma-old-lark-3-home'],
      },
    },
  });

  const r = spawnSync('bash', [scriptPath], { cwd: fx.cwd, env: fx.env, encoding: 'utf8' });
  assert.equal(r.status, 0, r.stderr);
  assert.match(r.stdout, /tahoma-abc-finch-1 tahoma-abc-wren-2/);

  const calls = fx.calls();
  assert.deepEqual(
    calls.filter(c => c[0] === 'rm'),
    [['rm', '-f', 'cid-run', 'cid-created']],
  );
  assert.deepEqual(
    calls.filter(c => c[0] === 'volume'),
    [],
  );
});

test('--volumes removes sibling containers and only their own <name>-home volumes', t => {
  const fx = makeFixture(t, {
    composeProject: 'myproj',
    composeNetwork: 'custom-net',
    networks: { 'custom-net': { id: 'net-456', project: 'myproj' } },
    psResults: ['cid-a', 'cid-b'],
    containers: {
      'cid-a': {
        name: 'tahoma-abc-finch-1',
        networks: { 'custom-net': 'net-456' },
        volumes: ['tahoma-abc-finch-1-home', 'shared-cache'],
      },
      'cid-b': {
        name: 'tahoma-abc-wren-2',
        networks: { 'custom-net': 'net-456' },
        volumes: ['other-vol'],
      },
    },
  });

  const r = spawnSync('bash', [scriptPath, '--volumes'], { cwd: fx.cwd, env: fx.env, encoding: 'utf8' });
  assert.equal(r.status, 0, r.stderr);
  assert.match(r.stdout, /Removing Docker coworker sandbox\(es\): tahoma-abc-finch-1 tahoma-abc-wren-2/);
  assert.match(r.stdout, /Removing Docker coworker sandbox volume\(s\): tahoma-abc-finch-1-home/);

  const calls = fx.calls();
  assert.deepEqual(calls.filter(c => c[0] === 'rm'), [['rm', '-f', 'cid-a', 'cid-b']]);
  assert.deepEqual(calls.filter(c => c[0] === 'volume'), [['volume', 'rm', '-f', 'tahoma-abc-finch-1-home']]);
});

test('skips cleanup when network belongs to a different Compose project', t => {
  const fx = makeFixture(t, {
    composeProject: 'baghdad',
    composeNetwork: 'tahoma',
    networks: { tahoma: { id: 'net-other', project: 'tahoma' } },
    psResults: ['cid-other'],
    containers: {
      'cid-other': {
        name: 'tahoma-other-finch-1',
        networks: { tahoma: 'net-other' },
        volumes: ['tahoma-other-finch-1-home'],
      },
    },
  });

  const r = spawnSync('bash', [scriptPath, '--volumes'], { cwd: fx.cwd, env: fx.env, encoding: 'utf8' });
  assert.equal(r.status, 0, r.stderr);
  assert.equal(r.stdout, '');

  const calls = fx.calls();
  assert.deepEqual(calls.filter(c => c[0] === 'ps' || c[0] === 'rm' || c[0] === 'volume'), []);
});

test('handles quoted YAML project/network names and missing networks cleanly', t => {
  const fx = makeFixture(t, {
    composeProject: '"12345"',
    composeNetwork: "'tahoma-123'",
    networks: { 'tahoma-123': { id: 'net-q', project: '12345' } },
    psResults: ['cid-q'],
    containers: {
      'cid-q': {
        name: 'tahoma-q-finch-1',
        networks: { 'tahoma-123': 'net-q' },
        volumes: ['tahoma-q-finch-1-home'],
      },
    },
  });

  const r = spawnSync('bash', [scriptPath], { cwd: fx.cwd, env: fx.env, encoding: 'utf8' });
  assert.equal(r.status, 0, r.stderr);
  assert.deepEqual(fx.calls().filter(c => c[0] === 'rm'), [['rm', '-f', 'cid-q']]);

  const missingFx = makeFixture(t, {
    composeProject: 'myproj',
    composeNetwork: 'tahoma',
    networks: {},
  });
  const r2 = spawnSync('bash', [scriptPath], { cwd: missingFx.cwd, env: missingFx.env, encoding: 'utf8' });
  assert.equal(r2.status, 0, r2.stderr);
  assert.deepEqual(missingFx.calls().filter(c => c[0] === 'ps' || c[0] === 'rm'), []);
});

test('rejects unknown arguments with exit code 2', t => {
  const fx = makeFixture(t, {});
  const r = spawnSync('bash', [scriptPath, '--bogus'], { cwd: fx.cwd, env: fx.env, encoding: 'utf8' });
  assert.equal(r.status, 2);
  assert.match(r.stderr, /usage:/);
});

const justBin = spawnSync('which', ['just'], { encoding: 'utf8' }).stdout.trim();

test('just down and just reset wire stop -> sandbox cleanup -> compose down -> rm .oidc.env', { skip: !justBin }, t => {
  for (const mode of ['down', 'reset']) {
    const fx = makeFixture(t, {
      composeProject: 'myproj',
      composeNetwork: 'tahoma',
      networks: { tahoma: { id: 'net-1', project: 'myproj' } },
      psResults: ['cid-1'],
      containers: {
        'cid-1': {
          name: 'tahoma-x-finch-1',
          networks: { tahoma: 'net-1' },
          volumes: ['tahoma-x-finch-1-home'],
        },
      },
    });
    copyFileSync(join(repoRoot, 'justfile'), join(fx.cwd, 'justfile'));
    mkdirSync(join(fx.cwd, 'scripts'), { recursive: true });
    copyFileSync(scriptPath, join(fx.cwd, 'scripts', 'docker-sandboxes.sh'));
    copyFileSync(join(repoRoot, 'scripts', 'ensure-deps.sh'), join(fx.cwd, 'scripts', 'ensure-deps.sh'));
    const devMachineLog = join(fx.cwd, 'dev-machine.log');
    writeFileSync(
      join(fx.cwd, 'scripts', 'dev-machine.sh'),
      `#!/usr/bin/env bash\necho "$@" >> ${JSON.stringify(devMachineLog)}\n`,
      { mode: 0o755 },
    );
    writeFileSync(join(fx.cwd, '.env'), "TAHOMA_PORT='8080'\n");
    writeFileSync(join(fx.cwd, '.oidc.env'), "TAHOMA_OIDC_DEV_SECRET='secret'\n");

    const r = spawnSync(justBin, [mode], {
      cwd: fx.cwd,
      env: { ...fx.env, PATH: `${fx.env.PATH}:${dirname(justBin)}` },
      encoding: 'utf8',
    });
    assert.equal(r.status, 0, `${mode} failed:\n${r.stdout}\n${r.stderr}`);
    assert.equal(readFileSync(devMachineLog, 'utf8').trim(), 'stop');
    assert.equal(existsSync(join(fx.cwd, '.oidc.env')), false);
    assert.equal(existsSync(join(fx.cwd, '.env')), true);

    const calls = fx.calls();
    const stopIdx = calls.findIndex(c => c[0] === 'compose' && c[1] === 'stop' && c[2] === 'tahoma');
    const rmIdx = calls.findIndex(c => c[0] === 'rm' && c[1] === '-f' && c[2] === 'cid-1');
    const volIdx = calls.findIndex(c => c[0] === 'volume' && c[1] === 'rm' && c[2] === '-f' && c[3] === 'tahoma-x-finch-1-home');
    const downIdx = calls.findIndex(c =>
      c[0] === 'compose' && c[1] === 'down' &&
      (mode === 'reset' ? c.includes('-v') : !c.includes('-v')) &&
      c.includes('--remove-orphans'),
    );

    assert.ok(stopIdx >= 0, `missing compose stop tahoma in ${JSON.stringify(calls)}`);
    assert.ok(rmIdx > stopIdx, `sandbox rm must run after compose stop tahoma: ${JSON.stringify(calls)}`);
    if (mode === 'reset') {
      assert.ok(volIdx > rmIdx, `volume rm must run after container rm: ${JSON.stringify(calls)}`);
      assert.ok(downIdx > volIdx, `compose down must run after volume rm: ${JSON.stringify(calls)}`);
    } else {
      assert.equal(volIdx, -1, `just down must not remove sandbox volumes: ${JSON.stringify(calls)}`);
      assert.ok(downIdx > rmIdx, `compose down must run after sandbox rm: ${JSON.stringify(calls)}`);
    }
  }
});
