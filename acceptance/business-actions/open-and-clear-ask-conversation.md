---
aliases:
  primary:
    - "{persona} opens the ask conversation and {coworker} clears its status card"
---

# Business action: Open the ask conversation and let the coworker clear its card

**Actor:** Olivia · **Goal:** observe live SSE card transition while keeping the conversation tab open

## Steps
1. Open `/conv/<ASK_CONV>` and verify the waiting status card still shows Olivia replied on Tahoma.
2. Trigger a coworker follow-up turn (`CLEAR_STATUS`) that calls `set_status({"clear": true})` via MCP while the page remains open.

```yaml runspec=primary
version: 2
source:
  kind: action
  id: open-and-clear-ask-conversation
operations:
  - call:
      surface: web
      module: dashboard
      verb: openAskConversation
    body:
      conversation: $ASK_CONV
    assert:
      - expr: ".data.open == true"
        check: the ask conversation page is open
      - expr: ".data.showsStillWaiting == true"
        check: the open card shows Olivia replied on Tahoma and is still waiting
  - call:
      surface: sut
      module: control
      verb: coworkerClearsStatus
    body:
      coworker: $COWORKER
      conversation: $ASK_CONV
    assert:
      - expr: ".data.cleared == true"
        check: the coworker completed the turn that clears its status card
```
