---
aliases:
  verification:
    - "the open conversation card should update live to Done for {persona}"
---

# Verification: Open conversation card updates live to Done when cleared

## Observe
- Without reloading `/conv/<ASK_CONV>`, `#scard` transitions over SSE from waiting to Done.
- The Done card renders `Done`, `<coworker> cleared its card`, `Last said:`, `Nobody is needed now.`, and `<Actor> answered on Tahoma`.

## Turns red when
- Clearing the card via MCP does not push a live card update over conversation SSE.
- A page reload is required before `Done` or `Nobody is needed now.` appears.

```yaml runspec=verification
version: 2
source:
  kind: verification
  id: live-done-card
operations:
  - call:
      surface: web
      module: dashboard
      verb: waitForLiveDoneCard
    body:
      conversation: $ASK_CONV
      coworker: $ASK_COWORKER
      actor: $PERSONA
    assert:
      - expr: ".data.samePage == true"
        check: the conversation page stayed on the same load without reloading
      - expr: ".data.done == true"
        check: the status card updated live to Done and cleared
      - expr: ".data.hasLastSaid == true"
        check: the Done card shows what the card last said
      - expr: ".data.hasAnswered == true"
        check: the Done card credits who answered the ask on Tahoma
```
