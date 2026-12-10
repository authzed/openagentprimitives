// Package conformance holds the assertions every sandbox backend must satisfy.
// A new backend proves itself by passing conformance.Run, so the contract lives
// in executable form rather than in prose a backend author may not read.
package conformance

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/tools/sandboxkinds"
)

// Subject is one backend under test.
type Subject struct {
	// Name labels the subtests.
	Name string
	// Runtime is the backend's runtime, ready to use.
	Runtime sandboxkinds.Runtime
	// NewRequest returns a fresh EnsureRequest for this backend. Called per
	// subtest so cases cannot leak state into each other.
	NewRequest func() sandboxkinds.EnsureRequest
	// ExpectReadyAfterEnsure is true for a backend whose sandbox is usable the
	// moment Ensure returns. A Kubernetes backend is not: the pod still has to
	// schedule, so it reports Pending and the controller waits on a watch.
	ExpectReadyAfterEnsure bool
	// ExecutorNeedsRunningSandbox is true for a backend that cannot name its
	// exec target until the sandbox is actually running. agent-sandbox reads
	// the pod from an annotation its controller stamps, so before that it has
	// nothing to bind to; the pod kind composes the target from the handle
	// alone and is always able to bind.
	ExecutorNeedsRunningSandbox bool
	// PrewarmPoolRequest returns a fresh PoolRequest for a Prewarmer backend
	// under test. A func, not a value, for the same reason as NewRequest: pool
	// identity is commonly derived from ClassName alone and stays stable across
	// class edits by design, so reusing one ClassName would collide subtests on
	// a single underlying pool. Required whenever Runtime type-asserts to
	// Prewarmer; nil otherwise (pod does not implement it).
	PrewarmPoolRequest func() sandboxkinds.PoolRequest
	// CountPrewarmPoolObjects reports how many backend-native objects still
	// represent className's pre-warmed pool in namespace -- the signal
	// SweepOrphanedPools promises to drive to zero for a namespace it
	// reclaims. The seam has no generic pool-observation verb
	// (Handle/Status/Ensure/Teardown all address one SANDBOX), so this is how a
	// backend lets the shared suite watch its native objects without this
	// package importing that backend's types.
	//
	// REQUIRED for a Prewarmer backend, not optional: every other row in the
	// section asserts a returned error only, so a `return nil` stub satisfies
	// them, and this is what the one row asserting a real RECLAIM depends on. A
	// contract a stub can pass is not a contract.
	CountPrewarmPoolObjects func(ctx context.Context, namespace, className string) (int, error)
	// SessionPod reports the pod the cluster will run for the sandbox h names,
	// as the backend asked for it. The seam has no verb that exposes a pod, so
	// this is how a backend lets the shared suite hold it to the rules every
	// session pod must meet (a hostname that fits a DNS label, labels the API
	// server accepts, a shortened hostname that can be traced back to its pod)
	// without this package importing that backend's types.
	//
	// Where something other than the backend creates the pod (a pool's own
	// controller), the backend reports what THAT will create for h. Nil for a
	// backend that runs no pod at all; the pod rows are skipped.
	SessionPod func(ctx context.Context, h sandboxkinds.Handle) (SessionPod, error)
	// FindByPodLabels returns the names of the pods in namespace that carry
	// every one of labels, or, for a backend whose pods another controller
	// creates, of the pods that controller will create with them. It is what
	// `kubectl get pods -l` answers, and is how the suite proves a pod can be
	// found from nothing but the hostname it logs. Required with SessionPod.
	FindByPodLabels func(ctx context.Context, namespace string, labels map[string]string) ([]string, error)
}

// SessionPod is what a backend reports about the pod behind one sandbox.
type SessionPod struct {
	// Name is the pod's metadata.name.
	Name string
	// Hostname is its spec.hostname: "" when the backend left the hostname to
	// be derived from Name.
	Hostname string
	// Labels and Annotations are the pod's own metadata.
	Labels      map[string]string
	Annotations map[string]string
}

// longestSessionNameLen is the longest name a sandbox session reaches: a
// bundle's session is named "<agent session>-<bundle>", an agent session's name
// is capped at 63 bytes and a bundle's at 32. That is past the 63 a label
// VALUE or a hostname may have, which is the point: a backend that stamps the
// name raw has its pod refused, and one that leaves the hostname to the
// kubelet has it truncated.
const longestSessionNameLen = 63 + 1 + 32

// longNamed gives req's session the longest name a session can carry. The
// fixture's own name stays as the prefix, so sessions stay distinct across
// subtests.
func longNamed(req sandboxkinds.EnsureRequest) sandboxkinds.EnsureRequest {
	name := req.Session.Name + "-"
	if pad := longestSessionNameLen - len(name); pad > 0 {
		name += strings.Repeat("x", pad)
	}
	req.Session.Name = name
	return req
}

// assertSessionPodIsWellFormed Ensures req and asserts the rules every session
// pod must meet, whatever its session is called:
//
//   - It boots under a hostname that is one valid DNS label. A pod with no
//     explicit hostname gets its name, which the kubelet truncates past 63
//     bytes: that truncated value is no longer the pod's own name, and a
//     workload deriving an identity from its hostname then registers one that
//     collides or is refused.
//   - Every label it carries is one the API server accepts. A session's name
//     may be longer than a label value, and a pod stamped with it raw is
//     refused outright: the sandbox never starts.
//   - A shortened hostname can be traced back. It is stamped on the pod as a
//     label, so the pod can be found from the hostname alone, and the pod's
//     full name is recorded beside it. A pod whose hostname is its own name
//     carries neither, and is built exactly as it always was.
func assertSessionPodIsWellFormed(t *testing.T, s Subject, req sandboxkinds.EnsureRequest) {
	t.Helper()
	require.NotNil(t, s.FindByPodLabels, "a backend that supplies SessionPod must supply FindByPodLabels")
	h, err := s.Runtime.Ensure(context.Background(), req)
	require.NoError(t, err)

	pod, err := s.SessionPod(context.Background(), h)
	require.NoError(t, err)
	require.NotEmpty(t, pod.Name, "SessionPod must name the pod")

	hostname := pod.Hostname
	if hostname == "" {
		hostname = pod.Name
	}
	assert.Empty(t, validation.IsDNS1123Label(hostname),
		"pod %q would boot under hostname %q, which is not a DNS label", pod.Name, hostname)

	for k, v := range pod.Labels {
		assert.Empty(t, validation.IsValidLabelValue(v), "pod %q: label %s=%q is not a valid label value", pod.Name, k, v)
	}

	if pod.Hostname == "" {
		assert.NotContains(t, pod.Labels, v1alpha1.LabelPodHostname,
			"a pod whose hostname is its own name must carry no hostname label")
		assert.NotContains(t, pod.Annotations, v1alpha1.AnnotationPodHostnameSource,
			"a pod whose hostname is its own name must carry no hostname annotation")
		return
	}
	assert.Equal(t, pod.Hostname, pod.Labels[v1alpha1.LabelPodHostname],
		"a shortened hostname must be stamped on the pod as a label, so the pod can be selected by it")
	assert.Equal(t, pod.Name, pod.Annotations[v1alpha1.AnnotationPodHostnameSource],
		"the pod's full name must be recorded beside its shortened hostname")
	found, err := s.FindByPodLabels(context.Background(), req.Session.Namespace,
		map[string]string{v1alpha1.LabelPodHostname: pod.Hostname})
	require.NoError(t, err)
	assert.Equal(t, []string{pod.Name}, found,
		"selecting on the hostname alone must find exactly the pod that boots under it")
}

// Run executes the full contract against s.
func Run(t *testing.T, s Subject) {
	t.Helper()

	t.Run(s.Name+"/Ensure returns a handle owned by the backend", func(t *testing.T) {
		h, err := s.Runtime.Ensure(context.Background(), s.NewRequest())
		require.NoError(t, err)
		assert.NotEmpty(t, h.Kind, "a handle must name its owning kind")
		assert.NotEmpty(t, h.Ref, "a handle must carry a backend reference")
	})

	// The status write that persists a handle can fail AFTER Ensure succeeds.
	// The next reconcile then re-enters with no handle and must converge on the
	// same sandbox rather than creating a second one.
	t.Run(s.Name+"/Ensure is idempotent and converges on one sandbox", func(t *testing.T) {
		req := s.NewRequest()
		first, err := s.Runtime.Ensure(context.Background(), req)
		require.NoError(t, err)

		second, err := s.Runtime.Ensure(context.Background(), req)
		require.NoError(t, err, "a second Ensure must not conflict")
		assert.Equal(t, first, second, "a second Ensure must return the same handle")
	})

	t.Run(s.Name+"/Status reports a known phase", func(t *testing.T) {
		h, err := s.Runtime.Ensure(context.Background(), s.NewRequest())
		require.NoError(t, err)

		got, err := s.Runtime.Status(context.Background(), h)
		require.NoError(t, err)
		assert.Contains(t, []sandboxkinds.Phase{
			sandboxkinds.PhasePending, sandboxkinds.PhaseReady,
			sandboxkinds.PhaseFailed, sandboxkinds.PhaseGone,
		}, got.Phase, "Status must map onto AP's phase vocabulary")

		if s.ExpectReadyAfterEnsure {
			assert.Equal(t, sandboxkinds.PhaseReady, got.Phase)
		}
	})

	t.Run(s.Name+"/Status of a foreign handle is refused", func(t *testing.T) {
		_, err := s.Runtime.Status(context.Background(),
			sandboxkinds.Handle{Kind: "definitely-not-this-kind", Ref: "x"})
		assert.Error(t, err, "a handle owned by another kind must be refused, not interpreted")
	})

	// A completed or reaped session re-enters Status on every reconcile. Gone
	// must be a phase, not an error, or the logs fill with false alarms.
	t.Run(s.Name+"/Status after Teardown is Gone, not an error", func(t *testing.T) {
		h, err := s.Runtime.Ensure(context.Background(), s.NewRequest())
		require.NoError(t, err)
		require.NoError(t, s.Runtime.Teardown(context.Background(), h))

		got, err := s.Runtime.Status(context.Background(), h)
		require.NoError(t, err, "a torn-down sandbox must not make Status error")
		assert.Equal(t, sandboxkinds.PhaseGone, got.Phase)
	})

	t.Run(s.Name+"/Teardown is idempotent", func(t *testing.T) {
		h, err := s.Runtime.Ensure(context.Background(), s.NewRequest())
		require.NoError(t, err)

		require.NoError(t, s.Runtime.Teardown(context.Background(), h))
		assert.NoError(t, s.Runtime.Teardown(context.Background(), h),
			"tearing down an already-gone sandbox must succeed")
	})

	// Teardown is the DESTRUCTIVE verb, so its foreign-handle rejection matters
	// most: a ResolveHandle regression here deletes another backend's object
	// rather than failing a tool call. Two kinds can name sandboxes the same
	// way (both shipped kinds use podspec.PodNameFor), and Teardown treats an
	// already-gone sandbox as success, so the deletion leaves no error behind.
	t.Run(s.Name+"/Teardown refuses a foreign handle", func(t *testing.T) {
		err := s.Runtime.Teardown(context.Background(),
			sandboxkinds.Handle{Kind: "definitely-not-this-kind", Ref: "x"})
		assert.Error(t, err, "a handle owned by another kind must be refused, not deleted")
	})

	t.Run(s.Name+"/Executor binds to the handle", func(t *testing.T) {
		h, err := s.Runtime.Ensure(context.Background(), s.NewRequest())
		require.NoError(t, err)

		ex, err := s.Runtime.Executor(h)
		if s.ExecutorNeedsRunningSandbox {
			// The sandbox is not running here, so the contract is that the
			// backend REFUSES. Binding to an unresolved target would dispatch a
			// tool call at nothing and fail somewhere far from the real cause.
			require.Error(t, err, "a backend that cannot resolve its exec target must refuse, not bind to nothing")
			assert.Nil(t, ex, "a backend that refuses must not also return an executor")
			return
		}
		require.NoError(t, err)
		require.NotNil(t, ex, "a backend must return a usable executor for a live handle")
	})

	t.Run(s.Name+"/Executor refuses a foreign handle", func(t *testing.T) {
		_, err := s.Runtime.Executor(
			sandboxkinds.Handle{Kind: "definitely-not-this-kind", Ref: "x"})
		assert.Error(t, err)
	})

	// Watches may legitimately be empty — a backend outside the cluster has
	// nothing cluster-local to observe — but every entry must carry an object.
	t.Run(s.Name+"/Watches entries are well-formed", func(t *testing.T) {
		for i, w := range s.Runtime.Watches() {
			assert.NotNil(t, w.Object, "Watches()[%d] must carry an object", i)
		}
	})

	if s.SessionPod != nil {
		t.Run(s.Name+"/A session's pod has a hostname that fits a DNS label and labels the API server accepts", func(t *testing.T) {
			assertSessionPodIsWellFormed(t, s, s.NewRequest())
		})

		t.Run(s.Name+"/A long-named session's pod still does, and can be found by its shortened hostname", func(t *testing.T) {
			assertSessionPodIsWellFormed(t, s, longNamed(s.NewRequest()))
		})
	}

	// Prewarmer is optional, decided by the type assertion rather than a
	// parallel Feature flag, so a backend that does not implement it skips this
	// section instead of failing it.
	//
	// The idempotence/no-op rows assert only what the returned error promises.
	// They deliberately do not count backend-native objects: "exactly one
	// template" is a fact about one implementation, not the contract, and
	// belongs in that backend's own tests.
	//
	// TWO rows are different in kind, and they are what stops a `return nil`
	// stub from passing the whole section:
	//
	//   - The empty-ClassUID row asserts a REFUSAL — a seam-level MUST (see
	//     PoolRequest.ClassUID) assertable with no backend types in sight.
	//   - The reclaim row asserts an actual RECLAIM: a namespace dropped from
	//     the desired set must stop being represented, which is only provable
	//     by counting, hence CountPrewarmPoolObjects.
	if pw, ok := s.Runtime.(sandboxkinds.Prewarmer); ok {
		require.NotNil(t, s.PrewarmPoolRequest,
			"a Prewarmer backend must supply PrewarmPoolRequest; the rows below have no "+
				"generic way to construct a pool request for a backend they know nothing about")
		require.NotNil(t, s.CountPrewarmPoolObjects,
			"a Prewarmer backend must supply CountPrewarmPoolObjects: without it every "+
				"remaining row asserts a returned error only, and a do-nothing Prewarmer "+
				"would pass the whole section")

		t.Run(s.Name+"/ReconcilePool refuses an empty ClassUID rather than creating an unowned pool", func(t *testing.T) {
			// PoolRequest.ClassUID is what a backend stamps as the pooled
			// objects' ownerReference. Creating the pool anyway when it is
			// absent leaves objects nothing will ever reclaim — the exact leak
			// the ownerReference exists to prevent — and, unlike a wrong
			// ownerReference, it is invisible until the class is deleted.
			req := s.PrewarmPoolRequest()
			req.ClassUID = ""
			assert.Error(t, pw.ReconcilePool(context.Background(), req),
				"an empty ClassUID must fail closed, never create an unowned pool")
		})

		if s.SessionPod != nil {
			// A pool does not excuse the pod rules, and it is where the hostname
			// one is easiest to lose: a pooled sandbox is built before any session
			// exists, so whatever creates the pod for a session of a pooled
			// class may know the session's name only as the name it gives the
			// pod. Nothing here makes a sandbox ready, so this is the pool with
			// nothing to hand over, where that pod is created on demand.
			t.Run(s.Name+"/A long-named session of a class with a pre-warmed pool still does too", func(t *testing.T) {
				pool := s.PrewarmPoolRequest()
				require.NoError(t, pw.ReconcilePool(context.Background(), pool))

				req := longNamed(s.NewRequest())
				req.Session.Namespace = pool.Namespace
				req.Session.Spec.Class = pool.ClassName
				req.Class = pool.Class
				assertSessionPodIsWellFormed(t, s, req)
			})
		}

		t.Run(s.Name+"/ReconcilePool is idempotent: a second identical call succeeds", func(t *testing.T) {
			req := s.PrewarmPoolRequest()
			require.NoError(t, pw.ReconcilePool(context.Background(), req))
			// ReconcilePool runs on EVERY class reconcile, so a second call with
			// the identical request must succeed exactly as the first did rather
			// than conflict with the capacity the first call already brought up.
			assert.NoError(t, pw.ReconcilePool(context.Background(), req))
		})

		t.Run(s.Name+"/ReconcilePool accepts Replicas 0, and tearing an already-torn-down pool down again is still a no-op", func(t *testing.T) {
			req := s.PrewarmPoolRequest()
			require.NoError(t, pw.ReconcilePool(context.Background(), req))

			req.Replicas = 0
			require.NoError(t, pw.ReconcilePool(context.Background(), req), "Replicas: 0 must be accepted, not refused")
			// A class with no warmPool request (or one that just turned
			// pre-warming off) reconciles every pass, so a second Replicas: 0
			// call over an already-torn-down pool must not become a reconcile
			// error.
			assert.NoError(t, pw.ReconcilePool(context.Background(), req))
		})

		t.Run(s.Name+"/SweepOrphanedPools is idempotent and a no-op when the pool's namespace is still desired", func(t *testing.T) {
			req := s.PrewarmPoolRequest()
			require.NoError(t, pw.ReconcilePool(context.Background(), req))

			// req.Namespace is still in the desired set, so nothing here is
			// orphaned — the common case on every class reconcile per
			// SweepOrphanedPools's own doc comment.
			require.NoError(t, pw.SweepOrphanedPools(context.Background(), req.ClassName, req.ClassUID, []string{req.Namespace}))
			assert.NoError(t, pw.SweepOrphanedPools(context.Background(), req.ClassName, req.ClassUID, []string{req.Namespace}),
				"a second sweep over an unchanged desired set must not error")
		})

		t.Run(s.Name+"/SweepOrphanedPools accepts an empty desired set, and the class can reconcile its pool again afterward", func(t *testing.T) {
			req := s.PrewarmPoolRequest()
			require.NoError(t, pw.ReconcilePool(context.Background(), req))

			// Empty desiredNamespaces means "reclaim every pool this class has,
			// in every namespace" per SweepOrphanedPools's own doc comment — the
			// shape a fully-cleared warmPool stanza resolves to.
			require.NoError(t, pw.SweepOrphanedPools(context.Background(), req.ClassName, req.ClassUID, nil))

			// A class that re-opts into pre-warming after a full sweep must be
			// able to bring its pool back up cleanly, not trip over anything the
			// sweep left behind.
			assert.NoError(t, pw.ReconcilePool(context.Background(), req))
		})

		t.Run(s.Name+"/SweepOrphanedPools observably reclaims a namespace dropped from the desired set, and leaves one still desired untouched", func(t *testing.T) {
			req := s.PrewarmPoolRequest()
			require.NoError(t, pw.ReconcilePool(context.Background(), req))

			before, err := s.CountPrewarmPoolObjects(context.Background(), req.Namespace, req.ClassName)
			require.NoError(t, err)
			require.Positive(t, before, "precondition: ReconcilePool must have created at least one observable pool object")

			// req.Namespace is still named in desiredNamespaces, so the sweep
			// must leave it exactly as it found it.
			require.NoError(t, pw.SweepOrphanedPools(context.Background(), req.ClassName, req.ClassUID, []string{req.Namespace}))
			stillDesired, err := s.CountPrewarmPoolObjects(context.Background(), req.Namespace, req.ClassName)
			require.NoError(t, err)
			assert.Equal(t, before, stillDesired, "a namespace still in the desired set must be untouched by the sweep")

			// req.Namespace is no longer named anywhere -- the "reclaim
			// everything" shape an empty desiredNamespaces means -- so the
			// count must fall to zero, not merely return a nil error.
			require.NoError(t, pw.SweepOrphanedPools(context.Background(), req.ClassName, req.ClassUID, nil))
			dropped, err := s.CountPrewarmPoolObjects(context.Background(), req.Namespace, req.ClassName)
			require.NoError(t, err)
			assert.Zero(t, dropped, "a namespace dropped from the desired set must be reclaimed, not merely reported as swept without error")
		})
	}
}
