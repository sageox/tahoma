---
aliases:
  primary:
    - "{persona} marks {coworker}'s flagged turn reviewed from Overview"
---

# Business action: Mark a flagged turn reviewed from Overview

**Actor:** Olivia · **Goal:** follow the flagged-turns notice on Overview and mark the turn reviewed

## Steps
1. Open `/`, follow the `#ops a[href="/runs/flagged"]` notice link, and click **Mark reviewed** on the unreviewed row.

```yaml runspec=primary
version: 2
source:
  kind: action
  id: mark-flagged-turn-reviewed
operations:
  - call:
      surface: web
      module: dashboard
      verb: markTurnReviewedFromOverview
    body:
      run: $FLAGGED_RUN
    assert:
      - expr: ".data.marked == true"
        check: the flagged turn was marked reviewed from Overview
```
