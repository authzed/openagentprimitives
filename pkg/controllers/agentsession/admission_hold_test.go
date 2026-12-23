// pkg/controllers/agentsession/admission_hold_test.go
//
// A SessionHold on a session that is waiting in its admission line. The gate
// ends the reconcile pass for such a session, so the hold is settled ahead of
// it: the session is parked Held and taken out of its line (so it is not
// admitted, and its wait does not run out, while held), and when the hold is
// released it is queued afresh — in the place it had, with a new wait.
package agentsession_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/admission"
	"github.com/authzed/openagentprimitives/pkg/controllers/agentsession"
)

// setHoldPhase replaces the named SessionHold with one at phase, the way a
// human's release (or a fresh trip) changes what the reconciler lists.
func setHoldPhase(t *testing.T, c client.Client, hold *spiceboxv1alpha1.SessionHold, phase string) {
	t.Helper()
	ctx := context.Background()
	var cur spiceboxv1alpha1.SessionHold
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(hold), &cur), "get SessionHold")
	cur.Status.Phase = phase
	if phase == spiceboxv1alpha1.SessionHoldPhaseReleased {
		cur.Status.ReleasedBy = "user:approver-1"
	} else {
		cur.Status.ReleasedBy = ""
	}
	require.NoError(t, c.Status().Update(ctx, &cur), "set SessionHold phase %s", phase)
}

func admittedCond(sess *spiceboxv1alpha1.AgentSession) *metav1.Condition {
	return apimeta.FindStatusCondition(sess.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionAdmitted)
}

func TestAdmissionGate_HoldOnQueuedSession(t *testing.T) {
	codeBundle := spiceboxv1alpha1.ToolBundle{Name: "code", Class: "toolbelt"}
	created := time.Now().UTC().Truncate(time.Second).Add(-10 * time.Minute)

	directHold := func(*spiceboxv1alpha1.AgentSession) *spiceboxv1alpha1.SessionHold {
		return &spiceboxv1alpha1.SessionHold{
			ObjectMeta: metav1.ObjectMeta{Name: "h1", Namespace: "default"},
			Spec: spiceboxv1alpha1.SessionHoldSpec{
				SessionRef: spiceboxv1alpha1.NamespacedRef{Namespace: "default", Name: "s1"},
				Reason:     "denial streak",
			},
			Status: spiceboxv1alpha1.SessionHoldStatus{Phase: spiceboxv1alpha1.SessionHoldPhaseActive},
		}
	}
	// cascadedHold is the hold the SessionHold controller cascades onto a
	// delegated child when its root is held: labelled for its originating
	// hold, sourced "cascade/…", and owned by the child itself.
	cascadedHold := func(sess *spiceboxv1alpha1.AgentSession) *spiceboxv1alpha1.SessionHold {
		sess.Spec.Parent = &spiceboxv1alpha1.NamespacedRef{Namespace: "default", Name: "root"}
		sess.Labels = map[string]string{spiceboxv1alpha1.LabelDelegationRoot: "root"}
		h := directHold(sess)
		h.Labels = map[string]string{spiceboxv1alpha1.LabelCascadeOf: "root-hold"}
		h.Spec.Source = "cascade/root-hold"
		h.Spec.Reason = "cascaded from root"
		h.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: spiceboxv1alpha1.SchemeGroupVersion.String(), Kind: "AgentSession", Name: sess.Name, UID: types.UID("uid-s1"),
		}}
		return h
	}

	cases := []struct {
		name string
		hold func(*spiceboxv1alpha1.AgentSession) *spiceboxv1alpha1.SessionHold
	}{
		{name: "a hold placed directly on the waiting session: parked out of its line, then queued afresh on release", hold: directHold},
		{name: "a hold cascaded onto a waiting delegated child: parked out of its line, then queued afresh on release", hold: cascadedHold},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := created.Add(10 * time.Minute)
			clock := func() time.Time { return now }

			sess := sessionCreatedAt("s1", "ac1", created)
			sess.Status.Phase = spiceboxv1alpha1.AgentSessionPhasePending
			// In line since its creation, with the wait-in-line notice posted.
			withAdmittedCondition(sess, metav1.ConditionFalse, spiceboxv1alpha1.ReasonAdmissionQueued, created)
			sess.Status.Conditions = append(sess.Status.Conditions, metav1.Condition{
				Type: spiceboxv1alpha1.AgentSessionConditionCapacityHold, Status: metav1.ConditionTrue,
				Reason: spiceboxv1alpha1.ReasonCapacityHoldWaitingAdmission, LastTransitionTime: metav1.NewTime(created),
			})
			hold := tc.hold(sess)
			// The delegation root a cascaded child's settings resolve through.
			root := sessionCreatedAt("root", "ac1", created.Add(-time.Hour))
			r, c := fakeReconciler(t, clock, classWithBundle("ac1", codeBundle), root, sess, hold)
			r.AdmissionEnabled = true

			noPods := func(got *spiceboxv1alpha1.AgentSession, when string) {
				t.Helper()
				assert.False(t, exists(t, c, agentsession.BundleSessionName(got, codeBundle), &spiceboxv1alpha1.SpiceboxSession{}), "%s: no bundle SpiceboxSession", when)
				assert.False(t, exists(t, c, agentsession.RunnerPodName(got), &corev1.Pod{}), "%s: no runner pod", when)
				var jobs corev1.PodList
				require.NoError(t, c.List(context.Background(), &jobs), "list pods")
				assert.Empty(t, jobs.Items, "%s: nothing was created for a session with nothing to snapshot or run", when)
			}

			// Held: visible exactly as a hold on a running session is, and out
			// of the line.
			runReconciles(t, r, "s1", 2)
			held := getSession(t, c, "s1")
			require.Equal(t, spiceboxv1alpha1.AgentSessionPhaseHeld, held.Status.Phase, "the hold parks the waiting session")
			assert.False(t, admission.IsQueued(&held), "a held session is not in line, so the admitter cannot admit it")
			heldCond := admittedCond(&held)
			require.NotNil(t, heldCond, "Admitted condition")
			assert.Equal(t, spiceboxv1alpha1.ReasonAdmissionReclaimed, heldCond.Reason)
			assert.False(t, apimeta.IsStatusConditionTrue(held.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionCapacityHold),
				"the wait-in-line notice is released with the place in line")
			var stamped spiceboxv1alpha1.SessionHold
			require.NoError(t, c.Get(context.Background(), client.ObjectKeyFromObject(hold), &stamped))
			assert.NotNil(t, stamped.Status.TrippedAt, "the hold is stamped as observed")
			assert.Equal(t, spiceboxv1alpha1.SessionHoldPhaseActive, stamped.Status.Phase)
			assert.Equal(t, "held: "+hold.Spec.Reason, stamped.Status.Containment, "no snapshot was attempted, so none is reported failed")
			noPods(&held, "held")

			// Held far past the capacity-hold timeout: the wait is paused, not
			// running out, and nothing about the park is rewritten.
			now = now.Add(5 * time.Hour)
			runReconciles(t, r, "s1", 3)
			still := getSession(t, c, "s1")
			assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseHeld, still.Status.Phase, "still held, not failed for time spent held")
			assert.Empty(t, still.Status.FailureReason)
			assert.True(t, heldCond.LastTransitionTime.Equal(&admittedCond(&still).LastTransitionTime), "the release is recorded once, not re-stamped by later passes")

			// Released and held again, three times over: each release queues
			// the session afresh at that moment, and its place in line (its
			// creation) never moves.
			for cycle := 1; cycle <= 3; cycle++ {
				now = now.Add(2 * time.Hour)
				setHoldPhase(t, c, hold, spiceboxv1alpha1.SessionHoldPhaseReleased)
				runReconciles(t, r, "s1", 3)
				back := getSession(t, c, "s1")
				require.Equal(t, spiceboxv1alpha1.AgentSessionPhasePending, back.Status.Phase, "cycle %d: released back to Pending, not failed", cycle)
				assert.True(t, admission.IsQueued(&back), "cycle %d: back in line", cycle)
				assert.True(t, now.Equal(admission.WaitingSince(&back)), "cycle %d: the wait restarts at the gate: want %v got %v", cycle, now, admission.WaitingSince(&back))
				assert.True(t, created.Equal(admission.JoinedAt(&back)), "cycle %d: its place in line is the one it had: want %v got %v", cycle, created, admission.JoinedAt(&back))
				noPods(&back, "released, not yet admitted")

				// Well inside the fresh wait: still waiting.
				now = now.Add(30 * time.Minute)
				runReconciles(t, r, "s1", 2)
				waiting := getSession(t, c, "s1")
				assert.Equal(t, spiceboxv1alpha1.AgentSessionPhasePending, waiting.Status.Phase, "cycle %d: waiting inside its fresh window", cycle)
				assert.True(t, now.Add(-30*time.Minute).Equal(admission.WaitingSince(&waiting)), "cycle %d: a later pass does not move the arrival", cycle)

				setHoldPhase(t, c, hold, spiceboxv1alpha1.SessionHoldPhaseActive)
				runReconciles(t, r, "s1", 2)
				again := getSession(t, c, "s1")
				require.Equal(t, spiceboxv1alpha1.AgentSessionPhaseHeld, again.Status.Phase, "cycle %d: held again", cycle)
				assert.False(t, admission.IsQueued(&again), "cycle %d: out of the line again", cycle)
			}

			// Finally released and admitted: it provisions like any admitted
			// session.
			now = now.Add(time.Hour)
			setHoldPhase(t, c, hold, spiceboxv1alpha1.SessionHoldPhaseReleased)
			runReconciles(t, r, "s1", 3)
			admit := getSession(t, c, "s1")
			require.True(t, admission.IsQueued(&admit), "queued before admission")
			apimeta.SetStatusCondition(&admit.Status.Conditions, metav1.Condition{
				Type: spiceboxv1alpha1.AgentSessionConditionAdmitted, Status: metav1.ConditionTrue,
				Reason: spiceboxv1alpha1.ReasonAdmitted, LastTransitionTime: metav1.NewTime(now),
			})
			require.NoError(t, c.Status().Update(context.Background(), &admit), "the admitter admits it")
			runReconciles(t, r, "s1", 2)
			final := getSession(t, c, "s1")
			assert.NotEqual(t, spiceboxv1alpha1.AgentSessionPhaseFailed, final.Status.Phase)
			assert.True(t, exists(t, c, agentsession.BundleSessionName(&final, codeBundle), &spiceboxv1alpha1.SpiceboxSession{}),
				"admitted once there is room: its bundle is created")
		})
	}
}

// A session held from its line that later ends — and is reaped or collected —
// gives back nothing: it never held admission, so its record is left exactly
// as the hold wrote it.
func TestAdmissionGate_TerminalReapOfSessionHeldFromItsLine(t *testing.T) {
	nowT := time.Date(2026, 11, 10, 17, 0, 0, 0, time.UTC)
	heldAt := nowT.Add(-2 * time.Hour)
	clock := func() time.Time { return nowT }

	sess := sessionCreatedAt("s1", "ac1", nowT.Add(-3*time.Hour))
	sess.Status.Phase = spiceboxv1alpha1.AgentSessionPhaseFailed
	finished := metav1.NewTime(nowT.Add(-time.Hour))
	sess.Status.FinishedAt = &finished
	withAdmittedCondition(sess, metav1.ConditionFalse, spiceboxv1alpha1.ReasonAdmissionReclaimed, heldAt)

	r, c := fakeReconciler(t, clock, sess)
	r.AdmissionEnabled = true
	runReconciles(t, r, "s1", 3)

	got := getSession(t, c, "s1")
	adm := admittedCond(&got)
	require.NotNil(t, adm, "Admitted condition")
	assert.Equal(t, metav1.ConditionFalse, adm.Status)
	assert.Equal(t, spiceboxv1alpha1.ReasonAdmissionReclaimed, adm.Reason)
	assert.True(t, heldAt.Equal(adm.LastTransitionTime.Time), "the reap releases nothing, so the condition is not re-stamped: want %v got %v", heldAt, adm.LastTransitionTime)
}
