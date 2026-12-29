//go:build e2e

package threadrun

import (
	"context"
	"testing"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	bt "github.com/authzed/openagentprimitives/pkg/bronzethread"
	"github.com/authzed/openagentprimitives/pkg/controllers/toolcall"
	"github.com/authzed/openagentprimitives/test/e2e"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// An invocation fixture uses the actual Desktop adapter/control path. Recorded
// pod stdout responders cannot stand in for its lease, native files or teardown.
func desktopFixtureConfigurer(t *testing.T, dir string, b bt.Bundle) func(*toolcall.Reconciler) {
	t.Helper()
	for _, raw := range fixtureManifests(t, dir, b) {
		for _, cls := range spiceboxClassesIn(t, raw) {
			if cls.Spec.Sandbox.Kind == "desktop-vm" && cls.Spec.EffectiveExecutionLifetime() == api.SandboxLifetimeInvocation {
				return func(r *toolcall.Reconciler) { e2e.ConfigureDesktopVMFixture(t, r) }
			}
		}
	}
	return nil
}

func checkInvocationHandleIsolation(t *testing.T, h *e2e.Harness) {
	t.Helper()
	ctx := context.Background()
	var bundles api.SpiceboxSessionList
	require.NoError(t, h.K8s.List(ctx, &bundles))
	for _, bundle := range bundles.Items {
		if bundle.Status.ResolvedClass == nil {
			continue
		}
		if bundle.Status.ResolvedClass.EffectiveExecutionLifetime() == api.SandboxLifetimeInvocation {
			assert.Nil(t, bundle.Status.Sandbox, "invocation configuration must not acquire a session guest")
		} else if bundle.Status.Sandbox != nil {
			kind := bundle.Status.ResolvedClass.Sandbox.Kind
			if kind == "" {
				kind = "pod"
			}
			assert.Equal(t, kind, bundle.Status.Sandbox.Kind, "existing session bundle kind must be preserved")
		}
	}
	var calls api.ToolCallList
	require.NoError(t, h.K8s.List(ctx, &calls, client.InNamespace("default")))
	handles := map[string]bool{}
	for _, tc := range calls.Items {
		if tc.Status.Execution != nil {
			require.NotNil(t, tc.Status.Execution.Sandbox)
			ref := tc.Status.Execution.Sandbox.Ref
			assert.False(t, handles[ref], "distinct ToolCalls must never reuse a VM handle")
			handles[ref] = true
		}
	}
}
