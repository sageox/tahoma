import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { copyFileSync, existsSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync, symlinkSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';

const REPO_ROOT = fileURLToPath(new URL('../..', import.meta.url));
const ENSURE_DEPS = join(REPO_ROOT, 'scripts', 'ensure-deps.sh');

// Build a minimal PATH directory with symlinks to basic POSIX utilities so host
// binaries in /usr/bin (such as /usr/bin/docker on Ubuntu runners) never leak into tests.
function isolatedBin(dir) {
  const out = join(dir, 'sysbin');
  mkdirSync(out, { recursive: true });
  const utils = [
    'awk', 'basename', 'bash', 'cat', 'chmod', 'cmp', 'cp', 'curl', 'dirname',
    'grep', 'gzip', 'head', 'ln', 'mkdir', 'mktemp', 'mv', 'nohup', 'openssl',
    'ps', 'python3', 'rm', 'sed', 'sh', 'sha256sum', 'shasum', 'sleep', 'tar',
    'touch', 'tr', 'uname',
  ];
  for (const name of utils) {
    for (const p of ['/usr/bin', '/bin']) {
      const full = join(p, name);
      if (existsSync(full)) {
        symlinkSync(full, join(out, name));
        break;
      }
    }
  }
  return out;
}

function runWithPty(command, answers, { cwd, env }) {
  const r = spawnSync('python3', ['-c', `
import os, pty, sys
master, slave = pty.openpty()
os.write(master, sys.stdin.buffer.read())
os.set_inheritable(master, True)
os.dup2(slave, 0)
os.execvp('bash', ['bash', '-euo', 'pipefail', '-c', sys.argv[1]])
`, command], { cwd, env, input: answers, encoding: 'utf8', timeout: 10000 });
  return { status: r.status, stdout: r.stdout, stderr: r.stderr, output: r.stdout + r.stderr };
}

test('ensure-deps.sh pinned versions match mise.toml and go.mod', () => {
  const depsSh = readFileSync(ENSURE_DEPS, 'utf8');
  const miseToml = readFileSync(join(REPO_ROOT, 'mise.toml'), 'utf8');
  const goMod = readFileSync(join(REPO_ROOT, 'go.mod'), 'utf8');

  const nodeDep = depsSh.match(/^TAHOMA_NODE_VERSION="([^"]+)"/m)?.[1];
  const goDep = depsSh.match(/^TAHOMA_GO_VERSION="([^"]+)"/m)?.[1];
  const nodeMise = miseToml.match(/^node\s*=\s*"([^"]+)"/m)?.[1];
  const goMise = miseToml.match(/^go\s*=\s*"([^"]+)"/m)?.[1];
  const goModVer = goMod.match(/^go\s+([0-9.]+)/m)?.[1];

  assert.ok(nodeDep, 'TAHOMA_NODE_VERSION must be set');
  assert.ok(goDep, 'TAHOMA_GO_VERSION must be set');
  assert.equal(nodeDep, nodeMise, 'ensure-deps.sh Node version must match mise.toml');
  assert.equal(goDep, goMise, 'ensure-deps.sh Go version must match mise.toml');
  assert.equal(goDep, goModVer, 'ensure-deps.sh Go version must match go.mod');

  for (const key of ['darwin-arm64', 'darwin-x64', 'linux-arm64', 'linux-x64']) {
    assert.match(depsSh, new RegExp(`${key}\\)\\s+printf '[0-9a-f]{64}'`), `missing Node SHA-256 for ${key}`);
  }
  for (const key of ['darwin-arm64', 'darwin-amd64', 'linux-amd64', 'linux-arm64']) {
    assert.match(depsSh, new RegExp(`${key}\\)\\s+printf '[0-9a-f]{64}'`), `missing Go SHA-256 for ${key}`);
  }
});

test('ensure-deps.sh uses mise when available and upgrades outdated Node', t => {
  const cwd = mkdtempSync(join(tmpdir(), 'tahoma-deps-mise-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  copyFileSync(join(REPO_ROOT, 'mise.toml'), join(cwd, 'mise.toml'));
  const bin = join(cwd, 'bin');
  const miseStore = join(cwd, 'mise-node', 'bin');
  mkdirSync(bin, { recursive: true });

  // Node 22.18 works for local adapters but is too old for the E2B image builder.
  writeFileSync(join(bin, 'node'), '#!/bin/sh\necho v22.18.0\n', { mode: 0o755 });
  writeFileSync(join(bin, 'npm'), '#!/bin/sh\necho 9.0.0\n', { mode: 0o755 });
  writeFileSync(join(bin, 'mise'), `#!/bin/sh
set -eu
case "$1 $2" in
  "which node")
    [ -x "${miseStore}/node" ] && echo "${miseStore}/node" && exit 0
    exit 1
    ;;
  "install node")
    mkdir -p "${miseStore}"
    printf '#!/bin/sh\\necho v22.24.0\\n' > "${miseStore}/node"
    printf '#!/bin/sh\\necho 10.9.0\\n' > "${miseStore}/npm"
    chmod +x "${miseStore}/node" "${miseStore}/npm"
    ;;
  *) exit 1 ;;
esac
`, { mode: 0o755 });

  const sys = isolatedBin(cwd);
  const r = spawnSync('bash', ['-euo', 'pipefail', '-c', `
    source "${ENSURE_DEPS}"
    _deps_node_ok
    TAHOMA_NODE_MIN_VERSION="$TAHOMA_IMAGE_NODE_MIN_VERSION" ensure_node
    printf 'node=%s path=%s\n' "$(node -v)" "$(command -v node)"
  `], { cwd, env: { PATH: `${bin}:${sys}`, HOME: cwd }, encoding: 'utf8' });
  assert.equal(r.status, 0, r.stderr);
  assert.equal(r.stdout.trim(), `node=v22.24.0 path=${miseStore}/node`);
});

test('ensure-deps.sh rejects valid archives with wrong SHA-256 without extracting or running binaries', t => {
  const cwd = mkdtempSync(join(tmpdir(), 'tahoma-deps-sha-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  const staging = join(cwd, 'staging');
  const archives = join(cwd, 'archives');
  const bin = join(cwd, 'bin');
  const canary = join(cwd, 'canary-executed');
  mkdirSync(join(staging, 'node-v22.24.0-linux-x64', 'bin'), { recursive: true });
  mkdirSync(join(staging, 'go', 'bin'), { recursive: true });
  mkdirSync(archives, { recursive: true });
  mkdirSync(bin, { recursive: true });

  // Build valid archives matching the expected layout whose binaries write a canary if executed.
  writeFileSync(join(staging, 'node-v22.24.0-linux-x64', 'bin', 'node'), `#!/bin/sh\ntouch "${canary}"\necho v22.24.0\n`, { mode: 0o755 });
  writeFileSync(join(staging, 'node-v22.24.0-linux-x64', 'bin', 'npm'), `#!/bin/sh\ntouch "${canary}"\necho 10.9.0\n`, { mode: 0o755 });
  writeFileSync(join(staging, 'go', 'bin', 'go'), `#!/bin/sh\ntouch "${canary}"\necho "go version go1.26.12 linux/amd64"\n`, { mode: 0o755 });

  const nodeTar = join(archives, 'node-v22.24.0-linux-x64.tar.gz');
  const goTar = join(archives, 'go1.26.12.linux-amd64.tar.gz');
  assert.equal(spawnSync('tar', ['-czf', nodeTar, '-C', staging, 'node-v22.24.0-linux-x64']).status, 0);
  assert.equal(spawnSync('tar', ['-czf', goTar, '-C', staging, 'go']).status, 0);

  writeFileSync(join(bin, 'curl'), `#!/bin/sh
set -eu
out=""
url=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    https://*) url="$1"; shift ;;
    *) shift ;;
  esac
done
cp "${archives}/$(basename "$url")" "$out"
`, { mode: 0o755 });

  const sys = isolatedBin(cwd);
  for (const tool of ['node', 'go']) {
    const r = spawnSync('bash', ['-euo', 'pipefail', '-c', `
      source "${ENSURE_DEPS}"
      ensure_${tool}
    `], {
      cwd,
      env: {
        PATH: `${bin}:${sys}`,
        HOME: cwd,
        TAHOMA_REPO_ROOT: cwd,
        TAHOMA_DEPS_OS: 'Linux',
        TAHOMA_DEPS_ARCH: 'x86_64',
      },
      encoding: 'utf8',
    });
    assert.notEqual(r.status, 0, `${tool} should fail checksum verification`);
    assert.match(r.stderr, /checksum mismatch/);
  }
  assert.ok(!existsSync(canary), 'tampered archive binary must never be executed');
  const toolsDir = join(cwd, 'data', 'tools');
  const leftover = existsSync(toolsDir) ? readdirSync(toolsDir) : [];
  assert.deepEqual(leftover, [], `expected no leftover files in data/tools, found: ${leftover}`);
});

test('ensure-deps.sh downloads, verifies, extracts, caches Node and Go, and clears stale GOROOT', t => {
  const cwd = mkdtempSync(join(tmpdir(), 'tahoma-deps-dl-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  const staging = join(cwd, 'staging');
  const archives = join(cwd, 'archives');
  const bin = join(cwd, 'bin');
  mkdirSync(join(staging, 'node-v22.24.0-linux-x64', 'bin'), { recursive: true });
  mkdirSync(join(staging, 'go', 'bin'), { recursive: true });
  mkdirSync(archives, { recursive: true });
  mkdirSync(bin, { recursive: true });

  writeFileSync(join(staging, 'node-v22.24.0-linux-x64', 'bin', 'node'), '#!/bin/sh\necho v22.24.0\n', { mode: 0o755 });
  writeFileSync(join(staging, 'node-v22.24.0-linux-x64', 'bin', 'npm'), '#!/bin/sh\necho 10.9.0\n', { mode: 0o755 });
  writeFileSync(join(staging, 'go', 'bin', 'go'), '#!/bin/sh\nif [ -n "${GOROOT:-}" ]; then echo "stale GOROOT=$GOROOT" >&2; exit 1; fi\necho "go version go1.26.12 linux/amd64"\n', { mode: 0o755 });

  const nodeTar = join(archives, 'node-v22.24.0-linux-x64.tar.gz');
  const goTar = join(archives, 'go1.26.12.linux-amd64.tar.gz');
  assert.equal(spawnSync('tar', ['-czf', nodeTar, '-C', staging, 'node-v22.24.0-linux-x64']).status, 0);
  assert.equal(spawnSync('tar', ['-czf', goTar, '-C', staging, 'go']).status, 0);

  const nodeSha = createHash('sha256').update(readFileSync(nodeTar)).digest('hex');
  const goSha = createHash('sha256').update(readFileSync(goTar)).digest('hex');
  const testScript = join(cwd, 'ensure-deps-test.sh');
  const patched = readFileSync(ENSURE_DEPS, 'utf8')
    .replace(/linux-x64\)\s+printf '[0-9a-f]{64}'/, `linux-x64)    printf '${nodeSha}'`)
    .replace(/linux-amd64\)\s+printf '[0-9a-f]{64}'/, `linux-amd64)  printf '${goSha}'`);
  writeFileSync(testScript, patched, { mode: 0o755 });

  const curlLog = join(cwd, 'curl.log');
  writeFileSync(join(bin, 'curl'), `#!/bin/sh
set -eu
out=""
url=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    https://*) url="$1"; shift ;;
    *) shift ;;
  esac
done
printf '%s\\n' "$url" >> "${curlLog}"
cp "${archives}/$(basename "$url")" "$out"
`, { mode: 0o755 });

  const sys = isolatedBin(cwd);
  const runEnv = {
    PATH: `${bin}:${sys}`,
    HOME: cwd,
    GOROOT: '/stale/goroot',
    TAHOMA_REPO_ROOT: cwd,
    TAHOMA_DEPS_OS: 'Linux',
    TAHOMA_DEPS_ARCH: 'x86_64',
  };

  // First run downloads and installs both tools into data/tools/.
  const first = spawnSync('bash', ['-euo', 'pipefail', '-c', `
    source "${testScript}"
    ensure_node
    ensure_go
    printf 'node=%s go=%s goroot=%s\n' "$(node -v)" "$(go version)" "\${GOROOT:-unset}"
  `], { cwd, env: runEnv, encoding: 'utf8' });
  assert.equal(first.status, 0, first.stderr);
  assert.equal(first.stdout.trim(), 'node=v22.24.0 go=go version go1.26.12 linux/amd64 goroot=unset');
  const firstDownloads = readFileSync(curlLog, 'utf8').trim().split('\n');
  assert.deepEqual(firstDownloads, [
    'https://nodejs.org/dist/v22.24.0/node-v22.24.0-linux-x64.tar.gz',
    'https://dl.google.com/go/go1.26.12.linux-amd64.tar.gz',
  ]);

  // Second run reuses data/tools/ without calling curl again.
  const second = spawnSync('bash', ['-euo', 'pipefail', '-c', `
    source "${testScript}"
    ensure_node
    ensure_go
    printf 'node=%s go=%s\n' "$(node -v)" "$(go version)"
  `], { cwd, env: runEnv, encoding: 'utf8' });
  assert.equal(second.status, 0, second.stderr);
  assert.equal(second.stdout.trim(), 'node=v22.24.0 go=go version go1.26.12 linux/amd64');
  assert.equal(readFileSync(curlLog, 'utf8').trim().split('\n').length, 2, 'cached tools must not re-download');
});

test('ensure_docker auto-starts Docker on macOS and reports clear errors when unavailable', t => {
  const cwd = mkdtempSync(join(tmpdir(), 'tahoma-deps-docker-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  const bin = join(cwd, 'bin');
  const apps = join(cwd, 'Applications');
  mkdirSync(bin, { recursive: true });
  mkdirSync(join(apps, 'Docker.app'), { recursive: true });
  mkdirSync(join(apps, 'OrbStack.app'), { recursive: true });

  const sys = isolatedBin(cwd);

  // 1. Missing docker CLI prints actionable install guidance.
  const missing = spawnSync('bash', ['-euo', 'pipefail', '-c', `source "${ENSURE_DEPS}" && ensure_docker`], {
    cwd,
    env: { PATH: sys, HOME: cwd, TAHOMA_DEPS_OS: 'Darwin' },
    encoding: 'utf8',
  });
  assert.notEqual(missing.status, 0);
  assert.match(missing.stderr, /missing required command: docker/);
  assert.match(missing.stderr, /Docker Desktop.*OrbStack.*Colima/);

  // 2. Stopped Docker on macOS honors docker context (orbstack -> OrbStack.app) and waits until ready.
  const readyMarker = join(cwd, 'docker-ready');
  const openLog = join(cwd, 'open.log');
  writeFileSync(join(bin, 'open'), `#!/bin/sh
printf '%s\\n' "$*" > "${openLog}"
touch "${readyMarker}"
`, { mode: 0o755 });
  writeFileSync(join(bin, 'docker'), `#!/bin/sh
case "$1" in
  context) echo "orbstack" ;;
  info) [ -f "${readyMarker}" ] ;;
  compose) echo "Docker Compose version v2.30.0" ;;
esac
`, { mode: 0o755 });

  const started = spawnSync('bash', ['-euo', 'pipefail', '-c', `source "${ENSURE_DEPS}" && ensure_docker`], {
    cwd,
    env: {
      PATH: `${bin}:${sys}`,
      HOME: cwd,
      TAHOMA_DEPS_OS: 'Darwin',
      TAHOMA_DOCKER_APP_DIR: apps,
      TAHOMA_DOCKER_START_TIMEOUT: '5',
    },
    encoding: 'utf8',
  });
  assert.equal(started.status, 0, started.stderr);
  assert.equal(readFileSync(openLog, 'utf8').trim(), `-g -a ${apps}/OrbStack.app`);

  // 3. Stopped Docker on Linux fails cleanly without trying to launch a macOS app.
  rmSync(readyMarker);
  const linux = spawnSync('bash', ['-euo', 'pipefail', '-c', `source "${ENSURE_DEPS}" && ensure_docker`], {
    cwd,
    env: {
      PATH: `${bin}:${sys}`,
      HOME: cwd,
      TAHOMA_DEPS_OS: 'Linux',
      TAHOMA_DOCKER_APP_DIR: apps,
    },
    encoding: 'utf8',
  });
  assert.notEqual(linux.status, 0);
  assert.match(linux.stderr, /Docker daemon is not running/);
});

test('dev-machine.sh uses managed Go and Node from data/tools and passes Node on daemon PATH', t => {
  const cwd = mkdtempSync(join(tmpdir(), 'tahoma-machine-deps-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  const dir = join(cwd, 'data', 'dev-machine');
  const goBin = join(cwd, 'data', 'tools', 'go-1.26.12', 'bin');
  const nodeBin = join(cwd, 'data', 'tools', 'node-v22.24.0', 'bin');
  const bin = join(cwd, 'bin');
  mkdirSync(dir, { recursive: true });
  mkdirSync(goBin, { recursive: true });
  mkdirSync(nodeBin, { recursive: true });
  mkdirSync(bin, { recursive: true });
  mkdirSync(join(cwd, 'images', 'e2b', 'tools'), { recursive: true });
  writeFileSync(join(dir, 'name'), 'dev-test\n');
  writeFileSync(join(cwd, 'images', 'e2b', 'tools', 'package.json'), '{"dependencies":{"@agentclientprotocol/claude-agent-acp":"0.115.1"}}\n');
  writeFileSync(join(cwd, 'images', 'e2b', 'tools', 'package-lock.json'), '{"name":"lock"}\n');

  const daemonEnv = join(cwd, 'daemon-path.txt');
  writeFileSync(join(goBin, 'go'), `#!/bin/sh
if [ "$1" = "version" ]; then
  echo "go version go1.26.12 linux/amd64"
  exit 0
fi
if [ "$1" = "build" ] && [ "$2" = "-o" ]; then
  out="$3"
  cat > "$out" <<'EOF'
#!/bin/sh
printf '%s\\n' "$PATH" > "${daemonEnv}"
sleep 5
EOF
  chmod +x "$out"
  exit 0
fi
exit 1
`, { mode: 0o755 });
  writeFileSync(join(nodeBin, 'node'), `#!/bin/sh
if [ "$1" = "-v" ]; then echo "v22.24.0"; exit 0; fi
echo '{"dependencies":{"@agentclientprotocol/claude-agent-acp":"0.115.1"}}'
`, { mode: 0o755 });
  writeFileSync(join(nodeBin, 'npm'), `#!/bin/sh
prefix=""
while [ "$#" -gt 0 ]; do
  if [ "$1" = "--prefix" ]; then prefix="$2"; shift 2; else shift; fi
done
mkdir -p "$prefix/node_modules/.bin"
printf '#!/bin/sh\\nexit 0\\n' > "$prefix/node_modules/.bin/claude-agent-acp"
chmod +x "$prefix/node_modules/.bin/claude-agent-acp"
`, { mode: 0o755 });
  writeFileSync(join(bin, 'docker'), `#!/bin/sh
case "$*" in
  "compose ps -q tahoma") echo "cid-1" ;;
  "compose port tahoma 8080") echo "127.0.0.1:8080" ;;
  "compose exec -T tahoma sh -ec "*) echo "claude" ;;
  "compose exec -T tahoma tahoma-entrypoint.sh add-machine dev-test")
    echo "run: TAHOMA_MACHINE_TOKEN=tok-secret ./tahoma machine"
    ;;
  *) exit 1 ;;
esac
`, { mode: 0o755 });

  const sys = isolatedBin(cwd);
  const script = fileURLToPath(new URL('../dev-machine.sh', import.meta.url));
  const r = spawnSync('bash', [script, 'start'], {
    cwd,
    env: { PATH: `${bin}:${sys}`, HOME: cwd, TAHOMA_REPO_ROOT: cwd },
    encoding: 'utf8',
  });
  t.after(() => {
    const pidFile = join(dir, 'pid');
    if (existsSync(pidFile)) {
      const pid = Number(readFileSync(pidFile, 'utf8').trim().split(/\s+/)[0]);
      if (pid > 0) {
        try { process.kill(pid); } catch {}
      }
    }
  });
  assert.equal(r.status, 0, r.stderr);
  assert.match(r.stdout, /Local machine dev-test started/);
  const pathSeen = readFileSync(daemonEnv, 'utf8').trim();
  assert.ok(pathSeen.split(':').includes(nodeBin), `expected daemon PATH to include ${nodeBin}, got: ${pathSeen}`);
  assert.ok(pathSeen.includes(join(dir, 'claude', 'node_modules', '.bin')));
});

test('ensure-deps.sh prompts interactively with install options and supports brew or cancel', t => {
  const cwd = mkdtempSync(join(tmpdir(), 'tahoma-deps-pty-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  copyFileSync(join(REPO_ROOT, 'mise.toml'), join(cwd, 'mise.toml'));
  const bin = join(cwd, 'bin');
  const brewPrefix = join(cwd, 'homebrew');
  mkdirSync(bin, { recursive: true });
  mkdirSync(join(brewPrefix, 'bin'), { recursive: true });

  writeFileSync(join(bin, 'mise'), '#!/bin/sh\nexit 1\n', { mode: 0o755 });
  writeFileSync(join(bin, 'brew'), `#!/bin/sh
case "$1 $2" in
  "list --formula") exit 1 ;;
  "install node")
    printf '#!/bin/sh\\necho v22.24.0\\n' > "${brewPrefix}/bin/node"
    printf '#!/bin/sh\\necho 10.9.0\\n' > "${brewPrefix}/bin/npm"
    chmod +x "${brewPrefix}/bin/node" "${brewPrefix}/bin/npm"
    ;;
  "--prefix"*) echo "${brewPrefix}" ;;
esac
`, { mode: 0o755 });

  const sys = isolatedBin(cwd);
  const env = {
    PATH: `${bin}:${sys}`,
    HOME: cwd,
    TAHOMA_REPO_ROOT: cwd,
    TAHOMA_DEPS_OS: 'Linux',
    TAHOMA_DEPS_ARCH: 'x86_64',
  };

  // Options shown: 1) mise, 2) repo-local, 3) Homebrew, 4) Cancel.
  // Pick 4 (Cancel) first.
  const canceled = runWithPty(`source "${ENSURE_DEPS}" && ensure_node`, '4\n', { cwd, env });
  assert.notEqual(canceled.status, 0);
  assert.match(canceled.output, /1\) Install with mise/);
  assert.match(canceled.output, /2\) Install repo-local/);
  assert.match(canceled.output, /3\) Install globally with Homebrew/);
  assert.match(canceled.output, /4\) Cancel/);
  assert.match(canceled.output, /setup canceled/);

  // Pick 3 (Homebrew) next.
  const viaBrew = runWithPty(`source "${ENSURE_DEPS}" && ensure_node && node -v`, '3\n', { cwd, env });
  assert.equal(viaBrew.status, 0, viaBrew.output);
  assert.match(viaBrew.stdout, /v22\.24\.0/);
});

test('ensure_docker prompts interactively on macOS to pick a runtime or cancel', t => {
  const cwd = mkdtempSync(join(tmpdir(), 'tahoma-deps-docker-pty-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  const bin = join(cwd, 'bin');
  const apps = join(cwd, 'Applications');
  mkdirSync(bin, { recursive: true });
  mkdirSync(join(apps, 'Docker.app'), { recursive: true });
  mkdirSync(join(apps, 'OrbStack.app'), { recursive: true });

  const readyMarker = join(cwd, 'docker-ready');
  const openLog = join(cwd, 'open.log');
  writeFileSync(join(bin, 'open'), `#!/bin/sh
printf '%s\\n' "$*" > "${openLog}"
touch "${readyMarker}"
`, { mode: 0o755 });
  writeFileSync(join(bin, 'docker'), `#!/bin/sh
case "$1" in
  context) echo "orbstack" ;;
  info) [ -f "${readyMarker}" ] ;;
  compose) echo "Docker Compose version v2.30.0" ;;
esac
`, { mode: 0o755 });

  const sys = isolatedBin(cwd);
  const env = {
    PATH: `${bin}:${sys}`,
    HOME: cwd,
    TAHOMA_DEPS_OS: 'Darwin',
    TAHOMA_DOCKER_APP_DIR: apps,
    TAHOMA_DOCKER_START_TIMEOUT: '5',
  };

  // Option 1 is Start OrbStack (active context), Option 2 is Start Docker Desktop, Option 3 is Cancel.
  const canceled = runWithPty(`source "${ENSURE_DEPS}" && ensure_docker`, '3\n', { cwd, env });
  assert.notEqual(canceled.status, 0);
  assert.match(canceled.output, /1\) Start OrbStack/);
  assert.match(canceled.output, /2\) Start Docker Desktop/);
  assert.match(canceled.output, /3\) Cancel/);
  assert.ok(!existsSync(openLog), 'cancel must not launch any Docker runtime');

  // Choose Option 2 (Docker Desktop).
  const started = runWithPty(`source "${ENSURE_DEPS}" && ensure_docker`, '2\n', { cwd, env });
  assert.equal(started.status, 0, started.output);
  assert.equal(readFileSync(openLog, 'utf8').trim(), `-g -a ${apps}/Docker.app`);
});

test('TAHOMA_NO_AUTO_INSTALL=1 disables automatic tool installation', t => {
  const cwd = mkdtempSync(join(tmpdir(), 'tahoma-deps-noauto-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  const sys = isolatedBin(cwd);
  for (const tool of ['node', 'go']) {
    const r = spawnSync('bash', ['-euo', 'pipefail', '-c', `source "${ENSURE_DEPS}" && ensure_${tool}`], {
      cwd,
      env: {
        PATH: sys,
        HOME: cwd,
        TAHOMA_REPO_ROOT: cwd,
        TAHOMA_NO_AUTO_INSTALL: '1',
      },
      encoding: 'utf8',
    });
    assert.notEqual(r.status, 0);
    assert.match(r.stderr, /TAHOMA_NO_AUTO_INSTALL=1/);
  }
});

test('ensure_docker preserves newly installed or app-bundle Docker CLI on caller PATH', t => {
  const cwd = mkdtempSync(join(tmpdir(), 'tahoma-deps-docker-path-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  const bin = join(cwd, 'bin');
  const apps = join(cwd, 'Applications');
  const dockerBinDir = join(apps, 'Docker.app', 'Contents', 'Resources', 'bin');
  const readyMarker = join(cwd, 'docker-ready');
  mkdirSync(bin, { recursive: true });
  mkdirSync(apps, { recursive: true });

  writeFileSync(join(bin, 'open'), `#!/bin/sh
touch "${readyMarker}"
`, { mode: 0o755 });
  writeFileSync(join(bin, 'brew'), `#!/bin/sh
case "$1 $2 $3" in
  "install --cask docker")
    mkdir -p "${dockerBinDir}"
    cat > "${dockerBinDir}/docker" <<'EOF'
#!/bin/sh
case "$1" in
  info) [ -f "${readyMarker}" ] ;;
  compose) echo "Docker Compose version v2.30.0" ;;
  --version) echo "Docker version 29.0.0" ;;
esac
EOF
    chmod +x "${dockerBinDir}/docker"
    ;;
  "--prefix"*) echo "${cwd}/homebrew" ;;
esac
`, { mode: 0o755 });

  const sys = isolatedBin(cwd);
  const env = {
    PATH: `${bin}:${sys}`,
    HOME: cwd,
    TAHOMA_DEPS_OS: 'Darwin',
    TAHOMA_DOCKER_APP_DIR: apps,
    TAHOMA_DOCKER_START_TIMEOUT: '5',
  };

  // Option 2 installs Docker Desktop via Homebrew; docker must stay on PATH in the same shell.
  const installed = runWithPty(`source "${ENSURE_DEPS}" && ensure_docker && command -v docker`, '2\n', { cwd, env });
  assert.equal(installed.status, 0, installed.output);
  assert.equal(installed.stdout.trim(), join(dockerBinDir, 'docker'));

  // On a subsequent shell where Docker.app is already installed outside PATH, ensure_docker finds it without brew.
  const discovered = spawnSync('bash', ['-euo', 'pipefail', '-c', `source "${ENSURE_DEPS}" && ensure_docker && command -v docker`], {
    cwd,
    env: {
      PATH: sys,
      HOME: cwd,
      TAHOMA_DEPS_OS: 'Darwin',
      TAHOMA_DOCKER_APP_DIR: apps,
    },
    encoding: 'utf8',
  });
  assert.equal(discovered.status, 0, discovered.stderr);
  assert.equal(discovered.stdout.trim(), join(dockerBinDir, 'docker'));
});
