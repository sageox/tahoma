---
aliases:
  primary:
    - "{persona} opens the dashboard on a phone"
  fast:
    - "{persona} is using the dashboard on a phone"
---

# Business action: Use the dashboard on a phone

**Actor:** Olivia · **Goal:** her browser is a phone's width (390 x 844), under the dashboard's 760px phone layout:
the sidebar hides behind **Menu** and nothing drags.

## Steps
1. Size her browser's page as a phone (the suite's `viewport` executor).
2. Open the dashboard and check it took the phone layout.

```yaml runspec=primary
version: 2
source:
  kind: action
  id: use-the-dashboard-on-a-phone
operations:
  - call:
      surface: web
      module: dashboard
      verb: usePhone
    assert:
      - expr: ".data.phone == true"
        check: the dashboard is laid out for a phone
```

```yaml runspec=fast
version: 2
source:
  kind: action
  id: use-the-dashboard-on-a-phone
operations:
  - call:
      surface: web
      module: dashboard
      verb: usePhone
    assert:
      - expr: ".data.phone == true"
        check: the dashboard is laid out for a phone
```
