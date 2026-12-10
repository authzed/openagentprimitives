# Authz Messaging — Slack channel

How the Slack channel surfaces authz messaging. This is the Slack-specific
companion to the cross-channel contract in
[`../AUTHZMESSAGING.md`](../AUTHZMESSAGING.md) (read that first for the
vocabulary + invariants). Slack must uphold every invariant there; this doc
covers the _how_.

## Architecture: descriptor + driver

Every Slack authz flow is an `authzFlow` descriptor (a composition of small
strategies) run by the shared `authzDriver`. The driver owns the
lifecycle/plumbing; each flow plugs in the parts that legitimately differ. A
`nil` strategy means "skip that step".

```
SubChannelSender(name) ── newAuthzShim(deps, flowX()) ── authzDriver.dispatch
                                                              ├─ runRequest  (Kind == requestKind)
                                                              ├─ runApplied  (Kind == appliedKind)
                                                              └─ Extra[Kind]  (spectator, render-error, …)
```

`runRequest` does: resolve audience → (optional) public post → render prompt →
deliver prompt per recipient → (optional) require-delivery check → (optional)
pending ticker → cache ref → return the request ref. `runApplied` cancels any
ticker, then calls the flow's `Outcome`.

### The descriptor (`authzmsg.go`)

| Field                         | Type                         | Purpose                                                                                                                                                            |
| ----------------------------- | ---------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `Name`                        | string                       | Log/error label.                                                                                                                                                   |
| `Kinds`                       | `[]channelevents.Kind`       | All kinds this flow handles (request, applied, extras).                                                                                                            |
| `requestKind` / `appliedKind` | `Kind`                       | Drive the request / applied dispatch.                                                                                                                              |
| `ResolveAudience`             | `AudienceStrategy`           | Who receives the prompt (subject fan-out). May also implement `DirectAudienceStrategy`.                                                                            |
| `PublicPost`                  | `PublicPostStrategy`         | Participants-visible message. **`nil` ⇒ no public post** (sensitive flows).                                                                                        |
| `Prompt`                      | `PromptStrategy`             | The per-recipient prompt: `Render(rc) ([]Block, error)`, `Surface()`, `NotifText(rc)`.                                                                             |
| `Pending`                     | `PendingStrategy`            | Live "awaiting" ticker: `Interval()`, `MaxDuration()`, `RenderTick(rc, elapsed)`. `nil` ⇒ no ticker.                                                               |
| `Outcome`                     | `OutcomeStrategy`            | `Apply(ac) error` — render + deliver the resolved view on the applied envelope.                                                                                    |
| `Extra`                       | `map[Kind]Handler`           | Flow-specific kinds (e.g. tool_approval's spectator / render-error).                                                                                               |
| `store`                       | `*refStore[authzRef]`        | In-process request cache. `nil` ⇒ no caching (flow re-renders from the payload / button refs).                                                                     |
| `RequireDelivery`             | bool                         | When true, `runRequest` errors if there were recipients/candidates but none received the prompt (single-surface flows where a failed prompt means a dead request). |
| `BuildRequestRef`             | `func(rc, perUserTS) string` | Flow-controlled `SubChannelSendResult.RequestRef` (button-packed/pipeline-echoed flows). `nil` ⇒ generic ref blob.                                                 |

`requestCtx` (request-phase, handed to render strategies) carries `ctx`, `deps`,
`cli`, `sess`, `env`, `sessRef`, `channelID`, `threadTS`, `publicMsgTS` (set
after the public post, before the prompt renders), `approvers`, `resolveErrs`.
`appliedCtx` (applied-phase) carries `ctx`, `deps`, `cli`, `httpClient`, `sess`,
`env`, `store`.

### Shared primitives

- `refStore[T]` — generic concurrent `requestID→ref` cache (replaced the bespoke
  per-flow caches).
- `approverResolver` — subject → canonical IDs (direct-user shortcut or
  `LookupSubjects`) → cap at `approverFanoutCap` (50) → Slack user_ids,
  collecting per-canonical `resolveError`s (never silently dropped).
- `deliverer` — posts a prompt under a surface policy (below).
- `encodeApprovalButtonValue` / `decodeApprovalButtonValue` — shared `{v,r,d,s}`
  button-value codec (tool_approval + info_leakage +
  content_inspection_approval).
- `postToResponseURL` — Slack interactive `response_url` POST (ephemeral edits).

## House-style grammar (Block Kit everywhere)

Every authz message is **Block Kit**. Plain text is used ONLY as the Slack
notification-preview string (`MsgOptionText`), never as the message body.

**Canonical block order:** Header → content sections (lead, `*Why*`, `*What*`,
`*Looking at:*`, `*Would share with:*`, `Tool · Permission`) → action block
(Approve / Deny [+ Show Details]) → context footer
(`Requested by … · session \`ns/name\``). The resolved view is the same minus
the action block, plus an outcome line.

Each flow's per-recipient prompt renderer (`toolApprovalPrompt.Render`,
`infoLeakagePrompt.Render`) produces this shape independently.
`BuildApprovalPromptBlocks` / `BuildApprovalResolvedBlocks` in
`approval_render.go` are the shared renderer used by `info_leakage_approval`;
`tool_approval` renders its own distinct block sequence inline.

**Styling conventions:**

- Status icons: 🟡 pending · ✅ approved · 🛑 denied · ⏹️ timeout · ⚠️ warning.
- Buttons: Approve = `Primary` (green) under default (operator) identity mode;
  under `userPassthrough` Approve drops Primary (renders neutral) and is
  relabeled; Deny = `Danger` (red) for all flows; Show Details = default.

`TestAuthzFlows_PromptsFollowHouseStyle` in `authzmsg_conformance_test.go`
enforces the common house-style properties on the driver's flows' real rendered
output: header-first block order, exactly one ActionBlock (not first), and
Approve=Primary / Deny=Danger under the default identity mode.

## Surface policy (`deliverer`)

| Policy                           | Behavior                                                                             |
| -------------------------------- | ------------------------------------------------------------------------------------ |
| `surfaceEphemeralWithDMFallback` | `chat.postEphemeral` in-channel; on `user_not_in_channel`, open a DM and post there. |
| `surfaceDMOnly`                  | Always open a DM and post there (single named recipient).                            |
| `surfaceEphemeralOnly`           | `chat.postEphemeral` only; surface any error.                                        |

Mapping of `(Category, Audience)` to surface, today:

| Category / Audience                                     | Slack surface                                                                                           |
| ------------------------------------------------------- | ------------------------------------------------------------------------------------------------------- |
| decision_request → approvers, request posts a note      | the public note (see below); a DM for each approver not known to be in the channel                      |
| decision_request → approvers, request posts no note     | ephemeral in-thread, DM fallback                                                                        |
| decision_request → specific_user                        | DM only                                                                                                 |
| pending_status → participants                           | thread message (chat.update on tick / resolve)                                                          |
| decision_outcome → participants                         | edit the thread message                                                                                 |
| decision_outcome → clicker                              | `response_url` (replace_original) on the message that was clicked; nothing is deleted                   |
| decision_outcome → every approver sent a DM             | `chat.update` of each DM by recorded ref                                                                |
| decision_outcome → other approvers' in-thread ephemeral | not reachable (an ephemeral can only be edited through a click on it); only note-less requests post one |
| Show Details (modal)                                    | `views.open`; never offered on a public note                                                            |
| Review (modal)                                          | `views.open`, after a click-time eligibility check                                                      |

### Approvals offered from the public note

A request that sets `Audience.PublicNote` (`tool_approval`,
`permission_request`, `start_approval`) is offered from its note, in
`interaction.go`'s `interactionSender`:

- **The note is the prompt for anyone in the conversation.** It shows the
  publisher's `PublicNoteBody` and names the approvers, and nothing else from
  the request. No private in-channel prompt is posted beside it.
- **What the note offers is the category's `CardIsPublic`**
  (`../../channelinteractions/category.go`), not a branch here. When the card
  holds nothing private the note carries the decision buttons. Otherwise — the
  zero value, so the default for any new category — it carries one **Review**
  button.
- **Review opens a modal, and only for someone who may decide.** The listener
  asks the decision pipe (`channelkinds.InteractionReviewer`), which runs the
  same checks a decision click meets. An eligible clicker gets the full card,
  its details and the decision buttons in a modal. Nothing private is posted in
  the thread.
- **Review tells anyone else nothing, and changes nothing.** A clicker without
  standing gets one fixed private refusal whether the request is pending,
  resolved, expired or gone — never who decided or how. Only a clicker who could
  have decided is told that it is already resolved or expired. The review check
  itself is read-only: it never writes or publishes, whatever it finds.
- **Every click is authorized when it is made, before anything is said about the
  request.** A decision — from the note, the modal or a DM — goes through the
  decision pipe. A clicker without standing gets a not-authorized reply only
  they see, the note is left as it is, and they are not told whether the request
  was already decided, by whom, or expired. Only a clicker who could have
  decided is told that.
- **A click on a settled request whose standing cannot be evaluated gets a
  neutral answer.** When the authorization check errors, or the policy needs a
  stored request that is gone, a decision click on an already-settled request is
  told only that it is no longer open (class `no_longer_open`) — the same for
  everyone, with no decider, outcome or expiry. A request that is still open
  keeps failing closed, and Review reveals nothing in these cases.
- **Approvers outside the conversation get the card by DM.** Who is inside is
  resolved once per request (`interaction_presence.go`): Slack's
  `conversations.members` when the app may ask, else the directory sync's
  recorded members for the channel, else nobody. An approver no source lists
  gets a DM. Slack's answer is exact; the directory's can be stale, so an
  approver who left the channel since the last sync is treated as present and is
  not messaged. A 1:1 or group DM session never asks: every approver there is
  messaged directly.
- **An approver the note reaches is also messaged only when the note could
  strand them.** That is when the card is private (so the note offers Review)
  and the category keeps no durable copy of the request (`Category.KeepsRequest`
  is false), because after a restart Review then has nothing to open. Today that
  is `permission_request`: its owner gets the note and a DM. A decision from the
  DM needs no stored copy.
- **A request shown again supersedes its earlier note.** Re-delivery posts a new
  note with the controls and edits the previous one to a fixed, button-less line
  saying it was posted again. One note per request carries live controls.
  Earlier notes are remembered until resolution; one that could not be
  superseded is edited to the outcome then.
- **"Interrupt & Send Now" is never on the note.** For a request shown again
  with an interrupt id, the button rides each DM, and an approver the note
  reaches gets it in a private in-channel (ephemeral) message carrying one line
  of context and the button — not the card, not the decision. Who may interrupt
  is still checked when it is pressed (participant standing).
- **A note states its request as a fact and is restated as the outcome.** A
  publisher that sets `PublicNoteRequester` and `PublicNoteAction` (join and
  start requests) gets "<@sam> asked to join this session." while pending and
  "✅ <@sam>'s request to join this session was approved." (declined, expired
  before anyone decided) once resolved; its `PublicNoteBody` is pending-only
  detail. A publisher that sets neither (tool approval) has its `PublicNoteBody`
  kept under the verdict, so it must read neutrally.
- **Private replies to a click land in the clicked thread.** Every refusal or
  failure answer to a click on a note, the review modal or a DM card is posted
  with `chat.postEphemeral` to the clicker in the conversation and thread the
  click came from (a modal decision uses the note's thread, carried in the
  modal's metadata; a refusal rendered later by the sender finds it in the
  shared delivery store). A `response_url` ephemeral would appear at channel
  level for a threaded click. The `response_url` is only the fallback when the
  conversation is unknown. Replies are small cards (`click_reply.go`); a clicker
  without standing only ever gets the fixed "You can't review / decide this
  request" text.
- **On resolution the note shows only what the conversation may see.** The note
  is edited to the public form of the resolved card
  (`buildInteractionAppliedPublicBlocks`): the full card when the category
  declares `CardIsPublic`, otherwise the verdict, who decided and the
  publisher's `PublicNoteBody` — none of the card's body, fields, excerpt or
  details. The same form is what a click's `response_url` is edited with
  whenever the click may have been on the note (including a decision made in the
  review modal). Every DM is edited to the full resolved card. The buttons go in
  every case.

| Category             | `CardIsPublic` | The note carries | Why                                                                         |
| -------------------- | -------------- | ---------------- | --------------------------------------------------------------------------- |
| `tool_approval`      | false          | Review           | tool arguments, justification and details may be private to resource owners |
| `permission_request` | false          | Review           | under userPassthrough the card names the approver's own connected services  |
| `start_approval`     | true           | Approve / Deny   | the card is who asked and what they posted in this same conversation        |
| every other category | —              | (posts no note)  | delivered privately, unchanged                                              |

`channels:read` and `groups:read` are what let the app ask Slack who is in a
channel. A new app's manifest requests them (`channelfeatures.Recommended`);
they are never part of the missing-scope check, so an app installed without them
still reports `ScopesValid=True` and uses the other two sources.

## Restart resilience — two strategies

A channelsd restart loses the in-process `refStore`. Each flow stays correct via
one of:

1. **Re-render from payload** (tool_approval): on a cache miss the `Outcome`
   re-renders the resolved view from the self-contained applied payload.
2. **Self-contained applied payload + `response_url`** (info_leakage,
   content_inspection_approval): no cache at all; the applied payload carries
   the original-request context.

A third strategy — **button-packed + pipeline-echoed ref** — existed for the
Slack-bespoke `permission_request` flow (the message refs travelled in the
button value and in `SubChannelSendResult.RequestRef`). It was retired along
with that flow: `permission_request` (the multiplayer session-join approval) no
longer runs on this driver at all — its publisher moved onto the generic
Interaction model
(`channelevents.KindInteractionRequest`/`KindInteractionApplied`, category
`permission_request`), rendered by `interaction.go`'s `interactionSender` on the
`"interaction"` sub-channel instead. See `../../channelinteractions/` and
`interaction.go`'s file-top comment for that model's contract.

## Flows on this driver today

| Flow                          | Audience                      | Public post          | Prompt surface          | Pending | Outcome target                          | Restart                | Buttons                       |
| ----------------------------- | ----------------------------- | -------------------- | ----------------------- | ------- | --------------------------------------- | ---------------------- | ----------------------------- |
| `tool_approval`               | subject fan-out               | thread Block Kit     | ephemeral + DM fallback | ticker  | RefStore → chat.update / payload repost | re-render from payload | shared codec (+ Show Details) |
| `info_leakage_approval`       | subject fan-out / direct user | **none (sensitive)** | ephemeral + DM fallback | —       | `response_url` edit                     | self-contained payload | shared codec                  |
| `content_inspection_approval` | subject fan-out               | **none (sensitive)** | ephemeral + DM fallback | —       | `response_url` edit                     | self-contained payload | shared codec                  |

**info_leakage safety properties** (enforced in code + tests): never posts
publicly (`PublicPost: nil`); fails the request if the approver candidates
resolve to no reachable Slack user (`RequireDelivery`); fails the request if the
"would share with" audience can't be named (`Prompt.Render` returns an error).

## Adding a Slack authz kind

1. Define the `Kind` + payload in `pkg/channels/channelevents` and add a
   `Classify` entry (see `../AUTHZMESSAGING.md`).
2. Write `flow_<name>.go`: a `flow<Name>()` returning an `authzFlow` whose
   strategies render via the house-style grammar. Choose `PublicPost: nil` for
   sensitive kinds; pick a surface policy; set `RequireDelivery` if a failed
   prompt means a dead request; reuse `refStore`/`BuildRequestRef` for the
   restart strategy that fits.
3. Add a `case` in the Kind's `SubChannelSender` (`kind.go`) returning
   `newAuthzShim(deps, flow<Name>(...))`.
4. If the prompt has buttons, add a decode branch in `listener.go` (reuse
   `decodeApprovalButtonValue` for the shared codec, or a flow-specific value).
5. Add a row to the tables above and uphold every cross-channel invariant.
