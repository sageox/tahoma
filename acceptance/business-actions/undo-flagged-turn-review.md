---
aliases:
  primary:
    - "{persona} undoes the review on the Flagged turns page"
---

# Business action: Undo a flagged turn review

**Actor:** Olivia · **Goal:** click **Undo** on the reviewed turn on `/runs/flagged`

## Steps
1. Click **Undo** on the reviewed row and wait for **Mark reviewed** to reappear.

```yaml runspec=primary
version: 2
source:
  kind: action
  id: undo-flagged-turn-review
operations:
  - call:
      surface: web
      module: dashboard
      verb: undoReviewOnFlaggedPage
    body:
      run: $FLAGGED_RUN
    assert:
      - expr: ".data.undone == true"
        check: the flagged turn review was undone
```
