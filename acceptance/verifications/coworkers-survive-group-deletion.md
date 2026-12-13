---
aliases:
  verification:
    - "{coworkers} should still answer, with their config unchanged"
---

# Verification: Deleting a group keeps its coworkers, unchanged

## Observe
- Each coworker's `Revision` (`GET /api/coworkers/{id}`) is the one recorded just before the
  When (`delete-a-group.md`), and `GET /api/coworkers/{id}/revisions` lists nothing newer.
- A new message to each gets an answer: its turn succeeds.

Being in no group afterwards is `coworker-is-in-group-for-tom.md` ("in no group for Tom").

## Turns red when
- Deleting a group deletes its coworkers, or changes their config, or leaves them unable to run.

```yaml runspec=verification
version: 2
source:
  kind: verification
  id: coworkers-survive-group-deletion
operations:
  - call:
      surface: api
      module: tahoma
      verb: revisionsUnchanged
    body:
      persona: $PERSONA
      coworkers: $COWORKERS
      before: $REVISIONS
    assert:
      - expr: ".data.unchanged == true"
        check: every coworker's config is at the revision it had before the group was deleted
  - call:
      surface: api
      module: tahoma
      verb: answer
    body:
      persona: $PERSONA
      coworkers: $COWORKERS
    assert:
      - expr: ".data.answered == true"
        check: every coworker answered a new message (its turn succeeded)
```
