---
aliases:
  fast:
    - "{persona} has the Flagged turns page open"
---

# Business action: Open the Flagged turns page (setup only)

**Goal:** navigate Olivia's browser to `/runs/flagged` showing unreviewed flagged turns before stale conflict testing.

## Steps
1. Navigate to `/runs/flagged` and wait for the **Mark reviewed** button.

```yaml runspec=fast
version: 2
source:
  kind: action
  id: open-flagged-turns-page
operations:
  - call:
      surface: web
      module: dashboard
      verb: openFlaggedTurnsPage
    body:
      run: $FLAGGED_RUN
    assert:
      - expr: ".data.open == true"
        check: the Flagged turns page is open with an unreviewed row
```
