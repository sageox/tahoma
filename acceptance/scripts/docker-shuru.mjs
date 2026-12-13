// docker-shuru: the part of Shuru's command line that Attest's Shuru backend drives, served by
// Docker, for running container sessions on macOS (or Linux hosts with /dev/kvm, since Attest
// 0.3.0+ checks /dev/kvm before booting on Linux; hosted CI runs real Shuru on KVM runners),
// omitting options tahoma's suite never uses (secrets, a per-run network, extra hosts).
//
// Attest's Shuru provider (node_modules/@sageox/attest/dist/backends/shuru) finds `shuru` on PATH
// and runs these four commands:
//
//   shuru --version      recorded in the run report as the session substrate
//   shuru checkpoint list checks whether the expected attest-base image exists
//   shuru run --config F --from CKPT [--cpus N] [--memory MB] -p HOST:GUEST --mount SRC:DST:ro ...
//             --allow-net [--allow-host H ...] -- COMMAND ...
//   shuru prune          leftover sandboxes after a hard kill (`attest prune`)
//
// docker/bin/shuru puts this file there. Each `run` is one container from the image
// sageox-attest/<CKPT>, which scripts/run.mjs builds from Attest's own attest-base recipe, so the
// guest reports the base revision Attest expects.
//
// Where a container is not a microVM, it says so instead of pretending:
//   - Docker cannot narrow egress to named hosts, so `--allow-host` is refused rather than widened.
//     A session with no network is refused too: the daemon port is published through the network.
//   - A secret is refused: Shuru keeps its value out of the guest, a container could not.
//   - Attest stops a session with SIGKILL, which no wrapper can catch. So the container's stdin is
//     a pipe this process holds; the session command is stopped when that pipe closes, and a killed
//     wrapper still takes its container down. `prune` removes anything left over.
import { spawn, spawnSync } from 'node:child_process';
import { randomBytes } from 'node:crypto';
import { realpathSync } from 'node:fs';
import { resolve } from 'node:path';
import { pathToFileURL } from 'node:url';

const IMAGE_PREFIX = 'sageox-attest/';
const SESSION_LABEL = 'sageox.attest-session';

// Runs the session command and stops it when stdin closes, which is how the container learns its
// wrapper is gone. Exits with the session command's own status. The watcher reads a copy of stdin
// (fd 3) because a non-interactive shell hands every background job /dev/null as its stdin.
const WATCHDOG = 'exec 3<&0; "$@" & session=$!; { cat >/dev/null; kill -TERM "$session" 2>/dev/null; } <&3 & wait "$session"';

class UsageError extends Error {}

function positiveInteger(flag, value) {
  if (!/^[1-9]\d*$/.test(value)) throw new UsageError(`${flag} wants a positive integer, got "${value}"`);
  return Number(value);
}

function port(value) {
  const match = /^(\d{1,5}):(\d{1,5})$/.exec(value);
  const numbers = match ? [Number(match[1]), Number(match[2])] : [];
  if (!match || numbers.some((n) => n < 1 || n > 65535)) throw new UsageError(`-p wants HOST:GUEST ports, got "${value}"`);
  return { host: numbers[0], guest: numbers[1] };
}

function mount(value) {
  let rest = value;
  let mode = 'ro';
  const modeMatch = /:(ro|rw)$/.exec(rest);
  if (modeMatch) {
    mode = modeMatch[1];
    rest = rest.slice(0, -modeMatch[0].length);
  }
  const split = rest.lastIndexOf(':');
  const source = split > 0 ? rest.slice(0, split) : '';
  const target = split > 0 ? rest.slice(split + 1) : '';
  if (!source || !target.startsWith('/')) throw new UsageError(`--mount wants SRC:/DST[:ro], got "${value}"`);
  if (mode !== 'ro') throw new UsageError(`--mount ${value}: only read-only mounts are served (Attest asks for :ro)`);
  // Docker's --mount syntax is comma-separated; a comma in a path would change its meaning.
  if (source.includes(',') || target.includes(',')) throw new UsageError(`--mount ${value}: a comma in a path is not supported`);
  return { source, target };
}

/** Parses the arguments after `run`, refusing anything this stand-in cannot honor. */
export function parseRunArgs(args) {
  const run = { checkpoint: '', cpus: null, memoryMb: null, ports: [], mounts: [], allowNet: false, command: [] };
  for (let i = 0; i < args.length; i += 1) {
    const flag = args[i];
    if (flag === '--') {
      run.command = args.slice(i + 1);
      break;
    }
    const value = () => {
      i += 1;
      if (args[i] === undefined) throw new UsageError(`${flag} needs a value`);
      return args[i];
    };
    switch (flag) {
      case '--config':
        // Attest writes {} so no stray ./shuru.json is read; a container reads no such file.
        value();
        break;
      case '--from':
        run.checkpoint = value();
        break;
      case '--cpus':
        run.cpus = positiveInteger(flag, value());
        break;
      case '--memory':
        run.memoryMb = positiveInteger(flag, value());
        break;
      case '--disk-size':
        // Shuru ignores it for a session started --from a checkpoint; so does this.
        value();
        break;
      case '-p':
      case '--port':
        run.ports.push(port(value()));
        break;
      case '--mount':
        run.mounts.push(mount(value()));
        break;
      case '--allow-net':
        run.allowNet = true;
        break;
      case '--allow-host':
        throw new UsageError(`Docker cannot narrow a session's egress to ${value()}; refusing rather than widening it. Use Shuru, or allowAllHosts`);
      case '--secret':
        throw new UsageError('a container cannot keep a secret out of the guest as Shuru does; refusing it');
      default:
        throw new UsageError(`docker-shuru does not serve ${flag}; a newer Attest may need this stand-in extended (acceptance/scripts/docker-shuru.mjs)`);
    }
  }
  if (!/^[a-z0-9][a-z0-9._-]*$/.test(run.checkpoint)) throw new UsageError(`run needs --from <checkpoint> (a lowercase image name), got "${run.checkpoint}"`);
  if (run.command.length === 0) throw new UsageError('run needs a command after --');
  if (!run.allowNet) throw new UsageError('a session with no network cannot be served: the daemon port is published through the container network. Declare allowAllHosts, or use Shuru');
  return run;
}

/** The `docker run` arguments for one session. */
export function dockerRunArgs(run, { cwd = process.cwd(), name }) {
  const args = ['run', '--rm', '-i', '--init', '--name', name, '--label', `${SESSION_LABEL}=1`];
  // Chromium's renderer wants more shared memory than Docker's 64 MB default.
  args.push('--shm-size', '1g');
  if (run.cpus !== null) args.push('--cpus', String(run.cpus));
  if (run.memoryMb !== null) args.push('--memory', `${run.memoryMb}m`);
  // Loopback only: the daemon takes work from this host's orchestrator and nobody else.
  for (const { host, guest } of run.ports) args.push('-p', `127.0.0.1:${host}:${guest}`);
  // Shuru resolves a relative source against its CWD (Attest sets it to the staging root).
  for (const { source, target } of run.mounts) args.push('--mount', `type=bind,source=${resolve(cwd, source)},target=${target},readonly`);
  args.push(`${IMAGE_PREFIX}${run.checkpoint}`, 'sh', '-c', WATCHDOG, 'docker-shuru', ...run.command);
  return args;
}

function docker(args, options = {}) {
  return spawnSync('docker', args, { encoding: 'utf8', ...options });
}

function version() {
  const result = docker(['version', '--format', '{{.Server.Version}}']);
  if (result.status !== 0) {
    process.stderr.write(`docker-shuru: Docker is not answering: ${(result.stderr || result.error?.message || '').trim()}\n`);
    return 1;
  }
  // Attest refuses a Shuru older than 0.7.0, whose proxy could put a secret into a request body.
  // This stand-in serves no secret at all (parseRunArgs refuses --secret), so it meets that floor
  // and answers with it; the rest of the line, recorded as the run's substrate, says what it is.
  process.stdout.write(`shuru 0.7.0 (docker-shuru stand-in: Docker Engine ${result.stdout.trim()}, sessions served as containers, no secrets)\n`);
  return 0;
}

function checkpoint(args) {
  if (args.length !== 1 || args[0] !== 'list') throw new UsageError('checkpoint serves only list');
  const listed = docker(['images', '--format', '{{.Repository}}', '--filter', `reference=${IMAGE_PREFIX}*`]);
  if (listed.status !== 0) {
    process.stderr.write(`docker-shuru: cannot list session images: ${(listed.stderr || listed.error?.message || '').trim()}\n`);
    return 1;
  }
  const names = [
    ...new Set(
      listed.stdout
        .split(/\r?\n/)
        .map((line) => line.trim())
        .filter((repo) => repo.startsWith(IMAGE_PREFIX))
        .map((repo) => repo.slice(IMAGE_PREFIX.length))
        .filter(Boolean),
    ),
  ].sort();
  process.stdout.write(['NAME', ...names].join('\n') + '\n');
  return 0;
}

function prune() {
  const listed = docker(['ps', '-aq', '--filter', `label=${SESSION_LABEL}`]);
  if (listed.status !== 0) {
    process.stderr.write(`docker-shuru: cannot list session containers: ${listed.stderr.trim()}\n`);
    return 1;
  }
  const ids = listed.stdout.split(/\s+/).filter(Boolean);
  if (ids.length > 0 && docker(['rm', '-f', ...ids]).status !== 0) {
    process.stderr.write('docker-shuru: cannot remove session containers\n');
    return 1;
  }
  // Shuru reports on stderr, and `attest prune` prints both streams.
  process.stderr.write(`removed ${ids.length} orphaned session container(s)\n`);
  return 0;
}

// Attest picks a free host port for the session's daemon just before `run`, but Docker can still
// be holding it for a container that just ended (colima's VM releases a published port a moment
// after the host does), and then `docker run` fails at once with exit 125. Attest dials the port
// it picked, so the same port is tried again, a few times.
const PORT_BUSY = /address already in use|port is already allocated/;
const PORT_RETRIES = 5;

function run(args, attempt = 1) {
  const parsed = parseRunArgs(args);
  const name = `attest-session-${process.pid}-${randomBytes(4).toString('hex')}`;
  // stdin is the watchdog pipe: never written, closed only when this process goes away.
  const child = spawn('docker', dockerRunArgs(parsed, { name }), { stdio: ['pipe', 'inherit', 'pipe'] });
  let stderr = '';
  child.stderr.on('data', (chunk) => {
    if (stderr.length < 4096) stderr += chunk;
    process.stderr.write(chunk);
  });
  const stop = (signal) => {
    docker(['rm', '-f', name], { stdio: 'ignore' });
    process.exit(signal === 'SIGINT' ? 130 : 143);
  };
  process.removeAllListeners('SIGTERM').removeAllListeners('SIGINT');
  process.on('SIGTERM', () => stop('SIGTERM'));
  process.on('SIGINT', () => stop('SIGINT'));
  child.on('error', (error) => {
    process.stderr.write(`docker-shuru: cannot run docker: ${error.message}\n`);
    process.exit(1);
  });
  child.on('exit', (code, signal) => {
    if (code === 125 && PORT_BUSY.test(stderr) && attempt < PORT_RETRIES) {
      process.stderr.write(`docker-shuru: the session's port is still held; trying again (${attempt + 1}/${PORT_RETRIES})\n`);
      setTimeout(() => run(args, attempt + 1), 1_000);
      return;
    }
    process.exit(code ?? 128 + (signal === 'SIGKILL' ? 9 : 15));
  });
}

function main([command, ...args]) {
  try {
    if (command === '--version' || command === '-V') return version();
    if (command === 'checkpoint') return checkpoint(args);
    if (command === 'prune') return prune();
    if (command === 'run') {
      run(args);
      return null;
    }
    throw new UsageError(`docker-shuru serves --version, checkpoint list, run and prune; not "${command ?? ''}"`);
  } catch (error) {
    if (!(error instanceof UsageError)) throw error;
    process.stderr.write(`docker-shuru: ${error.message}\n`);
    return 2;
  }
}

if (process.argv[1] && import.meta.url === pathToFileURL(realpathSync(process.argv[1])).href) {
  const code = main(process.argv.slice(2));
  if (code !== null) process.exitCode = code;
}
