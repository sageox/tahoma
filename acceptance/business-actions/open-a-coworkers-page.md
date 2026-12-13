---
aliases:
  fast:
    - "{persona} is on {coworker}'s page"
---

# Business action: Be on a coworker's page (setup only)

**Goal:** `/c/<coworker>` is open in her browser. The page's load is noted, so a later step can
tell whether she ever left it or it reloaded.

## Steps
1. Open `/c/<coworker>`.

```yaml runspec=fast
version: 2
source:
  kind: action
  id: open-a-coworkers-page
operations:
  - call:
      surface: web
      module: dashboard
      verb: openCoworkerPage
    body:
      coworker: $COWORKER
    assert:
      - expr: ".data.open == true"
        check: the coworker's page is open
```
