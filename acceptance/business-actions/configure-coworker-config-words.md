---
aliases:
  primary:
    - "{persona} opens {coworker}'s Config tab and adds watched channel {channel} with calling people enabled"
---

# Business action: Configure watched channels and calling people in Config words form

**Actor:** Olivia · **Goal:** add a watched channel and turn on **Calling people** using the Config words form

## Steps
1. Open `/c/<coworker>/config`.
2. Search and select the channel in the Watched channels picker (`#chanq` → `#chanlist`) and switch on `#callpeople`.

```yaml runspec=primary
version: 2
source:
  kind: action
  id: configure-coworker-config-words
operations:
  - call:
      surface: web
      module: dashboard
      verb: openConfigTab
    body:
      coworker: $COWORKER
    assert:
      - expr: ".data.open == true"
        check: the Config tab opened
  - call:
      surface: web
      module: dashboard
      verb: configureWordsForm
    body:
      channelName: $CHANNEL
      callPeople: true
    assert:
      - expr: ".data.configured == true"
        check: the Config words form shows the watched channel chip and calling people checked
```
