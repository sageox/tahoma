---
aliases:
  primary:
    - "{persona} enters {raw} in Edit raw"
---

# Business action: Enter JSON in Config Edit raw

**Actor:** Olivia · **Goal:** type JSON into `#cfg` so the Config words form updates or disables

## Steps
1. Expand **tahoma.json** (`#rawcfg`) if closed, open it in **Edit** mode, then fill `#cfg` with the JSON text.

```yaml runspec=primary
version: 2
source:
  kind: action
  id: enter-raw-config
operations:
  - call:
      surface: web
      module: dashboard
      verb: enterEditRawAndReadFormState
    body:
      json: $RAW
    assert:
      - expr: ".data.disabled == true"
        check: entering invalid or mixed-case JSON disabled the words form
```
