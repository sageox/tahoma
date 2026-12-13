---
aliases:
  primary:
    - "{persona} creates the group {name}"
    - "{persona} creates a group named {name}"
  fast:
    - "the group {group} exists"
---

# Business action: Create a group

**Actor:** Olivia · **Goal:** a new, empty group exists for everyone

## Steps
1. Choose **+ Group** beside the coworkers heading (on a phone, open **Menu** first).
2. Type the name and choose **Create**.

The step asserts only that she submitted it: whether tahoma made the group, or what she was
told instead, is for the Then (`verifications/group-name-refused.md`). What the dialog says is
read the moment it shows (tahoma's reason is a toast that goes after 3.5 seconds) and handed
to the Then as `TOLD`.

## Variations
- **From a coworker's page:** the same, without leaving the page; the page must not reload
  (`verifications/sort-without-leaving-the-page.md` checks that it did not).
- **Fast (for a Given):** `POST /api/groups` with `{"Name": "<name>"}`, unless it exists.

```yaml runspec=primary
version: 2
source:
  kind: action
  id: create-a-group
operations:
  - call:
      surface: web
      module: dashboard
      verb: createGroup
    body:
      name: $NAME
    exports:
      TOLD: ".data.told"
    assert:
      - expr: ".data.submitted == true"
        check: Olivia typed the name in the New group dialog and chose Create
```

```yaml runspec=fast
version: 2
source:
  kind: action
  id: create-a-group
operations:
  - call:
      surface: api
      module: tahoma
      verb: createGroups
    body:
      persona: $PERSONA
      names:
        - $GROUP
    assert:
      - expr: ".data.exist == true"
        check: tahoma has the group
```
