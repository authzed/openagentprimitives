# Working on the dashboard-export plugin

The plugin writes OAP manifests and an MCP server, and it depends on OAP
contracts that nothing checks across the two sides. Its tests
(`skills/dashboard-to-oap/test/export.test.mjs`) fake OAP and hardcode the same
strings the plugin emits. They run only when this directory changes
(`.github/workflows/dashboard-export.yaml`). So a change on either side can pass
every test and still break a real install.

**When you change the plugin, or the OAP code behind one of these contracts,
check that both sides still agree.** Read the OAP code named below, not just the
plugin's tests.

| Contract                                                                                                     | Plugin                                                                            | OAP                                                                                                                                            |
| ------------------------------------------------------------------------------------------------------------ | --------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------- |
| A widget opts in to replacing the earlier page with `"agentprimitives.authzed.com/replace": true` in `_meta` | `template/server/server.mjs`                                                      | `metaReplaceKey` in `pkg/agent/runner/loop_uiresource.go`                                                                                      |
| A click in the widget is the `mcp_ui_action` session-view interaction                                        | `scripts/scaffold.mjs` (the AgentClass's `interactions`), `references/mapping.md` | `pkg/channels/interact/mcp_ui_action.go`                                                                                                       |
| A sidecar's credential is the AgentIdentity named `<SidecarToolbox name>-creds`                              | `scripts/scaffold.mjs`, `references/mapping.md`                                   | `credName` in `pkg/controllers/agentsession/controller.go` and `credential_grants.go`; `pkg/platform/identity/authkind/sidecartoolbox/kind.go` |
| `mcpUiWidgets` (with `leadPage`) on the SidecarToolbox                                                       | `scripts/scaffold.mjs`, `references/mapping.md`                                   | `pkg/apis/v1alpha1/sidecartoolbox_types.go`                                                                                                    |
| A widget page is at most 5 MiB                                                                               | `maxPageBytes` in `references/mapping.md`; `README.md`                            | `MaxWidgetBytes` in `pkg/channels/channelassets/limits.go`                                                                                     |

To check a change end to end, scaffold a bundle from the test fixture and run it
through OAP's own validation, built from the same tree:

```bash
cd examples/dashboard-export/skills/dashboard-to-oap
node --test test/*.test.mjs
# decisions.json: the object `decisions()` returns in test/export.test.mjs
node scripts/scaffold.mjs test/fixture "$TMP/decisions.json" "$TMP/bundle"
go run ../../../../cmd/oap agent lint "$TMP/bundle"
```

Lint checks the manifests' shape, not runtime behavior such as the `_meta` key.
For those, read the OAP code in the table.

If you add a dependency on another OAP contract, add a row here. If an OAP
change renames or removes one of these, update the plugin, its tests and
`references/mapping.md` in the same change.

Tests in `pkg/`, `internal/` and `cmd/` must not reference this directory: see
"Tests MUST NOT reference `examples/`" in the root `AGENTS.md`.
