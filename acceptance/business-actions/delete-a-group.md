---
aliases:
  primary:
    - "{persona} deletes {group}"
  fast:
    - "there are no groups"
---

# Business action: Delete a group

**Actor:** Olivia · **Goal:** the group is gone; its coworkers remain

## Steps
1. Open the group's edit control (the pencil) on its heading.
2. Choose **Delete group**.

Before she does, every coworker's config revision is recorded, so the Then can tell whether
deleting the group changed any coworker's config (`verifications/coworkers-survive-group-deletion.md`).

## Variations
- **Fast (for a Given), "there are no groups":** `POST /api/groups/{id}/delete` for every group.

```yaml runspec=primary
version: 2
source:
  kind: action
  id: delete-a-group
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
      verb: deleteGroup
    body:
      persona: $PERSONA
      group: $GROUP
    assert:
      - expr: ".data.deleted == true"
        check: Olivia deleted the group from its edit control and tahoma no longer lists it
```

```yaml runspec=fast
version: 2
source:
  kind: action
  id: delete-a-group
operations:
  - call:
      surface: api
      module: tahoma
      verb: deleteAllGroups
    body:
      persona: $PERSONA
    assert:
      - expr: ".data.groups == 0"
        check: tahoma has no groups
```
