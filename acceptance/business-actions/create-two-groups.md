---
aliases:
  fast:
    - "the groups {first} and {second} exist"
---

# Business action: Create two groups (setup only)

**Goal:** both groups exist for everyone.

## Steps
1. `POST /api/groups` with `{"Name": "<name>"}` for each that does not exist yet
   (`create-a-group.md`, fast).

```yaml runspec=fast
version: 2
source:
  kind: action
  id: create-two-groups
operations:
  - call:
      surface: api
      module: tahoma
      verb: createGroups
    body:
      persona: $PERSONA
      names:
        - $FIRST
        - $SECOND
    assert:
      - expr: ".data.exist == true"
        check: tahoma has both groups
```
