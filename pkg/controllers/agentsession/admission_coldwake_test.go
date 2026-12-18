// pkg/controllers/agentsession/admission_coldwake_test.go
//
// A wake's own reconcile pass runs with the session still Idle, so the
// admission gate (which gates a booting phase) does not see it — but the
// sidecar and detector stages do, and they sit above the wake handler. A
// session resuming with no admission must therefore have its wake consumed
// before those stages, or it would stand up its detector pods and wait on
// them before it had rejoined its line. Uses the detector fixtures from
// parkedidle_detector_test.go: a detector reaches pod creation on a
// fake-client reconcile, where a secret-gated sidecar does not.
package agentsession

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/admission"
	"github.com/authzed/openagentprimitives/pkg/memory"
)

func TestAdmissionGate_WakeCreatesNoPodsBeforeAdmission(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	sleptAt := metav1.NewTime(now.Add(-time.Minute))

	cases := []struct {
		name    string
		enabled bool
		// slept marks the session's pods as reaped by the idle sleep.
		slept bool
		// admitted is the Admitted condition the session carries, nil for none.
		admitted *metav1.Condition
		// wantDetectorPod is whether the wake's passes may create the detector.
		wantDetectorPod bool
		wantQueued      bool
	}{
		{
			name:    "slept and released, woken with admission on: wake consumed, queued, no detector pod",
			enabled: true, slept: true,
			admitted: &metav1.Condition{
				Type: spiceboxv1alpha1.AgentSessionConditionAdmitted, Status: metav1.ConditionFalse,
				Reason: spiceboxv1alpha1.ReasonAdmissionReclaimed, LastTransitionTime: sleptAt,
			},
			wantQueued: true,
		},
		{
			name:    "slept before admission knew of it, woken with admission on: wake consumed, queued, no detector pod",
			enabled: true, slept: true,
			wantQueued: true,
		},
		{
			name:    "warm wake, still admitted: detector pod provisioned on the wake's pass as before",
			enabled: true,
			admitted: &metav1.Condition{
				Type: spiceboxv1alpha1.AgentSessionConditionAdmitted, Status: metav1.ConditionTrue,
				Reason: spiceboxv1alpha1.ReasonAdmitted, LastTransitionTime: sleptAt,
			},
			wantDetectorPod: true,
		},
		{
			name:  "slept, woken with admission off: detector pod provisioned on the wake's pass as before",
			slept: true, wantDetectorPod: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess := newParkedIdleDetectorSession("s1", "cls-nobundle", now)
			if tc.slept {
				sess.Status.SleptAt = &sleptAt
			}
			if tc.admitted != nil {
				sess.Status.Conditions = append(sess.Status.Conditions, *tc.admitted)
			}
			sess.Annotations = map[string]string{
				spiceboxv1alpha1.AnnotationWakeRequestedAt: now.Add(-time.Second).Format(time.RFC3339Nano),
			}
			r, c := newDetectorReconciler(t, now, sess, noBundleDetectorClass(), detectorClusterSettings(t))
			r.AdmissionEnabled = tc.enabled

			ctx := memory.WithSystemApproval(context.Background(), "test")
			key := types.NamespacedName{Namespace: "default", Name: "s1"}
			for pass := range 3 {
				_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
				require.NoError(t, err, "reconcile pass %d", pass)
			}

			var pod corev1.Pod
			err := c.Get(ctx, types.NamespacedName{Namespace: "default", Name: detectorPodName("s1")}, &pod)
			if tc.wantDetectorPod {
				require.NoError(t, err, "detector pod must be provisioned")
			} else {
				assert.True(t, apierrors.IsNotFound(err), "no detector pod before admission; got err=%v", err)
			}

			var got spiceboxv1alpha1.AgentSession
			require.NoError(t, c.Get(ctx, key, &got), "Get after reconciles")
			assert.Equal(t, tc.wantQueued, admission.IsQueued(&got), "in line for the admitter")
			if tc.wantQueued {
				assert.Equal(t, spiceboxv1alpha1.AgentSessionPhasePending, got.Status.Phase, "the wake was consumed")
				assert.Nil(t, got.Status.SleptAt, "SleptAt cleared by the wake")
			}
		})
	}
}
