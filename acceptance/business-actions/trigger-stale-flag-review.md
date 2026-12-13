---
aliases:
  primary:
    - "{persona}'s runs poll is held while a second hit {flag} arrives and she clicks Mark reviewed"
---

# Business action: Click Mark reviewed on a stale Flagged turns row

**Actor:** Olivia · **Goal:** hold `GET /api/runs` long enough that a second leak hit arrives unseen in the UI, then click **Mark reviewed** with the stale `FlagHits` count

## Steps
1. Hold Olivia's next `GET ^/api/runs$` poll for 8 seconds at the SUT proxy.
2. Add a second credential hit (`$FLAG`) via `POST /flag` on `$FLAGGED_RUN`.
3. Immediately click **Mark reviewed** on the stale row and capture the HTTP 409 response and toast warning.

```yaml runspec=primary
version: 2
source:
  kind: action
  id: trigger-stale-flag-review
operations:
  - call:
      surface: sut
      module: control
      verb: holdRunsPoll
    body:
      persona: $PERSONA
      ms: 8000
    assert:
      - expr: ".data.armed == true"
        check: Olivia's next /api/runs poll is held for 8 seconds
  - call:
      surface: sut
      module: control
      verb: flagTurn
    body:
      run: $FLAGGED_RUN
      flag: $FLAG
      minHits: 2
    assert:
      - expr: ".data.flagged == true"
        check: a second leak hit was recorded on the turn
      - expr: ".data.hitsOk == true"
        check: the turn now has at least 2 flag hits in tahoma
  - call:
      surface: web
      module: dashboard
      verb: clickMarkReviewedExpectConflict
    body:
      run: $FLAGGED_RUN
    assert:
      - expr: ".data.clicked == true"
        check: Olivia clicked Mark reviewed on the stale row
    exports:
      CONFLICT_STATUS: ".data.status"
      CONFLICT_TOAST: ".data.toastText"
```
