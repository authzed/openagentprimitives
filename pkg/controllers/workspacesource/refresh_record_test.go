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

// TestRefreshSucceeded_CleanupDeleteFails_LeftoverJobIsNotCountedAgain — once a
// refresh is recorded its succeeded Job is deleted, and that delete can fail.
// The Job is then still there, still succeeded, when the next refresh comes
// due, and the controller used to take it for that refresh's result: it
// stamped a new lastRefreshedAt without pulling anything, and the base went a
// whole interval stale with status saying otherwise. The leftover must be
// cleared and a real refresh Job started in its place.
func TestRefreshSucceeded_CleanupDeleteFails_LeftoverJobIsNotCountedAgain(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, batchv1.AddToScheme(scheme))
	require.NoError(t, spiceboxv1alpha1.AddToScheme(scheme))

	firstDue := metav1.NewTime(time.Now().Add(-10 * time.Minute).Truncate(time.Second))
	ws := &spiceboxv1alpha1.WorkspaceSource{
		ObjectMeta: metav1.ObjectMeta{Name: "demo-source", Namespace: "default", Generation: 1},
		Spec: spiceboxv1alpha1.WorkspaceSourceSpec{
			Source: spiceboxv1alpha1.WorkspaceSourceRef{Kind: "git", Locator: "https://example.com/o/r.git", Ref: "main"},
			Base:   spiceboxv1alpha1.WorkspaceBase{Refresh: "1m"},
		},
		Status: spiceboxv1alpha1.WorkspaceSourceStatus{LastRefreshedAt: &firstDue},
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
	// The refresh Job the controller itself would have created for the first
	// due refresh, already finished.
	refreshJob := BuildRefreshJob(ws, BaseClaimName(ws), "", "busybox:1.36", nil)
	refreshJob.Status.Succeeded = 1

	deleteFails := true
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(ws, basePVC, matJob, refreshJob).
		WithStatusSubresource(&spiceboxv1alpha1.WorkspaceSource{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if deleteFails && obj.GetName() == RefreshJobName(ws) {
					return apierrors.NewServiceUnavailable("apiserver unavailable")
				}
				return cl.Delete(ctx, obj, opts...)
			},
		}).Build()

	r := &Reconciler{Client: c, BaseStorageClass: "standard", MaterializeImage: "busybox:1.36"}
	ctx := context.Background()
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ws)}
	refreshKey := client.ObjectKey{Namespace: "default", Name: RefreshJobName(ws)}

	// The first refresh is recorded, but its Job cannot be cleaned up.
	_, err := r.Reconcile(ctx, req)
	require.NoError(t, err, "a failed cleanup delete is logged, not returned")
	var recorded spiceboxv1alpha1.WorkspaceSource
	require.NoError(t, c.Get(ctx, req.NamespacedName, &recorded))
	require.NotNil(t, recorded.Status.LastRefreshedAt)
	require.True(t, recorded.Status.LastRefreshedAt.Time.After(firstDue.Time), "precondition: the first refresh was recorded")
	var leftover batchv1.Job
	require.NoError(t, c.Get(ctx, refreshKey, &leftover), "precondition: the succeeded Job survived its failed delete")

	// An interval later the next refresh is due, and the leftover is still
	// there. Deletes work again.
	secondDue := metav1.NewTime(time.Now().Add(-2 * time.Minute).Truncate(time.Second))
	recorded.Status.LastRefreshedAt = &secondDue
	require.NoError(t, c.Status().Update(ctx, &recorded))
	deleteFails = false

	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	var afterLeftover spiceboxv1alpha1.WorkspaceSource
	require.NoError(t, c.Get(ctx, req.NamespacedName, &afterLeftover))
	require.NotNil(t, afterLeftover.Status.LastRefreshedAt)
	assert.True(t, afterLeftover.Status.LastRefreshedAt.Time.Equal(secondDue.Time),
		"a Job from the refresh already recorded must not be counted as the one now due: lastRefreshedAt moved from %s to %s with nothing pulled",
		secondDue.Time, afterLeftover.Status.LastRefreshedAt.Time)

	// With the leftover gone, the due refresh actually starts.
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	var fresh batchv1.Job
	require.NoError(t, c.Get(ctx, refreshKey, &fresh), "the due refresh must get a Job of its own")
	assert.Zero(t, fresh.Status.Succeeded, "the new refresh Job has not run yet")
	assert.Equal(t, secondDue.UTC().Format(time.RFC3339), fresh.Annotations[RefreshSinceAnnotation],
		"the new Job names the refresh it runs for")
	var pending spiceboxv1alpha1.WorkspaceSource
	require.NoError(t, c.Get(ctx, req.NamespacedName, &pending))
	require.NotNil(t, pending.Status.LastRefreshedAt)
	assert.True(t, pending.Status.LastRefreshedAt.Time.Equal(secondDue.Time),
		"lastRefreshedAt advances only when the new Job succeeds")
}

// TestRefreshDue_StaleCachedSource_DoesNotStartASecondRefresh — once a refresh
// is recorded its Job is deleted, and that delete triggers a reconcile. The
// Job's disappearance can reach the cache before the status write that
// recorded the refresh does, so that reconcile reads a WorkspaceSource that
// still looks due, with no Job in sight: the same picture as a refresh that
// has yet to start. Starting one would pull a second time for a refresh
// already done. The live copy says otherwise, and it is the one that counts.
func TestRefreshDue_StaleCachedSource_DoesNotStartASecondRefresh(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, batchv1.AddToScheme(scheme))
	require.NoError(t, spiceboxv1alpha1.AddToScheme(scheme))

	// What the apiserver holds: the refresh was just recorded.
	recorded := metav1.NewTime(time.Now().Truncate(time.Second))
	ws := &spiceboxv1alpha1.WorkspaceSource{
		ObjectMeta: metav1.ObjectMeta{Name: "demo-source", Namespace: "default", Generation: 1},
		Spec: spiceboxv1alpha1.WorkspaceSourceSpec{
			Source: spiceboxv1alpha1.WorkspaceSourceRef{Kind: "git", Locator: "https://example.com/o/r.git", Ref: "main"},
			Base:   spiceboxv1alpha1.WorkspaceBase{Refresh: "1m"},
		},
		Status: spiceboxv1alpha1.WorkspaceSourceStatus{LastRefreshedAt: &recorded},
	}
	conditions.SetTrue(ws, &ws.Status.Conditions, spiceboxv1alpha1.WorkspaceSourceConditionReady,
		spiceboxv1alpha1.ReasonWorkspaceSourceMaterialized)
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
	live := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(ws, basePVC, matJob). // no refresh Job: it was already deleted
		WithStatusSubresource(&spiceboxv1alpha1.WorkspaceSource{}).
		Build()

	// What the cache holds: the WorkspaceSource from before that status write —
	// an older resourceVersion, lastRefreshedAt still two minutes back.
	beforeWrite := metav1.NewTime(time.Now().Add(-2 * time.Minute).Truncate(time.Second))
	cached := interceptor.NewClient(live, interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := cl.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if stale, ok := obj.(*spiceboxv1alpha1.WorkspaceSource); ok {
				stale.Status.LastRefreshedAt = &beforeWrite
				stale.ResourceVersion = "1"
			}
			return nil
		},
	})

	r := &Reconciler{Client: cached, APIReader: live, BaseStorageClass: "standard", MaterializeImage: "busybox:1.36"}
	ctx := context.Background()
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ws)}

	_, err := r.Reconcile(ctx, req)
	assert.True(t, apierrors.IsConflict(err),
		"a reconcile working from a stale copy must end in a conflict so it is retried; got %v", err)

	var started batchv1.Job
	gerr := live.Get(ctx, client.ObjectKey{Namespace: "default", Name: RefreshJobName(ws)}, &started)
	assert.True(t, apierrors.IsNotFound(gerr),
		"no refresh Job may be started from a stale copy of a source whose refresh is already recorded; get returned %v", gerr)

	var got spiceboxv1alpha1.WorkspaceSource
	require.NoError(t, live.Get(ctx, req.NamespacedName, &got))
	require.NotNil(t, got.Status.LastRefreshedAt)
	assert.True(t, got.Status.LastRefreshedAt.Time.Equal(recorded.Time), "the recorded refresh must be left as it is")
}
