---
aliases:
  verification:
    - "Edit raw should show watched channel {channel} and calling people enabled with the auto note"
---

# Verification: Edit raw JSON and auto note update in step with the Config words form

## Observe
- Expanding `tahoma.json` (`#rawcfg`) in **Edit** mode on the currently open Config tab shows the watched channel ID in `watch` and `"call_people": true` inside `#cfg`.
- `#note`'s placeholder contains the automatic change summary note rather than the generic prompt `"What changed and why"`.

## Turns red when
- Picking a channel or toggling **Calling people** in the Config words form fails to update `#cfg` or the `#note` placeholder before Save.

```yaml runspec=verification
version: 2
source:
  kind: verification
  id: edit-raw-synced-in-step
operations:
  - call:
      surface: web
      module: dashboard
      verb: readEditRawInStep
    body:
      channelId: $CHANNEL
      callPeople: true
    assert:
      - expr: ".data.hasChannel == true"
        check: Edit raw JSON contains the watched channel ID
      - expr: ".data.callPeople == true"
        check: Edit raw JSON has call_people set to true
      - expr: ".data.placeholder != \"\""
        check: the note input shows a non-empty auto note placeholder
      - expr: ".data.placeholder != \"What changed and why\""
        check: the note placeholder reflects the words form change
```
