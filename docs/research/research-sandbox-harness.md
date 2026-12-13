# Tahoma: research on pluggable sandboxes and pluggable harnesses

Date: 2026-10-28. Sources are cited inline. ⚠️ marks claims that come from secondary sources or that I could not check against official docs or source code.

## TL;DR

1. **Language: Go.** Five providers have official Go SDKs:
   - Daytona: `github.com/daytona/clients/sdk-go`
   - Modal: `modal-labs/modal-client/go`, in beta
   - Blaxel: `blaxel-ai/sdk-go`
   - Fly: `superfly/fly-go` and `superfly/sprites-go`
   - microsandbox: has a Go SDK

   The building blocks are also Go-native: Docker (`moby/moby/client`), Firecracker (`firecracker-go-sdk`), and E2B's self-hostable runtime, which is written in Go.

   **No cloud sandbox provider ships an official Rust SDK.** In Rust, every provider means generating a client from OpenAPI or gRPC specs. Rust's main advantage is that the *official* ACP SDK is written in Rust. Go has Coder's `acp-go-sdk`, which is actively maintained and good enough.
2. **Normalize harnesses through ACP.** The Tahoma control plane is the ACP client. Run `claude-agent-acp`, `codex-acp`, `opencode acp`, and `gemini --acp` inside the sandbox. Keep a thin raw-CLI mode for one-shot batch jobs (`claude -p --output-format stream-json`, `codex exec --json`). In that mode, store the NDJSON verbatim and parse only the final result line.
3. **ACP adds a hard requirement on the sandbox interface:** a long-running exec with streaming **stdin and stdout**. Fly Machines' REST exec, Cloudflare's bridge, and possibly boat cannot do this natively. Those providers need an in-sandbox relay.
4. **"boat" is a real product.** It is **boat.dev**, from ASCII (YC). It provides persistent Ubuntu VMs with a REST API and a published OpenAPI spec. Blaxel is covered too, since it is the other plausible match.
5. **Runloop is shutting down.** Transition support ends on 2026-11-13, so do not build on it.

---

## Part 1: Sandbox providers

### 1.1 Comparison matrix

Column key:
- **Mem snapshot / pause**: whether pause or snapshot keeps memory and processes.
- **Fork**: start N new sandboxes from one state.
- **Bidi exec**: streaming stdin and stdout on a long-running process. ACP needs this.

| Provider | API | Official Go | Official Rust | Custom image | FS persist | Mem snapshot / pause | Fork | Bidi exec | PTY | Files | Ports | Max lifetime |
|---|---|---|---|---|---|---|---|---|---|---|---|---|
| E2B | REST control plane + Connect-RPC (envd) | ✗ (community) | ✗ (community) | Dockerfile / any image → template | ✓ volumes, pause | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ `port-id.e2b.app` | 1 h Hobby / 24 h Pro continuous; pause resets the clock |
| Daytona | REST (2 OpenAPI specs) + WS | **✓** | ✗ | image or Dockerfile (Dockerfile only for container sandboxes) | ✓ stop/start, volumes, archive | ✓ VM sandboxes only | ✓ VM sandboxes | ✓ (sessions / PTY WS) | ✓ | ✓ | ✓ | no cap; auto-stop defaults to 15 min |
| Modal | gRPC only | **✓ (beta)** | ✗ | registry image, Dockerfile (Python SDK), builder | ✓ FS snapshots, volumes | experimental, 7-day TTL | via snapshot | ✓ | ✓ | ✓ | ✓ tunnels | 24 h |
| Blaxel | REST (+ OpenAPI for sandbox-api) | **✓** (Stainless) | ✗ | Dockerfile, but the image must contain `sandbox-api` | ✓ auto-standby, volumes | ✓ standby keeps memory, resumes in <25 ms | ✓ | ✓ (WS terminal) ⚠️ stdin on non-PTY | ✓ | ✓ | ✓ preview URLs | no cap |
| boat.dev | REST, OpenAPI `/openapi/boat-v1.yaml` | ✗ (Py/TS) | ✗ | ✗ fixed Ubuntu VM + "environments" | ✓ stop snapshots disk | ✗ ⚠️ | ✓ | ⚠️ NDJSON output stream; stdin undocumented | via SSH | ✓ | ✓ `host` | TTL defaults to 1 h, can be overridden |
| Northflank | REST + undocumented WS exec | ✗ | ✗ | any image / Dockerfile | ✓ volumes | ✗ (pause = scale to 0) | ✗ | ✓ WS | ✓ | tar over exec | ✓ | long-running services |
| Vercel Sandbox | REST (vercel openapi.json) | ✗ | ✗ | OCI image via Vercel registry (amd64) | ✓ auto FS snapshot on stop, drives | ✗ | ✓ | ✓ stdin pipe + NDJSON logs | ✗ | tar.gz write / read | ✓ up to 15 ports | 45 min Hobby / 24 h Pro per session |
| Cloudflare Sandbox / Containers | TS library in Workers; self-deployed "bridge" Worker gives HTTP | ✗ | ✗ | own image (+ `sandbox-shim`) | `snapshotContainer` (beta, FS only); R2 mounts | ✗ | ✗ | in TS ✓; bridge = SSE, no stdin ⚠️ | ✓ (TS) | ✓ | ✓ via Worker | tied to the Durable Object; inactivity cap 6 h |
| Fly Machines | REST + OpenAPI | **✓ fly-go** | ✗ | any OCI image | ✓ volumes + snapshots | ✓ suspend (≤2 GB RAM, not guaranteed) | ✗ | **✗** buffered exec only | ✗ (`fly ssh`) | ✗ (create-time only) | ✓ | none |
| Fly Sprites | REST + WS, OpenAPI + AsyncAPI | **✓ sprites-go** | community crate | ✗ fixed Ubuntu | ✓ persistent disk, checkpoints | warm pause (not controllable) | ✗ ⚠️ | ✓ WS binary frames | ✓ | ✓ | ✓ | none |
| Morph Cloud | REST + OpenAPI; SSH for PTY and files | ✗ | ✗ | base images + snapshot build steps; Docker inside the VM | ✓ volumes | ✓ memory + disk | ✓ (best: N clones with memory) | via SSH ✓ | SSH | SFTP | ✓ | TTL with stop or pause action |
| Runloop | REST | ✗ | ✗ | — | — | — | — | — | — | — | — | **shutting down 2026-11-13** |
| Beam | gRPC + grpc-gateway REST (swagger) | importable beta9 stubs | ✗ | Dockerfile / registry / builder | ✓ volumes, FS snapshot → image | ✓ ("supported runtimes") | ✓ from a memory snapshot | stdin ✓, stdout polled | ✗ ⚠️ | ✓ | ✓ public URL | TTL 600 s default; `-1` = none |
| Docker / Podman (local) | REST over unix socket | **✓ moby/moby/client** | **bollard** (de facto) | ✓ any | ✓ volumes, `commit` | pause (freezer); CRIU checkpoint (Podman mature) | Podman checkpoint export | ✓ hijacked stream | ✓ | ✓ tar archive | host ports | none |
| Firecracker (raw) | REST over unix socket, one per VM | ✓ firecracker-go-sdk (stale tags) | ✗ (immature crates) | build it yourself (OCI → ext4) | build it yourself | ✓ snapshot/load, UFFD | ✓ (memory-file copy-on-write) | build a guest agent (vsock) | build it | build it | build it | none |
| E2B runtime (self-host) | same as E2B | Go server, community Go clients | ✗ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | configurable |
| microsandbox (libkrun, not FC) | embedded library | **✓** | **✓ official crate** | ✓ OCI | ✓ | ✓ snapshot | ✓ | ✓ ⚠️ | ⚠️ | ✓ | ⚠️ | none |

### 1.2 Per-provider notes (with sources)

**E2B**: https://docs.e2b.dev/llms.txt, https://github.com/e2b-dev/E2B/tree/main/spec
- **API**: the control plane is REST (`/v2/sandboxes`, pause/resume/fork/snapshots, templates v3), with OpenAPI at `spec/openapi.yml`. The in-VM daemon `envd` exposes Connect-RPC protos for process and filesystem plus an HTTP `/files`. With `connect-go`, a Go client can be generated directly from the published protos.
- **SDKs**: official JS/TS and Python only. Community Go and Rust clients exist (0–6 stars each).
- **Templates**: `fromImage(any)`, private registries, `fromDockerfile()` (no multi-stage builds). A built template is a VM snapshot (https://docs.e2b.dev/template/how-it-works.md).
- **Persistence**:
  - Pause keeps filesystem and memory indefinitely; a filesystem-only mode exists.
  - Snapshots create new sandboxes from a running one, and **fork** does the same with memory.
  - Volumes; auto-resume on connect (https://docs.e2b.dev/sandbox/persistence.md).
- **Exec**: streaming, background processes, PTY with reconnect.
- **Ports**: public URL `PORT-ID.e2b.app`.
- **Lifetime**: default timeout 5 min; max continuous 1 h (Hobby) / 24 h (Pro) (https://docs.e2b.dev/billing.md).
- **Pricing**: $0.000014/vCPU-s and $0.0000045/GiB-s. Hobby is free with $100 credit and 20 concurrent sandboxes; Pro is $150/mo (https://e2b.dev/pricing).
- **Self-hostable**: the platform is open-source Go at https://github.com/e2b-dev/runtime (Terraform for GCP/AWS/Azure, Kubernetes, or a single-node "Embed" mode; needs KVM).

**Daytona**: https://www.daytona.io/docs/en/tools/api.md, https://github.com/daytona/clients
- **API**: main REST API (`/api`, https://www.daytona.io/docs/openapi.json) plus a per-sandbox Toolbox API (https://www.daytona.io/docs/toolbox-openapi.json). PTY and code interpreter run over WebSocket.
- **SDKs**: official **Go** (`go get github.com/daytona/clients/sdk-go`), TS, Python, Ruby, Java. The old `daytonaio/daytona` repo is archived; core development went private in June 2026.
- **Images**: "Snapshots" are built from a registry image, a Dockerfile, or a declarative builder. VM sandboxes accept only an image reference.
- **Persistence**:
  - Stop/start keeps the filesystem; archive to object storage; volumes are FUSE over S3.
  - VM sandboxes support pause/resume with memory, "hot snapshots" (API only), and fork.
  - Container sandboxes lose memory on stop.
  - Source: https://www.daytona.io/docs/en/persistence.md
- **Exec**: exec, background "sessions" with log streaming, PTY over WebSocket (Go example in the docs).
- **Ports**: preview URLs `https://{port}-{id}.{proxyDomain}`, protected by a token or signed URLs.
- **Lifetime**: auto-stop defaults to 15 min and fires even while processes run; `0` disables it.
- **Pricing**: $0.0504/vCPU-h and $0.0162/GiB-h; disk $0.000108/GiB-h beyond 5 GiB; $200 free credit (https://www.daytona.io/pricing).

**Modal Sandboxes**: https://modal.com/docs/guide/sandboxes.md, https://modal.com/docs/guide/sdk-javascript-go.md
- **API**: gRPC only (`modal_proto`); no REST.
- **SDKs**: official Python, JS, and **Go (beta)**, which moved from the archived `libmodal` repo into `modal-client/go`. Go SDK 0.10.1 (2026-09-10) added a faster sandbox backend you can opt into (https://modal.com/docs/sdk/go/releases).
- **Images**: `FromRegistry` / `FromAwsEcr` / `FromGcpArtifactRegistry` plus `DockerfileCommands` in Go; `from_dockerfile` in Python.
- **Persistence**:
  - Filesystem and directory snapshots (30-day TTL).
  - Memory snapshots (experimental, 7-day TTL).
  - Exit snapshots (beta), volumes, and bucket mounts.
  - No pause/resume primitive.
  - Source: https://modal.com/docs/guide/sandbox-snapshots.md
- **Exec**: streamed stdin/stdout/stderr, `pty=True`, concurrent execs. A filesystem API and encrypted tunnels for ports are available.
- **Lifetime**: default 5 min, max **24 h**, plus `idle_timeout`.
- **Pricing**: sandboxes are billed at the non-preemptible rate: $0.00003942/physical-core-s (1 core = 2 vCPU) and $0.00000667/GiB-s (https://modal.com/pricing).

**Blaxel**: https://docs.blaxel.ai/llms.txt
- **API**: REST. The control plane covers sandboxes, previews, snapshots, fork, and archive. The per-sandbox `sandbox-api` has OpenAPI at https://raw.githubusercontent.com/blaxel-ai/sandbox/refs/heads/main/sandbox-api/docs/openapi.yml, and a terminal WebSocket at `/terminal/ws`.
- **SDKs**: official **Go** (`github.com/blaxel-ai/sdk-go`, Stainless-generated, Go 1.25+), TS, Python.
- **Images**: Dockerfile via `bl deploy`. The image **must include the `sandbox-api` binary**, so arbitrary OCI images do not work unmodified (https://docs.blaxel.ai/Sandboxes/Templates.md).
- **Persistence**:
  - Auto-standby after about 15 s idle, keeping memory, processes, and filesystem; resumes in under 25 ms.
  - Snapshots with memory, plus fork (https://docs.blaxel.ai/Sandboxes/Fork.md).
  - Volumes and Agent Drive.
- **Exec**: async processes, log streaming, keep-alive, WebSocket PTY with reattach.
- **Pricing**: $0.0000115 per GB-RAM-s while active (CPU included); snapshots $0.20/GB-month; standby has no compute charge (https://blaxel.ai/pricing).

**boat (boat.dev, by ASCII, YC)**: https://docs.boat.dev/, https://docs.boat.dev/api/v1.md, https://docs.boat.dev/pricing.md
- **What "boat" refers to**: the product sandbox providers call boat is boat.dev, so I read the user's "boat" as this product rather than Blaxel or Bolt.
- **Machines**: persistent full Ubuntu VMs with Docker, Node, Python, Go, Rust, and common coding agents preinstalled. They include SSH and SCP, a virtual desktop with a browser, and a dedicated IP.
- **API**: REST at `https://boat.dev/api/v1` with Bearer auth (`BOAT_API_KEY`). The OpenAPI spec is at `/openapi/boat-v1.yaml`; the docs say "Generate a client for another language from it".
- **Endpoints**:
  - Lifecycle: `POST /sandboxes` (`ttlSeconds`, `from`), `POST /sandboxes/{id}/stop|resume|fork`.
  - Commands: `POST /sandboxes/{id}/commands`; `stream: true` returns NDJSON. `GET .../commands/{pid}/stream` reattaches.
  - Files: `GET|PUT|DELETE /sandboxes/{id}/files`, plus upload and download URLs.
  - Ports: `POST /sandboxes/{id}/host`.
  - Snapshots: named "saved snapshots".
  - Built-in agents: `prompt`, `steer`, and `interrupt` endpoints for preinstalled harnesses.
- **SDKs**: Python (`boat-sdk`) and TS (`@boatdev/sdk`) only.
- **Images**: no custom OCI images. The VM is a fixed base image, configured through "environments" (repos, vars, secret files) ⚠️.
- **Lifecycle**: stop takes a disk snapshot and stops billing. A stopped disk is kept for 14 days.
- **Pricing**: small (2 vCPU / 4 GB) $0.018/h, default (4 / 8) $0.036/h, large (8 / 16) $0.072/h, xlarge $0.20/h. Plans start at $20/mo per seat, and the fee comes back as included VM time.
- **Stdin**: streaming stdin on an exec is not documented ⚠️. You can still get it over SSH, which boat supports.

**Northflank**: https://northflank.com/docs/v1/application/sandboxes/sandboxes-on-northflank-cloud.md
- **API**: REST at `api.northflank.com/v1` with Swagger at `/v1/swagger-json`. Exec is a WebSocket protocol that is undocumented outside the JS client.
- **SDKs**: JS and Python only.
- **Images**: any image or Dockerfile.
- **Persistence**: volumes. Pause means scale to zero, which loses ephemeral storage. A container-snapshot API exists ⚠️.
- **Files**: copied as tar over exec.
- **Pricing**: from $0.01667/vCPU-h and $0.00833/GB-h (https://northflank.com/pricing).
- **Fit**: weak for Go or Rust, because exec has to be reverse-engineered.

**Vercel Sandbox**: https://vercel.com/docs/vercel-sandbox, https://vercel.com/docs/rest-api/sandboxes
- **Runtime**: Firecracker. A full REST API is part of https://vercel.com/openapi.json, so you can use it without the TS SDK.
- **Images**: OCI images pushed to Vercel's registry (amd64); ENTRYPOINT is not run.
- **Persistence**:
  - Persistent by default, with an automatic filesystem snapshot on stop.
  - Manual `snapshot()` is filesystem-only and stops the sandbox.
  - Fork, and forkable "drives" (beta).
- **Exec**: detached commands, stdin pipe, NDJSON log stream at `GET .../cmd/{id}/logs`. No PTY.
- **Files**: write via tar.gz upload.
- **Ports**: up to 15.
- **Lifetime**: session max 45 min (Hobby) / 24 h (Pro).
- **Pricing**: active CPU $0.128/h (I/O wait not billed), memory $0.0212/GB-h, snapshots $0.08/GB-mo (https://vercel.com/docs/sandbox/pricing).

**Cloudflare Sandbox SDK / Containers**: https://developers.cloudflare.com/sandbox/, https://developers.cloudflare.com/sandbox/bridge/
- **API**: a TypeScript library that runs inside a Worker or Durable Object. There is **no Cloudflare-hosted HTTP API**.
- **The bridge**: Cloudflare's answer is a reference "Sandbox bridge" Worker that you deploy in your own account. It provides `POST /v1/sandbox`, `/exec` (an SSE stream), file PUT/GET, and DELETE. It targets SDK 0.x and has no PTY or port routes ⚠️.
- **Persistence**: ephemeral disk. `snapshotContainer()` (beta) captures the root filesystem only (20 GB cap, 30-day retention).
- **Lifetime**: the instance lives while its Durable Object is alive; the inactivity cap is 6 h.
- **Pricing**: $0.000020/vCPU-s, $0.0000025/GiB-s, plus Durable Object charges (https://developers.cloudflare.com/containers/platform/pricing/).
- **Fit**: poor. Tahoma would have to own and run a TS Worker.

**Fly Machines and Sprites**: https://docs.fly.io/machines/api, https://docs.fly.io/sprites/
- **Machines**:
  - REST with OpenAPI; official Go SDK `superfly/fly-go`; any OCI image.
  - Volumes with snapshots.
  - `suspend` keeps memory, but needs ≤2 GB RAM and is not guaranteed.
  - **Exec is buffered and synchronous** (`{stdout, stderr, exit_code}`): no streaming, no PTY, and no runtime file API. To use Machines with Tahoma you would put your own agent or relay in the image.
- **Sprites** (launched Jan 2026):
  - REST plus a WebSocket exec at `wss://api.sprites.dev/v1/sprites/{name}/exec`, with binary frames `0x00` stdin, `0x01` stdout, `0x02` stderr, `0x03` exit. Sessions survive a client disconnect.
  - Files over REST; an HTTPS URL per Sprite.
  - Official Go SDK `superfly/sprites-go`.
  - Fixed Ubuntu image (no custom images ⚠️).
  - Checkpoints are filesystem-only; warm pause keeps memory but is not user-controllable.
  - Pricing about $0.03825/CPU-h and $0.021875/GB-h, active time only ⚠️.

**Morph Cloud**: https://cloud.morph.so/docs/documentation/overview
- **API**: REST with OpenAPI (https://cloud.morph.so/api/openapi.json), including `exec/sse`. PTY and file transfer go **over SSH and SFTP**.
- **Images**: build on Morph base images through snapshot steps; Docker runs only inside the VM.
- **Persistence**: snapshots capture **memory, disk, and running processes**. `branch` starts N clones. Pause/resume keeps memory.
- **Fit**: the best fork semantics of any provider here. No Go or Rust SDK; Go would use `x/crypto/ssh` and `pkg/sftp`.
- **Pricing**: billed in MCU (1 vCPU-h, or 4 GB-h of RAM), about $0.05/MCU ⚠️.

**Runloop**: https://docs.runloop.ai/docs/transitions/overview. "Winding down its services"; transition support ends **2026-11-13**. Exclude it.

**Beam**: https://docs.beam.cloud/llms.txt, https://github.com/beam-cloud/beta9/blob/main/pkg/abstractions/pod/pod.proto
- **API**: a gRPC `PodService` (`CreatePod`, `SandboxExec`, `SandboxStdout`, `SandboxUploadFile`, `SandboxExposePort`, `SandboxSnapshotMemory`, ...), plus a grpc-gateway REST layer with Swagger.
- **Go access**: the server (beta9) is open-source Go, so its gRPC stubs can be imported directly. Self-hosting is possible.
- **Images**: Dockerfile, registry, or builder.
- **Persistence**: filesystem snapshot to an image; memory snapshot that you can fork from. Default TTL is 600 s.
- **Exec**: stdout is fetched by polling, not streamed. No PTY ⚠️.

**Local Docker / Podman**: https://docs.docker.com/reference/api/engine/
- **SDKs**: Go `github.com/moby/moby/client`, now its own module (the old `docker/docker/client` path is legacy). Rust has `bollard` v0.21.
- **Images, exec, files**: any OCI image. Exec over a hijacked stream with TTY. Files as tar archives.
- **Persistence**: pause uses the cgroup freezer. Podman's `/libpod/containers/{id}/checkpoint|restore` uses CRIU and can export to a tar, which gives you memory fork.
- **Isolation**: containers share the host kernel, so use `runsc` (gVisor) or Kata for untrusted code.
- **Role in Tahoma**: this is the dev and default provider.

**Firecracker**: https://github.com/firecracker-microvm/firecracker, https://github.com/firecracker-microvm/firecracker/blob/main/docs/snapshotting/snapshot-support.md
- **API**: REST over a unix socket, one per VM (v1.17.0). Official `firecracker-go-sdk` (last tag v1.0.0, but commits continue).
- **Snapshots**: snapshot create and load (Full, and Diff in preview), with a file-backed or UFFD memory backend.
- **Restore caveats**: same CPU and kernel required; vsock connections drop on restore; restoring the same snapshot more than once duplicates RNG state and tokens, so use VMGenID.
- **What you would build yourself**:
  - TAP and netns networking, NAT and egress policy, and an ingress proxy.
  - Conversion from OCI image to ext4, plus a guest kernel.
  - A vsock guest agent for exec, PTY, and files.
  - Jailer, snapshot storage, and a scheduler.
- **Shortcuts**:
  - **Self-host E2B's runtime** (Go; envd is already that guest agent).
  - Use **microsandbox** (https://github.com/superradcompany/microsandbox, 8.9k★, official Rust and Go SDKs, OCI images, snapshot and fork). It is built on libkrun rather than Firecracker and runs on macOS too, so it suits a local "microVM" provider.
  - flintlock, firecracker-containerd, and Kata give you VM isolation but no memory snapshot or fork.

### 1.3 Minimal common interface (Go)

Design rule: the required surface is what **every** viable provider can do; everything else is an optional capability that callers detect at runtime. Following KISS, there are no generic plugin registries, just one interface plus optional interfaces checked with a type assertion.

```go
package sandbox

// Provider creates and finds sandboxes. One implementation per backend.
type Provider interface {
    Create(ctx context.Context, spec Spec) (Sandbox, error)
    Get(ctx context.Context, id string) (Sandbox, error)   // reattach after a control-plane restart
}

type Spec struct {
    Image    string            // OCI ref, or a provider template/snapshot id
    Env      map[string]string
    Volumes  []Mount           // ignored → error if provider lacks volumes
    CPU, MemMiB int
    Timeout  time.Duration     // idle/lifetime; provider clamps to its max
    Ports    []int             // pre-declare (Vercel needs it at create)
}

// Sandbox: the REQUIRED surface. Every provider kept in the matrix can do this.
type Sandbox interface {
    ID() string
    // Exec starts a process. Stdin may be nil. Stdout/stderr stream as the process writes.
    // Must support long-running processes with streaming stdin, because ACP runs over stdio.
    Exec(ctx context.Context, cmd Cmd) (Process, error)
    WriteFile(ctx context.Context, path string, r io.Reader, mode fs.FileMode) error
    ReadFile(ctx context.Context, path string) (io.ReadCloser, error)
    Destroy(ctx context.Context) error
}

type Cmd struct {
    Argv []string; Dir string; Env map[string]string
    Stdin  io.Reader   // streamed; nil = closed
    Stdout, Stderr io.Writer
    TTY    bool        // only honoured if provider supports PTY
}
type Process interface { Wait() (exitCode int, err error); Signal(sig int) error }

// OPTIONAL capabilities: discover via type assertion, e.g. if s, ok := sb.(Snapshotter); ok {...}
type Snapshotter interface { Snapshot(ctx context.Context) (snapshotID string, err error) } // restore = Create(Spec{Image: snapshotID})
type Pauser      interface { Pause(ctx context.Context) error; Resume(ctx context.Context) error }
type Forker      interface { Fork(ctx context.Context, n int) ([]Sandbox, error) }
type PortExposer interface { ExposePort(ctx context.Context, port int) (url string, err error) }
```

Why it is shaped this way:
- **Restore is `Create` from a snapshot ID.** Every provider that snapshots (E2B, Daytona, Modal, Vercel, Morph, Beam, Blaxel, boat) restores by creating a new sandbox from the snapshot, so a separate `Restore` method is unnecessary.
- **No separate streaming-logs API.** `Exec` with `io.Writer`s covers it. Providers whose output is NDJSON (Vercel, boat), SSE (Morph), or polled (Beam) adapt inside their implementation.
- **Files are a plain read/write pair.** Directory and tar helpers can be layered on top with `Exec("tar", ...)` if they are ever needed. Do not add them up front.
- **Volumes** sit in `Spec` rather than in a separate interface. A provider without volumes returns an error when `Volumes` is non-empty.

Capability per provider (R = required surface fully supported):

| Provider | R | Snapshot | Pause (memory) | Fork | Ports | Volumes | Notes |
|---|---|---|---|---|---|---|---|
| Docker/Podman | ✓ | `commit` (FS) / Podman checkpoint | ✓ freezer | Podman only | host port | ✓ | default local provider |
| E2B | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ | Go via generated REST + Connect |
| Daytona | ✓ | ✓ | VM only | VM only | ✓ | ✓ | official Go SDK |
| Modal | ✓ | ✓ FS | ✗ | via snapshot | ✓ | ✓ | official Go (beta) |
| Blaxel | ✓ | ✓ | ✓ auto | ✓ | ✓ | ✓ | official Go; custom image needs sandbox-api |
| Vercel | ✓ | ✓ FS (stops box) | ✗ | ✓ | ✓ | drives (beta) | generate from openapi.json |
| Fly Sprites | ✓ | checkpoint (in place) | auto | ✗ | ✓ | n/a (disk persists) | official Go; no custom images |
| Morph | ✓ (SSH) | ✓ memory | ✓ | ✓ | ✓ | ✓ | REST + SSH/SFTP |
| boat | ⚠️ stdin | ✓ | ✗ | ✓ | ✓ | ✗ | REST + SSH fallback |
| Beam | ⚠️ polled stdout | ✓ | ✗ | ✓ | ✓ | ✓ | gRPC stubs in Go |
| Fly Machines | **✗** exec not streaming | volume snapshot | suspend | ✗ | ✓ | ✓ | needs an in-image relay |
| Cloudflare | **✗** from outside Workers | FS (beta) | ✗ | ✗ | ✓ | R2 | needs a self-hosted TS bridge |
| Northflank | ⚠️ undocumented WS | ? | ✗ | ✗ | ✓ | ✓ | defer |

**Suggested build order:** Docker → Daytona → E2B → Modal or Blaxel. That order covers local development, two official Go SDKs, and the strongest memory-fork provider. Defer Cloudflare, Fly Machines, Northflank, and Runloop.

### 1.4 Go vs Rust decision

| | Go | Rust |
|---|---|---|
| Official sandbox SDKs | Daytona, Modal (beta), Blaxel, Fly, Sprites, Docker (moby), Firecracker, microsandbox | microsandbox only (bollard for Docker is community but the standard) |
| Sandbox servers you might self-host or borrow from | E2B runtime, beta9 (Beam), flintlock, firecracker-containerd: all Go | Firecracker itself, microsandbox |
| ACP | `coder/acp-go-sdk` (community, Coder-maintained, v0.13.5) | **official** `agent-client-protocol` crate (reference implementation, with HTTP and WS transports) |
| Harness SDKs | none official; 6+ community Claude Agent SDK ports | none official; a few tiny ports |
| Codegen from OpenAPI / proto | oapi-codegen, connect-go, grpc-go: mature | progenitor / openapi-generator, tonic: fine |

**Recommendation: Go.** Tahoma mostly glues together vendor APIs and subprocess streams. Go has official SDKs or vendor-owned servers for most providers in the matrix, and Rust has them for almost none. The one Rust-only advantage, the official ACP SDK, is offset by a maintained Go SDK and by ACP being a small JSON-RPC protocol. The thing that would change this answer: if Tahoma's core value becomes *running its own microVM fleet* (Firecracker with UFFD snapshots), Rust gains ground. Even then, E2B's runtime shows Go is enough for that.

---

## Part 2: Agent harnesses in headless mode

All flags below were checked against current docs or source on 2026-10-28. Where a flag came only from secondary sources, it is marked *(unverified)*.

### 2.1 Claude Code (`claude`)

Sources: https://code.claude.com/docs/en/cli-reference, https://code.claude.com/docs/en/headless

| Need | Exact flags |
|---|---|
| Headless run | `claude -p "<prompt>"` (`--print`). Add `--bare` for scripted runs: it skips hooks, skills, plugins, MCP servers, CLAUDE.md and auto memory, never reads OAuth or the keychain (needs `ANTHROPIC_API_KEY` or `apiKeyHelper` in `--settings`), and the docs say it "will become the default for `-p` in a future release". |
| Streaming JSON events | `--output-format stream-json --verbose` (NDJSON). Add `--include-partial-messages` for token deltas (`stream_event` lines). Bidirectional: `--input-format stream-json` (one user message per stdin line; with `--replay-user-messages` it echoes them). |
| Final structured output | `--output-format json` gives `result`, `session_id`, `total_cost_usd`; `--json-schema '<schema>'` fills `structured_output`. |
| Resume | `--resume <session-id-or-name>` / `-r`; also accepts the absolute path to the session `.jsonl` transcript. `--continue` / `-c` takes the most recent session in cwd, but skips sessions created with `-p` or the Agent SDK. `--fork-session` (with `--resume`/`--continue`) makes a new ID. `--session-id <uuid>` lets the caller choose the ID up front. `--no-session-persistence` disables saving. |
| Model | `--model <alias-or-full-name>` (`sonnet`, `opus`, `haiku`, `fable`, or a full ID); `--fallback-model a,b`; `--effort low|medium|high|xhigh|max|ultracode`. |
| Permission / approval | `--permission-mode default|acceptEdits|plan|auto|dontAsk|bypassPermissions` (`manual` is an alias for `default`). `--dangerously-skip-permissions` = `bypassPermissions`. `--allowedTools "Bash(git *),Read,Edit"`, `--disallowedTools ...`, `--tools "Bash,Edit,Read"` (restricts the set). `--permission-prompt-tool mcp__<server>__<tool>` routes prompts to an MCP tool. `--permission-prompts none` (v2.1.259+) denies everything that would prompt, for unattended runs. Since v2.1.302, `-p` starts in Manual mode when nothing sets a mode. |
| MCP config injection | `--mcp-config <file-or-json> [...]` plus `--strict-mcp-config` to ignore all other MCP sources. With `-p`, the CLI waits up to `MCP_TIMEOUT` (30 s) for servers before the first turn. `system/init` reports `mcp_servers` (name and status) and `mcp_server_errors`. |
| Other useful | `--append-system-prompt[-file]`, `--system-prompt[-file]`, `--settings <file-or-json>`, `--add-dir`, `--max-turns N`, `--max-budget-usd X`, `--agents <json>`, `--plugin-dir`. |

**Stream events** (NDJSON, one object per line): `system` with `subtype: "init"` (session_id, model, tools, `mcp_servers`, `plugins`, `capabilities[]`), `assistant` and `user` messages (Anthropic content blocks, `parent_tool_use_id` for subagents), `stream_event` (raw deltas, with partial messages on), `system/api_retry`, `permission_denied` system messages, and a final `result` (`total_cost_usd`, `permission_denials`, `session_id`). Stop a turn cleanly with SIGINT; SIGTERM exits 143 and leaves the turn unfinished.

**Claude Agent SDK**: official only in TypeScript and Python (https://code.claude.com/docs/en/agent-sdk/overview). Both spawn the `claude` CLI and speak the `--input-format stream-json` control protocol over stdio (`can_use_tool` permission callbacks, `interrupt`, hooks). No official Go or Rust SDK. Community Go ports exist (e.g. `severity1/claude-agent-sdk-go`, 176 stars; `character-ai/claude-agent-sdk-go`), and so do small Rust ones (`Wally869/claude_agent_sdk_rust`). All of these wrap the same CLI protocol.

**State to persist**: sessions live as `.jsonl` transcripts under `~/.claude/projects/...`. To resume a session in a new sandbox, Tahoma must carry that file across (or rely on the sandbox's persistent volume or snapshot). Because `--resume` accepts the transcript path, carrying it over is a single file copy.

### 2.2 OpenAI Codex CLI (`codex`)

Sources: https://learn.chatgpt.com/docs/non-interactive-mode (the old developers.openai.com/codex URL redirects there), https://learn.chatgpt.com/docs/app-server, and source `codex-rs/exec/src/cli.rs` and `codex-rs/utils/cli/src/shared_options.rs` in https://github.com/openai/codex (latest release `rust-v0.166.0-alpha.6`, 2026-10-29).

| Need | Exact flags |
|---|---|
| Headless run | `codex exec "<prompt>"` (prompt `-` or omitted means read stdin). `--skip-git-repo-check` to run outside a git repo. `--ephemeral` skips writing rollout files. `--ignore-user-config` skips `$CODEX_HOME/config.toml`. `-C/--cd <dir>`, `--add-dir <dir>`. |
| Streaming JSON events | `--json` makes stdout JSONL with events `thread.started`, `turn.started`, `turn.completed`, `turn.failed`, `item.started`/`item.updated`/`item.completed`, and `error`. `-o/--output-last-message <file>`; `--output-schema <file>` for structured final output. |
| Resume | Subcommand, not a flag: `codex exec resume <SESSION_ID> "<prompt>"` or `codex exec resume --last "<prompt>"` (`--all` disables cwd filtering). Fork: `codex exec fork <SESSION_ID> "<prompt>"`. The session ID is in the `thread.started` event. |
| Model | `-m/--model <name>`; `--oss --local-provider ollama|lmstudio`; `-p/--profile <name>`; reasoning effort via `-c model_reasoning_effort=high`. |
| Permission / approval | `-s/--sandbox read-only|workspace-write|danger-full-access` (exec defaults to read-only). `--approve-for-me` routes approvals through automatic review with workspace-write. `--dangerously-bypass-approvals-and-sandbox` (alias `--yolo`) skips both, "intended solely for running in environments that are externally sandboxed", which is the right setting inside an Tahoma sandbox. `--full-auto` **is no longer supported**. `exec` has no interactive approver, so approval policy is otherwise set with `-c approval_policy="never"`. |
| MCP config injection | No dedicated flag. Use `-c` TOML overrides: `-c 'mcp_servers.<name>.command="npx"' -c 'mcp_servers.<name>.args=["-y","pkg"]'`, or HTTP: `-c 'mcp_servers.<name>.url="https://..."'`. Alternatively write `$CODEX_HOME/config.toml` before launch (`CODEX_HOME` points it at an tahoma-owned directory). |
| Auth | `CODEX_API_KEY=<key>` (exec only) or `OPENAI_API_KEY`. |

**App server** (the rich protocol that the VS Code extension and `codex-acp` both use): `codex app-server` speaks JSON-RPC 2.0 over JSONL on stdio, with the `"jsonrpc"` field omitted on the wire. It can also listen on `--listen unix://PATH`, or `--listen ws://127.0.0.1:4500` (WebSocket is marked "experimental and unsupported"). The handshake is `initialize` then the `initialized` notification. Methods include `thread/start` (`model`, `cwd`, `approvalPolicy`, `sandbox`), `thread/resume`, `thread/fork`, `thread/list`, `turn/start`, `turn/steer`, and `turn/interrupt`. Notifications include `item/started`, `item/completed`, `item/agentMessage/delta`, and `turn/completed`. Server-to-client approval requests include `item/permissions/requestApproval`. Typed schemas come from `codex app-server generate-json-schema --out DIR` / `generate-ts`. That makes it easy to codegen Go or Rust types, but the generated types are tied to the Codex version that produced them.

**SDKs**: official TypeScript and Python (`sdk/typescript`, `sdk/python`). No official Go or Rust SDK, but Codex itself is Rust (`codex-rs`), so a Rust Tahoma could in principle depend on `codex-app-server-protocol` types straight from the repo. Community Go: `pmenglund/codex-sdk-go`.

**State to persist**: rollouts live under `$CODEX_HOME/sessions/`.

### 2.3 opencode (`opencode`, now at github.com/anomalyco/opencode)

Sources: https://opencode.ai/docs/cli/, https://opencode.ai/docs/server/

| Need | Exact flags |
|---|---|
| Headless run | `opencode run "<prompt>"` |
| Streaming JSON | `--format json` (raw JSON events) |
| Resume | `-s/--session <id>`, `-c/--continue`; `--fork` (with `--continue` or `--session`) |
| Model | `-m/--model <provider>/<model>`; `--agent <name>` |
| Permission | `--auto` ("Auto-approve permissions that are not explicitly denied"); or inline permission config via `OPENCODE_PERMISSION='{"*":"allow"}'` *(exact JSON shape unverified)* |
| MCP injection | `OPENCODE_CONFIG_CONTENT='<inline json config>'` with an `mcp` block, or `OPENCODE_CONFIG=<path>` |
| Server mode | `opencode serve --port 4096 --hostname 0.0.0.0`; `opencode run --attach http://host:4096` reuses a running server |
| ACP | `opencode acp [--cwd DIR]`: native ACP over stdio nd-JSON |

**HTTP API** (`opencode serve`) publishes an OpenAPI 3.1 spec at `GET /doc`. Basic auth is enabled with `OPENCODE_SERVER_PASSWORD` (user `opencode`, or `OPENCODE_SERVER_USERNAME`). Key endpoints: `POST /session`, `POST /session/:id/message` (sync), `POST /session/:id/prompt_async` (204), `GET /event` (SSE bus; the first event is `server.connected`), `POST /session/:id/abort`, `POST /session/:id/permissions/:permissionID` (`response`, `remember`), and `POST /session/:id/fork`. This is the only harness with a first-class, spec'd HTTP API, so a Go or Rust client can be generated from `/doc`.

### 2.4 Gemini CLI (`gemini`), and its successor Antigravity CLI (`agy`)

**Status change:** the google-gemini/gemini-cli README now says that free and Google AI Pro/Ultra access "moved to Antigravity CLI on June 18, 2026". Gemini CLI is now aimed at Gemini Code Assist Standard/Enterprise users and legacy paid API or Vertex keys, and it is "not optimized for Gemini 4+". Treat Gemini CLI as legacy and plan an `agy` adapter. Source: https://github.com/google-gemini/gemini-cli.

Gemini CLI flags, taken from `packages/cli/src/config/config.ts` in the repo:

| Need | Exact flags |
|---|---|
| Headless | `gemini -p "<prompt>"` (`--prompt`) |
| Streaming JSON | `-o/--output-format text|json|stream-json`. Stream events: `init`, `message`, `tool_use`, `tool_result`, `error`, `result`. Exit codes: 0, 1, 42 (input error), 53 (turn limit). (https://geminicli.com/docs/cli/headless/) |
| Resume | `-r/--resume <id|latest>`, `--session-id`, `--session-file`, `--list-sessions`, `--delete-session` |
| Model | `-m/--model` |
| Approval | `--approval-mode default|auto_edit|yolo|plan`, `-y/--yolo`, `--allowed-tools`, `--policy` |
| MCP | `mcpServers` in `.gemini/settings.json` (write it into the sandbox before launch); `--allowed-mcp-server-names` filters |
| ACP | `--acp` (native; older builds used `--experimental-acp`). coder/acp-go-sdk ships a Gemini ACP example. |

Antigravity CLI (`agy`): `-p/--print`, `--output-format text|json|stream-json` (stream-json added in 1.1.8 with `init`, `step_update`, and `result` events), `--json-schema`, `--sandbox`, `--dangerously-skip-permissions` *(from a third-party cheat sheet, https://computingforgeeks.com/antigravity-cli-cheat-sheet/, and release notes, https://newreleases.io/project/github/google-antigravity/antigravity-cli/release/1.1.8; unverified against official docs)*. A 1.0.6 bug made `agy -p` hang without a TTY (https://github.com/google-antigravity/antigravity-cli/issues/318). There is no native ACP; a third-party `agy-acp-bridge` exists.

### 2.5 Amp (`amp`)

Sources: https://ampcode.com/docs/cli/execute-mode, https://ampcode.com/docs/cli/streaming-json

| Need | Exact flags |
|---|---|
| Headless | `amp -x "<prompt>"` (`--execute`). Auth: `AMP_API_KEY=sgamp_...` (the short-lived token from `amp login` is rejected). |
| Streaming JSON | `--stream-json` (Claude Code-compatible message shapes: `system`/`init`, `assistant`, `user`, `result`); `--stream-json-input` for multi-message stdin; `--stream-json-thinking` adds thinking blocks (not Claude-compatible). |
| Resume | `amp threads continue [<thread-id>] -x "<prompt>" --stream-json`. Execute mode archives new threads unless `--no-archive-after-execute` is passed. |
| Model | No direct model flag. You choose a *mode*, which bundles model, effort, system prompt and tools; the built-in modes are `low`, `medium`, `high`, and `ultra` (https://ampcode.com/docs/models-and-subagents). The CLI flag for choosing a mode isn't in the docs I read *(unverified: possibly `-m/--mode`)*. `--fast` = `--features fast`. |
| Permission | `--dangerously-allow-all` |
| MCP | `--mcp-config '<json>'` with `-x` |
| ACP | No official support. Third-party adapters: `amp-acp` (npm; the Zed registry lists "Amp"), `@edlsh/amp-acp`, and `acp-amp` (PyPI). |

Because Amp's stream-json "tries to be compatible" with Claude Code's, one parser can serve both, with a little extra handling for Amp-only fields.

### 2.6 Agent Client Protocol (ACP)

Sources: https://agentclientprotocol.com, https://github.com/agentclientprotocol/agent-client-protocol (4.5k stars; `v1.13.0`, `schema-v1.27.0` and `schema-v2.0.0-alpha.10` released 2026-10-27).

**Wire format**: JSON-RPC 2.0, newline-delimited, over **stdio**. The client spawns the agent as a subprocess, and stderr carries logs. The only standardized transport is stdio. A Streamable HTTP/WebSocket transport is still an RFD (`docs/rfds/streamable-http-websocket-transport.mdx`). The Rust SDK already ships `agent-client-protocol-http` (HTTP/SSE and WebSocket).

**Methods (v1)**: `initialize` (capabilities: `loadSession`, `fs`, `terminal`, ...), `authenticate`, `session/new` (`cwd` and **`mcpServers[]`**, so MCP injection is part of the protocol), `session/load` (replays history as `session/update`s), `session/resume` (no replay), `session/list`, `session/delete`, `session/prompt` (returns `stopReason`), `session/cancel` (notification), `session/set_mode`, and session config options (model, mode). Notifications: `session/update` with `agent_message_chunk`, `user_message_chunk`, `agent_thought_chunk`, `tool_call`, `tool_call_update`, `plan`, `available_commands_update`, mode changes, notices, compaction. The agent calls back to the client with `session/request_permission`, `fs/read_text_file`, `fs/write_text_file`, `terminal/create|output|wait_for_exit|kill|release`, and `elicitation/create`. Draft v2 adds `session/fork`, `session/close`, subagents, and more (RFDs in `docs/rfds/`).

**Who speaks it** (registry: https://agentclientprotocol.com/get-started/agents, 52 agents):

| Harness | ACP | How |
|---|---|---|
| Claude Code | adapter | `@agentclientprotocol/claude-agent-acp` (repo agentclientprotocol/claude-agent-acp, formerly zed-industries/claude-code-acp; 2.7k stars, TS, wraps the Claude Agent SDK). Supports v1 plus experimental v2 (`session/list`, `session/resume`, `session/fork`, `session/delete`), permission requests, client MCP servers, subagents. |
| Codex | adapter | `@agentclientprotocol/codex-acp` (TS; it starts `codex app-server` internally). The older Rust `zed-industries/codex-acp` is **archived**. Configured with `INITIAL_AGENT_MODE=read-only|workspace-write|agent|agent-full-access`, `CODEX_CONFIG` (JSON merged into config), `CODEX_API_KEY`. Supports client MCP servers over stdio and HTTP. |
| Gemini CLI | native | `gemini --acp` |
| opencode | native | `opencode acp` |
| Amp | third-party adapters | `amp-acp` etc. |
| Antigravity `agy` | third-party | `agy-acp-bridge` |
| Others (native or registry) | — | Cursor, GitHub Copilot, Goose, Cline, Factory Droid, Kimi CLI, Qwen Code, Mistral Vibe, OpenHands, Junie, Kiro CLI, Docker cagent, ... |

**Libraries**:
- **Rust, official**: `agent-client-protocol` crate (https://github.com/agentclientprotocol/rust-sdk). It is the reference implementation: client, agent, and proxy roles, a proxy-chain "conductor", HTTP/WS transports, and `rmcp` integration for MCP-over-ACP. The protocol repo itself is Rust (schema generated from Rust types).
- **Go, community but serious**: `github.com/coder/acp-go-sdk` (v0.13.5, 245 stars, maintained by Coder; it is listed under the official site's "community libraries"). It has typed client and agent sides, `NewClientSideConnection(client, stdin, stdout)`, extension methods, and examples for bridging Claude Code and Gemini.
- Official: TypeScript (`@agentclientprotocol/sdk`), Python, Kotlin, Java.

### 2.7 Recommendation: normalize through ACP, keep a raw-stream escape hatch

**Use ACP as Tahoma's one harness interface.** Run each harness inside the sandbox as an ACP agent: natively for opencode and Gemini, and through the official adapters for Claude Code and Codex. The Tahoma control plane acts as the ACP *client*.

Why ACP:
1. **It already is the normalization layer.** The four main harnesses each have a maintained ACP path, and the hard mapping work (Codex app-server items to ACP tool calls, Claude SDK permission callbacks to `session/request_permission`) is done by teams that track upstream weekly. Writing per-harness parsers for four or five moving NDJSON formats (Claude stream-json, Codex `--json`, Gemini stream-json, opencode SSE, Amp) means taking that churn on ourselves.
2. **It covers what headless flags cannot.** Interactive permission approval (`session/request_permission`), MCP injection (`mcpServers` in `session/new`), resume, list and fork, mode and model switching, and cancel are all protocol verbs. With CLIs they are flags that differ per harness, and approvals are mostly impossible in `-p`/`exec`.
3. **One long-lived process per session** fits sandboxes better than respawning `claude -p --resume` for every turn.

The costs, and how to handle them:
- **Adapters are Node.** Claude and Codex ACP need `node` in the sandbox image. Most coding images have it already. The adapters also ship standalone binaries (`codex-acp` builds `dist/bin`).
- **Lowest-common-denominator events.** ACP flattens away harness-specific detail: per-turn cost (`total_cost_usd`), exact token usage (partly addressed by the `session-usage` and `end-turn-token-usage` RFDs), and structured output. Pass `_meta` through untouched and record raw adapter stderr and transcripts.
- **Transport.** ACP is stdio, so the sandbox's `exec` must support **bidirectional streaming stdin/stdout on a long-running process**. That becomes a hard requirement on the sandbox interface (see Part 1). If a provider can't do it, put a tiny in-sandbox relay that bridges stdio to WebSocket (the Rust SDK already has the WS transport).
- **Fully unattended batch runs** (no approvals, single prompt, want `result` cost and JSON schema): keep a thin "raw CLI" mode that runs `claude -p --output-format stream-json`, `codex exec --json`, and so on, and stores the NDJSON verbatim. Do not build a normalizer for it at first; only parse the final `result` line for status and cost. Add per-harness parsers only when a real consumer needs a field ACP lacks.

**Go vs Rust**, judged on the harness side:
- Rust has the **official** ACP SDK (the reference implementation, with HTTP/WS transports and a proxy conductor). The Codex app-server protocol types are also Rust in the upstream repo.
- Go has `coder/acp-go-sdk`, which is solid and actively maintained (pushed 2026-10-28), plus more community Claude Agent SDK ports (6+ Go repos against ~4 tiny Rust ones).
- Neither language has an official Claude, Codex, or opencode SDK. On the harness side ACP is a wash: both have a good ACP library. The decision should come down to the sandbox side (Part 1).
