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
  const gem = runNoTty(['--non-interactive', '--no-start', '--host-agent', 'gemini', '--allow-host-access']);
  assert.equal(gem.status, 0, gem.output);
  assert.match(gem.env, /TAHOMA_DEFAULT_HARNESS='acp'/);
  assert.match(gem.env, /TAHOMA_DEFAULT_ACP_COMMAND='gemini --acp'/);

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
