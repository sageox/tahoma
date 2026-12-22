# Plan to replace cron with Temporal timers

**Status** — Proposed for a clean installation. [Today's scheduler](temporal.md)
still accepts cron expressions. This plan keeps recurring work and removes
cron syntax, the expression parser, and the PostgreSQL scheduling loop.

## What a person can ask for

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

The `schedule` tool accepts exactly one of these timing fields. Intervals
start at creation or resume and follow elapsed time even across a clock change.
Calendar times use a 24-hour clock and a named time zone, defaulting to UTC.
Omitting date filters means every day. Allow a month filter and either
weekdays or days of the month. Skip nonexistent dates such as April 31.
Reject impossible rules, unknown fields, empty time lists and cadences under
five minutes. Reject `cron` and `@every` inputs with an example of the new form.

The destination stays independent of timing. Keep the originating chat or
thread by default. Keep `in_thread=false` and explicit Slack destinations.
Use `check_back` for a single reminder and `poll_system` for a condition.

## Execution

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

Keep one `ScheduleOwnerV2` child per schedule on the clock queue. Its parent
waits for the child start event. The tool confirms the permit. The child
survives parent cancellation and Continue-As-New. Pause, resume and delete
address it by ID. Keep prompts, channel details and credentials in PostgreSQL.
Only the normal conversation worker runs the turn.

## Implementation order

1. **Define the rule and its clock.** Replace `ownerRule.Spec` with a versioned
   interval or calendar in `scheduler_owner.go`. Normalize and deduplicate
   dates and times before computing any reservation, rule or command digest.
   Use comparable values or explicit equality for retry reconciliation in
   `scheduler_client.go`. Compute overdue intervals by division. For calendars,
   search eligible dates using the pinned zone data and `wallInstant`.
   Choose the first occurrence of a repeated local time and the first valid
   instant after a gap. Coalesce collisions and enforce the minimum gap on
   the resulting instants. Use workflow time throughout.
2. **Connect the tool and views.** Change `tools.go`, `scheduler_actions.go`,
   `web.go` and the dashboard types and schedule formatter together. Use the
   owner's next instant in the UI. List and export the structured rule, show
   the zone and last outcome, and keep the audit channel readable by
   `scope.go`. Update prompts, examples and fixtures. Remove the direct
   `robfig/cron/v3` dependency once the last parser call is gone.
3. **Make Temporal the only scheduler.** Configure it by default in setup,
   Compose, tests and deployment instructions. Reject the old PostgreSQL
   scheduler setting. Keep identity checks and the worker readiness probe.
   During an outage retain queued messages for the relay and report scheduling
   unavailable. Remove `tick`, `fireSchedule`, the SQL check-back loop and
   the fallback queue poller. Keep targeted turn claims, lease fencing,
   recovery, independent one-shot reminders, status notifications and
   maintenance such as sandbox cleanup.
4. **Remove legacy storage and rename the trigger.** Build a fresh schema
   without `schedules`, `schedule_fires` or their lifecycle code. Replace the
   `cron` trigger value with `schedule` in constraints, guards, producers and
   consumers in the same change. Keep `action_inputs`, `queue_access`, delivery
   receipts and the unique run key on schedule ID and scheduled instant.
   Check AWS, lab and tailnet grants, callback ancestry, `work_in`, voice,
   quiet replies, analytics and conversation reuse. A scheduled run must
   never gain the creator's authority.
5. **Prove the cutover.** Start with empty application and Temporal stores.
   Recreate desired schedules explicitly. Do not import legacy rows, replay
   pre-change histories or mix worker versions. On a disposable local stack,
   `just reset` also deletes chats and sandbox data. Keep production data
   outside this development procedure.

## Release checks

- Run the rule tests across spring gaps, fall overlaps, leap days, month
  boundaries, pause and resume, and years of downtime. Admit at most the
  latest missed occurrence and skip overlap with unfinished work.
- Against real Temporal, race duplicate tool requests, lose a permit reply,
  restart a worker mid-delivery and roll over the parent. Verify one child,
  one receipt per occurrence, one turn and the intended chat. Pause and
  delete while a delivery is outstanding and verify the committed outcome.
- Verify private destinations, scheduled follow-ups and standing grants
  through the API and dashboard. Test fresh setup, database constraints,
  both workers and outage recovery with the PostgreSQL clock absent.
- Run the Go race suite, migration and baseline tests, dashboard build and
  acceptance tests. Check that no Tahoma runtime path, tool schema, prompt
  or dashboard requires cron. Unrelated CI schedules and indirect SDK
  dependencies are outside this change.
