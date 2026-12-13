---
aliases:
  primary:
    - "{persona} saves {coworker}'s Config tab without a note"
---

# Business action: Save the Config tab without typing a revision note

**Actor:** Olivia · **Goal:** click Save with an empty note box so tahoma saves the auto-generated note placeholder

## Steps
1. Read the current auto-generated placeholder from `#note`.
2. Click **Save as revision …** and wait for `POST /api/coworkers/<id>/revise` and the next revision button text.

```yaml runspec=primary
version: 2
source:
  kind: action
  id: save-coworker-config
operations:
  - call:
      surface: web
      module: dashboard
      verb: saveConfigWithoutNote
    body:
      coworker: $COWORKER
    assert:
      - expr: ".data.saved == true"
        check: the Config tab saved the next revision
    exports:
      AUTO_NOTE: ".data.autoNote"
```
