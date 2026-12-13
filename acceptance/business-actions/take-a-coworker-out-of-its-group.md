---
aliases:
  primary:
    - "{persona} takes {coworker} out of its group"
  fast:
    - "{coworkers} is in no group"
---

# Business action: Take a coworker out of its group

**Actor:** Olivia · **Goal:** the coworker is in no group · **Pre:** it is in a group

## Steps
1. Open the coworker's page from the sidebar and pick **None** in its Group field.

The step waits until tahoma has handled the move. Dragging the coworker onto the coworkers in
no group (or the "Drop here for no group" space) does the same on a desktop; the suite does not
drive drags (`sort-a-coworker-into-a-group.md`).

## Variations
- **Fast (for a Given):** `POST /api/coworkers/{id}/group` with `{"Group": 0}`, if it is in a group.

```yaml runspec=primary
version: 2
source:
  kind: action
  id: take-a-coworker-out-of-its-group
operations:
  - call:
      surface: web
      module: dashboard
      verb: takeOutOfGroup
    body:
      persona: $PERSONA
      coworker: $COWORKER
    assert:
      - expr: ".data.chosen == true"
        check: Olivia picked None in the coworker's Group field
```

```yaml runspec=fast
version: 2
source:
  kind: action
  id: take-a-coworker-out-of-its-group
operations:
  - call:
      surface: api
      module: tahoma
      verb: takeOutOfGroups
    body:
      persona: $PERSONA
      coworkers: $COWORKERS
    assert:
      - expr: ".data.match == true"
        check: tahoma has every named coworker in no group
```
