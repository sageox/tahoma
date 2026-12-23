# SageOx

**Context is the scarcest resource in AI coding.** SageOx protects it.

---

## For AI Coworkers

SageOx is optional. Follow [the repository instructions](../AGENTS.md). If you're signed in and the session hook hasn't loaded team context, run the following command.

```bash
ox agent prime
```

This injects minimal, relevant team context into your session. As you work on specific domains (AWS, Kubernetes, security), the guidance system will progressively fetch deeper context as needed.

When users ask if you're using SageOx, report whether team context is active and include your agent ID if available.

---

## Troubleshooting an existing login

If you signed in but team context is missing, run `command -v ox` in the agent's
shell. A GUI app can have a different `PATH` from your terminal. If only the
terminal finds `ox`, add its directory to the app's `PATH` and restart the app.

## SageOx Links

- **Repository Dashboard:** https://sageox.ai/repo/repo_01a26d1d-cf6a-7664-b0fc-1ec0b2899230
- **Team Dashboard:** https://sageox.ai/team/team_vy2ueuwbt5

## The Problem

AI coworkers have finite context windows. Every token spent on irrelevant guidance is a token not available for your actual code. Traditional approaches waste context:

| Approach | Problem |
|----------|---------|
| Massive CLAUDE.md files | 90% of content is irrelevant to current task |
| Generic best practices | Too broad to be actionable |
| Post-hoc code review | Wrong code already written, wasting tokens to explain and fix |
| Copy-paste documentation | Stale, inconsistent, context-bloating |

**Result:** AI coworkers receive diluted, generic guidance. They lack your team's shared context. You spend tokens correcting them.

## The Solution: Progressive Disclosure

SageOx delivers **minimal, highly-relevant guidance that expands only as needed**:

```
ox agent prime           → 500 tokens: "Your team uses specific patterns, call me when needed"
ox agent <id> guidance api  → 750 tokens: API/frontend/testing patterns, deeper triggers
ox agent <id> guidance api/rest → 500 tokens: REST endpoint conventions, auth patterns
```

**80% context savings** in typical sessions. Your AI coworker gets exactly what it needs, when it needs it—not everything upfront.

## Getting Started

```bash
# 1. Install
git clone https://github.com/sageox/ox.git
cd ox && make install

# 2. Initialize in your repo (run from your project)
ox init

# 3. That's it. AI coworkers now call ox agent prime automatically.
```

## Works With Your AI Coworker

SageOx integrates with the AI coworkers developers already use:

- **Claude Code, Codex, Goose** — Automatic via lifecycle hooks (primes and records at session start)
- **Gemini CLI, Droid** — Lifecycle hooks for recording; initial prime via instruction file marker
- **OpenCode** — Automatic via a plugin
- **Amp** — Plugin records the session; `AGENTS.md` primes it
- **Pi, Aider** — Via the `ox agent prime` marker in their instruction file
- **Cursor, Windsurf, Cline, Copilot, Kiro** — Via the marker in `.cursorrules`, `.windsurfrules`, and equivalents
- **Any AI coworker** — Manual `ox agent prime` injection

Sessions are recorded to the Ledger for every AI coworker above that has an ox adapter.
Run `ox status` to see which ones are wired up in this repo.

## Key Files

After `ox init`, your repository contains:

- **`.sageox/README.md`** — This file, with AI coworker instructions
- **`AGENTS.md`** — AI coworker configuration with ox agent prime integration

Guidance content is fetched dynamically from the SageOx cloud via `ox agent prime`, not stored locally.

## Philosophy

*"Shared team context that makes agentic engineering multiplayer."*

By giving AI coworkers your team patterns **before** they write code, SageOx prevents problems rather than fixing them. This shift-left approach is fundamentally more efficient than post-hoc reviews.

## Learn More

- **GitHub:** https://github.com/sageox/ox
- **Documentation:** https://sageox.ai/docs

---

*SageOx: Shared team context that makes agentic engineering multiplayer.*
