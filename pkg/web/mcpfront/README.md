# Personal results over MCP

Connect an OAuth-capable client to the cluster's trusted `/mcp` URL. Grant read
access to the relevant agent classes. Call `list_notifications` with `{}` for
all covered classes, or pass an agent class name to narrow the result.

```json
{ "agent": "validator" }
```

Example response

```json
{
  "notifications": [
    {
      "id": "trigger.result/0e3c49a1-419f-40d6-9ed1-89588fa545e0",
      "kind": "trigger.result",
      "namespace": "example",
      "name": "validation-42",
      "agent": "validator",
      "sessionStartedAt": "2026-12-01T12:30:00Z",
      "channelKind": "example",
      "channelKey": "submission-42",
      "outcome": "problems_found"
    }
  ]
}
```

Use `namespace` and `name` with `get_session` or `list_artifacts`. Each read
checks current permissions. Treat the channel key as opaque data. Verify the
current revision against the source before acting. A result can describe an
earlier round while a new one runs.

## Who receives a result

The client cannot specify a recipient. OAP starts with the caller's readable
root sessions and token scope. For a triggered session with a result on its
opening message, OAP checks that the input channel kind declares the recorded
owner relation and resolves the trigger author through the current verified
identity link. Only the single linked author gets the result. A session
participant or artifact viewer receives nothing solely by having access. A
missing or ambiguous link produces no row. An identity service error fails the
request.

The runner's recorded outcomes are `clean`, `problems_found` and
`could_not_finish`. The last can include a declined round. Sessions without an
opening result, including those still pending their first result, are absent.
The response omits message text, URLs, identity references and extra routing
metadata. Existing channel delivery continues independently.

## Polling semantics

This read returns a snapshot of retained sessions, ordered by session start
time. Upsert by `id` within one cluster and signed-in account. The same row can
change outcome. Repeated identical outcomes cannot be distinguished. A missing
row does not establish that a task succeeded. When `truncated` is true the
session lookup was incomplete. It scans at most 200 sessions before filtering.

There is no unread count, delivery acknowledgement, push stream or historical
cursor. For a future durable feed, keep event identity separate from this row
ID. Emit an immutable occurrence per result at the trusted producer, bind the
recipient and source revision there, and recheck source access at delivery. A
client cursor would track replay independently from a user's acknowledgement.
