# How a Claude dashboard maps to OAP

| In Claude                            | On OAP                                                                          |
| ------------------------------------ | ------------------------------------------------------------------------------- |
| Page files, `dash.calc`, `dash.draw` | `server/page/`, run in the viewer's browser by `dash-runtime.js`                |
| A dataset's stored call              | One entry in `server/dashboard.json`, run by the sidecar                        |
| Connector sign-in                    | An `AgentIdentity` credential, given to the sidecar only                        |
| Who the artifact is shared with      | `authz.session.interactPermission` on the `AgentClass`                          |
| Queries run when the page opens      | A `bento` channel on a schedule, the page's Refresh button, or asking the agent |
| `{{name}}` filters in a query        | Fixed at their default when scaffolded                                          |
| `dash.params` the page filters by    | Work as before                                                                  |
| Rows saved from the page             | Nothing. Leave out, or ship a fixed copy                                        |

## decisions.json

```json
{
  "name": "signups",
  "title": "Widget signups",
  "audience": "group:growth#member",
  "owner": "group:growth-leads#member",
  "schedule": "TZ=America/New_York 0 7 * * *",
  "connectors": {
    "BigQuery": {
      "adapter": "bigquery",
      "project": "demo-project",
      "location": "US",
      "maxBytesBilled": 5000000000,
      "credential": {
        "provider": "google-service-account",
        "env": "GOOGLE_SERVICE_ACCOUNT_KEY"
      }
    }
  },
  "sources": {
    "targets": { "adapter": "snapshot", "file": "targets.csv" },
    "notes": { "adapter": "drop" }
  }
}
```

`connectors` decides for every dataset of that connector; `sources` decides for
one dataset and wins. `title`, `image` (default `<name>-sidecar:dev`) and
`maxPageBytes` (default 5,000,000, just under OAP's 5 MiB widget limit; use
1,000,000 on older versions) are optional. Paths are relative to the export
folder, and files named that way must be in it. Only `sqlFile` and a module's
`file` can be a full path to somewhere else.

## Adapters

| Adapter    | Needs                                                                                                         | Does                                                                          |
| ---------- | ------------------------------------------------------------------------------------------------------------- | ----------------------------------------------------------------------------- |
| `bigquery` | `project` (pays), `maxBytesBilled` (most one run may scan), usually `location`; optional `maxRows`, `sqlFile` | Dry-runs the stored SQL, refuses anything but one `SELECT`, then runs it      |
| `mcp`      | `url`; optional `tool`                                                                                        | Makes the stored call on an MCP server, with the credential as a bearer token |
| `snapshot` | `file`; optional `format`: `csv`, `tsv`, `json`, `text`                                                       | Ships a fixed copy. It never updates                                          |
| `module`   | `file` exporting `async load({ fetch, env })`; `hosts` it calls                                               | Returns rows you fetch in code: paging, public APIs                           |
| `drop`     |                                                                                                               | Leaves the source out. Remove what drew it from the page too                  |

`bigquery`, `mcp` and `module` also take `credential: {provider, env}`.
`provider` is a file name in OAP's `providers/` folder; use `api-key` for a
service that has none. A module reads its key from `env[<env>]`.

`owner` is who can approve what the agent asks for. Keep it smaller than
`audience`, who can open the dashboard.

`output` is `browser` (the default), which means the result is only read on the
page, or `slack`, which also posts a line about each refresh to a Slack channel.

`schedule` is a cron line. Start it with `TZ=<zone>` so that daylight saving
doesn't move it.

**One credential per dashboard.** With two sources that need one, ask which can
be public, a fixed copy or left out. Putting both keys in one secret works with
a `module`, but ties them together: whoever replaces one must store both again.
That is the owner's choice.

**Connectors such as HubSpot** sign people in with OAuth. Their MCP servers may
not accept a fixed token, and OAP does not renew a sidecar's token while a
session runs. Ask whether the product offers a key for its REST API, and use a
`module`. Return only the fields the page uses, under the names it uses.

A module, for a list that a public API returns in pages:

```js
export async function load({ fetch }) {
  const rows = [];
  for (let page = 1; page <= 20; page++) {
    const res = await fetch(
      `https://api.github.com/repos/authzed/spicedb/releases?per_page=100&page=${page}`,
      { headers: { "user-agent": "dashboard-sidecar" } },
    );
    if (!res.ok) throw new Error(`GitHub answered ${res.status}`);
    const batch = await res.json();
    rows.push(
      ...batch.map((r) => ({
        version: r.tag_name,
        date: r.published_at?.slice(0, 10),
      })),
    );
    if (batch.length < 100) return rows;
  }
  return { data: rows, truncated: true };
}
```

A module's rows are final: the page skips any `dash.loader` for that dataset, so
the module must do that loader's work. Throw when a list is cut short, or return
`truncated: true`. A partial count is a wrong count.

## Keeping a control that used to change the query

Write the query without the filter, returning the column it filtered by, and set
it as `sqlFile`. Then filter in the page, in front of the existing calculation:

```sql
SELECT day, team, opened FROM `demo-project.support.tickets_daily` ORDER BY day
```

```js
// New: does what WHERE team = '{{team}}' did.
dash.calc("tickets_shown", {
  inputs: ["tickets"],
  fn: (rows) => rows.filter((r) => r.team === dash.params().team),
});
// Was inputs: ["tickets"]. The formula is unchanged.
dash.calc("opened", {
  inputs: ["tickets_shown"],
  fn: (rows) => d3.sum(rows, (r) => r.opened),
});
```

Point every calculation and chart that used the old dataset at the new one.
Without this, each choice shows the same total and nothing reports an error.

## What the page gets

Available: `d3`, `dash.data`, `calc`, `draw`, `onData`, `loader`, `params`,
`setParams`, `resetParams`, `colors`, and the theme's CSS variables.

Scripts and stylesheets must be in `page/`, under the file name the page uses.
`d3` version 7 is the exception: the export supplies it, whatever address its
tag has. Module scripts, `import()` and scripts that need a compiler don't run.
Without a script the page asks for, no page is built, because its figures would
stay blank with no error.

Not available: `claude.use(...)`, a loader's `call()`, `read.governed`,
`read.sheet`, images at `/_blob/`, and any request from the page itself.
`dash.setLink` does nothing. `dash.refresh` works only from a click, like the
Refresh button. Setting a filter that was part of a query is refused, with a
notice on the page: remove that control, or keep it as shown above.

The page shows a notice at the top when a source failed or was cut short,
because a chart with no rows can look like a real zero. An `mcp` answer or a
JSON copy counts as cut short when it says so itself, with a next page or
cursor, for example. A list that silently stops at its limit can't be detected:
compare its count with the original, and use a `module` to read every page. Use
one too when the page wants only the first rows, so that it carries no notice.

Viewers can read every row and column sent to the page, drawn or not. Drop what
they shouldn't see in the query, not in the page.

## The Refresh button

Every exported page has one at the top, beside the time its data loaded. A click
asks the agent, which runs the queries and replaces the page for everyone. It
takes one short agent turn, and longer when the session has been idle and its
pods must start. Filters return to their defaults on the new page.

Anyone who can open the dashboard can press it. Runs that overlap share one set
of queries, and a complete page under a minute old is reused. To refuse clicks,
remove `mcp_ui_action` from `capabilities.session_views.interactions` and the
button from `server/page.mjs`.

If the original page has a refresh control of its own, keep one of the two. The
button needs no `AgentUI` and no `mcpUiAppTools`. Those let a page call a
sidecar directly, which fails while the session is asleep.

## When a run goes wrong

| Seen                                                 | Cause                                                                                                                                                     |
| ---------------------------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------- |
| "stateImpact requires a check"                       | The tool's permission was changed to `readonly`. It must be `stateless`                                                                                   |
| `OutputBindingUnresolvable`                          | The output channel is missing, or this OAP can't use a `browser` one for a schedule. Create it, or set `output` to `slack`                                |
| "ownerless input requires spec.owner"                | The schedule has no owner. Apply `schedule.yaml`                                                                                                          |
| "expected line break, got: meta"                     | The blank line in the schedule's mapping was removed                                                                                                      |
| 401 on the dashboard's page                          | Signed out, on an OAP that doesn't send people to sign in. Sign in at `/sessions`, then open the link again                                               |
| First run after deleting the session does nothing    | An older OAP resumes the old conversation. The next run works                                                                                             |
| Session won't start, missing credential              | The credential must be named `<SidecarToolbox name>-creds`                                                                                                |
| `MissingStarterSubject`                              | `identityMode` was changed to `userPassthrough`. A schedule has no user                                                                                   |
| "over this cluster's … byte limit"                   | Too many rows. Aggregate in SQL, or select fewer columns                                                                                                  |
| "needs code this export can't run"                   | A script is missing from `server/page/`, or is a module. Add it, rewrite it, or remove its tag, then rebuild the image                                    |
| "must be a single SELECT"                            | The stored SQL is a script. Rewrite it as one query                                                                                                       |
| "bytes billed" error                                 | The query scans more than `maxBytesBilled`. Check why before raising it                                                                                   |
| "did not finish within 240 seconds"                  | The query is slow, or BigQuery had no free slots. Aggregate or filter more in SQL                                                                         |
| The dashboard sits in the conversation, not above it | The SidecarToolbox lacks `mcpUiWidgets.leadPage: true`                                                                                                    |
| Install fails on `mcpUiWidgets`                      | This OAP is too old for it. Remove those two lines from `manifests/sidecartoolbox.yaml`                                                                   |
| Refresh says it can't ask                            | The page was opened outside the session view                                                                                                              |
| A click or a typed message is refused                | `session_views.interactions` lacks `mcp_ui_action` or `user_message`                                                                                      |
| Link stops working or changes                        | The session was deleted: the next run starts one with a new link. Or the schedule's mapping lacks the fixed `routing_key`, or the class archives sessions |
| Budget exhausted after months                        | Budgets add up over the session's life. Raise `spec.budget`                                                                                               |
