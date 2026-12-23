// The one entry point of tahoma's Attest suite, for a developer and CI alike.
//
//   node scripts/run.mjs check               attest compile --strict, then verify: no SUT, no session
//   node scripts/run.mjs exec [selectors...] start the SUT, compile --strict, attest exec, stop the SUT;
//                                            exits with attest's code (0 passed, 4 a scenario failed,
//                                            2 the harness could not run). Never publishes.
//   node scripts/run.mjs export [run-id]     freeze a finished run (default: the newest) into
//                                            .attest/exports/<run-id>; the directory is the last line
//
// Arguments after `exec` pass through to attest exec (feature paths, --tag, --scenario).
//
// Sessions run in Shuru microVMs (including hosted Ubuntu x86-64 CI with /dev/kvm).
// ATTEST_SESSION_BACKEND=docker (`just bdd-docker`) runs them as Docker containers on macOS or
// KVM Linux hosts instead: docker/bin goes first on PATH, where a `shuru` stand-in
// (scripts/docker-shuru.mjs) serves what Attest's Shuru backend asks of Shuru.
//
// The SUT is internal/tahoma/bdd_sut_test.go, started with `go test` from the repository root.
// Inside a session, localhost is the session itself, so the SUT is told to name this machine's
// LAN address in its origins (TAHOMA_BDD_HOST; ATTEST_HOST_IP picks another address).
import { spawn, spawnSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { existsSync, mkdirSync, openSync, closeSync, readFileSync, readdirSync, realpathSync, rmSync, statSync } from 'node:fs';
import { isIP } from 'node:net';
import { networkInterfaces } from 'node:os';
import { join } from 'node:path';
import { setTimeout as sleep } from 'node:timers/promises';
import { fileURLToPath, pathToFileURL } from 'node:url';

const project = fileURLToPath(new URL('../', import.meta.url));
const repo = join(project, '..');
const attestBin = join(project, 'node_modules/.bin/attest');
const recipeDir = join(project, 'node_modules/@sageox/attest/scripts/attest-base');
const sutDir = join(project, '.attest/sut');
const runsDir = join(project, '.attest/runs');

// `go test` compiles tahoma first and the rig starts Postgres in Docker, so a cold start is slow.
const SUT_READY_MS = 600_000;
const SUT_STOP_MS = 30_000;
// docker-shuru.mjs serves `shuru run --from <checkpoint>` with the image of this prefix
const DOCKER_IMAGE_PREFIX = 'sageox-attest/';
const DOCKER_FINGERPRINT_LABEL = 'sageox.attest-dockerfile';

function run(command, args, options = {}) {
  const result = spawnSync(command, args, { cwd: project, stdio: 'inherit', ...options });
  if (result.error) throw new Error(`cannot run ${command}: ${result.error.message}`);
  if (result.status !== 0) throw new Error(`${command} ${args.join(' ')} exited with ${result.status}`);
}

function ensureDependencies() {
  if (existsSync(join(project, 'node_modules/@sageox/attest/dist/cli.js'))) return;
  run('npm', ['ci', '--no-audit', '--no-fund']);
}

function sha256(path) {
  return createHash('sha256').update(readFileSync(path)).digest('hex');
}

/** The revision Attest's recipe stamps into /etc/attest/base-release (its provision.sh). */
function recipeRevision() {
  const lines = ['node-version.env', 'provision.sh'].map((file) => `${file} ${sha256(join(recipeDir, file))}\n`).join('');
  return createHash('sha256').update(lines).digest('hex').slice(0, 16);
}

/**
 * The image every session boots, named for the Attest recipe revision it is built from
 * (attest-base-<revision>), so a machine shared with suites on other Attest versions keeps theirs:
 * Attest refuses a session whose image is not its own revision. For Shuru, Attest's build.sh
 * builds the checkpoint and leaves an existing one alone; for Docker, the same recipe becomes the
 * image sageox-attest/<name>, rebuilt when our Dockerfile changes too. Returns the name.
 */
function ensureSessionImage(docker) {
  const name = `attest-base-${recipeRevision().slice(0, 8)}`;
  if (!docker) {
    run('bash', [join(recipeDir, 'build.sh'), '--name', name]);
    return name;
  }
  const image = `${DOCKER_IMAGE_PREFIX}${name}`;
  const dockerfile = join(project, 'docker/attest-base.Dockerfile');
  const fingerprint = sha256(dockerfile).slice(0, 12);
  const label = spawnSync('docker', ['image', 'inspect', '--format', `{{index .Config.Labels "${DOCKER_FINGERPRINT_LABEL}"}}`, image], {
    encoding: 'utf8',
  });
  if (label.status !== 0 || label.stdout.trim() !== fingerprint) {
    console.log(`building ${image}`);
    run('docker', ['build', '--quiet', '-t', image, '--label', `${DOCKER_FINGERPRINT_LABEL}=${fingerprint}`, '-f', dockerfile, recipeDir]);
  }
  return name;
}

/** A physical LAN address of this machine; a VPN or bridge address may not be reachable from a session. */
function lanAddress(interfaces = networkInterfaces(), env = process.env) {
  const ipv4 = Object.entries(interfaces).flatMap(([name, nets]) =>
    (nets ?? []).filter((net) => net.family === 'IPv4' && !net.internal).map((net) => ({ name, address: net.address })),
  );
  if (env.ATTEST_HOST_IP) {
    const given = env.ATTEST_HOST_IP;
    // 127/8 is the session's own loopback, never this machine
    if (isIP(given) !== 4 || given.startsWith('127.') || !ipv4.some((net) => net.address === given)) {
      throw new Error('ATTEST_HOST_IP must be an IPv4 address assigned to this machine');
    }
    return given;
  }
  const virtual = /^(?:utun|tun|tap|bridge|docker|veth|vmnet|virbr|br(?:\d|-)|tailscale|zt|awdl|llw|p2p)/i;
  const address = ipv4
    .filter((net) => !virtual.test(net.name) && !net.address.startsWith('169.254.'))
    .sort((a, b) => a.name.localeCompare(b.name) || a.address.localeCompare(b.address))[0]?.address;
  if (!address) throw new Error('no LAN address to serve the SUT on; set ATTEST_HOST_IP');
  return address;
}

function logTail(log) {
  return existsSync(log) ? readFileSync(log, 'utf8').trimEnd().split('\n').slice(-20).join('\n') : '(no log)';
}

function groupAlive(pid) {
  try {
    process.kill(-pid, 0);
    return true;
  } catch (error) {
    return error.code === 'EPERM';
  }
}

/**
 * Starts the SUT and resolves once its state file is written (every listener up, first reset
 * done) with the environment attest.server.ts reads and a stop() that always takes it down:
 * POST /shutdown, then SIGTERM and SIGKILL to its process group.
 */
async function startSut(host) {
  run('./scripts/build-web.sh', [], { cwd: repo });
  mkdirSync(sutDir, { recursive: true });
  const state = join(sutDir, 'state.json');
  const log = join(sutDir, 'sut.log');
  rmSync(state, { force: true });
  const fd = openSync(log, 'w');
  // its own process group, so stop() reaches the test binary `go test` runs as well as go itself
  const child = spawn('go', ['test', '-tags', 'bdd', '-run', '^TestBDDServe$', '-count=1', '-timeout', '0', './internal/tahoma'], {
    cwd: repo,
    env: { ...process.env, TAHOMA_BDD_STATE: state, TAHOMA_BDD_HOST: host },
    detached: true,
    stdio: ['ignore', fd, fd],
  });
  closeSync(fd);
  let spawnError = null;
  child.on('error', (error) => {
    spawnError = error;
  });
  let control = null;
  let token = '';

  const gone = async (ms) => {
    for (const deadline = Date.now() + ms; Date.now() < deadline && groupAlive(child.pid); ) await sleep(200);
    return !groupAlive(child.pid);
  };
  // The SUT drops its databases and removes its Postgres container on the way out, so it is
  // asked to stop and given time before it is made to.
  const stop = async () => {
    if (control !== null) {
      await fetch(new URL('/shutdown', control), {
        method: 'POST',
        headers: { 'X-Auth-Token': token },
        signal: AbortSignal.timeout(5_000),
      }).catch(() => {});
      if (await gone(SUT_STOP_MS)) return;
    }
    for (const signal of ['SIGTERM', 'SIGKILL']) {
      try {
        process.kill(-child.pid, signal);
      } catch {
        return;
      }
      if (await gone(signal === 'SIGTERM' ? SUT_STOP_MS : 5_000)) return;
    }
  };

  try {
    console.log(`SUT starting: go test -tags bdd -run '^TestBDDServe$' ./internal/tahoma (log: ${log})`);
    const deadline = Date.now() + SUT_READY_MS;
    while (!existsSync(state)) {
      if (spawnError) throw new Error(`cannot start the SUT: ${spawnError.message}`);
      if (child.exitCode !== null) throw new Error(`the SUT exited with code ${child.exitCode} before it was ready:\n${logTail(log)}`);
      if (Date.now() > deadline) throw new Error(`the SUT was not ready within ${SUT_READY_MS / 1000} s; log: ${log}`);
      await sleep(250);
    }
    const urls = JSON.parse(readFileSync(state, 'utf8'));
    control = urls.control;
    token = urls.token;
    // The token goes to attest's environment only: attest.server.ts hands it to the REST targets
    // and the sessions' base URLs, and it is never printed.
    const env = { TAHOMA_OLIVIA_URL: urls.olivia, TAHOMA_TOM_URL: urls.tom, TAHOMA_CONTROL_URL: urls.control, TAHOMA_BDD_TOKEN: token };
    console.log(`SUT ready: olivia ${env.TAHOMA_OLIVIA_URL}, tom ${env.TAHOMA_TOM_URL}, control ${env.TAHOMA_CONTROL_URL}`);
    return { env, stop };
  } catch (error) {
    await stop();
    throw error;
  }
}

let current = null;

/** Runs attest to completion and resolves with its exit code. */
function attest(args, env) {
  return new Promise((resolveStep) => {
    // arguments stay an array: scenario names and shell metacharacters are data
    const child = spawn(attestBin, args, { cwd: project, env, stdio: 'inherit' });
    current = child;
    child.on('error', (error) => {
      console.error(`cannot run attest: ${error.message}`);
      resolveStep(2);
    });
    child.on('exit', (code, signal) => {
      current = null;
      resolveStep(code ?? (signal === 'SIGINT' ? 130 : 2));
    });
  });
}

async function exec(forwarded) {
  ensureDependencies();
  const docker = process.env.ATTEST_SESSION_BACKEND === 'docker';
  if (process.env.ATTEST_SESSION_BACKEND && !docker && process.env.ATTEST_SESSION_BACKEND !== 'shuru') {
    throw new Error(`ATTEST_SESSION_BACKEND=${process.env.ATTEST_SESSION_BACKEND} is neither shuru nor docker`);
  }
  const checkpoint = ensureSessionImage(docker);
  const PATH = docker ? `${join(project, 'docker/bin')}:${process.env.PATH}` : process.env.PATH;

  let interrupted = false;
  // Ctrl-C reaches attest through the terminal's process group; this process only has to outlive
  // it to stop the SUT. A supervisor's SIGTERM is passed on.
  const onInterrupt = () => {
    interrupted = true;
  };
  const onTerminate = () => {
    interrupted = true;
    current?.kill('SIGTERM');
  };
  process.on('SIGINT', onInterrupt);
  process.on('SIGTERM', onTerminate);
  const sut = await startSut(lanAddress());
  try {
    const env = { ...process.env, PATH, ATTEST_CHECKPOINT: checkpoint, ...sut.env };
    // --strict: a scenario dropped for an unmatched step fails here instead of vanishing
    const compiled = await attest(['compile', '--strict'], env);
    if (compiled !== 0 || interrupted) return interrupted ? 130 : compiled;
    // Two session slots: a scenario names at most two personas, and attest.server.ts runs one
    // scenario at a time, since they share the one tahoma the SUT serves.
    return await attest(['exec', '--no-serve', '--sessions', '2', '--report', ...forwarded], env);
  } finally {
    await sut.stop();
    process.off('SIGINT', onInterrupt);
    process.off('SIGTERM', onTerminate);
  }
}

/** The newest run that finished: its run-report.json exists. */
function newestCompleteRun() {
  if (!existsSync(runsDir)) return undefined;
  return readdirSync(runsDir)
    .filter((id) => existsSync(join(runsDir, id, 'run-report.json')))
    .sort((a, b) => statSync(join(runsDir, a, 'run-report.json')).mtimeMs - statSync(join(runsDir, b, 'run-report.json')).mtimeMs)
    .at(-1);
}

/** Freezes a finished run, once: an export is never rewritten, and never rebuilt from the checkout. */
async function exportRun(runId) {
  ensureDependencies();
  const id = runId ?? newestCompleteRun();
  if (!id || !existsSync(join(runsDir, id, 'run-report.json'))) {
    throw new Error(`no finished run to export${runId ? `: ${runId}` : ''} (run exec first)`);
  }
  const outDir = join(project, '.attest/exports', id);
  if (!existsSync(outDir)) {
    const { exportFrozenRun } = await import(pathToFileURL(join(project, 'node_modules/@sageox/attest/dist/index.js')).href);
    await exportFrozenRun({ runDir: join(runsDir, id), outDir });
    console.error(`exported ${id}`);
  }
  return outDir;
}

async function main([action, ...forwarded]) {
  switch (action) {
    case 'check': {
      ensureDependencies();
      const compiled = await attest(['compile', '--strict'], process.env);
      return compiled === 0 ? attest(['verify'], process.env) : compiled;
    }
    case 'exec':
      return exec(forwarded);
    case 'export':
      // stdout's last line is only the directory, so CI can capture it
      console.log(await exportRun(forwarded[0]));
      return 0;
    default:
      console.error('usage: node scripts/run.mjs check | exec [attest exec arguments] | export [run-id]');
      return 1;
  }
}

if (process.argv[1] && import.meta.url === pathToFileURL(realpathSync(process.argv[1])).href) {
  main(process.argv.slice(2))
    .then((code) => {
      process.exitCode = code;
    })
    .catch((error) => {
      console.error(`acceptance: ${error.message}`);
      process.exitCode = 2;
    });
}
