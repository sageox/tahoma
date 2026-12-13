---
aliases:
  verification:
    - "{persona} should see the Done card and that {actor} answered on that conversation"
---

# Verification: Tom sees the Done card and answer attribution in a fresh browser

## Observe (as Tom, in a fresh browser)
- Opening `/conv/<ASK_CONV>` shows `#scard` in `Done` state with `<coworker> cleared its card`, `Last said:`, and `<actor> answered on Tahoma`.
- Opening Overview (`/`) confirms the cleared ask conversation no longer appears under **Needs a person**.

## Turns red when
- The cleared card was only shown over SSE to Olivia's open tab and never persisted.
- Answer attribution (`<actor> answered on Tahoma`) was dropped after clearing `status_since` / `status_answer`.
- The cleared conversation lingers under Overview **Needs a person**.

```yaml runspec=verification
version: 2
source:
  kind: verification
  id: done-card-for-tom
operations:
  - call:
      surface: web
      module: dashboard
      verb: readDoneCardInFreshSession
    body:
      conversation: $ASK_CONV
      coworker: $ASK_COWORKER
      actor: $ACTOR
    assert:
      - expr: ".data.done == true"
        check: Tom's fresh browser sees the Done card and cleared notice
      - expr: ".data.hasLastSaid == true"
        check: Tom sees Last said on the Done card
      - expr: ".data.hasAnswered == true"
        check: Tom sees who answered on Tahoma
      - expr: ".data.offOverview == true"
        check: the cleared conversation is gone from Overview Needs a person
```
