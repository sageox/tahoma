---
aliases:
  verification:
    - "the groups should still be just {group}"
---

# Verification: No group was added

## Observe
- `GET /api/overview` → `groups` is exactly the one named.

## Turns red when
- A second group is created whose name differs only in case, or an empty or over-long name is saved.

```yaml runspec=verification
version: 2
source:
  kind: verification
  id: groups-unchanged
operations:
  - call:
      surface: api
      module: tahoma
      verb: groupNamesAre
    body:
      persona: $PERSONA
      names:
        - $GROUP
    assert:
      - expr: ".data.match == true"
        check: tahoma has exactly the one group, and no other
```
