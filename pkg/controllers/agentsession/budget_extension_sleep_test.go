package agentsession

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/memory"
)

const parkSleepAfter = 10 * time.Minute

// parkedWithPods is a session parked on its time budget whose class has two
// tool bundles and a content-guard detector, with all of their pods still up.
type parkedWithPods struct {
	r    *Reconciler
	c    client.Client
	f    *recordingRunnerFactory
	sess *spiceboxv1alpha1.AgentSession
}

func newParkedWithPods(ctx context.Context, t *testing.T, sess *spiceboxv1alpha1.AgentSession, classSleepAfter time.Duration, extra ...client.Object) parkedWithPods {
	t.Helper()
	class := provisioningGateClass()
	class.Spec.Channels = &spiceboxv1alpha1.ChannelsConfig{SleepAfter: metav1.Duration{Duration: classSleepAfter}}
	objs := append([]client.Object{sess, class, detectorClusterSettings(t)}, extra...)
	for _, b := range class.Spec.ToolBundles {
		name := BundleSessionName(sess, b)
		sess.Status.BundleSessions = append(sess.Status.BundleSessions,
			spiceboxv1alpha1.ResolvedBundle{Name: b.Name, SpiceboxSessionName: name})
		objs = append(objs, &spiceboxv1alpha1.SpiceboxSession{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec:       spiceboxv1alpha1.SpiceboxSessionSpec{Class: b.Class},
		})
	}
	r, c, f := newBudgetExtensionReconciler(t, objs...)
	r.DefaultSessionSleepAfter = parkSleepAfter
	seedDetectorPod(ctx, t, c, sess)
	seedAsk(ctx, t, r, sess, 1)
	return parkedWithPods{r: r, c: c, f: f, sess: sess}
}

// seedDetectorPod creates the session's Ready detector pod.
func seedDetectorPod(ctx context.Context, t *testing.T, c client.Client, sess *spiceboxv1alpha1.AgentSession) {
	t.Helper()
	require.NoError(t, c.Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: detectorPodName(sess.Name), Namespace: sess.Namespace,
			Labels: map[string]string{
				"agentprimitives.authzed.com/agentsession": sess.Name,
				labelSidecarToolbox:                        "prompt-injection",
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "detector", Image: "detector:dev"}}},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning, PodIP: "10.0.0.9",
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}))
}

// podsUp names the session's bundle sessions and detector pod that exist.
func (p parkedWithPods) podsUp(ctx context.Context, t *testing.T) []string {
	t.Helper()
	up := []string{}
	exists := func(name string, obj client.Object) {
		err := p.c.Get(ctx, client.ObjectKey{Namespace: "default", Name: name}, obj)
		if err == nil {
			up = append(up, name)
			return
		}
		require.True(t, apierrors.IsNotFound(err), "get %s: %v", name, err)
	}
	for _, b := range p.sess.Status.BundleSessions {
		exists(b.SpiceboxSessionName, &spiceboxv1alpha1.SpiceboxSession{})
	}
	exists(detectorPodName(p.sess.Name), &corev1.Pod{})
	return up
}

func (p parkedWithPods) allPods() []string {
	names := []string{}
	for _, b := range p.sess.Status.BundleSessions {
		names = append(names, b.SpiceboxSessionName)
	}
	return append(names, detectorPodName(p.sess.Name))
}

func TestReconcile_ParkedSessionShedsItsPods(t *testing.T) {
	earlier := metav1.NewTime(budgetExtensionNow.Add(-30 * time.Minute))
	cases := []struct {
		name            string
		sess            *spiceboxv1alpha1.AgentSession
		classSleepAfter time.Duration
		disabled        bool
		wantShed        bool
		wantSleptAt     *metav1.Time
		wantRequeue     time.Duration
	}{
		{
			name:        "within the grace: pods kept, requeued for the shed",
			sess:        parkedSession(4 * time.Minute),
			wantRequeue: 6 * time.Minute,
		},
		{
			name:        "within the grace, prompt not recorded yet: pods kept, requeued for the earlier delivery check",
			sess:        parkedSession(30*time.Second, losePrompt),
			wantRequeue: 90 * time.Second,
		},
		{
			name:        "past the grace: pods reaped, requeued for the deadline",
			sess:        parkedSession(time.Hour),
			wantShed:    true,
			wantSleptAt: &metav1.Time{Time: budgetExtensionNow},
			wantRequeue: 23 * time.Hour,
		},
		{
			name:            "past the default grace but within the class's: pods kept",
			sess:            parkedSession(time.Hour),
			classSleepAfter: 3 * time.Hour,
			wantRequeue:     2 * time.Hour,
		},
		{
			name:        "sleepAfter disabled: never shed, requeued for the deadline",
			sess:        parkedSession(20 * time.Hour),
			disabled:    true,
			wantRequeue: 4 * time.Hour,
		},
		{
			name: "park unfinished: pods kept, checked again shortly",
			sess: parkedSession(0, parkUnfinished(&metav1.Time{Time: budgetExtensionNow.Add(-30 * time.Second)})),
			// The runner may still be writing its park, so there is no clock yet.
			wantRequeue: budgetExtensionParkRequeue,
		},
		{
			name: "already shed: no second reap",
			sess: parkedSession(time.Hour, func(s *spiceboxv1alpha1.AgentSession) {
				s.Status.SleptAt = &earlier
			}),
			wantSleptAt: &earlier,
			wantRequeue: 23 * time.Hour,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := memory.WithSystemApproval(context.Background(), "test")
			p := newParkedWithPods(ctx, t, tc.sess, tc.classSleepAfter)
			if tc.disabled {
				p.r.DefaultSessionSleepAfter = 0
			}

			res := reconcileParked(ctx, t, p.r)
			assert.Equal(t, tc.wantRequeue, res.RequeueAfter)

			got := loadSession(ctx, t, p.c)
			assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseAwaitingBudgetExtension, got.Status.Phase)
			assert.True(t, tc.wantSleptAt.Equal(got.Status.SleptAt), "SleptAt: want %v, got %v", tc.wantSleptAt, got.Status.SleptAt)
			assertLogAgrees(ctx, t, p.r, got)
			state, err := p.r.foldLifecycle(ctx, got)
			require.NoError(t, err)
			assert.Equal(t, tc.wantShed, state.Slept, "the lifecycle log records the shed")
			if tc.wantShed {
				assert.Empty(t, p.podsUp(ctx, t))
			} else {
				assert.ElementsMatch(t, p.allPods(), p.podsUp(ctx, t))
				assert.Zero(t, p.f.stops)
			}
		})
	}
}

// Every pass over a parked session after the shed must leave its pods down,
// the detector's included, and the grant must bring them all back.
func TestReconcile_GrantAfterTheShedProvisionsAgain(t *testing.T) {
	ctx := memory.WithSystemApproval(context.Background(), "test")
	p := newParkedWithPods(ctx, t, parkedSession(time.Hour), 0)
	for range 3 {
		reconcileParked(ctx, t, p.r)
		assert.Empty(t, p.podsUp(ctx, t))
	}
	assert.Equal(t, 1, p.f.stops, "reaped once")

	got := loadSession(ctx, t, p.c)
	require.NotNil(t, got.Status.SleptAt)
	decide(spiceboxv1alpha1.BudgetExtensionGranted)(got)
	require.NoError(t, p.c.Status().Update(ctx, got))

	reconcileParked(ctx, t, p.r)
	got = loadSession(ctx, t, p.c)
	assert.Equal(t, spiceboxv1alpha1.AgentSessionPhasePending, got.Status.Phase)
	assert.True(t, sandboxProvisioningDesired(got.Status.Phase))
	assert.Nil(t, got.Status.SleptAt, "a later park or idle period can shed again")
	assertLogAgrees(ctx, t, p.r, got)
	state, err := p.r.foldLifecycle(ctx, got)
	require.NoError(t, err)
	assert.False(t, state.Slept)

	reconcileParked(ctx, t, p.r)
	for _, b := range p.sess.Status.BundleSessions {
		assert.Contains(t, p.podsUp(ctx, t), b.SpiceboxSessionName, "the Pending pass provisions the bundle again")
	}
	assert.Empty(t, p.f.starts, "the runner waits for its bundles")
}

// A grant that is already waiting resumes onto the warm pods.
func TestReconcile_GrantPastTheGraceDoesNotShedFirst(t *testing.T) {
	ctx := memory.WithSystemApproval(context.Background(), "test")
	p := newParkedWithPods(ctx, t, parkedSession(time.Hour, decide(spiceboxv1alpha1.BudgetExtensionGranted)), 0)
	reconcileParked(ctx, t, p.r)
	assert.Equal(t, spiceboxv1alpha1.AgentSessionPhasePending, loadSession(ctx, t, p.c).Status.Phase)
	assert.ElementsMatch(t, p.allPods(), p.podsUp(ctx, t))
}

func TestReconcile_ParkTimesOutAfterTheShed(t *testing.T) {
	ctx := memory.WithSystemApproval(context.Background(), "test")
	p := newParkedWithPods(ctx, t, parkedSession(time.Hour), 0)
	reconcileParked(ctx, t, p.r)
	require.Empty(t, p.podsUp(ctx, t))

	p.r.Now = func() time.Time { return budgetExtensionNow.Add(24 * time.Hour) }
	reconcileParked(ctx, t, p.r)
	got := loadSession(ctx, t, p.c)
	assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase)
	assert.Equal(t, spiceboxv1alpha1.ReasonAgentSessionBudget, got.Status.FailureReason)
	assertLogAgrees(ctx, t, p.r, got)
}

// The hold can be placed after Reconcile's own hold check, so the shed looks
// again itself.
func TestReconcileSleep_ParkedUnderAHoldIsNotShed(t *testing.T) {
	ctx := memory.WithSystemApproval(context.Background(), "test")
	p := newParkedWithPods(ctx, t, parkedSession(time.Hour), 0, holdOnParkedSession())
	slept, requeue, err := p.r.reconcileSleep(ctx, loadSession(ctx, t, p.c), nil)
	require.NoError(t, err)
	assert.False(t, slept)
	assert.Zero(t, requeue)
	assert.Nil(t, loadSession(ctx, t, p.c).Status.SleptAt)
	assert.ElementsMatch(t, p.allPods(), p.podsUp(ctx, t))
}

// A hold that comes and goes after the shed leaves the session parked and shed.
func TestReconcile_ShedSurvivesAHold(t *testing.T) {
	ctx := memory.WithSystemApproval(context.Background(), "test")
	p := newParkedWithPods(ctx, t, parkedSession(time.Hour), 0)
	reconcileParked(ctx, t, p.r)
	require.NoError(t, p.c.Create(ctx, holdOnParkedSession()))
	reconcileParked(ctx, t, p.r)
	require.Equal(t, spiceboxv1alpha1.AgentSessionPhaseHeld, loadSession(ctx, t, p.c).Status.Phase)
	releaseHold(ctx, t, p.c)

	reconcileParked(ctx, t, p.r)
	got := loadSession(ctx, t, p.c)
	assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseAwaitingBudgetExtension, got.Status.Phase)
	assert.NotNil(t, got.Status.SleptAt)
	assert.Empty(t, p.podsUp(ctx, t))
	assertLogAgrees(ctx, t, p.r, got)
}

// SleptAt says the pods are gone and stops the next reap, so a reap that failed
// must not leave it set.
func TestReconcile_FailedShedIsRetried(t *testing.T) {
	ctx := memory.WithSystemApproval(context.Background(), "test")
	p := newParkedWithPods(ctx, t, parkedSession(time.Hour), 0)
	refuse := true
	p.r.Client = interceptor.NewClient(p.c.(client.WithWatch), interceptor.Funcs{
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if _, ok := obj.(*spiceboxv1alpha1.SpiceboxSession); ok && refuse {
				return errors.New("apiserver unavailable")
			}
			return cl.Delete(ctx, obj, opts...)
		},
	})
	_, err := p.r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(p.sess)})
	require.Error(t, err)
	assert.Nil(t, loadSession(ctx, t, p.c).Status.SleptAt)

	refuse = false
	reconcileParked(ctx, t, p.r)
	assert.NotNil(t, loadSession(ctx, t, p.c).Status.SleptAt)
	assert.Empty(t, p.podsUp(ctx, t))
}
