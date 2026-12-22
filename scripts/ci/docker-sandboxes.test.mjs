import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { copyFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';

const repoRoot = fileURLToPath(new URL('../..', import.meta.url));
const scriptPath = join(repoRoot, 'scripts', 'docker-sandboxes.sh');

function makeFixture(t, initialState) {
  const cwd = mkdtempSync(join(tmpdir(), 'tahoma-sandboxes-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  const binDir = join(cwd, 'bin');
  mkdirSync(binDir, { recursive: true });
  const logFile = join(cwd, 'calls.log');
  const stateFile = join(cwd, 'state.json');
  writeFileSync(stateFile, JSON.stringify(initialState));

  const dockerStub = join(binDir, 'docker');
  writeFileSync(dockerStub, `#!/usr/bin/env node
const fs = require('node:fs');
const args = process.argv.slice(2);
const statePath = ${JSON.stringify(stateFile)};
const state = JSON.parse(fs.readFileSync(statePath, 'utf8'));
fs.appendFileSync(${JSON.stringify(logFile)}, JSON.stringify(args) + '\\n');

function save() {
  fs.writeFileSync(statePath, JSON.stringify(state));
}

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
  const extDb = state.externalDatabaseUrl ?? '""';
  process.stdout.write(
    \`name: \${project}\\n\` +
    \`services:\\n\` +
    \`  tahoma:\\n\` +
    \`    environment:\\n\` +
    \`      TAHOMA_DATABASE_URL: \${extDb}\\n\`
  );
  process.exit(0);
}
if (args[0] === 'compose' && args[1] === 'ps') {
  if (args.includes('postgres') && state.postgresRunning) {
    console.log('pg-container-id');
  }
  process.exit(0);
}
if (args[0] === 'compose' && args[1] === 'exec' && args.includes('postgres')) {
  if (!state.postgresRunning || !state.deployment) {
    process.stderr.write('psql: error\\n');
    process.exit(1);
  }
  console.log(state.deployment);
  process.exit(0);
}
if (args[0] === 'compose' && args[1] === 'stop') {
  process.exit(0);
}
if (args[0] === 'compose' && args[1] === 'down') {
  state.postgresRunning = false;
  save();
  process.exit(0);
}
if (args[0] === 'ps') {
  // Simulate Docker's substring match on --filter name= and exact match on label=tahoma=1.
  let nameFilter = '';
  let wantLabel = false;
  for (let i = 1; i < args.length; i++) {
    if (args[i] === '--filter' && args[i + 1]) {
      const f = args[i + 1];
      if (f === 'label=tahoma=1') wantLabel = true;
      if (f.startsWith('name=')) nameFilter = f.slice('name='.length);
    }
  }
  const rows = (state.containers || []).filter(c => {
    if (wantLabel && !c.labeled) return false;
    if (nameFilter && !c.name.includes(nameFilter)) return false;
    return true;
  });
  for (const c of rows) {
    console.log(\`\${c.id} \${c.name}\`);
  }
  process.exit(0);
}
if (args[0] === 'rm') {
  const targets = new Set(args.slice(1).filter(a => !a.startsWith('-')));
  state.containers = (state.containers || []).filter(c => !targets.has(c.id) && !targets.has(c.name));
  save();
  process.exit(0);
}
if (args[0] === 'volume' && args[1] === 'ls') {
  let nameFilter = '';
  for (let i = 2; i < args.length; i++) {
    if (args[i] === '--filter' && args[i + 1]?.startsWith('name=')) {
      nameFilter = args[i + 1].slice('name='.length);
    }
  }
  const vols = (state.volumes || []).filter(v => !nameFilter || v.includes(nameFilter));
  if (vols.length > 0) console.log(vols.join('\\n'));
  process.exit(0);
}
if (args[0] === 'volume' && args[1] === 'rm') {
  const targets = new Set(args.slice(2).filter(a => !a.startsWith('-')));
  state.volumes = (state.volumes || []).filter(v => !targets.has(v));
  save();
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
    readState() {
      return JSON.parse(readFileSync(stateFile, 'utf8'));
    },
    writeState(next) {
      writeFileSync(stateFile, JSON.stringify(next));
    },
    calls() {
      if (!existsSync(logFile)) return [];
      return readFileSync(logFile, 'utf8').trim().split('\n').filter(Boolean).map(l => JSON.parse(l));
    },
  };
}

test('down removes only containers matching this deployment ID and preserves other checkouts and volumes', t => {
  const fx = makeFixture(t, {
    composeProject: 'checkout-a',
    postgresRunning: true,
    deployment: 'aaaa1111',
    containers: [
      { id: 'cid-a1', name: 'tahoma-aaaa1111-finch-1z', labeled: true },
      { id: 'cid-a2', name: 'tahoma-aaaa1111-wren-2z', labeled: true },
      { id: 'cid-prefix', name: 'other-tahoma-aaaa1111-finch-1z', labeled: true },
      { id: 'cid-unlabeled', name: 'tahoma-aaaa1111-manual-3z', labeled: false },
      // Another checkout sharing the same default `tahoma` Docker network:
      { id: 'cid-b1', name: 'tahoma-bbbb2222-lark-1z', labeled: true },
    ],
    volumes: [
      'tahoma-aaaa1111-finch-1z-home',
      'tahoma-aaaa1111-wren-2z-home',
      'tahoma-bbbb2222-lark-1z-home',
    ],
  });

  const r = spawnSync('bash', [scriptPath], { cwd: fx.cwd, env: fx.env, encoding: 'utf8' });
  assert.equal(r.status, 0, r.stderr);
  assert.match(r.stdout, /tahoma-aaaa1111-finch-1z tahoma-aaaa1111-wren-2z/);

  const state = fx.readState();
  assert.deepEqual(state.containers.map(c => c.id), ['cid-prefix', 'cid-unlabeled', 'cid-b1']);
  assert.deepEqual(state.volumes, [
    'tahoma-aaaa1111-finch-1z-home',
    'tahoma-aaaa1111-wren-2z-home',
    'tahoma-bbbb2222-lark-1z-home',
  ]);
  assert.equal(
    readFileSync(join(fx.cwd, 'data', 'docker-sandboxes', 'checkout-a.deployment'), 'utf8').trim(),
    'aaaa1111',
  );
});

test('reset removes only this deployment ID containers and -home volumes, leaving another checkout untouched', t => {
  const fx = makeFixture(t, {
    composeProject: 'checkout-a',
    postgresRunning: true,
    deployment: 'aaaa1111',
    containers: [
      { id: 'cid-a1', name: 'tahoma-aaaa1111-finch-1z', labeled: true },
      { id: 'cid-b1', name: 'tahoma-bbbb2222-lark-1z', labeled: true },
    ],
    volumes: [
      'tahoma-aaaa1111-finch-1z-home',
      'tahoma-aaaa1111-oldcw-0a-home',
      'prefix-tahoma-aaaa1111-finch-1z-home',
      'tahoma-aaaa1111-finch-1z-other',
      'tahoma-bbbb2222-lark-1z-home',
    ],
  });

  const r = spawnSync('bash', [scriptPath, '--volumes'], { cwd: fx.cwd, env: fx.env, encoding: 'utf8' });
  assert.equal(r.status, 0, r.stderr);
  assert.match(r.stdout, /Removing Docker coworker sandbox\(es\): tahoma-aaaa1111-finch-1z/);
  assert.match(r.stdout, /Removing Docker coworker sandbox volume\(s\): tahoma-aaaa1111-finch-1z-home tahoma-aaaa1111-oldcw-0a-home/);

  const state = fx.readState();
  assert.deepEqual(state.containers.map(c => c.id), ['cid-b1']);
  assert.deepEqual(state.volumes, [
    'prefix-tahoma-aaaa1111-finch-1z-home',
    'tahoma-aaaa1111-finch-1z-other',
    'tahoma-bbbb2222-lark-1z-home',
  ]);
  assert.equal(existsSync(join(fx.cwd, 'data', 'docker-sandboxes', 'checkout-a.deployment')), false);
});

test('down followed by reset removes preserved home volumes even after containers and Postgres are gone', t => {
  const fx = makeFixture(t, {
    composeProject: 'checkout-a',
    postgresRunning: true,
    deployment: 'aaaa1111',
    containers: [
      { id: 'cid-a1', name: 'tahoma-aaaa1111-finch-1z', labeled: true },
      { id: 'cid-b1', name: 'tahoma-bbbb2222-lark-1z', labeled: true },
    ],
    volumes: [
      'tahoma-aaaa1111-finch-1z-home',
      'tahoma-bbbb2222-lark-1z-home',
    ],
  });

  // 1. `down` removes container, preserves home volume, caches deployment ID.
  const down = spawnSync('bash', [scriptPath], { cwd: fx.cwd, env: fx.env, encoding: 'utf8' });
  assert.equal(down.status, 0, down.stderr);
  assert.deepEqual(fx.readState().containers.map(c => c.id), ['cid-b1']);
  assert.deepEqual(fx.readState().volumes, ['tahoma-aaaa1111-finch-1z-home', 'tahoma-bbbb2222-lark-1z-home']);

  // Simulate `docker compose down` stopping Postgres and removing the network.
  const stopped = fx.readState();
  stopped.postgresRunning = false;
  fx.writeState(stopped);

  // 2. Subsequent `reset` uses the cached deployment ID to remove checkout-a's home volume only.
  const reset = spawnSync('bash', [scriptPath, '--volumes'], { cwd: fx.cwd, env: fx.env, encoding: 'utf8' });
  assert.equal(reset.status, 0, reset.stderr);
  assert.deepEqual(fx.readState().containers.map(c => c.id), ['cid-b1']);
  assert.deepEqual(fx.readState().volumes, ['tahoma-bbbb2222-lark-1z-home']);
  assert.equal(existsSync(join(fx.cwd, 'data', 'docker-sandboxes', 'checkout-a.deployment')), false);
});

test('record caches deployment ID without removing anything, enabling later reset after manual stop', t => {
  const fx = makeFixture(t, {
    composeProject: '"12345"',
    postgresRunning: true,
    deployment: 'cafebabe',
    containers: [{ id: 'cid-1', name: 'tahoma-cafebabe-finch-1z', labeled: true }],
    volumes: ['tahoma-cafebabe-finch-1z-home'],
  });

  const rec = spawnSync('bash', [scriptPath, 'record'], { cwd: fx.cwd, env: fx.env, encoding: 'utf8' });
  assert.equal(rec.status, 0, rec.stderr);
  assert.equal(fx.readState().containers.length, 1);
  assert.equal(fx.readState().volumes.length, 1);
  assert.equal(
    readFileSync(join(fx.cwd, 'data', 'docker-sandboxes', '12345.deployment'), 'utf8').trim(),
    'cafebabe',
  );

  // Simulate Postgres stopped manually without running `just down`.
  const s = fx.readState();
  s.postgresRunning = false;
  fx.writeState(s);

  const reset = spawnSync('bash', [scriptPath, '--volumes'], { cwd: fx.cwd, env: fx.env, encoding: 'utf8' });
  assert.equal(reset.status, 0, reset.stderr);
  assert.deepEqual(fx.readState().containers, []);
  assert.deepEqual(fx.readState().volumes, []);
  assert.equal(existsSync(join(fx.cwd, 'data', 'docker-sandboxes', '12345.deployment')), false);
});

test('live Postgres deployment ID overrides stale cache and external TAHOMA_DATABASE_URL is a no-op', t => {
  const fx = makeFixture(t, {
    composeProject: 'myproj',
    postgresRunning: true,
    deployment: '22223333',
    containers: [
      { id: 'cid-old', name: 'tahoma-00001111-finch-1z', labeled: true },
      { id: 'cid-new', name: 'tahoma-22223333-finch-1z', labeled: true },
    ],
    volumes: [
      'tahoma-00001111-finch-1z-home',
      'tahoma-22223333-finch-1z-home',
    ],
  });
  mkdirSync(join(fx.cwd, 'data', 'docker-sandboxes'), { recursive: true });
  writeFileSync(join(fx.cwd, 'data', 'docker-sandboxes', 'myproj.deployment'), '00001111\n');

  const r = spawnSync('bash', [scriptPath, '--volumes'], { cwd: fx.cwd, env: fx.env, encoding: 'utf8' });
  assert.equal(r.status, 0, r.stderr);
  assert.deepEqual(fx.readState().containers.map(c => c.id), ['cid-old']);
  assert.deepEqual(fx.readState().volumes, ['tahoma-00001111-finch-1z-home']);

  const extFx = makeFixture(t, {
    composeProject: 'myproj',
    externalDatabaseUrl: 'postgres://external/tahoma',
    postgresRunning: true,
    deployment: 'aaaa1111',
    containers: [{ id: 'cid-1', name: 'tahoma-aaaa1111-finch-1z', labeled: true }],
    volumes: ['tahoma-aaaa1111-finch-1z-home'],
  });
  const rExt = spawnSync('bash', [scriptPath, '--volumes'], { cwd: extFx.cwd, env: extFx.env, encoding: 'utf8' });
  assert.equal(rExt.status, 0, rExt.stderr);
  assert.equal(extFx.readState().containers.length, 1);
  assert.equal(extFx.readState().volumes.length, 1);
});

test('rejects unknown arguments with exit code 2', t => {
  const fx = makeFixture(t, {});
  const r = spawnSync('bash', [scriptPath, '--bogus'], { cwd: fx.cwd, env: fx.env, encoding: 'utf8' });
  assert.equal(r.status, 2);
  assert.match(r.stderr, /usage:/);
});

const justBin = spawnSync('which', ['just'], { encoding: 'utf8' }).stdout.trim();

test('just down followed by just reset preserves another checkout and removes this checkout volumes', { skip: !justBin }, t => {
  const fx = makeFixture(t, {
    composeProject: 'myproj',
    postgresRunning: true,
    deployment: 'aaaa1111',
    containers: [
      { id: 'cid-1', name: 'tahoma-aaaa1111-finch-1z', labeled: true },
      { id: 'cid-other', name: 'tahoma-bbbb2222-wren-2z', labeled: true },
    ],
    volumes: [
      'tahoma-aaaa1111-finch-1z-home',
      'tahoma-bbbb2222-wren-2z-home',
    ],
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

  const env = { ...fx.env, PATH: `${fx.env.PATH}:${dirname(justBin)}` };

  // Step 1: `just down` stops tahoma, removes only aaaa1111 container, keeps home volume, runs compose down.
  const down = spawnSync(justBin, ['down'], { cwd: fx.cwd, env, encoding: 'utf8' });
  assert.equal(down.status, 0, `down failed:\n${down.stdout}\n${down.stderr}`);
  assert.equal(existsSync(join(fx.cwd, '.oidc.env')), false);
  assert.equal(existsSync(join(fx.cwd, '.env')), true);
  assert.deepEqual(fx.readState().containers.map(c => c.id), ['cid-other']);
  assert.deepEqual(fx.readState().volumes, ['tahoma-aaaa1111-finch-1z-home', 'tahoma-bbbb2222-wren-2z-home']);

  const downCalls = fx.calls();
  const stopIdx = downCalls.findIndex(c => c[0] === 'compose' && c[1] === 'stop' && c[2] === 'tahoma');
  const rmIdx = downCalls.findIndex(c => c[0] === 'rm' && c[1] === '-f' && c[2] === 'cid-1');
  const composeDownIdx = downCalls.findIndex(c => c[0] === 'compose' && c[1] === 'down' && !c.includes('-v') && c.includes('--remove-orphans'));
  assert.ok(stopIdx >= 0 && rmIdx > stopIdx && composeDownIdx > rmIdx, JSON.stringify(downCalls));

  // Step 2: `just reset` after `just down` (Postgres is already stopped) still removes aaaa1111's home volume.
  const reset = spawnSync(justBin, ['reset'], { cwd: fx.cwd, env, encoding: 'utf8' });
  assert.equal(reset.status, 0, `reset failed:\n${reset.stdout}\n${reset.stderr}`);
  assert.equal(existsSync(join(fx.cwd, '.env')), true);
  assert.deepEqual(fx.readState().containers.map(c => c.id), ['cid-other']);
  assert.deepEqual(fx.readState().volumes, ['tahoma-bbbb2222-wren-2z-home']);
  assert.deepEqual(readFileSync(devMachineLog, 'utf8').trim().split('\n'), ['stop', 'stop']);
  assert.equal(existsSync(join(fx.cwd, 'data', 'docker-sandboxes', 'myproj.deployment')), false);

  const resetCalls = fx.calls().slice(downCalls.length);
  const volIdx = resetCalls.findIndex(c => c[0] === 'volume' && c[1] === 'rm' && c[2] === '-f' && c[3] === 'tahoma-aaaa1111-finch-1z-home');
  const composeResetIdx = resetCalls.findIndex(c => c[0] === 'compose' && c[1] === 'down' && c.includes('-v') && c.includes('--remove-orphans'));
  assert.ok(volIdx >= 0 && composeResetIdx > volIdx, JSON.stringify(resetCalls));
});
