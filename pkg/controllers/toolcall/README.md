# `toolcall` — the ToolCall reconciler

A `ToolCall` is the instruction the privileged operator follows to exec a tool
in the sandbox — and to inject resolved Secret values. The runner creates one
**after** its SpiceDB authz and approval check; this controller executes it and
records the result.

| File            | Role                                                                                  |
| --------------- | ------------------------------------------------------------------------------------- |
| `controller.go` | `Reconcile` + `SetupWithManager`, and the `+kubebuilder:rbac` markers                 |
| `toolspec.go`   | Runs the toolspec validator against every candidate spec for the requested tool       |
| `envcheck.go`   | Environment-variable validation before injection                                      |
| `invocation.go` | Durable invocation attempt binding, live authority checks, and host-confirmed cleanup |
| `executor.go`   | Selects the `exec.Executor` / `FileTransferer` for the session's sandbox backend      |
| `hydrate.go`    | Streams input artifacts into the sandbox (tar over exec, or a native file transfer)   |
| `harvest.go`    | Streams captured output paths back out                                                |
| `stream.go`     | The streaming-tool path — long-running exec with live output                          |
| `snapshot.go`   | Pre-dispatch workspace snapshots for `readwrite` / `external` tools                   |

## Non-obvious constraints

- **The admission webhook pins this decision.** See
  [`../webhooks/toolcall/`](../webhooks/toolcall/): on CREATE the ToolCall must
  be owned by an AgentSession and every credential source must reference a
  Secret in the ToolCall's own namespace; on UPDATE the spec is **immutable**.
  The operator writes only the status subresource, so that breaks no legitimate
  flow — do not add a spec write here.
- **A pre-dispatch snapshot is a record, not just a side effect.** It is written
  to the append-only `tool_dispatch_snapshot` memory kind, linked to its turn,
  so the restart reconciler can map "cut at turn N" → "which snapshot to restore
  for which bundle PVC".
- **`toolspec.go` has a deliberate special case:** when the session has
  toolspecs configured for this tool but all of them reject it, that is a deny,
  not an absence — read the file's doc comment before changing the fallthrough.

For an `Invocation` class, bundle readiness validates configuration without
booting a guest. The controller persists owner UID, attempt ID, policy digest,
absolute deadline and sandbox kind before reserving a stable logical handle. The
policy digest binds the stable request and toolchain resolution, ToolCall spec,
resolved command/default args, and the exact toolkit and accepted toolspec
snapshots used by validation. Changed policy is refused before dispatch. One
binding carries that handle through hydration, execution and harvesting in both
execution modes. Credential descriptors and snapshots are rejected before
credential resolution or provisioning; ordinary environment strings remain
configuration.

A persisted dispatch intent is never replayed after an ambiguous result. Cleanup
runs before terminal/deletion early returns and recovers a logical handle by
durable identity if needed, without provisioning. A revoke acknowledgement is
separate from host-confirmed termination and destruction; `Succeeded` and
finalizer removal wait for both host observations. Active calls poll live parent
UID, bundle policy and SessionHolds every two seconds, including while
provisioning or executing occupies the controller worker. Host-side absolute
expiry and revocable execution authorization remain provider duties.
