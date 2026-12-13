---
aliases:
  primary:
    - "{persona} opens {coworker}'s Config tab"
---

# Business action: Open a coworker's Config tab

**Actor:** Olivia · **Goal:** navigate to `/c/<coworker>/config`

## Steps
1. Open `/c/<coworker>/config` and wait for the Config form.

```yaml runspec=primary
version: 2
source:
  kind: action
  id: open-coworker-config-tab
operations:
  - call:
      surface: web
      module: dashboard
      verb: openConfigTab
    body:
      coworker: $COWORKER
    assert:
      - expr: ".data.open == true"
        check: the coworker's Config tab is open
```
