---
aliases:
  fast:
    - "{coworker} has a waiting status card in Slack channel {where} needing {needs}"
    - "{coworker} has a waiting status card on {where} needing {needs}"
---

# Business action: Give a coworker a waiting status card (setup only)

**Goal:** the coworker has a `waiting` status card visible under **Needs a person** on Overview (backed by a Slack thread when given a `#channel`, or web-only otherwise), with `status_since` backdated by two minutes.

## Steps
1. Call the SUT's `POST /status` for `<coworker>` with `<where>` and `<needs>`.

```yaml runspec=fast
version: 2
source:
  kind: action
  id: set-a-waiting-status-card
operations:
  - call:
      surface: sut
      module: control
      verb: setWaitingStatus
    body:
      coworker: $COWORKER
      where: $WHERE
      headline: Deploying v2
      needs: $NEEDS
      sinceAgoSeconds: 120
    assert:
      - expr: ".data.ok == true"
        check: the waiting status card is saved on the conversation
    exports:
      ASK_CONV: ".data.conversation"
      ASK_COWORKER: ".data.coworker"
      ASK_CHANNEL_NAME: ".data.channelName"
      ASK_CHANNEL_ID: ".data.slackChannel"
```
