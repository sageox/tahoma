---
aliases:
  verification:
    - "{coworker}'s turn should be unreviewed again with {hits} hit for {persona}"
    - "{coworker}'s turn should remain unreviewed with {hits} hits for {persona}"
---

# Verification: Flagged turn is unreviewed with expected hits for Tom

## Observe (as Tom)
- `GET /api/runs?state=flagged` shows `FlagReviewedAt` empty and `FlagHits` equal to `<hits>`.
- Opening `/runs/flagged` in Tom's fresh browser shows the row without `Reviewed by` status text and with its **Mark reviewed** button active.

## Turns red when
- Undoing a review or rejecting a stale 409 review fails to keep `flag_reviewed_at` clear, loses leak scan hits, or leaves **Undo** on Tom's table.

```yaml runspec=verification
version: 2
source:
  kind: verification
  id: flagged-turn-unreviewed-for-tom
operations:
  - call:
      surface: api
      module: tahoma
      verb: flaggedTurnState
    body:
      persona: $PERSONA
      run: $FLAGGED_RUN
      expectHits: $HITS
    assert:
      - expr: ".data.found == true"
        check: the flagged turn exists in Flagged runs
      - expr: ".data.reviewed == false"
        check: tahoma API reports the turn is unreviewed
      - expr: ".data.hitsMatch == true"
        check: tahoma persisted all leak hits on the turn
  - call:
      surface: web
      module: dashboard
      verb: verifyFlaggedRunRow
    body:
      run: $FLAGGED_RUN
      reviewed: false
    assert:
      - expr: ".data.matches == true"
        check: Tom's Flagged turns table shows the turn unreviewed with Mark reviewed
```
