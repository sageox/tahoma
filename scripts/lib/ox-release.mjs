/**
 * The `ox` release the BDD workflow publishes with, pinned by version and by SHA-256.
 *
 * The asset is downloaded over the network on every run, so the digest below is the only thing
 * that makes it the binary we meant. BUMP THE VERSION AND EVERY DIGEST TOGETHER, and only after
 * reading the release notes (the run contract is versioned with ox):
 *
 *   gh release download v<version> --repo sageox/ox -p checksums.txt -O - | grep -E 'linux_amd64|darwin_arm64'
 *
 * Hosted ubuntu runners are linux x64 (the publish job); darwin arm64 is for a developer's Mac.
 * 0.23.0 takes `attest publish --from <export> --json --no-input`.
 */
import { createHash } from 'node:crypto';
import { mkdirSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { spawnSync } from 'node:child_process';

const OX_VERSION = '0.23.0';

const ASSETS = {
  'linux-x64': {
    name: `ox_${OX_VERSION}_linux_amd64.tar.gz`,
    sha256: 'b65f8be2c229f8ae5d73e0b3e2e11725b5471e5f69c83cea9f6dc1f36b3345ee',
  },
  'darwin-arm64': {
    name: `ox_${OX_VERSION}_darwin_arm64.tar.gz`,
    sha256: '86b59d41ea770958658119006ae452d50f3a43d0b475285f949e0376a247b96f',
  },
};

const DOWNLOAD_TIMEOUT_MS = 2 * 60_000;

const sha256Hex = (bytes) => createHash('sha256').update(bytes).digest('hex');

/** The pinned asset for this platform, or a refusal that names the platforms there are. */
function assetFor(platform = process.platform, arch = process.arch) {
  const asset = ASSETS[`${platform}-${arch}`];
  if (asset === undefined) {
    throw new Error(
      `no pinned ox for ${platform} ${arch} (pinned: ${Object.keys(ASSETS).join(', ')}); pass --ox-bin to use one you installed`,
    );
  }
  return { ...asset, url: `https://github.com/sageox/ox/releases/download/v${OX_VERSION}/${asset.name}` };
}

/** Throws unless `bytes` hash to `expected`. */
function verifyChecksum(bytes, expected) {
  const actual = sha256Hex(bytes);
  if (actual !== expected) {
    throw new Error(`ox download failed its checksum: expected ${expected}, got ${actual}`);
  }
}

/**
 * Downloads the pinned ox into `dir` (which must be new and empty: each extraction gets its own
 * directory, and tar is told exactly which member to take) and returns the verified binary's path.
 */
export async function installOx({ dir, platform, arch, fetchImpl = fetch } = {}) {
  const asset = assetFor(platform, arch);
  const response = await fetchImpl(asset.url, { signal: AbortSignal.timeout(DOWNLOAD_TIMEOUT_MS) });
  if (!response.ok) throw new Error(`downloading ${asset.url} failed: HTTP ${response.status}`);
  const bytes = Buffer.from(await response.arrayBuffer());
  verifyChecksum(bytes, asset.sha256);
  mkdirSync(dir, { recursive: true });
  const archive = join(dir, asset.name);
  writeFileSync(archive, bytes);
  const extracted = spawnSync('tar', ['-xzf', archive, '-C', dir, 'ox'], { encoding: 'utf8' });
  if (extracted.status !== 0) throw new Error(`could not unpack ${asset.name}: ${(extracted.stderr ?? '').trim()}`);
  return join(dir, 'ox');
}
