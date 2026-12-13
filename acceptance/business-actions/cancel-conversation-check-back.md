---
aliases:
  primary:
    - "{persona} opens that conversation and cancels the check-back"
---

# Business action: Open a live conversation and cancel its check-back

**Actor:** Olivia · **Goal:** open the running conversation, observe the streamed assistant message and check-back, and cancel the check-back

## Steps
1. Open `/conv/<LIVE_CONV>`, confirm the running assistant message and check-back note are rendered, and click `#cbcancel`.

```yaml runspec=primary
version: 2
source:
  kind: action
  id: cancel-conversation-check-back
operations:
  - call:
      surface: web
      module: dashboard
      verb: openConversationAndCancelCheckBack
    body:
      conversation: $LIVE_CONV
      expectText: $LIVE_SAY
      checkBackNote: $CHECK_BACK_NOTE
    assert:
      - expr: ".data.cancelled == true"
        check: the check-back was cancelled and removed from the page
```
