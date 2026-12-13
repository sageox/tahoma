# Shared lab jobs

A coworker can submit a **registered workload** and the SHA-256 of an exact manifest.
The lab owns the workload implementation, manifest contents, machine readiness,
journaling and evidence. Tahoma tracks the request, its worker and the result.
A new caller, workload or worker is a configuration change.

1. On a trusted service administration host, register one worker identity per
   physical execution slot. Its worker generates and retains a dedicated
   bearer. Pass only its lowercase SHA-256 verifier to the CLI, alongside
   the workloads it has installed and qualified:

   ```sh
   tahoma set-lab-worker worker-a "$VERIFIER_SHA256" render.pdf compile
   ```

   Registration, rotation and `tahoma disable-lab-worker worker-a` take effect
   in PostgreSQL across running replicas. A disabled worker keeps its assignment.
   Re-enable the same identity and credential with its intact execution journal
   to settle an outstanding claim. A different verifier is refused until the
   claim is settled. If the journal or credential is permanently lost, disable the
   worker, establish that the old execution has stopped, and reconcile its job
   against any surviving evidence. If its result cannot be proven, a trusted
   administrator can record that exact outstanding claim as terminal unknown
   using `tahoma resolve-lab-claim WORKER JOB-ID`. This preserves the record
   and never dispatches a replacement attempt. Then enroll with a fresh verifier.
   Workload and worker IDs are 1–64 characters, starting with a lowercase ASCII
   letter, followed by lowercase letters, digits, dots, underscores or hyphens.

2. On the coworker’s dashboard Config tab, add the workloads and Slack operator
   IDs it may use. To change this grant (including via rollback or import), the
   signed-in dashboard operator’s exact email must be in `TAHOMA_LAB_ADMINS`.
   (When `TAHOMA_LAB_ADMINS` is unset, an email still in `TAHOMA_MANAGERS`
   counts too, for now, with a warning at startup; that variable is for Slack user ids.)
   Ordinary coworker configuration changes preserve the grant. A wildcard
   manager setting never grants a Slack operator or dashboard grant editor role.

   ```json
   {"lab":{"workloads":["render.pdf"],"operators":["U123ABC"]}}
   ```

3. A listed operator who is also a Tahoma manager and a full Slack workspace
   member sends the coworker `lab run render.pdf MANIFEST_SHA256`. Use
   `lab status ID` or `lab retry ID` in the original thread. Ordinary chat still
   goes to the coworker. Repeating the same manual workload and manifest for the
   same coworker reuses its original job. A different coworker has its own
   request and results. Only a blocked, failed or incomplete terminal job may
   receive an explicit retry, with one child per predecessor.

4. For an unattended run, create a schedule with the exact prompt
   `lab run WORKLOAD MANIFEST_SHA256` and grant its numeric ID in the owning
   coworker’s `lab.schedules` array. Saving the grant verifies the existing schedule owner, exact command and allowed workload, and marks that schedule as a lab schedule (`kind = 'lab'`); a future ID cannot be preauthorized, and an ungranted schedule with a similar prompt stays a normal turn. The scheduler submits the fixed request
   directly, without a harness or a sandbox credential. Both the workload
   and the schedule ID must be granted. Repeated scheduler ticks share one
   occurrence; a still-active previous occurrence skips the next firing.
   A terminal receipt goes to the schedule’s destination, when configured.
   A designated operator can recover the latest receipt with
   `lab schedule-status SCHEDULE_ID`, or a particular occurrence by adding its
   Unix fire time, in the scheduled channel or in a direct message with its coworker.

## Worker API

Workers use `GET /machine/lab/v1/next` with their dedicated bearer. An idle poll
returns 204. A claim returns `{"id":1,"workload":"render.pdf","manifest_sha256":"…"}`.
An enabled worker receives only eligible work, one outstanding job at a time.
Different workers can claim distinct jobs concurrently. The lab must independently
enforce host resource locks, run trusted handlers and journal before execution.
A worker that reconnects reclaims its original assignment. Elapsed time alone
can never move an ambiguous execution to a different machine.

`POST /machine/lab/v1/result` accepts `id`, `outcome` and `evidence_sha256`.
Outcomes are `passed`, `failed`, `blocked`, `incomplete` and `unknown`.
Pass and fail require an evidence digest. An exact acknowledgment replay
returns 204; a conflicting result or an attempt to settle another worker’s job
returns 409. Slack notifications are best effort, and the status reads are durable.

## Upgrading the former single-client route

Park its poller and settle any
outstanding jobs before replacing it. Keep its database table and worker
journal for historical reconciliation. The new routes use independent job IDs,
registrations and grants. Upgrade the worker protocol and start a separately
namespaced journal. Do not import unresolved assignments or reuse an old
journal in this namespace. Finish the server and worker rollout before enrollment.
