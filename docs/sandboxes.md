# Sandboxes

A coworker's `sandbox` setting picks where its turns run; `TAHOMA_DEFAULT_SANDBOX` is the one
new coworkers get.

| `sandbox` | Each coworker gets | Isolation | Tahoma needs |
|---|---|---|---|
| `local` | a directory under `TAHOMA_DATA` on Tahoma's own computer, sharing its HOME and CLI logins | none: for development | the harness CLIs |
| `docker` | a container, with its home on a named volume | a container | the `docker` CLI on its host, and the `tahoma-base` image (`images/e2b/build.mjs --dockerfile`; the [quick start](../README.md#quick-start) builds it) |
| `e2b` | an [E2B](https://e2b.dev) sandbox, paused when idle | a microVM | `E2B_API_KEY`, and templates built from `images/e2b` ([E2B sandboxes](#e2b)) |
| `nitro` | a Kubernetes pod in a Firecracker VM, with its home on a volume that outlives the pod | a microVM | an EKS cluster set up for it ([Nitro sandboxes](#nitro)) |
| `daytona` | a [Daytona](https://www.daytona.io) sandbox, stopped when idle, keeping its disk | Daytona's | `DAYTONA_API_KEY` |
| `machine` | a directory on a computer running `tahoma machine` | none between the coworkers on one machine | `tahoma add-machine` ([below](#run-a-coworker-on-your-own-machine)) |
| `rex` | a home of its own on a [Rex](https://www.superlogical.com/rex) server, such as a Mac | none between the coworkers on one server | the `rex` command (Tahoma's image has it) and `TAHOMA_REX_SERVERS` ([below](#rex)) |

A coworker's skills are installed, and its `setup.sh` runs, only in `docker`, `e2b`, `nitro`,
`daytona` and `rex` sandboxes, since `local` and `machine` share a person's HOME ([Concepts](coworkers.md#concepts)).

Each provider in `internal/sandbox` has `Ensure(ctx, spec)`, a buffered `Exec`, `Remove`, and
`Keepalive`, plus static properties in `sandbox.TraitsOf(name)`. Every built-in provider also
implements `sandbox.FileWriter` (`WriteFile`) to write files atomically with mode `0600` (and
missing parent directories `0700`) without passing file contents in OS command arguments. Every provider's `Exec` keeps at
most 32 MiB per stream (stdout and stderr) by default (or the caller's `WithMaxOutput` limit),
draining excess output without blocking or `SIGPIPE` and setting `StdoutTruncated` /
`StderrTruncated` when cut; session copies (also capped at 128 MiB decompressed), memory sync,
and file reads refuse truncated output rather than keeping a cut copy. Turns run detached and are
tailed, so a provider only needs a plain exec. `image`
is a Docker image, E2B template id, nitro size (`tahoma-base` or `tahoma-base-large`),
Daytona snapshot, the machine's name, or the Rex server's address.

### Tailing a turn

One `Exec` reads a running turn's new output. It waits inside the sandbox, looking each
second, until the output grows, the harness writes its `exit` file or dies, or the provider's
long-poll window passes. A silent turn costs one `Exec` per window instead of one a second,
and new output still arrives within about a second. A cancel, a pause or the turn limit
interrupts the wait at once; a turn being stopped is read without waiting. One process reads
the cancel flags of all its running turns with one query a second, and a turn's Slack status
is sent from a goroutine of its own, so a slow Slack holds up neither the output nor a cancel.
Each chunk's events are stored with one insert.

| Provider | Long-poll window | Keepalive every |
|---|---|---|
| `local`, `docker` | 20 s | none |
| `e2b` | 20 s | 200 s (a third of its 10-minute timeout) |
| `daytona` | 20 s | 20 s |
| `nitro` | 20 s | 200 s (a third of the 10 minutes a day-old pod waits for one) |
| `machine` | none: its daemon runs 16 commands at a time | none |
| `rex` | 20 s | none |

## Workspace backups

Use **Config → Workspace backups** to keep a few data files across sandbox
replacements. Add each filename and save a revision. The same setting in
`tahoma.json` is `"workspace_files": ["progress.json", "notes.md"]`. Leave
the list empty to keep this feature off. The sandbox image needs Python 3
available before `setup.sh` runs.

Tell the coworker to write its data under `$TAHOMA_HOME/workspace`. Tahoma
creates this directory before setup on the next turn. When the directory is
absent, Tahoma checks the coworker's identity, current sandbox and file list,
then restores the last good copy before setup. Existing directories, including
empty ones, are left alone. A link or a file in place of the directory stops
startup. Treat restored content as untrusted data.

- Select up to 16 regular UTF-8 files, 256 KiB each and 1 MiB total.
  A filename starts with a lowercase ASCII letter or digit and may include
  digits, lowercase letters, underscores and hyphens. Use up to 64 characters
  before `.txt`, `.md`, `.json`, `.jsonl`, `.csv` or `.tsv`.
  Directories, patterns, links, executables and credential filenames are excluded.
- Keep credentials out. Tahoma checks for known sandbox secrets, available
  run credentials and recognizable token formats. It cannot detect every
  secret, especially encoded or expired credentials. A file that fails a
  check leaves the entire last good copy in place.
- Tahoma takes a copy after each successful turn and checks again before
  replacing a sandbox. With Temporal and a provider that can reopen the
  sandbox, a failed transfer can retry after 30 seconds of inactivity.
  A newer turn or changed placement supersedes the retry. For files that must
  change together, have the coworker write one file and rename it into place.
- Postgres keeps one encrypted copy per coworker. The file contents stay out
  of Temporal history, the Memory tab and exported bundles. Saving a revision
  that removes a filename immediately drops its stored copy. Clearing the list
  deletes the backup and leaves live files alone. Deleting a selected file
  from the directory takes effect on the next successful backup.

## Docker

When you choose Docker for model access, `./setup.sh` (`compose.yaml`) builds `tahoma-base:latest` and sets `TAHOMA_DEFAULT_SANDBOX=docker` automatically. To build `tahoma-base:latest` manually from the same recipe used for E2B and Nitro (`images/e2b/build.mjs`, see [README](../README.md#quick-start)):

```bash
dir=$(mktemp -d)
(cd images/e2b && npm ci && node build.mjs --dockerfile "$dir")
docker buildx build --load --platform linux/amd64 -t tahoma-base:latest "$dir"
rm -rf "$dir"
```

The `acp` harness uses the `tahoma` relay binary bundled in the sandbox image, including on
native Linux hosts. Custom images must provide it on `PATH`. Rebuild the image and recreate
containers to update that binary; the host executable's directory is never mounted into new sandboxes.

Older sandboxes created by a native Linux control plane may still mount its executable's
directory at `/opt/tahoma`, exposing adjacent files and any data directories beneath it.
After upgrading Tahoma, remove those containers (`docker rm -f <container>`, without
removing their `<container>-home` volumes) so the next turn recreates them without that mount.
A control-plane restart alone does not remove existing mounts. Treat any secrets within
the old mount as exposed and rotate them.

When Tahoma itself runs in Docker Compose (`compose.yaml` + `Dockerfile.compose`), it mounts `/var/run/docker.sock` to launch coworker sandboxes as sibling containers, attaches them to `TAHOMA_DOCKER_NETWORK`, and tells them to call Tahoma's MCP server at `TAHOMA_DOCKER_MCP_URL` (default `http://tahoma:8080`) so sandboxes reach Tahoma on both macOS and Linux without publishing the dashboard port beyond `127.0.0.1`. `just down` stops Tahoma and removes this stack's sibling containers (scoped by its database deployment ID, so other checkouts sharing the same Docker network are untouched) while keeping their `<container>-home` volumes so the next `just up` recreates them on the new network with their workspace intact; `just reset` also removes those home volumes along with Postgres and `/data` (including when run after an earlier `just down`).

When reconnecting to an existing container, Tahoma uses the mount point of its
`<container>-home` volume under `/home`. New containers mount it at `/home/user`.
Before replacing a container, back up the volume and check that the new image's
user can access it. Keep the volume until you have verified the workspace.
Postgres stores memory, saved sessions and [selected workspace files](#workspace-backups).
Other files may exist only on the volume.

## E2B

`images/e2b/build.mjs` builds the E2B templates coworkers run in, one recipe at two sizes,
because E2B sets a sandbox's CPU and memory per template: `tahoma-base` (2 vCPU, 4 GB)
and `tahoma-base-large` (8 vCPU, 8 GB). Both have the harness CLIs, the ACP adapters,
Antigravity CLI (`agy`), `ox`, `git`, `gh`, `uv`, the AWS CLI, and an amd64 `tahoma` relay binary for the `acp` harness
(E2B sandboxes are x86-64); `--dockerfile` writes the same recipe for Docker and Nitro
sandboxes.
`cd images/e2b && npm ci && E2B_API_KEY=… node build.mjs` builds both, each tagged with the
commit it comes from, runs one sandbox from each build to check every tool is there and the
size is right, and only then moves both `default` tags; `node build.mjs tahoma-base-large`
builds only the alias it names. Give coworkers `"sandbox": "e2b", "image": "tahoma-base"`,
or `tahoma-base-large` for one that needs more CPU or memory, such as for rendering video,
and set `E2B_API_KEY` for tahoma. A tool that only some coworkers need goes in their
`setup.sh` (Files, under [Concepts](coworkers.md#concepts)), not in a template of its own. A coworker keeps one sandbox,
found again by its metadata; E2B pauses it when idle (its disk is kept) and Tahoma
resumes it on the next turn. Checked live: turns, Tahoma's tools from inside E2B,
memory, session resume, resume after a pause (about 7 s), and a Tahoma restart in the
middle of a turn.

### Keeping a sandbox up

E2B pauses a sandbox about 10 minutes after a turn's last activity, and the next turn
then waits about 7 s for the resume. A coworker's `keep_minutes` (default unset: E2B's 10
minutes) keeps its sandbox up that long after each turn ends instead. It is 10 to 120
minutes. The sandbox is running for that time after every turn, and E2B bills a running
sandbox by the second, so the cost grows with the setting and with how often the coworker
takes turns; a turn arriving within the time also extends it. Other sandbox providers
ignore it, and the terminal's own keep-up time is unchanged. Like `max_runs`, it is set in the
JSON on the dashboard's Config tab; no tool a coworker can call sets it, so a coworker can't
raise its own sandbox bill.

### Session backups

Tahoma backs up every native session format it knows, including sessions created
through the Agent Client Protocol (ACP). The format determines what can be reused.

With the Temporal scheduler, a tool result during a Claude Code or Codex turn
also triggers a background session copy. Tahoma groups bursts of results and
waits 15 seconds between transfers. The sandbox needs `sha256sum` or `shasum`
for these interim copies. Tahoma skips incomplete last lines and rejects a
changed prefix when extending an existing series of chunks. A worker that
lost its lease cannot publish a copy.

If the sandbox disappears before the turn ends, the replacement can resume
from the latest saved session. The CLI may still need to repeat work since
that copy. A session records what the agent saw. It cannot recover unsaved
files or guarantee that a remote service applied a tool call only once.
Normal end-of-turn backups still run.

- **Claude Code and Codex** append records to JSONL files. For files ending
  in a newline (at least 64 KiB in PostgreSQL scheduling mode), the sandbox
  uses `sha256sum` or `shasum` to verify the previously
  saved prefix before sending just the new records. An unchanged file needs no new
  chunk. A rewrite, truncation, incomplete last line, missing hash utility or a chain
  of 128 chunks triggers a full save.
- **Antigravity CLI and OpenCode** can change any part of a session. Tahoma packs
  Antigravity's conversation database, brain and annotations into a tar archive, or
  runs `opencode export`. For exports over 256 KiB, a sandbox with Python 3 hashes
  256 KiB blocks and sends only changed positions. Tahoma reads the other blocks
  from Postgres and checks the complete export, including Antigravity's paths and
  credentials that might span blocks. If masking changes the export, Tahoma keeps
  one masked snapshot. Smaller exports and sandboxes without Python 3 use full saves.
- **Other ACP agents** keep their private session state in the sandbox. Tahoma records
  prompts and replies one turn at a time for every agent. When resume fails, the relay
  can start a new session with the most recent text that fits in 64 KiB. This recovery
  omits tool calls. The relay has no generic export for an agent's private files.

The sandbox still reads the source locally and needs temporary space for a bounded
copy. The 128 MiB decompression limit and 32 MiB encoded output limit apply to the
whole backup. Independent compression can reach the limit earlier than one gzip file.
To restore a missing session, Tahoma authenticates the entire backup before a single
upload. See the [measurements](testing.md#session-persistence-benchmark).

### Moving to a new build

A sandbox records the template build it was made from: the build the template's tag
(`default`, unless `image` names one) pointed to. When the template has a newer build, or
the coworker's `image` names another template, the coworker's next turn moves it to a new
sandbox, unless that would lose something Tahoma keeps no copy of:
- work in its repos that no remote has (uncommitted changes, stashes, unpushed commits);
- the sessions of an ACP agent other than `claude-agent-acp`, `codex-acp`, `agy` and
  OpenCode;
- memory Tahoma can't copy (over 8 MB),
- [workspace files](#workspace-backups) Tahoma can't copy.

Then the coworker keeps the old sandbox and the top of its dashboard page says why. **Replace sandbox**
there replaces it anyway, giving up unpushed work; it still needs the memory copy, unless that
copy failing (memory over 8 MB, a full disk) is the reason it showed. Memory then comes
from the last good copy. If a session is missing from disk and its backup misses a
successful turn, Tahoma starts a new session with the most recent prompts and replies
that fit in 64 KiB. This history omits tool calls. **Replace sandbox** refuses
for those ACP agents, and refuses when the reason it showed is no longer why Tahoma kept
the sandbox (reload the page to see the new one). A turn also keeps the old sandbox while another of the
coworker's turns is running in it, and a later turn tries again. Memory, skills, and the
threads of Claude Code, Codex, `claude-agent-acp`, `codex-acp`, `agy` and OpenCode carry over to the new sandbox, repos are cloned again, and the
coworker's `setup.sh` runs again after selected workspace files are restored.
Other installed packages and files outside `memory/` don't carry over.
When a turn moves the coworker, `memory/` keeps its git history too, copied
straight from the old sandbox to the new one; Tahoma keeps no copy of the history. After
**Replace sandbox**, or when that copy fails (memory with its history over 8 MB, say), memory
comes back from Tahoma's copy without its history. A sandbox made before Tahoma
recorded builds counts as made from an older one.

### Replacing a sandbox

Tahoma's `replace_sandbox` tool replaces another coworker's sandbox with a new one, as when
its disk is full. Ask the root coworker, and the person who asked gets Replace and Keep buttons, as Slack
buttons only they see or a card in their dashboard conversation, good for one answer within 30
minutes. The question lists the work in the sandbox's repos that no remote has (as above),
which goes with it. On Replace, Tahoma copies the coworker's memory, selected workspace files and threads out and
removes the sandbox; a copy that fails, as one can on a full disk, comes back from Tahoma's
copy of an earlier turn. The coworker's next turn starts in a new sandbox: memory comes back
without its git history, repos are cloned again, and `setup.sh` runs again. It refuses while the
coworker is working on a turn, for a local, machine or Rex sandbox (a folder on a computer others
use), and for the ACP agents above whose threads live only in the sandbox. A Replace after
Tahoma moved or replaced the sandbox, or after a turn of the coworker started in it, changes
nothing: the turn may have left work the question didn't name, so ask again. Any replacement of a
sandbox, this one, **Replace sandbox** or a turn's move, ends its disk problems ([Problems and
alerts](problems.md#disk-warnings)).

### Public ports

Tahoma makes each sandbox with E2B's public traffic off (`network.allowPublicTraffic:
false`). E2B otherwise serves every port a process in the sandbox listens on, one bound to
127.0.0.1 included, at `https://<port>-<sandbox id>.e2b.app` to anyone who has the sandbox's
ID, which the dashboard shows on each turn. With it off such a link answers 403, so a
coworker can't give anyone a link to a server it runs. E2B takes the setting only when it
makes a sandbox: one made before Tahoma set it keeps public ports until the coworker
moves to a new sandbox, as above.

### Disk, memory and checkouts

The coworker’s Resources tab shows the latest E2B or Nitro readings and their age. Four graphs
show free disk space, available memory, free inodes and the worktree count over the same 24 hours.
Hatching marks periods without readings. An isolated reading appears as a dot, and a
replacement sandbox starts a new line. Its worktree bar splits the checkouts into in use or
queued, clean and idle, unsaved work (kept for one of the reasons below), and not checked
(a Git command failed or took over 5 seconds, or the 25-second scan ran out of time). A turn
or open terminal samples about once a minute. Below 2 GiB of free disk, 10% free inodes or 10%
available memory, the other coworker tabs show a compact warning with a link to Resources.
Opening the page reads the saved sample without waking the sandbox. A sample that finds less than 2 GiB free removes clean, idle checkouts, oldest
conversation first, until 4 GiB is free. When a scheduled turn ends, a sample first stops
what the turn's harness left running in the conversation, such as an MCP server that
outlives Claude Code: it sends SIGTERM and waits up to 5 seconds, and a process still there
keeps the checkout. It then removes that conversation's clean checkouts whatever the free
space: nothing else runs there unless someone replies to it. A sample moves each checkout
aside before deleting it and Git's record of it, so a deletion that fails partway leaves
nothing where the next turn checks the branch out (Tahoma logs `removed checkouts left
files behind`). A clean checkout is a worktree of Tahoma's clone of its repo and has no
changed or untracked files, no `git worktree lock`, no Git operation in progress, and no
commit that no remote has, except on a branch whose upstream is gone: pushed, then deleted
on the remote, as when its pull request is squash-merged. The branch keeps those commits.
Ignored files, such as installed dependencies and build output, don't count, and go with
the checkout. Queued and running conversations, a detached harness holding its
conversation lock, and processes working in a conversation count as busy. While removing,
the sample holds each conversation's lock from its checks to the removal, so a turn
starting there waits for it. Branches stay, and the conversation's next turn checks out
the conversation's branch again, also when the removed checkout was on another branch or
a detached commit.

### Terminal

**Terminal**, a tab on an e2b coworker's dashboard page, opens a shell in its sandbox for
debugging: bash in the home directory, as the user turns run as. Tahoma relays it over a
WebSocket, so the sandbox's envd token never reaches the browser. The shell's environment
has none of the coworker's secrets, but a harness running a turn has them in its own, which
the shell can read. Opening and closing a terminal go in the audit log; leaving the tab, or
Tahoma shutting down, kills the shell. A terminal keeps the sandbox up only while someone
types in it: Tahoma closes it after 10 minutes without a key, and E2B pauses the sandbox,
which stops its billing, up to two minutes later. A turn keeps its sandbox up for 10 minutes
after it ends, and neither a turn nor a terminal shortens the time the other asked for. A
key, or coming back to the page, opens a new shell, and the sandbox resumes.

### Building the templates

The npm harness CLIs and ACP adapters are pinned in `images/e2b/tools/package.json` and
`images/e2b/tools/package-lock.json`: Tahoma parses their output, so a newer version or
dependency arrives only with a commit that updates the lockfile. They install into
`/usr/local/lib/sandbox-tools` with `npm ci --omit=dev --ignore-scripts` and only the audited
setup each CLI needs (no package lifecycle scripts run as root during the build); the ACP
adapters `claude-agent-acp` and `codex-acp` run the image's Claude Code and Codex, the
versions the `claude` and `codex` harnesses run, instead of copies of their own. The
remaining tools are each installed in a step, and so a layer, of their own, the ones bumped
least first, so a builder that caches steps, as E2B's does, redoes only a bumped tool's
step and the ones after it. `gh`, the one tool not pinned, goes last, so every such rebuild
installs the newest.

Templates belong to an E2B team, and Tahoma looks for them in the team of its own
`E2B_API_KEY`, so build them with a key of that team. Run `npm ci && node build.mjs` in
`images/e2b/` when the recipe or relay changes. Keep the key private because it can
access every sandbox in the team. Coworkers move to the new build as described above.

## Nitro

`"sandbox": "nitro"` runs a coworker in a pod on an EKS Auto Mode cluster, each pod in a
Firecracker VM of its own (Nitro Sandboxes: `runtimeClassName: isolated-sandbox`) on x86-64,
as E2B is. The pod's home, `/home/user`, is
an EBS volume that starts at 50 GiB and outlives the pod: repos, checkouts, unpushed work, caches, `~/.local`,
`memory/` and every agent's sessions carry over from one pod to the next, and Tahoma
deletes the volume only when it deletes the coworker. Tahoma also copies memory and the
sessions it keeps a copy of into Postgres after every turn, as for every sandbox. A pod can't pause as an E2B
sandbox does, so only the home outlasts it: running processes and `/tmp` are gone when it
stops, and so are packages setup.sh installed with apt or a global npm install. setup.sh runs
again in each new pod to reinstall them.

A pod stops 50 minutes after its last Keepalive, which a turn sends every 200 s while it runs and a
terminal while someone types in it, and the next turn starts a new pod. A pod at least 24 hours
old also stops once 10 minutes pass without a Keepalive, so a coworker that is never idle for
50 minutes still moves to the current image. A younger pod stays up past its deadline while
`git gc` runs. A git gc killed when its pod stops leaves `gc.log.lock` behind, and every
later automatic gc in that repository then exits without repacking, so its packs pile up
and fill the disk. Each new pod deletes that lock in the clones in `repos/` and ox's. The
cluster removes a node 10 minutes after its last pod stops.

`image` sets the size: `tahoma-base`, or no image, is 2 vCPU and 4 GiB, and
`tahoma-base-large` is 4 vCPU and 8 GiB. A Nitro VM's vCPUs are its CPU request, and the
8 vCPU of E2B's `tahoma-base-large` would need a 16-vCPU node. Both sizes run the image in
`NITRO_IMAGE`. Nitro coworkers get the
Terminal tab, the resource readings on the coworker page and the removal of idle checkouts
described above. The dashboard offers no **Replace sandbox** for an outdated pod, since each
new pod already runs the current image. A pod keeps the size it was made with, so after a
revision changes `image` the top of the coworker page says what the pod runs at and what its
revision asks for, with **Restart now**: it stops the pod, keeping its home, unless a turn may
be running in it, and the next turn starts a pod of the new size. To empty a coworker's home, pause it, delete its pod and then
its volume claim (`<pod name>-home`, namespace `tahoma`) with kubectl, and resume it: memory,
without its history, and Claude Code and Codex threads come back from Tahoma's copies.

### Growing a Nitro disk from Slack

A [manager](tools.md#authority) can ask a coworker “Grow your disk to 100 GiB.” If
the disk is too full for the coworker to answer, ask Tahoma “Grow Finch’s disk to
100 GiB.” Give the new total in whole GiB, up to 1,024 GiB. The `grow_disk` tool
shows the current and proposed sizes in a private Slack message. Choose **Grow** or
**Keep** within 30 minutes. A larger disk costs more and cannot shrink.

[Running Nitro pods cannot see an EBS expansion](https://docs.aws.amazon.com/eks/latest/userguide/sandboxing-limitations.html).
On approval, Tahoma waits up to a minute for the requesting turn to finish and refuses
if the coworker is still busy. It stops the pod, which closes terminals and ends
processes, then expands the existing home volume. Repos and unpushed work stay.
Wait for Tahoma’s reply before starting another turn. The next pod mounts the
larger disk. Check the space with `df -h "$HOME"`. If Tahoma reports an unconfirmed
expansion, check the status and events of the `<pod name>-home` claim in namespace
`tahoma` before retrying.

### The image

`node build.mjs --dockerfile <dir>` writes the same recipe as a Docker build context (also
used for `docker` sandboxes), with a user `user` (uid 1000) that has passwordless sudo, and
tini. Build it
for linux/amd64 and push it where the cluster can pull it; `NITRO_IMAGE` names it, and each new
pod pulls it again, so a push reaches every Nitro coworker at its next pod.

### What the cluster needs

Tahoma calls the cluster's API with an IAM token signed with its own AWS credentials (on
ECS, its task role), so it needs no kubeconfig. The cluster needs the following, under these
names, which are fixed in Tahoma's code:

- EKS Auto Mode with Nitro Sandboxes, which runs a pod that asks for
  `runtimeClassName: isolated-sandbox` in a VM of its own;
- the namespace `tahoma`, with an access entry that lets Tahoma's IAM identity edit it;
- the StorageClass `tahoma-home` for the home volumes. To enable disk growth, set
  [`allowVolumeExpansion: true`](https://kubernetes.io/docs/concepts/storage/persistent-volumes/#expanding-persistent-volumes-claims)
  on this class and grant Tahoma permission to patch persistent volume claims in `tahoma`;
- the NodePool named by `NITRO_NODE_POOL` (defaults to the cluster name) of x86-64 nodes, which the pods select. They tolerate the
  taint `<NITRO_DOMAIN>/sandbox` (`NoSchedule`), which keeps other pods off those nodes.

Tahoma needs these settings:

| Variable | |
|---|---|
| `NITRO_ENDPOINT` | the cluster's API server URL |
| `NITRO_CA` | the cluster's CA certificate: base64-encoded PEM, as EKS gives it |
| `NITRO_CLUSTER` | the cluster's name, which Tahoma's IAM token is signed for |
| `NITRO_IMAGE` | the sandbox image, `<registry>/tahoma-sandbox:current` |
| `NITRO_DNS` | the nameserver pods use, such as the VPC's resolver (its base address + 2) on a cluster without a DNS add-on |

## Deleting a coworker's sandbox

Deleting a coworker records a removal for each of its sandboxes in the same transaction that
deletes its rows, then tries to remove them at once.

- **Retries:** a failed or interrupted removal is retried with a backoff of 5 seconds to 5 minutes.
- **Hold:** a removal stays recorded for an hour after it first succeeds and runs again, so a
  sandbox still being created at deletion is removed too.
- **Alert:** a sandbox not removed after 24 hours opens a `tahoma/sandbox/orphaned`
  [problem](problems.md) naming its provider and name.
- **Temporal:** with [Temporal](temporal.md#sandbox-removals) on, each removal runs as a
  workflow, and the reaper only hands it back one that stalled.
- **Not recorded:** a sandbox with an imported name Tahoma can't pass to a provider, or from a
  revision whose config no longer parses, gets no removal. The delete lists it under
  "Not removed" so you can remove it by hand.

### When Tahoma can't remove one

Some removals can never succeed, such as on a deregistered machine or with a removed provider
key. Remove the sandbox by hand, then drop its record:

```sh
tahoma sandbox-removals list        # key, provider, name, coworker, age, tries, error, gone
tahoma sandbox-removals forget KEY  # drops the record and writes an audit entry
```

`forget` leaves the sandbox itself untouched. It ends the problem when no other removal is
overdue.

## Moving between E2B and Nitro

A revision that changes a coworker's `sandbox` from `e2b` to `nitro`, or back, moves it at its
next turn, as a newer E2B template build does ([Moving to a new build](#moving-to-a-new-build)). The turn copies memory,
with its git history, and Claude Code and Codex threads out of the old sandbox, makes one on
the new provider, and removes the old one. It moves only when nothing would be lost, for the
same reasons (the sessions that count are those of the harness of the coworker's last revision
on the old provider), and not while another of the coworker's turns runs in the old sandbox.
Until then the coworker's turns, its terminal and the tools that read its sandbox stay in the
old one. From the revision on, the top of the coworker's page says a move is pending, with **Move now**,
which makes the move at once as the next turn would, or says what would be lost. While a
move runs, from a turn or **Move now**, the page says so to whoever opens it, and draws itself
again once the move is done. Once a turn
has kept the old sandbox because something would be lost, the page says what, and **Move now**
moves the coworker anyway, giving that up, as long as that is still why Tahoma kept the
sandbox; its next turn then starts on the new provider from Tahoma's copies. A coworker
asked to switch can propose the revision itself with `update_coworker`; the person it is
talking to confirms it.

Tahoma knows which provider a coworker's sandbox is on from the ID it last recorded for it
(`coworkers.sandbox_id`), which starts with the provider's name (`e2b:…`, `nitro:…`): turns
and moves record the sandbox they use, and a replace leaves it empty; a coworker with none
recorded yet goes by its newest turn's. The old sandbox is looked for with the image of the
coworker's newest revision on its provider. Tahoma moves a coworker only between providers
that can find a sandbox without making one (`sandbox.Finder`: E2B's, Nitro's and Rex's). A revision
on any other provider starts the coworker there from Tahoma's copies and leaves the old
sandbox where it is. A move whose old sandbox is gone also starts the coworker on the new
provider from Tahoma's copies.

## Daytona

`"sandbox": "daytona"` runs coworkers on [Daytona](https://www.daytona.io) using `DAYTONA_API_KEY`.
Each `Exec` uploads environment variables to a temporary `0600` file via the toolbox file-upload
API, sources and deletes it before running the script, separates `stderr` from `stdout`, and
derives the toolbox command timeout from the caller's context deadline (default 600 s). Note: the
Daytona provider is tested against a fake toolbox server and has not yet been exercised against a
live Daytona account.

## Local agents with Compose

On the first `just up` (or `just reconfigure`), choose a CLI by name and confirm that
coworkers may run commands as you. Only do this for trusted local development. Tahoma
and Postgres stay in Docker. The root coworker and new coworkers use the
[`machine` sandbox](#run-a-coworker-on-your-own-machine) on your computer, with access to
your files and CLI logins. This shortcut requires loopback dev login without Slack.
It skips the sandbox image and the remaining integration prompts.

Setup checks for a claude.ai login with `claude auth status` and a Codex login with
`codex login status`. For Antigravity (`agy`), OpenCode, Gemini CLI and GitHub Copilot,
it checks for the executable only. Sign in with the selected CLI before using it.
When `claude-agent-acp` or `codex-acp` is missing for a local agent, setup detects it and
asks whether to install the pinned adapter under `data/dev-machine/` (lockfile-pinned) or
globally on `PATH`. The host daemon uses Go and ensures any missing workspace-local adapter
is installed under `data/dev-machine/` on `just up`. Machine registration and CLI logins
don't require copying a token into `.env`.

`just up` reuses the running daemon when the Tahoma container is unchanged.
Use `just restart` to restart it or `just down` to stop it along with
Compose. Running Docker Compose directly doesn't manage the daemon. Its log is
`data/dev-machine/machine.log` and coworker directories are under
`~/tahoma-machine/<name>/` (outside the repository checkout, so local coworkers
don't pick up this repo's Git metadata, hooks, `AGENTS.md`, or `.sageox/`; any
existing `data/dev-machine/work/` directory from an earlier checkout is moved
there automatically on startup).
Coworkers on local and `machine` sandboxes do not inherit your local SageOx
login or `ox` daemon by default; give a coworker its own `SAGEOX_TOKEN` secret
to connect it to SageOx, or opt in during setup (or set
`TAHOMA_LOCAL_SAGEOX_LOGIN=true` in `.env`) to share your local `ox` login
([SageOx](sageox.md)).
Switching the default with `just reconfigure` leaves existing non-root coworkers' settings
unchanged. Coworkers assigned to a stopped machine stay offline.

## Run a coworker on your own machine

```bash
./tahoma add-machine laptop      # on the Tahoma side; prints the command below with a token
TAHOMA_URL=https://tahoma.example.com TAHOMA_MACHINE_TOKEN=… tahoma machine   # on the machine
```

Then create a coworker with `"sandbox": "machine", "image": "laptop"`. Each coworker gets
its own directory under `~/tahoma-machine` (`TAHOMA_MACHINE_ROOT`). The machine's HOME is
shared, so the harness uses that machine's own CLI logins and tools (except SageOx, which
is isolated from the host user's local `ox` login and daemon by default so coworkers never
write to your SageOx account or ledgers; pass `TAHOMA_LOCAL_SAGEOX_LOGIN=true` on both
Tahoma and `tahoma machine` to opt in): a `claude` or `codex`
coworker needs `claude-agent-acp` or `codex-acp` installed there ([Harnesses and models](coworkers.md#harnesses-and-models)). Every coworker on a machine runs
as its OS user, so they are not isolated from one another or from the machine token: give a
coworker that talks to people you don't trust with the others a machine of its own; an
`asker` connection is refused on `machine` for that reason.

`tahoma machine` dials out to Tahoma, long-polling over HTTPS, so the machine needs no
inbound access; its commands queue in Postgres, sealed, so any Tahoma process serves it.
The daemon advertises `X-Tahoma-Machine-Caps: writefile` on polls so `WriteFile` executes
directly in Go without spawning a shell (falling back to chunked `Exec` for older daemons).
The daemon runs at most 16 commands concurrently, enforces each command's caller deadline
(capped at 30 minutes), and Tahoma reaps completed or stale queued commands after 1 hour.

## Rex

`"sandbox": "rex"` runs a coworker on a [Rex](https://www.superlogical.com/rex) server, such as a
Mac whose Claude subscription its coworkers use. Tahoma drives the server with the `rex`
command from its PATH, as it drives Docker with `docker`; Tahoma's image has rex 1.0.1.
`image` is the server's address, `host` or `host:port`, which Tahoma reaches over https, and
it must be one of the machines Tahoma can use ([Machines](#machines)): a coworker can change
its own config, so Tahoma connects only to the machines its deployment allows. When Tahoma
reaches them through a proxy, such as a Tailscale sidecar's for machines on a tailnet, set
`TAHOMA_REX_PROXY`; only `rex` uses it, and `rex` gets none of Tahoma's environment.

Each coworker gets `~/tahoma/<sandbox name>` in the home of the user the server runs as, and
that is its HOME too, so coworkers keep their own git, Claude Code and ox settings and skills,
and `setup.sh` runs there (on a Mac: `brew`, not `apt`). The home is `0700`, so the computer's
other users can't read it, but the coworkers all run as that one user, so they are not isolated
from one another: each can read the others' files and secrets, and the credentials Tahoma
gives their turns. Give a coworker whose credentials the others mustn't have a server of its
own; an `asker` connection is refused on `rex` for that reason. A coworker's
commands run in a Rex session named after its sandbox, where whoever the server lets in can
watch them in the Rex app. A revision that moves a coworker between `rex` and `e2b` or `nitro`
moves it as [Moving between E2B and Nitro](#moving-between-e2b-and-nitro) describes, except that
memory's git history stays on the server when the coworker leaves `rex`, since another coworker
there could have planted a hook in it: the new sandbox gets Tahoma's copy of memory's files.

`Exec` copies a file holding the script and its environment into the home's `.rex/` with
`rex cp`, runs a fixed command with `rex run --wait`, and copies the output back: rex shows a
command's output only as its terminal's screen. The file deletes itself before the script runs,
since Rex saves a terminal's command line and its `--env` values. The command runs the script
without a terminal, through `perl`'s `setsid` (macOS has no `setsid` command), as other
providers run scripts, so a program that asks for a password fails at once instead of waiting
for ever. A command costs three `rex` calls, about 250 ms against a server on the same computer.
The claude, codex and acp harnesses run `tahoma acp-turn` as their relay, which must be the
build Tahoma itself is, so `Ensure` copies Tahoma's build for the machine's system (its own
executable, or `tahoma-<os>-<arch>` beside it; Tahoma's image has `tahoma-darwin-arm64`)
into the coworker's `.rex`, again only when the build changes, as after a deploy, and commands
get its path as `$TAHOMA_BIN`.
`rex` connects through a proxy inside Tahoma that lets it reach that one server, so a redirect
from the server leads nowhere. Tahoma caps each command's stdout and stderr on the server at
its `Exec` limit (default 32 MiB per stream) before copying them back, and still stops `rex` once
the server has sent past the transfer budget (64 MiB for control calls, or up to twice the stream
limit plus 1 MiB for `Exec`), a download has written past it (`rex` unpacks what the server sends
compressed), `rex` has printed 1 MiB, or, on Linux, it holds 256 MiB of memory; a server-written
output file over 64 MiB still fails.

### Machines

`TAHOMA_REX_SERVERS` lists the machines: addresses, or `tag:<name>` for every device on the
tailnet that carries that Tailscale tag, which Tahoma reads from Tailscale's API with its OAuth
client each time it checks a machine. With a tag, a machine joins the list when a tailnet admin
gives it the tag, with no change to Tahoma, and only someone the tailnet policy makes the tag's
owner can give it. Coworkers see the machines with `list_machines`, which also says whether each
is online, which coworkers are on it, and how to add one. A person puts a coworker on a machine on
its Config tab, or by asking it, or Tahoma, to change its sandbox, and confirming the
change.

Anyone's coworkers may run on any listed machine, so each machine runs its Rex server as a user
that holds nothing of its owner's. The user's login PATH needs `perl` (macOS has it), `git`,
`flock`, without which two turns of one coworker can run its `setup.sh` at once, and the
harnesses' CLIs. To add a Mac, its owner:

1. Creates a standard macOS user for coworkers (System Settings > Users & Groups). On a Mac
   someone also uses, they make their own home folder private with `chmod 700 ~` in their own
   account: other users can read much of it by default.
2. From an admin account, installs [Homebrew](https://brew.sh), then runs
   `brew install git flock node gh` and
   `npm install -g @agentclientprotocol/claude-agent-acp@0.115.1`, the claude harness's ACP
   adapter, with `@agentclientprotocol/codex-acp@2.13.0` for Codex coworkers: the versions
   `images/e2b/build.mjs` installs in Tahoma's sandboxes. Installed this way, the coworkers'
   user can't update them. Tahoma copies its own relay to the machine.
3. Logs in as the coworkers' user, adds Homebrew to its PATH
   (`echo 'eval "$(/opt/homebrew/bin/brew shellenv)"' >> ~/.zprofile`), installs
   [Rex](https://www.superlogical.com/rex), opens it, and adds it to Login Items. Rex's server
   runs only while that user is logged in, so the user stays logged in (a Mac that should come
   back after a restart needs automatic login, which needs FileVault off), and the Mac stays
   awake while coworkers should run on it.
4. Asks a tailnet admin for a one-time auth key for the tag, then, in a terminal tab in Rex as
   the coworkers' user, runs
   `rex server tailscale on --hostname <machine>-rex --advertise-tag tag:rex --allow-tailnet-members --auth-key-file -`,
   pastes the key, and presses Return, then Control-D. Once `rex server status` says Tailscale is
   running, the machine is listed. A restarted Rex server goes back to its start flags, so after
   a restart, if Tailscale is off, they run `rex server tailscale on --allow-tailnet-members`
   again (the machine keeps its sign-in, so no new key).

For a tailnet, once:

- In the tailnet policy, a tag for the machines, such as `tag:rex`, that only admins own; a tag
  for Tahoma's own node, such as `tag:tahoma-rex`; and one grant, from `tag:tahoma-rex` to
  `tag:rex` on port 443. With `--allow-tailnet-members`, Rex lets in anyone the policy lets
  reach it, and a connection can do anything the server's user can, so nothing else may reach
  `tag:rex`: an allow-all rule (`"dst": ["*"]`) reaches it too, so narrow that rule's
  destinations first.
- For Tahoma, `TAHOMA_REX_SERVERS=tag:rex`, its Tailscale OAuth client
  (`TAILSCALE_OAUTH_CLIENT_ID` and `_SECRET`, with a scope that reads devices, such as
  `devices:core`), and a way onto the tailnet. On a host that runs Tailscale, that is all. In a
  container without a TUN device, as on AWS Fargate, run `tailscaled` beside Tahoma in
  userspace mode, tagged `tag:tahoma-rex`, with its outbound HTTP proxy
  (`--outbound-http-proxy-listen`), and set `TAHOMA_REX_PROXY` to that proxy.

What `rex` lacks beside `e2b` and `nitro`:

- Tahoma never removes a `rex` coworker's old checkouts: its cleanup reads Linux's `/proc`
  ([Disk, memory and checkouts](#disk-memory-and-checkouts)). Every scheduled turn checks out
  each of the coworker's repos again, so watch the server's disk.
- The dashboard has no Terminal for it: open the coworker's session in the Rex app.
- Removing a coworker deletes its home and session, but leaves running any process started from
  its home, such as an ox daemon.
- On a Mac, a coworker can't join the tailnet (`request_tailnet` runs Tailscale only on Linux).

### A Claude subscription

For Docker, choose `token` in setup and paste the output of `claude setup-token`.
Setup saves `CLAUDE_CODE_OAUTH_TOKEN` in `.env` and passes it to **every coworker**
through `TAHOMA_SANDBOX_ENV`. To give the subscription to individual coworkers instead,
run `claude setup-token` with the subscription's account and give each coworker the token as
its `CLAUDE_CODE_OAUTH_TOKEN` secret. A coworker that gets that variable, from a secret or
`TAHOMA_SANDBOX_ENV`, gets `ANTHROPIC_API_KEY` set empty, which Claude Code takes as none, so
`claude -p` uses the token instead of a key, even one the command would inherit from its
computer, as a `local`, `machine` or `rex` sandbox's commands do; this holds on every provider. Claude Code's output for the turn (`runs/<run>/out.jsonl` in the
coworker's home) then says `"apiKeySource":"none"`. Without a key,
`list_models` lists only Claude Code's aliases, and the dashboard still prices the turns at
API rates, since Claude Code reports a cost either way. When the plan reaches its usage limit,
turns fail until it resets.
