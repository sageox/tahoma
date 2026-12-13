// Pins scripts/ci/acp-handshake.sh's --check-output, default-mode probes, and relay.go refusal text.
//
//   node --test scripts/ci/acp-handshake.test.mjs
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { chmodSync, mkdirSync, mkdtempSync, readFileSync, realpathSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { after, describe, it } from 'node:test';
import { fileURLToPath } from 'node:url';

const DIR = dirname(fileURLToPath(import.meta.url));
const SCRIPT = join(DIR, 'acp-handshake.sh');
const RELAY = join(DIR, '..', '..', 'internal', 'acp', 'relay.go');
const scratch = realpathSync(mkdtempSync(join(tmpdir(), 'acp-handshake-test-')));
after(() => rmSync(scratch, { recursive: true, force: true }));

let n = 0;
function check(adapter, rc, text) {
  const file = join(scratch, `out-${++n}.txt`);
  writeFileSync(file, text, 'utf8');
  return spawnSync('sh', [SCRIPT, '--check-output', adapter, String(rc), file], { encoding: 'utf8' });
}

const VALID = {
  'codex-acp': 'the agent offers these ways to sign in: OpenAI API key (api-key)\nthe agent needs a sign-in',
  agy: 'the agent offers these ways to sign in: Gemini API key (gemini-api-key)\nthe agent needs a sign-in',
  'claude-agent-acp': "the agent offers no model `__tahoma_probe__`: set the coworker's model",
  opencode: "the agent offers no model `__tahoma_probe__`: set the coworker's model",
};

describe('acp-handshake.sh', () => {
  it('accepts valid probe refusal outputs and alternative model/auth gates', () => {
    for (const [adapter, out] of Object.entries(VALID)) assert.equal(check(adapter, 1, out).status, 0);
    for (const adapter of ['claude-agent-acp', 'opencode']) {
      assert.equal(check(adapter, 1, "the agent offers no choice of model, so it can't run").status, 0);
      assert.equal(check(adapter, 1, 'new session: the agent needs a sign-in').status, 0);
    }
  });

  it('rejects exit 0, timeout 124, empty or incomplete output, and bad invocations', () => {
    assert.match(check('codex-acp', 0, VALID['codex-acp']).stderr, /expected non-zero exit code/);
    assert.match(check('agy', 124, VALID.agy).stderr, /timed out/);
    for (const [adapter, bad] of [
      ['codex-acp', 'the agent offers these ways to sign in: chatgpt\nthe agent needs a sign-in'],
      ['codex-acp', 'api-key\nthe agent needs a sign-in'],
      ['codex-acp', 'the agent offers these ways to sign in: api-key'],
      ['agy', 'the agent needs a sign-in'],
      ['claude-agent-acp', ''],
      ['opencode', 'the agent offers no model `other-model`'],
    ]) assert.notEqual(check(adapter, 1, bad).status, 0, `${adapter}: ${bad}`);
    assert.equal(check('bogus-adapter', 1, 'x').status, 2);
    assert.equal(spawnSync('sh', [SCRIPT, '--unknown'], { encoding: 'utf8' }).status, 2);
  });

  it('default mode scrubs auth env, sets probe/opencode env, uses temp workdir, handles timeout, and fails on error', () => {
    const binDir = join(scratch, 'bin');
    const log = join(scratch, 'probes.log');
    mkdirSync(binDir, { recursive: true });
    const UNSET = [
      'ANTHROPIC_API_KEY', 'ANTHROPIC_AUTH_TOKEN', 'CLAUDE_CODE_OAUTH_TOKEN', 'CODEX_API_KEY',
      'OPENAI_API_KEY', 'GEMINI_API_KEY', 'API_KEY', 'GOOGLE_API_KEY', 'GOOGLE_CLOUD_PROJECT', 'GOOGLE_APPLICATION_CREDENTIALS',
    ];
    writeFileSync(join(binDir, 'timeout'), '#!/bin/sh\nwhile [ "$#" -gt 0 ]; do case "$1" in -k) shift 2 ;; -*) shift ;; *) shift; break ;; esac; done\nexec "$@"\n');
    chmodSync(join(binDir, 'timeout'), 0o755);
    const tahoma = join(binDir, 'tahoma');
    writeFileSync(tahoma, `#!/bin/sh
env_leaks="${UNSET.map((v) => `\${${v}:+leak:${v}}`).join('')}"
printf 'cwd=%s leaks=%s model=%s pw=%s fetch=%s upd=%s args=%s\\n' \\
  "$(pwd -P)" "$env_leaks" "\${TAHOMA_ACP_MODEL:-}" "\${OPENCODE_SERVER_PASSWORD:-}" \\
  "\${OPENCODE_DISABLE_MODELS_FETCH:-}" "\${OPENCODE_DISABLE_AUTOUPDATE:-}" "$*" >> "${log}"
case " $* " in
  *" -- codex-acp "*) printf '%s\\n' 'the agent offers these ways to sign in: api-key' 'the agent needs a sign-in'; exit 1 ;;
  *" -- agy acp "*) printf '%s\\n' 'the agent offers these ways to sign in: gemini-api-key' 'the agent needs a sign-in'; exit 1 ;;
  *" -- claude-agent-acp "*|*" -- opencode acp "*) printf '%s\\n' 'the agent offers no model \`__tahoma_probe__\`'; exit 1 ;;
  *) exit 1 ;;
esac\n`);
    chmodSync(tahoma, 0o755);
    const dirtyEnv = Object.fromEntries(UNSET.map((k) => [k, `secret-${k}`]));
    const env = { ...dirtyEnv, PATH: `${binDir}:${process.env.PATH}`, TMPDIR: process.env.TMPDIR };
    const res = spawnSync('sh', [SCRIPT], { cwd: scratch, encoding: 'utf8', env });
    assert.equal(res.status, 0, res.stdout + res.stderr);
    const lines = readFileSync(log, 'utf8').trim().split('\n');
    assert.equal(lines.length, 4);
    for (const line of lines) {
      assert.match(line, / leaks= model=__tahoma_probe__ pw=tahoma-handshake-probe fetch=1 upd=1 /);
      assert.ok(!line.startsWith(`cwd=${scratch} `), line);
    }
    assert.match(lines[0], /args=acp-turn --prompt probe -- codex-acp$/);
    assert.match(lines[1], /args=acp-turn --prompt probe -- agy acp$/);
    assert.match(lines[2], /args=acp-turn --refuse-permissions --mode bypassPermissions --prompt probe -- claude-agent-acp$/);
    assert.match(lines[3], /args=acp-turn --prompt probe -- opencode acp --hostname 127\.0\.0\.1 --mdns=false$/);
    writeFileSync(tahoma, '#!/bin/sh\necho "initialize: EOF"\nexit 1\n');
    assert.notEqual(spawnSync('sh', [SCRIPT], { cwd: scratch, encoding: 'utf8', env }).status, 0);
  });

  it('pins refusal substrings grepped by acp-handshake.sh against internal/acp/relay.go', () => {
    const relay = readFileSync(RELAY, 'utf8');
    const sh = readFileSync(SCRIPT, 'utf8');
    for (const [shSub, relaySub] of [
      ['the agent offers these ways to sign in:', 'the agent offers these ways to sign in:'],
      ['the agent needs a sign-in', 'the agent needs a sign-in'],
      ['the agent offers no choice of model', 'the agent offers no choice of model'],
      ['the agent offers no model `__tahoma_probe__`', 'the agent offers no model `%s`'],
    ]) {
      assert.ok(sh.includes(shSub), `acp-handshake.sh missing ${shSub}`);
      assert.ok(relay.includes(relaySub), `relay.go missing ${relaySub}`);
    }
  });
});
