# Recurring schedules

Use the `schedule` tool for recurring work. Give it a prompt and exactly one timing rule.

“Check every 30 minutes” uses an elapsed interval.

```json
{
  "every_minutes": 30,
  "prompt": "Check the queue. Report any new failures."
}
```

“Post a brief here at 9 on weekdays” uses a local calendar.

```json
{
  "calendar": {
    "times": ["09:00"],
    "weekdays": ["mon", "tue", "wed", "thu", "fri"],
    "timezone": "America/New_York"
  },
  "prompt": "Summarize changes since the previous brief."
}
```

## Choose a timing rule

* `every_minutes` is a whole number of at least five. The first turn is due one
  interval after creation or resume. Intervals keep their elapsed duration
  across clock changes.
* `calendar.times` lists local times in 24-hour `HH:MM` format. Set `timezone`
  inside the calendar to an IANA name. It defaults to `UTC`.
* Omit date filters for daily delivery. Choose `weekdays` (`mon` through `sun`)
  or `month_days` (1 through 31). Combine either with `months` (1 through 12).
  A missing date is skipped, so a rule for the 31st skips April. Tahoma
  rejects combinations that can never match a date.
* Local times must be at least five minutes apart. When clocks spring forward,
  a skipped time runs at the first valid instant afterward. Times that land
  on the same instant run once. When clocks fall back, the first occurrence
  wins.

## Choose a destination

By default, updates reuse the [current chat or Slack thread](tools.md#recurring-updates-in-a-conversation).
Set `in_thread` to `true` to require that destination. Set it to `false` for
separate delivery, or supply `channel` for top-level Slack posts. Use
`check_back` for one reminder and `poll_system` to wait for a GitHub result.

## What happens when a schedule fires

```mermaid
sequenceDiagram
    participant C as Conversation workflow
    participant S as Schedule child
    participant D as Delivery activity
    participant P as PostgreSQL
    C->>S: Start once with schedule ID, rule and opaque input reference
    S->>D: Confirm permission
    D->>P: Commit permit
    loop While enabled
        S->>S: Wait on a durable timer or a control update
        S->>D: Offer schedule ID and scheduled UTC instant
        D->>P: Check grants and destination, commit receipt and turn
        P-->>C: Relay wakes the destination conversation
    end
```

The conversation starts one `ScheduleOwnerV2` child on the clock queue and waits
for its start. The child survives parent cancellation and Continue-As-New.
The tool confirms the permit before reporting success. A retry in the same
turn with the same normalized rule, prompt and destination reuses the schedule.

The child waits on a [Temporal timer](temporal.md). After downtime, it offers
only the most recent missed occurrence. A delivery that overlaps unfinished
work from the same schedule is skipped. PostgreSQL records a receipt keyed
by schedule and UTC instant, so a retry cannot enqueue a second turn.
Prompts, credentials and destination details stay out of workflow history.

A scheduled turn runs with the coworker's authorized access. It cannot act as
the person who set it up. Tahoma checks grants and the destination again at
delivery. Open **Config → Schedules** or use `list_schedules` to inspect
the next occurrence, last outcome and any delivery blocker. Pause, resume
or delete a schedule from the same panel.

## Starting with this version

Use empty application and Temporal stores and recreate schedules explicitly.
Earlier schedule records and workflow histories are incompatible. Keep
older workers off the new queues. For a disposable local stack, `just reset`
deletes local chats, runs, schedules and sandbox data. Then run `just up`.
See [deployment](deploy.md) before changing a shared installation.
