# Coworkers

## Concepts

| | |
|---|---|
| **Coworker** | A name, a Slack app, and a current **revision**. |
| **Revision** | Immutable JSON config: the coworker's files, harness/model/mode/args, sandbox/image, repos, channel, watched channels, Slack handle, voice on calls, connections, turn limit, alert bots, AWS role and Slack thread and message settings. Every change is a new revision; rollback restores an old one as a new revision. A running turn keeps the revision it started with. A change that adds an `https://github.com` repository is refused when GitHub answers that it has none the coworker's `GITHUB_TOKEN` can read; local and machine sandboxes, which clone with their computer's own credentials, aren't checked. |
| **Files** | The coworker's own files, in the formats other agent tools read: `AGENTS.md` (what it does: its instructions), `SOUL.md` (who it is: voice, tone, what it won't do; optional) and skills (`skills/<name>/SKILL.md` and the files it uses, in the [Agent Skills](https://agentskills.io) format). `SOUL.md` and then `AGENTS.md` open the prompt when a session starts, and again when the instructions block they open changes: after a revision change, or a deploy that words the rest of the block differently. Skills are installed in `~/.claude/skills` and `~/.agents/skills`, where Claude Code, Codex and OpenCode look for a user's own skills; only docker, e2b, nitro, daytona and rex sandboxes take them, because local and machine sandboxes share a person's HOME. `setup.sh` (optional) is a bash script that installs what the coworker needs beyond its sandbox's image, such as packages (with `sudo`), CLIs, fonts or models: bootstrap runs it with `bash -e` in `$TAHOMA_HOME`, after the repos are cloned, once in each new sandbox and again when it changes, and keeps a copy of the version that ran to the end in `$TAHOMA_HOME/setup.sh`. If it fails, so does the turn, with the end of its output (all of it is in `.setup.log`). It runs only in docker, e2b, nitro, daytona and rex sandboxes, for the same reason as skills. Tahoma's instructions have it write one for a new coworker that needs tools, and every coworker with a sandbox of its own is told to add to its own when a person asks it to keep a tool. Edit them in the dashboard's Config tab or with `update_coworker`; every coworker but Tahoma is told that its instructions are its `AGENTS.md`, which `read_coworker` gives as saved, without the first line and `SOUL.md` its prompt shows them with; Tahoma's own are in `internal/tahoma/root/` and change only in code. **Export** on the Config tab downloads the coworker as a folder of these files, with `tahoma.json` (the rest of its config and its schedules) and `memory/`; **Import a folder** in New coworker reads one back, without memory or schedules. |
| **Conversation** | A Slack thread (or a dashboard thread) ↔ one harness session, resumed every turn. |
| **Run** | One turn. Durable: held by one Tahoma process under a 30-second lease; if that process dies, any other takes it over and reattaches to the still-running harness. Retries on infrastructure failure by resuming the harness session, never retries a harness's own failure. |
| **Sandbox** | One persistent machine per coworker (`tahoma-<deployment>-<coworker>-<created>`): `memory/` (git), `repos/`, one git worktree per conversation in `conv/<id>/`, `runs/<id>/` output, files posted in Slack in `attachments/<file id>/`. The deployment is a random id each database gets on first start, so a local Tahoma sharing an E2B team or Docker host with another never finds its sandboxes; the coworker's creation time keeps one created later under the same name from getting an old one's. |
| **Memory** | [Topic notes](tools.md#topic-notes) saved with `remember` and read with `recall` live in Tahoma with their revision history. The sandbox also holds Markdown notes in `memory/`, and in `memory/scripts/` the code people ask the coworker to keep. These files are committed after every turn and copied into Tahoma without installed packages (`node_modules`, `.venv`, `venv`), so they survive losing the sandbox. A file backup over 8 MB is skipped. Browse the last saved copy in the dashboard. |
| **Connection** | An MCP server the harness reaches through Tahoma at `/mcp/c/<id>`; Tahoma adds the real credential, so provider keys never enter the sandbox. A `google` connection is a sign-in Tahoma does itself: the harness gets Google's Drive MCP server at `/mcp/c/google-drive`, and each turn also gets `GOOGLE_ACCESS_TOKEN`. |

## Skill library

Use **Skills** in the dashboard to share an [Agent Skill](https://agentskills.io)
across coworkers. Everyone signed in to the dashboard can read the files and
publish versions. Review scripts before assigning them. They run with the
coworker’s access. Keep credentials in [Secrets](secrets.md).

1. Choose **Describe a skill** and explain when to use it and what a good
   result looks like. Or choose **Save as skill** on a coworker’s completed
   dashboard answer. As you type, the browser suggests up to three existing
   skills using words in the brief. It checks names, descriptions and connection
   IDs locally. Choose **View files** to inspect or reuse a match, or **Improve**
   to start an update with your brief. The example stays out of matching.

   **Ask for a draft** sends your brief and the reference text you reviewed
   to a text-only model. Remove private details first. **Edit myself** keeps
   the example in the browser. If the answer is already a complete `SKILL.md`,
   it opens in the editor directly.
2. Edit the instructions, helper files and required connection IDs. To revise
   an existing skill, choose **Edit** or **Improve** on its latest version.
   **Improve** sends only the requested change and the reviewed `SKILL.md`.
   The editor keeps the supporting files and connection IDs.
3. Optionally **Try a sample**. Provide an input and, if useful, an exact
   expected answer. **Compare results** sends the same input with the current
   and proposed instructions in two independent requests. The expected
   output stays in the browser. You can compare the wording of replies.
   This cannot verify that scripts, connections or tools work.
4. **Propose** shares a fixed copy of all files with dashboard users.
   Review it immediately or reopen it under **Pending review**. Inspect
   added, changed and removed files and check the connection IDs. Choose
   **Mark reviewed**, then **Approve and publish**, or **Decline**. Any
   signed-in user can take each step, including the proposer. Each new
   release lists who proposed, reviewed and approved it and when. Older
   releases and direct publications through the original API show only
   the publisher. If another version ships first, start from that version.
5. After publishing, choose a coworker and **Review in Config**, or choose
   **Done** to leave all installations unchanged. For an existing skill, pick
   a version in the library and choose **Use on coworker**. You can also select
   several skills from a coworker’s **Config → Library skills → Choose skills**.
   A warning means a connection ID is missing from
   the config. Adding a skill never grants access or checks the sign-in.
   Save the revision to install the selected versions on the next turn.
   With library skills selected, the combined config and files must fit in
   1023 KiB of encoded JSON. This leaves 1 KiB for the import form within
   the 1 MiB request limit.

To work without a model, choose **Write manually**, **Edit** or **Upload folder**.
A folder must match the `name` in its top-level `SKILL.md`. Uploads skip hidden
files and directories. Each publication saves a complete version and the JSON
request must fit in 1 MiB. Use the version menu and **View files** to inspect
older releases, their publishers and which coworkers use them.

A new release leaves existing selections unchanged. To update, pick a different
version in **Config** and save. To stop using a skill, choose **Remove** and save.
Restoring a coworker revision also restores its version selections.

A coworker can keep its own skills alongside library skills with different names.
Skills require a sandbox with its own home directory. The root coworker’s files
remain managed in code. Export includes the selected files as ordinary skills,
so another installation can import the folder without access to this library.

### Text-only drafts and samples

Drafts and samples each use one model request per input and version.
Provider charges may apply. Tahoma uses the default harness and its
operator-provided model key from `TAHOMA_PROXY_KEYS` or `TAHOMA_SANDBOX_ENV`.
Claude uses `ANTHROPIC_API_KEY` with `claude-haiku-4-5`. Codex uses
`CODEX_API_KEY` with `gpt-5-mini`. Without a supported key or harness, use
the manual editor. A preview has no coworker session, conversation history,
tool access, scripts or coworker credentials. The input limit is 16 KiB
and the reference limit is 64 KiB. The audit log records the requester,
operation and model. Tahoma does not save prompts, sample results or
expected answers in the proposal.

### Importing and updating a public skill

Choose **Import link** and paste a public GitHub repository, a link to a
folder or `SKILL.md` on a branch or commit, or a
`https://skills.sh/owner/repo/skill` link. **Find skills** uses your browser
to read the public GitHub repository without credentials. Review the
folder and commit before choosing **Preview files**. Imports accept one
skill, up to 32 regular UTF-8 text files and 1 MiB before JSON encoding.
For other layouts or when GitHub rate limits requests, use **Upload folder**.

Review the license and treat every file as untrusted. The reported source
comes from the proposer. Files can be edited before review. Published
versions use the stored files and never download code during a turn.
**Check for updates** checks the same path on the recorded branch, or the
default branch for a repository, skills.sh page or exact commit link.
Review the full replacement, including any local edits it would overwrite.
Propose, approve and select the new version separately.

## Harnesses and models

Each harness in `internal/harness` is `Command(turn) → argv, env` and a JSON-lines parser:
`claude` (`claude-agent-acp`, run as an `acp` agent, below), `codex` (`codex-acp`, likewise),
`opencode` (`opencode acp`, likewise), `acp`, and `script` (fake, for tests). Set `harness`,
`model`, `mode` (e.g. Claude `bypassPermissions`/`acceptEdits`, Codex
`read-only`/`workspace-write`, OpenCode `build`/`plan`, where `auto`, `opencode run`'s, means
its default) and extra `args` per coworker; OpenCode's go after `opencode acp`, and `claude`
and `codex` take none. Golden tests parse real captured output of Claude Code and of the ACP
relay.

Creating a coworker doesn't ask for a model: it runs its harness's default until a person asks
it for another. The dashboard shows the model a coworker's turns run on, such as
`claude-opus-5-5` for `opus` or for no model at all: Claude Code picks its default itself,
partly from settings Anthropic serves for the organization, so Tahoma reads it from the turn,
where the relay names the model the agent reports, and from Claude Code's session file when a
turn of `claude-agent-acp` ends, since an older relay names only its model option, an alias or
`default`. Until a coworker's first such turn on its current harness and model, the dashboard shows
the model its config names, if any. `list_models` lists what it can switch to: for `claude`,
Claude Code's aliases (`opus` for the latest Opus, `sonnet`, …) and the models Anthropic has
for the coworker's key; for `codex`, the models in Codex's own catalog (`codex debug models
--bundled` in the sandbox), since OpenAI's model list also has embedding, speech and image
models Codex can't run; for `acp` and `opencode`, the models the agent offered in the
coworker's latest turn on it (Tahoma can't ask the agent otherwise). `create_coworker` and
`update_coworker` refuse a model outside those, since every turn would fail on it, and so does
the dashboard when it creates a coworker or a save changes its model or harness.
`update_coworker`'s `model: default` goes back to the harness's default model, since an empty
field leaves a setting as it is; a coworker with a model set is told so. For an ACP
agent, only a change a turn makes is checked: the sandbox reports the list, so a person on the
dashboard can pick any model, and an agent with no turn yet takes any. New coworker's Model is a dropdown of the chosen harness's
models, typed only for a harness Tahoma can't list, such as OpenCode. A harness changed with
`update_coworker` starts on its own defaults: the old harness's model, mode and args are
dropped, unless a model or mode comes with it.

`claude` runs Claude Code through `claude-agent-acp` on the relay (as `acp` with
`["claude-agent-acp"]` does, below), and goes on with the sessions `claude -p`, which it ran
before, made. Its `mode` is Claude Code's permission mode, `bypassPermissions` when none is set,
as for `claude -p`. Claude Code allows what its mode allows before asking, so what still asks
needs a person's consent, even in `bypassPermissions` (an `ask` rule in its settings or a managed
policy): the relay refuses it in every mode, as `claude -p` did with no one to answer. The model goes in
`ANTHROPIC_MODEL`, an alias or a full model ID, as `--model` took them: `claude-agent-acp`'s own
model setting offers only aliases. It takes no `args`, since `claude-agent-acp` reads none for a
turn: Claude Code's settings go in its `settings.json`, which `setup.sh` can write. Tahoma
refuses to save a `claude` coworker with args, and fails the turns of one saved with them before.
In the `local` and `machine` sandboxes, install `claude-agent-acp` beside Claude Code (`npm i -g
@agentclientprotocol/claude-agent-acp@0.119.2`, the version `images/e2b/tools/package.json` pins). It
uses the computer's Claude Code login, and refuses a claude.ai subscription only when started
with `--hide-claude-auth`, which Tahoma doesn't pass.

`codex` runs Codex through `codex-acp` on the relay (as `acp` with `["codex-acp"]` does, below),
and goes on with the threads `codex exec`, which it ran before, made. Its `mode` is Codex's
sandbox mode: none, `yolo` or `danger-full-access` runs with full access and asks nothing, as
`codex exec --dangerously-bypass-approvals-and-sandbox` did; any other, such as `read-only`,
`workspace-write` or one of `codex-acp`'s own, keeps its sandbox, and the relay refuses what it
asks to do outside it, which `codex exec` never asked. A model in the config starts each session on it at the model's
own reasoning effort. It takes no `args`, since `codex-acp` reads none: Codex's own settings go
in its `config.toml`, which `setup.sh` can write. Tahoma refuses to save a `codex` coworker
with args, and fails the turns of one saved with them before. The `local` and `machine`
sandboxes run the computer's own tools, so install `codex-acp` there (`npm i -g
@agentclientprotocol/codex-acp@2.17.0`, the version `images/e2b/tools/package.json` pins); it uses the
computer's `codex` login.

`acp` runs **any Agent Client Protocol agent**, with `args` as its command:
`["claude-agent-acp"]`, `["codex-acp"]`, `["agy","acp"]` (Antigravity CLI), `["opencode","acp"]`,
`["gemini","--acp"]`, `["copilot","--acp"]`, … (about 30 agents speak ACP). The turn runs `tahoma acp-turn` inside
the sandbox, detached like the other harnesses, so it survives Tahoma restarting; it resumes
the agent's session each turn and reports cost from ACP's `usage_update`. Tahoma makes
[incremental backups](sandboxes.md#session-backups) for Claude Code, Codex, Antigravity CLI
and OpenCode, including `claude-agent-acp`, `codex-acp`, `agy acp` and `opencode acp`.
Their threads can continue in a new sandbox. The `opencode` harness is `["opencode","acp"]`, and
resumes the sessions it made with `opencode run` before. Another ACP agent's
sessions live only in its sandbox, which a newer image doesn't replace, and when that sandbox
is gone anyway, or the agent can't resume (as when the coworker switched to another agent), the agent starts a new session from Tahoma's
record of the thread (what was said, without its tool calls), and the turn's log says so. Checked live with
Claude Code through `claude-agent-acp`: tools, Tahoma's MCP tools, resume, a restart
mid-turn, and the repo's `CLAUDE.md` and hooks. `model` picks one of the models the agent
offers in its model setting (an ACP session config option), such as `gemini-4-argon` for agy.
A turn never runs on another model: one the agent doesn't offer, or any model when it offers no
choice, fails the turn, and the turn's log lists the models it offers (as `list_models` does).
A `mode` the agent doesn't have fails the turn the same way, and the log lists the modes it has.
The error itself is Tahoma's own words, since it can reach a delegating coworker's prompt. Its later turns fail too,
before the coworker could change the model itself, until a person or Tahoma changes it. An
older `tahoma acp-turn`, as in a sandbox kept on an older image or a machine sandbox running
an older Tahoma, still runs such a turn on the agent's own model. The dashboard
shows the model the agent reports. An agent can refuse sessions until it is signed in, as agy
and `codex-acp` do even with their keys set. Tahoma signs it in with the first method it
offers that Tahoma has a key for: one named for an environment variable that is set, such as
agy's `gemini-api-key` with `GEMINI_API_KEY`, or `codex-acp`'s `api-key` with `CODEX_API_KEY`
and nothing else: `codex-acp` would also take `OPENAI_API_KEY`, but a `local` sandbox inherits
Tahoma's own, the dashboard's voice key, which [SECURITY.md](../SECURITY.md) keeps out of
other sandboxes. The key comes from `TAHOMA_SANDBOX_ENV`, or is the coworker's own through
`request_secret`; when Tahoma keeps `CODEX_API_KEY` (`TAHOMA_PROXY_KEYS`), it is the
turn's token, which Tahoma swaps for the key. In a sandbox of Tahoma's own, the key is
Tahoma's, so the relay signs in
at the start of every turn, and a changed key takes over from the one `codex-acp` stored in
Codex's login. In the `local` and `machine` sandboxes, which run on a person's computer, it
signs in only when the agent refuses, so a sign-in the agent already has stays as it is: in the
`local` sandbox, which runs as you, that is your own CLI login. A refusing agent with no key
fails the turn, naming the ways it signs in.
Agents that don't refuse, such as `claude-agent-acp` and opencode, use `ANTHROPIC_API_KEY` over
your login when it is set, as Claude Code does. Agents that report tokens without a dollar
cost (`agy`, `gemini --acp`, `codex-acp` 2.17.0, which `codex` runs) add nothing toward
`daily_usd_alert` and `daily_usd_pause`; when USD limits are configured and the coworker
has no non-zero USD spend recorded yet that UTC day, Tahoma logs a warning and sends a
once-per-UTC-day warning DM to `TAHOMA_MANAGERS`. Use `daily_tokens_alert` and
`daily_tokens_pause` to limit those coworkers by token count. When a model call fails, as with a rejected key, agy ends the turn
normally with the error as its answer, which Tahoma posts as the reply. The `docker` sandbox needs Tahoma
itself on Linux (it mounts the Tahoma binary into the container).

## Pausing a coworker

A paused coworker takes no turns until it is resumed. Pause it with **Pause** on its
dashboard page, or by asking Tahoma in Slack (`pause_coworker`); a coworker also pauses
itself when a manager asks it to, and the turn that asked goes on to answer. Pausing
cancels its running turns, and while it is paused every turn it would start is cancelled
instead: a Slack message or alert gets a reply in its thread saying it was paused, with a
link to its dashboard page; a coworker that asked it something with `ask_coworker` is told
it could not answer because it was paused; a dashboard conversation shows why. A turn
waiting to retry stops the harness its earlier attempt left running. Its schedules are
skipped, and its webhooks answer 409 and start nothing. **Resume** on its page, or `resume_coworker`, lets it take turns again. Resuming
first cancels its turns still waiting to start, which would otherwise run on the revision
they were queued under, drops its Slack messages still waiting for a retry (lab commands keep theirs), and its schedules don't fire what they skipped. Pausing and
resuming need a manager, as the other management tools do, and go in its audit log.
The root coworker can't be paused: people pause and resume coworkers by asking it.

## Spend and thread limits

Set optional per-coworker thresholds in the Config tab's JSON (all disabled or defaulted when omitted or `0`):

```json
"max_app_turns": 20,
"daily_usd_alert": 10,
"daily_usd_pause": 25,
"daily_tokens_alert": 5000000,
"daily_tokens_pause": 10000000
```

- **`max_app_turns`** sets how many app-started turns are allowed in a Slack thread since a person last wrote before Tahoma pauses app replies there (`0` uses `TAHOMA_MAX_APP_TURNS`, default `10`), and how many check-back turns a conversation gets since a person last started a turn there ([Checking back](tools.md#checking-back)). See [Slack](slack.md#thread-and-message-settings).
- **`daily_usd_alert`** sends one Slack DM per UTC day to the concrete Slack user IDs in `TAHOMA_MANAGERS` once the coworker's UTC daily run cost reaches this amount, including the day's total spend and top runs. Raising `daily_usd_alert` later the same UTC day notifies again if the new threshold is also met.
- **`daily_usd_pause`** pauses the coworker once its UTC daily spend reaches this amount, records an audit entry, and DMs `TAHOMA_MANAGERS`. It does not re-pause if a person resumes the coworker later the same UTC day (unless `daily_usd_pause` is raised above the previous limit and crossed again).
- **`daily_tokens_alert`** sends one Slack DM per UTC day to the concrete Slack user IDs in `TAHOMA_MANAGERS` once the coworker's UTC daily total tokens (`tokens_in + tokens_out`) reach this count, including the day's total tokens and top runs. Raising `daily_tokens_alert` later the same UTC day notifies again if the new threshold is also met.
- **`daily_tokens_pause`** pauses the coworker once its UTC daily total tokens (`tokens_in + tokens_out`) reach this count, records an audit entry, and DMs `TAHOMA_MANAGERS`. It does not re-pause if a person resumes the coworker later the same UTC day (unless `daily_tokens_pause` is raised above the previous limit and crossed again).
