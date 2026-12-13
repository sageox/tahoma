---
aliases:
  primary:
    - "{persona} cancels the running turn on that conversation"
---

# Business action: Cancel the running turn on the open conversation page

**Actor:** Olivia · **Goal:** click **Cancel** on the running turn on `/conv/<LIVE_CONV>` and observe the badge turn `cancelled`

## Steps
1. Click `#tl button[onclick="cancelRun(<LIVE_RUN>)"]`, wait for `POST /api/runs/<LIVE_RUN>/cancel`, and wait for `#tl .runfoot .badge` to become `cancelled`.

```yaml runspec=primary
version: 2
source:
  kind: action
  id: cancel-running-turn
operations:
  - call:
      surface: web
      module: dashboard
      verb: cancelRunningTurnOnOpenPage
    body:
      run: $LIVE_RUN
    assert:
      - expr: ".data.cancelled == true"
        check: the running turn became cancelled live on the conversation page
```
