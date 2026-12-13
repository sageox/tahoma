---
aliases:
  primary:
    - "{persona} sorts {coworker} into {group}"
  fast:
    - "{coworkers} is in the group {group}"
    - "{coworkers} are in the group {group}"
---

# Business action: Sort a coworker into a group

**Actor:** Olivia · **Goal:** a coworker sits in the group she chose · **Pre:** the group exists

## Steps
1. Open the coworker's page from the dashboard's sidebar (on a phone, open **Menu** first).
2. Pick the group in its **Group** field. The page saves the choice at once.

The step waits until tahoma has handled the move (its audit log has the row), so the Then
reads what the page sent rather than racing it. Before the move, every coworker's config
revision is recorded for `verifications/config-revision-unchanged.md`.

The sidebar's drag and drop (drag the coworker onto the group) is the desktop's other way to do
this. Attest has no deterministic drag action, so the suite does not drive it, and the sidebar's
drag handlers are not tested here.

## Variations
- **On a phone** (nothing drags): the same steps; the Group field is the only way.
- **Out of every group:** `take-a-coworker-out-of-its-group.md`.
- **Changing her mind before the first move is saved:** `change-a-coworkers-group-before-it-is-saved.md`.
- **Fast (for a Given):** `POST /api/coworkers/{id}/group` with `{"Group": <group ID>}`; the
  group's ID is in `GET /api/overview` → `groups`, and the group is created first if missing.

```yaml runspec=primary
version: 2
source:
  kind: action
  id: sort-a-coworker-into-a-group
operations:
  - call:
      surface: api
      module: tahoma
      verb: revisions
    body:
      persona: $PERSONA
    exports:
      REVISIONS: ".data.snapshot"
  - call:
      surface: web
      module: dashboard
      verb: sortInto
    body:
      persona: $PERSONA
      coworker: $COWORKER
      group: $GROUP
    assert:
      - expr: ".data.chosen == true"
        check: Olivia picked the group in the coworker's Group field
```

```yaml runspec=fast
version: 2
source:
  kind: action
  id: sort-a-coworker-into-a-group
operations:
  - call:
      surface: api
      module: tahoma
      verb: putInGroup
    body:
      persona: $PERSONA
      coworkers: $COWORKERS
      group: $GROUP
    assert:
      - expr: ".data.match == true"
        check: tahoma has every named coworker in the group
```
