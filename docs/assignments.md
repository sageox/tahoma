# Service assignments

A service can ask a coworker to perform a named operation, then reconnect later to
read one JSON answer. The service chooses a stable ID for each request. Tahoma
keeps the request through restarts and repository switches.

## Grant access

The endpoint is off by default. Deploy the server and workers before enabling it.
On each server, set [`TAHOMA_ASSIGNMENTS`](configuration.md) to a JSON array.
If a [load balancer](deploy.md#aws-application-load-balancer) or proxy requires
browser sign-in, forward `GET`, `PUT` and `DELETE` on `/api/assignments/{id}`
without that challenge. Preserve the `Authorization` header so Tahoma can check
the bearer token. Keep dashboard routes behind sign-in.

For example, a service that sends documents to a coworker for classification
could use the following grant.

```json
[
  {
    "caller": "document-queue",
    "token_sha256": "<lowercase SHA-256 hex digest of the bearer token>",
    "coworker": "finch",
    "operations": {
      "classify": "Classify the document by subject. Return a JSON object with a single field named subject."
    }
  }
]
```

Use a separate random bearer token of at least 32 random bytes per caller. Keep it
in the caller's secret store. Give Tahoma only the digest of its exact text.
Both caller names and digests must be unique. Each caller can use one coworker by
ID and only the listed operations. Operation names start with a lowercase letter
and use up to 32 lowercase letters, digits or hyphens. Instructions are at most
4,000 bytes. Invalid entries fail configuration validation.

To rotate a credential, change its digest and keep the caller name. To revoke
access, remove the grant on all servers. Already accepted work can still run.
Cancel outstanding requests before revoking a grant or renaming a coworker.
Never reuse a caller name for a different service or a granted coworker ID for
another coworker.

## Submit, inspect and cancel

Use HTTPS and the same `Authorization: Bearer <token>` header on every request.
The caller name comes from the token. Caller names and request IDs start with a
letter or digit and contain up to 128 ASCII letters, digits, dots, underscores or
hyphens. Choose opaque IDs without sensitive information.

```http
PUT /api/assignments/doc-137 HTTP/1.1
Host: tahoma.example.com
Authorization: Bearer <token>
Content-Type: application/json

{"coworker":"finch","operation":"classify","message":"The book club meets on Friday."}
```

| Request | Effect |
|---|---|
| `PUT /api/assignments/{id}` | Start a new conversation or return the existing assignment. |
| `GET /api/assignments/{id}` | Read current status. This starts no new turn. |
| `DELETE /api/assignments/{id}` | Request cancellation of the assignment and its repository continuations. The ID stays reserved. A finished assignment keeps its answer. |

The request body can be up to 256 KiB. After decoding the request, Tahoma
encodes the message as a JSON string for the coworker. That string can be up to
56 KiB including quotes and escapes. For example, each `<` becomes `\u003c`
(six bytes). The entire prompt with operation, instruction and message must fit
in 62 KiB. Tahoma rejects oversized requests with HTTP 413 before queuing work.

Each successful call returns HTTP 200 with the current state. A new assignment
can already be running by the time the caller reads the response.

```json
{"id":"doc-137","status":"completed","result":{"subject":"books"}}
```

* `queued` and `running` mean the caller should check again. Cancellation of a
  running turn can take time. A result that won the race can still arrive.
* `completed` includes the final turn's nonempty JSON object, up to 64 KiB. The
  caller must validate the fields and independently verify any claimed effects.
* `failed` covers a failed turn, a flagged answer or an invalid result. `canceled`
  means cancellation took effect. Neither returns the raw answer or error.

After a lost response or server error, repeat the same request with the same ID.
Tahoma commits the ID, input digest and first turn in one transaction. A different
message, coworker or operation requires a new ID. A repeat with conflicting input
returns 409 if authorized. A coworker deletion removes the answer and keeps the ID
reserved to prevent a retry from starting work on a replacement.

| HTTP status | Reason |
|---|---|
| 400, 413, 415 | Invalid request, body too large or missing JSON content type |
| 401, 403 | Invalid token or operation outside the grant |
| 404 | Disabled route or no matching assignment visible to this caller |
| 429 | Caller has 120 starts in the last hour or 10 turns waiting to start |
| 503 | Coworker paused or unavailable |

Honor `Retry-After` on 429 and 503. A cancellation cannot reverse external actions.
Use separate receipts for those effects.

## Authority and visibility

An assignment runs with [webhook restrictions](webhooks.md#the-turn) in a fresh
conversation with no Slack channel and no person attached. Tahoma supplies the
configured instruction and frames the message as untrusted data. The service
controls follow-up, so the turn cannot use `check_back`, `ask_choice` or
`ask_coworker`. The coworker can use `work_in` to continue in a repository.
When a repository switch needs a fresh session, Tahoma restores the original
assignment from the first turn. It cannot recover the complete tool history.
Only the last linked turn answers the request.

Grant this access only to trusted services. A request can spend model turns and
use the coworker's existing connections, files and memory. The operation
instruction cannot enforce limits on those tools. Restrict those permissions
separately. The dashboard shows the assignment like other webhook conversations.
Keep secrets and sensitive data out of prompts and results.
