import childProcess from 'node:child_process';
import { pathToFileURL } from 'node:url';

export async function release(env) {
  const { VERSION: version, GITHUB_SHA: sha, GITHUB_REPOSITORY: repo, GITHUB_TOKEN: token } = env;
  if (env.GITHUB_REF !== 'refs/heads/main' || sha !== env.EXPECTED_SHA || !/^[0-9a-f]{40}$/.test(sha)) {
    throw new Error('Dispatch from main with its exact reviewed commit SHA');
  }
  if (!/^v(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$/.test(version) || version.length > 128) {
    throw new Error('Expected a stable vX.Y.Z version without leading zeros that fits a Docker tag');
  }

  async function api(path, body) {
    const method = body ? 'POST' : 'GET';
    const response = await fetch(`${env.GITHUB_API_URL}/repos/${repo}/${path}`, {
      method,
      headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
    });
    if (!response.ok) throw new Error(`${method} ${path} failed (HTTP ${response.status})`);
    return response.json();
  }

  const runs = await api(`actions/workflows/ci.yml/runs?branch=main&event=push&head_sha=${sha}&per_page=1`);
  const run = runs.workflow_runs[0];
  if (run?.head_sha !== sha || run.head_branch !== 'main' || run.event !== 'push' ||
      run.status !== 'completed' || run.conclusion !== 'success') {
    throw new Error(`No successful main push CI for ${sha}`);
  }

  // GitHub only exposes bypass lists to ruleset writers. Maintainers check those separately.
  const rulesets = await api('rulesets?targets=tag');
  let protectedTags = false;
  for (const rule of rulesets) {
    if (rule.enforcement !== 'active') continue;
    const detail = await api(`rulesets/${rule.id}`);
    if (detail.target !== 'tag' || detail.enforcement !== 'active' || detail.bypass_actors?.length) continue;
    const refs = detail.conditions.ref_name;
    const types = detail.rules.map(r => r.type);
    if (refs.include.includes('refs/tags/v*') && !refs.exclude.length &&
        types.includes('update') && types.includes('deletion')) {
      protectedTags = true;
      break;
    }
  }
  if (!protectedTags) throw new Error('Missing active v* tag protection against updates and deletions');

  const ref = `refs/tags/${version}`;
  const matches = await api(`git/matching-refs/tags/${version}`);
  if (matches.some(tag => tag.ref === ref)) {
    throw new Error(`${ref} already exists. See recovery in CONTRIBUTING.md.`);
  }

  const image = `ghcr.io/${repo.toLowerCase()}:${version}`;
  const build = [
    'buildx', 'build', '--file', 'Dockerfile', '--platform', 'linux/amd64,linux/arm64',
    '--build-arg', `COMMIT=${sha}`, '--build-arg', `VERSION=${version}`, '--tag', image,
    '--label', `org.opencontainers.image.source=${env.GITHUB_SERVER_URL}/${repo}`,
    '--label', `org.opencontainers.image.revision=${sha}`,
  ];
  // Build both platforms before reserving the version. The push reuses this builder's cache.
  childProcess.execFileSync('docker', [...build, '--output=type=cacheonly', '.'], { stdio: 'inherit' });

  // Create only. A concurrent creator or any existing tag stops us here.
  console.log(`Creating ${version} at ${sha} (CI run ${run.id})`);
  await api('git/refs', { ref, sha });
  console.log('Tag created. If publication fails, follow the recovery steps in CONTRIBUTING.md.');
  childProcess.execFileSync('docker', [...build, '--push', '.'], { stdio: 'inherit' });
  const published = await api('releases', {
    tag_name: version, target_commitish: sha, name: version,
    body: `Control plane image: \`${image}\` (linux/amd64, linux/arm64)\n\n`,
    draft: false, prerelease: false, generate_release_notes: true,
  });
  console.log(published.html_url);
}

if (import.meta.url === pathToFileURL(process.argv[1] ?? '').href) {
  await release(process.env);
}
