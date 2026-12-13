---
aliases:
  verification:
    - "the audit log should record that {persona} deleted {coworker}"
---

# Verification: The audit log records the coworker deletion and its actor

## Observe (as Tom)
- `GET /api/audit?coworker=<id>`: newest row has `actor: web:<Olivia's email>` and `action: delete`.

## Turns red when
- Deleting a coworker omits the audit entry, drops the entry after removing the coworker, or attributes it to the wrong operator.

```yaml runspec=verification
version: 2
source:
  kind: verification
  id: audit-records-coworker-delete
operations:
  - call:
      surface: api
      module: tahoma
      verb: newestAudit
    body:
      persona: $PERSONA
      readerPersona: tom
      coworker: $COWORKER
      action: delete
    assert:
      - expr: ".data.match == true"
        check: the newest audit row for the deleted coworker says Olivia deleted it
```
