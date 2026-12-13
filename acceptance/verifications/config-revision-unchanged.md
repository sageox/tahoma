---
aliases:
  verification:
    - "{coworker}'s config should be at the same revision as before"
---

# Verification: The coworker's config is at the same revision

## Observe
- `GET /api/coworkers/{id}` → `coworker.Revision` is the value recorded just before the When
  (`sort-a-coworker-into-a-group.md`), and `GET /api/coworkers/{id}/revisions` has no new entry.

## Turns red when
- Group membership is stored in the coworker's config (every move would make a revision).

```yaml runspec=verification
version: 2
source:
  kind: verification
  id: config-revision-unchanged
operations:
  - call:
      surface: api
      module: tahoma
      verb: revisionsUnchanged
    body:
      persona: $PERSONA
      coworkers: $COWORKER
      before: $REVISIONS
    assert:
      - expr: ".data.unchanged == true"
        check: the coworker's config is at the revision it had before the move
```
