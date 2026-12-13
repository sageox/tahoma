---
aliases:
  verification:
    - "{coworkers} should be in {group} for {persona}"
---

# Verification: The coworker is in the group for Tom

Covers "<coworker> should be in <group> for Tom" and "... in no group for Tom", for one coworker
or several ("Finch and Wren").

## Observe (as Tom, in a fresh browser)
- `GET /api/overview` through Tom's origin: each coworker's `Group` is the `ID` of the group with
  that name in `groups`, or `0` for no group.
- Tom's sidebar, on first load, lists each coworker under that group (or among those in no group).

## Turns red when
- The move was shown in Olivia's page but never saved (Tom sees the old group).
- Two quick moves were saved in the wrong order (Tom sees the first group).
- The group was saved per person instead of shared (Tom sees no such group).

```yaml runspec=verification
version: 2
source:
  kind: verification
  id: coworker-is-in-group-for-tom
operations:
  - call:
      surface: api
      module: tahoma
      verb: groupOf
    body:
      persona: $PERSONA
      coworkers: $COWORKERS
      group: $GROUP
    assert:
      - expr: ".data.match == true"
        check: tahoma has every named coworker in that group, as Tom reads it
  - call:
      surface: web
      module: dashboard
      verb: listedUnder
    body:
      coworkers: $COWORKERS
      group: $GROUP
    assert:
      - expr: ".data.listed == true"
        check: Tom's freshly loaded sidebar lists every named coworker there
```
