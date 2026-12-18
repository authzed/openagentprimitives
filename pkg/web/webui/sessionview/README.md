# `pkg/web/webui/sessionview`

The `webui` plug-in (`"session-view"`) serving a **session-scoped** (not
artifact-scoped) shared live view: a read-only mirror of a session's
conversation for a subject who can interact with it but was not the session's
originating channel. It also hosts **MCP-UI widgets** on the sandbox origin.

The session is named entirely in the path, so there is no signed link parameter
to verify. There is no send path here — that is [`interact`](../interact)'s job.

## Routes

| Route                                                 | Origin      | Auth                                                  |
| ----------------------------------------------------- | ----------- | ----------------------------------------------------- |
| `GET /session-view/{ns}/{name}`                       | trusted     | `AuthLoginIfNecessary` (frames the sandbox)           |
| `GET /session-view/{ns}/{name}/live`                  | trusted     | `AuthAuthenticated` (websocket)                       |
| `GET /mcpui-content`, `/mcpui-host`, `/mcpui-host.js` | **sandbox** | `AuthNone` — the content token _is_ the authorization |

## Authorization

**`agentsession#interact` is the only gate this page uses**, checked on the
shell build and again inline before the websocket upgrade. Both fail closed to
500 on a check error, 403 on a denial.

**Never `CheckArtifactView` / `CheckView`.** Those are a strict superset
(`parent->interact + platform->view_audit`) that would admit platform admins
into a session-scoped view as if they were a participant in it.

## Widget hosting is the inverse of artifact hosting

Read this next to [`artifactview`](../artifactview), because the sandbox posture
is deliberately **opposite**:

|             | Artifact content                           | MCP-UI widget                                   |
| ----------- | ------------------------------------------ | ----------------------------------------------- |
| Inner frame | `sandbox="allow-same-origin"` — no scripts | `sandbox="allow-scripts"` — no same-origin      |
| Effect      | The bytes cannot execute                   | The bytes execute in a **unique opaque origin** |

Widgets are interactive, so their script must run; safety comes from the opaque
origin plus CSP instead of from script-disabling.

**Widget bytes are served verbatim** — no sanitize, no transform, no ref
rewriting. Safety comes entirely from the sandbox framing plus the response's
own CSP, _never_ from transforming the bytes. This is also why `script-src`
includes `'unsafe-inline'`: the markup is never nonced, so a nonce-based policy
would simply block it.

Two subtleties that are easy to break:

- The widget CSP is `frame-ancestors 'self' <shellOrigin>` — **both** are
  required, because CSP3 checks _every_ ancestor, and the chain is two deep
  (shell → host → content).
- `/mcpui-host`'s CSP is load-bearing because a `srcDoc` child with no CSP of
  its own **inherits its creator's**, so that header becomes the widget's
  effective policy.

The `@mcp-ui/client` library's `"src"` render mode unconditionally adds
`allow-same-origin` and is **never used** — the code forces the `srcDoc` path,
and a test asserts it.

## A widget can be updated in place

By default every widget a tool returns is shown alongside the earlier ones. A
server that returns a newer version of the same thing, such as a dashboard
rebuilt each day, sets this on the resource:

```json
{ "_meta": { "agentprimitives.authzed.com/replace": true } }
```

The next widget from the same server with the same `ui://` address then takes
the earlier one's place, on the next load and on pages already open. The flag is
needed because servers commonly return one constant address for unrelated
results. The operator deletes the replaced render a few minutes later.

Live offers are not replayed, so each snapshot on the websocket also carries the
current widgets. That is how a page learns of a replacement made before its
socket opened or while it was down. The handler subscribes before it reads them,
so nothing falls in between.

A refresh button works the same way. When a widget calls one of its own
read-only tools and the result is a `ui://` page with this flag, that page
replaces the widget for everyone viewing the session. It only updates a widget
already shown.

The first refresh is saved at once. The next save of the same widget starts at
least five seconds after that one ends, and saves the page requested last, so a
quick second click shows up a few seconds late and the pages in between are
skipped. This limit is always on. It covers saving, not the tool calls
themselves: those have their own limit, `mcpUiAppTools.maxCallsPerMin`, which is
120 a minute when the server does not set it.

## A widget can ask for the height it needs

A widget frame is 480px tall until the widget reports its content height with
the mcp-ui standard message `{ type: "ui-size-change", payload: { height } }`.
The frame then grows to fit, between 480px and 20000px, and widens up to 1200px.
The number is untrusted: the host relays it only from its own inner frame, and
the shell clamps it and applies it to the sending widget alone.

## A dashboard comes before the conversation

A widget that is updated in place can lead the page, if the operator allows it
on the server's `MCPServer` or `SidecarToolbox`:

```yaml
spec:
  mcpUiWidgets:
    leadPage: true
```

Both halves are needed. The replace flag above comes from the server, which may
belong to a third party, so on its own it only lets the server update its own
widget in the conversation. It cannot push the conversation out of sight.

Such a widget carries `leadPage` both in the page's bootstrap and in the live
offer. The conversation then sits in a panel between the dashboard and the
message box, closed when the page loads. Other widgets stay in the conversation,
and a session with no dashboard has the plain layout.

The bar that opens the panel always says what the session is doing: a running
turn, a lost connection, an error, or a wait for a person. An unanswered
question is shown in full above the message box. The wait comes from
`turn_activity` while the page is open, and from `Deps.WaitingCause` in each
snapshot, because live events are not replayed.

Keep both layouts on the same elements: an iframe reloads if it moves in the
document.

## Content tokens are minted server-side

The browser holds no signing key, so widget host URLs are minted at relay time.
A mint failure degrades to an **empty** host URL, which the client skips — never
a fabricated one.

## Files

| File             | What it holds                                                   |
| ---------------- | --------------------------------------------------------------- |
| `sessionview.go` | Plug-in skeleton and routes                                     |
| `deps.go`        | `Deps`, plus `WidgetRef` / `WidgetCSPMeta` / `WidgetMeta`       |
| `page.go`        | The shell build, sandbox origin resolution, active-widget props |
| `live.go`        | The websocket mirror                                            |
| `widgets.go`     | Sandbox-origin MCP-UI serving and its CSP construction          |

`widgets.go` builds its CSP by hand with `webui.SanitizeCSPSourceToken` rather
than through [`cspassets`](../cspassets), because a legitimate widget domain may
be a wildcard like `https://*.cdn.example.com` that origin reconstruction would
mangle.
