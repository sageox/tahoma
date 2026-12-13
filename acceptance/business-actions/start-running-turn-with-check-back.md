---
aliases:
  fast:
    - "{coworker} has a running turn saying {text} with a check-back in {minutes} minutes"
---

# Business action: Start a running turn with assistant text and a check-back (setup only)

**Goal:** start a long-running turn that emits assistant output (`SAY <text>`) before sleeping, and attach an active check-back row on its conversation.

## Steps
1. Call `POST /turns` with `prompt: "SAY <text>\nSLEEP 600"`.
2. Call `POST /check-back` to schedule a check-back in `<minutes>` minutes.

```yaml runspec=fast
version: 2
source:
  kind: action
  id: start-running-turn-with-check-back
operations:
  - call:
      surface: sut
      module: control
      verb: startLongTurn
    body:
      coworker: $COWORKER
      say: $TEXT
    assert:
      - expr: ".data.running == true"
        check: the turn is running
    exports:
      LIVE_CONV: ".data.conversation"
      LIVE_RUN: ".data.run"
      LIVE_SAY: ".data.say"
  - call:
      surface: sut
      module: control
      verb: addCheckBack
    body:
      conversation: $LIVE_CONV
      run: $LIVE_RUN
      minutes: $MINUTES
      note: Waiting for deploy log
      until: deploy succeeds
    assert:
      - expr: ".data.added == true"
        check: the check-back is scheduled on the conversation
    exports:
      CHECK_BACK_NOTE: ".data.note"
```
