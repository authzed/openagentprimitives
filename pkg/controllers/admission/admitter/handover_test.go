package admitter

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/admission"
)

// The fixtures: "old" is a conversation's session, "new" the session that
// replaces it (a restart, continuation or takeover child), and "newcomer" an
// unrelated session that joined the line BEFORE the replacement did — the one
// a replacement would wait behind if it queued like any new session.

// handedOver is a replaced session as the AgentSession reconciler leaves it
// when it held admission: superseded by successor (so terminal), with
// Admitted=False/HandedOver stamped `ago` before the pass.
func handedOver(name, successor string, ago time.Duration) *spiceboxv1alpha1.AgentSession {
	s := waitingSession(name, -time.Hour)
	s.Status.Phase = spiceboxv1alpha1.AgentSessionPhaseSucceeded
	s.Status.SupersededBy = successor
	s.Status.Conditions = []metav1.Condition{{
		Type: spiceboxv1alpha1.AgentSessionConditionAdmitted, Status: metav1.ConditionFalse,
		Reason: spiceboxv1alpha1.ReasonAdmissionHandedOver, LastTransitionTime: metav1.NewTime(passTime.Add(-ago)),
	}}
	return s
}

// replacementOf is a session that replaces predecessor, waiting at the gate
// since baseTime+offset.
func replacementOf(name, predecessor string, offset time.Duration) *spiceboxv1alpha1.AgentSession {
	s := waitingSession(name, offset)
	s.Spec.ForkedFrom = predecessor
	return s
}

// notYetAtGate makes s a session still booting toward the gate: Pending, with
// no Admitted condition.
func notYetAtGate(s *spiceboxv1alpha1.AgentSession) *spiceboxv1alpha1.AgentSession {
	s.Status.Conditions = nil
	return s
}

func assertInherited(t *testing.T, s *spiceboxv1alpha1.AgentSession, from string) {
	t.Helper()
	cond := meta.FindStatusCondition(s.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionAdmitted)
	if assert.NotNil(t, cond, "%s: Admitted condition", s.Name) {
		assert.Equal(t, metav1.ConditionTrue, cond.Status, "%s: Admitted status", s.Name)
		assert.Equal(t, spiceboxv1alpha1.ReasonAdmissionInherited, cond.Reason, "%s: Admitted reason", s.Name)
	}
	assert.Equal(t, &spiceboxv1alpha1.AdmissionHandover{From: from, Outcome: spiceboxv1alpha1.AdmissionHandoverInherited},
		s.Status.AdmissionHandover, "%s: the handover is recorded with the admission", s.Name)
	assert.Nil(t, s.Status.Admission, "%s: an admitted session holds no line position", s.Name)
}

func assertWaiting(t *testing.T, s *spiceboxv1alpha1.AgentSession, why string) {
	t.Helper()
	assert.False(t, admission.IsAdmitted(s), "%s must still be waiting: %s", s.Name, why)
}

func queueAgain(t *testing.T, c client.Client, name string) {
	t.Helper()
	s := getSession(t, c, name)
	s.Status.Phase = spiceboxv1alpha1.AgentSessionPhasePending
	meta.SetStatusCondition(&s.Status.Conditions, metav1.Condition{
		Type: spiceboxv1alpha1.AgentSessionConditionAdmitted, Status: metav1.ConditionFalse,
		Reason: spiceboxv1alpha1.ReasonAdmissionQueued, LastTransitionTime: metav1.NewTime(passTime),
	})
	require.NoError(t, c.Status().Update(context.Background(), s), "queue %s again", name)
}

// TestAdmitterHandover covers one pass over each state a handover can be
// found in. The cluster has room for exactly one session unless a case says
// otherwise, so "who is admitted" is "who got the room".
func TestAdmitterHandover(t *testing.T) {
	const cpus2 = 2
	cases := []struct {
		name string
		room int
		objs []client.Object
		// demand overrides oneCPUDemand, for a replacement of another shape.
		demand func(ctx context.Context, sess *spiceboxv1alpha1.AgentSession) (admission.Demand, error)
		check  func(t *testing.T, c client.Client)
	}{
		{
			name: "full cluster, replacement at the gate behind an older newcomer: the replacement takes the old session's room, the newcomer keeps waiting",
			objs: []client.Object{
				handedOver("old", "new", 10*time.Second), replacementOf("new", "old", time.Minute), waitingSession("newcomer", 0),
			},
			check: func(t *testing.T, c client.Client) {
				assertInherited(t, getSession(t, c, "new"), "old")
				assertPosition(t, getSession(t, c, "newcomer"), 1, 1)
			},
		},
		{
			name: "replacement not at the gate yet: the old session's room is kept for it, not given to the newcomer",
			objs: []client.Object{
				handedOver("old", "new", 10*time.Second), notYetAtGate(replacementOf("new", "old", time.Minute)), waitingSession("newcomer", 0),
			},
			check: func(t *testing.T, c client.Client) {
				assertWaiting(t, getSession(t, c, "newcomer"), "the room is owed to the replacement")
				assert.Nil(t, getSession(t, c, "new").Status.AdmissionHandover, "nothing is settled before the replacement arrives")
			},
		},
		{
			name: "replacement under an active hold: not admitted while held, and its room is still kept",
			objs: []client.Object{
				handedOver("old", "new", 10*time.Second), replacementOf("new", "old", time.Minute), waitingSession("newcomer", 0),
				holdOn("new", spiceboxv1alpha1.SessionHoldPhaseActive),
			},
			check: func(t *testing.T, c client.Client) {
				assertWaiting(t, getSession(t, c, "new"), "it is held")
				assertWaiting(t, getSession(t, c, "newcomer"), "the room is owed to the replacement")
			},
		},
		{
			name: "offer older than the handover window: the room goes back to the line and the late replacement queues behind the newcomer",
			objs: []client.Object{
				handedOver("old", "new", handoverWindow+time.Second), replacementOf("new", "old", time.Minute), waitingSession("newcomer", 0),
			},
			check: func(t *testing.T, c client.Client) {
				assertAdmitted(t, getSession(t, c, "newcomer"))
				late := getSession(t, c, "new")
				assertPosition(t, late, 1, 1)
				assert.Nil(t, late.Status.AdmissionHandover, "an expired offer settles nothing")
			},
		},
		{
			name: "old session held no admission when it was replaced (asleep): nothing to take over, the replacement queues in its own place",
			objs: []client.Object{
				func() *spiceboxv1alpha1.AgentSession {
					s := handedOver("old", "new", 10*time.Second)
					s.Status.Conditions[0].Reason = spiceboxv1alpha1.ReasonAdmissionReclaimed
					return s
				}(),
				replacementOf("new", "old", time.Minute), waitingSession("newcomer", 0),
			},
			check: func(t *testing.T, c client.Client) {
				assertAdmitted(t, getSession(t, c, "newcomer"))
				assertPosition(t, getSession(t, c, "new"), 1, 1)
			},
		},
		{
			name: "old session never had an Admitted condition: nothing to take over",
			objs: []client.Object{
				func() *spiceboxv1alpha1.AgentSession {
					s := handedOver("old", "new", 10*time.Second)
					s.Status.Conditions = nil
					return s
				}(),
				replacementOf("new", "old", time.Minute), waitingSession("newcomer", 0),
			},
			check: func(t *testing.T, c client.Client) {
				assertAdmitted(t, getSession(t, c, "newcomer"))
				assertPosition(t, getSession(t, c, "new"), 1, 1)
			},
		},
		{
			name: "old session deleted: no record to take over from, the replacement queues like any session",
			objs: []client.Object{replacementOf("new", "old", time.Minute), waitingSession("newcomer", 0)},
			check: func(t *testing.T, c client.Client) {
				assertAdmitted(t, getSession(t, c, "newcomer"))
				assertPosition(t, getSession(t, c, "new"), 1, 1)
			},
		},
		{
			name: "replacement deleted before it arrived: the room is owed to nobody and goes to the line",
			objs: []client.Object{handedOver("old", "new", 10*time.Second), waitingSession("newcomer", 0)},
			check: func(t *testing.T, c client.Client) {
				assertAdmitted(t, getSession(t, c, "newcomer"))
			},
		},
		{
			name: "two sessions claim the same old session: only the one it names takes over, the other queues",
			objs: []client.Object{
				handedOver("old", "new", 10*time.Second),
				replacementOf("claimant", "old", 30*time.Second), replacementOf("new", "old", time.Minute),
			},
			check: func(t *testing.T, c client.Client) {
				assertInherited(t, getSession(t, c, "new"), "old")
				other := getSession(t, c, "claimant")
				assertPosition(t, other, 1, 1)
				assert.Nil(t, other.Status.AdmissionHandover, "a session the old one does not name has no handover at all")
			},
		},
		{
			name: "the session the old one names does not name it back: no handover",
			objs: []client.Object{
				handedOver("old", "new", 10*time.Second), waitingSession("new", time.Minute), waitingSession("newcomer", 0),
			},
			check: func(t *testing.T, c client.Client) {
				assertAdmitted(t, getSession(t, c, "newcomer"))
				assert.Nil(t, getSession(t, c, "new").Status.AdmissionHandover)
			},
		},
		{
			name: "replacement already admitted in its own right: the offer is declined once, and the old session's room goes to the newcomer",
			room: cpus2,
			objs: []client.Object{
				handedOver("old", "new", 10*time.Second),
				func() *spiceboxv1alpha1.AgentSession {
					s := admittedRunning("new")
					s.Spec.ForkedFrom = "old"
					return s
				}(),
				waitingSession("newcomer", 0),
			},
			check: func(t *testing.T, c client.Client) {
				assert.Equal(t, &spiceboxv1alpha1.AdmissionHandover{
					From: "old", Outcome: spiceboxv1alpha1.AdmissionHandoverNotInherited, Reason: spiceboxv1alpha1.AdmissionHandoverReasonAlreadyAdmitted,
				}, getSession(t, c, "new").Status.AdmissionHandover)
				assertAdmitted(t, getSession(t, c, "newcomer"))
			},
		},
		{
			name: "replacement needs more than the old session gives back (its class changed): declined, re-admitted through the line when it fits",
			objs: []client.Object{
				handedOver("old", "new", 10*time.Second), replacementOf("new", "old", time.Minute), waitingSession("newcomer", 0),
			},
			demand: func(ctx context.Context, sess *spiceboxv1alpha1.AgentSession) (admission.Demand, error) {
				d, err := oneCPUDemand(ctx, sess)
				if sess.Name == "new" {
					d.Pods[0].CPUMilli = 2000
				}
				return d, err
			},
			check: func(t *testing.T, c client.Client) {
				bigger := getSession(t, c, "new")
				assert.Equal(t, &spiceboxv1alpha1.AdmissionHandover{
					From: "old", Outcome: spiceboxv1alpha1.AdmissionHandoverNotInherited, Reason: spiceboxv1alpha1.AdmissionHandoverReasonDoesNotFit,
				}, bigger.Status.AdmissionHandover)
				assertWaiting(t, bigger, "its bigger set does not fit")
				assertAdmitted(t, getSession(t, c, "newcomer"))
			},
		},
		{
			name: "class capped at one session: the replacement takes the old session's slot, an older session of the class waits on the cap",
			objs: []client.Object{
				cappedClass(1), handedOver("old", "new", 10*time.Second), replacementOf("new", "old", time.Minute), waitingSession("newcomer", 0),
			},
			room: cpus2,
			check: func(t *testing.T, c client.Client) {
				assertInherited(t, getSession(t, c, "new"), "old")
				assertWaiting(t, getSession(t, c, "newcomer"), "the class's one slot went to the replacement")
			},
		},
		{
			name: "class capped at one session, replacement not at the gate yet: the old session's slot is kept for it",
			objs: []client.Object{
				cappedClass(1), handedOver("old", "new", 10*time.Second), notYetAtGate(replacementOf("new", "old", time.Minute)), waitingSession("newcomer", 0),
			},
			room: cpus2,
			check: func(t *testing.T, c client.Client) {
				assertWaiting(t, getSession(t, c, "newcomer"), "the class's one slot is owed to the replacement")
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			room := tc.room
			if room == 0 {
				room = 1
			}
			r, c, _ := newReconciler(t, true, roomFor(room), tc.objs...)
			if tc.demand != nil {
				r.Demand = tc.demand
			}
			runPass(t, r)
			tc.check(t, c)
		})
	}
}

// TestAdmitterHandoverSequences walks the handover through time: what each
// pass sees is whatever the last one — possibly run by another operator
// process — left on the objects.
func TestAdmitterHandoverSequences(t *testing.T) {
	// restarted is a fresh admitter over the same cluster: an operator
	// restart, or a new leader. It shares nothing with the one before it.
	restarted := func(r *Reconciler) *Reconciler {
		return &Reconciler{Client: r.Client, Capacity: r.Capacity, Enabled: true, Now: r.Now, Demand: r.Demand}
	}

	t.Run("old session still running when the replacement reaches the gate: nobody is admitted into its room until it is superseded, then the replacement is", func(t *testing.T) {
		old := warmIdleSession("old", time.Minute)
		r, c, _ := newReconciler(t, true, roomFor(1), old, replacementOf("new", "old", time.Minute), waitingSession("newcomer", 0))
		runPass(t, r)
		assertWaiting(t, getSession(t, c, "new"), "the old session still holds the room")
		assertWaiting(t, getSession(t, c, "newcomer"), "the old session still holds the room")

		// The AgentSession reconciler supersedes it: one status write.
		cur := getSession(t, c, "old")
		cur.Status.Phase = spiceboxv1alpha1.AgentSessionPhaseSucceeded
		cur.Status.SupersededBy = "new"
		meta.SetStatusCondition(&cur.Status.Conditions, metav1.Condition{
			Type: spiceboxv1alpha1.AgentSessionConditionAdmitted, Status: metav1.ConditionFalse,
			Reason: spiceboxv1alpha1.ReasonAdmissionHandedOver, LastTransitionTime: metav1.NewTime(passTime),
		})
		require.NoError(t, c.Status().Update(context.Background(), cur), "supersede the old session")

		runPass(t, r)
		assertInherited(t, getSession(t, c, "new"), "old")
		assertWaiting(t, getSession(t, c, "newcomer"), "the room went to the replacement")
	})

	t.Run("operator restarts between the offer and the replacement's arrival, and again after the takeover: one takeover, no second write", func(t *testing.T) {
		r, c, patches := newReconciler(t, true, roomFor(1),
			handedOver("old", "new", 10*time.Second), notYetAtGate(replacementOf("new", "old", time.Minute)), waitingSession("newcomer", 0))
		runPass(t, r)
		assertWaiting(t, getSession(t, c, "newcomer"), "the room is owed to the replacement")

		r = restarted(r)
		runPass(t, r)
		assertWaiting(t, getSession(t, c, "newcomer"), "a restarted operator reads the same offer from the objects")

		queueAgain(t, c, "new")
		r = restarted(r)
		runPass(t, r)
		assertInherited(t, getSession(t, c, "new"), "old")

		before := patches.Load()
		r = restarted(r)
		runPass(t, r)
		runPass(t, r)
		assert.Equal(t, before, patches.Load(), "a settled handover is not written again")
		assertWaiting(t, getSession(t, c, "newcomer"), "the replacement holds the room now")
	})

	t.Run("a taken-over admission is taken over once: released and queued again inside the window, the replacement waits its turn", func(t *testing.T) {
		r, c, _ := newReconciler(t, true, roomFor(1), handedOver("old", "new", 10*time.Second), replacementOf("new", "old", time.Minute))
		runPass(t, r)
		assertInherited(t, getSession(t, c, "new"), "old")

		// It gives its pods back and returns to the line while the old
		// session's offer is still inside the window; an older session is
		// waiting by then.
		queueAgain(t, c, "new")
		require.NoError(t, c.Create(context.Background(), waitingSession("newcomer", 0)))
		runPass(t, r)
		assertAdmitted(t, getSession(t, c, "newcomer"))
		again := getSession(t, c, "new")
		assertWaiting(t, again, "it already took the old session's admission over once")
		assert.Equal(t, spiceboxv1alpha1.AdmissionHandoverInherited, again.Status.AdmissionHandover.Outcome, "the record of the first takeover stands")
	})

	t.Run("a declined offer stays declined: the room is not kept for the replacement afterwards", func(t *testing.T) {
		grown := true
		r, c, _ := newReconciler(t, true, roomFor(1), handedOver("old", "new", 10*time.Second), replacementOf("new", "old", time.Minute))
		r.Demand = func(ctx context.Context, sess *spiceboxv1alpha1.AgentSession) (admission.Demand, error) {
			d, err := oneCPUDemand(ctx, sess)
			if sess.Name == "new" && grown {
				d.Pods[0].CPUMilli = 2000
			}
			return d, err
		}
		runPass(t, r)
		require.Equal(t, spiceboxv1alpha1.AdmissionHandoverNotInherited, getSession(t, c, "new").Status.AdmissionHandover.Outcome)

		// The class is edited back and an older session joins. The offer was
		// settled, so the replacement is an ordinary candidate behind it.
		grown = false
		require.NoError(t, c.Create(context.Background(), waitingSession("newcomer", 0)))
		runPass(t, r)
		assertAdmitted(t, getSession(t, c, "newcomer"))
		assertWaiting(t, getSession(t, c, "new"), "its handover was declined, once")
	})

	t.Run("the takeover write loses a conflict: nothing lands, the room is not given away, and the next pass takes over", func(t *testing.T) {
		r, c, _ := newReconciler(t, true, roomFor(1),
			handedOver("old", "new", 10*time.Second), replacementOf("new", "old", time.Minute), waitingSession("newcomer", 0))
		refuse := true
		r.Client = interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
			SubResourcePatch: func(ctx context.Context, cl client.Client, sub string, obj client.Object, p client.Patch, opts ...client.SubResourcePatchOption) error {
				data, derr := p.Data(obj)
				require.NoError(t, derr)
				if refuse && obj.GetName() == "new" && strings.Contains(string(data), "admissionHandover") {
					return apierrors.NewConflict(schema.GroupResource{Resource: "agentsessions"}, obj.GetName(), errors.New("the object has been modified"))
				}
				return cl.SubResource(sub).Patch(ctx, obj, p, opts...)
			},
		})
		_, err := r.Reconcile(context.Background(), reconcile.Request{NamespacedName: Key})
		require.Error(t, err, "the pass reports the write it could not land")
		lost := getSession(t, c, "new")
		assertWaiting(t, lost, "the takeover did not land")
		assert.Nil(t, lost.Status.AdmissionHandover, "neither half of the takeover landed")
		assertWaiting(t, getSession(t, c, "newcomer"), "the room was reserved for the replacement on that pass")

		refuse = false
		runPass(t, r)
		assertInherited(t, getSession(t, c, "new"), "old")
		assertWaiting(t, getSession(t, c, "newcomer"), "the room went to the replacement")
	})

	t.Run("the old session's pod is still standing on a full node: the replacement is admitted against the room that pod is giving back", func(t *testing.T) {
		// A real node model this time: one 2-CPU node, the old session's pod
		// and another session's pod bound to it.
		other := admittedRunning("other")
		r, c, _ := newReconciler(t, true, nil,
			cpuNode(2), boundRunnerPod("old"), boundRunnerPod("other"), other,
			handedOver("old", "new", 10*time.Second), replacementOf("new", "old", time.Minute), waitingSession("newcomer", 0))
		r.Capacity = admission.KubeCapacitySource{Reader: c}
		runPass(t, r)
		assertInherited(t, getSession(t, c, "new"), "old")
		assertWaiting(t, getSession(t, c, "newcomer"), "the node is full: the only room is the one the old session's pod gives back")

		// The pod is reaped and the replacement's own pod is not up yet: its
		// room is reserved, so the newcomer still does not fit.
		require.NoError(t, c.Delete(context.Background(), boundRunnerPod("old")))
		runPass(t, r)
		assertWaiting(t, getSession(t, c, "newcomer"), "the replacement's unplaced pod is reserved")
	})

	t.Run("admission disabled: everyone waiting is admitted at once and no handover is recorded", func(t *testing.T) {
		r, c, _ := newReconciler(t, false, roomFor(1),
			handedOver("old", "new", 10*time.Second), replacementOf("new", "old", time.Minute), waitingSession("newcomer", 0))
		runPass(t, r)
		assertAdmitted(t, getSession(t, c, "newcomer"))
		got := getSession(t, c, "new")
		assertAdmitted(t, got)
		assert.Nil(t, got.Status.AdmissionHandover)
	})
}
