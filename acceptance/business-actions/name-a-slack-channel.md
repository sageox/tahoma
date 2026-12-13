---
aliases:
  fast:
    - "the Slack channel {id} is named {name}"
---

# Business action: Name a Slack channel (setup only)

**Goal:** seed a `slack.channel.<id>` KV entry so the coworker channel picker lists it by name.

## Steps
1. Call the SUT's `POST /channels` to map `<id>` to `<name>`.

```yaml runspec=fast
version: 2
source:
  kind: action
  id: name-a-slack-channel
operations:
  - call:
      surface: sut
      module: control
      verb: setChannels
    body:
      id: $ID
      name: $NAME
    assert:
      - expr: ".data.ok == true"
        check: tahoma recorded the Slack channel name
    exports:
      CHANNEL_ID: ".data.id"
```
