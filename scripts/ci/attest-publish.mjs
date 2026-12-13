#!/usr/bin/env node
// Publish a frozen Attest export (`node acceptance/scripts/run.mjs export`) to SageOx with a
// pinned, checksum-verified `ox` (scripts/lib/ox-release.mjs).
//
//   SAGEOX_TOKEN=... node scripts/ci/attest-publish.mjs [--export attest-export] [--out attest-publication] [--ox-bin <path>]
//
// Run it from anywhere inside the checkout. It resolves the repository root from its own location
// (scripts/ci/ -> root) for the committed `.sageox/config.json` and as ox's working directory:
// ox finds the repo through that file and `.git`, and reads nothing else from the checkout (it
// publishes the frozen export only).
//
// PUBLISHING NEVER DECIDES A VERDICT. Without SAGEOX_TOKEN this prints a notice and exits 0,
// which is a visible skip, not a green claim. A publish that does not end in `published` exits 1;
// bdd.yml gives the job `continue-on-error`, so that reads as a warning on the run and cannot
// turn the BDD run red.
//
// `ox attest publish` EXITS 0 ON A REJECTED RUN. It polls the server until the run leaves
// `uploading`/`processing` and returns whatever it ended as, so this reads the JSON `status`
// itself and succeeds only on `published`.
//
// THE TOKEN is passed to ox in the environment and appears nowhere else: not in an argument,
// not in the summary, and any output of ox is scrubbed of it before it is printed.
//
// Exit codes: 0 published or skipped for want of a token, 1 not published, 2 bad arguments.
import { spawnSync } from 'node:child_process';
import { appendFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import process from 'node:process';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { parseArgs } from 'node:util';
import { installOx } from '../lib/ox-release.mjs';

/**
 * ox polls the server with no client-side timeout, so a stuck publish would hold the job until
 * the job's own timeout. Processing a run this size takes seconds.
 */
const PUBLISH_TIMEOUT_MS = 7 * 60_000;
const DEFAULT_ENDPOINT = 'https://sageox.ai';
/** This checkout's root, from where this file lives, never from the caller's directory. */
export const REPO_ROOT = resolve(dirname(fileURLToPath(import.meta.url)), '..', '..');

/** Replaces every occurrence of a secret so output is safe to print. */
export function redact(text, secret) {
  if (!secret) return text;
  return text.split(secret).join('***');
}

/**
 * ox prints its `--json` result as the last line of stdout. Anything before it (a notice from
 * ox itself) is not part of the contract, so scan from the end.
 *
 * @returns {{run_id?: string, status?: string, url?: string, archive_sha256?: string, journal?: string}|null}
 */
export function parsePublishResult(stdout) {
  const lines = String(stdout).split('\n').map((line) => line.trim()).filter(Boolean);
  for (const line of lines.reverse()) {
    if (!line.startsWith('{')) continue;
    try {
      const parsed = JSON.parse(line);
      if (parsed && typeof parsed === 'object' && 'status' in parsed) return parsed;
    } catch {
      // not the result line
    }
  }
  return null;
}

/** The report page for a run: `<endpoint>/repo/<repo_id>/attest/runs/<run_id>`. */
export function reportUrl({ endpoint, repoId, runId }) {
  return `${endpoint.replace(/\/+$/, '')}/repo/${repoId}/attest/runs/${runId}`;
}

/** `repo_id` and `endpoint` from the committed `.sageox/config.json` (what ox itself reads). */
export function readRepoConfig(root) {
  const config = JSON.parse(readFileSync(join(root, '.sageox', 'config.json'), 'utf8'));
  if (typeof config.repo_id !== 'string' || !/^repo_[0-9a-f-]+$/.test(config.repo_id)) {
    throw new Error('.sageox/config.json has no repo_id: run `ox init` in this repository first');
  }
  return {
    repoId: config.repo_id,
    endpoint: typeof config.endpoint === 'string' && config.endpoint ? config.endpoint : DEFAULT_ENDPOINT,
  };
}

function note(level, message) {
  const text = message.replace(/\r?\n/g, ' ');
  process.stdout.write(process.env.GITHUB_ACTIONS ? `::${level}::${text}\n` : `${level}: ${text}\n`);
}

function summary(markdown) {
  if (process.env.GITHUB_STEP_SUMMARY) appendFileSync(process.env.GITHUB_STEP_SUMMARY, `${markdown}\n`);
}

function parse(argv) {
  try {
    return parseArgs({
      args: argv,
      strict: true,
      options: {
        export: { type: 'string', default: 'attest-export' },
        out: { type: 'string', default: 'attest-publication' },
        'ox-bin': { type: 'string' },
      },
    }).values;
  } catch (error) {
    process.stderr.write(`attest-publish: ${error instanceof Error ? error.message : error}\n`);
    process.exit(2);
  }
}

/**
 * Applies the one rule to ox's answer. `published` is null when ox said nothing readable.
 * Returns the exit code, and has already said why.
 */
function judge({ published, failure, token, config }) {
  if (failure === undefined && published?.status === 'published') {
    const url = published.url || reportUrl({ ...config, runId: published.run_id });
    summary(`### SageOx Attest\n\nPublished run \`${published.run_id}\`: [open the report](${url})`);
    process.stdout.write(`attest-publish: published ${published.run_id} -> ${url}\n`);
    return 0;
  }
  const status = published?.status ?? failure ?? 'no result';
  const detail = redact(failure ?? '', token).split('\n').slice(-4).join(' ').slice(0, 600);
  const link = published?.run_id ? ` ${published.url || reportUrl({ ...config, runId: published.run_id })}` : '';
  note('warning', `SageOx Attest did not publish this run (${status}).${link} ${detail}`.trim());
  summary(
    `### SageOx Attest\n\n**Not published** (${status}). This never changes the BDD verdict.\n\n` +
      (link ? `Run page:${link}\n\n` : '') +
      (detail ? `\`\`\`\n${detail}\n\`\`\`` : ''),
  );
  return 1;
}

async function main() {
  const options = parse(process.argv.slice(2));
  const token = process.env.SAGEOX_TOKEN ?? '';
  const config = readRepoConfig(REPO_ROOT);

  if (token.trim() === '') {
    note('notice', 'SAGEOX_TOKEN is not set, so this BDD run was not published to SageOx Attest');
    summary('### SageOx Attest\n\nNot published: `SAGEOX_TOKEN` is not set for this repository.');
    return 0;
  }

  const exportDir = resolve(options.export);
  const outDir = resolve(options.out);
  if (!existsSync(join(exportDir, 'run.json'))) {
    note('warning', `${exportDir}/run.json does not exist: the export step produced nothing to publish`);
    summary('### SageOx Attest\n\nNot published: the export step produced no `run.json`.');
    return 1;
  }
  mkdirSync(outDir, { recursive: true });

  const ox = options['ox-bin'] ?? (await installOx({ dir: mkdtempSync(join(tmpdir(), 'ox-release-')) }));
  const result = spawnSync(ox, ['attest', 'publish', '--from', exportDir, '--out', outDir, '--json', '--no-input'], {
    cwd: REPO_ROOT,
    env: process.env,
    encoding: 'utf8',
    timeout: PUBLISH_TIMEOUT_MS,
    killSignal: 'SIGKILL',
    maxBuffer: 8 * 1024 * 1024,
  });
  const published = parsePublishResult(redact(result.stdout ?? '', token));
  const stderr = redact(result.stderr ?? '', token).trim();
  const failure = result.error
    ? String(result.error.message)
    : result.status !== 0
      ? stderr || `exit ${result.status}`
      : undefined;
  return judge({ published, failure, token, config });
}

if (import.meta.url === pathToFileURL(process.argv[1] ?? '').href) {
  main().then(
    (code) => process.exit(code),
    (error) => {
      const message = redact(error instanceof Error ? error.message : String(error), process.env.SAGEOX_TOKEN ?? '');
      note('warning', `SageOx Attest publish failed: ${message}`);
      summary('### SageOx Attest\n\n**Not published.** This never changes the BDD verdict.');
      process.exit(1);
    },
  );
}
