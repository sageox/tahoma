import assert from 'node:assert/strict';
import childProcess from 'node:child_process';
import { test } from 'node:test';
import { release } from './release.mjs';

const sha = 'a'.repeat(40);
const env = {
  VERSION: 'v0.1.0', EXPECTED_SHA: sha, GITHUB_SHA: sha, GITHUB_REF: 'refs/heads/main',
  GITHUB_SERVER_URL: 'https://github.com',
  GITHUB_API_URL: 'https://api.example.com', GITHUB_REPOSITORY: 'owner/repo', GITHUB_TOKEN: 'test',
};
const ci = `actions/workflows/ci.yml/runs?branch=main&event=push&head_sha=${sha}&per_page=1`;
const green = { id: 42, head_sha: sha, head_branch: 'main', event: 'push', status: 'completed', conclusion: 'success' };
const protection = {
  target: 'tag', enforcement: 'active',
  conditions: { ref_name: { include: ['refs/tags/v*'], exclude: [] } },
  rules: [{ type: 'update' }, { type: 'deletion' }],
};

function mockRelease(t) {
  const responses = {
    [ci]: { workflow_runs: [green] },
    'rulesets?targets=tag': [{ id: 1, enforcement: 'active', target: 'tag' }],
    'rulesets/1': protection,
    'git/matching-refs/tags/v0.1.0': [{ ref: 'refs/tags/v0.1.0-rc.1' }],
    'git/refs': { ref: 'refs/tags/v0.1.0', object: { sha } },
    releases: { html_url: 'https://example.com/owner/repo/releases/tag/v0.1.0' },
  };
  const calls = [];
  t.mock.method(childProcess, 'execFileSync', (command, args) => {
    assert.equal(command, 'docker');
    const step = args.includes('--push') ? 'push' : 'build';
    calls.push([step, args]);
    if (responses[step]) throw responses[step];
  });
  t.mock.method(globalThis, 'fetch', async (url, { method, body }) => {
    const path = url.replace('https://api.example.com/repos/owner/repo/', '');
    if (method !== 'GET') calls.push([method, path, JSON.parse(body)]);
    assert.ok(Object.hasOwn(responses, path), url);
    const result = responses[path];
    return typeof result === 'number' ? new Response(null, { status: result }) : Response.json(result);
  });
  return { responses, calls };
}

test('builds both platforms, reserves the tag, pushes that image, then publishes stable notes', async t => {
  const { calls } = mockRelease(t);
  await release(env);
  const build = [
    'buildx', 'build', '--file', 'Dockerfile', '--platform', 'linux/amd64,linux/arm64',
    '--build-arg', `COMMIT=${sha}`, '--build-arg', 'VERSION=v0.1.0', '--tag', 'ghcr.io/owner/repo:v0.1.0',
    '--label', 'org.opencontainers.image.source=https://github.com/owner/repo',
    '--label', `org.opencontainers.image.revision=${sha}`,
  ];
  assert.deepEqual(calls, [
    ['build', [...build, '--output=type=cacheonly', '.']],
    ['POST', 'git/refs', { ref: 'refs/tags/v0.1.0', sha }],
    ['push', [...build, '--push', '.']],
    ['POST', 'releases', {
      tag_name: 'v0.1.0', target_commitish: sha, name: 'v0.1.0',
      body: 'Control plane image: `ghcr.io/owner/repo:v0.1.0` (linux/amd64, linux/arm64)\n\n',
      draft: false, prerelease: false, generate_release_notes: true,
    }],
  ]);
});

test('rejects invalid versions and mismatched dispatches before contacting GitHub', async t => {
  const { calls } = mockRelease(t);
  for (const VERSION of ['', '1.2.3', 'v1.2', 'v01.2.3', 'v1.02.3', 'v1.2.03',
    'v1.2.3-rc.1', 'v1.2.3+build', 'v1.2.3\n', 'v1.2.' + '9'.repeat(124)]) {
    await assert.rejects(release({ ...env, VERSION }), /stable/);
  }
  await assert.rejects(release({ ...env, GITHUB_REF: 'refs/tags/main' }), /main/);
  await assert.rejects(release({ ...env, GITHUB_REF: 'refs/heads/feature' }), /main/);
  await assert.rejects(release({ ...env, EXPECTED_SHA: 'abc', GITHUB_SHA: 'abc' }), /main/);
  await assert.rejects(release({ ...env, EXPECTED_SHA: 'b'.repeat(40) }), /main/);
  assert.equal(fetch.mock.callCount(), 0);
  assert.deepEqual(calls, []);
});

test('requires successful push CI for this exact main commit', async t => {
  const { responses, calls } = mockRelease(t);
  for (const override of [{ conclusion: 'failure' }, { status: 'in_progress' }, { event: 'pull_request' },
    { head_branch: 'other' }, { head_sha: 'b'.repeat(40) }]) {
    responses[ci] = { workflow_runs: [{ ...green, ...override }, green] };
    await assert.rejects(release(env), /push CI/);
  }
  responses[ci] = { workflow_runs: [] };
  await assert.rejects(release(env), /push CI/);
  responses[ci] = 403;
  await assert.rejects(release(env), /HTTP 403/);
  assert.deepEqual(calls, []);
});

test('fails closed without active update and deletion protection for v*', async t => {
  const { responses, calls } = mockRelease(t);
  for (const override of [
    { enforcement: 'evaluate' }, { target: 'branch' }, { bypass_actors: [{ actor_id: 1 }] },
    { rules: [{ type: 'update' }] }, { rules: [{ type: 'deletion' }] },
    { conditions: { ref_name: { include: ['refs/tags/v*'], exclude: ['refs/tags/v0*'] } } },
    { conditions: { ref_name: { include: ['refs/tags/other*'], exclude: [] } } },
  ]) {
    responses['rulesets/1'] = { ...protection, ...override };
    await assert.rejects(release(env), /tag protection/);
  }
  assert.deepEqual(calls, []);
});

test('a failed build consumes no tag and a failed push publishes no release', async t => {
  const { responses, calls } = mockRelease(t);
  responses.build = new Error('build failed');
  await assert.rejects(release(env), /build failed/);
  assert.deepEqual(calls.map(([action]) => action), ['build']);
  delete responses.build;
  responses.push = new Error('push failed');
  await assert.rejects(release(env), /push failed/);
  assert.deepEqual(calls.map(([action]) => action), ['build', 'build', 'POST', 'push']);
  assert.equal(calls[2][1], 'git/refs');
});

test('a concurrent tag creation stops the push and release', async t => {
  const { responses, calls } = mockRelease(t);
  responses['git/refs'] = 422;
  await assert.rejects(release(env), /HTTP 422/);
  assert.deepEqual(calls.map(([action]) => action), ['build', 'POST']);
});

test('an existing tag stops a retry after a partial failure, even for the same SHA', async t => {
  const { responses, calls } = mockRelease(t);
  responses.releases = 503;
  await assert.rejects(release(env), /HTTP 503/);
  responses['git/matching-refs/tags/v0.1.0'] = [responses['git/refs']];
  await assert.rejects(release(env), /already exists/);
  assert.deepEqual(calls.map(([action, path]) => action === 'POST' ? path : action),
    ['build', 'git/refs', 'push', 'releases']);
});
