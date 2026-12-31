# Durable webhook admission

A receiver implementing `channelkinds.WebhookAdmissionReceiver` can wait for
provider prerequisites without creating an agent. (This is separate from a
receiver reporting a delivery it declined,
`channelkinds.WebhookDeferralReporter`, which starts nothing and persists
nothing.) The HTTP handler authenticates and translates first, then creates a
`WebhookAdmission` before returning 202. Failure to persist returns 503. Legacy
receivers retain their existing NATS path.

Channelsd polls every 15 seconds, but a delivery is only asked about again once
its backoff has passed. Every undecided attempt, whether the provider said "not
yet" or could not be reached, doubles the wait from 30 seconds up to 15 minutes;
only a decision resets it. A delivery still undecided a day after it arrived is
finished without starting a session, with the last reason recorded: about a
hundred attempts, not one per poll for the retention period. A receiver may ask
for a longer hold (a draft pull request waiting to be marked ready); the hold is
stored on the record, so an attempt that fails in between does not end it.
Admission status records the latest reason, retry count and lease, and the
record keeps the provider's delivery id so its log lines can be matched to the
provider's delivery log. A ten-minute status lease, acquired by resource-version
comparison, coordinates replicas; individual admission calls have a two-minute
deadline. The provider returns a normalized context separately from the signed
body, which remains the trigger audit record.

Each immutable provider cohort gets a separate durable claim. A deterministic
session key and the Channel UID annotation recover a crash after session
creation without appending a duplicate turn. Recreated Channels cannot adopt a
predecessor's queue or sessions. Queued records and cohort claims are owned by
the Channel and retained for fourteen days; expired work is logged before
removal. The worker also recognizes existing cohort sessions if a delivery is
replayed later.

Inspect pending admissions with:

```sh
kubectl get webhookadmissions -A
kubectl get webhookadmission NAME -n NAMESPACE -o yaml
```

The delivery payload is limited to 512 KiB. The queue contains private webhook
evidence and is accessible only through Kubernetes RBAC; webd can create/get
these records, and channelsd can reconcile their status and retention. Neither
needs general ConfigMap write access. Agent runners receive no queue write
grant.

Polling repairs a missing final completion event once an earlier matching event
has been accepted, for up to a day. Giving up after that loses nothing a later
event cannot recover: the last prerequisite to finish delivers its own
completion, and its admission re-reads every prerequisite. If no matching
webhook reaches the endpoint at all, the provider must redeliver a completion
event. A missing prerequisite run stays pending, rather than being interpreted
as completed. Queued provider evidence is revalidated against current Channel
configuration and authenticated provider APIs.
