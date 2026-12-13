// Golden conformance suite using real @ag-ui/client HttpAgent against Tahoma's
// /agui/{coworker} SSE endpoint (internal/tahoma/agui_sut_test.go).
//
//   cd scripts/agui-conformance && node --test conformance.test.mjs
import assert from 'node:assert/strict';
import { execFile, spawn } from 'node:child_process';
import { closeSync, existsSync, mkdtempSync, openSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { after, before, describe, it } from 'node:test';
import { setTimeout as sleep } from 'node:timers/promises';
import { fileURLToPath } from 'node:url';
import { promisify } from 'node:util';
import { HttpAgent } from '@ag-ui/client';

const execFileAsync = promisify(execFile);
const REPO_ROOT = resolve(dirname(fileURLToPath(import.meta.url)), '..', '..');
const SUT_READY_MS = 180_000;
const SUT_STOP_MS = 30_000;

const logTail = (p) => (existsSync(p) ? readFileSync(p, 'utf8').trimEnd().split('\n').slice(-40).join('\n') : '(no log)');

async function waitExit(exitPromise, ms) {
  const ac = new AbortController();
  try {
    return await Promise.race([
      exitPromise.then(() => true),
      sleep(ms, false, { signal: ac.signal }).catch(() => false),
    ]);
  } finally {
    ac.abort();
  }
}

async function startSut() {
  const scratch = mkdtempSync(join(tmpdir(), 'agui-conformance-'));
  const sutBin = join(scratch, 'agui-sut');
  const statePath = join(scratch, 'state.url');
  const logPath = join(scratch, 'sut.log');
  let child = null;
  let exited = false;
  let exitPromise = Promise.resolve();

  const stop = async () => {
    try {
      if (child && !exited) {
        child.stdin?.end();
        if (!(await waitExit(exitPromise, SUT_STOP_MS))) {
          for (const sig of ['SIGTERM', 'SIGKILL']) {
            try { child.kill(sig); } catch {}
            if (await waitExit(exitPromise, 5_000)) break;
          }
        }
      }
    } finally {
      rmSync(scratch, { recursive: true, force: true });
    }
  };

  try {
    await execFileAsync('go', ['test', '-c', '-tags', 'agui', '-o', sutBin, './internal/tahoma'], {
      cwd: REPO_ROOT,
      timeout: SUT_READY_MS,
    });
    const logFd = openSync(logPath, 'w');
    child = spawn(sutBin, ['-test.run=^TestAGUIServe$', '-test.timeout=0'], {
      cwd: join(REPO_ROOT, 'internal', 'tahoma'),
      env: { ...process.env, TAHOMA_AGUI_STATE: statePath },
      stdio: ['pipe', logFd, logFd],
    });
    closeSync(logFd);

    let spawnError = null;
    child.on('error', (err) => { spawnError = err; });
    exitPromise = new Promise((resolve) => child.once('exit', () => { exited = true; resolve(); }));

    const deadline = Date.now() + SUT_READY_MS;
    while (!existsSync(statePath)) {
      if (spawnError) throw new Error(`cannot start AG-UI SUT: ${spawnError.message}`);
      if (exited) throw new Error(`AG-UI SUT exited with ${child.exitCode} before ready:\n${logTail(logPath)}`);
      if (Date.now() > deadline) throw new Error(`AG-UI SUT timed out after ${SUT_READY_MS / 1000}s:\n${logTail(logPath)}`);
      await sleep(200);
    }
    const url = readFileSync(statePath, 'utf8').trim();
    assert.ok(url.startsWith('http://'), `unexpected SUT URL: ${url}`);
    return { url, stop };
  } catch (error) {
    await stop();
    throw error;
  }
}

async function runTurn(agent, runId, text) {
  agent.addMessage({ id: `u-${runId}`, role: 'user', content: text });
  const events = [];
  const runErrors = [];
  let failedError = null;
  const result = await agent.runAgent(
    { runId },
    {
      onEvent: ({ event }) => events.push(event),
      onRunErrorEvent: ({ event }) => runErrors.push(event),
      onRunFailed: ({ error }) => { failedError = error; },
    },
  );
  return { events, runErrors, failedError, result };
}

describe('AG-UI @ag-ui/client conformance', () => {
  let sut;
  before(async () => { sut = await startSut(); });
  after(async () => { if (sut) await sut.stop(); });

  it('completes sequential turns on one HttpAgent with tool events, text, and newMessages', async () => {
    const threadId = 'thread-finch-1';
    const agent = new HttpAgent({ url: `${sut.url}/agui/finch`, threadId });

    const t1 = await runTurn(agent, 'run-finch-1', 'hello agui');
    assert.equal(t1.failedError, null, `unexpected run failure: ${t1.failedError?.message}`);
    const expectedTypes = [
      'RUN_STARTED', 'TOOL_CALL_START', 'TOOL_CALL_ARGS', 'TOOL_CALL_END', 'TOOL_CALL_RESULT',
      'TEXT_MESSAGE_START', 'TEXT_MESSAGE_CONTENT', 'TEXT_MESSAGE_END', 'RUN_FINISHED',
    ];
    assert.deepEqual(t1.events.map((e) => e.type), expectedTypes);
    assert.equal(t1.events[0].threadId, threadId);
    assert.equal(t1.events[0].runId, 'run-finch-1');
    assert.equal(t1.events[8].threadId, threadId);
    assert.equal(t1.events[8].runId, 'run-finch-1');
    const [toolStart, toolResult, textDelta] = [t1.events[1], t1.events[4], t1.events[6]];
    assert.equal(toolStart.toolCallName, 'Bash');
    assert.equal(toolResult.toolCallId, toolStart.toolCallId);
    assert.equal(toolResult.role, 'tool');
    assert.match(textDelta.delta, /^echo: .*hello agui$/);
    assert.match(t1.result.result?.text ?? '', /^echo: .*hello agui$/);

    const toolCallMsg = t1.result.newMessages.find((m) => m.role === 'assistant' && m.toolCalls?.length > 0);
    assert.equal(toolCallMsg?.toolCalls[0].function.name, 'Bash');
    assert.equal(t1.result.newMessages.find((m) => m.role === 'tool')?.toolCallId, toolStart.toolCallId);
    assert.match(t1.result.newMessages.find((m) => m.role === 'assistant' && typeof m.content === 'string')?.content ?? '', /^echo: .*hello agui$/);

    // Second turn on the same HttpAgent verifies client-side verifyEvents state resets cleanly across turns.
    const t2 = await runTurn(agent, 'run-finch-2', 'second turn');
    assert.equal(t2.failedError, null, `unexpected run 2 failure: ${t2.failedError?.message}`);
    assert.deepEqual(t2.events.map((e) => e.type), expectedTypes);
    assert.equal(t2.events[0].threadId, threadId);
    assert.equal(t2.events[0].runId, 'run-finch-2');
    assert.equal(t2.events[8].runId, 'run-finch-2');
    assert.match(t2.result.result?.text ?? '', /^echo: .*second turn$/);
    assert.ok(t2.result.result.tahomaRun > t1.result.result.tahomaRun, 'expected increasing tahomaRun');
    assert.ok(agent.messages.some((m) => m.role === 'assistant' && typeof m.content === 'string' && m.content.endsWith('hello agui')));
    assert.ok(agent.messages.some((m) => m.role === 'assistant' && typeof m.content === 'string' && m.content.endsWith('second turn')));
  });

  it('handles streamed text with empty final result without emitting an empty delta', async () => {
    const agent = new HttpAgent({ url: `${sut.url}/agui/emptyres`, threadId: 'thread-emptyres-1' });
    const { events, failedError, result } = await runTurn(agent, 'run-emptyres-1', 'stream only');
    assert.equal(failedError, null, `unexpected validation or run error: ${failedError?.message}`);
    assert.deepEqual(events.map((e) => e.type), ['RUN_STARTED', 'TEXT_MESSAGE_START', 'TEXT_MESSAGE_CONTENT', 'TEXT_MESSAGE_END', 'RUN_FINISHED']);
    assert.deepEqual(events.filter((e) => e.type === 'TEXT_MESSAGE_CONTENT').map((e) => e.delta), ['streamed reply']);
    assert.ok(result.newMessages.find((m) => m.role === 'assistant' && m.content === 'streamed reply'));
  });

  it('delivers RUN_ERROR cleanly when the coworker run fails', async () => {
    const agent = new HttpAgent({ url: `${sut.url}/agui/failing`, threadId: 'thread-failing-1' });
    const { events, runErrors, failedError } = await runTurn(agent, 'run-failing-1', 'fail please');
    assert.equal(failedError, null, `RUN_ERROR should not fail stream validation: ${failedError?.message}`);
    assert.equal(runErrors.length, 1);
    assert.equal(runErrors[0].type, 'RUN_ERROR');
    assert.equal(runErrors[0].message, 'boom');
    assert.equal(runErrors[0].code, 'failed');
    assert.deepEqual(events.map((e) => e.type), ['RUN_STARTED', 'RUN_ERROR']);
  });
});
