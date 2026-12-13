---
aliases:
  verification:
    - "{coworker} should be at revision {revision} watching {watch}, calling people {call}, and {note} for {persona}"
---

# Verification: Config revision, watched channels, calling people, and note visible to Tom

## Observe (as Tom)
- `GET /api/coworkers/<id>?tab=config` & `/revisions`: coworker is at `<revision>`, `watch` and `call_people` match the saved or rolled-back state, and the newest revision note matches `<note>` (or `$AUTO_NOTE` for `the auto note`).
- Tom's fresh `/c/<id>/config` shows `r<revision>` current in `#revs`, the expected `#watchchips` and `#callpeople` state, and the note in `#revs`.

## Turns red when
- Saving or restoring drops `watch`, `call_people`, or the revision note, or fails to advance the revision number.

```yaml runspec=verification
version: 2
source:
  kind: verification
  id: coworker-config-for-tom
operations:
  - call:
      surface: api
      module: tahoma
      verb: coworkerConfig
    body:
      persona: $PERSONA
      coworker: $COWORKER
      revision: $REVISION
      watch: $WATCH
      channelId: $CHANNEL_ID
      call: $CALL
      note: $NOTE
      autoNote: $AUTO_NOTE
    assert:
      - expr: ".data.matches == true"
        check: tahoma API reports the expected revision, watched channels, calling people, and note
  - call:
      surface: web
      module: dashboard
      verb: readConfigTab
    body:
      coworker: $COWORKER
      expectedRevision: $REVISION
      watch: $WATCH
      call: $CALL
      note: $NOTE
      autoNote: $AUTO_NOTE
    assert:
      - expr: ".data.matches == true"
        check: Tom's fresh Config tab shows the expected revision, form state, and note
```
