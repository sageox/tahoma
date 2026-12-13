---
aliases:
  verification:
    - "the flagged turn count should be {count} on Overview for {persona}"
---

# Verification: Overview flagged turn count matches for Tom

## Observe (as Tom)
- `GET /api/overview` `totals.flagged` and unreviewed rows in `GET /api/runs?state=flagged` equal `<count>`.
- Tom's freshly loaded Overview (`#ops a[href="/runs/flagged"]`) hides the flagged notice when `count` is `0`, or shows `<count>` flagged turns otherwise.

## Turns red when
- Marking a turn reviewed leaves `totals.flagged` stale or keeps the Overview notice visible for Tom.

```yaml runspec=verification
version: 2
source:
  kind: verification
  id: overview-flagged-count-zero
operations:
  - call:
      surface: api
      module: tahoma
      verb: flaggedCounts
    body:
      persona: $PERSONA
      coworker: $FLAGGED_COWORKER
      expectCount: $COUNT
    assert:
      - expr: ".data.matches == true"
        check: tahoma API reports the expected unreviewed flagged turn count for Tom
  - call:
      surface: web
      module: dashboard
      verb: verifyOverviewFlaggedBanner
    body:
      expectCount: $COUNT
    assert:
      - expr: ".data.matches == true"
        check: Tom's Overview flagged turn banner matches the expected count
```
