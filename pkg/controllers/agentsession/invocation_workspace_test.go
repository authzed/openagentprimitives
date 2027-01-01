package agentsession_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/agentsession"
	"github.com/authzed/openagentprimitives/pkg/memory"
	"github.com/authzed/openagentprimitives/pkg/platform/podspec"
)

// These cases catch passing the runner's shared claim to every bundle, selecting
// by bundle/backend name instead of class lifetime, or changing the runner PVC.
func TestReconcileBundleWorkspaceLifetime(t *testing.T) {
	for _, tc := range []struct {
		name        string
		storage     string
		existingPVC bool
		lifetimes   []api.SandboxLifetime
		wantModes   []api.WorkspaceMode
	}{
		{"Invocation with storage stays isolated", "fixture-storage", false, []api.SandboxLifetime{api.SandboxLifetimeInvocation}, []api.WorkspaceMode{api.WorkspaceIsolated}},
		{"Invocation with existing PVC stays isolated", "fixture-storage", true, []api.SandboxLifetime{api.SandboxLifetimeInvocation}, []api.WorkspaceMode{api.WorkspaceIsolated}},
		{"mixed bundles share only Session workspace", "fixture-storage", true, []api.SandboxLifetime{api.SandboxLifetimeSession, api.SandboxLifetimeInvocation}, []api.WorkspaceMode{api.WorkspaceShared, api.WorkspaceIsolated}},
		{"legacy lifetime retains shared workspace", "fixture-storage", false, []api.SandboxLifetime{""}, []api.WorkspaceMode{api.WorkspaceShared}},
		{"no storage keeps all bundles isolated", "", false, []api.SandboxLifetime{"", api.SandboxLifetimeInvocation}, []api.WorkspaceMode{api.WorkspaceIsolated, api.WorkspaceIsolated}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			sess := sessionCreatedAt("workspace-fixture", "workspace-agent", now)
			sess.UID = "workspace-owner"
			var bundles []api.ToolBundle
			var objs []client.Object
			for i, lifetime := range tc.lifetimes {
				className := fmt.Sprintf("fixture-class-%d", i)
				bundles = append(bundles, api.ToolBundle{Name: fmt.Sprintf("fixture-bundle-%d", i), Class: className, Toolspecs: []string{"fixture-tool"}})
				objs = append(objs, &api.SpiceboxClass{ObjectMeta: metav1.ObjectMeta{Name: className}, Spec: api.SpiceboxClassSpec{ExecutionLifetime: lifetime}})
			}
			objs = append(objs, sess, classWithBundle("workspace-agent", bundles...))
			if tc.existingPVC {
				objs = append(objs, agentsession.BuildWorkspacePVC(sess, tc.storage, "2Gi"))
			}
			r, c := fakeReconciler(t, func() time.Time { return now }, objs...)
			r.WorkspaceStorageClass = tc.storage
			runReconciles(t, r, sess.Name, 4)
			ctx := context.Background()
			for i, bundle := range bundles {
				var got api.SpiceboxSession
				require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "default", Name: sess.Name + "-" + bundle.Name}, &got))
				assert.Equal(t, tc.wantModes[i], got.Spec.Workspace.Mode)
				if tc.wantModes[i] == api.WorkspaceShared {
					assert.Equal(t, podspec.WorkspaceClaimName(sess), got.Spec.Workspace.SharedClaimName)
				} else {
					assert.Empty(t, got.Spec.Workspace.SharedClaimName)
				}
				assert.Equal(t, []api.ToolspecRef{{Name: "fixture-tool"}}, got.Spec.Toolspecs)
				require.Len(t, got.OwnerReferences, 1)
				assert.Equal(t, sess.UID, got.OwnerReferences[0].UID)
			}
			var pvc corev1.PersistentVolumeClaim
			err := c.Get(ctx, client.ObjectKey{Namespace: "default", Name: podspec.WorkspaceClaimName(sess)}, &pvc)
			if tc.storage == "" {
				assert.True(t, apierrors.IsNotFound(err))
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.storage, *pvc.Spec.StorageClassName)
			}
		})
	}
}

// Missing classes, failed reads, and invalid lifetimes must never yield a
// guessed shared (or isolated) SpiceboxSession desired object.
func TestReconcileBundleWorkspaceClassFailure(t *testing.T) {
	for _, failure := range []string{"missing", "read error", "unknown lifetime"} {
		t.Run(failure, func(t *testing.T) {
			now := time.Now()
			sess := sessionCreatedAt("workspace-failure", "workspace-agent", now)
			ac := classWithBundle("workspace-agent", api.ToolBundle{Name: "fixture-bundle", Class: "fixture-class"})
			objs := []client.Object{sess, ac, agentsession.BuildWorkspacePVC(sess, "fixture-storage", "2Gi")}
			if failure == "read error" {
				objs = append(objs, &api.SpiceboxClass{ObjectMeta: metav1.ObjectMeta{Name: "fixture-class"}, Spec: api.SpiceboxClassSpec{ExecutionLifetime: api.SandboxLifetimeInvocation}})
			}
			if failure == "unknown lifetime" {
				objs = append(objs, &api.SpiceboxClass{ObjectMeta: metav1.ObjectMeta{Name: "fixture-class"}, Spec: api.SpiceboxClassSpec{ExecutionLifetime: "invalid"}})
			}
			r, c := fakeReconciler(t, func() time.Time { return now }, objs...)
			r.WorkspaceStorageClass = "fixture-storage"
			if failure == "read error" {
				classReads := 0
				r.Client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, inner client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*api.SpiceboxClass); ok {
						classReads++
						// Settings reads the class first; fail the provisioning read.
						if classReads > 1 {
							return fmt.Errorf("fixture-class read denied")
						}
					}
					return inner.Get(ctx, key, obj, opts...)
				}})
			}
			ctx := memory.WithSystemApproval(context.Background(), "test")
			var reconcileErr error
			for i := 0; i < 4; i++ {
				_, reconcileErr = r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: sess.Name}})
				if reconcileErr != nil {
					break
				}
			}
			require.Error(t, reconcileErr)
			assert.Contains(t, reconcileErr.Error(), "fixture-class")
			var sessions api.SpiceboxSessionList
			require.NoError(t, c.List(ctx, &sessions))
			assert.Empty(t, sessions.Items, "class resolution must fail before applying a bundle")
		})
	}
}
