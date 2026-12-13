---
aliases:
  verification:
    - "the audit log should record that {persona} put {coworker} in {group}"
---

# Verification: The audit log records who sorted the coworker into which group

## Observe
- `GET /api/audit?coworker=<id>`: the newest row has actor `web:<Olivia's email>` (the email
  tahoma shows her as signed in with, `GET /api/overview` → `me`), action `group`, detail
  `<group name>`. Taking it out of every group records detail `no group`.

## Turns red when
- The move is not audited, or the row names the wrong person or group.

```yaml runspec=verification
version: 2
source:
  kind: verification
  id: audit-records-group-move
operations:
  - call:
      surface: api
      module: tahoma
      verb: newestAudit
    body:
      persona: $PERSONA
      coworker: $COWORKER
      action: group
      detail: $GROUP
    assert:
      - expr: ".data.match == true"
        check: the newest audit row says Olivia put the coworker in the group
```
