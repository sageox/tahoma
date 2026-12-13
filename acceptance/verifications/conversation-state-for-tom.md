---
aliases:
  verification:
    - "the check-back should be gone and the turn {state} for {persona}"
---

# Verification: Check-back gone and turn in expected state for Tom

## Observe (as Tom)
- `GET /api/conversations/<LIVE_CONV>` has `check_back: null` and the turn's `State` equal to `<state>`.
- Tom's fresh `/conv/<LIVE_CONV>` shows no `#cbcancel` row while `#tl` shows `<state>` (with **Cancel** still present only while `running`).

## Turns red when
- Cancelling a check-back only hid `#cback` client-side or affected the running turn, or cancelling the running turn left the script running.

```yaml runspec=verification
version: 2
source:
  kind: verification
  id: conversation-state-for-tom
operations:
  - call:
      surface: api
      module: tahoma
      verb: conversationTurnAndCheckBack
    body:
      persona: $PERSONA
      conversation: $LIVE_CONV
      run: $LIVE_RUN
    assert:
      - expr: ".data.hasCheckBack == false"
        check: tahoma API reports no active check-back on the conversation
      - expr: ".data.turnState == $STATE"
        check: tahoma API reports the turn in the expected state
  - call:
      surface: web
      module: dashboard
      verb: readConversationCheckBackAndTurn
    body:
      conversation: $LIVE_CONV
      expectCheckBack: false
      expectTurnState: $STATE
    assert:
      - expr: ".data.matches == true"
        check: Tom's fresh conversation view shows no check-back and the expected turn state
```
