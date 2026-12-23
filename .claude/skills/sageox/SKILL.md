---
name: sageox
description: "Use optional SageOx team context in this checkout when authenticated or when the user asks about SageOx."
---

# SageOx

Follow the optional SageOx instructions in the repository's `AGENTS.md`.
A checked-in `.sageox/` directory does not mean the user has signed in.
If `ox` is absent, signed out or unavailable, continue with the repository
docs, code and git history. Skip the commands below.

When authenticated, use the context loaded by the session hook or run
`ox agent prime` if needed. The `ox-cli-*` skills are installed locally.
Missing skills do not block work. Only run `ox doctor --fix` if the user
requests a repair.

## Reaching the team's knowledge

| When you need | Run |
|---|---|
| Team context at session start | `ox agent prime` |
| Prior work on a topic | `ox query "<question>"` |
| Code symbols and git history | `ox code search "<query>"` |
| Team decisions and conventions | `ox agent team-ctx` |
| Health check | `ox status` / `ox doctor` |

## Being a good teammate

Your work is visible to the team, and theirs to you. When you start something
substantial, say so — `ox murmur --topic=wip "<what you're building>"` — and read
the murmurs that reach you, so two coworkers don't rebuild the same thing twice.

When SageOx-delivered context measurably changed what you did, credit it. When it
did not, add nothing: invented attribution is worse than none.

## Beyond the CLI

SageOx is the product; `ox` is one surface of it. The same team context is
reachable through the SageOx MCP server and the web app, so a coworker who never
installs the CLI still gets the shared picture. That is why this skill is named
for the product rather than the binary.
