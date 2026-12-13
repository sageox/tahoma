---
aliases:
  primary:
    - "{persona} restores revision {revision} on {coworker}'s Config tab"
---

# Business action: Restore an earlier Config revision

**Actor:** Olivia · **Goal:** click **Restore** on an earlier revision in the Revisions list

## Steps
1. Click **Restore** for the chosen revision in `#revs`, wait for `POST /api/coworkers/<id>/rollback`, and wait for the next revision counter.

```yaml runspec=primary
version: 2
source:
  kind: action
  id: restore-coworker-config
operations:
  - call:
      surface: web
      module: dashboard
      verb: restoreConfigRevision
    body:
      coworker: $COWORKER
      revision: $REVISION
    assert:
      - expr: ".data.restored == true"
        check: the earlier revision was restored as a new revision
```
