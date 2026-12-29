# Cluster VM execution path

Status: **resource and transport spike only**. The `clustervm.BuildVMI` package
and console adapter are not registered as a sandbox kind and cannot execute a
ToolCall. The existing `desktop-vm` example remains the runnable local VM demo.
Do not select this resource builder as an execution backend or apply its output
to a cluster until the lifecycle and containment gates below are implemented and
tested.

## Provider boundary

The existing invocation contract already describes recovery, grant renewal,
revocation, teardown, bounded file transfer and execution. A cluster provider
should implement that contract behind a new, opt-in sandbox kind. The operator
must not fall back to a pod sandbox if the provider is unavailable. Substrate or
another VM substrate can implement the same contract later.

For a KubeVirt provider, one fresh `VirtualMachineInstance` represents one
attempt. The VMI name derives from the complete frozen execution scope. Its root
comes from a digest-pinned `containerDisk`; the guest has no network interface,
cloud-init, PVC, host disk, shared volume or warm state. The
[KubeVirt network guide](https://kubevirt.io/user-guide/network/interfaces_and_networks/)
documents `autoattachPodInterface: false` for a VM without network connectivity,
and its [disk guide](https://kubevirt.io/user-guide/storage/disks_and_volumes/)
describes the ephemeral `containerDisk` source. The resource builder rejects
mutable images and resource requests outside its hard bounds. The provider must
compare the admitted VMI's effective spec to the approved template before using
it; a mutating webhook or preset must not silently add a guest NIC, another
volume or behavior-changing metadata. These checks establish only the resource
shape. They do not prove runtime containment.

The KubeVirt host-side launcher needs image-pull access and Kubernetes API
access even though the guest has no NIC. Deployment must confine that egress at
both the cluster network layer and the cloud/node layer, with a named, tested
allowlist for the required endpoints. The guest image is a separate OCI artifact
from Desktop's raw disk and needs its own architecture-specific build,
provenance and pinning process. No source repositories, user tokens or model
credentials belong in the guest or VMI manifest.

## Required implementation before enabling the kind

1. Run a broker and an **independent supervisor** in the cluster. The supervisor
   verifies short-lived execution grants and has its own ability to stop VMIs.
   Loss of the broker, operator, signing authority or supervisor must fence
   execution. A lease timeout may bound computation, but it does not itself
   prove physical termination.
2. Persist attempt ownership and a terminal revoke/teardown latch before
   provisioning. Recovery after a lost response must return the same attempt;
   changed owner, policy or image must fail. A late create must not revive a
   tombstoned attempt.
3. Expose the existing bounded guest protocol over a KubeVirt serial console
   that requires no guest NIC or extra VSOCK device. The image must start the
   guest agent on that channel without a login shell. The host must treat a lost
   exec response as indeterminate and never replay it automatically. KubeVirt's
   [console access](https://kubevirt.io/user-guide/user_workloads/accessing_virtual_machines/)
   is the candidate transport. The guest agent has an opt-in raw serial mode;
   the image must reserve that device exclusively and keep boot messages and
   getty off it. The host console adapter uses Kubernetes authentication and the
   `plain.kubevirt.io` subprotocol. Their integration and guest startup still
   require a native test.
4. Stop the VMI independently of guest cooperation. Report termination only
   after the provider has positively observed that the physical VM is gone;
   report cleanup only after private resources are deleted. API deletion intent
   alone is insufficient, especially across node loss or API outages.
5. Add opt-in operator configuration, scoped RBAC, manifests and an example
   agent. Validate the KubeVirt CRD, node virtualization capability, container
   runtime support for the selected KubeVirt container-disk mode, and guest
   image architecture at startup. In particular, KubeVirt 1.9's `ImageVolume`
   path needs compatible containerd support; on older nodes the cluster
   administrator must disable that gate or upgrade the runtime. Missing
   prerequisites must leave the kind unavailable, with no default change.

## Local and cluster acceptance

The local shape check is:

```sh
go test ./pkg/platform/clustervm
```

Native acceptance needs a dedicated, named Kubernetes context. Every `kubectl`
invocation must include `--context` explicitly. Before any real workload, test
that the admitted VMI has no guest NIC and that the guest cannot reach an
external address or cluster service. Test create/stop races, broker and operator
crashes, authority deletion, lease expiry, node loss, cleanup uncertainty, and a
second attempt with no previous writable state. Only then run the synthetic
example agent twice and verify the ToolCall records and guest output. A
successful API create or `Ready` condition alone does not establish any of these
properties.

A local KubeVirt v1.9.1 admission dry run accepted the ARM64 VMI, and a real
created VMI passed `ValidateObservedVMI` after KubeVirt added its observed
controller metadata. This was an API and metadata check only. In the same
isolated kind cluster, a public ARM64 container disk reached the launcher but
did not boot: the container-disk socket disappeared before the VMI became
Running. That native boot and the guest console remain unverified. The test VMI
was deleted.
