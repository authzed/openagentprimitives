# dashboard-export

Prototype a dashboard as a Claude artifact, then run it on OAP.

In Claude, a dashboard's queries run with the account of whoever opens it, or
whoever shared the connector. That is quick to build and hard to operate: it
stops when that person leaves, and nobody outside Claude can see it. This Claude
Code plugin turns the dashboard into an OAP agent that refreshes it on a
schedule, with a service account, for an audience that SpiceDB checks.

```text
 schedule, or a person asking
            │
            ▼
   agent ── calls one tool ──► sidecar ── fixed queries ──► BigQuery, MCP, ...
   (never sees the rows)          │        (holds the credential)
                                  ▼
                     the original page with its data,
                      shown in the OAP session view
```

The page's own code still computes every figure, in the viewer's browser. The
agent starts the refresh and reports sources that failed. A Refresh button on
the page asks the agent for new data, and the result replaces the page for
everyone.

## Use it

```bash
claude --plugin-dir examples/dashboard-export
```

Then paste the link: "Move https://claude.ai/artifact/... to our OAP cluster."
Claude needs its artifacts connector to read the dashboard, plus Node 22 or
later. It asks who the queries should run as, who should see the result and how
often it should refresh, then writes an ordinary `.oap` bundle for you to review
and install.

## What it handles

- BigQuery queries and tools on an MCP server that takes a fixed token.
- Uploaded files, as fixed copies.
- Anything else through a small `load()` function, for example GitHub releases.

## What it does not handle yet

- **Controls that change a query.** They are fixed at their default. Controls
  that filter data already on the page work.
- **Rows people save from the page**, and anything else that writes.
- **Connectors that only sign people in with OAuth**, unless the product also
  offers an API key.
- **More than one credential per dashboard.**
- **Pages over 1 MiB**, OAP's limit for one widget.

- **A schedule without Slack.** OAP runs one only for an agent with a Slack
  output channel. Without it, people can still refresh from the page.
- **A page with only the dashboard on it.** It sits below the agent's messages,
  which grow with every refresh.

It also depends on the OAP version you run. The session view must be able to
show MCP widgets. On versions that don't size a widget to its content or replace
it in place, the dashboard scrolls inside a short box and each refresh adds
another copy below the last.

## Layout

| Path                               | What                                                                  |
| ---------------------------------- | --------------------------------------------------------------------- |
| `skills/dashboard-to-oap/SKILL.md` | What Claude follows                                                   |
| `.../references/mapping.md`        | How each part maps, `decisions.json`, and troubleshooting             |
| `.../scripts/`                     | `inventory.mjs` finds the decisions, `scaffold.mjs` writes the bundle |
| `.../template/server/`             | The sidecar copied into every bundle                                  |
| `.../test/`                        | Tests over a made-up dashboard                                        |

```bash
cd examples/dashboard-export/skills/dashboard-to-oap
(cd template/server && npm ci --ignore-scripts)
node --test test/*.test.mjs
```
