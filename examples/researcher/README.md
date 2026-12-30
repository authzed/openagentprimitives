<!-- examples/researcher/README.md -->

# researcher

An agent that searches the web and reads pages, then reports what it found with
a link for every claim. It reads public GitHub repositories through GitHub's
REST API, so it can summarize a repository's recent commits, merged pull
requests and releases without a token.

It is built to be handed work by another agent. It carries the
`agentprimitives.authzed.com/delegable` label, so a front-door agent that
selects on that label (see [frontdesk](../frontdesk/)) reaches it with no roster
to edit. Its gates are as strict as a goal's own agent's, so a scheduled goal
run may delegate to it too.

## Bundle layout

| File                            | What it is                                                                                  |
| ------------------------------- | ------------------------------------------------------------------------------------------- |
| `manifests/agentclass.yaml`     | The agent: runs as itself, enforcing gates, the web search toolbox, the delegable label.    |
| `manifests/sidecartoolbox.yaml` | The web search toolbox (`web_search`, `web_fetch`), served by the `ap-websearchd` image.    |
| `manifests/spiceboxclass.yaml`  | The pod the toolbox runs in. `fetch` reads arbitrary https pages, so 443/80 egress is open. |
| `manifests/agentidentity.yaml`  | Holds the search API key for the toolbox.                                                   |

## Install questions

- **Brave Search API key** — the toolbox queries the Brave Search API. A
  free-tier key from <https://brave.com/search/api/> is enough to try it. The
  key is only handed to the toolbox's own pod, never to the agent's model or
  runner.

## Install

```bash
oap agent lint    examples/researcher
oap agent install examples/researcher --namespace default
```

Install it without `--name`. The toolbox finds its key by name
(`<toolbox>-creds`), and a prefixed install renames the toolbox but not that
lookup.

The toolbox names the first-party web search image as `ap-websearchd:dev`. On a
cluster installed with `--image-registry`, the operator runs it from that
registry (the image `oap install` already resolved and checked for it), so the
bundle needs no edit per cluster. Its pin moves only with the platform: an
`oap install` upgrade hands the operator the image's new digest, and sessions
move to it without an `oap pin update`. The first pin is whatever the tag serves
when the toolbox is first checked; after that, a different image pushed under
the same tag is drift, which pinning mode `block` refuses. On an install that
pinned no digest (local, OAP Desktop, `--no-digest-pin`), every new digest is
drift. OAP Desktop has the image baked in. A local cluster with no registry runs
the image loaded into its nodes: `oap build all` includes it, and
`oap build websearchd` builds and loads it on its own.

## Try it

researcher has no channel of its own: install [frontdesk](../frontdesk/) and ask
it a question that needs the web, or delegate to it from any agent that selects
the delegable label.

## Notes

- Search results and fetched pages are marked untrusted. The agent treats them
  as data, and the information-leakage gate decides what may be shared from
  them.
- GitHub's API is read without a token, so it is limited to 60 requests an hour
  per cluster egress IP, shared by every session. A weekly summary of one
  repository uses a handful; heavy use across many repositories can hit the
  limit, and the API then answers 403 until the hour resets.
- `fetch` caps a page to the prompt-injection classifier's window; a larger page
  is saved as an artifact and returned as an excerpt.
