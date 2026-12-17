<!-- examples/frontdesk/README.md -->

# frontdesk

One Slack bot people mention for anything. It answers from the channel's
history, hands work to specialist agents, and sets up recurring work for the
channel, for example:

> @frontdesk every Tuesday morning, post a report on last week's changes in
> github.com/someorg/somerepo here

It reaches every agent in its namespace that carries the
`agentprimitives.authzed.com/delegable` label (see
[researcher](../researcher/)), so adding a specialist means installing it, not
editing frontdesk. Each one is listed in frontdesk's instructions with its
description.

Recurring work is a **group goal**: it belongs to the channel, the person who
asked manages it, and a manager approves a standing plan once, which then covers
every run. Each run delegates the research and posts the result into the
channel.

frontdesk runs as itself, which group goals require. It therefore cannot hand
work to an agent that acts as a person, such as [codebot](../codebot/): install
codebot as its own Slack bot, and frontdesk points people at it for code
changes.

## Bundle layout

| File                        | What it is                                                                                    |
| --------------------------- | --------------------------------------------------------------------------------------------- |
| `manifests/agentclass.yaml` | The agent: runs as itself, selects delegable agents, group goals on, the gates goals require. |
| `oap.yaml`                  | Declares the Slack channel (`frontdesk-slack`) the install wizard connects.                   |

## Prerequisites

- A Slack app for frontdesk in your workspace. The install wizard walks through
  creating it. For channel history it needs the `channels:history` and
  `groups:history` scopes.
- [researcher](../researcher/) (or another delegable agent) installed in the
  same namespace.
- A Slack directory sync in the namespace, so frontdesk knows who is in a
  channel. Group goals refuse to start without it:

  ```bash
  oap directory configure   # pick slack
  ```

## Install

```bash
oap agent lint    examples/frontdesk
oap agent install examples/frontdesk --namespace default
```

The wizard connects the `frontdesk-slack` channel. Then let frontdesk read the
channel's history:

```bash
kubectl -n default patch channel frontdesk-slack --type merge \
  -p '{"spec":{"channelHistory":{"enabled":true}}}'
```

Invite the bot to a channel: `/invite @frontdesk`.

## Try it

- **History:** "@frontdesk what did we decide about the launch date?"
- **Research:** "@frontdesk what changed in the latest Go release?" frontdesk
  plans the hand-off (approve it in the thread), delegates to researcher, and
  replies with sources.
- **Recurring report:** "@frontdesk every Tuesday at 9am, post a report on last
  week's changes in github.com/someorg/somerepo here." frontdesk creates the
  goal and asks you, its manager, to approve the standing plan. Approve it in
  the thread or in frontdesk's App Home. To see a run without waiting for
  Tuesday, ask for the first run a few minutes from now.
- **Manage:** open frontdesk's App Home in Slack to see the channel's goals, and
  pause or remove them.

## Notes

- A run gets 15 minutes, 40 turns and 400k tokens unless you ask for other
  limits; what researcher spends counts against them.
- A run delegates one self-contained task and waits for the answer.
