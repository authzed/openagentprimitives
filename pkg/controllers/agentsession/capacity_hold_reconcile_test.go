// pkg/controllers/agentsession/capacity_hold_reconcile_test.go
//
// End-to-end over the reconciler: a bundle pod Pending on a capacity SHORTFALL
// is held past the ordinary 8m deadline instead of failing, and fails only once
// the hold runs out; a released hold restarts the ordinary deadline so a pod
// that just landed on a node is not failed during its image pull.
package agentsession_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
)

// The scheduler message the zap2 burst produced: one node excluded by volume
// affinity, the rest simply full.
const capacitySchedMsg = "0/6 nodes are available: 1 node(s) didn't match PersistentVolume's node affinity, " +
	"2 Insufficient memory, 5 Insufficient cpu."

func TestReconcileCapacityHold(t *testing.T) {
	nowT := time.Date(2026, 10, 28, 17, 0, 0, 0, time.UTC)

	cases := []struct {
		name        string
		elapsed     time.Duration // provisioning start → now
		holdTimeout time.Duration // Reconciler.CapacityHoldTimeout; 0 = default (1h)
		// pod builds the bundle pod; created is the provisioning start.
		pod func(created time.Time) *corev1.Pod
		// heldSince pre-seeds an active CapacityHold=True from this long ago.
		heldSince time.Duration
		// wasReady pre-seeds BundlesReady=True: the bundle regressed mid-session.
		wasReady bool

		wantFailed     bool
		wantHoldStatus metav1.ConditionStatus // "" = condition absent
		wantHoldReason string
		wantMsg        []string // substrings of the Failed (or CapacityHold) message
	}{
		{
			name:    "capacity shortfall past the 8m deadline: held, not failed, notice names the give-up time",
			elapsed: 10 * time.Minute,
			pod: func(c time.Time) *corev1.Pod {
				return pendingUnschedulablePod("s1-code-pod", "uid-1", c, capacitySchedMsg)
			},
			wantHoldStatus: metav1.ConditionTrue,
			wantHoldReason: spiceboxv1alpha1.ReasonCapacityHoldWaiting,
			wantMsg:        []string{"out of room", "gives up at 17:50 UTC"},
		},
		{
			name:    "capacity shortfall past the hold timeout: Failed/BundleFailed, hold HoldExpired, message names the wait",
			elapsed: 61 * time.Minute,
			pod: func(c time.Time) *corev1.Pod {
				return pendingUnschedulablePod("s1-code-pod", "uid-1", c, capacitySchedMsg)
			},
			wantFailed:     true,
			wantHoldStatus: metav1.ConditionFalse,
			wantHoldReason: spiceboxv1alpha1.ReasonCapacityHoldExpired,
			wantMsg:        []string{"waited 1h0m0s for cluster capacity", "Insufficient cpu"},
		},
		{
			name:        "hold disabled (negative timeout): fails at the ordinary deadline as before",
			elapsed:     10 * time.Minute,
			holdTimeout: -1,
			pod: func(c time.Time) *corev1.Pod {
				return pendingUnschedulablePod("s1-code-pod", "uid-1", c, capacitySchedMsg)
			},
			wantFailed: true,
			wantMsg:    []string{"did not become Ready within 8m0s", "Insufficient cpu"},
		},
		{
			name:    "non-capacity stall (taint only): not held, fails at the ordinary deadline",
			elapsed: 10 * time.Minute,
			pod: func(c time.Time) *corev1.Pod {
				return pendingUnschedulablePod("s1-code-pod", "uid-1", c,
					"0/6 nodes are available: 6 node(s) had untolerated taint(s).")
			},
			wantFailed: true,
			wantMsg:    []string{"did not become Ready within 8m0s", "untolerated taint"},
		},
		{
			name:    "mid-session regression short of capacity: not held (window already spent), fails as before",
			elapsed: 2 * time.Hour,
			pod: func(c time.Time) *corev1.Pod {
				return pendingUnschedulablePod("s1-code-pod", "uid-1", c, capacitySchedMsg)
			},
			wasReady:   true,
			wantFailed: true,
			wantMsg:    []string{"did not become Ready within 8m0s", "Insufficient cpu"},
		},
		{
			name:    "hold released 30m in (pod now scheduled, pulling): ordinary deadline restarts, not failed",
			elapsed: 30 * time.Minute,
			pod: func(c time.Time) *corev1.Pod {
				return pendingNoSchedFailurePod("s1-code-pod", c)
			},
			heldSince:      25 * time.Minute,
			wantHoldStatus: metav1.ConditionFalse,
			wantHoldReason: spiceboxv1alpha1.ReasonCapacityHoldReleased,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clock := func() time.Time { return nowT }
			started := nowT.Add(-tc.elapsed)

			ac := classWithBundle("ac1", spiceboxv1alpha1.ToolBundle{Name: "code", Class: "toolbelt"})
			sess := sessionCreatedAt("s1", "ac1", started)
			if tc.heldSince > 0 {
				sess.Status.Conditions = append(sess.Status.Conditions, metav1.Condition{
					Type:               spiceboxv1alpha1.AgentSessionConditionCapacityHold,
					Status:             metav1.ConditionTrue,
					Reason:             spiceboxv1alpha1.ReasonCapacityHoldWaiting,
					LastTransitionTime: metav1.NewTime(nowT.Add(-tc.heldSince)),
				})
			}
			if tc.wasReady {
				sess.Status.Conditions = append(sess.Status.Conditions, metav1.Condition{
					Type: spiceboxv1alpha1.AgentSessionConditionBundlesReady, Status: metav1.ConditionTrue,
					Reason: "AllBundlesReady", LastTransitionTime: metav1.NewTime(started.Add(time.Minute)),
				})
			}
			bundle := bundleWithPod("s1", "code", "s1-code-pod", started)

			r, c := fakeReconciler(t, clock, sessionLifetimeBundleClass(), ac, sess, bundle, tc.pod(started))
			r.CapacityHoldTimeout = tc.holdTimeout
			runReconciles(t, r, "s1", 5)

			got := getSession(t, c, "s1")
			hold := apimeta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionCapacityHold)
			if tc.wantHoldStatus == "" {
				assert.Nil(t, hold, "no CapacityHold condition for a session that was never held")
			} else if assert.NotNil(t, hold, "CapacityHold condition") {
				assert.Equal(t, tc.wantHoldStatus, hold.Status)
				assert.Equal(t, tc.wantHoldReason, hold.Reason)
			}

			if !tc.wantFailed {
				assert.NotEqual(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase, "session must not fail")
				if hold != nil && hold.Status == metav1.ConditionTrue {
					for _, s := range tc.wantMsg {
						assert.Contains(t, hold.Message, s)
					}
				}
				return
			}
			require.Equal(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase)
			assert.Equal(t, spiceboxv1alpha1.ReasonAgentSessionBundleFail, got.Status.FailureReason,
				"the reason token stays BundleFailed so a follow-up message still recovers")
			fc := apimeta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionFailed)
			require.NotNil(t, fc, "Failed condition set")
			for _, s := range tc.wantMsg {
				assert.Contains(t, fc.Message, s)
			}
		})
	}
}

// The detector twin: a content-guard detector Pending on a capacity shortfall
// is held past detectorReadyDeadline (5m) rather than failing closed.
func TestReconcileCapacityHold_Detector(t *testing.T) {
	nowT := time.Date(2026, 10, 28, 17, 0, 0, 0, time.UTC)
	clock := func() time.Time { return nowT }
	ac := classWithBundle("acd") // no bundles → straight to the detector gate
	sess := sessionCreatedAt("sd", "acd", nowT.Add(-12*time.Minute))
	det := notReadyDetectorPod("sd", "prompt-injection", nowT.Add(-10*time.Minute))
	det.Status.Phase = corev1.PodPending
	det.Status.Conditions = []corev1.PodCondition{{
		Type: corev1.PodScheduled, Status: corev1.ConditionFalse,
		Reason: corev1.PodReasonUnschedulable, Message: "0/3 nodes are available: 3 Insufficient cpu.",
	}}
	r, c := fakeReconciler(t, clock, ac, sess, detectorSettings(t), det)

	runReconciles(t, r, "sd", 5)

	got := getSession(t, c, "sd")
	assert.NotEqual(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase,
		"a detector short of capacity is held, not failed closed at 5m")
	hold := apimeta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionCapacityHold)
	require.NotNil(t, hold, "CapacityHold set for the stalled detector")
	assert.Equal(t, metav1.ConditionTrue, hold.Status)
}

// A detector lost from under a RUNNING session is not held: the content guard
// keeps its 5m fail-closed deadline mid-session, as a regressed bundle does.
func TestReconcileCapacityHold_DetectorMidSessionFailsClosed(t *testing.T) {
	nowT := time.Date(2026, 10, 28, 17, 0, 0, 0, time.UTC)
	clock := func() time.Time { return nowT }
	ac := classWithBundle("acd")
	sess := sessionCreatedAt("sd", "acd", nowT.Add(-2*time.Hour))
	sess.Status.Phase = spiceboxv1alpha1.AgentSessionPhaseRunning
	det := capacityStalledDetector("sd", nowT.Add(-10*time.Minute))
	r, c := fakeReconciler(t, clock, ac, sess, detectorSettings(t), det)

	runReconciles(t, r, "sd", 5)

	got := getSession(t, c, "sd")
	require.Equal(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase,
		"a running session's lost detector fails closed at the detector deadline")
	assert.Equal(t, spiceboxv1alpha1.ReasonAgentSessionContentGuardHalt, got.Status.FailureReason)
	assert.Nil(t, apimeta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionCapacityHold),
		"never held")
}

// With bundles Ready and a detector held, the stored hold condition stays put
// across passes: channelsd keys the once-per-episode "queued" notice on its
// transition time, so a time that moved while still held would re-post it.
func TestReconcileCapacityHold_StableAcrossPasses(t *testing.T) {
	nowT := time.Date(2026, 10, 28, 17, 0, 0, 0, time.UTC)
	clock := func() time.Time { return nowT }
	ac := classWithBundle("ac1", spiceboxv1alpha1.ToolBundle{Name: "code", Class: "toolbelt"})
	sess := sessionCreatedAt("s1", "ac1", nowT.Add(-12*time.Minute))
	bundle := bundleWithPod("s1", "code", "s1-code-pod", nowT.Add(-12*time.Minute))
	bundle.Status.Conditions = []metav1.Condition{{
		Type: spiceboxv1alpha1.SpiceboxSessionConditionReady, Status: metav1.ConditionTrue,
		Reason: "Ready", LastTransitionTime: metav1.NewTime(nowT.Add(-11 * time.Minute)),
	}}
	det := capacityStalledDetector("s1", nowT.Add(-10*time.Minute))
	r, c := fakeReconciler(t, clock, sessionLifetimeBundleClass(), ac, sess, bundle, detectorSettings(t), det)

	runReconciles(t, r, "s1", 3)
	first := apimeta.FindStatusCondition(getSession(t, c, "s1").Status.Conditions, spiceboxv1alpha1.AgentSessionConditionCapacityHold)
	require.NotNil(t, first, "the detector is held")
	require.Equal(t, metav1.ConditionTrue, first.Status)

	nowT = nowT.Add(time.Minute)
	runReconciles(t, r, "s1", 3)
	later := apimeta.FindStatusCondition(getSession(t, c, "s1").Status.Conditions, spiceboxv1alpha1.AgentSessionConditionCapacityHold)
	require.NotNil(t, later)
	assert.Equal(t, metav1.ConditionTrue, later.Status, "still held")
	assert.True(t, first.LastTransitionTime.Equal(&later.LastTransitionTime),
		"the hold's transition time must not move while it stays held")
}

func capacityStalledDetector(sessName string, created time.Time) *corev1.Pod {
	det := notReadyDetectorPod(sessName, "prompt-injection", created)
	det.Status.Phase = corev1.PodPending
	det.Status.Conditions = []corev1.PodCondition{{
		Type: corev1.PodScheduled, Status: corev1.ConditionFalse,
		Reason: corev1.PodReasonUnschedulable, Message: "0/3 nodes are available: 3 Insufficient cpu.",
	}}
	return det
}

// readyBundle is a bundle SpiceboxSession whose pod has landed and is Ready.
func readyBundle(sessName string, created, readyAt time.Time) *spiceboxv1alpha1.SpiceboxSession {
	b := bundleWithPod(sessName, "code", sessName+"-code-pod", created)
	b.Status.Conditions = []metav1.Condition{{
		Type: spiceboxv1alpha1.SpiceboxSessionConditionReady, Status: metav1.ConditionTrue,
		Reason: "Ready", LastTransitionTime: metav1.NewTime(readyAt),
	}}
	return b
}

// heldForBundles seeds an active bundle-stage CapacityHold=True from since.
func heldForBundles(sess *spiceboxv1alpha1.AgentSession, since time.Time) {
	sess.Status.Conditions = append(sess.Status.Conditions, metav1.Condition{
		Type:               spiceboxv1alpha1.AgentSessionConditionCapacityHold,
		Status:             metav1.ConditionTrue,
		Reason:             spiceboxv1alpha1.ReasonCapacityHoldWaiting,
		Message:            "gives up at 17:48 UTC",
		LastTransitionTime: metav1.NewTime(since),
	})
}

// Once the held bundles land, the hold must come down on that pass — even when
// a later, non-capacity provisioning stage (here: a tool AgentIdentity that does
// not exist yet) returns before the end of provisioning. A hold left True there
// keeps the "queued for capacity" state up, silences the stall watchdog, and
// lets the posted give-up time pass with nothing happening.
func TestReconcileCapacityHold_ReleasedWhenBundlesLandDespiteLaterWait(t *testing.T) {
	nowT := time.Date(2026, 10, 28, 17, 0, 0, 0, time.UTC)
	clock := func() time.Time { return nowT }
	ac := classWithBundle("ac1", spiceboxv1alpha1.ToolBundle{Name: "code", Class: "toolbelt"})
	ac.Spec.AgentIdentity = "not-created-yet"
	sess := sessionCreatedAt("s1", "ac1", nowT.Add(-30*time.Minute))
	heldForBundles(sess, nowT.Add(-25*time.Minute))
	r, c := fakeReconciler(t, clock, sessionLifetimeBundleClass(), ac, sess, readyBundle("s1", nowT.Add(-30*time.Minute), nowT.Add(-time.Minute)))

	runReconciles(t, r, "s1", 3)

	hold := apimeta.FindStatusCondition(getSession(t, c, "s1").Status.Conditions, spiceboxv1alpha1.AgentSessionConditionCapacityHold)
	require.NotNil(t, hold)
	assert.Equal(t, metav1.ConditionFalse, hold.Status, "bundles are Ready: nothing is held any more")
	assert.Equal(t, spiceboxv1alpha1.ReasonCapacityHoldReleased, hold.Reason)
}

// A bundle hold handed straight to a detector hold is a NEW episode: its own
// transition time (so channelsd posts a fresh notice) and its own give-up time,
// rather than the bundle episode's notice, whose give-up time is now wrong.
func TestReconcileCapacityHold_DetectorAfterBundleHoldIsNewEpisode(t *testing.T) {
	nowT := time.Date(2026, 10, 28, 17, 0, 0, 0, time.UTC)
	clock := func() time.Time { return nowT }
	ac := classWithBundle("ac1", spiceboxv1alpha1.ToolBundle{Name: "code", Class: "toolbelt"})
	sess := sessionCreatedAt("s1", "ac1", nowT.Add(-40*time.Minute))
	bundleHeld := nowT.Add(-35 * time.Minute)
	heldForBundles(sess, bundleHeld)
	det := capacityStalledDetector("s1", nowT.Add(-2*time.Minute))
	r, c := fakeReconciler(t, clock, sessionLifetimeBundleClass(), ac, sess, readyBundle("s1", nowT.Add(-40*time.Minute), nowT.Add(-3*time.Minute)),
		detectorSettings(t), det)

	runReconciles(t, r, "s1", 3)
	got := getSession(t, c, "s1")
	hold := apimeta.FindStatusCondition(got.Status.Conditions, spiceboxv1alpha1.AgentSessionConditionCapacityHold)
	require.NotNil(t, hold)
	assert.NotEqual(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase)
	assert.Equal(t, metav1.ConditionTrue, hold.Status, "the detector is held")
	assert.Equal(t, spiceboxv1alpha1.ReasonCapacityHoldWaitingDetector, hold.Reason)
	assert.False(t, hold.LastTransitionTime.Time.Equal(bundleHeld), "a new episode, not the bundle one")
	assert.Contains(t, hold.Message, "gives up at 17:58 UTC", "the detector's own window, from detector creation")

	// And it stays put across later passes: the bundle-ready release must not
	// flip the detector's hold off and on.
	nowT = nowT.Add(time.Minute)
	runReconciles(t, r, "s1", 3)
	later := apimeta.FindStatusCondition(getSession(t, c, "s1").Status.Conditions, spiceboxv1alpha1.AgentSessionConditionCapacityHold)
	require.NotNil(t, later)
	assert.Equal(t, metav1.ConditionTrue, later.Status)
	assert.True(t, hold.LastTransitionTime.Equal(&later.LastTransitionTime), "transition time stable while held")
}
