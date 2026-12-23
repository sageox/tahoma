// Builds and publishes the E2B templates coworker sandboxes run in: one recipe at two
// sizes (SIZES), tahoma-base and tahoma-base-large, because E2B sets a sandbox's CPU
// and memory per template. Both have the same tools as images/base — the harness CLIs, the
// ACP adapters, ox, git, gh, uv, the AWS CLI — plus the tahoma binary, which the acp
// harness runs inside the sandbox. E2B sandboxes are x86-64, so that binary is built for
// linux/amd64 here.
//
//   cd images/e2b && npm ci && E2B_API_KEY=… node build.mjs [alias…]
//   cd images/e2b && npm ci && node build.mjs --dockerfile <dir>
//
// tahoma makes new sandboxes from the build a template's default tag points to, and
// moves coworkers off sandboxes made from older builds (README, E2B sandboxes). So each
// new build is tagged with the commit it comes from and runs one sandbox to check every
// tool is there and the size is right; only once every build has passed do they get the
// default tag, so the sizes move together. Aliases on the command line build only those,
// such as a new size, without moving the coworkers on the others. TAHOMA_TEMPLATE
// overrides tahoma-base (the large alias is it plus -large); TAHOMA_TEMPLATE_SMOKE=0
// skips the check.
//
// --dockerfile builds nothing on E2B: it writes the same recipe to <dir> as a Docker build
// context, a Dockerfile and the tahoma binary, for the image Nitro sandboxes run.
// Build it for linux/amd64, since the recipe downloads x86-64 tools.
import { execFileSync } from 'node:child_process'
import { copyFile, mkdir, mkdtemp, readFile, rm, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { dirname, join, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import { defaultBuildLogger, Sandbox, Template } from 'e2b'

const HERE = dirname(fileURLToPath(import.meta.url))
const REPO = resolve(HERE, '..', '..')
const TOOLS_SRC = join(HERE, 'tools')
const NAME = process.env.TAHOMA_TEMPLATE?.trim() || 'tahoma-base'

// The sizes a coworker picks between with its image. 8192 MB is the most the test team
// allows: a larger build fails with "Memory can't be higher than 8192 MiB".
const SIZES = {
  [NAME]: { cpuCount: 2, memoryMB: 4096 },
  [`${NAME}-large`]: { cpuCount: 8, memoryMB: 8192 },
}
const argv = process.argv.slice(2)
const dockerfile = argv[0] === '--dockerfile'
if (dockerfile && (argv.length !== 2 || !argv[1])) throw new Error('usage: node build.mjs --dockerfile <dir>')
const names = dockerfile ? [] : argv
for (const name of names) {
  if (!SIZES[name]) throw new Error(`unknown template ${name}: this script builds ${Object.keys(SIZES).join(' and ')}`)
}

// The base image, pinned by digest: a tag such as node:22 moves to each new build, so
// which Node a sandbox gets, and its security fixes, would depend on when it was built.
// `docker buildx imagetools inspect node:22-bookworm-slim` prints the latest digest for Node 22 on Debian 12.
const NODE_IMAGE = 'node:22.24.0-bookworm-slim@sha256:c88745c2d38bc82ba20d2bdfdb18423b1d2b8968dbcfc6dbae140044ed14b31e'

// Node 22 bundles npm 10. Replace it before installing tools to pick up npm's dependency fixes.
const NPM_VERSION = '12.2.3'
const NPM_SHA512 = 'a2f98d4517bbe89bdca7513a88e78f43a1fd66be1730eaea81f69e18d86d46f3f75d29762e8fdaf42d4de7f8d194b2ebb2a09e9bfa268067591e96796baca7d5'

// Pinned in tools/package.json + tools/package-lock.json: tahoma parses the harnesses'
// output (internal/harness), and every coworker moves to a new build, so a version or
// dependency changes only with a commit that updates the lockfile.
//
// Installed into an isolated prefix (not /usr/local/lib, whose node_modules holds Node's
// built-in npm and corepack) with `npm ci --omit=dev --ignore-scripts`, so no package
// lifecycle scripts run as root during the image build. Instead, we run only the audited
// setup each CLI needs: linking its bin into /usr/local/bin, hardlinking Claude Code's
// linux-x64 native binary over bin/claude.exe, placing opencode's linux-x64 native binary
// over bin/opencode.exe and pruning unused opencode-linux-x64* packages, and pointing the
// Claude Agent SDK at the image's Claude Code. npm already shares Codex with codex-acp.
const TOOLS_DIR = '/usr/local/lib/sandbox-tools'
const NM = `${TOOLS_DIR}/node_modules`
const TOOL_BINS = {
  claude: `${NM}/@anthropic-ai/claude-code/bin/claude.exe`,
  codex: `${NM}/@openai/codex/bin/codex.js`,
  opencode: `${NM}/opencode-ai/bin/opencode.exe`,
  'claude-agent-acp': `${NM}/@agentclientprotocol/claude-agent-acp/dist/index.js`,
  'codex-acp': `${NM}/@agentclientprotocol/codex-acp/dist/index.js`,
}

// Pinned ox release, checksum pinned here so a tampered release asset fails the build.
const OX_VERSION = '0.30.4'
const OX_SHA256 = '2b3055fe45454df23c9c94e29d87e5f9ede2e333661296b2e7b4c575cdc22f67'
const OX_TARBALL = `ox_${OX_VERSION}_linux_amd64.tar.gz`

// Pinned the same way. uv runs the Python scripts coworkers keep, installing the
// dependencies each one declares inline.
const UV_VERSION = '0.14.0'
const UV_SHA256 = '5ef099434875a9c9178db4c6d058b829f9b0619aaf9258ee38dec848acc216b9'
const UV_DIR = 'uv-x86_64-unknown-linux-gnu'

// Pinned the same way: Antigravity CLI, which a coworker on the acp harness runs with args
// ["agy", "acp"]. Google's installer reads the newest release's tarball and SHA-512 from
// https://antigravity-cli-auto-updater-974169037036.us-central1.run.app/manifests/linux_amd64.json;
// the tarball holds the binary as antigravity.
const AGY_RELEASE = '1.6.2-5702762789470208'
const AGY_SHA512 = '97ce6d696c04f8cc871a92097c043e0f9d092298963a7ec2af8d9b5f72d83dc2b62ebb067fbf2ab8d4d06bbabb91408504dbfd24f93f557fd39d40088cdae971'

// Pinned the same way: the checksum is of AWS's release, whose signature (the .sig beside
// it) checks against the AWS CLI team's key. A coworker with aws grants runs it.
const AWS_CLI_VERSION = '2.44.7'
const AWS_CLI_SHA256 = '814ff4b326b77832924082ce5b23a562795d56972db977a6fe0a64ff683c7129'
const AWS_CLI_ZIP = `awscli-exe-linux-x86_64-${AWS_CLI_VERSION}.zip`

// --dockerfile puts this right after FROM. It gives the plain node image what E2B's build
// adds to every template: a user `user` with home /home/user, which the recipe switches
// to, and passwordless sudo, which coworkers' setup.sh installs packages with. Renaming
// the image's `node` makes `user` uid 1000, which Nitro pods run as. tini is the pods'
// init process.
const NITRO = `RUN ${[
  'usermod --login user --home /home/user --move-home node',
  'groupmod --new-name user node',
  'apt-get update',
  'apt-get install -y --no-install-recommends sudo tini',
  'rm -rf /var/lib/apt/lists/*',
  "echo 'user ALL=(ALL) NOPASSWD:ALL' > /etc/sudoers.d/user",
  'chmod 0440 /etc/sudoers.d/user',
].join(' && ')}\n`

if (!dockerfile && !process.env.E2B_API_KEY) throw new Error('E2B_API_KEY is not set')

const stage = dockerfile ? resolve(argv[1]) : await mkdtemp(join(tmpdir(), 'tahoma-e2b-'))
try {
  execFileSync('./scripts/build-web.sh', { cwd: REPO, stdio: 'inherit' })
  execFileSync('go', ['build', '-trimpath', '-ldflags=-s -w', '-o', join(stage, 'tahoma'), './cmd/tahoma'], {
    cwd: REPO, stdio: 'inherit', env: { ...process.env, GOOS: 'linux', GOARCH: 'amd64', CGO_ENABLED: '0' },
  })
  await mkdir(join(stage, 'tools'), { recursive: true })
  await Promise.all([
    copyFile(join(TOOLS_SRC, 'package.json'), join(stage, 'tools', 'package.json')),
    copyFile(join(TOOLS_SRC, 'package-lock.json'), join(stage, 'tools', 'package-lock.json')),
  ])

  // A layer per tool (with the lockfile-pinned npm tools installed in one step), the ones
  // whose pins change least first: a builder that caches steps, as E2B's does, redoes only
  // a bumped tool's step and the ones after it.
  const root = { user: 'root' }
  const template = Template({ fileContextPath: stage })
    .fromImage(NODE_IMAGE)
    .aptInstall(['git', 'ripgrep', 'ca-certificates', 'curl', 'jq', 'procps', 'less', 'openssh-client', 'python3', 'make', 'unzip', 'xz-utils'], { noInstallRecommends: true })
    .runCmd([
      `curl -fsSL -o /tmp/npm.tgz https://registry.npmjs.org/npm/-/npm-${NPM_VERSION}.tgz`,
      `echo "${NPM_SHA512}  /tmp/npm.tgz" | sha512sum -c -`,
      'npm install -g --ignore-scripts --no-audit /tmp/npm.tgz && rm /tmp/npm.tgz',
    ], root)
    .runCmd([
      `curl -fsSL -o /tmp/${AWS_CLI_ZIP} https://awscli.amazonaws.com/${AWS_CLI_ZIP}`,
      `echo "${AWS_CLI_SHA256}  /tmp/${AWS_CLI_ZIP}" | sha256sum -c -`,
      `unzip -q /tmp/${AWS_CLI_ZIP} -d /tmp/awscli && /tmp/awscli/aws/install && rm -rf /tmp/awscli /tmp/${AWS_CLI_ZIP}`,
    ], root)
    .runCmd([
      `curl -fsSL -o /tmp/${UV_DIR}.tar.gz https://github.com/astral-sh/uv/releases/download/${UV_VERSION}/${UV_DIR}.tar.gz`,
      `echo "${UV_SHA256}  /tmp/${UV_DIR}.tar.gz" | sha256sum -c -`,
      `tar -xzf /tmp/${UV_DIR}.tar.gz -C /usr/local/bin --strip-components=1 ${UV_DIR}/uv ${UV_DIR}/uvx`,
      `rm /tmp/${UV_DIR}.tar.gz`,
    ], root)
    .runCmd([
      `curl -fsSL -o /tmp/agy.tar.gz https://storage.googleapis.com/antigravity-public/antigravity-cli/${AGY_RELEASE}/linux-x64/cli_linux_x64.tar.gz`,
      `echo "${AGY_SHA512}  /tmp/agy.tar.gz" | sha512sum -c -`,
      'tar -xzf /tmp/agy.tar.gz -C /tmp antigravity && install -m 0755 /tmp/antigravity /usr/local/bin/agy && rm /tmp/agy.tar.gz /tmp/antigravity',
    ], root)
    .copy(['tools/package.json', 'tools/package-lock.json'], `${TOOLS_DIR}/`, root)
    .runCmd([
      `npm ci --prefix ${TOOLS_DIR} --omit=dev --ignore-scripts`,
      // Audited setup for @anthropic-ai/claude-code (replaces install.cjs): hardlink its
      // linux-x64 binary over the bin/claude.exe stub (0 extra bytes).
      `ln -f ${NM}/@anthropic-ai/claude-code-linux-x64/claude ${TOOL_BINS.claude}`,
      `chmod 0755 ${TOOL_BINS.claude}`,
      // Audited setup for opencode-ai (replaces postinstall.mjs): pick AVX2 or baseline
      // linux-x64 binary, place it at bin/opencode.exe, and remove the platform packages.
      `if grep -qw avx2 /proc/cpuinfo 2>/dev/null; then bin=${NM}/opencode-linux-x64/bin/opencode; else bin=${NM}/opencode-linux-x64-baseline/bin/opencode; fi && mv -f "$bin" ${TOOL_BINS.opencode}`,
      `chmod 0755 ${TOOL_BINS.opencode}`,
      `rm -rf ${NM}/opencode-linux-x64* ${NM}/@anthropic-ai/*-musl`,
      // Expose only the 5 CLI/ACP binaries on PATH.
      ...Object.entries(TOOL_BINS).map(([name, target]) => `ln -sf ${target} /usr/local/bin/${name}`),
      // Share Claude Code with the ACP adapter's SDK.
      `ln -sf /usr/local/bin/claude ${NM}/@anthropic-ai/claude-agent-sdk-linux-x64/claude`,
      `rm -f ${TOOLS_DIR}/package.json ${TOOLS_DIR}/package-lock.json`,
      'npm cache clean --force',
    ], root)
    .runCmd([
      `curl -fsSL -o /tmp/${OX_TARBALL} https://github.com/sageox/ox/releases/download/v${OX_VERSION}/${OX_TARBALL}`,
      `echo "${OX_SHA256}  /tmp/${OX_TARBALL}" | sha256sum -c -`,
      `tar -xzf /tmp/${OX_TARBALL} -C /usr/local/bin ox ox-adapter-claude-code`,
      `rm /tmp/${OX_TARBALL}`,
    ], root)
    // gh from GitHub's apt repository, as images/base installs it. It is the one tool not
    // pinned, so its step goes last: every build that changes a step reinstalls the newest.
    .runCmd([
      'curl -fsSL https://cli.github.com/packages/githubcli-archive-keyring.gpg -o /usr/share/keyrings/githubcli.gpg',
      'echo "deb [signed-by=/usr/share/keyrings/githubcli.gpg] https://cli.github.com/packages stable main" > /etc/apt/sources.list.d/github-cli.list',
      'apt-get update && apt-get install -y --no-install-recommends gh && rm -rf /var/lib/apt/lists/*',
    ], root)
    .copy('tahoma', '/usr/local/bin/tahoma', { user: 'root', mode: 0o755 })
    .setUser('user')
    .runCmd('git config --global user.name "tahoma coworker" && git config --global user.email tahoma@users.noreply.github.com')
    .setWorkdir('/home/user')

  if (dockerfile) {
    // toDockerfile drops each step's user and the copy's mode: the steps before USER user
    // run as the node image's user, root, and the binary keeps the mode go build gave it.
    await writeFile(join(stage, 'Dockerfile'), Template.toDockerfile(template).replace(/^FROM .*\n/, (from) => from + NITRO))
    console.log(`wrote ${stage}: docker buildx build --platform linux/amd64 ${stage}`)
  } else {
    // A build that names a tag gets that tag and leaves default where it was.
    const git = (...args) => execFileSync('git', args, { cwd: REPO }).toString().trim()
    const tag = `commit-${git('rev-parse', '--short=12', 'HEAD')}${git('status', '--porcelain') ? '-dirty' : ''}`
    const built = []
    for (const name of names.length ? names : Object.keys(SIZES)) {
      const { cpuCount, memoryMB } = SIZES[name]
      const info = await Template.build(template, name, { tags: [tag], cpuCount, memoryMB, onBuildLogs: defaultBuildLogger() })
      console.log(`built ${name}:${tag}, build ${info.buildId}`)
      if (process.env.TAHOMA_TEMPLATE_SMOKE !== '0') {
        const sbx = await Sandbox.create(`${name}:${info.buildId}`)
        try {
          // commands.run throws on a non-zero exit, so a missing tool or a wrong size ends the
          // script here. The kernel keeps some memory for itself: 4096 MB shows as 3931.
          // command -v gets one name per check: given several, bash's returns only the last
          // one's status. tahoma exits 2 without arguments, hence head, which exits 0, so
          // command -v is what checks tahoma is there.
          for (const check of ['claude --version', 'codex --version', 'opencode --version', 'agy --version',
            `command -v claude-agent-acp && ${NM}/@anthropic-ai/claude-agent-sdk-linux-x64/claude --version`,
            'command -v codex-acp', 'npm --version', 'ox version', 'gh --version', 'uv --version', 'aws --version', 'command -v tahoma && tahoma 2>&1 | head -1', 'whoami && pwd',
            `n=$(nproc) && echo "$n CPUs" && [ "$n" -eq ${cpuCount} ]`,
            `m=$(free -m | awk '/^Mem:/ { print $2 }') && echo "$m MB" && [ "$m" -ge ${Math.floor(memoryMB * 0.9)} ]`]) {
            const r = await sbx.commands.run(check, { timeoutMs: 60_000 })
            console.log(`  ${check}: ${r.stdout.trim().split('\n').join(' | ')}`)
          }
          await sbx.files.write('/tmp/acp-handshake.sh', await readFile(join(REPO, 'scripts/ci/acp-handshake.sh'), 'utf8'))
          const r = await sbx.commands.run('sh /tmp/acp-handshake.sh', { timeoutMs: 150_000 })
          console.log(`  acp-handshake: ${r.stdout.trim().split('\n').join(' | ')}`)
        } finally {
          await sbx.kill()
        }
      }
      built.push({ name, id: info.buildId })
    }
    for (const { name, id } of built) {
      await Template.assignTags(`${name}:${id}`, 'default')
      console.log(`${name}:default is now build ${id}`)
    }
  }
} finally {
  // --dockerfile's <dir> is the build context docker reads afterwards.
  if (!dockerfile) await rm(stage, { recursive: true, force: true })
}
