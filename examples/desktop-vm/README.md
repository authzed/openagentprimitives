# Desktop VM synthetic smoke agent

This opt-in developer preview uses Desktop's configured real model to call one
fixed offline tool in a fresh VM. Follow the
[source build and isolated setup runbook](../../docs/desktop-vm-execution.md#build-and-try-the-real-model-demo)
first. No native build or live agent success is established by this example.

The agent inherits the configured model; normal Desktop setup supplies its
credentials outside the guest. This bundle contains no credentials, authored
Channel, repository source, provider override, mounts, overlays or warm pool.
Only its dedicated `desktop-vm-smoke` class selects Invocation + `desktop-vm`
with `offline-kind-v1`: 2 CPU, 3 GiB RAM, 12 GiB writable disk, network `none`.
It changes no shared class or default. All resource and toolkit names are
specific to this demo. Stop if these names already belong to another install; do
not adopt or overwrite unrelated objects.

From the source repository, after isolated Desktop setup, use the absolute
`OAP`, `SUPPORT_DIR`, `RESOURCES_DIR` and `REPO` variables from the runbook.
Read identities from the **final app bundle**, after worker refresh and app
packaging. This creates a values file containing only public catalog identities:

```sh
python3 - "$RESOURCES_DIR/execution/execution.manifest.json" \
  "$SUPPORT_DIR/vm-demo-values.yaml" <<'PY'
import hashlib, json, pathlib, re, sys
manifest = pathlib.Path(sys.argv[1]).read_bytes()
image = json.loads(manifest)["sha256"]
if not isinstance(image, str) or not re.fullmatch(r"[a-f0-9]{64}", image):
    raise SystemExit("invalid catalog disk SHA256")
values = {"executionImage": "sha256:" + image,
          "executionManifestSHA256": hashlib.sha256(manifest).hexdigest()}
# JSON is valid YAML; no arbitrary shell text is evaluated.
pathlib.Path(sys.argv[2]).write_text(json.dumps(values, indent=2) + "\n")
print(json.dumps(values, indent=2))
PY
"$OAP" agent lint "$REPO/examples/desktop-vm"
"$OAP" --kubeconfig "$SUPPORT_DIR/kubeconfig" --namespace default \
  agent install "$REPO/examples/desktop-vm" \
  --values "$SUPPORT_DIR/vm-demo-values.yaml"
```

Alternatively supply the two printed, non-secret strings using supported
question flags in place of `--values`:

```sh
"$OAP" --kubeconfig "$SUPPORT_DIR/kubeconfig" --namespace default \
  agent install "$REPO/examples/desktop-vm" \
  --set "executionImage=sha256:<disk digest from the final manifest>" \
  --set "executionManifestSHA256=<digest of that exact manifest file>"
```

Replace the angle-bracket placeholders; do not run both installation variants.
Both questions are required strings without defaults. They bind `spec.image` and
`spec.sandbox.config.manifestSHA256` on the dedicated SpiceboxClass. Malformed
answers fail question validation. Well-formed but mismatched catalog identities
fail VM admission; install/lint alone does not attest catalog equality. The
authored sentinels are deliberately invalid: direct apply is not this
installation flow. Do not put the raw disk identity in `requires.images`, which
is for OCI container images.

Inspect readiness before starting chat (these commands do not change context):

```sh
kubectl --kubeconfig "$SUPPORT_DIR/kubeconfig" --namespace default \
  get agentclass desktop-vm-smoke -o yaml
kubectl --kubeconfig "$SUPPORT_DIR/kubeconfig" \
  get spiceboxclass desktop-vm-smoke -o yaml
kubectl --kubeconfig "$SUPPORT_DIR/kubeconfig" \
  get spiceboxtoolspec desktop-vm-smoke -o yaml
kubectl --kubeconfig "$SUPPORT_DIR/kubeconfig" \
  get spiceboxtoolkit desktop-vm-smoke-report -o yaml
"$OAP" --kubeconfig "$SUPPORT_DIR/kubeconfig" --namespace default \
  agent chat desktop-vm-smoke
```

Require current `Valid=True` conditions on the agent, class, toolspec and
toolkit; inspect condition messages and stop on invalid/pending resources. No
`--name` prefix is used above, so the authored names are retained. CLI chat
creates its normal local channel; the new agent is also selectable in Desktop
browser chat.

Ask: **Run the offline VM demo once and report its observed output.** Then ask:
**Run the offline VM demo again in a separate call and report its output.** The
agent should call `experiment_desktop-vm-smoke-report` with subcommand `run`
each time. The synchronous run subcommand allows 3 minutes per call, including
cold boot, within the 600-second VM ceiling and 10-minute agent budget. The
fixed shell policy checks that `/work/result.html` does not exist, prints the
guest platform with `uname -s -m`, writes a small synthetic HTML file, and
prints it. No model argument is interpolated into shell text. A second
invocation must start with fresh writable state; its earlier report must not
survive. The existence check is a smoke signal, not proof of containment.

Observe actual tool output and ToolCall results; agent prose alone is not proof
of execution. To inspect records without an ambient context:

```sh
kubectl --kubeconfig "$SUPPORT_DIR/kubeconfig" --namespace default \
  get toolcalls -o yaml
```

This first smoke returns stdout only. The HTML file stays in the disposable
guest; artifact capture/delivery, arbitrary code and repository tools are
outside this demo. Permissive tool authorization and disabled plan gating are
explicit choices for this single fixed, credential-free command, not guidance
for tools with credentials or broader effects.

While the owning Desktop process is still alive, stop execution from another
terminal with the same absolute paths:

```sh
"$OAP" desktop execution stop --support-dir "$SUPPORT_DIR"
```

Local stop closes admission and requests owned computation termination and
cleanup. Controller cleanup reporting may remain pending because stop also
withdraws the bridge route/trust; a transport failure or completed CLI request
is not proof of `HostConfirmed` cleanup. Preserve ownership records, journals
and disks if cleanup is uncertain. Do not reset merely to make conditions pass
or authorize another call. Full native lifecycle/containment acceptance remains
incomplete. Keep this trial synthetic and isolated; production secrets and
hostile repositories are not appropriate yet.
