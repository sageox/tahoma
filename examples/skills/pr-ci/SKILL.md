---
name: pr-ci
description: Summarize GitHub check runs across open pull requests in one repository when asked for a CI overview or which PRs are failing.
---

Run the installed helper once for the requested repository, replacing OWNER/REPO with its GitHub slug.

```sh
node "$HOME/.agents/skills/pr-ci/scripts/checks.mjs" OWNER/REPO
```

Lead with failures, then report pending checks, unknowns and passes separately. If `limited` is true, explain that only the newest 30 open PRs were checked. A pass covers reported check runs only. It says nothing about required checks, commit statuses or merge eligibility.

If the helper fails, report the limitation. Never print the environment or substitute a personal token. Fetch individual job details only when the user needs them.
