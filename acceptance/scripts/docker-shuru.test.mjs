// Unit tests for docker-shuru's `checkpoint list` subcommand, exercising exact NAME header output,
// prefix stripping, deduplication/sorting, empty image lists, invalid args, and Docker failures.
//
//   node --test acceptance/scripts/docker-shuru.test.mjs
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { chmodSync, existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { delimiter, dirname, join } from 'node:path';
import { after, describe, it } from 'node:test';
import { fileURLToPath } from 'node:url';

const SCRIPT = join(dirname(fileURLToPath(import.meta.url)), 'docker-shuru.mjs');
const scratch = mkdtempSync(join(tmpdir(), 'docker-shuru-test-'));
after(() => rmSync(scratch, { recursive: true, force: true }));

let counter = 0;

/** Invokes docker-shuru.mjs with a fake `docker` binary prepended to PATH. */
function runDockerShuru(args, { stdout = '', stderr = '', exitCode = 0 } = {}) {
  counter += 1;
  const caseDir = join(scratch, `case-${counter}`);
  const binDir = join(caseDir, 'bin');
  const argsFile = join(caseDir, 'docker-args.json');
  mkdirSync(binDir, { recursive: true });

  const fakeDocker = join(binDir, 'docker');
  writeFileSync(
    fakeDocker,
    `#!/bin/sh
exec "${process.execPath}" -e '
const fs = require("node:fs");
fs.writeFileSync(process.env.FAKE_DOCKER_ARGS_FILE, JSON.stringify(process.argv.slice(1)));
process.stdout.write(process.env.FAKE_DOCKER_STDOUT || "");
process.stderr.write(process.env.FAKE_DOCKER_STDERR || "");
process.exit(Number(process.env.FAKE_DOCKER_EXIT || "0"));
' "$@"
`,
  );
  chmodSync(fakeDocker, 0o755);

  const result = spawnSync(process.execPath, [SCRIPT, ...args], {
    encoding: 'utf8',
    env: {
      ...process.env,
      PATH: `${binDir}${delimiter}${process.env.PATH ?? ''}`,
      FAKE_DOCKER_ARGS_FILE: argsFile,
      FAKE_DOCKER_STDOUT: stdout,
      FAKE_DOCKER_STDERR: stderr,
      FAKE_DOCKER_EXIT: String(exitCode),
    },
  });

  const recordedArgs = existsSync(argsFile) ? JSON.parse(readFileSync(argsFile, 'utf8')) : null;
  return { status: result.status, stdout: result.stdout, stderr: result.stderr, recordedArgs };
}

describe('docker-shuru checkpoint list', () => {
  it('prints sorted unique checkpoint names with prefix stripped under NAME header', () => {
    const res = runDockerShuru(['checkpoint', 'list'], {
      stdout: [
        'sageox-attest/attest-base-98518902',
        'sageox-attest/attest-base-bf19b33d',
        'sageox-attest/attest-base-98518902',
        '  sageox-attest/custom-layer  ',
        'sageox-attest/',
        'unrelated/repo',
        '<none>',
        '',
      ].join('\n'),
    });

    assert.equal(res.status, 0);
    assert.equal(res.stderr, '');
    assert.equal(res.stdout, 'NAME\nattest-base-98518902\nattest-base-bf19b33d\ncustom-layer\n');
    assert.deepEqual(res.recordedArgs, [
      'images',
      '--format',
      '{{.Repository}}',
      '--filter',
      'reference=sageox-attest/*',
    ]);
  });

  it('prints only the NAME header when no matching session images exist', () => {
    const res = runDockerShuru(['checkpoint', 'list'], { stdout: '' });

    assert.equal(res.status, 0);
    assert.equal(res.stderr, '');
    assert.equal(res.stdout, 'NAME\n');
    assert.deepEqual(res.recordedArgs, [
      'images',
      '--format',
      '{{.Repository}}',
      '--filter',
      'reference=sageox-attest/*',
    ]);
  });

  it('rejects invalid checkpoint subcommands or trailing arguments with exit 2', () => {
    for (const args of [['checkpoint'], ['checkpoint', 'create', 'foo'], ['checkpoint', 'list', 'extra']]) {
      const res = runDockerShuru(args);
      assert.equal(res.status, 2, `args=${JSON.stringify(args)}`);
      assert.match(res.stderr, /checkpoint serves only list/);
      assert.equal(res.stdout, '');
      assert.equal(res.recordedArgs, null);
    }
  });

  it('exits 1 and reports Docker errors on stderr', () => {
    const res = runDockerShuru(['checkpoint', 'list'], {
      exitCode: 1,
      stderr: 'permission denied while trying to connect to the Docker daemon socket\n',
    });

    assert.equal(res.status, 1);
    assert.equal(res.stdout, '');
    assert.match(res.stderr, /docker-shuru: cannot list session images: permission denied/);
  });
});
