package workspacesource

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/conditions"
	_ "github.com/authzed/openagentprimitives/pkg/platform/workspacekinds/git"
)

// TestRefreshSucceeded_StatusWriteConflict_KeepsTheJobUntilRecorded — a
// succeeded refresh Job is the only record of that refresh until
// status.lastRefreshedAt is persisted. The reconcile that observes it can lose
// its status write to a resourceVersion conflict (it may have read the source
// from a cache that trailed its own previous write), and it used to delete the
// Job before attempting that write: the retry then found a stale
// lastRefreshedAt and no Job, and started the refresh over. The Job must
// survive the failed write, and the retry must record the refresh it already
// ran rather than run another.
func TestRefreshSucceeded_StatusWriteConflict_KeepsTheJobUntilRecorded(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, batchv1.AddToScheme(scheme))
	require.NoError(t, spiceboxv1alpha1.AddToScheme(scheme))

	aged := metav1.NewTime(time.Now().Add(-2 * time.Minute).Truncate(time.Second))
	ws := &spiceboxv1alpha1.WorkspaceSource{
		ObjectMeta: metav1.ObjectMeta{Name: "demo-source", Namespace: "default", Generation: 1},
		Spec: spiceboxv1alpha1.WorkspaceSourceSpec{
			Source: spiceboxv1alpha1.WorkspaceSourceRef{Kind: "git", Locator: "https://example.com/o/r.git", Ref: "main"},
			Base:   spiceboxv1alpha1.WorkspaceBase{Refresh: "1m"},
		},
		Status: spiceboxv1alpha1.WorkspaceSourceStatus{LastRefreshedAt: &aged},
	}
	conditions.SetTrue(ws, &ws.Status.Conditions, spiceboxv1alpha1.WorkspaceSourceConditionReady,
		spiceboxv1alpha1.ReasonWorkspaceSourceRefreshing)
	basePVC := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: BaseClaimName(ws), Namespace: "default"},
	}
	matJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      MaterializeJobName(ws),
			Namespace: "default",
			Labels:    map[string]string{BaseGenerationLabel: generationString(ws.Generation)},
		},
		Status: batchv1.JobStatus{Succeeded: 1},
	}
	refreshJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: RefreshJobName(ws), Namespace: "default"},
		Status:     batchv1.JobStatus{Succeeded: 1},
	}

	failNextStatusWrite := true
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(ws, basePVC, matJob, refreshJob).
		WithStatusSubresource(&spiceboxv1alpha1.WorkspaceSource{}).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, cl client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if failNextStatusWrite {
					failNextStatusWrite = false
					return apierrors.NewConflict(schema.GroupResource{Group: spiceboxv1alpha1.GroupName, Resource: "workspacesources"},
						obj.GetName(), assert.AnError)
				}
				return cl.SubResource(sub).Update(ctx, obj, opts...)
			},
		}).Build()

	r := &Reconciler{Client: c, BaseStorageClass: "standard", MaterializeImage: "busybox:1.36"}
	ctx := context.Background()
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ws)}
	refreshKey := client.ObjectKey{Namespace: "default", Name: RefreshJobName(ws)}

	// First reconcile: the refresh succeeded, but recording it conflicts.
	_, err := r.Reconcile(ctx, req)
	require.True(t, apierrors.IsConflict(err), "the status-write conflict must be returned so the reconcile is retried; got %v", err)

	var kept batchv1.Job
	require.NoError(t, c.Get(ctx, refreshKey, &kept),
		"the succeeded refresh Job must outlive a status write that did not land")
	var unrecorded spiceboxv1alpha1.WorkspaceSource
	require.NoError(t, c.Get(ctx, req.NamespacedName, &unrecorded))
	require.NotNil(t, unrecorded.Status.LastRefreshedAt)
	assert.True(t, unrecorded.Status.LastRefreshedAt.Time.Equal(aged.Time),
		"precondition: the conflicted write recorded nothing")

	// The retry records the refresh that already ran, then drops the Job.
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)

	var got spiceboxv1alpha1.WorkspaceSource
	require.NoError(t, c.Get(ctx, req.NamespacedName, &got))
	require.NotNil(t, got.Status.LastRefreshedAt)
	assert.True(t, got.Status.LastRefreshedAt.Time.After(aged.Time),
		"the retry must record the completed refresh: lastRefreshedAt %s is not after %s",
		got.Status.LastRefreshedAt.Time, aged.Time)
	ready := conditions.Find(got.Status.Conditions, spiceboxv1alpha1.WorkspaceSourceConditionReady)
	if assert.NotNil(t, ready) {
		assert.Equal(t, spiceboxv1alpha1.ReasonWorkspaceSourceMaterialized, ready.Reason,
			"a recorded refresh is no longer Refreshing")
	}
	var gone batchv1.Job
	assert.True(t, apierrors.IsNotFound(c.Get(ctx, refreshKey, &gone)),
		"once the refresh is recorded the succeeded Job is cleaned up, not left to be counted again")
}
