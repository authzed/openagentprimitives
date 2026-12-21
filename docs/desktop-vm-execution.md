# Disposable Desktop execution VMs

This opt-in Apple Silicon backend creates a fresh offline VM for each
invocation. Native end-to-end acceptance remains pending; preparation and
portable tests alone are not a containment or release qualification.

The trusted persistent Desktop cluster uses its own network interface and the
fixed authenticated control relay on VSOCK port 5053. An experiment receives
only its private port 5052 execution protocol, with no NIC, host share, SSH
access, control-plane credential, saved state, or reused writable disk.
Regular-file transfer is rooted at a real `/work` directory; controller-produced
absolute `/work/...` paths are translated into relative protocol paths.

## Native binding regression check

Before rebuilding the Desktop host or execution worker, run the focused, VM-free
descriptor ownership check on macOS with cgo and cached dependencies:

```sh
GOPROXY=off GOTOOLCHAIN=local mage desktop:bindingTest
```

The target runs only the tagged `TestFDRegression` cases in the local
[`vz` v3.7.1 source copy](../third_party/vz/OAP_PATCH.md). Both host and worker
builds use this module replacement. It creates no VM and does not rebuild, sign,
launch, or change prepared Desktop artifacts. The full upstream native suite
includes VM/network tests and is separate from this check. Native end-to-end
acceptance remains pending.

## Trusted preparation

Run `mage desktop:executionPrepare` explicitly to fetch the pinned public
inputs. The canonical input policy is
`pkg/platform/desktopvm/execution-images.lock.json`. Preparation uses a fresh
Docker configuration; credentials must never enter the execution image.
`mage desktop:executionRootfs` builds offline using the prepared userspace
builder, without privileged containers or host device mounts. Then explicitly
run `mage desktop:executionWorker` to rebuild, sign, and verify the current
worker.

App packaging consumes the prepared bundle only with
`OAP_DESKTOP_EXECUTION_IMAGE=1 mage desktop:all`. Startup checks the manifest schema,
input provenance, offline image identities, sanitation evidence, and supported
profile, then hashes the actual disk and worker and verifies the worker signature.
The manifest is trusted host installation input, never a ToolCall/RPC argument.
For an administrator-prepared bundle, set
`OAP_DESKTOP_EXECUTION_RESOURCES_DIR=/absolute/path/to/prepared-output` alongside
`OAP_DESKTOP_EXECUTION_IMAGE=1`. The bundle directory must contain
`execution.raw`, `execution.manifest.json`, `apvmworker`, and, when the manifest
pins a policy, `execution.policy.json`. Packaging verifies every declared digest
and copies the policy into the app. The resource directory is installation input;
AgentClasses and ToolCalls cannot select it.
Raw disk builds are not bit reproducible. Obtain the identities of the prepared
bundle rather than copying a development hash:

```sh
shasum -a 256 build/desktop/out/oap.app/Contents/Resources/execution/execution.manifest.json
python3 -c 'import json; m=json.load(open("build/desktop/out/oap.app/Contents/Resources/execution/execution.manifest.json")); print("sha256:"+m["sha256"])'
```

Use the disk identity as the class image and the manifest digest in backend
configuration with profile `offline-kind-v1`. Existing installations pin the
exact manifest and effective limits; replacing a bundle does not silently
reauthorize it. Use a fresh isolated installation for a newly reviewed bundle.

## Build and try the real-model demo

The [Desktop VM smoke agent](../examples/desktop-vm/README.md) is an installable
synthetic developer preview. It inherits Desktop's real configured model and
selects the VM only for its dedicated fixed-command bundle. Building and trying
this agent is separate from full native containment/release qualification;
neither a normal build nor a live agent run is claimed by these instructions.

Use an Apple Silicon Mac with the prerequisites in the
[Desktop installation guide](../site/content/docs/install-desktop.mdx). From
this implementation's source checkout, build in this order:

```sh
mage desktop:executionPrepare
mage desktop:executionRootfs
mage desktop:executionWorker
OAP_DESKTOP_EXECUTION_IMAGE=1 mage desktop:all
```

Preparation fetches pinned public inputs. The execution rootfs builds offline;
Go dependencies and the local toolchain must already be available
(`GOPROXY=off`, `GOTOOLCHAIN=local`). Worker refresh updates the signed helper and
manifest, so obtain identities only from the final packaged manifest afterward.
A current normal app build supplies the current control plane, operator, runner
and CRDs; refreshing just the host binary/worker beside an old control rootfs is
insufficient. The separate acceptance-headless image is a fixture substrate,
not the normal agent environment. Do not use it or copy its installation state.

The trusted control VM reserves 4 vCPU/4 GiB RAM for ordinary Desktop and
4 vCPU/8 GiB RAM when execution is enabled. The default execution guest adds
2 vCPU/3 GiB RAM; an administrator-prepared profile can reserve more under its
pinned manifest and policy. The control rootfs defaults to 20G and the default
guest writable disk to 12 GiB. Build inputs, caches, packaging copies and private installation disks
need additional space. App disk staging prefers independent APFS clones and
atomically replaces prior read-only images, with a copy fallback bounded by the
source size elsewhere. Runtime cloning does not establish a small disk footprint
for the full build. Check available host RAM and disk before this local trial.

Launch the signed app executable directly with explicit flags, using a fresh,
private, absolute support directory distinct from persistent Desktop. Keep this
terminal/process alive through the stop command. In a shell at the repository:

```sh
REPO="$(pwd -P)"
OAP="$REPO/build/desktop/out/oap.app/Contents/MacOS/oap"
RESOURCES_DIR="$REPO/build/desktop/out/oap.app/Contents/Resources"
SUPPORT_DIR="$(mktemp -d /private/tmp/oap-desktop-vm-demo.XXXXXX)"
chmod 700 "$SUPPORT_DIR"
printf 'Use this support directory in the second terminal: %s\n' "$SUPPORT_DIR"
"$OAP" desktop --execution-vm \
  --support-dir "$SUPPORT_DIR" --resources-dir "$RESOURCES_DIR"
```

Finder's ordinary launch does not supply this opt-in or isolated support.
Complete normal Desktop setup with a real supported model and dashboard
password; model credentials remain outside the execution guest. In a second
terminal, set `REPO`, `OAP`, `RESOURCES_DIR` to those same absolute paths and
`SUPPORT_DIR` to the exact directory printed above (do not create another one).
Follow the example README to derive the two catalog identities, install using
`agent install --values` or `--set`, inspect readiness and chat. Every
install/chat/cluster read explicitly scopes `--kubeconfig` to
`"$SUPPORT_DIR/kubeconfig"`; no ambient context change is needed. No tokens
belong in command lines. Keep this first trial limited to public synthetic data,
with no production secrets or hostile repositories.

## Limits and configuration

The currently implemented profile fixes 2 vCPUs, 3 GiB RAM, 12 GiB writable
disk, and a 600-second absolute lifetime including queue and boot. Admission
allows one active VM and one queued attempt. Stdin is bounded to 256 KiB,
captured output to 2 MiB, transferred files to 64 MiB aggregate and per file,
and file count to 256. These are configured ceilings, not measured workload
capacity. Larger inputs must be baked into reviewed images or chunked within the
protocol and aggregate limits. ToolCalls and invocation classes may not bring
credentials, mounts, networking, or unapproved profiles into guests.

Use
`oap desktop --execution-vm --support-dir /absolute/private/support --resources-dir /absolute/private/resources`
with prepared trusted resources. The support directory must be distinct from the
user's persistent Desktop. The isolated installation persists its own MAC and
stages its own kubeconfig; it does not select or rewrite the user's current
context.

## Stop and recovery

A SessionHold, authority withdrawal, local stop, or execution lease lapse
permanently revokes an attempt. Releasing a hold never resumes that guest.
Renewals occur every 2 seconds with at most 10 seconds authorization remaining;
physical termination has a further 5-second allowance. The native acceptance
suite must measure that bound before it can be advertised as validated.

`oap desktop execution stop --support-dir /absolute/private/support`, run while
the owning Desktop process is still alive, closes admission and terminates owned
computations even when cluster access is lost. `reset` requires positively
confirmed destruction/cleanup and a fresh check of still-pinned authority; it
rotates the transport epoch and never resumes old attempts. It cannot repair
deleted credentials or silently accept a new catalog.

After local stop, the bridge permits only cleanup reporting for existing owned
attempts. Controller cleanup stays pending until the host positively confirms
physical destruction and storage cleanup. Do not infer `HostConfirmed` cleanup
from transport errors, CLI success, or guest output, and do not use reset to
hide missing evidence.

Host-observed revocation, physical termination, and storage cleanup have
separate timestamps. Cleanup uncertainty closes admission. Restart recovery
clears a record's historical cleanup error only after owned reaping and cleanup
both succeed; it does not reset installation-wide latches. Preserve journals,
disks, and ownership evidence if termination is uncertain. Do not kill by bare
PID or remove uncertain directories. An empty process scan while startup may
still be in flight is not proof that a VM is gone.

Real host sleep/wake testing requires explicit coordination. No automatic test
may put the user's Mac to sleep or reboot it.
