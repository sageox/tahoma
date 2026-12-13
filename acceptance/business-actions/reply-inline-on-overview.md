---
aliases:
  primary:
    - "{persona} replies {text} inline on the Overview ask card"
---

# Business action: Reply inline on an Overview ask card

**Actor:** Olivia · **Goal:** reply to the coworker inline from Overview **Needs a person**, sending the answer to both the coworker and its Slack thread

## Steps
1. Open the dashboard Overview (`/`).
2. Under **Needs a person**, click **Reply** on the ask card, verify the inline composer notes the Slack channel, enter the answer, and click **Send**.

```yaml runspec=primary
version: 2
source:
  kind: action
  id: reply-inline-on-overview
operations:
  - call:
      surface: web
      module: dashboard
      verb: replyInlineOnOverview
    body:
      conversation: $ASK_CONV
      text: $TEXT
      expectChannel: $ASK_CHANNEL_NAME
    assert:
      - expr: ".data.replied == true"
        check: Olivia replied inline on the Overview ask card and the box closed
```
