package sandboxkinds_test

import (
	"sync"
	"testing"
	"time"

	v1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/tools/sandboxkinds"
	"github.com/authzed/openagentprimitives/pkg/tools/sandboxkinds/agentsandbox"
	"github.com/authzed/openagentprimitives/pkg/tools/sandboxkinds/pod"
	"github.com/authzed/openagentprimitives/pkg/tools/sandboxkinds/registry"
	"github.com/stretchr/testify/require"
)

type invocationKind struct{ featureKind }

func (invocationKind) Name() string { return "test-invocation" }

var registerInvocationKind sync.Once

func TestInvocationClassValidation(t *testing.T) {
	capable := invocationKind{featureKind{supports: map[sandboxkinds.Feature]bool{sandboxkinds.FeatureInvocationLifetime: true, sandboxkinds.FeatureConfigMapMounts: true, sandboxkinds.FeatureUnpackMounts: true}}}
	registerInvocationKind.Do(func() { registry.Register(capable) })
	k, ok := registry.Get(capable.Name())
	require.True(t, ok)
	cases := []struct {
		name   string
		mutate func(*v1.SpiceboxClassSpec)
		kind   sandboxkinds.Kind
		want   string
	}{
		{"invocation capable kind accepted", func(*v1.SpiceboxClassSpec) {}, k, ""},
		{"unknown lifetime rejected", func(s *v1.SpiceboxClassSpec) { s.ExecutionLifetime = "invalid" }, k, "executionLifetime"},
		{"nonzero warm pool rejected", func(s *v1.SpiceboxClassSpec) { s.Sandbox.WarmPool = &v1.WarmPoolConfig{Replicas: 1} }, k, "warmPool"},
		{"zero warm pool accepted", func(s *v1.SpiceboxClassSpec) { s.Sandbox.WarmPool = &v1.WarmPoolConfig{} }, k, ""},
		{"class mounts rejected", func(s *v1.SpiceboxClassSpec) { s.Mounts = []v1.SpiceboxMount{{Name: "cfg"}} }, k, "mounts"},
		{"private volumes rejected", func(s *v1.SpiceboxClassSpec) { s.PrivateVolumes = []v1.PrivateVolume{{Name: "identity"}} }, k, "privateVolumes"},
		{"unsupported toolchains rejected", func(s *v1.SpiceboxClassSpec) { s.Toolchains = []string{"compiler"} }, k, "toolchain-overlay"},
		{"plain env accepted", func(s *v1.SpiceboxClassSpec) { s.EnvDefaults = map[string]string{"MODE": "synthetic"} }, k, ""},
		{"pod rejected", func(*v1.SpiceboxClassSpec) {}, pod.Kind{}, "invocation-lifetime"},
		{"agent sandbox rejected", func(*v1.SpiceboxClassSpec) {}, agentsandbox.Kind{}, "invocation-lifetime"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := v1.SpiceboxClassSpec{ExecutionLifetime: v1.SandboxLifetimeInvocation}
			tc.mutate(&s)
			err := sandboxkinds.ValidateClassAgainstKind(tc.kind, s)
			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.want)
			}
		})
	}
	require.NoError(t, sandboxkinds.ValidateClassAgainstKind(pod.Kind{}, v1.SpiceboxClassSpec{}))
}

func TestInvocationRequestValidation(t *testing.T) {
	base := sandboxkinds.InvocationRequest{EnsureRequest: sandboxkinds.EnsureRequest{Class: v1.SpiceboxClassSpec{ExecutionLifetime: v1.SandboxLifetimeInvocation}, Session: &v1.SpiceboxSession{Spec: v1.SpiceboxSessionSpec{Workspace: v1.WorkspaceConfig{Mode: v1.WorkspaceIsolated}}}}, ToolCallUID: "call", OwnerUID: "owner", AttemptID: "attempt", PolicyDigest: "sha256:policy", AbsoluteDeadline: time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)}
	cases := []struct {
		name   string
		mutate func(*sandboxkinds.InvocationRequest)
		want   string
	}{
		{"complete request accepted", func(*sandboxkinds.InvocationRequest) {}, ""},
		{"missing call rejected", func(r *sandboxkinds.InvocationRequest) { r.ToolCallUID = "" }, "ToolCallUID"},
		{"missing owner rejected", func(r *sandboxkinds.InvocationRequest) { r.OwnerUID = "" }, "OwnerUID"},
		{"missing attempt rejected", func(r *sandboxkinds.InvocationRequest) { r.AttemptID = "" }, "AttemptID"},
		{"missing policy rejected", func(r *sandboxkinds.InvocationRequest) { r.PolicyDigest = "" }, "PolicyDigest"},
		{"missing deadline rejected", func(r *sandboxkinds.InvocationRequest) { r.AbsoluteDeadline = time.Time{} }, "deadline"},
		{"unserializable deadline rejected", func(r *sandboxkinds.InvocationRequest) {
			r.AbsoluteDeadline = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
		}, "deadline"},
		{"session lifetime rejected", func(r *sandboxkinds.InvocationRequest) { r.Class.ExecutionLifetime = "" }, "Invocation"},
		{"missing session rejected", func(r *sandboxkinds.InvocationRequest) { r.Session = nil }, "Session"},
		{"shared workspace rejected", func(r *sandboxkinds.InvocationRequest) { r.Session.Spec.Workspace.Mode = v1.WorkspaceShared }, "workspace"},
		{"default shared workspace rejected", func(r *sandboxkinds.InvocationRequest) { r.Session.Spec.Workspace.Mode = "" }, "workspace"},
		{"shared claim rejected", func(r *sandboxkinds.InvocationRequest) { r.Session.Spec.Workspace.SharedClaimName = "shared" }, "workspace"},
		{"identity rejected", func(r *sandboxkinds.InvocationRequest) { r.Session.Spec.Agent = "identity" }, "agent"},
		{"session mounts rejected", func(r *sandboxkinds.InvocationRequest) { r.Session.Spec.Mounts = []v1.SpiceboxMount{{Name: "cfg"}} }, "mounts"},
		{"legacy mounts rejected", func(r *sandboxkinds.InvocationRequest) {
			r.Session.Spec.SkillBundles = []v1.SkillBundleMount{{MountName: "skill"}}
		}, "mounts"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := base
			r.Session = base.Session.DeepCopy()
			tc.mutate(&r)
			err := r.Validate()
			if tc.want == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.want)
			}
		})
	}
}

// Interface projections deliberately omit one optional contract. No methods are
// called: the consumer must refuse these shapes before attempting any operation.
func TestInvocationRuntimeRequiresRecoveryRevocationAndNativeTransfer(t *testing.T) {
	for _, test := range []struct {
		name    string
		runtime sandboxkinds.Runtime
		want    string
	}{
		{"missing invocation", struct {
			sandboxkinds.Runtime
			sandboxkinds.RevocableRuntime
			sandboxkinds.FileTransferer
		}{}, "recovery/provisioning"},
		{"missing revocation", struct {
			sandboxkinds.Runtime
			sandboxkinds.InvocationRuntime
			sandboxkinds.FileTransferer
		}{}, "revocation"},
		{"missing native transfer", struct {
			sandboxkinds.Runtime
			sandboxkinds.InvocationRuntime
			sandboxkinds.RevocableRuntime
		}{}, "native file transfer"},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.ErrorContains(t, sandboxkinds.ValidateInvocationRuntime(test.runtime), test.want)
		})
	}
}
