//go:build integration

// Integration tests for a per-session browser pod that does not come up. They
// are the browser counterparts of the separate-pod sidecar tests in
// sidecar_reconcile_test.go, because the two pods share one readiness decision
// in the reconciler: a pod that is still starting holds the runner but never a
// pending wake, and a pod that has failed holds nothing.
package agentsession_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	spiceboxv1alpha1 "github.com/authzed/openagentprimitives/pkg/apis/v1alpha1"
	"github.com/authzed/openagentprimitives/pkg/controllers/agentsession"
	"github.com/authzed/openagentprimitives/pkg/controllers/testenv"
)

// wokenBrowserSession is a parked session with one browser toolbox and a
// freshly stamped wake, ready for the test to reconcile pass by pass.
type wokenBrowserSession struct {
	env        *testenv.Env
	r          *agentsession.Reconciler
	sessKey    types.NamespacedName
	runnerKey  types.NamespacedName
	browserKey types.NamespacedName
}

// reconcile runs exactly one pass and returns its Result, so a test can assert
// the requeue cadence each pass ends with.
func (w wokenBrowserSession) reconcile(t *testing.T) ctrl.Result {
	t.Helper()
	res, err := w.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: w.sessKey})
	require.NoError(t, err, "Reconcile")
	return res
}

func (w wokenBrowserSession) session(t *testing.T) spiceboxv1alpha1.AgentSession {
	t.Helper()
	var got spiceboxv1alpha1.AgentSession
	require.NoError(t, w.env.Client.Get(context.Background(), w.sessKey, &got), "Get AgentSession")
	return got
}

func (w wokenBrowserSession) runnerExists() bool {
	var pod corev1.Pod
	return w.env.Client.Get(context.Background(), w.runnerKey, &pod) == nil
}

// crashBrowserPod puts the browser pod's gate container into CrashLoopBackOff
// with logTail as its last termination message. envtest has no kubelet, so the
// status is stamped by hand.
func crashBrowserPod(t *testing.T, ctx context.Context, env *testenv.Env, podName, logTail string) {
	t.Helper()
	var pod corev1.Pod
	require.NoError(t, env.Client.Get(ctx, types.NamespacedName{Namespace: "default", Name: podName}, &pod),
		"get browser pod to crash it")
	pod.Status.Phase = corev1.PodPending
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: "gate",
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
			Reason:  "CrashLoopBackOff",
			Message: "back-off 2m40s restarting failed container=gate",
		}},
		LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
			ExitCode: 1,
			Reason:   "Error",
			Message:  logTail,
		}},
	}}
	require.NoError(t, env.Client.Status().Update(ctx, &pod), "set browser pod CrashLoopBackOff")
}

// parkAndWakeWithBrowser drives a channel-attached session whose runner has
// already run, with one browser toolbox whose pod is crash-looping (when crash
// is set) or left still starting, parks it Idle with the runner pod gone, and
// stamps a wake as a new user message would. It does NOT reconcile the wake:
// the caller does, one pass at a time.
func parkAndWakeWithBrowser(t *testing.T, name string, crash bool) wokenBrowserSession {
	t.Helper()
	env := testenv.Shared(t)
	ctx := context.Background()
	r := newBrowserReconciler(t, env)
	r.DefaultChannelArchiveAfter = 0

	box := name + "-web"
	sess := channelSession(name, "ac-"+name)
	w := wokenBrowserSession{
		env:        env,
		r:          r,
		sessKey:    types.NamespacedName{Namespace: "default", Name: name},
		runnerKey:  types.NamespacedName{Namespace: "default", Name: agentsession.RunnerPodName(sess)},
		browserKey: types.NamespacedName{Namespace: "default", Name: agentsession.BrowserPodName(sess, box)},
	}

	require.NoError(t, env.Client.Create(ctx, browserToolbox(box, "example.com")), "create BrowserToolbox")
	ac := classWithArchiveAfter("ac-"+name, 0)
	ac.Spec.BrowserToolboxes = []spiceboxv1alpha1.AgentClassBrowserToolboxRef{{Name: "web", Ref: box}}
	require.NoError(t, env.Client.Create(ctx, ac), "create AgentClass")
	markValid(t, env, ac)
	require.NoError(t, env.Client.Create(ctx, sess), "create AgentSession")

	// The runner has already run, so a browser pod failure is recorded on
	// status rather than failing the session.
	var live spiceboxv1alpha1.AgentSession
	require.NoError(t, env.Client.Get(ctx, w.sessKey, &live))
	meta.SetStatusCondition(&live.Status.Conditions, metav1.Condition{
		Type:   string(spiceboxv1alpha1.AgentSessionConditionRunnerReady),
		Status: metav1.ConditionTrue,
		Reason: "RunnerReady",
	})
	require.NoError(t, env.Client.Status().Update(ctx, &live), "seed RunnerReady")

	reconcileToWork(t, ctx, r, name)
	if crash {
		crashBrowserPod(t, ctx, env, w.browserKey.Name, "boom")
		reconcileToWork(t, ctx, r, name)
	}

	// Park the session: the runner exited and the session went Idle.
	var runnerPod corev1.Pod
	if err := env.Client.Get(ctx, w.runnerKey, &runnerPod); err == nil {
		require.NoError(t, env.Client.Delete(ctx, &runnerPod), "delete the prior runner pod")
	}
	var idle spiceboxv1alpha1.AgentSession
	require.NoError(t, env.Client.Get(ctx, w.sessKey, &idle))
	idle.Status.Phase = spiceboxv1alpha1.AgentSessionPhaseIdle
	idleAt := metav1.Now()
	idle.Status.LastIdleAt = &idleAt
	require.NoError(t, env.Client.Status().Update(ctx, &idle), "set phase=Idle")

	// A new user message arrives.
	require.NoError(t, env.Client.Get(ctx, w.sessKey, &idle))
	if idle.Annotations == nil {
		idle.Annotations = map[string]string{}
	}
	idle.Annotations[spiceboxv1alpha1.AnnotationWakeRequestedAt] = time.Now().UTC().Format(time.RFC3339Nano)
	require.NoError(t, env.Client.Update(ctx, &idle), "stamp wake annotation")
	return w
}

// TestReconcileBrowser_CrashLoopAtBootFailsSession: a browser pod that
// crash-loops BEFORE the runner exists has no agent to tell, so the terminal
// session phase is the only way the failure reaches a human.
func TestReconcileBrowser_CrashLoopAtBootFailsSession(t *testing.T) {
	env := testenv.Shared(t)
	ctx := context.Background()
	r := newBrowserReconciler(t, env)

	const logTail = `apbrowsergate: read policy /etc/browserpolicy/policy.json: no such file`

	require.NoError(t, env.Client.Create(ctx, browserToolbox("btb-bootcrash", "example.com")), "create BrowserToolbox")
	ac := classWithBrowsers("ac-browser-bootcrash",
		spiceboxv1alpha1.AgentClassBrowserToolboxRef{Name: "web", Ref: "btb-bootcrash"})
	require.NoError(t, env.Client.Create(ctx, ac), "create AgentClass")
	markValid(t, env, ac)
	sess := validSession("s-browser-bootcrash", "ac-browser-bootcrash")
	require.NoError(t, env.Client.Create(ctx, sess), "create AgentSession")

	reconcileToWork(t, ctx, r, "s-browser-bootcrash")
	crashBrowserPod(t, ctx, env, agentsession.BrowserPodName(sess, "btb-bootcrash"), logTail)
	reconcileToWork(t, ctx, r, "s-browser-bootcrash")

	var got spiceboxv1alpha1.AgentSession
	require.NoError(t, env.Client.Get(ctx, types.NamespacedName{Namespace: "default", Name: "s-browser-bootcrash"}, &got))

	assert.Equal(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase,
		"a browser pod that crash-loops before the runner exists must fail the session, not hang it")
	assert.Equal(t, spiceboxv1alpha1.ReasonAgentSessionBrowserBootFailed, got.Status.FailureReason,
		"the failure is attributed to the browser, not a generic timeout")
	cond := meta.FindStatusCondition(got.Status.Conditions, string(spiceboxv1alpha1.AgentSessionConditionFailed))
	require.NotNil(t, cond, "boot failure surfaces on the Failed condition")
	assert.Contains(t, cond.Message, logTail, "the terminal message must name the actual cause")
	assert.Contains(t, cond.Message, "btb-bootcrash", "the terminal message must name which browser failed")
}

// TestReconcileBrowser_CrashLoopDoesNotBlockWake covers a parked session whose
// browser pod is crash-looping when a new user message arrives. The failure is
// already on status, so it must not gate anything: the wake has to be consumed
// and a fresh runner started. Returning early here, ahead of the wake handling,
// leaves the wake unconsumed forever, and a pending wake also suppresses the
// idle sweep, so the session would neither answer nor sleep.
func TestReconcileBrowser_CrashLoopDoesNotBlockWake(t *testing.T) {
	w := parkAndWakeWithBrowser(t, "s-bwakecrash", true)

	// The wake pass consumes the wake and stops short of the runner.
	res := w.reconcile(t)
	assert.Equal(t, 1*time.Second, res.RequeueAfter, "the wake pass requeues promptly to start the runner")
	woken := w.session(t)
	require.NotNil(t, woken.Status.LastWakeAt, "the wake must be consumed despite the crash-looping browser pod")
	assert.NotEqual(t, spiceboxv1alpha1.AgentSessionPhaseIdle, woken.Status.Phase, "the session must leave Idle")

	// The pass after the wake falls through the failed browser pod to the runner.
	res = w.reconcile(t)
	assert.Equal(t, 30*time.Second, res.RequeueAfter,
		"a terminally failed browser pod is re-checked at the relaxed cadence, not held at 2s")
	assert.True(t, w.runnerExists(), "a fresh runner pod must be created for the woken session")

	got := w.session(t)
	assert.NotEqual(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase,
		"the operator must not fail a woken session over a browser failure it only recorded")
	require.Len(t, got.Status.ResolvedBrowserToolboxes, 1, "one resolved browser in status")
	assert.NotNil(t, got.Status.ResolvedBrowserToolboxes[0].PodFailure,
		"the failure stays recorded so the new runner can read it")
	assert.Empty(t, got.Status.ResolvedBrowserToolboxes[0].BrowserPodIP, "a crash-looping pod never reports a PodIP")
	require.NotNil(t, got.Status.LastWakeAt)
	assert.True(t, woken.Status.LastWakeAt.Equal(got.Status.LastWakeAt), "the wake is consumed exactly once")
}

// TestReconcileBrowser_RecoveredPodClearsFailureAndRequeue covers the other end
// of a recorded crash: once the pod goes Ready the failure is cleared from
// status and the relaxed re-check stops.
func TestReconcileBrowser_RecoveredPodClearsFailureAndRequeue(t *testing.T) {
	w := parkAndWakeWithBrowser(t, "s-bwakeheal", true)
	ctx := context.Background()

	w.reconcile(t)
	res := w.reconcile(t)
	require.Equal(t, 30*time.Second, res.RequeueAfter, "precondition: the failed browser pod is being re-checked")

	setBrowserPodReady(t, ctx, w.env, w.browserKey.Name)

	res = w.reconcile(t)
	assert.Zero(t, res.RequeueAfter, "a recovered browser pod needs no further polling")

	got := w.session(t)
	require.Len(t, got.Status.ResolvedBrowserToolboxes, 1, "one resolved browser in status")
	assert.Nil(t, got.Status.ResolvedBrowserToolboxes[0].PodFailure, "the stale failure is cleared on recovery")
	assert.Equal(t, "10.44.0.7", got.Status.ResolvedBrowserToolboxes[0].BrowserPodIP, "the recovered pod's IP is reflected")
}

// TestReconcileBrowser_StartingPodDoesNotBlockWake covers the non-terminal
// half: a browser pod that is merely still starting holds the runner until it
// is Ready, but must not keep the wake from being consumed.
func TestReconcileBrowser_StartingPodDoesNotBlockWake(t *testing.T) {
	w := parkAndWakeWithBrowser(t, "s-bwakestart", false)

	res := w.reconcile(t)
	assert.Equal(t, 1*time.Second, res.RequeueAfter, "the wake pass requeues promptly")
	woken := w.session(t)
	require.NotNil(t, woken.Status.LastWakeAt, "the wake must be consumed while the browser pod is still starting")
	assert.NotEqual(t, spiceboxv1alpha1.AgentSessionPhaseIdle, woken.Status.Phase, "the session must leave Idle")

	// The pass after the wake waits on the still-starting pod.
	res = w.reconcile(t)
	assert.Equal(t, 2*time.Second, res.RequeueAfter, "a still-starting browser pod holds the pass at the 2s cadence")
	assert.False(t, w.runnerExists(), "the runner is held until a still-starting browser pod is Ready")

	got := w.session(t)
	assert.NotEqual(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase,
		"a still-starting browser pod must not fail the session")
	require.NotNil(t, got.Status.LastWakeAt)
	assert.True(t, woken.Status.LastWakeAt.Equal(got.Status.LastWakeAt), "the wake is consumed exactly once")
}

// TestReconcileBrowser_NotReadyPastDeadlineStopsHoldingWokenRunner covers a
// browser pod that never becomes Ready for a reason no terminal container state
// names (unschedulable, evicted, failing readiness). It holds the woken runner
// only until the not-Ready deadline; past it the pod is recorded as failed,
// exactly like a crash loop, instead of holding at the 2s cadence forever with
// nothing said to anyone.
func TestReconcileBrowser_NotReadyPastDeadlineStopsHoldingWokenRunner(t *testing.T) {
	w := parkAndWakeWithBrowser(t, "s-bwakedeadline", false)

	w.reconcile(t)
	res := w.reconcile(t)
	require.Equal(t, 2*time.Second, res.RequeueAfter, "precondition: the still-starting browser pod holds the pass")
	require.False(t, w.runnerExists(), "precondition: the runner is held inside the deadline")

	// The deadline passes with the pod still not Ready.
	w.r.Now = func() time.Time { return time.Now().Add(agentsession.SidecarReadyDeadlineForTest + time.Minute) }

	res = w.reconcile(t)
	assert.Equal(t, 30*time.Second, res.RequeueAfter, "past the deadline the browser pod is re-checked, not held")
	assert.True(t, w.runnerExists(), "the runner must start once the browser pod's deadline has passed")

	got := w.session(t)
	assert.NotEqual(t, spiceboxv1alpha1.AgentSessionPhaseFailed, got.Status.Phase,
		"the operator must not fail a session whose runner had started over a browser pod that timed out")
	require.Len(t, got.Status.ResolvedBrowserToolboxes, 1, "one resolved browser in status")
	failure := got.Status.ResolvedBrowserToolboxes[0].PodFailure
	require.NotNil(t, failure, "the timeout is recorded on status")
	assert.Equal(t, agentsession.ReasonSidecarNotReadyDeadlineExceeded, failure.Reason)
}
