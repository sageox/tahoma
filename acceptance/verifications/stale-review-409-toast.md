---
aliases:
  verification:
    - "{persona} should see a 409 conflict toast warning"
---

# Verification: Stale FlagHits review shows a 409 conflict toast warning

## Observe
- The `POST /api/runs/<id>/review` request returned HTTP `409` and a `.toast` warning explains the turn received new leak hits since loading the table.

## Turns red when
- Reviewing a turn with a stale `FlagHits` count succeeds silently or omits the toast warning.

```yaml runspec=verification
version: 2
source:
  kind: verification
  id: stale-review-409-toast
operations:
  - call:
      surface: web
      module: dashboard
      verb: readConflictToast
    body:
      status: $CONFLICT_STATUS
      toastText: $CONFLICT_TOAST
    assert:
      - expr: ".data.conflictWarned == true"
        check: the browser received HTTP 409 and displayed the conflict toast warning
```
