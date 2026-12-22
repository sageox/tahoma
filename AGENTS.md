<!-- ox:prime-check -->
Run `ox agent prime` at session start to load SageOx team context — it's fine to read the user's request first.

# AI Agent Instructions

## Keep Tahoma coworker-agnostic

Tahoma runs every coworker the same way; what sets one apart is its config, not Tahoma's code. So don't add code, settings, database tables, routes or documentation for one coworker: no branch on a coworker's ID or name, no `TAHOMA_<COWORKER>_*` variable. What a coworker needs goes in the coworker: its files (`AGENTS.md`, `SOUL.md`, skills, `setup.sh`; set on the dashboard's Config tab or by the coworker itself, not in this repo), its connections, or a service of its own outside tahoma. If Tahoma lacks something, add it for every coworker, with any per-coworker setting in the coworker's config, as `alert_bots` and `aws_role` are. The root `tahoma` coworker is part of Tahoma, so code for it, and its files in `internal/tahoma/root/`, belong here.

## Keep Tahoma deployment-agnostic

Keep deployment details (AWS account IDs, regions, cluster and repository names, hostnames, infrastructure paths) in settings or in the deployment's own docs. Leave them out of Tahoma's code, coworker prompts, and tests. Delete one-off data repairs once they have run.

## Docs

The README is the front page: what Tahoma is, the quick start, and links into `docs/`. Document a feature in its page under `docs/`, and a setting in `docs/configuration.md`; a new page goes in the README's Documentation list. Write for any team running Tahoma: Each team's deployment (its address, accounts, secrets and infrastructure) stays out of the README and `docs/`.

## Onboarding and starting Tahoma

When the user asks you to set up, install, onboard to, reconfigure, or start Tahoma locally (with Claude Code, Codex, Docker, Slack, OIDC, or explore mode), read and follow [`.agents/skills/tahoma-onboarding/SKILL.md`](.agents/skills/tahoma-onboarding/SKILL.md) (also mirrored at [`.claude/skills/tahoma-onboarding/SKILL.md`](.claude/skills/tahoma-onboarding/SKILL.md)). Start with `./setup.sh --check-json` to inspect prerequisites, detected CLIs, and existing config before asking questions, never run interactive `./setup.sh` without a TTY, ask before installing dependencies or enabling local host access (`--allow-host-access`), and never print or echo secrets.

## Shipping changes

Work on a branch and open a pull request against `main`. Run the checks in [CONTRIBUTING.md](CONTRIBUTING.md).

Merge only through the Trunk merge queue. When asked to merge, comment `/trunk merge` on the PR. If the queue is unavailable, leave the PR open and report the blocker. Never fall back to `gh pr merge`, GitHub auto-merge, or an admin bypass.

<!-- ox:murmur -->
## Share What You're Working On

When starting significant work or making architectural decisions:

    ox murmur --topic=wip "what you're building, which files"

Murmurs are lightweight, ephemeral coordination signals. Your teammates'
murmurs appear as whispers in your context — read them to avoid conflicts.

`ox murmur` writes the note to your Ledger or Team Context checkout, which the
daemon commits and syncs — it never touches your project's files or git history.
That is what makes it safe to run from a plan-mode session, which is when
teammates most need to know what you are about to touch.
<!-- /ox:murmur -->

<!-- ox:prime --> Run SageOx `ox agent prime` on session start, after compaction, or clear. (DO NOT REMOVE)

<!-- ox:prime:pi:start -->
## SageOx Team Context

This project uses [SageOx](https://sageox.ai) for team context. Run the following command at the start of every session to load team knowledge:

```bash
ox agent prime
```

This provides architectural decisions, coding conventions, and session history from your team.
<!-- ox:prime:pi:end -->
