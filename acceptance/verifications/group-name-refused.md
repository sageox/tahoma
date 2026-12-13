---
aliases:
  verification:
    - "{persona} should be told {reason}"
---

# Verification: Olivia is told the group name is not usable

## Observe
- When she chooses Create, the New group dialog says why not: the reason tahoma gave (for
  example `a group named "code" already exists`), shown in the dialog for a few seconds. The
  When reads it as it shows (`create-a-group.md`); here it is judged, and the dialog is still open.
- An empty name never reaches tahoma: the Name field is required, so the browser itself tells
  her to fill it in. That counts as being told to name the group.

That nothing changed is `groups-unchanged.md`.

## Turns red when
- The name is accepted, or she is told nothing, or told something else.

```yaml runspec=verification
version: 2
source:
  kind: verification
  id: group-name-refused
operations:
  - call:
      surface: web
      module: dashboard
      verb: told
    body:
      reason: $REASON
      told: $TOLD
    assert:
      - expr: ".data.told == true"
        check: when she chose Create, the dialog told Olivia the scenario's reason
      - expr: ".data.stillOpen == true"
        check: the New group dialog is still open, the name not taken
```
