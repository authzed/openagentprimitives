//go:build desktopvm && darwin && arm64 && cgo

package desktopvm

import (
	"context"
	"fmt"
	"strings"
	"testing"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/testenv"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Only the isolated API server runs: no controllers, model, Desktop or guest.
// Use the same builders as the live fixture so its serialized objects are
// checked against the generated CRDs installed by Desktop.
func TestInvocationFixtureAcceptedByInstalledCRDSchemas(t *testing.T) {
	env := testenv.Start(t)
	ctx := context.Background()
	f := newInvocationFixture("sha256:"+strings.Repeat("a", 64), strings.Repeat("b", 64))
	t.Run("missing allowed array is rejected", func(t *testing.T) {
		invalid := f.toolkit.DeepCopy()
		invalid.Name = "invalid-missing-allowed"
		invalid.Spec.Env.Allowed = nil
		err := env.Client.Create(ctx, invalid)
		require.True(t, apierrors.IsInvalid(err), "expected schema rejection, got %v", err)
		require.Contains(t, err.Error(), "spec.env.allowed")
	})
	for _, obj := range []client.Object{f.toolkit, f.toolspec, f.class, f.owner} {
		t.Run(fmt.Sprintf("%T", obj), func(t *testing.T) {
			require.NoError(t, env.Client.Create(ctx, obj))
		})
	}
	ownerRef := metav1.OwnerReference{APIVersion: api.SchemeBuilder.GroupVersion.String(), Kind: "AgentSession", Name: f.owner.Name, UID: f.owner.UID}
	f.session.OwnerReferences = []metav1.OwnerReference{ownerRef}
	t.Run("session", func(t *testing.T) { require.NoError(t, env.Client.Create(ctx, f.session)) })
	for i, verb := range []string{"seed", "report", "report"} {
		call := newInvocationCall(f, ownerRef, i, verb, "artifact://native-acceptance/input")
		t.Run(call.Name, func(t *testing.T) { require.NoError(t, env.Client.Create(ctx, call)) })
	}
}

// This uses only envtest's API server, never a controller or Desktop process.
func TestOfflineKindFixtureAcceptedByInstalledCRDSchemas(t *testing.T) {
	env := testenv.Start(t)
	ctx := context.Background()
	f := newOfflineKindFixture("sha256:"+strings.Repeat("a", 64), strings.Repeat("b", 64))
	for _, obj := range []client.Object{f.toolkit, f.toolspec, f.class, f.owner} {
		require.NoError(t, env.Client.Create(ctx, obj))
	}
	owner := metav1.OwnerReference{APIVersion: api.SchemeBuilder.GroupVersion.String(), Kind: "AgentSession", Name: f.owner.Name, UID: f.owner.UID}
	f.session.OwnerReferences = []metav1.OwnerReference{owner}
	require.NoError(t, env.Client.Create(ctx, f.session))
	require.NoError(t, env.Client.Create(ctx, newOfflineKindCall(f, owner)))
}

func TestAdminStopFixtureAcceptedByInstalledCRDSchemas(t *testing.T) {
	env := testenv.Start(t)
	ctx := context.Background()
	f := newAdminStopFixture("sha256:"+strings.Repeat("a", 64), strings.Repeat("b", 64))
	for _, obj := range []client.Object{f.toolkit, f.toolspec, f.class, f.owner} {
		require.NoError(t, env.Client.Create(ctx, obj))
	}
	owner := metav1.OwnerReference{APIVersion: api.SchemeBuilder.GroupVersion.String(), Kind: "AgentSession", Name: f.owner.Name, UID: f.owner.UID}
	f.session.OwnerReferences = []metav1.OwnerReference{owner}
	require.NoError(t, env.Client.Create(ctx, f.session))
	for i := range 2 {
		require.NoError(t, env.Client.Create(ctx, newAdminStopCall(f, owner, i, strings.Repeat("c", 64))))
	}
}
