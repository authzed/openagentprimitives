# Desktop VM HTML report

This separate developer-preview bundle adds one AgentClass, `desktop-vm-report`,
that attaches an HTML report composed from actual fixed VM stdout. It uses
Desktop's configured real model. The report is an assembled observation, not a
byte-identical export of `/work/result.html`; the guest file remains disposable
and the HTML renderer may sanitize the composed document.

## Prerequisites and installation

First follow the [isolated source-build runbook](../../docs/desktop-vm-execution.md#build-and-try-the-real-model-demo)
and install the unchanged [desktop-vm smoke bundle](../desktop-vm/README.md).
Its required disk and execution-manifest identities must come from the exact
final app bundle. This report bundle has no questions or secrets and installs
no VM class, toolspec or toolkit. It references the existing
`desktop-vm-smoke` class/toolspec through toolbox alias `experiment`, whose
fixed tool is `experiment_desktop-vm-smoke-report`. It does not install, adopt,
overwrite or uninstall those dependencies. Stop if report or smoke resource
names belong to an unrelated installation; do not bypass catalog checks.

Use the absolute `OAP`, `REPO` and isolated `SUPPORT_DIR` from that runbook.
After the smoke dependencies have current `Valid=True` conditions, install:

```sh
"$OAP" agent lint "$REPO/examples/desktop-vm-report"
"$OAP" --kubeconfig "$SUPPORT_DIR/kubeconfig" --context default --namespace default \
  agent install "$REPO/examples/desktop-vm-report"
kubectl --kubeconfig "$SUPPORT_DIR/kubeconfig" --context default --namespace default \
  get agentclass desktop-vm-report -o yaml
```

Require current `Valid=True` on the report AgentClass and existing smoke
AgentClass, SpiceboxClass, SpiceboxToolspec and SpiceboxToolkit. Inspect messages
and stop on invalid/pending resources. Keep the authored names; no `--name`
prefix is used. The agent inherits the configured model, the smoke agent's
10-turn/10,000-token/10-minute budget, permissive authorization and disabled
plan gate for this one fixed, credential-free command. HTML is its only artifact
renderer capability; it grants no organization-wide artifact visibility.

Artifact production needs a channel binding, wired artifact service and granted
available HTML renderer. The channel must separately support attachments.
Choose `desktop-vm-report` in Desktop browser chat to inspect the attachment
and optional view. CLI chat is also available:

```sh
"$OAP" --kubeconfig "$SUPPORT_DIR/kubeconfig" --context default --namespace default \
  agent chat desktop-vm-report
```

Ask: **Run the offline VM report once and attach its HTML report.** Then ask:
**Run the offline VM report again in a separate invocation and attach its report.**
A CLI channel without a live-view surface may still support attachments; an
unavailable view must be reported honestly. If attachments are unsupported,
the agent must report that limitation rather than claim delivery.

## Report behavior and limits

Each requested invocation obtains an actual `new_operation` ID and calls the
fixed `run` subcommand exactly once, with no silent retry. The unchanged
three-minute tool checks absent `/work/result.html`, prints `uname -s -m`,
writes public synthetic HTML and prints it. User input never becomes VM code,
a URL, repository, path or stdin. A repeated invocation should observe fresh
writable state, independently of the prior report.

The prompt requires an agent-composed report, with only a separately
identifiable stdout field or block labeled raw stdout. Tool-wrapper metadata,
exit status and artifact-path annotations belong separately; ambiguous or
missing stdout must be disclosed as unavailable or uncertain. The agent treats
stdout as data, escapes ampersands, angle brackets and quotes, and includes it
as inert `<pre>` text in a self-contained inline HTML report. It inspects
preparation errors and sanitizer warnings, awaits pending
renders within budget and attaches only a ready artifact using
`respond_to_user.attached`. It may then offer that same artifact as a view.
An offer means published; it proves neither delivery nor that the user opened
or saw it. Failed execution/rendering/delivery is reported explicitly. A visible
completion bypass is reserved for a ready artifact that genuinely cannot be
delivered, with the actual reason. `artifact-delivered` guards ready unattached
renders; it does not prove an invocation ran or any artifact was created.

The prompt favors a small factual report over unsupported methods or provenance
claims. The configured workload uses a shell and writes `/work/result.html`;
that configuration does not justify claiming no files or scripts were used.
Configured network `none` and the offline label do not measure traffic absence
or prove containment. These are prompt instructions, not enforced formatting
or a guarantee of consistent model output; local lint cannot establish that
future reports will follow them.

No secret-output capture or guest-file export is used. No repository,
credentials, Slack, GitHub, memory or trigger-status capabilities are added.
This bundle changes no VM command, image, catalog identity, networking, shared
resource or default.

## Validation and later acceptance

Local folder/archive lint, inspect and package check bundle structure only.
They do not render HTML, run a model or VM, establish runtime class validity,
verify dependency/catalog readiness, or demonstrate browser delivery. There is
no `oap agent render` command. A later isolated live acceptance must retain the
real configured-model session, one successful fixed ToolCall per requested
invocation and its stdout, ready HTML artifact/revision IDs (including any
await result), successful `respond_to_user` attachment and delivery record,
and any offer result. In browser chat, actually open the attachment/view and
inspect the report. Repeat separately to observe fresh state and independent
delivery. Agent prose alone is not acceptance evidence.

Follow the existing [stop and recovery runbook](../../docs/desktop-vm-execution.md#stop-and-recovery).
Keep invocation/session ownership and native lifecycle evidence through cleanup.
CLI success, transport failure, stdout or rendering do not establish
`HostConfirmed` cleanup; preserve journals, records and disks when uncertain.
Do not reset to manufacture passing conditions. Native startup-only success
does not qualify egress, and full containment, network, and lifecycle acceptance
remains incomplete. This demo stays synthetic and isolated; sensitive workloads
and hostile or real repository workloads remain outside its scope.
