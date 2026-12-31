# Extending a session's time budget

`budget.maxDuration` caps how long a session spends actively working. Time spent
waiting on a person does not count. When a session in a conversation that
someone reads reaches the cap, it pauses in the `AwaitingBudgetExtension` phase
and asks its owners for more time. The CLI and the admin console show that phase
name. The session list, session view and artifact view show "Waiting for a time
budget extension".

## What owners see

The people who can approve actions for the session get a private prompt, "⏳
This agent has used its time budget", with the time used and two buttons:
`Extend by <amount>` and `Stop`. Everyone else in the thread sees a note that
the agent is paused until an owner decides. Only an approver can answer, and
only from that prompt. You cannot answer it from the CLI.

## What happens next

- **Extend.** The cap grows by the offered amount and the session resumes where
  it left off, including the message it was working on. The amount is one more
  `maxDuration` as set for the agent, cut short if it would pass an
  administrator's ceiling. The session asks again each time it reaches the new
  cap.
- **Stop.** The session ends `Failed` with reason `BudgetExceeded`.
- **No answer within 24 hours.** The session ends the same way as with `Stop`.

If the request to the owners cannot be delivered or completed within about two
minutes, the session ends `Failed` with reason `BudgetExceeded` right away, or
once any hold on the session is released. A hold delays `Stop` and a missed 24
hours in the same way. The two-minute check only covers a request that never
reached the channel service: if the message then fails to post to the chat
provider, the session still waits the full 24 hours.

A session started by GitHub has its check run concluded as for any other failed
session.

While the session is paused, its agent process is not running. Its sandboxes
stay up for the same grace period an idle session gets (`sleepAfter`) and are
then shut down. A later extension starts fresh ones. A hold or a wait for
credentials does not end the pause.

A prompt that nobody answered is marked expired when the session ends. Slack
cannot edit a private prompt already shown in a channel, so its buttons stay
until clicked, and a click is answered as no longer open.

## When no extension is offered

These sessions fail on reaching the cap, without asking:

- sessions delegated by another agent,
- goal runs,
- sessions with no channel that a person reads,
- sessions with no one who can approve,
- sessions already at an administrator's ceiling.

## What to check in `status`

| Field                                         | Meaning                                                                                                |
| --------------------------------------------- | ------------------------------------------------------------------------------------------------------ |
| `status.budgetExtensionAsks`                  | How many times the session has asked.                                                                  |
| `status.budgetExtensionOffer`                 | How much time an extension would add.                                                                  |
| `status.budgetExtensions[]`                   | Each answer: `requestRef`, `outcome` (`granted` or `declined`), `amount`, `decidedBy` and `decidedAt`. |
| `status.effectiveSettings.budget.maxDuration` | The cap now in force, including every grant.                                                           |

## Upgrading and rolling back

Roll the operator back to a version without this feature only when no session is
in `AwaitingBudgetExtension`. An older operator does not know the phase and
restarts the session's runner, which asks again.
