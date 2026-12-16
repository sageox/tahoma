// One bounded sweep of GitHub check runs through the current ACP turn's proxy.
const deadline = AbortSignal.timeout(60_000);

// Streamable HTTP can answer with JSON or a sequence of SSE events.
async function reply(response, id) {
  const events = response.headers.get('content-type')?.startsWith('text/event-stream');
  const decoder = new TextDecoder();
  let bytes = 0;
  let text = '';
  for await (const chunk of response.body) {
    bytes += chunk.length;
    if (bytes > 1024 * 1024) throw Error('oversized response');
    text += decoder.decode(chunk, { stream: true });
    if (!events) continue;
    const frames = text.split(/\r?\n\r?\n/);
    text = frames.pop();
    for (const frame of frames) {
      const data = frame.split(/\r?\n/).filter(line => line.startsWith('data:')).map(line => line.slice(5)).join('\n');
      if (!data) continue;
      const message = JSON.parse(data);
      if (message.id === id) return message;
    }
  }
  if (events) throw Error('missing reply');
  return JSON.parse(text + decoder.decode());
}

function classify({ total_count, check_runs: runs }) {
  if (!Array.isArray(runs) || !runs.length || runs.length !== total_count) return 'unknown';
  if (runs.some(r => r.status === 'completed' && ['failure', 'timed_out', 'action_required'].includes(r.conclusion))) return 'failed';
  let pending = false;
  for (const run of runs) {
    if (run.status === 'completed' && run.conclusion === 'success') continue;
    if (!['queued', 'in_progress', 'pending', 'waiting', 'requested'].includes(run.status)) return 'unknown';
    pending = true;
  }
  return pending ? 'pending' : 'passed';
}

async function check(owner, repo) {
  const servers = JSON.parse(process.env.TAHOMA_ACP_MCP);
  const base = servers.find(s => s.name === 'tahoma');
  const ci = servers.find(s => s.name === 'github-ci');
  const auth = base.headers.Authorization;
  if (!/^Bearer \S+$/.test(auth) || ci.headers.Authorization !== auth ||
      ci.url !== base.url + '/c/github-ci' || !base.url.endsWith('/mcp')) throw Error('missing proxy');

  const headers = { Authorization: auth, 'Content-Type': 'application/json', Accept: 'application/json, text/event-stream' };
  let seq = 0;
  let stopped = false;
  async function rpc(method, params) {
    const id = method === 'notifications/initialized' ? undefined : ++seq;
    const response = await fetch(ci.url, {
      method: 'POST', headers, redirect: 'error',
      signal: AbortSignal.any([deadline, AbortSignal.timeout(10_000)]),
      body: JSON.stringify({ jsonrpc: '2.0', id, method, params }),
    });
    if (!response.ok || !id) {
      await response.body?.cancel();
      if (!id && response.status === 202) return;
      if ([401, 403, 429].includes(response.status)) stopped = true;
      throw Error('proxy request failed');
    }
    const msg = await reply(response, id);
    if (msg.jsonrpc !== '2.0' || msg.id !== id || msg.error || msg.result.isError) throw Error('RPC failed');
    if (method === 'initialize') {
      const session = response.headers.get('mcp-session-id');
      if (session) headers['MCP-Session-Id'] = session;
      return msg.result;
    }
    const { content } = msg.result;
    if (content.length !== 1 || content[0].type !== 'text') throw Error('unexpected tool result');
    return JSON.parse(content[0].text);
  }

  const init = await rpc('initialize', {
    protocolVersion: '2025-06-18', capabilities: {}, clientInfo: { name: 'pr-ci', version: '1' },
  });
  if (!['2025-03-26', '2025-06-18'].includes(init.protocolVersion)) throw Error('unsupported protocol');
  headers['MCP-Protocol-Version'] = init.protocolVersion;
  await rpc('notifications/initialized', {});

  // Ask for one extra number to detect truncation without a second page.
  const pulls = await rpc('tools/call', {
    name: 'list_pull_requests',
    arguments: { owner, repo, state: 'open', sort: 'created', direction: 'desc', perPage: 31, fields: ['number'] },
  });
  const numbers = pulls.map(pr => pr.number);
  if (new Set(numbers).size !== numbers.length || !numbers.every(n => Number.isSafeInteger(n) && n > 0)) {
    throw Error('invalid pull requests');
  }
  const summary = { passed: [], failed: [], pending: [], unknown: [], limited: numbers.length > 30 };
  for (const pullNumber of numbers.slice(0, 30)) {
    let state = 'unknown';
    if (!stopped && !deadline.aborted) {
      try {
        state = classify(await rpc('tools/call', {
          name: 'pull_request_read', arguments: { owner, repo, pullNumber, method: 'get_check_runs', perPage: 100 },
        }));
      } catch {
        // An unreadable result must never turn green or leak provider text.
      }
    }
    summary[state].push(pullNumber);
  }
  return summary;
}

const slug = process.argv[2];
if (process.argv.length !== 3 || !/^[a-zA-Z0-9-]+\/[a-zA-Z0-9_.-]+$/.test(slug) || /\/\.{1,2}$/.test(slug)) {
  console.error('Usage: node checks.mjs OWNER/REPO');
  process.exitCode = 1;
} else {
  try {
    console.log(JSON.stringify(await check(...slug.split('/'))));
  } catch {
    // Errors can contain credentials, request headers or untrusted provider output.
    console.error('Cannot list PRs. Check the repository and github-ci connection in this Tahoma turn.');
    process.exitCode = 1;
  }
}
